package cli

import (
	"strings"
	"testing"

	"modeltap/internal/fake"
	"modeltap/internal/reqlog"
)

// FR-025.4: WHEN a request ends, THE system SHALL write the backend name in the request log row and
// show it in modeltap ps, modeltap logs, and modeltap stats. (ps: TestFR025_4_BackendInPs in the server.)
func TestFR025_4_BackendInLogsAndStats(t *testing.T) {
	e := newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "")
	seed(t, e, []reqlog.Row{
		{ID: "c1", Time: day(0, 8), KeyName: "a", Mode: "pure", Backend: "claude", Model: "claude-haiku-5-5", Status: 200, DurationMS: 1000},
		{ID: "o1", Time: day(0, 9), KeyName: "a", Mode: "pure", Backend: "codex", Model: "gpt-6.2-sol", Status: 200, InputTokens: 40, DurationMS: 3000},
		{ID: "o2", Time: day(0, 9).Add(1), KeyName: "a", Mode: "pure", Backend: "codex", Model: "gpt-6.2-sol", Status: 429, ErrorType: "rate_limit_error"},
		{ID: "g1", Time: day(0, 10), KeyName: "b", Mode: "agent", Backend: "agy", Model: "gemini-4-neon-low", Status: 200, DurationMS: 5000},
		{ID: "x1", Time: day(0, 11), KeyName: "b", Mode: "pure", Model: "nope", Status: 404, ErrorType: "not_found_error"},
	})
	_, out, _ := e.run("logs")
	if !strings.Contains(out, "BACKEND") {
		t.Fatalf("logs has no BACKEND column:\n%s", out)
	}
	for id, b := range map[string]string{"c1": "claude", "o1": "codex", "g1": "agy", "x1": "-"} {
		found := false
		for _, l := range strings.Split(out, "\n") {
			f := strings.Fields(l)
			if len(f) > 5 && f[2] == id {
				found = true
				if f[5] != b { // TIME is two fields: date and clock
					t.Errorf("logs row %s: backend %q, want %q\n%s", id, f[5], b, l)
				}
			}
		}
		if !found {
			t.Errorf("logs has no row %s:\n%s", id, out)
		}
	}
	_, out, _ = e.run("stats")
	rows := map[string][]string{}
	in := false
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		switch {
		case len(f) > 0 && f[0] == "BACKEND":
			in = true
		case in && len(f) > 0:
			rows[f[0]] = f
		}
	}
	// BACKEND REQUESTS SUCCESS ERRORS IN OUT COST ...
	if got := strings.Join(rows["codex"][:5], " "); got != "codex 2 50.0% 1 40" {
		t.Fatalf("stats codex row %q\n%s", got, out)
	}
	if rows["claude"] == nil || rows["agy"] == nil || rows["-"] == nil {
		t.Fatalf("stats backend rows %v\n%s", rows, out)
	}
}
