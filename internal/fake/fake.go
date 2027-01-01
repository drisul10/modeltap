// Package fake is the fake `claude`, `codex`, `agy`, and `opencode` executable for tests (NFR-008).
//
// A test calls Install, InstallCodex, InstallAgy, or InstallOpenCode, which links a file named "claude",
// "codex", "agy", or "opencode" to the running test binary and writes scenario.json next to it. Each name gets its own
// folder, so the fakes do not share a scenario or a start count. The runner starts that link. The
// test binary's TestMain calls MainIfFake, which sees the name in os.Args[0] and replays the
// scenario instead of running tests. The scenario comes from a file and not from the environment,
// because modeltap gives a run only the variables on its allowlist (FR-003.3).
//
// The fixtures in testdata are sanitized recordings of real runs on Claude Code 2.1.336.
// The fixtures in testdata/codex and testdata/agy are sanitized recordings of real runs on
// codex-cli 0.173.0 and agy 1.5.25: home paths became /tmp/modeltap-test, and session and account IDs
// became fixed fake IDs. The fixtures in testdata/opencode are recordings of OpenCode 2.6.4, most of
// them against a local fake model server. Fixtures whose names start with "synthetic_" are not recordings: no real run showed that
// case, so their shape is a guess.
package fake

import (
	"bufio"
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
)

//go:embed testdata/*.jsonl
var fixtures embed.FS

// Run is the behavior of one start of the fake.
type Run struct {
	Fixture       string   `json:"fixture,omitempty"`        // testdata name without .jsonl
	Lines         []string `json:"lines,omitempty"`          // used when Fixture is empty
	DelayMS       int      `json:"delay_ms,omitempty"`       // wait before the first line
	LineDelayMS   int      `json:"line_delay_ms,omitempty"`  // wait between lines
	StopAfter     int      `json:"stop_after,omitempty"`     // write only this many lines
	Hang          bool     `json:"hang,omitempty"`           // after the lines, wait until killed
	IgnoreSignals bool     `json:"ignore_signals,omitempty"` // ignore SIGINT and SIGTERM
	ExitCode      int      `json:"exit_code,omitempty"`
	Stderr        string   `json:"stderr,omitempty"`
	BigLineBytes  int      `json:"big_line_bytes,omitempty"` // write one line of an unknown type this large first
	SpawnChild    bool     `json:"spawn_child,omitempty"`    // start a child that sleeps, in the same process group
	// ConversationID replaces the all-zero conversation ID in the lines of the fake agy.
	ConversationID string `json:"conversation_id,omitempty"`
}

// Scenario lists the runs. Start N uses Runs[N], and the last entry repeats.
type Scenario struct {
	Runs    []Run  `json:"runs"`
	Version string `json:"version,omitempty"` // what `claude --version` prints; default 2.1.337
	// Match picks a run by a text in the standard input, before Runs. The SDK contract suites use it,
	// so that one client process can ask for several fixtures. Keys are tried in sorted order.
	Match    map[string]Run `json:"match,omitempty"`
	AuthList string         `json:"auth_list,omitempty"` // what `opencode auth list` prints
}

// Echo is what the fake saw at start (NFR-008.2 echo case).
type Echo struct {
	Argv0    string                 `json:"argv0"`
	Args     []string               `json:"args"`
	Env      map[string]string      `json:"env"`
	Cwd      string                 `json:"cwd"`
	CwdMode  os.FileMode            `json:"cwd_mode"`
	Files    map[string]os.FileMode `json:"files"` // name -> mode, in the working folder
	FileText map[string]string      `json:"file_text"`
	Stdin    string                 `json:"stdin"`
	PID      int                    `json:"pid"`
	PGID     int                    `json:"pgid"`
}

// Fixture returns the lines of a fixture.
func Fixture(name string) []string {
	b, err := fixtures.ReadFile("testdata/" + name + ".jsonl")
	if err != nil {
		panic(err)
	}
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}

// FixtureNames lists the fixtures.
func FixtureNames() []string {
	ents, _ := fixtures.ReadDir("testdata")
	var out []string
	for _, e := range ents {
		out = append(out, strings.TrimSuffix(e.Name(), ".jsonl"))
	}
	sort.Strings(out)
	return out
}

// Edit changes the lines whose "type" (and "subtype" when sub is not empty) match.
func Edit(lines []string, typ, sub string, f func(m map[string]any)) []string {
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err == nil && m["type"] == typ && (sub == "" || m["subtype"] == sub) {
			f(m)
			b, _ := json.Marshal(m)
			l = string(b)
		}
		out = append(out, l)
	}
	return out
}

// Drop removes the lines for which drop returns true.
func Drop(lines []string, drop func(m map[string]any) bool) []string {
	var out []string
	for _, l := range lines {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err == nil && drop(m) {
			continue
		}
		out = append(out, l)
	}
	return out
}

// JSON encodes v as one line.
func JSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// Install writes the scenario and returns the path of the fake claude link in dir.
func Install(t testing.TB, dir string, sc Scenario) string {
	t.Helper()
	return install(t, filepath.Join(dir, "bin"), "claude", sc)
}

// InstallCodex writes the scenario and returns the path of the fake codex link in dir.
func InstallCodex(t testing.TB, dir string, sc Scenario) string {
	t.Helper()
	return install(t, filepath.Join(dir, "bin-codex"), "codex", sc)
}

// InstallAgy writes the scenario and returns the path of the fake agy link in dir.
func InstallAgy(t testing.TB, dir string, sc Scenario) string {
	t.Helper()
	return install(t, filepath.Join(dir, "bin-agy"), "agy", sc)
}

// InstallOpenCode writes the scenario and returns the path of the fake opencode link in dir.
func InstallOpenCode(t testing.TB, dir string, sc Scenario) string {
	t.Helper()
	return install(t, filepath.Join(dir, "bin-opencode"), "opencode", sc)
}

func install(t testing.TB, bin, name string, sc Scenario) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(bin, name+exeSuffix)
	if _, err := os.Lstat(link); err != nil {
		if err := linkFile(exe, link); err != nil {
			t.Fatal(err)
		}
	}
	SetScenario(t, link, sc)
	return link
}

// linkFile makes link a second name of the file exe. Windows can refuse a symbolic link, so it gets a copy
// when a hard link does not work.
func linkFile(exe, link string) error {
	if exeSuffix == "" {
		return os.Symlink(exe, link)
	}
	if os.Link(exe, link) == nil {
		return nil
	}
	b, err := os.ReadFile(exe)
	if err != nil {
		return err
	}
	return os.WriteFile(link, b, 0o755)
}

// ShortDir makes a folder with a short path and removes it after the test. macOS limits the path of the
// control socket to 104 bytes.
func ShortDir(t testing.TB) string {
	t.Helper()
	d, err := os.MkdirTemp(shortDir, "mt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

// SetHome makes dir the home folder of the user for this test.
func SetHome(t testing.TB, dir string) {
	t.Helper()
	for _, k := range homeVars {
		t.Setenv(k, dir)
	}
}

// NotOnWindows skips a test on Windows. why names what Windows does not have.
func NotOnWindows(t testing.TB, why string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("not on Windows: " + why)
	}
}

// NoAgy is the reason to skip a test of agy.
const NoAgy = "modeltap does not run agy there (FR-047.7)"

// SetScenario replaces the scenario of an installed fake and resets its start count.
func SetScenario(t testing.TB, link string, sc Scenario) {
	t.Helper()
	bin := filepath.Dir(link)
	b, _ := json.Marshal(sc)
	if err := os.WriteFile(filepath.Join(bin, "scenario.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(bin, "count"))
	os.Remove(filepath.Join(bin, "cleaned.txt"))
	for _, pat := range []string{"echo-*.json", "requests-*.jsonl"} {
		old, _ := filepath.Glob(filepath.Join(bin, pat))
		for _, f := range old {
			os.Remove(f)
		}
	}
}

// Starts returns how many times the fake started.
func Starts(link string) int {
	st, err := os.Stat(filepath.Join(filepath.Dir(link), "count"))
	if err != nil {
		return 0
	}
	return int(st.Size())
}

// Echoes returns the echo records of the starts so far, in start order.
func Echoes(t testing.TB, link string) []Echo {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(filepath.Dir(link), "echo-*.json"))
	sort.Slice(files, func(i, j int) bool { return echoIndex(files[i]) < echoIndex(files[j]) })
	var out []Echo
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var e Echo
		if err := json.Unmarshal(b, &e); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	return out
}

func echoIndex(f string) int {
	var n int
	fmt.Sscanf(strings.TrimSuffix(strings.TrimPrefix(filepath.Base(f), "echo-"), ".json"), "%d", &n)
	return n
}

// MainIfFake runs the fake and exits when the process was started as "claude", "codex", "agy",
// or "opencode".
// Call it first in TestMain.
func MainIfFake() {
	name := strings.TrimSuffix(filepath.Base(os.Args[0]), exeSuffix)
	if name != "claude" && name != "codex" && name != "agy" && name != "opencode" {
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "--fake-child" {
		time.Sleep(time.Hour)
		os.Exit(0)
	}
	switch name {
	case "codex":
		os.Exit(runCodex())
	case "agy":
		os.Exit(runAgy())
	case "opencode":
		os.Exit(runOpenCode())
	}
	os.Exit(runFake())
}

// loadScenario reads the scenario of the fake in bin.
func loadScenario(name, bin string) (Scenario, bool) {
	b, err := os.ReadFile(filepath.Join(bin, "scenario.json"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "fake %s: no scenario: %v\n", name, err)
		return Scenario{}, false
	}
	var sc Scenario
	if err := json.Unmarshal(b, &sc); err != nil || len(sc.Runs) == 0 {
		fmt.Fprintf(os.Stderr, "fake %s: bad scenario\n", name)
		return Scenario{}, false
	}
	return sc, true
}

func runFake() int {
	bin := filepath.Dir(os.Args[0])
	sc, ok := loadScenario("claude", bin)
	if !ok {
		return 3
	}
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		v := sc.Version
		if v == "" {
			v = "2.1.337"
		}
		fmt.Printf("%s (Claude Code)\n", v)
		return 0
	}
	if len(os.Args) == 3 && os.Args[1] == "auth" && os.Args[2] == "status" {
		// Signed in when the config folder holds a .claude.json that is not empty.
		b, _ := os.ReadFile(filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), ".claude.json"))
		fmt.Printf("{\n  \"loggedIn\": %t,\n  \"email\": \"owner@example.com\"\n}\n", len(b) > 0)
		if len(b) == 0 {
			return 1
		}
		return 0
	}
	return replay(bin, sc, Fixture, `{"type":"fake_big","pad":"%s"}`)
}

// matchRun returns the run of the first Match key, in sorted order, that the text contains.
func matchRun(sc Scenario, text []byte) (Run, bool) {
	keys := make([]string, 0, len(sc.Match))
	for k := range sc.Match {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if bytes.Contains(text, []byte(k)) {
			return sc.Match[k], true
		}
	}
	return Run{}, false
}

// startRun counts the start, picks its run, and sets up signals and the child of the run.
func startRun(bin string, sc Scenario) (int, Run) {
	idx := nextIndex(bin)
	r := sc.Runs[min(idx, len(sc.Runs)-1)]
	if r.IgnoreSignals {
		signal.Ignore(syscall.SIGINT, syscall.SIGTERM)
	}
	return idx, r
}

func spawnChild(r Run) {
	if r.SpawnChild {
		p, err := os.StartProcess(os.Args[0], []string{os.Args[0], "--fake-child"}, &os.ProcAttr{Files: []*os.File{nil, nil, nil}})
		if err == nil {
			p.Release()
		}
	}
}

// writeBig writes one line of bytes bytes from the format, whose %s takes the padding.
func writeBig(w *bufio.Writer, format string, bytes int) {
	pad := bytes - len(fmt.Sprintf(format, ""))
	fmt.Fprintf(w, format+"\n", strings.Repeat("x", max(pad, 0)))
	w.Flush()
}

// finish writes the error output, hangs when the run says so, and returns the exit code.
func finish(r Run) int {
	if r.Stderr != "" {
		os.Stderr.WriteString(r.Stderr)
	}
	if r.Hang {
		for {
			time.Sleep(time.Hour)
		}
	}
	return r.ExitCode
}

// replay reads standard input to its end, then writes the lines of the run: the claude fake, the
// codex exec fake, and the agy fake.
func replay(bin string, sc Scenario, fixture func(string) []string, bigFormat string) int {
	idx, r := startRun(bin, sc)
	stdin, _ := io.ReadAll(os.Stdin)
	if m, ok := matchRun(sc, stdin); ok {
		r = m
	}
	writeEcho(bin, idx, stdin)
	spawnChild(r)
	lines := r.Lines
	if r.Fixture != "" {
		lines = fixture(r.Fixture)
	}
	w := bufio.NewWriterSize(os.Stdout, 1<<16)
	if r.DelayMS > 0 {
		time.Sleep(time.Duration(r.DelayMS) * time.Millisecond)
	}
	if r.BigLineBytes > 0 {
		writeBig(w, bigFormat, r.BigLineBytes)
	}
	for i, l := range lines {
		if r.StopAfter > 0 && i >= r.StopAfter {
			break
		}
		if i > 0 && r.LineDelayMS > 0 {
			time.Sleep(time.Duration(r.LineDelayMS) * time.Millisecond)
		}
		if r.ConversationID != "" {
			l = strings.ReplaceAll(l, `"conversation_id":"`+zeroID+`"`, `"conversation_id":"`+r.ConversationID+`"`)
		}
		w.WriteString(l)
		w.WriteByte('\n')
		w.Flush()
	}
	return finish(r)
}

// zeroID is the ID that the sanitizer put in place of session and conversation IDs.
const zeroID = "00000000-0000-0000-0000-000000000000"

// nextIndex counts starts with one appended byte. The offset after an O_APPEND write is unique.
func nextIndex(bin string) int {
	f, err := os.OpenFile(filepath.Join(bin, "count"), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return 0
	}
	defer f.Close()
	if _, err := f.Write([]byte{'x'}); err != nil {
		return 0
	}
	off, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0
	}
	return int(off) - 1
}

func writeEcho(bin string, idx int, stdin []byte) {
	cwd, _ := os.Getwd()
	e := Echo{Argv0: os.Args[0], Args: os.Args[1:], Env: map[string]string{}, Cwd: cwd, Files: map[string]os.FileMode{}, FileText: map[string]string{}, Stdin: string(stdin), PID: os.Getpid()}
	e.PGID = groupID()
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		e.Env[k] = v
	}
	if st, err := os.Stat(cwd); err == nil {
		e.CwdMode = st.Mode().Perm()
	}
	ents, _ := os.ReadDir(cwd)
	for _, de := range ents {
		if info, err := de.Info(); err == nil {
			e.Files[de.Name()] = info.Mode().Perm()
			if b, err := os.ReadFile(filepath.Join(cwd, de.Name())); err == nil && len(b) < 1<<20 {
				e.FileText[de.Name()] = string(b)
			}
		}
	}
	// The agy hook folder of the working folder, the policy file of an agy run, and the global
	// hooks.json of the agy home.
	if sub, err := os.ReadDir(filepath.Join(cwd, ".agents")); err == nil {
		for _, de := range sub {
			name := ".agents/" + de.Name()
			if info, err := de.Info(); err == nil {
				e.Files[name] = info.Mode().Perm()
				if b, err := os.ReadFile(filepath.Join(cwd, name)); err == nil && len(b) < 1<<20 {
					e.FileText[name] = string(b)
				}
			}
		}
	}
	for _, p := range []string{os.Getenv("MODELTAP_AGY_POLICY"), filepath.Join(os.Getenv("HOME"), ".gemini", "config", "hooks.json")} {
		if b, err := os.ReadFile(p); err == nil && os.Getenv("MODELTAP_AGY_POLICY") != "" {
			e.FileText[p] = string(b)
		}
	}
	// Files named by flags, such as --system-prompt-file, can be outside the working folder.
	for i, a := range e.Args {
		if strings.HasSuffix(a, "-file") && i+1 < len(e.Args) {
			if b, err := os.ReadFile(e.Args[i+1]); err == nil {
				e.FileText[e.Args[i+1]] = string(b)
			}
		}
	}
	b, _ := json.Marshal(e)
	var buf bytes.Buffer
	buf.Write(b)
	// The rename makes the record appear complete, because a test can stop the fake at any time.
	tmp := filepath.Join(bin, fmt.Sprintf(".echo-%d.tmp", idx))
	os.WriteFile(tmp, buf.Bytes(), 0o644)
	os.Rename(tmp, filepath.Join(bin, fmt.Sprintf("echo-%d.json", idx)))
}
