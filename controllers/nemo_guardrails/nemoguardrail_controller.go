/*
Copyright 2023.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package nemo_guardrails

import (
	"context"
	"fmt"
	"time"

	nemoguardrailsv1alpha1 "github.com/trustyai-explainability/trustyai-service-operator/api/nemo_guardrails/v1alpha1"
	"github.com/trustyai-explainability/trustyai-service-operator/controllers/constants"
	templateParser "github.com/trustyai-explainability/trustyai-service-operator/controllers/nemo_guardrails/templates"
	"github.com/trustyai-explainability/trustyai-service-operator/controllers/utils"
	pkgtls "github.com/trustyai-explainability/trustyai-service-operator/pkg/tls"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

// NemoGuardrailReconciler reconciles a NemoGuardrails object
type NemoGuardrailsReconciler struct {
	client.Client
	Scheme    *runtime.Scheme
	Namespace string
	Recorder  record.EventRecorder
}

const (
	serviceTemplate  = "service.tmpl.yaml"
	caBundleTemplate = "ca-bundle-configmap.tmpl.yaml"
	routeTemplate    = "route.tmpl.yaml"
)

// +kubebuilder:rbac:groups=trustyai.opendatahub.io,resources=nemoguardrails,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=trustyai.opendatahub.io,resources=nemoguardrails/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=trustyai.opendatahub.io,resources=nemoguardrails/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=route.openshift.io,resources=routes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=core,resources=secrets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=core,resources=serviceaccounts,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterrolebindings,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=deployments/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=apps,resources=deployments/finalizers,verbs=update

func (r *NemoGuardrailsReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// ====== Fetch instance of NemoGuardrails CR ======================================================================
	nemoGuardrails := &nemoguardrailsv1alpha1.NemoGuardrails{}
	err := r.Get(ctx, req.NamespacedName, nemoGuardrails)
	if err != nil {
		if errors.IsNotFound(err) {
			logger.Info("NemoGuardrails resource not found. Ignoring since object must be deleted.")
			return ctrl.Result{}, nil
		}

		utils.LogErrorRetrieving(ctx, err, "NemoGuardrails Custom Resource", nemoGuardrails.Name, nemoGuardrails.Namespace)
		return ctrl.Result{}, err
	}

	// ====== Deletion handling ========================================================================================
	if err := utils.AddFinalizerIfNeeded(ctx, r.Client, nemoGuardrails, finalizerName); err != nil {
		return ctrl.Result{}, err
	}

	// define all the cleanup steps needed before the finalizer can be removed in the CleanupFunc
	cleanupFunc := func() error {
		if err := utils.CleanupClusterRoleBinding(ctx, r.Client, nemoGuardrails); err != nil {
			return err
		}
		// status.workloadNamespace stays on the previous namespace until the new Deployment is Ready.
		// A delete during that move must also remove objects already created in the shared infra namespace.
		seen := map[string]struct{}{}
		for _, namespace := range []string{
			nemoGuardrails.Status.WorkloadNamespace,
			r.workloadNamespace(nemoGuardrails),
			nemoGuardrails.Namespace,
		} {
			if namespace == "" {
				continue
			}
			if _, ok := seen[namespace]; ok {
				continue
			}
			seen[namespace] = struct{}{}
			if err := r.deleteOwnedInNamespace(ctx, nemoGuardrails, namespace); err != nil {
				return err
			}
		}
		return nil
	}
	shouldExit, err := utils.HandleDeletionIfNeeded(ctx, r.Client, nemoGuardrails, finalizerName, cleanupFunc)
	if err != nil {
		return ctrl.Result{}, err
	}
	if shouldExit {
		return ctrl.Result{}, nil
	}

	// ====== Validate spec.allowedConsumers ============================================================================
	if errs := validateAllowedConsumers(nemoGuardrails.Spec.AllowedConsumers); len(errs) > 0 {
		msg := errs.ToAggregate().Error()
		logger.Error(errs.ToAggregate(), "Invalid spec.allowedConsumers", "name", nemoGuardrails.Name, "namespace", nemoGuardrails.Namespace)
		if _, updateErr := r.updateStatus(ctx, nemoGuardrails, func(saved *nemoguardrailsv1alpha1.NemoGuardrails) {
			utils.SetResourceCondition(&saved.Status.Conditions, "AllowedConsumers", invalidAllowedConsumersReason, msg, corev1.ConditionFalse)
			utils.SetCompleteCondition(&saved.Status.Conditions, corev1.ConditionFalse, utils.ReconcileFailed, msg)
			saved.Status.Phase = utils.PhaseError
		}); updateErr != nil {
			utils.LogErrorUpdating(ctx, updateErr, "NemoGuardrails status", nemoGuardrails.Name, nemoGuardrails.Namespace)
			return ctrl.Result{}, updateErr
		}
		// enforce exposeRoute: false, so an invalid selector cannot leave the server published.
		if nemoGuardrails.Spec.ExposeRoute != nil && !*nemoGuardrails.Spec.ExposeRoute {
			if err := r.deleteExposedRoute(ctx, nemoGuardrails, nemoGuardrails.Namespace, previousWorkloadNamespace(nemoGuardrails)); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, nil
	}
	// update status to indicate that the allowed consumers selector is valid
	if cond := utils.GetStatusCondition(nemoGuardrails.Status.Conditions, "AllowedConsumersReady"); cond == nil || cond.Status != corev1.ConditionTrue || cond.Reason != validAllowedConsumersReason {
		if _, updateErr := r.updateStatus(ctx, nemoGuardrails, func(saved *nemoguardrailsv1alpha1.NemoGuardrails) {
			utils.SetResourceCondition(&saved.Status.Conditions, "AllowedConsumers", validAllowedConsumersReason, "allowedConsumers selector is valid", corev1.ConditionTrue)
			if saved.Status.Phase == utils.PhaseError {
				saved.Status.Phase = utils.PhaseProgressing
			}
		}); updateErr != nil {
			utils.LogErrorUpdating(ctx, updateErr, "NemoGuardrails status", nemoGuardrails.Name, nemoGuardrails.Namespace)
			return ctrl.Result{}, updateErr
		}
	}
	// ====== Validate authenticated internal-only placement for generation checks =====================================
	if generationChecksOnly(nemoGuardrails) {
		if !utils.RequiresAuth(nemoGuardrails) || nemoRouteExposureEnabled(nemoGuardrails) || nemoGuardrails.Spec.AIGatewayMode {
			placementErr := fmt.Errorf("EvalHub generation guardrails require authenticated internal-only placement")
			msg := placementErr.Error()
			logger.Error(placementErr, "Invalid generation checks-only placement", "name", nemoGuardrails.Name, "namespace", nemoGuardrails.Namespace)
			if _, updateErr := r.updateStatus(ctx, nemoGuardrails, func(saved *nemoguardrailsv1alpha1.NemoGuardrails) {
				utils.SetResourceCondition(&saved.Status.Conditions, "GenerationChecks", invalidGenerationChecksReason, msg, corev1.ConditionFalse)
				utils.SetCompleteCondition(&saved.Status.Conditions, corev1.ConditionFalse, utils.ReconcileFailed, msg)
				saved.Status.Phase = utils.PhaseError
			}); updateErr != nil {
				utils.LogErrorUpdating(ctx, updateErr, "NemoGuardrails status", nemoGuardrails.Name, nemoGuardrails.Namespace)
				return ctrl.Result{}, updateErr
			}
			// enforce internal-only exposure: a rejected checks-only placement must
			// not leave the server published, regardless of spec.exposeRoute. A
			// workload move can publish a Route in the target namespace before
			// Status.WorkloadNamespace catches up, so clean the same namespace set
			// as the deletion path (previous, current target, and CR namespaces).
			if err := r.deleteExposedRoute(ctx, nemoGuardrails, nemoGuardrails.Namespace, previousWorkloadNamespace(nemoGuardrails), r.workloadNamespace(nemoGuardrails)); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{}, nil
		}
		// Clear a previous rejection so a corrected configuration continues through normal readiness reconciliation.
		if cond := utils.GetStatusCondition(nemoGuardrails.Status.Conditions, "GenerationChecksReady"); cond == nil || cond.Status != corev1.ConditionTrue || cond.Reason != validGenerationChecksReason {
			if _, updateErr := r.updateStatus(ctx, nemoGuardrails, func(saved *nemoguardrailsv1alpha1.NemoGuardrails) {
				utils.SetResourceCondition(&saved.Status.Conditions, "GenerationChecks", validGenerationChecksReason, "generation checks-only placement is valid", corev1.ConditionTrue)
				if saved.Status.Phase == utils.PhaseError {
					saved.Status.Phase = utils.PhaseProgressing
				}
			}); updateErr != nil {
				utils.LogErrorUpdating(ctx, updateErr, "NemoGuardrails status", nemoGuardrails.Name, nemoGuardrails.Namespace)
				return ctrl.Result{}, updateErr
			}
		}
	} else if cond := utils.GetStatusCondition(nemoGuardrails.Status.Conditions, "GenerationChecksReady"); cond != nil &&
		(cond.Status != corev1.ConditionTrue || cond.Reason != generationChecksNotApplicableReason) {
		// The resource no longer requests checks-only generation guardrails. Clear
		// whatever the previous reason was (a rejection or a valid placement left
		// over from an earlier annotation) so the status reflects the current spec.
		if _, updateErr := r.updateStatus(ctx, nemoGuardrails, func(saved *nemoguardrailsv1alpha1.NemoGuardrails) {
			utils.SetResourceCondition(&saved.Status.Conditions, "GenerationChecks", generationChecksNotApplicableReason, "generation checks-only guardrails are not enabled", corev1.ConditionTrue)
			if saved.Status.Phase == utils.PhaseError {
				saved.Status.Phase = utils.PhaseProgressing
			}
		}); updateErr != nil {
			utils.LogErrorUpdating(ctx, updateErr, "NemoGuardrails status", nemoGuardrails.Name, nemoGuardrails.Namespace)
			return ctrl.Result{}, updateErr
		}
	}

	// ====== Ensure that old CRs without ExposeRoute are set to ExposeRoute = true ====================================
	if nemoGuardrails.Spec.ExposeRoute == nil {
		exposeRouteTrue := true
		patch := client.MergeFrom(nemoGuardrails.DeepCopy())
		nemoGuardrails.Spec.ExposeRoute = &exposeRouteTrue
		if err := r.Patch(ctx, nemoGuardrails, patch); err != nil {
			utils.LogErrorUpdating(ctx, err, "NemoGuardrails spec", nemoGuardrails.Name, nemoGuardrails.Namespace)
			return ctrl.Result{}, err
		}
		return ctrl.Result{Requeue: true}, nil
	}

	// ====== Resolve the workload namespace ==================================================================================
	targetNamespace := r.workloadNamespace(nemoGuardrails)

	// Surface the capability manifest URL after placement is known so the
	// annotation matches the reconciled Service identity (same-ns or infra).
	// Best-effort only: annotation update failures must not block workload
	// reconcile. The normal success path already requeues, which retries the
	// annotation without failing the operand pass.
	manifestAnnotationFailed := false
	if err := r.ensureManifestAnnotation(ctx, nemoGuardrails, targetNamespace); err != nil {
		utils.LogErrorUpdating(ctx, err, "manifest annotation", nemoGuardrails.Name, nemoGuardrails.Namespace)
		manifestAnnotationFailed = true
	}

	if targetNamespace != nemoGuardrails.Namespace {
		ready, err := r.isWorkloadNamespaceReady(ctx, targetNamespace)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !ready {
			logger.Info("workload namespace not ready, rejecting",
				"desired", targetNamespace)
			_, updateErr := r.updateStatus(ctx, nemoGuardrails, func(saved *nemoguardrailsv1alpha1.NemoGuardrails) {
				msg := fmt.Sprintf("Workload namespace %s does not exist or is not labeled with %s=true",
					targetNamespace, WorkloadNamespaceLabel)
				utils.SetResourceCondition(&saved.Status.Conditions, "Deployment", "WorkloadNamespaceNotReady", msg, corev1.ConditionFalse)
				utils.SetCompleteCondition(&saved.Status.Conditions, corev1.ConditionFalse, "WorkloadNamespaceNotReady", msg)
				saved.Status.Phase = utils.PhaseError
			})
			if updateErr != nil {
				return ctrl.Result{}, updateErr
			}
			if nemoGuardrails.Spec.ExposeRoute != nil && !*nemoGuardrails.Spec.ExposeRoute {
				if err := r.deleteExposedRoute(ctx, nemoGuardrails, previousWorkloadNamespace(nemoGuardrails), nemoGuardrails.Namespace); err != nil {
					return ctrl.Result{}, err
				}
			}
			return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
		}
	}
	identity := newWorkloadIdentity(nemoGuardrails, targetNamespace)
	if err := r.releasePreviousWorkload(ctx, nemoGuardrails, targetNamespace); err != nil {
		return ctrl.Result{}, err
	}

	// ====== Deploy the CA bundle configmap ============================================================================
	caBundleConfigMapName := identity.Name + "-ca-bundle"
	_, _, err = utils.ReconcileConfigMapInNamespace(ctx, r.Client, nemoGuardrails, caBundleConfigMapName, targetNamespace, constants.Version, caBundleTemplate, templateParser.ParseResource, identity.Name)
	if err != nil {
		utils.LogErrorReconciling(ctx, err, "configmap", caBundleConfigMapName, nemoGuardrails.Namespace)
		return ctrl.Result{}, err
	}

	// ====== Load available CA configs and create a unified CA bundle ===================================================
	caBundleInitContainerConfig, configMapsToMount, caStatus := r.LoadCAConfigs(ctx, logger, *nemoGuardrails, targetNamespace)
	nemoGuardrails.Status.CA = caStatus
	if err := r.updateCAStatusWithRetry(ctx, req.NamespacedName, caStatus); err != nil {
		utils.LogErrorUpdating(ctx, err, "CA status", nemoGuardrails.Name, nemoGuardrails.Namespace)
		return ctrl.Result{}, err
	}

	// ====== Deploy kube-rbac-proxy configmap if needed ================================================================
	if utils.RequiresAuth(nemoGuardrails) {
		_, _, err := utils.ReconcileConfigMapInNamespace(ctx, r.Client, nemoGuardrails, GetRBACConfigName(identity.Name, false), targetNamespace, constants.Version, "kube-rbac-proxy-config.tmpl.yaml", templateParser.ParseResource, identity.Name)
		if err != nil {
			return ctrl.Result{}, err
		}
		_, _, err = utils.ReconcileConfigMapInNamespace(ctx, r.Client, nemoGuardrails, GetRBACConfigName(identity.Name, true), targetNamespace, constants.Version, "kube-rbac-proxy-admin-config.tmpl.yaml", templateParser.ParseResource, identity.Name)
		if err != nil {
			return ctrl.Result{}, err
		}

		// create auth serviceaccount
		if err := utils.ReconcileServiceAccountInNamespace(ctx, r.Client, nemoGuardrails, targetNamespace, identity.ServiceAccount); err != nil {
			return ctrl.Result{}, err
		}

		// create auth CRB
		if err := utils.ReconcileAuthDelegatorClusterRoleBindingInNamespace(ctx, r.Client, nemoGuardrails, targetNamespace, identity.ServiceAccount); err != nil {
			return ctrl.Result{}, err
		}
	}

	// ====== Reconcile the operand NetworkPolicy =========================================================================
	// The policy is reconciled before any Deployment creation or update so the
	// allow rules exist before Pods are created in the workload namespace. CNI
	// enforcement propagation is asynchronous.
	if err := r.reconcileNetworkPolicy(ctx, nemoGuardrails, targetNamespace); err != nil {
		r.reportNetworkPolicyFailure(ctx, nemoGuardrails, err)
		return ctrl.Result{}, err
	}
	r.reportNetworkPolicyReady(ctx, nemoGuardrails)

	// ====== Copy referenced secrets to workload namespace ===============================================================
	if err := r.ensureReferencedSecretsInNamespace(ctx, nemoGuardrails, targetNamespace); err != nil {
		utils.LogErrorReconciling(ctx, err, "referenced secrets", nemoGuardrails.Name, targetNamespace)
		return ctrl.Result{}, err
	}

	// ====== Create deployment ========================================================================================
	// Sidecars are rendered only when auth is enabled, so an unusable proxy TLS
	// profile is not a proxy-free workload's problem. When they are rendered the
	// Deployment call below fails; report that on the resource instead of leaving
	// the previous Complete=True condition behind.
	useAuthProxy := utils.RequiresAuth(nemoGuardrails)
	if useAuthProxy {
		if tlsErr := pkgtls.CurrentProxyTLSArgumentsError(); tlsErr != nil {
			message := fmt.Sprintf("%s: %v", pkgtls.ProxyTLSProfileUnsupportedMessage, tlsErr)
			if _, updateErr := r.updateStatus(ctx, nemoGuardrails, func(saved *nemoguardrailsv1alpha1.NemoGuardrails) {
				utils.SetResourceCondition(&saved.Status.Conditions, "Deployment", pkgtls.ReasonProxyTLSProfileUnsupported, message, corev1.ConditionFalse)
				utils.SetCompleteCondition(&saved.Status.Conditions, corev1.ConditionFalse, pkgtls.ReasonProxyTLSProfileUnsupported, message)
				saved.Status.Phase = utils.PhaseError
			}); updateErr != nil {
				return ctrl.Result{}, updateErr
			}
			if r.Recorder != nil {
				r.Recorder.Event(nemoGuardrails, corev1.EventTypeWarning, pkgtls.ReasonProxyTLSProfileUnsupported, message)
			}
			return ctrl.Result{}, fmt.Errorf("%s: %w", pkgtls.ProxyTLSProfileUnsupportedMessage, tlsErr)
		}
	}
	existingDeployment := &appsv1.Deployment{}
	err = r.Get(ctx, types.NamespacedName{Name: identity.Name, Namespace: targetNamespace}, existingDeployment)
	if err != nil && errors.IsNotFound(err) {
		// Create a new deployment
		deployment, err := r.createDeployment(ctx, nemoGuardrails, caBundleInitContainerConfig, configMapsToMount)
		if err != nil {
			return ctrl.Result{}, err
		}

		utils.LogInfoCreating(ctx, "deployment", nemoGuardrails.Name, nemoGuardrails.Namespace)
		err = r.Create(ctx, deployment)
		if err != nil {
			utils.LogErrorCreating(ctx, err, "deployment", deployment.Name, deployment.Namespace)
			return ctrl.Result{}, err
		}
	} else if err != nil {
		utils.LogErrorRetrieving(ctx, err, "deployment", nemoGuardrails.Name, nemoGuardrails.Namespace)
		return ctrl.Result{}, err
	} else {
		// Deployment exists - update only if the spec actually changed
		deployment, err := r.createDeployment(ctx, nemoGuardrails, caBundleInitContainerConfig, configMapsToMount)
		if err != nil {
			return ctrl.Result{}, err
		}

		if !equality.Semantic.DeepEqual(existingDeployment.Spec, deployment.Spec) {
			existingDeployment.Spec = deployment.Spec
			err = r.Update(ctx, existingDeployment)
			if err != nil {
				utils.LogErrorUpdating(ctx, err, "deployment", existingDeployment.Name, existingDeployment.Namespace)
				return ctrl.Result{}, err
			}
		}
	}

	// ====== Reconcile Service ===========================================================================================
	serviceConfig := utils.ServiceConfig{
		Name:          identity.Name,
		Namespace:     targetNamespace,
		Owner:         nemoGuardrails,
		Version:       constants.Version,
		UseAuthProxy:  useAuthProxy,
		ChecksOnly:    generationChecksOnly(nemoGuardrails),
		WorkloadName:  identity.Name,
		SelectorName:  identity.Selector,
		PortName:      identity.PortName,
		AdminPortName: identity.AdminPortName,
	}
	err = utils.EnsureService(ctx, r.Client, nemoGuardrails, serviceConfig, serviceTemplate, templateParser.ParseResource)
	if err != nil {
		utils.LogErrorReconciling(ctx, err, "service", serviceConfig.Name, serviceConfig.Namespace)
		return ctrl.Result{}, err
	}

	// ====== Reconcile Route ==========================================================================================
	if nemoGuardrails.Spec.ExposeRoute != nil && *nemoGuardrails.Spec.ExposeRoute == true {
		termination := utils.Edge
		if utils.RequiresAuth(nemoGuardrails) {
			termination = utils.Reencrypt
		}
		routeName := identity.Name
		routeConfig := utils.RouteConfig{
			Name:        &routeName,
			PortName:    identity.PortName,
			ServiceName: identity.Name,
			Namespace:   &targetNamespace,
			Termination: utils.StringPointer(termination),
		}
		err = utils.ReconcileRoute(ctx, r.Client, nemoGuardrails, routeConfig, routeTemplate, templateParser.ParseResource)
		if err != nil {
			utils.LogErrorReconciling(ctx, err, "route", nemoGuardrails.Name, nemoGuardrails.Namespace)
			return ctrl.Result{}, err
		}
	} else {
		if err := r.deleteExposedRoute(ctx, nemoGuardrails, targetNamespace, previousWorkloadNamespace(nemoGuardrails)); err != nil {
			return ctrl.Result{}, err
		}
	}
	if err := r.retireUnscopedNames(ctx, nemoGuardrails, targetNamespace); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.releaseReadyWorkload(ctx, nemoGuardrails, targetNamespace); err != nil {
		return ctrl.Result{}, err
	}

	// ====== Finalize reconciliation ==================================================================================
	_, updateErr := r.reconcileStatuses(ctx, nemoGuardrails, targetNamespace)
	if updateErr != nil {
		return ctrl.Result{}, updateErr
	}
	result := ctrl.Result{Requeue: true, RequeueAfter: 30 * time.Second}
	if manifestAnnotationFailed {
		// Explicit requeue path when only the best-effort annotation failed.
		logger.Info("requeueing to retry best-effort manifest annotation update")
	}
	return result, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *NemoGuardrailsReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&nemoguardrailsv1alpha1.NemoGuardrails{}).
		// The operand policy lives in the workload namespace, which may differ
		// from the custom resource namespace, so a controller reference cannot
		// always be set. An explicit mapping watch on the managed marker and the
		// owner annotations covers both placements and recreates deleted
		// policies without competing with another field manager.
		Watches(&networkingv1.NetworkPolicy{}, handler.EnqueueRequestsFromMapFunc(r.enqueueNemoFromNetworkPolicy), builder.WithPredicates(predicate.NewPredicateFuncs(hasNemoNetworkPolicyIdentity))).
		// Watch for changes to ConfigMaps referenced by NemoGuardrails CRs.
		// OnlyMetadata caches only object metadata (~1KB each) instead of full
		// objects, preventing OOM when many ConfigMaps exist cluster-wide.
		Watches(
			&corev1.ConfigMap{},
			handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []ctrl.Request {
				var requests []ctrl.Request
				var nemoGuardrailsList nemoguardrailsv1alpha1.NemoGuardrailsList
				if err := r.List(ctx, &nemoGuardrailsList, &client.ListOptions{Namespace: obj.GetNamespace()}); err != nil {
					return nil
				}
				for _, ng := range nemoGuardrailsList.Items {
					for _, nemoConfig := range ng.Spec.NemoConfigs {
						for _, cmName := range nemoConfig.ConfigMaps {
							if cmName == obj.GetName() {
								requests = append(requests, ctrl.Request{
									NamespacedName: types.NamespacedName{
										Name:      ng.Name,
										Namespace: ng.Namespace,
									},
								})
							}
						}
					}
				}
				return requests
			}),
			builder.WithPredicates(predicate.Or(
				predicate.AnnotationChangedPredicate{},
				predicate.ResourceVersionChangedPredicate{},
				predicate.GenerationChangedPredicate{},
			)),
			builder.OnlyMetadata,
		).
		Complete(r)
}

// The registered function to set up NEMO-GUARDRAILS controller
func ControllerSetUp(mgr manager.Manager, ns, configmap string, recorder record.EventRecorder) error {
	return (&NemoGuardrailsReconciler{
		Client:    mgr.GetClient(),
		Scheme:    mgr.GetScheme(),
		Namespace: ns,
		Recorder:  recorder,
	}).SetupWithManager(mgr)
}
