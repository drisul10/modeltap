package cli

import (
	"encoding/json"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"

	"modeltap/internal/config"
	"modeltap/internal/fake"
	"modeltap/internal/server"
)

// oldService is a service that runs an older version until its install.
type oldService struct {
	service
	end func()
	c   *config.Config
	t   *testing.T
}

func (o oldService) install(string, string, *config.Config) error {
	o.end()
	answer(o.t, o.c, server.Version, 0)
	return nil
}

// onPort is a program on the port of modeltap that says that it is modeltap.
func onPort(t *testing.T, listen, version string) (stop func()) {
	t.Helper()
	ln, err := net.Listen("tcp4", listen)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{"version": version})
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return func() { srv.Close() }
}

// answer is a modeltap with a version and running requests, on the port and on the control socket.
func answer(t *testing.T, c *config.Config, version string, active int) (stop func()) {
	t.Helper()
	end := onPort(t, c.Listen, version)
	os.Remove(c.SocketPath())
	ln, err := net.Listen("unix", c.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			var req server.ControlRequest
			json.NewDecoder(conn).Decode(&req)
			json.NewEncoder(conn).Encode(server.ControlReply{Status: &server.Status{Version: version, Listen: c.Listen, Active: active}})
			conn.Close()
		}
	}()
	return func() { end(); ln.Close() }
}

// FR-046.3: after an update of the program, `modeltap` replaces the running version. It waits while a
// request runs.
func TestFR046_3_UpdatesTheService(t *testing.T) {
	e := newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "")
	c, err := config.Load(e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	stop := answer(t, &c, "0.0.1", 2)
	old := newService
	newService = func(*app, *config.Config) service { return oldService{end: func() { stop() }, c: &c, t: t} }
	t.Cleanup(func() { newService = old })

	code, out, errs := e.run()
	if code != 0 || !strings.Contains(out, "Version 0.0.1 still runs, because it works on 2 requests") || health(&c) != "0.0.1" {
		t.Fatalf("with a request: %d %s %s", code, out, errs)
	}
	stop()
	stop = answer(t, &c, "0.0.1", 0)
	code, out, errs = e.run()
	if code != 0 || !strings.Contains(out, "Updated the service from version 0.0.1 to "+server.Version) || health(&c) != server.Version || !strings.Contains(out, "Sign-ins: claude") {
		t.Fatalf("without a request: %d %s %s", code, out, errs)
	}
}

// FR-046.2: another program on the port that says that it is modeltap is not modeltap.
func TestFR046_2_AnotherProgramOnThePort(t *testing.T) {
	e := newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "")
	useBackground(t, e)
	c, err := config.Load(e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	onPort(t, e.listen, server.Version)
	if v := health(&c); v != "" {
		t.Fatalf("health believes the other program: %q", v)
	}
	if code, out, errs := e.run(); code != 1 || strings.Contains(out, "modeltap runs on") {
		t.Fatalf("modeltap: %d %s %s", code, out, errs)
	}
}
