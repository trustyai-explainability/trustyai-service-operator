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
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func TestJobFailureReconciler_ServerHandledLegacyReportSettles(t *testing.T) {
	for _, tc := range []struct {
		name     string
		request  bool
		accepted bool
	}{
		{name: "pending marker only"},
		{name: "unconfirmed legacy request", request: true},
		{name: "confirmed legacy delivery", request: true, accepted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := make(chan string, 3)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				calls <- req.Method
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer srv.Close()
			job := evalHubEvaluationJob("server-handled", "tenant-ns", map[string]string{
				evalHubInstanceNameLabel: "evalhub-1", evalHubInstanceNamespaceLabel: "control-ns",
				labelEvaluationPhase: labelEvaluationPhaseFailed,
			})
			job.Annotations[annotationFailurePending] = "true"
			job.Annotations["example.com/diagnostic"] = "preserve"
			if tc.request {
				raw, err := json.Marshal(evalHubFailureRequest{
					JobID: job.Labels[evalHubJobIDLabel], ProviderID: "provider-1", BenchmarkID: "inspect/docvqa", Message: "original failure",
				})
				require.NoError(t, err)
				job.Annotations[annotationFailureRequest] = string(raw)
			}
			if tc.accepted {
				job.Annotations[annotationFailureAccepted] = "true"
				job.Annotations[annotationFailureMessage] = "original failure"
			}
			eh := readyEvalHubCR("evalhub-1", "control-ns", srv.URL)
			fc := fake.NewClientBuilder().WithScheme(jobFailureLifecycleScheme(t)).WithObjects(eh, job).Build()
			r, recorder := buildJobFailureReconciler(fc, job.Namespace)
			ctx := context.Background()
			result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(job)})
			require.NoError(t, err)
			assert.Zero(t, result)
			assert.Empty(t, calls, "settle server-handled legacy state without another GET or POST")
			var stored batchv1.Job
			require.NoError(t, fc.Get(ctx, client.ObjectKeyFromObject(job), &stored))
			assert.NotContains(t, stored.Annotations, annotationFailurePending)
			assert.NotContains(t, stored.Annotations, annotationFailureRequest)
			assert.NotContains(t, stored.Annotations, annotationFailureAccepted)
			assert.Equal(t, "preserve", stored.Annotations["example.com/diagnostic"])
			assert.Equal(t, labelEvaluationPhaseFailed, stored.Labels[labelEvaluationPhase])
			if tc.accepted {
				assert.Equal(t, "true", stored.Annotations[annotationFailureReported])
				assert.Equal(t, "original failure", stored.Annotations[annotationEvaluationStatus])
				assert.Len(t, recorder.Events, 1)
			} else {
				assert.NotContains(t, stored.Annotations, annotationFailureReported)
				assert.Empty(t, recorder.Events, "the server label cannot prove operator delivery")
			}
			assert.False(t, jobUpdatePredicate(r).Update(event.UpdateEvent{ObjectOld: job, ObjectNew: &stored}))
		})
	}
}

func TestJobFailureReconciler_ServerHandledCleanupConflictRetries(t *testing.T) {
	job := evalHubEvaluationJob("legacy-cleanup-conflict", "tenant-ns", map[string]string{labelEvaluationPhase: labelEvaluationPhaseFailed})
	job.Annotations[annotationFailurePending] = "true"
	conflicted := false
	fc := fake.NewClientBuilder().WithScheme(jobFailureLifecycleScheme(t)).WithObjects(job).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if !conflicted {
					conflicted = true
					data, err := patch.Data(obj)
					require.NoError(t, err)
					var change struct {
						Metadata struct {
							ResourceVersion string `json:"resourceVersion"`
						} `json:"metadata"`
					}
					require.NoError(t, json.Unmarshal(data, &change))
					assert.NotEmpty(t, change.Metadata.ResourceVersion)
					var current batchv1.Job
					require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(job), &current))
					current.Labels["example.com/concurrent"] = "preserve"
					require.NoError(t, c.Update(ctx, &current))
					return apierrors.NewConflict(schema.GroupResource{Group: "batch", Resource: "jobs"}, job.Name, fmt.Errorf("concurrent change"))
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	r, recorder := buildJobFailureReconciler(fc, job.Namespace)
	ctx := context.Background()
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(job)}
	result, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, 10*time.Second, result.RequeueAfter)
	var stored batchv1.Job
	require.NoError(t, fc.Get(ctx, req.NamespacedName, &stored))
	assert.Equal(t, "true", stored.Annotations[annotationFailurePending])
	assert.Equal(t, "preserve", stored.Labels["example.com/concurrent"])
	result, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Zero(t, result)
	require.NoError(t, fc.Get(ctx, req.NamespacedName, &stored))
	assert.NotContains(t, stored.Annotations, annotationFailurePending)
	assert.Equal(t, "preserve", stored.Labels["example.com/concurrent"])
	assert.Empty(t, recorder.Events)
}

func TestConditionalFailureReportResult_AlreadyTerminalRequestIDEcho(t *testing.T) {
	newResponse := func(body string) *http.Response {
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body))}
	}
	const persistedID = "report-0123456789abcdef0123456789abcdef"
	matching := `{"outcome":"already_terminal","request_id":"report-0123456789abcdef0123456789abcdef"}`
	// A matching echo confirms EvalHub applied the replayed report (e.g. the first response was lost).
	assert.NoError(t, conditionalFailureReportResult(newResponse(matching), persistedID))
	mismatched := `{"outcome":"already_terminal","request_id":"report-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`
	assert.ErrorIs(t, conditionalFailureReportResult(newResponse(mismatched), persistedID), errEvalHubReportSuperseded)
	noEcho := `{"outcome":"already_terminal"}`
	assert.ErrorIs(t, conditionalFailureReportResult(newResponse(noEcho), persistedID), errEvalHubReportSuperseded)
	// A legacy request without a persisted request ID can never be confirmed.
	assert.ErrorIs(t, conditionalFailureReportResult(newResponse(matching), ""), errEvalHubReportSuperseded)
}

func TestConditionalFailureReportResult_PreservesStructuredError(t *testing.T) {
	for _, statusCode := range []int{400, 404, 422, 401, 403, 409, 429, 500, 503} {
		t.Run(fmt.Sprint(statusCode), func(t *testing.T) {
			body := `{"message_code":"invalid_benchmark","message":"benchmark inspect/docvqa is not part of evaluation","trace":"request-123","ignored":"do-not-copy"}`
			response := &http.Response{StatusCode: statusCode, Status: fmt.Sprintf("%d %s", statusCode, http.StatusText(statusCode)), Body: io.NopCloser(strings.NewReader(body))}
			err := conditionalFailureReportResult(response, "")
			require.Error(t, err)
			assert.ErrorContains(t, err, "invalid_benchmark")
			assert.ErrorContains(t, err, "inspect/docvqa")
			assert.ErrorContains(t, err, "request-123")
			assert.NotContains(t, err.Error(), "do-not-copy")
			if statusCode == 400 || statusCode == 404 || statusCode == 422 {
				assert.ErrorIs(t, err, errEvalHubConditionalReportRejected)
			} else {
				assert.NotErrorIs(t, err, errEvalHubConditionalReportRejected, "auth and unknown outcomes remain eligible for retry")
			}
		})
	}
}

func TestConditionalFailureReportResult_UnusableErrorBodyKeepsStatus(t *testing.T) {
	for _, tc := range []struct {
		name string
		body io.ReadCloser
	}{
		{name: "missing"},
		{name: "HTML", body: io.NopCloser(strings.NewReader("<html>do-not-copy</html>"))},
		{name: "unknown fields", body: io.NopCloser(strings.NewReader(`{"ignored":"do-not-copy"}`))},
		{name: "wrong field type", body: io.NopCloser(strings.NewReader(`{"message":123}`))},
		{name: "oversized", body: io.NopCloser(strings.NewReader(`{"message":"` + strings.Repeat("M", 5000) + `"}`))},
		{name: "unreadable", body: io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := conditionalFailureReportResult(&http.Response{StatusCode: http.StatusBadRequest, Body: tc.body}, "")
			assert.ErrorIs(t, err, errEvalHubConditionalReportRejected)
			assert.EqualError(t, err, errEvalHubConditionalReportRejected.Error()+": HTTP 400")
		})
	}
}

func TestConditionalFailureReportResult_BoundsAndCleansErrorDetails(t *testing.T) {
	body, err := json.Marshal(map[string]string{
		"message_code": strings.Repeat("C", 100),
		"message":      "line 1\n" + strings.Repeat("é", 400) + "\x00",
		"trace":        strings.Repeat("T", 200),
	})
	require.NoError(t, err)
	err = conditionalFailureReportResult(&http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader(string(body)))}, "")
	require.ErrorIs(t, err, errEvalHubConditionalReportRejected)
	assert.ErrorContains(t, err, "line 1")
	assert.Less(t, len(err.Error()), 900)
	assert.True(t, utf8.ValidString(err.Error()))
	assert.NotContains(t, err.Error(), "\n")
	assert.NotContains(t, err.Error(), "\x00")
	assert.NotContains(t, err.Error(), strings.Repeat("C", 65))
	assert.NotContains(t, err.Error(), strings.Repeat("é", 257))
	assert.NotContains(t, err.Error(), strings.Repeat("T", 129))
}
