package nemo_guardrails

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
)

func TestNemoFVTInstanceScope(t *testing.T) {
	t.Setenv("EVALHUB_FVT_NEMO", "applications/evalhub-checks-test")
	r := &NemoGuardrailsReconciler{}
	request := ctrl.Request{NamespacedName: types.NamespacedName{
		Namespace: "applications", Name: "other-guardrails",
	}}
	if result, err := r.Reconcile(context.Background(), request); err != nil || result != (ctrl.Result{}) {
		t.Fatalf("unrelated guardrails resource was reconciled: result=%+v err=%v", result, err)
	}
}
