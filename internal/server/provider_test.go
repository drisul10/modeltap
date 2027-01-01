package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"modeltap/internal/agy"
	"modeltap/internal/backend"
	"modeltap/internal/config"
	"modeltap/internal/fake"
	"modeltap/internal/opencode"
	"modeltap/internal/prompt"
)

// openCodeHarness adds an opencode backend with a fake opencode to the harness.
func openCodeHarness(t *testing.T, runs ...fake.Run) (*harness, string) {
	t.Helper()
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, func(c *config.Config) { c.OpenCodeHome = t.TempDir() })
	dir := t.TempDir()
	link := fake.InstallOpenCode(t, dir, fake.Scenario{Runs: runs})
	oc := opencode.New(opencode.Config{Path: link, Home: h.cfg.OpenCodeHome, Provider: h.cfg.OpenCodeProvider, EnvAllowlist: h.cfg.EnvAllowlist,
		RunsDir: filepath.Join(dir, "runs"), CancelGrace: 200 * time.Millisecond, MaxLineBytes: 1 << 20, Log: h.srv.plog})
	oc.SetVersion("2.6.4")
	withBackends(t, h, oc)
	t.Cleanup(func() { oc.Drain(5 * time.Second) })
	return h, link
}

func ocText(text string) fake.Run {
	return fake.Run{Lines: []string{`{"type":"step_start","sessionID":"ses_fixture01","part":{"type":"step-start"}}`,
		fake.JSON(map[string]any{"type": "text", "sessionID": "ses_fixture01", "part": map[string]any{"type": "text", "text": text}}),
		`{"type":"step_finish","sessionID":"ses_fixture01","part":{"type":"step-finish","reason":"stop","cost":0.002,"tokens":{"input":9,"output":4}}}`}}
}

const ocBody = `{"model":"opencode/deepseek-v4.1-flash:high","max_tokens":100,"system":"Reply with OK.","messages":[{"role":"user","content":"Hi"}]}`

// FR-036.5: a reply has the same fields on every provider. FR-036.3: the effort level in the model name
// reaches the run, and output_config.effort wins over it.
func TestFR036_3_5_SameReplyOnEveryProvider(t *testing.T) {
	h, link := openCodeHarness(t, fake.Run{Fixture: "plain"})
	withClaude := func(model string) map[string]any {
		resp, b := h.post(strings.Replace(ocBody, "opencode/deepseek-v4.1-flash:high", model, 1), nil)
		var m map[string]any
		if json.Unmarshal(b, &m); resp.StatusCode != 200 {
			t.Fatalf("%s: %d %s", model, resp.StatusCode, b)
		}
		return m
	}
	oc := withClaude("opencode/deepseek-v4.1-flash:high")
	if oc["model"] != "opencode/deepseek-v4.1-flash" || oc["content"].([]any)[0].(map[string]any)["text"] != "Hello from mock" {
		t.Fatalf("%v", oc)
	}
	want := []string{"content", "id", "model", "role", "stop_reason", "stop_sequence", "type", "usage"}
	for _, k := range want {
		if _, ok := oc[k]; !ok || len(oc) != len(want) {
			t.Fatalf("reply fields %v", oc)
		}
	}
	h.post(strings.Replace(ocBody, `"max_tokens"`, `"output_config":{"effort":"low"},"max_tokens"`, 1), nil)
	ec := fake.Echoes(t, link)
	for i, level := range []string{"high", "low"} {
		if a := strings.Join(ec[i].Args, " "); !strings.Contains(a, "--model opencode-go/deepseek-v4.1-flash#"+level) {
			t.Fatalf("run %d: %s", i, a)
		}
	}
	if row := h.lastRow(); h.lastBackend() != "opencode" || row["claude_version"] != "2.6.4" {
		t.Fatalf("row %v", row)
	}
}

// FR-002.2, FR-025.5: the stream events of an opencode run. FR-036.4: the header names the level of the run.
func TestFR036_4_OpenCodeStream(t *testing.T) {
	h, _ := openCodeHarness(t, fake.Run{Fixture: "no_variant", ExitCode: 1}, fake.Run{Fixture: "plain"})
	resp := h.open(context.Background(), strings.Replace(strings.Replace(ocBody, ":high", ":medium", 1), `"max_tokens"`, `"stream":true,"max_tokens"`, 1), nil)
	evs := readSSE(t, resp.Body)
	resp.Body.Close()
	if got := strings.Join(names(evs), " "); got != "message_start content_block_start content_block_delta content_block_stop message_delta message_stop" {
		t.Fatalf("events %s", got)
	}
	if resp.Header.Get("x-modeltap-effort") != "high" || resp.Header.Get("x-modeltap-backend-version") != "2.6.4" {
		t.Fatalf("headers %v", resp.Header)
	}
}

// FR-037.7, FR-007.6: structured output and client tools on opencode, with one more run after a bad reply.
func TestFR037_7_OpenCodeSchemaAndTools(t *testing.T) {
	h, link := openCodeHarness(t, ocText("Sorry, no JSON"), ocText("```json\n{\"a\":1}\n```"))
	resp, b := h.post(strings.Replace(ocBody, `"max_tokens"`, `"output_config":{"format":{"type":"json_schema","schema":{"type":"object","properties":{"a":{"type":"integer"}},"required":["a"]}}},"max_tokens"`, 1), nil)
	if resp.StatusCode != 200 || !strings.Contains(string(b), `{\"a\":1}`) || fake.Starts(link) != 2 || resp.Header.Get("x-modeltap-cost-usd") != "0.004000" {
		t.Fatalf("%d %s starts %d %v", resp.StatusCode, b, fake.Starts(link), resp.Header)
	}
	fake.SetScenario(t, link, fake.Scenario{Runs: []fake.Run{ocText(`{"type":"tool_use","tool_calls":[{"name":"add","input":{"x":2}}]}`)}})
	resp, b = h.post(strings.Replace(ocBody, `"max_tokens"`, `"tools":[{"name":"add","description":"Add","input_schema":{"type":"object","properties":{"x":{"type":"integer"}}}}],"max_tokens"`, 1), nil)
	var m struct {
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type  string         `json:"type"`
			Name  string         `json:"name"`
			Input map[string]any `json:"input"`
		} `json:"content"`
	}
	json.Unmarshal(b, &m)
	if resp.StatusCode != 200 || m.StopReason != "tool_use" || len(m.Content) != 1 || m.Content[0].Name != "add" || m.Content[0].Input["x"] != 2.0 {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
}

// imageStub is a backend that makes images.
type imageStub struct {
	stubBackend
	out backend.Outcome
}

func (b *imageStub) MakesImages() bool { return true }
func (b *imageStub) Run(ctx context.Context, req *backend.Request, onEvent func(backend.Event)) *backend.Outcome {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reqs = append(b.reqs, *req)
	o := b.out
	return &o
}

// FR-038.1 to FR-038.6: the images endpoint: the OpenAI format, the refused fields, the ignored fields,
// a provider without image output, and a run that makes no image.
func TestFR038_1_to_6_Images(t *testing.T) {
	fake.NotOnWindows(t, fake.NoAgy)
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, func(c *config.Config) { c.AgyHome = t.TempDir() })
	png := []byte("\x89PNG\r\n\x1a\n")
	st := &imageStub{stubBackend: stubBackend{name: "agy"}, out: backend.Outcome{Version: "1.0.0", Image: &backend.Image{MediaType: "image/png", Data: png},
		Usage: backend.Usage{InputTokens: 5, CacheReadInputTokens: 2, OutputTokens: 3}}}
	withBackends(t, h, st)
	post := func(body string) (int, map[string]any, map[string][]string) {
		resp, b := h.req("POST", "/v1/images/generations", body, map[string]string{"Authorization": "Bearer " + h.key})
		var m map[string]any
		json.Unmarshal(b, &m)
		return resp.StatusCode, m, resp.Header
	}
	code, m, hd := post(`{"model":"agy/gemini-4-neon:low","prompt":"A red circle","size":"1536x1024","n":1,"response_format":"b64_json","quality":"high","user":"u"}`)
	if code != 200 {
		t.Fatalf("%d %v", code, m)
	}
	data := m["data"].([]any)[0].(map[string]any)["b64_json"].(string)
	if got, _ := base64.StdEncoding.DecodeString(data); !bytes.Equal(got, png) || m["output_format"] != "png" || m["created"].(float64) < 1e9 {
		t.Fatalf("%v", m)
	}
	if u := m["usage"].(map[string]any); u["input_tokens"] != 7.0 || u["output_tokens"] != 3.0 || u["total_tokens"] != 10.0 {
		t.Fatalf("usage %v", u)
	}
	if got := strings.Join(hd["X-Modeltap-Ignored"], ""); got != "quality, user" {
		t.Fatalf("ignored %q", got)
	}
	r := st.requests()[0]
	var blocks []prompt.Block
	json.Unmarshal(r.Input, &blocks)
	if text := blocks[0]["text"].(string); !r.Image || r.Model != "gemini-4-neon" || r.Effort != "low" || !strings.HasPrefix(text, "A red circle") || !strings.Contains(text, "1536x1024") {
		t.Fatalf("run %+v %q", r, text)
	}
	if row := h.lastRow(); row["mode"] != "image" || h.lastBackend() != "agy" {
		t.Fatalf("row %v", row)
	}
	for body, want := range map[string]string{
		`{"model":"sonnet","prompt":"x"}`:                                    "sonnet makes no images. The providers with image output are: agy",
		`{"model":"agy/gemini-4-neon"}`:                                      "prompt: field required",
		`{"prompt":"x"}`:                                                     "model: field required",
		`{"model":"agy/gemini-4-neon","prompt":"x","n":2}`:                   "one image per request",
		`{"model":"agy/gemini-4-neon","prompt":"x","stream":true}`:           "streaming is not supported",
		`{"model":"agy/gemini-4-neon","prompt":"x","response_format":"url"}`: "Use b64_json",
		`[]`: "not a JSON object",
	} {
		code, m, _ := post(body)
		e, _ := m["error"].(map[string]any)
		if code != 400 || e["type"] != "invalid_request_error" || !strings.Contains(e["message"].(string), want) {
			t.Errorf("%s: %d %v", body, code, m)
		}
	}
	if code, _, _ := post(`{"model":"nope","prompt":"x"}`); code != 404 {
		t.Errorf("unknown model %d", code)
	}
	st.out = backend.Outcome{FinalText: "I cannot draw that."}
	if code, m, _ := post(`{"model":"agy/gemini-4-neon","prompt":"x"}`); code != 500 || !strings.Contains(m["error"].(map[string]any)["message"].(string), "I cannot draw that.") {
		t.Errorf("no image: %d %v", code, m)
	}
	if resp, _ := h.req("POST", "/v1/images/generations", `{}`, map[string]string{"x-api-key": "mt-wrong"}); resp.StatusCode != 401 {
		t.Errorf("wrong key %d", resp.StatusCode)
	}
}

// FR-038.7 through the server: the image of an agy run.
func TestFR038_7_AgyImage(t *testing.T) {
	fake.NotOnWindows(t, fake.NoAgy)
	jpg := []byte("\xff\xd8\xff\xe0 a jpeg")
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, func(c *config.Config) { c.AgyHome = t.TempDir() })
	withAgy(t, h, fake.Scenario{Runs: []fake.Run{{Fixture: "image"}}}, func(c *agy.Config) {
		dir := filepath.Join(c.Home, ".gemini", "antigravity-cli", "brain", "00000000-0000-0000-0000-000000000000")
		os.MkdirAll(dir, 0o700)
		os.WriteFile(filepath.Join(dir, "a.jpg"), jpg, 0o600)
	})
	resp, b := h.req("POST", "/v1/images/generations", `{"model":"gemini-4-neon-low","prompt":"A red circle"}`, map[string]string{"x-api-key": h.key})
	if resp.StatusCode != 200 || !strings.Contains(string(b), base64.StdEncoding.EncodeToString(jpg)) || !strings.Contains(string(b), `"output_format":"jpeg"`) {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
}
