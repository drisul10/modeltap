package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"modeltap/internal/codex"
	"modeltap/internal/config"
	"modeltap/internal/fake"
)

// codexLines is the recorded app-server turn without the MCP server of the owner's codex home.
func codexLines() []string {
	return fake.Drop(fake.CodexFixture("appserver_turn"), func(m map[string]any) bool { return m["method"] == "mcpServer/startupStatus/updated" })
}

// withCodex adds a codex backend with a fake codex to the harness.
func withCodex(t *testing.T, h *harness, sc fake.Scenario, mod func(*codex.Config)) string {
	t.Helper()
	dir := t.TempDir()
	link := fake.InstallCodex(t, dir, sc)
	home, _ := os.UserHomeDir()
	if strings.HasPrefix(link, filepath.Join(home, ".local", "bin")) {
		t.Fatal("tests must not start the real codex (NFR-008.4)")
	}
	cfg := codex.Config{Path: link, Home: filepath.Join(dir, "home"), EnvAllowlist: h.cfg.EnvAllowlist, RunsDir: h.cfg.RunsDir(),
		CancelGrace: 200 * time.Millisecond, MaxLineBytes: 1 << 20, Version: Version, CanaryFile: filepath.Join(dir, "canary.json"), Log: h.srv.plog}
	if mod != nil {
		mod(&cfg)
	}
	withBackends(t, h, codex.New(cfg))
	return link
}

const codexBody = `{"model":"gpt-6-luna","max_tokens":100,"system":"Reply with OK.","messages":[{"role":"user","content":"Hi"}]}`

func codexHarness(t *testing.T, sc fake.Scenario) (*harness, string) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, func(c *config.Config) { c.CodexHome = t.TempDir() })
	return h, withCodex(t, h, sc, nil)
}

// FR-030.4: WHEN a codex run ends, THE system SHALL NOT send x-modeltap-cost-usd and SHALL log no cost.
// FR-030.8: WHEN a codex request has thinking, THE system SHALL name thinking in x-modeltap-ignored.
// FR-030.9: WHEN a non-streamed codex run ends, THE system SHALL add the headers request-id,
// x-modeltap-duration-ms, x-modeltap-queue-ms, and x-modeltap-backend-version with the version of the CLI.
func TestFR030_4_8_9_CodexHeaders(t *testing.T) {
	h, _ := codexHarness(t, fake.Scenario{Runs: []fake.Run{{Lines: codexLines()}}})
	body := `{"model":"gpt-6-luna","max_tokens":100,"thinking":{"type":"disabled"},"messages":[{"role":"user","content":"Hi"}]}`
	resp, b := h.post(body, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(b), "twenty-nine, thirty") {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	hd := resp.Header
	if hd.Get("x-modeltap-cost-usd") != "" || hd.Get("x-modeltap-claude-version") != "" {
		t.Fatalf("claude headers on codex: %v", hd)
	}
	for _, k := range []string{"request-id", "x-modeltap-duration-ms", "x-modeltap-queue-ms"} {
		if hd.Get(k) == "" {
			t.Errorf("header %s missing", k)
		}
	}
	if hd.Get("x-modeltap-backend-version") != "0.173.0" || !strings.Contains(hd.Get("x-modeltap-ignored"), "thinking") {
		t.Fatalf("headers %v", hd)
	}
	row := h.lastRow()
	if row["cost_usd"].(float64) != 0 || row["claude_version"] != "0.173.0" || row["input_tokens"].(int64) != 5741 || row["output_tokens"].(int64) != 72 {
		t.Fatalf("log row %v", row)
	}
}

// FR-030.1: a streaming client gets each codex delta as a content_block_delta event (FR-025.5: the
// shared stream path).
func TestFR030_1_CodexStream(t *testing.T) {
	h, _ := codexHarness(t, fake.Scenario{Runs: []fake.Run{{Lines: codexLines()}}})
	resp := h.open(context.Background(), strings.Replace(codexBody, `"max_tokens":100`, `"max_tokens":100,"stream":true`, 1), nil)
	evs := readSSE(t, resp.Body)
	resp.Body.Close()
	n := 0
	var text strings.Builder
	for _, e := range evs {
		if e.name == "content_block_delta" {
			n++
			text.WriteString(e.data["delta"].(map[string]any)["text"].(string))
		}
	}
	ns := names(evs)
	if resp.StatusCode != 200 || n != 68 || ns[0] != "message_start" || ns[len(ns)-1] != "message_stop" || !strings.HasPrefix(text.String(), "one, two") {
		t.Fatalf("%d deltas %d first %s", resp.StatusCode, n, ns[0])
	}
	if resp.Header.Get("x-modeltap-backend-version") != "0.173.0" {
		t.Fatalf("stream version header %q", resp.Header.Get("x-modeltap-backend-version"))
	}
	md := evs[len(evs)-2].data
	if u := md["usage"].(map[string]any); u["input_tokens"] != float64(5741) || u["output_tokens"] != float64(72) {
		t.Fatalf("message_delta usage %v", u)
	}
}

// FR-034.2: IF a codex run ends with a usage-limit error, THEN THE system SHALL return HTTP 429 with
// a retry-after header, and pause new runs of that backend until the reset time.
// FR-034.3: modeltap status shows each backend pause and its reset time.
func TestFR034_2_3_CodexPause(t *testing.T) {
	reset := time.Now().Add(time.Hour).Unix()
	lines := fake.CodexFixture("synthetic_usage_limit_turn")
	// The 5-hour window is the most used one, so its reset time is the end of the pause.
	lines[1] = strings.Replace(lines[1], `"usedPercent":0,"windowDurationMins":300,"resetsAt":1767268800`, `"usedPercent":99,"windowDurationMins":300,"resetsAt":`+itoa(reset), 1)
	h, link := codexHarness(t, fake.Scenario{Runs: []fake.Run{{Lines: lines}}})
	resp, b := h.post(codexBody, nil)
	if resp.StatusCode != 429 || resp.Header.Get("retry-after") == "" {
		t.Fatalf("%d %s %v", resp.StatusCode, b, resp.Header)
	}
	resp, _ = h.post(codexBody, nil)
	if resp.StatusCode != 429 || fake.Starts(link) != 1 {
		t.Fatalf("second request %d, codex starts %d", resp.StatusCode, fake.Starts(link))
	}
	// claude runs go on during the codex pause.
	if resp, b := h.post(simpleBody, nil); resp.StatusCode != 200 {
		t.Fatalf("claude during the codex pause: %d %s", resp.StatusCode, b)
	}
	st := h.srv.Control(ControlRequest{Cmd: "status"}).Status
	blk := st.BackendBlocks["codex"]
	if blk == nil || blk.Until.Unix() != reset || st.Block != nil {
		t.Fatalf("status blocks %+v claude %+v", st.BackendBlocks, st.Block)
	}
	if st.BackendVersions["codex"] != "0.173.0" {
		t.Fatalf("status versions %v", st.BackendVersions)
	}
}

// FR-034.1 through the server: the refusal before the turn is HTTP 429 with retry-after, and it
// does not pause the backend.
func TestFR034_1_CodexRefusalThroughServer(t *testing.T) {
	reset := time.Now().Add(30 * time.Minute).Unix()
	lines := fake.CodexFixture("synthetic_limits_reached")
	lines[1] = strings.Replace(lines[1], `"resetsAt":1767268800`, `"resetsAt":`+itoa(reset), 1)
	h, link := codexHarness(t, fake.Scenario{Runs: []fake.Run{{Lines: lines}}})
	resp, b := h.post(codexBody, nil)
	if typ, _ := errType(t, b); resp.StatusCode != 429 || typ != "rate_limit_error" || resp.Header.Get("retry-after") == "" {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	for _, r := range fake.CodexRequests(t, link, 0) {
		if r.Method == "turn/start" {
			t.Fatal("a turn started")
		}
	}
	if h.srv.Control(ControlRequest{Cmd: "status"}).Status.BackendBlocks != nil {
		t.Fatal("the refusal paused the backend")
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// codexReply is a recorded turn whose agent message is text, without deltas.
func codexReply(text string) []string {
	var out []string
	for _, l := range codexLines() {
		if strings.Contains(l, `"method":"item/agentMessage/delta"`) {
			continue
		}
		if strings.Contains(l, `"method":"item/completed"`) && strings.Contains(l, `"agentMessage"`) {
			l = fake.JSON(map[string]any{"method": "item/completed", "params": map[string]any{"threadId": "thr_fake_1", "turnId": "turn_fake_1",
				"item": map[string]any{"type": "agentMessage", "id": "item_msg_1", "text": text}}})
		}
		out = append(out, l)
	}
	return out
}

const toolsBody = `{"model":"gpt-6-luna","max_tokens":100,"messages":[{"role":"user","content":"Weather in Paris?"}],
"tools":[{"name":"get_weather","description":"Weather","input_schema":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}]}`

// FR-031.5: WHEN a codex request has tools, THE system SHALL emulate them as FR-007.1 to FR-007.9
// say, with the reply schema of FR-031.1. A call that fails its input schema runs once more (FR-007.6).
func TestFR031_5_CodexToolEmulation(t *testing.T) {
	bad := `{"type":"tool_use","text":null,"tool_calls":[{"name":"get_weather","input":"{\"town\":1}"}]}`
	good := `{"type":"tool_use","text":null,"tool_calls":[{"name":"get_weather","input":"{\"city\":\"Paris\"}"}]}`
	h, link := codexHarness(t, fake.Scenario{Runs: []fake.Run{{Lines: codexReply(bad)}, {Lines: codexReply(good)}}})
	resp, b := h.post(toolsBody, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	var msg struct {
		StopReason string           `json:"stop_reason"`
		Content    []map[string]any `json:"content"`
	}
	json.Unmarshal(b, &msg)
	if msg.StopReason != "tool_use" || len(msg.Content) != 1 || msg.Content[0]["type"] != "tool_use" || msg.Content[0]["input"].(map[string]any)["city"] != "Paris" {
		t.Fatalf("reply %s", b)
	}
	if fake.Starts(link) != 2 {
		t.Fatalf("codex starts %d, want 2 (one retry)", fake.Starts(link))
	}
	var tp map[string]any
	for _, r := range fake.CodexRequests(t, link, 0) {
		if r.Method == "turn/start" {
			json.Unmarshal(r.Params, &tp)
		}
	}
	osch, _ := json.Marshal(tp["outputSchema"])
	if !strings.Contains(string(osch), `"additionalProperties":false`) || !strings.Contains(string(osch), `"input":{"description":"JSON text of the value","type":"string"}`) {
		t.Fatalf("outputSchema %s", osch)
	}
}

// FR-031.2 through the server: a structured reply with a null optional property comes back without
// it, and a schema keyword that codex cannot follow gets HTTP 400 without a run (FR-031.3).
func TestFR031_2_3_CodexFormat(t *testing.T) {
	h, link := codexHarness(t, fake.Scenario{Runs: []fake.Run{{Lines: codexReply(`{"a":"x","b":null}`)}}})
	body := `{"model":"gpt-6-luna","max_tokens":100,"messages":[{"role":"user","content":"Hi"}],
"output_config":{"format":{"type":"json_schema","schema":{"type":"object","properties":{"a":{"type":"string"},"b":{"type":"integer"}},"required":["a"]}}}}`
	resp, b := h.post(body, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(b), `"text":"{\"a\":\"x\"}"`) {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	body = strings.Replace(body, `"b":{"type":"integer"}`, `"b":{"oneOf":[{"type":"integer"},{"type":"string"}]}`, 1)
	resp, b = h.post(body, nil)
	if typ, msg := errType(t, b); resp.StatusCode != 400 || typ != "invalid_request_error" || !strings.Contains(msg, "oneOf") || fake.Starts(link) != 1 {
		t.Fatalf("%d %s starts %d", resp.StatusCode, b, fake.Starts(link))
	}
}

// FR-032.5: THE system SHALL apply FR-008.2, FR-008.4 to FR-008.10 to codex requests: media checks
// before a run slot, URL images, and limits. A PDF without a text layer gets HTTP 400 without a run
// (FR-032.3).
func TestFR032_5_CodexMediaChecks(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, func(c *config.Config) {
		c.CodexHome = t.TempDir()
		c.Media.AllowLocalImageURLs = true // the test image server is on 127.0.0.1
	})
	link := withCodex(t, h, fake.Scenario{Runs: []fake.Run{{Lines: codexLines()}}}, nil)
	img, _ := base64.StdEncoding.DecodeString(pngData)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write(img)
	}))
	defer srv.Close()
	resp, b := h.post(`{"model":"gpt-6-luna","max_tokens":5,"messages":[{"role":"user","content":[{"type":"text","text":"What is it?"},{"type":"image","source":{"type":"url","url":"`+srv.URL+`/i.png"}}]}]}`, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("URL image: %d %s", resp.StatusCode, b)
	}
	var tp map[string]any
	for _, r := range fake.CodexRequests(t, link, 0) {
		if r.Method == "turn/start" {
			json.Unmarshal(r.Params, &tp)
		}
	}
	in, _ := json.Marshal(tp["input"])
	if !strings.Contains(string(in), `"type":"localImage"`) || !strings.Contains(string(in), "image-1.png") {
		t.Fatalf("turn input %s", in)
	}
	cases := map[string]string{
		"wrong media type": `{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"` + pngData + `"}}`,
		"PDF without text": `{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0xLjQK"}}`,
		"bad document":     `{"type":"document","source":{"type":"base64","media_type":"text/html","data":"eA=="}}`,
	}
	for name, block := range cases {
		resp, b := h.post(`{"model":"gpt-6-luna","max_tokens":5,"messages":[{"role":"user","content":[`+block+`]}]}`, nil)
		if typ, _ := errType(t, b); resp.StatusCode != 400 || typ != "invalid_request_error" {
			t.Fatalf("%s: %d %s", name, resp.StatusCode, b)
		}
	}
	if fake.Starts(link) != 1 {
		t.Fatalf("codex starts %d, want 1", fake.Starts(link))
	}
}

// FR-033.1: WHEN an agent-mode request names a codex model, THE system SHALL apply FR-011.1 and
// FR-011.8 to FR-011.13.
// FR-033.6: IF an agent-mode request on codex comes from a key that sets a budget, THEN THE system
// SHALL return HTTP 403 with type permission_error and start no run.
// FR-033.4 through the server: without a passed canary, HTTP 403.
func TestFR033_1_6_CodexAgentThroughServer(t *testing.T) {
	var canary string
	ae := newAgentHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, func(k *config.KeyConfig) { k.CodexSandbox = "read-only" },
		func(c *config.Config) { c.CodexHome = t.TempDir() })
	h := ae.harness
	link := withCodex(t, h, fake.Scenario{Runs: []fake.Run{{Lines: codexLines()}}}, func(c *codex.Config) { canary = c.CanaryFile })
	// The codex version comes from `codex --version` at start in modeltap serve.
	h.srv.backends["codex"].(*codex.Codex).SetVersion("0.173.0")
	body := `{"model":"gpt-6-luna","max_tokens":100,"system":"Be brief.","messages":[{"role":"user","content":"Count"}]}`
	resp, b := h.post(body, agentHdr(ae.allowed))
	if typ, msg := errType(t, b); resp.StatusCode != 403 || typ != "permission_error" || !strings.Contains(msg, "canary") {
		t.Fatalf("no canary: %d %s", resp.StatusCode, b)
	}
	os.WriteFile(canary, []byte(`{"codex":"0.173.0"}`), 0o600)
	resp, b = h.post(body, agentHdr(ae.allowed))
	if resp.StatusCode != 200 || !strings.Contains(string(b), "twenty-nine, thirty") {
		t.Fatalf("agent run: %d %s", resp.StatusCode, b)
	}
	if ec := fake.Echoes(t, link); len(ec) != 1 || ec[0].Cwd != mustReal(t, ae.allowed) {
		t.Fatalf("FR-011.1: cwd %+v", ec)
	}
	if row := h.lastRow(); row["mode"] != "agent" {
		t.Fatalf("log row mode %v", row["mode"])
	}
	for name, c := range map[string]struct {
		hdr    map[string]string
		body   string
		status int
	}{
		"folder outside the key folders (FR-011.11)": {agentHdr(ae.outside), body, 403},
		"tools in agent mode (FR-011.12)":            {agentHdr(ae.allowed), toolsBody, 400},
	} {
		resp, b := h.post(c.body, c.hdr)
		if resp.StatusCode != c.status {
			t.Fatalf("%s: %d %s", name, resp.StatusCode, b)
		}
	}
	h.cfg.Keys["test"] = func() config.KeyConfig { k := h.cfg.Keys["test"]; k.MaxBudgetUSD = 0.5; return k }()
	resp, b = h.post(body, agentHdr(ae.allowed))
	if typ, msg := errType(t, b); resp.StatusCode != 403 || typ != "permission_error" || !strings.Contains(msg, "max_budget_usd") {
		t.Fatalf("budget key: %d %s", resp.StatusCode, b)
	}
	if fake.Starts(link) != 1 {
		t.Fatalf("codex starts %d, want 1", fake.Starts(link))
	}
}
