package evalhub

import (
	"context"
	"testing"

	evalhubv1 "github.com/trustyai-explainability/trustyai-service-operator/api/evalhub/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
)

func TestEvalHubFVTInstanceScope(t *testing.T) {
	t.Setenv("EVALHUB_FVT_INSTANCE", "smoke/evalhub")
	r := &EvalHubReconciler{}
	request := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "other", Name: "evalhub"}}
	if result, err := r.Reconcile(context.Background(), request); err != nil || result != (ctrl.Result{}) {
		t.Fatalf("unrelated instance was reconciled: result=%+v err=%v", result, err)
	}

	instance := &evalhubv1.EvalHub{ObjectMeta: metav1.ObjectMeta{Namespace: "smoke", Name: "evalhub"}}
	namespaces, err := r.generationGuardrailNamespaces(context.Background(), instance)
	if err != nil || len(namespaces) != 1 || namespaces[0] != "smoke" {
		t.Fatalf("expected just the FVT namespace, got %v: %v", namespaces, err)
	}
}
