package agy

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"modeltap/internal/backend"
	"modeltap/internal/fake"
	"modeltap/internal/prompt"
	"modeltap/internal/sys"
)

func TestMain(m *testing.M) {
	if os.Getenv("MODELTAP_TEST_HOOK") == "1" { // the hook process of TestFR029_2_HookProcess
		os.Exit(Hook(os.Args[1:], os.Stdin, os.Stdout, os.Getenv))
	}
	fake.MainIfFake()
	os.Exit(m.Run())
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

type env struct {
	a    *Agy
	link string
	home string
	runs string // real path of the runs folder
	dir  string // real path of the test folder
	log  *syncBuf
}

const testHook = "/opt/modeltap test/bin/modeltap"

// guardFake stops a test that would start the real agy, because a live run spends plan quota.
func guardFake(t *testing.T, path string) {
	t.Helper()
	home, _ := os.UserHomeDir()
	realAgy, _ := filepath.EvalSymlinks(filepath.Join(home, ".local", "bin", "agy"))
	got, _ := filepath.EvalSymlinks(path)
	if path == filepath.Join(home, ".local", "bin", "agy") || (realAgy != "" && got == realAgy) {
		t.Fatal("tests must not start the real agy (NFR-008.4)")
	}
}

func setup(t *testing.T, sc fake.Scenario, mod func(*Config)) *env {
	t.Helper()
	fake.NotOnWindows(t, fake.NoAgy)
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	link := fake.InstallAgy(t, dir, sc)
	home := filepath.Join(dir, "agy-home")
	runs := filepath.Join(dir, "runs")
	os.MkdirAll(home, 0o700)
	os.MkdirAll(runs, 0o700)
	lb := &syncBuf{}
	cfg := Config{Path: link, Home: home, EnvAllowlist: []string{"HOME", "PATH", "LANG", "TMPDIR", "GEMINI_API_KEY", "GOOGLE_API_KEY", "AGY_ACCOUNT"},
		RunsDir: runs, HookCommand: testHook, CancelGrace: 200 * time.Millisecond, MaxLineBytes: 1 << 20,
		CanaryFile: filepath.Join(dir, "canary.json"), Log: slog.New(slog.NewJSONHandler(lb, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	if mod != nil {
		mod(&cfg)
	}
	guardFake(t, cfg.Path)
	a := New(cfg)
	a.SetVersion("1.5.25")
	t.Cleanup(func() {
		if !a.Drain(5 * time.Second) {
			t.Error("conversation deletions still running")
		}
		if n := fake.Processes(link); n > 0 {
			t.Errorf("%d agy processes left after the test (NFR-010.2)", n)
		}
	})
	return &env{a: a, link: link, home: home, runs: runs, dir: dir, log: lb}
}

func request(t *testing.T, id string, blocks ...prompt.Block) *backend.Request {
	t.Helper()
	if len(blocks) == 0 {
		blocks = []prompt.Block{{"type": "text", "text": "Hi"}}
	}
	in, err := encode(blocks)
	if err != nil {
		t.Fatal(err)
	}
	return &backend.Request{ID: id, Model: "gemini-4-neon-low", System: "Reply with OK.", Input: in, Timeout: 20 * time.Second, Idle: 10 * time.Second}
}

func run(e *env, req *backend.Request) (*backend.Outcome, []backend.Event) {
	var evs []backend.Event
	o := e.a.Run(context.Background(), req, func(ev backend.Event) { evs = append(evs, ev) })
	return o, evs
}

func (e *env) runDir(id string) string { return filepath.Join(e.runs, id) }

// at moves the recorded folder of a fixture to dir, so that the tool paths of the recording point into
// the run folder of the test.
func at(lines []string, folder, dir string) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = strings.ReplaceAll(l, "/tmp/modeltap-test/modeltap-runs/"+folder, dir)
	}
	return out
}

// pairs returns "flag value" for each flag of the arguments.
func pairs(args []string) map[string]string {
	m := map[string]string{}
	for i, a := range args {
		if strings.HasPrefix(a, "-") && i+1 < len(args) {
			m[a] = args[i+1]
		}
	}
	return m
}

// FR-028.1: WHEN an agy run starts, THE system SHALL start the executable at the configured absolute
// agy path in print mode with stream-json input and output, one process per request.
func TestFR028_1_PrintModeCommand(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, nil)
	o, _ := run(e, request(t, "r1"))
	if o.Err != nil || o.Failure != nil || !slices.Equal(o.Texts, []string{"OK\n"}) {
		t.Fatalf("%v %+v %q", o.Err, o.Failure, o.Texts)
	}
	ec := fake.Echoes(t, e.link)[0]
	if ec.Argv0 != e.link {
		t.Fatalf("argv0 %s", ec.Argv0)
	}
	if !slices.Equal(ec.Args[:6], []string{"-p", "", "--input-format", "stream-json", "--output-format", "stream-json"}) {
		t.Fatalf("args %q", ec.Args)
	}
	p := pairs(ec.Args)
	if p["--model"] != "gemini-4-neon-low" || !slices.Contains(ec.Args, "--disable-slash-commands") {
		t.Fatalf("args %q", ec.Args)
	}
	run(e, request(t, "r2"))
	if fake.Starts(e.link) != 2 {
		t.Fatalf("starts %d, want one per request", fake.Starts(e.link))
	}
}

// FR-028.2: WHEN an agy run starts, THE system SHALL set HOME to the agy home folder from the config.
// FR-028.3: WHEN an agy run starts, THE system SHALL remove GEMINI_API_KEY, GOOGLE_API_KEY,
// GOOGLE_GEMINI_BASE_URL, GOOGLE_GENAI_USE_ENTERPRISE, GOOGLE_APPLICATION_CREDENTIALS, AGY_ADC_AUTH,
// and AGY_ACCOUNT from the child environment.
func TestFR028_2_3_HomeAndEnvironment(t *testing.T) {
	for _, k := range backend.AgyRemovedEnv {
		t.Setenv(k, "SECRET-"+k)
	}
	t.Setenv("LANG", "en_US.UTF-8")
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, func(c *Config) {
		c.EnvAllowlist = append(c.EnvAllowlist, backend.AgyRemovedEnv...)
	})
	run(e, request(t, "r1"))
	ec := fake.Echoes(t, e.link)[0]
	if ec.Env["HOME"] != e.home || ec.Env["LANG"] != "en_US.UTF-8" {
		t.Fatalf("HOME %q LANG %q", ec.Env["HOME"], ec.Env["LANG"])
	}
	for _, k := range backend.AgyRemovedEnv {
		if v, ok := ec.Env[k]; ok {
			t.Errorf("%s=%s reached the agy run", k, v)
		}
	}
	if ec.Env[PolicyEnv] != filepath.Join(e.runDir("r1"), policyFile) {
		t.Fatalf("policy %q", ec.Env[PolicyEnv])
	}
}

// FR-028.4: THE system SHALL NOT read, copy, store, or send any credential file or Keychain item of
// agy. The agy sign-in lives in the Keychain or in oauth_creds.json of the agy home.
func TestFR028_4_NoCredentialAccessInSource(t *testing.T) {
	bad := regexp.MustCompile(`(?i:oauth_creds|google_accounts|credentials\.json|keychain|find-generic-password|security\s+find-|antigravity-cli/(auth|token))|"(access|refresh|id)_token"`)
	files, _ := filepath.Glob("*.go")
	cli, _ := filepath.Glob(filepath.Join("..", "cli", "*.go"))
	n := 0
	for _, f := range append(files, cli...) {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		n++
		b, _ := os.ReadFile(f)
		if m := bad.Find(b); m != nil {
			t.Errorf("%s contains %q", f, m)
		}
	}
	if n < 5 {
		t.Fatalf("scanned only %d files", n)
	}
}

// FR-028.5: WHEN an agy run starts, THE system SHALL pass the session settings
// allowNonWorkspaceAccess false and useG1Credits false, and agentMode plan in pure mode.
func TestFR028_5_SessionSettings(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, nil)
	run(e, request(t, "r1"))
	var s map[string]any
	if err := json.Unmarshal([]byte(pairs(fake.Echoes(t, e.link)[0].Args)["--settings"]), &s); err != nil {
		t.Fatal(err)
	}
	if len(s) != 3 || s["agentMode"] != "plan" || s["allowNonWorkspaceAccess"] != false || s["useG1Credits"] != false {
		t.Fatalf("settings %v", s)
	}
}

// FR-028.6: WHEN an agy run ends, THE system SHALL delete the conversation of the run with
// `agy conversations clean`, also when the run failed. A run without a conversation ID deletes nothing.
func TestFR028_6_ConversationDeleted(t *testing.T) {
	ids := []string{"11111111-2222-3333-4444-555555555555", "22222222-2222-3333-4444-555555555555", "33333333-2222-3333-4444-555555555555"}
	init := fake.AgyFixture("plain")[0]
	e := setup(t, fake.Scenario{Runs: []fake.Run{
		{Fixture: "plain", ConversationID: ids[0]},
		{Fixture: "image_block", ConversationID: ids[1]}, // fails after init
		{Fixture: "bad_model"},                           // fails with no conversation ID
		{Lines: []string{init}, ConversationID: ids[2], Hang: true},
	}}, nil)
	if o, _ := run(e, request(t, "r1")); o.Failure != nil || o.Err != nil {
		t.Fatalf("r1 %+v %v", o.Failure, o.Err)
	}
	if o, _ := run(e, request(t, "r2")); o.Failure == nil {
		t.Fatal("r2 did not fail")
	}
	if o, _ := run(e, request(t, "r3")); o.Failure == nil {
		t.Fatal("r3 did not fail")
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(300 * time.Millisecond); cancel() }()
	if o := e.a.Run(ctx, request(t, "r4"), nil); o.Err != backend.ErrCanceled {
		t.Fatalf("r4 %v", o.Err)
	}
	e.a.Drain(5 * time.Second)
	got := fake.Cleaned(e.link)
	slices.Sort(got)
	if !slices.Equal(got, ids) {
		t.Fatalf("cleaned %q, want %q", got, ids)
	}
	if fake.Starts(e.link) != 4 {
		t.Fatalf("starts %d: a deletion counted as a run", fake.Starts(e.link))
	}
	if !strings.Contains(e.log.String(), "no conversation ID") {
		t.Fatal("the run without a conversation ID was not logged")
	}
}

// FR-028.7: IF agy asks for a sign-in, THEN THE system SHALL end the run without a sign-in flow and
// return HTTP 500 with type api_error and a message that tells the owner to sign in with the
// configured agy home. The sign-in texts are guesses (synthetic fixture).
func TestFR028_7_SignInError(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{
		{Fixture: "synthetic_login_error"},
		{Lines: []string{}, Stderr: "Error: not signed in. Run agy in a terminal to sign in.\n", ExitCode: 1},
	}}, nil)
	for _, id := range []string{"r1", "r2"} {
		o, _ := run(e, request(t, id))
		f := o.Failure
		if f == nil || f.Status != 500 || f.Type != "api_error" || !f.NoRetry || !strings.Contains(f.Message, "HOME="+e.home) || !strings.Contains(strings.ToLower(f.Message), "sign in") {
			t.Fatalf("%s: %+v %v", id, f, o.Err)
		}
	}
	if fake.Starts(e.link) != 2 {
		t.Fatalf("starts %d: modeltap started a sign-in", fake.Starts(e.link))
	}
}

// FR-028.8: WHEN an agy run starts, THE system SHALL pass --log-file with a file in the run folder.
func TestFR028_8_LogFileInRunFolder(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, nil)
	run(e, request(t, "r1"))
	args := fake.Echoes(t, e.link)[0].Args
	if lf := pairs(args)["--log-file"]; lf != filepath.Join(e.runDir("r1"), "agy.log") {
		t.Fatalf("--log-file %q", lf)
	}
	i := slices.Index(args, "--log-file")
	if slices.Index(args, "--input-format") < slices.Index(args, "-p") || i < 0 {
		t.Fatalf("order %q", args)
	}
}

// FR-013.4 with FR-028.8: CleanStale ends the agy run of an earlier modeltap process, found by its run
// folder on the command line, and leaves a reused group ID of another program alone.
func TestFR028_8_StaleAgyRunEnded(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", Hang: true, IgnoreSignals: true}}}, nil)
	start := func(args ...string) *exec.Cmd {
		cmd := exec.Command(e.link, args...)
		sys.Prepare(cmd)
		cmd.Stdin = strings.NewReader("")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		go cmd.Wait()
		return cmd
	}
	stale := filepath.Join(e.runs, "old-run")
	os.MkdirAll(stale, 0o700)
	old := start(args(&backend.Request{Model: "m"}, stale)...)
	t.Cleanup(func() { fake.KillGroup(old.Process.Pid) })
	os.WriteFile(filepath.Join(stale, "pgid"), []byte(strconv.Itoa(old.Process.Pid)), 0o600)
	other := start("-p", "", "--log-file", "/elsewhere/agy.log")
	t.Cleanup(func() { fake.KillGroup(other.Process.Pid) })
	reused := filepath.Join(e.runs, "reused-run")
	os.MkdirAll(reused, 0o700)
	os.WriteFile(filepath.Join(reused, "pgid"), []byte(strconv.Itoa(other.Process.Pid)), 0o600)
	time.Sleep(200 * time.Millisecond)
	if n := e.a.CleanStale(); n != 1 {
		t.Fatalf("ended %d groups, want 1", n)
	}
	time.Sleep(300 * time.Millisecond)
	if fake.Alive(old.Process.Pid) {
		t.Fatal("the stale run still runs")
	}
	if !fake.Alive(other.Process.Pid) {
		t.Fatal("a process of a reused group ID was ended")
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatal("stale run folder left")
	}
}

// FR-029.1: WHEN an agy request runs in pure mode, THE system SHALL write the system text to GEMINI.md
// in a new empty run folder, use that folder as the working folder, and delete it after the run.
func TestFR029_1_SystemTextInGeminiMD(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "system"}}}, nil)
	req := request(t, "r1")
	req.System = "The user is called Zed-77."
	o, _ := run(e, req)
	if o.Failure != nil || !strings.Contains(o.Texts[0], "Zed-77") {
		t.Fatalf("%+v %q", o.Failure, o.Texts)
	}
	ec := fake.Echoes(t, e.link)[0]
	if ec.Cwd != e.runDir("r1") || ec.CwdMode != 0o700 || ec.FileText["GEMINI.md"] != req.System || ec.Files["GEMINI.md"] != 0o600 {
		t.Fatalf("cwd %s mode %o files %v", ec.Cwd, ec.CwdMode, ec.Files)
	}
	names := make([]string, 0, len(ec.Files))
	for n := range ec.Files {
		names = append(names, n)
	}
	slices.Sort(names)
	if want := []string{".agents", ".agents/hooks.json", "GEMINI.md", policyFile, "pgid"}; !slices.Equal(names, want) {
		t.Fatalf("run folder holds %q, want %q", names, want)
	}
	if strings.Contains(ec.Stdin, req.System) {
		t.Fatal("the system text went into the prompt")
	}
	if _, err := os.Stat(e.runDir("r1")); !os.IsNotExist(err) {
		t.Fatal("run folder left")
	}
}

// FR-029.4: WHEN an agy request runs, THE system SHALL send the rendered prompt as stream-json text
// messages, because agy stream input takes text blocks only.
func TestFR029_4_StreamJSONTextInput(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, nil)
	run(e, request(t, "r1", prompt.Block{"type": "text", "text": "Hello "}, prompt.Block{"type": "text", "text": "there"}))
	stdin := fake.Echoes(t, e.link)[0].Stdin
	if strings.Count(stdin, "\n") != 1 || !strings.HasSuffix(stdin, "\n") {
		t.Fatalf("stdin %q", stdin)
	}
	var m struct {
		Event   string `json:"event"`
		Message struct {
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal([]byte(stdin), &m); err != nil {
		t.Fatal(err)
	}
	if m.Event != "user" || m.Message.Role != "user" || len(m.Message.Content) != 1 || m.Message.Content[0].Type != "text" || m.Message.Content[0].Text != "Hello there" {
		t.Fatalf("input %+v", m)
	}
}

// FR-029.5: IF a pure-mode agy run starts an MCP server, THEN THE system SHALL stop the run and return
// HTTP 500 with type api_error and the server name. A server in the agy home config refuses the run
// before it starts. A server in the init event, whose field name is a guess, stops it.
func TestFR029_5_MCPServerStops(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, nil)
	cfg := filepath.Join(e.home, ".gemini", "config", "mcp_config.json")
	os.MkdirAll(filepath.Dir(cfg), 0o700)
	os.WriteFile(cfg, []byte(`{"mcpServers":{"sqlite-helper":{"command":"sqlite-mcp-server"}}}`), 0o600)
	o, _ := run(e, request(t, "r1"))
	if f := o.Failure; f == nil || f.Status != 500 || f.Type != "api_error" || !strings.Contains(f.Message, "sqlite-helper") || fake.Starts(e.link) != 0 {
		t.Fatalf("%+v starts %d", f, fake.Starts(e.link))
	}
	os.Remove(cfg)

	lines := fake.AgyFixture("plain")
	lines[0] = strings.Replace(lines[0], `"permission_mode":`, `"mcp_servers":[{"name":"node_repl","status":"connected"}],"permission_mode":`, 1)
	fake.SetScenario(t, e.link, fake.Scenario{Runs: []fake.Run{{Lines: lines, LineDelayMS: 20}}})
	o, _ = run(e, request(t, "r2"))
	if f := o.Failure; f == nil || f.Status != 500 || !f.NoRetry || !strings.Contains(f.Message, "node_repl") {
		t.Fatalf("%+v %v", f, o.Err)
	}
	if len(o.Texts) > 0 && o.Texts[0] == "OK\n" {
		t.Fatal("the run went on to the end")
	}
}

// Cancel, time limits, a crash, a big line, and leftover processes for agy runs (FR-013.1,
// FR-013.3, FR-013.6, FR-012.6, FR-012.9, NFR-010.2).
func TestAgyCancelAndLimits(t *testing.T) {
	init := fake.AgyFixture("plain")[0]
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Lines: []string{init}, Hang: true, IgnoreSignals: true}}}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(300 * time.Millisecond); cancel() }()
	start := time.Now()
	if o := e.a.Run(ctx, request(t, "r1"), nil); o.Err != backend.ErrCanceled || time.Since(start) > 5*time.Second {
		t.Fatalf("cancel: %v after %s", o.Err, time.Since(start))
	}
	req := request(t, "r2")
	req.Idle = 300 * time.Millisecond
	if o := e.a.Run(context.Background(), req, nil); o.Err != backend.ErrIdle {
		t.Fatalf("idle: %v", o.Err)
	}
	req = request(t, "r3")
	req.Timeout = 400 * time.Millisecond
	if o := e.a.Run(context.Background(), req, nil); o.Err != backend.ErrTimeout {
		t.Fatalf("timeout: %v", o.Err)
	}
	e = setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", StopAfter: 3, ExitCode: 3, Stderr: "SECRET-STDERR\n"}}}, nil)
	o, _ := run(e, request(t, "r4"))
	if o.Failure == nil || o.Failure.Status != 500 || strings.Contains(o.Failure.Message, "SECRET-STDERR") || !strings.Contains(e.log.String(), "SECRET-STDERR") {
		t.Fatalf("crash: %+v", o.Failure)
	}
	e = setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", BigLineBytes: 2 << 20}}}, nil)
	if o, _ := run(e, request(t, "r5")); o.Err != backend.ErrLineTooLong {
		t.Fatalf("big line: %v", o.Err)
	}
}

// NFR-011.1: a run whose result arrived returns soon, also when agy does not exit after it.
func TestAgyResultDoesNotWait(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", Hang: true, IgnoreSignals: true}}}, nil)
	start := time.Now()
	o, _ := run(e, request(t, "r1"))
	if o.Err != nil || o.Failure != nil || o.FinalText != "OK\n" {
		t.Fatalf("%v %+v", o.Err, o.Failure)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("the run took %s after its result", d)
	}
}

// FR-036.4: the effort level replaces the level in the model name, and when the model does not have
// it, the run uses the nearest one and reports it.
func TestFR036_4_EffortLevels(t *testing.T) {
	refusal := `{"event":"result","result":{"conversation_id":"00000000-0000-0000-0000-000000000000","status":"ERROR","error":"invalid model selection (--model \"gemini-4-neon\" --effort \"max\"): gemini-4-neon has no \"max\" effort (available: low, medium, high, xhigh)"}}`
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Lines: []string{refusal}, ExitCode: 1}, {Fixture: "plain"}}}, nil)
	req := request(t, "r1", prompt.Block{"type": "text", "text": "Hi"})
	req.Model, req.Effort = "gemini-4-neon-low", "max"
	var started []string
	out := e.a.Run(context.Background(), req, func(ev backend.Event) {
		if ev.Kind == backend.EventStarted {
			started = append(started, ev.Effort)
		}
	})
	if out.Failure != nil || out.Effort != "xhigh" || !slices.Equal(started, []string{"xhigh"}) {
		t.Fatalf("%+v %q", out, started)
	}
	ec := fake.Echoes(t, e.link)
	for i, level := range []string{"max", "xhigh"} {
		a := strings.Join(ec[i].Args, " ")
		if !strings.Contains(a, "--model gemini-4-neon --effort "+level) {
			t.Fatalf("start %d: %s", i, a)
		}
	}
}

// FR-038.7: an image run allows the image generator only, returns the image file of its conversation,
// and deletes the conversation folder.
func TestFR038_7_Image(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "image"}}}, nil)
	brain := e.a.brainDir("00000000-0000-0000-0000-000000000000")
	os.MkdirAll(brain, 0o700)
	jpg := []byte("\xff\xd8\xff\xe0 a jpeg")
	os.WriteFile(filepath.Join(brain, "red_circle.jpg"), jpg, 0o600)
	os.WriteFile(filepath.Join(brain, "notes.txt"), []byte("not an image"), 0o600)
	req := request(t, "r1", prompt.Block{"type": "text", "text": "A red circle"})
	req.Image = true
	out := e.a.Run(context.Background(), req, nil)
	if out.Err != nil || out.Failure != nil || out.Image == nil || out.Image.MediaType != "image/jpeg" || !bytes.Equal(out.Image.Data, jpg) {
		t.Fatalf("%+v", out)
	}
	var pol Policy
	if err := json.Unmarshal([]byte(fake.Echoes(t, e.link)[0].FileText[policyFile]), &pol); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		tool string
		args map[string]any
		ok   bool
	}{
		{"invoke_subagent", map[string]any{"TypeName": "image-generator"}, true},
		{"generate_image", map[string]any{"ImageName": "x"}, true},
		{"invoke_subagent", map[string]any{"TypeName": "browser"}, false},
		{"invoke_subagent", nil, false},
		{"run_command", nil, false},
		{"read_file", map[string]any{"Path": "/etc/hosts"}, false},
	} {
		if ok, why := pol.Decide(tc.tool, tc.args); ok != tc.ok {
			t.Errorf("%s %v: %v %s", tc.tool, tc.args, ok, why)
		}
	}
	if !e.a.Drain(5 * time.Second) {
		t.Fatal("the deletion did not end")
	}
	if _, err := os.Stat(brain); !os.IsNotExist(err) {
		t.Fatal("the conversation folder is left (NFR-010.1)")
	}
}

// FR-047.7: no agy run starts on Windows.
func TestFR047_7_NoRunOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("only on Windows")
	}
	out := New(Config{Path: `C:\none\agy.exe`}).Run(context.Background(), &backend.Request{ID: "r1"}, nil)
	if out.Failure == nil || out.Failure.Status != 400 || out.Err != nil {
		t.Fatalf("%+v %v", out.Failure, out.Err)
	}
}
