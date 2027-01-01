package runner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"modeltap/internal/fake"
	"modeltap/internal/streamjson"
	"modeltap/internal/sys"
)

func TestMain(m *testing.M) {
	fake.MainIfFake()
	os.Exit(m.Run())
}

type env struct {
	r    *Runner
	link string
	runs string
}

func setup(t *testing.T, sc fake.Scenario, mod func(*Config)) env {
	t.Helper()
	dir := t.TempDir()
	link := fake.Install(t, dir, sc)
	if link == "/opt/homebrew/bin/claude" {
		t.Fatal("tests must not start the real claude (NFR-008.1)")
	}
	cfg := Config{
		ClaudePath:   link,
		ProfileDir:   filepath.Join(dir, "profile"),
		EnvAllowlist: []string{"HOME", "PATH", "LANG", "TMPDIR"},
		RunsDir:      filepath.Join(dir, "data", "runs"),
		CancelGrace:  200 * time.Millisecond,
		MaxLineBytes: 32 << 20,
	}
	if mod != nil {
		mod(&cfg)
	}
	return env{r: New(cfg), link: link, runs: cfg.RunsDir}
}

func spec(id string) Spec {
	return Spec{ID: id, Model: "claude-haiku-5-5", System: "Reply with OK.", Stdin: []byte(`{"type":"user","message":{"role":"user","content":[{"type":"text","text":"Hi"}]}}` + "\n"), Timeout: 10 * time.Second, Idle: 5 * time.Second}
}

func collect(t *testing.T, e env, s Spec) ([]*streamjson.Event, Result, error) {
	t.Helper()
	var evs []*streamjson.Event
	res, err := e.r.Run(context.Background(), s, func(ev *streamjson.Event) error { evs = append(evs, ev); return nil })
	return evs, res, err
}

func count(t *testing.T, link string) int {
	t.Helper()
	return fake.Processes(link)
}

func waitNone(t *testing.T, link string, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if count(t, link) == 0 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%d run processes left after %v", count(t, link), within)
}

func echo(t *testing.T, e env) fake.Echo {
	t.Helper()
	ec := fake.Echoes(t, e.link)
	if len(ec) != 1 {
		t.Fatalf("%d starts", len(ec))
	}
	return ec[0]
}

func hasArgs(args []string, want ...string) bool {
	for i := 0; i+len(want) <= len(args); i++ {
		ok := true
		for j := range want {
			if args[i+j] != want[j] {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// FR-003.1: the run starts the configured absolute path.
func TestFR003_1_StartsConfiguredPath(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, nil)
	if _, _, err := collect(t, e, spec("r1")); err != nil {
		t.Fatal(err)
	}
	if ec := echo(t, e); ec.Argv0 != e.link || !filepath.IsAbs(ec.Argv0) {
		t.Fatalf("argv0 %q", ec.Argv0)
	}
}

// FR-003.2: CLAUDE_CONFIG_DIR is the profile folder, or unset for "default".
func TestFR003_2_ConfigDirFromProfile(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, nil)
	t.Setenv("CLAUDE_CONFIG_DIR", "/somewhere/else")
	collect(t, e, spec("r1"))
	if got := echo(t, e).Env["CLAUDE_CONFIG_DIR"]; got != e.r.cfg.ProfileDir {
		t.Fatalf("CLAUDE_CONFIG_DIR %q", got)
	}
	e = setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, func(c *Config) { c.ProfileDir = ""; c.EnvAllowlist = append(c.EnvAllowlist, "CLAUDE_CONFIG_DIR") })
	collect(t, e, spec("r2"))
	if v, ok := echo(t, e).Env["CLAUDE_CONFIG_DIR"]; ok {
		t.Fatalf("CLAUDE_CONFIG_DIR set to %q for the default profile", v)
	}
}

// FR-003.3: the child gets only the allowlisted variables.
func TestFR003_3_OnlyAllowlistedEnv(t *testing.T) {
	t.Setenv("MODELTAP_TEST_PRIVATE", "secret")
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, nil)
	collect(t, e, spec("r1"))
	allowed := map[string]bool{"HOME": true, "PATH": true, "LANG": true, "TMPDIR": true, "CLAUDE_CONFIG_DIR": true, "CLAUDE_CODE_DISABLE_FILE_MENTIONS": true}
	for _, k := range append(sys.NeededEnv, "HOMEDRIVE", "HOMEPATH") { // Windows needs these in every process
		allowed[k] = sys.NeededEnv != nil
	}
	for k := range echo(t, e).Env {
		if !allowed[sys.EnvName(k)] && k != "__CF_USER_TEXT_ENCODING" { // macOS adds this one to every process
			t.Fatalf("variable %s is not on the allowlist", k)
		}
	}
}

// FR-003.4: the API key, token, base URL, and Claude Code session variables are removed.
func TestFR003_4_RemovedVariables(t *testing.T) {
	for _, k := range RemovedEnv {
		t.Setenv(k, "x")
	}
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, func(c *Config) { c.EnvAllowlist = append(c.EnvAllowlist, RemovedEnv...) })
	collect(t, e, spec("r1"))
	env := echo(t, e).Env
	for _, k := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL", "CLAUDE_CODE_OAUTH_TOKEN", "CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT"} {
		if _, ok := env[k]; ok {
			t.Fatalf("%s reached the run", k)
		}
	}
}

// FR-003.5: no modeltap source reads the Keychain or a Claude Code credential file.
func TestFR003_5_NoCredentialAccessInSource(t *testing.T) {
	root := filepath.Join("..", "..")
	bad := regexp.MustCompile(`(?i)(find-generic-password|security\s+find-|keychain|\.credentials\.json|oauthAccount|claudeAiOauth|accessToken|refreshToken)`)
	n := 0
	filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		n++
		b, _ := os.ReadFile(p)
		if m := bad.Find(b); m != nil {
			t.Errorf("%s contains %q", p, m)
		}
		return nil
	})
	if n < 5 {
		t.Fatalf("scanned only %d files", n)
	}
}

// FR-003.8: no candidate variable of FR-003.8 is set until a test confirms its effect.
func TestFR003_8_NoUntestedExtraVariables(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, nil)
	collect(t, e, spec("r1"))
	env := echo(t, e).Env
	for _, k := range []string{"NO_COLOR", "CLAUDE_CODE_DISABLE_BACKGROUND_TASKS", "CLAUDE_CODE_SKIP_PROMPT_HISTORY", "CLAUDE_AGENT_SDK_DISABLE_BUILTIN_AGENTS"} {
		if _, ok := env[k]; ok {
			t.Fatalf("%s is set", k)
		}
	}
}

// FR-003.9: the run is a print-mode run with piped input, never a login flow.
func TestFR003_9_NoLoginFlow(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, nil)
	collect(t, e, spec("r1"))
	ec := echo(t, e)
	if ec.Args[0] != "-p" {
		t.Fatalf("first argument %q", ec.Args[0])
	}
	for _, a := range ec.Args {
		if a == "login" || a == "setup-token" || a == "/login" {
			t.Fatalf("argument %q", a)
		}
	}
	if !strings.HasPrefix(ec.Stdin, `{"type":"user"`) {
		t.Fatal("standard input is not the stream-json message")
	}
}

// FR-004.1: pure mode passes --tools "", --strict-mcp-config, --disable-slash-commands, --no-session-persistence.
func TestFR004_1_PureModeFlags(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, nil)
	s := spec("r1")
	s.Effort = "low"
	s.JSONSchema = []byte(`{"type":"object"}`)
	collect(t, e, s)
	a := echo(t, e).Args
	for _, want := range [][]string{{"--tools", ""}, {"--strict-mcp-config"}, {"--disable-slash-commands"}, {"--no-session-persistence"},
		{"--input-format", "stream-json"}, {"--output-format", "stream-json"}, {"--verbose"}, {"--include-partial-messages"},
		{"--model", "claude-haiku-5-5"}, {"--effort", "low"}, {"--json-schema", `{"type":"object"}`}} {
		if !hasArgs(a, want...) {
			t.Fatalf("missing %q in %q", want, a)
		}
	}
	for _, no := range []string{"--fallback-model", "--bare", "--append-system-prompt", "--system-prompt", "--dangerously-skip-permissions"} {
		if hasArgs(a, no) {
			t.Fatalf("has %s", no)
		}
	}
}

// FR-004.2: pure mode turns off CLAUDE.md, memory, hooks, and plugins with --safe-mode and --setting-sources "".
func TestFR004_2_SafeModeAndNoSettingSources(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, nil)
	collect(t, e, spec("r1"))
	a := echo(t, e).Args
	if !hasArgs(a, "--safe-mode") || !hasArgs(a, "--setting-sources", "") {
		t.Fatalf("%q", a)
	}
}

// FR-004.3: the run folder is new and under the data folder, with mode 0700 and files with mode 0600.
func TestFR004_3_RunFolderModes(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, nil)
	collect(t, e, spec("r1"))
	ec := echo(t, e)
	want, _ := filepath.EvalSymlinks(e.runs)
	if got, _ := filepath.EvalSymlinks(filepath.Dir(ec.Cwd)); got != want && filepath.Dir(ec.Cwd) != want {
		t.Fatalf("cwd %s not under %s", ec.Cwd, want)
	}
	if ec.CwdMode != fake.Mode(0o700) {
		t.Fatalf("folder mode %o", ec.CwdMode)
	}
	if len(ec.Files) == 0 {
		t.Fatal("no files seen")
	}
	for name, mode := range ec.Files {
		if mode != fake.Mode(0o600) {
			t.Fatalf("%s mode %o", name, mode)
		}
	}
}

// FR-004.4: the run folder is deleted after the run, also after a failed run.
func TestFR004_4_RunFolderDeleted(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}, {Fixture: "plain", StopAfter: 3, ExitCode: 1}}}, nil)
	collect(t, e, spec("r1"))
	collect(t, e, spec("r2"))
	ents, _ := os.ReadDir(e.runs)
	if len(ents) != 0 {
		t.Fatalf("%d run folders left", len(ents))
	}
}

// FR-004.5: the system text goes in a file passed with --system-prompt-file, not as an argument.
func TestFR004_5_SystemPromptFile(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, nil)
	s := spec("r1")
	s.System = "A\n\nB"
	collect(t, e, s)
	ec := echo(t, e)
	var path string
	for i, a := range ec.Args {
		if a == "--system-prompt-file" {
			path = ec.Args[i+1]
		}
		if a == "A\n\nB" {
			t.Fatal("system text is an argument")
		}
	}
	if ec.FileText[path] != "A\n\nB" {
		t.Fatalf("file %q has %q", path, ec.FileText[path])
	}
}

// FR-012.7: an event of an unknown type is skipped, and the run goes on.
func TestFR012_7_RunSkipsUnknownEvents(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", BigLineBytes: 1024}}}, nil)
	evs, _, err := collect(t, e, spec("r1"))
	if err != nil || evs[len(evs)-1].Type != "result" {
		t.Fatalf("%v", err)
	}
	for _, ev := range evs {
		if ev.Type == "fake_big" {
			t.Fatal("unknown event passed on")
		}
	}
}

// FR-012.8: a 2 MiB line is parsed within the default 32 MiB line limit.
func TestFR012_8_TwoMiBLineInRun(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", BigLineBytes: 2 << 20}}}, nil)
	if _, _, err := collect(t, e, spec("r1")); err != nil {
		t.Fatal(err)
	}
}

// FR-012.9: a line over the limit ends the run.
func TestFR012_9_LineOverLimitEndsRun(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", BigLineBytes: 2 << 20, Hang: true}}}, func(c *Config) { c.MaxLineBytes = 1 << 20 })
	start := time.Now()
	_, _, err := collect(t, e, spec("r1"))
	if !errors.Is(err, streamjson.ErrLineTooLong) {
		t.Fatalf("err %v", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("run not ended quickly")
	}
	waitNone(t, e.link, 2*time.Second)
}

// FR-012.6: the end of the error output is kept for the process log.
func TestFR012_6_StderrTailKept(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", StopAfter: 3, ExitCode: 2, Stderr: strings.Repeat("x", 9000) + "THE END"}}}, nil)
	_, res, _ := collect(t, e, spec("r1"))
	if res.ExitCode != 2 || !strings.HasSuffix(res.Stderr, "THE END") || len(res.Stderr) > 4096 {
		t.Fatalf("exit %d stderr %d bytes", res.ExitCode, len(res.Stderr))
	}
}

// FR-013.1: a cancel sends SIGINT, then SIGTERM and SIGKILL to the process group.
func TestFR013_1_CancelEndsProcessGroup(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", StopAfter: 2, Hang: true, IgnoreSignals: true, SpawnChild: true}}}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	got := make(chan struct{}, 1)
	var err error
	done := make(chan struct{})
	go func() {
		_, err = e.r.Run(ctx, spec("r1"), func(ev *streamjson.Event) error { got <- struct{}{}; return nil })
		close(done)
	}()
	<-got
	if count(t, e.link) < 2 {
		t.Fatalf("want the run and its child, have %d processes", count(t, e.link))
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("run did not end")
	}
	if !errors.Is(err, ErrCanceled) {
		t.Fatalf("err %v", err)
	}
	waitNone(t, e.link, 2*time.Second)
}

// NFR-002.2: a fake run that ignores SIGINT and SIGTERM leaves 0 processes 10 seconds after a cancel.
func TestNFR002_2_NoProcessesAfterCancelOfStubbornRun(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", StopAfter: 1, Hang: true, IgnoreSignals: true, SpawnChild: true}}}, func(c *Config) { c.CancelGrace = 3 * time.Second })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	started := make(chan struct{}, 1)
	go func() {
		e.r.Run(ctx, spec("r1"), func(*streamjson.Event) error { started <- struct{}{}; return nil })
		close(done)
	}()
	<-started
	cancel()
	waitNone(t, e.link, 10*time.Second)
	<-done
}

// NFR-002.1: cancelled runs leave 0 processes (a short version of the 50-request measurement in internal/server).
func TestNFR002_1_NoProcessesAfterCancels(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", StopAfter: 1, Hang: true}}}, nil)
	for i := 0; i < 5; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		started := make(chan struct{}, 1)
		done := make(chan struct{})
		go func() {
			e.r.Run(ctx, spec("c"+strconv.Itoa(i)), func(*streamjson.Event) error { started <- struct{}{}; return nil })
			close(done)
		}()
		<-started
		cancel()
		<-done
	}
	waitNone(t, e.link, 5*time.Second)
}

// FR-013.3: a run past its time limit ends with ErrTimeout.
func TestFR013_3_TimeLimit(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", LineDelayMS: 100}}}, nil)
	s := spec("r1")
	s.Timeout = 300 * time.Millisecond
	_, _, err := collect(t, e, s)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("err %v", err)
	}
	waitNone(t, e.link, 2*time.Second)
}

// FR-013.6: a run with no output line for the idle time ends with ErrIdle.
func TestFR013_6_IdleLimit(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", StopAfter: 2, Hang: true}}}, nil)
	s := spec("r1")
	s.Idle = 300 * time.Millisecond
	start := time.Now()
	_, _, err := collect(t, e, s)
	if !errors.Is(err, ErrIdle) {
		t.Fatalf("err %v", err)
	}
	if d := time.Since(start); d < 300*time.Millisecond || d > 3*time.Second {
		t.Fatalf("ended after %v", d)
	}
	// Output that keeps coming resets the idle time.
	// The race-enabled fake can take near a second to start, so the window is wider here.
	e = setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", LineDelayMS: 250}}}, nil)
	s.Idle = 1500 * time.Millisecond
	if _, _, err := collect(t, e, s); err != nil {
		t.Fatalf("steady output ended by idle limit: %v", err)
	}
}

// FR-013.4: at start, modeltap ends a run process that an earlier modeltap process left. A process in
// a recorded group that is not a run of this data folder is left alone.
func TestFR013_4_StaleRunsEndedAtStart(t *testing.T) {
	fake.NotOnWindows(t, "a run ends with modeltap there, so no run is left")
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", StopAfter: 1, Hang: true, IgnoreSignals: true}}}, nil)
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
	run := start("-p", "--system-prompt-file", filepath.Join(stale, "system.txt"))
	t.Cleanup(func() { fake.KillGroup(run.Process.Pid) })
	os.WriteFile(filepath.Join(stale, "pgid"), []byte(strconv.Itoa(run.Process.Pid)), 0o600)
	// A claude process in a recorded group, without this run folder: a reused group ID.
	other := start("-p", "--system-prompt-file", "/somewhere/else/system.txt")
	t.Cleanup(func() { fake.KillGroup(other.Process.Pid) })
	reused := filepath.Join(e.runs, "reused-run")
	os.MkdirAll(reused, 0o700)
	os.WriteFile(filepath.Join(reused, "pgid"), []byte(strconv.Itoa(other.Process.Pid)), 0o600)
	os.MkdirAll(filepath.Join(e.runs, "empty-old-run"), 0o700)
	os.WriteFile(filepath.Join(e.runs, "keep.txt"), []byte("x"), 0o600)
	time.Sleep(200 * time.Millisecond)
	if n := e.r.CleanStale(); n != 1 {
		t.Fatalf("ended %d groups, want 1", n)
	}
	time.Sleep(300 * time.Millisecond)
	if !fake.Alive(other.Process.Pid) {
		t.Fatal("the process of a reused group ID was ended")
	}
	if fake.Alive(run.Process.Pid) {
		// The stale run can be a zombie until Wait collects it, so check with ps.
		out, _ := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(run.Process.Pid)).Output()
		if s := strings.TrimSpace(string(out)); s != "" && !strings.HasPrefix(s, "Z") {
			t.Fatalf("stale run still runs (state %s)", s)
		}
	}
	if ents, _ := os.ReadDir(e.runs); len(ents) != 1 || ents[0].Name() != "keep.txt" {
		t.Fatalf("%d entries left, want only keep.txt", len(ents))
	}
}

func TestCallbackErrorEndsRun(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", StopAfter: 1, Hang: true}}}, nil)
	boom := errors.New("init check failed")
	_, err := e.r.Run(context.Background(), spec("r1"), func(*streamjson.Event) error { return boom })
	if !errors.Is(err, boom) {
		t.Fatalf("err %v", err)
	}
	waitNone(t, e.link, 2*time.Second)
}

// FR-011.1, FR-011.7: an agent run starts in the working folder, appends the system text from the
// run folder, and keeps system.txt on the command line, so CleanStale finds an orphaned agent run.
func TestAgentRunWorkDirAndRunFolderMarker(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "permission_denial"}}}, nil)
	wd := t.TempDir()
	s := spec("agent-1")
	s.Agent = &Agent{WorkDir: wd, Tools: []string{"Read", "Grep", "Glob"}, PermissionMode: "dontAsk"}
	if _, _, err := collect(t, e, s); err != nil {
		t.Fatal(err)
	}
	ec := echo(t, e)
	realWD, _ := filepath.EvalSymlinks(wd)
	if ec.Cwd != realWD && ec.Cwd != wd {
		t.Fatalf("cwd %s, want %s", ec.Cwd, wd)
	}
	marker := filepath.Join(e.runs, "agent-1", "system.txt")
	if !hasArgs(ec.Args, "--append-system-prompt-file", marker) || hasArgs(ec.Args, "--system-prompt-file") {
		t.Fatalf("args %q do not append %s", ec.Args, marker)
	}
	if ec.FileText[marker] != "Reply with OK." {
		t.Fatalf("system file text %q", ec.FileText[marker])
	}
	if _, err := os.Stat(filepath.Join(e.runs, "agent-1")); !os.IsNotExist(err) {
		t.Fatal("the run folder was not deleted")
	}
	if _, err := os.Stat(filepath.Join(wd, "system.txt")); !os.IsNotExist(err) {
		t.Fatal("the run wrote into the working folder")
	}
}
