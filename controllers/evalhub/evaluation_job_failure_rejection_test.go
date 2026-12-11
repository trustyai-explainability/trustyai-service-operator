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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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
