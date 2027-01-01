package fake

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"modeltap/internal/sys"
)

// NFR-008.4: the codex and agy fixtures parse as JSON lines, and a review finds no session ID,
// account ID, home path, user name, or email in them.
func TestNFR008_4_BackendFixturesAreSanitized(t *testing.T) {
	uuid := regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	email := regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[a-z]{2,}`)
	user := os.Getenv("USER")
	home, _ := os.UserHomeDir()
	sets := map[string][]string{}
	for _, n := range CodexFixtureNames() {
		sets["codex/"+n] = CodexFixture(n)
	}
	for _, n := range AgyFixtureNames() {
		sets["agy/"+n] = AgyFixture(n)
	}
	for _, n := range OpenCodeFixtureNames() {
		sets["opencode/"+n] = OpenCodeFixture(n)
	}
	if len(sets) < 20 {
		t.Fatalf("only %d backend fixtures", len(sets))
	}
	for name, lines := range sets {
		var last map[string]any
		for i, l := range lines {
			if err := json.Unmarshal([]byte(l), &last); err != nil {
				t.Fatalf("%s line %d: %v", name, i+1, err)
			}
			for _, id := range uuid.FindAllString(l, -1) {
				if id != zeroID {
					t.Fatalf("%s line %d has an ID %s", name, i+1, id)
				}
			}
			for _, bad := range []string{"/Users/", "/private/", "<id>", home} {
				if bad != "" && strings.Contains(l, bad) {
					t.Fatalf("%s line %d has %q", name, i+1, bad)
				}
			}
			if user != "" && strings.Contains(strings.ToLower(l), strings.ToLower(user)) {
				t.Fatalf("%s line %d has the user name", name, i+1)
			}
			if e := email.FindString(l); e != "" {
				t.Fatalf("%s line %d has an email %s", name, i+1, e)
			}
			if m := regexp.MustCompile(`"accountId":"([^"]*)"`).FindStringSubmatch(l); m != nil && m[1] != "<account>" {
				t.Fatalf("%s line %d has an account ID", name, i+1)
			}
		}
		switch {
		case strings.HasPrefix(name, "agy/"):
			if last["event"] != "result" {
				t.Fatalf("%s does not end with a result event", name)
			}
		case strings.HasPrefix(name, "codex/exec_"):
			if last["type"] != "turn.completed" && last["type"] != "turn.failed" {
				t.Fatalf("%s does not end with a turn event", name)
			}
		}
	}
}

// codexClient drives the fake codex app-server over standard input and output.
type codexClient struct {
	t      *testing.T
	cmd    *exec.Cmd
	in     io.WriteCloser
	out    *bufio.Reader
	stderr *bytes.Buffer
	link   string
	next   int
}

func startCodex(t *testing.T, sc Scenario, args ...string) *codexClient {
	t.Helper()
	link := InstallCodex(t, t.TempDir(), sc)
	if len(args) == 0 {
		args = []string{"app-server"}
	}
	cmd := exec.Command(link, args...)
	sys.Prepare(cmd)
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { KillGroup(cmd.Process.Pid); cmd.Wait() })
	return &codexClient{t: t, cmd: cmd, in: in, out: bufio.NewReaderSize(out, 1<<16), stderr: &stderr, link: link, next: 100}
}

// read returns the next message, or nil at the end of the output.
func (c *codexClient) read() map[string]any {
	c.t.Helper()
	l, err := c.out.ReadString('\n')
	if strings.TrimSpace(l) == "" && err != nil {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(l), &m); err != nil {
		c.t.Fatalf("bad line %q: %v", l[:min(len(l), 200)], err)
	}
	return m
}

// call sends a request and reads up to its response, or for turn/start up to turn/completed.
// It returns the messages it read.
func (c *codexClient) call(method string, params any) []map[string]any {
	c.t.Helper()
	c.next++
	b, _ := json.Marshal(map[string]any{"id": c.next, "method": method, "params": params})
	fmt.Fprintf(c.in, "%s\n", b)
	var got []map[string]any
	for {
		m := c.read()
		if m == nil {
			return got
		}
		got = append(got, m)
		if method != "turn/start" && m["id"] == float64(c.next) {
			return got
		}
		if m["method"] == "turn/completed" {
			return got
		}
	}
}

func (c *codexClient) session() (map[string][]map[string]any, []map[string]any) {
	c.t.Helper()
	resp := map[string][]map[string]any{}
	for _, m := range []string{"initialize", "account/rateLimits/read", "thread/start"} {
		resp[m] = c.call(m, map[string]any{})
	}
	turn := c.call("turn/start", map[string]any{"threadId": "thr_fake_1", "input": []any{map[string]any{"type": "text", "text": "Hi"}}})
	return resp, turn
}

// NFR-008.4 with the cases of NFR-008.2 for the fake codex app-server: a normal stream, reasoning
// before text, a 2 MiB line, a process that ignores SIGINT, a login error, a plan-limit error, a
// crash in the middle of a stream, and an echo.
func TestNFR008_4_FakeCodexCases(t *testing.T) {
	t.Run("normal stream", func(t *testing.T) {
		c := startCodex(t, Scenario{Runs: []Run{{Fixture: "appserver_turn"}}})
		resp, turn := c.session()
		if r := resp["initialize"]; r[len(r)-1]["id"] != float64(101) || r[len(r)-1]["result"] == nil {
			t.Fatalf("initialize answer %v", r)
		}
		var deltas strings.Builder
		n := 0
		var final string
		for _, m := range turn {
			p, _ := m["params"].(map[string]any)
			switch m["method"] {
			case "item/agentMessage/delta":
				n++
				deltas.WriteString(p["delta"].(string))
			case "item/completed":
				if it := p["item"].(map[string]any); it["type"] == "agentMessage" {
					final = it["text"].(string)
				}
			}
		}
		if n != 68 || deltas.String() != final || turn[len(turn)-1]["method"] != "turn/completed" {
			t.Fatalf("%d deltas, text match %v, last %v", n, deltas.String() == final, turn[len(turn)-1]["method"])
		}
		c.in.Close()
		if err := c.cmd.Wait(); err != nil {
			t.Fatalf("exit after the end of standard input: %v", err)
		}
	})
	t.Run("reasoning before text", func(t *testing.T) {
		c := startCodex(t, Scenario{Runs: []Run{{Fixture: "synthetic_reasoning_first"}}})
		_, turn := c.session()
		var order []string
		for _, m := range turn {
			if m["method"] == "item/started" {
				order = append(order, m["params"].(map[string]any)["item"].(map[string]any)["type"].(string))
			}
		}
		if strings.Join(order, ",") != "reasoning,agentMessage" {
			t.Fatalf("item order %v", order)
		}
	})
	t.Run("2 MiB line", func(t *testing.T) {
		c := startCodex(t, Scenario{Runs: []Run{{Fixture: "appserver_turn", BigLineBytes: 2 << 20}}})
		l, err := c.out.ReadString('\n')
		if err != nil || len(l) != 2<<20+1 {
			t.Fatalf("line length %d err %v", len(l), err)
		}
	})
	t.Run("process that ignores SIGINT", func(t *testing.T) {
		c := startCodex(t, Scenario{Runs: []Run{{Fixture: "appserver_turn", Hang: true, IgnoreSignals: true}}})
		c.call("initialize", map[string]any{})
		c.in.Close()
		Interrupt(c.cmd.Process.Pid)
		Terminate(c.cmd.Process.Pid)
		done := make(chan error, 1)
		go func() { done <- c.cmd.Wait() }()
		select {
		case <-done:
			t.Fatal("process ended on SIGINT and SIGTERM")
		case <-time.After(300 * time.Millisecond):
		}
		KillGroup(c.cmd.Process.Pid)
		<-done
	})
	t.Run("login error", func(t *testing.T) {
		c := startCodex(t, Scenario{Runs: []Run{{Fixture: "synthetic_login_error"}}})
		c.call("initialize", map[string]any{})
		r := c.call("account/rateLimits/read", map[string]any{})
		e, _ := r[len(r)-1]["error"].(map[string]any)
		if e == nil || !strings.Contains(e["message"].(string), "codex login") {
			t.Fatalf("%v", r)
		}
	})
	t.Run("plan-limit error", func(t *testing.T) {
		c := startCodex(t, Scenario{Runs: []Run{{Fixture: "synthetic_usage_limit_turn"}}})
		_, turn := c.session()
		tr := turn[len(turn)-1]["params"].(map[string]any)["turn"].(map[string]any)
		if tr["status"] != "failed" || tr["error"].(map[string]any)["codexErrorInfo"] != "usageLimitExceeded" {
			t.Fatalf("%v", tr)
		}
		c2 := startCodex(t, Scenario{Runs: []Run{{Fixture: "synthetic_limits_reached"}}})
		c2.call("initialize", map[string]any{})
		r := c2.call("account/rateLimits/read", map[string]any{})
		if res := r[len(r)-1]["result"].(map[string]any); res["ordinaryUsageAllowed"] != false {
			t.Fatalf("%v", res)
		}
	})
	t.Run("crash in the middle of a stream", func(t *testing.T) {
		c := startCodex(t, Scenario{Runs: []Run{{Fixture: "appserver_turn", StopAfter: 20, ExitCode: 7, Stderr: "boom\n"}}})
		_, turn := c.session()
		err := c.cmd.Wait()
		if len(turn) == 0 || turn[len(turn)-1]["method"] == "turn/completed" {
			t.Fatalf("the turn completed: %d messages", len(turn))
		}
		if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 7 || c.stderr.String() != "boom\n" {
			t.Fatalf("err=%v stderr=%q", err, c.stderr.String())
		}
	})
	t.Run("echo of arguments, environment, working folder, and requests", func(t *testing.T) {
		c := startCodex(t, Scenario{Runs: []Run{{Fixture: "appserver_turn"}}}, "app-server", "-c", "x=1")
		c.call("initialize", map[string]any{"clientInfo": map[string]any{"name": "modeltap"}})
		fmt.Fprintln(c.in, `{"method":"initialized"}`)
		c.call("thread/start", map[string]any{"ephemeral": true, "baseInstructions": "B"})
		r := c.call("model/list", map[string]any{})
		if e, _ := r[len(r)-1]["error"].(map[string]any); e == nil || !strings.Contains(e["message"].(string), "model/list") {
			t.Fatalf("a method without a fixture line: %v", r)
		}
		c.in.Close()
		c.cmd.Wait()
		ec := Echoes(t, c.link)
		if len(ec) != 1 || ec[0].Argv0 != c.link || strings.Join(ec[0].Args, " ") != "app-server -c x=1" || ec[0].Cwd == "" || ec[0].PGID != c.cmd.Process.Pid {
			t.Fatalf("%+v", ec)
		}
		reqs := CodexRequests(t, c.link, 0)
		if got := strings.Join(methodsOfReqs(reqs), ","); got != "initialize,initialized,thread/start,model/list" {
			t.Fatalf("requests %s", got)
		}
		var p map[string]any
		json.Unmarshal(reqs[2].Params, &p)
		if p["ephemeral"] != true || p["baseInstructions"] != "B" {
			t.Fatalf("thread/start params %v", p)
		}
	})
}

func methodsOfReqs(rs []CodexRequest) []string {
	var out []string
	for _, r := range rs {
		out = append(out, r.Method)
	}
	return out
}

// The fake codex also answers --version, login status, and exec (the fallback driver).
func TestFakeCodexCommands(t *testing.T) {
	link := InstallCodex(t, t.TempDir(), Scenario{Runs: []Run{{Fixture: "exec_ref"}}})
	if out, err := exec.Command(link, "--version").Output(); err != nil || string(out) != "codex-cli 0.173.0\n" {
		t.Fatalf("%q %v", out, err)
	}
	if out, _ := exec.Command(link, "login", "status").Output(); string(out) != "Logged in using ChatGPT\n" {
		t.Fatalf("%q", out)
	}
	cmd := exec.Command(link, "exec", "--json", "-")
	cmd.Stdin = strings.NewReader("Hi")
	out, err := cmd.Output()
	if err != nil || !strings.Contains(string(out), `"turn.completed"`) || !strings.Contains(string(out), `"text":"OK"`) {
		t.Fatalf("exec: %v %s", err, out)
	}
	if ec := Echoes(t, link); len(ec) != 1 || ec[0].Stdin != "Hi" || Starts(link) != 1 {
		t.Fatalf("exec echo %+v", ec)
	}
	if err := exec.Command(link, "debug").Run(); err == nil {
		t.Fatal("an unknown command succeeded")
	}
}

func startAgy(t *testing.T, sc Scenario, stdin string) (*exec.Cmd, *bufio.Reader, *bytes.Buffer, string) {
	t.Helper()
	link := InstallAgy(t, t.TempDir(), sc)
	cmd := exec.Command(link, "-p", "", "--input-format", "stream-json", "--output-format", "stream-json")
	cmd.Stdin = strings.NewReader(stdin)
	sys.Prepare(cmd)
	out, _ := cmd.StdoutPipe()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { KillGroup(cmd.Process.Pid); cmd.Wait() })
	return cmd, bufio.NewReaderSize(out, 1<<16), &stderr, link
}

func lastEvent(ev []map[string]any) map[string]any {
	if len(ev) == 0 {
		return nil
	}
	return ev[len(ev)-1]
}

// NFR-008.4 with the cases of NFR-008.2 for the fake agy, plus conversation deletion.
func TestNFR008_4_FakeAgyCases(t *testing.T) {
	user := `{"event":"user","message":{"role":"user","content":[{"type":"text","text":"Hi"}]}}` + "\n"
	t.Run("normal stream", func(t *testing.T) {
		cmd, r, _, _ := startAgy(t, Scenario{Runs: []Run{{Fixture: "plain"}}}, user)
		ev := readAll(t, r)
		res, _ := lastEvent(ev)["result"].(map[string]any)
		if err := cmd.Wait(); err != nil || res["status"] != "SUCCESS" || res["response"] != "OK\n" || ev[0]["event"] != "init" {
			t.Fatalf("err=%v last=%v", err, lastEvent(ev))
		}
	})
	t.Run("thinking before text", func(t *testing.T) {
		_, r, _, _ := startAgy(t, Scenario{Runs: []Run{{Fixture: "synthetic_thinking_first"}}}, user)
		var order []string
		for _, e := range readAll(t, r) {
			if su, ok := e["step_update"].(map[string]any); ok {
				for _, k := range []string{"thinking_delta", "text_delta"} {
					if _, ok := su[k]; ok {
						order = append(order, k)
					}
				}
			}
		}
		if len(order) < 2 || order[0] != "thinking_delta" || order[1] != "text_delta" {
			t.Fatalf("order %v", order)
		}
	})
	t.Run("2 MiB line", func(t *testing.T) {
		_, r, _, _ := startAgy(t, Scenario{Runs: []Run{{Fixture: "plain", BigLineBytes: 2 << 20}}}, user)
		l, err := r.ReadString('\n')
		if err != nil || len(l) != 2<<20+1 || !strings.HasPrefix(l, `{"event":"fake_big"`) {
			t.Fatalf("line length %d err %v", len(l), err)
		}
	})
	t.Run("process that ignores SIGINT", func(t *testing.T) {
		cmd, r, _, _ := startAgy(t, Scenario{Runs: []Run{{Fixture: "plain", StopAfter: 1, Hang: true, IgnoreSignals: true}}}, user)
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
		_, r, _, _ := startAgy(t, Scenario{Runs: []Run{{Fixture: "synthetic_login_error"}}}, user)
		res := lastEvent(readAll(t, r))["result"].(map[string]any)
		if res["status"] != "ERROR" || !strings.Contains(res["error"].(string), "sign in") {
			t.Fatalf("%v", res)
		}
	})
	t.Run("plan-limit error", func(t *testing.T) {
		_, r, _, _ := startAgy(t, Scenario{Runs: []Run{{Fixture: "synthetic_usage_limit"}}}, user)
		res := lastEvent(readAll(t, r))["result"].(map[string]any)
		if res["status"] != "ERROR" || !strings.Contains(res["error"].(string), "RESOURCE_EXHAUSTED") {
			t.Fatalf("%v", res)
		}
	})
	t.Run("crash in the middle of a stream", func(t *testing.T) {
		cmd, r, stderr, _ := startAgy(t, Scenario{Runs: []Run{{Fixture: "hook_deny", StopAfter: 6, ExitCode: 7, Stderr: "boom\n"}}}, user)
		ev := readAll(t, r)
		err := cmd.Wait()
		if len(ev) != 6 || lastEvent(ev)["event"] == "result" {
			t.Fatalf("got %d events", len(ev))
		}
		if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 7 || stderr.String() != "boom\n" {
			t.Fatalf("err=%v stderr=%q", err, stderr.String())
		}
	})
	t.Run("echo of arguments, environment, and working folder", func(t *testing.T) {
		cmd, r, _, link := startAgy(t, Scenario{Runs: []Run{{Fixture: "plain", ConversationID: "conv-run-1"}}}, user)
		ev := readAll(t, r)
		cmd.Wait()
		ec := Echoes(t, link)
		if len(ec) != 1 || ec[0].Argv0 != link || ec[0].Stdin != user || ec[0].Args[0] != "-p" || ec[0].Cwd == "" || ec[0].PGID != cmd.Process.Pid {
			t.Fatalf("%+v", ec)
		}
		if ev[0]["conversation_id"] != "conv-run-1" || lastEvent(ev)["result"].(map[string]any)["conversation_id"] != "conv-run-1" {
			t.Fatalf("conversation ID not replaced: %v", ev[0]["conversation_id"])
		}
	})
	t.Run("conversation deletion", func(t *testing.T) {
		link := InstallAgy(t, t.TempDir(), Scenario{Runs: []Run{{Fixture: "plain"}}})
		if err := exec.Command(link, "conversations", "clean", "--yes", "conv-a").Run(); err != nil {
			t.Fatal(err)
		}
		exec.Command(link, "conversations", "clean", "--yes", "conv-b").Run()
		if got := strings.Join(Cleaned(link), ","); got != "conv-a,conv-b" || Starts(link) != 0 {
			t.Fatalf("cleaned %q, starts %d", got, Starts(link))
		}
		if out, _ := exec.Command(link, "--version").Output(); string(out) != "1.5.25\n" {
			t.Fatalf("version %q", out)
		}
	})
}

// The three fakes keep separate scenarios and start counts.
func TestFakesAreSeparate(t *testing.T) {
	dir := t.TempDir()
	cl := Install(t, dir, Scenario{Runs: []Run{{Lines: []string{`{"type":"claude"}`}}}})
	cx := InstallCodex(t, dir, Scenario{Runs: []Run{{Lines: []string{`{"type":"codex"}`}}}})
	ag := InstallAgy(t, dir, Scenario{Runs: []Run{{Lines: []string{`{"event":"agy"}`}}}})
	for link, want := range map[string]string{cl: `{"type":"claude"}`, ag: `{"event":"agy"}`} {
		cmd := exec.Command(link, "-p")
		out, err := cmd.Output()
		if err != nil || strings.TrimSpace(string(out)) != want {
			t.Fatalf("%s: %q %v", link, out, err)
		}
	}
	cmd := exec.Command(cx, "exec", "-")
	if out, _ := cmd.Output(); strings.TrimSpace(string(out)) != `{"type":"codex"}` {
		t.Fatalf("codex %q", out)
	}
	if Starts(cl) != 1 || Starts(cx) != 1 || Starts(ag) != 1 {
		t.Fatalf("starts %d %d %d", Starts(cl), Starts(cx), Starts(ag))
	}
}

// NFR-008.4: no publishable file names the user or the home folder of the machine that runs the tests, holds an
// modeltap key, or is a .env file.
func TestNFR008_4_NoMachineData(t *testing.T) {
	root := filepath.Join("..", "..")
	out, err := exec.Command("git", "-C", root, "ls-files", "--cached", "--others", "--exclude-standard", "-z").Output()
	if err != nil {
		t.Skip("not a git checkout")
	}
	var marks []string
	// Short names, such as "me" or "root", are parts of normal words.
	if user := os.Getenv("USER"); len(user) > 4 && user != "runner" {
		marks = append(marks, strings.ToLower(user))
	}
	if home, _ := os.UserHomeDir(); len(home) > len("/root") {
		marks = append(marks, strings.ToLower(home))
	}
	files := strings.FieldsFunc(string(out), func(r rune) bool { return r == 0 })
	if len(files) < 50 {
		t.Fatalf("only %d files", len(files))
	}
	key := regexp.MustCompile(`mt-[A-Za-z0-9_-]{43}`) // 32 bytes in base64 (FR-009.6)
	for _, f := range files {
		if filepath.Base(f) == ".env" {
			t.Errorf("git can publish %s", f)
		}
		b, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			continue // deleted, but still in the index
		}
		if key.Match(b) {
			t.Errorf("%s holds a modeltap key", f)
		}
		for _, m := range marks {
			if strings.Contains(strings.ToLower(string(b)), m) {
				t.Errorf("%s contains %q", f, m)
			}
		}
	}
}
