package evalhub

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	evalhubv1 "github.com/trustyai-explainability/trustyai-service-operator/api/evalhub/v1"
	nemov1 "github.com/trustyai-explainability/trustyai-service-operator/api/nemo_guardrails/v1alpha1"
	"github.com/trustyai-explainability/trustyai-service-operator/controllers/images"
	nemo "github.com/trustyai-explainability/trustyai-service-operator/controllers/nemo_guardrails"
	"github.com/trustyai-explainability/trustyai-service-operator/controllers/utils"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const guardrailTestNamespace = "applications"

func testGuardrailPolicy(t interface {
	Helper()
	Fatal(...any)
}, image string) *corev1.ConfigMap {
	t.Helper()
	contract, err := json.Marshal(map[string]any{
		"image": image,
		"policy": guardrailPolicy{Version: "test-v1",
			Input:  guardrailInput{Language: "english", PromptInjection: "injection", Exfiltration: "exfiltration", TopicRelevance: "topic"},
			Output: guardrailOutput{ContentSafety: "safe output", SensitiveData: "sensitive output"}},
		"detectors": map[string]string{"english": "test-revision", "injection": "test-revision", "exfiltration": "test-revision", "topic": "test-revision", "safe output": "test-revision", "sensitive output": "test-revision"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: guardrailTestNamespace, Name: "test-policy", UID: "test-policy-uid",
			Annotations: map[string]string{guardrailContractAnnotation: string(contract)}},
		Immutable: ptr.To(true),
		Data:      map[string]string{"config.yaml": "rails:\n  input:\n    flows: [english, injection, exfiltration, topic]\n  output:\n    flows: [safe output, sensitive output]\n"},
	}
}

func TestGuardrailPolicyAdmission(t *testing.T) {
	image := "quay.io/example/nemo@sha256:" + strings.Repeat("c", 64)
	for _, tc := range []struct {
		name   string
		mutate func(*corev1.ConfigMap)
	}{
		{"mutable configuration", func(cm *corev1.ConfigMap) { cm.Immutable = nil }},
		{"missing independent exfiltration rail", func(cm *corev1.ConfigMap) {
			cm.Data["config.yaml"] = strings.Replace(cm.Data["config.yaml"], "exfiltration", "injection", 1)
		}},
		{"Colang 2 policy", func(cm *corev1.ConfigMap) { cm.Data["config.yaml"] += "colang_version: '2.x'\n" }},
		{"malformed contract", func(cm *corev1.ConfigMap) { cm.Annotations[guardrailContractAnnotation] = "null" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cm := testGuardrailPolicy(t, image)
			tc.mutate(cm)
			if _, err := readGuardrailPolicy(cm, image); err == nil {
				t.Fatal("invalid policy was accepted")
			}
		})
	}
	if _, err := readGuardrailPolicy(testGuardrailPolicy(t, image), "quay.io/example/nemo:latest"); err == nil {
		t.Fatal("mutable release image accepted")
	}
}

func TestGuardrailDevelopmentModeRequiresOperatorDesignation(t *testing.T) {
	t.Setenv(guardrailModeEnv, guardrailDevBypass)
	t.Setenv(devDeploymentEnv, "false")
	if _, err := guardrailDeploymentMode(); err == nil {
		t.Fatal("product bypass accepted")
	}
	t.Setenv(devDeploymentEnv, "true")
	if mode, err := guardrailDeploymentMode(); err != nil || mode != guardrailDevBypass {
		t.Fatalf("development setup mode=%q err=%v", mode, err)
	}
	if err := validateGenerationEnv([]corev1.EnvVar{{Name: devDeploymentEnv, Value: "true"}}); err == nil {
		t.Fatal("EvalHub CR can designate itself as development")
	}
}

func TestGenerationGuardrailIngressBatchesNamespaces(t *testing.T) {
	instance := &evalhubv1.EvalHub{ObjectMeta: metav1.ObjectMeta{Name: "hub", Namespace: "hub-ns"}}
	namespaces := []string{instance.Namespace}
	for i := 1; i <= 1024; i++ {
		namespaces = append(namespaces, fmt.Sprintf("tenant-%04d", i))
	}
	for _, tc := range []struct {
		namespaces int
		peers      int
	}{
		{namespaces: 32, peers: 1},
		{namespaces: 33, peers: 2},
		{namespaces: 1024, peers: 32},
	} {
		t.Run(fmt.Sprint(tc.namespaces), func(t *testing.T) {
			allowed := namespaces[:tc.namespaces]
			peers, err := generationGuardrailIngress(instance, allowed)
			if err != nil || len(peers) != tc.peers {
				t.Fatalf("want %d peers, got %d: %v", tc.peers, len(peers), err)
			}
			var selected []string
			for _, peer := range peers {
				if len(peer.NamespaceSelector.MatchExpressions) != 1 {
					t.Fatalf("unexpected selector: %+v", peer.NamespaceSelector)
				}
				values := peer.NamespaceSelector.MatchExpressions[0].Values
				if len(values) > 32 {
					t.Fatalf("selector has %d values, beyond the CRD limit", len(values))
				}
				namespaceLabel := peer.NamespaceSelector.LabelSelector()
				selector, err := metav1.LabelSelectorAsSelector(&namespaceLabel)
				if err != nil || selector.Matches(labels.Set{"kubernetes.io/metadata.name": "outsider"}) {
					t.Fatalf("namespace selector is invalid or allows an unlisted namespace: %+v (%v)", namespaceLabel, err)
				}
				selected = append(selected, values...)
			}
			if !slices.Equal(allowed, selected) {
				t.Fatal("ingress selectors did not preserve the set of allowed namespaces")
			}
		})
	}
	if peers, err := generationGuardrailIngress(instance, namespaces); err == nil || peers != nil {
		t.Fatalf("namespaces above the CRD limit must be rejected: %v", err)
	}
}

func TestReconcileGenerationGuardrailsRequiresReadyPinnedWorkloadAndRevokesTenantAccess(t *testing.T) {
	ctx := t.Context()
	image := "quay.io/example/nemo@sha256:" + strings.Repeat("c", 64)
	t.Setenv(images.RelatedImageNemoGuardrailsServer, image)
	t.Setenv(guardrailPolicyEnv, "test-policy")
	t.Setenv(guardrailModeEnv, "")
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, appsv1.AddToScheme, rbacv1.AddToScheme, evalhubv1.AddToScheme, nemov1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	instance := &evalhubv1.EvalHub{ObjectMeta: metav1.ObjectMeta{Name: "hub", Namespace: "hub-ns", UID: "hub-uid"}}
	tenant := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant", Labels: map[string]string{tenantLabel: ""}}}
	outsider := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "outsider"}}
	policy := testGuardrailPolicy(t, image)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(instance, tenant, outsider, policy).
		WithStatusSubresource(&nemov1.NemoGuardrails{}, &appsv1.Deployment{}).Build()
	r := &EvalHubReconciler{Client: c, Scheme: scheme, Namespace: guardrailTestNamespace}
	if config, err := r.reconcileGenerationGuardrails(ctx, instance); config != nil || err != nil {
		t.Fatalf("unready operand should disable generation: config=%+v, err=%v", config, err)
	}
	name := generationGuardrailName(instance)
	key := client.ObjectKey{Namespace: r.Namespace, Name: name}
	operand := &nemov1.NemoGuardrails{}
	if err := c.Get(ctx, key, operand); err != nil {
		t.Fatal(err)
	}
	if ptr.Deref(operand.Spec.ExposeRoute, true) || !utils.RequiresAuth(operand) || operand.Annotations[nemo.GenerationChecksAnnotation] != "true" ||
		ptr.Deref(operand.Spec.Replicas, 0) != 1 || len(operand.Spec.NetworkPolicy.AdditionalIngress) != 1 {
		t.Fatalf("incorrect guardrail endpoint exposure: %+v", operand.Spec)
	}
	if peer := operand.Spec.NetworkPolicy.AdditionalIngress[0]; !slices.Equal(peer.Listeners, []nemov1.NemoListener{nemov1.NemoListenerPublic}) ||
		len(peer.NamespaceSelector.MatchExpressions) != 1 ||
		!slices.Equal(peer.NamespaceSelector.MatchExpressions[0].Values, []string{instance.Namespace, tenant.Name}) {
		t.Fatalf("incorrect peer for the instance and tenant: %+v", peer)
	}
	binding := &rbacv1.RoleBinding{}
	if err := c.Get(ctx, key, binding); err != nil {
		t.Fatal(err)
	}
	if len(binding.Subjects) != 2 || binding.Subjects[1].Namespace != tenant.Name || binding.Subjects[1].Name != generateJobsServiceAccountName(instance) {
		t.Fatalf("unexpected guardrail subjects: %+v", binding.Subjects)
	}
	role := &rbacv1.Role{}
	if err := c.Get(ctx, key, role); err != nil {
		t.Fatal(err)
	}
	if len(role.Rules) != 1 || len(role.Rules[0].ResourceNames) != 1 || role.Rules[0].ResourceNames[0] != name ||
		len(role.Rules[0].Verbs) != 1 || role.Rules[0].Verbs[0] != "get" {
		t.Fatalf("guardrail authorization exceeds service lookup: %+v", role.Rules)
	}

	tlsServer := httptest.NewTLSServer(http.NotFoundHandler())
	defer tlsServer.Close()
	cert, err := x509.ParseCertificate(tlsServer.Certificate().Raw)
	if err != nil {
		t.Fatal(err)
	}
	bundle := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}))
	source := &corev1.ConfigMap{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: r.Namespace, Name: name + "-serving-ca"}, source); err != nil {
		t.Fatal(err)
	}
	source.Data = map[string]string{servingCAKey: bundle}
	if err := c.Update(ctx, source); err != nil {
		t.Fatal(err)
	}
	// Mimic API-server UID assignment that the fake client omits.
	operand.UID = "nemo-operand-uid"
	if err := c.Update(ctx, operand); err != nil {
		t.Fatal(err)
	}
	operand.Status.Phase = utils.PhaseReady
	if err := c.Status().Update(ctx, operand); err != nil {
		t.Fatal(err)
	}
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: r.Namespace, Name: name, Generation: 1},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{nemo.GenerationChecksPolicyAnnotation: generationGuardrailPolicyRevision(policy)}},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "nemo-guardrails", Image: image}}},
		}}}
	if err := controllerutil.SetControllerReference(operand, deployment, scheme); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, deployment); err != nil {
		t.Fatal(err)
	}
	if config, err := r.reconcileGenerationGuardrails(ctx, instance); config != nil || err != nil {
		t.Fatalf("an old workload was accepted during rollout: config=%+v, err=%v", config, err)
	}
	deployment.Status = appsv1.DeploymentStatus{ObservedGeneration: 1, AvailableReplicas: 1, UpdatedReplicas: 1, Replicas: 1}
	if err := c.Status().Update(ctx, deployment); err != nil {
		t.Fatal(err)
	}
	if config, err := r.reconcileGenerationGuardrails(ctx, instance); config != nil || err != nil {
		t.Fatalf("a stale Ready status without a Service was accepted: %+v %v", config, err)
	}
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: r.Namespace, Name: name, Annotations: map[string]string{
			"service.beta.openshift.io/serving-cert-secret-name": name + "-tls",
		}},
		Spec: corev1.ServiceSpec{
			Type: corev1.ServiceTypeClusterIP, Selector: map[string]string{"app": name, "component": name},
			Ports: []corev1.ServicePort{{Port: 80, TargetPort: intstr.FromInt32(8000), Protocol: corev1.ProtocolTCP}},
		},
	}
	if err := controllerutil.SetControllerReference(operand, service, scheme); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, service); err != nil {
		t.Fatal(err)
	}
	if config, err := r.reconcileGenerationGuardrails(ctx, instance); config != nil || err != nil {
		t.Fatalf("an unauthenticated Service was accepted: %+v %v", config, err)
	}
	service.Spec.Ports = []corev1.ServicePort{
		{Port: 443, TargetPort: intstr.FromInt32(8443), Protocol: corev1.ProtocolTCP},
		{Port: 444, TargetPort: intstr.FromInt32(8444), Protocol: corev1.ProtocolTCP},
	}
	if err := c.Update(ctx, service); err != nil {
		t.Fatal(err)
	}
	config, err := r.reconcileGenerationGuardrails(ctx, instance)
	if err != nil || config == nil || config.Policy.Version != "test-v1" || config.Endpoint != nemo.GenerationChecksEndpoint(name, r.Namespace) {
		t.Fatalf("ready, authenticated policy was not configured: config=%+v err=%v", config, err)
	}
	copy := &corev1.ConfigMap{}
	tenantCA := client.ObjectKey{Namespace: tenant.Name, Name: config.CAConfigMap}
	if err := c.Get(ctx, tenantCA, copy); err != nil || copy.Data[guardrailCABundleKey] != bundle {
		t.Fatalf("job CA was not copied: %v", err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(tenant), tenant); err != nil {
		t.Fatal(err)
	}
	tenant.Labels = nil
	if err := c.Update(ctx, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := r.reconcileGenerationGuardrails(ctx, instance); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, key, binding); err != nil || len(binding.Subjects) != 1 {
		t.Fatalf("removed tenant retained access: %+v %v", binding.Subjects, err)
	}
	// Adding a tenant namespace changes only the operand ingress peers. The
	// published guardrail config must stay in place (no EvalHub API rollout)
	// while the new tenant still receives access and its CA bundle.
	newTenant := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant-two", Labels: map[string]string{tenantLabel: ""}}}
	if err := c.Create(ctx, newTenant); err != nil {
		t.Fatal(err)
	}
	configAfterAdd, err := r.reconcileGenerationGuardrails(ctx, instance)
	if err != nil || configAfterAdd == nil {
		t.Fatalf("adding a tenant withdrew the published guardrails: config=%+v err=%v", configAfterAdd, err)
	}
	if err := c.Get(ctx, client.ObjectKey{Namespace: newTenant.Name, Name: config.CAConfigMap}, &corev1.ConfigMap{}); err != nil {
		t.Fatalf("new tenant did not receive the guardrail CA: %v", err)
	}
	if err := c.Get(ctx, key, binding); err != nil || len(binding.Subjects) != 2 {
		t.Fatalf("new tenant did not receive guardrail access: %+v %v", binding.Subjects, err)
	}
	if err := c.Delete(ctx, policy); err != nil {
		t.Fatal(err)
	}
	if config, err := r.reconcileGenerationGuardrails(ctx, instance); config != nil || err != nil {
		t.Fatalf("missing policy should disable generation: %+v %v", config, err)
	}
	if err := c.Get(ctx, key, binding); !apierrors.IsNotFound(err) {
		t.Fatalf("guardrail grants survived policy removal: %v", err)
	}
	if err := c.Get(ctx, tenantCA, copy); !apierrors.IsNotFound(err) {
		t.Fatalf("tenant CA survived policy removal: %v", err)
	}
}

var _ = Describe("EvalHub generation guardrail operand", func() {
	It("converges with the real NeMo CRD defaults", func() {
		image := "quay.io/example/nemo@sha256:" + strings.Repeat("c", 64)
		GinkgoT().Setenv(images.RelatedImageNemoGuardrailsServer, image)
		GinkgoT().Setenv(guardrailPolicyEnv, "test-policy")
		GinkgoT().Setenv(guardrailModeEnv, guardrailRequired)

		Expect(k8sClient.Create(ctx, createNamespace(guardrailTestNamespace))).To(Succeed())
		policy := testGuardrailPolicy(GinkgoT(), image)
		policy.UID = ""
		Expect(k8sClient.Create(ctx, policy)).To(Succeed())

		instance := createEvalHubInstance("idempotency-test", guardrailTestNamespace)
		Expect(k8sClient.Create(ctx, instance)).To(Succeed())
		r := &EvalHubReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Namespace: guardrailTestNamespace}

		_, err := r.reconcileGenerationGuardrails(ctx, instance)
		Expect(err).NotTo(HaveOccurred())
		key := client.ObjectKey{Namespace: r.Namespace, Name: generationGuardrailName(instance)}
		operand := &nemov1.NemoGuardrails{}
		Expect(k8sClient.Get(ctx, key, operand)).To(Succeed())
		Expect(operand.Spec.Replicas).To(HaveValue(Equal(int32(1))))
		Expect(operand.Spec.NetworkPolicy.AdditionalIngress).To(HaveLen(1))
		Expect(operand.Spec.NetworkPolicy.AdditionalIngress[0].Listeners).To(Equal([]nemov1.NemoListener{nemov1.NemoListenerPublic}))

		_, err = r.reconcileGenerationGuardrails(ctx, instance)
		Expect(err).NotTo(HaveOccurred())
		reconciled := &nemov1.NemoGuardrails{}
		Expect(k8sClient.Get(ctx, key, reconciled)).To(Succeed())
		Expect(reconciled.ResourceVersion).To(Equal(operand.ResourceVersion))
	})
})

// namespaceListErrorClient injects a namespace-list failure so the reconcile
// exercises the fallback that must revoke stale tenant access.
type namespaceListErrorClient struct {
	client.Client
}

func (c namespaceListErrorClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*corev1.NamespaceList); ok {
		return errors.New("simulated namespace list failure")
	}
	return c.Client.List(ctx, list, opts...)
}

func TestReconcileGenerationGuardrailsRevokesTenantAccessWhenNamespacesFail(t *testing.T) {
	ctx := t.Context()
	image := "quay.io/example/nemo@sha256:" + strings.Repeat("c", 64)
	t.Setenv(images.RelatedImageNemoGuardrailsServer, image)
	t.Setenv(guardrailPolicyEnv, "test-policy")
	t.Setenv(guardrailModeEnv, "")
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, appsv1.AddToScheme, rbacv1.AddToScheme, evalhubv1.AddToScheme, nemov1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	instance := &evalhubv1.EvalHub{ObjectMeta: metav1.ObjectMeta{Name: "hub", Namespace: "hub-ns", UID: "hub-uid"}}
	policy := testGuardrailPolicy(t, image)
	name := generationGuardrailName(instance)
	ownerLabels := map[string]string{utils.OwnerUIDLabel: "hub-uid"}
	ownerAnnotations := map[string]string{utils.OwnerNameAnnotation: "hub", utils.OwnerNamespaceAnnotation: "hub-ns"}
	// Stale access and ingress from an earlier reconcile that still included a tenant.
	staleBinding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Namespace: guardrailTestNamespace, Name: name, Labels: ownerLabels, Annotations: ownerAnnotations},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: generateJobsServiceAccountName(instance), Namespace: "tenant"}},
	}
	staleOperand := &nemov1.NemoGuardrails{
		ObjectMeta: metav1.ObjectMeta{Namespace: guardrailTestNamespace, Name: name, Labels: ownerLabels, Annotations: ownerAnnotations},
		Spec: nemov1.NemoGuardrailsSpec{NetworkPolicy: &nemov1.NemoNetworkPolicy{AdditionalIngress: []nemov1.NemoIngressPeer{{
			NamespaceSelector: nemov1.NemoLabelSelector{MatchExpressions: []nemov1.NemoLabelSelectorRequirement{{
				Key: "kubernetes.io/metadata.name", Operator: metav1.LabelSelectorOpIn, Values: []string{"tenant"},
			}}},
		}}}},
	}
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(instance, policy, staleBinding, staleOperand).Build()
	r := &EvalHubReconciler{Client: namespaceListErrorClient{base}, Scheme: scheme, Namespace: guardrailTestNamespace}

	config, err := r.reconcileGenerationGuardrails(ctx, instance)
	if err == nil || !strings.Contains(err.Error(), "simulated namespace list failure") {
		t.Fatalf("expected the namespace failure to be reported, got %v", err)
	}
	if config != nil {
		t.Fatalf("guardrails must stay disabled on namespace failure: %+v", config)
	}

	binding := &rbacv1.RoleBinding{}
	if err := base.Get(ctx, client.ObjectKey{Namespace: guardrailTestNamespace, Name: name}, binding); err != nil {
		t.Fatal(err)
	}
	if len(binding.Subjects) != 1 || binding.Subjects[0].Namespace != instance.Namespace {
		t.Fatalf("tenant access was not revoked: %+v", binding.Subjects)
	}

	operand := &nemov1.NemoGuardrails{}
	if err := base.Get(ctx, client.ObjectKey{Namespace: guardrailTestNamespace, Name: name}, operand); err != nil {
		t.Fatal(err)
	}
	ingress := operand.Spec.NetworkPolicy.AdditionalIngress
	if len(ingress) != 1 || len(ingress[0].NamespaceSelector.MatchExpressions) != 1 ||
		!slices.Equal(ingress[0].NamespaceSelector.MatchExpressions[0].Values, []string{instance.Namespace}) {
		t.Fatalf("tenant ingress was not revoked: %+v", ingress)
	}
}

// configMapListCounter records cluster-wide ConfigMap list calls so a test can
// assert the prune step is skipped when nothing was provisioned.
type configMapListCounter struct {
	client.Client
	configMapLists int
}

func (c *configMapListCounter) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*corev1.ConfigMapList); ok {
		c.configMapLists++
	}
	return c.Client.List(ctx, list, opts...)
}

func TestCleanupGenerationGuardrailsSkipsPruneWhenNothingProvisioned(t *testing.T) {
	ctx := t.Context()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, appsv1.AddToScheme, rbacv1.AddToScheme, evalhubv1.AddToScheme, nemov1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	instance := &evalhubv1.EvalHub{ObjectMeta: metav1.ObjectMeta{Name: "hub", Namespace: "hub-ns", UID: "hub-uid"}}
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(instance).Build()
	counter := &configMapListCounter{Client: base}
	r := &EvalHubReconciler{Client: counter, Scheme: scheme, Namespace: guardrailTestNamespace}

	// Nothing was ever provisioned: cleanup must not issue the cluster-wide list.
	if err := r.cleanupGenerationGuardrails(ctx, instance); err != nil {
		t.Fatal(err)
	}
	if counter.configMapLists != 0 {
		t.Fatalf("cleanup issued %d cluster-wide ConfigMap lists without provisioned resources", counter.configMapLists)
	}

	// Once an owned operand exists, cleanup deletes it and prunes the bundles.
	operand := &nemov1.NemoGuardrails{ObjectMeta: metav1.ObjectMeta{
		Namespace: guardrailTestNamespace,
		Name:      generationGuardrailName(instance),
		UID:       "operand-uid",
		Labels:    map[string]string{utils.OwnerUIDLabel: "hub-uid"},
	}}
	if err := base.Create(ctx, operand); err != nil {
		t.Fatal(err)
	}
	if err := r.cleanupGenerationGuardrails(ctx, instance); err != nil {
		t.Fatal(err)
	}
	if counter.configMapLists != 1 {
		t.Fatalf("cleanup did not prune after provisioning: %d lists", counter.configMapLists)
	}
	if err := base.Get(ctx, client.ObjectKeyFromObject(operand), &nemov1.NemoGuardrails{}); !apierrors.IsNotFound(err) {
		t.Fatalf("owned operand was not deleted: %v", err)
	}
}

// configMapListFailer makes the cluster-wide ConfigMap list (bundle pruning) fail
// on demand so the cleanup retry path can be exercised.
type configMapListFailer struct {
	client.Client
	fail bool
}

func (c *configMapListFailer) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*corev1.ConfigMapList); ok && c.fail {
		return errors.New("simulated ConfigMap list failure")
	}
	return c.Client.List(ctx, list, opts...)
}

func TestCleanupGenerationGuardrailsRetriesPruneWhenListFails(t *testing.T) {
	ctx := t.Context()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, appsv1.AddToScheme, rbacv1.AddToScheme, evalhubv1.AddToScheme, nemov1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	instance := &evalhubv1.EvalHub{ObjectMeta: metav1.ObjectMeta{Name: "hub", Namespace: "hub-ns", UID: "hub-uid"}}
	name := generationGuardrailName(instance)
	// The serving-CA ConfigMap is the cleanup marker that pruning may be required.
	source := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Namespace: guardrailTestNamespace,
		Name:      name + "-serving-ca",
		UID:       "source-uid",
		Labels:    map[string]string{utils.OwnerUIDLabel: "hub-uid"},
	}}
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(instance, source).Build()
	failer := &configMapListFailer{Client: base, fail: true}
	r := &EvalHubReconciler{Client: failer, Scheme: scheme, Namespace: guardrailTestNamespace}

	if err := r.cleanupGenerationGuardrails(ctx, instance); err == nil || !strings.Contains(err.Error(), "simulated ConfigMap list failure") {
		t.Fatalf("expected the prune failure to be reported, got %v", err)
	}
	if err := base.Get(ctx, client.ObjectKeyFromObject(source), &corev1.ConfigMap{}); err != nil {
		t.Fatalf("serving-CA marker was removed before pruning succeeded: %v", err)
	}

	failer.fail = false
	if err := r.cleanupGenerationGuardrails(ctx, instance); err != nil {
		t.Fatalf("retry after a failed prune should succeed: %v", err)
	}
	if err := base.Get(ctx, client.ObjectKeyFromObject(source), &corev1.ConfigMap{}); !apierrors.IsNotFound(err) {
		t.Fatalf("serving-CA marker was not removed after a successful prune: %v", err)
	}
}

func TestReconcileGenerationGuardrailsReportsUnavailableWhenNemoCRDMissing(t *testing.T) {
	ctx := t.Context()
	t.Setenv(guardrailPolicyEnv, "test-policy")
	t.Setenv(guardrailModeEnv, "")
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, appsv1.AddToScheme, rbacv1.AddToScheme, evalhubv1.AddToScheme, nemov1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	instance := &evalhubv1.EvalHub{ObjectMeta: metav1.ObjectMeta{Name: "hub", Namespace: "hub-ns", UID: "hub-uid"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(instance).Build()
	// An empty REST mapper reports the NemoGuardrails type as not served, as on
	// the EvalHub-only build.
	r := &EvalHubReconciler{Client: c, Scheme: scheme, restMapper: meta.NewDefaultRESTMapper(nil), Namespace: guardrailTestNamespace}

	config, err := r.reconcileGenerationGuardrails(ctx, instance)
	if err != nil || config != nil {
		t.Fatalf("missing CRD should disable generation without an error: config=%+v err=%v", config, err)
	}
	cond := utils.GetStatusCondition(instance.Status.Conditions, "GenerationGuardrailsReady")
	if cond == nil || cond.Status != corev1.ConditionFalse || cond.Reason != guardrailsUnavailableReason {
		t.Fatalf("unexpected guardrail condition: %+v", cond)
	}
}

func TestReconcileGenerationGuardrailsDistinguishesConfigurationStates(t *testing.T) {
	ctx := t.Context()
	t.Setenv(guardrailModeEnv, "")
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, appsv1.AddToScheme, rbacv1.AddToScheme, evalhubv1.AddToScheme, nemov1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	instance := &evalhubv1.EvalHub{ObjectMeta: metav1.ObjectMeta{Name: "hub", Namespace: "hub-ns", UID: "hub-uid"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(instance).Build()
	r := &EvalHubReconciler{Client: c, Scheme: scheme, Namespace: guardrailTestNamespace}

	for _, tc := range []struct {
		name       string
		policy     string
		wantReason string
	}{
		{"not configured", "", guardrailsNotConfiguredReason},
		{"policy not found", "missing-policy", guardrailsPolicyNotFoundReason},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(guardrailPolicyEnv, tc.policy)
			inst := instance.DeepCopy()
			config, err := r.reconcileGenerationGuardrails(ctx, inst)
			if err != nil || config != nil {
				t.Fatalf("expected guardrails to stay disabled: config=%+v err=%v", config, err)
			}
			cond := utils.GetStatusCondition(inst.Status.Conditions, "GenerationGuardrailsReady")
			if cond == nil || cond.Reason != tc.wantReason {
				t.Fatalf("want reason %q, got %+v", tc.wantReason, cond)
			}
		})
	}
}
