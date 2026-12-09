package tfprovider_test

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/takos-inc/takoform-provider-sdk-go/hostv1"
	"github.com/takos-inc/takoform-provider-sdk-go/testkit"
)

type capturedHTTPAttempt struct {
	method string
	path   string
	key    string
	gen    string
	body   string
}

type faultInjectingTransport struct {
	base     http.RoundTripper
	mu       sync.Mutex
	attempts []capturedHTTPAttempt
	hook     func(req *http.Request, attemptIdx int, body string) (*http.Response, error, bool)
}

func (f *faultInjectingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	var bodyBytes []byte
	if r.Body != nil {
		bodyBytes, _ = io.ReadAll(r.Body)
		r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	}
	f.mu.Lock()
	idx := len(f.attempts)
	f.attempts = append(f.attempts, capturedHTTPAttempt{
		method: r.Method,
		path:   r.URL.Path,
		key:    r.Header.Get("Idempotency-Key"),
		gen:    r.Header.Get("Expected-Generation"),
		body:   string(bodyBytes),
	})
	hook := f.hook
	f.mu.Unlock()

	if hook != nil {
		if resp, err, handled := hook(r, idx, string(bodyBytes)); handled {
			return resp, err
		}
	}
	return f.base.RoundTrip(r)
}

func (f *faultInjectingTransport) setHook(fn func(req *http.Request, attemptIdx int, body string) (*http.Response, error, bool)) {
	f.mu.Lock()
	f.hook = fn
	f.mu.Unlock()
}

func (f *faultInjectingTransport) matching(method, pathSuffix string) []capturedHTTPAttempt {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []capturedHTTPAttempt
	for _, a := range f.attempts {
		if a.method == method && strings.HasSuffix(a.path, pathSuffix) {
			out = append(out, a)
		}
	}
	return out
}

func (f *faultInjectingTransport) resetAttempts() {
	f.mu.Lock()
	f.attempts = nil
	f.mu.Unlock()
}

func problemHTTPResponse(status int, kind hostv1.ProblemType, retryAfter string) *http.Response {
	body := `{"type":"` + string(kind) + `","title":"Injected","status":` + httpStatusString(status) + `}`
	if kind == "" {
		body = `{"type":"about:blank","title":"Injected","status":` + httpStatusString(status) + `}`
	}
	h := http.Header{"Content-Type": {"application/problem+json"}}
	if retryAfter != "" {
		h.Set("Retry-After", retryAfter)
	}
	return &http.Response{
		StatusCode:    status,
		Header:        h,
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)),
	}
}

func httpStatusString(status int) string {
	switch status {
	case 400:
		return "400"
	case 404:
		return "404"
	case 409:
		return "409"
	case 410:
		return "410"
	case 412:
		return "412"
	case 422:
		return "422"
	case 429:
		return "429"
	case 500:
		return "500"
	case 502:
		return "502"
	case 503:
		return "503"
	case 504:
		return "504"
	default:
		return "500"
	}
}

func TestUncertainOutcomeReplayForUpdateBillingAndDelete(t *testing.T) {
	setupSettlementHost := func(t *testing.T) (*testkit.FakeHost, *faultInjectingTransport, *proto6Harness) {
		t.Helper()
		host := newTestFakeHost(t, testkit.WithSettlement(&hostv1.SettlementDiscovery{
			PublicOfferings:        true,
			TaxMode:                "exclusive",
			TermsURL:               "https://host.example/terms",
			ReconcileLimitSeconds:  60,
			UsageDelayLimitSeconds: 60,
			PaymentMethods:         []hostv1.PaymentMethodSupport{},
		}))
		host.RegisterOffering(hostv1.Offering{
			ID: "app-pro", Revision: "rev-1", Form: mutableFormURL,
			Pricing: "metered", Asset: "USD", TaxMode: "exclusive", BillingPrecision: 4,
			Components: []hostv1.TariffComponent{
				{ID: "req", Kind: "metered", Meter: "https://meters.example/requests/1.0.0", UnitQuantity: "1000000", UnitPrice: "0.50"},
			},
			ExitGraceSeconds: 3600, TermsURL: "https://host.example/terms",
		})
		host.RegisterOffering(hostv1.Offering{
			ID: "gen-pro", Revision: "rev-1", Form: genericFormURL,
			Pricing: "metered", Asset: "USD", TaxMode: "exclusive", BillingPrecision: 4,
			Components: []hostv1.TariffComponent{
				{ID: "req", Kind: "metered", Meter: "https://meters.example/requests/1.0.0", UnitQuantity: "1000000", UnitPrice: "0.50"},
			},
			ExitGraceSeconds: 3600, TermsURL: "https://host.example/terms",
		})
		ft := &faultInjectingTransport{base: host.HTTPClient().Transport}
		httpClient := &http.Client{Transport: ft}
		h := newProto6Harness(t, testProviderSpec(), httpClient, map[string]tftypes.Value{
			"endpoint":                tftypes.NewValue(tftypes.String, host.URL()),
			"settlement_allowance_id": tftypes.NewValue(tftypes.String, "allow-1"),
			"allow_insecure_loopback": tftypes.NewValue(tftypes.Bool, true),
		})
		return host, ft, h
	}

	t.Run("typed UpdateResource post-commit 500 and transport drop replay with exact key, generation, and body", func(t *testing.T) {
		host, ft, h := setupSettlementHost(t)
		cfgV1 := map[string]tftypes.Value{
			"name":        tftypes.NewValue(tftypes.String, "svc-upd"),
			"offering_id": tftypes.NewValue(tftypes.String, "app-pro"),
			"spec":        appServiceSpecValue(t, h, map[string]tftypes.Value{"image": tftypes.NewValue(tftypes.String, "img:v1")}),
		}
		_, plan1 := h.planResource("demo_app_service", tftypes.Value{}, cfgV1)
		a1, st1 := h.applyResource("demo_app_service", tftypes.Value{}, plan1, cfgV1)
		if hasErrorDiag(a1.Diagnostics) {
			t.Fatalf("create failed: %s", formatDiags(a1.Diagnostics))
		}
		uid := stateString(t, st1, "id")

		// Sub-case 1: Post-commit 500 (not retried by hostv1.Client; replayed by tfprovider with identical headers & body).
		ft.resetAttempts()
		var putSeen int
		ft.setHook(func(r *http.Request, _ int, _ string) (*http.Response, error, bool) {
			if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/resources/"+uid) {
				putSeen++
				if putSeen == 1 {
					// Forward to FakeHost so mutation commits, then return 500!
					realResp, err := ft.base.RoundTrip(r)
					if err == nil {
						_, _ = io.ReadAll(realResp.Body)
						realResp.Body.Close()
					}
					return problemHTTPResponse(500, "", ""), nil, true
				}
			}
			return nil, nil, false
		})

		cfgV2 := map[string]tftypes.Value{
			"name":        tftypes.NewValue(tftypes.String, "svc-upd"),
			"offering_id": tftypes.NewValue(tftypes.String, "app-pro"),
			"spec":        appServiceSpecValue(t, h, map[string]tftypes.Value{"image": tftypes.NewValue(tftypes.String, "img:v2")}),
		}
		_, plan2 := h.planResource("demo_app_service", st1, cfgV2)
		a2, st2 := h.applyResource("demo_app_service", st1, plan2, cfgV2)
		if hasErrorDiag(a2.Diagnostics) {
			t.Fatalf("update after post-commit 500 failed: %s", formatDiags(a2.Diagnostics))
		}
		if stateInt64(t, st2, "generation") != 2 {
			t.Fatalf("generation = %d, want 2", stateInt64(t, st2, "generation"))
		}
		puts := ft.matching(http.MethodPut, "/resources/"+uid)
		if len(puts) != 2 {
			t.Fatalf("expected 2 PUT attempts (initial + replay), got %d", len(puts))
		}
		if puts[0].key == "" || puts[0].key != puts[1].key || puts[0].gen != "1" || puts[1].gen != "1" {
			t.Fatalf("PUT replay did not reuse exact key & generation: %+v", puts)
		}
		if puts[0].body == "" || puts[0].body != puts[1].body || !strings.Contains(puts[1].body, "img:v2") {
			t.Fatalf("PUT replay body mismatch: %+v", puts)
		}

		// Sub-case 2: Post-commit uncertain custom transport error -> tfprovider replays with exact key & generation.
		ft.resetAttempts()
		putSeen = 0
		ft.setHook(func(r *http.Request, _ int, _ string) (*http.Response, error, bool) {
			if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/resources/"+uid) {
				putSeen++
				if putSeen == 1 {
					realResp, err := ft.base.RoundTrip(r)
					if err == nil {
						_, _ = io.ReadAll(realResp.Body)
						realResp.Body.Close()
					}
					return nil, errors.New("simulated uncertain mid-stream transport drop"), true
				}
			}
			return nil, nil, false
		})
		cfgV3 := map[string]tftypes.Value{
			"name":        tftypes.NewValue(tftypes.String, "svc-upd"),
			"offering_id": tftypes.NewValue(tftypes.String, "app-pro"),
			"spec":        appServiceSpecValue(t, h, map[string]tftypes.Value{"image": tftypes.NewValue(tftypes.String, "img:v3")}),
		}
		_, plan3 := h.planResource("demo_app_service", st2, cfgV3)
		a3, st3 := h.applyResource("demo_app_service", st2, plan3, cfgV3)
		if hasErrorDiag(a3.Diagnostics) {
			t.Fatalf("update after uncertain transport drop failed: %s", formatDiags(a3.Diagnostics))
		}
		if stateInt64(t, st3, "generation") != 3 {
			t.Fatalf("generation = %d, want 3", stateInt64(t, st3, "generation"))
		}
		puts = ft.matching(http.MethodPut, "/resources/"+uid)
		if len(puts) != 2 || puts[0].key != puts[1].key || puts[0].gen != "2" || puts[1].gen != "2" || puts[0].body != puts[1].body {
			t.Fatalf("PUT uncertain transport replay mismatch: %+v", puts)
		}
		if res, ok := host.Resource(uid); !ok || res.Generation != 3 {
			t.Fatalf("Host resource state unexpected: %+v (%v)", res, ok)
		}
	})

	t.Run("typed and generic UpdateResourceBilling replay after post-commit 500 and EOF with exact key & generation", func(t *testing.T) {
		_, ft, h := setupSettlementHost(t)

		// Typed resource billing update replay after post-commit 500.
		typedCfg1 := map[string]tftypes.Value{
			"name":         tftypes.NewValue(tftypes.String, "svc-bill"),
			"offering_id":  tftypes.NewValue(tftypes.String, "app-pro"),
			"allowance_id": tftypes.NewValue(tftypes.String, "allow-1"),
			"spec":         appServiceSpecValue(t, h, map[string]tftypes.Value{"image": tftypes.NewValue(tftypes.String, "img:v1")}),
		}
		_, p1 := h.planResource("demo_app_service", tftypes.Value{}, typedCfg1)
		_, st1 := h.applyResource("demo_app_service", tftypes.Value{}, p1, typedCfg1)
		typedUID := stateString(t, st1, "id")

		ft.resetAttempts()
		var billSeen int
		ft.setHook(func(r *http.Request, _ int, _ string) (*http.Response, error, bool) {
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/resources/"+typedUID+"/billing") {
				billSeen++
				if billSeen == 1 {
					realResp, err := ft.base.RoundTrip(r)
					if err == nil {
						_, _ = io.ReadAll(realResp.Body)
						realResp.Body.Close()
					}
					return problemHTTPResponse(500, "", ""), nil, true
				}
			}
			return nil, nil, false
		})
		typedCfg2 := map[string]tftypes.Value{
			"name":         tftypes.NewValue(tftypes.String, "svc-bill"),
			"offering_id":  tftypes.NewValue(tftypes.String, "app-pro"),
			"allowance_id": tftypes.NewValue(tftypes.String, "allow-2"),
			"spec":         appServiceSpecValue(t, h, map[string]tftypes.Value{"image": tftypes.NewValue(tftypes.String, "img:v1")}),
		}
		_, p2 := h.planResource("demo_app_service", st1, typedCfg2)
		a2, st2 := h.applyResource("demo_app_service", st1, p2, typedCfg2)
		if hasErrorDiag(a2.Diagnostics) {
			t.Fatalf("typed billing update replay failed: %s", formatDiags(a2.Diagnostics))
		}
		if stateString(t, st2, "allowance_id") != "allow-2" || stateInt64(t, st2, "generation") != 2 {
			t.Fatalf("typed billing state: allowance=%q gen=%d", stateString(t, st2, "allowance_id"), stateInt64(t, st2, "generation"))
		}
		posts := ft.matching(http.MethodPost, "/resources/"+typedUID+"/billing")
		if len(posts) != 2 || posts[0].key == "" || posts[0].key != posts[1].key || posts[0].gen != "1" || posts[1].gen != "1" || posts[0].body != posts[1].body {
			t.Fatalf("typed billing replay headers/body mismatch: %+v", posts)
		}

		// Generic resource billing update replay after post-commit io.ErrUnexpectedEOF.
		ft.setHook(nil)
		genCfg1 := map[string]tftypes.Value{
			"form":         tftypes.NewValue(tftypes.String, genericFormURL),
			"name":         tftypes.NewValue(tftypes.String, "gen-bill"),
			"offering_id":  tftypes.NewValue(tftypes.String, "gen-pro"),
			"allowance_id": tftypes.NewValue(tftypes.String, "allow-1"),
			"spec_json":    tftypes.NewValue(tftypes.String, `{"size":1}`),
		}
		_, gp1 := h.planResource("demo_resource", tftypes.Value{}, genCfg1)
		_, gst1 := h.applyResource("demo_resource", tftypes.Value{}, gp1, genCfg1)
		genUID := stateString(t, gst1, "id")

		ft.resetAttempts()
		billSeen = 0
		ft.setHook(func(r *http.Request, _ int, _ string) (*http.Response, error, bool) {
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/resources/"+genUID+"/billing") {
				billSeen++
				if billSeen == 1 {
					realResp, err := ft.base.RoundTrip(r)
					if err == nil {
						_, _ = io.ReadAll(realResp.Body)
						realResp.Body.Close()
					}
					return nil, io.ErrUnexpectedEOF, true
				}
			}
			return nil, nil, false
		})
		genCfg2 := map[string]tftypes.Value{
			"form":         tftypes.NewValue(tftypes.String, genericFormURL),
			"name":         tftypes.NewValue(tftypes.String, "gen-bill"),
			"offering_id":  tftypes.NewValue(tftypes.String, "gen-pro"),
			"allowance_id": tftypes.NewValue(tftypes.String, "allow-3"),
			"spec_json":    tftypes.NewValue(tftypes.String, `{"size":1}`),
		}
		_, gp2 := h.planResource("demo_resource", gst1, genCfg2)
		ga2, gst2 := h.applyResource("demo_resource", gst1, gp2, genCfg2)
		if hasErrorDiag(ga2.Diagnostics) {
			t.Fatalf("generic billing update replay failed: %s", formatDiags(ga2.Diagnostics))
		}
		if stateString(t, gst2, "allowance_id") != "allow-3" || stateInt64(t, gst2, "generation") != 2 {
			t.Fatalf("generic billing state: allowance=%q gen=%d", stateString(t, gst2, "allowance_id"), stateInt64(t, gst2, "generation"))
		}
		gposts := ft.matching(http.MethodPost, "/resources/"+genUID+"/billing")
		if len(gposts) != 2 || gposts[0].key == "" || gposts[0].key != gposts[1].key || gposts[0].gen != "1" || gposts[1].gen != "1" || gposts[0].body != gposts[1].body {
			t.Fatalf("generic billing retry headers/body mismatch: %+v", gposts)
		}
	})

	t.Run("DeleteResource uncertain-outcome replay handles 200 Operation, 404 NotFound, and 410 Gone cleanly", func(t *testing.T) {
		rawResponse := func(status int, contentType, body string) *http.Response {
			return &http.Response{
				StatusCode:    status,
				Header:        http.Header{"Content-Type": {contentType}},
				Body:          io.NopCloser(strings.NewReader(body)),
				ContentLength: int64(len(body)),
			}
		}
		for _, tc := range []struct {
			name            string
			resourceType    string
			firstErr        error
			firstStatus     int
			replayStatus    int
			replayKind      hostv1.ProblemType
			replayRawType   string
			replayRawBody   string
			wantErr         bool
			wantStateKept   bool
			wantDeleteCount int
		}{
			{
				name:            "typed post-commit 500 replays stored 200 Operation",
				resourceType:    "demo_app_service",
				firstStatus:     500,
				wantDeleteCount: 2,
			},
			{
				name:            "typed post-commit 500 followed by 404 ProblemNotFound",
				resourceType:    "demo_app_service",
				firstStatus:     500,
				replayStatus:    404,
				replayKind:      hostv1.ProblemNotFound,
				wantDeleteCount: 2,
			},
			{
				name:            "generic post-commit 500 followed by about:blank 404 problem",
				resourceType:    "demo_resource",
				firstStatus:     500,
				replayStatus:    404,
				wantDeleteCount: 2,
			},
			{
				name:            "typed post-commit transport error followed by about:blank 410 Gone problem",
				resourceType:    "demo_app_service",
				firstErr:        errors.New("simulated uncertain delete transport drop"),
				replayStatus:    410,
				wantDeleteCount: 2,
			},
			{
				name:            "generic post-commit EOF retried by client followed by about:blank 410 Gone problem",
				resourceType:    "demo_resource",
				firstErr:        io.ErrUnexpectedEOF,
				replayStatus:    410,
				wantDeleteCount: 2,
			},
			{
				name:            "raw proxy HTML 404 on replay returns error and keeps state",
				resourceType:    "demo_app_service",
				firstStatus:     500,
				replayStatus:    404,
				replayRawType:   "text/html",
				replayRawBody:   "<html><body>404 Not Found (nginx)</body></html>",
				wantErr:         true,
				wantStateKept:   true,
				wantDeleteCount: 2,
			},
			{
				name:            "raw proxy text/plain 410 on replay returns error and keeps state",
				resourceType:    "demo_resource",
				firstStatus:     500,
				replayStatus:    410,
				replayRawType:   "text/plain",
				replayRawBody:   "Gone",
				wantErr:         true,
				wantStateKept:   true,
				wantDeleteCount: 2,
			},
			{
				name:            "raw proxy text/plain 410 on initial delete returns error and keeps state",
				resourceType:    "demo_app_service",
				firstStatus:     410,
				replayRawType:   "text/plain",
				replayRawBody:   "Gone",
				wantErr:         true,
				wantStateKept:   true,
				wantDeleteCount: 1,
			},
			{
				name:            "typed post-commit 500 followed by 412 GenerationMismatch fails loudly",
				resourceType:    "demo_app_service",
				firstStatus:     500,
				replayStatus:    412,
				replayKind:      hostv1.ProblemGenerationMismatch,
				wantErr:         true,
				wantStateKept:   true,
				wantDeleteCount: 2,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, ft, h := setupSettlementHost(t)
				var cfg map[string]tftypes.Value
				if tc.resourceType == "demo_app_service" {
					cfg = map[string]tftypes.Value{
						"name":        tftypes.NewValue(tftypes.String, "del-target"),
						"offering_id": tftypes.NewValue(tftypes.String, "app-pro"),
						"spec":        appServiceSpecValue(t, h, map[string]tftypes.Value{"image": tftypes.NewValue(tftypes.String, "img:v1")}),
					}
				} else {
					cfg = map[string]tftypes.Value{
						"form":        tftypes.NewValue(tftypes.String, genericFormURL),
						"name":        tftypes.NewValue(tftypes.String, "del-target"),
						"offering_id": tftypes.NewValue(tftypes.String, "gen-pro"),
						"spec_json":   tftypes.NewValue(tftypes.String, `{"size":1}`),
					}
				}
				_, plan := h.planResource(tc.resourceType, tftypes.Value{}, cfg)
				_, st := h.applyResource(tc.resourceType, tftypes.Value{}, plan, cfg)
				uid := stateString(t, st, "id")

				ft.resetAttempts()
				var delSeen int
				ft.setHook(func(r *http.Request, _ int, _ string) (*http.Response, error, bool) {
					if r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/resources/"+uid) {
						delSeen++
						if delSeen == 1 {
							if tc.firstStatus == 410 && tc.replayRawType != "" {
								return rawResponse(410, tc.replayRawType, tc.replayRawBody), nil, true
							}
							// Let delete commit on FakeHost, then drop or return 500.
							realResp, err := ft.base.RoundTrip(r)
							if err == nil {
								_, _ = io.ReadAll(realResp.Body)
								realResp.Body.Close()
							}
							if tc.firstErr != nil {
								return nil, tc.firstErr, true
							}
							return problemHTTPResponse(tc.firstStatus, "", ""), nil, true
						}
						if delSeen == 2 && tc.replayStatus != 0 {
							if tc.replayRawType != "" {
								return rawResponse(tc.replayStatus, tc.replayRawType, tc.replayRawBody), nil, true
							}
							return problemHTTPResponse(tc.replayStatus, tc.replayKind, ""), nil, true
						}
					}
					return nil, nil, false
				})

				delResp, newSt := h.applyResource(tc.resourceType, st, tftypes.Value{}, nil)
				if gotErr := hasErrorDiag(delResp.Diagnostics); gotErr != tc.wantErr {
					t.Fatalf("delete error=%t, want %t: %s", gotErr, tc.wantErr, formatDiags(delResp.Diagnostics))
				}
				if !tc.wantErr && !newSt.IsNull() {
					t.Fatalf("expected deleted resource state to be null, got %s", newSt)
				}
				if tc.wantStateKept && (newSt.IsNull() || stateString(t, newSt, "id") != uid) {
					t.Fatalf("expected live resource state (id=%q) to be preserved on error, got %s", uid, newSt)
				}
				dels := ft.matching(http.MethodDelete, "/resources/"+uid)
				if len(dels) != tc.wantDeleteCount {
					t.Fatalf("expected %d DELETE attempts, got %d", tc.wantDeleteCount, len(dels))
				}
				if len(dels) >= 2 && (dels[0].key == "" || dels[0].key != dels[1].key || dels[0].gen != "1" || dels[1].gen != "1") {
					t.Fatalf("DELETE replay did not reuse exact key & generation: %+v", dels)
				}
			})
		}
	})

	t.Run("provider default MaxRetries=5 yields 6 total attempts with zero retry amplification, and 4xx never retries", func(t *testing.T) {
		_, ft, h := setupSettlementHost(t)
		cfgV1 := map[string]tftypes.Value{
			"name":        tftypes.NewValue(tftypes.String, "svc-cap"),
			"offering_id": tftypes.NewValue(tftypes.String, "app-pro"),
			"spec":        appServiceSpecValue(t, h, map[string]tftypes.Value{"image": tftypes.NewValue(tftypes.String, "img:v1")}),
		}
		_, plan1 := h.planResource("demo_app_service", tftypes.Value{}, cfgV1)
		_, st1 := h.applyResource("demo_app_service", tftypes.Value{}, plan1, cfgV1)
		uid := stateString(t, st1, "id")

		// Persistent 503 with Retry-After: 0 -> 1 initial + 5 retries = 6 attempts (NOT 12).
		ft.resetAttempts()
		ft.setHook(func(r *http.Request, _ int, _ string) (*http.Response, error, bool) {
			if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/resources/"+uid) {
				return problemHTTPResponse(503, hostv1.ProblemTemporarilyUnavailable, "0"), nil, true
			}
			return nil, nil, false
		})
		cfgV2 := map[string]tftypes.Value{
			"name":        tftypes.NewValue(tftypes.String, "svc-cap"),
			"offering_id": tftypes.NewValue(tftypes.String, "app-pro"),
			"spec":        appServiceSpecValue(t, h, map[string]tftypes.Value{"image": tftypes.NewValue(tftypes.String, "img:v2")}),
		}
		_, plan2 := h.planResource("demo_app_service", st1, cfgV2)
		updResp, _ := h.applyResource("demo_app_service", st1, plan2, cfgV2)
		if !hasErrorDiag(updResp.Diagnostics) {
			t.Fatal("expected error when 503 persists across all retries")
		}
		puts := ft.matching(http.MethodPut, "/resources/"+uid)
		if len(puts) != hostv1.DefaultMaxRetries+1 {
			t.Fatalf("persistent 503 PUT attempts = %d, want %d (1 + DefaultMaxRetries)", len(puts), hostv1.DefaultMaxRetries+1)
		}
		for i := range puts {
			if puts[i].key != puts[0].key || puts[i].gen != "1" || puts[i].body != puts[0].body {
				t.Fatalf("PUT attempt %d changed key/gen/body: %+v vs %+v", i+1, puts[i], puts[0])
			}
		}

		// 412 GenerationMismatch -> strictly 1 attempt (zero retries or uncertain replays).
		ft.resetAttempts()
		ft.setHook(func(r *http.Request, _ int, _ string) (*http.Response, error, bool) {
			if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/resources/"+uid) {
				return problemHTTPResponse(412, hostv1.ProblemGenerationMismatch, "0"), nil, true
			}
			return nil, nil, false
		})
		upd412, _ := h.applyResource("demo_app_service", st1, plan2, cfgV2)
		if !hasErrorDiag(upd412.Diagnostics) {
			t.Fatal("expected error on 412")
		}
		puts412 := ft.matching(http.MethodPut, "/resources/"+uid)
		if len(puts412) != 1 {
			t.Fatalf("412 PUT attempts = %d, want 1", len(puts412))
		}
	})

	t.Run("CreateResource recovers via clientReference after exhausted 503 retries without retry amplification", func(t *testing.T) {
		host, ft, h := setupSettlementHost(t)
		ft.resetAttempts()
		var postSeen int
		ft.setHook(func(r *http.Request, _ int, _ string) (*http.Response, error, bool) {
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/resources") {
				postSeen++
				if postSeen == 1 {
					// Commit on FakeHost, then return 503 Retry-After: 0 for all attempts!
					realResp, err := ft.base.RoundTrip(r)
					if err == nil {
						_, _ = io.ReadAll(realResp.Body)
						realResp.Body.Close()
					}
				}
				return problemHTTPResponse(503, hostv1.ProblemTemporarilyUnavailable, "0"), nil, true
			}
			return nil, nil, false
		})
		cfg := map[string]tftypes.Value{
			"name":        tftypes.NewValue(tftypes.String, "svc-create-503-recover"),
			"offering_id": tftypes.NewValue(tftypes.String, "app-pro"),
			"spec":        appServiceSpecValue(t, h, map[string]tftypes.Value{"image": tftypes.NewValue(tftypes.String, "img:v1")}),
		}
		_, plan := h.planResource("demo_app_service", tftypes.Value{}, cfg)
		resp, st := h.applyResource("demo_app_service", tftypes.Value{}, plan, cfg)
		if hasErrorDiag(resp.Diagnostics) {
			t.Fatalf("create recovery after exhausted 503 failed: %s", formatDiags(resp.Diagnostics))
		}
		if stateString(t, st, "id") == "" || len(host.Resources()) != 1 {
			t.Fatalf("expected 1 recovered resource, got id=%q count=%d", stateString(t, st, "id"), len(host.Resources()))
		}
		posts := ft.matching(http.MethodPost, "/resources")
		if len(posts) != hostv1.DefaultMaxRetries+1 {
			t.Fatalf("exhausted 503 POST attempts = %d, want %d (no retry amplification)", len(posts), hostv1.DefaultMaxRetries+1)
		}
		for i := range posts {
			if posts[i].key == "" || posts[i].key != posts[0].key || posts[i].body != posts[0].body {
				t.Fatalf("POST attempt %d changed key/body", i+1)
			}
		}
	})

	t.Run("generic UpdateResource post-commit 500 replays with exact key, generation, and body", func(t *testing.T) {
		_, ft, h := setupSettlementHost(t)
		genCfg1 := map[string]tftypes.Value{
			"form":        tftypes.NewValue(tftypes.String, genericFormURL),
			"name":        tftypes.NewValue(tftypes.String, "gen-upd"),
			"offering_id": tftypes.NewValue(tftypes.String, "gen-pro"),
			"spec_json":   tftypes.NewValue(tftypes.String, `{"size":1}`),
		}
		_, gp1 := h.planResource("demo_resource", tftypes.Value{}, genCfg1)
		_, gst1 := h.applyResource("demo_resource", tftypes.Value{}, gp1, genCfg1)
		genUID := stateString(t, gst1, "id")

		ft.resetAttempts()
		var putSeen int
		ft.setHook(func(r *http.Request, _ int, _ string) (*http.Response, error, bool) {
			if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/resources/"+genUID) {
				putSeen++
				if putSeen == 1 {
					realResp, err := ft.base.RoundTrip(r)
					if err == nil {
						_, _ = io.ReadAll(realResp.Body)
						realResp.Body.Close()
					}
					return problemHTTPResponse(500, "", ""), nil, true
				}
			}
			return nil, nil, false
		})
		genCfg2 := map[string]tftypes.Value{
			"form":        tftypes.NewValue(tftypes.String, genericFormURL),
			"name":        tftypes.NewValue(tftypes.String, "gen-upd"),
			"offering_id": tftypes.NewValue(tftypes.String, "gen-pro"),
			"spec_json":   tftypes.NewValue(tftypes.String, `{"size":2}`),
		}
		_, gp2 := h.planResource("demo_resource", gst1, genCfg2)
		ga2, gst2 := h.applyResource("demo_resource", gst1, gp2, genCfg2)
		if hasErrorDiag(ga2.Diagnostics) {
			t.Fatalf("generic update replay failed: %s", formatDiags(ga2.Diagnostics))
		}
		if stateInt64(t, gst2, "generation") != 2 {
			t.Fatalf("generic generation = %d, want 2", stateInt64(t, gst2, "generation"))
		}
		puts := ft.matching(http.MethodPut, "/resources/"+genUID)
		if len(puts) != 2 || puts[0].key == "" || puts[0].key != puts[1].key || puts[0].gen != "1" || puts[1].gen != "1" || puts[0].body != puts[1].body {
			t.Fatalf("generic PUT replay mismatch: %+v", puts)
		}
	})
}
