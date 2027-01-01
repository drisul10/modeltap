package cli

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"modeltap/internal/config"
)

// LaunchLabel is the label of the modeltap LaunchAgent.
const LaunchLabel = "local.modeltap"

// These are variables so that tests can use a temporary folder and record launchctl calls.
var (
	launchAgentsDir = func() string { return config.ExpandHome("~/Library/LaunchAgents") }
	launchctl       = func(args ...string) ([]byte, error) {
		return exec.Command("/bin/launchctl", args...).CombinedOutput()
	}
)

func plistPath() string { return filepath.Join(launchAgentsDir(), LaunchLabel+".plist") }

func domain() string        { return fmt.Sprintf("gui/%d", os.Getuid()) }
func serviceTarget() string { return domain() + "/" + LaunchLabel }

func xmlText(s string) string {
	var b bytes.Buffer
	xml.EscapeText(&b, []byte(s))
	return b.String()
}

// userTempDir is the temporary folder that macOS makes for this user only. The TMPDIR of the shell can be
// another folder, which other users can write.
func userTempDir() string {
	out, err := exec.Command("/usr/bin/getconf", "DARWIN_USER_TEMP_DIR").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// launchPlist is the LaunchAgent file (FR-017.1). KeepAlive restarts modeltap after a crash or a kill,
// and not after a clean stop (FR-017.2, NFR-007.1). Output goes to the data folder (FR-017.7).
func launchPlist(exe, configPath string, c *config.Config) string {
	var args strings.Builder
	for _, a := range []string{exe, "--config", configPath, "serve"} {
		fmt.Fprintf(&args, "\t\t<string>%s</string>\n", xmlText(a))
	}
	home, _ := os.UserHomeDir()
	// The login of a run may need the account variables, and launchd does not promise them.
	var extra strings.Builder
	for _, k := range []string{"USER", "LOGNAME", "SHELL", "TMPDIR"} {
		v := os.Getenv(k)
		if k == "TMPDIR" {
			v = userTempDir()
		}
		if v != "" {
			fmt.Fprintf(&extra, "\t\t<key>%s</key>\n\t\t<string>%s</string>\n", k, xmlText(v))
		}
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>%s</string>
	<key>ProgramArguments</key>
	<array>
%s	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<dict>
		<key>SuccessfulExit</key>
		<false/>
	</dict>
	<key>ThrottleInterval</key>
	<integer>5</integer>
	<key>WorkingDirectory</key>
	<string>%s</string>
	<key>StandardOutPath</key>
	<string>%s</string>
	<key>StandardErrorPath</key>
	<string>%s</string>
	<key>EnvironmentVariables</key>
	<dict>
		<key>HOME</key>
		<string>%s</string>
		<key>PATH</key>
		<string>%s</string>
		<key>LANG</key>
		<string>en_US.UTF-8</string>
%s	</dict>
</dict>
</plist>
`, LaunchLabel, args.String(), xmlText(c.Data()), xmlText(filepath.Join(c.LogDir(), "launchd.out.log")),
		xmlText(filepath.Join(c.LogDir(), "launchd.err.log")), xmlText(home), xmlText(servicePath(c)), extra.String())
}

// launchAgent is the service on macOS.
type launchAgent struct{}

func (launchAgent) name() string  { return "the LaunchAgent " + plistPath() }
func (launchAgent) after() string { return "launchd starts it again after a crash" }

func (launchAgent) atLogin() bool { return true }

func (launchAgent) installed() bool {
	_, err := os.Stat(plistPath())
	return err == nil
}

// install writes and loads the LaunchAgent (FR-017.1, FR-017.2, FR-017.7).
func (launchAgent) install(exe, cfgPath string, c *config.Config) error {
	if err := os.MkdirAll(launchAgentsDir(), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(plistPath(), []byte(launchPlist(exe, cfgPath, c)), 0o644); err != nil {
		return err
	}
	launchctl("bootout", serviceTarget())
	// bootout returns before the service is gone, and the service first ends its runs.
	for end := time.Now().Add(c.Limits.ShutdownGrace.Duration + 15*time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if _, err := launchctl("print", serviceTarget()); err != nil {
			break
		}
	}
	err := launchctlDo("bootstrap", domain(), plistPath())
	if err != nil {
		time.Sleep(time.Second)
		err = launchctlDo("bootstrap", domain(), plistPath())
	}
	return err
}

func (launchAgent) uninstall() error {
	launchctl("bootout", serviceTarget())
	if err := os.Remove(plistPath()); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func launchctlDo(args ...string) error {
	if out, err := launchctl(args...); err != nil {
		return fmt.Errorf("launchctl %s failed: %v: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return nil
}

// start starts the service. A service that a stop or a logout unloaded is loaded again.
func (launchAgent) start() error {
	if _, err := launchctl("print", serviceTarget()); err != nil {
		if err := launchctlDo("bootstrap", domain(), plistPath()); err != nil {
			return err
		}
	}
	return launchctlDo("kickstart", serviceTarget())
}

// stop ends the service with SIGTERM. modeltap exits 0, so KeepAlive does not start it again.
func (launchAgent) stop() error { return launchctlDo("kill", "SIGTERM", serviceTarget()) }

func (launchAgent) restart() error { return launchctlDo("kickstart", "-k", serviceTarget()) }
