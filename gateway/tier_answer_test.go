package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/redis/go-redis/v9"
)

// The enqueue answers carry the tier the router picked, because a billing layer
// in front of the gateway prices a job by it and cannot know it in advance.

// noRedis answers every Redis command with success, without a connection, so a
// handler can be driven to its 202 with no Redis (and, with IP-literal URLs, no
// DNS).
type noRedis struct{}

func (noRedis) DialHook(next redis.DialHook) redis.DialHook { return next }
func (noRedis) ProcessHook(redis.ProcessHook) redis.ProcessHook {
	return func(context.Context, redis.Cmder) error { return nil }
}
func (noRedis) ProcessPipelineHook(redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(context.Context, []redis.Cmder) error { return nil }
}

func tierTestApp() *fiber.App {
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
	rdb.AddHook(noRedis{})
	cfg := Config{APIKeys: []string{"test-key-123"}, Port: "3000", AIEndpointURL: "https://ai.example.com/v1"}
	plan := Plan{Name: "pro", CanExtract: true, MaxRatePerMinute: 100, AllowedTiers: []string{"fast", "browser", "stealth"}}
	return NewApp(cfg, &QueueClient{rdb: rdb}, WithPlanLoader(&stubPlanLoader{plan: plan}))
}

func post(t *testing.T, app *fiber.App, path, body string) (int, []byte) {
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
)

func TestRESTEnqueueAnswersCarryTheTier(t *testing.T) {
	app := tierTestApp()
	for name, tc := range map[string]struct {
		path, body, want string
	}{
		"scrape, fast":     {"/v1/scrape", `{"url":"` + fastURL + `"}`, "fast"},
		"scrape, browser":  {"/v1/scrape", `{"url":"` + browserURL + `"}`, "browser"},
		"extract, fast":    {"/v1/extract", `{"url":"` + fastURL + `","extract_schema":{"type":"object"}}`, "fast"},
		"extract, browser": {"/v1/extract", `{"url":"` + browserURL + `","extract_schema":{"type":"object"}}`, "browser"},
	} {
		t.Run(name, func(t *testing.T) {
			code, out := post(t, app, tc.path, tc.body)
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
		})
	}
}

// toolResult decodes the JSON text of an MCP tool result.
func toolResult(t *testing.T, out []byte) map[string]interface{} {
	t.Helper()
	var resp struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(out, &resp); err != nil || len(resp.Result.Content) == 0 {
		t.Fatalf("not a tool result: %s (%v)", out, err)
	}
	if resp.Result.IsError {
		t.Fatalf("tool error: %s", resp.Result.Content[0].Text)
	}
	var tool map[string]interface{}
	if err := json.Unmarshal([]byte(resp.Result.Content[0].Text), &tool); err != nil {
		t.Fatalf("tool text is not JSON: %s", resp.Result.Content[0].Text)
	}
	return tool
}

func TestMCPJobAnswersCarryTheTier(t *testing.T) {
	app := tierTestApp()
	call := func(name, args string) string {
		return `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + name + `","arguments":` + args + `}}`
	}
	for name, tc := range map[string]struct {
		body, want string
	}{
		"scrape, fast":     {call("scrape", `{"url":"`+fastURL+`"}`), "fast"},
		"scrape, browser":  {call("scrape", `{"url":"`+browserURL+`"}`), "browser"},
		"extract, fast":    {call("extract", `{"url":"`+fastURL+`","extract_schema":{"type":"object"}}`), "fast"},
		"extract, browser": {call("extract", `{"url":"`+browserURL+`","extract_schema":{"type":"object"}}`), "browser"},
	} {
		t.Run(name, func(t *testing.T) {
			code, out := post(t, app, "/v1/mcp", tc.body)
			if code != http.StatusOK {
				t.Fatalf("status %d: %s", code, out)
			}
			tool := toolResult(t, out)
			if tool["job_id"] == nil || tool["tier"] != tc.want {
				t.Errorf("tool result = %v, want a job on the %s tier", tool, tc.want)
			}
		})
	}
}

// The tier is the field a billing layer reads, so it must not depend on the
// answer's other fields: it is a plain string, omitted only when unset.
func TestEnqueueResponseTierJSON(t *testing.T) {
	b, _ := json.Marshal(EnqueueResponse{Success: true, JobID: "j", Tier: "browser"})
	if !strings.Contains(string(b), `"tier":"browser"`) {
		t.Errorf("tier missing: %s", b)
	}
	b, _ = json.Marshal(EnqueueResponse{Success: true, JobID: "j"})
	if strings.Contains(string(b), "tier") {
		t.Errorf("an unset tier should be omitted: %s", b)
	}
}
