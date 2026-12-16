/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package evalhub

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta1"
)

// kueueWorkloadReasonInadmissible matches Kueue's Workload condition Reason when quota cannot be reserved.
const kueueWorkloadReasonInadmissible = "Inadmissible"

// After a successful POST to EvalHub, the Workload is annotated so we do not report the same
// failure on every reconcile.
const annotationKueueFailedWorkloadEventReported = "trustyai.opendatahub.io/evalhub-kueue-failed-workload-reported"

// annotationKueueFailureRejected records a benchmark identity (the benchmark_id annotation, or the
// legacy label fallback used by benchmarkIDFromJob) that EvalHub rejected as an identity mismatch
// for the owning Job. While the Job's benchmark identity equals the stored value the report is
// terminal for that identity and is not retried; a corrected benchmark_id annotation changes the
// identity and re-enables a new attempt.
const annotationKueueFailureRejected = "trustyai.opendatahub.io/evalhub-kueue-failure-rejected"

// messageCodeGPUUnavailable is sent to EvalHub when Kueue cannot admit a workload because GPU
// resources required by the adapter are not available in the requested queue.
const messageCodeGPUUnavailable = "gpu_unavailable"

// gpuResourceSuffixes are the trailing parts of Kubernetes extended resource names that identify
// GPU accelerators (e.g. "nvidia.com/gpu", "amd.com/gpu"). We match by suffix to avoid hard-coding
// vendor-specific resource names and to remain forward-compatible.
var gpuResourceSuffixes = []string{"/gpu", ".gpu"}

// evalHubEvaluationFailedKueueWorkloadsControllerName matches ctrl.NewControllerManagedBy(mgr).Named(...).
const evalHubEvaluationFailedKueueWorkloadsControllerName = "evalhub-evaluation-failed-kueue-workloads"

// evaluationFailedKueueWorkloadsLogFields mirrors failureWatcherLogFields for the Job failure reconciler.
func evaluationFailedKueueWorkloadsLogFields() []any {
	return []any{
		"evalhub_watcher", "kueue_failed_workloads",
		"controller", evalHubEvaluationFailedKueueWorkloadsControllerName,
	}
}

//+kubebuilder:rbac:groups=kueue.x-k8s.io,resources=workloads,verbs=get;list;watch;patch
//+kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;patch
//+kubebuilder:rbac:groups="",resources=events,verbs=create;patch
//+kubebuilder:rbac:groups=trustyai.opendatahub.io,resources=evalhubs,verbs=get

// EvalHubEvaluationFailedKueueWorkloadsReconciler POSTs a failed benchmark event to EvalHub when a Kueue
// Workload has QuotaReserved=False with Reason=Inadmissible and is owned by an EvalHub evaluation Job.
type EvalHubEvaluationFailedKueueWorkloadsReconciler struct {
	client.Client
	RESTConfig    *rest.Config
	EventRecorder record.EventRecorder
	// tenantNS is the same instance updated by EvalHubEvaluationJobFailureReconciler's Namespace watch.
	tenantNS *evalHubTenantNamespaces
}

// registerEvalHubEvaluationFailedKueueWorkloadsReconciler registers a Workload watch; it is invoked from
// EvalHubReconciler.SetupWithManager; tenantNS is the same instance passed to registerEvalHubEvaluationJobFailureController.
func registerEvalHubEvaluationFailedKueueWorkloadsReconciler(mgr manager.Manager, tenantNS *evalHubTenantNamespaces) error {
	if tenantNS == nil {
		return fmt.Errorf("evalhub failed kueue workloads: tenantNS is nil")
	}
	r := &EvalHubEvaluationFailedKueueWorkloadsReconciler{
		Client:        mgr.GetClient(),
		RESTConfig:    rest.CopyConfig(mgr.GetConfig()),
		tenantNS:      tenantNS,
		EventRecorder: mgr.GetEventRecorderFor("trustyai-service-operator"),
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named(evalHubEvaluationFailedKueueWorkloadsControllerName).
		For(&kueue.Workload{}, builder.WithPredicates(workloadFailurePredicate(r))).
		Complete(r)
}

func workloadFailurePredicate(r *EvalHubEvaluationFailedKueueWorkloadsReconciler) predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			wl, ok := e.Object.(*kueue.Workload)
			return ok && workloadEnqueueCandidate(wl, r.tenantNS)
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			newWl, ok := e.ObjectNew.(*kueue.Workload)
			return ok && workloadEnqueueCandidate(newWl, r.tenantNS)
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// workloadEnqueueCandidate mirrors jobUpdatePredicate: tenant namespace, not yet reported, has Job owner,
// and QuotaReserved=False with Reason=Inadmissible (including informer replay on Create).
func workloadEnqueueCandidate(wl *kueue.Workload, tenantNS *evalHubTenantNamespaces) bool {
	if wl == nil || tenantNS == nil || !tenantNS.IsTenant(wl.Namespace) {
		return false
	}
	if workloadFailedEventAlreadyReported(wl) {
		return false
	}
	if _, _, hasJob := jobOwnerFromWorkload(wl); !hasJob {
		return false
	}
	_, has := workloadQuotaReservedInadmissibleCondition(wl)
	return has
}

func workloadFailedEventAlreadyReported(wl *kueue.Workload) bool {
	if wl.Annotations == nil {
		return false
	}
	return wl.Annotations[annotationKueueFailedWorkloadEventReported] == "true"
}

// workloadQuotaReservedInadmissibleCondition returns a workload condition matching Kueue admission failure:
// Type QuotaReserved, Status False, Reason Inadmissible.
func workloadQuotaReservedInadmissibleCondition(wl *kueue.Workload) (*metav1.Condition, bool) {
	for i := range wl.Status.Conditions {
		c := &wl.Status.Conditions[i]
		if c.Type == kueue.WorkloadQuotaReserved &&
			c.Status == metav1.ConditionFalse &&
			c.Reason == kueueWorkloadReasonInadmissible {
			return c, true
		}
	}
	return nil, false
}

// jobOwnerFromWorkload returns the batch/v1 Job owner reference:
//
//	.metadata.ownerReferences[] | select(.kind=="Job")
func jobOwnerFromWorkload(wl *kueue.Workload) (name string, uid types.UID, ok bool) {
	for _, ref := range wl.OwnerReferences {
		if ref.Kind != "Job" {
			continue
		}
		if ref.APIVersion == batchv1.SchemeGroupVersion.String() || ref.APIVersion == "batch/v1" {
			return ref.Name, ref.UID, true
		}
	}
	return "", "", false
}

// jobRequestsGPU returns true if any container in the Job's pod template requests GPU resources.
func jobRequestsGPU(job *batchv1.Job) bool {
	return podSpecRequestsGPU(&job.Spec.Template.Spec)
}

func podSpecRequestsGPU(spec *corev1.PodSpec) bool {
	for _, c := range spec.InitContainers {
		if containerRequestsGPU(c) {
			return true
		}
	}
	for _, c := range spec.Containers {
		if containerRequestsGPU(c) {
			return true
		}
	}
	return false
}

func containerRequestsGPU(c corev1.Container) bool {
	for name := range c.Resources.Requests {
		if isGPUResource(string(name)) {
			return true
		}
	}
	for name := range c.Resources.Limits {
		if isGPUResource(string(name)) {
			return true
		}
	}
	return false
}

func isGPUResource(name string) bool {
	for _, suffix := range gpuResourceSuffixes {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return false
}

// kueueConditionMentionsGPU returns true when the Kueue inadmissible condition message references
// a GPU resource by name (e.g. "nvidia.com/gpu"). This lets us distinguish GPU-specific quota
// failures from other admission failures without parsing structured data out of free-form text.
func kueueConditionMentionsGPU(msg string) bool {
	for _, field := range strings.Fields(msg) {
		token := strings.Trim(field, `",.;:()[]{}`)
		// K8s extended resources are qualified names containing "/".
		if strings.Contains(token, "/") && isGPUResource(token) {
			return true
		}
	}
	return false
}

// classifyKueueAdmissionFailure analyses an inadmissible Kueue workload and the owning Job to
// produce a user-facing failure message and EvalHub message code. It intentionally avoids exposing
// internal cluster details (queue names, flavor names, raw quota numbers).
func classifyKueueAdmissionFailure(job *batchv1.Job, cond *metav1.Condition) (msg, messageCode string) {
	if jobRequestsGPU(job) && kueueConditionMentionsGPU(cond.Message) {
		return "GPU resources required by this evaluation are not currently available in the requested queue. The job will run when GPU capacity becomes available.", messageCodeGPUUnavailable
	}
	// Non-GPU or unrecognised failure: surface a generic queue-error without internal detail.
	return "The evaluation job cannot be admitted to the requested queue. The job will run when sufficient resources become available.", messageCodeQueueError
}

func (r *EvalHubEvaluationFailedKueueWorkloadsReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := log.FromContext(ctx)
	log.Info("reconcile start",
		append(evaluationFailedKueueWorkloadsLogFields(), "action", "reconcile", "namespace", req.Namespace, "name", req.Name)...)

	if r.tenantNS == nil {
		return ctrl.Result{}, fmt.Errorf("tenantNS is nil")
	}

	var wl kueue.Workload
	if err := r.Get(ctx, req.NamespacedName, &wl); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	alreadyReported := workloadFailedEventAlreadyReported(&wl)

	cond, ok := workloadQuotaReservedInadmissibleCondition(&wl)
	if !ok {
		return ctrl.Result{}, nil
	}

	jobName, jobUID, hasJobOwner := jobOwnerFromWorkload(&wl)
	if !hasJobOwner {
		log.V(1).Info("skip workload: no batch/v1 Job ownerReference",
			append(evaluationFailedKueueWorkloadsLogFields(), "action", "skip_no_job_owner",
				"workload", client.ObjectKeyFromObject(&wl), "queue", wl.Spec.QueueName)...)
		return ctrl.Result{}, nil
	}

	var job batchv1.Job
	jobKey := types.NamespacedName{Namespace: wl.Namespace, Name: jobName}
	if err := r.Get(ctx, jobKey, &job); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("get owning Job %s/%s: %w", wl.Namespace, jobName, err)
	}
	if job.UID != jobUID {
		log.V(1).Info("skip workload: Job UID does not match ownerReference",
			append(evaluationFailedKueueWorkloadsLogFields(), "action", "skip_job_uid_mismatch",
				"namespace", req.Namespace, "workload", req.Name, "job", jobName)...)
		return ctrl.Result{}, nil
	}

	if !isEvalHubEvaluationJob(&job) {
		log.V(1).Info("skip workload: owning Job is not an EvalHub evaluation job",
			append(evaluationFailedKueueWorkloadsLogFields(), "action", "skip_not_evalhub_job",
				"namespace", req.Namespace, "workload", req.Name, "job", job.Name)...)
		return ctrl.Result{}, nil
	}

	if !r.tenantNS.IsTenant(job.Namespace) {
		return ctrl.Result{}, nil
	}

	if failureAlreadyReported(&job) {
		return ctrl.Result{}, nil
	}
	if serverAlreadyHandledFailure(&job) {
		log.V(1).Info("skip: EvalHub server already set failure label on Job",
			append(evaluationFailedKueueWorkloadsLogFields(), "action", "skip_server_handled",
				"workload", wl.Name, "job", job.Name, "namespace", job.Namespace)...)
		return ctrl.Result{}, nil
	}

	// Workload annotation was written but the Job labels were not (partial commit from a
	// previous reconcile). Retry only the Job patch — skip the POST and Event.
	if alreadyReported {
		failureMsg, _ := classifyKueueAdmissionFailure(&job, cond)
		if err := r.patchJobFailureLabels(ctx, &job, failureMsg); err != nil {
			log.Error(err, "retry: failed to patch Job failure labels",
				append(evaluationFailedKueueWorkloadsLogFields(), "action", "retry_patch_job_labels_failed",
					"job", job.Name, "namespace", job.Namespace)...)
			return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
		}
		return ctrl.Result{}, nil
	}

	jobID := strings.TrimSpace(job.Labels[evalHubJobIDLabel])
	if jobID == "" {
		log.V(1).Info("skip EvalHub POST: missing job_id label on Job",
			append(evaluationFailedKueueWorkloadsLogFields(), "action", "skip_missing_label",
				"workload", wl.Name, "job", job.Name, "namespace", job.Namespace, "label", evalHubJobIDLabel)...)
		return ctrl.Result{}, nil
	}

	providerID := job.Labels[evalHubProviderIDLabel]
	benchmarkID := benchmarkIDFromJob(&job)
	if providerID == "" || benchmarkID == "" {
		log.V(1).Info("skip EvalHub POST: missing provider_id label or benchmark_id metadata on Job",
			append(evaluationFailedKueueWorkloadsLogFields(), "action", "skip_missing_label",
				"workload", wl.Name, "job", job.Name, "namespace", job.Namespace)...)
		return ctrl.Result{}, nil
	}
	// A previous attempt was rejected as an identity mismatch for this exact benchmark
	// identity (typically a sanitized label fallback). The outcome is terminal for the
	// current identity; only a corrected benchmark_id annotation re-enables an attempt.
	// This reconciler watches Workloads only, so a corrected annotation on the Job cannot
	// trigger an immediate reconcile; requeue slowly to pick it up.
	if rejected := strings.TrimSpace(job.Annotations[annotationKueueFailureRejected]); rejected != "" && rejected == benchmarkID {
		log.V(1).Info("skip EvalHub POST: benchmark identity previously rejected as an identity mismatch; a corrected benchmark_id annotation re-enables the report",
			append(evaluationFailedKueueWorkloadsLogFields(), "action", "skip_benchmark_rejected",
				"workload", wl.Name, "job", job.Name, "namespace", job.Namespace, "benchmarkID", benchmarkID)...)
		return ctrl.Result{RequeueAfter: time.Minute}, nil
	}

	benchmarkIndex := benchmarkIndexFromJob(&job)

	baseURL, err := evalHubBaseURLFromJob(ctx, r.Client, &job)
	if err != nil {
		if errors.Is(err, ErrMissingEvalHubLabels) {
			log.V(1).Info("cannot resolve EvalHub URL from Job",
				append(evaluationFailedKueueWorkloadsLogFields(), "action", "skip_no_evalhub_url",
					"workload", wl.Name, "job", job.Name, "namespace", job.Namespace, "error", err.Error())...)
			return ctrl.Result{}, nil
		}
		log.V(1).Info("cannot resolve EvalHub URL from Job",
			append(evaluationFailedKueueWorkloadsLogFields(), "action", "skip_no_evalhub_url",
				"workload", wl.Name, "job", job.Name, "namespace", job.Namespace, "error", err.Error())...)
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}

	failureMsg, failureCode := classifyKueueAdmissionFailure(&job, cond)

	report := evalHubFailureRequest{
		JobID: jobID, ProviderID: providerID, BenchmarkID: benchmarkID,
		BenchmarkIndex: benchmarkIndex, Message: failureMsg,
	}
	if err := postEvalHubBenchmarkFailed(ctx, r.RESTConfig, baseURL, job.Namespace, report, failureCode); err != nil && !errors.Is(err, errEvalHubReportAlreadyTerminal) {
		switch {
		case errors.Is(err, errEvalHubReportSuperseded):
			// EvalHub declined the report; do not retry it.
			return ctrl.Result{}, nil
		case errors.Is(err, errEvalHubFailureReportRejected):
			// Permanent identity mismatch for this benchmark identity; persist the
			// rejected identity so the workload is not re-posted on every reconcile.
			// A corrected benchmark_id annotation changes the identity and re-enables
			// the report. Transport failures keep the 30s requeue below.
			log.Error(err, "EvalHub rejected the failure report identity; treating it as terminal for the current benchmark identity",
				append(evaluationFailedKueueWorkloadsLogFields(), "action", "post_events_rejected",
					"workload", wl.Name, "workloadNamespace", wl.Namespace, "queue", wl.Spec.QueueName,
					"job", job.Name, "evalJobID", jobID, "benchmarkID", benchmarkID)...)
			if patchErr := r.recordBenchmarkIdentityRejection(ctx, &job, benchmarkID); patchErr != nil {
				log.Error(patchErr, "failed to record benchmark identity rejection on Job",
					append(evaluationFailedKueueWorkloadsLogFields(), "action", "record_rejection_failed",
						"job", job.Name, "namespace", job.Namespace)...)
				return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
			}
			return ctrl.Result{RequeueAfter: time.Minute}, nil
		default:
			log.Error(err, "failed to post EvalHub benchmark failure event for Kueue workload",
				append(evaluationFailedKueueWorkloadsLogFields(), "action", "post_events_failed",
					"workload", wl.Name, "workloadNamespace", wl.Namespace, "queue", wl.Spec.QueueName,
					"job", job.Name, "evalJobID", jobID)...)
			return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
		}
	}

	// Annotate the Workload first so that retries hit workloadFailedEventAlreadyReported
	// and never re-POST to EvalHub or re-emit the Event.
	if err := r.annotateWorkloadReported(ctx, &wl); err != nil {
		log.Error(err, "patch workload after EvalHub failed-workload event",
			append(evaluationFailedKueueWorkloadsLogFields(), "action", "patch_workload_failed",
				"workload", client.ObjectKeyFromObject(&wl))...)
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	r.EventRecorder.Eventf(&job, corev1.EventTypeWarning, eventReasonEvaluationFailed, "%s", failureMsg)

	if err := r.patchJobFailureLabels(ctx, &job, failureMsg); err != nil {
		log.Error(err, "failed to patch Job failure labels after Kueue workload eviction",
			append(evaluationFailedKueueWorkloadsLogFields(), "action", "patch_job_labels_failed",
				"job", job.Name, "namespace", job.Namespace)...)
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	log.Info("posted EvalHub failed status for Kueue workload (via owning Job)",
		append(evaluationFailedKueueWorkloadsLogFields(), "action", "post_events_ok",
			"workload", wl.Name, "workloadNamespace", wl.Namespace, "queue", wl.Spec.QueueName,
			"job", job.Name, "jobUid", string(job.UID),
			"evalJobID", jobID, "providerID", providerID, "benchmarkID", benchmarkID,
			"conditionType", cond.Type, "conditionReason", cond.Reason,
			"messageCode", failureCode)...)

	return ctrl.Result{}, nil
}

func (r *EvalHubEvaluationFailedKueueWorkloadsReconciler) annotateWorkloadReported(ctx context.Context, wl *kueue.Workload) error {
	patchBase := wl.DeepCopy()
	if wl.Annotations == nil {
		wl.Annotations = map[string]string{}
	}
	wl.Annotations[annotationKueueFailedWorkloadEventReported] = "true"
	return r.Patch(ctx, wl, client.MergeFrom(patchBase))
}

// recordBenchmarkIdentityRejection persists the benchmark identity EvalHub rejected as an identity
// mismatch on the owning Job. While the Job's benchmark identity (the benchmark_id annotation, or
// the legacy label fallback) equals the stored value, later reconciles skip the report; correcting
// the benchmark_id annotation changes the identity and allows a new attempt.
func (r *EvalHubEvaluationFailedKueueWorkloadsReconciler) recordBenchmarkIdentityRejection(ctx context.Context, job *batchv1.Job, benchmarkID string) error {
	base := job.DeepCopy()
	if job.Annotations == nil {
		job.Annotations = map[string]string{}
	}
	job.Annotations[annotationKueueFailureRejected] = benchmarkID
	return r.Patch(ctx, job, client.MergeFrom(base))
}

// patchJobFailureLabels stamps the owning Job with evaluation-phase=Failed and sets the evaluation-status
// annotation so the failure is observable on the Job resource even before it is cleaned up.
func (r *EvalHubEvaluationFailedKueueWorkloadsReconciler) patchJobFailureLabels(ctx context.Context, job *batchv1.Job, statusMsg string) error {
	base := job.DeepCopy()
	if job.Labels == nil {
		job.Labels = map[string]string{}
	}
	if job.Annotations == nil {
		job.Annotations = map[string]string{}
	}
	job.Labels[labelEvaluationPhase] = labelEvaluationPhaseFailed
	job.Annotations[annotationEvaluationStatus] = statusMsg
	return r.Patch(ctx, job, client.MergeFrom(base))
}
