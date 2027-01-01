package cli

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"modeltap/internal/fake"
)

// FR-040.2, FR-040.3, FR-040.5, FR-040.7: serve and doctor find the accounts without a config entry. A
// request runs with the folder of its account, also for an account that appears after the start.
func TestFR040_2_3_5_ServeAndDoctor(t *testing.T) {
	fake.NotOnWindows(t, fake.NoAgy)
	e := newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "")
	agyLink := fake.InstallAgy(t, filepath.Dir(e.cfg), fake.Scenario{Runs: []fake.Run{{Lines: []string{quotaLine}}, {Fixture: "plain"}}})
	codexLink := fake.InstallCodex(t, filepath.Dir(e.cfg), fake.Scenario{Runs: []fake.Run{{Lines: codexTurn(2500)}}})
	b, _ := os.ReadFile(e.cfg)
	os.WriteFile(e.cfg, []byte("codex_path = \""+codexLink+"\"\nagy_path = \""+agyLink+"\"\n"+strings.Replace(string(b), "discover_accounts = false", "discover_accounts = true", 1)), 0o600)
	home := t.TempDir()
	fake.SetHome(t, home)
	mk := func(p, text string) {
		os.MkdirAll(filepath.Dir(filepath.Join(home, p)), 0o700)
		os.WriteFile(filepath.Join(home, p), []byte(text), 0o600)
	}
	mk(".claude-work/.claude.json", "{}")
	mk(".claude-old/.claude.json", "")
	mk(".agy-team/gemini/GEMINI.md", "personal")
	mk(".codex-work/auth.json", "{}")
	mk(".codex-work/AGENTS.md", "personal")
	mk(".agy-team/gemini/antigravity-cli/settings.json", "{}")

	code, out, errs := e.run("doctor")
	for _, want := range []string{"ok agy-team signed in", "ok codex-work signed in with ChatGPT", "ok claude-work signed in", "skip claude-old not signed in. Sign in with `CLAUDE_CONFIG_DIR=" + home + "/.claude-old claude auth login`", "skip jev no TypeSafe key"} {
		if code != 0 || !has(out, want) {
			t.Fatalf("doctor %d has no %q:\n%s%s", code, want, out, errs)
		}
	}
	if strings.Contains(out, "@") {
		t.Fatalf("doctor prints an account address:\n%s", out)
	}

	e.serve(t)
	key := e.key(t, "k")
	post := func(model string) (int, string) {
		req, _ := http.NewRequest("POST", "http://"+e.listen+"/v1/messages", strings.NewReader(`{"model":"`+model+`","max_tokens":10,"messages":[{"role":"user","content":"Hi"}]}`))
		req.Header.Set("x-api-key", key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode == 500 {
			b, _ := io.ReadAll(resp.Body)
			t.Fatalf("%s: %s", model, b)
		}
		return resp.StatusCode, resp.Header.Get("x-modeltap-backend-version") + resp.Header.Get("x-modeltap-claude-version")
	}
	if code, v := post("agy-team/gemini-4-neon:low"); code != 200 || v == "" {
		t.Fatalf("agy-team %d %q", code, v)
	}
	ec := fake.Echoes(t, agyLink)
	if got := ec[len(ec)-1].Env["HOME"]; got != filepath.Join(e.data, "accounts", "agy-team") {
		t.Fatalf("HOME %q", got)
	}
	if code, v := post("codex-work/gpt-6-luna"); code != 200 || v == "" { // the AGENTS.md of the account does not stop the run
		t.Fatalf("codex-work %d %q", code, v)
	}
	ec = fake.Echoes(t, codexLink)
	own := filepath.Join(e.data, "accounts", "codex-work")
	if got := ec[len(ec)-1].Env["CODEX_HOME"]; got != own {
		t.Fatalf("CODEX_HOME %q", got)
	}
	if got, _ := os.Readlink(filepath.Join(own, "auth.json")); got != filepath.Join(home, ".codex-work", "auth.json") {
		t.Fatalf("the sign-in link of codex-work is %q", got)
	}
	if code, _ := post("claude-late/haiku"); code != 404 {
		t.Fatalf("an unknown account: %d", code)
	}
	mk(".claude-late/.claude.json", "{}")
	for account, dir := range map[string]string{"claude-work": ".claude-work", "claude-late": ".claude-late", "claude": ""} {
		if code, _ := post(account + "/haiku"); code != 200 {
			t.Fatalf("%s: %d", account, code)
		}
		want := filepath.Join(home, dir)
		if dir == "" {
			want = filepath.Join(filepath.Dir(e.cfg), "profile")
		}
		ec := fake.Echoes(t, e.link)
		if got := ec[len(ec)-1].Env["CLAUDE_CONFIG_DIR"]; got != want {
			t.Fatalf("%s ran with %q", account, got)
		}
	}
	code, out, _ = e.run("keys", "create", "p", "--model", "agy-team/gemini-4-neon:low")
	if code != 0 || !strings.Contains(out, "MODELTAP_MODEL=agy-team/gemini-4-neon:low\n") || !strings.Contains(out, "Accounts, in place of the provider: agy-team, claude-late, claude-old, claude-work, codex-work.") {
		t.Fatalf("%d %s", code, out)
	}
}

// FR-041.3: doctor checks the key file of Jev as a request does, and does not print its text.
func TestFR041_3_DoctorKeyFile(t *testing.T) {
	e := newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "")
	p := filepath.Join(filepath.Dir(e.cfg), "jev.key")
	for _, tc := range []struct {
		text string
		mode os.FileMode
		code int
		want string
	}{
		{"ts-secret\n", 0o600, 0, "ok jev TypeSafe key in"},
		{"(umask 077; ts-secret > file)", 0o600, 1, "FAIL jev " + p + " holds no TypeSafe key"},
		{"", 0o600, 1, "holds no TypeSafe key"},
		{"ts-secret", 0o644, 1, "chmod 600"},
	} {
		os.WriteFile(p, []byte(tc.text), 0o600)
		os.Chmod(p, tc.mode)
		if tc.mode != 0o600 && runtime.GOOS == "windows" {
			continue // no mode bits there
		}
		if code, out, _ := e.run("doctor"); code != tc.code || !has(out, tc.want) || strings.Contains(out, "ts-secret") {
			t.Errorf("%q %v: %d\n%s", tc.text, tc.mode, code, out)
		}
	}
}
