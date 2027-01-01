package server

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"modeltap/internal/config"
	"modeltap/internal/fake"
)

type msgBody struct {
	ID           string           `json:"id"`
	Type         string           `json:"type"`
	Role         string           `json:"role"`
	Model        string           `json:"model"`
	Content      []map[string]any `json:"content"`
	StopReason   *string          `json:"stop_reason"`
	StopSequence *string          `json:"stop_sequence"`
	Usage        map[string]int64 `json:"usage"`
}

func decodeMsg(t *testing.T, b []byte) msgBody {
	t.Helper()
	var m msgBody
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	return m
}

func argValue(args []string, flag string) (string, bool) {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1], true
		}
	}
	return "", false
}

// FR-001.1: a non-streamed request returns HTTP 200 with the Messages fields.
func TestFR001_1_NonStreamedReply(t *testing.T) {
	h := newHarness(t, plain, nil)
	resp, b := h.post(simpleBody, nil)
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	var raw map[string]json.RawMessage
	json.Unmarshal(b, &raw)
	for _, f := range []string{"id", "type", "role", "model", "content", "stop_reason", "stop_sequence", "usage"} {
		if _, ok := raw[f]; !ok {
			t.Fatalf("no %s in %s", f, b)
		}
	}
	m := decodeMsg(t, b)
	if m.Type != "message" || m.Role != "assistant" || m.Model != "claude-haiku-5-5" || !strings.HasPrefix(m.ID, "msg_") ||
		len(m.Content) != 1 || m.Content[0]["text"] != "OK" || *m.StopReason != "end_turn" || m.StopSequence != nil {
		t.Fatalf("%s", b)
	}
}

// FR-001.2: usage has the input, output, cache creation, and cache read counts of the result event.
func TestFR001_2_UsageFromResult(t *testing.T) {
	h := newHarness(t, plain, nil)
	_, b := h.post(simpleBody, nil)
	u := decodeMsg(t, b).Usage
	if u["input_tokens"] != 2 || u["output_tokens"] != 4 || u["cache_creation_input_tokens"] != 597 || u["cache_read_input_tokens"] != 0 {
		t.Fatalf("%v", u)
	}
}

// FR-001.4: a body that is not JSON or lacks model, messages, or max_tokens gives HTTP 400 and no run.
func TestFR001_4_BadBodyRefused(t *testing.T) {
	h := newHarness(t, plain, nil)
	for _, body := range []string{`not json`, `[]`, `{"messages":[{"role":"user","content":"x"}],"max_tokens":5}`,
		`{"model":"haiku","max_tokens":5}`, `{"model":"haiku","messages":[{"role":"user","content":"x"}]}`,
		`{"model":"haiku","max_tokens":0,"messages":[{"role":"user","content":"x"}]}`, `{"model":"haiku","max_tokens":5,"messages":[]}`} {
		resp, b := h.post(body, nil)
		if typ, _ := errType(t, b); resp.StatusCode != 400 || typ != "invalid_request_error" {
			t.Fatalf("%s: %d %s", body, resp.StatusCode, b)
		}
	}
	if h.starts() != 0 {
		t.Fatal("a run started")
	}
}

// FR-001.5: a request without anthropic-version gets the same response.
func TestFR001_5_NoVersionHeader(t *testing.T) {
	h := newHarness(t, plain, nil)
	r1, b1 := h.post(simpleBody, nil)
	r2, b2 := h.post(simpleBody, map[string]string{"anthropic-version": ""})
	m1, m2 := decodeMsg(t, b1), decodeMsg(t, b2)
	if r1.StatusCode != 200 || r2.StatusCode != 200 || m1.Content[0]["text"] != m2.Content[0]["text"] || *m1.StopReason != *m2.StopReason {
		t.Fatalf("%s / %s", b1, b2)
	}
}

// FR-001.7: stop_reason and token counts come from the run events, not from the text.
func TestFR001_7_StopReasonFromRun(t *testing.T) {
	lines := fake.Edit(fake.Fixture("plain"), "result", "", func(m map[string]any) {
		m["stop_reason"] = "max_tokens"
		m["usage"].(map[string]any)["output_tokens"] = 77
	})
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Lines: lines}}}, nil)
	_, b := h.post(simpleBody, nil)
	m := decodeMsg(t, b)
	if *m.StopReason != "max_tokens" || m.Usage["output_tokens"] != 77 {
		t.Fatalf("%s", b)
	}
}

// FR-006.1, FR-006.2: the mapped model goes with --model, and the effort with --effort.
func TestFR006_1_ModelAndEffortFlags(t *testing.T) {
	h := newHarness(t, plain, func(c *config.Config) {
		c.Models = append(c.Models, config.Model{ID: "claude-test-1", ClaudeModel: "mapped-model-name", Aliases: []string{"tester"}})
	})
	h.post(`{"model":"haiku","max_tokens":5,"messages":[{"role":"user","content":"x"}]}`, nil)
	if v, _ := argValue(h.lastEcho().Args, "--model"); v != "claude-haiku-5-5" {
		t.Fatalf("--model %q", v)
	}
	_, b := h.post(`{"model":"tester","max_tokens":5,"output_config":{"effort":"high"},"messages":[{"role":"user","content":"x"}]}`, nil)
	a := h.lastEcho().Args
	if v, _ := argValue(a, "--model"); v != "mapped-model-name" {
		t.Fatalf("--model %q", v)
	}
	if v, _ := argValue(a, "--effort"); v != "high" {
		t.Fatalf("--effort %q", v)
	}
	if m := decodeMsg(t, b); m.Model != "claude-test-1" {
		t.Fatalf("model %q", m.Model)
	}
	resp, _ := h.post(`{"model":"haiku","max_tokens":5,"output_config":{"effort":"extreme"},"messages":[{"role":"user","content":"x"}]}`, nil)
	if resp.StatusCode != 400 {
		t.Fatalf("unknown effort: %d", resp.StatusCode)
	}
}

// FR-006.5, FR-006.13: max_tokens is named in x-modeltap-ignored, and no output limit variable is set.
func TestFR006_5_MaxTokensIgnored(t *testing.T) {
	h := newHarness(t, plain, nil)
	resp, _ := h.post(simpleBody, nil)
	if !strings.Contains(resp.Header.Get("x-modeltap-ignored"), "max_tokens") {
		t.Fatalf("x-modeltap-ignored %q", resp.Header.Get("x-modeltap-ignored"))
	}
	if _, ok := h.lastEcho().Env["CLAUDE_CODE_MAX_OUTPUT_TOKENS"]; ok {
		t.Fatal("FR-006.13: CLAUDE_CODE_MAX_OUTPUT_TOKENS set")
	}
}

// FR-006.13: no run gets CLAUDE_CODE_MAX_OUTPUT_TOKENS, also when the parent has it on the allowlist.
func TestFR006_13_NoOutputLimitVariable(t *testing.T) {
	t.Setenv("CLAUDE_CODE_MAX_OUTPUT_TOKENS", "100")
	h := newHarness(t, plain, nil)
	h.post(`{"model":"haiku","max_tokens":100,"messages":[{"role":"user","content":"x"}]}`, nil)
	if _, ok := h.lastEcho().Env["CLAUDE_CODE_MAX_OUTPUT_TOKENS"]; ok {
		t.Fatal("set")
	}
}

// FR-006.7: fields that modeltap does not apply are accepted and named in x-modeltap-ignored.
func TestFR006_7_IgnoredFieldsHeader(t *testing.T) {
	h := newHarness(t, plain, nil)
	resp, b := h.post(`{"model":"haiku","max_tokens":5,"temperature":0.2,"top_p":0.9,"top_k":5,"metadata":{"user_id":"u"},"service_tier":"auto",
		"messages":[{"role":"user","content":[{"type":"text","text":"x","cache_control":{"type":"ephemeral"}}]}]}`, map[string]string{"anthropic-beta": "some-beta"})
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	got := resp.Header.Get("x-modeltap-ignored")
	if got != "anthropic-beta, cache_control, max_tokens, metadata, service_tier, temperature, top_k, top_p" {
		t.Fatalf("x-modeltap-ignored %q", got)
	}
}

// FR-006.8: a model that is not on the list gives HTTP 404 with the model name and no run.
func TestFR006_8_UnknownModel(t *testing.T) {
	h := newHarness(t, plain, nil)
	resp, b := h.post(`{"model":"gpt-9","max_tokens":5,"messages":[{"role":"user","content":"x"}]}`, nil)
	typ, msg := errType(t, b)
	if resp.StatusCode != 404 || typ != "not_found_error" || !strings.Contains(msg, "gpt-9") || h.starts() != 0 {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
}

// FR-006.10: no run gets --fallback-model.
func TestFR006_10_NoFallbackModel(t *testing.T) {
	h := newHarness(t, plain, nil)
	h.post(simpleBody, nil)
	if _, ok := argValue(h.lastEcho().Args, "--fallback-model"); ok {
		t.Fatal("--fallback-model passed")
	}
}

// FR-006.11: thinking disabled sets CLAUDE_CODE_DISABLE_THINKING=1 when the config marks the model as able.
func TestFR006_11_ThinkingOff(t *testing.T) {
	h := newHarness(t, plain, func(c *config.Config) {
		c.Models = append(c.Models, config.Model{ID: "claude-haiku-4-5", ClaudeModel: "claude-haiku-4-5", ThinkingOff: true})
	})
	resp, _ := h.post(`{"model":"claude-haiku-4-5","max_tokens":5,"thinking":{"type":"disabled"},"messages":[{"role":"user","content":"x"}]}`, nil)
	if h.lastEcho().Env["CLAUDE_CODE_DISABLE_THINKING"] != "1" || strings.Contains(resp.Header.Get("x-modeltap-ignored"), "thinking") {
		t.Fatalf("env %v ignored %q", h.lastEcho().Env, resp.Header.Get("x-modeltap-ignored"))
	}
}

// FR-006.12: thinking on a model that cannot turn it off, or any other thinking type, is named in x-modeltap-ignored.
func TestFR006_12_ThinkingIgnored(t *testing.T) {
	h := newHarness(t, plain, nil)
	for _, th := range []string{`{"type":"disabled"}`, `{"type":"enabled","budget_tokens":2000}`, `{"type":"adaptive"}`} {
		resp, _ := h.post(`{"model":"haiku","max_tokens":5,"thinking":`+th+`,"messages":[{"role":"user","content":"x"}]}`, nil)
		if !strings.Contains(resp.Header.Get("x-modeltap-ignored"), "thinking") {
			t.Fatalf("%s: %q", th, resp.Header.Get("x-modeltap-ignored"))
		}
		if _, ok := h.lastEcho().Env["CLAUDE_CODE_DISABLE_THINKING"]; ok {
			t.Fatalf("%s: variable set", th)
		}
	}
}

// FR-004.6: a request without system gets the default system prompt from the config.
func TestFR004_6_DefaultSystemPromptUsed(t *testing.T) {
	h := newHarness(t, plain, func(c *config.Config) { c.DefaultSystemPrompt = "Default prompt from config." })
	h.post(`{"model":"haiku","max_tokens":5,"messages":[{"role":"user","content":"x"}]}`, nil)
	ec := h.lastEcho()
	p, _ := argValue(ec.Args, "--system-prompt-file")
	if ec.FileText[p] != "Default prompt from config." {
		t.Fatalf("%q", ec.FileText[p])
	}
}

// FR-003.10: no modeltap key is in the environment, the arguments, or the input of a run.
func TestFR003_10_NoKeyInRun(t *testing.T) {
	h := newHarness(t, plain, nil)
	h.post(simpleBody, map[string]string{"x-api-key": "", "Authorization": "Bearer " + h.key})
	h.post(simpleBody, nil)
	ec := h.lastEcho()
	all := strings.Join(ec.Args, " ") + ec.Stdin
	for k, v := range ec.Env {
		all += k + "=" + v
	}
	for _, v := range ec.FileText {
		all += v
	}
	if strings.Contains(all, h.key) || strings.Contains(all, strings.TrimPrefix(h.key, "mt-")) {
		t.Fatal("the key reached the run")
	}
}

// FR-004.7, FR-003.7: a failed init check stops the run with HTTP 500 api_error and the item name.
func TestFR004_7_InitCheckFailsRequest(t *testing.T) {
	lines := fake.Edit(fake.Fixture("plain"), "system", "init", func(m map[string]any) { m["tools"] = []string{"Bash"} })
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Lines: lines}}}, nil)
	resp, b := h.post(simpleBody, nil)
	typ, msg := errType(t, b)
	if resp.StatusCode != 500 || typ != "api_error" || !strings.Contains(msg, "Bash") || resp.Header.Get("x-should-retry") != "false" {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	lines = fake.Edit(fake.Fixture("plain"), "system", "init", func(m map[string]any) { m["apiKeySource"] = "ANTHROPIC_API_KEY" })
	h = newHarness(t, fake.Scenario{Runs: []fake.Run{{Lines: lines}}}, nil)
	resp, b = h.post(simpleBody, nil)
	if _, msg := errType(t, b); resp.StatusCode != 500 || !strings.Contains(msg, "ANTHROPIC_API_KEY") {
		t.Fatalf("FR-003.7: %d %s", resp.StatusCode, b)
	}
	// Without an init event, nothing was checked, so no output reaches the client. This is so for a stream, and for a
	// result alone.
	noInit := fake.Edit(fake.Fixture("plain"), "system", "init", func(m map[string]any) { m["subtype"] = "other" })
	for _, lines := range [][]string{noInit, noInit[len(noInit)-1:]} {
		for _, body := range []string{simpleBody, strings.Replace(simpleBody, "{", `{"stream":true,`, 1)} {
			h = newHarness(t, fake.Scenario{Runs: []fake.Run{{Lines: lines}}}, nil)
			if resp, b = h.post(body, nil); resp.StatusCode != 500 || strings.Contains(string(b), `"text"`) {
				t.Fatalf("no init event: %d %s", resp.StatusCode, b)
			}
		}
	}
}

// FR-012.1: api_retry events keep the request open and start no second run.
func TestFR012_1_RetryEventsKeepRequest(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "synthetic_api_retry", LineDelayMS: 20}}}, nil)
	resp, b := h.post(simpleBody, nil)
	if resp.StatusCode != 200 || decodeMsg(t, b).Content[0]["text"] != "OK" || h.starts() != 1 {
		t.Fatalf("%d %s starts %d", resp.StatusCode, b, h.starts())
	}
}

func resetIn(lines []string, d time.Duration) []string {
	at := time.Now().Add(d).Unix()
	return fake.Edit(lines, "rate_limit_event", "", func(m map[string]any) { m["rate_limit_info"].(map[string]any)["resetsAt"] = at })
}

// FR-012.3: a plan-limit stop gives HTTP 429 with retry-after from resetsAt.
func TestFR012_3_PlanLimit429(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Lines: resetIn(fake.Fixture("synthetic_plan_limit"), 120*time.Second)}}}, nil)
	resp, b := h.post(simpleBody, nil)
	typ, _ := errType(t, b)
	ra, _ := strconv.Atoi(resp.Header.Get("retry-after"))
	if resp.StatusCode != 429 || typ != "rate_limit_error" || ra < 115 || ra > 121 {
		t.Fatalf("%d %s retry-after %q", resp.StatusCode, b, resp.Header.Get("retry-after"))
	}
	// A reset time in the past still gives a retry-after of at least 1 second.
	h = newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "synthetic_plan_limit"}}}, nil)
	resp, _ = h.post(simpleBody, nil)
	if ra, _ := strconv.Atoi(resp.Header.Get("retry-after")); resp.StatusCode != 429 || ra < 1 {
		t.Fatalf("%d retry-after %q", resp.StatusCode, resp.Header.Get("retry-after"))
	}
	// allowed_warning is not a plan-limit stop: an error result then gives HTTP 500.
	warn := fake.Edit(fake.Fixture("output_limit"), "rate_limit_event", "", func(m map[string]any) {
		m["rate_limit_info"].(map[string]any)["status"] = "allowed_warning"
		m["rate_limit_info"].(map[string]any)["utilization"] = 0.97
	})
	h = newHarness(t, fake.Scenario{Runs: []fake.Run{{Lines: warn}}}, nil)
	if resp, b := h.post(simpleBody, nil); resp.StatusCode != 500 {
		t.Fatalf("allowed_warning: %d %s", resp.StatusCode, b)
	}
}

// FR-012.4: an overloaded run gives HTTP 529 with type overloaded_error.
func TestFR012_4_Overloaded529(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "synthetic_overloaded"}}}, nil)
	resp, b := h.post(simpleBody, nil)
	if typ, _ := errType(t, b); resp.StatusCode != 529 || typ != "overloaded_error" || h.starts() != 1 {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
}

// FR-012.5: a login failure gives HTTP 500 that tells the owner to log in again with the profile.
func TestFR012_5_LoginFailure(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "synthetic_login_error"}}}, nil)
	resp, b := h.post(simpleBody, nil)
	typ, msg := errType(t, b)
	if resp.StatusCode != 500 || typ != "api_error" || !strings.Contains(msg, h.cfg.Profile) || !strings.Contains(msg, "Log in again") || resp.Header.Get("x-should-retry") != "false" {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
}

// FR-012.6, FR-012.10: a process that exits without a result gives HTTP 500. The error output goes
// to the process log and not to the client, and no command line or environment value either.
func TestFR012_6_NoResultEvent(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", StopAfter: 5, ExitCode: 1, Stderr: "SECRET-STDERR-TEXT\n"}}}, nil)
	resp, b := h.post(simpleBody, nil)
	typ, _ := errType(t, b)
	if resp.StatusCode != 500 || typ != "api_error" {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	for _, leak := range []string{"SECRET-STDERR-TEXT", h.link, "--safe-mode", "CLAUDE_CONFIG_DIR", h.cfg.Profile} {
		if strings.Contains(string(b), leak) {
			t.Fatalf("FR-012.10: body has %q", leak)
		}
	}
	if !strings.Contains(h.plog.String(), "SECRET-STDERR-TEXT") {
		t.Fatal("FR-012.6: error output not in the process log")
	}
}

// FR-012.10: client error messages never carry process output, the command line, or environment values.
func TestFR012_10_NoProcessDetailsInErrors(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", StopAfter: 2, Hang: true, Stderr: "STDERR-LEAK"}}}, func(c *config.Config) {
		c.Limits.IdleTimeout = config.D(300 * time.Millisecond)
	})
	_, b := h.post(simpleBody, nil)
	for _, leak := range []string{"STDERR-LEAK", h.link, "--setting-sources", "HOME="} {
		if strings.Contains(string(b), leak) {
			t.Fatalf("body has %q: %s", leak, b)
		}
	}
}

// FR-012.11: a result with is_error true and subtype success gives HTTP 500 with the result text.
func TestFR012_11_IsErrorResult(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "output_limit"}}}, nil)
	resp, b := h.post(simpleBody, nil)
	typ, msg := errType(t, b)
	if resp.StatusCode != 500 || typ != "api_error" || !strings.Contains(msg, "output token maximum") {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
}

// FR-013.3: a run past the time limit gives HTTP 504 timeout_error with the limit.
func TestFR013_3_RunTimeLimit504(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", LineDelayMS: 200}}}, func(c *config.Config) {
		c.Limits.RunTimeout = config.D(1500 * time.Millisecond)
	})
	resp, b := h.post(simpleBody, nil)
	typ, msg := errType(t, b)
	if resp.StatusCode != 504 || typ != "timeout_error" || !strings.Contains(msg, "1.5s") || resp.Header.Get("x-should-retry") != "false" {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
}

// FR-013.6: a run with no output for the idle time gives HTTP 504 timeout_error.
func TestFR013_6_Idle504(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", StopAfter: 2, Hang: true}}}, func(c *config.Config) {
		c.Limits.IdleTimeout = config.D(1500 * time.Millisecond)
	})
	resp, b := h.post(simpleBody, nil)
	if typ, _ := errType(t, b); resp.StatusCode != 504 || typ != "timeout_error" || resp.Header.Get("x-should-retry") != "false" {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
}

// FR-016.1: GET /v1/models returns the model list in the Anthropic list format.
func TestFR016_1_ListModels(t *testing.T) {
	h := newHarness(t, plain, nil)
	_, b := h.req("GET", "/v1/models", "", nil)
	var l struct {
		Data    []map[string]any `json:"data"`
		HasMore bool             `json:"has_more"`
		FirstID string           `json:"first_id"`
		LastID  string           `json:"last_id"`
	}
	json.Unmarshal(b, &l)
	if len(l.Data) != 3 || l.HasMore || l.FirstID != "claude-opus-5-5" || l.LastID != "claude-haiku-5-5" || l.Data[0]["type"] != "model" || l.Data[0]["display_name"] != "Claude Opus 5.5" {
		t.Fatalf("%s", b)
	}
}

// FR-016.2: GET /v1/models/<id> returns the model object, also for an alias.
func TestFR016_2_GetModel(t *testing.T) {
	h := newHarness(t, plain, nil)
	for _, id := range []string{"claude-sonnet-5-5", "sonnet"} {
		resp, b := h.req("GET", "/v1/models/"+id, "", nil)
		var m map[string]any
		json.Unmarshal(b, &m)
		if resp.StatusCode != 200 || m["id"] != "claude-sonnet-5-5" || m["type"] != "model" || m["created_at"] == nil {
			t.Fatalf("%s: %d %s", id, resp.StatusCode, b)
		}
	}
}

// FR-016.3: an unknown model ID gives HTTP 404 not_found_error.
func TestFR016_3_UnknownModelID(t *testing.T) {
	h := newHarness(t, plain, nil)
	resp, b := h.req("GET", "/v1/models/claude-2", "", nil)
	if typ, _ := errType(t, b); resp.StatusCode != 404 || typ != "not_found_error" {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
}

// FR-015.1: each request writes one log row with its fields.
func TestFR015_1_RowPerRequest(t *testing.T) {
	h := newHarness(t, plain, nil)
	h.post(simpleBody, nil)
	r := h.lastRow()
	if r["key_name"] != "test" || r["mode"] != "pure" || r["model"] != "claude-haiku-5-5" || r["status"] != int64(200) ||
		r["stop_reason"] != "end_turn" || r["message_count"] != int64(1) || r["input_tokens"] != int64(2) ||
		r["cache_creation_tokens"] != int64(597) || r["exit_code"] != int64(0) || r["claude_version"] != "2.1.336" || r["request_body"] != "" {
		t.Fatalf("%v", r)
	}
	h.post(`{"model":"haiku","max_tokens":5,"messages":[{"role":"user","content":"x"}]}`, nil)
	if r := h.lastRow(); r["model"] != "claude-haiku-5-5" {
		t.Fatalf("alias logged as %v", r["model"])
	}
	h.post(`{"model":"nope","max_tokens":5,"messages":[{"role":"user","content":"x"}]}`, nil)
	if r := h.lastRow(); r["status"] != int64(404) || r["error_type"] != "not_found_error" {
		t.Fatalf("%v", r)
	}
}

// FR-015.2: with content logging on for the key, the row also has the request body and the reply.
func TestFR015_2_ContentLoggingPerKey(t *testing.T) {
	h := newHarness(t, plain, func(c *config.Config) {
		c.Keys = map[string]config.KeyConfig{"test": {LogContent: true, PermissionMode: "dontAsk"}}
	})
	h.post(simpleBody, nil)
	r := h.lastRow()
	if !strings.Contains(r["request_body"].(string), "Reply with OK.") || !strings.Contains(r["reply_body"].(string), `"text":"OK"`) {
		t.Fatalf("%v", r)
	}
}

// FR-015.5: the process log has no key, prompt text, or reply text.
func TestFR015_5_ProcessLogHasNoContent(t *testing.T) {
	reply := fake.Edit(fake.Fixture("plain"), "result", "", func(m map[string]any) { m["result"] = "REPLY-MARKER-7" })
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Lines: reply}}}, nil)
	h.post(`{"model":"haiku","max_tokens":5,"system":"SYSTEM-MARKER-3","messages":[{"role":"user","content":"PROMPT-MARKER-5"}]}`, nil)
	h.post(`{"model":"haiku","max_tokens":5,"stream":true,"messages":[{"role":"user","content":"PROMPT-MARKER-5"}]}`, nil)
	log := h.plog.String()
	if !strings.Contains(log, `"msg":"request"`) {
		t.Fatal("no request line in the process log")
	}
	for _, s := range []string{h.key, strings.TrimPrefix(h.key, "mt-"), "SYSTEM-MARKER-3", "PROMPT-MARKER-5", "REPLY-MARKER-7", `"OK"`} {
		if strings.Contains(log, s) {
			t.Fatalf("process log has %q", s)
		}
	}
}

// FR-015.6: when the SQLite file cannot be written, the request still gets its reply.
func TestFR015_6_LogFailureDoesNotFailRequest(t *testing.T) {
	h := newHarness(t, plain, nil)
	h.db.Exec(`DROP TABLE requests`)
	resp, b := h.post(simpleBody, nil)
	if resp.StatusCode != 200 || !strings.Contains(h.plog.String(), "request log write failed") {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
}

// FR-020.1, FR-020.2: a non-streamed reply has request-id, cost (total_cost_usd), duration, queue time, and version headers.
func TestFR020_1_ResponseHeaders(t *testing.T) {
	h := newHarness(t, plain, nil)
	resp, _ := h.post(simpleBody, nil)
	for _, k := range []string{"request-id", "x-modeltap-cost-usd", "x-modeltap-duration-ms", "x-modeltap-queue-ms", "x-modeltap-claude-version"} {
		if resp.Header.Get(k) == "" {
			t.Fatalf("no %s", k)
		}
	}
	if resp.Header.Get("x-modeltap-cost-usd") != "0.000122" || resp.Header.Get("x-modeltap-claude-version") != "2.1.336" || !strings.HasPrefix(resp.Header.Get("request-id"), "req_") {
		t.Fatalf("%v", resp.Header)
	}
	if d, err := strconv.Atoi(resp.Header.Get("x-modeltap-duration-ms")); err != nil || d < 0 {
		t.Fatal(err)
	}
}

// FR-020.2: x-modeltap-cost-usd is the total_cost_usd of the result event.
func TestFR020_2_CostFromResult(t *testing.T) {
	lines := fake.Edit(fake.Fixture("plain"), "result", "", func(m map[string]any) { m["total_cost_usd"] = 0.012345 })
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Lines: lines}}}, nil)
	resp, _ := h.post(simpleBody, nil)
	if got := resp.Header.Get("x-modeltap-cost-usd"); got != fmt.Sprintf("%.6f", 0.012345) {
		t.Fatal(got)
	}
}
