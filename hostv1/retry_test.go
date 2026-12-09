package hostv1_test

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/takos-inc/takoform-provider-sdk-go/hostv1"
)

type stubNetTimeoutError struct{}

func (stubNetTimeoutError) Error() string   { return "i/o timeout" }
func (stubNetTimeoutError) Timeout() bool   { return true }
func (stubNetTimeoutError) Temporary() bool { return true }

func TestReadRetriesOn502_503_504_429AndTransportErrors(t *testing.T) {
	failures := []struct {
		name      string
		status    int
		transport error
	}{
		{name: "429", status: 429},
		{name: "502", status: 502},
		{name: "503", status: 503},
		{name: "504", status: 504},
		{name: "EOF", transport: io.EOF},
		{name: "UnexpectedEOF", transport: io.ErrUnexpectedEOF},
		{name: "ECONNRESET", transport: syscall.ECONNRESET},
		{name: "timeout", transport: stubNetTimeoutError{}},
	}

	for _, tc := range failures {
		t.Run(tc.name, func(t *testing.T) {
			var attempts int
			rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == hostv1.DiscoveryPath {
					return resp(200, discovery), nil
				}
				attempts++
				if attempts <= 2 {
					if tc.transport != nil {
						return nil, tc.transport
					}
					out := resp(tc.status, problem(hostv1.ProblemTemporarilyUnavailable, tc.status, ""))
					out.Header.Set("Content-Type", "application/problem+json")
					return out, nil
				}
				return resp(200, principal), nil
			})
			c := hostv1.New(origin, token, &http.Client{Transport: rt}, hostv1.Options{
				MaxRetries:     hostv1.DefaultMaxRetries,
				InitialBackoff: time.Millisecond,
				MaxBackoff:     4 * time.Millisecond,
			})
			if _, err := c.Discover(t.Context()); err != nil {
				t.Fatal(err)
			}
			me, err := c.Me(t.Context())
			if err != nil || me.Principal != "org-1" || attempts != 3 {
				t.Fatalf("GET %s retry: me=%+v err=%v attempts=%d", tc.name, me, err, attempts)
			}
		})
	}
}

func TestIdempotentMutationsRetryWithExactHeadersAndFullBody(t *testing.T) {
	docWithSettlement := strings.TrimSuffix(discovery, "}") + `,"settlement":` + settlement + "}"
	resourceWithBilling := strings.TrimSuffix(resource, "}") + `,"settlement":{"allowanceId":"al-1","offering":{"id":"basic","revision":"r1"},"exitGraceSeconds":86400,"exitDeadline":null,"paused":false}}`

	t.Run("CreateResource retries 502, 503, 504, 429, and EOF with identical key and non-empty body", func(t *testing.T) {
		var attempts int
		var keys, bodies []string
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == hostv1.DiscoveryPath {
				return resp(200, discovery), nil
			}
			attempts++
			keys = append(keys, r.Header.Get("Idempotency-Key"))
			b, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatalf("read body attempt %d: %v", attempts, err)
			}
			bodies = append(bodies, string(b))
			switch attempts {
			case 1:
				return resp(502, ""), nil
			case 2:
				return resp(503, problem(hostv1.ProblemTemporarilyUnavailable, 503, "")), nil
			case 3:
				return resp(504, ""), nil
			case 4:
				out := resp(429, problem(hostv1.ProblemRateLimited, 429, ""))
				out.Header.Set("Content-Type", "application/problem+json")
				out.Header.Set("Retry-After", "0")
				return out, nil
			case 5:
				return nil, io.ErrUnexpectedEOF
			default:
				return resp(202, operation("create", 1, "pending", false, "none", "")), nil
			}
		})
		c := hostv1.New(origin, token, &http.Client{Transport: rt}, hostv1.Options{
			MaxRetries:     hostv1.DefaultMaxRetries, // 5 retries -> 6 total attempts
			InitialBackoff: time.Millisecond,
			MaxBackoff:     4 * time.Millisecond,
		})
		if _, err := c.Discover(t.Context()); err != nil {
			t.Fatal(err)
		}
		op, err := c.CreateResource(t.Context(), hostv1.CreateResourceRequest{
			IdempotencyKey: key, Form: form, Name: "widget", Spec: map[string]any{"size": 42},
		})
		if err != nil || op.ID != "op-1" || attempts != 6 {
			t.Fatalf("CreateResource retry: op=%+v err=%v attempts=%d", op, err, attempts)
		}
		for i := range attempts {
			if keys[i] != key {
				t.Fatalf("attempt %d Idempotency-Key = %q, want %q", i+1, keys[i], key)
			}
			if bodies[i] == "" || bodies[i] != bodies[0] || !strings.Contains(bodies[i], `"size":42`) {
				t.Fatalf("attempt %d body = %q, want identical non-empty body %q", i+1, bodies[i], bodies[0])
			}
		}
	})

	t.Run("UpdateResource retries 502/503/504/429/ECONNRESET with exact key, generation, and body", func(t *testing.T) {
		var attempts int
		var keys, gens, bodies []string
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == hostv1.DiscoveryPath {
				return resp(200, discovery), nil
			}
			attempts++
			keys = append(keys, r.Header.Get("Idempotency-Key"))
			gens = append(gens, r.Header.Get("Expected-Generation"))
			b, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatalf("read body attempt %d: %v", attempts, err)
			}
			bodies = append(bodies, string(b))
			switch attempts {
			case 1:
				return nil, syscall.ECONNRESET
			case 2:
				return resp(503, ""), nil
			case 3:
				return resp(504, ""), nil
			default:
				return resp(200, operation("update", 3, "succeeded", false, "complete", "")), nil
			}
		})
		c := hostv1.New(origin, token, &http.Client{Transport: rt}, hostv1.Options{
			MaxRetries:     hostv1.DefaultMaxRetries,
			InitialBackoff: time.Millisecond,
			MaxBackoff:     4 * time.Millisecond,
		})
		if _, err := c.Discover(t.Context()); err != nil {
			t.Fatal(err)
		}
		op, changed, err := c.UpdateResource(t.Context(), "res-1", hostv1.UpdateResourceRequest{
			IdempotencyKey: key, ExpectedGeneration: 2, Spec: map[string]any{"size": 9},
		})
		if err != nil || !changed || op == nil || op.Generation != 3 || attempts != 4 {
			t.Fatalf("UpdateResource retry: op=%+v changed=%t err=%v attempts=%d", op, changed, err, attempts)
		}
		for i := range attempts {
			if keys[i] != key || gens[i] != "2" {
				t.Fatalf("attempt %d headers key=%q gen=%q, want %q / 2", i+1, keys[i], gens[i], key)
			}
			if bodies[i] == "" || bodies[i] != bodies[0] || !strings.Contains(bodies[i], `"size":9`) {
				t.Fatalf("attempt %d body = %q, want identical non-empty body %q", i+1, bodies[i], bodies[0])
			}
		}
	})

	t.Run("UpdateResourceBilling retries 503 and EOF with exact key, generation, and body", func(t *testing.T) {
		var attempts int
		var keys, gens, bodies []string
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == hostv1.DiscoveryPath {
				return resp(200, docWithSettlement), nil
			}
			attempts++
			keys = append(keys, r.Header.Get("Idempotency-Key"))
			gens = append(gens, r.Header.Get("Expected-Generation"))
			b, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatalf("read body attempt %d: %v", attempts, err)
			}
			bodies = append(bodies, string(b))
			if attempts == 1 {
				return nil, io.EOF
			}
			if attempts == 2 {
				return resp(503, ""), nil
			}
			return resp(200, resourceWithBilling), nil
		})
		c := hostv1.New(origin, token, &http.Client{Transport: rt}, hostv1.Options{
			MaxRetries:     hostv1.DefaultMaxRetries,
			InitialBackoff: time.Millisecond,
			MaxBackoff:     4 * time.Millisecond,
		})
		if _, err := c.Discover(t.Context()); err != nil {
			t.Fatal(err)
		}
		allowanceID := "al-1"
		res, err := c.UpdateResourceBilling(t.Context(), "res-1", hostv1.UpdateResourceBillingRequest{
			IdempotencyKey:     key,
			ExpectedGeneration: 1,
			AllowanceID:        &allowanceID,
			Offering:           &hostv1.OfferingRef{ID: "basic", Revision: "r1"},
		})
		if err != nil || res.Generation != 2 || attempts != 3 {
			t.Fatalf("UpdateResourceBilling retry: res=%+v err=%v attempts=%d", res, err, attempts)
		}
		for i := range attempts {
			if keys[i] != key || gens[i] != "1" {
				t.Fatalf("attempt %d headers key=%q gen=%q", i+1, keys[i], gens[i])
			}
			if bodies[i] == "" || bodies[i] != bodies[0] || !strings.Contains(bodies[i], `"allowanceId":"al-1"`) {
				t.Fatalf("attempt %d body = %q", i+1, bodies[i])
			}
		}
	})

	t.Run("DeleteResource retries 502 and timeout with exact key and generation", func(t *testing.T) {
		var attempts int
		var keys, gens []string
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == hostv1.DiscoveryPath {
				return resp(200, discovery), nil
			}
			attempts++
			keys = append(keys, r.Header.Get("Idempotency-Key"))
			gens = append(gens, r.Header.Get("Expected-Generation"))
			if attempts == 1 {
				return resp(502, ""), nil
			}
			if attempts == 2 {
				return nil, stubNetTimeoutError{}
			}
			return resp(200, operation("delete", 3, "succeeded", false, "complete", "")), nil
		})
		c := hostv1.New(origin, token, &http.Client{Transport: rt}, hostv1.Options{
			MaxRetries:     hostv1.DefaultMaxRetries,
			InitialBackoff: time.Millisecond,
			MaxBackoff:     4 * time.Millisecond,
		})
		if _, err := c.Discover(t.Context()); err != nil {
			t.Fatal(err)
		}
		op, err := c.DeleteResource(t.Context(), "res-1", hostv1.DeleteResourceRequest{
			IdempotencyKey: key, ExpectedGeneration: 2,
		})
		if err != nil || op.Status != "succeeded" || attempts != 3 {
			t.Fatalf("DeleteResource retry: op=%+v err=%v attempts=%d", op, err, attempts)
		}
		for i := range attempts {
			if keys[i] != key || gens[i] != "2" {
				t.Fatalf("attempt %d headers key=%q gen=%q", i+1, keys[i], gens[i])
			}
		}
	})
}

func TestStrictRedLinesNeverRetryNonIdempotentOrNonRetryableErrors(t *testing.T) {
	t.Run("mutations without Idempotency-Key NEVER retry on 429, 502, 503, 504, or EOF", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			status    int
			transport error
		}{
			{name: "429", status: 429},
			{name: "502", status: 502},
			{name: "503", status: 503},
			{name: "504", status: 504},
			{name: "EOF", transport: io.ErrUnexpectedEOF},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var startCalls, pollCalls, revokeCalls int
				rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == hostv1.DiscoveryPath {
						return resp(200, discovery), nil
					}
					switch r.URL.Path {
					case "/api/login":
						startCalls++
					case "/api/login/attempt-1/poll":
						pollCalls++
					case "/api/login/sessions/session-1":
						revokeCalls++
					}
					if tc.transport != nil {
						return nil, tc.transport
					}
					out := resp(tc.status, problem(hostv1.ProblemTemporarilyUnavailable, tc.status, ""))
					out.Header.Set("Content-Type", "application/problem+json")
					out.Header.Set("Retry-After", "0")
					return out, nil
				})
				c := hostv1.New(origin, token, &http.Client{Transport: rt}, hostv1.Options{
					MaxRetries:     hostv1.DefaultMaxRetries,
					InitialBackoff: time.Millisecond,
				})
				if _, err := c.Discover(t.Context()); err != nil {
					t.Fatal(err)
				}
				if _, err := c.StartLogin(t.Context(), hostv1.StartLoginRequest{ClientName: "Terraform"}); err == nil || startCalls != 1 {
					t.Fatalf("StartLogin %s: calls=%d err=%v (must be 1)", tc.name, startCalls, err)
				}
				if _, err := c.PollLogin(t.Context(), "attempt-1", pollSecret); err == nil || pollCalls != 1 {
					t.Fatalf("PollLogin %s: calls=%d err=%v (must be 1)", tc.name, pollCalls, err)
				}
				if err := c.RevokeLoginSession(t.Context(), "session-1"); err == nil || revokeCalls != 1 {
					t.Fatalf("RevokeLoginSession %s: calls=%d err=%v (must be 1)", tc.name, revokeCalls, err)
				}
			})
		}
	})

	t.Run("400/401/403/404/409/412/422 and 500 NEVER retry on reads or idempotent mutations", func(t *testing.T) {
		for _, status := range []int{400, 401, 403, 404, 409, 412, 422, 500} {
			t.Run(http.StatusText(status), func(t *testing.T) {
				var readCalls, mutCalls int
				rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == hostv1.DiscoveryPath {
						return resp(200, discovery), nil
					}
					if r.Method == http.MethodGet {
						readCalls++
					} else {
						mutCalls++
					}
					out := resp(status, problem(hostv1.ProblemInvalidRequest, status, ""))
					out.Header.Set("Content-Type", "application/problem+json")
					out.Header.Set("Retry-After", "0")
					return out, nil
				})
				c := hostv1.New(origin, token, &http.Client{Transport: rt}, hostv1.Options{
					MaxRetries:     hostv1.DefaultMaxRetries,
					InitialBackoff: time.Millisecond,
				})
				if _, err := c.Discover(t.Context()); err != nil {
					t.Fatal(err)
				}
				if _, err := c.Me(t.Context()); err == nil || readCalls != 1 {
					t.Fatalf("GET status %d: calls=%d err=%v (must be 1)", status, readCalls, err)
				}
				if _, _, err := c.UpdateResource(t.Context(), "res-1", hostv1.UpdateResourceRequest{
					IdempotencyKey: key, ExpectedGeneration: 1, Spec: map[string]any{"size": 1},
				}); err == nil || mutCalls != 1 {
					t.Fatalf("PUT status %d: calls=%d err=%v (must be 1)", status, mutCalls, err)
				}
			})
		}
	})

	t.Run("context.Canceled, context.DeadlineExceeded, and TLS cert errors NEVER retry", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  error
		}{
			{name: "context.Canceled", err: context.Canceled},
			{name: "context.DeadlineExceeded", err: context.DeadlineExceeded},
			{name: "x509.UnknownAuthorityError", err: x509.UnknownAuthorityError{}},
			{name: "permanent DNS not found", err: &net.DNSError{Err: "no such host", Name: "host.invalid", IsNotFound: true}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var calls int
				rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == hostv1.DiscoveryPath {
						return resp(200, discovery), nil
					}
					calls++
					return nil, tc.err
				})
				c := hostv1.New(origin, token, &http.Client{Transport: rt}, hostv1.Options{
					MaxRetries:     hostv1.DefaultMaxRetries,
					InitialBackoff: time.Millisecond,
				})
				if _, err := c.Discover(t.Context()); err != nil {
					t.Fatal(err)
				}
				if _, err := c.Me(t.Context()); err == nil || calls != 1 {
					t.Fatalf("%s retried: calls=%d err=%v (want 1)", tc.name, calls, err)
				}
			})
		}
	})
}

func TestRetryAfterHonoredAndContextCancelAbortsImmediately(t *testing.T) {
	t.Run("Retry-After wait aborts immediately on ctx.Cancel", func(t *testing.T) {
		var attempts int
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == hostv1.DiscoveryPath {
				return resp(200, discovery), nil
			}
			attempts++
			out := resp(429, problem(hostv1.ProblemRateLimited, 429, ""))
			out.Header.Set("Content-Type", "application/problem+json")
			out.Header.Set("Retry-After", "10")
			return out, nil
		})
		c := hostv1.New(origin, token, &http.Client{Transport: rt}, hostv1.Options{
			MaxRetries: hostv1.DefaultMaxRetries,
		})
		if _, err := c.Discover(t.Context()); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			time.Sleep(30 * time.Millisecond)
			cancel()
		}()
		start := time.Now()
		_, err := c.Me(ctx)
		elapsed := time.Since(start)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if attempts != 1 {
			t.Fatalf("expected 1 attempt before cancel, got %d", attempts)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("cancel did not abort Retry-After wait promptly: took %v", elapsed)
		}
	})

	t.Run("Retry-After short delay is honored before retry", func(t *testing.T) {
		var attempts int
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == hostv1.DiscoveryPath {
				return resp(200, discovery), nil
			}
			attempts++
			if attempts == 1 {
				out := resp(503, problem(hostv1.ProblemTemporarilyUnavailable, 503, ""))
				out.Header.Set("Content-Type", "application/problem+json")
				out.Header.Set("Retry-After", "1")
				return out, nil
			}
			return resp(200, principal), nil
		})
		c := hostv1.New(origin, token, &http.Client{Transport: rt}, hostv1.Options{
			MaxRetries:     hostv1.DefaultMaxRetries,
			InitialBackoff: time.Millisecond,
		})
		if _, err := c.Discover(t.Context()); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		me, err := c.Me(t.Context())
		elapsed := time.Since(start)
		if err != nil || me.Principal != "org-1" || attempts != 2 {
			t.Fatalf("Retry-After retry failed: me=%+v err=%v attempts=%d", me, err, attempts)
		}
		if elapsed < 900*time.Millisecond {
			t.Fatalf("did not honor Retry-After: 1s (elapsed %v)", elapsed)
		}
	})

	t.Run("exhausting DefaultMaxRetries (5) yields 6 attempts and marks IsRetriesExhausted", func(t *testing.T) {
		var attempts int
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == hostv1.DiscoveryPath {
				return resp(200, discovery), nil
			}
			attempts++
			out := resp(503, problem(hostv1.ProblemTemporarilyUnavailable, 503, ""))
			out.Header.Set("Content-Type", "application/problem+json")
			out.Header.Set("Retry-After", "0")
			return out, nil
		})
		c := hostv1.New(origin, token, &http.Client{Transport: rt}, hostv1.Options{
			MaxRetries:     hostv1.DefaultMaxRetries,
			InitialBackoff: time.Millisecond,
		})
		if _, err := c.Discover(t.Context()); err != nil {
			t.Fatal(err)
		}
		_, err := c.DeleteResource(t.Context(), "res-1", hostv1.DeleteResourceRequest{
			IdempotencyKey: key, ExpectedGeneration: 1,
		})
		if !hostv1.IsTemporarilyUnavailable(err) || !hostv1.IsRetriesExhausted(err) || attempts != 6 {
			t.Fatalf("exhausted 503 delete: err=%v exhausted=%t attempts=%d (want 6)", err, hostv1.IsRetriesExhausted(err), attempts)
		}
	})
}
