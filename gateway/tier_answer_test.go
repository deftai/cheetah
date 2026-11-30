package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v2"
)

// The scrape and extract enqueue answers carry the tier the router picked, because
// an upstream layer such as billing prices a job by it and cannot know it in
// advance: the REST 202 answers and the MCP scrape and extract tool results. The
// get_repository_content and extract_transcript tool results carry it too, but
// need a platform host (DNS) or a live transcript worker, so they are not covered
// here. Crawl answers do not carry it yet.

// tierTestApp is the gateway with a plan that allows every tier, on a queue that
// records its commands and needs no Redis.
func tierTestApp() (*fiber.App, *recorder) {
	q, rec := recordingQueue(false)
	cfg := Config{APIKeys: []string{"test-key-123"}, Port: "3000", AIEndpointURL: "https://ai.example.com/v1"}
	plan := Plan{Name: "pro", CanExtract: true, MaxRatePerMinute: 100, AllowedTiers: []string{"fast", "browser", "stealth"}}
	return NewApp(cfg, q, WithPlanLoader(&stubPlanLoader{plan: plan})), rec
}

func postJSON(t *testing.T, app *fiber.App, path, body string) (int, []byte) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", "test-key-123")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

const (
	// Public IP literals, so no DNS lookup is needed. A path under /app/ is
	// routed to the browser tier; anything else here is fast.
	fastURL    = "http://93.184.216.34/page"
	browserURL = "http://93.184.216.34/app/home"
	schemaJSON = `{"type":"object"}`
)

// wantQueuedOn checks that the job went to the stream for the tier it reports.
func wantQueuedOn(t *testing.T, rec *recorder, tier string) {
	t.Helper()
	if want := StreamForTier(Tier(tier)); len(rec.streams) != 1 || rec.streams[0] != want {
		t.Errorf("streams = %v, want one job on %s (the %s tier's stream)", rec.streams, want, tier)
	}
}

func TestRESTEnqueueAnswersCarryTheTier(t *testing.T) {
	for name, tc := range map[string]struct {
		path, body, want string
	}{
		"scrape, fast":     {"/v1/scrape", `{"url":"` + fastURL + `"}`, "fast"},
		"scrape, browser":  {"/v1/scrape", `{"url":"` + browserURL + `"}`, "browser"},
		"extract, fast":    {"/v1/extract", `{"url":"` + fastURL + `","extract_schema":` + schemaJSON + `}`, "fast"},
		"extract, browser": {"/v1/extract", `{"url":"` + browserURL + `","extract_schema":` + schemaJSON + `}`, "browser"},
	} {
		t.Run(name, func(t *testing.T) {
			app, rec := tierTestApp()
			code, out := postJSON(t, app, tc.path, tc.body)
			if code != http.StatusAccepted {
				t.Fatalf("status %d: %s", code, out)
			}
			var got EnqueueResponse
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatal(err)
			}
			if !got.Success || got.JobID == "" || got.Tier != tc.want {
				t.Errorf("answer = %+v, want a job on the %s tier", got, tc.want)
			}
			wantQueuedOn(t, rec, tc.want)
		})
	}
}

func TestMCPJobAnswersCarryTheTier(t *testing.T) {
	for name, tc := range map[string]struct {
		tool string
		args map[string]interface{}
		want string
	}{
		"scrape, fast":     {"scrape", map[string]interface{}{"url": fastURL}, "fast"},
		"scrape, browser":  {"scrape", map[string]interface{}{"url": browserURL}, "browser"},
		"extract, fast":    {"extract", map[string]interface{}{"url": fastURL, "extract_schema": json.RawMessage(schemaJSON)}, "fast"},
		"extract, browser": {"extract", map[string]interface{}{"url": browserURL, "extract_schema": json.RawMessage(schemaJSON)}, "browser"},
	} {
		t.Run(name, func(t *testing.T) {
			app, rec := tierTestApp()
			body := mcpRequest("tools/call", 1, map[string]interface{}{"name": tc.tool, "arguments": tc.args})
			resp, result := postMCP(t, app, body)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status %d: %v", resp.StatusCode, result)
			}
			text, isError := toolResultText(t, result)
			if isError {
				t.Fatalf("tool error: %s", text)
			}
			var tool map[string]interface{}
			if err := json.Unmarshal([]byte(text), &tool); err != nil {
				t.Fatalf("tool text is not JSON: %s", text)
			}
			if tool["job_id"] == nil || tool["tier"] != tc.want {
				t.Errorf("tool result = %v, want a job on the %s tier", tool, tc.want)
			}
			wantQueuedOn(t, rec, tc.want)
		})
	}
}

// tier is serialized as a plain string, and omitted only when unset.
func TestEnqueueResponseTierJSON(t *testing.T) {
	for name, tc := range map[string]struct {
		in      EnqueueResponse
		want    string
		present bool
	}{
		"set":   {EnqueueResponse{Success: true, JobID: "j", Tier: "browser"}, "browser", true},
		"unset": {EnqueueResponse{Success: true, JobID: "j"}, "", false},
	} {
		b, _ := json.Marshal(tc.in)
		var m map[string]interface{}
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		got, ok := m["tier"]
		if ok != tc.present || (ok && got != tc.want) {
			t.Errorf("%s: tier = %v (present %v), want %q (present %v): %s", name, got, ok, tc.want, tc.present, b)
		}
	}
}
