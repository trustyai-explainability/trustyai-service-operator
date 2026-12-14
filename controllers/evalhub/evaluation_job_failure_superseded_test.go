/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package evalhub

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

// TestJobFailureReconciler_SupersededOutcomeStopsReposting verifies that a conditional
// failure report declined with outcome already_terminal is reported at most once.
// EvalHub holds a terminal result for the evaluation or benchmark, so the report can
// never be applied; the superseded marker must stop later reconciles rebuilt from the
// terminal Job condition from re-POSTing the same event.
func TestJobFailureReconciler_SupersededOutcomeStopsReposting(t *testing.T) {
	job := evalHubEvaluationJob("superseded-outcome", "tenant-ns", map[string]string{
		evalHubInstanceNameLabel: "evalhub-1", evalHubInstanceNamespaceLabel: "control-ns",
	})
	job.Status.Failed = 1
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded"}}

	var posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		assert.Equal(t, http.MethodPost, req.Method)
		var payload statusEventPayload
		assert.NoError(t, json.NewDecoder(req.Body).Decode(&payload))
		posts.Add(1)
		_, _ = fmt.Fprint(w, `{"outcome":"already_terminal"}`)
	}))
	defer srv.Close()
	eh := readyEvalHubCR("evalhub-1", "control-ns", srv.URL)
	fc := fake.NewClientBuilder().WithScheme(jobFailureLifecycleScheme(t)).WithStatusSubresource(job).WithObjects(eh, job).Build()
	r, rec := buildJobFailureReconciler(fc, job.Namespace)
	ctx := context.Background()
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(job)}

	result, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
	assert.Equal(t, int32(1), posts.Load())

	var stored batchv1.Job
	require.NoError(t, fc.Get(ctx, req.NamespacedName, &stored))
	assert.Equal(t, "true", stored.Annotations[annotationFailureSuperseded])
	assert.NotContains(t, stored.Annotations, annotationFailurePending)
	assert.NotContains(t, stored.Annotations, annotationFailureRequest)
	assert.NotContains(t, stored.Annotations, annotationFailureReported)
	assert.NotContains(t, stored.Labels, labelEvaluationPhase)
	assert.Empty(t, rec.Events)

	// Later reconciles must not re-POST the declined report.
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, int32(1), posts.Load(), "a superseded report must not be re-sent")

	assert.False(t, jobUpdatePredicate(r).Create(event.CreateEvent{Object: &stored}))
	assert.False(t, jobUpdatePredicate(r).Update(event.UpdateEvent{ObjectOld: &stored, ObjectNew: &stored}))

	// Even after an unrelated label change, a superseded Job does not re-enqueue.
	unrelated := stored.DeepCopy()
	unrelated.Labels["example.com/team"] = "team-a"
	assert.False(t, jobUpdatePredicate(r).Update(event.UpdateEvent{ObjectOld: &stored, ObjectNew: unrelated}))
}

// TestJobFailureReconciler_SupersededPrecheckStopsReposting verifies the resumed unconditional
// report path also persists the superseded outcome. Without the marker, the Job terminal
// condition fallback would rebuild and re-POST the report on every later reconcile.
func TestJobFailureReconciler_SupersededPrecheckStopsReposting(t *testing.T) {
	job := evalHubEvaluationJob("superseded-precheck", "tenant-ns", map[string]string{
		evalHubInstanceNameLabel: "evalhub-1", evalHubInstanceNamespaceLabel: "control-ns",
	})
	// A persisted, unconditional request from before the Job became terminal.
	pending, err := json.Marshal(evalHubFailureRequest{
		JobID: "jid-superseded-precheck", ProviderID: "provider-1",
		BenchmarkID: "inspect/docvqa", Message: "earlier failure",
	})
	require.NoError(t, err)
	job.Annotations[annotationFailurePending] = "true"
	job.Annotations[annotationFailureRequest] = string(pending)

	var posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPost {
			posts.Add(1)
			http.Error(w, "unexpected POST", http.StatusInternalServerError)
			return
		}
		_, _ = fmt.Fprint(w, `{"status":{"state":"running","benchmarks":[{"provider_id":"provider-1","id":"inspect/docvqa","benchmark_index":0,"status":"completed"}]}}`)
	}))
	defer srv.Close()
	eh := readyEvalHubCR("evalhub-1", "control-ns", srv.URL)
	fc := fake.NewClientBuilder().WithScheme(jobFailureLifecycleScheme(t)).WithStatusSubresource(job).WithObjects(eh, job).Build()
	r, rec := buildJobFailureReconciler(fc, job.Namespace)
	ctx := context.Background()
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(job)}

	result, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
	assert.Equal(t, int32(0), posts.Load())

	var stored batchv1.Job
	require.NoError(t, fc.Get(ctx, req.NamespacedName, &stored))
	assert.Equal(t, "true", stored.Annotations[annotationFailureSuperseded])
	assert.NotContains(t, stored.Annotations, annotationFailurePending)
	assert.NotContains(t, stored.Annotations, annotationFailureRequest)

	// The Job becomes terminal with no pod signal. The fallback must not re-POST.
	stored.Status.Failed = 1
	stored.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded"}}
	require.NoError(t, fc.Status().Update(ctx, &stored))
	result, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
	assert.Equal(t, int32(0), posts.Load())
	assert.Empty(t, rec.Events)
}
