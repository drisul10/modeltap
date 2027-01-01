package agy

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"modeltap/internal/fake"
	"modeltap/internal/prompt"
	"modeltap/internal/signin"
)

// FR-040.3: an account run uses the sign-in folder of the account through a link. The personal
// GEMINI.md, skills, MCP servers, and hooks of the account stay outside, and nothing in it changes.
func TestFR040_3_AccountHome(t *testing.T) {
	acc := filepath.Join(t.TempDir(), "gemini")
	data := filepath.Join(acc, "antigravity-cli")
	id := "00000000-0000-0000-0000-000000000000"
	for p, text := range map[string]string{"GEMINI.md": "personal", "skills/x/SKILL.md": "personal", "config/mcp_config.json": `{"mcpServers":{"tracker":{"command":"x"}}}`,
		"config/hooks.json": "{}", "antigravity-cli/settings.json": "{}", "antigravity-cli/brain/" + id + "/transcript.txt": "of the run"} {
		os.MkdirAll(filepath.Dir(filepath.Join(acc, p)), 0o700)
		os.WriteFile(filepath.Join(acc, p), []byte(text), 0o600)
	}
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, func(c *Config) { c.Account = "agy-team" })
	for range 2 { // the second call changes nothing
		if err := signin.LinkAgy(e.a.cfg.Home, acc); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := os.Readlink(filepath.Join(e.a.cfg.Home, ".gemini", "antigravity-cli")); got != data {
		t.Fatalf("link %q", got)
	}
	out := e.a.Run(context.Background(), request(t, "r1", prompt.Block{"type": "text", "text": "Hi"}), nil)
	if out.Err != nil || out.Failure != nil || e.a.Name() != "agy-team" {
		t.Fatalf("%+v", out)
	}
	ec := fake.Echoes(t, e.link)[0]
	if ec.Env["HOME"] != e.a.cfg.Home || ec.Env[FileLogin] != "1" {
		t.Fatalf("env %v", ec.Env)
	}
	if !e.a.Drain(5 * time.Second) {
		t.Fatal("the deletion did not end")
	}
	if _, err := os.Stat(filepath.Join(data, "brain", id)); !os.IsNotExist(err) {
		t.Fatal("the conversation folder of the run is left in the account")
	}
	for _, p := range []string{"GEMINI.md", "skills/x/SKILL.md", "config/hooks.json", "antigravity-cli/settings.json"} {
		if _, err := os.Stat(filepath.Join(acc, p)); err != nil {
			t.Errorf("%s of the account is gone", p)
		}
	}

	moved := filepath.Join(t.TempDir(), "gemini")
	if err := signin.LinkAgy(e.a.cfg.Home, moved); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.Readlink(filepath.Join(e.a.cfg.Home, ".gemini", "antigravity-cli")); got != filepath.Join(moved, "antigravity-cli") {
		t.Fatalf("link after a move %q", got)
	}
	own := t.TempDir()
	os.MkdirAll(filepath.Join(own, ".gemini", "antigravity-cli"), 0o700)
	if err := signin.LinkAgy(own, acc); err == nil {
		t.Fatal("a real folder was replaced by a link")
	}
}

// FR-040.5: an account without a sign-in gets the command for it.
func TestFR040_5_AccountLogin(t *testing.T) {
	line := `{"event":"result","result":{"conversation_id":"","status":"ERROR","error":"authentication failed or timed out"}}`
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Lines: []string{line}, ExitCode: 1}}}, func(c *Config) { c.Account = "agy-team" })
	out := e.a.Run(context.Background(), request(t, "r1", prompt.Block{"type": "text", "text": "Hi"}), nil)
	if out.Failure == nil || !strings.Contains(out.Failure.Message, "the account agy-team is not signed in") || !strings.Contains(out.Failure.Message, FileLogin+"=1") {
		t.Fatalf("%+v", out.Failure)
	}
	if env := e.a.Env("", nil); !slices.Contains(env, FileLogin+"=1") {
		t.Fatalf("env %q", env)
	}
}

// FR-044.3: with the shared sign-in, agy runs in the home folder of the owner, and every command gets the
// data and settings folder of modeltap. A skill in the home folder of the owner stops the run.
func TestFR044_3_SharedSignIn(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, func(c *Config) { c.Shared = true })
	out := e.a.Run(context.Background(), request(t, "r1", prompt.Block{"type": "text", "text": "Hi"}), nil)
	if out.Err != nil || out.Failure != nil {
		t.Fatalf("%+v", out)
	}
	ec := fake.Echoes(t, e.link)[0]
	if ec.Env["HOME"] != home || ec.Env[FileLogin] != "" || ec.Args[0] != "--gemini_dir="+filepath.Join(e.a.cfg.Home, ".gemini") {
		t.Fatalf("HOME %q, args %q", ec.Env["HOME"], ec.Args)
	}
	os.MkdirAll(filepath.Join(home, ".agents", "skills", "x"), 0o700)
	out = e.a.Run(context.Background(), request(t, "r2", prompt.Block{"type": "text", "text": "Hi"}), nil)
	if out.Failure == nil || !strings.Contains(out.Failure.Message, filepath.Join(home, ".agents")) || fake.Starts(e.link) != 1 {
		t.Fatalf("a run with a global skill: %+v", out.Failure)
	}
}

// FR-044.3: a default agy home that is a link uses the sign-in file behind it.
func TestFR044_3_LinkedDefaultHome(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, nil)
	if env := e.a.Env("", nil); slices.Contains(env, FileLogin+"=1") != (runtime.GOOS != "darwin") {
		t.Fatal("a home with its own sign-in uses the wrong store")
	}
	if err := signin.LinkAgy(e.a.cfg.Home, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if env := e.a.Env("", nil); !slices.Contains(env, FileLogin+"=1") || !strings.Contains(e.a.loginError().Message, " login`") {
		t.Fatalf("env %q", env)
	}
}
