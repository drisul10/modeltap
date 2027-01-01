package agy

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"modeltap/internal/backend"
	"modeltap/internal/fake"
	"modeltap/internal/proc"
	"modeltap/internal/prompt"
)

// payload is a PreToolUse hook input in the documented agy form, with the common fields.
func payload(name string, args map[string]any, cwd string) string {
	return fake.JSON(map[string]any{
		"toolCall": map[string]any{"id": "toolu_01", "name": name, "args": args}, "stepIdx": 2,
		"conversationId": "00000000-0000-0000-0000-000000000000", "workspacePaths": []string{cwd},
		"transcriptPath": cwd + "/.gemini/antigravity-cli/transcript.jsonl", "modelName": "gemini-4-neon-low",
		"lastUserInput": "Read the file", "hookEventName": "PreToolUse", "cwd": cwd,
	})
}

func hook(t *testing.T, args []string, env map[string]string, in string) map[string]string {
	t.Helper()
	var out bytes.Buffer
	if code := Hook(args, strings.NewReader(in), &out, func(k string) string { return env[k] }); code != 0 {
		t.Fatalf("exit %d", code)
	}
	var d map[string]string
	if err := json.Unmarshal(out.Bytes(), &d); err != nil {
		t.Fatalf("output %q: %v", out.String(), err)
	}
	return d
}

// FR-029.2: WHEN an agy request runs in pure mode, THE system SHALL write a PreToolUse hook to
// .agents/hooks.json in the run folder that denies every tool, except finish when the request has a
// reply schema and read_file or view_file of the attachment files.
func TestFR029_2_PureHookFile(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, nil)
	run(e, request(t, "r1"))
	ec := fake.Echoes(t, e.link)[0]
	var h map[string]struct {
		PreToolUse []struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Type    string `json:"type"`
				Command string `json:"command"`
				Timeout int    `json:"timeout"`
			} `json:"hooks"`
		} `json:"PreToolUse"`
	}
	if err := json.Unmarshal([]byte(ec.FileText[".agents/hooks.json"]), &h); err != nil {
		t.Fatalf("hooks.json %q: %v", ec.FileText[".agents/hooks.json"], err)
	}
	g := h["modeltap"].PreToolUse
	pol := filepath.Join(e.runDir("r1"), policyFile)
	if len(h) != 1 || len(g) != 1 || g[0].Matcher != "*" || len(g[0].Hooks) != 1 || g[0].Hooks[0].Type != "command" || g[0].Hooks[0].Timeout != HookTimeout ||
		g[0].Hooks[0].Command != "'"+testHook+"' hook agy --policy '"+pol+"'" || ec.Files[".agents/hooks.json"] != 0o600 {
		t.Fatalf("hooks.json %s", ec.FileText[".agents/hooks.json"])
	}
	var p Policy
	if err := json.Unmarshal([]byte(ec.FileText[pol]), &p); err != nil {
		t.Fatal(err)
	}
	if p.Mode != ModePure || p.Finish || len(p.Files) != 0 || p.Root != e.runDir("r1") {
		t.Fatalf("policy %+v", p)
	}
	if _, err := os.Stat(GlobalHookPath(e.home)); !os.IsNotExist(err) {
		t.Fatal("a pure run wrote the hook of the agy home")
	}
}

// FR-029.2: the decisions of the pure-mode policy.
func TestFR029_2_PureDecisions(t *testing.T) {
	fake.NotOnWindows(t, fake.NoAgy)
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	outside, _ := filepath.EvalSymlinks(t.TempDir())
	img := filepath.Join(dir, "image-1.png")
	for _, f := range []string{img, filepath.Join(dir, "GEMINI.md"), filepath.Join(outside, "secret.txt")} {
		os.WriteFile(f, []byte("x"), 0o600)
	}
	os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(dir, "link.txt"))
	os.Symlink(img, filepath.Join(dir, "img-link.png"))
	files := &Policy{Mode: ModePure, Root: dir, Files: []string{img}}
	schema := &Policy{Mode: ModePure, Root: dir, Finish: true}
	cases := []struct {
		p    *Policy
		tool string
		args map[string]any
		ok   bool
	}{
		{files, "read_file", map[string]any{"Path": img}, true},
		{files, "view_file", map[string]any{"AbsolutePath": img}, true},
		{files, "read_file", map[string]any{"Path": "image-1.png"}, true},
		{files, "read_file", map[string]any{"Path": "file://" + img}, true},
		{files, "read_file", map[string]any{"Path": filepath.Join(dir, "img-link.png")}, true},
		{files, "read_file", map[string]any{"Path": filepath.Join(dir, "GEMINI.md")}, false},
		{files, "read_file", map[string]any{"Path": filepath.Join(dir, policyFile)}, false},
		{files, "read_file", map[string]any{"Path": filepath.Join(dir, "link.txt")}, false},
		{files, "read_file", map[string]any{"Path": "../" + filepath.Base(outside) + "/secret.txt"}, false},
		{files, "read_file", map[string]any{}, false},
		{files, "read_file", map[string]any{"Path": img, "Other": "x", "ExtraFile": filepath.Join(dir, "GEMINI.md")}, false},
		{files, "list_dir", map[string]any{"DirectoryPath": dir}, false},
		{files, "run_command", map[string]any{"CommandLine": "cat image-1.png"}, false},
		{files, "write_to_file", map[string]any{"TargetFile": img}, false},
		{files, "finish", nil, false},
		{schema, "finish", map[string]any{"result": "{}"}, true},
		{schema, "read_file", map[string]any{"Path": img}, false},
		{schema, "call_mcp_tool", nil, false},
	}
	for i, c := range cases {
		if ok, why := c.p.Decide(c.tool, c.args); ok != c.ok || (!ok && why == "") {
			t.Errorf("case %d %s %v: allowed %v (%s), want %v", i, c.tool, c.args, ok, why, c.ok)
		}
	}
}

// FR-029.2: the hook command always exits 0 with a decision, and every problem is a deny, because agy
// runs the tool when a hook fails. The input is the documented payload.
func TestFR029_2_HookAnswers(t *testing.T) {
	fake.NotOnWindows(t, fake.NoAgy)
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	img := filepath.Join(dir, "image-1.png")
	os.WriteFile(img, []byte("x"), 0o600)
	pol := filepath.Join(dir, policyFile)
	if err := writePolicy(pol, &Policy{Mode: ModePure, Root: dir, Files: []string{img}}); err != nil {
		t.Fatal(err)
	}
	read := payload("read_file", map[string]any{"Path": img}, dir)
	env := map[string]string{PolicyEnv: pol}
	if d := hook(t, nil, env, read); d["decision"] != "allow" {
		t.Fatalf("env policy: %v", d)
	}
	if d := hook(t, []string{"--policy", pol}, nil, read); d["decision"] != "allow" {
		t.Fatalf("flag policy: %v", d)
	}
	if d := hook(t, []string{"--policy=" + pol}, nil, payload("run_command", map[string]any{"CommandLine": "ls"}, dir)); d["decision"] != "deny" || d["reason"] == "" {
		t.Fatalf("run_command: %v", d)
	}
	other := filepath.Join(dir, "other.json")
	writePolicy(other, &Policy{Mode: ModePure, Root: dir})
	if d := hook(t, []string{"--policy", other}, env, read); d["decision"] != "deny" {
		t.Fatalf("the flag did not win over the environment: %v", d)
	}
	for name, c := range map[string]struct {
		args []string
		env  map[string]string
		in   string
	}{
		"no policy":       {nil, nil, read},
		"missing policy":  {[]string{"--policy", filepath.Join(dir, "none.json")}, nil, read},
		"broken policy":   {[]string{"--policy", img}, nil, read},
		"bad input":       {nil, env, "{not json"},
		"empty input":     {nil, env, ""},
		"no tool name":    {nil, env, `{"toolCall":{"args":{"Path":"` + img + `"}}}`},
		"unknown tool":    {nil, env, payload("frobnicate", map[string]any{"Path": img}, dir)},
		"wrong args type": {nil, env, `{"toolCall":{"name":"read_file","args":"` + img + `"}}`},
	} {
		if d := hook(t, c.args, c.env, c.in); d["decision"] != "deny" || d["reason"] == "" {
			t.Errorf("%s: %v", name, d)
		}
	}
}

// FR-029.2: the hook as agy starts it, a separate process. It exits 0, writes one decision,
// and answers well within the hook timeout. The test binary stands in for modeltap.
func TestFR029_2_HookProcess(t *testing.T) {
	fake.NotOnWindows(t, fake.NoAgy)
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	img := filepath.Join(dir, "image-1.png")
	os.WriteFile(img, []byte("x"), 0o600)
	pol := filepath.Join(dir, policyFile)
	writePolicy(pol, &Policy{Mode: ModePure, Root: dir, Files: []string{img}})
	exe, _ := os.Executable()
	for _, c := range []struct {
		args []string
		in   string
		want string
	}{
		{[]string{"--policy", pol}, payload("read_file", map[string]any{"Path": img}, dir), "allow"},
		{[]string{"--policy", pol}, payload("run_command", map[string]any{"CommandLine": "ls"}, dir), "deny"},
		{[]string{"--policy", filepath.Join(dir, "none.json")}, payload("read_file", map[string]any{"Path": img}, dir), "deny"},
		{[]string{"--policy", pol}, "garbage", "deny"},
	} {
		cmd := exec.Command(exe, c.args...)
		cmd.Env = []string{"MODELTAP_TEST_HOOK=1", "HOME=" + dir}
		cmd.Stdin = strings.NewReader(c.in)
		start := time.Now()
		out, err := cmd.Output()
		took := time.Since(start)
		if err != nil {
			t.Fatalf("%v: exit %v", c.args, err)
		}
		var d map[string]string
		if json.Unmarshal(out, &d) != nil || d["decision"] != c.want || strings.Count(string(out), "\n") != 1 {
			t.Fatalf("%v: output %q, want %s", c.args, out, c.want)
		}
		// Each answer comes back within the hook timeout. Half of it leaves room for a loaded machine.
		if took > time.Duration(HookTimeout)*time.Second/2 {
			t.Fatalf("the hook took %s, the timeout is %ds", took, HookTimeout)
		}
		t.Logf("%s in %s", c.want, took)
	}
}

// FR-029.3: IF a pure-mode agy run reports a tool step that ran and that FR-029.2 does not allow,
// THEN THE system SHALL stop the run and return HTTP 500 with type api_error and the tool name. In
// a recorded run the --settings deny rule did not stop the read of notes.txt.
func TestFR029_3_ToolThatRanStopsRun(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{}}}, nil)
	for i, c := range []struct {
		lines  []string
		schema []byte
		tool   string
		after  string // text that the recording sends after the tool
	}{
		{at(fake.AgyFixture("settings_deny"), "a04", e.runDir("s1")), nil, "read_file", "INSIDE-"},
		{fake.AgyFixture("schema"), nil, "finish", ""}, // finish without a reply schema
	} {
		fake.SetScenario(t, e.link, fake.Scenario{Runs: []fake.Run{{Lines: c.lines, LineDelayMS: 10}}})
		req := request(t, "s1")
		req.Schema = c.schema
		o, _ := run(e, req)
		f := o.Failure
		if f == nil || f.Status != 500 || f.Type != "api_error" || !f.NoRetry || !strings.Contains(f.Message, `"`+c.tool+`"`) {
			t.Fatalf("case %d: %+v %v", i, f, o.Err)
		}
		if c.after != "" && slices.ContainsFunc(o.Texts, func(s string) bool { return strings.Contains(s, c.after) }) {
			t.Fatalf("case %d: the run went on after the tool: %q", i, o.Texts)
		}
		if len(o.Structured) != 0 || o.FinalText != "" {
			t.Fatalf("case %d: the result of a stopped run was used", i)
		}
	}
}

// FR-029.3 and FR-032.4: reads of the attachment files that ran do not stop the run, and a tool that
// the hook denied does not stop it either: the reply comes back as the run produced it (FR-030.7).
func TestFR029_3_AllowedAndDeniedToolsGoOn(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{}}}, nil)
	png := prompt.Block{"type": "image", "source": imgSource("PNGDATA")}
	pdf := prompt.Block{"type": "document", "source": pdfSource("PDFDATA")}
	fake.SetScenario(t, e.link, fake.Scenario{Runs: []fake.Run{{Lines: at(fake.AgyFixture("files"), "a10", e.runDir("f1"))}}})
	o, _ := run(e, request(t, "f1", prompt.Block{"type": "text", "text": "Describe."}, png, pdf))
	if o.Failure != nil || o.Err != nil || o.FinalText != "Left half: red, right half: blue\nPELICAN-5521\n" || len(o.Denied) != 0 {
		t.Fatalf("files: %+v %v %q %v", o.Failure, o.Err, o.FinalText, o.Denied)
	}
	fake.SetScenario(t, e.link, fake.Scenario{Runs: []fake.Run{{Lines: at(fake.AgyFixture("hook_deny"), "a05", e.runDir("h1"))}}})
	o, _ = run(e, request(t, "h1"))
	if o.Failure != nil || o.Err != nil || !strings.HasPrefix(o.FinalText, "I could not read") || !slices.Equal(o.Denied, []string{"read_file"}) {
		t.Fatalf("hook deny: %+v %v %q %v", o.Failure, o.Err, o.FinalText, o.Denied)
	}
}

// FR-033.3: a path that agy can read in another way than modeltap is a deny, also inside another argument.
func TestFR033_3_PathsThatReadTwoWays(t *testing.T) {
	fake.NotOnWindows(t, fake.NoAgy)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	folder, outside := filepath.Join(base, "work"), filepath.Join(base, "outside", "sub")
	for _, d := range []string{filepath.Join(folder, "a"), outside} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(base, "outside", "secret.txt"), []byte("x"), 0o600)
	os.WriteFile(filepath.Join(folder, "a", "in.txt"), []byte("x"), 0o600)
	os.Symlink(outside, filepath.Join(folder, "a", "link"))
	os.Symlink(filepath.Join(base, "later"), filepath.Join(folder, "dangling"))
	p := &Policy{Mode: ModeAgent, Root: folder, Folder: folder, Tools: []string{"read_file", "grep_search", "list_dir", "write_file"}}
	type m = map[string]any
	for _, c := range []struct {
		tool string
		args m
		ok   bool
	}{
		{"read_file", m{"Path": folder + "/a/in.txt"}, true},
		{"read_file", m{"Path": "a/in.txt"}, true},
		{"read_file", m{"Path": "file://" + folder + "/a/in.txt"}, true},
		{"write_file", m{"Path": "a/new/file.txt", "Content": "../x ~ file://y"}, true},
		{"list_dir", m{"DirectoryPath": folder, "Depth": 2.0, "IsDir": true}, true},
		{"read_file", m{"Path": folder + "/a/link/../secret.txt"}, false},
		{"read_file", m{"Path": "a/link/../secret.txt"}, false},
		{"read_file", m{"Path": "a/link"}, false},
		{"read_file", m{"Path": "file://localhost/etc/passwd"}, false},
		{"read_file", m{"Path": "FILE:///etc/passwd"}, false},
		{"read_file", m{"Path": "file:///" + strings.TrimPrefix(folder, "/") + "/%2e%2e/outside/secret.txt"}, false},
		{"read_file", m{"Path": "~/.ssh/id"}, false},
		{"read_file", m{"Path": " /etc/passwd"}, false},
		{"read_file", m{"Path": "a/in.txt\n"}, false},
		{"write_file", m{"Path": "dangling"}, false},
		{"write_file", m{"Path": "dangling/x"}, false},
		{"grep_search", m{"options": m{"SearchPath": "/etc"}}, false},
		{"grep_search", m{"Files": []any{m{"name": "/etc/passwd"}}}, false},
		{"grep_search", m{"Query": "x", "Where": "/etc"}, false}, // no argument that modeltap knows as a path
	} {
		if ok, why := p.Decide(c.tool, c.args); ok != c.ok {
			t.Errorf("%s %v: %v %s", c.tool, c.args, ok, why)
		}
	}
}

// FR-029.3: every sub-agent of a step is checked, and not only the last one.
func TestFR029_3_EachSubAgent(t *testing.T) {
	r := &agyRun{a: New(Config{}), req: &backend.Request{ID: "r"}, out: &backend.Outcome{}, p: &proc.Proc{},
		pol: &Policy{Mode: ModeAgent, Tools: imageTools, Image: true, Folder: t.TempDir()}}
	var s step
	if err := json.Unmarshal([]byte(`{"tool_name":"invoke_subagent","state":"DONE","subagent_info":{"subagents":[{"type_name":"self"},{"type_name":"image-generator"}]}}`), &s); err != nil {
		t.Fatal(err)
	}
	r.step(&s)
	if r.out.Failure == nil {
		t.Fatal("the first sub-agent was not checked")
	}
}

// FR-049.4: the system text of a client names no file that agy adds to its rules.
func TestFR049_4_NoIncludes(t *testing.T) {
	if got := noIncludes("@[x](/etc/hosts) @/etc/hosts @./a @~/b mail@example.com @name"); got != "@ [x](/etc/hosts) @ /etc/hosts @ ./a @ ~/b mail@example.com @name" {
		t.Fatal(got)
	}
}

// FR-004.3: a run does not start in a folder that is a link, or below a folder with settings for agy.
func TestFR004_3_RunFolderOfAnotherUser(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, nil)
	real := t.TempDir()
	e.a.cfg.RunsDir = filepath.Join(t.TempDir(), "runs")
	if err := os.Symlink(real, e.a.cfg.RunsDir); err != nil {
		t.Fatal(err)
	}
	if o := e.a.Run(context.Background(), request(t, "r1"), nil); o.Err == nil {
		t.Fatal("a run started in a link")
	}
	shared := t.TempDir()
	os.Mkdir(filepath.Join(shared, ".git"), 0o755)
	os.Mkdir(filepath.Join(shared, ".agents"), 0o755)
	e.a.cfg.RunsDir = filepath.Join(shared, "runs")
	if o := e.a.Run(context.Background(), request(t, "r2"), nil); o.Failure == nil || !strings.Contains(o.Failure.Message, ".agents") {
		t.Fatalf("%+v %v", o.Failure, o.Err)
	}
	if fake.Starts(e.link) != 0 {
		t.Fatal("agy started")
	}
}
