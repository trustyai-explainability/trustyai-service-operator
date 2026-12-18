package trustyaimodule

import (
	"context"
	"fmt"
	"strings"
	"time"

	common "github.com/opendatahub-io/odh-platform-utilities/api/common"
	"github.com/opendatahub-io/odh-platform-utilities/pkg/cluster"
	"github.com/opendatahub-io/odh-platform-utilities/pkg/controller/action"
	"github.com/opendatahub-io/odh-platform-utilities/pkg/controller/conditions"
	"github.com/opendatahub-io/odh-platform-utilities/pkg/controller/precondition"
	"github.com/opendatahub-io/odh-platform-utilities/pkg/deploy"
	statusPkg "github.com/opendatahub-io/odh-platform-utilities/pkg/status"
	platformv1alpha1 "github.com/trustyai-explainability/trustyai-operator-module/pkg/apis/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// Version is the operator version, injected at build time via -ldflags.
var Version = "unknown"

// TrustyAIModuleReconciler reconciles TrustyAI module objects.
type TrustyAIModuleReconciler struct {
	client.Client
	Scheme                *runtime.Scheme
	Namespace             string
	ManifestsTemplatePath string
	Deployer              *deploy.Deployer
	EventRecorder         record.EventRecorder
	SkipDependencyChecks  bool // set to true in tests to skip external dependency checks
}

// +kubebuilder:rbac:groups=components.platform.opendatahub.io,resources=trustyais,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=components.platform.opendatahub.io,resources=trustyais/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=components.platform.opendatahub.io,resources=trustyais/finalizers,verbs=update
// +kubebuilder:rbac:groups=serving.kserve.io,resources=inferenceservices,verbs=get;list
// +kubebuilder:rbac:groups=monitoring.coreos.com,resources=prometheuses,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch;update
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;patch
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;list;watch;create;patch
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;patch
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=rolebindings,verbs=get;list;watch;create;patch
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterrolebindings,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch;create;update;patch;delete

func (r *TrustyAIModuleReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	module := &platformv1alpha1.TrustyAI{}
	if err := r.Get(ctx, req.NamespacedName, module); err != nil {
		if errors.IsNotFound(err) {
			logger.Info("TrustyAI module resource not found. Ignoring since object must be deleted")
			return ctrl.Result{}, nil
		}
		logger.Error(err, "Failed to get TrustyAI module")
		return ctrl.Result{}, err
	}

	logger.Info("Reconciling TrustyAI module", "name", module.Name)

	if module.DeletionTimestamp != nil {
		return r.handleDeletion(ctx, module)
	}

	if !controllerutil.ContainsFinalizer(module, FinalizerName) {
		controllerutil.AddFinalizer(module, FinalizerName)
		if err := r.Update(ctx, module); err != nil {
			logger.Error(err, "Failed to add finalizer")
			return ctrl.Result{}, err
		}
		logger.Info("Added finalizer to TrustyAI module")
		r.EventRecorder.Event(module, "Normal", "FinalizerAdded", "Finalizer added to TrustyAI module")
		return ctrl.Result{Requeue: true}, nil
	}

	if module.Spec.ManagementState == common.Removed {
		return r.handleRemoval(ctx, module)
	}

	if err := r.adoptInTreeResources(ctx, module); err != nil {
		logger.Error(err, "Failed to adopt in-tree resources")
		r.EventRecorder.Event(module, "Warning", "MigrationFailed", fmt.Sprintf("SSA adoption failed: %v", err))

		condMgr := r.newConditionManager(module)
		condMgr.MarkFalse(string(common.ConditionTypeProvisioningSucceeded),
			conditions.WithReason("MigrationFailed"),
			conditions.WithMessage("SSA adoption failed: %v", err),
			conditions.WithObservedGeneration(module.Generation),
		)
		module.Status.ObservedGeneration = module.Generation
		condMgr.Sort()
		if updateErr := r.persistStatus(ctx, module); updateErr != nil {
			logger.Error(updateErr, "Failed to update status after migration failure")
		}
		return ctrl.Result{}, err
	}

	module.Status.ObservedGeneration = module.Generation
	if module.Status.Phase == "" {
		module.Status.Phase = common.PhaseNotReady
	}

	// An empty enabledServices object means that all TrustyAI service workloads
	// are enabled for platform-managed module CRs, which do not currently
	// project per-service selections.
	enabledServices := effectiveEnabledServices(module.Spec.EnabledServices, module.Spec.MCPGuardrailsMode)

	// Build the condition manager for this reconcile cycle.
	condMgr := r.newConditionManager(module)

	// Run pre-conditions (dependency checks) unless explicitly skipped (test mode).
	if !r.SkipDependencyChecks {
		rr := &action.ReconciliationRequest{
			Client:     r.Client,
			Instance:   module,
			Conditions: condMgr,
		}
		// The optional serving API is reported before the required gate is
		// consulted, so a stopped reconcile still refreshes the observation:
		// installing or removing KServe while Prometheus is missing used to leave
		// whatever the last successful pass wrote. Reporting it is an observation
		// and nothing more; it never stops, starts or resumes reconciliation, and
		// only the Prometheus precondition below decides that.
		reportServingAPI(ctx, r.Client, module, condMgr)

		if stop := precondition.RunAll(ctx, rr, cluster.ClusterType(""), modulePreConditions); stop {
			module.Status.Phase = common.PhaseNotReady
			module.Status.ObservedGeneration = module.Generation
			condMgr.Sort()
			if err := r.persistStatus(ctx, module); err != nil {
				logger.Error(err, "Failed to update status after dependency check")
				return ctrl.Result{}, err
			}
			logger.Info("Blocking deployment due to missing dependencies")
			return ctrl.Result{RequeueAfter: time.Duration(DefaultRequeueInterval) * time.Second}, nil
		}
		// The pinned precondition library omits metadata for successful checks.
		if dependency := condMgr.GetCondition(ConditionTypeDependenciesAvailable); dependency != nil && dependency.Status == metav1.ConditionTrue {
			dependency.Reason = "PreConditionSucceeded"
			dependency.Message = "At least one Prometheus instance exists"
			dependency.Severity = common.ConditionSeverityError
			conditions.SetStatusCondition(module, *dependency)
		}
	} else {
		condMgr.MarkTrue(ConditionTypeDependenciesAvailable,
			conditions.WithReason("ChecksSkipped"),
			conditions.WithMessage("Dependency checks skipped (test mode)"),
			conditions.WithObservedGeneration(module.Generation),
		)
		// Unknown rather than True: the API was not read, so calling it available
		// would be a claim the run did not make.
		condMgr.MarkUnknown(ConditionTypeKServeAvailable,
			conditions.WithReason("ChecksSkipped"),
			conditions.WithMessage("Dependency checks skipped (test mode)"),
			conditions.WithObservedGeneration(module.Generation),
		)
		setPrometheusAvailability(module, metav1.ConditionUnknown, "ChecksSkipped", "Dependency checks skipped (test mode)")
	}

	if err := r.reconcileComponent(ctx, module, condMgr, enabledServices); err != nil {
		logger.Error(err, "Failed to deploy workload operator")
		module.Status.ObservedGeneration = module.Generation
		condMgr.Sort()
		if updateErr := r.persistStatus(ctx, module); updateErr != nil {
			logger.Error(updateErr, "Failed to update status after deploy failure")
		}
		return ctrl.Result{}, err
	}

	if err := r.reconcileConfigMap(ctx, module); err != nil {
		logger.Error(err, "Failed to reconcile DSC ConfigMap")
		return ctrl.Result{}, err
	}

	r.updateHealthStatus(ctx, module, condMgr, enabledServices)
	r.updateReleases(module)
	if err := r.updatePlatformRelease(ctx, module); err != nil {
		logger.Error(err, "Failed to update platform release")
	}

	module.Status.ObservedGeneration = module.Generation
	condMgr.Sort()
	if err := r.persistStatus(ctx, module); err != nil {
		logger.Error(err, "Failed to update TrustyAI module status")
		return ctrl.Result{}, err
	}
	r.EventRecorder.Event(module, corev1.EventTypeNormal, EventReasonStatusUpdated,
		fmt.Sprintf("Module status updated, phase: %s", module.Status.Phase))

	return ctrl.Result{RequeueAfter: time.Duration(DefaultRequeueInterval) * time.Second}, nil
}

// newConditionManager creates a conditions.Manager bound to module, pre-registering
// the standard set of condition types used by TrustyAI.
func (r *TrustyAIModuleReconciler) newConditionManager(module *platformv1alpha1.TrustyAI) *conditions.Manager {
	return conditions.NewManager(
		module,
		string(common.ConditionTypeReady),
		string(common.ConditionTypeProvisioningSucceeded),
		string(common.ConditionTypeDegraded),
		ConditionTypeDependenciesAvailable,
	)
}

func (r *TrustyAIModuleReconciler) handleDeletion(ctx context.Context, module *platformv1alpha1.TrustyAI) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	if controllerutil.ContainsFinalizer(module, FinalizerName) {
		logger.Info("Performing cleanup for TrustyAI module")
		r.EventRecorder.Event(module, "Normal", "Cleanup", "Starting cleanup for TrustyAI module")

		if err := r.cleanupModuleResources(ctx); err != nil {
			logger.Error(err, "Failed to clean up module resources")
			r.EventRecorder.Event(module, "Warning", "CleanupFailed", "Failed to clean up module resources")
			return ctrl.Result{}, err
		}

		controllerutil.RemoveFinalizer(module, FinalizerName)
		if err := r.Update(ctx, module); err != nil {
			logger.Error(err, "Failed to remove finalizer")
			return ctrl.Result{}, err
		}
		logger.Info("Removed finalizer from TrustyAI module")
		r.EventRecorder.Event(module, "Normal", "FinalizerRemoved", "Finalizer removed from TrustyAI module")
	}

	return ctrl.Result{}, nil
}

func (r *TrustyAIModuleReconciler) handleRemoval(ctx context.Context, module *platformv1alpha1.TrustyAI) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	logger.Info("TrustyAI module is in Removed state, tearing down deployed resources")

	if err := r.cleanupModuleResources(ctx); err != nil {
		logger.Error(err, "Failed to clean up module resources in Removed state")
		r.EventRecorder.Event(module, "Warning", "CleanupFailed", "Failed to clean up module resources")
		return ctrl.Result{}, err
	}

	condMgr := r.newConditionManager(module)
	condMgr.MarkFalse(string(common.ConditionTypeReady),
		conditions.WithReason("ModuleRemoved"),
		conditions.WithMessage("Module management state is set to Removed"),
		conditions.WithObservedGeneration(module.Generation),
	)
	condMgr.MarkFalse(string(common.ConditionTypeProvisioningSucceeded),
		conditions.WithReason("ModuleRemoved"),
		conditions.WithMessage("Module management state is set to Removed"),
		conditions.WithObservedGeneration(module.Generation),
	)
	condMgr.MarkFalse(string(common.ConditionTypeDegraded),
		conditions.WithReason("ModuleRemoved"),
		conditions.WithMessage("Module is not deployed"),
		conditions.WithObservedGeneration(module.Generation),
		conditions.WithSeverity(common.ConditionSeverityInfo),
	)

	module.Status.Phase = common.PhaseNotReady
	module.Status.ObservedGeneration = module.Generation
	condMgr.Sort()
	if err := r.persistStatus(ctx, module); err != nil {
		logger.Error(err, "Failed to update TrustyAI module status")
		return ctrl.Result{}, err
	}
	r.EventRecorder.Event(module, corev1.EventTypeNormal, EventReasonRemoved,
		"Module management state is Removed; reconciliation skipped")

	return ctrl.Result{}, nil
}

func effectiveEnabledServices(es platformv1alpha1.EnabledServices, mcpMode bool) platformv1alpha1.EnabledServices {
	if mcpMode {
		return platformv1alpha1.EnabledServices{NemoGuardrails: true}
	}
	// LMES is a deprecated, inert token: it contributes no service, so an
	// LMES-only selection is equivalent to an empty selection and both get
	// the default service set. Resolving the defaults here keeps the
	// deployment args (enabledServiceNames) and the operand health checks
	// (buildHealthCheckers) working from the same services instead of
	// diverging when only LMES is set.
	if es.TAS || es.EvalHub || es.NemoGuardrails {
		return es
	}
	return platformv1alpha1.EnabledServices{
		TAS:            true,
		EvalHub:        true,
		NemoGuardrails: true,
	}
}

// persistStatus normalizes conditions before writing status. Older platform
// versions validate reason, message, and lastTransitionTime as required
// fields, while the current common API intentionally makes them optional.
// Keeping the emitted status complete lets this module work with either CRD
// schema and avoids masking the original reconciliation error with a status
// validation error.
func (r *TrustyAIModuleReconciler) persistStatus(ctx context.Context, module *platformv1alpha1.TrustyAI) error {
	for i := range module.Status.Conditions {
		condition := &module.Status.Conditions[i]
		if condition.LastTransitionTime.IsZero() {
			condition.LastTransitionTime = metav1.Now()
		}
		if condition.Reason == "" {
			condition.Reason = "ConditionNotSet"
		}
		if condition.Message == "" {
			condition.Message = "Condition has not been evaluated"
		}
	}

	desired := module.Status.DeepCopy()
	return statusPkg.Update(ctx, r.Client, module, func(o *platformv1alpha1.TrustyAI) {
		o.Status = *desired
	})
}

func (r *TrustyAIModuleReconciler) buildHealthCheckers(es platformv1alpha1.EnabledServices) []ServiceHealthChecker {
	var checkers []ServiceHealthChecker
	// A nil deployer is used by unit tests and reconciliation paths that do not
	// manage workloads. In a real module reconciliation, verify the operator
	// Deployment before evaluating optional operand instances.
	if r.Deployer != nil {
		checkers = append(checkers, NewOperatorHealthChecker(r.Client, r.Namespace))
	}
	if es.TAS {
		checkers = append(checkers, NewOperandHealthChecker("TAS", r.Client))
	}
	if es.EvalHub {
		checkers = append(checkers, NewOperandHealthChecker("EVALHUB", r.Client))
	}
	if es.NemoGuardrails {
		checkers = append(checkers, NewOperandHealthChecker("NEMO_GUARDRAILS", r.Client))
	}
	return checkers
}

func (r *TrustyAIModuleReconciler) updateHealthStatus(
	ctx context.Context,
	module *platformv1alpha1.TrustyAI,
	condMgr *conditions.Manager,
	es platformv1alpha1.EnabledServices,
) {
	logger := log.FromContext(ctx)

	prevDegraded := false
	if degradedCond := condMgr.GetCondition(string(common.ConditionTypeDegraded)); degradedCond != nil {
		prevDegraded = degradedCond.Status == metav1.ConditionTrue
	}

	healthCheckers := r.buildHealthCheckers(es)
	allHealthy := true
	anyDegraded := false
	anyUnknown := false
	var unhealthyReasons []string

	for _, checker := range healthCheckers {
		result := checker.Check(ctx)
		if !result.Healthy {
			allHealthy = false
			unhealthyReasons = append(unhealthyReasons, fmt.Sprintf("%s: %s", checker.Name(), result.Reason))
			logger.Info("Service not ready", "service", checker.Name(), "reason", result.Reason, "degraded", result.Degraded)
		}
		if result.Degraded {
			anyDegraded = true
		}
		if result.Unknown {
			anyUnknown = true
		}
	}

	prevPhase := module.Status.Phase

	if allHealthy {
		module.Status.Phase = common.PhaseReady
		condMgr.MarkTrue(string(common.ConditionTypeReady),
			conditions.WithReason("AllServicesHealthy"),
			conditions.WithMessage("All enabled services are healthy"),
			conditions.WithObservedGeneration(module.Generation),
		)
		condMgr.MarkTrue(string(common.ConditionTypeProvisioningSucceeded),
			conditions.WithReason("ProvisioningComplete"),
			conditions.WithMessage("Module provisioning completed successfully"),
			conditions.WithObservedGeneration(module.Generation),
		)
		condMgr.MarkFalse(string(common.ConditionTypeDegraded),
			conditions.WithReason("FullyFunctional"),
			conditions.WithMessage("All services are fully functional"),
			conditions.WithObservedGeneration(module.Generation),
			conditions.WithSeverity(common.ConditionSeverityInfo),
		)
	} else {
		module.Status.Phase = common.PhaseNotReady
		condMgr.MarkTrue(string(common.ConditionTypeProvisioningSucceeded),
			conditions.WithReason("ProvisioningComplete"),
			conditions.WithMessage("Module manifests applied; waiting for enabled operand instances"),
			conditions.WithObservedGeneration(module.Generation),
		)

		if anyDegraded {
			condMgr.MarkTrue(string(common.ConditionTypeDegraded),
				conditions.WithReason("OperandUnhealthy"),
				conditions.WithMessage("One or more operand instances are unhealthy: %s", strings.Join(unhealthyReasons, "; ")),
				conditions.WithObservedGeneration(module.Generation),
			)
		} else {
			condMgr.MarkFalse(string(common.ConditionTypeDegraded),
				conditions.WithReason("WaitingForOperands"),
				conditions.WithMessage("Waiting for enabled operand instances: %s", strings.Join(unhealthyReasons, "; ")),
				conditions.WithObservedGeneration(module.Generation),
				conditions.WithSeverity(common.ConditionSeverityInfo),
			)
		}
		// Mark Ready after the dependent conditions. The conditions manager
		// aggregates dependents into Ready, so this final write preserves the
		// module-level readiness result for both waiting and failed operands.
		if anyUnknown && !anyDegraded {
			condMgr.MarkUnknown(string(common.ConditionTypeReady),
				conditions.WithReason("OperandHealthUnknown"),
				conditions.WithMessage("%s", strings.Join(unhealthyReasons, "; ")),
				conditions.WithObservedGeneration(module.Generation),
			)
		} else {
			condMgr.MarkFalse(string(common.ConditionTypeReady),
				conditions.WithReason("ServicesNotReady"),
				conditions.WithMessage("%s", strings.Join(unhealthyReasons, "; ")),
				conditions.WithObservedGeneration(module.Generation),
			)
		}
	}

	logger.Info("Updated health status", "phase", module.Status.Phase)

	if prevPhase != module.Status.Phase || prevDegraded != anyDegraded {
		if allHealthy {
			r.EventRecorder.Event(module, "Normal", "HealthCheckPassed", "All enabled services are healthy")
		} else if anyDegraded {
			r.EventRecorder.Event(module, "Warning", "HealthCheckFailed", "One or more operand instances are unhealthy")
		} else {
			r.EventRecorder.Event(module, "Normal", "HealthCheckWaiting", "Waiting for enabled operand instances")
		}
	}
}

func (r *TrustyAIModuleReconciler) updateReleases(module *platformv1alpha1.TrustyAI) {
	module.Status.SetRelease(common.ComponentRelease{
		Name:    "trustyai-operator-module",
		Version: Version,
	})
}

// reconcileComponent renders the Kustomize overlay for the trustyai-service-operator
// and SSA-applies all resources into the cluster. Overlay selection changes are
// applied on the next reconciliation; resources omitted by the selected
// overlay are not deleted during a mode switch. On failure it marks
// ConditionTypeProvisioningSucceeded False and returns the error so the caller
// can persist status and requeue. On success it returns nil and lets
// updateHealthStatus own the condition.
//
// When r.Deployer is nil the method is a no-op (test mode or stub manifests).
func (r *TrustyAIModuleReconciler) reconcileComponent(
	ctx context.Context,
	module *platformv1alpha1.TrustyAI,
	condMgr *conditions.Manager,
	es platformv1alpha1.EnabledServices,
) error {
	if r.Deployer == nil {
		return nil
	}

	objs, err := RenderManifests(ctx, r.ManifestsTemplatePath, r.Namespace, module.Spec.MCPGuardrailsMode)
	if err != nil {
		condMgr.MarkFalse(string(common.ConditionTypeProvisioningSucceeded),
			conditions.WithReason("RenderFailed"),
			conditions.WithMessage("Failed to render operator manifests: %v", err),
			conditions.WithObservedGeneration(module.Generation),
		)
		return err
	}

	if len(objs) == 0 {
		return nil
	}

	if err := injectEnabledServices(objs, es); err != nil {
		condMgr.MarkFalse(string(common.ConditionTypeProvisioningSucceeded),
			conditions.WithReason("RenderFailed"),
			conditions.WithMessage("Failed to configure enabled services: %v", err),
			conditions.WithObservedGeneration(module.Generation),
		)
		return err
	}

	if err := r.Deployer.Deploy(ctx, deploy.DeployInput{
		Client:    r.Client,
		Owner:     module,
		Release:   deploy.ReleaseInfo{Version: Version},
		Resources: objs,
	}); err != nil {
		condMgr.MarkFalse(string(common.ConditionTypeProvisioningSucceeded),
			conditions.WithReason("DeployFailed"),
			conditions.WithMessage("Failed to deploy operator resources: %v", err),
			conditions.WithObservedGeneration(module.Generation),
		)
		return err
	}

	return nil
}

func (r *TrustyAIModuleReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1alpha1.TrustyAI{}).
		Owns(&corev1.ServiceAccount{}).
		Owns(&corev1.Service{}).
		Owns(&appsv1.Deployment{}).
		Owns(&rbacv1.RoleBinding{}).
		// The module renders the workload operator's NetworkPolicies as part of its
		// operand manifest set, so they are operand policies under
		// ODH-ADR-Operator-0016: deleting one must enqueue a reconcile instead of
		// waiting for the periodic requeue.
		Owns(&networkingv1.NetworkPolicy{}).
		Complete(r)
}
