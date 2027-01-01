package server

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"modeltap/internal/config"
	"modeltap/internal/fake"
)

const streamBody = `{"model":"claude-haiku-5-5","max_tokens":100,"stream":true,"messages":[{"role":"user","content":"Hi"}]}`

func stream(t *testing.T, h *harness, body string) (*http.Response, []sseEvent) {
	t.Helper()
	resp := h.open(context.Background(), body, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	return resp, readSSE(t, resp.Body)
}

func deltaText(evs []sseEvent) string {
	var sb strings.Builder
	for _, e := range evs {
		if e.name == "content_block_delta" {
			if d := e.data["delta"].(map[string]any); d["type"] == "text_delta" {
				sb.WriteString(d["text"].(string))
			}
		}
	}
	return sb.String()
}

func withoutPings(evs []sseEvent) []string {
	var out []string
	for _, n := range names(evs) {
		if n != "ping" {
			out = append(out, n)
		}
	}
	return out
}

// FR-002.1: a streamed reply sends message_start, the block events, message_delta, and message_stop in order.
func TestFR002_1_EventOrder(t *testing.T) {
	h := newHarness(t, plain, nil)
	resp, evs := stream(t, h, streamBody)
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatal(ct)
	}
	got := strings.Join(withoutPings(evs), ",")
	want := "message_start,content_block_start,content_block_delta,content_block_delta,content_block_stop,message_delta,message_stop"
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	if m := evs[0].data["message"].(map[string]any); m["model"] != "claude-haiku-5-5" || m["role"] != "assistant" {
		t.Fatalf("%v", m)
	}
}

// FR-002.2: each text delta reaches the client before the run sends its next line.
func TestFR002_2_DeltasSentAtOnce(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", LineDelayMS: 300}}}, nil)
	_, evs := stream(t, h, streamBody)
	var first, end time.Time
	for _, e := range evs {
		if e.name == "content_block_delta" && first.IsZero() {
			first = e.at
		}
		if e.name == "message_stop" {
			end = e.at
		}
	}
	// The plain fixture has 7 more lines after the first delta, 300 ms apart.
	if gap := end.Sub(first); gap < 1500*time.Millisecond {
		t.Fatalf("first delta came only %v before the end", gap)
	}
}

// FR-002.3: while a committed stream has no output, ping events go out at the interval.
func TestFR002_3_Pings(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", DelayMS: 1500}}}, func(c *config.Config) {
		c.Limits.CommitDelay = config.D(200 * time.Millisecond)
		c.Limits.PingInterval = config.D(300 * time.Millisecond)
	})
	_, evs := stream(t, h, streamBody)
	pings := 0
	for _, e := range evs {
		if e.name == "ping" {
			pings++
		}
	}
	if pings < 2 || evs[0].name != "message_start" || evs[len(evs)-1].name != "message_stop" {
		t.Fatalf("%d pings: %v", pings, names(evs))
	}
}

// FR-002.4: a failure after the first event sends an error event and closes the stream.
func TestFR002_4_ErrorEventAfterStart(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", StopAfter: 6, ExitCode: 1}}}, nil)
	_, evs := stream(t, h, streamBody)
	last := evs[len(evs)-1]
	if last.name != "error" || last.data["error"].(map[string]any)["type"] != "api_error" {
		t.Fatalf("%v", names(evs))
	}
	for _, e := range evs {
		if e.name == "message_stop" {
			t.Fatal("message_stop after an error")
		}
	}
}

// FR-002.5: HTTP 200 goes out at the first stream event, or when the commit delay passes.
func TestFR002_5_CommitOnFirstEventOrDelay(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", LineDelayMS: 200}}}, func(c *config.Config) { c.Limits.CommitDelay = config.D(30 * time.Second) })
	start := time.Now()
	resp := h.open(context.Background(), streamBody, nil)
	if resp.StatusCode != 200 || time.Since(start) > 10*time.Second {
		t.Fatalf("%d after %v", resp.StatusCode, time.Since(start))
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	h = newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", DelayMS: 3000}}}, func(c *config.Config) { c.Limits.CommitDelay = config.D(300 * time.Millisecond) })
	start = time.Now()
	resp = h.open(context.Background(), streamBody, nil)
	took := time.Since(start)
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || took > 2500*time.Millisecond {
		t.Fatalf("commit delay: %d after %v", resp.StatusCode, took)
	}
}

// FR-002.6: a failure before the first stream event and before the commit delay is a plain HTTP error.
func TestFR002_6_EarlyFailureIsHTTPError(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "synthetic_login_error"}}}, func(c *config.Config) { c.Limits.CommitDelay = config.D(20 * time.Second) })
	resp, b := h.post(streamBody, nil)
	if typ, _ := errType(t, b); resp.StatusCode != 500 || typ != "api_error" || resp.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
}

// FR-002.7: thinking blocks are left out, and the text block has index 0.
func TestFR002_7_ThinkingLeftOutOfStream(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "thinking_first"}}}, nil)
	_, evs := stream(t, h, streamBody)
	for _, e := range evs {
		if strings.HasPrefix(e.name, "content_block") {
			if e.data["index"] != float64(0) {
				t.Fatalf("index %v", e.data["index"])
			}
			if cb, ok := e.data["content_block"].(map[string]any); ok && cb["type"] != "text" {
				t.Fatalf("block type %v", cb["type"])
			}
			if d, ok := e.data["delta"].(map[string]any); ok && d["type"] != "text_delta" {
				t.Fatalf("delta type %v", d["type"])
			}
		}
	}
	if deltaText(evs) != "208" {
		t.Fatal(deltaText(evs))
	}
	// The non-streamed reply leaves thinking out too.
	_, b := h.post(simpleBody, nil)
	if m := decodeMsg(t, b); len(m.Content) != 1 || m.Content[0]["type"] != "text" {
		t.Fatalf("%s", b)
	}
}

// FR-002.8: text sent as deltas is not sent again from the assistant event.
func TestFR002_8_NoDuplicateText(t *testing.T) {
	h := newHarness(t, plain, nil)
	_, evs := stream(t, h, streamBody)
	if deltaText(evs) != "OK" {
		t.Fatalf("%q", deltaText(evs))
	}
}

// FR-002.9: without text deltas, the blocks come from the assistant or result event.
func TestFR002_9_TextWithoutDeltas(t *testing.T) {
	noDeltas := fake.Drop(fake.Fixture("plain"), func(m map[string]any) bool {
		if m["type"] != "stream_event" {
			return false
		}
		t := m["event"].(map[string]any)["type"]
		return t != "message_start"
	})
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Lines: noDeltas}}}, nil)
	_, evs := stream(t, h, streamBody)
	if deltaText(evs) != "OK" || strings.Join(withoutPings(evs), ",") != "message_start,content_block_start,content_block_delta,content_block_stop,message_delta,message_stop" {
		t.Fatalf("%v %q", names(evs), deltaText(evs))
	}
}

// FR-002.10: message_delta has the stop_reason and the output token count of the result event.
func TestFR002_10_MessageDeltaFromResult(t *testing.T) {
	h := newHarness(t, plain, nil)
	_, evs := stream(t, h, streamBody)
	for _, e := range evs {
		if e.name == "message_delta" {
			d := e.data["delta"].(map[string]any)
			u := e.data["usage"].(map[string]any)
			if d["stop_reason"] != "end_turn" || u["output_tokens"] != float64(4) {
				t.Fatalf("%v", e.data)
			}
			return
		}
	}
	t.Fatal("no message_delta")
}

func pgrepCount(link string) int {
	out, _ := exec.Command("pgrep", "-f", link).Output()
	return len(strings.Fields(string(out)))
}

func waitGone(t *testing.T, link string, within time.Duration) {
	t.Helper()
	end := time.Now().Add(within)
	for time.Now().Before(end) {
		if pgrepCount(link) == 0 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%d run processes left after %v", pgrepCount(link), within)
}

// FR-013.1: when the client closes the connection, the run ends (SIGINT, SIGTERM, SIGKILL) and the row has status 499.
func TestFR013_1_ClientCloseEndsRun(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", StopAfter: 3, Hang: true, IgnoreSignals: true, SpawnChild: true}}}, nil)
	for _, body := range []string{simpleBody, streamBody} {
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			for fake.Starts(h.link) == 0 || pgrepCount(h.link) < 2 {
				time.Sleep(20 * time.Millisecond)
			}
			time.Sleep(200 * time.Millisecond)
			cancel()
		}()
		r, _ := http.NewRequestWithContext(ctx, "POST", h.base+"/v1/messages", strings.NewReader(body))
		r.Header.Set("x-api-key", h.key)
		if resp, err := http.DefaultClient.Do(r); err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
		waitGone(t, h.link, 5*time.Second)
		deadline := time.Now().Add(3 * time.Second)
		for h.lastRow()["status"] != int64(499) && time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
		}
		if st := h.lastRow()["status"]; st != int64(499) {
			t.Fatalf("status %v", st)
		}
		fake.SetScenario(t, h.link, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", StopAfter: 3, Hang: true, IgnoreSignals: true, SpawnChild: true}}})
	}
}

// NFR-002.1: cancelled requests leave no run process (measure_test.go has the 50-request measurement).
func TestNFR002_1_CancelledRequestsLeaveNoProcess(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", StopAfter: 3, Hang: true}}}, nil)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
			defer cancel()
			r, _ := http.NewRequestWithContext(ctx, "POST", h.base+"/v1/messages", strings.NewReader(simpleBody))
			r.Header.Set("x-api-key", h.key)
			if resp, err := http.DefaultClient.Do(r); err == nil {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
		}()
	}
	wg.Wait()
	waitGone(t, h.link, 5*time.Second)
}

// FR-013.2: at SIGTERM, new requests get HTTP 529 with retry-after, and an active run may finish within the grace time.
func TestFR013_2_ShutdownDrains(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", LineDelayMS: 100}}}, func(c *config.Config) {
		c.Limits.ShutdownGrace = config.D(15 * time.Second)
	})
	type res struct {
		status int
		body   []byte
	}
	active := make(chan res, 1)
	go func() {
		resp, b := h.post(simpleBody, nil)
		active <- res{resp.StatusCode, b}
	}()
	for fake.Starts(h.link) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	h.srv.Drain()
	resp, b := h.post(simpleBody, nil)
	if typ, _ := errType(t, b); resp.StatusCode != 529 || typ != "overloaded_error" || resp.Header.Get("retry-after") == "" {
		t.Fatalf("new request during shutdown: %d %s", resp.StatusCode, b)
	}
	h.stop()
	if r := <-active; r.status != 200 {
		t.Fatalf("active run: %d %s", r.status, r.body)
	}
}

// FR-013.2: a run that passes the shutdown grace time is ended.
func TestFR013_2_ShutdownEndsLongRuns(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", StopAfter: 3, Hang: true, IgnoreSignals: true}}}, func(c *config.Config) {
		c.Limits.ShutdownGrace = config.D(500 * time.Millisecond)
	})
	done := make(chan int, 1)
	go func() {
		resp, _ := h.post(simpleBody, nil)
		done <- resp.StatusCode
	}()
	for pgrepCount(h.link) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	start := time.Now()
	h.stop()
	select {
	case st := <-done:
		if st != 529 {
			t.Fatalf("status %d", st)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run not ended")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("too slow")
	}
	waitGone(t, h.link, 3*time.Second)
}

// FR-013.5: a client that leaves while queued is removed, starts no run, and is logged with status 499.
func TestFR013_5_ClientLeavesQueue(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", LineDelayMS: 150}}}, func(c *config.Config) { c.Limits.MaxParallel = 1 })
	busy := make(chan struct{})
	go func() { h.post(simpleBody, nil); close(busy) }()
	for fake.Starts(h.link) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	r, _ := http.NewRequestWithContext(ctx, "POST", h.base+"/v1/messages", strings.NewReader(simpleBody))
	r.Header.Set("x-api-key", h.key)
	http.DefaultClient.Do(r)
	<-busy
	time.Sleep(300 * time.Millisecond)
	var n int
	h.db.QueryRow(`SELECT COUNT(*) FROM requests WHERE status = 499 AND queue_ms > 0`).Scan(&n)
	if n != 1 || fake.Starts(h.link) != 1 {
		t.Fatalf("rows with 499: %d, starts %d", n, fake.Starts(h.link))
	}
}

// FR-014.1, FR-014.3, FR-014.5: at the limit, requests queue. A full queue and a queue timeout give HTTP 429 with retry-after.
func TestFR014_3_QueueLimitsOverHTTP(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", StopAfter: 3, Hang: true}}}, func(c *config.Config) {
		c.Limits.MaxParallel = 1
		c.Limits.MaxQueue = 1
		c.Limits.QueueTimeout = config.D(400 * time.Millisecond)
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		r, _ := http.NewRequestWithContext(ctx, "POST", h.base+"/v1/messages", strings.NewReader(simpleBody))
		r.Header.Set("x-api-key", h.key)
		if resp, err := http.DefaultClient.Do(r); err == nil {
			resp.Body.Close()
		}
	}()
	for fake.Starts(h.link) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	timedOut := make(chan *http.Response, 1)
	go func() { resp, _ := h.post(simpleBody, nil); timedOut <- resp }()
	for h.srv.d.Queue.Stats().Waiting == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	resp, b := h.post(simpleBody, nil) // FR-014.5
	if typ, _ := errType(t, b); resp.StatusCode != 429 || typ != "rate_limit_error" || resp.Header.Get("retry-after") == "" {
		t.Fatalf("full queue: %d %s", resp.StatusCode, b)
	}
	tr := <-timedOut // FR-014.3
	if tr.StatusCode != 429 || tr.Header.Get("retry-after") == "" {
		t.Fatalf("queue timeout: %d", tr.StatusCode)
	}
	cancel()
}

// FR-014.4: checks and image downloads happen before the request takes a run slot.
func TestFR014_4_ChecksBeforeSlot(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", StopAfter: 3, Hang: true}}}, func(c *config.Config) {
		c.Limits.MaxParallel = 1
		c.Limits.QueueTimeout = config.D(20 * time.Second)
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		r, _ := http.NewRequestWithContext(ctx, "POST", h.base+"/v1/messages", strings.NewReader(simpleBody))
		r.Header.Set("x-api-key", h.key)
		if resp, err := http.DefaultClient.Do(r); err == nil {
			resp.Body.Close()
		}
	}()
	for fake.Starts(h.link) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	start := time.Now()
	bad := `{"model":"haiku","max_tokens":5,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + base64.StdEncoding.EncodeToString([]byte("not a png")) + `"}}]}]}`
	resp, _ := h.post(bad, nil)
	if resp.StatusCode != 400 || time.Since(start) > 2*time.Second {
		t.Fatalf("%d after %v", resp.StatusCode, time.Since(start))
	}
	resp, _ = h.post(`{"model":"haiku","max_tokens":5,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"url","url":"http://127.0.0.1:9/x.png"}}]}]}`, nil)
	if resp.StatusCode != 400 || time.Since(start) > 4*time.Second {
		t.Fatalf("download check: %d after %v", resp.StatusCode, time.Since(start))
	}
	cancel()
}

// FR-014.2: a key limit lower than the global limit holds that key's second request.
func TestFR014_2_KeyLimitOverHTTP(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", StopAfter: 3, Hang: true}}}, func(c *config.Config) {
		c.Keys = map[string]config.KeyConfig{"test": {MaxParallel: 1, PermissionMode: "dontAsk"}}
		c.Limits.QueueTimeout = config.D(300 * time.Millisecond)
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		r, _ := http.NewRequestWithContext(ctx, "POST", h.base+"/v1/messages", strings.NewReader(simpleBody))
		r.Header.Set("x-api-key", h.key)
		if resp, err := http.DefaultClient.Do(r); err == nil {
			resp.Body.Close()
		}
	}()
	for fake.Starts(h.link) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	resp, _ := h.post(simpleBody, nil)
	if resp.StatusCode != 429 {
		t.Fatalf("%d", resp.StatusCode)
	}
	other, _ := h.ks.Create("other")
	fake.SetScenario(t, h.link, plain)
	if resp, b := h.post(simpleBody, map[string]string{"x-api-key": other}); resp.StatusCode != 200 {
		t.Fatalf("other key: %d %s", resp.StatusCode, b)
	}
	cancel()
}

// FR-014.6: a key over its limit per minute gets HTTP 429 with retry-after.
func TestFR014_6_PerMinuteOverHTTP(t *testing.T) {
	h := newHarness(t, plain, func(c *config.Config) {
		c.Keys = map[string]config.KeyConfig{"test": {RequestsPerMinute: 2, PermissionMode: "dontAsk"}}
	})
	for i := 0; i < 2; i++ {
		if resp, _ := h.post(simpleBody, nil); resp.StatusCode != 200 {
			t.Fatalf("request %d: %d", i, resp.StatusCode)
		}
	}
	resp, b := h.post(simpleBody, nil)
	ra, _ := strconv.Atoi(resp.Header.Get("retry-after"))
	if typ, _ := errType(t, b); resp.StatusCode != 429 || typ != "rate_limit_error" || ra < 1 || ra > 60 || h.starts() != 2 {
		t.Fatalf("%d %s retry-after %d starts %d", resp.StatusCode, b, ra, h.starts())
	}
}
