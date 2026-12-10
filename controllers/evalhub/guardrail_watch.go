package evalhub

import (
	"context"
	"maps"
	"strings"

	evalhubv1 "github.com/trustyai-explainability/trustyai-service-operator/api/evalhub/v1"
	nemov1 "github.com/trustyai-explainability/trustyai-service-operator/api/nemo_guardrails/v1alpha1"
	"github.com/trustyai-explainability/trustyai-service-operator/controllers/utils"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// isNemoGuardrailsSupported reports whether the NemoGuardrails CRD is served.
// The EvalHub-only build does not install it, so the guardrail watches are added
// only when the operand type resolves in the RESTMapper.
// It distinguishes a genuinely absent CRD (IsNoMatchError) from a transient
// discovery error: the former is treated as unsupported, the latter is returned
// as an error so the reconcile can fail without tearing down the operand.
func (r *EvalHubReconciler) isNemoGuardrailsSupported() (bool, error) {
	mapper := r.RESTMapper()
	if mapper == nil {
		// The manager always supplies a RESTMapper. Tests and fake clients can
		// omit it, so fall back to the scheme, which records whether this build
		// registers the operand type at all.
		if r.Scheme != nil && r.Scheme.Recognizes(nemov1.GroupVersion.WithKind("NemoGuardrails")) {
			return true, nil
		}
		return false, nil
	}
	_, err := mapper.RESTMapping(nemov1.GroupVersion.WithKind("NemoGuardrails").GroupKind(), nemov1.GroupVersion.Version)
	switch {
	case err == nil:
		return true, nil
	case meta.IsNoMatchError(err):
		return false, nil
	default:
		return false, err
	}
}

// guardrailOwnerRequest maps a resource owned by an EvalHub back to that
// instance. Same-namespace ownership is recorded as a controller reference;
// cross-namespace ownership is recorded as owner-name/namespace annotations and
// an owner-uid label because Kubernetes rejects cross-namespace owner references.
func (r *EvalHubReconciler) guardrailOwnerRequest(ctx context.Context, object client.Object) []reconcile.Request {
	if object == nil {
		return nil
	}
	for _, ref := range object.GetOwnerReferences() {
		if ref.Kind != evalhubv1.KindName {
			continue
		}
		if gv, err := schema.ParseGroupVersion(ref.APIVersion); err != nil || gv.Group != evalhubv1.GroupVersion.Group {
			continue
		}
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: object.GetNamespace(), Name: ref.Name}}}
	}

	name := object.GetAnnotations()[utils.OwnerNameAnnotation]
	namespace := object.GetAnnotations()[utils.OwnerNamespaceAnnotation]
	uid := object.GetLabels()[utils.OwnerUIDLabel]
	if name == "" || namespace == "" || uid == "" {
		return nil
	}
	instance := &evalhubv1.EvalHub{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, instance); err != nil {
		return nil
	}
	if string(instance.UID) != uid {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: namespace, Name: name}}}
}

// mapGuardrailOwnedToEvalHub maps the managed NemoGuardrails operand (or its
// serving-CA ConfigMap) back to the EvalHub that owns it.
func (r *EvalHubReconciler) mapGuardrailOwnedToEvalHub(ctx context.Context, object client.Object) []reconcile.Request {
	return r.guardrailOwnerRequest(ctx, object)
}

// mapGuardrailDeploymentToEvalHub maps the operand's Deployment to the owning
// EvalHub by resolving Deployment -> NemoGuardrails -> EvalHub. The EvalHub
// checks the Deployment status directly, so this surfaces guardrail degradation
// before the operand's own requeue updates its phase.
func (r *EvalHubReconciler) mapGuardrailDeploymentToEvalHub(ctx context.Context, object client.Object) []reconcile.Request {
	deployment, ok := object.(*appsv1.Deployment)
	if !ok {
		return nil
	}
	ref := metav1.GetControllerOf(deployment)
	if ref == nil || ref.Kind != "NemoGuardrails" {
		return nil
	}
	if gv, err := schema.ParseGroupVersion(ref.APIVersion); err != nil || gv.Group != nemov1.GroupVersion.Group {
		return nil
	}
	operand := &nemov1.NemoGuardrails{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: deployment.GetNamespace(), Name: ref.Name}, operand); err != nil {
		return nil
	}
	if operand.UID != ref.UID {
		return nil
	}
	return r.guardrailOwnerRequest(ctx, operand)
}

// guardrailOperandPredicate limits operand-triggered reconciles to changes that
// can affect guardrail readiness: creation/deletion, and updates to the
// generation, phase, or annotations. Periodic status writes that do not move the
// operand out of its phase are ignored.
func guardrailOperandPredicate() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return true },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldOperand, okOld := e.ObjectOld.(*nemov1.NemoGuardrails)
			newOperand, okNew := e.ObjectNew.(*nemov1.NemoGuardrails)
			if !okOld || !okNew {
				return true
			}
			return oldOperand.Generation != newOperand.Generation ||
				oldOperand.Status.Phase != newOperand.Status.Phase ||
				!maps.Equal(oldOperand.GetAnnotations(), newOperand.GetAnnotations())
		},
	}
}

// guardrailConfigMapPredicate reacts only to the managed serving-CA ConfigMap,
// whose injected bundle gates publication of the guardrail settings.
func guardrailConfigMapPredicate() predicate.Funcs {
	isServingCA := func(object client.Object) bool {
		return object != nil && strings.HasSuffix(object.GetName(), "-serving-ca")
	}
	return predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return isServingCA(e.Object) },
		DeleteFunc:  func(e event.DeleteEvent) bool { return isServingCA(e.Object) },
		UpdateFunc:  func(e event.UpdateEvent) bool { return isServingCA(e.ObjectNew) },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// guardrailDeploymentPredicate reacts only to Deployments controlled by a
// NemoGuardrails operand and only when rollout or readiness state changes.
func guardrailDeploymentPredicate() predicate.Funcs {
	isGuardrailDeployment := func(object client.Object) bool {
		ref := metav1.GetControllerOf(object)
		return ref != nil && ref.Kind == "NemoGuardrails"
	}
	return predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return isGuardrailDeployment(e.Object) },
		DeleteFunc:  func(e event.DeleteEvent) bool { return isGuardrailDeployment(e.Object) },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			if !isGuardrailDeployment(e.ObjectNew) {
				return false
			}
			oldDeployment, okOld := e.ObjectOld.(*appsv1.Deployment)
			newDeployment, okNew := e.ObjectNew.(*appsv1.Deployment)
			if !okOld || !okNew {
				return true
			}
			return oldDeployment.Generation != newDeployment.Generation ||
				oldDeployment.Status.ObservedGeneration != newDeployment.Status.ObservedGeneration ||
				oldDeployment.Status.AvailableReplicas != newDeployment.Status.AvailableReplicas ||
				oldDeployment.Status.ReadyReplicas != newDeployment.Status.ReadyReplicas ||
				oldDeployment.Status.UpdatedReplicas != newDeployment.Status.UpdatedReplicas
		},
	}
}
