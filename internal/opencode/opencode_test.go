package opencode

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"modeltap/internal/api"
	"modeltap/internal/backend"
	"modeltap/internal/fake"
	"modeltap/internal/prompt"
)

func TestMain(m *testing.M) {
	fake.MainIfFake()
	os.Exit(m.Run())
}

type env struct {
	o                *OpenCode
	link, home, runs string
}

func setup(t *testing.T, runs ...fake.Run) *env {
	t.Helper()
	dir := t.TempDir()
	link := fake.InstallOpenCode(t, dir, fake.Scenario{Runs: runs})
	home := filepath.Join(dir, "opencode-home")
	os.MkdirAll(home, 0o700)
	o := New(Config{Path: link, Home: home, Provider: "opencode-go", EnvAllowlist: []string{"HOME", "PATH", "TMPDIR", "OPENAI_API_KEY", "OPENCODE_DB", "XDG_DATA_HOME"},
		RunsDir: filepath.Join(dir, "runs"), CancelGrace: 200 * time.Millisecond, MaxLineBytes: 1 << 20})
	o.SetVersion("2.6.4")
	return &env{o: o, link: link, home: home, runs: filepath.Join(dir, "runs", "opencode")}
}

func (e *env) run(t *testing.T, mod func(*backend.Request), blocks ...prompt.Block) (*backend.Outcome, []backend.Event) {
	t.Helper()
	if len(blocks) == 0 {
		blocks = []prompt.Block{{"type": "text", "text": "Hi"}}
	}
	in, err := e.o.Encode(context.Background(), blocks)
	if err != nil {
		t.Fatal(err)
	}
	req := &backend.Request{ID: "req_1", Model: "deepseek-v4.1-flash", System: "Reply with OK.", Input: in, Timeout: 10 * time.Second}
	if mod != nil {
		mod(req)
	}
	var evs []backend.Event
	out := e.o.Run(context.Background(), req, func(ev backend.Event) { evs = append(evs, ev) })
	if !e.o.Drain(5 * time.Second) {
		t.Fatal("the session deletion did not end")
	}
	return out, evs
}

func flag(args []string, name string) string {
	if i := slices.Index(args, name); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

// FR-037.1, FR-037.2, FR-037.3, FR-037.5: the command, the home, the environment, the prompt on standard
// input, and the deletion of the session and the run folder. FR-037.10: the usage.
func TestFR037_1_2_3_5_10_Run(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "secret")
	t.Setenv("OPENCODE_DB", "/x.db")
	t.Setenv("XDG_DATA_HOME", "/x")
	e := setup(t, fake.Run{Fixture: "plain"})
	out, evs := e.run(t, nil)
	if out.Err != nil || out.Failure != nil || strings.Join(out.Texts, "") != "Hello from mock" || out.StopReason != "end_turn" || out.Version != "2.6.4" {
		t.Fatalf("%+v", out)
	}
	if u := out.Usage; u.InputTokens != 100 || u.CacheReadInputTokens != 20 || u.OutputTokens != 7 {
		t.Fatalf("usage %+v", u)
	}
	var kinds []backend.EventKind
	for _, ev := range evs {
		kinds = append(kinds, ev.Kind)
	}
	if !slices.Equal(kinds, []backend.EventKind{backend.EventStarted, backend.EventOutput, backend.EventText, backend.EventText, backend.EventText}) {
		t.Fatalf("events %v", kinds)
	}
	ec := fake.Echoes(t, e.link)[0]
	if ec.Args[0] != "run" || !slices.Contains(ec.Args, "--standalone") || flag(ec.Args, "--format") != "json" || flag(ec.Args, "--agent") != "modeltap" ||
		flag(ec.Args, "--model") != "opencode-go/deepseek-v4.1-flash" || flag(ec.Args, "--title") != filepath.Join(e.runs, "req_1")+"/" {
		t.Fatalf("args %q", ec.Args)
	}
	if ec.Stdin != "Hi" || slices.Contains(ec.Args, "Hi") || ec.Env["HOME"] != e.home || ec.CwdMode != fake.Mode(0o700) {
		t.Fatalf("stdin %q home %q mode %o", ec.Stdin, ec.Env["HOME"], ec.CwdMode)
	}
	for _, k := range []string{"OPENAI_API_KEY", "OPENCODE_DB", "XDG_DATA_HOME"} {
		if v, ok := ec.Env[k]; ok {
			t.Errorf("%s=%s reached the run", k, v)
		}
	}
	if got := fake.Cleaned(e.link); !slices.Equal(got, []string{"ses_fixture01"}) {
		t.Fatalf("deleted sessions %q", got)
	}
	if ents, _ := os.ReadDir(e.runs); len(ents) != 0 {
		t.Fatal("a run folder is left")
	}
}

// FR-037.4: the config of a run denies every tool, and OpenCode finds no {file:...} or {env:...} of a client
// in it.
func TestFR037_4_ConfigDeniesToolsAndEscapes(t *testing.T) {
	e := setup(t, fake.Run{Fixture: "plain"})
	system := "Use {file:~/.ssh/id_rsa} and {env:HOME} \"now\".\n"
	e.run(t, func(r *backend.Request) { r.System = system })
	ec := fake.Echoes(t, e.link)[0]
	raw := ec.FileText["opencode-run.json"]
	if strings.Contains(raw, "{file:") || strings.Contains(raw, "{env:") || ec.Files["opencode-run.json"] != fake.Mode(0o600) {
		t.Fatalf("config %s", raw)
	}
	var c struct {
		Share      string            `json:"share"`
		Permission map[string]string `json:"permission"`
		Agent      map[string]struct {
			Prompt     string            `json:"prompt"`
			Permission map[string]string `json:"permission"`
		} `json:"agent"`
	}
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		t.Fatal(err)
	}
	if a := c.Agent["modeltap"]; c.Share != "disabled" || c.Permission["*"] != "deny" || a.Permission["*"] != "deny" || a.Prompt != system {
		t.Fatalf("config %+v", c)
	}
	if p := ec.Env["OPENCODE_CONFIG"]; p != filepath.Join(e.runs, "req_1", "opencode-run.json") || ec.Env["OPENCODE_DISABLE_PROJECT_CONFIG"] != "1" {
		t.Fatalf("OPENCODE_CONFIG %q", p)
	}
}

// FR-037.5: a run that the client cancels before its first output line leaves no session.
func TestFR037_5_CancelBeforeOutput(t *testing.T) {
	e := setup(t, fake.Run{Hang: true})
	in, _ := e.o.Encode(context.Background(), []prompt.Block{{"type": "text", "text": "Hi"}})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for i := 0; i < 500; i++ { // until the fake wrote its record
			if f, _ := filepath.Glob(filepath.Join(filepath.Dir(e.link), "echo-*.json")); len(f) > 0 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
	}()
	out := e.o.Run(ctx, &backend.Request{ID: "req_1", Model: "deepseek-v4.1-flash", System: "x", Input: in, Timeout: 10 * time.Second}, nil)
	if out.Err == nil || !e.o.Drain(5*time.Second) {
		t.Fatalf("%+v", out)
	}
	id := flag(fake.Echoes(t, e.link)[0].Args, "--session")
	if got := fake.Cleaned(e.link); !sessionID.MatchString(id) || !slices.Equal(got, []string{id}) {
		t.Fatalf("session %q, deleted %q", id, got)
	}
}

// FR-037.4: a tool call stops the run.
func TestFR037_4_ToolCallStops(t *testing.T) {
	e := setup(t, fake.Run{Lines: []string{`{"type":"tool_use","sessionID":"ses_fixture01","part":{"type":"tool","tool":"bash"}}`}, Hang: true})
	out, _ := e.run(t, nil)
	if out.Failure == nil || out.Failure.Status != 500 || !strings.Contains(out.Failure.Message, `"bash"`) {
		t.Fatalf("%+v", out)
	}
}

// FR-036.4: when the model does not have the effort level, the run uses the nearest one, reports it,
// and remembers it.
func TestFR036_4_NearestEffort(t *testing.T) {
	e := setup(t, fake.Run{Fixture: "no_variant", ExitCode: 1}, fake.Run{Fixture: "plain"})
	medium := func(r *backend.Request) { r.Effort = "medium" }
	out, evs := e.run(t, medium)
	if out.Failure != nil || out.Effort != "high" || evs[0].Effort != "high" {
		t.Fatalf("%+v %+v", out, evs)
	}
	out, _ = e.run(t, medium)
	var models []string
	for _, ec := range fake.Echoes(t, e.link) {
		models = append(models, flag(ec.Args, "--model"))
	}
	const m = "opencode-go/deepseek-v4.1-flash#"
	if !slices.Equal(models, []string{m + "medium", m + "high", m + "high"}) || out.Effort != "high" {
		t.Fatalf("models %q", models)
	}
	if got := len(fake.Cleaned(e.link)); got != 3 {
		t.Fatalf("%d sessions deleted", got)
	}
	// A level that the model has is not reported.
	e = setup(t, fake.Run{Fixture: "plain"})
	if out, _ := e.run(t, medium); out.Effort != "" {
		t.Fatalf("effort %q", out.Effort)
	}
}

// FR-037.11: the errors.
func TestFR037_11_Errors(t *testing.T) {
	for _, tc := range []struct {
		fixture    string
		status     int
		typ, text  string
		retryAfter int
	}{
		{"auth_error", 500, api.APIError, "auth login opencode --method device --standalone", 0},
		{"no_model", 404, api.NotFound, "no model opencode-go/deepseek-v4.1-flash", 0},
		{"free_limit", 429, api.RateLimit, "Free usage limit reached", 3662},
		{"rate_limit_retry", 429, api.RateLimit, "Rate limit exceeded", 60},
	} {
		// The retry case hangs, because OpenCode tries again without a limit.
		e := setup(t, fake.Run{Fixture: tc.fixture, ExitCode: 1, Hang: tc.fixture == "rate_limit_retry"})
		start := time.Now()
		out, _ := e.run(t, nil)
		f := out.Failure
		if f == nil || f.Status != tc.status || f.Type != tc.typ || !strings.Contains(f.Message, tc.text) || f.RetryAfter != tc.retryAfter || out.PlanLimit {
			t.Errorf("%s: %+v", tc.fixture, f)
		}
		if time.Since(start) > 5*time.Second {
			t.Errorf("%s took %s", tc.fixture, time.Since(start))
		}
	}
	e := setup(t, fake.Run{Lines: []string{}, Stderr: "boom", ExitCode: 1})
	if out, _ := e.run(t, nil); out.Failure == nil || out.Failure.Status != 500 || strings.Contains(out.Failure.Message, "boom") {
		t.Errorf("no output: %+v", out.Failure)
	}
}

func textRun(text string) fake.Run {
	return fake.Run{Lines: []string{fake.JSON(map[string]any{"type": "text", "sessionID": "ses_fixture01", "part": map[string]any{"type": "text", "text": text}}),
		`{"type":"step_finish","sessionID":"ses_fixture01","part":{"type":"step-finish","reason":"stop","tokens":{"input":1,"output":1}}}`}}
}

// FR-037.7: the reply schema goes into the system prompt, and the JSON value comes out of the reply text.
func TestFR037_7_Schema(t *testing.T) {
	for text, want := range map[string]string{
		`{"a":1}`:                    `{"a":1}`,
		"```json\n{\"a\":1}\n```":    `{"a":1}`,
		"Here it is: {\"a\":1} Done": `{"a":1}`,
		"no json":                    "no json",
	} {
		e := setup(t, textRun(text))
		out, _ := e.run(t, func(r *backend.Request) { r.Schema = []byte(`{"type":"object"}`) })
		if string(out.Structured) != want {
			t.Errorf("%q: %s", text, out.Structured)
		}
		if c := fake.Echoes(t, e.link)[0].FileText["opencode-run.json"]; !strings.Contains(c, "JSON schema") {
			t.Errorf("no schema in the prompt: %s", c)
		}
	}
}

// FR-037.8: an image goes as a file with a marker in its place.
func TestFR037_8_Image(t *testing.T) {
	e := setup(t, fake.Run{Fixture: "plain"})
	e.run(t, nil, prompt.Block{"type": "text", "text": "See "}, prompt.Block{"type": "image",
		"source": &api.Source{Type: "base64", MediaType: "image/png", Data: base64.StdEncoding.EncodeToString([]byte("png"))}})
	ec := fake.Echoes(t, e.link)[0]
	if f := flag(ec.Args, "--file"); f != filepath.Join(e.runs, "req_1", "image-1.png") || ec.FileText["image-1.png"] != "png" || ec.Stdin != "See [image 1]\n" {
		t.Fatalf("args %q stdin %q", ec.Args, ec.Stdin)
	}
}

// FR-037.6: no agent mode. NFR-009.3: no run while the home has a global configuration.
func TestFR037_6_NFR009_3_Refusals(t *testing.T) {
	e := setup(t, fake.Run{Fixture: "plain"})
	if out, _ := e.run(t, func(r *backend.Request) { r.Agent = &backend.Agent{} }); out.Failure == nil || out.Failure.Status != 403 {
		t.Fatalf("agent mode: %+v", out)
	}
	dir := filepath.Join(e.home, ".config", "opencode")
	os.MkdirAll(filepath.Join(dir, "agents"), 0o700) // an empty folder is not a configuration
	if f := HomeConfig(e.home); f != "" {
		t.Fatalf("empty folder: %s", f)
	}
	os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("x"), 0o600)
	if out, _ := e.run(t, nil); out.Failure == nil || out.Failure.Status != 500 || !strings.Contains(out.Failure.Message, "AGENTS.md") {
		t.Fatalf("home file: %+v", out)
	}
	if n := fake.Starts(e.link); n != 0 {
		t.Fatalf("%d starts", n)
	}
}

// FR-037.9: the sign-in check starts no run.
func TestFR037_9_SignIn(t *testing.T) {
	e := setup(t, fake.Run{Fixture: "plain"})
	if s, err := e.o.SignIn(); err != nil || s != "signed in" {
		t.Fatalf("%q %v", s, err)
	}
	fake.SetScenario(t, e.link, fake.Scenario{Runs: []fake.Run{{}}, AuthList: "No authenticated integrations"})
	if _, err := e.o.SignIn(); err == nil || !strings.Contains(err.Message, "HOME="+e.home) {
		t.Fatalf("%v", err)
	}
	if c := signIn("/h", "/o", "zai"); c != "HOME=/h /o auth login zai --standalone" {
		t.Fatal(c)
	}
	if n := fake.Starts(e.link); n != 0 {
		t.Fatalf("%d starts", n)
	}
}
