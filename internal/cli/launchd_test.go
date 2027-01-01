package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"modeltap/internal/config"
	"modeltap/internal/fake"
)

// fakeLaunchd sends LaunchAgent files to a temporary folder and records launchctl calls.
func fakeLaunchd(t *testing.T) (dir string, calls *[]string) {
	fake.NotOnWindows(t, "launchd")
	t.Helper()
	dir = t.TempDir()
	var c []string
	oldDir, oldCtl, oldExe, oldService := launchAgentsDir, launchctl, executable, newService
	newService = func(*app, *config.Config) service { return launchAgent{} }
	launchAgentsDir = func() string { return dir }
	loaded := false // a small model of launchd: bootstrap loads, bootout unloads, print fails when unloaded
	launchctl = func(args ...string) ([]byte, error) {
		c = append(c, strings.Join(args, " "))
		switch args[0] {
		case "bootstrap":
			loaded = true
		case "bootout", "print":
			if !loaded {
				return []byte("Could not find service"), fmt.Errorf("exit status 113")
			}
			if args[0] == "bootout" {
				loaded = false
			}
		}
		return nil, nil
	}
	executable = func() (string, error) { return "/usr/local/bin/modeltap", nil }
	t.Cleanup(func() { launchAgentsDir, launchctl, executable, newService = oldDir, oldCtl, oldExe, oldService })
	return dir, &c
}

// FR-017.1: install writes a LaunchAgent file in ~/Library/LaunchAgents and loads it.
// FR-017.2: the file sets KeepAlive, so that launchd starts modeltap again after a crash.
// FR-017.7: the file sends standard output and error output to log files in the data folder.
func TestFR017_1_InstallWritesAndLoadsLaunchAgent(t *testing.T) {
	dir, calls := fakeLaunchd(t)
	e := newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "")
	code, out, errs := e.run("install")
	if code != 0 {
		t.Fatalf("install: %d %s", code, errs)
	}
	p := filepath.Join(dir, "local.modeltap.plist")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	plist := string(b)
	for _, want := range []string{
		"<key>Label</key>\n\t<string>local.modeltap</string>",
		"<string>/usr/local/bin/modeltap</string>\n\t\t<string>--config</string>\n\t\t<string>" + e.cfg + "</string>\n\t\t<string>serve</string>",
		"<key>RunAtLoad</key>\n\t<true/>",
		"<key>KeepAlive</key>\n\t<dict>\n\t\t<key>SuccessfulExit</key>\n\t\t<false/>",
		"<key>StandardOutPath</key>\n\t<string>" + filepath.Join(e.data, "logs", "launchd.out.log") + "</string>",
		"<key>StandardErrorPath</key>\n\t<string>" + filepath.Join(e.data, "logs", "launchd.err.log") + "</string>",
		"<key>PATH</key>",
		"<key>USER</key>\n\t\t<string>" + os.Getenv("USER") + "</string>",
	} {
		if !strings.Contains(plist, want) {
			t.Fatalf("plist misses %q:\n%s", want, plist)
		}
	}
	uid := os.Getuid()
	wantCalls := []string{fmt.Sprintf("bootout gui/%d/local.modeltap", uid), fmt.Sprintf("print gui/%d/local.modeltap", uid), fmt.Sprintf("bootstrap gui/%d %s", uid, p)}
	if fmt.Sprint(*calls) != fmt.Sprint(wantCalls) || !strings.Contains(out, "Installed") {
		t.Fatalf("launchctl calls %q\n%s", *calls, out)
	}
	// A second install unloads the first, waits until launchd reports it gone, and loads again.
	*calls = nil
	if code, _, errs := e.run("install"); code != 0 {
		t.Fatalf("reinstall: %s", errs)
	}
	if want := []string{fmt.Sprintf("bootout gui/%d/local.modeltap", uid), fmt.Sprintf("print gui/%d/local.modeltap", uid), fmt.Sprintf("bootstrap gui/%d %s", uid, p)}; fmt.Sprint(*calls) != fmt.Sprint(want) {
		t.Fatalf("reinstall calls %q", *calls)
	}
	if st, _ := os.Stat(filepath.Join(e.data, "logs")); st == nil || !st.IsDir() {
		t.Fatal("no log folder")
	}
	if _, err := exec.LookPath("plutil"); err == nil {
		if out, err := exec.Command("plutil", "-lint", p).CombinedOutput(); err != nil {
			t.Fatalf("plutil: %s", out)
		}
	}
}

// FR-017.3: uninstall unloads and deletes the LaunchAgent file and keeps the config and the logs.
func TestFR017_3_UninstallKeepsConfigAndLogs(t *testing.T) {
	dir, calls := fakeLaunchd(t)
	e := newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "")
	e.run("install")
	os.WriteFile(filepath.Join(e.data, "logs", "modeltap.log"), []byte("x\n"), 0o600)
	*calls = nil
	if code, out, errs := e.run("uninstall"); code != 0 || !strings.Contains(out, "Kept the config") {
		t.Fatalf("uninstall: %d %s %s", code, out, errs)
	}
	if _, err := os.Stat(filepath.Join(dir, "local.modeltap.plist")); !os.IsNotExist(err) {
		t.Fatal("the LaunchAgent file stayed")
	}
	for _, f := range []string{e.cfg, filepath.Join(e.data, "logs", "modeltap.log")} {
		if _, err := os.Stat(f); err != nil {
			t.Fatalf("%s was removed", f)
		}
	}
	if len(*calls) != 1 || !strings.HasPrefix((*calls)[0], "bootout gui/") {
		t.Fatalf("launchctl calls %q", *calls)
	}
}

// FR-017.3: a service without its config starts and fails again and again, so uninstall works without one.
func TestFR017_3_UninstallWithoutConfig(t *testing.T) {
	dir, _ := fakeLaunchd(t)
	e := newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "")
	e.run("install")
	os.Remove(e.cfg)
	if code, out, errs := e.run("uninstall"); code != 0 {
		t.Fatalf("uninstall: %d %s %s", code, out, errs)
	}
	if _, err := os.Stat(filepath.Join(dir, "local.modeltap.plist")); !os.IsNotExist(err) {
		t.Fatal("the LaunchAgent file stayed")
	}
}

// FR-017.6: install stops and prints the path when the configured claude path is not an executable file.
func TestFR017_6_InstallChecksClaudePath(t *testing.T) {
	dir, calls := fakeLaunchd(t)
	e := newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "")
	b, _ := os.ReadFile(e.cfg)
	bad := filepath.Join(t.TempDir(), "claude")
	os.WriteFile(bad, []byte("not a program"), 0o644)
	os.WriteFile(e.cfg, []byte(strings.Replace(string(b), e.link, bad, 1)), 0o600)
	code, _, errs := e.run("install")
	if code != 1 || !strings.Contains(errs, bad) {
		t.Fatalf("install: %d %s", code, errs)
	}
	if _, err := os.Stat(filepath.Join(dir, "local.modeltap.plist")); !os.IsNotExist(err) || len(*calls) != 0 {
		t.Fatalf("install wrote a file or called launchctl: %q", *calls)
	}
}

// start, stop, and restart control the loaded service. Without an installed LaunchAgent they stop.
func TestStartStopRestartCommands(t *testing.T) {
	_, calls := fakeLaunchd(t)
	e := newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "")
	if code, _, errs := e.run("start"); code != 1 || !strings.Contains(errs, "modeltap install") {
		t.Fatalf("start without install: %d %s", code, errs)
	}
	e.run("install")
	*calls = nil
	target := fmt.Sprintf("gui/%d/local.modeltap", os.Getuid())
	for _, c := range []struct{ cmd, want string }{
		{"start", "print " + target + ",kickstart " + target},
		{"stop", "kill SIGTERM " + target},
		{"restart", "kickstart -k " + target},
	} {
		*calls = nil
		if code, _, errs := e.run(c.cmd); code != 0 || strings.Join(*calls, ",") != c.want {
			t.Fatalf("%s: %d %s calls %q", c.cmd, code, errs, *calls)
		}
	}
}
