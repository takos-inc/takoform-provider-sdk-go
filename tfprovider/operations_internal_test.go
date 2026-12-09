package tfprovider

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/takos-inc/takoform-provider-sdk-go/hostv1"
)

func TestDefaultTimeoutsAndDiscoveryTimeout(t *testing.T) {
	if defaultOperationTimeout != 5*time.Minute {
		t.Fatalf("defaultOperationTimeout = %v, want 5m", defaultOperationTimeout)
	}
	if discoveryTimeout != 30*time.Second {
		t.Fatalf("discoveryTimeout = %v, want 30s", discoveryTimeout)
	}
	if got := operationTimeout(hostv1.Discovery{}); got != 5*time.Minute {
		t.Fatalf("operationTimeout(omitted) = %v, want 5m", got)
	}
	if got := operationTimeout(hostv1.Discovery{Limits: hostv1.Limits{OperationTimeoutSeconds: 180}}); got != 3*time.Minute {
		t.Fatalf("operationTimeout(180s) = %v, want 3m", got)
	}
	if got := operationTimeout(hostv1.Discovery{Limits: hostv1.Limits{OperationTimeoutSeconds: 9999}}); got != maxOperationWait {
		t.Fatalf("operationTimeout(9999s) = %v, want cap %v", got, maxOperationWait)
	}
}

func TestIsUncertainMutationErrorClassification(t *testing.T) {
	ctx := t.Context()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	// Helper to produce a real hostv1 transport error via a failing RoundTripper.
	makeTransportErr := func(rtErr error) error {
		rt := funcRoundTripper(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == hostv1.DiscoveryPath {
				return &http.Response{
					StatusCode: 200,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"api":"takoform.com/v1","baseUrl":"https://host.example/api","authentication":{"schemes":["Bearer"]},"publicForms":false,"login":false,"privateInputs":false,"extensions":{},"limits":{"maxRequestBytes":4096,"maxPageSize":25,"replayWindowSeconds":300}}`)),
				}, nil
			}
			return nil, rtErr
		})
		c := hostv1.New("https://host.example", "tok", &http.Client{Transport: rt})
		if _, err := c.Discover(ctx); err != nil {
			t.Fatal(err)
		}
		_, err := c.DeleteResource(ctx, "res-1", hostv1.DeleteResourceRequest{
			IdempotencyKey: "tf-v1-test-key-123456", ExpectedGeneration: 1,
		})
		return err
	}

	if !isUncertainMutationError(ctx, &hostv1.ProblemError{StatusCode: 500}) {
		t.Error("HTTP 500 should be uncertain")
	}
	if !isUncertainMutationError(ctx, &hostv1.ProblemError{StatusCode: 503}) {
		t.Error("HTTP 503 (not exhausted) should be uncertain")
	}
	if !isUncertainMutationError(ctx, makeTransportErr(io.ErrUnexpectedEOF)) {
		t.Error("transport EOF should be uncertain")
	}
	if isUncertainMutationError(canceledCtx, &hostv1.ProblemError{StatusCode: 500}) {
		t.Error("canceled context must not be uncertain/replayable")
	}
	if isUncertainMutationError(ctx, context.Canceled) {
		t.Error("context.Canceled must not be uncertain")
	}
	if isUncertainMutationError(ctx, context.DeadlineExceeded) {
		t.Error("context.DeadlineExceeded must not be uncertain")
	}
	if isUncertainMutationError(ctx, makeTransportErr(x509.UnknownAuthorityError{})) {
		t.Error("TLS/x509 error must not be uncertain/replayable")
	}
	for _, status := range []int{400, 401, 403, 404, 409, 412, 422, 429} {
		if isUncertainMutationError(ctx, &hostv1.ProblemError{StatusCode: status}) {
			t.Errorf("HTTP %d must never be classified as uncertain", status)
		}
	}
}

func TestIsDeleteAlreadyDeletedSemantics(t *testing.T) {
	if !isDeleteAlreadyDeleted(&hostv1.ProblemError{StatusCode: 404, Type: hostv1.ProblemNotFound}, false) {
		t.Error("404 ProblemNotFound should be treated as already deleted")
	}
	if !isDeleteAlreadyDeleted(&hostv1.ProblemError{StatusCode: 410}, false) {
		t.Error("410 Gone should be treated as already deleted")
	}
	if !isDeleteAlreadyDeleted(&hostv1.ProblemError{StatusCode: 410}, true) {
		t.Error("410 Gone on replay should be treated as already deleted")
	}
	if !isDeleteAlreadyDeleted(&hostv1.ProblemError{StatusCode: 404}, true) {
		t.Error("untyped 404 on replay should be treated as already deleted")
	}
	if !isDeleteAlreadyDeleted(&hostv1.ProblemError{StatusCode: 404, Type: "about:blank"}, true) {
		t.Error("about:blank 404 on replay should be treated as already deleted")
	}
	if isDeleteAlreadyDeleted(&hostv1.ProblemError{StatusCode: 404}, false) {
		t.Error("untyped 404 on initial non-replayed request must not silently remove state")
	}
	if isDeleteAlreadyDeleted(&hostv1.ProblemError{StatusCode: 404, Type: "https://host.example/problems/custom"}, true) {
		t.Error("distinct custom 404 problem type must not be treated as already deleted")
	}
	if isDeleteAlreadyDeleted(&hostv1.ProblemError{StatusCode: 412, Type: hostv1.ProblemGenerationMismatch}, true) {
		t.Error("412 generation-mismatch must NEVER be treated as already deleted")
	}
	if isDeleteAlreadyDeleted(&hostv1.ProblemError{StatusCode: 409, Type: hostv1.ProblemDependencyConflict}, true) {
		t.Error("409 dependency-conflict must NEVER be treated as already deleted")
	}
}

func TestWaitBeforeUncertainReplayRespectsRetryAfterAndCancel(t *testing.T) {
	// Excessive Retry-After (> maxUncertainReplayDelay) stops immediately.
	cause := &hostv1.ProblemError{StatusCode: 503, RetryAfter: 60 * time.Second, HasRetryAfter: true}
	ok, err := waitBeforeUncertainReplay(t.Context(), cause)
	if ok || !errors.Is(err, cause) {
		t.Fatalf("excessive Retry-After: ok=%t err=%v, want false / cause", ok, err)
	}

	// Context cancel aborts wait immediately.
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	ok, err = waitBeforeUncertainReplay(ctx, &hostv1.ProblemError{StatusCode: 503, RetryAfter: 5 * time.Second, HasRetryAfter: true})
	if ok || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled wait: ok=%t err=%v, want false / context.Canceled", ok, err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("wait did not abort promptly on cancel: %v", time.Since(start))
	}
}

type funcRoundTripper func(*http.Request) (*http.Response, error)

func (f funcRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
