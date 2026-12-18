/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package evalhub

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/trustyai-explainability/trustyai-service-operator/pkg/tracing"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/transport"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// Labels and annotations aligned with EvalHub Kubernetes runtime
// (see eval-hub internal/eval_hub/runtimes/k8s/job_builders.go).
const (
	evalHubAppLabel              = "app"
	evalHubAppValue              = "evalhub"
	evalHubComponentLabel        = "component"
	evalHubComponentValue        = "evaluation-job"
	evalHubJobIDLabel            = "job_id"
	evalHubProviderIDLabel       = "provider_id"
	evalHubBenchmarkIDLabel      = "benchmark_id"
	evalHubBenchmarkIndexLabel   = "benchmark_index"
	evalHubBenchmarkIDAnnotation = "eval-hub.github.io/benchmark_id"
	// EvalHub CR identity for evalHubBaseURLFromJob (set by eval-hub job_builders; must match eval-hub).
	evalHubInstanceNameLabel      = "evalhub_instance_name"
	evalHubInstanceNamespaceLabel = "evalhub_instance_namespace"
	// annotationFailurePending: in-flight until the remote outcome is resolved.
	annotationFailureRequest = "trustyai.opendatahub.io/evalhub-failure-request"
	annotationFailurePending = "trustyai.opendatahub.io/evalhub-failure-pending"
	// A rejected report is not pending or delivered. Clear this annotation after
	// correcting the request metadata or service configuration to retry explicitly.
	annotationFailureRejected = "trustyai.opendatahub.io/evalhub-failure-rejected"
	// Preserve known diagnostics independently of a rejected request's identity.
	annotationFailureDiagnostic = "trustyai.opendatahub.io/evalhub-failure-diagnostic"
	// A superseded report cannot be applied: EvalHub holds a terminal result for
	// the evaluation or benchmark, so re-reporting can never succeed. Unlike a
	// rejection, this outcome is persisted to stop the reconciler re-POSTing the
	// same failure on every Job update. Clear this annotation to retry explicitly.
	// Clearing the marker retries only an otherwise eligible, unlabelled terminal
	// Job; a Job retaining the server's Failed phase label remains blocked by the
	// phase guard in Reconcile. The guard is bypassed only by retry metadata that
	// accompanies the clearing (a saved diagnostic or a conditional request), or by
	// a confirmed server acceptance. Clearing the marker alone never overrides the
	// phase guard, and there is no supported retry operation that overrides it
	// without removing the server's Failed label; to retry such a Job, restore
	// retry metadata (or clear the label) instead of only clearing this annotation.
	annotationFailureSuperseded            = "trustyai.opendatahub.io/evalhub-failure-superseded"
	annotationFailureAccepted              = "trustyai.opendatahub.io/evalhub-failure-accepted"
	annotationFailureMessage               = "trustyai.opendatahub.io/evalhub-failure-message"
	annotationFailureReported              = "trustyai.opendatahub.io/evalhub-failure-reported"
	annotationImagePullBackOffObservations = "trustyai.opendatahub.io/evalhub-imagepullbackoff-observations"
	httpHeaderTenant                       = "X-Tenant"
	eventsPathFmt                          = "%s/api/v1/evaluations/jobs/%s/events"
	evalHubJobPathFmt                      = "%s/api/v1/evaluations/jobs/%s"
	messageCodeRuntimeFailure              = "RUNTIME_FAILURE"
	failurePreconditionNonterminal         = "nonterminal"
	// messageCodeQueueError is used when reporting EvalHub benchmark failure from a Kueue Workload
	// with QuotaReserved=False and Reason=Inadmissible (see evaluation_failed_kueue_workloads_reconciler.go).
	messageCodeQueueError = "queue_error"
	// openshiftServiceCAMountPath: PEM for the OpenShift service signing CA (trust in-cluster *.svc HTTPS, e.g. EvalHub).
	// Appended to the HTTP client root CAs; the in-cluster SA transport defaults to apiserver trust only.
	openshiftServiceCAMountPath = "/var/run/secrets/kubernetes.io/serviceaccount/service-ca.crt"
	// evalHubExtraCABundleEnv, if set, is a filesystem path to additional PEM CA certs (optional).
	evalHubExtraCABundleEnv = "TRUSTYAI_EVALHUB_HTTP_EXTRA_CA_BUNDLE"
	adapterContainerName    = "adapter"
	initContainerName       = "init"
	sidecarContainerName    = "sidecar"
)

// Job lifecycle label and annotation stamped by the operator on infrastructure failures.
// The same label is also set by the EvalHub server; the operator checks it to prevent duplicate Events.
const (
	labelEvaluationPhase       = "trustyai.opendatahub.io/evaluation-phase"
	labelEvaluationPhaseFailed = "Failed"
	annotationEvaluationStatus = "trustyai.opendatahub.io/evaluation-status"
	// eventReasonEvaluationFailed matches the reason used by server-emitted Events; source.component
	// distinguishes operator vs server (set automatically by the EventRecorder).
	eventReasonEvaluationFailed = "EvaluationFailed"
)

// evalHubEvaluationJobFailureControllerName matches ctrl.NewControllerManagedBy(mgr).Named(...) for logs and registration.
const evalHubEvaluationJobFailureControllerName = "evalhub-evaluation-job-failure"

// failureWatcherLogFields returns stable key/value pairs for every log line from this reconciler.
// JSON logs: filter with evalhub_watcher=failure_sync or controller=evalhub-evaluation-job-failure.
func failureWatcherLogFields() []any {
	return []any{
		"evalhub_watcher", "failure_sync",
		"controller", evalHubEvaluationJobFailureControllerName,
	}
}

//+kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;patch
//+kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;patch
//+kubebuilder:rbac:groups="",resources=pods/log,verbs=get
//+kubebuilder:rbac:groups="",resources=events,verbs=create;patch;list
//+kubebuilder:rbac:groups=trustyai.opendatahub.io,resources=evalhubs,verbs=get;list;watch

// EvalHubEvaluationJobFailureReconciler POSTs a failed benchmark event to EvalHub when init, adapter,
// or sidecar on the evaluation Job is in a state that usually means EvalHub was not notified yet.
//
// Adapter: only OOMKilled (terminated), sustained ImagePullBackOff, or other fatal Waiting reasons
// trigger the operator; terminated Reason=Error / non-zero exit is ignored because the adapter often
// calls EvalHub with failed status after a normal run.
//
// Init and sidecar use broader terminated/Waiting rules. A Job that is “failed” in Kubernetes without those container signals is skipped.
//
// Volume mount failures (e.g. missing Secret for test-data-hf-auth) leave the pod Scheduled+Pending with
// containers stuck before start; those are detected via FailedMount / FailedAttachVolume Events after a grace period.
type EvalHubEvaluationJobFailureReconciler struct {
	client.Client
	// APIReader reads uncached objects (e.g. Pod Events) with field selectors.
	APIReader client.Reader
	// RESTConfig is used to build an HTTP transport that authenticates like the operator (SA token + cluster CA).
	RESTConfig    *rest.Config
	EventRecorder record.EventRecorder

	// tenantNS tracks namespaces labelled evalhub.trustyai.opendatahub.io/tenant (shared with the Kueue workload failure reconciler).
	tenantNS *evalHubTenantNamespaces
}

func evalHubJobPodLabelSelector() metav1.LabelSelector {
	return metav1.LabelSelector{
		MatchLabels: map[string]string{
			evalHubAppLabel:       evalHubAppValue,
			evalHubComponentLabel: evalHubComponentValue,
		},
	}
}

func namespaceCarriesTenantLabel(ns *corev1.Namespace) bool {
	if ns == nil || ns.Labels == nil {
		return false
	}
	_, ok := ns.Labels[tenantLabel]
	return ok
}

// tenantNamespaceSync keeps evalHubTenantNamespaces in sync with Namespace label changes (no reconcile queue adds).
type tenantNamespaceSync struct {
	t *evalHubTenantNamespaces
}

var _ handler.TypedEventHandler[client.Object, reconcile.Request] = (*tenantNamespaceSync)(nil)

func (h *tenantNamespaceSync) Create(ctx context.Context, e event.CreateEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	if ns, ok := e.Object.(*corev1.Namespace); ok && namespaceCarriesTenantLabel(ns) {
		h.t.Add(ns.Name)
	}
}

func (h *tenantNamespaceSync) Update(ctx context.Context, e event.UpdateEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	oldNs, okOld := e.ObjectOld.(*corev1.Namespace)
	newNs, okNew := e.ObjectNew.(*corev1.Namespace)
	if !okOld || !okNew {
		return
	}
	if namespaceCarriesTenantLabel(oldNs) && !namespaceCarriesTenantLabel(newNs) {
		h.t.Remove(newNs.Name)
	}
	if !namespaceCarriesTenantLabel(oldNs) && namespaceCarriesTenantLabel(newNs) {
		h.t.Add(newNs.Name)
	}
}

func (h *tenantNamespaceSync) Delete(ctx context.Context, e event.DeleteEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	if e.Object != nil {
		h.t.Remove(e.Object.GetName())
	}
}

func (h *tenantNamespaceSync) Generic(ctx context.Context, e event.GenericEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

// registerEvalHubEvaluationJobFailureController registers the batch Job–centric failure sync reconciler.
// tenantNS must be created and bootstrapped by the caller (e.g. EvalHubReconciler.SetupWithManager).
func registerEvalHubEvaluationJobFailureController(mgr manager.Manager, tenantNS *evalHubTenantNamespaces) error {
	if tenantNS == nil {
		return fmt.Errorf("evalhub failure watcher: tenantNS is nil")
	}

	r := &EvalHubEvaluationJobFailureReconciler{
		Client:        mgr.GetClient(),
		APIReader:     mgr.GetAPIReader(),
		RESTConfig:    rest.CopyConfig(mgr.GetConfig()),
		tenantNS:      tenantNS,
		EventRecorder: mgr.GetEventRecorderFor("trustyai-service-operator"),
	}

	labelPred, err := predicate.LabelSelectorPredicate(evalHubJobPodLabelSelector())
	if err != nil {
		return fmt.Errorf("evalhub failure watcher: job/pod label predicate: %w", err)
	}

	jobPred := predicate.And(labelPred, jobUpdatePredicate(r))
	podPred := predicate.And(labelPred, podUpdatePredicate(r))

	b := ctrl.NewControllerManagedBy(mgr).
		Named(evalHubEvaluationJobFailureControllerName).
		For(&batchv1.Job{}, builder.WithPredicates(jobPred)).
		Watches(
			&corev1.Pod{},
			handler.EnqueueRequestsFromMapFunc(r.mapPodToEvalHubJob),
			builder.WithPredicates(podPred),
		).
		Watches(
			&corev1.Namespace{},
			&tenantNamespaceSync{t: tenantNS},
			builder.WithPredicates(namespaceTenantEdgePredicate()),
		)
	if err := b.Complete(r); err != nil {
		return err
	}
	return nil
}

func namespaceTenantEdgePredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			ns, ok := e.Object.(*corev1.Namespace)
			return ok && namespaceCarriesTenantLabel(ns)
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldNs, okOld := e.ObjectOld.(*corev1.Namespace)
			newNs, okNew := e.ObjectNew.(*corev1.Namespace)
			if !okOld || !okNew {
				return false
			}
			return namespaceCarriesTenantLabel(oldNs) || namespaceCarriesTenantLabel(newNs)
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			return true
		},
		GenericFunc: func(e event.GenericEvent) bool { return false },
	}
}

func jobUpdatePredicate(r *EvalHubEvaluationJobFailureReconciler) predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			newJob, ok := e.Object.(*batchv1.Job)
			if !ok || !r.tenantNS.IsTenant(newJob.Namespace) {
				return false
			}
			if !isEvalHubEvaluationJob(newJob) || failureAlreadyReported(newJob) || failureReportRejected(newJob) || failureReportSuperseded(newJob) {
				return false
			}
			// Resume accepted-but-unpromoted reports after operator restart:
			// saved requests first resolve their remote outcome; accepted reports
			// can finish promotion without another POST.
			if failureAcceptedReport(newJob) || newJob.Annotations[annotationFailureRequest] != "" {
				return true
			}
			// Informer list/watch replays existing objects as Create; catch Jobs already terminal
			// before this controller started (CreateFunc previously returned false and missed them).
			return jobStatusIndicatesTerminalFailure(newJob)
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			newJob, okNew := e.ObjectNew.(*batchv1.Job)
			oldJob, okOld := e.ObjectOld.(*batchv1.Job)
			if !okNew || !okOld || !r.tenantNS.IsTenant(newJob.Namespace) {
				return false
			}
			// Removing the rejection marker is the documented explicit retry. A
			// rejected Job usually carries no pending request and no terminal
			// condition, so admit the marker-removal update; otherwise the Job
			// would never re-enqueue on its own.
			if oldJob.Annotations[annotationFailureRejected] != "" && newJob.Annotations[annotationFailureRejected] == "" &&
				isEvalHubEvaluationJob(newJob) && !failureAlreadyReported(newJob) && !failureReportSuperseded(newJob) {
				return true
			}
			if !isEvalHubEvaluationJob(newJob) || failureAlreadyReported(newJob) || failureReportRejected(newJob) || failureReportSuperseded(newJob) {
				return false
			}
			// This reconciler writes annotationFailurePending itself. An update
			// whose only change is that marker must not re-enqueue the Job: it
			// would immediately re-run detection and repeat the POST/GET cycle
			// while the pod still shows the same failure.
			if onlyFailurePendingAnnotationChanged(oldJob, newJob) {
				return false
			}
			// Resume accepted or unresolved reports on meaningful Job updates.
			if failureAcceptedReport(newJob) || newJob.Annotations[annotationFailureRequest] != "" {
				return true
			}
			// The assessment prefers specific Pod diagnostics to the final Job condition.
			return jobStatusIndicatesTerminalFailure(newJob)
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// onlyFailurePendingAnnotationChanged reports whether the only difference between
// the two Job versions is the in-flight failure marker, request, or associated
// diagnostic cleanup. Such self-writes must not re-enqueue the Job: every enqueue re-runs
// detection and repeats the EvalHub POST while the pod still shows the failure.
// (Superseded cleanups are filtered by the predicate's failureReportSuperseded check before this runs.)
func onlyFailurePendingAnnotationChanged(oldJob, newJob *batchv1.Job) bool {
	oldValue, oldHad := oldJob.Annotations[annotationFailurePending]
	newValue, newHad := newJob.Annotations[annotationFailurePending]
	if oldHad == newHad && oldValue == newValue && oldJob.Annotations[annotationFailureRequest] == newJob.Annotations[annotationFailureRequest] {
		return false
	}
	oldCopy := oldJob.DeepCopy()
	newCopy := newJob.DeepCopy()
	delete(oldCopy.Annotations, annotationFailurePending)
	delete(oldCopy.Annotations, annotationFailureRequest)
	delete(oldCopy.Annotations, annotationFailureDiagnostic)
	delete(newCopy.Annotations, annotationFailurePending)
	delete(newCopy.Annotations, annotationFailureRequest)
	delete(newCopy.Annotations, annotationFailureDiagnostic)
	// Removing the last annotation leaves an empty map. Treat it like an
	// omitted map so persisting or clearing a request does not re-enqueue the Job.
	if len(oldCopy.Annotations) == 0 {
		oldCopy.Annotations = nil
	}
	if len(newCopy.Annotations) == 0 {
		newCopy.Annotations = nil
	}
	// These fields change on every write and must not count as a difference.
	oldCopy.ResourceVersion, newCopy.ResourceVersion = "", ""
	oldCopy.ManagedFields, newCopy.ManagedFields = nil, nil
	return reflect.DeepEqual(oldCopy, newCopy)
}

func podUpdatePredicate(r *EvalHubEvaluationJobFailureReconciler) predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			newPod, ok := e.Object.(*corev1.Pod)
			if !ok || !podOwnedByJob(newPod) || !r.tenantNS.IsTenant(newPod.Namespace) {
				return false
			}
			// Replay and rare creates where status already shows operator-only failure.
			// Also pass through grace-gated pod states so the reconciler can schedule a requeue.
			return podIndicatesOperatorOnlyFailure(newPod) ||
				podIsUnschedulable(newPod) ||
				podMayBeVolumeMountStuck(newPod) ||
				podHasImagePullBackOff(newPod)
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldPod, okOld := e.ObjectOld.(*corev1.Pod)
			newPod, okNew := e.ObjectNew.(*corev1.Pod)
			if !okOld || !okNew || !podOwnedByJob(newPod) || !r.tenantNS.IsTenant(newPod.Namespace) {
				return false
			}
			// Enqueue when transitioning into an operator-only failure state, or when a pod
			// first enters a grace-gated state so the reconciler can schedule a grace-period requeue.
			return (!podIndicatesOperatorOnlyFailure(oldPod) && podIndicatesOperatorOnlyFailure(newPod)) ||
				(!podIsUnschedulable(oldPod) && podIsUnschedulable(newPod)) ||
				(!podMayBeVolumeMountStuck(oldPod) && podMayBeVolumeMountStuck(newPod)) ||
				(!podHasImagePullBackOff(oldPod) && podHasImagePullBackOff(newPod))
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

func (r *EvalHubEvaluationJobFailureReconciler) mapPodToEvalHubJob(_ context.Context, obj client.Object) []reconcile.Request {
	pod, ok := obj.(*corev1.Pod)
	if !ok || !r.tenantNS.IsTenant(pod.Namespace) {
		return nil
	}
	jobName := jobNameFromPodOwner(pod)
	if jobName == "" {
		return nil
	}
	// Do not Get the Job here: transient API errors would drop the event. Reconcile re-validates
	// tenant, labels, and failureAlreadyReported after loading the Job.
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: pod.Namespace, Name: jobName}}}
}

func jobNameFromPodOwner(pod *corev1.Pod) string {
	for _, ref := range pod.OwnerReferences {
		if ref.Kind == "Job" && (ref.APIVersion == batchv1.SchemeGroupVersion.String() || ref.APIVersion == "batch/v1") {
			return ref.Name
		}
	}
	return ""
}

func podOwnedByJob(pod *corev1.Pod) bool {
	return jobNameFromPodOwner(pod) != ""
}

func (r *EvalHubEvaluationJobFailureReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	log := log.FromContext(ctx)
	log.Info("reconcile start",
		append(failureWatcherLogFields(), "action", "reconcile", "namespace", req.Namespace, "name", req.Name)...)

	var job batchv1.Job
	if err := r.Get(ctx, req.NamespacedName, &job); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !isEvalHubEvaluationJob(&job) {
		return ctrl.Result{}, nil
	}
	if !r.tenantNS.IsTenant(job.Namespace) {
		return ctrl.Result{}, nil
	}

	ctx, span := tracing.StartReconcileSpan(ctx, evalHubTracerName, spanJobFailureReconcile,
		attribute.String("k8s.namespace", job.Namespace),
		attribute.String("evalhub.job.name", job.Name),
	)
	reconcileStart := time.Now()
	defer func() {
		finishEvalHubReconcileSpan(span, metricControllerJobFailure, reconcileStart, result, err)
		span.End()
	}()

	setJobFailureAction := func(action string) {
		span.SetAttributes(attribute.String("evalhub.job_failure.action", action))
	}

	if failureAlreadyReported(&job) {
		setJobFailureAction("skip")
		return ctrl.Result{}, nil
	}
	// Pod events and informer replays can bypass the Job update predicate.
	// A permanent rejection or a superseded outcome must survive those events and operator restarts.
	if failureReportRejected(&job) {
		setJobFailureAction("skip_rejected")
		return ctrl.Result{}, nil
	}
	if failureReportSuperseded(&job) {
		setJobFailureAction("skip_superseded")
		return ctrl.Result{}, nil
	}

	msg := acceptedFailureMessage(&job)
	accepted := failureAcceptedReport(&job)
	var report *evalHubFailureRequest
	var baseURL string
	var assessment failureAssessment
	var diagnostic evalHubFailureDiagnostic
	if raw := job.Annotations[annotationFailureRequest]; raw != "" {
		report = &evalHubFailureRequest{}
		if err := json.Unmarshal([]byte(raw), report); err != nil {
			return ctrl.Result{}, fmt.Errorf("decode pending failure request: %w", err)
		}
		if report.JobID == "" || report.ProviderID == "" || report.BenchmarkID == "" || report.Message == "" || report.BenchmarkIndex < 0 {
			return ctrl.Result{}, fmt.Errorf("incomplete pending failure request on Job %s/%s", job.Namespace, job.Name)
		}
		msg = report.Message
	}
	// Conditional requests and explicit retries with saved diagnostics still
	// need a definite outcome. The server's phase label cannot identify the reporter.
	if serverAlreadyHandledFailure(&job) && !accepted && (report == nil || report.Precondition == "") && job.Annotations[annotationFailureDiagnostic] == "" {
		// Legacy requests cannot identify which reporter set the phase label.
		// Discard their stale pending state without claiming operator delivery.
		if job.Annotations[annotationFailurePending] != "" || report != nil {
			if err := r.clearFailurePendingAnnotation(ctx, &job, "clear server-handled legacy failure request", false); err != nil {
				return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
			}
		}
		log.Info("skip: EvalHub server already set failure label",
			append(failureWatcherLogFields(), "action", "skip_server_handled",
				"job", job.Name, "namespace", job.Namespace)...)
		setJobFailureAction("skip")
		return ctrl.Result{}, nil
	}
	if report != nil && !accepted {
		resolvedURL, err := evalHubBaseURLFromJob(ctx, r.Client, &job)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("resolve pending failure request URL: %w", err)
		}
		baseURL = resolvedURL
		if report.Precondition == "" {
			// Retain the existing delivery check for unconditional reports. Retry a
			// conditional request with its original payload — including the stable
			// request ID — and let EvalHub decide. If the first response to the
			// conditional POST was lost and EvalHub applied the report, the replay's
			// already_terminal outcome echoes that request ID, which confirms the
			// original application and recovers the delivery state; a bare
			// already_terminal without the echo is not treated as delivered.
			state, stateErr := fetchEvalHubBenchmarkState(ctx, r.RESTConfig, baseURL, job.Namespace, report.JobID, report.ProviderID, report.BenchmarkID, report.BenchmarkIndex)
			if errors.Is(stateErr, errEvalHubJobNotFound) || (stateErr == nil && (state == "completed" || state == "cancelled" || state == "canceled")) {
				if err := r.clearFailurePendingAnnotation(ctx, &job, "clear superseded failure request", true); err != nil {
					return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
				}
				return ctrl.Result{}, nil
			}
			if stateErr != nil {
				return ctrl.Result{}, fmt.Errorf("recover pending failure request: %w", stateErr)
			}
			accepted = state == "failed"
		}
	}
	if accepted && msg == "" {
		log.Info("accepted failure report is missing stored message; waiting for another reconcile",
			append(failureWatcherLogFields(), "action", "skip_missing_accepted_message", "job", job.Name, "namespace", job.Namespace)...)
		setJobFailureAction("skip")
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}
	if !accepted && report == nil {
		if raw := job.Annotations[annotationFailureDiagnostic]; raw != "" {
			if err := json.Unmarshal([]byte(raw), &diagnostic); err != nil {
				return ctrl.Result{}, reconcile.TerminalError(fmt.Errorf("decode rejected failure diagnostic: %w", err))
			}
			if strings.TrimSpace(diagnostic.Message) == "" {
				return ctrl.Result{}, reconcile.TerminalError(fmt.Errorf("rejected failure diagnostic has no message on Job %s/%s", job.Namespace, job.Name))
			}
			// An explicit retry may outlive the Pod. Keep its known failure
			// evidence while resolving the request identity from current metadata.
			assessment = failureAssessment{failed: true, message: diagnostic.Message, exitCode: diagnostic.ExitCode}
		} else {
			assessment = r.assessJobFailure(ctx, &job, reconcileStart)
		}
		failed, detectedMsg, err := assessment.failed, assessment.message, assessment.err
		if err != nil && !failed {
			return ctrl.Result{}, fmt.Errorf("detect failure: %w", err)
		}
		if err != nil {
			log.Error(err, "failure detection incomplete; reporting the confirmed failure",
				append(failureWatcherLogFields(), "action", "detect_failure_partial_error", "job", job.Name, "namespace", job.Namespace)...)
		}
		if !failed {
			log.Info("skip EvalHub POST: no operator-only container failure",
				append(failureWatcherLogFields(), "action", "skip_no_operator_failure", "job", job.Name, "namespace", job.Namespace)...)
			setJobFailureAction("skip")
			if requeue := assessment.requeueAfter; requeue > 0 {
				log.Info("pod pending — requeuing for grace-period check",
					append(failureWatcherLogFields(), "action", "requeue_pending_grace", "job", job.Name, "namespace", job.Namespace, "requeueAfter", requeue)...)
				return ctrl.Result{RequeueAfter: requeue}, nil
			}
			if err := r.clearImagePullBackOffObservation(ctx, &job); err != nil {
				return ctrl.Result{}, fmt.Errorf("clear image pull backoff observation: %w", err)
			}
			// Clean up legacy pending markers that have no saved request.
			// New unresolved requests are recovered before Pod assessment.
			if job.Annotations[annotationFailurePending] == "true" {
				if err := r.clearFailurePendingAnnotation(ctx, &job, "failed to clear stale failure-pending annotation", false); err != nil {
					return ctrl.Result{}, err
				}
			}
			return ctrl.Result{}, nil
		}
		msg = detectedMsg
	}

	span.SetAttributes(
		attribute.String("evalhub.job.failure_reason", truncateFailureReason(msg)),
	)
	exitCode := assessment.exitCode
	if report != nil {
		exitCode = report.ExitCode
	}
	if exitCode != 0 {
		span.SetAttributes(attribute.Int("evalhub.job.exit_code", int(exitCode)))
	}

	detailForLog := msg
	if len(detailForLog) > 512 {
		detailForLog = detailForLog[:512] + "…"
	}
	log.Info("operator-only failure detected",
		append(failureWatcherLogFields(), "action", "failure_detected", "job", job.Name, "namespace", job.Namespace, "detail", detailForLog)...)

	if !accepted {
		if report == nil {
			resolvedURL, err := evalHubBaseURLFromJob(ctx, r.Client, &job)
			if err != nil {
				if errors.Is(err, ErrMissingEvalHubLabels) {
					log.Info("cannot resolve EvalHub URL from job",
						append(failureWatcherLogFields(), "action", "skip_no_evalhub_url",
							"job", job.Name, "namespace", job.Namespace, "error", err.Error())...)
					setJobFailureAction("skip")
					return ctrl.Result{}, nil
				}
				log.Info("cannot resolve EvalHub URL from job",
					append(failureWatcherLogFields(), "action", "skip_no_evalhub_url",
						"job", job.Name, "namespace", job.Namespace, "error", err.Error())...)
				setJobFailureAction("skip")
				return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
			}

			jobID := strings.TrimSpace(job.Labels[evalHubJobIDLabel])
			if jobID == "" {
				log.Info("skip EvalHub POST: missing job_id label",
					append(failureWatcherLogFields(), "action", "skip_missing_label", "job", job.Name, "namespace", job.Namespace, "label", evalHubJobIDLabel)...)
				setJobFailureAction("skip")
				return ctrl.Result{}, nil
			}

			providerID := job.Labels[evalHubProviderIDLabel]
			// The original benchmark ID only survives in the annotation. The label
			// may hold a sanitized value that EvalHub does not recognise, which a
			// paired server rejects as a permanent identity-mismatch rejection, so
			// an absent annotation skips the report instead of guessing.
			benchmarkID := strings.TrimSpace(job.Annotations[evalHubBenchmarkIDAnnotation])
			if providerID == "" || benchmarkID == "" {
				log.Info("skip EvalHub POST: missing provider_id label or benchmark_id annotation",
					append(failureWatcherLogFields(), "action", "skip_missing_label", "job", job.Name, "namespace", job.Namespace)...)
				setJobFailureAction("skip")
				return ctrl.Result{}, nil
			}

			baseURL = resolvedURL
			report = &evalHubFailureRequest{
				JobID: jobID, ProviderID: providerID, BenchmarkID: benchmarkID,
				BenchmarkIndex: benchmarkIndexFromJob(&job), Message: msg, ExitCode: assessment.exitCode,
				RequestID: newFailureReportRequestID(),
			}
			if diagnostic.Message != "" {
				report.Precondition = failurePreconditionNonterminal
				report.CompletedAt = diagnostic.CompletedAt
			} else if condition := trueJobCondition(job.Status.Conditions, batchv1.JobFailed); condition != nil {
				report.Precondition = failurePreconditionNonterminal
				if !condition.LastTransitionTime.IsZero() {
					report.CompletedAt = condition.LastTransitionTime.UTC().Format(time.RFC3339)
				}
			}
			raw, err := json.Marshal(report)
			if err != nil {
				return ctrl.Result{}, err
			}
			pendingPatch := client.MergeFromWithOptions(job.DeepCopy(), client.MergeFromWithOptimisticLock{})
			if job.Annotations == nil {
				job.Annotations = map[string]string{}
			}
			job.Annotations[annotationFailurePending] = "true"
			job.Annotations[annotationFailureRequest] = string(raw)
			if err := r.Patch(ctx, &job, pendingPatch); err != nil {
				log.Error(err, "failed to annotate job pending EvalHub failure sync",
					append(failureWatcherLogFields(), "action", "patch_pending_failed", "job", job.Name)...)
				span.RecordError(err)
				span.SetStatus(codes.Error, err.Error())
				return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
			}
		}
		setJobFailureAction("post")

		if err := postEvalHubBenchmarkFailed(ctx, r.RESTConfig, baseURL, job.Namespace, *report, ""); err != nil {
			switch {
			// A conditional or unconditional rejection is permanent for the
			// submitted identity. Persist it the same way: clear the pending
			// request, record the rejection and diagnostics, and stop requeuing.
			case errors.Is(err, errEvalHubConditionalReportRejected), errors.Is(err, errEvalHubFailureReportRejected):
				setJobFailureAction("post_rejected")
				diagnosticJSON, encodeErr := json.Marshal(evalHubFailureDiagnostic{
					Message: report.Message, ExitCode: report.ExitCode, CompletedAt: report.CompletedAt,
				})
				if encodeErr != nil {
					return ctrl.Result{}, fmt.Errorf("encode rejected failure diagnostic: %w", encodeErr)
				}
				// Clearing pending alone would let a later Job update rebuild and
				// resend the same rejected report. Persist its rejection atomically
				// with cleanup, without claiming delivery or a benchmark failure.
				patch := client.MergeFromWithOptions(job.DeepCopy(), client.MergeFromWithOptimisticLock{})
				delete(job.Annotations, annotationFailurePending)
				delete(job.Annotations, annotationFailureRequest)
				job.Annotations[annotationFailureRejected] = err.Error()
				job.Annotations[annotationFailureDiagnostic] = string(diagnosticJSON)
				if patchErr := r.Patch(ctx, &job, patch); patchErr != nil {
					return ctrl.Result{}, fmt.Errorf("record rejected EvalHub failure report: %w", patchErr)
				}
				return ctrl.Result{}, reconcile.TerminalError(fmt.Errorf("report terminal Job %s/%s to EvalHub (evaluation %s, benchmark %s/%s at index %d): %w",
					job.Namespace, job.Name, report.JobID, report.ProviderID, report.BenchmarkID, report.BenchmarkIndex, err))
			case errors.Is(err, errEvalHubReportAlreadyTerminal):
				// EvalHub already holds a terminal failure status for this job: a
				// previous POST was accepted before a restart lost the accepted
				// marker. Promote instead of re-posting forever.
				log.Info("EvalHub already holds a terminal status for the job; promoting without re-posting",
					append(failureWatcherLogFields(), "action", "post_events_already_terminal", "job", job.Name, "evalJobID", report.JobID)...)
			case errors.Is(err, errEvalHubReportSuperseded):
				// EvalHub declined this report. Clear the pending request without
				// marking the Job or emitting an operator failure event.
				log.Info("EvalHub skipped the failure report",
					append(failureWatcherLogFields(), "action", "post_events_superseded", "job", job.Name, "evalJobID", report.JobID)...)
				setJobFailureAction("skip")
				if err2 := r.clearFailurePendingAnnotation(ctx, &job, "failed to revert failure-pending annotation after superseded report; requeuing cleanup", true); err2 != nil {
					// Keep the saved request so a later reconcile can retry cleanup.
					return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
				}
				return ctrl.Result{}, nil
			default:
				// Preserve the durable request for both unknown conflicts and transport
				// errors. A later reconcile resolves its outcome even if the Pod recovers.
				log.Error(err, "failure report outcome unresolved; requeuing", append(failureWatcherLogFields(), "job", job.Name, "evalJobID", report.JobID)...)
				span.RecordError(err)
				span.SetStatus(codes.Error, err.Error())
				return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
			}
		}

		recordJobFailureEvent(msg)

		acceptedPatch := client.MergeFrom(job.DeepCopy())
		if job.Annotations == nil {
			job.Annotations = map[string]string{}
		}
		job.Annotations[annotationFailureAccepted] = "true"
		job.Annotations[annotationFailureMessage] = msg
		if err := r.Patch(ctx, &job, acceptedPatch); err != nil {
			log.Error(err, "failed to annotate job after EvalHub accepted failure event",
				append(failureWatcherLogFields(), "action", "patch_accepted_failed", "job", job.Name)...)
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
	}

	promotePatch := client.MergeFrom(job.DeepCopy())
	if job.Annotations == nil {
		job.Annotations = map[string]string{}
	}
	if job.Labels == nil {
		job.Labels = map[string]string{}
	}
	delete(job.Annotations, annotationFailurePending)
	delete(job.Annotations, annotationFailureRequest)
	delete(job.Annotations, annotationFailureAccepted)
	delete(job.Annotations, annotationFailureMessage)
	delete(job.Annotations, annotationFailureDiagnostic)
	delete(job.Annotations, annotationImagePullBackOffObservations)
	job.Annotations[annotationFailureReported] = "true"
	job.Annotations[annotationEvaluationStatus] = msg
	job.Labels[labelEvaluationPhase] = labelEvaluationPhaseFailed
	if err := r.Patch(ctx, &job, promotePatch); err != nil {
		log.Error(err, "failed to promote failure-reported annotation after successful POST",
			append(failureWatcherLogFields(), "action", "promote_reported_failed", "job", job.Name)...)
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	r.EventRecorder.Eventf(&job, corev1.EventTypeWarning, eventReasonEvaluationFailed, "%s", msg)

	// Keep the Job/pod so logs remain available until Kubernetes TTL
	// (ttlSecondsAfterFinished) expires. Do not delete after failure sync.
	log.Info("posted EvalHub benchmark failure event",
		append(failureWatcherLogFields(), "action", "post_events_ok", "evalJobID", strings.TrimSpace(job.Labels[evalHubJobIDLabel]), "k8sJob", job.Name, "namespace", job.Namespace)...)
	return ctrl.Result{}, nil
}

func jobConditionTrue(conditions []batchv1.JobCondition, t batchv1.JobConditionType) bool {
	return trueJobCondition(conditions, t) != nil
}

func trueJobCondition(conditions []batchv1.JobCondition, t batchv1.JobConditionType) *batchv1.JobCondition {
	for i := range conditions {
		if conditions[i].Type == t && conditions[i].Status == corev1.ConditionTrue {
			return &conditions[i]
		}
	}
	return nil
}

// jobStatusIndicatesTerminalFailure is used in predicates (no API calls).
func jobStatusIndicatesTerminalFailure(job *batchv1.Job) bool {
	if jobConditionTrue(job.Status.Conditions, batchv1.JobFailed) {
		return true
	}
	if job.Status.Active == 0 && job.Status.Failed > 0 &&
		!jobConditionTrue(job.Status.Conditions, batchv1.JobComplete) &&
		job.Status.Succeeded == 0 {
		return true
	}
	return false
}

func exitCodeFromPod(pod *corev1.Pod) (int32, bool) {
	if code, ok := terminatedExitCodeFromContainerStatuses(pod.Status.InitContainerStatuses, initContainerName, true); ok {
		return code, true
	}
	if code, ok := terminatedExitCodeFromContainerStatuses(pod.Status.ContainerStatuses, adapterContainerName, false); ok {
		return code, true
	}
	if code, ok := terminatedExitCodeFromContainerStatuses(pod.Status.ContainerStatuses, sidecarContainerName, true); ok {
		return code, true
	}
	return 0, false
}

func terminatedExitCodeFromContainerStatuses(statuses []corev1.ContainerStatus, containerName string, initOrSidecar bool) (int32, bool) {
	for _, cs := range statuses {
		if cs.Name != containerName || cs.State.Terminated == nil {
			continue
		}
		t := cs.State.Terminated
		needReport := terminatedInitOrSidecarNeedsOperatorReport(t)
		if !initOrSidecar {
			needReport = terminatedAdapterNeedsOperatorReport(t)
		}
		if needReport && t.ExitCode != 0 {
			return t.ExitCode, true
		}
	}
	return 0, false
}

type failureAssessment struct {
	message      string
	failed       bool
	requeueAfter time.Duration
	err          error
	exitCode     int32
}

func (a *failureAssessment) waitFor(wait time.Duration) {
	if wait > 0 && (a.requeueAfter == 0 || wait < a.requeueAfter) {
		a.requeueAfter = wait
	}
}

// assessJobFailure scans owned Pods once, carrying both failure evidence and
// the earliest remaining grace deadline from the same observations.
func (r *EvalHubEvaluationJobFailureReconciler) assessJobFailure(ctx context.Context, job *batchv1.Job, now time.Time) failureAssessment {
	log := log.FromContext(ctx)
	failedCondition := trueJobCondition(job.Status.Conditions, batchv1.JobFailed)
	list := &corev1.PodList{}
	if err := r.List(ctx, list, client.InNamespace(job.Namespace), client.MatchingLabels{
		"batch.kubernetes.io/job-name": job.Name,
	}); err != nil {
		assessment := failureAssessment{err: fmt.Errorf("list pods for job %s/%s: %w", job.Namespace, job.Name, err)}
		// A terminal JobFailed condition confirms the failure even when the Pod list
		// cannot be read; retain the lookup error for logging only.
		if failedCondition != nil {
			assessment.failed = true
			assessment.message = terminalJobFailureMessage(failedCondition)
		}
		return assessment
	}
	var assessment failureAssessment
	var parts []string
	var firstErr error
	matchedOwner := 0
	for i := range list.Items {
		pod := &list.Items[i]
		ownedByJob := false
		for _, ref := range pod.OwnerReferences {
			if ref.Kind == "Job" && ref.UID == job.UID {
				ownedByJob = true
				break
			}
		}
		if !ownedByJob {
			continue
		}
		matchedOwner++
		if failedCondition != nil && assessment.exitCode == 0 {
			assessment.exitCode, _ = exitCodeFromPod(pod)
		}
		if msg, fatal := podOperatorOnlyFailureMessage(pod, failedCondition != nil); fatal {
			parts = append(parts, fmt.Sprintf("pod %s: %s", pod.Name, msg))
			continue
		}
		pull := r.assessPodImagePull(ctx, job, pod, now)
		assessment.waitFor(pull.requeueAfter)
		assessment.waitFor(schedulingGracePeriodRemaining(pod))
		assessment.waitFor(volumeMountGracePeriodRemaining(pod))
		msg, fatal, err := pull.message, pull.failed, pull.err
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
		}
		if fatal {
			parts = append(parts, fmt.Sprintf("pod %s: %s", pod.Name, msg))
			continue
		}
		msg, fatal, err = r.podVolumeMountFailureMessage(ctx, pod)
		if err != nil {
			// A mount-lookup failure must not discard failures already confirmed
			// for other pods; keep scanning. The error is retained for logging; a
			// terminal JobFailed condition still confirms the failure.
			if firstErr == nil {
				firstErr = err
			}
		} else if fatal {
			parts = append(parts, fmt.Sprintf("pod %s: %s", pod.Name, msg))
		}
	}
	if len(parts) == 0 && len(list.Items) > 0 && matchedOwner == 0 {
		log.Info("pods match job-name label but none have OwnerReference UID matching Job; cannot read container failure signals",
			append(failureWatcherLogFields(), "action", "pod_owner_uid_mismatch", "job", job.Name, "namespace", job.Namespace, "jobUID", job.UID, "podCount", len(list.Items))...)
	}
	assessment.message = strings.Join(parts, "; ")
	assessment.failed = len(parts) > 0
	assessment.err = firstErr
	if !assessment.failed && failedCondition != nil {
		// A terminal JobFailed condition confirms the failure even when a Pod
		// diagnostic lookup errored; keep the lookup error for logging and prefer
		// any more specific Pod failure message gathered above.
		assessment.failed = true
		if assessment.message == "" {
			assessment.message = terminalJobFailureMessage(failedCondition)
		}
	}
	return assessment
}

func podIndicatesOperatorOnlyFailure(pod *corev1.Pod) bool {
	_, ok := podOperatorOnlyFailureMessage(pod, true)
	return ok
}

func terminalJobFailureMessage(condition *batchv1.JobCondition) string {
	message := "Kubernetes marked the evaluation Job as failed."
	if reason := boundedJobDiagnostic(condition.Reason, 64); reason != "" {
		message += " Reason: " + reason
	}
	if detail := boundedJobDiagnostic(condition.Message, 512); detail != "" {
		message += " Message: " + detail
	}
	return message
}

func boundedJobDiagnostic(value string, limit int) string {
	var result strings.Builder
	spacePending := false
	for _, r := range value {
		if unicode.IsSpace(r) {
			spacePending = result.Len() > 0
			continue
		}
		if !unicode.IsPrint(r) {
			continue
		}
		width := utf8.RuneLen(r)
		if spacePending {
			width++
		}
		if result.Len()+width > limit {
			break
		}
		if spacePending {
			result.WriteByte(' ')
			spacePending = false
		}
		result.WriteRune(r)
	}
	return result.String()
}

// podIsUnschedulable returns true when the pod is Pending and has an Unschedulable condition,
// regardless of whether the grace period has elapsed. Used by the predicate to let events through
// so the reconciler can schedule its own requeue.
func podIsUnschedulable(pod *corev1.Pod) bool {
	if pod.Status.Phase != corev1.PodPending {
		return false
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodScheduled &&
			c.Status == corev1.ConditionFalse &&
			c.Reason == corev1.PodReasonUnschedulable {
			return true
		}
	}
	return false
}

// schedulingGracePeriod is how long a pod may remain Unschedulable before the operator treats it as
// a terminal failure. This allows transient conditions (e.g. autoscaler node provisioning) to resolve
// before EvalHub is notified. Permanent conditions (e.g. missing PVC) still fire after the period.
// The same window is used for volume-mount detection grace, "recent" FailedMount Events,
// and the interval between post-grace FailedMount rechecks.
const schedulingGracePeriod = 2 * time.Minute

// imagePullBackOffGracePeriod is how long ImagePullBackOff may persist before
// the operator treats it as an operator-only failure. ErrImagePull is ignored
// because kubelet commonly retries and recovers from the first pull error.
const imagePullBackOffGracePeriod = 10 * time.Minute

// volumeMountWatchMaxAge caps how long after schedule we keep rechecking for FailedMount Events.
// After the initial grace period, requeues continue on schedulingGracePeriod until this cap so a
// late-arriving FailedMount is still observed without unbounded polling.
const volumeMountWatchMaxAge = 10 * time.Minute

// podSchedulingFailureMessage returns a non-empty message and true when the pod has been stuck in
// Pending/Unschedulable for longer than schedulingGracePeriod. The grace period prevents false
// positives on autoscaling clusters where a node may take a minute or two to become available.
func podSchedulingFailureMessage(pod *corev1.Pod) (string, bool) {
	if pod.Status.Phase != corev1.PodPending {
		return "", false
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodScheduled &&
			c.Status == corev1.ConditionFalse &&
			c.Reason == corev1.PodReasonUnschedulable &&
			!c.LastTransitionTime.IsZero() &&
			time.Since(c.LastTransitionTime.Time) > schedulingGracePeriod {
			if c.Message == "" {
				return "pod unschedulable", true
			}
			return fmt.Sprintf("pod unschedulable: %s", c.Message), true
		}
	}
	return "", false
}

// schedulingGracePeriodRemaining returns the time left in the grace period for an Unschedulable pod,
// or 0 if the pod is not pending/unschedulable or the grace period has already elapsed.
func schedulingGracePeriodRemaining(pod *corev1.Pod) time.Duration {
	if pod.Status.Phase != corev1.PodPending {
		return 0
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodScheduled &&
			c.Status == corev1.ConditionFalse &&
			c.Reason == corev1.PodReasonUnschedulable &&
			!c.LastTransitionTime.IsZero() {
			elapsed := time.Since(c.LastTransitionTime.Time)
			if elapsed < schedulingGracePeriod {
				return schedulingGracePeriod - elapsed
			}
		}
	}
	return 0
}

// eventReasonFailedMount / eventReasonFailedAttachVolume are kubelet Event reasons when a volume
// cannot be set up (e.g. missing Secret referenced by a projected/secret volume).
const (
	eventReasonFailedMount        = "FailedMount"
	eventReasonFailedAttachVolume = "FailedAttachVolume"
	eventReasonBackOff            = "BackOff"
)

// podMayBeVolumeMountStuck is true when the pod is Pending, has been scheduled, and no workload
// container has started yet (typical for FailedMount / ContainerCreating). Used by predicates to
// enqueue a grace-period requeue — terminal failure still requires a FailedMount Event past grace.
func podMayBeVolumeMountStuck(pod *corev1.Pod) bool {
	if pod.Status.Phase != corev1.PodPending {
		return false
	}
	if !podIsScheduled(pod) {
		return false
	}
	return !podHasStartedWorkloadContainer(pod)
}

func podIsScheduled(pod *corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func podHasStartedWorkloadContainer(pod *corev1.Pod) bool {
	for _, cs := range pod.Status.InitContainerStatuses {
		if containerStatusStarted(&cs) {
			return true
		}
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if containerStatusStarted(&cs) {
			return true
		}
	}
	return false
}

func containerStatusStarted(cs *corev1.ContainerStatus) bool {
	if cs.State.Running != nil || cs.State.Terminated != nil {
		return true
	}
	if cs.Started != nil && *cs.Started {
		return true
	}
	// Waiting with a fatal reason or an image-pull state means kubelet
	// progressed past volume setup: image pulls only begin after volumes are
	// mounted. ContainerCreating stays excluded so genuine mount failures
	// remain eligible.
	if cs.State.Waiting != nil && waitingReasonProvesVolumeSetup(cs.State.Waiting.Reason) {
		return true
	}
	return false
}

// waitingReasonProvesVolumeSetup reports whether a container waiting reason
// shows kubelet progressed past volume setup. Image-pull states only occur
// after volumes are mounted, and the fatal post-start reasons imply a
// container ran; ContainerCreating is deliberately excluded so genuine mount
// failures remain eligible for the volume-mount check.
func waitingReasonProvesVolumeSetup(reason string) bool {
	if isImagePullRetryWaitingReason(reason) {
		return true
	}
	return isFatalContainerWaitingReason(reason)
}

// isImagePullRetryWaitingReason reports whether reason belongs to the same
// pull-retry reason set used by the image-pull grace clock.
func isImagePullRetryWaitingReason(reason string) bool {
	reason = strings.TrimSpace(reason)
	for _, r := range imagePullRetryWaitingReasons {
		if r == reason {
			return true
		}
	}
	return false
}

// volumeMountScheduledAt returns when the pod became scheduled (PodScheduled=True LastTransitionTime),
// or zero if not scheduled / time unknown.
func volumeMountScheduledAt(pod *corev1.Pod) time.Time {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionTrue && !c.LastTransitionTime.IsZero() {
			return c.LastTransitionTime.Time
		}
	}
	return time.Time{}
}

// volumeMountGracePeriodRemaining returns when to requeue for a scheduled-but-not-started pending pod.
// Within the initial grace period it returns time until that period ends. After grace and until
// volumeMountWatchMaxAge it returns the next recheck interval so a FailedMount that appears after
// the first post-grace check is still detected. Past the watch max (or when the pod no longer
// qualifies) it returns 0; later pod status changes (e.g. ImagePullBackOff) still enter via the
// pod watch.
func volumeMountGracePeriodRemaining(pod *corev1.Pod) time.Duration {
	if !podMayBeVolumeMountStuck(pod) {
		return 0
	}
	startedAt := volumeMountScheduledAt(pod)
	if startedAt.IsZero() {
		return 0
	}
	elapsed := time.Since(startedAt)
	if elapsed < schedulingGracePeriod {
		return schedulingGracePeriod - elapsed
	}
	if elapsed >= volumeMountWatchMaxAge {
		return 0
	}
	remaining := volumeMountWatchMaxAge - elapsed
	if remaining < schedulingGracePeriod {
		return remaining
	}
	return schedulingGracePeriod
}

func podHasImagePullBackOff(pod *corev1.Pod) bool {
	return len(imagePullBackOffContainers(pod)) > 0
}

type imagePullBackOffContainer struct {
	name      string
	image     string
	message   string
	fieldPath string
	// reason distinguishes grace-gated BackOff from transient pull retries.
	reason string
	// lastRunStart is the start time of the container's last completed run
	// (LastTerminationState), zero when it never ran. A backoff clock that
	// predates it belongs to a previous pull episode and must be discarded.
	lastRunStart time.Time
}

// ranSince reports whether the container started a run after t, proving a
// pull recovery between backoff episodes. ErrImagePull retries never start
// the container, so a recorded observation stays valid across them.
func (c imagePullBackOffContainer) ranSince(t time.Time) bool {
	return !c.lastRunStart.IsZero() && c.lastRunStart.After(t)
}

func imagePullBackOffContainers(pod *corev1.Pod) []imagePullBackOffContainer {
	return imagePullWaitingContainers(pod, waitingReasonImagePullBackOff)
}

// isEvalHubWorkloadContainer limits failure detection to containers responsible
// for executing the benchmark and reporting its result to EvalHub.
func isEvalHubWorkloadContainer(name string) bool {
	return name == initContainerName || name == adapterContainerName || name == sidecarContainerName
}

// adapterHasStarted distinguishes initialization blockers from unrelated native
// sidecars that may fail to pull again after the adapter is already executing.
func adapterHasStarted(pod *corev1.Pod) bool {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == adapterContainerName {
			return cs.State.Running != nil || cs.State.Terminated != nil || (cs.Started != nil && *cs.Started)
		}
	}
	return false
}

func imagePullWaitingContainers(pod *corev1.Pod, reason string) []imagePullBackOffContainer {
	var containers []imagePullBackOffContainer
	adapterPulling := false
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == adapterContainerName {
			adapterPulling = isImagePullRetryWaitingReason(containerStatusWaitingReason(&cs))
		}
		if isEvalHubWorkloadContainer(cs.Name) && containerStatusWaitingReason(&cs) == reason {
			containers = append(containers, imagePullBackOffContainer{
				name:         cs.Name,
				image:        strings.TrimSpace(cs.Image),
				message:      cs.State.Waiting.Message,
				fieldPath:    fmt.Sprintf("spec.containers{%s}", cs.Name),
				reason:       reason,
				lastRunStart: lastContainerRunStart(&cs),
			})
		}
	}
	// Every init container must start before the adapter can start. An adapter
	// pulling its own image has already progressed past a native sidecar's
	// initial startup: a later pull retry on that sidecar is not a blocker.
	adapterStarted := adapterHasStarted(pod)
	for _, cs := range pod.Status.InitContainerStatuses {
		blocksStartup := !adapterStarted && (!adapterPulling || lastContainerRunStart(&cs).IsZero())
		if (isEvalHubWorkloadContainer(cs.Name) || blocksStartup) && containerStatusWaitingReason(&cs) == reason {
			containers = append(containers, imagePullBackOffContainer{
				name:         cs.Name,
				image:        strings.TrimSpace(cs.Image),
				message:      cs.State.Waiting.Message,
				fieldPath:    fmt.Sprintf("spec.initContainers{%s}", cs.Name),
				reason:       reason,
				lastRunStart: lastContainerRunStart(&cs),
			})
		}
	}
	return containers
}

// imagePullRetryWaitingReasons are the transient image-pull waiting reasons that
// belong to the same pull episode. Kubelet can alternate between them between
// attempts (e.g. ErrImagePull -> RegistryUnavailable -> ImagePullBackOff), so the
// grace clock must survive all of them: observations must not be pruned while any
// of them is active. Terminal failure reporting stays gated on ImagePullBackOff.
var imagePullRetryWaitingReasons = []string{
	waitingReasonImagePullBackOff,
	waitingReasonErrImagePull,
	waitingReasonRegistryUnavailable,
	waitingReasonSignatureValidationFailed,
}

// imagePullRetryContainers returns every container currently waiting in any
// image-pull retry reason. A container has exactly one waiting reason at a time,
// so the result contains no duplicates.
func imagePullRetryContainers(pod *corev1.Pod) []imagePullBackOffContainer {
	var containers []imagePullBackOffContainer
	for _, reason := range imagePullRetryWaitingReasons {
		containers = append(containers, imagePullWaitingContainers(pod, reason)...)
	}
	return containers
}

// lastContainerRunStart returns the start time of the container's last
// completed run from LastTerminationState; zero when it never ran.
func lastContainerRunStart(cs *corev1.ContainerStatus) time.Time {
	if cs.LastTerminationState.Terminated == nil {
		return time.Time{}
	}
	return cs.LastTerminationState.Terminated.StartedAt.Time
}

func imagePullBackOffObservationKey(pod *corev1.Pod, c imagePullBackOffContainer) string {
	return fmt.Sprintf("%s|%s|%s", pod.UID, c.name, c.image)
}

func imagePullBackOffObservations(job *batchv1.Job) map[string]time.Time {
	observations := map[string]time.Time{}
	if job.Annotations == nil {
		return observations
	}
	raw := strings.TrimSpace(job.Annotations[annotationImagePullBackOffObservations])
	if raw == "" {
		return observations
	}
	stored := map[string]string{}
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		return observations
	}
	for key, value := range stored {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		observedAt, err := time.Parse(time.RFC3339Nano, value)
		if err != nil || observedAt.IsZero() {
			continue
		}
		observations[key] = observedAt
	}
	return observations
}

func marshalImagePullBackOffObservations(observations map[string]time.Time) (string, error) {
	stored := map[string]string{}
	for key, observedAt := range observations {
		key = strings.TrimSpace(key)
		if key == "" || observedAt.IsZero() {
			continue
		}
		stored[key] = observedAt.UTC().Format(time.RFC3339Nano)
	}
	raw, err := json.Marshal(stored)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func quotedImageFromBackOffMessage(message string) string {
	start := strings.Index(message, "\"")
	if start < 0 {
		return ""
	}
	rest := message[start+1:]
	end := strings.Index(rest, "\"")
	if end < 0 {
		return ""
	}
	return rest[:end]
}

func imagePullBackOffEventMatches(c imagePullBackOffContainer, ev *corev1.Event) bool {
	if ev.Reason != eventReasonBackOff || !strings.Contains(strings.ToLower(ev.Message), "pull") {
		return false
	}
	if fieldPath := strings.TrimSpace(ev.InvolvedObject.FieldPath); fieldPath != "" && fieldPath != c.fieldPath {
		return false
	}
	eventImage := quotedImageFromBackOffMessage(ev.Message)
	if c.image == "" || eventImage == "" {
		return true
	}
	return eventImage == c.image
}

func imagePullGracePeriodRemaining(pod *corev1.Pod, backOffStartedAt, now time.Time) time.Duration {
	if !podHasImagePullBackOff(pod) {
		return 0
	}
	if backOffStartedAt.IsZero() {
		return 30 * time.Second
	}
	elapsed := now.Sub(backOffStartedAt)
	if elapsed < imagePullBackOffGracePeriod {
		return imagePullBackOffGracePeriod - elapsed
	}
	return 0
}

func imagePullRetryRequeueAfter(startedAt, now time.Time) time.Duration {
	if startedAt.IsZero() {
		return 30 * time.Second
	}
	elapsed := now.Sub(startedAt)
	if elapsed < imagePullBackOffGracePeriod {
		return imagePullBackOffGracePeriod - elapsed
	}
	return 30 * time.Second
}

func imagePullBackOffPastGrace(pod *corev1.Pod, backOffStartedAt, now time.Time) bool {
	if !podHasImagePullBackOff(pod) {
		return false
	}
	// >= so the failure boundary matches imagePullGracePeriodRemaining, which
	// stops requeueing at exactly the grace period: no gap at the boundary where
	// the job is neither reported nor requeued.
	return !backOffStartedAt.IsZero() && now.Sub(backOffStartedAt) >= imagePullBackOffGracePeriod
}

// imagePullBackOffEvents returns one Event snapshot per Pod assessment.
func (r *EvalHubEvaluationJobFailureReconciler) imagePullBackOffEvents(ctx context.Context, pod *corev1.Pod) ([]corev1.Event, error) {
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	list := &corev1.EventList{}
	err := reader.List(ctx, list, &client.ListOptions{
		Namespace:     pod.Namespace,
		FieldSelector: fields.AndSelectors(fields.OneTermEqualSelector("involvedObject.kind", "Pod"), fields.OneTermEqualSelector("involvedObject.uid", string(pod.UID))),
	})
	if err != nil {
		list = &corev1.EventList{}
		if fallbackErr := reader.List(ctx, list, client.InNamespace(pod.Namespace)); fallbackErr != nil {
			return nil, fmt.Errorf("list events for pod %s/%s: %w (field selector: %v)", pod.Namespace, pod.Name, fallbackErr, err)
		}
	}
	return list.Items, nil
}

func (r *EvalHubEvaluationJobFailureReconciler) imagePullBackOffStartedAtFromEvents(ctx context.Context, job *batchv1.Job, pod *corev1.Pod, c imagePullBackOffContainer, now time.Time, events []corev1.Event, listErr error) (time.Time, bool, error) {
	if listErr != nil {
		if observedAt, ok := imagePullBackOffObservations(job)[imagePullBackOffObservationKey(pod, c)]; ok && !c.ranSince(observedAt) {
			return observedAt, true, nil
		}
		return time.Time{}, false, listErr
	}

	var startedAt time.Time
	for i := range events {
		ev := &events[i]
		if ev.InvolvedObject.UID != pod.UID {
			continue
		}
		if ev.InvolvedObject.Kind != "" && ev.InvolvedObject.Kind != "Pod" {
			continue
		}
		if !imagePullBackOffEventMatches(c, ev) {
			continue
		}
		t := ev.FirstTimestamp.Time
		if t.IsZero() {
			t = ev.EventTime.Time
		}
		if t.IsZero() {
			t = ev.CreationTimestamp.Time
		}
		if t.IsZero() {
			t = ev.LastTimestamp.Time
		}
		if t.IsZero() || c.ranSince(t) {
			continue
		}
		if startedAt.IsZero() || t.Before(startedAt) {
			startedAt = t
		}
	}
	key := imagePullBackOffObservationKey(pod, c)
	if !startedAt.IsZero() {
		// The Event-derived start belongs to the current pull episode. A stored
		// observation can be older (the episode may start before kubelet emits
		// the first BackOff Event): use the earlier of the two so a later Event
		// cannot extend an uninterrupted pull failure. rememberImagePullBackOffStart
		// persists the earliest valid start, so the clock also survives the Event
		// disappearing later in the same episode.
		if observedAt, ok := imagePullBackOffObservations(job)[key]; ok && !c.ranSince(observedAt) && observedAt.Before(startedAt) {
			return observedAt, true, nil
		}
		return startedAt, true, r.rememberImagePullBackOffStart(ctx, job, pod, c, startedAt)
	}
	// A valid recorded observation keeps the clock across Event disappearance and
	// ErrImagePull retries. An observation older than the container's last
	// completed run is stale (previous pull episode): fall through and record a
	// fresh start so the second episode gets a full grace window.
	if observedAt, ok := imagePullBackOffObservations(job)[key]; ok && !c.ranSince(observedAt) {
		return observedAt, true, nil
	}
	return now, true, r.rememberImagePullBackOffStart(ctx, job, pod, c, now)
}

// assessPodImagePull evaluates each pull clock once for both failure and requeue.
func (r *EvalHubEvaluationJobFailureReconciler) assessPodImagePull(ctx context.Context, job *batchv1.Job, pod *corev1.Pod, now time.Time) failureAssessment {
	containers := imagePullRetryContainers(pod)
	activeKeys := make(map[string]struct{}, len(containers))
	for _, c := range containers {
		activeKeys[imagePullBackOffObservationKey(pod, c)] = struct{}{}
	}
	assessment := failureAssessment{err: r.pruneImagePullBackOffObservations(ctx, job, pod, activeKeys)}
	var events []corev1.Event
	var listErr error
	eventsLoaded := false
	for _, c := range containers {
		if c.reason != waitingReasonImagePullBackOff {
			if startedAt, ok := imagePullBackOffObservations(job)[imagePullBackOffObservationKey(pod, c)]; ok && !c.ranSince(startedAt) {
				assessment.waitFor(imagePullRetryRequeueAfter(startedAt, now))
			}
			continue
		}
		if !eventsLoaded {
			events, listErr = r.imagePullBackOffEvents(ctx, pod)
			eventsLoaded = true
		}
		startedAt, found, err := r.imagePullBackOffStartedAtFromEvents(ctx, job, pod, c, now, events, listErr)
		if err != nil {
			if assessment.err == nil {
				assessment.err = err
			}
			assessment.waitFor(30 * time.Second)
			if !found {
				continue
			}
		}
		if found && imagePullBackOffPastGrace(pod, startedAt, now) {
			assessment.message = fmt.Sprintf("%s: waiting reason=%s message=%s", c.name, waitingReasonImagePullBackOff, c.message)
			assessment.failed = true
			return assessment
		}
		assessment.waitFor(imagePullGracePeriodRemaining(pod, startedAt, now))
	}
	return assessment
}

// rememberImagePullBackOffStart persists an Event-derived episode start as an
// observation so the grace clock survives the Event disappearing later in the
// same episode. A failed patch schedules a short retry while the Event-derived
// start remains usable for the current decision. A stored start that still
// belongs to the current episode and is earlier wins (the episode may have
// started before the Event was emitted); a stale stored start is replaced.
func (r *EvalHubEvaluationJobFailureReconciler) rememberImagePullBackOffStart(ctx context.Context, job *batchv1.Job, pod *corev1.Pod, c imagePullBackOffContainer, startedAt time.Time) error {
	key := imagePullBackOffObservationKey(pod, c)
	observations := imagePullBackOffObservations(job)
	// Keep an earlier stored start only when it still belongs to the current pull
	// episode. A stored start that predates the container's last completed run is
	// from a previous episode and must not block recording this episode's Event
	// time: the fallback would otherwise reject the stale value and restart the
	// full grace window.
	if existing, ok := observations[key]; ok && !c.ranSince(existing) && !existing.After(startedAt) {
		return nil
	}
	patch := client.MergeFromWithOptions(job.DeepCopy(), client.MergeFromWithOptimisticLock{})
	observations[key] = startedAt.UTC()
	raw, err := marshalImagePullBackOffObservations(observations)
	if err != nil {
		log.FromContext(ctx).Error(err, "remember image pull backoff start: marshal failed",
			append(failureWatcherLogFields(), "job", job.Name, "pod", pod.Name, "container", c.name)...)
		return err
	}
	updated := job.DeepCopy()
	if updated.Annotations == nil {
		updated.Annotations = map[string]string{}
	}
	updated.Annotations[annotationImagePullBackOffObservations] = raw
	if err := r.Patch(ctx, updated, patch); err != nil {
		log.FromContext(ctx).Error(err, "remember image pull backoff start: patch failed",
			append(failureWatcherLogFields(), "job", job.Name, "pod", pod.Name, "container", c.name)...)
		return err
	}
	job.Annotations = updated.Annotations
	job.ResourceVersion = updated.ResourceVersion
	return nil
}

func (r *EvalHubEvaluationJobFailureReconciler) pruneImagePullBackOffObservations(ctx context.Context, job *batchv1.Job, pod *corev1.Pod, activeKeys map[string]struct{}) error {
	if job.Annotations == nil || strings.TrimSpace(job.Annotations[annotationImagePullBackOffObservations]) == "" {
		return nil
	}
	observations := imagePullBackOffObservations(job)
	changed := false
	podKeyPrefix := fmt.Sprintf("%s|", pod.UID)
	for key := range observations {
		if !strings.HasPrefix(key, podKeyPrefix) {
			continue
		}
		if _, ok := activeKeys[key]; ok {
			continue
		}
		delete(observations, key)
		changed = true
	}
	if !changed {
		return nil
	}
	patch := client.MergeFromWithOptions(job.DeepCopy(), client.MergeFromWithOptimisticLock{})
	if len(observations) == 0 {
		delete(job.Annotations, annotationImagePullBackOffObservations)
	} else {
		raw, err := marshalImagePullBackOffObservations(observations)
		if err != nil {
			return err
		}
		job.Annotations[annotationImagePullBackOffObservations] = raw
	}
	if len(job.Annotations) == 0 {
		job.Annotations = nil
	}
	return r.Patch(ctx, job, patch)
}

func (r *EvalHubEvaluationJobFailureReconciler) clearImagePullBackOffObservation(ctx context.Context, job *batchv1.Job) error {
	if job.Annotations == nil {
		return nil
	}
	if job.Annotations[annotationImagePullBackOffObservations] == "" {
		return nil
	}
	patch := client.MergeFromWithOptions(job.DeepCopy(), client.MergeFromWithOptimisticLock{})
	delete(job.Annotations, annotationImagePullBackOffObservations)
	if len(job.Annotations) == 0 {
		job.Annotations = nil
	}
	return r.Patch(ctx, job, patch)
}

// podVolumeMountFailureMessage returns a failure when a scheduled pending pod has not started any
// container after the grace period and kubelet has emitted FailedMount / FailedAttachVolume.
// Without a FailedMount Event we do not fail (avoids false positives on slow image pulls).
func (r *EvalHubEvaluationJobFailureReconciler) podVolumeMountFailureMessage(ctx context.Context, pod *corev1.Pod) (string, bool, error) {
	if !podMayBeVolumeMountStuck(pod) {
		return "", false, nil
	}
	startedAt := volumeMountScheduledAt(pod)
	if startedAt.IsZero() || time.Since(startedAt) <= schedulingGracePeriod {
		return "", false, nil
	}
	msg, found, err := r.failedMountEventMessage(ctx, pod)
	if err != nil {
		return "", false, err
	}
	if !found {
		return "", false, nil
	}
	if msg == "" {
		return "volume mount failed", true, nil
	}
	return fmt.Sprintf("volume mount failed: %s", msg), true, nil
}

func (r *EvalHubEvaluationJobFailureReconciler) failedMountEventMessage(ctx context.Context, pod *corev1.Pod) (string, bool, error) {
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	list := &corev1.EventList{}
	// Prefer an apiserver field selector so we do not list every Event in the namespace.
	// involvedObject.uid uniquely identifies the pod; kind=Pod is an optional extra constraint.
	err := reader.List(ctx, list, &client.ListOptions{
		Namespace: pod.Namespace,
		FieldSelector: fields.AndSelectors(
			fields.OneTermEqualSelector("involvedObject.kind", "Pod"),
			fields.OneTermEqualSelector("involvedObject.uid", string(pod.UID)),
		),
	})
	if err != nil {
		// Cached clients without an index (and some fake clients) reject FieldSelector; fall back
		// and filter in memory. Production uses APIReader, which forwards the selector to the API.
		log.FromContext(ctx).V(1).Info("event field selector list failed; falling back to namespace list",
			append(failureWatcherLogFields(), "pod", pod.Name, "namespace", pod.Namespace, "error", err.Error())...)
		list = &corev1.EventList{}
		if err2 := reader.List(ctx, list, client.InNamespace(pod.Namespace)); err2 != nil {
			return "", false, fmt.Errorf("list events for pod %s/%s: %w (field selector: %v)", pod.Namespace, pod.Name, err2, err)
		}
	}
	var (
		found    bool
		best     string
		bestTime time.Time
	)
	for i := range list.Items {
		ev := &list.Items[i]
		if ev.InvolvedObject.UID != pod.UID {
			continue
		}
		if ev.InvolvedObject.Kind != "" && ev.InvolvedObject.Kind != "Pod" {
			continue
		}
		if ev.Reason != eventReasonFailedMount && ev.Reason != eventReasonFailedAttachVolume {
			continue
		}
		found = true
		t := ev.LastTimestamp.Time
		if t.IsZero() {
			t = ev.EventTime.Time
		}
		if t.IsZero() {
			t = ev.CreationTimestamp.Time
		}
		if best == "" || t.After(bestTime) {
			best = strings.TrimSpace(ev.Message)
			bestTime = t
		}
	}
	if !found {
		return "", false, nil
	}
	// Ignore stale mount warnings: a transient FailedMount can remain on the pod after the
	// volume succeeds, while a slow image pull keeps containers in ContainerCreating.
	// Kubelet re-emits FailedMount while the mount keeps failing, so a recent Event is required.
	if !bestTime.IsZero() && time.Since(bestTime) > schedulingGracePeriod {
		return "", false, nil
	}
	return best, true, nil
}

// podOperatorOnlyFailureMessage returns true when the eval-hub init, adapter, or sidecar is in a state
// that typically means EvalHub was never notified (vs. adapter exiting after reporting failure).
// Scheduling failures (pod stuck in Pending, e.g. missing PVC) are also detected here.
// Volume mount failures (FailedMount) are handled separately in podVolumeMountFailureMessage (needs Events).
func podOperatorOnlyFailureMessage(pod *corev1.Pod, includeTerminated bool) (string, bool) {
	// A pod that never scheduled cannot run any container and will never call EvalHub.
	if msg, ok := podSchedulingFailureMessage(pod); ok {
		return msg, true
	}
	for _, name := range []string{initContainerName, adapterContainerName, sidecarContainerName} {
		if msg, ok := containerCannotReportToEvalHub(pod, name, includeTerminated); ok {
			return fmt.Sprintf("%s: %s", name, msg), true
		}
	}
	return "", false
}

// terminatedAdapterNeedsOperatorReport is true only when the adapter likely never reached EvalHub.
// The adapter often exits with Reason=Error and non-zero after it has already POSTed failed to EvalHub;
// treating that as operator-only would duplicate EvalHub events.
func terminatedAdapterNeedsOperatorReport(t *corev1.ContainerStateTerminated) bool {
	return t.Reason == "OOMKilled"
}

// terminatedInitOrSidecarNeedsOperatorReport catches init/sidecar failures that block or prevent callbacks.
func terminatedInitOrSidecarNeedsOperatorReport(t *corev1.ContainerStateTerminated) bool {
	return t.Reason == "OOMKilled" || t.Reason == "Error" ||
		(t.ExitCode != 0 && t.Reason != "Completed")
}

// Kubernetes ContainerStateWaiting.Reason values: container never ran successfully and EvalHub likely
// was not notified (operator-only path). Strings match kubelet/runtime (stable across releases).
const (
	waitingReasonImagePullBackOff           = "ImagePullBackOff"
	waitingReasonErrImagePull               = "ErrImagePull"
	waitingReasonRegistryUnavailable        = "RegistryUnavailable"
	waitingReasonSignatureValidationFailed  = "SignatureValidationFailed"
	waitingReasonCrashLoopBackOff           = "CrashLoopBackOff"
	waitingReasonCreateContainerConfigError = "CreateContainerConfigError"
	waitingReasonCreateContainerError       = "CreateContainerError"
	waitingReasonInvalidImageName           = "InvalidImageName"
	waitingReasonRunContainerError          = "RunContainerError"
)

var fatalContainerWaitingReasons = map[string]struct{}{
	waitingReasonCrashLoopBackOff:           {},
	waitingReasonCreateContainerConfigError: {},
	waitingReasonCreateContainerError:       {},
	waitingReasonInvalidImageName:           {},
	waitingReasonRunContainerError:          {},
}

func isFatalContainerWaitingReason(reason string) bool {
	_, ok := fatalContainerWaitingReasons[strings.TrimSpace(reason)]
	return ok
}

func containerStatusWaitingReason(cs *corev1.ContainerStatus) string {
	if cs.State.Waiting == nil {
		return ""
	}
	return strings.TrimSpace(cs.State.Waiting.Reason)
}

// waitingContainerFailureMessage lets fatalContainerWaitingReasons be the single
// source of truth for which waiting reasons are fatal; the image-pull reasons are
// excluded there and handled by the grace-period path instead.
func waitingContainerFailureMessage(w *corev1.ContainerStateWaiting) (string, bool) {
	reason := strings.TrimSpace(w.Reason)
	if isFatalContainerWaitingReason(reason) {
		return fmt.Sprintf("waiting reason=%s message=%s", reason, w.Message), true
	}
	return "", false
}

// containerCannotReportToEvalHub detects fatal init/adapter/sidecar states before or without a successful callback.
func containerCannotReportToEvalHub(pod *corev1.Pod, containerName string, includeTerminated bool) (string, bool) {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name != containerName {
			continue
		}
		if includeTerminated && cs.State.Terminated != nil {
			t := cs.State.Terminated
			needReport := terminatedInitOrSidecarNeedsOperatorReport(t)
			if containerName == adapterContainerName {
				needReport = terminatedAdapterNeedsOperatorReport(t)
			}
			if needReport {
				return fmt.Sprintf("terminated reason=%s exitCode=%d message=%s", t.Reason, t.ExitCode, t.Message), true
			}
		}
		if cs.State.Waiting != nil {
			if msg, ok := waitingContainerFailureMessage(cs.State.Waiting); ok {
				return msg, true
			}
		}
	}
	// Init container status lives in InitContainerStatuses
	for _, ics := range pod.Status.InitContainerStatuses {
		if ics.Name != containerName {
			continue
		}
		if includeTerminated && ics.State.Terminated != nil {
			t := ics.State.Terminated
			// Only eval-hub "init" appears here; use full non-adapter rules.
			if terminatedInitOrSidecarNeedsOperatorReport(t) {
				return fmt.Sprintf("terminated reason=%s exitCode=%d message=%s", t.Reason, t.ExitCode, t.Message), true
			}
		}
		if ics.State.Waiting != nil {
			if msg, ok := waitingContainerFailureMessage(ics.State.Waiting); ok {
				return msg, true
			}
		}
	}
	return "", false
}

func isEvalHubEvaluationJob(job *batchv1.Job) bool {
	if job.Labels[evalHubAppLabel] != evalHubAppValue {
		return false
	}
	if job.Labels[evalHubComponentLabel] != evalHubComponentValue {
		return false
	}
	return true
}

// benchmarkIDFromJob prefers the original EvalHub benchmark ID. Older Jobs may
// only carry a label, which can be used when the ID needed no sanitization.
// Only the Kueue reconciler uses this fallback; a report built from it that
// EvalHub rejects as an identity mismatch (errEvalHubFailureReportRejected) is
// treated as terminal for the submitted identity, so it is never retried
// indefinitely. The Job reconciler requires the benchmark_id annotation because
// a sanitized label is not a trustworthy benchmark identity.
func benchmarkIDFromJob(job *batchv1.Job) string {
	if id := strings.TrimSpace(job.Annotations[evalHubBenchmarkIDAnnotation]); id != "" {
		return id
	}
	return strings.TrimSpace(job.Labels[evalHubBenchmarkIDLabel])
}

// benchmarkIndexFromJob returns the EvalHub benchmark_index from the Job label (set by eval-hub k8s runtime).
// If missing or invalid, 0 is used (correct for single-benchmark jobs and older eval-hub images).
func benchmarkIndexFromJob(job *batchv1.Job) int {
	if job.Labels == nil {
		return 0
	}
	raw := strings.TrimSpace(job.Labels[evalHubBenchmarkIndexLabel])
	if raw == "" {
		return 0
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func failureAlreadyReported(job *batchv1.Job) bool {
	if job.Annotations == nil {
		return false
	}
	return job.Annotations[annotationFailureReported] == "true"
}

func failureReportRejected(job *batchv1.Job) bool {
	return job.Annotations[annotationFailureRejected] != ""
}

func failureReportSuperseded(job *batchv1.Job) bool {
	return job.Annotations[annotationFailureSuperseded] != ""
}

// serverAlreadyHandledFailure returns true when the EvalHub server has already set evaluation-phase=Failed
// on the Job, indicating the server reported the failure via its own event path. Prevents duplicate
// Events when both the server and operator can detect the same failure.
func serverAlreadyHandledFailure(job *batchv1.Job) bool {
	if job.Labels == nil {
		return false
	}
	return job.Labels[labelEvaluationPhase] == labelEvaluationPhaseFailed
}

func failureAcceptedReport(job *batchv1.Job) bool {
	if job.Annotations == nil {
		return false
	}
	return job.Annotations[annotationFailureAccepted] == "true"
}

func acceptedFailureMessage(job *batchv1.Job) string {
	if job.Annotations == nil {
		return ""
	}
	return strings.TrimSpace(job.Annotations[annotationFailureMessage])
}

// clearFailurePendingAnnotation removes the in-flight marker and logs when the
// cleanup patch fails. It also removes the saved request and diagnostic after a
// confirmed superseding result; unresolved requests remain until their outcome is known.
// When markSuperseded is set, the report is known to be unapplyable (EvalHub holds a
// terminal result), so a durable superseded marker is persisted with the same atomic
// patch to stop the reconciler re-reporting the same failure on every Job update.
func (r *EvalHubEvaluationJobFailureReconciler) clearFailurePendingAnnotation(ctx context.Context, job *batchv1.Job, failureLogMessage string, markSuperseded bool) error {
	revert := client.MergeFromWithOptions(job.DeepCopy(), client.MergeFromWithOptimisticLock{})
	delete(job.Annotations, annotationFailurePending)
	delete(job.Annotations, annotationFailureRequest)
	delete(job.Annotations, annotationFailureDiagnostic)
	if markSuperseded {
		if job.Annotations == nil {
			job.Annotations = map[string]string{}
		}
		job.Annotations[annotationFailureSuperseded] = "true"
	}
	if len(job.Annotations) == 0 {
		job.Annotations = nil
	}
	if err := r.Patch(ctx, job, revert); err != nil {
		log.FromContext(ctx).Error(err, failureLogMessage,
			append(failureWatcherLogFields(), "action", "revert_pending_failed", "job", job.Name)...)
		return err
	}
	return nil
}

// evalHubFailureRequest is persisted before sending so an uncertain POST can
// be recovered without relying on a transient Pod failure signal. Namespace is
// supplied by the owning Job; the benchmark identity and message are immutable.
type evalHubFailureRequest struct {
	JobID          string `json:"job_id"`
	ProviderID     string `json:"provider_id"`
	BenchmarkID    string `json:"benchmark_id"`
	BenchmarkIndex int    `json:"benchmark_index"`
	Message        string `json:"message"`
	ExitCode       int32  `json:"exit_code,omitempty"`
	Precondition   string `json:"precondition,omitempty"`
	CompletedAt    string `json:"completed_at,omitempty"`
	// RequestID is a stable, opaque identifier generated once per report and
	// persisted with it. Replays reuse it so EvalHub can recognise a redelivery
	// and confirm the original outcome; an already_terminal outcome echoing this
	// ID proves this report was applied (see conditionalFailureReportResult).
	RequestID string `json:"request_id,omitempty"`
}

// evalHubFailureDiagnostic survives permanent rejection until an explicit retry
// settles. Identity is deliberately omitted so corrected Job metadata takes effect.
type evalHubFailureDiagnostic struct {
	Message     string `json:"message"`
	ExitCode    int32  `json:"exit_code,omitempty"`
	CompletedAt string `json:"completed_at,omitempty"`
}

// JSON body compatible with EvalHub pkg/api StatusEvent.
type benchmarkStatusEventPayload struct {
	ProviderID     string       `json:"provider_id"`
	ID             string       `json:"id"`
	BenchmarkIndex int          `json:"benchmark_index,omitempty"`
	Status         string       `json:"status"`
	ErrorMessage   *msgInfoJSON `json:"error_message,omitempty"`
	CompletedAt    string       `json:"completed_at,omitempty"`
	Precondition   string       `json:"precondition,omitempty"`
	// RequestID is the stable identifier of the originating failure report,
	// echoed back by EvalHub to confirm the original outcome of a replayed
	// conditional request (see conditionalFailureReportResult).
	RequestID string `json:"request_id,omitempty"`
}

type msgInfoJSON struct {
	Message     string `json:"message"`
	MessageCode string `json:"message_code"`
}

type statusEventPayload struct {
	BenchmarkStatusEvent *benchmarkStatusEventPayload `json:"benchmark_status_event"`
}

func evalHubTLSRootCAs() (*x509.CertPool, error) {
	var pool *x509.CertPool
	if sys, err := x509.SystemCertPool(); err == nil && sys != nil {
		pool = sys
	} else {
		pool = x509.NewCertPool()
	}
	if b, err := os.ReadFile(openshiftServiceCAMountPath); err == nil && len(b) > 0 {
		pool.AppendCertsFromPEM(b)
	}
	if extraPath := strings.TrimSpace(os.Getenv(evalHubExtraCABundleEnv)); extraPath != "" {
		// #nosec G304 G703 -- extraPath is an operator deployment setting, not workload input; it
		// names an extra CA bundle the operator administrator mounts into the operator pod
		b, err := os.ReadFile(extraPath)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", evalHubExtraCABundleEnv, err)
		}
		pool.AppendCertsFromPEM(b)
	}
	return pool, nil
}

// newEvalHubHTTPClient returns an HTTP client suitable for https://<evalhub>.<ns>.svc...:8443.
// It trusts the OpenShift service CA (for in-cluster serving certs) and attaches the operator's
// service account bearer credentials like rest.TransportFor would for the API server.
func newEvalHubHTTPClient(restCfg *rest.Config) (*http.Client, error) {
	rootCAs, err := evalHubTLSRootCAs()
	if err != nil {
		return nil, err
	}
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.TLSClientConfig = &tls.Config{
		RootCAs:    rootCAs,
		MinVersion: tls.VersionTLS12,
	}
	rt, err := transport.New(&transport.Config{
		Transport:       base,
		BearerToken:     restCfg.BearerToken,
		BearerTokenFile: restCfg.BearerTokenFile,
		Username:        restCfg.Username,
		Password:        restCfg.Password,
	})
	if err != nil {
		return nil, fmt.Errorf("evalhub http transport: %w", err)
	}
	return &http.Client{Transport: rt, Timeout: 30 * time.Second}, nil
}

// errEvalHubReportAlreadyTerminal is returned when EvalHub answers the failure
// POST with 409 Conflict (JobCanNotBeUpdated): the job already holds a terminal
// status, so a previous report was delivered and the POST must not be retried.
var errEvalHubReportAlreadyTerminal = errors.New("evalhub job already in a terminal state")

func postEvalHubBenchmarkFailed(ctx context.Context, restCfg *rest.Config, baseURL, tenant string, report evalHubFailureRequest, messageCode string) error {
	httpClient, err := newEvalHubHTTPClient(restCfg)
	if err != nil {
		return err
	}
	if messageCode == "" {
		messageCode = messageCodeRuntimeFailure
	}

	body := statusEventPayload{
		BenchmarkStatusEvent: &benchmarkStatusEventPayload{
			ProviderID:     report.ProviderID,
			ID:             report.BenchmarkID,
			BenchmarkIndex: report.BenchmarkIndex,
			Status:         "failed",
			CompletedAt:    report.CompletedAt,
			Precondition:   report.Precondition,
			RequestID:      report.RequestID,
			ErrorMessage: &msgInfoJSON{
				Message:     report.Message,
				MessageCode: messageCode,
			},
		},
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}

	url := fmt.Sprintf(eventsPathFmt, baseURL, report.JobID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(httpHeaderTenant, tenant)

	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if report.Precondition != "" {
		return conditionalFailureReportResult(resp, report.RequestID)
	}
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusConflict {
			body, readErr := io.ReadAll(resp.Body)
			if readErr != nil {
				// An unreadable 409 body cannot prove the job is in a non-failure
				// state: EvalHub may have accepted this report in a previous POST
				// and only the accepted marker was lost. Surface it as an unknown
				// conflict so the caller retries instead of dropping the report.
				return fmt.Errorf("%w: EvalHub events returned %s: body unreadable: %v",
					errEvalHubReportConflictUnknown, resp.Status, readErr)
			}
			// EvalHub's JobCanNotBeUpdated message names the current state:
			// "The job ... can not be failed because it is '<state>'."
			// Only a precise failure terminal state proves our report was
			// delivered; cancelled and completed jobs also answer 409 without any
			// failure having been delivered, and the aggregate partially_failed
			// state does not identify which benchmark failed.
			switch {
			case isEvalHubFailureTerminalState(body):
				return fmt.Errorf("%w: EvalHub events returned %s", errEvalHubReportAlreadyTerminal, resp.Status)
			case isEvalHubNonFailureTerminalState(body), isEvalHubAggregateFailureState(body):
				// Aggregate states do not prove this benchmark's outcome. In
				// particular, cancellation preserves previously failed benchmarks.
				// Recover a lost failure marker only after checking its own state.
				state, stateErr := fetchEvalHubBenchmarkState(ctx, restCfg, baseURL, tenant, report.JobID, report.ProviderID, report.BenchmarkID, report.BenchmarkIndex)
				if errors.Is(stateErr, errEvalHubJobNotFound) {
					// EvalHub no longer holds the job: no failure report can be
					// recorded or recovered, and retrying can never succeed.
					return fmt.Errorf("%w: EvalHub events returned %s: %v", errEvalHubReportSuperseded, resp.Status, stateErr)
				}
				if stateErr != nil {
					return fmt.Errorf("%w: EvalHub events returned %s: benchmark state unavailable: %v",
						errEvalHubReportConflictUnknown, resp.Status, stateErr)
				}
				switch state {
				case "failed":
					return fmt.Errorf("%w: EvalHub events returned %s (benchmark state failed)", errEvalHubReportAlreadyTerminal, resp.Status)
				case "completed", "cancelled", "canceled":
					return fmt.Errorf("%w: EvalHub events returned %s (benchmark state %s)", errEvalHubReportSuperseded, resp.Status, state)
				default:
					return fmt.Errorf("%w: EvalHub events returned %s: benchmark state %q is not terminal",
						errEvalHubReportConflictUnknown, resp.Status, state)
				}
			default:
				return fmt.Errorf("%w: EvalHub events returned %s: %s", errEvalHubReportConflictUnknown, resp.Status, body)
			}
		} else {
			// 400/404/422 are permanent client errors: the report (typically a
			// sanitized benchmark_id label) does not match EvalHub's known benchmark
			// identity. Surface them as a rejection so callers can stop retrying the
			// same identity instead of polling forever; other statuses keep their
			// retryable behavior. Keep the server's diagnostic on the rejection so
			// the persisted marker names the rejected identity.
			switch resp.StatusCode {
			case http.StatusBadRequest, http.StatusNotFound, http.StatusUnprocessableEntity:
				return fmt.Errorf("%w: HTTP %d%s", errEvalHubFailureReportRejected, resp.StatusCode, conditionalFailureResponseDetails(resp))
			}
		}
		return fmt.Errorf("EvalHub events returned %s", resp.Status)
	}
	return nil
}

// conditionalFailureReportResult confirms delivery only from EvalHub's explicit outcome.
// requestID is the stable identifier of the persisted failure report (empty for legacy
// requests or requests without one); it lets EvalHub confirm the original outcome of a
// replayed conditional request whose first response was lost.
func conditionalFailureReportResult(resp *http.Response, requestID string) error {
	switch resp.StatusCode {
	case http.StatusBadRequest, http.StatusNotFound, http.StatusUnprocessableEntity:
		return fmt.Errorf("%w: HTTP %d%s", errEvalHubConditionalReportRejected, resp.StatusCode, conditionalFailureResponseDetails(resp))
	case http.StatusOK:
		// The response carries only one small status field.
		const maxOutcomeBytes = 4096
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxOutcomeBytes+1))
		if err != nil {
			return fmt.Errorf("read conditional EvalHub failure outcome: %w", err)
		}
		if len(body) > maxOutcomeBytes {
			return fmt.Errorf("conditional EvalHub failure outcome exceeds %d bytes", maxOutcomeBytes)
		}
		var result struct {
			Outcome   string `json:"outcome"`
			RequestID string `json:"request_id,omitempty"`
		}
		if err := json.Unmarshal(body, &result); err != nil {
			return fmt.Errorf("decode conditional EvalHub failure outcome: %w", err)
		}
		switch result.Outcome {
		case "applied":
			return nil
		case "already_terminal":
			// An already_terminal outcome alone cannot prove this report was
			// applied: an adapter may have terminated the benchmark without
			// applying it. Confirm delivery only when EvalHub echoes the stable
			// request ID of the persisted report, e.g. on a replay whose first
			// response was lost.
			if id := strings.TrimSpace(result.RequestID); id != "" && id == strings.TrimSpace(requestID) {
				return nil
			}
			return fmt.Errorf("%w: evaluation or benchmark already terminal", errEvalHubReportSuperseded)
		default:
			return fmt.Errorf("unexpected conditional EvalHub failure outcome %q", result.Outcome)
		}
	default:
		return fmt.Errorf("conditional EvalHub failure report returned %s without an outcome%s", resp.Status, conditionalFailureResponseDetails(resp))
	}
}

// conditionalFailureResponseDetails accepts only EvalHub's structured error
// fields. Unreadable, oversized, or non-JSON bodies never change retry policy.
func conditionalFailureResponseDetails(resp *http.Response) string {
	if resp.Body == nil {
		return ""
	}
	const maxErrorBytes = 4096
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBytes+1))
	if err != nil || len(body) > maxErrorBytes {
		return ""
	}
	var detail struct {
		MessageCode string `json:"message_code"`
		Message     string `json:"message"`
		Trace       string `json:"trace"`
	}
	if err := json.Unmarshal(body, &detail); err != nil {
		return ""
	}
	var parts []string
	if code := boundedJobDiagnostic(detail.MessageCode, 64); code != "" {
		parts = append(parts, "message_code="+code)
	}
	if message := boundedJobDiagnostic(detail.Message, 512); message != "" {
		parts = append(parts, "message="+message)
	}
	if trace := boundedJobDiagnostic(detail.Trace, 128); trace != "" {
		parts = append(parts, "trace="+trace)
	}
	if len(parts) == 0 {
		return ""
	}
	return ": " + strings.Join(parts, "; ")
}

// newFailureReportRequestID returns a stable, opaque identifier for a failure report.
// It is persisted with the pending request and reused across retries and operator
// restarts so EvalHub can recognise a redelivery and confirm the original outcome.
func newFailureReportRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err == nil {
		return fmt.Sprintf("report-%x", b[:])
	}
	// crypto/rand should never fail; fall back to a time-based unique value.
	return fmt.Sprintf("report-%d", time.Now().UnixNano())
}

// evalHubJobBenchmarkState is the per-benchmark status returned by
// GET /api/v1/evaluations/jobs/{id} (eval-hub pkg/api.BenchmarkStatus).
// BenchmarkIndex is optional: legacy EvalHub responses omit it, which must be
// distinguishable from an explicit zero.
type evalHubJobBenchmarkState struct {
	ProviderID     string `json:"provider_id"`
	ID             string `json:"id"`
	BenchmarkIndex *int   `json:"benchmark_index"`
	Status         string `json:"status"`
}

// evalHubJobResourceStatus carries the status section of the job resource.
type evalHubJobResourceStatus struct {
	Status struct {
		State      string                     `json:"state"`
		Benchmarks []evalHubJobBenchmarkState `json:"benchmarks"`
	} `json:"status"`
}

// fetchEvalHubBenchmarkState reads this benchmark's own state from EvalHub. The
// 409 body only names the aggregate job state, so a conflict alone
// cannot prove whether this benchmark's failure was recorded. Matching prefers
// the benchmark index but falls back to provider+ID so older EvalHub images that
// omit benchmark_index still resolve.
func fetchEvalHubBenchmarkState(ctx context.Context, restCfg *rest.Config, baseURL, tenant, jobID, providerID, benchmarkID string, benchmarkIndex int) (string, error) {
	httpClient, err := newEvalHubHTTPClient(restCfg)
	if err != nil {
		return "", err
	}
	url := fmt.Sprintf(evalHubJobPathFmt, baseURL, jobID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set(httpHeaderTenant, tenant)

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("read EvalHub job %s: %w", jobID, err)
	}
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusNotFound {
			return "", fmt.Errorf("%w: EvalHub job %s no longer exists", errEvalHubJobNotFound, jobID)
		}
		return "", fmt.Errorf("EvalHub job %s returned %s: %s", jobID, resp.Status, body)
	}
	var resource evalHubJobResourceStatus
	if err := json.Unmarshal(body, &resource); err != nil {
		return "", fmt.Errorf("decode EvalHub job %s: %w", jobID, err)
	}
	// Match the requested index exactly. An unindexed record (legacy EvalHub
	// response) can stand in only when it is the single match: attributing one of
	// several unindexed records to this benchmark could take another entry's
	// state, and an explicit different index means the record is another run.
	var unindexed []string
	explicitOtherIndex := 0
	for i := range resource.Status.Benchmarks {
		b := &resource.Status.Benchmarks[i]
		if b.ProviderID != providerID || b.ID != benchmarkID {
			continue
		}
		state := strings.ToLower(strings.TrimSpace(b.Status))
		if b.BenchmarkIndex == nil {
			unindexed = append(unindexed, state)
			continue
		}
		if *b.BenchmarkIndex == benchmarkIndex {
			return state, nil
		}
		explicitOtherIndex++
	}
	switch {
	case len(unindexed) == 1 && explicitOtherIndex == 0:
		return unindexed[0], nil
	case len(unindexed) > 1:
		return "", fmt.Errorf("benchmark %s/%s for index %d is ambiguous: %d unindexed records match in EvalHub job %s",
			providerID, benchmarkID, benchmarkIndex, len(unindexed), jobID)
	case len(unindexed) == 1:
		return "", fmt.Errorf("benchmark %s/%s for index %d is ambiguous: an unindexed record and records for other indices match in EvalHub job %s",
			providerID, benchmarkID, benchmarkIndex, jobID)
	default:
		// EvalHub creates benchmark status entries on the first event. An
		// absent entry can still receive a report while the evaluation is active.
		switch resource.Status.State {
		case "pending", "running":
			return "pending", nil
		case "cancelled", "canceled":
			return "cancelled", nil
		default:
			return "", fmt.Errorf("benchmark %s/%s (index %d) not found in EvalHub job %s", providerID, benchmarkID, benchmarkIndex, jobID)
		}
	}
}

// errEvalHubJobNotFound is returned when EvalHub no longer holds the evaluation
// job (404): no failure report can be recorded or recovered.
var errEvalHubJobNotFound = errors.New("evalhub job not found")

var errEvalHubConditionalReportRejected = errors.New("conditional EvalHub failure report rejected")

// errEvalHubFailureReportRejected is returned when EvalHub answers an unconditional
// failure POST with a permanent client error (400/404/422), e.g. because the submitted
// benchmark identity (often a sanitized label fallback) is not recognised. Like the
// conditional rejection, this outcome is permanent for the submitted identity; it must
// not be retried until the benchmark identity is corrected.
var errEvalHubFailureReportRejected = errors.New("evalhub failure report rejected")

// errEvalHubReportSuperseded indicates that this report cannot be applied.
// Conditional requests use EvalHub's explicit outcome. Unconditional requests
// still resolve conflicts from the benchmark's status.
var errEvalHubReportSuperseded = errors.New("evalhub failure report superseded")

// errEvalHubReportConflictUnknown is returned when EvalHub answers the failure
// POST with 409 Conflict but the response body cannot be classified: it is
// unreadable, empty, or does not name a recognisable job state. The report may
// or may not have been delivered, so the POST must stay eligible for retry
// rather than being treated as a confirmed non-failure terminal state.
var errEvalHubReportConflictUnknown = errors.New("evalhub job conflict state unknown")

// isEvalHubFailureTerminalState reports whether a 409 response body proves the
// job ended in a failure state. EvalHub's JobCanNotBeUpdated message names the
// current state: "... can not be failed because it is 'failed'." Only the
// precise per-job "failed" state proves this benchmark's failure was recorded:
// "partially_failed" is an aggregate state that does not identify which
// benchmark failed, so it must never select the promotion path.
func isEvalHubFailureTerminalState(body []byte) bool {
	return strings.Contains(strings.ToLower(string(body)), "'failed'")
}

// isEvalHubNonFailureTerminalState reports whether a 409 response body proves
// the job is terminal without recording this benchmark's failure: cancelled or
// completed. The aggregate partially_failed state is deliberately excluded:
// only this benchmark's own status can prove whether its failure was recorded.
func isEvalHubNonFailureTerminalState(body []byte) bool {
	text := strings.ToLower(string(body))
	return strings.Contains(text, "'cancelled'") ||
		strings.Contains(text, "'canceled'") ||
		strings.Contains(text, "'completed'")
}

// isEvalHubAggregateFailureState reports whether the 409 response body names the
// aggregate partially_failed job state, which does not identify which benchmark
// failed and therefore needs a per-benchmark status lookup.
func isEvalHubAggregateFailureState(body []byte) bool {
	return strings.Contains(strings.ToLower(string(body)), "'partially_failed'")
}
