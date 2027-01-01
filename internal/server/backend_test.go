package server

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"modeltap/internal/backend"
	"modeltap/internal/config"
	"modeltap/internal/fake"
	"modeltap/internal/prompt"
	"modeltap/internal/streamjson"
)

// stubBackend is a backend without a process. It records its requests and replies with one text block.
type stubBackend struct {
	name  string
	text  string
	block chan struct{} // when set, Run waits for it or for the cancel

	mu   sync.Mutex
	reqs []backend.Request
}

func (b *stubBackend) Name() string { return b.name }
func (b *stubBackend) Encode(_ context.Context, blocks []prompt.Block) ([]byte, error) {
	return json.Marshal(blocks)
}
func (b *stubBackend) CleanStale() int { return 0 }

func (b *stubBackend) Run(ctx context.Context, req *backend.Request, onEvent func(backend.Event)) *backend.Outcome {
	b.mu.Lock()
	b.reqs = append(b.reqs, *req)
	b.mu.Unlock()
	if b.block != nil {
		select {
		case <-b.block:
		case <-ctx.Done():
			return &backend.Outcome{ExitCode: -1, Err: backend.ErrCanceled}
		}
	}
	onEvent(backend.Event{Kind: backend.EventStarted, Version: "9.9.9"})
	onEvent(backend.Event{Kind: backend.EventOutput, Usage: &backend.Usage{InputTokens: 7}})
	for _, k := range []streamjson.TextKind{streamjson.TextStart, streamjson.TextDelta, streamjson.TextStop} {
		onEvent(backend.Event{Kind: backend.EventText, Text: streamjson.TextEvent{Kind: k, Text: b.text}})
	}
	return &backend.Outcome{Version: "9.9.9", Texts: []string{b.text}, StreamedBlocks: 1, StopReason: "end_turn",
		Usage: backend.Usage{InputTokens: 7, OutputTokens: 2}}
}

func (b *stubBackend) requests() []backend.Request {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]backend.Request(nil), b.reqs...)
}

// withBackends starts a second server on the harness parts, with the given backends next to the
// fake claude, and points the harness at it.
func withBackends(t *testing.T, h *harness, bs ...backend.Backend) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c := *h.cfg
	c.Listen = ln.Addr().String()
	d := h.srv.d
	d.Backends = map[string]backend.Backend{}
	for _, b := range bs {
		d.Backends[b.Name()] = b
	}
	srv := New(&c, d)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { srv.Serve(ctx, ln); close(done) }()
	t.Cleanup(func() { stop(); <-done })
	h.cfg, h.srv, h.base = &c, srv, "http://"+c.Listen
}

func (h *harness) lastBackend() string {
	h.t.Helper()
	h.lastRow() // waits for the row
	var b string
	if err := h.db.QueryRow(`SELECT backend FROM requests ORDER BY time DESC LIMIT 1`).Scan(&b); err != nil {
		h.t.Fatal(err)
	}
	return b
}

func modelIDs(t *testing.T, b []byte) []string {
	t.Helper()
	var l struct {
		Data []struct{ ID string } `json:"data"`
	}
	if err := json.Unmarshal(b, &l); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range l.Data {
		out = append(out, m.ID)
	}
	return out
}

// FR-025.1: WHEN a request names a model whose config entry has a backend value, THE system SHALL
// run the request on that backend. An entry without backend uses claude.
func TestFR025_1_RequestRunsOnModelBackend(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, func(c *config.Config) {
		c.CodexHome = t.TempDir()
		c.Models = append(c.Models, config.Model{ID: "no-backend-field", ClaudeModel: "claude-haiku-5-5"})
	})
	codex := &stubBackend{name: "codex", text: "from codex"}
	withBackends(t, h, codex)

	resp, b := h.post(`{"model":"gpt-6.2-sol","max_tokens":10,"system":"S","messages":[{"role":"user","content":"Hi"}]}`, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(b), "from codex") {
		t.Fatalf("codex model: %d %s", resp.StatusCode, b)
	}
	if rs := codex.requests(); len(rs) != 1 || rs[0].Model != "gpt-6.2-sol" || rs[0].System != "S" || h.starts() != 0 {
		t.Fatalf("codex requests %+v, claude starts %d", rs, h.starts())
	}
	if got := h.lastBackend(); got != "codex" {
		t.Fatalf("log row backend %q", got)
	}

	for _, model := range []string{"claude-haiku-5-5", "no-backend-field"} {
		resp, b = h.post(`{"model":"`+model+`","max_tokens":10,"messages":[{"role":"user","content":"Hi"}]}`, nil)
		if resp.StatusCode != 200 {
			t.Fatalf("%s: %d %s", model, resp.StatusCode, b)
		}
		if got := h.lastBackend(); got != "claude" {
			t.Fatalf("%s: log row backend %q", model, got)
		}
	}
	if h.starts() != 2 || len(codex.requests()) != 1 {
		t.Fatalf("claude starts %d, codex requests %d", h.starts(), len(codex.requests()))
	}
}

// FR-025.5: a streamed request on another backend goes through the shared stream path.
func TestFR025_5_StreamOnOtherBackend(t *testing.T) {
	fake.NotOnWindows(t, fake.NoAgy)
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, func(c *config.Config) { c.AgyHome = t.TempDir() })
	withBackends(t, h, &stubBackend{name: "agy", text: "from agy"})
	resp := h.open(context.Background(), `{"model":"gemini-4-neon-low","max_tokens":10,"stream":true,"messages":[{"role":"user","content":"Hi"}]}`, nil)
	evs := readSSE(t, resp.Body)
	resp.Body.Close()
	want := "message_start content_block_start content_block_delta content_block_stop message_delta message_stop"
	if got := strings.Join(names(evs), " "); resp.StatusCode != 200 || got != want {
		t.Fatalf("%d events %s", resp.StatusCode, got)
	}
	if d := evs[2].data["delta"].(map[string]any); d["text"] != "from agy" {
		t.Fatalf("delta %v", d)
	}
	if u := evs[0].data["message"].(map[string]any)["usage"].(map[string]any); u["input_tokens"] != float64(7) {
		t.Fatalf("start usage %v", u)
	}
	if got := h.lastBackend(); got != "agy" {
		t.Fatalf("log row backend %q", got)
	}
}

// FR-025.2: WHILE a backend has no home folder in the config, THE system SHALL leave the models of
// that backend out of the model list, so that a request for one of them gets the error of FR-006.8.
// A model whose backend has a home but no runner in this modeltap is not found either.
func TestFR025_2_ModelsWithoutBackendHome(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, func(c *config.Config) {
		c.AgyHome = t.TempDir() // agy has a home but no runner below
	})
	codex := &stubBackend{name: "codex", text: "x"}
	withBackends(t, h, codex) // codex has a runner but no home

	resp, b := h.req("GET", "/v1/models", "", nil)
	if got := strings.Join(modelIDs(t, b), " "); resp.StatusCode != 200 || got != "claude-opus-5-5 claude-sonnet-5-5 claude-haiku-5-5" {
		t.Fatalf("model list %d %s", resp.StatusCode, got)
	}
	for _, model := range []string{"gpt-6.2-sol", "gemini-4-neon-low"} {
		resp, b = h.post(`{"model":"`+model+`","max_tokens":10,"messages":[{"role":"user","content":"Hi"}]}`, nil)
		if typ, _ := errType(t, b); resp.StatusCode != 404 || typ != "not_found_error" {
			t.Fatalf("%s: %d %s", model, resp.StatusCode, b)
		}
		if resp, _ = h.req("GET", "/v1/models/"+model, "", nil); resp.StatusCode != 404 {
			t.Fatalf("GET model %s: %d", model, resp.StatusCode)
		}
	}
	if len(codex.requests()) != 0 || h.starts() != 0 {
		t.Fatal("a run started for a model without its backend")
	}
}

// FR-025.4: WHEN a request ends, THE system SHALL write the backend name in the request log row and
// show it in modeltap ps (here: the control reply that ps prints).
func TestFR025_4_BackendInPs(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, func(c *config.Config) { c.CodexHome = t.TempDir() })
	codex := &stubBackend{name: "codex", text: "late", block: make(chan struct{})}
	withBackends(t, h, codex)
	done := make(chan int, 1)
	go func() {
		resp, _ := h.post(`{"model":"gpt-6-luna","max_tokens":10,"messages":[{"role":"user","content":"Hi"}]}`, nil)
		done <- resp.StatusCode
	}()
	deadline := time.Now().Add(5 * time.Second)
	for len(codex.requests()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	ps := h.srv.Control(ControlRequest{Cmd: "ps"}).Requests
	if len(ps) != 1 || ps[0].Backend != "codex" || ps[0].Model != "gpt-6-luna" || ps[0].State != "running" {
		t.Fatalf("ps %+v", ps)
	}
	close(codex.block)
	if code := <-done; code != 200 {
		t.Fatalf("status %d", code)
	}
	if got := h.lastBackend(); got != "codex" {
		t.Fatalf("log row backend %q", got)
	}
	// A request that fails before the model lookup has no backend.
	h.post(`{"model":"nope","max_tokens":10,"messages":[{"role":"user","content":"Hi"}]}`, nil)
	if got := h.lastBackend(); got != "" {
		t.Fatalf("unknown model row backend %q", got)
	}
}
