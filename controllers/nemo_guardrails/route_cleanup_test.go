package nemo_guardrails

import (
	"context"
	"errors"
	"testing"

	routev1 "github.com/openshift/api/route/v1"
	"github.com/stretchr/testify/require"
	nemoguardrailsv1alpha1 "github.com/trustyai-explainability/trustyai-service-operator/api/nemo_guardrails/v1alpha1"
	"github.com/trustyai-explainability/trustyai-service-operator/controllers/utils"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	routeCleanupCRNamespace = "team-a"
	routeCleanupCRName      = "nemo"
	routeCleanupStale       = "stale-ns"
)

func routeCleanupScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, networkingv1.AddToScheme(scheme))
	require.NoError(t, routev1.AddToScheme(scheme))
	require.NoError(t, nemoguardrailsv1alpha1.AddToScheme(scheme))
	return scheme
}

// routeCleanupCR is a CR with exposeRoute disabled whose recorded workloadNamespace is stale:
// the desired (AI gateway infra) namespace differs from both the CR and the recorded namespace.
func routeCleanupCR(invalidSelector bool) *nemoguardrailsv1alpha1.NemoGuardrails {
	expose := false
	cr := &nemoguardrailsv1alpha1.NemoGuardrails{
		ObjectMeta: metav1.ObjectMeta{Name: routeCleanupCRName, Namespace: routeCleanupCRNamespace, UID: "cr-uid"},
		Spec:       nemoguardrailsv1alpha1.NemoGuardrailsSpec{ExposeRoute: &expose, AIGatewayMode: true},
		Status:     nemoguardrailsv1alpha1.NemoGuardrailStatus{WorkloadNamespace: routeCleanupStale},
	}
	if invalidSelector {
		cr.Spec.AllowedConsumers = &nemoguardrailsv1alpha1.AllowedConsumers{
			Namespaces: &nemoguardrailsv1alpha1.ConsumerNamespaces{
				Selector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
					{Key: "k", Operator: "BadOperator", Values: []string{"v"}},
				}},
			},
		}
	}
	return cr
}

func routeIn(name, namespace string, owned bool) *routev1.Route {
	route := &routev1.Route{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
	if owned {
		route.Labels = map[string]string{utils.OwnerUIDLabel: "cr-uid"}
	}
	return route
}

func routeExists(t *testing.T, c client.Client, name, namespace string) bool {
	t.Helper()
	err := c.Get(context.Background(), client.ObjectKey{Name: name, Namespace: namespace}, &routev1.Route{})
	if apierrors.IsNotFound(err) {
		return false
	}
	require.NoError(t, err)
	return true
}

func reconcileRouteCleanup(t *testing.T, cr *nemoguardrailsv1alpha1.NemoGuardrails, funcs interceptor.Funcs, objs ...client.Object) (client.Client, error) {
	t.Helper()
	scheme := routeCleanupScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(append([]client.Object{cr}, objs...)...).
		WithStatusSubresource(&nemoguardrailsv1alpha1.NemoGuardrails{}).
		WithInterceptorFuncs(funcs).Build()
	r := &NemoGuardrailsReconciler{Client: c, Scheme: scheme, Namespace: "opendatahub"}
	_, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cr)})
	return c, err
}

// The desired namespace is "odh-ai-gateway-infra"; the Route name is the prefixed workload name.
const routeCleanupDesired = "odh-ai-gateway-infra"

var routeCleanupPrefixed = routeCleanupCRNamespace + "-" + routeCleanupCRName

func TestReconcileDeletesInfraRouteWhenExposureDisabledOnInvalidSelector(t *testing.T) {
	infra := routeIn(routeCleanupPrefixed, routeCleanupDesired, true)
	c, err := reconcileRouteCleanup(t, routeCleanupCR(true), interceptor.Funcs{}, infra)
	require.NoError(t, err)
	require.False(t, routeExists(t, c, routeCleanupPrefixed, routeCleanupDesired))
}

func TestReconcileDeletesInfraRouteWhenWorkloadNamespaceNotReady(t *testing.T) {
	// The infra namespace is absent (equivalent to having lost its workload label).
	infra := routeIn(routeCleanupPrefixed, routeCleanupDesired, true)
	c, err := reconcileRouteCleanup(t, routeCleanupCR(false), interceptor.Funcs{}, infra)
	require.NoError(t, err)
	require.False(t, routeExists(t, c, routeCleanupPrefixed, routeCleanupDesired))
}

func TestReconcileDeletesInfraRouteWhenNamespaceLabelRemoved(t *testing.T) {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: routeCleanupDesired}}
	infra := routeIn(routeCleanupPrefixed, routeCleanupDesired, true)
	c, err := reconcileRouteCleanup(t, routeCleanupCR(false), interceptor.Funcs{}, ns, infra)
	require.NoError(t, err)
	require.False(t, routeExists(t, c, routeCleanupPrefixed, routeCleanupDesired))
}

func TestReconcileRouteCleanupSurvivesStatusUpdateFailure(t *testing.T) {
	infra := routeIn(routeCleanupPrefixed, routeCleanupDesired, true)
	funcs := interceptor.Funcs{SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
		return errors.New("status update failed")
	}}
	c, _ := reconcileRouteCleanup(t, routeCleanupCR(true), funcs, infra)
	require.False(t, routeExists(t, c, routeCleanupPrefixed, routeCleanupDesired))
}

func TestReconcileRouteCleanupKeepsUnownedRoute(t *testing.T) {
	unowned := routeIn(routeCleanupPrefixed, routeCleanupDesired, false)
	c, err := reconcileRouteCleanup(t, routeCleanupCR(true), interceptor.Funcs{}, unowned)
	require.NoError(t, err)
	require.True(t, routeExists(t, c, routeCleanupPrefixed, routeCleanupDesired))
}

func TestReconcileRouteCleanupAbsentRoutesIsNoError(t *testing.T) {
	_, err := reconcileRouteCleanup(t, routeCleanupCR(true), interceptor.Funcs{})
	require.NoError(t, err)
}

func TestReconcileRouteCleanupReturnsDeleteError(t *testing.T) {
	infra := routeIn(routeCleanupPrefixed, routeCleanupDesired, true)
	funcs := interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
		if _, ok := obj.(*routev1.Route); ok {
			return errors.New("api unavailable")
		}
		return c.Delete(ctx, obj, opts...)
	}}
	_, err := reconcileRouteCleanup(t, routeCleanupCR(true), funcs, infra)
	require.ErrorContains(t, err, "api unavailable")
}

func TestDeleteExposedRouteDeduplicatesNamespaces(t *testing.T) {
	cr := routeCleanupCR(false)
	route := routeIn(routeCleanupCRName, routeCleanupCRNamespace, true)
	deletes := 0
	routeGets := 0
	funcs := interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*routev1.Route); ok && key.Namespace == routeCleanupCRNamespace {
				routeGets++
			}
			return c.Get(ctx, key, obj, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, ok := obj.(*routev1.Route); ok {
				deletes++
			}
			return c.Delete(ctx, obj, opts...)
		},
	}
	scheme := routeCleanupScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(route).WithInterceptorFuncs(funcs).Build()
	r := &NemoGuardrailsReconciler{Client: c, Scheme: scheme}
	require.NoError(t, r.deleteExposedRoute(context.Background(), cr, cr.Namespace, cr.Namespace, "", cr.Namespace))
	require.Equal(t, 1, deletes)
	// One lookup per supported Route name (legacy and prefixed): repeated
	// namespace arguments must not revisit the namespace. Counting Gets,
	// not Deletes, catches a missing dedup guard, since a repeat visit
	// finds the Route already gone and deletes nothing.
	require.Equal(t, 2, routeGets)
	require.False(t, routeExists(t, c, routeCleanupCRName, routeCleanupCRNamespace))
}
