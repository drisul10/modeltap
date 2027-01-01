package fake

import (
	"bufio"
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

//go:embed testdata/codex/*.jsonl
var codexFixtures embed.FS

//go:embed testdata/agy/*.jsonl
var agyFixtures embed.FS

// CodexFixture returns the lines of a codex fixture.
func CodexFixture(name string) []string { return fixtureLines(codexFixtures, "testdata/codex/", name) }

// AgyFixture returns the lines of an agy fixture.
func AgyFixture(name string) []string { return fixtureLines(agyFixtures, "testdata/agy/", name) }

//go:embed testdata/opencode/*.jsonl
var openCodeFixtures embed.FS

// OpenCodeFixture returns the lines of a fixture of `opencode run --format json`.
func OpenCodeFixture(name string) []string {
	return fixtureLines(openCodeFixtures, "testdata/opencode/", name)
}

// OpenCodeFixtureNames lists the opencode fixtures.
func OpenCodeFixtureNames() []string { return fixtureNames(openCodeFixtures, "testdata/opencode") }

// CodexFixtureNames lists the codex fixtures.
func CodexFixtureNames() []string { return fixtureNames(codexFixtures, "testdata/codex") }

// AgyFixtureNames lists the agy fixtures.
func AgyFixtureNames() []string { return fixtureNames(agyFixtures, "testdata/agy") }

func fixtureLines(fs embed.FS, dir, name string) []string {
	b, err := fs.ReadFile(dir + name + ".jsonl")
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

func fixtureNames(fs embed.FS, dir string) []string {
	ents, _ := fs.ReadDir(dir)
	var out []string
	for _, e := range ents {
		out = append(out, strings.TrimSuffix(e.Name(), ".jsonl"))
	}
	sort.Strings(out)
	return out
}

// CodexRecordedMethods are the requests of the recorded client, in the order of their IDs 1
// to 4. In an app-server fixture, the response with ID k answers CodexRecordedMethods[k-1], and the
// notifications after it, up to the next response, follow that answer.
var CodexRecordedMethods = []string{"initialize", "account/rateLimits/read", "thread/start", "turn/start"}

// CodexRequest is one JSON-RPC message that the fake codex app-server received.
type CodexRequest struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

// CodexRequests returns the messages that the fake app-server of start idx received, in order.
func CodexRequests(t interface {
	Helper()
	Fatal(...any)
}, link string, idx int) []CodexRequest {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(filepath.Dir(link), fmt.Sprintf("requests-%d.jsonl", idx)))
	if err != nil {
		return nil
	}
	var out []CodexRequest
	for _, l := range bytes.Split(b, []byte("\n")) {
		if len(bytes.TrimSpace(l)) == 0 {
			continue
		}
		var r CodexRequest
		if err := json.Unmarshal(l, &r); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

// runCodex is the fake codex: `--version`, `login status`, `exec` (replays its lines after
// standard input ends), and `app-server` (answers JSON-RPC requests from the fixture).
func runCodex() int {
	bin := filepath.Dir(os.Args[0])
	sc, ok := loadScenario("codex", bin)
	if !ok {
		return 3
	}
	args := os.Args[1:]
	switch {
	case slices.Equal(args, []string{"--version"}):
		v := sc.Version
		if v == "" {
			v = "0.173.0"
		}
		fmt.Printf("codex-cli %s\n", v)
		return 0
	case len(args) >= 2 && args[0] == "login" && args[1] == "status":
		fmt.Println("Logged in using ChatGPT")
		return 0
	case slices.Contains(args, "app-server"):
		return codexAppServer(bin, sc)
	case slices.Contains(args, "exec"):
		return replay(bin, sc, CodexFixture, `{"type":"fake_big","pad":"%s"}`)
	}
	fmt.Fprintln(os.Stderr, "fake codex: unknown command", args)
	return 2
}

// codexSegments splits app-server lines into the lines before the first response, and per method
// the response with its notifications.
func codexSegments(lines []string) ([]string, map[string][]string) {
	var pre []string
	segs := map[string][]string{}
	cur := ""
	for _, l := range lines {
		var m struct {
			ID     *int   `json:"id"`
			Method string `json:"method"`
		}
		json.Unmarshal([]byte(l), &m)
		if m.ID != nil && m.Method == "" && *m.ID >= 1 && *m.ID <= len(CodexRecordedMethods) {
			cur = CodexRecordedMethods[*m.ID-1]
		}
		if cur == "" {
			pre = append(pre, l)
		} else {
			segs[cur] = append(segs[cur], l)
		}
	}
	return pre, segs
}

// withID gives a response line the ID of the request that it answers.
func withID(line string, id json.RawMessage) string {
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		return line
	}
	m["id"] = id
	b, _ := json.Marshal(m)
	return string(b)
}

// codexAppServer answers each request line on standard input with the fixture segment of its method,
// and records every message it received in requests-<start>.jsonl. A request without a segment gets
// a JSON-RPC error. It ends when standard input ends, or at once after StopAfter lines (a crash).
func codexAppServer(bin string, sc Scenario) int {
	idx, r := startRun(bin, sc)
	writeEcho(bin, idx, nil)
	spawnChild(r)
	lines := r.Lines
	if r.Fixture != "" {
		lines = CodexFixture(r.Fixture)
	}
	pre, segs := codexSegments(lines)
	w := bufio.NewWriterSize(os.Stdout, 1<<16)
	sent := 0
	// emit writes one line. It returns false when the run stops here (StopAfter).
	emit := func(l string) bool {
		if r.StopAfter > 0 && sent >= r.StopAfter {
			return false
		}
		if sent > 0 && r.LineDelayMS > 0 {
			time.Sleep(time.Duration(r.LineDelayMS) * time.Millisecond)
		}
		w.WriteString(l)
		w.WriteByte('\n')
		w.Flush()
		sent++
		return true
	}
	if r.DelayMS > 0 {
		time.Sleep(time.Duration(r.DelayMS) * time.Millisecond)
	}
	if r.BigLineBytes > 0 {
		writeBig(w, `{"method":"fake/big","params":{"pad":"%s"}}`, r.BigLineBytes)
	}
	for _, l := range pre {
		if !emit(l) {
			return finish(r)
		}
	}
	rec, _ := os.OpenFile(filepath.Join(bin, fmt.Sprintf("requests-%d.jsonl", idx)), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	defer rec.Close()
	rd := bufio.NewReader(os.Stdin)
	for {
		line, err := rd.ReadBytes('\n')
		if t := bytes.TrimSpace(line); len(t) > 0 {
			rec.Write(append(t, '\n'))
			var req CodexRequest
			if json.Unmarshal(t, &req) == nil && len(req.ID) > 0 {
				if req.Method == "turn/start" {
					if m, ok := matchRun(sc, t); ok {
						ml := m.Lines
						if m.Fixture != "" {
							ml = CodexFixture(m.Fixture)
						}
						if len(ml) > 0 {
							_, segs = codexSegments(ml)
						}
					}
				}
				seg, ok := segs[req.Method]
				if !ok {
					seg = []string{fmt.Sprintf(`{"id":0,"error":{"code":-32601,"message":"fake codex: no fixture line for %s"}}`, req.Method)}
				}
				for i, l := range seg {
					if i == 0 {
						l = withID(l, req.ID)
					}
					if !emit(l) {
						return finish(r)
					}
				}
			}
		}
		if err != nil {
			break // standard input ended: the client is done
		}
	}
	return finish(r)
}
