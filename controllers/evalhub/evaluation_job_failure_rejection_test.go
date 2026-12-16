/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
*/

package evalhub

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func TestJobFailureReconciler_RejectedReportDoesNotRetry(t *testing.T) {
	for _, statusCode := range []int{http.StatusBadRequest, http.StatusNotFound, http.StatusUnprocessableEntity} {
		t.Run(fmt.Sprint(statusCode), func(t *testing.T) {
			requests := make(chan statusEventPayload, 5)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if !assert.Equal(t, http.MethodPost, req.Method) {
					http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
					return
				}
				var payload statusEventPayload
				if !assert.NoError(t, json.NewDecoder(req.Body).Decode(&payload)) {
					http.Error(w, "invalid payload", http.StatusBadRequest)
					return
				}
				requests <- payload
				if payload.BenchmarkStatusEvent != nil && payload.BenchmarkStatusEvent.ID == "inspect/repaired" {
					_, _ = fmt.Fprint(w, `{"outcome":"applied"}`)
					return
				}
				w.WriteHeader(statusCode)
				_, _ = fmt.Fprint(w, `{"message_code":"invalid_benchmark","message":"benchmark selection does not match","trace":"request-123"}`)
			}))
			defer srv.Close()
			job := evalHubEvaluationJob("rejected-report", "tenant-ns", map[string]string{
				evalHubInstanceNameLabel: "evalhub-1", evalHubInstanceNamespaceLabel: "control-ns",
			})
			job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
			eh := readyEvalHubCR("evalhub-1", "control-ns", srv.URL)
			fc := fake.NewClientBuilder().WithScheme(jobFailureLifecycleScheme(t)).WithObjects(eh, job).Build()
			r, recorder := buildJobFailureReconciler(fc, job.Namespace)
			ctx := context.Background()
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(job)}

			result, err := r.Reconcile(ctx, req)
			require.ErrorIs(t, err, errEvalHubConditionalReportRejected)
			require.ErrorIs(t, err, reconcile.TerminalError(nil))
			assert.Zero(t, result)
			require.Len(t, requests, 1)
			<-requests
			var stored batchv1.Job
			require.NoError(t, fc.Get(ctx, req.NamespacedName, &stored))
			assert.NotContains(t, stored.Annotations, annotationFailurePending)
			assert.NotContains(t, stored.Annotations, annotationFailureRequest)
			assert.Contains(t, stored.Annotations[annotationFailureRejected], fmt.Sprintf("HTTP %d", statusCode))
			assert.Contains(t, stored.Annotations[annotationFailureRejected], "invalid_benchmark")
			assert.Contains(t, stored.Annotations[annotationFailureRejected], "benchmark selection does not match")
			assert.Contains(t, stored.Annotations[annotationFailureRejected], "request-123")
			assert.NotContains(t, stored.Annotations, annotationFailureAccepted)
			assert.NotContains(t, stored.Annotations, annotationFailureReported)
			assert.NotContains(t, stored.Labels, labelEvaluationPhase)
			assert.Empty(t, recorder.Events)
			assert.False(t, jobUpdatePredicate(r).Create(event.CreateEvent{Object: &stored}))

			// An unrelated label update must not retry a permanently rejected report.
			old := stored.DeepCopy()
			stored.Labels["example.com/other-controller"] = "updated"
			require.NoError(t, fc.Update(ctx, &stored))
			assert.False(t, jobUpdatePredicate(r).Update(event.UpdateEvent{ObjectOld: old, ObjectNew: &stored}))
			// Restart and Pod-triggered reconciles bypass the Job predicate.
			restarted, recorder := buildJobFailureReconciler(fc, job.Namespace)
			result, err = restarted.Reconcile(ctx, req)
			assert.NoError(t, err)
			assert.Zero(t, result)
			assert.Empty(t, requests)
			assert.Empty(t, recorder.Events)

			// Explicitly clear the rejection after correcting the metadata.
			require.NoError(t, fc.Get(ctx, req.NamespacedName, &stored))
			old = stored.DeepCopy()
			delete(stored.Annotations, annotationFailureRejected)
			stored.Annotations[evalHubBenchmarkIDAnnotation] = "inspect/repaired"
			require.NoError(t, fc.Update(ctx, &stored))
			assert.True(t, jobUpdatePredicate(restarted).Update(event.UpdateEvent{ObjectOld: old, ObjectNew: &stored}))
			result, err = restarted.Reconcile(ctx, req)
			require.NoError(t, err)
			assert.Zero(t, result)
			require.Len(t, requests, 1)
			assert.Equal(t, "inspect/repaired", (<-requests).BenchmarkStatusEvent.ID)
			require.NoError(t, fc.Get(ctx, req.NamespacedName, &stored))
			assert.NotContains(t, stored.Annotations, annotationFailureRejected)
			assert.Equal(t, "true", stored.Annotations[annotationFailureReported])
			assert.Equal(t, labelEvaluationPhaseFailed, stored.Labels[labelEvaluationPhase])
			assert.Len(t, recorder.Events, 1)
		})
	}
}

func TestJobFailureReconciler_RejectionPatchConflictRetainsPendingRequest(t *testing.T) {
	requests := make(chan struct{}, 3)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		assert.Equal(t, http.MethodPost, req.Method)
		requests <- struct{}{}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	job := evalHubEvaluationJob("rejection-patch-conflict", "tenant-ns", map[string]string{
		evalHubInstanceNameLabel: "evalhub-1", evalHubInstanceNamespaceLabel: "control-ns",
	})
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
	eh := readyEvalHubCR("evalhub-1", "control-ns", srv.URL)
	conflicted := false
	fc := fake.NewClientBuilder().WithScheme(jobFailureLifecycleScheme(t)).WithObjects(eh, job).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if obj.GetAnnotations()[annotationFailureRejected] != "" && !conflicted {
					conflicted = true
					data, err := patch.Data(obj)
					require.NoError(t, err)
					var changes struct {
						Metadata struct {
							ResourceVersion string `json:"resourceVersion"`
						} `json:"metadata"`
					}
					require.NoError(t, json.Unmarshal(data, &changes))
					assert.NotEmpty(t, changes.Metadata.ResourceVersion, "cleanup must use optimistic locking")
					// A different controller wins the write before rejection cleanup.
					var current batchv1.Job
					require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(job), &current))
					current.Labels["example.com/concurrent"] = "preserved"
					require.NoError(t, c.Update(ctx, &current))
					return apierrors.NewConflict(schema.GroupResource{Group: "batch", Resource: "jobs"}, job.Name, fmt.Errorf("concurrent update"))
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	r, recorder := buildJobFailureReconciler(fc, job.Namespace)
	ctx := context.Background()
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(job)}

	result, err := r.Reconcile(ctx, req)
	require.Error(t, err)
	assert.True(t, apierrors.IsConflict(err))
	assert.NotErrorIs(t, err, reconcile.TerminalError(nil), "failed cleanup must remain retryable")
	assert.Zero(t, result)
	require.Len(t, requests, 1)
	<-requests
	var stored batchv1.Job
	require.NoError(t, fc.Get(ctx, req.NamespacedName, &stored))
	assert.NotEmpty(t, stored.Annotations[annotationFailureRequest])
	assert.Equal(t, "true", stored.Annotations[annotationFailurePending])
	assert.NotContains(t, stored.Annotations, annotationFailureRejected)
	assert.NotContains(t, stored.Annotations, annotationFailureDiagnostic)
	assert.Equal(t, "preserved", stored.Labels["example.com/concurrent"])
	assert.Empty(t, recorder.Events)

	restarted, recorder := buildJobFailureReconciler(fc, job.Namespace)
	result, err = restarted.Reconcile(ctx, req)
	require.ErrorIs(t, err, reconcile.TerminalError(nil))
	require.ErrorIs(t, err, errEvalHubConditionalReportRejected)
	assert.Zero(t, result)
	require.Len(t, requests, 1)
	<-requests
	require.NoError(t, fc.Get(ctx, req.NamespacedName, &stored))
	assert.NotContains(t, stored.Annotations, annotationFailureRequest)
	assert.NotContains(t, stored.Annotations, annotationFailurePending)
	assert.Contains(t, stored.Annotations[annotationFailureRejected], "HTTP 400")
	assert.NotEmpty(t, stored.Annotations[annotationFailureDiagnostic])
	assert.NotContains(t, stored.Annotations, annotationFailureAccepted)
	assert.NotContains(t, stored.Annotations, annotationFailureReported)
	assert.NotContains(t, stored.Labels, labelEvaluationPhase)
	assert.Equal(t, "preserved", stored.Labels["example.com/concurrent"])
	assert.Empty(t, recorder.Events)

	result, err = restarted.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Zero(t, result)
	assert.Empty(t, requests)
}

func TestJobFailureReconciler_ExplicitRetryPreservesRejectedDiagnostic(t *testing.T) {
	for _, statusCode := range []int{http.StatusBadRequest, http.StatusNotFound, http.StatusUnprocessableEntity} {
		for _, outcome := range []string{"applied", "already_terminal"} {
			t.Run(fmt.Sprintf("%d/%s", statusCode, outcome), func(t *testing.T) {
				requests := make(chan statusEventPayload, 3)
				paths := make(chan string, 3)
				calls := 0
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					var payload statusEventPayload
					if !assert.NoError(t, json.NewDecoder(req.Body).Decode(&payload)) {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					requests <- payload
					paths <- req.URL.Path
					calls++
					if calls == 1 {
						w.WriteHeader(statusCode)
						return
					}
					_, _ = fmt.Fprintf(w, `{"outcome":%q}`, outcome)
				}))
				defer srv.Close()
				job := evalHubEvaluationJob("rejected-oom", "tenant-ns", map[string]string{
					evalHubInstanceNameLabel: "evalhub-1", evalHubInstanceNamespaceLabel: "control-ns",
				})
				failedAt := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
				job.Status.Conditions = []batchv1.JobCondition{{
					Type: batchv1.JobFailed, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(failedAt),
				}}
				pod := oomKilledAdapterPod(job.Name, job.Namespace, job.UID)
				eh := readyEvalHubCR("evalhub-1", "control-ns", srv.URL)
				var savedRequests []evalHubFailureRequest
				lastSaved := ""
				fc := fake.NewClientBuilder().WithScheme(jobFailureLifecycleScheme(t)).WithObjects(eh, job, pod).
					WithInterceptorFuncs(interceptor.Funcs{
						Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
							raw := obj.GetAnnotations()[annotationFailureRequest]
							if raw != "" && raw != lastSaved {
								var report evalHubFailureRequest
								require.NoError(t, json.Unmarshal([]byte(raw), &report))
								savedRequests = append(savedRequests, report)
							}
							lastSaved = raw
							return c.Patch(ctx, obj, patch, opts...)
						},
					}).Build()
				r, recorder := buildJobFailureReconciler(fc, job.Namespace)
				ctx := context.Background()
				req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(job)}
				_, err := r.Reconcile(ctx, req)
				require.ErrorIs(t, err, errEvalHubConditionalReportRejected)
				first := (<-requests).BenchmarkStatusEvent
				<-paths
				require.NotNil(t, first)
				require.Contains(t, first.ErrorMessage.Message, "OOMKilled")
				require.Contains(t, first.ErrorMessage.Message, "exitCode=137")
				var stored batchv1.Job
				require.NoError(t, fc.Get(ctx, req.NamespacedName, &stored))
				assert.NotContains(t, stored.Annotations, annotationFailurePending)
				assert.NotContains(t, stored.Annotations, annotationFailureRequest)
				var diagnostic evalHubFailureDiagnostic
				require.NoError(t, json.Unmarshal([]byte(stored.Annotations[annotationFailureDiagnostic]), &diagnostic))
				assert.Equal(t, first.ErrorMessage.Message, diagnostic.Message)
				assert.Equal(t, int32(137), diagnostic.ExitCode)
				assert.Equal(t, failedAt.Format(time.RFC3339), diagnostic.CompletedAt)
				assert.Empty(t, recorder.Events)

				// Retry after the Pod is gone and all request identity fields are corrected.
				require.NoError(t, fc.Delete(ctx, pod))
				old := stored.DeepCopy()
				delete(stored.Annotations, annotationFailureRejected)
				stored.Labels[evalHubJobIDLabel] = "corrected-evaluation"
				stored.Labels[evalHubProviderIDLabel] = "corrected-provider"
				stored.Labels[evalHubBenchmarkIndexLabel] = "2"
				stored.Annotations[evalHubBenchmarkIDAnnotation] = "inspect/corrected"
				if outcome == "already_terminal" {
					// The adapter's final result may arrive before the explicit retry.
					stored.Labels[labelEvaluationPhase] = labelEvaluationPhaseFailed
				}
				require.NoError(t, fc.Update(ctx, &stored))
				restarted, recorder := buildJobFailureReconciler(fc, job.Namespace)
				assert.True(t, jobUpdatePredicate(restarted).Update(event.UpdateEvent{ObjectOld: old, ObjectNew: &stored}))
				result, err := restarted.Reconcile(ctx, req)
				require.NoError(t, err)
				assert.Zero(t, result)
				require.Len(t, requests, 1)
				second := (<-requests).BenchmarkStatusEvent
				assert.Equal(t, "/api/v1/evaluations/jobs/corrected-evaluation/events", <-paths)
				assert.Equal(t, "corrected-provider", second.ProviderID)
				assert.Equal(t, "inspect/corrected", second.ID)
				assert.Equal(t, 2, second.BenchmarkIndex)
				assert.Equal(t, failurePreconditionNonterminal, second.Precondition)
				assert.Equal(t, first.ErrorMessage.Message, second.ErrorMessage.Message)
				assert.Equal(t, failedAt.Format(time.RFC3339), second.CompletedAt)
				require.Len(t, savedRequests, 2)
				assert.Equal(t, int32(137), savedRequests[1].ExitCode)
				require.NoError(t, fc.Get(ctx, req.NamespacedName, &stored))
				assert.NotContains(t, stored.Annotations, annotationFailurePending)
				assert.NotContains(t, stored.Annotations, annotationFailureRequest)
				assert.NotContains(t, stored.Annotations, annotationFailureRejected)
				assert.NotContains(t, stored.Annotations, annotationFailureDiagnostic)
				if outcome == "applied" {
					assert.Equal(t, "true", stored.Annotations[annotationFailureReported])
					assert.Len(t, recorder.Events, 1)
				} else {
					assert.NotContains(t, stored.Annotations, annotationFailureReported)
					assert.Equal(t, labelEvaluationPhaseFailed, stored.Labels[labelEvaluationPhase], "preserve the server's phase label")
					assert.Empty(t, recorder.Events)
				}
			})
		}
	}
}

func TestJobFailureReconciler_DiagnosticCleanupDoesNotRequeue(t *testing.T) {
	job := evalHubEvaluationJob("diagnostic-cleanup", "tenant-ns", nil)
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
	job.Annotations[annotationFailurePending] = "true"
	job.Annotations[annotationFailureRequest] = `{"message":"OOMKilled"}`
	job.Annotations[annotationFailureDiagnostic] = `{"message":"OOMKilled","exit_code":137}`
	cleaned := job.DeepCopy()
	delete(cleaned.Annotations, annotationFailurePending)
	delete(cleaned.Annotations, annotationFailureRequest)
	delete(cleaned.Annotations, annotationFailureDiagnostic)
	r, _ := buildJobFailureReconciler(fake.NewClientBuilder().WithScheme(jobFailureLifecycleScheme(t)).Build(), job.Namespace)
	pred := jobUpdatePredicate(r)
	assert.False(t, pred.Update(event.UpdateEvent{ObjectOld: job, ObjectNew: cleaned}))
	changed := cleaned.DeepCopy()
	changed.Annotations["example.com/diagnostic"] = "updated"
	assert.True(t, pred.Update(event.UpdateEvent{ObjectOld: job, ObjectNew: changed}), "other changes must still enqueue")
}

func TestJobFailureReconciler_UnconditionalRejectedReportDoesNotRetry(t *testing.T) {
	// A pod-only failure detected before the Job carries a Failed condition builds an
	// unconditional report (no Precondition). A permanent client error on such a
	// report must persist the rejection and stop requeuing, just like a conditional
	// rejection, until the marker is explicitly removed.
	for _, statusCode := range []int{http.StatusBadRequest, http.StatusNotFound, http.StatusUnprocessableEntity} {
		t.Run(fmt.Sprint(statusCode), func(t *testing.T) {
			requests := make(chan statusEventPayload, 5)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				assert.Equal(t, http.MethodPost, req.Method)
				var payload statusEventPayload
				if !assert.NoError(t, json.NewDecoder(req.Body).Decode(&payload)) {
					http.Error(w, "invalid payload", http.StatusBadRequest)
					return
				}
				requests <- payload
				if payload.BenchmarkStatusEvent != nil && payload.BenchmarkStatusEvent.ID == "inspect/repaired" {
					_, _ = fmt.Fprint(w, `{"outcome":"applied"}`)
					return
				}
				w.WriteHeader(statusCode)
				_, _ = fmt.Fprint(w, `{"message_code":"invalid_benchmark","message":"benchmark selection does not match"}`)
			}))
			defer srv.Close()
			job := evalHubEvaluationJob("unconditional-rejected", "tenant-ns", map[string]string{
				evalHubInstanceNameLabel: "evalhub-1", evalHubInstanceNamespaceLabel: "control-ns",
			})
			pod := fatalWaitingAdapterPod(job.Name, job.Namespace, job.UID)
			eh := readyEvalHubCR("evalhub-1", "control-ns", srv.URL)
			fc := fake.NewClientBuilder().WithScheme(jobFailureLifecycleScheme(t)).WithObjects(eh, job, pod).Build()
			r, recorder := buildJobFailureReconciler(fc, job.Namespace)
			ctx := context.Background()
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(job)}

			result, err := r.Reconcile(ctx, req)
			require.ErrorIs(t, err, errEvalHubFailureReportRejected)
			require.ErrorIs(t, err, reconcile.TerminalError(nil))
			assert.Zero(t, result)
			require.Len(t, requests, 1)
			first := (<-requests).BenchmarkStatusEvent
			require.NotNil(t, first)
			assert.Empty(t, first.Precondition, "a pod-only failure before the Job is terminal must build an unconditional report")
			assert.Equal(t, "inspect/docvqa", first.ID)

			var stored batchv1.Job
			require.NoError(t, fc.Get(ctx, req.NamespacedName, &stored))
			assert.NotContains(t, stored.Annotations, annotationFailurePending)
			assert.NotContains(t, stored.Annotations, annotationFailureRequest)
			assert.Contains(t, stored.Annotations[annotationFailureRejected], fmt.Sprintf("HTTP %d", statusCode))
			assert.Contains(t, stored.Annotations[annotationFailureRejected], "benchmark selection does not match")
			var diagnostic evalHubFailureDiagnostic
			require.NoError(t, json.Unmarshal([]byte(stored.Annotations[annotationFailureDiagnostic]), &diagnostic))
			assert.Contains(t, diagnostic.Message, "CreateContainerConfigError")
			assert.NotContains(t, stored.Annotations, annotationFailureAccepted)
			assert.NotContains(t, stored.Annotations, annotationFailureReported)
			assert.NotContains(t, stored.Labels, labelEvaluationPhase)
			assert.Empty(t, recorder.Events)
			assert.False(t, jobUpdatePredicate(r).Create(event.CreateEvent{Object: &stored}))

			// An unrelated label update must not retry a permanently rejected report.
			old := stored.DeepCopy()
			stored.Labels["example.com/other-controller"] = "updated"
			require.NoError(t, fc.Update(ctx, &stored))
			assert.False(t, jobUpdatePredicate(r).Update(event.UpdateEvent{ObjectOld: old, ObjectNew: &stored}))
			// Restart and Pod-triggered reconciles bypass the Job predicate.
			restarted, recorder := buildJobFailureReconciler(fc, job.Namespace)
			result, err = restarted.Reconcile(ctx, req)
			assert.NoError(t, err)
			assert.Zero(t, result)
			assert.Empty(t, requests)
			assert.Empty(t, recorder.Events)

			// Removing the rejection marker is the explicit retry. The predicate must
			// enqueue even though the Job is nonterminal: without a pending request
			// and without a terminal condition it would not re-enqueue on its own.
			require.NoError(t, fc.Get(ctx, req.NamespacedName, &stored))
			old = stored.DeepCopy()
			delete(stored.Annotations, annotationFailureRejected)
			stored.Annotations[evalHubBenchmarkIDAnnotation] = "inspect/repaired"
			require.NoError(t, fc.Update(ctx, &stored))
			assert.True(t, jobUpdatePredicate(restarted).Update(event.UpdateEvent{ObjectOld: old, ObjectNew: &stored}))
			result, err = restarted.Reconcile(ctx, req)
			require.NoError(t, err)
			assert.Zero(t, result)
			require.Len(t, requests, 1)
			second := (<-requests).BenchmarkStatusEvent
			assert.Equal(t, "inspect/repaired", second.ID)
			assert.Equal(t, failurePreconditionNonterminal, second.Precondition, "an explicit retry carries the saved diagnostic as its precondition")
			require.NotNil(t, second.ErrorMessage)
			assert.Equal(t, first.ErrorMessage.Message, second.ErrorMessage.Message)
			assert.Empty(t, second.CompletedAt)
			require.NoError(t, fc.Get(ctx, req.NamespacedName, &stored))
			assert.NotContains(t, stored.Annotations, annotationFailureRejected)
			assert.NotContains(t, stored.Annotations, annotationFailureDiagnostic)
			assert.Equal(t, "true", stored.Annotations[annotationFailureReported])
			assert.Equal(t, labelEvaluationPhaseFailed, stored.Labels[labelEvaluationPhase])
			assert.Len(t, recorder.Events, 1)
		})
	}
}

func TestJobFailureReconciler_InvalidRejectedDiagnosticDoesNotReport(t *testing.T) {
	for _, raw := range []string{"{", `{"exit_code":137}`} {
		t.Run(raw, func(t *testing.T) {
			srv, requests := capturingEvalHubServer(t)
			job := evalHubEvaluationJob("invalid-diagnostic", "tenant-ns", map[string]string{
				evalHubInstanceNameLabel: "evalhub-1", evalHubInstanceNamespaceLabel: "control-ns",
			})
			job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
			job.Annotations[annotationFailureDiagnostic] = raw
			eh := readyEvalHubCR("evalhub-1", "control-ns", srv.URL)
			fc := fake.NewClientBuilder().WithScheme(jobFailureLifecycleScheme(t)).WithObjects(eh, job).Build()
			r, recorder := buildJobFailureReconciler(fc, job.Namespace)
			ctx := context.Background()
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(job)}
			result, err := r.Reconcile(ctx, req)
			require.ErrorIs(t, err, reconcile.TerminalError(nil))
			assert.Zero(t, result)
			assert.Empty(t, requests)
			assert.Empty(t, recorder.Events)
			var stored batchv1.Job
			require.NoError(t, fc.Get(ctx, req.NamespacedName, &stored))
			assert.Equal(t, raw, stored.Annotations[annotationFailureDiagnostic])
			assert.NotContains(t, stored.Annotations, annotationFailurePending)
			assert.NotContains(t, stored.Annotations, annotationFailureReported)
		})
	}
}
