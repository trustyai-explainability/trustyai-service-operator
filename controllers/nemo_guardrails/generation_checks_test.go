package nemo_guardrails

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	routev1 "github.com/openshift/api/route/v1"
	nemoguardrailsv1alpha1 "github.com/trustyai-explainability/trustyai-service-operator/api/nemo_guardrails/v1alpha1"
	"github.com/trustyai-explainability/trustyai-service-operator/controllers/constants"
	"github.com/trustyai-explainability/trustyai-service-operator/controllers/utils"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

var _ = Describe("NemoGuardrails generation checks-only placement", func() {
	const namespace = "generation-checks"
	ctx := context.Background()

	BeforeEach(func() {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
		err := k8sClient.Create(ctx, ns)
		if err != nil && !apierrors.IsAlreadyExists(err) {
			Expect(err).NotTo(HaveOccurred())
		}
	})

	newChecksOnly := func(name string, annotations map[string]string, exposeRoute bool) *nemoguardrailsv1alpha1.NemoGuardrails {
		return &nemoguardrailsv1alpha1.NemoGuardrails{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Annotations: annotations},
			Spec: nemoguardrailsv1alpha1.NemoGuardrailsSpec{
				ExposeRoute: ptr.To(exposeRoute),
				NemoConfigs: []nemoguardrailsv1alpha1.NemoConfig{{Name: "config", ConfigMaps: []string{"config"}}},
			},
		}
	}

	It("reports a failure instead of keeping a stale Ready status when a checks-only resource stays exposed", func() {
		const name = "exposed-checks-only"
		key := types.NamespacedName{Name: name, Namespace: namespace}
		cr := newChecksOnly(name, map[string]string{
			constants.AuthAnnotationKey: "true",
			GenerationChecksAnnotation:  "true",
		}, true)
		Expect(k8sClient.Create(ctx, cr)).To(Succeed())

		// A Route published by an earlier placement must be removed even though
		// spec.exposeRoute is true, because the checks-only placement is rejected.
		route := &routev1.Route{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec:       routev1.RouteSpec{To: routev1.RouteTargetReference{Kind: "Service", Name: name}},
		}
		Expect(controllerutil.SetControllerReference(cr, route, k8sClient.Scheme())).To(Succeed())
		Expect(k8sClient.Create(ctx, route)).To(Succeed())

		reconciler := &NemoGuardrailsReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Namespace: namespace}
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		updated := &nemoguardrailsv1alpha1.NemoGuardrails{}
		Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
		Expect(updated.Status.Phase).To(Equal(utils.PhaseError))

		cond := utils.GetStatusCondition(updated.Status.Conditions, "GenerationChecksReady")
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(corev1.ConditionFalse))
		Expect(cond.Reason).To(Equal(invalidGenerationChecksReason))

		complete := utils.GetStatusCondition(updated.Status.Conditions, utils.ConditionReconcileComplete)
		Expect(complete).NotTo(BeNil())
		Expect(complete.Status).To(Equal(corev1.ConditionFalse))

		removed := &routev1.Route{}
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, removed))).To(BeTrue())
	})

	It("clears the rejection once the placement is corrected", func() {
		const name = "fixable-checks-only"
		key := types.NamespacedName{Name: name, Namespace: namespace}
		cr := newChecksOnly(name, map[string]string{GenerationChecksAnnotation: "true"}, false)
		Expect(k8sClient.Create(ctx, cr)).To(Succeed())

		reconciler := &NemoGuardrailsReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Namespace: namespace}
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		rejected := &nemoguardrailsv1alpha1.NemoGuardrails{}
		Expect(k8sClient.Get(ctx, key, rejected)).To(Succeed())
		Expect(rejected.Status.Phase).To(Equal(utils.PhaseError))
		Expect(utils.GetStatusCondition(rejected.Status.Conditions, "GenerationChecksReady").Status).To(Equal(corev1.ConditionFalse))
		Expect(len(rejected.Annotations)).To(BeNumerically(">", 0))

		patch := client.MergeFrom(rejected.DeepCopy())
		rejected.Annotations[constants.AuthAnnotationKey] = "true"
		Expect(k8sClient.Patch(ctx, rejected, patch)).To(Succeed())

		// The corrected placement continues into readiness reconciliation. That
		// later stage may still fail on unrelated resources, which is not the
		// subject of this assertion.
		_, _ = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})

		fixed := &nemoguardrailsv1alpha1.NemoGuardrails{}
		Expect(k8sClient.Get(ctx, key, fixed)).To(Succeed())
		fixedCond := utils.GetStatusCondition(fixed.Status.Conditions, "GenerationChecksReady")
		Expect(fixedCond).NotTo(BeNil())
		Expect(fixedCond.Status).To(Equal(corev1.ConditionTrue))
		Expect(fixedCond.Reason).To(Equal(validGenerationChecksReason))
	})

	It("clears a stale rejection when the checks-only annotation is removed", func() {
		const name = "removed-checks-only"
		key := types.NamespacedName{Name: name, Namespace: namespace}
		cr := newChecksOnly(name, map[string]string{GenerationChecksAnnotation: "true"}, false)
		Expect(k8sClient.Create(ctx, cr)).To(Succeed())

		reconciler := &NemoGuardrailsReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Namespace: namespace}
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		rejected := &nemoguardrailsv1alpha1.NemoGuardrails{}
		Expect(k8sClient.Get(ctx, key, rejected)).To(Succeed())
		Expect(rejected.Status.Phase).To(Equal(utils.PhaseError))
		Expect(utils.GetStatusCondition(rejected.Status.Conditions, "GenerationChecksReady").Reason).To(Equal(invalidGenerationChecksReason))

		By("removing the checks-only annotation")
		patch := client.MergeFrom(rejected.DeepCopy())
		delete(rejected.Annotations, GenerationChecksAnnotation)
		Expect(k8sClient.Patch(ctx, rejected, patch)).To(Succeed())

		_, _ = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})

		cleared := &nemoguardrailsv1alpha1.NemoGuardrails{}
		Expect(k8sClient.Get(ctx, key, cleared)).To(Succeed())
		cond := utils.GetStatusCondition(cleared.Status.Conditions, "GenerationChecksReady")
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(corev1.ConditionTrue))
		Expect(cond.Reason).To(Equal(generationChecksNotApplicableReason))
	})

	It("clears a valid placement when the checks-only annotation is removed", func() {
		const name = "valid-then-removed"
		key := types.NamespacedName{Name: name, Namespace: namespace}
		cr := newChecksOnly(name, map[string]string{
			constants.AuthAnnotationKey: "true",
			GenerationChecksAnnotation:  "true",
		}, false)
		Expect(k8sClient.Create(ctx, cr)).To(Succeed())

		reconciler := &NemoGuardrailsReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Namespace: namespace}
		// The placement is valid, so the reconcile continues into readiness
		// reconciliation and may fail on unrelated resources. That is not the
		// subject of this assertion.
		_, _ = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})

		valid := &nemoguardrailsv1alpha1.NemoGuardrails{}
		Expect(k8sClient.Get(ctx, key, valid)).To(Succeed())
		validCond := utils.GetStatusCondition(valid.Status.Conditions, "GenerationChecksReady")
		Expect(validCond).NotTo(BeNil())
		Expect(validCond.Status).To(Equal(corev1.ConditionTrue))
		Expect(validCond.Reason).To(Equal(validGenerationChecksReason))

		By("removing the checks-only annotation")
		patch := client.MergeFrom(valid.DeepCopy())
		delete(valid.Annotations, GenerationChecksAnnotation)
		Expect(k8sClient.Patch(ctx, valid, patch)).To(Succeed())

		_, _ = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})

		cleared := &nemoguardrailsv1alpha1.NemoGuardrails{}
		Expect(k8sClient.Get(ctx, key, cleared)).To(Succeed())
		clearedCond := utils.GetStatusCondition(cleared.Status.Conditions, "GenerationChecksReady")
		Expect(clearedCond).NotTo(BeNil())
		Expect(clearedCond.Status).To(Equal(corev1.ConditionTrue))
		Expect(clearedCond.Reason).To(Equal(generationChecksNotApplicableReason))
	})
	It("removes a target-namespace Route left published by a rejected checks-only placement during a workload move", func() {
		const name = "moved-checks-only"
		const infraNamespace = "redhat-ai-gateway-infra"
		key := types.NamespacedName{Name: name, Namespace: namespace}

		// The workload moved to the shared AI Gateway infra namespace, but
		// Status.WorkloadNamespace still points at the previous namespace until the
		// new Deployment is Ready.
		cr := newChecksOnly(name, map[string]string{
			constants.AuthAnnotationKey: "true",
			GenerationChecksAnnotation:  "true",
		}, true)
		cr.Spec.AIGatewayMode = true
		Expect(k8sClient.Create(ctx, cr)).To(Succeed())
		cr.Status.WorkloadNamespace = namespace
		Expect(k8sClient.Status().Update(ctx, cr)).To(Succeed())

		infra := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: infraNamespace}}
		if err := k8sClient.Create(ctx, infra); err != nil && !apierrors.IsAlreadyExists(err) {
			Expect(err).NotTo(HaveOccurred())
		}

		// A Route published before the checks-only annotation was added lives in
		// the target namespace and is owned cross-namespace.
		routeName := prefixedWorkloadObjectName(namespace, name)
		route := &routev1.Route{
			ObjectMeta: metav1.ObjectMeta{Name: routeName, Namespace: infraNamespace},
			Spec:       routev1.RouteSpec{To: routev1.RouteTargetReference{Kind: "Service", Name: routeName}},
		}
		Expect(utils.SetOwnerReference(cr, route, k8sClient.Scheme())).To(Succeed())
		Expect(k8sClient.Create(ctx, route)).To(Succeed())

		// A controller running from a known platform namespace derives the shared
		// infra namespace when aiGatewayMode is set.
		reconciler := &NemoGuardrailsReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Namespace: "redhat-ods-applications"}
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		rejected := &nemoguardrailsv1alpha1.NemoGuardrails{}
		Expect(k8sClient.Get(ctx, key, rejected)).To(Succeed())
		Expect(rejected.Status.Phase).To(Equal(utils.PhaseError))

		removed := &routev1.Route{}
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(route), removed))).To(BeTrue())
	})
})
