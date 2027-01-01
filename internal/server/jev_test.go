package server

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"modeltap/internal/config"
	"modeltap/internal/fake"
)

const jevBody = `{"model":"jev-1.16.0", "state":"I was charged twice.","questions":{"billing":{"type":"noul","instructions":"Is this about billing?"}}}`
const jevReply = `{"model":"jev-1.16.0","answers":{"billing":{"type":"noul","noul":0.98}},"usage":{"input_tokens":120,"output_tokens":12}}`

func jevHarness(t *testing.T, h http.HandlerFunc, mod func(*config.Config)) *harness {
	t.Helper()
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	hs := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, func(c *config.Config) {
		c.JevURL = ts.URL
		if mod != nil {
			mod(c)
		}
	})
	os.WriteFile(hs.cfg.JevKeyFile, []byte("ts-secret\n"), 0o600)
	return hs
}

// FR-041.1, FR-041.2, FR-041.4: the request and the reply pass unchanged, the TypeSafe key takes the
// place of the modeltap key, and the log has the model and the tokens. No CLI starts.
func TestFR041_1_2_4_Jev(t *testing.T) {
	var got *http.Request
	var body string
	h := jevHarness(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got, body = r, string(b)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Typesafe-Request-Id", "ts_1")
		w.Header().Set("Set-Cookie", "a=b")
		io.WriteString(w, jevReply)
	}, nil)
	resp, b := h.req("POST", "/v1/systemone?model=jev-1.16.0", jevBody, map[string]string{"Authorization": "Bearer " + h.key, "x-api-key": h.key,
		"Content-Type": "application/json", "TypeSafe-Danger-Zone-Images": "true", "Cookie": "c=d"})
	if resp.StatusCode != 200 || string(b) != jevReply || resp.Header.Get("x-typesafe-request-id") != "ts_1" || resp.Header.Get("request-id") == "" || resp.Header.Get("Set-Cookie") != "" {
		t.Fatalf("%d %s %v", resp.StatusCode, b, resp.Header)
	}
	if body != jevBody || got.URL.String() != "/v1/systemone?model=jev-1.16.0" || got.Header.Get("Authorization") != "Bearer ts-secret" ||
		got.Header.Get("TypeSafe-Danger-Zone-Images") != "true" || got.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("%s %v %s", got.URL, got.Header, body)
	}
	for k, v := range got.Header {
		if strings.Contains(strings.Join(v, ""), h.key) || k == "Cookie" || k == "X-Api-Key" {
			t.Errorf("TypeSafe got the header %s", k)
		}
	}
	row := h.lastRow()
	if h.lastBackend() != "jev" || row["model"] != "jev-1.16.0" || row["input_tokens"] != int64(120) || row["output_tokens"] != int64(12) || row["status"] != int64(200) {
		t.Fatalf("row %v", row)
	}
	if n := fake.Starts(h.link); n != 0 {
		t.Fatalf("%d claude runs", n)
	}
	if strings.Contains(h.plog.String(), "ts-secret") || strings.Contains(h.plog.String(), "charged twice") {
		t.Fatal("the process log has the key or the content")
	}
}

// FR-041.3, FR-041.7: the key file and the errors.
func TestFR041_3_7_JevErrors(t *testing.T) {
	status, hits := 429, 0
	h := jevHarness(t, func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Retry-After", "7")
		w.Header().Set("Location", "https://example.com/")
		w.WriteHeader(status)
		io.WriteString(w, `{"detail":"from TypeSafe"}`)
	}, nil)
	post := func(key string) (*http.Response, string) {
		resp, b := h.req("POST", "/v1/systemone", jevBody, map[string]string{"x-api-key": "", "Authorization": "Bearer " + key})
		return resp, string(b)
	}
	if resp, b := post(h.key); resp.StatusCode != 429 || b != `{"detail":"from TypeSafe"}` || resp.Header.Get("retry-after") != "7" {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	status = 401
	if resp, b := post(h.key); resp.StatusCode != 500 || !strings.Contains(b, "TypeSafe refused the key") {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	status = 307
	if resp, b := post(h.key); resp.StatusCode != 502 || !strings.Contains(b, "redirect") {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	n := hits
	if resp, _ := post("mt-wrong"); resp.StatusCode != 401 {
		t.Fatalf("wrong key %d", resp.StatusCode)
	}
	os.Chmod(h.cfg.JevKeyFile, 0o644)
	if resp, b := post(h.key); runtime.GOOS == "windows" {
		n = hits // no mode bits there, so the key works
	} else if resp.StatusCode != 500 || !strings.Contains(b, "chmod 600") {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	os.Remove(h.cfg.JevKeyFile)
	if resp, b := post(h.key); resp.StatusCode != 404 || !strings.Contains(b, "Save your TypeSafe key") {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	if hits != n {
		t.Fatal("a refused request reached TypeSafe")
	}
}

// FR-041.7, FR-014.6: the request limit of the key applies, and a server that does not answer gets HTTP 502.
func TestFR041_7_JevLimits(t *testing.T) {
	h := jevHarness(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, jevReply) }, func(c *config.Config) {
		c.Keys = map[string]config.KeyConfig{"test": {RequestsPerMinute: 2, PermissionMode: "dontAsk"}}
	})
	h.cfg.JevURL = "http://127.0.0.1:1"
	for i, want := range []int{502, 502, 429} {
		if resp, b := h.req("POST", "/v1/systemone", jevBody, map[string]string{"x-api-key": h.key}); resp.StatusCode != want {
			t.Fatalf("request %d: %d %s", i, resp.StatusCode, b)
		}
	}
}

// FR-041.7, FR-009.8, FR-023.2: ps shows a Jev request, and kill and revoke end it.
func TestFR041_7_KillAndRevoke(t *testing.T) {
	h := jevHarness(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body) // the server sees the end of the connection only after the body
		<-r.Context().Done()
	}, nil)
	sock := h.shortSocket()
	start := func() chan [2]string {
		done := make(chan [2]string, 1)
		go func() {
			resp, b := h.req("POST", "/v1/systemone", jevBody, nil)
			done <- [2]string{resp.Status, string(b)}
		}()
		waitFor(t, "the request in ps", func() bool { return len(h.ctl(sock, ControlRequest{Cmd: "ps"}).Requests) == 1 })
		return done
	}
	a := start()
	if r := h.ctl(sock, ControlRequest{Cmd: "ps"}).Requests[0]; r.Model != "jev" || r.State != "running" {
		t.Fatalf("%+v", r)
	}
	h.ctl(sock, ControlRequest{Cmd: "kill", All: true})
	if got := <-a; !strings.HasPrefix(got[0], "500") || !strings.Contains(got[1], "modeltap kill") {
		t.Fatalf("kill: %q", got)
	}
	b := start()
	h.ctl(sock, ControlRequest{Cmd: "revoke", Key: "test"})
	if got := <-b; !strings.HasPrefix(got[0], "401") {
		t.Fatalf("revoke: %q", got)
	}
}

// FR-041.7: many Jev requests at the same time wait for a place, and the parallel limit of the key applies.
func TestFR041_7_JevPlaces(t *testing.T) {
	var now, most atomic.Int32
	h := jevHarness(t, func(w http.ResponseWriter, r *http.Request) {
		if n := now.Add(1); n > most.Load() {
			most.Store(n)
		}
		time.Sleep(20 * time.Millisecond)
		now.Add(-1)
		io.WriteString(w, jevReply)
	}, func(c *config.Config) {
		c.Keys = map[string]config.KeyConfig{"test": {MaxParallel: 2, PermissionMode: "dontAsk"}}
	})
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			if resp, b := h.req("POST", "/v1/systemone", jevBody, map[string]string{"x-api-key": h.key}); resp.StatusCode != 200 {
				t.Errorf("%d %s", resp.StatusCode, b)
			}
		})
	}
	wg.Wait()
	if most.Load() != 2 {
		t.Fatalf("%d requests at the same time", most.Load())
	}
}

// FR-041.7: a request whose client is gone leaves the queue and does not go to TypeSafe, because each request costs money.
// A body that is too large for the memory limit of all Jev requests gets HTTP 429 while others wait.
func TestFR041_7_JevClientGone(t *testing.T) {
	var calls atomic.Int32
	let := make(chan struct{})
	h := jevHarness(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		<-let
		io.WriteString(w, jevReply)
	}, func(c *config.Config) {
		c.Keys = map[string]config.KeyConfig{"test": {MaxParallel: 1, PermissionMode: "dontAsk"}}
	})
	send := func() net.Conn {
		conn, err := net.Dial("tcp", strings.TrimPrefix(h.base, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(conn, "POST /v1/systemone HTTP/1.1\r\nHost: %s\r\nx-api-key: %s\r\nContent-Length: %d\r\n\r\n%s", strings.TrimPrefix(h.base, "http://"), h.key, len(jevBody), jevBody)
		return conn
	}
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for range 500 {
			if ok() {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal(what)
	}
	first := send()
	defer first.Close()
	waitFor("the first request did not start", func() bool { return calls.Load() == 1 })
	second := send()
	waitFor("the second request does not wait", func() bool { return h.srv.jevQueue.Stats().Waiting == 1 })
	second.Close()
	waitFor("the request without a client still waits", func() bool { return h.srv.jevQueue.Stats().Waiting == 0 })

	h.srv.jevHeld.Add(maxJevHeld)
	if resp, b := h.req("POST", "/v1/systemone", jevBody, map[string]string{"x-api-key": h.key}); resp.StatusCode != 429 || resp.Header.Get("retry-after") == "" {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	h.srv.jevHeld.Add(-maxJevHeld)
	close(let)
	waitFor("bytes stay in the count", func() bool { return h.srv.jevHeld.Load() == 0 })
	if calls.Load() != 1 {
		t.Fatalf("%d requests to TypeSafe", calls.Load())
	}
}
