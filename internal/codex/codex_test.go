package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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
	c    *Codex
	link string
	home string
	runs string
	log  *syncBuf
}

// GuardFake stops a test that would start the real codex, because a live run spends plan quota.
func guardFake(t *testing.T, path string) {
	t.Helper()
	home, _ := os.UserHomeDir()
	realCodex, _ := filepath.EvalSymlinks(filepath.Join(home, ".local", "bin", "codex"))
	got, _ := filepath.EvalSymlinks(path)
	if path == filepath.Join(home, ".local", "bin", "codex") || (realCodex != "" && got == realCodex) {
		t.Fatal("tests must not start the real codex (NFR-008.4)")
	}
}

func setup(t *testing.T, sc fake.Scenario, mod func(*Config)) *env {
	t.Helper()
	dir := t.TempDir()
	link := fake.InstallCodex(t, dir, sc)
	home := filepath.Join(dir, "codex-home")
	os.MkdirAll(home, 0o700)
	lb := &syncBuf{}
	cfg := Config{Path: link, Home: home, EnvAllowlist: []string{"HOME", "PATH", "LANG", "TMPDIR", "OPENAI_API_KEY", "CODEX_HOME"},
		RunsDir: filepath.Join(dir, "runs"), CancelGrace: 200 * time.Millisecond, MaxLineBytes: 1 << 20, Version: "0.2.0",
		CanaryFile: filepath.Join(dir, "canary.json"), Log: slog.New(slog.NewJSONHandler(lb, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	if mod != nil {
		mod(&cfg)
	}
	guardFake(t, cfg.Path)
	t.Cleanup(func() {
		if n := fake.Processes(link); n > 0 {
			t.Errorf("%d codex processes left after the test (NFR-010.2)", n)
		}
	})
	return &env{c: New(cfg), link: link, home: home, runs: filepath.Join(dir, "runs", "codex"), log: lb}
}

func request(t *testing.T, id string, blocks ...prompt.Block) *backend.Request {
	t.Helper()
	if len(blocks) == 0 {
		blocks = []prompt.Block{{"type": "text", "text": "Hi"}}
	}
	in, err := encode(context.Background(), blocks)
	if err != nil {
		t.Fatal(err)
	}
	return &backend.Request{ID: id, Model: "gpt-6-luna", System: "Reply with OK.", Input: in, Timeout: 20 * time.Second, Idle: 10 * time.Second}
}

func run(e *env, req *backend.Request) (*backend.Outcome, []backend.Event) {
	var evs []backend.Event
	o := e.c.Run(context.Background(), req, func(ev backend.Event) { evs = append(evs, ev) })
	return o, evs
}

// clean is the recorded app-server turn without the MCP server lines of the owner's codex home.
func clean() []string {
	return fake.Drop(fake.CodexFixture("appserver_turn"), func(m map[string]any) bool { return m["method"] == "mcpServer/startupStatus/updated" })
}

// edit changes the params of the lines with the method.
func edit(lines []string, method string, f func(p map[string]any)) []string {
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		var m map[string]any
		if json.Unmarshal([]byte(l), &m) == nil && m["method"] == method {
			f(m["params"].(map[string]any))
			b, _ := json.Marshal(m)
			l = string(b)
		}
		out = append(out, l)
	}
	return out
}

// insertBefore puts lines before the first line with the method.
func insertBefore(lines []string, method string, add ...string) []string {
	var out []string
	done := false
	for _, l := range lines {
		if !done && strings.Contains(l, `"method":"`+method+`"`) {
			out = append(out, add...)
			done = true
		}
		out = append(out, l)
	}
	return out
}

func reqs(t *testing.T, e *env) []fake.CodexRequest { return fake.CodexRequests(t, e.link, 0) }

func methods(rs []fake.CodexRequest) []string {
	var out []string
	for _, r := range rs {
		out = append(out, r.Method)
	}
	return out
}

func params(t *testing.T, rs []fake.CodexRequest, method string) map[string]any {
	t.Helper()
	for _, r := range rs {
		if r.Method == method {
			var p map[string]any
			json.Unmarshal(r.Params, &p)
			return p
		}
	}
	t.Fatalf("no %s request in %v", method, methods(rs))
	return nil
}

func argPairs(args []string) map[string]bool {
	m := map[string]bool{}
	for i := 0; i+1 < len(args); i++ {
		m[args[i]+" "+args[i+1]] = true
	}
	return m
}

// FR-026.1: WHEN a codex run starts, THE system SHALL start the executable at the configured absolute
// codex path, one process per request.
// FR-026.2: WHEN a codex run starts, THE system SHALL set CODEX_HOME to the codex home folder from
// the config.
// FR-026.3: (in the run) the API keys and an inherited CODEX_HOME do not reach the run, even when
// the allowlist names them.
func TestFR026_1_2_3_ProcessPathHomeAndEnv(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-test")
	t.Setenv("CODEX_HOME", "/somewhere/.codex")
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Lines: clean()}}}, nil)
	for i := 0; i < 2; i++ {
		if o, _ := run(e, request(t, "r"+strconv.Itoa(i))); o.Err != nil || o.Failure != nil {
			t.Fatalf("run %d: %v %v", i, o.Err, o.Failure)
		}
	}
	ec := fake.Echoes(t, e.link)
	if fake.Starts(e.link) != 2 || len(ec) != 2 || ec[0].Argv0 != e.link || ec[0].Args[0] != "app-server" {
		t.Fatalf("starts %d, echo %+v", fake.Starts(e.link), ec)
	}
	if ec[0].Env["CODEX_HOME"] != e.home {
		t.Fatalf("CODEX_HOME %q", ec[0].Env["CODEX_HOME"])
	}
	if _, ok := ec[0].Env["OPENAI_API_KEY"]; ok {
		t.Fatal("OPENAI_API_KEY reached the run")
	}
}

// FR-026.4: THE system SHALL NOT read, copy, store, or send auth.json or any other credential file
// or Keychain item of the Codex CLI.
func TestFR026_4_NoCredentialAccessInSource(t *testing.T) {
	// The token names are JSON keys of the codex credential file. CODEX_ACCESS_TOKEN of the removal
	// list (FR-026.3) is an environment name and does not match.
	bad := regexp.MustCompile(`(?i:auth\.json|keychain|find-generic-password|security\s+find-|oauth_creds)|"(access|refresh|id)_token"`)
	n := 0
	filepath.Walk(filepath.Join("..", ".."), func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		n++
		b, _ := os.ReadFile(p)
		if strings.HasSuffix(filepath.ToSlash(p), "internal/signin/signin.go") {
			// It names the file for a link (FR-044.1), and its own test shows that it opens no file.
			b = bytes.ReplaceAll(b, []byte(`"auth.json"`), nil)
		}
		if m := bad.Find(b); m != nil {
			t.Errorf("%s contains %q", p, m)
		}
		return nil
	})
	if n < 10 {
		t.Fatalf("scanned only %d files", n)
	}
}

// FR-026.5: IF a codex run reports an authentication mode other than chatgpt, THEN THE system SHALL
// stop the run and return HTTP 500 with type api_error and the mode.
func TestFR026_5_AuthModeNotChatGPT(t *testing.T) {
	lines := edit(clean(), "account/updated", func(p map[string]any) { p["authMode"] = "apikey" })
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Lines: lines, LineDelayMS: 5}}}, nil)
	o, _ := run(e, request(t, "r1"))
	if o.Failure == nil || o.Failure.Status != 500 || o.Failure.Type != "api_error" || !strings.Contains(o.Failure.Message, `"apikey"`) {
		t.Fatalf("failure %+v err %v", o.Failure, o.Err)
	}
	for _, ev := range o.Texts {
		if strings.Contains(ev, "thirty") {
			t.Fatal("the run went on to the end")
		}
	}
}

// FR-026.6: WHEN a codex run starts, THE system SHALL make the conversation ephemeral.
// FR-027.1: pure mode turns off the instruction files, skills, sub-agents, memories, apps, plugins,
// hooks, goals, the shell tool, code mode, image generation, web search, and the instructions, with
// the read-only sandbox and no approvals.
// FR-027.2: the system text of FR-004.5 is the base instructions.
// FR-027.6: the prompt goes through standard input, not as a command-line argument.
// FR-030.5: WHEN a codex request has output_config.effort, THE system SHALL pass the value as the
// reasoning effort of the run.
// FR-026.8: the shell snapshot and the login shell are off.
func TestFR026_6_FR027_1_PureThreadSettings(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Lines: clean()}}}, nil)
	req := request(t, "r1", prompt.Block{"type": "text", "text": "SECRET-PROMPT-TEXT"})
	req.Effort = "low"
	if o, _ := run(e, req); o.Err != nil || o.Failure != nil {
		t.Fatalf("%v %v", o.Err, o.Failure)
	}
	rs := reqs(t, e)
	if got := strings.Join(methods(rs), ","); got != "initialize,initialized,account/rateLimits/read,thread/start,turn/start" {
		t.Fatalf("requests %s", got)
	}
	tp := params(t, rs, "thread/start")
	if tp["ephemeral"] != true || tp["sandbox"] != "read-only" || tp["approvalPolicy"] != "never" || tp["baseInstructions"] != "Reply with OK." || tp["model"] != "gpt-6-luna" {
		t.Fatalf("thread/start %v", tp)
	}
	if _, ok := tp["developerInstructions"]; ok {
		t.Fatal("pure mode sent developer instructions")
	}
	up := params(t, rs, "turn/start")
	in, _ := json.Marshal(up["input"])
	if up["effort"] != "low" || !strings.Contains(string(in), "SECRET-PROMPT-TEXT") { // FR-030.5
		t.Fatalf("turn/start %v", up)
	}
	ip := params(t, rs, "initialize")
	if ci := ip["clientInfo"].(map[string]any); ci["name"] != "modeltap" {
		t.Fatalf("clientInfo %v", ci)
	}
	args := fake.Echoes(t, e.link)[0].Args
	if strings.Contains(strings.Join(args, " "), "SECRET-PROMPT-TEXT") || strings.Contains(strings.Join(args, " "), "Reply with OK.") {
		t.Fatal("prompt or system text on the command line (FR-027.6, FR-004.5)")
	}
	pairs := argPairs(args)
	for _, want := range []string{"-c project_doc_max_bytes=0", "-c skills.include_instructions=false", "-c cloud.skills.enabled=false",
		"-c agents.enabled=false", `-c web_search="disabled"`, "-c include_environment_context=false", "-c include_permissions_instructions=false",
		"-c include_collaboration_mode_instructions=false", "-c include_apps_instructions=false", `-c approval_policy="never"`,
		"--disable shell_tool", "--disable code_mode_host", "--disable memories", "--disable apps", "--disable plugins", "--disable hooks",
		"--disable goals", "--disable image_generation", "--disable standalone_web_search",
		"--disable shell_snapshot", "-c allow_login_shell=false"} { // FR-026.8
		if !pairs[want] {
			t.Errorf("argument %q missing", want)
		}
	}
}

// FR-026.7: THE system SHALL NOT start a Codex login flow. A sign-in or approval request of the
// server gets a refusal.
func TestFR026_7_NoLoginFlow(t *testing.T) {
	lines := insertBefore(clean(), "turn/completed", `{"id":99,"method":"account/chatgptAuthTokens/refresh","params":{}}`)
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Lines: lines}}}, nil)
	run(e, request(t, "r1"))
	var answered bool
	for _, r := range reqs(t, e) {
		if strings.HasPrefix(r.Method, "account/login") || strings.HasPrefix(r.Method, "account/chatgptAuthTokens") {
			t.Fatalf("modeltap sent %s", r.Method)
		}
		if string(r.ID) == "99" && r.Method == "" {
			answered = true
		}
	}
	if !answered {
		t.Fatal("the server request got no answer")
	}
	if !strings.Contains(e.log.String(), "account/chatgptAuthTokens/refresh") {
		t.Fatal("the declined request is not in the process log")
	}
}

// FR-026.9: WHEN a codex run emits an error item or a warning notification, THE system SHALL write it
// to the process log and go on.
func TestFR026_9_WarningsAndErrorItemsLogged(t *testing.T) {
	lines := insertBefore(clean(), "turn/started", `{"method":"error","params":{"error":{"message":"SOFT-ERROR-ITEM"},"willRetry":true}}`)
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Lines: lines}}}, nil)
	o, _ := run(e, request(t, "r1"))
	if o.Err != nil || o.Failure != nil || !strings.HasPrefix(o.FinalText, "one, two") {
		t.Fatalf("%v %+v %q", o.Err, o.Failure, o.FinalText)
	}
	for _, want := range []string{"Code Mode is unavailable", "SOFT-ERROR-ITEM"} {
		if !strings.Contains(e.log.String(), want) {
			t.Fatalf("process log lacks %q", want)
		}
	}
}

// FR-026.10: WHEN a codex run starts, THE system SHALL put the run folder path in the command-line
// arguments, so that FR-013.4 finds a codex run of an earlier modeltap process.
// FR-027.3: the working folder is a new empty run folder, deleted after the run.
func TestFR026_10_FR027_3_RunFolder(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Lines: clean()}}}, nil)
	run(e, request(t, "r1"))
	ec := fake.Echoes(t, e.link)[0]
	dir := filepath.Join(e.runs, "r1")
	real, _ := filepath.EvalSymlinks(filepath.Dir(dir))
	if ec.Cwd != dir && ec.Cwd != filepath.Join(real, "r1") {
		t.Fatalf("cwd %s, want %s", ec.Cwd, dir)
	}
	if ec.CwdMode != fake.Mode(0o700) {
		t.Fatalf("run folder mode %o", ec.CwdMode)
	}
	for f := range ec.Files {
		if f != "pgid" {
			t.Fatalf("run folder has %s at start", f)
		}
	}
	if !strings.Contains(strings.Join(ec.Args, " "), strings.Trim(strconv.Quote(filepath.Join(dir, "log")), `"`)) {
		t.Fatalf("run folder not on the command line: %v", ec.Args)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("run folder left after the run")
	}
}

// FR-013.4 for codex (FR-026.10): CleanStale ends a codex run of an earlier modeltap process, and
// leaves a reused group ID alone.
func TestFR026_10_StaleCodexRunEnded(t *testing.T) {
	fake.NotOnWindows(t, "a run ends with modeltap there, so no run is left")
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Lines: clean(), Hang: true, IgnoreSignals: true}}}, nil)
	start := func(args ...string) *exec.Cmd {
		cmd := exec.Command(e.link, args...)
		sys.Prepare(cmd)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		go cmd.Wait()
		return cmd
	}
	stale := filepath.Join(e.runs, "old-run")
	os.MkdirAll(stale, 0o700)
	old := start(appServerArgs(stale, nil, false)...)
	t.Cleanup(func() { fake.KillGroup(old.Process.Pid) })
	os.WriteFile(filepath.Join(stale, "pgid"), []byte(strconv.Itoa(old.Process.Pid)), 0o600)
	other := start("app-server", "-c", `log_dir="/elsewhere/log"`)
	t.Cleanup(func() { fake.KillGroup(other.Process.Pid) })
	reused := filepath.Join(e.runs, "reused-run")
	os.MkdirAll(reused, 0o700)
	os.WriteFile(filepath.Join(reused, "pgid"), []byte(strconv.Itoa(other.Process.Pid)), 0o600)
	time.Sleep(200 * time.Millisecond)
	if n := e.c.CleanStale(); n != 1 {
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

// FR-027.4: IF a pure-mode codex run emits an item for a command, a file change, an MCP tool call,
// a web search, a sub-agent, or another tool call, THEN THE system SHALL stop the run and return
// HTTP 500 with type api_error and the item type.
func TestFR027_4_ToolItemStopsPureRun(t *testing.T) {
	for _, typ := range []string{"commandExecution", "fileChange", "mcpToolCall", "webSearch", "collabAgentToolCall", "dynamicToolCall"} {
		item := `{"method":"item/started","params":{"item":{"type":"` + typ + `","id":"item_tool_1"},"threadId":"thr_fake_1","turnId":"turn_fake_1"}}`
		lines := insertBefore(clean(), "item/agentMessage/delta", item)
		e := setup(t, fake.Scenario{Runs: []fake.Run{{Lines: lines, LineDelayMS: 3}}}, nil)
		o, _ := run(e, request(t, "r1"))
		if o.Failure == nil || o.Failure.Status != 500 || o.Failure.Type != "api_error" || !strings.Contains(o.Failure.Message, typ) {
			t.Fatalf("%s: failure %+v err %v", typ, o.Failure, o.Err)
		}
	}
}

// FR-027.5: IF a pure-mode codex run starts an MCP server, THEN THE system SHALL stop the run and
// return HTTP 500 with type api_error and the server name. The recorded run started node_repl.
func TestFR027_5_MCPServerStopsRun(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "appserver_turn", LineDelayMS: 3}}}, nil)
	o, _ := run(e, request(t, "r1"))
	if o.Failure == nil || o.Failure.Status != 500 || !strings.Contains(o.Failure.Message, "node_repl") {
		t.Fatalf("failure %+v err %v", o.Failure, o.Err)
	}
	if slices.Contains(methods(reqs(t, e)), "turn/start") && strings.Contains(o.FinalText, "thirty") {
		t.Fatal("the run went on to the end")
	}
}

// Cancel, time limits, and leftover processes for codex runs (FR-013.1, FR-013.3, FR-013.6, NFR-010.2).
func TestCodexCancelAndLimits(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Lines: clean(), StopAfter: 8, Hang: true, IgnoreSignals: true}}}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(300 * time.Millisecond); cancel() }()
	start := time.Now()
	o := e.c.Run(ctx, request(t, "r1"), nil)
	if o.Err != backend.ErrCanceled || time.Since(start) > 5*time.Second {
		t.Fatalf("cancel: %v after %s", o.Err, time.Since(start))
	}
	req := request(t, "r2")
	req.Idle = 300 * time.Millisecond
	if o := e.c.Run(context.Background(), req, nil); o.Err != backend.ErrIdle {
		t.Fatalf("idle: %v", o.Err)
	}
	req = request(t, "r3")
	req.Timeout = 400 * time.Millisecond
	if o := e.c.Run(context.Background(), req, nil); o.Err != backend.ErrTimeout {
		t.Fatalf("timeout: %v", o.Err)
	}
}

// A crash in the middle of the turn gives HTTP 500, and the error output goes to the process log only
// (FR-012.6, FR-012.10). A line past the limit stops the run (FR-012.9).
func TestCodexCrashAndBigLine(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Lines: clean(), StopAfter: 20, ExitCode: 3, Stderr: "SECRET-STDERR\n"}}}, nil)
	o, _ := run(e, request(t, "r1"))
	if o.Failure == nil || o.Failure.Status != 500 || strings.Contains(o.Failure.Message, "SECRET-STDERR") || !strings.Contains(e.log.String(), "SECRET-STDERR") {
		t.Fatalf("crash: %+v", o.Failure)
	}
	e = setup(t, fake.Scenario{Runs: []fake.Run{{Lines: clean(), BigLineBytes: 2 << 20}}}, nil)
	if o, _ := run(e, request(t, "r2")); o.Err != backend.ErrLineTooLong {
		t.Fatalf("big line: %v", o.Err)
	}
}

// NFR-011.1: a finished turn returns at once, also when the app-server does not exit after its
// standard input closes.
func TestCodexFinishedTurnDoesNotWait(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Lines: clean(), Hang: true, IgnoreSignals: true}}}, nil)
	start := time.Now()
	o, _ := run(e, request(t, "r1"))
	if o.Err != nil || o.Failure != nil || !strings.HasSuffix(o.FinalText, "thirty") {
		t.Fatalf("%v %+v", o.Err, o.Failure)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("the run took %s after a completed turn", d)
	}
}
