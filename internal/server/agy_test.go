package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"modeltap/internal/agy"
	"modeltap/internal/config"
	"modeltap/internal/fake"
)

// withAgy adds an agy backend with a fake agy to the harness. The agy version comes from
// `agy --version` at start in modeltap serve.
func withAgy(t *testing.T, h *harness, sc fake.Scenario, mod func(*agy.Config)) (string, *agy.Agy) {
	t.Helper()
	dir := t.TempDir()
	link := fake.InstallAgy(t, dir, sc)
	home, _ := os.UserHomeDir()
	if strings.HasPrefix(link, filepath.Join(home, ".local", "bin")) {
		t.Fatal("tests must not start the real agy (NFR-008.4)")
	}
	agyHome := filepath.Join(dir, "home")
	os.MkdirAll(agyHome, 0o700)
	cfg := agy.Config{Path: link, Home: agyHome, EnvAllowlist: h.cfg.EnvAllowlist, RunsDir: filepath.Join(dir, "runs"), HookCommand: "/opt/modeltap/bin/modeltap",
		CancelGrace: 200 * time.Millisecond, MaxLineBytes: 1 << 20, CanaryFile: filepath.Join(dir, "canary.json"), Log: h.srv.plog}
	if mod != nil {
		mod(&cfg)
	}
	ag := agy.New(cfg)
	ag.SetVersion("1.5.25")
	withBackends(t, h, ag)
	t.Cleanup(func() { ag.Drain(5 * time.Second) })
	return link, ag
}

const agyBody = `{"model":"gemini-4-neon-low","max_tokens":100,"system":"Reply with OK.","messages":[{"role":"user","content":"Hi"}]}`

func agyHarness(t *testing.T, sc fake.Scenario) (*harness, string) {
	fake.NotOnWindows(t, fake.NoAgy)
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, func(c *config.Config) { c.AgyHome = t.TempDir() })
	link, _ := withAgy(t, h, sc, nil)
	return h, link
}

// noTools drops the tool steps of an agy fixture, whose recorded paths are not in the test run folder.
func noTools(lines []string) []string {
	return fake.Drop(lines, func(m map[string]any) bool {
		su, _ := m["step_update"].(map[string]any)
		return su != nil && su["step_type"] == "tool" && su["state"] != "ERROR"
	})
}

func (h *harness) lastDenied() string {
	h.t.Helper()
	h.lastRow() // waits for the row
	var d string
	if err := h.db.QueryRow(`SELECT denied FROM requests ORDER BY time DESC LIMIT 1`).Scan(&d); err != nil {
		h.t.Fatal(err)
	}
	return d
}

// FR-030.4: WHEN an agy run ends, THE system SHALL NOT send x-modeltap-cost-usd and SHALL log no cost.
// FR-030.8: WHEN an agy request has thinking, THE system SHALL name thinking in x-modeltap-ignored.
// FR-030.9: WHEN a non-streamed agy run ends, THE system SHALL add the headers request-id,
// x-modeltap-duration-ms, x-modeltap-queue-ms, and x-modeltap-backend-version with the version of the CLI.
// FR-030.3 through the server: the usage of the reply and the log row.
func TestFR030_4_8_9_AgyHeaders(t *testing.T) {
	h, _ := agyHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}})
	body := `{"model":"gemini-4-neon-low","max_tokens":100,"thinking":{"type":"enabled","budget_tokens":2000},"messages":[{"role":"user","content":"Hi"}]}`
	resp, b := h.post(body, nil)
	var msg struct {
		Content []map[string]any `json:"content"`
		Usage   map[string]int64 `json:"usage"`
	}
	json.Unmarshal(b, &msg)
	if resp.StatusCode != 200 || len(msg.Content) != 1 || msg.Content[0]["text"] != "OK\n" {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	if u := msg.Usage; u["input_tokens"] != 14531 || u["output_tokens"] != 20 || u["cache_read_input_tokens"] != 0 {
		t.Fatalf("usage %v", u)
	}
	hd := resp.Header
	if hd.Get("x-modeltap-cost-usd") != "" || hd.Get("x-modeltap-claude-version") != "" || hd.Get("x-modeltap-denied") != "" {
		t.Fatalf("headers on agy: %v", hd)
	}
	for _, k := range []string{"request-id", "x-modeltap-duration-ms", "x-modeltap-queue-ms"} {
		if hd.Get(k) == "" {
			t.Errorf("header %s missing", k)
		}
	}
	if hd.Get("x-modeltap-backend-version") != "1.5.25" || !strings.Contains(hd.Get("x-modeltap-ignored"), "thinking") {
		t.Fatalf("headers %v", hd)
	}
	row := h.lastRow()
	if row["cost_usd"].(float64) != 0 || row["claude_version"] != "1.5.25" || row["input_tokens"].(int64) != 14531 || row["output_tokens"].(int64) != 20 || h.lastBackend() != "agy" {
		t.Fatalf("log row %v", row)
	}
}

// FR-030.1 through the server: a streaming client gets each agy text delta as a content_block_delta
// event, in order.
func TestFR030_1_AgyStream(t *testing.T) {
	h, _ := agyHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "hook_deny"}}})
	resp := h.open(context.Background(), strings.Replace(agyBody, `"max_tokens":100`, `"max_tokens":100,"stream":true`, 1), nil)
	evs := readSSE(t, resp.Body)
	resp.Body.Close()
	var got []string
	for _, e := range evs {
		if e.name == "content_block_delta" {
			got = append(got, e.data["delta"].(map[string]any)["text"].(string))
		}
	}
	want := []string{"I could not ", "read [notes.txt](file://", "/tmp/modeltap-test", "/", "modeltap-runs/a05/notes.txt). I rece",
		"ived the following error:\n\n`Encountered error in tool execution: tool call denied by pre-tool hook: modeltap pure mode allows no tools`\n"}
	ns := names(evs)
	if resp.StatusCode != 200 || !slices.Equal(got, want) || ns[0] != "message_start" || ns[len(ns)-1] != "message_stop" {
		t.Fatalf("%d deltas %q events %q", resp.StatusCode, got, ns)
	}
	if resp.Header.Get("x-modeltap-backend-version") != "1.5.25" {
		t.Fatalf("stream version header %q", resp.Header.Get("x-modeltap-backend-version"))
	}
	if u := evs[len(evs)-2].data["usage"].(map[string]any); u["input_tokens"] != float64(8570) || u["output_tokens"] != float64(233) || u["cache_read_input_tokens"] != float64(20681) {
		t.Fatalf("message_delta usage %v", u)
	}
	if h.lastDenied() != "read_file" {
		t.Fatalf("log row denied %q", h.lastDenied())
	}
}

// FR-030.7: WHEN an agy run ends with denied actions, THE system SHALL return the reply as the run
// produced it, also when it is empty, and name the denied actions in the response header
// x-modeltap-denied and in the log row. The live agent canary replied with an empty text.
func TestFR030_7_AgyDeniedHeader(t *testing.T) {
	h, _ := agyHarness(t, fake.Scenario{Runs: []fake.Run{{Lines: noTools(fake.AgyFixture("agent"))}}})
	resp, b := h.post(agyBody, nil)
	var msg struct {
		Content    []map[string]any `json:"content"`
		StopReason string           `json:"stop_reason"`
	}
	json.Unmarshal(b, &msg)
	if resp.StatusCode != 200 || len(msg.Content) != 0 || msg.StopReason != "end_turn" {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	if resp.Header.Get("x-modeltap-denied") != "read_file" || h.lastDenied() != "read_file" {
		t.Fatalf("header %q row %q", resp.Header.Get("x-modeltap-denied"), h.lastDenied())
	}
}

// FR-030.6 through the server: an agy result with the status ERROR gives HTTP 500 api_error with the
// error text. FR-028.7: a sign-in request gives HTTP 500 that tells the owner to sign in.
func TestFR030_6_FR028_7_AgyErrors(t *testing.T) {
	h, link := agyHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "bad_model"}, {Fixture: "synthetic_login_error"}}})
	resp, b := h.post(agyBody, nil)
	if typ, msg := errType(t, b); resp.StatusCode != 500 || typ != "api_error" || !strings.Contains(msg, "invalid model selection") {
		t.Fatalf("bad model: %d %s", resp.StatusCode, b)
	}
	resp, b = h.post(agyBody, nil)
	if typ, msg := errType(t, b); resp.StatusCode != 500 || typ != "api_error" || !strings.Contains(strings.ToLower(msg), "sign in") || resp.Header.Get("x-should-retry") != "false" {
		t.Fatalf("sign-in: %d %s %v", resp.StatusCode, b, resp.Header)
	}
	if fake.Starts(link) != 2 {
		t.Fatalf("agy starts %d", fake.Starts(link))
	}
}

// FR-034.2: IF an agy run ends with a usage-limit error, THEN THE system SHALL return HTTP 429 with
// type rate_limit_error and a retry-after header, and pause new runs of that backend until the reset
// time. FR-034.3: modeltap status shows each backend pause and its reset time.
func TestFR034_2_3_AgyPause(t *testing.T) {
	h, link := agyHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "synthetic_usage_limit"}}})
	start := time.Now()
	resp, b := h.post(agyBody, nil)
	if typ, _ := errType(t, b); resp.StatusCode != 429 || typ != "rate_limit_error" || resp.Header.Get("retry-after") == "" {
		t.Fatalf("%d %s %v", resp.StatusCode, b, resp.Header)
	}
	resp, _ = h.post(agyBody, nil)
	if resp.StatusCode != 429 || fake.Starts(link) != 1 {
		t.Fatalf("second request %d, agy starts %d", resp.StatusCode, fake.Starts(link))
	}
	if resp, b := h.post(simpleBody, nil); resp.StatusCode != 200 {
		t.Fatalf("claude during the agy pause: %d %s", resp.StatusCode, b)
	}
	st := h.srv.Control(ControlRequest{Cmd: "status"}).Status
	blk := st.BackendBlocks["agy"]
	wait := 2*time.Hour + 10*time.Minute
	if blk == nil || blk.Until.Before(start.Add(wait-5*time.Second)) || blk.Until.After(time.Now().Add(wait+5*time.Second)) || st.Block != nil {
		t.Fatalf("status blocks %+v claude %+v", st.BackendBlocks, st.Block)
	}
	if st.BackendVersions["agy"] != "1.5.25" {
		t.Fatalf("status versions %v", st.BackendVersions)
	}
}

// FR-031.4 through the server: a reply schema goes to agy with --json-schema, the hook allows finish,
// and the reply is the structured_output of the result, checked against the client schema.
func TestFR031_4_AgyStructuredOutput(t *testing.T) {
	h, link := agyHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "schema"}}})
	schema := `{"type":"object","properties":{"type":{"type":"string"},"tool_calls":{"type":"array"}},"required":["type"]}`
	body := `{"model":"gemini-4-neon-low","max_tokens":100,"messages":[{"role":"user","content":"Hi"}],"output_config":{"format":{"type":"json_schema","schema":` + schema + `}}}`
	resp, b := h.post(body, nil)
	var msg struct {
		Content []map[string]any `json:"content"`
	}
	json.Unmarshal(b, &msg)
	if resp.StatusCode != 200 || len(msg.Content) != 1 {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	var got map[string]any
	if json.Unmarshal([]byte(msg.Content[0]["text"].(string)), &got) != nil || got["type"] != "tool_use" {
		t.Fatalf("reply %s", b)
	}
	args := fake.Echoes(t, link)[0].Args
	if i := slices.Index(args, "--json-schema"); i < 0 || !strings.Contains(args[i+1], `"required":["type"]`) {
		t.Fatalf("args %q", args)
	}
}

// FR-031.5: WHEN an agy request has tools, THE system SHALL emulate them as FR-007.1 to FR-007.9 say,
// with the reply schema of FR-031.4. The recorded run called get_weather for Paris.
func TestFR031_5_AgyToolEmulation(t *testing.T) {
	h, link := agyHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "schema"}}})
	body := strings.Replace(toolsBody, "gpt-6-luna", "gemini-4-neon-low", 1)
	resp, b := h.post(body, nil)
	var msg struct {
		StopReason string           `json:"stop_reason"`
		Content    []map[string]any `json:"content"`
	}
	json.Unmarshal(b, &msg)
	if resp.StatusCode != 200 || msg.StopReason != "tool_use" || len(msg.Content) != 1 || msg.Content[0]["name"] != "get_weather" ||
		msg.Content[0]["input"].(map[string]any)["city"] != "Paris" {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	ec := fake.Echoes(t, link)[0]
	if i := slices.Index(ec.Args, "--json-schema"); i < 0 || !strings.Contains(ec.Args[i+1], "get_weather") {
		t.Fatalf("args %q", ec.Args)
	}
	if !strings.Contains(ec.FileText["GEMINI.md"], "get_weather") {
		t.Fatalf("the tool instructions are not in the system text: %q", ec.FileText["GEMINI.md"])
	}
	var p agy.Policy
	json.Unmarshal([]byte(ec.FileText[ec.Env[agy.PolicyEnv]]), &p)
	if !p.Finish {
		t.Fatalf("policy %+v", p)
	}
}

// FR-032.4 through the server: image and PDF blocks become files in the run folder, named in their
// place in the prompt, and the policy allows reads of those files only. FR-032.2: a text document
// goes into the prompt.
func TestFR032_4_AgyAttachments(t *testing.T) {
	h, link := agyHarness(t, fake.Scenario{Runs: []fake.Run{{Lines: noTools(fake.AgyFixture("files"))}}})
	pdf := base64.StdEncoding.EncodeToString([]byte("%PDF-1.4 PELICAN"))
	body := `{"model":"gemini-4-neon-low","max_tokens":100,"messages":[{"role":"user","content":[{"type":"text","text":"Colors?"},
{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + pngData + `"}},
{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"` + pdf + `"}},
{"type":"document","source":{"type":"text","media_type":"text/plain","data":"TEXT-DOC-BODY"}}]}]}`
	resp, b := h.post(body, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(b), "PELICAN-5521") {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	ec := fake.Echoes(t, link)[0]
	if ec.Files["image-1.png"] != 0o600 || ec.Files["document-1.pdf"] != 0o600 || ec.FileText["document-1.pdf"] != "%PDF-1.4 PELICAN" {
		t.Fatalf("files %v", ec.Files)
	}
	img, doc := filepath.Join(ec.Cwd, "image-1.png"), filepath.Join(ec.Cwd, "document-1.pdf")
	if !strings.Contains(ec.Stdin, img) || !strings.Contains(ec.Stdin, doc) || !strings.Contains(ec.Stdin, "TEXT-DOC-BODY") || strings.Contains(ec.Stdin, pngData) {
		t.Fatalf("stdin %s", ec.Stdin)
	}
	var p agy.Policy
	json.Unmarshal([]byte(ec.FileText[ec.Env[agy.PolicyEnv]]), &p)
	if !slices.Equal(p.Files, []string{img, doc}) {
		t.Fatalf("policy files %q", p.Files)
	}
}

// FR-032.5: THE system SHALL apply FR-008.2, FR-008.4 to FR-008.10 to agy requests: media checks
// before a run slot, URL images, and limits.
func TestFR032_5_AgyMediaChecks(t *testing.T) {
	fake.NotOnWindows(t, fake.NoAgy)
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, func(c *config.Config) {
		c.AgyHome = t.TempDir()
		c.Media.AllowLocalImageURLs = true // the test image server is on 127.0.0.1
		c.Media.MaxImages = 2
	})
	link, _ := withAgy(t, h, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, nil)
	img, _ := base64.StdEncoding.DecodeString(pngData)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write(img)
	}))
	defer srv.Close()
	resp, b := h.post(`{"model":"gemini-4-neon-low","max_tokens":5,"messages":[{"role":"user","content":[{"type":"text","text":"What is it?"},{"type":"image","source":{"type":"url","url":"`+srv.URL+`/i.png"}}]}]}`, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("URL image: %d %s", resp.StatusCode, b)
	}
	if ec := fake.Echoes(t, link)[0]; ec.Files["image-1.png"] != 0o600 {
		t.Fatalf("URL image file %v", ec.Files)
	}
	png := `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + pngData + `"}}`
	cases := map[string]struct {
		blocks string
		status int
	}{
		"wrong media type": {`{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"` + pngData + `"}}`, 400},
		"too many images":  {png + "," + png + "," + png, 400},
		"URL document":     {`{"type":"document","source":{"type":"url","url":"https://example.com/a.pdf"}}`, 400},
		"unknown block":    {`{"type":"audio","source":{"type":"base64","data":"eA=="}}`, 400},
	}
	for name, c := range cases {
		resp, b := h.post(`{"model":"gemini-4-neon-low","max_tokens":5,"messages":[{"role":"user","content":[`+c.blocks+`]}]}`, nil)
		if typ, _ := errType(t, b); resp.StatusCode != c.status || typ != "invalid_request_error" {
			t.Fatalf("%s: %d %s", name, resp.StatusCode, b)
		}
	}
	if fake.Starts(link) != 1 {
		t.Fatalf("agy starts %d, want 1", fake.Starts(link))
	}
}

// FR-033.1: WHEN an agent-mode request names an agy model, THE system SHALL apply FR-011.1 and
// FR-011.8 to FR-011.13.
// FR-033.3 through the server: the key's agy tools and the allowed folder go to the policy, and the
// hook goes to the agy home.
// FR-033.4, FR-033.5 through the server: no passed canary, or agy settings in the folder, give 403.
// FR-033.6: IF an agent-mode request on agy comes from a key that sets a budget, THEN THE system SHALL
// return HTTP 403 with type permission_error and start no run.
func TestFR033_1_3_6_AgyAgentThroughServer(t *testing.T) {
	fake.NotOnWindows(t, fake.NoAgy)
	var canary, agyHome string
	tools := []string{"read_file", "list_dir"}
	ae := newAgentHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, func(k *config.KeyConfig) { k.AgyAgentTools = tools },
		func(c *config.Config) { c.AgyHome = t.TempDir() })
	h := ae.harness
	allowed := mustReal(t, ae.allowed)
	lines := strings.ReplaceAll(strings.Join(fake.AgyFixture("agent"), "\n"), "/tmp/modeltap-test/modeltap-runs/a11/allowed", allowed)
	link, ag := withAgy(t, h, fake.Scenario{Runs: []fake.Run{{Lines: strings.Split(lines, "\n")}}}, func(c *agy.Config) { canary, agyHome = c.CanaryFile, c.Home })
	body := `{"model":"gemini-4-neon-low","max_tokens":100,"system":"Be brief.","messages":[{"role":"user","content":"Read notes.txt"}]}`
	resp, b := h.post(body, agentHdr(ae.allowed))
	if typ, msg := errType(t, b); resp.StatusCode != 403 || typ != "permission_error" || !strings.Contains(msg, "canary") {
		t.Fatalf("no canary: %d %s", resp.StatusCode, b)
	}
	os.WriteFile(canary, []byte(`{"agy":"1.5.25"}`), 0o600)
	resp, b = h.post(body, agentHdr(ae.allowed))
	if resp.StatusCode != 200 || !strings.Contains(string(b), `"content":[{"text":"","type":"text"}]`) || resp.Header.Get("x-modeltap-denied") != "read_file" {
		t.Fatalf("agent run: %d %s %v", resp.StatusCode, b, resp.Header)
	}
	ec := fake.Echoes(t, link)
	if len(ec) != 1 || ec[0].Cwd != allowed {
		t.Fatalf("FR-011.1: cwd %+v", ec)
	}
	var p agy.Policy
	json.Unmarshal([]byte(ec[0].FileText[ec[0].Env[agy.PolicyEnv]]), &p)
	if p.Mode != agy.ModeAgent || p.Folder != allowed || !slices.Equal(p.Tools, tools) {
		t.Fatalf("policy %+v", p)
	}
	if _, err := os.Stat(agy.GlobalHookPath(agyHome)); err != nil {
		t.Fatalf("no hook in the agy home: %v", err)
	}
	if row := h.lastRow(); row["mode"] != "agent" {
		t.Fatalf("log row mode %v", row["mode"])
	}
	os.WriteFile(filepath.Join(ae.allowed, "GEMINI.md"), []byte("x"), 0o600)
	resp, b = h.post(body, agentHdr(ae.allowed))
	if typ, msg := errType(t, b); resp.StatusCode != 403 || typ != "permission_error" || !strings.Contains(msg, "GEMINI.md") {
		t.Fatalf("FR-033.5: %d %s", resp.StatusCode, b)
	}
	os.Remove(filepath.Join(ae.allowed, "GEMINI.md"))
	for name, c := range map[string]struct {
		hdr    map[string]string
		body   string
		status int
	}{
		"folder outside the key folders (FR-011.11)": {agentHdr(ae.outside), body, 403},
		"tools in agent mode (FR-011.12)":            {agentHdr(ae.allowed), strings.Replace(toolsBody, "gpt-6-luna", "gemini-4-neon-low", 1), 400},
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
		t.Fatalf("agy starts %d, want 1", fake.Starts(link))
	}
	ag.Drain(5 * time.Second)
}
