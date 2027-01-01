package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"modeltap/internal/config"
	"modeltap/internal/fake"
	"modeltap/internal/server"
)

// fakeSystemd sends the unit file to a temporary folder and records systemctl calls.
func fakeSystemd(t *testing.T) (dir string, calls *[]string) {
	fake.NotOnWindows(t, "systemd")
	t.Helper()
	dir = t.TempDir()
	var c []string
	oldDir, oldCtl, oldExe, oldService := unitDir, systemctl, executable, newService
	unitDir = func() string { return dir }
	systemctl = func(args ...string) ([]byte, error) { c = append(c, strings.Join(args, " ")); return nil, nil }
	executable = func() (string, error) { return "/opt/my $tools/100%/modeltap", nil }
	newService = func(*app, *config.Config) service { return systemdUnit{} }
	t.Cleanup(func() { unitDir, systemctl, executable, newService = oldDir, oldCtl, oldExe, oldService })
	return dir, &c
}

// FR-047.2: WHERE systemd runs the services of the user, modeltap runs as a systemd user service that
// starts at login and after a crash.
func TestFR047_2_SystemdUserService(t *testing.T) {
	dir, calls := fakeSystemd(t)
	e := newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "")
	if code, _, errs := e.run("start"); code != 1 || !strings.Contains(errs, "modeltap install") {
		t.Fatalf("start without install: %d %s", code, errs)
	}
	code, out, errs := e.run("install")
	if code != 0 || !strings.Contains(out, "systemd starts it again after a crash") {
		t.Fatalf("install: %d %s %s", code, out, errs)
	}
	b, err := os.ReadFile(filepath.Join(dir, "modeltap.service"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`ExecStart="/opt/my $$tools/100%%/modeltap" --config "` + e.cfg + `" serve`,
		"Restart=on-failure\n",
		"WantedBy=default.target\n",
		"StandardError=append:" + filepath.Join(e.data, "logs", "service.log") + "\n",
		`Environment="PATH=` + filepath.Dir(e.link) + ":",
	} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("the unit misses %q:\n%s", want, b)
		}
	}
	if got := strings.Join(*calls, ","); got != "daemon-reload,enable modeltap.service,restart modeltap.service" {
		t.Fatalf("systemctl calls %q", got)
	}
	for _, c := range []string{"start", "stop", "restart"} {
		*calls = nil
		if code, _, errs := e.run(c); code != 0 || strings.Join(*calls, ",") != c+" modeltap.service" {
			t.Fatalf("%s: %d %s calls %q", c, code, errs, *calls)
		}
	}
	*calls = nil
	if code, out, errs := e.run("uninstall"); code != 0 || !strings.Contains(out, "Kept the config") {
		t.Fatalf("uninstall: %d %s", code, errs)
	}
	if _, err := os.Stat(filepath.Join(dir, "modeltap.service")); !os.IsNotExist(err) {
		t.Fatal("the unit file stayed")
	}
	if got := strings.Join(*calls, ","); got != "disable --now modeltap.service,daemon-reload" {
		t.Fatalf("systemctl calls %q", got)
	}
}

// useBackground makes modeltap run as a real background process: this test binary under the name modeltap.
func useBackground(t *testing.T, e env) (logins *[]string) {
	t.Helper()
	name := "modeltap"
	if runtime.GOOS == "windows" {
		name = "modeltap.exe"
	}
	self, _ := os.Executable()
	exe := filepath.Join(t.TempDir(), name)
	if err := os.Link(self, exe); err != nil {
		b, err := os.ReadFile(self)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(exe, b, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	var l []string
	oldExe, oldService, oldLogin := executable, newService, startAtLogin
	executable = func() (string, error) { return exe, nil }
	newService = func(a *app, c *config.Config) service { return background{a: a, c: c} }
	startAtLogin = func(name, exe string, args ...string) error {
		l = append(l, strings.Join(append([]string{name, exe}, args...), " "))
		return nil
	}
	t.Cleanup(func() {
		server.Call(filepath.Join(e.data, "modeltap.sock"), server.ControlRequest{Cmd: "stop"})
		if c, err := config.Load(e.cfg); err == nil {
			waitDown(&c)
		}
		executable, newService, startAtLogin = oldExe, oldService, oldLogin
	})
	return &l
}

// FR-047.3: without launchd and systemd, modeltap runs as a background process. install, stop, start,
// and restart work, and a second start changes nothing.
func TestFR047_3_BackgroundProcess(t *testing.T) {
	e := newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "")
	logins := useBackground(t, e)
	c, err := config.Load(e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	pid := func() int {
		rep, err := server.Call(c.SocketPath(), server.ControlRequest{Cmd: "status"})
		if err != nil {
			return 0
		}
		return rep.Status.PID
	}
	if code, _, errs := e.run("install"); code != 0 {
		t.Fatalf("install: %s", errs)
	}
	first := pid()
	if first == 0 || first == os.Getpid() || health(&c) == "" {
		t.Fatalf("no background process: pid %d", first)
	}
	if len(*logins) != 1 || !strings.HasSuffix((*logins)[0], "--config "+e.cfg+" start") {
		t.Fatalf("start at login %q", *logins)
	}
	if code, _, errs := e.run("start"); code != 0 || pid() != first {
		t.Fatalf("a second start: %d %s", code, errs)
	}
	if code, _, errs := e.run("restart"); code != 0 || pid() == first || pid() == 0 {
		t.Fatalf("restart: %d %s", code, errs)
	}
	if code, _, errs := e.run("stop"); code != 0 || pid() != 0 || health(&c) != "" {
		t.Fatalf("stop: %d %s", code, errs)
	}
	if code, _, errs := e.run("start"); code != 0 || pid() == 0 {
		t.Fatalf("start: %d %s", code, errs)
	}
	if code, _, errs := e.run("uninstall"); code != 0 || pid() != 0 {
		t.Fatalf("uninstall: %d %s", code, errs)
	}
}

// FR-047.5: a service that does not start gives the last line of its output.
func TestFR047_5_FailedStartNamesTheReason(t *testing.T) {
	e := newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "")
	useBackground(t, e)
	since, none := time.Now(), filepath.Join(t.TempDir(), "none")
	b, _ := os.ReadFile(e.cfg)
	os.WriteFile(e.cfg, []byte(strings.Replace(string(b), "claude_path", fmt.Sprintf("codex_home = %q\nclaude_path", none), 1)), 0o600)
	code, _, errs := e.run("start")
	if code != 1 || !strings.Contains(errs, "none does not exist") {
		t.Fatalf("start: %d %s", code, errs)
	}
	if time.Since(since) > startWait/2 {
		t.Fatal("modeltap waited for a process that had ended")
	}
}
