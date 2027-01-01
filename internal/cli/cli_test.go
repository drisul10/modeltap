package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func run(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := Run(args, &out, &errb)
	return code, out.String(), errb.String()
}

// FR-017.5: the CLI has serve, install, uninstall, start, stop, restart, status, logs, keys, stats,
// doctor, config, ps, and kill.
func TestFR017_5_ListsTheCommands(t *testing.T) {
	code, out, _ := run("help")
	if code != 0 {
		t.Fatal(code)
	}
	for _, c := range []string{"serve", "install", "uninstall", "start", "stop", "restart", "status", "logs", "keys", "stats", "doctor", "config", "ps", "kill"} {
		if !strings.Contains(out, "\n  "+c+" ") {
			t.Fatalf("help does not list %q:\n%s", c, out)
		}
		found := false
		for _, cmd := range Commands {
			found = found || cmd.name == c
		}
		if !found {
			t.Fatalf("no command %q", c)
		}
	}
	if code, _, _ := run("frobnicate"); code != 2 {
		t.Fatal("unknown command accepted")
	}
}

// FR-017.8, FR-017.9: config init writes a file once, and config show prints the effective config.
func TestFR017_8_ConfigInitAndShowCommands(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.toml")
	if code, _, e := run("--config", p, "config", "init"); code != 0 {
		t.Fatal(e)
	}
	if code, _, e := run("--config", p, "config", "init"); code != 1 || !strings.Contains(e, "--force") {
		t.Fatalf("second init: %d %s", code, e)
	}
	if code, _, _ := run("--config", p, "config", "init", "--force"); code != 0 {
		t.Fatal("init --force failed")
	}
	code, out, _ := run("--config="+p, "config", "show")
	if code != 0 || !strings.Contains(out, "max_parallel = 3") || !strings.Contains(out, "log_content = false") {
		t.Fatalf("%d %s", code, out)
	}
	os.WriteFile(p, []byte("bogus = 1\n"), 0o600)
	if code, _, e := run("--config", p, "config", "show"); code != 1 || !strings.Contains(e, "bogus") {
		t.Fatalf("FR-017.10: %d %s", code, e)
	}
}

// FR-009.2, FR-009.3, FR-009.4: keys create prints the key once, list hides it, revoke removes it.
func TestFR009_2_KeysCommands(t *testing.T) {
	dir := filepath.ToSlash(t.TempDir())
	p := filepath.Join(dir, "config.toml")
	os.WriteFile(p, []byte("data_dir = \""+dir+"/data\"\n[keys.app]\nrequests_per_minute = 5\n"), 0o600)
	code, out, e := run("--config", p, "keys", "create", "app")
	if code != 0 {
		t.Fatal(e)
	}
	var key string
	for _, f := range strings.Fields(out) {
		if strings.HasPrefix(f, "mt-") {
			key = f
		}
	}
	if key == "" {
		t.Fatalf("no key printed: %s", out)
	}
	_, list, _ := run("--config", p, "keys", "list")
	if strings.Contains(list, key) || !strings.Contains(list, "app") || !strings.Contains(list, "requests_per_minute=5") || !strings.Contains(list, "never") {
		t.Fatalf("list: %s", list)
	}
	if code, _, _ := run("--config", p, "keys", "revoke", "app"); code != 0 {
		t.Fatal("revoke failed")
	}
	_, list, _ = run("--config", p, "keys", "list")
	if strings.Contains(list, "app ") {
		t.Fatalf("revoked key listed: %s", list)
	}
	_, list, _ = run("--config", p, "keys", "list", "--all")
	if !strings.Contains(list, "revoked") {
		t.Fatalf("list --all: %s", list)
	}
}

// FR-003.6: serve refuses to start without a profile folder and prints the problem.
func TestFR003_6_ServeRefusesWithoutProfile(t *testing.T) {
	dir := filepath.ToSlash(t.TempDir())
	p := filepath.Join(dir, "config.toml")
	os.WriteFile(p, []byte("data_dir = \""+dir+"/data\"\nlisten = \"127.0.0.1:1\"\n"), 0o600)
	code, _, e := run("--config", p, "serve")
	if code != 1 || !strings.Contains(e, "profile") {
		t.Fatalf("%d %s", code, e)
	}
	os.WriteFile(p, []byte("profile = \""+dir+"/missing\"\n"), 0o600)
	code, _, e = run("--config", p, "serve")
	if code != 1 || !strings.Contains(e, "does not exist") {
		t.Fatalf("%d %s", code, e)
	}
}

// FR-039.1, FR-039.2, FR-039.3: keys create prints the lines for the .env file of a project, --env
// prints only them, and a wrong model name creates no key.
func TestFR039_1_2_3_KeyEnv(t *testing.T) {
	dir := filepath.ToSlash(t.TempDir())
	p := filepath.Join(dir, "config.toml")
	os.WriteFile(p, []byte("discover_accounts = false\ndata_dir = \""+dir+"/data\"\nlisten = \"127.0.0.1:8999\"\nopencode_home = \""+dir+"\"\n"), 0o600)
	code, out, e := run("--config", p, "keys", "create", "shop", "--model", "opencode/deepseek-v4.1-flash:high", "--env")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if code != 0 || len(lines) != 3 || lines[0] != "ANTHROPIC_BASE_URL=http://127.0.0.1:8999" || !strings.HasPrefix(lines[1], "ANTHROPIC_API_KEY=mt-") || lines[2] != "MODELTAP_MODEL=opencode/deepseek-v4.1-flash:high" {
		t.Fatalf("%d %q %s", code, out, e)
	}
	code, out, _ = run("--config", p, "keys", "create", "blog")
	if code != 0 || !strings.Contains(out, "MODELTAP_MODEL=claude/claude-opus-5-5\n") || !strings.Contains(out, "Providers of this modeltap: claude, opencode.") {
		t.Fatalf("%d %s", code, out)
	}
	// FR-041.5: the lines of the TypeSafe SDK.
	for model, want := range map[string]string{"jev": "jev-latest", "jev/jev-1.16.0": "jev-1.16.0"} {
		code, out, _ = run("--config", p, "keys", "create", "j-"+want, "--model", model, "--env")
		lines := strings.Split(strings.TrimSpace(out), "\n")
		if code != 0 || len(lines) != 3 || lines[0] != "TYPESAFE_BASE_URL=http://127.0.0.1:8999" || !strings.HasPrefix(lines[1], "TYPESAFE_API_KEY=mt-") || lines[2] != "TYPESAFE_DEFAULT_MODEL="+want {
			t.Fatalf("%d %q", code, out)
		}
	}
	for _, args := range [][]string{{"bad", "--model", "nope"}, {"bad", "--model", "codex/gpt-6-luna"}, {"bad", "--what"}, {"--env"}, {"bad", "worse"}} {
		if code, _, _ := run(append([]string{"--config", p, "keys", "create"}, args...)...); code == 0 {
			t.Errorf("%q made a key", args)
		}
	}
	if _, list, _ := run("--config", p, "keys", "list", "--all"); strings.Contains(list, "bad") {
		t.Fatalf("a refused command left a key: %s", list)
	}
}
