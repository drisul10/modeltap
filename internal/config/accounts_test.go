package config

import (
	"modeltap/internal/fake"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func accountHome(t *testing.T) string {
	t.Helper()
	withAgy(t)
	home := t.TempDir()
	fake.SetHome(t, home)
	for _, d := range []string{".claude-work", ".claude-empty", ".agy-team/gemini/antigravity-cli", ".agy-test/.gemini/antigravity-cli", ".agy-none/gemini", ".agy-a b/gemini/antigravity-cli", ".codex-work", ".codex-empty", "codex-visible"} {
		os.MkdirAll(filepath.Join(home, d), 0o700)
	}
	os.WriteFile(filepath.Join(home, ".claude-work", ".claude.json"), []byte("{}"), 0o600)
	os.WriteFile(filepath.Join(home, ".claude-file"), nil, 0o600)
	os.WriteFile(filepath.Join(home, ".codex-work", "auth.json"), []byte("{}"), 0o600)
	os.WriteFile(filepath.Join(home, "codex-visible", "config.toml"), nil, 0o600)
	return home
}

// FR-040.1: modeltap finds the accounts in the home folder, also one that appears later, and
// discover_accounts turns this off.
func TestFR040_1_Accounts(t *testing.T) {
	home := accountHome(t)
	c := Default()
	if got := c.AccountNames(); !slices.Equal(got, []string{"agy-team", "agy-test", "claude-work", "codex-work"}) {
		t.Fatalf("%q", got)
	}
	if a, _ := c.FindAccount("agy-test"); a.Dir != filepath.Join(home, ".agy-test", ".gemini") || a.Provider != "agy" {
		t.Fatalf("%+v", a)
	}
	os.MkdirAll(filepath.Join(home, ".agy-late/gemini/antigravity-cli"), 0o700)
	if _, ok := c.FindAccount("agy-late"); !ok {
		t.Fatal("a new account is not found")
	}
	c.DiscoverAccounts = false
	if got := c.Accounts(); len(got) != 0 {
		t.Fatalf("%+v", got)
	}
}

// FR-040.6: account_folders names accounts in other folders. They work without the search in the home folder.
func TestFR040_6_AccountFolders(t *testing.T) {
	home := accountHome(t)
	c, err := Parse([]byte(`discover_accounts = false
account_folders = { codex-client = "~/codex-visible", agy-client = "~/.agy-team", claude-gone = "~/none" }`))
	if err != nil {
		t.Fatal(err)
	}
	want := []Account{{Name: "agy-client", Provider: "agy", Dir: filepath.Join(home, ".agy-team", "gemini")}, {Name: "codex-client", Provider: "codex", Dir: filepath.Join(home, "codex-visible")}}
	if got := c.Accounts(); !slices.Equal(got, want) {
		t.Fatalf("%+v", got)
	}
	for text, key := range map[string]string{`account_folders = { work = "~/x" }`: "account_folders.work", `account_folders = { opencode-x = "~/x" }`: "account_folders.opencode-x", `account_folders = { codex-x = "x" }`: "account_folders.codex-x", `agy_sign_in = "x"`: "agy_sign_in"} {
		_, err := Parse([]byte(text))
		mustErrKey(t, err, key, "")
	}
}

// FR-040.2: an account name takes the place of the provider. The default providers stay as they are.
func TestFR040_2_AccountModels(t *testing.T) {
	accountHome(t)
	c := Default() // without agy_home: an account does not need it
	for name, want := range map[string][4]string{
		"agy-team/gemini-4-neon:low": {"agy-team/gemini-4-neon", "agy-team", "gemini-4-neon", "low"},
		"agy-team/gemini-4-neon-low": {"gemini-4-neon-low", "agy-team", "gemini-4-neon-low", ""},
		"codex-work/gpt-6-luna:low":  {"gpt-6-luna", "codex-work", "gpt-6-luna", "low"},
		"claude-work/sonnet:high":    {"claude-sonnet-5-5", "claude-work", "claude-sonnet-5-5", "high"},
		"claude-work/claude-new-9":   {"claude-work/claude-new-9", "claude-work", "claude-new-9", ""},
		"claude/sonnet":              {"claude-sonnet-5-5", "", "claude-sonnet-5-5", ""},
		"claude-sonnet-5-5":          {"claude-sonnet-5-5", "", "claude-sonnet-5-5", ""},
	} {
		m, effort, e := c.ResolveModel(name)
		if e != nil {
			t.Errorf("%s: %v", name, e)
			continue
		}
		cm := m.ClaudeModel
		if cm == "" {
			cm = m.ID
		}
		if got := [4]string{m.ID, m.Account, cm, effort}; got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
	for name, want := range map[string]struct {
		status int
		text   string
	}{
		"agy-seven/x":            {404, "no account agy-seven. The accounts of this modeltap are: agy-team, agy-test, claude-work, codex-work"},
		"codex-second/x":         {404, "no account codex-second"},
		"agy/gemini-4-neon":      {404, "Set agy_home"},
		"agy-team/x y":           {404, "not a model name"},
		"claude-work/sonnet:big": {400, "unknown effort level"},
		"jev/jev-1.16.0":         {400, "POST /v1/systemone"},
		"other/x":                {404, "model: other/x"},
	} {
		if _, _, e := c.ResolveModel(name); e == nil || e.Status != want.status || !strings.Contains(e.Message, want.text) {
			t.Errorf("%s: %+v", name, e)
		}
	}
	for name, want := range map[string]string{"agy": "agy", "agy-team": "agy", "claude-work": "claude", "jev": "jev", "x-y": "x-y"} {
		if got := ProviderOf(name); got != want {
			t.Errorf("ProviderOf(%s) = %s", name, got)
		}
	}
}

// FR-041.2: the TypeSafe key goes to an https address only.
func TestFR041_2_JevURL(t *testing.T) {
	for url, ok := range map[string]bool{"https://api.typesafe.ai": true, "https://api.us.typesafe.ai/": true, "http://127.0.0.1:9": true,
		"http://api.typesafe.ai": false, "http://127.0.0.1.example.com": false, "https://u:p@api.typesafe.ai": false, "api.typesafe.ai": false, "": false} {
		if err := checkJevURL(url); (err == nil) != ok {
			t.Errorf("%q: %v", url, err)
		}
	}
}
