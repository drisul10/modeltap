package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"modeltap/internal/config"
)

// serviceLog gets the output of the service on Linux and Windows.
const serviceLog = "service.log"

const unitName = "modeltap.service"

// These are variables so that tests can use a temporary folder and record systemctl calls.
var (
	unitDir   = func() string { return config.ExpandHome("~/.config/systemd/user") }
	systemctl = func(args ...string) ([]byte, error) {
		return exec.Command("systemctl", append([]string{"--user"}, args...)...).CombinedOutput()
	}
)

// hasSystemd reports whether systemd runs the services of this user. A container and some Linux
// systems have none.
func hasSystemd() bool {
	_, err := systemctl("show-environment")
	return err == nil
}

func unitPath() string { return filepath.Join(unitDir(), unitName) }

// unitText quotes a value of a unit file. systemd reads %, $, \, and " in it.
func unitText(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`, `$`, `$$`).Replace(s) + `"`
}

// unitEnv is unitText for an Environment line, in which $ has no meaning.
func unitEnv(s string) string { return strings.ReplaceAll(unitText(s), "$$", "$") }

// systemdUnitText is the unit file (FR-047.2). Restart starts modeltap again after a crash, and not
// after a clean stop.
func systemdUnitText(exe, cfgPath string, c *config.Config) string {
	log := strings.ReplaceAll(filepath.Join(c.LogDir(), serviceLog), "%", "%%")
	return fmt.Sprintf(`[Unit]
Description=modeltap

[Service]
ExecStart=%s --config %s serve
Environment=%s
Environment="LANG=C.UTF-8"
StandardOutput=append:%s
StandardError=append:%s
Restart=on-failure
RestartSec=5
TimeoutStopSec=%d

[Install]
WantedBy=default.target
`, unitText(exe), unitText(cfgPath), unitEnv("PATH="+servicePath(c)), log, log, int((c.Limits.ShutdownGrace.Duration + 15*time.Second).Seconds()))
}

// systemdUnit is the service on a Linux system with systemd.
type systemdUnit struct{}

func (systemdUnit) name() string  { return "the systemd user service " + unitPath() }
func (systemdUnit) after() string { return "systemd starts it again after a crash" }

func (systemdUnit) atLogin() bool { return true }

func (systemdUnit) installed() bool {
	_, err := os.Stat(unitPath())
	return err == nil
}

func systemctlDo(args ...string) error {
	if out, err := systemctl(args...); err != nil {
		return fmt.Errorf("systemctl --user %s failed: %v: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (systemdUnit) install(exe, cfgPath string, c *config.Config) error {
	if err := os.MkdirAll(unitDir(), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(unitPath(), []byte(systemdUnitText(exe, cfgPath, c)), 0o644); err != nil {
		return err
	}
	if err := systemctlDo("daemon-reload"); err != nil {
		return err
	}
	if err := systemctlDo("enable", unitName); err != nil {
		return err
	}
	return systemctlDo("restart", unitName)
}

func (systemdUnit) uninstall() error {
	systemctl("disable", "--now", unitName)
	if err := os.Remove(unitPath()); err != nil && !os.IsNotExist(err) {
		return err
	}
	systemctl("daemon-reload")
	return nil
}

func (systemdUnit) start() error   { return systemctlDo("start", unitName) }
func (systemdUnit) stop() error    { return systemctlDo("stop", unitName) }
func (systemdUnit) restart() error { return systemctlDo("restart", unitName) }
