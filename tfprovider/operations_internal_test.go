package tfprovider

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/takos-inc/takoform-provider-sdk-go/hostv1"
)

const testDiscoveryJSON = `{"api":"takoform.com/v1","baseUrl":"https://host.example/api","authentication":{"schemes":["Bearer"]},"publicForms":false,"login":false,"privateInputs":false,"extensions":{},"limits":{"maxRequestBytes":4096,"maxPageSize":25,"replayWindowSeconds":300}}`

func newInternalTestClient(t *testing.T, rt http.RoundTripper, opts ...hostv1.Options) *hostv1.Client {
	t.Helper()
	wrapped := funcRoundTripper(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == hostv1.DiscoveryPath {
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(testDiscoveryJSON)),
			}, nil
		}
		return rt.RoundTrip(r)
	})
	c := hostv1.New("https://host.example", "tok", &http.Client{Transport: wrapped}, opts...)
	if _, err := c.Discover(t.Context()); err != nil {
		t.Fatal(err)
	}
	return c
}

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

	makeTransportErr := func(rtErr error) error {
		c := newInternalTestClient(t, funcRoundTripper(func(*http.Request) (*http.Response, error) {
			return nil, rtErr
		}))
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
	for _, tlsErr := range []error{
		&tls.CertificateVerificationError{Err: errors.New("verify failed")},
		x509.UnknownAuthorityError{},
		x509.ConstraintViolationError{},
		x509.InsecureAlgorithmError(0),
		x509.UnhandledCriticalExtension{},
	} {
		if isUncertainMutationError(ctx, makeTransportErr(tlsErr)) {
			t.Errorf("%T must not be uncertain/replayable", tlsErr)
		}
	}
	for _, status := range []int{400, 401, 403, 404, 409, 412, 422, 429} {
		if isUncertainMutationError(ctx, &hostv1.ProblemError{StatusCode: status}) {
			t.Errorf("HTTP %d must never be classified as uncertain", status)
		}
	}
}

func TestIsDeleteAlreadyDeletedSemantics(t *testing.T) {
	// Genuine Host-authored RFC 9457 Problem responses.
	if !isDeleteAlreadyDeleted(&hostv1.ProblemError{StatusCode: 404, Type: hostv1.ProblemNotFound}, false) {
		t.Error("404 ProblemNotFound should be treated as already deleted")
	}
	if !isDeleteAlreadyDeleted(&hostv1.ProblemError{StatusCode: 404, Type: hostv1.ProblemNotFound}, true) {
		t.Error("404 ProblemNotFound on replay should be treated as already deleted")
	}
	if !isDeleteAlreadyDeleted(&hostv1.ProblemError{StatusCode: 410, Type: "about:blank"}, false) {
		t.Error("410 about:blank problem should be treated as already deleted")
	}
	if !isDeleteAlreadyDeleted(&hostv1.ProblemError{StatusCode: 410, Type: "about:blank"}, true) {
		t.Error("410 about:blank problem on replay should be treated as already deleted")
	}
	if !isDeleteAlreadyDeleted(&hostv1.ProblemError{StatusCode: 404, Type: "about:blank"}, true) {
		t.Error("404 about:blank problem on replay should be treated as already deleted")
	}

	// Raw untyped proxy/CDN HTML or plaintext responses (Type == "") must NEVER drop state.
	if isDeleteAlreadyDeleted(&hostv1.ProblemError{StatusCode: 404, Type: ""}, false) {
		t.Error("raw untyped 404 on initial request must NEVER be treated as already deleted")
	}
	if isDeleteAlreadyDeleted(&hostv1.ProblemError{StatusCode: 404, Type: ""}, true) {
		t.Error("raw untyped 404 on replay must NEVER be treated as already deleted")
	}
	if isDeleteAlreadyDeleted(&hostv1.ProblemError{StatusCode: 410, Type: ""}, false) {
		t.Error("raw untyped 410 on initial request must NEVER be treated as already deleted")
	}
	if isDeleteAlreadyDeleted(&hostv1.ProblemError{StatusCode: 410, Type: ""}, true) {
		t.Error("raw untyped 410 on replay must NEVER be treated as already deleted")
	}

	// Non-replay about:blank 404, custom 404/410 types, and 409/412 must never drop state.
	if isDeleteAlreadyDeleted(&hostv1.ProblemError{StatusCode: 404, Type: "about:blank"}, false) {
		t.Error("non-replay about:blank 404 must not silently remove state")
	}
	if isDeleteAlreadyDeleted(&hostv1.ProblemError{StatusCode: 404, Type: "https://host.example/problems/custom"}, true) {
		t.Error("distinct custom 404 problem type must not be treated as already deleted")
	}
	if isDeleteAlreadyDeleted(&hostv1.ProblemError{StatusCode: 410, Type: "https://host.example/problems/custom"}, true) {
		t.Error("distinct custom 410 problem type must not be treated as already deleted")
	}
	if isDeleteAlreadyDeleted(&hostv1.ProblemError{StatusCode: 412, Type: hostv1.ProblemGenerationMismatch}, true) {
		t.Error("412 generation-mismatch must NEVER be treated as already deleted")
	}
	if isDeleteAlreadyDeleted(&hostv1.ProblemError{StatusCode: 409, Type: hostv1.ProblemDependencyConflict}, true) {
		t.Error("409 dependency-conflict must NEVER be treated as already deleted")
	}
}

func TestWaitBeforeUncertainReplayRespectsMaxRetryAfterDeadlineAndCancel(t *testing.T) {
	// Excessive Retry-After (> maxDelay) stops immediately.
	cause := &hostv1.ProblemError{StatusCode: 503, RetryAfter: 60 * time.Second, HasRetryAfter: true}
	ok, err := waitBeforeUncertainReplay(t.Context(), cause, maxUncertainReplayDelay)
	if ok || !errors.Is(err, cause) {
		t.Fatalf("excessive Retry-After: ok=%t err=%v, want false / cause", ok, err)
	}

	// Consistent with client's lower MaxRetryAfter: when client caps Retry-After at 5s,
	// tfprovider uncertain replay must NOT wait/replay an 8s Retry-After either.
	var calls int
	c := newInternalTestClient(t, funcRoundTripper(func(*http.Request) (*http.Response, error) {
		calls++
		h := http.Header{
			"Content-Type": {"application/problem+json"},
			"Retry-After":  {"8"},
		}
		body := `{"type":"https://takoform.com/v1/problems/temporarily-unavailable","title":"Busy","status":503}`
		return &http.Response{StatusCode: 503, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
	}), hostv1.Options{MaxRetries: hostv1.DefaultMaxRetries, MaxRetryAfter: 5 * time.Second})
	d := &providerData{client: c}
	if got := d.effectiveMaxReplayDelay(); got != 5*time.Second {
		t.Fatalf("effectiveMaxReplayDelay() = %v, want 5s", got)
	}
	_, _, err = d.updateSpec(t.Context(), "res-1", 1, map[string]any{"size": 1}, nil, false)
	if !hostv1.IsTemporarilyUnavailable(err) || calls != 1 {
		t.Fatalf("client MaxRetryAfter(5s) vs Retry-After(8s): calls=%d err=%v (want 1 attempt, no replay)", calls, err)
	}

	// Retry-After exceeding remaining context deadline fails fast.
	shortCtx, shortCancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer shortCancel()
	causeDeadline := &hostv1.ProblemError{StatusCode: 503, RetryAfter: 5 * time.Second, HasRetryAfter: true}
	start := time.Now()
	ok, err = waitBeforeUncertainReplay(shortCtx, causeDeadline, maxUncertainReplayDelay)
	if ok || !errors.Is(err, causeDeadline) {
		t.Fatalf("deadline-exceeding Retry-After: ok=%t err=%v", ok, err)
	}
	if time.Since(start) > 100*time.Millisecond {
		t.Fatalf("deadline-exceeding Retry-After did not fail fast: %v", time.Since(start))
	}

	// Context cancel aborts wait immediately.
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	start = time.Now()
	ok, err = waitBeforeUncertainReplay(ctx, &hostv1.ProblemError{StatusCode: 503, RetryAfter: 5 * time.Second, HasRetryAfter: true}, maxUncertainReplayDelay)
	if ok || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled wait: ok=%t err=%v, want false / context.Canceled", ok, err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("wait did not abort promptly on cancel: %v", time.Since(start))
	}
}

func TestWaitForOperationFailFastAndNoRetryAmplification(t *testing.T) {
	pendingOp := hostv1.Operation{
		ID:          "op-1",
		ResourceUID: "res-1",
		Action:      "update",
		Generation:  2,
		Status:      "pending",
		Reconciling: true,
		Effect:      "unknown",
		RetryAfter:  time.Millisecond,
	}

	t.Run("TLS certificate error fails fast on attempt 1", func(t *testing.T) {
		var polls int
		c := newInternalTestClient(t, funcRoundTripper(func(*http.Request) (*http.Response, error) {
			polls++
			return nil, &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}
		}), hostv1.Options{MaxRetries: hostv1.DefaultMaxRetries, InitialBackoff: time.Millisecond})
		d := &providerData{client: c}
		_, err := d.waitForOperation(t.Context(), pendingOp)
		if err == nil || polls != 1 {
			t.Fatalf("TLS poll error: polls=%d err=%v (want 1 poll, immediate fail-fast)", polls, err)
		}
	})

	t.Run("non-retryable transport error fails fast on attempt 1", func(t *testing.T) {
		var polls int
		c := newInternalTestClient(t, funcRoundTripper(func(*http.Request) (*http.Response, error) {
			polls++
			return nil, errors.New("unsupported protocol scheme")
		}), hostv1.Options{MaxRetries: hostv1.DefaultMaxRetries, InitialBackoff: time.Millisecond})
		d := &providerData{client: c}
		_, err := d.waitForOperation(t.Context(), pendingOp)
		if err == nil || polls != 1 {
			t.Fatalf("non-retryable transport error: polls=%d err=%v (want 1 poll)", polls, err)
		}
	})

	t.Run("context.Canceled and context.DeadlineExceeded fail fast", func(t *testing.T) {
		for _, ctxErr := range []error{context.Canceled, context.DeadlineExceeded} {
			if _, _, transient := isTransientOperationPollError(t.Context(), ctxErr, maxPollRetryAfter); transient {
				t.Errorf("%v must not be classified as transient poll error", ctxErr)
			}
		}
	})

	t.Run("persistent 502 does not amplify 6x6 into 36 attempts", func(t *testing.T) {
		var polls int
		c := newInternalTestClient(t, funcRoundTripper(func(*http.Request) (*http.Response, error) {
			polls++
			h := http.Header{"Content-Type": {"application/problem+json"}, "Retry-After": {"0"}}
			return &http.Response{
				StatusCode: 502,
				Header:     h,
				Body:       io.NopCloser(strings.NewReader(`{"type":"about:blank","title":"Bad Gateway","status":502}`)),
			}, nil
		}), hostv1.Options{MaxRetries: hostv1.DefaultMaxRetries, InitialBackoff: time.Millisecond})
		d := &providerData{client: c}
		_, err := d.waitForOperation(t.Context(), pendingOp)
		if err == nil || polls != hostv1.DefaultMaxRetries+1 {
			t.Fatalf("persistent 502 poll: polls=%d err=%v (want %d, no 6x6 amplification)", polls, err, hostv1.DefaultMaxRetries+1)
		}
	})

	t.Run("persistent EOF does not amplify 6x6 into 36 attempts", func(t *testing.T) {
		var polls int
		c := newInternalTestClient(t, funcRoundTripper(func(*http.Request) (*http.Response, error) {
			polls++
			return nil, io.ErrUnexpectedEOF
		}), hostv1.Options{
			MaxRetries:     hostv1.DefaultMaxRetries,
			InitialBackoff: time.Millisecond,
			MaxBackoff:     2 * time.Millisecond,
		})
		d := &providerData{client: c}
		_, err := d.waitForOperation(t.Context(), pendingOp)
		if err == nil || polls != hostv1.DefaultMaxRetries+1 {
			t.Fatalf("persistent EOF poll: polls=%d err=%v (want %d, no 6x6 amplification)", polls, err, hostv1.DefaultMaxRetries+1)
		}
	})

	t.Run("excessive Retry-After (> 30s) fails fast without stalling", func(t *testing.T) {
		var polls int
		c := newInternalTestClient(t, funcRoundTripper(func(*http.Request) (*http.Response, error) {
			polls++
			h := http.Header{
				"Content-Type": {"application/problem+json"},
				"Retry-After":  {"120"},
			}
			return &http.Response{
				StatusCode: 429,
				Header:     h,
				Body:       io.NopCloser(strings.NewReader(`{"type":"https://takoform.com/v1/problems/rate-limited","title":"Rate Limited","status":429}`)),
			}, nil
		}), hostv1.Options{MaxRetries: hostv1.DefaultMaxRetries, InitialBackoff: time.Millisecond})
		d := &providerData{client: c}
		start := time.Now()
		_, err := d.waitForOperation(t.Context(), pendingOp)
		if err == nil || polls != 1 {
			t.Fatalf("excessive Retry-After poll: polls=%d err=%v (want 1)", polls, err)
		}
		if time.Since(start) > time.Second {
			t.Fatalf("excessive Retry-After poll stalled: %v", time.Since(start))
		}
	})

	t.Run("Retry-After exceeding remaining context deadline fails fast", func(t *testing.T) {
		var polls int
		c := newInternalTestClient(t, funcRoundTripper(func(*http.Request) (*http.Response, error) {
			polls++
			h := http.Header{
				"Content-Type": {"application/problem+json"},
				"Retry-After":  {"10"},
			}
			return &http.Response{
				StatusCode: 429,
				Header:     h,
				Body:       io.NopCloser(strings.NewReader(`{"type":"https://takoform.com/v1/problems/rate-limited","title":"Rate Limited","status":429}`)),
			}, nil
		}), hostv1.Options{MaxRetries: 0})
		d := &providerData{client: c}
		ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := d.waitForOperation(ctx, pendingOp)
		if err == nil || polls != 1 {
			t.Fatalf("deadline-exceeding Retry-After poll: polls=%d err=%v (want 1)", polls, err)
		}
		if time.Since(start) > 150*time.Millisecond {
			t.Fatalf("deadline-exceeding Retry-After poll stalled: %v", time.Since(start))
		}
	})
}

type funcRoundTripper func(*http.Request) (*http.Response, error)

func (f funcRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
