package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"modeltap/internal/api"
	"modeltap/internal/backend"
	"modeltap/internal/config"
	"modeltap/internal/fake"
)

// short sets a time limit of the server for one test.
func short(t *testing.T, limit *time.Duration, d time.Duration) {
	old := *limit
	t.Cleanup(func() { *limit = old })
	*limit = d
}

// dial sends a request by hand and leaves the connection open. size is the content-length.
func (h *harness) dial(key, body string, size int) net.Conn {
	h.t.Helper()
	c, err := net.Dial("tcp", h.cfg.Listen)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { c.Close() })
	fmt.Fprintf(c, "POST /v1/messages HTTP/1.1\r\nHost: %s\r\nx-api-key: %s\r\ncontent-length: %d\r\n\r\n%s", h.cfg.Listen, key, size, body)
	return c
}

// longReply is a run whose text is too large for the buffers of a connection.
func longReply() fake.Scenario {
	var lines []string
	for _, l := range fake.Fixture("plain") {
		if i := strings.Index(l, `"text":"`); i >= 0 && strings.Contains(l, `"text_delta"`) {
			big := l[:i] + `"text":"` + strings.Repeat("x", 100<<10) + l[i+8:]
			for range 100 {
				lines = append(lines, big)
			}
			continue
		}
		lines = append(lines, l)
	}
	return fake.Scenario{Runs: []fake.Run{{Lines: lines}}}
}

// FR-049.5: a client that does not read its reply loses the connection, and its run slot is free again.
func TestFR049_5_ClientThatDoesNotRead(t *testing.T) {
	short(t, &writeTime, 500*time.Millisecond)
	h := newHarness(t, longReply(), oneSlot)
	h.dial(h.key, streamBody, len(streamBody))
	waitFor(t, "the run", func() bool { return h.srv.d.Queue.Stats().Active == 1 })
	start := time.Now()
	waitFor(t, "the free slot", func() bool { return h.srv.d.Queue.Stats().Active == 0 })
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("the slot was busy for %s", d)
	}
	// A client that reads gets all of it.
	resp, b := h.post(streamBody, nil)
	if resp.StatusCode != 200 || len(b) < 10_000_000 || !strings.Contains(string(b), "message_stop") {
		t.Fatalf("%d, %d bytes", resp.StatusCode, len(b))
	}
}

// FR-049.5, FR-013.2: a shutdown does not wait for a client that does not read.
func TestFR049_5_ShutdownWithClientThatDoesNotRead(t *testing.T) {
	short(t, &closeTime, 100*time.Millisecond)
	h := newHarness(t, longReply(), func(c *config.Config) { c.Limits.ShutdownGrace = config.D(100 * time.Millisecond) })
	h.dial(h.key, streamBody, len(streamBody))
	waitFor(t, "the run", func() bool { return h.srv.d.Queue.Stats().Active == 1 })
	h.stop()
	select {
	case err := <-h.served:
		h.served <- err
	case <-time.After(5 * time.Second):
		t.Fatal("the server did not stop")
	}
}

// FR-049.5: a body that does not arrive ends the request, sooner without a key.
func TestFR049_5_SlowBody(t *testing.T) {
	short(t, &bodyTime, 400*time.Millisecond)
	short(t, &headTime, 200*time.Millisecond)
	h := newHarness(t, plain, nil)
	for key, want := range map[string]string{h.key: "HTTP/1.1 400", "mt-wrong": "HTTP/1.1 401"} {
		c := h.dial(key, "{", 1000)
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		b, err := io.ReadAll(c)
		if err != nil || !strings.HasPrefix(string(b), want) {
			t.Fatalf("%s: %q %v", want, b, err)
		}
	}
	// The limit of the body does not end the run after it.
	h2 := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", DelayMS: 900}}}, nil)
	if resp, b := h2.post(simpleBody, nil); resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
}

type panicBackend struct{ stubBackend }

func (*panicBackend) Run(context.Context, *backend.Request, func(backend.Event)) *backend.Outcome {
	panic("a bug")
}

// FR-049.6: a panic in a request ends that request with HTTP 500, writes it to the process log, and frees the slot.
func TestFR049_6_Panic(t *testing.T) {
	h := newHarness(t, plain, oneSlot)
	h.srv.backends[config.BackendClaude] = &panicBackend{stubBackend{name: "claude"}}
	for range 2 {
		resp, b := h.post(simpleBody, nil)
		if resp.StatusCode != 500 || !strings.Contains(string(b), "internal error") || strings.Contains(string(b), "a bug") {
			t.Fatalf("%d %s", resp.StatusCode, b)
		}
	}
	if !strings.Contains(h.plog.String(), "a bug") || h.srv.d.Queue.Stats().Active != 0 {
		t.Fatalf("%s", h.plog)
	}
}

// FR-011.11: the folder of an agent run is checked again when the run starts.
func TestFR011_11_FolderChangesInQueue(t *testing.T) {
	h := newAgentHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", DelayMS: 700}, {Fixture: "permission_denial"}}}, nil, oneSlot)
	first := h.background(h.key, simpleBody, nil)
	waitFor(t, "the first run", func() bool { return h.srv.d.Queue.Stats().Active == 1 })
	wd := filepath.Join(h.allowed, "swap")
	os.Mkdir(wd, 0o700)
	second := h.background(h.key, agentBody, agentHdr(wd))
	waitFor(t, "the queue", func() bool { return h.srv.d.Queue.Stats().Waiting == 1 })
	os.Remove(wd)
	if err := os.Symlink(h.outside, wd); err != nil {
		t.Fatal(err)
	}
	<-first
	if r := <-second; r.status != 403 || h.starts() != 1 {
		t.Fatalf("status %d, %d starts", r.status, h.starts())
	}
}

// FR-023.3: the control socket goes on after an error, because revoke and kill need it.
func TestFR023_3_ControlAfterAcceptError(t *testing.T) {
	h := newHarness(t, plain, nil)
	p := filepath.Join(fake.ShortDir(t), "s.sock")
	ln, err := ListenControl(p)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.srv.ServeControl(ctx, &failOnce{Listener: ln})
	if rep := h.ctl(p, ControlRequest{Cmd: "status"}); rep.Status == nil {
		t.Fatalf("%+v", rep)
	}
}

type failOnce struct {
	net.Listener
	failed bool
}

func (f *failOnce) Accept() (net.Conn, error) {
	if !f.failed {
		f.failed = true
		return nil, errors.New("too many open files")
	}
	return f.Listener.Accept()
}

type failBackend struct{ stubBackend }

func (*failBackend) Run(context.Context, *backend.Request, func(backend.Event)) *backend.Outcome {
	return &backend.Outcome{ExitCode: 1, Failure: &api.Error{Status: 500, Type: api.APIError, Message: "boom"}}
}

// slowHeader waits in the first WriteHeader, so that the commit timer fires at the same time.
type slowHeader struct {
	*httptest.ResponseRecorder
	calls int
}

func (w *slowHeader) WriteHeader(code int) {
	if w.calls++; w.calls == 1 {
		time.Sleep(50 * time.Millisecond)
	}
	w.ResponseRecorder.WriteHeader(code)
}

// FR-002.6: after an error reply, the commit timer sends no HTTP 200, and the log has the status of the error.
func TestFR002_6_NoCommitAfterError(t *testing.T) {
	h := newHarness(t, plain, func(c *config.Config) { c.Limits.CommitDelay = config.D(20 * time.Millisecond) })
	h.srv.backends[config.BackendClaude] = &failBackend{stubBackend{name: "claude"}}
	w := &slowHeader{ResponseRecorder: httptest.NewRecorder()}
	r := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(streamBody))
	r.Host = h.cfg.Listen
	r.Header.Set("x-api-key", h.key)
	h.srv.ServeHTTP(w, r)
	if w.Code != 500 || w.calls != 1 || h.lastRow()["status"] != int64(500) {
		t.Fatalf("status %d, %d headers, log %v", w.Code, w.calls, h.lastRow()["status"])
	}
}

// FR-022.1, FR-024.1, FR-034.2: a wrong reset time does not stop a provider for years, and paid overage of an
// account without a reset time has the same hold as on claude.
func TestFR034_2_PauseTimes(t *testing.T) {
	h := newHarness(t, plain, nil)
	now := time.Now()
	far := &backend.RateLimit{Status: "rejected", ResetsAt: now.AddDate(50, 0, 0).Unix(), IsUsingOverage: true}
	h.srv.note("claude", far, true, now)
	h.srv.note("codex", far, true, now)
	h.srv.note("claude-work", &backend.RateLimit{IsUsingOverage: true}, false, now)
	if b := h.srv.PlanBlock(); b == nil || b.Until.After(now.Add(maxPause)) {
		t.Fatalf("%+v", b)
	}
	if b := h.srv.plan.backendBlock("codex", now); b == nil || b.Until.After(now.Add(maxPause)) {
		t.Fatalf("%+v", b)
	}
	if b := h.srv.plan.backendBlock("claude-work", now); b == nil || b.Until.Before(now.Add(overageHold)) {
		t.Fatalf("%+v", b)
	}
}

// FR-008.3, FR-006.3, FR-001.4: sources that nothing checks, an empty schema, and names for the log.
func TestFR008_3_RefusedFields(t *testing.T) {
	h := newHarness(t, plain, nil)
	msg := func(model, content, extra string) string {
		return fmt.Sprintf(`{"model":%q,"max_tokens":9,"messages":[{"role":"user","content":%s}]%s}`, model, content, extra)
	}
	const haiku = "claude-haiku-5-5"
	for name, body := range map[string]string{
		"url document":     msg(haiku, `[{"type":"document","source":{"type":"url","url":"http://127.0.0.1/"}}]`, ""),
		"content document": msg(haiku, `[{"type":"document","source":{"type":"content","content":[{"type":"image","source":{"type":"url","url":"http://127.0.0.1/"}}]}}]`, ""),
		"null schema":      msg(haiku, `"Hi"`, `,"output_config":{"format":{"type":"json_schema","schema":null}}`),
		"long model":       msg(strings.Repeat("m", 201), `"Hi"`, ""),
		"model with lines": msg("a\nb", `"Hi"`, ""),
	} {
		if resp, b := h.post(body, nil); resp.StatusCode != 400 {
			t.Errorf("%s: %d %s", name, resp.StatusCode, b)
		}
	}
	if h.starts() != 0 {
		t.Fatal("a run started")
	}
}

// FR-049.2: no backend gets a reply schema that names a file or a URL, or that does not compile.
func TestFR049_2_ReplySchemaBeforeTheRun(t *testing.T) {
	claude := newHarness(t, plain, nil)
	codex, codexLink := codexHarness(t, plain)
	open, openLink := openCodeHarness(t, ocText("OK"))
	type target struct {
		h           *harness
		link, model string
	}
	targets := []target{{claude, claude.link, "claude-haiku-5-5"}, {codex, codexLink, "gpt-6-luna"}, {open, openLink, "opencode/deepseek-v4.1-flash"}}
	if config.Runs(config.BackendAgy) {
		agy, agyLink := agyHarness(t, plain)
		targets = append(targets, target{agy, agyLink, "gemini-4-neon-low"})
	}
	for _, c := range targets {
		for _, schema := range []string{`{"$ref":"file:///etc/hosts"}`, `{"type":"object","properties":{"a":{"$ref":"http://127.0.0.1:1/s.json"}}}`, `{"type":"objekt"}`,
			// The library does not follow these references, but a CLI could.
			`{"type":"object","$defs":{"x":{"$ref":"file:///etc/hosts"}}}`,
			`{"$schema":"http://json-schema.org/draft-07/schema#","definitions":{"ok":{"type":"object"}},"$ref":"#/definitions/ok","properties":{"a":{"$ref":"file:///etc/hosts"}}}`,
			`{"type":"object","$defs":{"x":{"$id":"file:///etc/hosts","type":"string"}},"properties":{"a":{"anyOf":[{"$ref":"file:///etc/hosts"}]}}}`} {
			resp, b := c.h.post(fmt.Sprintf(`{"model":%q,"max_tokens":9,"messages":[{"role":"user","content":"Hi"}],"output_config":{"format":{"type":"json_schema","schema":%s}}}`, c.model, schema), nil)
			if typ, msg := errType(t, b); resp.StatusCode != 400 || typ != "invalid_request_error" || !strings.Contains(msg, "output_config.format.schema") {
				t.Errorf("%s %s: %d %s", c.model, schema, resp.StatusCode, b)
			}
		}
		if n := fake.Starts(c.link); n != 0 {
			t.Errorf("%s: %d runs", c.model, n)
		}
	}
}
