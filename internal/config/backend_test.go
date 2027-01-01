package config

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func ids(ms []Model) []string {
	var out []string
	for _, m := range ms {
		out = append(out, m.ID)
	}
	return out
}

// FR-025.1: WHEN a request names a model whose config entry has a backend value, THE system SHALL
// run the request on that backend. An entry without backend uses claude.
func TestFR025_1_ModelBackend(t *testing.T) {
	c, err := Parse([]byte("codex_home = \"" + filepath.ToSlash(t.TempDir()) + "\"\n[[models]]\nid = \"plain\"\n[[models]]\nid = \"o\"\nbackend = \"codex\"\n[[models]]\nid = \"g\"\nbackend = \"agy\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"plain": "claude", "o": "codex", "g": "agy"}
	for _, m := range c.Models {
		if m.Backend != want[m.ID] || m.BackendName() != want[m.ID] {
			t.Errorf("%s: backend %q, want %q", m.ID, m.Backend, want[m.ID])
		}
	}
	if (Model{ID: "x"}).BackendName() != BackendClaude {
		t.Fatal("an entry built without a backend does not use claude")
	}
}

// FR-025.2: WHILE a backend has no home folder in the config, THE system SHALL leave the models of
// that backend out of the model list, so that a request for one of them gets the error of FR-006.8.
func TestFR025_2_BackendWithoutHomeLeavesModelList(t *testing.T) {
	withAgy(t)
	c, err := Parse([]byte(Template))
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(c.ActiveModels()); !reflect.DeepEqual(got, []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5"}) {
		t.Fatalf("model list without backend homes: %v", got)
	}
	for _, id := range []string{"gpt-6.2-sol", "gemini-4-neon-low"} {
		if _, ok := c.FindModel(id); ok {
			t.Fatalf("%s found without its backend home", id)
		}
	}
	if len(c.Models) != 13 {
		t.Fatalf("the config itself keeps all entries for config show: %d", len(c.Models))
	}
	c.CodexHome = "~/.local/share/modeltap/codex-home"
	if m, ok := c.FindModel("gpt-6.2-sol"); !ok || m.BackendName() != BackendCodex {
		t.Fatalf("codex model with a codex home: %+v %v", m, ok)
	}
	if _, ok := c.FindModel("gemini-4-neon-low"); ok {
		t.Fatal("agy model found without the agy home")
	}
	c.AgyHome = "/somewhere"
	if len(c.ActiveModels()) != 11 {
		t.Fatalf("all homes set: %v", ids(c.ActiveModels()))
	}
	if c.HasBackend("other") {
		t.Fatal("an unknown backend can run")
	}
}

// FR-025.3: IF a model entry names an unknown backend, THEN THE system SHALL refuse to start and
// print the entry.
func TestFR025_3_UnknownBackendRefused(t *testing.T) {
	_, err := Parse([]byte("[[models]]\nid = \"a\"\n[[models]]\nid = \"gpt-x\"\nbackend = \"openai\"\n"))
	mustErrKey(t, err, "models[1].backend", "openai")
	if !strings.Contains(err.Error(), `"gpt-x"`) {
		t.Fatalf("the error does not name the entry: %v", err)
	}
	for _, b := range []string{"Claude", "codex ", "gemini"} {
		_, err := Parse([]byte("[[models]]\nid = \"m\"\nbackend = \"" + b + "\"\n"))
		mustErrKey(t, err, "models[0].backend", "m")
	}
}

// FR-025.6: WHEN modeltap writes a new config file, THE system SHALL list the codex models
// gpt-6.2-sol, gpt-6.2-astra, and gpt-6-luna, and the agy models gemini-4-neon-high,
// gemini-4-neon-medium, gemini-4-neon-low, gemini-4-carbon-medium, and gemini-4-hydrogen-medium,
// and SHALL NOT list the claude-* models of agy.
func TestFR025_6_NewConfigModelLists(t *testing.T) {
	c, err := Parse([]byte(Template))
	if err != nil {
		t.Fatal(err)
	}
	by := map[string][]string{}
	for _, m := range c.Models {
		by[m.Backend] = append(by[m.Backend], m.ID)
		if m.Backend != BackendClaude && strings.HasPrefix(m.ID, "claude-") {
			t.Errorf("the %s backend lists %s", m.Backend, m.ID)
		}
	}
	if want := []string{"gpt-6.2-sol", "gpt-6.2-astra", "gpt-6-luna"}; !reflect.DeepEqual(by[BackendCodex], want) {
		t.Errorf("codex models %v, want %v", by[BackendCodex], want)
	}
	if want := []string{"gemini-4-neon-high", "gemini-4-neon-medium", "gemini-4-neon-low", "gemini-4-carbon-medium", "gemini-4-hydrogen-medium"}; !reflect.DeepEqual(by[BackendAgy], want) {
		t.Errorf("agy models %v, want %v", by[BackendAgy], want)
	}
	if c.CodexHome != "" || c.AgyHome != "" {
		t.Fatal("a new config sets a backend home, which has no default (FR-026.2, FR-028.2)")
	}
}

// Backend paths and homes: absolute paths, and a home that is set must be a folder.
func TestBackendPathsAndHomes(t *testing.T) {
	_, err := Parse([]byte("codex_path = \"codex\"\n"))
	mustErrKey(t, err, "codex_path", "absolute")
	_, err = Parse([]byte("agy_path = \"bin/agy\"\n"))
	mustErrKey(t, err, "agy_path", "absolute")
	_, err = Parse([]byte("codex_home = \"rel/home\"\n"))
	mustErrKey(t, err, "codex_home", "absolute")
	c := Default()
	c.Profile = "default"
	c.CodexHome = filepath.Join(t.TempDir(), "missing")
	mustErrKey(t, c.CheckRuntime(), "codex_home", "does not exist")
	c.CodexHome = t.TempDir()
	c.AgyHome = filepath.Join(t.TempDir(), "missing")
	mustErrKey(t, c.CheckRuntime(), "agy_home", "does not exist")
	c.AgyHome = t.TempDir()
	if err := c.CheckRuntime(); err != nil {
		t.Fatal(err)
	}
	if d := Default(); c.CodexHomeDir() != c.CodexHome || d.AgyHomeDir() != "" {
		t.Fatal("home folder helpers")
	}
}

// Key settings codex_sandbox (FR-033.2) and agy_agent_tools (FR-033.3): defaults, and the refusal of
// danger-full-access.
func TestKeyBackendSettings(t *testing.T) {
	c, err := Parse([]byte("[keys.a]\nagent = true\n[keys.b]\ncodex_sandbox = \"workspace-write\"\nagy_agent_tools = [\"read_file\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	a := c.Key("a")
	if a.CodexSandbox != "read-only" || !reflect.DeepEqual(a.AgyAgentTools, DefaultAgyAgentTools) {
		t.Fatalf("key defaults: %+v", a)
	}
	if b := c.Key("b"); b.CodexSandbox != "workspace-write" || !reflect.DeepEqual(b.AgyAgentTools, []string{"read_file"}) {
		t.Fatalf("key settings: %+v", b)
	}
	if u := c.Key("no-section"); u.CodexSandbox != "read-only" || !reflect.DeepEqual(u.AgyAgentTools, DefaultAgyAgentTools) {
		t.Fatalf("defaults of a key without a section: %+v", u)
	}
	for _, v := range []string{"danger-full-access", "none"} {
		_, err := Parse([]byte("[keys.x]\ncodex_sandbox = \"" + v + "\"\n"))
		mustErrKey(t, err, "keys.x.codex_sandbox", v)
	}
}
