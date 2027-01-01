package config

import (
	"runtime"
	"strings"
	"testing"
)

// FR-042.5: Set changes the values and keeps every other line.
func TestFR042_5_SetKeepsTheRest(t *testing.T) {
	program := "/opt/open code/opencode"
	if runtime.GOOS == "windows" {
		program = "C:" + program
	}
	_, err := Set(Template, map[string]string{"profile": "default", "opencode_path": `C:\Tools\open"code.exe`, "listen": "127.0.0.1:9000"}, map[string]string{"codex-work": "~/work/codex"})
	if err != nil && !strings.Contains(err.Error(), "absolute") { // a Windows path is not absolute on this system
		t.Fatal(err)
	}
	out, err := Set(Template, map[string]string{"profile": "default", "opencode_path": program, "listen": "127.0.0.1:9000"}, map[string]string{"codex-work": "~/work/codex"})
	if err != nil {
		t.Fatal(err)
	}
	a, b := strings.Split(Template, "\n"), strings.Split(out, "\n")
	if len(a) != len(b) {
		t.Fatalf("%d lines became %d", len(a), len(b))
	}
	var changed []string
	for i := range a {
		if a[i] != b[i] {
			changed = append(changed, b[i])
		}
	}
	want := `profile = "default"|opencode_path = "` + program + `" # FR-037.1|account_folders = { codex-work = "~/work/codex" }|listen = "127.0.0.1:9000"`
	if got := strings.Join(changed, "|"); got != want {
		t.Fatalf("changed lines:\n%s", got)
	}

	// A file of the owner: a key that is missing goes above the first table, and an account goes into its table.
	own := "profile = 'default' # mine\nallowed_hosts = [\n  \"a\",\n]\n\n# accounts\n[account_folders]\nagy-one = \"~/one\"\n\n[limits]\nmax_parallel = 2\n"
	out, err = Set(own, map[string]string{"profile": "off", "codex_home": "~/c"}, map[string]string{"codex-two": "~/two"})
	if err != nil {
		t.Fatal(err)
	}
	if out != "profile = \"off\" # mine\nallowed_hosts = [\n  \"a\",\n]\n\ncodex_home = \"~/c\"\n# accounts\n[account_folders]\ncodex-two = \"~/two\"\nagy-one = \"~/one\"\n\n[limits]\nmax_parallel = 2\n" {
		t.Fatalf("%s", out)
	}
	// A form that Set cannot change gives an error, and not a wrong file.
	if _, err := Set("profile = \"\"\"\ndefault\"\"\"\n", map[string]string{"profile": "off"}, nil); err == nil {
		t.Fatal("a value over two lines was accepted")
	}
}
