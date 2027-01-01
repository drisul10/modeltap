package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"modeltap/internal/api"
	"modeltap/internal/backend"
	"modeltap/internal/config"
	"modeltap/internal/fake"
)

// mkAccounts makes the folders of agy-team and claude-work in the home folder.
func mkAccounts(t *testing.T, home string) {
	t.Helper()
	for _, d := range []string{".agy-team/gemini/antigravity-cli", ".claude-work"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(home, ".claude-work", ".claude.json"), []byte("{}"), 0o600)
}

// FR-040.2, FR-040.4: a request with an account name runs on that account. The log names it, and a
// plan limit or paid overage pauses only that account.
func TestFR040_2_4_Accounts(t *testing.T) {
	for _, tc := range []struct{ provider, account, model, version string }{
		{"agy", "agy-team", "gemini-4-neon", "x-modeltap-backend-version"},
		{"claude", "claude-work", "sonnet", "x-modeltap-claude-version"},
	} {
		t.Run(tc.account, func(t *testing.T) {
			if tc.provider == "agy" {
				fake.NotOnWindows(t, fake.NoAgy)
			}
			h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, func(c *config.Config) { c.DiscoverAccounts = true })
			home := t.TempDir()
			fake.SetHome(t, home)
			mkAccounts(t, home)
			ok := backend.Outcome{Version: "9.9", Texts: []string{"OK"}, StopReason: "end_turn"}
			def := &imageStub{stubBackend: stubBackend{name: tc.provider}, out: ok}
			acc := &imageStub{stubBackend: stubBackend{name: tc.account}, out: ok}
			h.srv.d.Account = func(name string) (backend.Backend, *api.Error) {
				if name != tc.account {
					t.Errorf("asked for %q", name)
				}
				return acc, nil
			}
			h.cfg.AgyHome = home
			withBackends(t, h, def)
			post := func(provider string) (int, string, string) {
				resp, b := h.post(`{"model":"`+provider+`/`+tc.model+`:low","max_tokens":10,"messages":[{"role":"user","content":"Hi"}]}`, nil)
				return resp.StatusCode, string(b), resp.Header.Get(tc.version)
			}
			if code, b, v := post(tc.account); code != 200 || v != "9.9" {
				t.Fatalf("%d %s version %q", code, b, v)
			}
			if h.lastBackend() != tc.account || len(def.requests()) != 0 || acc.requests()[0].Effort != "low" {
				t.Fatalf("backend %q default runs %d", h.lastBackend(), len(def.requests()))
			}
			// The end of the next run pauses the account.
			if tc.provider == "claude" {
				acc.out.RateLimit = &backend.RateLimit{Status: "allowed", IsUsingOverage: true}
			} else {
				acc.out.Failure, acc.out.PlanLimit = &api.Error{Status: 429, Type: api.RateLimit, Message: "limit"}, true
			}
			post(tc.account)
			n := len(acc.requests())
			if code, b, _ := post(tc.account); code != 429 || !strings.Contains(b, "the "+tc.account+" plan limit is reached") || len(acc.requests()) != n {
				t.Fatalf("%d %s", code, b)
			}
			if code, b, _ := post(tc.provider); code != 200 {
				t.Fatalf("the default account is paused too: %d %s", code, b)
			}
			if bl := h.srv.BackendBlocks(); bl[tc.account] == nil || len(bl) != 1 {
				t.Fatalf("blocks %v", bl)
			}
		})
	}
}
