package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
	"time"
)

const testProxySecret = "proxy-secret-proxy-secret-proxy-secret"

var testOwner = strings.Repeat("ab", 32)

// testExtractBody is the body trustedExtractRequest sends and signs.
const testExtractBody = `{"url": "https://example.com"}`

func trustedExtractRequest(t *testing.T, secret string, plan Plan, mutate func(*http.Request)) *http.Request {
	t.Helper()
	raw, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	planB64 := base64.StdEncoding.EncodeToString(raw)
	ts := strconv.FormatInt(time.Now().Unix(), 10)

	// No extract_schema: a request that passes the can_extract gate is
	// rejected with 400 afterwards, so 403 vs 400 distinguishes the plans.
	body := bytes.NewBufferString(testExtractBody)
	req := httptest.NewRequest(http.MethodPost, "/v1/extract", body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(headerProxyOwner, testOwner)
	req.Header.Set(headerProxyPlan, planB64)
	req.Header.Set(headerProxyTimestamp, ts)
	req.Header.Set(headerProxySignature, SignProxyPlan(secret, testOwner, planB64, ts, http.MethodPost, "/v1/extract", []byte(testExtractBody)))
	if mutate != nil {
		mutate(req)
	}
	return req
}

func trustedProxyApp(secret string) *fiber.App {
	cfg := Config{
		RedisURL:      "localhost:6379",
		Port:          "3000",
		AIEndpointURL: "https://ai.example.com/v1",
		ProxySecret:   secret,
	}
	return NewApp(cfg, NewQueueClient(cfg.RedisURL))
}

func TestTrustedProxyPlanAppliesPlan(t *testing.T) {
	app := trustedProxyApp(testProxySecret)
	pro := Plan{Name: "pro", CanExtract: true, MaxRatePerMinute: 100}

	resp, err := app.Test(trustedExtractRequest(t, testProxySecret, pro, nil))
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 (past can_extract gate), got %d", resp.StatusCode)
	}
}

func TestTrustedProxyPlanRejectsBadInput(t *testing.T) {
	app := trustedProxyApp(testProxySecret)
	pro := Plan{Name: "pro", CanExtract: true, MaxRatePerMinute: 100}

	cases := map[string]func(*http.Request){
		"bad signature": func(r *http.Request) { r.Header.Set(headerProxySignature, strings.Repeat("0", 64)) },
		"tampered plan": func(r *http.Request) {
			forged, _ := json.Marshal(Plan{Name: "scale", CanExtract: true, MaxRatePerMinute: 9999})
			r.Header.Set(headerProxyPlan, base64.StdEncoding.EncodeToString(forged))
		},
		"stale timestamp": func(r *http.Request) {
			ts := strconv.FormatInt(time.Now().Add(-5*time.Minute).Unix(), 10)
			planB64 := r.Header.Get(headerProxyPlan)
			r.Header.Set(headerProxyTimestamp, ts)
			r.Header.Set(headerProxySignature, SignProxyPlan(testProxySecret, testOwner, planB64, ts, http.MethodPost, "/v1/extract", []byte(testExtractBody)))
		},
		"replayed on another URI": func(r *http.Request) {
			r.URL.RawQuery = "x=1"
			r.RequestURI = "/v1/extract?x=1"
		},
		"replayed with another body": func(r *http.Request) {
			// Same signed headers, same method and URI, different body: the
			// signature must bind the body so a captured header set cannot
			// carry a request the proxy never billed.
			const swapped = `{"url": "https://evil.example"}`
			r.Body = io.NopCloser(strings.NewReader(swapped))
			r.ContentLength = int64(len(swapped))
		},
		"body stripped": func(r *http.Request) {
			r.Body = http.NoBody
			r.ContentLength = 0
		},
		"uppercase owner": func(r *http.Request) {
			up := strings.ToUpper(testOwner)
			planB64 := r.Header.Get(headerProxyPlan)
			ts := r.Header.Get(headerProxyTimestamp)
			r.Header.Set(headerProxyOwner, up)
			r.Header.Set(headerProxySignature, SignProxyPlan(testProxySecret, up, planB64, ts, http.MethodPost, "/v1/extract", []byte(testExtractBody)))
		},
		"missing signature": func(r *http.Request) { r.Header.Del(headerProxySignature) },
		"non-hash owner": func(r *http.Request) {
			planB64 := r.Header.Get(headerProxyPlan)
			ts := r.Header.Get(headerProxyTimestamp)
			r.Header.Set(headerProxyOwner, "anonymous")
			r.Header.Set(headerProxySignature, SignProxyPlan(testProxySecret, "anonymous", planB64, ts, http.MethodPost, "/v1/extract", []byte(testExtractBody)))
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			resp, err := app.Test(trustedExtractRequest(t, testProxySecret, pro, mutate))
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("expected 403 (fell back to free plan), got %d", resp.StatusCode)
			}
		})
	}
}

func TestTrustedProxyPlanIgnoredWithoutSecret(t *testing.T) {
	app := trustedProxyApp("")
	pro := Plan{Name: "pro", CanExtract: true, MaxRatePerMinute: 100}

	// Signed with a secret the engine does not have configured.
	resp, err := app.Test(trustedExtractRequest(t, testProxySecret, pro, nil))
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 when engine has no proxy secret, got %d", resp.StatusCode)
	}
}

func TestSignProxyPlanGoldenVector(t *testing.T) {
	// Same vector as cheetah-cloud billing/proxysign_test.go: a mismatch means
	// the two repos' signing has drifted apart.
	got := SignProxyPlan("s", "o", "p", "1", "POST", "/v1/scrape?x=1", []byte(`{"a":1}`))
	const want = "f85eeab77ff33c529714f1e792f4b5b6990dab2d187465a98d72e6bffc0c5a93"
	if got != want {
		t.Fatalf("golden vector = %s", got)
	}

	// A GET has no body: the empty body is hashed like any other, so the
	// signed string has the same shape for every request.
	gotEmpty := SignProxyPlan("s", "o", "p", "1", "GET", "/v1/crawl/abc", nil)
	const wantEmpty = "5e28fae11d8723dade15a96fbf31717a9dec26fd919a77f6d60c887e5aaad776"
	if gotEmpty != wantEmpty {
		t.Fatalf("empty-body golden vector = %s", gotEmpty)
	}
	if gotEmpty != SignProxyPlan("s", "o", "p", "1", "GET", "/v1/crawl/abc", []byte{}) {
		t.Fatal("nil and empty body must sign identically")
	}
}

func TestIgnoreProxyPlanLogIsRateLimited(t *testing.T) {
	resetProxyRejects()
	app := trustedProxyApp(testProxySecret)
	pro := Plan{Name: "pro", CanExtract: true, MaxRatePerMinute: 100}

	for i := 0; i < 5; i++ {
		resp, err := app.Test(trustedExtractRequest(t, testProxySecret, pro, func(r *http.Request) {
			r.Header.Set(headerProxySignature, strings.Repeat("0", 64))
		}))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	if got := proxyRejects[rejectBadSignature].suppressed.Load(); got != 4 {
		t.Fatalf("expected 4 suppressed log lines after the first, got %d", got)
	}
}

func resetProxyRejects() {
	for i := range proxyRejects {
		proxyRejects[i].lastLog.Store(0)
		proxyRejects[i].suppressed.Store(0)
	}
}

func TestIgnoreProxyPlanBucketsArePerReason(t *testing.T) {
	resetProxyRejects()
	app := trustedProxyApp(testProxySecret)
	pro := Plan{Name: "pro", CanExtract: true, MaxRatePerMinute: 100}
	send := func(mutate func(*http.Request)) {
		resp, err := app.Test(trustedExtractRequest(t, testProxySecret, pro, mutate))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}

	// Flood bad signatures, then a single stale timestamp (validly signed).
	for i := 0; i < 5; i++ {
		send(func(r *http.Request) { r.Header.Set(headerProxySignature, strings.Repeat("0", 64)) })
	}
	send(func(r *http.Request) {
		ts := strconv.FormatInt(time.Now().Add(-time.Hour).Unix(), 10)
		r.Header.Set(headerProxyTimestamp, ts)
		r.Header.Set(headerProxySignature, SignProxyPlan(testProxySecret, testOwner,
			r.Header.Get(headerProxyPlan), ts, http.MethodPost, "/v1/extract", []byte(testExtractBody)))
	})

	if got := proxyRejects[rejectBadSignature].suppressed.Load(); got != 4 {
		t.Errorf("bad_signature suppressed = %d, want 4", got)
	}
	if got := proxyRejects[rejectStaleTimestamp].suppressed.Load(); got != 0 {
		t.Errorf("stale_timestamp was suppressed (%d): a bad_signature flood masked it", got)
	}
	if proxyRejects[rejectStaleTimestamp].lastLog.Load() == 0 {
		t.Error("stale_timestamp was never logged")
	}
}
