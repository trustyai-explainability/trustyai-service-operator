package nemo_guardrails

import (
	"context"
	"crypto/sha256"
	"fmt"
	"hash"
	"maps"
	"reflect"
	"slices"
	"strings"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/google/uuid"
	nemoguardrailsv1alpha1 "github.com/trustyai-explainability/trustyai-service-operator/api/nemo_guardrails/v1alpha1"
	"github.com/trustyai-explainability/trustyai-service-operator/controllers/constants"
	"github.com/trustyai-explainability/trustyai-service-operator/controllers/images"
	templateParser "github.com/trustyai-explainability/trustyai-service-operator/controllers/nemo_guardrails/templates"
	"github.com/trustyai-explainability/trustyai-service-operator/controllers/utils"
	pkgtls "github.com/trustyai-explainability/trustyai-service-operator/pkg/tls"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

type ContainerImages struct {
	NemoGuardrailsImage string
	AuthProxyImage      string
}

type DeploymentConfig struct {
	NemoGuardrails           *nemoguardrailsv1alpha1.NemoGuardrails
	ContainerImages          ContainerImages
	UseAuthProxy             bool
	ChecksOnly               bool
	KubeRbacProxyConfig      *utils.KubeRBACProxyConfig
	KubeRbacProxyAdminConfig *utils.KubeRBACProxyConfig
	Namespace                string
	WorkloadName             string
	SelectorName             string
	ServiceAccountName       string
}

const deploymentTemplateFilename = "deployment.tmpl.yaml"

func GetRBACConfigName(workloadName string, isAdmin bool) string {
	if isAdmin {
		return workloadName + "-rbac-proxy-admin-config"
	}
	return workloadName + "-rbac-proxy-config"
}

// setAuthConfig will create a KubeRBACProxyConfig inside the DeploymentConfig for use in template parsing
func (r *NemoGuardrailsReconciler) setAuthConfig(ctx context.Context, nemoGuardrails *nemoguardrailsv1alpha1.NemoGuardrails, deploymentConfig *DeploymentConfig) error {
	// ==== get kube-rbac-proxy image from env var or configmap ===========================================================
	authImage, err := images.GetImageFromConfigMap(ctx, r.Client, configMapKubeRBACProxyImageKey, constants.ConfigMap, r.Namespace)
	if err != nil {
		utils.LogErrorRetrieving(ctx, err, "oauth image from env var or configmap", constants.ConfigMap, r.Namespace)
		return err
	}

	deploymentConfig.KubeRbacProxyConfig = &utils.KubeRBACProxyConfig{
		Suffix:             "",
		Namespace:          deploymentConfig.Namespace,
		Name:               GetRBACConfigName(deploymentConfig.WorkloadName, false),
		KubeRBACProxyImage: authImage,
		DownstreamPort:     8443,
		HealthPort:         9444,
		UpstreamProtocol:   "http",
		UpstreamHost:       "localhost",
		UpstreamPort:       8000,
	}
	deploymentConfig.KubeRbacProxyAdminConfig = &utils.KubeRBACProxyConfig{
		Suffix:             "",
		Namespace:          deploymentConfig.Namespace,
		Name:               GetRBACConfigName(deploymentConfig.WorkloadName, true),
		KubeRBACProxyImage: authImage,
		DownstreamPort:     8444,
		HealthPort:         9445,
		UpstreamProtocol:   "http",
		UpstreamHost:       "localhost",
		UpstreamPort:       8000,
	}
	return nil
}

func labelNemoConfigMap(ctx context.Context, c client.Client, configmap *corev1.ConfigMap) error {
	labelValue, labelExists := configmap.Labels["nemo-guardrails-config"]
	if labelExists && labelValue == "true" {
		return nil
	}
	patch := client.MergeFrom(configmap.DeepCopy())
	if configmap.Labels == nil {
		configmap.Labels = map[string]string{}
	}
	configmap.Labels["nemo-guardrails-config"] = "true"
	return c.Patch(ctx, configmap, patch)
}

// hashConfigMap writes the name, Data and BinaryData of a ConfigMap to hasher in a stable order.
// Every field is preceded by its length, so that content can't move between fields without changing the hash.
func hashConfigMap(hasher hash.Hash, name string, configmap *corev1.ConfigMap) {
	writeField := func(field []byte) {
		_, _ = fmt.Fprintf(hasher, "%d:", len(field))
		_, _ = hasher.Write(field)
	}

	writeField([]byte(name))
	_, _ = fmt.Fprintf(hasher, "data %d:", len(configmap.Data))
	for _, key := range slices.Sorted(maps.Keys(configmap.Data)) {
		writeField([]byte(key))
		writeField([]byte(configmap.Data[key]))
	}
	_, _ = fmt.Fprintf(hasher, "binaryData %d:", len(configmap.BinaryData))
	for _, key := range slices.Sorted(maps.Keys(configmap.BinaryData)) {
		writeField([]byte(key))
		writeField(configmap.BinaryData[key])
	}
}

// mountNemoConfigs will take all configmaps specified inside the nemoGuardrails.NemoConfig section of the CR and mount them to the deployment in the specified directories
// this is where user guardrail config files (actions.py, flows.co, etc) are placed into the container
func (r *NemoGuardrailsReconciler) mountNemoConfigs(ctx context.Context, nemoGuardrails *nemoguardrailsv1alpha1.NemoGuardrails, deployment *appsv1.Deployment) error {
	// Mount configuration configmaps
	var defaultConfig string
	defaultAlreadyChosen := false

	// Accumulate a hash of all ConfigMap names and data to detect content changes
	hasher := sha256.New()

	targetNamespace := r.workloadNamespace(nemoGuardrails)

	for idx, nemoConfig := range nemoGuardrails.Spec.NemoConfigs {
		if nemoConfig.ConfigMaps == nil || len(nemoConfig.ConfigMaps) == 0 {
			return fmt.Errorf("no configmaps provided inside NemoConfig=%s", nemoConfig.Name)
		}
		// Take the first config as default for now. If any config manually specifies default-ness, we'll override this
		// Check first if the configMap is empty, if not set the first Nemo as default.
		if idx == 0 {
			defaultConfig = nemoConfig.Name
		}

		for _, configCM := range nemoConfig.ConfigMaps {
			configmap := &corev1.ConfigMap{}
			if strings.HasPrefix(configCM, nemoGuardrailsDefaultConfigPrefix) {
				// if the specified config has a matching prefix in the name, try to load from the default configs
				// in the operator namespace
				sourceCM := &corev1.ConfigMap{}
				if err := r.Client.Get(ctx, types.NamespacedName{Name: configCM, Namespace: r.Namespace}, sourceCM); err != nil {
					if !k8serrors.IsNotFound(err) {
						return err
					}
					// not found in operator namespace, fall back to the deployment namespace
					utils.LogErrorRetrieving(ctx, err, "default NeMo Guardrails configmap", configCM, r.Namespace)
				} else {
					// copy from operator namespace into the deployment namespace
					deployedConfigMap := &corev1.ConfigMap{
						ObjectMeta: metav1.ObjectMeta{
							Name:        defaultConfigCopyName(nemoGuardrails.Namespace, nemoGuardrails.Name, sourceCM.Name, targetNamespace),
							Namespace:   targetNamespace,
							Labels:      copyStringMap(sourceCM.Labels),
							Annotations: copyStringMap(sourceCM.Annotations),
						},
						Data:       copyStringMap(sourceCM.Data),
						BinaryData: copyBinaryData(sourceCM.BinaryData),
					}
					copiedCM, copyErr := r.createOrUpdateOwnedConfigMap(ctx, nemoGuardrails, deployedConfigMap)
					if copyErr != nil {
						utils.LogErrorReconciling(ctx, copyErr, "default NeMo Guardrails configmap", configCM, targetNamespace)
						return copyErr
					}
					configmap = copiedCM
				}
			}

			if configmap.Name == "" {
				// User configmaps are read from the custom resource namespace.
				if err := r.Client.Get(ctx, types.NamespacedName{Name: configCM, Namespace: nemoGuardrails.Namespace}, configmap); err != nil {
					utils.LogErrorRetrieving(ctx, err, "configmap", configCM, deployment.Namespace)
					return err
				}
			}
			if err := labelNemoConfigMap(ctx, r.Client, configmap); err != nil {
				return err
			}
			if configmap.Namespace != targetNamespace {
				copied, err := r.ensureConfigMapInNamespace(ctx, nemoGuardrails, configmap, targetNamespace)
				if err != nil {
					return err
				}
				configmap = copied
			}

			// Include ConfigMap name and content in hash for change detection
			hashConfigMap(hasher, configCM, configmap)

			volumeName := fmt.Sprintf("%s-%s-vol", nemoConfig.Name, configmap.Name)
			if len(volumeName) > 63 {
				// prevent a configmap mounting failure if the volume name is too long with a deterministic UUID
				volumeName = uuid.NewSHA1(uuid.NameSpaceURL, []byte(volumeName)).String()
			}
			utils.MountConfigMapToDeployment(configmap, volumeName, deployment)
			volumeMount := corev1.VolumeMount{
				Name:      volumeName,
				MountPath: "/app/config/" + nemoConfig.Name,
			}
			// Add the volumeMount to the first container's VolumeMounts
			deployment.Spec.Template.Spec.Containers[0].VolumeMounts = append(
				deployment.Spec.Template.Spec.Containers[0].VolumeMounts,
				volumeMount,
			)
		}

		// If a config is specified as the default config, mark it as such. If multiple configs are specified as default, throw a warning
		if nemoConfig.Default {
			if defaultAlreadyChosen {
				log.FromContext(ctx).Info(fmt.Sprintf(
					"warning: Two or more NemoConfigs have set default=true. Only '%s' will be used as default, as it was the first in the NemoConfig list to specify default=true.", defaultConfig))
			} else {
				defaultConfig = nemoConfig.Name
				defaultAlreadyChosen = true
			}
		}
	}

	if !defaultAlreadyChosen {
		log.FromContext(ctx).Info(fmt.Sprintf("no NemoConfigs were marked as default, using '%s' as default", defaultConfig))
	}

	// Set ConfigMap content hash as a pod template annotation to trigger rollout on changes
	configHash := fmt.Sprintf("%x", hasher.Sum(nil))
	if deployment.Spec.Template.Annotations == nil {
		deployment.Spec.Template.Annotations = make(map[string]string)
	}
	deployment.Spec.Template.Annotations["trustyai.opendatahub.io/nemo-config-hash"] = configHash

	// Set default config
	deployment.Spec.Template.Spec.Containers[0].Env = append(
		deployment.Spec.Template.Spec.Containers[0].Env,
		corev1.EnvVar{
			Name:  "CONFIG_ID",
			Value: defaultConfig,
		},
	)

	return nil
}

func (r *NemoGuardrailsReconciler) createDeployment(ctx context.Context, nemoGuardrails *nemoguardrailsv1alpha1.NemoGuardrails, caBundleInitContainerConfig utils.CABundleInitContainerConfig, configMapsToMount []corev1.ConfigMap) (*appsv1.Deployment, error) {
	var containerImages ContainerImages

	// ==== get nemo guardrails image from env var or configmap ===========================================================
	nemoGuardrailsImage, err := images.GetImageFromConfigMap(ctx, r.Client, nemoGuardrailsImageKey, constants.ConfigMap, r.Namespace)
	if err != nil {
		utils.LogErrorRetrieving(ctx, err, "nemo-guardrails image from env var or configmap", constants.ConfigMap, r.Namespace)
		return nil, err
	}
	if nemoGuardrailsImage == "" {
		err = fmt.Errorf("configmap %s in namespace %s has empty value for key %s", constants.ConfigMap, r.Namespace, nemoGuardrailsImageKey)
		utils.LogErrorRetrieving(ctx, err, "nemo-guardrails image from configmap", constants.ConfigMap, r.Namespace)
		return nil, err
	}
	containerImages.NemoGuardrailsImage = nemoGuardrailsImage

	// ==== create deployment definition ================================================================================
	targetNamespace := r.workloadNamespace(nemoGuardrails)
	identity := newWorkloadIdentity(nemoGuardrails, targetNamespace)
	deploymentConfig := DeploymentConfig{
		NemoGuardrails:     nemoGuardrails,
		ContainerImages:    containerImages,
		UseAuthProxy:       utils.RequiresAuth(nemoGuardrails),
		ChecksOnly:         generationChecksOnly(nemoGuardrails),
		Namespace:          targetNamespace,
		WorkloadName:       identity.Name,
		SelectorName:       identity.Selector,
		ServiceAccountName: identity.ServiceAccount,
	}
	// === configure kube-rbac-proxy if needed ========
	if deploymentConfig.UseAuthProxy {
		// The proxy TLS validation applies only when the sidecars are
		// rendered: a proxy-free workload must not be blocked by an invalid
		// proxy TLS profile.
		if err := pkgtls.CurrentProxyTLSArgumentsError(); err != nil {
			return nil, fmt.Errorf("%s: %w", pkgtls.ProxyTLSProfileUnsupportedMessage, err)
		}
		if err := r.setAuthConfig(ctx, nemoGuardrails, &deploymentConfig); err != nil {
			return nil, err
		}
		if deploymentConfig.ChecksOnly {
			deploymentConfig.KubeRbacProxyConfig.ChecksAudience = GenerationChecksEndpoint(identity.Name, targetNamespace)
		}
	}

	var deployment *appsv1.Deployment
	deployment, err = templateParser.ParseResource[*appsv1.Deployment](deploymentTemplateFilename, deploymentConfig, reflect.TypeOf(&appsv1.Deployment{}))
	if err != nil {
		utils.LogErrorParsing(ctx, err, "deployment template", nemoGuardrails.Name, nemoGuardrails.Namespace)
		return nil, err
	}
	deployment.Namespace = targetNamespace
	if deploymentConfig.ChecksOnly {
		if deployment.Spec.Template.Annotations == nil {
			deployment.Spec.Template.Annotations = make(map[string]string)
		}
		deployment.Spec.Template.Annotations[GenerationChecksPolicyAnnotation] = nemoGuardrails.Annotations[GenerationChecksPolicyAnnotation]
	}
	for i := range deployment.Spec.Template.Spec.Containers {
		c := &deployment.Spec.Template.Spec.Containers[i]
		if c.Name == "kube-rbac-proxy" || c.Name == "kube-rbac-proxy-admin" {
			c.Args = append(c.Args, pkgtls.CurrentProxyTLSArguments().Args...)
		}
	}
	if err := utils.SetOwnerReference(nemoGuardrails, deployment, r.Scheme); err != nil {
		utils.LogErrorControllerReference(ctx, err, "deployment", deployment.Name, deployment.Namespace)
		return nil, err
	}

	// Stamp the reserved NetworkPolicy identity onto the Pod template so new
	// Pods enter the reconciled policy selector from the start. Only the template
	// is touched: the immutable Deployment selector is never modified, and
	// existing Pods are replaced by the resulting rollout rather than edited.
	// A workload placed in another namespace carries the ownership label and
	// annotations instead of a controller reference, which is why the ownership
	// record is derived from the placement rather than assumed.
	networkPolicyIdentity, err := nemoNetworkPolicyIdentity(nemoGuardrails)
	if err != nil {
		return nil, err
	}
	if err := utils.LabelOwnedNetworkPolicyDeployment(deployment, r.Scheme, nemoGuardrails, networkPolicyIdentity, nemoNetworkPolicyOwnership(nemoGuardrails, targetNamespace)); err != nil {
		return nil, fmt.Errorf("stamping NetworkPolicy identity on NemoGuardrails Deployment: %w", err)
	}

	// Set replicas from CR spec
	if nemoGuardrails.Spec.Replicas != nil {
		deployment.Spec.Replicas = nemoGuardrails.Spec.Replicas
	}

	// Add user guardrail configs to deployment
	err = r.mountNemoConfigs(ctx, nemoGuardrails, deployment)
	if err != nil {
		return nil, err
	}

	// Add CA to deployment
	err = r.AddCAToDeployment(log.FromContext(ctx), deployment, caBundleInitContainerConfig, nemoGuardrailsImage, configMapsToMount)
	if err != nil {
		return nil, err
	}

	// add user environment variables
	if nemoGuardrails.Spec.Env != nil && len(nemoGuardrails.Spec.Env) > 0 {
		log.FromContext(ctx).Info("Updating NemoGuardrails env with user-provided environment variables")
		deployment.Spec.Template.Spec.Containers[0].Env = append(deployment.Spec.Template.Spec.Containers[0].Env, rewriteResourceRefs(nemoGuardrails, targetNamespace)...)
	}

	if nemoGuardrails.Spec.Resources != nil {
		deployment.Spec.Template.Spec.Containers[0].Resources = *nemoGuardrails.Spec.Resources.DeepCopy()
	}

	// apply pod overrides
	if nemoGuardrails.Spec.Template != nil && nemoGuardrails.Spec.Template.Pod != nil {
		pod := nemoGuardrails.Spec.Template.Pod
		deployment.Spec.Template.Spec.ResourceClaims = pod.DeepCopy().ResourceClaims
		if pod.Affinity != nil {
			deployment.Spec.Template.Spec.Affinity = pod.Affinity
		}
		if len(pod.Tolerations) > 0 {
			deployment.Spec.Template.Spec.Tolerations = pod.Tolerations
		}
		if len(pod.NodeSelector) > 0 {
			deployment.Spec.Template.Spec.NodeSelector = pod.NodeSelector
		}
	}

	return deployment, nil
}
