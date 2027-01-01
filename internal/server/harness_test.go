package server

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"modeltap/internal/config"
	"modeltap/internal/fake"
	"modeltap/internal/keys"
	"modeltap/internal/media"
	"modeltap/internal/queue"
	"modeltap/internal/reqlog"
	"modeltap/internal/runner"
	"modeltap/internal/store"
)

func TestMain(m *testing.M) {
	fake.MainIfFake()
	os.Exit(m.Run())
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

type harness struct {
	t      *testing.T
	cfg    *config.Config
	srv    *Server
	base   string
	key    string
	link   string
	plog   *syncBuf
	db     *sql.DB
	ks     *keys.Store
	stop   context.CancelFunc
	served chan error
	media  *media.Processor
}

// newHarness starts a server on 127.0.0.1 with a fake claude and one key named "test".
func newHarness(t *testing.T, sc fake.Scenario, mod func(*config.Config)) *harness {
	t.Helper()
	dir := t.TempDir()
	link := fake.Install(t, dir, sc)
	c := config.Default()
	c.Profile = filepath.Join(dir, "profile")
	os.MkdirAll(c.Profile, 0o700)
	c.ClaudePath = link
	c.DataDir = filepath.Join(dir, "data")
	c.DiscoverAccounts = false // no account of the Mac that runs the tests
	c.JevKeyFile = filepath.Join(dir, "jev.key")
	c.EnvAllowlist = []string{"HOME", "PATH", "LANG", "TMPDIR"}
	c.Limits.CancelGrace = config.D(200 * time.Millisecond)
	c.Limits.CommitDelay = config.D(2 * time.Second)
	c.Limits.PingInterval = config.D(10 * time.Second)
	c.Limits.ShutdownGrace = config.D(2 * time.Second)
	for i := range c.Models {
		c.Models[i].ClaudeModel = strings.TrimPrefix(c.Models[i].ID, c.Models[i].Backend+"/")
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c.Listen = ln.Addr().String()
	if mod != nil {
		mod(&c)
	}
	if c.Claude() == config.Default().ClaudePath || c.Claude() == "/opt/homebrew/bin/claude" {
		t.Fatal("tests must not start the real claude (NFR-008.1)")
	}
	if err := c.Check(); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(c.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	pbuf := &syncBuf{}
	plog := slog.New(slog.NewJSONHandler(pbuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ks := keys.New(db)
	key, err := ks.Create("test")
	if err != nil {
		t.Fatal(err)
	}
	mp := media.New(media.Limits{MaxImageBytes: c.Media.MaxImageBytes, MaxImages: c.Media.MaxImages, MaxRedirects: c.Media.MaxRedirects, Timeout: c.Media.DownloadTimeout.Duration, AllowLocal: c.Media.AllowLocalImageURLs})
	srv := New(&c, Deps{
		Keys: ks,
		Runner: runner.New(runner.Config{ClaudePath: c.Claude(), ProfileDir: c.ProfileDir(), EnvAllowlist: c.EnvAllowlist, RunsDir: c.RunsDir(),
			CancelGrace: c.Limits.CancelGrace.Duration, MaxLineBytes: int(c.Limits.MaxLineBytes), Log: plog}),
		Media: mp,
		Queue: queue.New(c.Limits.MaxParallel, c.Limits.MaxQueue, c.Limits.QueueTimeout.Duration),
		Log:   reqlog.New(db, plog, c.Log.RetentionDays),
		PLog:  plog,
	})
	ctx, stop := context.WithCancel(context.Background())
	h := &harness{t: t, cfg: &c, srv: srv, base: "http://" + c.Listen, key: key, link: link, plog: pbuf, db: db, ks: ks, stop: stop, served: make(chan error, 1), media: mp}
	go func() { h.served <- srv.Serve(ctx, ln) }()
	t.Cleanup(func() {
		stop()
		select {
		case <-h.served:
		case <-time.After(10 * time.Second):
			t.Error("server did not stop")
		}
		db.Close()
		out, _ := exec.Command("pgrep", "-f", link).Output()
		if n := len(strings.Fields(string(out))); n > 0 {
			t.Errorf("%d run processes left after the test (NFR-002)", n)
		}
	})
	return h
}

// req sends a request. hdr values replace the defaults; an empty value removes the header.
func (h *harness) req(method, path, body string, hdr map[string]string) (*http.Response, []byte) {
	h.t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	r, err := http.NewRequest(method, h.base+path, rd)
	if err != nil {
		h.t.Fatal(err)
	}
	r.Header.Set("x-api-key", h.key)
	r.Header.Set("anthropic-version", "2023-06-01")
	r.Header.Set("content-type", "application/json")
	for k, v := range hdr {
		if k == "Host" {
			r.Host = v
			continue
		}
		if v == "" {
			r.Header.Del(k)
		} else {
			r.Header.Set(k, v)
		}
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		h.t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, b
}

func (h *harness) post(body string, hdr map[string]string) (*http.Response, []byte) {
	h.t.Helper()
	return h.req("POST", "/v1/messages", body, hdr)
}

func (h *harness) starts() int { return fake.Starts(h.link) }

const simpleBody = `{"model":"claude-haiku-5-5","max_tokens":100,"system":"Reply with OK.","messages":[{"role":"user","content":"Hi"}]}`

func pid() int { return os.Getpid() }

// open sends a request and returns the response without reading the body.
func (h *harness) open(ctx context.Context, body string, hdr map[string]string) *http.Response {
	h.t.Helper()
	r, _ := http.NewRequestWithContext(ctx, "POST", h.base+"/v1/messages", strings.NewReader(body))
	r.Header.Set("x-api-key", h.key)
	r.Header.Set("content-type", "application/json")
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		h.t.Fatal(err)
	}
	return resp
}

type sseEvent struct {
	name string
	data map[string]any
	at   time.Time
}

// readSSE reads events as they arrive and stamps each one with its arrival time.
func readSSE(t *testing.T, body io.Reader) []sseEvent {
	t.Helper()
	var out []sseEvent
	br := bufio.NewReader(body)
	var name string
	for {
		line, err := br.ReadString('\n')
		line = strings.TrimRight(line, "\n")
		switch {
		case strings.HasPrefix(line, "event: "):
			name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			var m map[string]any
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &m); err != nil {
				t.Fatalf("bad data line %q", line)
			}
			if m["type"] != name {
				t.Fatalf("event %q has data type %v", name, m["type"])
			}
			out = append(out, sseEvent{name: name, data: m, at: time.Now()})
		}
		if err != nil {
			return out
		}
	}
}

func names(evs []sseEvent) []string {
	var n []string
	for _, e := range evs {
		n = append(n, e.name)
	}
	return n
}

// lastEcho returns what the fake claude saw at its last start.
func (h *harness) lastEcho() fake.Echo {
	h.t.Helper()
	ec := fake.Echoes(h.t, h.link)
	if len(ec) == 0 {
		h.t.Fatal("no run started")
	}
	return ec[len(ec)-1]
}

// row reads the request log row of the last request.
func (h *harness) lastRow() map[string]any {
	h.t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		rows, err := h.db.Query(`SELECT id, key_name, mode, model, stream, status, error_type, stop_reason, message_count, image_count,
			input_tokens, output_tokens, cache_creation_tokens, cache_read_tokens, cost_usd, queue_ms, duration_ms, ttfb_ms, exit_code,
			claude_version, COALESCE(request_body, '') AS request_body, COALESCE(reply_body, '') AS reply_body FROM requests ORDER BY time DESC LIMIT 1`)
		if err != nil {
			h.t.Fatal(err)
		}
		cols, _ := rows.Columns()
		if rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			rows.Scan(ptrs...)
			rows.Close()
			m := map[string]any{}
			for i, c := range cols {
				m[c] = vals[i]
			}
			return m
		}
		rows.Close()
		if time.Now().After(deadline) {
			h.t.Fatal("no request log row")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
