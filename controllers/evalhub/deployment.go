package evalhub

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"

	evalhubv1 "github.com/trustyai-explainability/trustyai-service-operator/api/evalhub/v1"
	"github.com/trustyai-explainability/trustyai-service-operator/controllers/images"
	"github.com/trustyai-explainability/trustyai-service-operator/controllers/utils"
	pkgtls "github.com/trustyai-explainability/trustyai-service-operator/pkg/tls"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	configMapPostProcessorImageKey = "evalHubPostProcessorImage"
	postProcessorImageEnv          = "EVALHUB_POST_PROCESSING_IMAGE"
)

// reconcileDeployment creates or updates the Deployment for EvalHub.
// systemProviderCMNames and systemCollectionCMNames are CMs copied from the operator namespace.
// tenantProviderCMNames and tenantCollectionCMNames are CMs in the instance namespace labeled with type=tenant.
func (r *EvalHubReconciler) reconcileDeployment(ctx context.Context, instance *evalhubv1.EvalHub, providerCMNames []string, collectionCMNames []string, tenantProviderCMNames []string, tenantCollectionCMNames []string) error {
	configData, err := r.generateConfigData(ctx, instance, nil)
	if err != nil {
		return fmt.Errorf("failed to generate config data: %w", err)
	}
	return r.reconcileDeploymentWithConfigData(ctx, instance, providerCMNames, collectionCMNames, tenantProviderCMNames, tenantCollectionCMNames, configData)
}

func (r *EvalHubReconciler) reconcileDeploymentWithConfigData(ctx context.Context, instance *evalhubv1.EvalHub, providerCMNames []string, collectionCMNames []string, tenantProviderCMNames []string, tenantCollectionCMNames []string, configData map[string]string) error {
	log := log.FromContext(ctx)
	log.Info("Reconciling Deployment", "name", instance.Name)

	if err := pkgtls.CurrentProxyTLSArgumentsError(); err != nil {
		return fmt.Errorf("%s: %w", pkgtls.ProxyTLSProfileUnsupportedMessage, err)
	}
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      instance.Name,
			Namespace: instance.Namespace,
		},
	}

	// Check if Deployment already exists
	getErr := r.Get(ctx, client.ObjectKeyFromObject(deployment), deployment)
	if getErr != nil && !errors.IsNotFound(getErr) {
		return getErr
	}

	// Define the desired deployment spec
	desiredSpec, err := r.buildDeploymentSpecWithConfigData(ctx, instance, providerCMNames, collectionCMNames, tenantProviderCMNames, tenantCollectionCMNames, configData)
	if err != nil {
		return err
	}

	identity, err := evalHubNetworkPolicyIdentity(instance)
	if err != nil {
		return err
	}

	if errors.IsNotFound(getErr) {
		// Create new Deployment
		deployment.Spec = desiredSpec
		if err := controllerutil.SetControllerReference(instance, deployment, r.Scheme); err != nil {
			return err
		}
		if err := utils.LabelOwnedNetworkPolicyDeployment(deployment, r.Scheme, evalHubNetworkPolicyOwner(instance), identity, utils.SameNamespaceOwnership); err != nil {
			return err
		}
		log.Info("Creating Deployment", "name", deployment.Name)
		return r.Create(ctx, deployment)
	} else {
		// Update existing Deployment
		deployment.Spec = desiredSpec
		if err := controllerutil.SetControllerReference(instance, deployment, r.Scheme); err != nil {
			return err
		}
		if err := utils.LabelOwnedNetworkPolicyDeployment(deployment, r.Scheme, evalHubNetworkPolicyOwner(instance), identity, utils.SameNamespaceOwnership); err != nil {
			return err
		}
		log.Info("Updating Deployment", "name", deployment.Name)
		return r.Update(ctx, deployment)
	}
}

// buildDeploymentSpec builds the deployment specification for EvalHub
func (r *EvalHubReconciler) buildDeploymentSpec(ctx context.Context, instance *evalhubv1.EvalHub, providerCMNames []string, collectionCMNames []string, tenantProviderCMNames []string, tenantCollectionCMNames []string) (appsv1.DeploymentSpec, error) {
	configData, err := r.generateConfigData(ctx, instance, nil)
	if err != nil {
		return appsv1.DeploymentSpec{}, fmt.Errorf("failed to generate config data: %w", err)
	}
	return r.buildDeploymentSpecWithConfigData(ctx, instance, providerCMNames, collectionCMNames, tenantProviderCMNames, tenantCollectionCMNames, configData)
}

func (r *EvalHubReconciler) buildDeploymentSpecWithConfigData(ctx context.Context, instance *evalhubv1.EvalHub, providerCMNames []string, collectionCMNames []string, tenantProviderCMNames []string, tenantCollectionCMNames []string, configData map[string]string) (appsv1.DeploymentSpec, error) {
	if err := validateManagedTLS(instance); err != nil {
		return appsv1.DeploymentSpec{}, err
	}
	labels := map[string]string{
		"app":       "eval-hub",
		"instance":  instance.Name,
		"component": "api",
	}

	// Get image using the centralized resolver (env var → configmap → fallback)
	evalHubImage, err := images.ResolveImage(ctx, r.Client, images.EvalHubImageKey, r.effectiveOperatorConfigMapName(), r.Namespace, "")
	if err != nil {
		return appsv1.DeploymentSpec{}, fmt.Errorf("resolving EvalHub image: %w", err)
	}

	kubeRBACProxyImage, err := images.ResolveImage(ctx, r.Client, images.KubeRBACProxyKey, r.effectiveOperatorConfigMapName(), r.Namespace, "")
	if err != nil {
		return appsv1.DeploymentSpec{}, fmt.Errorf("resolving kube-rbac-proxy image: %w", err)
	}

	operatorConfig := r.readOperatorConfigMapData(ctx)
	settings := mergeEvalHubDeploymentOperatorSettings(ctx, operatorConfig)

	// Build default environment variables
	// EvalHub listens on loopback only; kube-rbac-proxy terminates TLS on servicePort and enforces SAR (auth.yaml).
	defaultEnvVars := []corev1.EnvVar{
		{
			Name:  "API_HOST",
			Value: "127.0.0.1",
		},
		{
			Name:  "PORT",
			Value: fmt.Sprintf("%d", evalHubAppPort),
		},
		{
			Name:  "LOG_LEVEL",
			Value: "INFO",
		},
		{
			Name:  "MAX_CONCURRENT_EVALUATIONS",
			Value: "10",
		},
		{
			Name:  "DEFAULT_TIMEOUT_MINUTES",
			Value: "60",
		},
		{
			Name:  "MAX_RETRY_ATTEMPTS",
			Value: "3",
		},
		{
			Name:  "EVAL_HUB_CONFIG_DIR",
			Value: configDirPath,
		},
		{
			Name:  "SERVICE_URL",
			Value: fmt.Sprintf("https://%s.%s.svc.cluster.local:%d", instance.Name, instance.Namespace, servicePort),
		},
		{
			Name:  "EVALHUB_INSTANCE_NAME",
			Value: instance.Name,
		},
		{
			Name: "EVALHUB_HARDWARE_PROFILES_NAMESPACE",
			// Applications namespace (APPLICATIONS_NAMESPACE): opendatahub on ODH,
			// redhat-ods-applications on RHOAI. Same source as r.Namespace.
			Value: r.Namespace,
		},
		{
			Name:  "MLFLOW_CA_CERT_PATH",
			Value: mlflowCABundleMountPath + "/" + mlflowCABundleFile,
		},
		{
			Name:  "MLFLOW_WORKSPACE",
			Value: instance.Namespace,
		},
		{
			Name:  "MLFLOW_TOKEN_PATH",
			Value: mlflowTokenMountPath + "/" + mlflowTokenFile,
		},
		{
			Name:  "METRICS_PORT",
			Value: fmt.Sprintf("%d", metricsPort),
		},
		{
			Name:  "METRICS_HOST",
			Value: "0.0.0.0",
		},
	}

	if image := strings.TrimSpace(operatorConfig[configMapPostProcessorImageKey]); image != "" {
		defaultEnvVars = append(defaultEnvVars, corev1.EnvVar{Name: postProcessorImageEnv, Value: image})
	}

	// Merge environment variables with CR values taking precedence.
	// API_HOST and PORT are fixed for the loopback HTTP listener; TLS is terminated by kube-rbac-proxy only.
	// METRICS_PORT and METRICS_HOST are fixed for the dedicated Prometheus metrics server.
	// EVALHUB_HARDWARE_PROFILES_NAMESPACE is fixed to the applications namespace (r.Namespace).
	if mode, err := guardrailDeploymentMode(); err == nil && mode == guardrailDevBypass {
		defaultEnvVars = append(defaultEnvVars, corev1.EnvVar{Name: devDeploymentEnv, Value: "true"})
	}
	defaultEnvVars = append(defaultEnvVars, managedHTTPEnv("TLS_CERT_FILE", "TLS_KEY_FILE")...)
	env := mergeEnvVars(defaultEnvVars, instance.Spec.Env, "EVAL_HUB_CONFIG_DIR", "API_HOST", "PORT", "TLS_CERT_FILE", "TLS_KEY_FILE", "METRICS_PORT", "METRICS_HOST", "EVALHUB_HARDWARE_PROFILES_NAMESPACE")

	// Build volume mounts for the evalhub container
	volumeMounts := []corev1.VolumeMount{
		{
			Name:      "evalhub-config",
			MountPath: configDirPath,
			ReadOnly:  true,
		},
		{
			Name:      serviceCAVolumeName,
			MountPath: serviceCAMountPath,
			ReadOnly:  true,
		},
		{
			Name:      mlflowCABundleVolumeName,
			MountPath: mlflowCABundleMountPath,
			ReadOnly:  true,
		},
		{
			Name:      mlflowTokenVolumeName,
			MountPath: mlflowTokenMountPath,
			ReadOnly:  true,
		},
	}
	if len(providerCMNames) > 0 {
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      providersVolumeName,
			MountPath: providersMountPath,
			ReadOnly:  true,
		})
	}
	if len(collectionCMNames) > 0 {
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      collectionsVolumeName,
			MountPath: collectionsMountPath,
			ReadOnly:  true,
		})
	}
	if len(tenantProviderCMNames) > 0 {
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      providersTenantVolumeName,
			MountPath: providersTenantMountPath,
			ReadOnly:  true,
		})
	}
	if len(tenantCollectionCMNames) > 0 {
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      collectionsTenantVolumeName,
			MountPath: collectionsTenantMountPath,
			ReadOnly:  true,
		})
	}
	if instance.Spec.IsPostgreSQL() {
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      dbSecretVolumeName,
			MountPath: dbSecretMountPath,
			ReadOnly:  true,
		})
	}
	// Container definition
	container := corev1.Container{
		Name:            containerName,
		Image:           evalHubImage,
		ImagePullPolicy: corev1.PullAlways,
		Ports: []corev1.ContainerPort{
			{
				Name:          "evalhub",
				ContainerPort: evalHubAppPort,
				Protocol:      corev1.ProtocolTCP,
			},
			{
				Name:          "metrics",
				ContainerPort: metricsPort,
				Protocol:      corev1.ProtocolTCP,
			},
		},
		Env:             env,
		Resources:       settings.EvalHubResources,
		SecurityContext: defaultSecurityContext,
		VolumeMounts:    volumeMounts,
		StartupProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				HTTPGet: &corev1.HTTPGetAction{
					Path:   evalHubInternalHealthPath,
					Port:   intstr.FromInt(servicePort),
					Scheme: corev1.URISchemeHTTPS,
				},
			},
			PeriodSeconds:    10,
			TimeoutSeconds:   5,
			FailureThreshold: 30,
		},
		ReadinessProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				HTTPGet: &corev1.HTTPGetAction{
					Path:   evalHubInternalHealthPath,
					Port:   intstr.FromInt(servicePort),
					Scheme: corev1.URISchemeHTTPS,
				},
			},
			PeriodSeconds:    10,
			TimeoutSeconds:   5,
			FailureThreshold: 3,
		},
	}

	upstreamURL := fmt.Sprintf("http://127.0.0.1:%d/", evalHubAppPort)

	kubeRBACProxyContainer := corev1.Container{
		Name:            kubeRBACProxyContainerName,
		Image:           kubeRBACProxyImage,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Args: append([]string{
			"--secure-listen-address=0.0.0.0:" + fmt.Sprintf("%d", servicePort),
			"--upstream=" + upstreamURL,
			"--config-file=" + kubeRBACProxyConfigMountPath,
			"--tls-cert-file=" + tlsSecretMountPath + "/" + tlsCertFile,
			"--tls-private-key-file=" + tlsSecretMountPath + "/" + tlsKeyFile,
			"--proxy-endpoints-port=" + fmt.Sprintf("%d", kubeRBACProxyHealthPort),
			"--ignore-paths=" + evalHubInternalHealthPath,
			"--auth-header-fields-enabled",
			"--auth-header-user-field-name=X-User",
			"--v=0",
		}, pkgtls.CurrentProxyTLSArguments().Args...),
		Ports: []corev1.ContainerPort{
			{
				Name:          "https",
				ContainerPort: servicePort,
				Protocol:      corev1.ProtocolTCP,
			},
			{
				Name:          "proxy-healthz",
				ContainerPort: kubeRBACProxyHealthPort,
				Protocol:      corev1.ProtocolTCP,
			},
		},
		Resources:       settings.KubeRBACProxyResources,
		SecurityContext: defaultSecurityContext,
		VolumeMounts: []corev1.VolumeMount{
			{
				Name:      "evalhub-config",
				MountPath: kubeRBACProxyConfigMountPath,
				SubPath:   evalHubAuthConfigMapKey,
				ReadOnly:  true,
			},
			{
				Name:      instance.Name + "-tls",
				MountPath: tlsSecretMountPath,
				ReadOnly:  true,
			},
			{
				Name:      serviceCAVolumeName,
				MountPath: kubeRBACProxyUpstreamCAMountPath,
				ReadOnly:  true,
			},
		},
		LivenessProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				HTTPGet: &corev1.HTTPGetAction{
					Path:   kubeRBACProxyHealthPath,
					Port:   intstr.FromInt(kubeRBACProxyHealthPort),
					Scheme: corev1.URISchemeHTTPS,
				},
			},
			InitialDelaySeconds: 30,
			PeriodSeconds:       10,
			TimeoutSeconds:      5,
			FailureThreshold:    3,
		},
	}

	// Build volumes list
	volumes := []corev1.Volume{
		{
			Name: "evalhub-config",
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: evalHubConfigMapName(instance),
					},
				},
			},
		},
		{
			Name: instance.Name + "-tls",
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: instance.Name + "-tls",
				},
			},
		},
		{
			Name: serviceCAVolumeName,
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: instance.Name + "-service-ca",
					},
				},
			},
		},
		{
			Name: mlflowCABundleVolumeName,
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: instance.Name + mlflowCABundleCMSuffix,
					},
				},
			},
		},
		{
			Name: mlflowTokenVolumeName,
			VolumeSource: corev1.VolumeSource{
				Projected: &corev1.ProjectedVolumeSource{
					Sources: []corev1.VolumeProjection{
						{
							ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
								Path:              mlflowTokenFile,
								ExpirationSeconds: func() *int64 { e := int64(mlflowTokenExpiration); return &e }(),
							},
						},
					},
				},
			},
		},
	}
	if len(providerCMNames) > 0 {
		volumes = append(volumes, corev1.Volume{
			Name: providersVolumeName,
			VolumeSource: corev1.VolumeSource{
				Projected: &corev1.ProjectedVolumeSource{
					Sources: providerVolumeProjections(providerCMNames),
				},
			},
		})
	}
	if len(collectionCMNames) > 0 {
		volumes = append(volumes, corev1.Volume{
			Name: collectionsVolumeName,
			VolumeSource: corev1.VolumeSource{
				Projected: &corev1.ProjectedVolumeSource{
					Sources: collectionVolumeProjections(collectionCMNames),
				},
			},
		})
	}
	if len(tenantProviderCMNames) > 0 {
		volumes = append(volumes, corev1.Volume{
			Name: providersTenantVolumeName,
			VolumeSource: corev1.VolumeSource{
				Projected: &corev1.ProjectedVolumeSource{
					Sources: providerVolumeProjections(tenantProviderCMNames),
				},
			},
		})
	}
	if len(tenantCollectionCMNames) > 0 {
		volumes = append(volumes, corev1.Volume{
			Name: collectionsTenantVolumeName,
			VolumeSource: corev1.VolumeSource{
				Projected: &corev1.ProjectedVolumeSource{
					Sources: collectionVolumeProjections(tenantCollectionCMNames),
				},
			},
		})
	}
	if instance.Spec.IsPostgreSQL() {
		volumes = append(volumes, corev1.Volume{
			Name: dbSecretVolumeName,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: instance.Spec.Database.Secret,
					Items: []corev1.KeyToPath{
						{Key: dbSecretKey, Path: dbSecretKey},
					},
					DefaultMode: func() *int32 { i := int32(420); return &i }(),
				},
			},
		})
	}
	// Pod template with EvalHub + kube-rbac-proxy and required volumes
	// Hash auth.yaml so authorization changes trigger a rollout and existing proxy pods use the new policy.
	authConfigHash := fmt.Sprintf("%x", sha256.Sum256([]byte(generateAuthConfigData())))
	configDataHash := evalHubConfigDataHash(configData)
	podTemplate := corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{
			Labels: labels,
			Annotations: map[string]string{
				evalHubAuthConfigHashAnnotation: authConfigHash,
				evalHubConfigHashAnnotation:     configDataHash,
			},
		},
		Spec: corev1.PodSpec{
			ServiceAccountName: generateServiceAccountName(instance),
			Containers:         []corev1.Container{container, kubeRBACProxyContainer},
			SecurityContext:    defaultPodSecurityContext,
			RestartPolicy:      corev1.RestartPolicyAlways,
			Volumes:            volumes,
		},
	}

	// Deployment spec
	replicas := instance.Spec.GetReplicas()
	return appsv1.DeploymentSpec{
		Replicas: &replicas,
		Selector: &metav1.LabelSelector{
			MatchLabels: labels,
		},
		Template: podTemplate,
		Strategy: appsv1.DeploymentStrategy{
			Type: appsv1.RollingUpdateDeploymentStrategyType,
			RollingUpdate: &appsv1.RollingUpdateDeployment{
				MaxUnavailable: &intstr.IntOrString{
					Type:   intstr.String,
					StrVal: "25%",
				},
				MaxSurge: &intstr.IntOrString{
					Type:   intstr.String,
					StrVal: "25%",
				},
			},
		},
	}, nil
}

// mergeEnvVars merges default environment variables with CR-specified ones,
// with CR values taking precedence over defaults when names conflict.
// protectedKeys names are never taken from overrides — defaults always win for those keys.
func mergeEnvVars(defaults, overrides []corev1.EnvVar, protectedKeys ...string) []corev1.EnvVar {
	protected := make(map[string]struct{}, len(protectedKeys))
	for _, k := range protectedKeys {
		protected[k] = struct{}{}
	}

	// Build map of environment variables starting with defaults
	envMap := make(map[string]corev1.EnvVar)
	for _, env := range defaults {
		envMap[env.Name] = env
	}

	// Overlay CR-specified values (they win over defaults)
	for _, env := range overrides {
		if _, locked := protected[env.Name]; locked {
			continue
		}
		envMap[env.Name] = env
	}

	// Reconstruct slice preserving order: CR values first, then remaining defaults
	var result []corev1.EnvVar

	// Add CR values in their original order
	crNames := make(map[string]bool)
	for _, env := range overrides {
		result = append(result, envMap[env.Name])
		crNames[env.Name] = true
	}

	// Add remaining defaults that weren't overridden
	for _, env := range defaults {
		if !crNames[env.Name] {
			result = append(result, envMap[env.Name])
		}
	}

	return result
}
