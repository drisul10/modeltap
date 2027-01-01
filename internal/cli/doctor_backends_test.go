package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"modeltap/internal/config"
	"modeltap/internal/fake"
)

const quotaLine = `{"status":"SUCCESS","command":{"name":"quota","data":{"description":"Within each group, models share a weekly limit and a 5-hour limit.",` +
	`"groups":[{"name":"Gemini Models","buckets":[{"window":"weekly","remaining_fraction":0.987},{"window":"5h","remaining_fraction":0.979}]}]}},"usage":{"total_tokens":0}}`

// codexTurn is the recorded app-server turn without the MCP server of the owner's codex home. The
// recorded input of 5,741 tokens came from the owner's home, so the pass case uses 2,500.
func codexTurn(input int) []string {
	lines := fake.Drop(fake.CodexFixture("appserver_turn"), func(m map[string]any) bool { return m["method"] == "mcpServer/startupStatus/updated" })
	for i, l := range lines {
		lines[i] = strings.ReplaceAll(l, `"inputTokens":5741`, fmt.Sprintf(`"inputTokens":%d`, input))
	}
	return lines
}

type backendEnv struct {
	env
	codex, agy, codexHome, agyHome string
}

// newBackendEnv adds a fake codex and a fake agy with their homes to a config with the fake claude.
func newBackendEnv(t *testing.T, codexSc, agySc fake.Scenario) backendEnv {
	t.Helper()
	dir := t.TempDir()
	cx := fake.InstallCodex(t, dir, codexSc)
	ag := fake.InstallAgy(t, dir, agySc)
	home, _ := os.UserHomeDir()
	for _, l := range []string{cx, ag} {
		if strings.HasPrefix(l, filepath.Join(home, ".local", "bin")) {
			t.Fatal("tests must not start the real codex or agy (NFR-008.4)")
		}
	}
	be := backendEnv{codex: cx, agy: ag, codexHome: filepath.Join(dir, "codex-home"), agyHome: filepath.Join(dir, "agy-home")}
	os.MkdirAll(be.codexHome, 0o700)
	os.MkdirAll(be.agyHome, 0o700)
	be.env = newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "")
	b, _ := os.ReadFile(be.cfg) // the backend keys go above the [limits] table
	head := fmt.Sprintf("codex_path = %q\ncodex_home = %q\nagy_path = %q\nagy_home = %q\n", cx, be.codexHome, ag, be.agyHome)
	os.WriteFile(be.cfg, append([]byte(head), b...), 0o600)
	t.Cleanup(func() {
		c, err := config.Load(be.cfg)
		if err == nil {
			os.RemoveAll(agyRunsDir(&c))
		}
	})
	return be
}

// FR-035.1: WHEN the owner runs modeltap doctor, THE system SHALL check for each backend with a home
// folder the binary path, the CLI version, the home folder, and the sign-in, without a model request.
// codex answers the account check of the app-server, and agy answers `-p "/quota"`.
func TestFR035_1_DoctorBackendChecks(t *testing.T) {
	fake.NotOnWindows(t, fake.NoAgy)
	e := newBackendEnv(t, fake.Scenario{Runs: []fake.Run{{Lines: codexTurn(2500)}}}, fake.Scenario{Runs: []fake.Run{{Lines: []string{quotaLine}}}})
	code, out, _ := e.run("doctor")
	for _, want := range []string{
		"ok    codex binary " + e.codex, "ok    codex version codex 0.173.0. No doctor --live pass is recorded", "ok    codex home " + e.codexHome,
		"ok    codex sign-in signed in with ChatGPT, plan example", "skip  codex agent codex 0.173.0 has not passed the agent canary",
		"ok    agy binary " + e.agy, "ok    agy version agy 1.5.25", "ok    agy home " + e.agyHome,
		"ok    agy sign-in signed in. Gemini Models: weekly 98.7% left, 5h 97.9% left", "skip  agy agent",
	} {
		if !has(out, want) {
			t.Fatalf("doctor output has no %q:\n%s", want, out)
		}
	}
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	var methods []string
	for _, r := range fake.CodexRequests(t, e.codex, 0) {
		methods = append(methods, r.Method)
	}
	if !slices.Equal(methods, []string{"initialize", "initialized", "account/rateLimits/read"}) {
		t.Fatalf("codex requests %q: a check must not start a turn", methods)
	}
	ec := fake.Echoes(t, e.agy)
	if len(ec) != 1 || !slices.Equal(ec[0].Args, []string{"-p", "/quota", "--output-format", "json"}) || ec[0].Env["HOME"] != e.agyHome {
		t.Fatalf("agy start %+v", ec)
	}
	// The agent canary record of the installed version turns agent mode on.
	os.WriteFile(filepath.Join(e.data, "canary.json"), []byte(`{"codex":"0.173.0","agy":"1.5.25"}`), 0o600)
	if _, out, _ := e.run("doctor"); !has(out, "ok    codex agent codex 0.173.0 passed the agent canary") || !has(out, "ok    agy agent") {
		t.Fatalf("canary record:\n%s", out)
	}
	// A global instruction file in a backend home fails the check (NFR-009.3).
	os.WriteFile(filepath.Join(e.codexHome, "AGENTS.md"), []byte("x"), 0o600)
	if code, out, _ := e.run("doctor"); code != 1 || !has(out, "FAIL  codex home codex loads "+filepath.Join(e.codexHome, "AGENTS.md")) {
		t.Fatalf("codex home file: %d\n%s", code, out)
	}
	os.Remove(filepath.Join(e.codexHome, "AGENTS.md"))
	// A sign-in problem fails the check.
	fake.SetScenario(t, e.agy, fake.Scenario{Runs: []fake.Run{{Lines: []string{}, Stderr: "Error: not signed in\n", ExitCode: 1}}})
	fake.SetScenario(t, e.codex, fake.Scenario{Runs: []fake.Run{{Lines: fake.Drop(codexTurn(2500), func(m map[string]any) bool { return m["id"] == float64(2) })}}})
	code, out, _ = e.run("doctor")
	if code != 1 || !has(out, "FAIL  agy sign-in agy is not signed in in the agy home "+e.agyHome) || !has(out, "FAIL  codex sign-in codex is not signed in") {
		t.Fatalf("sign-in failures: %d\n%s", code, out)
	}
	// A backend without a home folder is not checked.
	b, _ := os.ReadFile(e.cfg)
	os.WriteFile(e.cfg, []byte(strings.Replace(string(b), fmt.Sprintf("agy_home = %q\n", e.agyHome), "", 1)), 0o600)
	if _, out, _ := e.run("doctor"); has(out, "agy binary") || has(out, "agy sign-in") {
		t.Fatalf("agy checked without a home:\n%s", out)
	}
}

// FR-035.2: WHEN the owner runs modeltap doctor --live, THE system SHALL also run the reference request of
// NFR-009.1 or NFR-009.2 on each backend with a home folder and print its result and token counts.
// A run over the limit fails, and a pass records the version (FR-035.3).
func TestFR035_2_DoctorLiveBackends(t *testing.T) {
	fake.NotOnWindows(t, fake.NoAgy)
	e := newBackendEnv(t, fake.Scenario{Runs: []fake.Run{{Lines: codexTurn(2500)}}},
		fake.Scenario{Runs: []fake.Run{{Lines: []string{quotaLine}}, {Fixture: "plain", ConversationID: "11111111-2222-3333-4444-555555555555"}}})
	code, out, _ := e.run("doctor", "--live")
	if code != 0 || !has(out, "ok    codex reference gpt-6-luna replied") || !has(out, "Input tokens 2500 (input 2500, cache read 0), output tokens 72") ||
		!has(out, `ok    agy reference gemini-4-neon-low replied "OK\n". Input tokens 14531 (input 14531, cache read 0), output tokens 20`) ||
		!has(out, "ok    codex record codex 0.173.0 passed doctor --live") || !has(out, "ok    agy record agy 1.5.25 passed doctor --live") {
		t.Fatalf("doctor --live: %d\n%s", code, out)
	}
	if got := fake.Cleaned(e.agy); !slices.Equal(got, []string{"11111111-2222-3333-4444-555555555555"}) {
		t.Fatalf("agy conversations deleted %q (FR-028.6)", got)
	}
	var st doctorState
	b, _ := os.ReadFile(filepath.Join(e.data, "doctor.json"))
	if json.Unmarshal(b, &st); st.LivePassedVersion != "2.1.336" || st.Backends["codex"].Version != "0.173.0" || st.Backends["agy"].Version != "1.5.25" {
		t.Fatalf("doctor state %s", b)
	}
	// The input of the recorded owner-home run is over the NFR-009.1 limit.
	fake.SetScenario(t, e.codex, fake.Scenario{Runs: []fake.Run{{Lines: codexTurn(5741)}}})
	fake.SetScenario(t, e.agy, fake.Scenario{Runs: []fake.Run{{Lines: []string{quotaLine}}, {Fixture: "plain"}}})
	if code, out, _ := e.run("doctor", "--live"); code != 1 || !has(out, "FAIL  codex reference") || !has(out, "NFR-009.1") || !has(out, "ok    agy reference") {
		t.Fatalf("doctor --live over the limit: %d\n%s", code, out)
	}
	// A paused backend starts no run.
	os.WriteFile(filepath.Join(e.data, "plan.json"), []byte(fmt.Sprintf(`{"backends":{"agy":%q}}`, time.Now().Add(time.Hour).Format(time.RFC3339))), 0o600)
	fake.SetScenario(t, e.agy, fake.Scenario{Runs: []fake.Run{{Lines: []string{quotaLine}}}})
	if code, out, _ := e.run("doctor", "--live"); code != 1 || !has(out, "FAIL  agy live modeltap pauses agy runs") || fake.Starts(e.agy) != 1 {
		t.Fatalf("paused agy: %d starts %d\n%s", code, fake.Starts(e.agy), out)
	}
}

// FR-035.3: IF the version of a backend CLI differs from the last version that passed doctor --live on
// that backend, THEN THE system SHALL write a warning to the process log at start.
func TestFR035_3_BackendVersionWarning(t *testing.T) {
	e := newBackendEnv(t, fake.Scenario{Runs: []fake.Run{{Lines: codexTurn(2500)}}}, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}})
	c, err := config.Load(e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if w := backendVersionWarning(&c, "agy", "1.5.25"); !strings.Contains(w, "agy 1.5.25 has not passed") {
		t.Fatalf("no record: %q", w)
	}
	os.WriteFile(filepath.Join(e.data, "doctor.json"), []byte(`{"live_passed_version":"2.1.336","time":"2026-12-06T10:00:00Z","backends":{"codex":{"version":"0.172.0","time":"2026-12-06T10:00:00Z"},"agy":{"version":"1.5.25","time":"2026-12-06T10:00:00Z"}}}`), 0o600)
	if w := backendVersionWarning(&c, "agy", "1.5.25"); w != "" {
		t.Fatalf("passed version: %q", w)
	}
	if w := backendVersionWarning(&c, "codex", ""); !strings.Contains(w, "not known") {
		t.Fatalf("unknown version: %q", w)
	}
	srv := e.serve(t)
	srv.stop(t)
	logs, _ := os.ReadFile(filepath.Join(c.LogDir(), "modeltap.log"))
	if !strings.Contains(srv.err.String(), "codex 0.173.0 is not the version that last passed `modeltap doctor --live` (0.172.0)") ||
		strings.Contains(srv.err.String(), "agy 1.5.25") || !strings.Contains(string(logs), "codex 0.173.0 is not the version") {
		t.Fatalf("start warnings:\n%s\nlog:\n%s", srv.err.String(), logs)
	}
}

// has reports whether out contains want, with each run of spaces counted as one, because doctor pads
// the check names.
func has(out, want string) bool {
	return strings.Contains(strings.Join(strings.Fields(out), " "), strings.Join(strings.Fields(want), " "))
}
