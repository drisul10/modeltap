package codex

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"modeltap/internal/backend"
	"modeltap/internal/fake"
)

// FR-033.2: WHEN a codex agent run starts, THE system SHALL keep the Codex default prompt, add the
// request's system text as developer instructions, use the key's codex sandbox mode, and set a
// filesystem permission profile that lets the run read only the allowed folder, the Codex install
// folder, and the system paths of :minimal.
func TestFR033_2_CodexAgentRun(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Lines: clean()}}}, nil)
	for _, sandbox := range []string{"read-only", "workspace-write"} {
		fake.SetScenario(t, e.link, fake.Scenario{Runs: []fake.Run{{Lines: clean()}}})
		wd := t.TempDir()
		real, _ := filepath.EvalSymlinks(wd)
		req := request(t, "a-"+sandbox)
		req.Agent = &backend.Agent{WorkDir: real, Sandbox: sandbox}
		o, _ := run(e, req)
		if o.Err != nil || o.Failure != nil || !strings.HasSuffix(o.FinalText, "thirty") {
			t.Fatalf("%s: %v %+v", sandbox, o.Err, o.Failure)
		}
		tp := params(t, reqs(t, e), "thread/start")
		if tp["developerInstructions"] != "Reply with OK." || tp["sandbox"] != nil || tp["cwd"] != real || tp["approvalPolicy"] != "never" || tp["ephemeral"] != true {
			t.Fatalf("%s: thread/start %v", sandbox, tp)
		}
		if _, ok := tp["baseInstructions"]; ok {
			t.Fatalf("%s: the default prompt was replaced", sandbox)
		}
		ec := fake.Echoes(t, e.link)[0]
		if ec.Cwd != real {
			t.Fatalf("%s: cwd %s", sandbox, ec.Cwd)
		}
		args := strings.Join(ec.Args, " ")
		access := "read"
		if sandbox == "workspace-write" {
			access = "write"
		}
		want := `permissions.modeltap_agent.filesystem={":minimal"="read", ` + strconv.Quote(real) + `="` + access + `", ` + strconv.Quote(e.c.installDir) + `="read"}`
		if !strings.Contains(args, want) || !strings.Contains(args, `default_permissions="modeltap_agent"`) {
			t.Fatalf("%s: profile missing: %s", sandbox, args)
		}
		pairs := argPairs(ec.Args)
		// The shell runs through the exec tool of the code-mode host, so the host stays on.
		if pairs["--disable shell_tool"] || pairs["--disable code_mode_host"] || !pairs["--disable shell_snapshot"] || !pairs["-c allow_login_shell=false"] || !pairs["-c project_doc_max_bytes=0"] {
			t.Fatalf("%s: overrides %s", sandbox, args)
		}
	}
}

// FR-033.2: a shell command is allowed in an agent run, while it stops a pure run (FR-027.4).
func TestFR033_2_AgentAllowsShellItems(t *testing.T) {
	item := `{"method":"item/started","params":{"item":{"type":"commandExecution","id":"item_cmd_1"},"threadId":"thr_fake_1","turnId":"turn_fake_1"}}`
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Lines: insertBefore(clean(), "item/agentMessage/delta", item)}}}, nil)
	req := request(t, "a1")
	req.Agent = &backend.Agent{WorkDir: t.TempDir(), Sandbox: "read-only"}
	if o, _ := run(e, req); o.Failure != nil || o.Err != nil {
		t.Fatalf("%+v %v", o.Failure, o.Err)
	}
	req = request(t, "a2")
	req.Agent = &backend.Agent{WorkDir: t.TempDir(), Sandbox: "read-only"}
	item = strings.Replace(item, "commandExecution", "mcpToolCall", 1)
	fake.SetScenario(t, e.link, fake.Scenario{Runs: []fake.Run{{Lines: insertBefore(clean(), "item/agentMessage/delta", item), LineDelayMS: 3}}})
	if o, _ := run(e, req); o.Failure == nil || !strings.Contains(o.Failure.Message, "mcpToolCall") {
		t.Fatalf("an MCP tool call in agent mode: %+v", o.Failure)
	}
}

// FR-033.4: IF the installed version of a backend CLI has not passed the agent canary of NFR-009.4,
// THEN THE system SHALL refuse agent mode on that backend with HTTP 403 and type permission_error.
// FR-033.5: IF the real path of the allowed folder, or a folder above it up to the repository root,
// holds a configuration that the backend loads and modeltap cannot turn off, THEN THE system SHALL
// return HTTP 403 with type permission_error and the file name. For codex this is .codex/.
func TestFR033_4_5_CodexAgentChecks(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Lines: clean()}}}, nil)
	wd := t.TempDir()
	if ae := e.c.CheckAgent(wd, wd); ae == nil || ae.Status != 403 || ae.Type != "permission_error" || !strings.Contains(ae.Message, "canary") {
		t.Fatalf("no version: %+v", ae)
	}
	e.c.SetVersion("0.173.0")
	if ae := e.c.CheckAgent(wd, wd); ae == nil || ae.Status != 403 || !strings.Contains(ae.Message, "0.173.0") {
		t.Fatalf("no canary record: %+v", ae)
	}
	os.WriteFile(e.c.cfg.CanaryFile, []byte(`{"codex":"0.172.0","agy":"1.5.25"}`), 0o600)
	if ae := e.c.CheckAgent(wd, wd); ae == nil || ae.Status != 403 {
		t.Fatalf("canary of another version: %+v", ae)
	}
	os.WriteFile(e.c.cfg.CanaryFile, []byte(`{"codex":"0.173.0"}`), 0o600)
	if ae := e.c.CheckAgent(wd, wd); ae != nil {
		t.Fatalf("passed canary refused: %+v", ae)
	}
	// .codex/ in the folder, and in a folder above it inside a repository.
	repo := t.TempDir()
	os.MkdirAll(filepath.Join(repo, ".git"), 0o700)
	sub := filepath.Join(repo, "a", "b")
	os.MkdirAll(sub, 0o700)
	if ae := e.c.CheckAgent(sub, sub); ae != nil {
		t.Fatalf("clean repository folder refused: %+v", ae)
	}
	os.MkdirAll(filepath.Join(repo, ".codex"), 0o700)
	if ae := e.c.CheckAgent(sub, sub); ae == nil || ae.Status != 403 || ae.Type != "permission_error" || !strings.Contains(ae.Message, filepath.Join(repo, ".codex")) {
		t.Fatalf(".codex at the repository root: %+v", ae)
	}
	os.MkdirAll(filepath.Join(wd, ".codex"), 0o700)
	if ae := e.c.CheckAgent(wd, wd); ae == nil || !strings.Contains(ae.Message, ".codex") {
		t.Fatalf(".codex in the folder: %+v", ae)
	}
	// Outside a repository, a folder above does not count.
	outside := t.TempDir()
	os.MkdirAll(filepath.Join(outside, ".codex"), 0o700)
	inner := filepath.Join(outside, "work")
	os.MkdirAll(inner, 0o700)
	if ae := e.c.CheckAgent(inner, inner); ae != nil {
		t.Fatalf("a parent outside a repository refused: %+v", ae)
	}
	ex := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "exec_ref"}}}, func(c *Config) { c.Driver = DriverExec })
	if ae := ex.c.CheckAgent("", t.TempDir()); ae == nil || ae.Status != 403 {
		t.Fatalf("exec driver: %+v", ae)
	}
}

// FR-033.2: an agent run reads the install folder of codex only when it holds nothing but codex.
func TestFR033_2_InstallFolder(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	file := func(p string) string {
		p = filepath.Join(home, p)
		os.MkdirAll(filepath.Dir(p), 0o700)
		if err := os.WriteFile(p, nil, 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	data, release := filepath.Join(home, ".local", "share", "modeltap"), file(".codex/packages/0.173.0/bin/codex")
	os.MkdirAll(filepath.Join(data, "codex-home"), 0o700)
	cfg := Config{Home: filepath.Join(data, "codex-home"), RunsDir: filepath.Join(data, "runs")}
	link := filepath.Join(home, "codex-link")
	if err := os.Symlink(release, link); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]string{
		link:                            filepath.Dir(filepath.Dir(release)),
		file(".local/bin/codex"):        filepath.Join(home, ".local/bin/codex"),
		file("bin/codex"):               filepath.Join(home, "bin/codex"),
		file("codex"):                   filepath.Join(home, "codex"),
		file("tools/codex-1/bin/codex"): filepath.Join(home, "tools/codex-1"),
	} {
		cfg.Path = p
		if got := New(cfg).installDir; got != want {
			t.Errorf("%s: %s, want %s", p, got, want)
		}
	}
	system := "/usr/bin/true" // a link on some systems
	if real, err := filepath.EvalSymlinks(system); err == nil {
		system = real
	}
	if got := installFolder(Config{Path: "/usr/bin/true"}); got != system && !strings.HasPrefix(got, "/usr/lib/") {
		t.Errorf("a system folder: %s", got)
	}
}

// FR-026.5: after a failure no turn starts, also when codex answers the next requests before it ends.
func TestFR026_5_NoTurnAfterFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake is a sh script")
	}
	dir := t.TempDir()
	log, script := filepath.Join(dir, "received"), filepath.Join(dir, "codex")
	if err := os.WriteFile(script, []byte(`#!/bin/sh
trap '' INT
while IFS= read -r line; do
  printf '%s\n' "$line" >> `+log+`
  case "$line" in
    *'"id":1'*) printf '{"method":"account/updated","params":{"authMode":"apiKey"}}\n{"id":1,"result":{"userAgent":"codex/0.173.0"}}\n' ;;
    *'"id":2'*) printf '{"id":2,"result":{"ordinaryUsageAllowed":true,"rateLimits":{}}}\n' ;;
    *'"id":3'*) printf '{"id":3,"result":{"thread":{"id":"thr_1"}}}\n' ;;
  esac
done
`), 0o700); err != nil {
		t.Fatal(err)
	}
	c := New(Config{Path: script, Home: t.TempDir(), EnvAllowlist: []string{"PATH"}, RunsDir: filepath.Join(dir, "runs"), CancelGrace: 200 * time.Millisecond})
	req := request(t, "r1")
	req.Timeout, req.Idle = 5*time.Second, 5*time.Second
	o := c.Run(context.Background(), req, nil)
	if o.Failure == nil || !strings.Contains(o.Failure.Message, "apiKey") {
		t.Fatalf("%+v %v", o.Failure, o.Err)
	}
	if b, _ := os.ReadFile(log); strings.Contains(string(b), "thread/start") || strings.Contains(string(b), "turn/start") {
		t.Fatalf("codex got more requests:\n%s", b)
	}
}
