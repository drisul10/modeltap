// Package contract runs the official Anthropic SDKs against modeltap with the fake claude.
// It is opt-in: `make test-sdk` sets MODELTAP_CONTRACT=1 after `make -C contract deps` installed the SDKs.
package contract

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"modeltap/internal/cli"
	"modeltap/internal/fake"
	"modeltap/internal/server"
	"modeltap/internal/store"
)

func TestMain(m *testing.M) {
	fake.MainIfFake()
	server.LimitHold = time.Second // the suites wait for the end of each pause
	os.Exit(m.Run())
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// scenario picks each fixture by the "case:" text of the prompt.
func scenario() fake.Scenario {
	past := time.Now().Add(-time.Hour).Unix() // a plan-limit pause of 1 s, so the next suite is not paused
	planLimit := fake.Edit(fake.Fixture("synthetic_plan_limit"), "rate_limit_event", "", func(m map[string]any) {
		m["rate_limit_info"].(map[string]any)["resetsAt"] = past
	})
	return fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}, Match: map[string]fake.Run{
		"case:plain":      {Fixture: "plain"},
		"case:thinking":   {Fixture: "thinking_first"},
		"case:structured": {Fixture: "structured"},
		"case:tool":       {Fixture: "tool_direct_call"},
		"case:media":      {Fixture: "media"},
		"case:planlimit":  {Lines: planLimit},
	}}
}

// FR-001.3: the official Anthropic SDKs parse modeltap's responses without an error.
// NFR-006.1: 100% of the in-scope contract cases pass for each SDK.
func TestNFR006_1_SDKContractSuites(t *testing.T) {
	if os.Getenv("MODELTAP_CONTRACT") != "1" {
		t.Skip("set MODELTAP_CONTRACT=1 (make test-sdk) to run the SDK suites")
	}
	t.Parallel()
	sdks := suites(t)
	dir := t.TempDir()
	link := fake.Install(t, dir, scenario())
	data := fake.ShortDir(t)
	ln, _ := net.Listen("tcp4", "127.0.0.1:0")
	listen := ln.Addr().String()
	ln.Close()
	_, port, _ := net.SplitHostPort(listen)
	os.MkdirAll(filepath.Join(dir, "profile"), 0o700)
	cfg := filepath.Join(dir, "config.toml")
	os.WriteFile(cfg, []byte(fmt.Sprintf("profile = %q\nclaude_path = %q\nlisten = %q\ndata_dir = %q\nallowed_hosts = [\"host.docker.internal\"]\n",
		filepath.Join(dir, "profile"), link, listen, data)), 0o600)
	keys := map[string]string{}
	for _, s := range sdks {
		n := "contract-" + s.name
		var out, errb bytes.Buffer
		if cli.Run([]string{"--config", cfg, "keys", "create", n, "--env"}, &out, &errb) != 0 {
			t.Fatal(errb.String())
		}
		keys[n] = keyOf(t, out.String())
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	var sout, serr bytes.Buffer
	go func() { done <- cli.RunContext(ctx, []string{"--config", cfg, "serve"}, &sout, &serr) }()
	t.Cleanup(func() { cancel(); <-done })
	sock := filepath.Join(data, "modeltap.sock")
	waitFor(t, "modeltap", func() bool { _, err := server.Call(sock, server.ControlRequest{Cmd: "status"}); return err == nil })

	for _, s := range sdks {
		t.Run(s.name, func(t *testing.T) {
			n := "contract-" + s.name
			// The plan-limit case pauses new runs for 1 s. Wait until the pause ends, also after a failure.
			defer waitFor(t, "the end of the pause", func() bool {
				rep, err := server.Call(sock, server.ControlRequest{Cmd: "status"})
				return err == nil && rep.Status.Block == nil
			})
			runSuite(t, s, port, data, n, keys[n], "claude-haiku-5-5", "OK")
		})
	}
	if n := fake.Starts(link); n != 8*len(sdks) {
		t.Fatalf("%d runs started, want 8 per suite", n)
	}
	resp, err := http.Get("http://" + listen + "/healthz")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("healthz after the suites: %v", err)
	}
}

func loggedRequests(t *testing.T, data, key string) int {
	t.Helper()
	db, err := store.Open(filepath.Join(data, "modeltap.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	time.Sleep(200 * time.Millisecond) // the row is written after the response
	db.QueryRow(`SELECT COUNT(*) FROM requests WHERE key_name = ?`, key).Scan(&n)
	return n
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
