package fake

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"modeltap/internal/sys"
)

func TestMain(m *testing.M) {
	MainIfFake()
	os.Exit(m.Run())
}

// NFR-008.1: every fixture parses as stream-json, and no fixture holds a session ID, a home path, or an email.
func TestNFR008_1_FixturesAreSanitizedStreamJSON(t *testing.T) {
	uuid := regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	email := regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[a-z]{2,}`)
	user := os.Getenv("USER")
	names := FixtureNames()
	if len(names) < 8 {
		t.Fatalf("only %d fixtures", len(names))
	}
	for _, n := range names {
		lines := Fixture(n)
		var sawResult bool
		for i, l := range lines {
			var m map[string]any
			if err := json.Unmarshal([]byte(l), &m); err != nil {
				t.Fatalf("%s line %d: %v", n, i+1, err)
			}
			if _, ok := m["type"].(string); !ok {
				t.Fatalf("%s line %d has no type", n, i+1)
			}
			if m["type"] == "result" {
				sawResult = true
			}
			for _, id := range uuid.FindAllString(l, -1) {
				if id != "00000000-0000-0000-0000-000000000000" {
					t.Fatalf("%s line %d has a session or message UUID %s", n, i+1, id)
				}
			}
			if strings.Contains(l, "/Users/") || strings.Contains(l, "/private/") || (user != "" && strings.Contains(l, user)) {
				t.Fatalf("%s line %d has a home path or the user name", n, i+1)
			}
			if e := email.FindString(l); e != "" {
				t.Fatalf("%s line %d has an email %s", n, i+1, e)
			}
		}
		if !sawResult {
			t.Fatalf("%s has no result event", n)
		}
	}
}

func startFake(t *testing.T, sc Scenario, stdin string) (*exec.Cmd, *bufio.Reader, *bytes.Buffer, string) {
	t.Helper()
	link := Install(t, t.TempDir(), sc)
	cmd := exec.Command(link, "-p", "--x")
	cmd.Stdin = strings.NewReader(stdin)
	sys.Prepare(cmd)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { KillGroup(cmd.Process.Pid); cmd.Wait() })
	return cmd, bufio.NewReaderSize(out, 1<<16), &stderr, link
}

func readAll(t *testing.T, r *bufio.Reader) []map[string]any {
	t.Helper()
	var out []map[string]any
	for {
		l, err := r.ReadString('\n')
		if strings.TrimSpace(l) != "" {
			var m map[string]any
			if err := json.Unmarshal([]byte(l), &m); err != nil {
				t.Fatalf("bad line: %v", err)
			}
			out = append(out, m)
		}
		if err != nil {
			return out
		}
	}
}

func lastType(ev []map[string]any) string {
	if len(ev) == 0 {
		return ""
	}
	return ev[len(ev)-1]["type"].(string)
}

// NFR-008.2: the fake covers a normal stream, thinking first, a 2 MiB line, a process that ignores
// SIGINT, a login error, a plan-limit error, a crash in the middle of a stream, and an echo.
func TestNFR008_2_FakeClaudeCases(t *testing.T) {
	t.Run("normal stream", func(t *testing.T) {
		cmd, r, _, _ := startFake(t, Scenario{Runs: []Run{{Fixture: "plain"}}}, "{}\n")
		ev := readAll(t, r)
		if err := cmd.Wait(); err != nil || lastType(ev) != "result" || ev[len(ev)-1]["result"] != "OK" {
			t.Fatalf("err=%v last=%v", err, ev[len(ev)-1])
		}
	})
	t.Run("thinking blocks before text", func(t *testing.T) {
		_, r, _, _ := startFake(t, Scenario{Runs: []Run{{Fixture: "thinking_first"}}}, "")
		var first string
		for _, e := range readAll(t, r) {
			if e["type"] == "stream_event" {
				ev := e["event"].(map[string]any)
				if ev["type"] == "content_block_start" && first == "" {
					first = ev["content_block"].(map[string]any)["type"].(string)
				}
			}
		}
		if first != "thinking" {
			t.Fatalf("first block %q", first)
		}
	})
	t.Run("2 MiB line", func(t *testing.T) {
		_, r, _, _ := startFake(t, Scenario{Runs: []Run{{Fixture: "plain", BigLineBytes: 2 << 20}}}, "")
		l, err := r.ReadString('\n')
		if err != nil || len(l) != 2<<20+1 {
			t.Fatalf("line length %d err %v", len(l), err)
		}
	})
	t.Run("process that ignores SIGINT", func(t *testing.T) {
		cmd, r, _, _ := startFake(t, Scenario{Runs: []Run{{Fixture: "plain", StopAfter: 1, Hang: true, IgnoreSignals: true}}}, "")
		r.ReadString('\n')
		Interrupt(cmd.Process.Pid)
		Terminate(cmd.Process.Pid)
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
			t.Fatal("process ended on SIGINT and SIGTERM")
		case <-time.After(300 * time.Millisecond):
		}
		KillGroup(cmd.Process.Pid)
		<-done
	})
	t.Run("login error", func(t *testing.T) {
		_, r, _, _ := startFake(t, Scenario{Runs: []Run{{Fixture: "synthetic_login_error"}}}, "")
		ev := readAll(t, r)
		if ev[len(ev)-1]["is_error"] != true || ev[len(ev)-2]["error"] != "authentication_failed" {
			t.Fatalf("%v", ev)
		}
	})
	t.Run("plan-limit error", func(t *testing.T) {
		_, r, _, _ := startFake(t, Scenario{Runs: []Run{{Fixture: "synthetic_plan_limit"}}}, "")
		ev := readAll(t, r)
		rl := ev[1]["rate_limit_info"].(map[string]any)
		if rl["status"] != "rejected" || ev[len(ev)-1]["is_error"] != true {
			t.Fatalf("%v", ev)
		}
	})
	t.Run("crash in the middle of a stream", func(t *testing.T) {
		cmd, r, stderr, _ := startFake(t, Scenario{Runs: []Run{{Fixture: "plain", StopAfter: 4, ExitCode: 7, Stderr: "boom\n"}}}, "")
		ev := readAll(t, r)
		err := cmd.Wait()
		if len(ev) != 4 || lastType(ev) == "result" {
			t.Fatalf("got %d events", len(ev))
		}
		if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 7 || stderr.String() != "boom\n" {
			t.Fatalf("err=%v stderr=%q", err, stderr.String())
		}
	})
	t.Run("echo of arguments, environment, and working folder", func(t *testing.T) {
		cmd, r, _, link := startFake(t, Scenario{Runs: []Run{{Fixture: "plain"}}}, "hello\n")
		readAll(t, r)
		cmd.Wait()
		ec := Echoes(t, link)
		if len(ec) != 1 || ec[0].Argv0 != link || ec[0].Stdin != "hello\n" || ec[0].Args[0] != "-p" || ec[0].Cwd == "" || ec[0].PGID != cmd.Process.Pid {
			t.Fatalf("%+v", ec)
		}
		if Starts(link) != 1 {
			t.Fatalf("starts %d", Starts(link))
		}
	})
}

func TestScenarioRunsInOrderAndLastRepeats(t *testing.T) {
	link := Install(t, t.TempDir(), Scenario{Runs: []Run{{Lines: []string{`{"type":"a"}`}}, {Lines: []string{`{"type":"b"}`}}}})
	var got []string
	for i := 0; i < 3; i++ {
		out, err := exec.Command(link).Output()
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, strings.TrimSpace(string(out)))
	}
	if strings.Join(got, ",") != `{"type":"a"},{"type":"b"},{"type":"b"}` {
		t.Fatal(got)
	}
}
