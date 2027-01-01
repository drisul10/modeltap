package contract

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"modeltap/internal/cli"
	"modeltap/internal/fake"
	"modeltap/internal/server"
)

var resetsAt = regexp.MustCompile(`"resetsAt":\d+`)

// codexScenario picks each app-server turn by the "case:" text of the turn. Every reset time is in the
// past, so the plan-limit case pauses codex for 1 s only.
func codexScenario() fake.Scenario {
	past := fmt.Sprintf(`"resetsAt":%d`, time.Now().Add(-time.Hour).Unix())
	fix := func(lines []string) []string {
		out := make([]string, len(lines))
		for i, l := range lines {
			out[i] = resetsAt.ReplaceAllString(l, past)
		}
		return fake.Drop(out, func(m map[string]any) bool { return m["method"] == "mcpServer/startupStatus/updated" })
	}
	thinking := fix(fake.CodexFixture("synthetic_reasoning_first"))
	plain := fake.Drop(thinking, func(m map[string]any) bool {
		p, _ := m["params"].(map[string]any)
		it, _ := p["item"].(map[string]any)
		return m["method"] == "item/reasoning/summaryTextDelta" || (it != nil && it["type"] == "reasoning")
	})
	// reply replaces the agent message text, sent as one delta.
	reply := func(text string) []string {
		out := make([]string, 0, len(plain))
		for _, l := range plain {
			var m map[string]any
			json.Unmarshal([]byte(l), &m)
			p, _ := m["params"].(map[string]any)
			switch {
			case m["method"] == "item/agentMessage/delta":
				p["delta"] = text
			case m["method"] == "item/completed" && p["item"].(map[string]any)["type"] == "agentMessage":
				p["item"].(map[string]any)["text"] = text
			}
			out = append(out, fake.JSON(m))
		}
		return out
	}
	return fake.Scenario{Runs: []fake.Run{{Lines: plain}}, Match: map[string]fake.Run{
		"case:plain":      {Lines: plain},
		"case:thinking":   {Lines: thinking},
		"case:structured": {Lines: reply(`{"answer":"yes"}`)},
		"case:tool":       {Lines: reply(`{"type":"tool_use","text":null,"tool_calls":[{"name":"get_weather","input":"{\"city\":\"Paris\"}"}]}`)},
		"case:media":      {Lines: plain},
		"case:planlimit":  {Lines: fix(fake.CodexFixture("synthetic_usage_limit_turn"))},
	}}
}

// agyScenario picks each recorded agy run by the "case:" text of the prompt.
func agyScenario() fake.Scenario {
	structured := fake.AgyFixture("schema")
	for i, l := range structured {
		if strings.HasPrefix(l, `{"event":"result"`) {
			var m map[string]any
			json.Unmarshal([]byte(l), &m)
			m["result"].(map[string]any)["structured_output"] = map[string]any{"answer": "yes"}
			structured[i] = fake.JSON(m)
		}
	}
	media := fake.Drop(fake.AgyFixture("files"), func(m map[string]any) bool {
		su, _ := m["step_update"].(map[string]any)
		return su != nil && su["step_type"] == "tool" // the recorded paths are not in the run folder of the test
	})
	limit := `{"event":"result","result":{"conversation_id":"","status":"ERROR","response":"","error":"RESOURCE_EXHAUSTED: you have reached the usage limit for Gemini models. Your limit resets in 1s.","num_turns":0}}`
	return fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}, Match: map[string]fake.Run{
		"case:plain":      {Fixture: "plain"},
		"case:thinking":   {Fixture: "synthetic_thinking_first"},
		"case:structured": {Lines: structured},
		"case:tool":       {Fixture: "schema"},
		"case:media":      {Lines: media},
		"case:planlimit":  {Lines: []string{limit}},
	}}
}

// openCodeScenario picks each opencode run by the "case:" text of the prompt. A run prints the thinking
// of a model as a reasoning event, which modeltap does not send.
func openCodeScenario() fake.Scenario {
	run := func(events ...string) fake.Run {
		lines := []string{`{"type":"step_start","sessionID":"ses_fixture01","part":{"type":"step-start"}}`}
		return fake.Run{Lines: append(append(lines, events...), `{"type":"step_finish","sessionID":"ses_fixture01","part":{"type":"step-finish","reason":"stop","cost":0.001,"tokens":{"input":100,"output":5,"reasoning":2,"cache":{"read":20,"write":0}}}}`)}
	}
	event := func(typ, text string) string {
		return fake.JSON(map[string]any{"type": typ, "sessionID": "ses_fixture01", "part": map[string]any{"type": typ, "text": text}})
	}
	plain := run(event("text", "OK"))
	return fake.Scenario{Runs: []fake.Run{plain}, Match: map[string]fake.Run{
		"case:plain":      plain,
		"case:thinking":   run(event("reasoning", "Thinking."), event("text", "OK")),
		"case:structured": run(event("text", `{"answer":"yes"}`)),
		"case:tool":       run(event("text", `{"type":"tool_use","tool_calls":[{"name":"get_weather","input":{"city":"Paris"}}]}`)),
		"case:media":      plain,
		"case:planlimit":  {Fixture: "rate_limit_retry"},
	}}
}

// keyOf returns the key in the output of "keys create --env".
func keyOf(t *testing.T, out string) string {
	t.Helper()
	for _, l := range strings.Split(out, "\n") {
		if k, ok := strings.CutPrefix(l, "ANTHROPIC_API_KEY="); ok {
			return k
		}
	}
	t.Fatalf("no key in %q", out)
	return ""
}

// FR-001.3, FR-025.5, and FR-036.5: the official Anthropic SDKs parse modeltap's responses
// on the codex, agy, and opencode backends, through the fake CLIs, with the same 12 cases as on claude.
// agy ends each reply step with a newline, so its plain reply is "OK\n".
func TestNFR006_1_FR025_5_SDKSuitesOnBackends(t *testing.T) {
	if os.Getenv("MODELTAP_CONTRACT") != "1" {
		t.Skip("set MODELTAP_CONTRACT=1 (make test-sdk) to run the SDK suites")
	}
	t.Parallel()
	sdks := suites(t)
	dir := t.TempDir()
	claude := fake.Install(t, dir, scenario())
	cx := fake.InstallCodex(t, dir, codexScenario())
	ag := fake.InstallAgy(t, dir, agyScenario())
	oc := fake.InstallOpenCode(t, dir, openCodeScenario())
	home, _ := os.UserHomeDir()
	for _, l := range []string{cx, ag, oc} {
		if strings.HasPrefix(l, filepath.Join(home, ".local", "bin")) || strings.HasPrefix(l, filepath.Join(home, ".opencode")) {
			t.Fatal("tests must not start the real codex, agy, or opencode (NFR-008.4)")
		}
	}
	data := fake.ShortDir(t)
	sum := sha256.Sum256([]byte(data))
	t.Cleanup(func() {
		os.RemoveAll(filepath.Join(os.TempDir(), "modeltap-agy-runs-"+hex.EncodeToString(sum[:4])))
	})
	ln, _ := net.Listen("tcp4", "127.0.0.1:0")
	listen := ln.Addr().String()
	ln.Close()
	_, port, _ := net.SplitHostPort(listen)
	for _, d := range []string{"profile", "codex-home", "agy-home", "opencode-home"} {
		os.MkdirAll(filepath.Join(dir, d), 0o700)
	}
	cfg := filepath.Join(dir, "config.toml")
	os.WriteFile(cfg, []byte(fmt.Sprintf("profile = %q\nclaude_path = %q\ncodex_path = %q\ncodex_home = %q\nagy_path = %q\nagy_home = %q\nopencode_path = %q\nopencode_home = %q\nlisten = %q\ndata_dir = %q\nallowed_hosts = [\"host.docker.internal\"]\n",
		filepath.Join(dir, "profile"), claude, cx, filepath.Join(dir, "codex-home"), ag, filepath.Join(dir, "agy-home"), oc, filepath.Join(dir, "opencode-home"), listen, data)), 0o600)
	backends := []struct{ name, model, text, link string }{
		{"codex", "gpt-6-luna", "OK", cx},
		{"agy", "gemini-4-neon-low", "OK\n", ag},
		{"opencode", "opencode/deepseek-v4.1-flash", "OK", oc},
	}
	keys := map[string]string{}
	for _, b := range backends {
		for _, s := range sdks {
			n := "contract-" + b.name + "-" + s.name
			var out, errb bytes.Buffer
			if cli.Run([]string{"--config", cfg, "keys", "create", n, "--env"}, &out, &errb) != 0 {
				t.Fatal(errb.String())
			}
			keys[n] = keyOf(t, out.String())
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	var sout, serr bytes.Buffer
	go func() { done <- cli.RunContext(ctx, []string{"--config", cfg, "serve"}, &sout, &serr) }()
	t.Cleanup(func() { cancel(); <-done })
	sock := filepath.Join(data, "modeltap.sock")
	waitFor(t, "modeltap", func() bool { _, err := server.Call(sock, server.ControlRequest{Cmd: "status"}); return err == nil })

	t.Run("backends", func(t *testing.T) { // returns when all parallel backends are done
		for _, b := range backends {
			t.Run(b.name, func(t *testing.T) {
				t.Parallel()
				for _, s := range sdks {
					t.Run(s.name, func(t *testing.T) {
						n := "contract-" + b.name + "-" + s.name
						// The plan-limit case pauses the backend for 1 s. Wait until the pause ends, also after a failure.
						defer waitFor(t, "the end of the pause", func() bool {
							rep, err := server.Call(sock, server.ControlRequest{Cmd: "status"})
							return err == nil && rep.Status.BackendBlocks[b.name] == nil
						})
						runSuite(t, s, port, data, n, keys[n], b.model, b.text)
					})
				}
			})
		}
	})
	for _, b := range backends {
		if n := fake.Starts(b.link); n != 8*len(sdks) {
			t.Errorf("%s: %d runs started, want 8 per suite", b.name, n)
		}
	}
	if n := fake.Starts(claude); n != 0 {
		t.Errorf("%d claude runs started", n)
	}
}
