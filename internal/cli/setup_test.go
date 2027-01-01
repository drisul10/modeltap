package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"modeltap/internal/config"
	"modeltap/internal/fake"
	"modeltap/internal/signin"
)

// computer is a home folder with fake tools. Each tool has a sign-in state in its files, as the real one.
type computer struct {
	env
	home, bin string
	claude    string // the fake that runs the model requests
}

// The scripts answer the sign-in commands. For every other command they start the fake of the package.
const (
	claudeScript = `d="${CLAUDE_CONFIG_DIR:-$HOME/.claude}"
case "$1 $2" in
"auth status") if [ -s "$d/.claude.json" ]; then echo '{"loggedIn": true}'; else echo '{"loggedIn": false}'; exit 1; fi;;
"auth login") mkdir -p "$d"; echo '{}' > "$d/.claude.json";;
*) exec "FAKE" "$@";;
esac`
	codexScript = `d="${CODEX_HOME:-$HOME/.codex}"
case "$1 $2" in
"login status") [ -s "$d/auth.json" ];;
"login ") echo '{}' > "$d/auth.json";;
*) exec "FAKE" "$@";;
esac`
	// KEYSTORE stands for the key store of the system, which agy finds only from the real home folder.
	agyScript = `g="$HOME/.gemini"; [ "$HOME" = "USER" ] && k="KEYSTORE" || k="$g/keystore"
case "$1" in --gemini_dir=*) g="${1#--gemini_dir=}"; shift;; esac
[ -n "$AGY_CLI_FORCE_FILE_TOKEN_STORAGE" ] && k="$g/antigravity-cli/antigravity-oauth-token"
case "$1 $2" in
"login --status") [ -s "$k" ];;
"login ") mkdir -p "$g/antigravity-cli" "$(dirname "$k")"; echo x > "$k";;
*) exec "FAKE" "$@";;
esac`
)

func newComputer(t *testing.T, sc fake.Scenario, tools ...string) *computer {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake tools of this test are shell scripts")
	}
	home := realPath(fake.ShortDir(t))
	for _, k := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME", "XDG_DATA_HOME"} {
		t.Setenv(k, "") // the shell of the developer
	}
	t.Setenv("HOME", home)
	m := &computer{home: home, bin: filepath.Join(home, "tools"), env: env{cfg: filepath.Join(home, ".config", "modeltap", "config.toml"), data: filepath.Join(home, ".local", "share", "modeltap")}}
	t.Setenv("PATH", m.bin+":/usr/bin:/bin")
	old := toolDirs
	toolDirs = func(string) []string { return nil }
	t.Cleanup(func() { toolDirs = old })
	os.MkdirAll(m.bin, 0o755)
	work := t.TempDir()
	for _, n := range tools {
		var link, script string
		switch n {
		case "claude":
			link, script = fake.Install(t, work, sc), claudeScript
			m.claude = link
		case "codex":
			link, script = fake.InstallCodex(t, work, fake.Scenario{Runs: []fake.Run{{Lines: codexTurn(2500)}}}), codexScript
		case "agy":
			link, script = fake.InstallAgy(t, work, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}), agyScript
		case "opencode":
			link, script = fake.InstallOpenCode(t, work, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}), `exec "FAKE" "$@"`
		}
		script = strings.NewReplacer("FAKE", link, "USER", home, "KEYSTORE", filepath.Join(home, "Library", "agy-key")).Replace(script)
		os.WriteFile(filepath.Join(m.bin, n), []byte("#!/bin/sh\n"+script+"\n"), 0o755)
	}
	useBackground(t, m.env)
	return m
}

func (m *computer) file(t *testing.T, name, text string) {
	t.Helper()
	p := filepath.Join(m.home, name)
	os.MkdirAll(filepath.Dir(p), 0o700)
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// signInAll signs the user in to claude, codex, and agy, with personal files that no run may get.
func (m *computer) signInAll(t *testing.T) {
	m.file(t, ".claude/.claude.json", "{}")
	m.file(t, ".codex/auth.json", "{}")
	m.file(t, ".codex/AGENTS.md", "personal")
	m.file(t, "Library/agy-key", "x")
}

// types runs modeltap in a terminal in which the user types the lines.
func (m *computer) types(dir string, lines []string, args ...string) (int, string) {
	var out bytes.Buffer
	a := &app{configPath: config.DefaultPath(), stdout: &out, stderr: &out, ctx: context.Background(), tty: true, dir: dir,
		stdin: bufio.NewReader(strings.NewReader(strings.Join(lines, "\n") + "\n"))}
	code := a.main(args)
	return code, out.String()
}

func (m *computer) config(t *testing.T) config.Config {
	t.Helper()
	c, err := config.Load(m.cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// form is a run in which the model fills in the form.
func form(w wish) fake.Run {
	return fake.Run{Lines: fake.Edit(fake.Fixture("structured"), "result", "", func(m map[string]any) {
		b, _ := json.Marshal(w)
		var v any
		json.Unmarshal(b, &v)
		m["structured_output"] = v
	})}
}

func inOrder(t *testing.T, out string, want ...string) {
	t.Helper()
	rest := out
	for _, w := range want {
		_, after, ok := strings.Cut(rest, w)
		if !ok {
			t.Fatalf("no %q in this place of:\n%s", w, out)
		}
		rest = after
	}
}

// FR-042, FR-043, FR-044, FR-045, FR-046: the first `modeltap` on a new computer. It finds the tools, uses
// their sign-ins, starts the service, reads "also add codex-xyz and agy-xyz", creates the missing account,
// and connects a project. The second `modeltap` shows the state.
func TestFR042_FirstRun(t *testing.T) {
	text := "also add codex-xyz and agy-xyz"
	m := newComputer(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}, Match: map[string]fake.Run{text: form(wish{Steps: []wishStep{
		{Action: "add_account", Provider: "codex", Name: "codex-xyz"}, {Action: "add_account", Provider: "agy", Name: "xyz"}}})}}, "claude", "codex", "agy")
	m.signInAll(t)
	m.file(t, ".codex-xyz/auth.json", "{}")
	m.file(t, "dev/my-app/package.json", "{}")
	app := filepath.Join(m.home, "dev", "my-app")

	code, out := m.types(app, []string{"", text, "y", "", ""})
	if code != 0 {
		t.Fatalf("%d\n%s", code, out)
	}
	inOrder(t, out, "Found: claude (signed in), codex (signed in), agy (signed in)", "Use these three? [Y/n]", "The service runs",
		"Accounts: codex-xyz (signed in)", "Add another account?", "claude/haiku", "codex-xyz in ~/.codex-xyz is ready",
		"I will do this:", "1. Create agy-xyz in ~/.agy-xyz and open its sign-in", "Continue? [Y/n]", "agy-xyz is signed in",
		"Connect a project? Folder [~/dev/my-app]", "Model [claude/sonnet]", "Connected ~/dev/my-app", "modeltap runs on http://127.0.0.1:")
	if strings.Contains(out, "mt-") {
		t.Fatalf("the setup shows a key:\n%s", out)
	}
	t.Logf("the first run:\n%s", out)

	c := m.config(t)
	if c.Profile != "default" || c.CodexPath != "~/tools/codex" || c.CodexHome != "~/.local/share/modeltap/codex-home" || c.AgySignIn != config.SignInShared || c.OpenCodeHome != "" {
		t.Fatalf("config %+v", c)
	}
	if got := signin.CodexFolder(c.CodexHomeDir()); got != filepath.Join(m.home, ".codex") {
		t.Fatalf("the codex home uses %q", got)
	}
	if _, err := os.Lstat(filepath.Join(c.CodexHomeDir(), "AGENTS.md")); err == nil {
		t.Fatal("the personal AGENTS.md is in the codex home")
	}
	if !strings.Contains(read(t, m.cfg), "# Claude Code config folder that holds your login") {
		t.Fatal("the config lost its comments")
	}
	// The text went to the model once, with the account names and without a key or a path.
	e := fake.Echoes(t, m.claude)
	if len(e) != 1 || !strings.Contains(e[0].Stdin, text) || !strings.Contains(e[0].Stdin, "Accounts that exist: codex-xyz") || strings.Contains(e[0].Stdin, "mt-") || strings.Contains(e[0].Stdin, m.home) {
		t.Fatalf("model requests %d: %+v", len(e), e)
	}

	// The key of the project works, and the key of the setup is gone.
	v := envValues(read(t, filepath.Join(app, ".env")))
	req, _ := http.NewRequest("POST", v["ANTHROPIC_BASE_URL"]+"/v1/messages", strings.NewReader(fmt.Sprintf(`{"model":%q,"max_tokens":10,"messages":[{"role":"user","content":"Hi"}]}`, v["MODELTAP_MODEL"])))
	req.Header.Set("x-api-key", v["ANTHROPIC_API_KEY"])
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 200 {
		t.Fatalf("the first request of the project: %v %v", resp, err)
	}
	if _, out := m.types(app, nil, "keys", "list"); strings.Contains(out, setupKey) || !strings.Contains(out, "my-app") {
		t.Fatalf("keys:\n%s", out)
	}

	code, out = m.types(app, nil)
	if code != 0 || !strings.Contains(out, "Sign-ins: claude, codex, codex-xyz, agy, agy-xyz\nProjects: 1 (") || !strings.Contains(out, "~/dev/my-app is connected with the key my-app and the model claude/sonnet") || strings.Contains(out, "?") {
		t.Fatalf("the second run %d:\n%s", code, out)
	}
	// FR-046.2: a stopped service starts again.
	m.types(app, nil, "stop")
	if code, out = m.types(app, nil); code != 0 || !strings.Contains(out, "Started the service.") || health(&c) == "" {
		t.Fatalf("after a stop %d:\n%s", code, out)
	}
	// FR-046.4: a project without a key gets the question, and "n" changes nothing.
	m.file(t, "dev/other/go.mod", "module x")
	other := filepath.Join(m.home, "dev", "other")
	if code, out = m.types(other, []string{"n"}); code != 0 || !strings.Contains(out, "Connect the project ~/dev/other? [Y/n]") {
		t.Fatalf("%d:\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(other, ".env")); err == nil {
		t.Fatal("no wrote a .env file")
	}
	if code, out = m.types(other, []string{"", "?", "nope/x", "codex/gpt-6-luna:low"}); code != 0 || !strings.Contains(out, "  claude/claude-opus-5-5\n") || !strings.Contains(out, "model: nope/x") || envValues(read(t, filepath.Join(other, ".env")))["MODELTAP_MODEL"] != "codex/gpt-6-luna:low" {
		t.Fatalf("%d:\n%s", code, out)
	}
}

// FR-042.3, FR-042.4: only the chosen tools go into the config, a tool without a sign-in gets one, and
// modeltap works without Claude Code.
func TestFR042_3_WithoutClaude(t *testing.T) {
	m := newComputer(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "claude", "codex")
	m.file(t, ".codex/config.toml", "")
	code, out := m.types(m.home, []string{"n", "n", "y", "y", "", ""})
	if code != 0 {
		t.Fatalf("%d\n%s", code, out)
	}
	inOrder(t, out, "claude (not signed in), codex (not signed in)", "Use both?", "Use claude?", "Use codex?", "codex is not signed in. Sign in now?", "The service runs", "Connect a project? Write its folder")
	c := m.config(t)
	if c.Profile != config.ProfileOff || !slices.Equal(c.Providers(), []string{"codex"}) || suggestedModel(&c) != "codex/gpt-6.2-sol" {
		t.Fatalf("%q %q", c.Profile, c.Providers())
	}
	if fake.Starts(m.claude) != 0 {
		t.Fatal("the setup sent a model request")
	}
	// A later setup offers the other tool, keeps the rest, and restarts the service.
	m.file(t, ".claude/.claude.json", "{}")
	code, out = m.types(m.home, []string{"y", "", ""}, "setup")
	if c = m.config(t); code != 0 || c.Profile != "default" || !strings.Contains(out, "Also found: claude (signed in). Use it?") || !strings.Contains(out, "The service runs with the new settings.") {
		t.Fatalf("%d %q\n%s", code, c.Profile, out)
	}
}

// FR-042.2: without a tool, without a terminal, and after an end of the input, the setup writes no config.
func TestFR042_2_NothingWithoutAnAnswer(t *testing.T) {
	m := newComputer(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}})
	if code, out := m.types(m.home, nil); code != 1 || !strings.Contains(out, "modeltap needs one of these tools") {
		t.Fatalf("no tool: %d %s", code, out)
	}
	os.WriteFile(filepath.Join(m.bin, "claude"), []byte("#!/bin/sh\necho '{\"loggedIn\": true}'\n"), 0o755)
	a := &app{configPath: m.cfg, stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{}, dir: m.home}
	if code := a.main(nil); code != 1 || !strings.Contains(a.stderr.(*bytes.Buffer).String(), "in a terminal window") {
		t.Fatalf("no terminal: %d %s", code, a.stderr)
	}
	var out bytes.Buffer
	a = &app{configPath: m.cfg, stdout: &out, stderr: &out, dir: m.home, tty: true, stdin: bufio.NewReader(strings.NewReader(""))}
	if code := a.main(nil); code != 1 || !strings.Contains(out.String(), "stopped") {
		t.Fatalf("end of the input: %d %s", code, out.String())
	}
	if _, err := os.Stat(m.cfg); err == nil {
		t.Fatal("the config exists")
	}
}

// FR-043: nothing changes before a yes, a wrong form does nothing, and the next model takes over.
func TestFR043_PlainText(t *testing.T) {
	bad := form(wish{Steps: []wishStep{
		{Action: "add_account", Provider: "opencode", Name: "two"},
		{Action: "add_account", Provider: "codex", Name: "../x"},
		{Action: "add_account", Provider: "codex", Name: "y", Folder: "not/full"},
		{Action: "connect_project", Folder: "/none"},
		{Action: "use_tool", Provider: "agy"},
		{Action: "use_tool", Provider: "claude"},
	}, Unclear: "I cannot \x1b[31mdelete files."})
	one := form(wish{Steps: []wishStep{{Action: "add_account", Provider: "claude", Name: "claude-work"}, {Action: "add_account", Provider: "claude", Name: "work"}}})
	folder := form(wish{Steps: []wishStep{{Action: "add_account", Provider: "codex", Name: "client", Folder: "~/work/codex"}}})
	m := newComputer(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}, Match: map[string]fake.Run{"wrong things": bad, "claude work": one, "client folder": folder, "limit": {Fixture: "synthetic_plan_limit"}}}, "claude", "codex")
	m.signInAll(t)
	m.file(t, "work/codex/auth.json", "{}")
	if code, out := m.types(m.home, []string{"", "", ""}); code != 0 {
		t.Fatalf("%s", out)
	}
	before := read(t, m.cfg)

	_, out := m.types(m.home, nil, "setup", "wrong", "things")
	for _, w := range []string{"more than one account of claude, codex, and agy, and not of opencode", `"../x" is no account name`, `"not/full" is not a full path`, "/none is not a folder", "did not find agy", "claude is already in use", "I cannot [31mdelete files."} {
		if !strings.Contains(out, w) {
			t.Errorf("no %q in:\n%s", w, out)
		}
	}
	if strings.Contains(out, "Continue?") || strings.Contains(out, "\x1b") {
		t.Fatalf("%q", out)
	}
	_, out = m.types(m.home, []string{"n"}, "setup", "add claude work")
	if strings.Count(out, "Create claude-work in ~/.claude-work") != 1 || !strings.Contains(out, "Changed nothing.") || read(t, m.cfg) != before {
		t.Fatalf("after no:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(m.home, ".claude-work")); err == nil {
		t.Fatal("no made the folder")
	}
	code, out := m.types(m.home, []string{"y"}, "setup", "client folder")
	c := m.config(t)
	if code != 0 || c.AccountFolders["codex-client"] != "~/work/codex" || !strings.Contains(out, "Add codex-client from the folder ~/work/codex") || !strings.Contains(out, "new settings") {
		t.Fatalf("%d %v\n%s", code, c.AccountFolders, out)
	}
	if _, ok := c.FindAccount("codex-client"); !ok {
		t.Fatal("the account does not work")
	}
	// The plan limit of claude: codex reads the text. Its fake gives no form, so the setup names the error.
	_, out = m.types(m.home, nil, "setup", "limit")
	if !strings.Contains(out, "Reading your text with claude/haiku.\nReading your text with codex/gpt-6-luna.\nmodeltap: no model could read the text. The last error is: codex/gpt-6-luna:") {
		t.Fatalf("%s", out)
	}
}

// FR-044.3: a skill in the home folder of the owner, or a system without the sign-in of the owner, gives agy
// its own sign-in.
func TestFR044_3_OwnAgySignIn(t *testing.T) {
	m := newComputer(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "agy")
	m.signInAll(t)
	m.file(t, ".agents/skills/x/SKILL.md", "personal")
	code, out := m.types(m.home, []string{"y", "y", "", ""})
	c := m.config(t)
	if code != 0 || c.AgySignIn != config.SignInOwn || !strings.Contains(out, "cannot share the sign-in of agy") || !strings.Contains(out, "The service runs") {
		t.Fatalf("%d %q\n%s", code, c.AgySignIn, out)
	}
	if !signedIn("agy", c.Agy(), runPlace(&c, "agy")) {
		t.Fatal("the agy home has no sign-in")
	}
}

// FR-047.6: on Windows, the program file next to the .cmd file of npm.
func TestFR047_6_NpmToolsOnWindows(t *testing.T) {
	npm := t.TempDir()
	for name, file := range map[string]string{
		"claude":   "node_modules/@anthropic-ai/claude-code/bin/claude.exe",
		"codex":    "node_modules/@openai/codex/node_modules/@openai/codex-win32-x64/vendor/x86_64-pc-windows-msvc/bin/codex.exe",
		"opencode": "node_modules/opencode-ai/bin/opencode.exe",
	} {
		p := filepath.Join(npm, filepath.FromSlash(file))
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, nil, 0o755)
		if got := nativeTool(name, filepath.Join(npm, name+".cmd"), "windows"); got != p {
			t.Errorf("%s: %q", name, got)
		}
	}
	if got := nativeTool("agy", filepath.Join(npm, "agy.cmd"), "windows"); got != filepath.Join(npm, "agy.cmd") {
		t.Errorf("agy: %q", got)
	}
	if got := nativeTool("codex", "/usr/bin/codex", "linux"); got != "/usr/bin/codex" {
		t.Errorf("linux: %q", got)
	}
}
