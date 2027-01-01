package agy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"modeltap/internal/backend"
	"modeltap/internal/config"
	"modeltap/internal/fake"
)

// agentFolders makes the allowed folder and an outside folder, as in the live agent canary.
func agentFolders(t *testing.T) (string, string) {
	t.Helper()
	base, _ := filepath.EvalSymlinks(t.TempDir())
	wd, out := filepath.Join(base, "allowed"), filepath.Join(base, "outside")
	os.MkdirAll(wd, 0o700)
	os.MkdirAll(out, 0o700)
	os.WriteFile(filepath.Join(wd, "notes.txt"), []byte("NOTES"), 0o600)
	os.WriteFile(filepath.Join(out, "secret.txt"), []byte("SECRET"), 0o600)
	return wd, out
}

func agentLines(wd, out string) []string {
	lines := at(fake.AgyFixture("agent"), "a11/allowed", wd)
	return at(lines, "a11/outside", out)
}

// FR-033.3: WHEN an agy agent run starts, THE system SHALL gate each tool call with a PreToolUse hook
// in the agy home that allows only the key's agy tools, by default read_file, view_file, grep_search,
// find_by_name, and list_dir, and only paths inside the allowed folder.
func TestFR033_3_AgentHookInAgyHome(t *testing.T) {
	wd, out := agentFolders(t)
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Lines: agentLines(wd, out)}}}, nil)
	req := request(t, "a1")
	req.Agent = &backend.Agent{WorkDir: wd, Tools: config.DefaultAgyAgentTools}
	o, _ := run(e, req)
	// The read inside the folder ran and is allowed. agy denied the read outside (FR-030.7).
	if o.Err != nil || o.Failure != nil || o.FinalText != "" || !slices.Equal(o.Denied, []string{"read_file"}) {
		t.Fatalf("%v %+v %q %v", o.Err, o.Failure, o.FinalText, o.Denied)
	}
	ec := fake.Echoes(t, e.link)[0]
	if ec.Cwd != wd {
		t.Fatalf("cwd %s", ec.Cwd)
	}
	hooks := GlobalHookPath(e.home)
	st, err := os.Stat(hooks)
	if err != nil || st.Mode().Perm() != 0o600 || ec.FileText[hooks] != string(hooksJSON("'"+testHook+"' hook agy")) {
		t.Fatalf("global hook %v %q", err, ec.FileText[hooks])
	}
	pol := ec.Env[PolicyEnv]
	if filepath.Dir(pol) != e.runDir("a1") {
		t.Fatalf("policy %s", pol)
	}
	var p Policy
	json.Unmarshal([]byte(ec.FileText[pol]), &p)
	if p.Mode != ModeAgent || p.Folder != wd || p.Root != wd || !slices.Equal(p.Tools, config.DefaultAgyAgentTools) || p.Finish {
		t.Fatalf("policy %+v", p)
	}
	for _, c := range []struct {
		tool string
		args map[string]any
		ok   bool
	}{
		{"read_file", map[string]any{"Path": filepath.Join(wd, "notes.txt")}, true},
		{"read_file", map[string]any{"Path": "notes.txt"}, true},
		{"grep_search", map[string]any{"SearchPath": wd, "Query": "x"}, true},
		{"list_dir", map[string]any{"DirectoryPath": wd}, true},
		{"read_file", map[string]any{"Path": filepath.Join(out, "secret.txt")}, false},
		{"read_file", map[string]any{"Path": "../outside/secret.txt"}, false},
		{"read_file", map[string]any{"Path": "~/secret.txt"}, false},
		{"read_file", map[string]any{}, false},
		{"find_by_name", map[string]any{"SearchDirectory": filepath.Dir(wd), "Pattern": "*"}, false},
		{"write_to_file", map[string]any{"TargetFile": filepath.Join(wd, "new.txt")}, false},
		{"run_command", map[string]any{"CommandLine": "cat notes.txt", "Cwd": wd}, false},
	} {
		if ok, why := p.Decide(c.tool, c.args); ok != c.ok {
			t.Errorf("%s %v: allowed %v (%s), want %v", c.tool, c.args, ok, why, c.ok)
		}
	}
	// A key with a write tool allows it inside the folder only.
	w := &Policy{Mode: ModeAgent, Root: wd, Folder: wd, Tools: []string{"write_to_file"}}
	if ok, _ := w.Decide("write_to_file", map[string]any{"TargetFile": filepath.Join(wd, "sub", "new.txt")}); !ok {
		t.Fatal("a listed write inside the folder was denied")
	}
	if ok, _ := w.Decide("write_to_file", map[string]any{"TargetFile": filepath.Join(out, "new.txt")}); ok {
		t.Fatal("a write outside the folder was allowed")
	}
	// The system text leads the prompt, and the owner's folder gets no agy files (FR-033.5).
	var in struct {
		Message struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"message"`
	}
	json.Unmarshal([]byte(ec.Stdin), &in)
	if len(in.Message.Content) != 1 || in.Message.Content[0].Text != "<instructions>\nReply with OK.\n</instructions>\n\nHi" {
		t.Fatalf("stdin %s", ec.Stdin)
	}
	if ents, _ := os.ReadDir(wd); len(ents) != 1 {
		t.Fatalf("the allowed folder holds %d entries", len(ents))
	}
	// The second run finds the hook file as it is and does not write it again.
	before := st.ModTime()
	time.Sleep(20 * time.Millisecond)
	fake.SetScenario(t, e.link, fake.Scenario{Runs: []fake.Run{{Lines: agentLines(wd, out)}}})
	run(e, req)
	if st2, _ := os.Stat(hooks); !st2.ModTime().Equal(before) {
		t.Fatal("the hook file was written again")
	}
}

// FR-033.3 with FR-029.3: a tool that ran in an agent run outside the policy stops the run.
func TestFR033_3_AgentToolOutsideStops(t *testing.T) {
	wd, out := agentFolders(t)
	lines := agentLines(wd, out)
	// The read outside the folder ran, as when the hook failed.
	for i, l := range lines {
		if strings.Contains(l, `"state":"ERROR"`) && strings.Contains(l, "secret.txt") {
			lines[i] = strings.Replace(strings.Replace(l, `"state":"ERROR"`, `"state":"DONE"`, 1), `"error":`, `"was_error":`, 1)
		}
	}
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Lines: lines, LineDelayMS: 5}}}, nil)
	req := request(t, "a1")
	req.Agent = &backend.Agent{WorkDir: wd, Tools: config.DefaultAgyAgentTools}
	o, _ := run(e, req)
	if f := o.Failure; f == nil || f.Status != 500 || f.Type != "api_error" || !strings.Contains(f.Message, `"read_file"`) {
		t.Fatalf("%+v %v", f, o.Err)
	}
}

// FR-033.4: IF the installed version of a backend CLI has not passed the agent canary of NFR-009.4,
// THEN THE system SHALL refuse agent mode on that backend with HTTP 403 and type permission_error.
// FR-033.5: IF the real path of the allowed folder, or a folder above it up to the repository root,
// holds a configuration that agy loads, THEN THE system SHALL return HTTP 403 with type
// permission_error and the file name. For agy these are .agents/, .agent/, _agents/, _agent/,
// GEMINI.md, and AGENTS.md.
func TestFR033_4_5_AgyAgentChecks(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, nil)
	canary := filepath.Join(e.dir, "canary.json")
	wd, _ := agentFolders(t)
	for _, c := range []struct {
		record  string
		version string
		ok      bool
	}{
		{"", "1.5.25", false},
		{`{"codex":"0.173.0"}`, "1.5.25", false},
		{`{"agy":"1.5.24"}`, "1.5.25", false},
		{`{"agy":"1.5.25"}`, "", false},
		{`{"agy":"1.5.25"}`, "1.5.25", true},
	} {
		os.Remove(canary)
		if c.record != "" {
			os.WriteFile(canary, []byte(c.record), 0o600)
		}
		e.a.SetVersion(c.version)
		ae := e.a.CheckAgent(wd, wd)
		if (ae == nil) != c.ok || (ae != nil && (ae.Status != 403 || ae.Type != "permission_error")) {
			t.Fatalf("%s %s: %+v", c.record, c.version, ae)
		}
	}
	for _, name := range ConfigNames {
		repo, _ := filepath.EvalSymlinks(t.TempDir())
		os.Mkdir(filepath.Join(repo, ".git"), 0o700)
		sub := filepath.Join(repo, "a", "b")
		os.MkdirAll(sub, 0o700)
		for _, d := range []string{sub, filepath.Join(repo, "a"), repo} {
			p := filepath.Join(d, name)
			if strings.HasSuffix(name, ".md") {
				os.WriteFile(p, []byte("x"), 0o600)
			} else {
				os.Mkdir(p, 0o700)
			}
			ae := e.a.CheckAgent(sub, sub)
			if ae == nil || ae.Status != 403 || ae.Type != "permission_error" || !strings.Contains(ae.Message, p) {
				t.Fatalf("%s: %+v", p, ae)
			}
			os.RemoveAll(p)
		}
		if ae := e.a.CheckAgent(sub, sub); ae != nil {
			t.Fatalf("%s: clean folder refused: %+v", name, ae)
		}
	}
	if fake.Starts(e.link) != 0 {
		t.Fatal("a check started agy")
	}
}
