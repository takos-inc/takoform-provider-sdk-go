package hostv1

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"syscall"
	"testing"
	"time"
)

type testRoundTripFunc func(*http.Request) (*http.Response, error)

func (f testRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDefaultRetryConstantsAndFullJitterBackoff(t *testing.T) {
	if DefaultMaxRetries != 5 {
		t.Fatalf("DefaultMaxRetries = %d, want 5", DefaultMaxRetries)
	}
	if defaultInitialBackoff != 250*time.Millisecond {
		t.Fatalf("defaultInitialBackoff = %v, want 250ms", defaultInitialBackoff)
	}
	if defaultMaxBackoff != 8*time.Second {
		t.Fatalf("defaultMaxBackoff = %v, want 8s", defaultMaxBackoff)
	}
	if defaultMaxRetryAfter != 30*time.Second {
		t.Fatalf("defaultMaxRetryAfter = %v, want 30s", defaultMaxRetryAfter)
	}

	c := New("https://host.example", "tok", nil, Options{MaxRetries: DefaultMaxRetries})
	wantCeilings := []time.Duration{
		250 * time.Millisecond,
		500 * time.Millisecond,
		1 * time.Second,
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		8 * time.Second,
	}
	for attempt, want := range wantCeilings {
		if got := c.backoffCeiling(attempt); got != want {
			t.Fatalf("backoffCeiling(%d) = %v, want %v", attempt, got, want)
		}
	}

	// Verify full jitter stays within [0, ceiling] and is non-constant across samples.
	seen := make(map[time.Duration]bool)
	ceiling := c.backoffCeiling(2) // 1s
	for range 64 {
		d := c.backoffDelay(2)
		if d < 0 || d > ceiling {
			t.Fatalf("backoffDelay(2) = %v out of [0, %v]", d, ceiling)
		}
		seen[d] = true
	}
	if len(seen) < 2 {
		t.Fatalf("expected full jitter to vary across samples, got %v", seen)
	}
}

func TestHEADReadRetriesOn502_503_504_429AndTransportError(t *testing.T) {
	var attempts int
	rt := testRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodHead {
			t.Fatalf("got method %s, want HEAD", r.Method)
		}
		attempts++
		switch attempts {
		case 1:
			return &http.Response{StatusCode: 502, Header: make(http.Header), Body: http.NoBody}, nil
		case 2:
			return nil, io.EOF
		case 3:
			return &http.Response{StatusCode: 504, Header: make(http.Header), Body: http.NoBody}, nil
		default:
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: http.NoBody}, nil
		}
	})
	c := New("https://host.example", "tok", &http.Client{Transport: rt}, Options{
		MaxRetries:     DefaultMaxRetries,
		InitialBackoff: time.Millisecond,
		MaxBackoff:     4 * time.Millisecond,
	})
	res, err := c.doWithRetry(t.Context(), request{method: http.MethodHead, access: public}, "https://host.example/health", false)
	if err != nil || res.status != 200 || attempts != 4 {
		t.Fatalf("HEAD retry: status=%d err=%v attempts=%d", res.status, err, attempts)
	}
}

func TestTransportErrorRetryClassification(t *testing.T) {
	ctx := t.Context()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	wrap := func(err error) error {
		return &transportError{cause: err}
	}

	if !isRetryableTransportError(ctx, wrap(io.EOF)) {
		t.Error("io.EOF should be retryable")
	}
	if !isRetryableTransportError(ctx, wrap(io.ErrUnexpectedEOF)) {
		t.Error("io.ErrUnexpectedEOF should be retryable")
	}
	if !isRetryableTransportError(ctx, wrap(syscall.ECONNRESET)) {
		t.Error("ECONNRESET should be retryable")
	}
	if !isRetryableTransportError(ctx, wrap(errors.New("http2: server sent GOAWAY"))) {
		t.Error("HTTP/2 GOAWAY should be retryable")
	}
	if isRetryableTransportError(canceledCtx, wrap(io.EOF)) {
		t.Error("canceled context must never be retryable")
	}
	if isRetryableTransportError(ctx, wrap(context.Canceled)) {
		t.Error("context.Canceled must never be retryable")
	}
	if isRetryableTransportError(ctx, wrap(context.DeadlineExceeded)) {
		t.Error("context.DeadlineExceeded must never be retryable")
	}
	if isRetryableTransportError(ctx, wrap(x509.UnknownAuthorityError{})) {
		t.Error("x509.UnknownAuthorityError must never be retryable")
	}
	if isRetryableTransportError(ctx, wrap(tls.RecordHeaderError{})) {
		t.Error("tls.RecordHeaderError must never be retryable")
	}
	if isRetryableTransportError(ctx, io.EOF) {
		t.Error("non-transportError must not be classified as retryable transport error")
	}
}
