package server

import (
	"encoding/json"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"modeltap/internal/config"
	"modeltap/internal/fake"
)

func errType(t *testing.T, b []byte) (string, string) {
	t.Helper()
	var e struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(b, &e); err != nil || e.Type != "error" || e.RequestID == "" {
		t.Fatalf("not an Anthropic error body: %s", b)
	}
	return e.Error.Type, e.Error.Message
}

var plain = fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}

// FR-009.1: a key in x-api-key or in Authorization: Bearer is accepted when it is active.
func TestFR009_1_KeyHeaders(t *testing.T) {
	h := newHarness(t, plain, nil)
	if resp, _ := h.req("GET", "/v1/models", "", nil); resp.StatusCode != 200 {
		t.Fatalf("x-api-key: %d", resp.StatusCode)
	}
	if resp, _ := h.req("GET", "/v1/models", "", map[string]string{"x-api-key": "", "Authorization": "Bearer " + h.key}); resp.StatusCode != 200 {
		t.Fatalf("bearer: %d", resp.StatusCode)
	}
}

// FR-009.5: no key, an unknown key, or a revoked key gives HTTP 401 and starts no run.
func TestFR009_5_MissingUnknownRevokedKey(t *testing.T) {
	h := newHarness(t, plain, nil)
	other, _ := h.ks.Create("other")
	h.ks.Revoke("other")
	for name, hdr := range map[string]map[string]string{
		"no key":      {"x-api-key": ""},
		"unknown key": {"x-api-key": "mt-unknown"},
		"revoked key": {"x-api-key": other},
		"bad bearer":  {"x-api-key": "", "Authorization": "Bearer nope"},
	} {
		resp, b := h.post(simpleBody, hdr)
		typ, _ := errType(t, b)
		if resp.StatusCode != 401 || typ != "authentication_error" || resp.Header.Get("x-should-retry") != "false" {
			t.Fatalf("%s: %d %s", name, resp.StatusCode, b)
		}
	}
	if h.starts() != 0 {
		t.Fatalf("%d runs started", h.starts())
	}
}

// FR-010.1: the server listens on 127.0.0.1 only.
func TestFR010_1_ListensOnLoopbackOnly(t *testing.T) {
	c := config.Default()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c.Listen = ln.Addr().String()
	ln.Close()
	l, err := Listen(&c)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if ip := l.Addr().(*net.TCPAddr).IP; !ip.Equal(net.IPv4(127, 0, 0, 1)) {
		t.Fatalf("listening on %v", ip)
	}
}

// NFR-004.1: lsof shows no listening socket of this process on a non-loopback address.
func TestNFR004_1_NoNonLoopbackListener(t *testing.T) {
	h := newHarness(t, plain, nil)
	_ = h
	out, err := exec.Command("lsof", "-nP", "-a", "-p", strconv.Itoa(pid()), "-iTCP", "-sTCP:LISTEN").Output()
	if err != nil && len(out) == 0 {
		t.Skipf("lsof not usable here: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if !strings.HasPrefix(lines[0], "COMMAND") {
		t.Skip("lsof not usable here: it does not know the options") // busybox
	}
	found := false
	for _, l := range lines[1:] {
		f := strings.Fields(l)
		addr := f[len(f)-2]
		if !strings.HasPrefix(addr, "127.0.0.1:") {
			t.Fatalf("non-loopback listener: %s", l)
		}
		if strings.HasSuffix(addr, ":"+h.cfg.Port()) {
			found = true
		}
	}
	if !found {
		t.Fatalf("modeltap socket not in lsof output:\n%s", out)
	}
}

// FR-010.2: no response has a CORS header.
func TestFR010_2_NoCORSHeaders(t *testing.T) {
	h := newHarness(t, plain, func(c *config.Config) { c.AllowedOrigins = []string{"http://localhost:3000"} })
	for _, r := range []struct{ method, path string }{{"GET", "/healthz"}, {"GET", "/v1/models"}, {"OPTIONS", "/v1/messages"}, {"GET", "/nope"}} {
		resp, _ := h.req(r.method, r.path, "", map[string]string{"Origin": "http://localhost:3000"})
		for k := range resp.Header {
			if strings.HasPrefix(strings.ToLower(k), "access-control-") {
				t.Fatalf("%s %s has %s", r.method, r.path, k)
			}
		}
	}
}

// FR-010.4: an Origin that is not on the allowlist gives HTTP 403. The allowlist is empty by default.
func TestFR010_4_OriginCheck(t *testing.T) {
	h := newHarness(t, plain, nil)
	resp, b := h.req("GET", "/v1/models", "", map[string]string{"Origin": "https://evil.example"})
	if typ, _ := errType(t, b); resp.StatusCode != 403 || typ != "permission_error" {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	resp, _ = h.post(simpleBody, map[string]string{"Origin": "null"})
	if resp.StatusCode != 403 || h.starts() != 0 {
		t.Fatalf("%d starts %d", resp.StatusCode, h.starts())
	}
	h2 := newHarness(t, plain, func(c *config.Config) { c.AllowedOrigins = []string{"http://localhost:3000"} })
	if resp, _ := h2.req("GET", "/v1/models", "", map[string]string{"Origin": "http://localhost:3000"}); resp.StatusCode != 200 {
		t.Fatalf("allowed origin: %d", resp.StatusCode)
	}
}

// FR-010.5: a Host other than 127.0.0.1:<port>, localhost:<port>, or an allowlisted host gives HTTP 403.
func TestFR010_5_HostCheck(t *testing.T) {
	h := newHarness(t, plain, nil)
	port := h.cfg.Port()
	for _, host := range []string{"127.0.0.1:" + port, "localhost:" + port} {
		if resp, _ := h.req("GET", "/v1/models", "", map[string]string{"Host": host}); resp.StatusCode != 200 {
			t.Fatalf("%s: %d", host, resp.StatusCode)
		}
	}
	for _, host := range []string{"evil.example:" + port, "127.0.0.1:1", "localhost", "host.docker.internal:" + port, "attacker.localhost:" + port} {
		resp, b := h.req("GET", "/v1/models", "", map[string]string{"Host": host})
		if typ, _ := errType(t, b); resp.StatusCode != 403 || typ != "permission_error" {
			t.Fatalf("%s: %d %s", host, resp.StatusCode, b)
		}
	}
}

// FR-010.6: with host.docker.internal on the Host allowlist, that Host header is accepted.
func TestFR010_6_DockerHostOptIn(t *testing.T) {
	h := newHarness(t, plain, func(c *config.Config) { c.AllowedHosts = []string{"host.docker.internal"} })
	if resp, _ := h.req("GET", "/v1/models", "", map[string]string{"Host": "host.docker.internal:" + h.cfg.Port()}); resp.StatusCode != 200 {
		t.Fatalf("%d", resp.StatusCode)
	}
}

// FR-012.2: 400, 401, 403, 404, and 413 responses have x-should-retry: false.
func TestFR012_2_NoRetryHeaderOn4xx(t *testing.T) {
	h := newHarness(t, plain, func(c *config.Config) { c.Limits.MaxBodyBytes = 2048 })
	cases := []struct {
		status int
		send   func() (int, string)
	}{
		{400, func() (int, string) {
			r, _ := h.post(`{"model":"claude-haiku-5-5"}`, nil)
			return r.StatusCode, r.Header.Get("x-should-retry")
		}},
		{401, func() (int, string) {
			r, _ := h.post(simpleBody, map[string]string{"x-api-key": "x"})
			return r.StatusCode, r.Header.Get("x-should-retry")
		}},
		{403, func() (int, string) {
			r, _ := h.post(simpleBody, map[string]string{"Origin": "https://x"})
			return r.StatusCode, r.Header.Get("x-should-retry")
		}},
		{404, func() (int, string) {
			r, _ := h.req("GET", "/v1/files", "", nil)
			return r.StatusCode, r.Header.Get("x-should-retry")
		}},
		{413, func() (int, string) {
			r, _ := h.post(`{"model":"claude-haiku-5-5","max_tokens":5,"messages":[{"role":"user","content":"`+strings.Repeat("a", 4096)+`"}]}`, nil)
			return r.StatusCode, r.Header.Get("x-should-retry")
		}},
	}
	for _, c := range cases {
		st, hdr := c.send()
		if st != c.status || hdr != "false" {
			t.Fatalf("want %d with x-should-retry false, got %d %q", c.status, st, hdr)
		}
	}
}

// FR-018.1: GET /healthz returns HTTP 200 with the state and the version only.
func TestFR018_1_Healthz(t *testing.T) {
	h := newHarness(t, plain, nil)
	resp, b := h.req("GET", "/healthz", "", map[string]string{"x-api-key": ""})
	var m map[string]any
	json.Unmarshal(b, &m)
	if resp.StatusCode != 200 || m["status"] != "ok" || m["version"] != Version || len(m) != 2 {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
}

// FR-021.1: an endpoint that modeltap does not serve gives HTTP 404 with the endpoint list.
func TestFR021_1_UnsupportedEndpoint(t *testing.T) {
	h := newHarness(t, plain, nil)
	for _, p := range []struct{ method, path string }{{"POST", "/v1/messages/count_tokens"}, {"POST", "/v1/chat/completions"}, {"GET", "/v1/messages"}} {
		resp, b := h.req(p.method, p.path, "{}", nil)
		typ, msg := errType(t, b)
		if resp.StatusCode != 404 || typ != "not_found_error" || !strings.Contains(msg, "POST /v1/messages") || !strings.Contains(msg, "GET /v1/models") {
			t.Fatalf("%s: %d %s", p.path, resp.StatusCode, b)
		}
	}
}
