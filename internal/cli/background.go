package cli

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	"modeltap/internal/config"
	"modeltap/internal/server"
	"modeltap/internal/sys"
)

// startAtLogin is a variable, so that a test does not change the login of the user.
var startAtLogin = sys.StartAtLogin

// background is the service on Windows, and on Linux without systemd: a process without a terminal
// (FR-047.3). Windows starts it at login. Nothing starts it again after a crash, but `modeltap` does.
type background struct {
	a *app
	c *config.Config
}

func (background) name() string    { return "the background process of modeltap" }
func (background) after() string   { return "after a crash, `modeltap` starts it again" }
func (background) atLogin() bool   { return runtime.GOOS == "windows" }
func (background) installed() bool { return true }

func (b background) install(exe, cfgPath string, c *config.Config) error {
	if err := startAtLogin("modeltap", exe, "--config", cfgPath, "start"); err != nil {
		return err
	}
	if err := b.stop(); err != nil && !errors.Is(err, errNotRunning) {
		return err
	}
	return b.run(exe, cfgPath)
}

func (b background) uninstall() error {
	if err := startAtLogin("modeltap", ""); err != nil {
		return err
	}
	if err := b.stop(); err != nil && !errors.Is(err, errNotRunning) {
		return err
	}
	return nil
}

func (b background) start() error {
	if health(b.c) != "" {
		return nil
	}
	exe, err := executable()
	if err != nil {
		return err
	}
	cfgPath, err := filepath.Abs(b.a.configPath)
	if err != nil {
		return err
	}
	return b.run(exe, cfgPath)
}

// run starts `modeltap serve` without a terminal and waits until it answers.
func (b background) run(exe, cfgPath string) error {
	if err := os.MkdirAll(b.c.LogDir(), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(b.c.LogDir(), serviceLog), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	cmd := exec.Command(exe, "--config", cfgPath, "serve")
	cmd.Dir = b.c.Data()
	cmd.Stdout, cmd.Stderr = f, f
	cmd, err = sys.StartDetached(cmd)
	if err != nil {
		return err
	}
	gone := make(chan struct{})
	go func() { cmd.Wait(); close(gone) }()
	return waitUp(b.c, gone)
}

var errNotRunning = errors.New("modeltap is not running")

// stop asks the process to end over the control socket, because Windows has no SIGTERM.
func (b background) stop() error {
	if _, err := server.Call(b.c.SocketPath(), server.ControlRequest{Cmd: "stop"}); err != nil {
		return errNotRunning
	}
	return waitDown(b.c)
}

func (b background) restart() error {
	if err := b.stop(); err != nil && !errors.Is(err, errNotRunning) {
		return err
	}
	return b.start()
}
