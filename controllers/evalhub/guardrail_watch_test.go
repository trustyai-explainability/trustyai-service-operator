package evalhub

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	evalhubv1 "github.com/trustyai-explainability/trustyai-service-operator/api/evalhub/v1"
	nemov1 "github.com/trustyai-explainability/trustyai-service-operator/api/nemo_guardrails/v1alpha1"
	"github.com/trustyai-explainability/trustyai-service-operator/controllers/utils"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func TestMapGuardrailOwnedToEvalHub(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, evalhubv1.AddToScheme(scheme))
	require.NoError(t, nemov1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	instance := &evalhubv1.EvalHub{ObjectMeta: metav1.ObjectMeta{Name: "hub", Namespace: "hub-ns", UID: "hub-uid"}}
	r := &EvalHubReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(instance).Build()}
	ctx := t.Context()

	want := []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: "hub-ns", Name: "hub"}}}

	// Cross-namespace ownership is recorded as owner annotations and a UID label.
	crossNamespace := &nemov1.NemoGuardrails{ObjectMeta: metav1.ObjectMeta{
		Name:        "evalhub-checks",
		Namespace:   "operator-ns",
		Labels:      map[string]string{utils.OwnerUIDLabel: "hub-uid"},
		Annotations: map[string]string{utils.OwnerNameAnnotation: "hub", utils.OwnerNamespaceAnnotation: "hub-ns"},
	}}
	require.Equal(t, want, r.mapGuardrailOwnedToEvalHub(ctx, crossNamespace))

	// Same-namespace ownership uses the controller reference.
	sameNamespace := &nemov1.NemoGuardrails{ObjectMeta: metav1.ObjectMeta{
		Name:      "evalhub-checks",
		Namespace: "hub-ns",
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: evalhubv1.GroupVersion.String(), Kind: evalhubv1.KindName, Name: "hub", UID: "hub-uid",
		}},
	}}
	require.Equal(t, want, r.mapGuardrailOwnedToEvalHub(ctx, sameNamespace))

	// A copied label without a matching UID does not enqueue somebody else's resource.
	mismatch := crossNamespace.DeepCopy()
	mismatch.Labels[utils.OwnerUIDLabel] = "other-uid"
	require.Empty(t, r.mapGuardrailOwnedToEvalHub(ctx, mismatch))

	// An owner that no longer exists is ignored.
	unknown := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name:        "evalhub-checks-serving-ca",
		Namespace:   "operator-ns",
		Labels:      map[string]string{utils.OwnerUIDLabel: "hub-uid"},
		Annotations: map[string]string{utils.OwnerNameAnnotation: "missing", utils.OwnerNamespaceAnnotation: "hub-ns"},
	}}
	require.Empty(t, r.mapGuardrailOwnedToEvalHub(ctx, unknown))

	// An unrelated object is ignored.
	require.Empty(t, r.mapGuardrailOwnedToEvalHub(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "hub-ns"}}))
}

func TestMapGuardrailDeploymentToEvalHub(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, evalhubv1.AddToScheme(scheme))
	require.NoError(t, nemov1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))

	instance := &evalhubv1.EvalHub{ObjectMeta: metav1.ObjectMeta{Name: "hub", Namespace: "hub-ns", UID: "hub-uid"}}
	operand := &nemov1.NemoGuardrails{ObjectMeta: metav1.ObjectMeta{
		Name:        "evalhub-checks",
		Namespace:   "operator-ns",
		UID:         "operand-uid",
		Labels:      map[string]string{utils.OwnerUIDLabel: "hub-uid"},
		Annotations: map[string]string{utils.OwnerNameAnnotation: "hub", utils.OwnerNamespaceAnnotation: "hub-ns"},
	}}
	r := &EvalHubReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(instance, operand).Build()}
	ctx := t.Context()

	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name:            "evalhub-checks",
		Namespace:       "operator-ns",
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(operand, nemov1.GroupVersion.WithKind("NemoGuardrails"))},
	}}
	want := []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: "hub-ns", Name: "hub"}}}
	require.Equal(t, want, r.mapGuardrailDeploymentToEvalHub(ctx, deployment))

	// A Deployment that is not controlled by an operand is ignored.
	other := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "evalhub", Namespace: "hub-ns"}}
	require.Empty(t, r.mapGuardrailDeploymentToEvalHub(ctx, other))

	// A forged owner UID is ignored.
	forged := deployment.DeepCopy()
	forged.OwnerReferences[0].UID = "not-the-operand"
	require.Empty(t, r.mapGuardrailDeploymentToEvalHub(ctx, forged))
}

func TestGuardrailOperandPredicate(t *testing.T) {
	t.Parallel()
	p := guardrailOperandPredicate()
	operand := &nemov1.NemoGuardrails{ObjectMeta: metav1.ObjectMeta{Name: "operand"}}

	require.True(t, p.Create(event.CreateEvent{Object: operand}))
	require.True(t, p.Delete(event.DeleteEvent{Object: operand}))
	require.False(t, p.Generic(event.GenericEvent{Object: operand}))
	require.False(t, p.Update(event.UpdateEvent{ObjectOld: operand, ObjectNew: operand.DeepCopy()}))

	phaseChanged := operand.DeepCopy()
	phaseChanged.Status.Phase = utils.PhaseReady
	require.True(t, p.Update(event.UpdateEvent{ObjectOld: operand, ObjectNew: phaseChanged}))

	generationChanged := operand.DeepCopy()
	generationChanged.Generation = 2
	require.True(t, p.Update(event.UpdateEvent{ObjectOld: operand, ObjectNew: generationChanged}))

	annotationChanged := operand.DeepCopy()
	annotationChanged.Annotations = map[string]string{"policy": "v2"}
	require.True(t, p.Update(event.UpdateEvent{ObjectOld: operand, ObjectNew: annotationChanged}))
}

func TestGuardrailConfigMapPredicate(t *testing.T) {
	t.Parallel()
	p := guardrailConfigMapPredicate()
	servingCA := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "evalhub-checks-serving-ca"}}
	unrelated := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "evalhub-config"}}

	require.True(t, p.Create(event.CreateEvent{Object: servingCA}))
	require.True(t, p.Delete(event.DeleteEvent{Object: servingCA}))
	require.True(t, p.Update(event.UpdateEvent{ObjectOld: servingCA, ObjectNew: servingCA.DeepCopy()}))
	require.False(t, p.Create(event.CreateEvent{Object: unrelated}))
	require.False(t, p.Update(event.UpdateEvent{ObjectOld: unrelated, ObjectNew: unrelated.DeepCopy()}))
	require.False(t, p.Generic(event.GenericEvent{Object: servingCA}))
}

func TestGuardrailDeploymentPredicate(t *testing.T) {
	t.Parallel()
	p := guardrailDeploymentPredicate()
	owner := &nemov1.NemoGuardrails{ObjectMeta: metav1.ObjectMeta{Name: "operand", Namespace: "ns", UID: "operand-uid"}}
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name:            "operand",
		Namespace:       "ns",
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(owner, nemov1.GroupVersion.WithKind("NemoGuardrails"))},
	}}
	other := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: "ns"}}

	require.True(t, p.Create(event.CreateEvent{Object: deployment}))
	require.True(t, p.Delete(event.DeleteEvent{Object: deployment}))
	require.False(t, p.Create(event.CreateEvent{Object: other}))
	require.False(t, p.Update(event.UpdateEvent{ObjectOld: deployment, ObjectNew: deployment.DeepCopy()}))
	require.False(t, p.Generic(event.GenericEvent{Object: deployment}))

	unavailable := deployment.DeepCopy()
	unavailable.Status.AvailableReplicas = 0
	unavailable.Status.ObservedGeneration = 1
	require.True(t, p.Update(event.UpdateEvent{ObjectOld: deployment, ObjectNew: unavailable}))
}

func TestIsNemoGuardrailsSupported(t *testing.T) {
	t.Parallel()
	supported, err := (&EvalHubReconciler{}).isNemoGuardrailsSupported()
	require.NoError(t, err)
	require.False(t, supported)
	supported, err = (&EvalHubReconciler{restMapper: meta.NewDefaultRESTMapper(nil)}).isNemoGuardrailsSupported()
	require.NoError(t, err)
	require.False(t, supported)

	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{nemov1.GroupVersion})
	mapper.Add(nemov1.GroupVersion.WithKind("NemoGuardrails"), meta.RESTScopeNamespace)
	supported, err = (&EvalHubReconciler{restMapper: mapper}).isNemoGuardrailsSupported()
	require.NoError(t, err)
	require.True(t, supported)

	// A transient discovery error must be returned and not treated as "not installed".
	supported, err = (&EvalHubReconciler{restMapper: errorRESTMapper{err: errors.New("unable to retrieve the complete list of server APIs: nemo-guardrails.opendatahub.io/v1alpha1: connection refused")}}).isNemoGuardrailsSupported()
	require.Error(t, err)
	require.False(t, supported)
}

type errorRESTMapper struct {
	meta.RESTMapper
	err error
}

func (m errorRESTMapper) RESTMapping(_ schema.GroupKind, _ ...string) (*meta.RESTMapping, error) {
	return nil, m.err
}
