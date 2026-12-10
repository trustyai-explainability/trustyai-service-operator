package evalhub

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"

	evalhubv1 "github.com/trustyai-explainability/trustyai-service-operator/api/evalhub/v1"
	nemov1 "github.com/trustyai-explainability/trustyai-service-operator/api/nemo_guardrails/v1alpha1"
	"github.com/trustyai-explainability/trustyai-service-operator/controllers/constants"
	"github.com/trustyai-explainability/trustyai-service-operator/controllers/images"
	nemo "github.com/trustyai-explainability/trustyai-service-operator/controllers/nemo_guardrails"
	"github.com/trustyai-explainability/trustyai-service-operator/controllers/utils"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/yaml"
)

const (
	guardrailPolicyEnv          = "EVALHUB_GENERATION_GUARDRAILS_POLICY_CONFIGMAP"
	guardrailModeEnv            = "EVALHUB_GENERATION_GUARDRAILS_MODE"
	devDeploymentEnv            = "EVALHUB_DEV_DEPLOYMENT"
	guardrailDevBypass          = "dev_bypass"
	guardrailRequired           = "required"
	guardrailContractAnnotation = "trustyai.opendatahub.io/evalhub-generation-guardrails-contract"
	guardrailCABundleKey        = "ca-bundle.crt"
	servingCAKey                = "service-ca.crt"

	// The NeMo CRD bounds the peer list and each selector's values.
	maxGuardrailIngressPeers      = 32
	maxGuardrailNamespacesPerPeer = 32

	// GenerationGuardrailsReady reasons. An unset policy name is the normal
	// default-installation state, so it gets its own reason and is distinct from
	// a policy that is configured but missing or not yet ready.
	guardrailsConfiguredReason           = "GuardrailsConfigured"
	guardrailsNotConfiguredReason        = "GuardrailsNotConfigured"
	guardrailsPolicyNotFoundReason       = "GuardrailsPolicyNotFound"
	guardrailsUnavailableReason          = "GuardrailsUnavailable"
	guardrailsConfigurationInvalidReason = "GuardrailsConfigurationInvalid"
)

type generationGuardrailsConfig struct {
	Mode        string           `json:"mode"`
	Endpoint    string           `json:"endpoint,omitempty"`
	CAConfigMap string           `json:"ca_config_map,omitempty"`
	Policy      *guardrailPolicy `json:"policy,omitempty"`
}

type guardrailPolicy struct {
	Version string          `json:"version"`
	Input   guardrailInput  `json:"input"`
	Output  guardrailOutput `json:"output"`
}

type guardrailInput struct {
	Language        string `json:"language"`
	PromptInjection string `json:"prompt_injection"`
	Exfiltration    string `json:"exfiltration"`
	TopicRelevance  string `json:"topic_relevance"`
}

type guardrailOutput struct {
	ContentSafety string `json:"content_safety"`
	SensitiveData string `json:"sensitive_data"`
}

var imageDigestSuffix = regexp.MustCompile(`@sha256:[a-f0-9]{64}$`)

func guardrailDeploymentMode() (string, error) {
	switch mode := os.Getenv(guardrailModeEnv); mode {
	case "", guardrailRequired:
		return guardrailRequired, nil
	case guardrailDevBypass:
		if os.Getenv(devDeploymentEnv) == "true" {
			return mode, nil
		}
	}
	return "", fmt.Errorf("generation guardrails require required mode or an explicitly designated development deployment")
}

// readGuardrailPolicy validates the release contract without interpreting the NeMo actions.
// The release policy and its detector artifacts are supplied by the Safety team in the
// operator namespace. The immutable ConfigMap name identifies a single policy revision.
func readGuardrailPolicy(cm *corev1.ConfigMap, image string) (*guardrailPolicy, error) {
	var release struct {
		Image     string            `json:"image"`
		Policy    guardrailPolicy   `json:"policy"`
		Detectors map[string]string `json:"detectors"`
	}
	if !ptr.Deref(cm.Immutable, false) || json.Unmarshal([]byte(cm.Annotations[guardrailContractAnnotation]), &release) != nil {
		return nil, fmt.Errorf("guardrail policy requires an immutable ConfigMap with a release contract")
	}
	if release.Image != image || !imageDigestSuffix.MatchString(image) {
		return nil, fmt.Errorf("the resolved NeMo image must match the policy release digest")
	}
	var spec struct {
		ColangVersion string `json:"colang_version"`
		Rails         struct {
			Input struct {
				Flows []string `json:"flows"`
			} `json:"input"`
			Output struct {
				Flows []string `json:"flows"`
			} `json:"output"`
		} `json:"rails"`
	}
	if err := yaml.Unmarshal([]byte(cm.Data["config.yaml"]), &spec); err != nil || (spec.ColangVersion != "" && spec.ColangVersion != "1.0") {
		return nil, fmt.Errorf("guardrail policy requires a valid Colang 1.0 config.yaml")
	}
	p := release.Policy
	input := []string{p.Input.Language, p.Input.PromptInjection, p.Input.Exfiltration, p.Input.TopicRelevance}
	output := []string{p.Output.ContentSafety, p.Output.SensitiveData}
	seen := make(map[string]bool, len(input)+len(output))
	if !validGuardrailIdentifier(p.Version) || len(spec.Rails.Input.Flows) != len(input) || len(spec.Rails.Output.Flows) != len(output) {
		return nil, fmt.Errorf("guardrail policy requires a version and all six required flows")
	}
	for _, group := range []struct{ configured, required []string }{{spec.Rails.Input.Flows, input}, {spec.Rails.Output.Flows, output}} {
		for _, name := range group.required {
			if !validGuardrailIdentifier(name) || seen[name] || !containsGuardrailFlow(group.configured, name) || !validGuardrailIdentifier(release.Detectors[name]) {
				return nil, fmt.Errorf("guardrail policy requires distinct flow names and detector revision identifiers for every flow")
			}
			seen[name] = true
		}
	}
	return &p, nil
}

func validGuardrailIdentifier(value string) bool {
	return value != "" && len(value) <= 160 && strings.TrimSpace(value) == value && !strings.ContainsAny(value, "\r\n\t\x00")
}

func containsGuardrailFlow(flows []string, name string) bool {
	for _, flow := range flows {
		if flow == name {
			return true
		}
	}
	return false
}

func generationGuardrailName(instance *evalhubv1.EvalHub) string {
	// Include the UID so a recreated EvalHub cannot inherit an earlier trust binding.
	key := sha256.Sum256([]byte(instance.Namespace + "/" + instance.Name + "/" + string(instance.UID)))
	return fmt.Sprintf("evalhub-checks-%x", key[:8])
}

func (r *EvalHubReconciler) generationGuardrailNamespaces(ctx context.Context, instance *evalhubv1.EvalHub) ([]string, error) {
	names := []string{instance.Namespace}
	if os.Getenv("EVALHUB_FVT_INSTANCE") != "" {
		return names, nil
	}
	if instance.Spec.IsMultiTenancy() {
		var namespaces corev1.NamespaceList
		if err := r.List(ctx, &namespaces, client.HasLabels{tenantLabel}); err != nil {
			return nil, err
		}
		for _, namespace := range namespaces.Items {
			if namespace.Name != instance.Namespace && namespace.DeletionTimestamp == nil {
				names = append(names, namespace.Name)
			}
		}
	}
	sort.Strings(names)
	return names, nil
}

func generationGuardrailIngress(instance *evalhubv1.EvalHub, namespaces []string) ([]nemov1.NemoIngressPeer, error) {
	const maxNamespaces = maxGuardrailIngressPeers * maxGuardrailNamespacesPerPeer
	if len(namespaces) > maxNamespaces {
		return nil, fmt.Errorf("generation guardrails support at most %d namespaces including the EvalHub namespace, got %d", maxNamespaces, len(namespaces))
	}
	var peers []nemov1.NemoIngressPeer
	for names := range slices.Chunk(namespaces, maxGuardrailNamespacesPerPeer) {
		peers = append(peers, nemov1.NemoIngressPeer{
			NamespaceSelector: nemov1.NemoLabelSelector{MatchExpressions: []nemov1.NemoLabelSelectorRequirement{{
				Key: "kubernetes.io/metadata.name", Operator: metav1.LabelSelectorOpIn, Values: names,
			}}},
			PodSelector: nemov1.NemoLabelSelector{MatchLabels: map[string]string{
				"app": "evalhub", "component": "evaluation-job", "provider_id": "evalhub-collection-generation",
				"evalhub_instance_name": instance.Name, "evalhub_instance_namespace": instance.Namespace,
			}},
			Listeners: []nemov1.NemoListener{nemov1.NemoListenerPublic},
		})
	}
	return peers, nil
}

// reconcileGenerationGuardrails keeps generation disabled until its operator-owned
// policy, service, and CA are ready. Existing evaluation workloads can continue.
// It records the GenerationGuardrailsReady condition for every outcome so an
// unconfigured install is distinguishable from a broken or pending one.
func (r *EvalHubReconciler) reconcileGenerationGuardrails(ctx context.Context, instance *evalhubv1.EvalHub) (config *generationGuardrailsConfig, err error) {
	reason := guardrailsUnavailableReason
	message := "Collection generation guardrails are configured but not ready; new generation requests are unavailable"
	defer func() {
		applyGenerationGuardrailsStatus(instance, config, err, reason, message)
	}()

	mode, err := guardrailDeploymentMode()
	if err != nil {
		return nil, err
	}
	policyName := os.Getenv(guardrailPolicyEnv)
	if mode == guardrailDevBypass || policyName == "" {
		if err := r.cleanupGenerationGuardrails(ctx, instance); err != nil {
			return nil, err
		}
		if mode == guardrailDevBypass {
			return &generationGuardrailsConfig{Mode: mode}, nil
		}
		reason = guardrailsNotConfiguredReason
		message = "No collection generation guardrail policy is configured; new generation requests are unavailable"
		return nil, nil
	}
	if len(validation.IsDNS1123Subdomain(policyName)) != 0 || r.Namespace == "" {
		return nil, fmt.Errorf("invalid operator guardrail policy reference")
	}
	supported, supportErr := r.isNemoGuardrailsSupported()
	if supportErr != nil {
		return nil, supportErr
	}
	if !supported {
		// The NemoGuardrails CRD is not served by this build (an EvalHub-only
		// installation). Revoke anything left by an earlier installation and
		// report the guardrails as unavailable instead of failing every reconcile
		// on a no-match operand error.
		reason = guardrailsUnavailableReason
		message = "The NemoGuardrails API is not installed; collection generation guardrails are unavailable"
		return nil, r.cleanupGenerationGuardrails(ctx, instance)
	}
	policyCM := &corev1.ConfigMap{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: r.Namespace, Name: policyName}, policyCM); err != nil {
		if apierrors.IsNotFound(err) {
			reason = guardrailsPolicyNotFoundReason
			message = fmt.Sprintf("Configured collection generation guardrail policy %q was not found; new generation requests are unavailable", policyName)
			return nil, r.cleanupGenerationGuardrails(ctx, instance)
		}
		return nil, err
	}
	image, err := images.ResolveImage(ctx, r.Client, images.NemoGuardrailsImageKey, constants.ConfigMap, r.Namespace, "")
	if err != nil {
		return nil, errors.Join(err, r.cleanupGenerationGuardrails(ctx, instance))
	}
	policy, err := readGuardrailPolicy(policyCM, image)
	if err != nil {
		return nil, errors.Join(err, r.cleanupGenerationGuardrails(ctx, instance))
	}
	name := generationGuardrailName(instance)
	policyRevision := generationGuardrailPolicyRevision(policyCM)
	namespaces, namespacesErr := r.generationGuardrailNamespaces(ctx, instance)
	var peers []nemov1.NemoIngressPeer
	var ingressErr error
	if namespacesErr == nil {
		peers, ingressErr = generationGuardrailIngress(instance, namespaces)
	}
	// If the namespace set cannot be computed or exceeds the operand capacity,
	// fall back to the instance namespace so stale tenant ingress and RBAC are
	// revoked before the failure is reported. The reconcile still returns the
	// error so the EvalHub reports the generation guardrails as unavailable.
	assemblyErr := errors.Join(namespacesErr, ingressErr)
	if assemblyErr != nil {
		namespaces = []string{instance.Namespace}
		peers, _ = generationGuardrailIngress(instance, namespaces)
	}
	desired := nemov1.NemoGuardrailsSpec{
		// Match the CRD's defaults so an unchanged operand needs no patch.
		Replicas:      ptr.To[int32](1),
		ExposeRoute:   ptr.To(false),
		NemoConfigs:   []nemov1.NemoConfig{{Name: "evalhub-generation", ConfigMaps: []string{policyName}, Default: true}},
		NetworkPolicy: &nemov1.NemoNetworkPolicy{AdditionalIngress: peers},
	}
	operand := &nemov1.NemoGuardrails{ObjectMeta: metav1.ObjectMeta{Namespace: r.Namespace, Name: name}}
	publicationChanged := true
	_, err = controllerutil.CreateOrPatch(ctx, r.Client, operand, func() error {
		if err := r.ownGuardrailResource(instance, operand); err != nil {
			return err
		}
		// A tenant namespace add/remove only updates the ingress peers, which do
		// not change the published endpoint, CA, or policy. Withdrawing the
		// guardrail config for that would roll the EvalHub API twice per tenant
		// change, so only a change elsewhere (or creation) counts.
		if operand.ResourceVersion != "" {
			publicationChanged = !guardrailOperandPublicationConverged(operand, desired, policyRevision)
		}
		if operand.Annotations == nil {
			operand.Annotations = map[string]string{}
		}
		operand.Annotations[constants.AuthAnnotationKey] = "true"
		operand.Annotations[nemo.GenerationChecksAnnotation] = "true"
		operand.Annotations[nemo.GenerationChecksPolicyAnnotation] = policyRevision
		operand.Spec = desired
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := r.reconcileGenerationGuardrailAccess(ctx, instance, name, namespaces); err != nil {
		return nil, err
	}
	if assemblyErr != nil {
		return nil, assemblyErr
	}
	source := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: r.Namespace, Name: name + "-serving-ca"}}
	if _, err := controllerutil.CreateOrPatch(ctx, r.Client, source, func() error {
		if err := r.ownGuardrailResource(instance, source); err != nil {
			return err
		}
		source.Annotations["service.beta.openshift.io/inject-cabundle"] = "true"
		return nil
	}); err != nil {
		return nil, err
	}
	bundle := source.Data[servingCAKey]
	if publicationChanged || operand.Status.Phase != utils.PhaseReady || !x509.NewCertPool().AppendCertsFromPEM([]byte(bundle)) {
		return nil, nil
	}
	ready, err := r.generationGuardrailWorkloadReady(ctx, operand, policyRevision, image)
	if err != nil || !ready {
		return nil, err
	}
	caName := name + "-ca"
	for _, ns := range namespaces {
		ca := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: caName}}
		if _, err := controllerutil.CreateOrPatch(ctx, r.Client, ca, func() error {
			if err := r.ownGuardrailResource(instance, ca); err != nil {
				return err
			}
			ca.Data = map[string]string{guardrailCABundleKey: bundle}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return &generationGuardrailsConfig{
		Mode: mode, Endpoint: nemo.GenerationChecksEndpoint(name, r.Namespace), CAConfigMap: caName, Policy: policy,
	}, r.pruneGuardrailBundles(ctx, instance, namespaces)
}

// guardrailOperandPublicationConverged reports whether the operand already
// matches every publication-relevant field. The tenant ingress peers are
// excluded because they only authorize namespaces and do not change the
// published endpoint, CA, or policy.
func guardrailOperandPublicationConverged(existing *nemov1.NemoGuardrails, desired nemov1.NemoGuardrailsSpec, policyRevision string) bool {
	annotations := existing.Annotations
	if annotations[constants.AuthAnnotationKey] != "true" ||
		annotations[nemo.GenerationChecksAnnotation] != "true" ||
		annotations[nemo.GenerationChecksPolicyAnnotation] != policyRevision {
		return false
	}
	existingSpec := existing.Spec.DeepCopy()
	desiredSpec := desired.DeepCopy()
	existingSpec.NetworkPolicy = nil
	desiredSpec.NetworkPolicy = nil
	return apiequality.Semantic.DeepEqual(*existingSpec, *desiredSpec)
}

// applyGenerationGuardrailsStatus records the collection-generation guardrail
// state on the instance. reason and message select the False reason reported
// when the guardrails are not published.
func applyGenerationGuardrailsStatus(instance *evalhubv1.EvalHub, guardrails *generationGuardrailsConfig, guardrailErr error, reason, message string) {
	switch {
	case guardrailErr != nil:
		instance.SetStatus("GenerationGuardrailsReady", guardrailsConfigurationInvalidReason, guardrailErr.Error(), corev1.ConditionFalse)
	case guardrails != nil:
		instance.SetStatus("GenerationGuardrailsReady", guardrailsConfiguredReason, "Collection generation guardrail settings are ready", corev1.ConditionTrue)
	default:
		instance.SetStatus("GenerationGuardrailsReady", reason, message, corev1.ConditionFalse)
	}
}

func generationGuardrailPolicyRevision(policy *corev1.ConfigMap) string {
	// ConfigMap immutability protects data. Include the contract annotation so
	// a metadata change also requires a Deployment rollout before publishing.
	digest := sha256.Sum256([]byte(string(policy.UID) + "\x00" + policy.Annotations[guardrailContractAnnotation]))
	return fmt.Sprintf("%x", digest[:])
}

func (r *EvalHubReconciler) generationGuardrailWorkloadReady(ctx context.Context, operand *nemov1.NemoGuardrails, policyRevision, image string) (bool, error) {
	key := client.ObjectKeyFromObject(operand)
	deployment := &appsv1.Deployment{}
	if err := r.Get(ctx, key, deployment); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	replicas := ptr.Deref(deployment.Spec.Replicas, 1)
	if !utils.IsOwnedBy(deployment, operand) || deployment.Spec.Template.Annotations[nemo.GenerationChecksPolicyAnnotation] != policyRevision ||
		replicas < 1 || deployment.Status.ObservedGeneration != deployment.Generation || deployment.Status.AvailableReplicas < replicas ||
		deployment.Status.UpdatedReplicas < replicas || deployment.Status.Replicas != deployment.Status.UpdatedReplicas ||
		!guardrailDeploymentUsesImage(deployment, image) {
		return false, nil
	}
	service := &corev1.Service{}
	if err := r.Get(ctx, key, service); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if !nemo.GenerationChecksServiceReady(service, operand) {
		return false, nil
	}
	return true, nil
}

func guardrailDeploymentUsesImage(deployment *appsv1.Deployment, image string) bool {
	for _, container := range deployment.Spec.Template.Spec.Containers {
		if container.Name == "nemo-guardrails" {
			return container.Image == image
		}
	}
	return false
}

func (r *EvalHubReconciler) ownGuardrailResource(instance *evalhubv1.EvalHub, resource client.Object) error {
	if resource.GetResourceVersion() != "" && !utils.IsOwnedBy(resource, instance) {
		return fmt.Errorf("guardrail resource %s is owned by another controller", client.ObjectKeyFromObject(resource))
	}
	if resource.GetAnnotations() == nil {
		resource.SetAnnotations(map[string]string{})
	}
	return utils.SetOwnerReference(instance, resource, r.Scheme)
}

func (r *EvalHubReconciler) reconcileGenerationGuardrailAccess(ctx context.Context, instance *evalhubv1.EvalHub, name string, namespaces []string) error {
	role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: r.Namespace, Name: name}}
	if _, err := controllerutil.CreateOrPatch(ctx, r.Client, role, func() error {
		if err := r.ownGuardrailResource(instance, role); err != nil {
			return err
		}
		role.Rules = []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"services"}, ResourceNames: []string{name}, Verbs: []string{"get"}}}
		return nil
	}); err != nil {
		return err
	}
	binding := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: r.Namespace, Name: name}}
	_, err := controllerutil.CreateOrPatch(ctx, r.Client, binding, func() error {
		if err := r.ownGuardrailResource(instance, binding); err != nil {
			return err
		}
		binding.RoleRef = rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name}
		binding.Subjects = nil
		for _, namespace := range namespaces {
			binding.Subjects = append(binding.Subjects, rbacv1.Subject{Kind: "ServiceAccount", Name: generateJobsServiceAccountName(instance), Namespace: namespace})
		}
		return nil
	})
	return err
}

func (r *EvalHubReconciler) pruneGuardrailBundles(ctx context.Context, instance *evalhubv1.EvalHub, keep []string) error {
	var bundles corev1.ConfigMapList
	if err := r.List(ctx, &bundles, client.MatchingLabels{utils.OwnerUIDLabel: string(instance.UID)}); err != nil {
		return err
	}
	for i := range bundles.Items {
		bundle := &bundles.Items[i]
		if bundle.Name == generationGuardrailName(instance)+"-ca" && utils.IsOwnedBy(bundle, instance) && !containsGuardrailFlow(keep, bundle.Namespace) {
			if err := client.IgnoreNotFound(r.Delete(ctx, bundle, client.Preconditions{UID: &bundle.UID})); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *EvalHubReconciler) cleanupGenerationGuardrails(ctx context.Context, instance *evalhubv1.EvalHub) error {
	if r.Namespace == "" {
		return nil
	}
	name := generationGuardrailName(instance)
	// Revoke access before deleting the operand. No other instance's resources
	// can be deleted if a same-named object was recreated concurrently.
	provisioned := false
	for _, item := range []struct {
		object client.Object
		name   string
	}{
		{&rbacv1.RoleBinding{}, name}, {&rbacv1.Role{}, name}, {&nemov1.NemoGuardrails{}, name},
	} {
		if err := r.Get(ctx, client.ObjectKey{Namespace: r.Namespace, Name: item.name}, item.object); err != nil {
			if apierrors.IsNotFound(err) || (meta.IsNoMatchError(err) || runtime.IsNotRegisteredError(err)) {
				continue
			}
			return err
		}
		if utils.IsOwnedBy(item.object, instance) {
			provisioned = true
			uid := item.object.GetUID()
			if err := client.IgnoreNotFound(r.Delete(ctx, item.object, client.Preconditions{UID: &uid})); err != nil {
				return err
			}
		}
	}
	// The serving-CA ConfigMap is created before any tenant CA bundle, so it is a
	// reliable marker that pruning may still be required. Delete it only after a
	// successful prune; if the prune fails, retaining the marker makes the cleanup
	// retryable and keeps the EvalHub finalizer in place until the bundles are gone.
	source := &corev1.ConfigMap{}
	sourceOwned := false
	if err := r.Get(ctx, client.ObjectKey{Namespace: r.Namespace, Name: name + "-serving-ca"}, source); err != nil {
		if !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) && !runtime.IsNotRegisteredError(err) {
			return err
		}
	} else if utils.IsOwnedBy(source, instance) {
		sourceOwned = true
		provisioned = true
	}
	if !provisioned {
		// No operand, RBAC, or serving CA was ever provisioned, so no tenant CA
		// bundles can exist. Skipping the cluster-wide ConfigMap list keeps the
		// disabled path from issuing an uncached list on every reconcile.
		return nil
	}
	if err := r.pruneGuardrailBundles(ctx, instance, nil); err != nil {
		// Keep the serving-CA marker so the next reconcile retries the prune.
		return err
	}
	if sourceOwned {
		uid := source.UID
		if err := client.IgnoreNotFound(r.Delete(ctx, source, client.Preconditions{UID: &uid})); err != nil {
			return err
		}
	}
	return nil
}
