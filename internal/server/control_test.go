package server

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"modeltap/internal/config"
	"modeltap/internal/fake"
)

// shortSocket opens the control socket in a short folder, because macOS limits socket paths to 104 bytes.
func (h *harness) shortSocket() string {
	h.t.Helper()
	p := filepath.Join(fake.ShortDir(h.t), "s.sock")
	ln, err := ListenControl(p)
	if err != nil {
		h.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.t.Cleanup(cancel)
	go h.srv.ServeControl(ctx, ln)
	return p
}

func (h *harness) ctl(sock string, req ControlRequest) ControlReply {
	h.t.Helper()
	rep, err := Call(sock, req)
	if err != nil {
		h.t.Fatal(err)
	}
	return rep
}

// waitFor polls until cond is true or 5 s pass.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

type result struct {
	status int
	body   string
}

// background sends a request and returns its result on a channel.
func (h *harness) background(key, body string, hdr map[string]string) <-chan result {
	ch := make(chan result, 1)
	go func() {
		r, _ := http.NewRequest("POST", h.base+"/v1/messages", strings.NewReader(body))
		r.Header.Set("x-api-key", key)
		r.Header.Set("content-type", "application/json")
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			ch <- result{status: -1, body: err.Error()}
			return
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		ch <- result{status: resp.StatusCode, body: string(b)}
	}()
	return ch
}

func hangRun() fake.Scenario {
	return fake.Scenario{Runs: []fake.Run{{Fixture: "plain", StopAfter: 2, Hang: true}}}
}

func oneSlot(c *config.Config) { c.Limits.MaxParallel = 1 }

// FR-023.1: ps lists each running and queued request with its ID, key name, mode, model, state, and
// elapsed time.
// FR-023.3: the control commands go through a Unix socket with mode 0600, not through the HTTP port.
func TestFR023_1_PSListsRunningAndQueued(t *testing.T) {
	h := newHarness(t, hangRun(), oneSlot)
	sock := h.shortSocket()
	if st, err := os.Stat(sock); err != nil || st.Mode().Perm() != fake.Mode(0o600) {
		t.Fatalf("socket mode %v %v", st.Mode(), err)
	}
	a := h.background(h.key, simpleBody, nil)
	waitFor(t, "the first run", func() bool { return h.starts() == 1 })
	b := h.background(h.key, strings.Replace(simpleBody, "claude-haiku-5-5", "sonnet", 1), nil)
	var rep ControlReply
	waitFor(t, "two requests in ps", func() bool { rep = h.ctl(sock, ControlRequest{Cmd: "ps"}); return len(rep.Requests) == 2 })
	run, q := rep.Requests[0], rep.Requests[1]
	if run.State != "running" || q.State != "queued" || run.Key != "test" || run.Mode != "pure" || run.Model != "claude-haiku-5-5" ||
		q.Model != "claude-sonnet-5-5" || !strings.HasPrefix(run.ID, "req_") || run.ElapsedMS < q.ElapsedMS {
		t.Fatalf("ps %+v", rep.Requests)
	}
	h.ctl(sock, ControlRequest{Cmd: "kill", All: true})
	<-a
	<-b
	if rep := h.ctl(sock, ControlRequest{Cmd: "ps"}); len(rep.Requests) != 0 {
		t.Fatalf("ps after kill %+v", rep.Requests)
	}
	for _, p := range []string{"/status", "/ps", "/kill", "/control"} {
		if resp, _ := h.req("GET", p, "", nil); resp.StatusCode != 404 {
			t.Errorf("HTTP %s: %d", p, resp.StatusCode)
		}
	}
}

// FR-023.2: kill <id> ends the named run as in FR-013.1, and kill --all also removes queued requests.
func TestFR023_2_KillEndsRunsAndQueued(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", StopAfter: 2, Hang: true, IgnoreSignals: true}}}, oneSlot)
	sock := h.shortSocket()
	a := h.background(h.key, simpleBody, nil)
	waitFor(t, "the run", func() bool { return h.starts() == 1 })
	id := h.ctl(sock, ControlRequest{Cmd: "ps"}).Requests[0].ID
	if rep, err := Call(sock, ControlRequest{Cmd: "kill", ID: "req_missing"}); err != nil || rep.Error == "" {
		t.Fatalf("kill of a missing ID: %+v %v", rep, err)
	}
	if rep := h.ctl(sock, ControlRequest{Cmd: "kill", ID: id}); len(rep.Ended) != 1 || rep.Ended[0] != id {
		t.Fatalf("kill %+v", rep)
	}
	r := <-a // the run ignores SIGINT and SIGTERM, so SIGKILL ends it
	if r.status != 500 || !strings.Contains(r.body, "modeltap kill") {
		t.Fatalf("killed request: %d %s", r.status, r.body)
	}
	// kill --all: one running request and one queued request.
	fake.SetScenario(t, h.link, hangRun())
	a = h.background(h.key, simpleBody, nil)
	waitFor(t, "the run", func() bool { return h.starts() == 1 })
	b := h.background(h.key, simpleBody, nil)
	waitFor(t, "the queued request", func() bool { return h.srv.d.Queue.Stats().Waiting == 1 })
	if rep := h.ctl(sock, ControlRequest{Cmd: "kill", All: true}); len(rep.Ended) != 2 {
		t.Fatalf("kill --all %+v", rep)
	}
	ra, rb := <-a, <-b
	if ra.status != 500 || rb.status != 500 || h.starts() != 1 {
		t.Fatalf("after kill --all: %d %d, starts %d", ra.status, rb.status, h.starts())
	}
}

// FR-009.8: a revoked key's active runs end, and its queued requests leave the queue. Another key's
// run goes on, and a request of the revoked key that arrived before the revoke starts no run.
func TestFR009_8_RevokeEndsRunsOfTheKey(t *testing.T) {
	h := newHarness(t, hangRun(), func(c *config.Config) { c.Limits.MaxParallel = 2 })
	sock := h.shortSocket()
	other, err := h.ks.Create("other")
	if err != nil {
		t.Fatal(err)
	}
	a := h.background(h.key, simpleBody, nil)
	o := h.background(other, simpleBody, nil)
	waitFor(t, "two runs", func() bool { return h.starts() == 2 })
	q := h.background(h.key, simpleBody, nil)
	waitFor(t, "the queued request", func() bool { return h.srv.d.Queue.Stats().Waiting == 1 })
	h.ks.Revoke("test")
	if rep := h.ctl(sock, ControlRequest{Cmd: "revoke", Key: "test"}); len(rep.Ended) != 2 {
		t.Fatalf("revoke %+v", rep)
	}
	ra, rq := <-a, <-q
	if ra.status != 401 || rq.status != 401 || !strings.Contains(ra.body, "revoked") {
		t.Fatalf("revoked key: %d %s / %d %s", ra.status, ra.body, rq.status, rq.body)
	}
	if ps := h.ctl(sock, ControlRequest{Cmd: "ps"}).Requests; len(ps) != 1 || ps[0].Key != "other" {
		t.Fatalf("ps %+v", ps)
	}
	if h.starts() != 2 {
		t.Fatalf("%d starts", h.starts())
	}
	h.ctl(sock, ControlRequest{Cmd: "kill", All: true})
	<-o
}

// FR-017.4: status shows the state, port, active runs, queue length, Claude Code version, and profile.
func TestFR017_4_Status(t *testing.T) {
	h := newHarness(t, hangRun(), oneSlot)
	sock := h.shortSocket()
	h.srv.SetClaudeVersion("2.1.337")
	a := h.background(h.key, simpleBody, nil)
	waitFor(t, "the run", func() bool { return h.starts() == 1 })
	b := h.background(h.key, simpleBody, nil)
	waitFor(t, "the queued request", func() bool { return h.srv.d.Queue.Stats().Waiting == 1 })
	st := h.ctl(sock, ControlRequest{Cmd: "status"}).Status
	if st == nil || st.State != "running" || st.Port != h.cfg.Port() || st.Active != 1 || st.Queued != 1 ||
		st.ClaudeVersion != "2.1.337" || st.Profile != h.cfg.Profile || st.PID != os.Getpid() || st.Block != nil {
		t.Fatalf("status %+v", st)
	}
	h.ctl(sock, ControlRequest{Cmd: "kill", All: true})
	<-a
	<-b
}

// FR-022.1: after a plan-limit stop, new requests get HTTP 429 with retry-after until resetsAt, and no
// run starts. Runs start again after the reset time.
// FR-022.2: status shows the reset time during the pause.
func TestFR022_1_PauseAfterPlanLimit(t *testing.T) {
	reset := time.Now().Add(3 * time.Second)
	lines := fake.Edit(fake.Fixture("synthetic_plan_limit"), "rate_limit_event", "", func(m map[string]any) {
		m["rate_limit_info"].(map[string]any)["resetsAt"] = reset.Unix()
	})
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Lines: lines}, {Fixture: "plain"}}}, nil)
	sock := h.shortSocket()
	if resp, b := h.post(simpleBody, nil); resp.StatusCode != 429 {
		t.Fatalf("plan-limit run: %d %s", resp.StatusCode, b)
	}
	resp, b := h.post(simpleBody, nil)
	typ, msg := errType(t, b)
	ra, _ := strconv.Atoi(resp.Header.Get("retry-after"))
	if resp.StatusCode != 429 || typ != "rate_limit_error" || ra < 1 || ra > 4 || !strings.Contains(msg, "plan limit") || h.starts() != 1 {
		t.Fatalf("paused: %d %s retry-after %d starts %d", resp.StatusCode, b, ra, h.starts())
	}
	if blk := h.ctl(sock, ControlRequest{Cmd: "status"}).Status.Block; blk == nil || blk.Reason != "plan_limit" || blk.Until.Unix() != reset.Unix() {
		t.Fatalf("status block %+v, want plan_limit until %v", blk, reset)
	}
	time.Sleep(time.Until(reset) + 200*time.Millisecond)
	if resp, b := h.post(simpleBody, nil); resp.StatusCode != 200 || h.starts() != 2 {
		t.Fatalf("after the reset: %d %s starts %d", resp.StatusCode, b, h.starts())
	}
	if st := h.ctl(sock, ControlRequest{Cmd: "status"}).Status; st.Block != nil {
		t.Fatalf("block after the reset %+v", st.Block)
	}
}

// FR-024.1: after a run whose rate_limit_event has isUsingOverage true, new requests get HTTP 429 with
// retry-after until resetsAt, and no run starts.
// FR-024.2: status shows the reason and the reset time.
func TestFR024_1_RefuseDuringOverage(t *testing.T) {
	reset := time.Now().Add(2 * time.Hour)
	lines := fake.Edit(fake.Fixture("plain"), "rate_limit_event", "", func(m map[string]any) {
		info := m["rate_limit_info"].(map[string]any)
		info["isUsingOverage"] = true
		info["resetsAt"] = reset.Unix()
	})
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Lines: lines}}}, nil)
	sock := h.shortSocket()
	if resp, b := h.post(simpleBody, nil); resp.StatusCode != 200 {
		t.Fatalf("the overage run itself: %d %s", resp.StatusCode, b)
	}
	resp, b := h.post(simpleBody, nil)
	typ, msg := errType(t, b)
	ra, _ := strconv.Atoi(resp.Header.Get("retry-after"))
	if resp.StatusCode != 429 || typ != "rate_limit_error" || !strings.Contains(msg, "overage") || ra < 7190 || ra > 7201 || h.starts() != 1 {
		t.Fatalf("overage: %d %s retry-after %d starts %d", resp.StatusCode, b, ra, h.starts())
	}
	blk := h.ctl(sock, ControlRequest{Cmd: "status"}).Status.Block
	if blk == nil || blk.Reason != "overage" || blk.Until.Unix() != reset.Unix() {
		t.Fatalf("status block %+v", blk)
	}
	// A stream request is refused the same way, before any event.
	resp, _ = h.post(strings.Replace(simpleBody, `"max_tokens":100,`, `"max_tokens":100,"stream":true,`, 1), nil)
	if resp.StatusCode != 429 || h.starts() != 1 {
		t.Fatalf("stream during overage: %d starts %d", resp.StatusCode, h.starts())
	}
}

// FR-024.1: a request that waits in the queue when the overage refusal starts gets HTTP 429 and starts
// no run.
func TestFR024_1_QueuedRequestRefused(t *testing.T) {
	lines := fake.Edit(fake.Fixture("plain"), "rate_limit_event", "", func(m map[string]any) {
		m["rate_limit_info"].(map[string]any)["isUsingOverage"] = true
	})
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Lines: lines, DelayMS: 1500}}}, oneSlot)
	a := h.background(h.key, simpleBody, nil)
	waitFor(t, "the run", func() bool { return h.starts() == 1 })
	b := h.background(h.key, simpleBody, nil)
	waitFor(t, "the queued request", func() bool { return h.srv.d.Queue.Stats().Waiting == 1 })
	ra, rb := <-a, <-b
	if ra.status != 200 || rb.status != 429 || h.starts() != 1 {
		t.Fatalf("%d %d starts %d", ra.status, rb.status, h.starts())
	}
	// Without a reset time, the refusal lasts the overage hold time.
	if blk := h.srv.PlanBlock(); blk == nil || time.Until(blk.Until) < overageHold-time.Minute {
		t.Fatalf("block %+v", blk)
	}
}

// FR-024.1: the overage refusal survives a restart, and it starts when the rate_limit_event arrives,
// while the run that sent it still works.
func TestFR024_1_OverageEarlyAndAfterRestart(t *testing.T) {
	var lines, rl []string
	for _, l := range fake.Edit(fake.Fixture("plain"), "rate_limit_event", "", func(m map[string]any) {
		m["rate_limit_info"].(map[string]any)["isUsingOverage"] = true
		m["rate_limit_info"].(map[string]any)["resetsAt"] = time.Now().Add(time.Hour).Unix()
	}) {
		if strings.Contains(l, `"type":"rate_limit_event"`) {
			rl = append(rl, l)
		} else {
			lines = append(lines, l)
		}
	}
	lines = append([]string{lines[0], rl[0]}, lines[1:]...) // the event comes right after init
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Lines: lines, LineDelayMS: 150}}}, func(c *config.Config) { c.Limits.MaxParallel = 2 })
	a := h.background(h.key, simpleBody, nil)
	waitFor(t, "the overage refusal", func() bool { return h.srv.PlanBlock() != nil })
	select {
	case <-a:
		t.Fatal("the first run ended before the second request")
	default:
	}
	if resp, b := h.post(simpleBody, nil); resp.StatusCode != 429 || h.starts() != 1 {
		t.Fatalf("during the overage run: %d %s starts %d", resp.StatusCode, b, h.starts())
	}
	if r := <-a; r.status != 200 {
		t.Fatalf("the overage run: %d %s", r.status, r.body)
	}
	// A new server on the same data folder, as after a restart, still refuses.
	s2 := New(h.cfg, h.srv.d)
	if e := s2.planRefusal(); e == nil || e.Status != 429 {
		t.Fatalf("after a restart: %+v", e)
	}
	if b := s2.PlanBlock(); b == nil || b.Reason != "overage" {
		t.Fatalf("status after a restart: %+v", b)
	}
}
