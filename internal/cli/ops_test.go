package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"modeltap/internal/fake"
	"modeltap/internal/reqlog"
	"modeltap/internal/server"
	"modeltap/internal/store"
)

func TestMain(m *testing.M) {
	fake.MainIfFake()
	if strings.HasPrefix(filepath.Base(os.Args[0]), "modeltap") { // a service test starts the real program
		os.Exit(Run(os.Args[1:], os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

type env struct {
	cfg, data, link, listen string
}

func freePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// newEnv writes a config with a fake claude. The data folder has a short path for the
// control socket.
func newEnv(t *testing.T, sc fake.Scenario, extra string) env { return newEnvLimits(t, sc, "", extra) }

// newEnvLimits adds lines to the [limits] table.
func newEnvLimits(t *testing.T, sc fake.Scenario, limits, extra string) env {
	t.Helper()
	dir := t.TempDir()
	link := fake.Install(t, dir, sc)
	data := fake.ShortDir(t)
	os.MkdirAll(filepath.Join(dir, "profile"), 0o700)
	e := env{cfg: filepath.Join(dir, "config.toml"), data: data, link: link, listen: freePort(t)}
	body := fmt.Sprintf("discover_accounts = false\njev_key_file = %q\nprofile = %q\nclaude_path = %q\nlisten = %q\ndata_dir = %q\nenv_allowlist = [\"HOME\", \"PATH\", \"TMPDIR\"]\n\n[limits]\ncancel_grace = \"200ms\"\nshutdown_grace = \"2s\"\n%s\n%s",
		filepath.Join(dir, "jev.key"), filepath.Join(dir, "profile"), link, e.listen, data, limits, extra)
	if err := os.WriteFile(e.cfg, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e env) run(args ...string) (int, string, string) {
	return run(append([]string{"--config", e.cfg}, args...)...)
}

type served struct {
	cancel context.CancelFunc
	done   chan int
	out    *syncBuf
	err    *syncBuf
}

// serve starts `modeltap serve` in the test process and waits until the control socket answers.
func (e env) serve(t *testing.T) *served {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	s := &served{cancel: cancel, done: make(chan int, 1), out: &syncBuf{}, err: &syncBuf{}}
	go func() { s.done <- RunContext(ctx, []string{"--config", e.cfg, "serve"}, s.out, s.err) }()
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := server.Call(filepath.Join(e.data, "modeltap.sock"), server.ControlRequest{Cmd: "status"}); err == nil {
			break
		}
		select {
		case code := <-s.done:
			t.Fatalf("serve exited with %d: %s", code, s.err.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("serve did not start: %s", s.err.String())
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Cleanup(func() { s.stop(t) })
	return s
}

func (s *served) stop(t *testing.T) int {
	s.cancel()
	select {
	case code := <-s.done:
		s.done <- code
		return code
	case <-time.After(15 * time.Second):
		t.Fatal("serve did not stop")
		return -1
	}
}

func (e env) key(t *testing.T, name string) string {
	t.Helper()
	code, out, errs := e.run("keys", "create", name, "--env")
	if code != 0 {
		t.Fatal(errs)
	}
	for _, l := range strings.Split(out, "\n") {
		if k, ok := strings.CutPrefix(l, "ANTHROPIC_API_KEY="); ok {
			return k
		}
	}
	t.Fatalf("no key in %q", out)
	return ""
}

// post sends a request in the background.
func (e env) post(key, body string) <-chan [2]string {
	ch := make(chan [2]string, 1)
	go func() {
		r, _ := http.NewRequest("POST", "http://"+e.listen+"/v1/messages", strings.NewReader(body))
		r.Header.Set("x-api-key", key)
		r.Header.Set("content-type", "application/json")
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			ch <- [2]string{"err", err.Error()}
			return
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		ch <- [2]string{fmt.Sprint(resp.StatusCode), string(b)}
	}()
	return ch
}

const body = `{"model":"claude-haiku-5-5","max_tokens":50,"system":"Reply with OK.","messages":[{"role":"user","content":"Hi"}]}`

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(30 * time.Millisecond)
	}
}

func hang() fake.Scenario {
	return fake.Scenario{Runs: []fake.Run{{Fixture: "plain", StopAfter: 2, Hang: true}}}
}

// FR-017.11: modeltap refuses to start when another modeltap process runs with the data folder, or when the
// port is in use, and prints the reason.
func TestFR017_11_SingleInstanceAndPort(t *testing.T) {
	e := newEnv(t, hang(), "")
	s := e.serve(t)
	code, _, errs := e.run("serve")
	if code != 1 || !strings.Contains(errs, "another modeltap process") || !strings.Contains(errs, fmt.Sprint(os.Getpid())) {
		t.Fatalf("second serve: %d %s", code, errs)
	}
	// The first process still answers, and its socket was not taken over.
	if _, err := server.Call(filepath.Join(e.data, "modeltap.sock"), server.ControlRequest{Cmd: "status"}); err != nil {
		t.Fatal(err)
	}
	// Another data folder with the same port: the port is in use.
	other := newEnv(t, hang(), "")
	b, _ := os.ReadFile(other.cfg)
	os.WriteFile(other.cfg, bytes.Replace(b, []byte(other.listen), []byte(e.listen), 1), 0o600)
	code, _, errs = other.run("serve")
	if code != 1 || !strings.Contains(errs, "port") || !strings.Contains(errs, "in use") {
		t.Fatalf("port in use: %d %s", code, errs)
	}
	if code := s.stop(t); code != 0 {
		t.Fatalf("serve exit %d", code)
	}
	if _, err := os.Stat(filepath.Join(e.data, "modeltap.sock")); !os.IsNotExist(err) {
		t.Fatal("the socket file stayed after the stop")
	}
}

// FR-017.4: status shows the state, port, active runs, queue length, Claude Code version, and profile.
// FR-023.1, FR-023.2: ps lists requests, and kill ends them, through the CLI.
func TestFR017_4_StatusPsKillCommands(t *testing.T) {
	e := newEnvLimits(t, hang(), "max_parallel = 1", "")
	if code, out, _ := e.run("status"); code != 1 || !strings.Contains(out, "stopped") || !strings.Contains(out, "2.1.337") {
		t.Fatalf("status while stopped: %d %s", code, out)
	}
	key := e.key(t, "k1")
	e.serve(t)
	a := e.post(key, body)
	waitUntil(t, "the run", func() bool { return fake.Starts(e.link) == 1 })
	b := e.post(key, body)
	waitUntil(t, "two requests", func() bool { _, out, _ := e.run("ps"); return strings.Count(out, "req_") == 2 })
	code, out, _ := e.run("status")
	for _, want := range []string{"State:", "running", "Port:", e.listen, "Active runs:", "1", "Queued requests:", "Claude Code:", "2.1.337", "Profile:"} {
		if code != 0 || !strings.Contains(out, want) {
			t.Fatalf("status misses %q: %d\n%s", want, code, out)
		}
	}
	_, out, _ = e.run("ps")
	if !strings.Contains(out, "ID") || !strings.Contains(out, "k1") || !strings.Contains(out, "running") || !strings.Contains(out, "queued") || !strings.Contains(out, "claude-haiku-5-5") {
		t.Fatalf("ps:\n%s", out)
	}
	id := strings.Fields(strings.Split(out, "\n")[1])[0]
	if code, out, _ := e.run("kill", id); code != 0 || !strings.Contains(out, "Ended "+id) {
		t.Fatalf("kill: %d %s", code, out)
	}
	if code, _, errs := e.run("kill", "req_missing"); code != 1 || !strings.Contains(errs, "req_missing") {
		t.Fatalf("kill of a missing ID: %d %s", code, errs)
	}
	if code, _, _ := e.run("kill", "--all"); code != 0 {
		t.Fatal("kill --all failed")
	}
	ra, rb := <-a, <-b
	if ra[0] != "500" || rb[0] != "500" {
		t.Fatalf("killed requests: %v %v", ra, rb)
	}
	if _, out, _ := e.run("ps"); !strings.Contains(out, "No queued or running requests.") {
		t.Fatalf("ps after kill: %s", out)
	}
}

// FR-009.8: keys revoke ends the key's active runs through the running server.
func TestFR009_8_RevokeCommandEndsRuns(t *testing.T) {
	e := newEnv(t, hang(), "")
	key := e.key(t, "k1")
	e.serve(t)
	a := e.post(key, body)
	waitUntil(t, "the run", func() bool { return fake.Starts(e.link) == 1 })
	code, out, _ := e.run("keys", "revoke", "k1")
	if code != 0 || !strings.Contains(out, "Ended 1 active or queued requests") {
		t.Fatalf("revoke: %d %s", code, out)
	}
	if r := <-a; r[0] != "401" {
		t.Fatalf("revoked request: %v", r)
	}
	// When the running server cannot be reached, the command says that requests of the key can still run.
	e.key(t, "k2")
	os.Remove(filepath.Join(e.data, "modeltap.sock"))
	if code, _, errText := e.run("keys", "revoke", "k2"); code == 0 || !strings.Contains(errText, "modeltap restart") {
		t.Fatalf("revoke without the socket: %d %s", code, errText)
	}
}

// FR-018.4: at start, modeltap writes a warning to the process log when the Claude Code version is not
// the last version that passed doctor --live.
func TestFR018_4_VersionWarningAtStart(t *testing.T) {
	e := newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}, Version: "2.1.400"}, "")
	os.WriteFile(filepath.Join(e.data, "doctor.json"), []byte(`{"live_passed_version":"2.1.337","time":"2026-12-06T10:00:00Z"}`), 0o600)
	s := e.serve(t)
	s.stop(t)
	logText, _ := os.ReadFile(filepath.Join(e.data, "logs", "modeltap.log"))
	if !strings.Contains(string(logText), "2.1.400 is not the version that last passed") || !strings.Contains(s.err.String(), "2.1.337") {
		t.Fatalf("no version warning:\n%s\n%s", logText, s.err.String())
	}
	// The same version gives no warning.
	os.WriteFile(filepath.Join(e.data, "doctor.json"), []byte(`{"live_passed_version":"2.1.400","time":"2026-12-06T10:00:00Z"}`), 0o600)
	s = e.serve(t)
	s.stop(t)
	if strings.Contains(s.err.String(), "warning") {
		t.Fatalf("warning for the passed version: %s", s.err.String())
	}
}

// FR-018.2: doctor checks the binary path, the version, the profile folder, the port, and the config
// without a model request.
// FR-018.5: doctor exits with 0 when all checks pass and with 1 when a check fails.
func TestFR018_2_DoctorOffline(t *testing.T) {
	e := newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "")
	code, out, _ := e.run("doctor")
	for _, want := range []string{"ok    config", "ok    binary", "ok    version      Claude Code 2.1.337", "ok    profile", "ok    port", "is free"} {
		if !strings.Contains(out, want) {
			t.Fatalf("doctor misses %q:\n%s", want, out)
		}
	}
	if code != 0 || fake.Starts(e.link) != 0 {
		t.Fatalf("doctor: %d, %d runs\n%s", code, fake.Starts(e.link), out)
	}
	// The port of a running modeltap passes; a port that another program holds fails.
	s := e.serve(t)
	if code, out, _ := e.run("doctor"); code != 0 || !strings.Contains(out, "serves modeltap") {
		t.Fatalf("doctor with modeltap running: %d\n%s", code, out)
	}
	s.stop(t)
	ln, _ := net.Listen("tcp4", e.listen)
	if code, out, _ := e.run("doctor"); code != 1 || !strings.Contains(out, "FAIL  port") {
		t.Fatalf("doctor with the port taken: %d\n%s", code, out)
	}
	ln.Close()
	// A claude path that is not executable fails.
	b, _ := os.ReadFile(e.cfg)
	noProgram := filepath.Join(t.TempDir(), "claude")
	os.WriteFile(noProgram, nil, 0o600)
	os.WriteFile(e.cfg, bytes.Replace(b, []byte(strconv.Quote(e.link)), []byte(strconv.Quote(noProgram)), 1), 0o600)
	if code, out, _ := e.run("doctor"); code != 1 || !strings.Contains(out, "FAIL  binary") {
		t.Fatalf("doctor with a bad claude path: %d\n%s", code, out)
	}
	os.WriteFile(e.cfg, []byte("bogus = 1\n"), 0o600)
	if code, out, _ := e.run("doctor"); code != 1 || !strings.Contains(out, "FAIL  config") {
		t.Fatalf("doctor with a bad config: %d\n%s", code, out)
	}
}

// FR-018.3: doctor --live runs the reference request and prints its result and token counts.
// A run over 1,000 input tokens fails (NFR-003.1).
func TestFR018_3_DoctorLiveReference(t *testing.T) {
	e := newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "")
	code, out, _ := e.run("doctor", "--live")
	if code != 0 || !strings.Contains(out, `replied "OK"`) || !strings.Contains(out, "Input tokens 599 (input 2, cache creation 597, cache read 0)") {
		t.Fatalf("doctor --live: %d\n%s", code, out)
	}
	ec := fake.Echoes(t, e.link)
	if len(ec) != 1 || !strings.Contains(ec[0].Stdin, `"Hi"`) {
		t.Fatalf("%d runs", len(ec))
	}
	if f, _ := argAfter(ec[0].Args, "--system-prompt-file"); ec[0].FileText[f] != "Reply with OK." {
		t.Fatalf("system text %q", ec[0].FileText[f])
	}
	if !strings.Contains(out, "skip  tools") {
		t.Fatalf("tool check without agent keys:\n%s", out)
	}
	var st doctorState
	b, _ := os.ReadFile(filepath.Join(e.data, "doctor.json"))
	if json.Unmarshal(b, &st); st.LivePassedVersion != "2.1.336" { // the version in the recorded init event
		t.Fatalf("doctor state %s", b)
	}
	big := fake.Edit(fake.Fixture("plain"), "result", "", func(m map[string]any) {
		m["usage"].(map[string]any)["cache_read_input_tokens"] = 900
	})
	fake.SetScenario(t, e.link, fake.Scenario{Runs: []fake.Run{{Lines: big}}})
	if code, out, _ := e.run("doctor", "--live"); code != 1 || !strings.Contains(out, "FAIL  reference") || !strings.Contains(out, "NFR-003.1") {
		t.Fatalf("doctor --live over the limit: %d\n%s", code, out)
	}
}

// FR-024.1: doctor --live starts no run while the saved state refuses runs.
func TestDoctorLiveRespectsOverageHold(t *testing.T) {
	e := newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "")
	until := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	os.WriteFile(filepath.Join(e.data, "plan.json"), []byte(`{"overage_until":"`+until+`"}`), 0o600)
	code, out, _ := e.run("doctor", "--live")
	if code != 1 || !strings.Contains(out, "FAIL  live") || !strings.Contains(out, "overage") || fake.Starts(e.link) != 0 {
		t.Fatalf("doctor --live during an overage hold: %d, %d runs\n%s", code, fake.Starts(e.link), out)
	}
}

func argAfter(args []string, flag string) (string, bool) {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1], true
		}
	}
	return "", false
}

// FR-018.6: doctor --live compares the key tool names with the tools that the installed Claude Code
// lists, and prints each unknown name.
func TestFR018_6_DoctorToolNames(t *testing.T) {
	sc := fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}, {Fixture: "permission_denial", LineDelayMS: 50}}}
	e := newEnv(t, sc, "[keys.agentkey]\nagent = true\nagent_folders = [\"~\"]\nagent_tools = [\"Read\", \"Grep\", \"Glob\", \"FooTool\"]\n")
	code, out, _ := e.run("doctor", "--live")
	if code != 1 || !strings.Contains(out, `FAIL  tools        Claude Code 2.1.336 does not list the key tool "FooTool"`) || strings.Contains(out, `tool "Read"`) {
		t.Fatalf("doctor --live: %d\n%s", code, out)
	}
	ec := fake.Echoes(t, e.link)
	if len(ec) != 2 {
		t.Fatalf("%d runs", len(ec))
	}
	if v, _ := argAfter(ec[1].Args, "--tools"); v != "FooTool,Glob,Grep,Read" {
		t.Fatalf("--tools %q", v)
	}
	if _, err := os.Stat(filepath.Join(e.data, "doctor.json")); !os.IsNotExist(err) {
		t.Fatal("a failed doctor --live was recorded as a pass")
	}
	b, _ := os.ReadFile(e.cfg)
	os.WriteFile(e.cfg, bytes.Replace(b, []byte(`, "FooTool"`), nil, 1), 0o600)
	fake.SetScenario(t, e.link, sc)
	if code, out, _ := e.run("doctor", "--live"); code != 0 || !strings.Contains(out, "ok    tools") {
		t.Fatalf("doctor --live with known tools: %d\n%s", code, out)
	}
}

func seed(t *testing.T, e env, rows []reqlog.Row) {
	t.Helper()
	db, err := store.Open(filepath.Join(e.data, "modeltap.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	l := reqlog.New(db, nil, 90)
	for _, r := range rows {
		l.Write(r)
	}
}

func day(daysAgo, hour int) time.Time {
	n := time.Now()
	return time.Date(n.Year(), n.Month(), n.Day()-daysAgo, hour, 0, 0, 0, time.Local)
}

// FR-019.1: stats shows requests, success rate, errors, tokens, cost, and p50 and p95 of the time to
// first byte and the duration per key, model, and day for the last 7 days.
// FR-019.2: stats --since <date> shows the same values from that date.
func TestFR019_1_Stats(t *testing.T) {
	e := newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "")
	var rows []reqlog.Row
	for i := 1; i <= 20; i++ { // today, key a, haiku: 19 successes with 100..1900 ms, 1 error
		r := reqlog.Row{ID: fmt.Sprintf("r%d", i), Time: day(0, 9).Add(time.Duration(i) * time.Minute), KeyName: "a", Mode: "pure", Model: "claude-haiku-5-5",
			Status: 200, InputTokens: 10, CacheCreation: 5, CacheRead: 5, OutputTokens: 3, CostUSD: 0.001, TTFBMS: int64(i * 100), DurationMS: int64(i * 1000)}
		if i == 20 {
			r.Status, r.ErrorType = 529, "overloaded_error"
		}
		rows = append(rows, r)
	}
	rows = append(rows,
		reqlog.Row{ID: "b1", Time: day(2, 10), KeyName: "b", Mode: "agent", Model: "claude-sonnet-5-5", Status: 200, TTFBMS: 500, DurationMS: 7000},
		reqlog.Row{ID: "old", Time: day(9, 10), KeyName: "c", Mode: "pure", Model: "claude-opus-5-5", Status: 200, DurationMS: 1})
	seed(t, e, rows)
	code, out, _ := e.run("stats")
	if code != 0 {
		t.Fatal(out)
	}
	today := day(0, 0).Format(time.DateOnly)
	var line string
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, today) && strings.Contains(l, " a ") {
			line = l
		}
	}
	f := strings.Fields(line)
	// DAY KEY MODEL REQUESTS SUCCESS ERRORS IN OUT COST TTFB50 TTFB95 TIME50 TIME95
	want := []string{today, "a", "claude-haiku-5-5", "20", "95.0%", "1", "400", "60", "0.0200", "1.0s", "1.9s", "10.0s", "19.0s"}
	if fmt.Sprint(f) != fmt.Sprint(want) {
		t.Fatalf("row\n got %v\nwant %v\n%s", f, want, out)
	}
	if !strings.Contains(out, "claude-sonnet-5-5") || strings.Contains(out, "claude-opus-5-5") || !strings.Contains(out, "TOTAL") {
		t.Fatalf("7-day window:\n%s", out)
	}
	code, out, _ = e.run("stats", "--since", day(10, 0).Format(time.DateOnly))
	if code != 0 || !strings.Contains(out, "claude-opus-5-5") {
		t.Fatalf("--since:\n%s", out)
	}
	if code, _, errs := e.run("stats", "--since", "last week"); code != 1 || !strings.Contains(errs, "--since") {
		t.Fatalf("bad --since: %d %s", code, errs)
	}
}

// logs prints the newest request log rows, filters by key, and prints the process log with --process.
func TestLogsCommand(t *testing.T) {
	e := newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "")
	seed(t, e, []reqlog.Row{
		{ID: "x1", Time: day(0, 8), KeyName: "a", Mode: "pure", Model: "claude-haiku-5-5", Status: 200},
		{ID: "x2", Time: day(0, 9), KeyName: "b", Mode: "agent", Model: "claude-haiku-5-5", Status: 429, ErrorType: "rate_limit_error"},
		{ID: "x3", Time: day(0, 10), KeyName: "a", Mode: "pure", Model: "claude-haiku-5-5", Status: 200},
	})
	if _, out, _ := e.run("logs", "-n", "2"); strings.Contains(out, "x1") || !strings.Contains(out, "x2") || !strings.Contains(out, "rate_limit_error") || !strings.Contains(out, "x3") {
		t.Fatalf("logs -n 2:\n%s", out)
	}
	if _, out, _ := e.run("logs", "--key", "b"); strings.Contains(out, "x1") || !strings.Contains(out, "x2") {
		t.Fatalf("logs --key b:\n%s", out)
	}
	os.MkdirAll(filepath.Join(e.data, "logs"), 0o700)
	os.WriteFile(filepath.Join(e.data, "logs", "modeltap.log"), []byte("one\ntwo\nthree\n"), 0o600)
	if _, out, _ := e.run("logs", "--process", "-n", "2"); out != "two\nthree\n" {
		t.Fatalf("logs --process: %q", out)
	}
}
