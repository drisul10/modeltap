package cli

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"modeltap/internal/config"
	"modeltap/internal/server"
	"modeltap/internal/sys"
)

// service runs modeltap in the background (FR-017, FR-047).
type service interface {
	name() string  // for messages
	after() string // what happens after a crash, for messages
	atLogin() bool // the system starts it at login
	installed() bool
	install(exe, cfgPath string, c *config.Config) error // also starts it
	uninstall() error
	start() error
	stop() error
	restart() error
}

// newService picks the service of this system. Tests replace it.
var newService = func(a *app, c *config.Config) service {
	switch {
	case runtime.GOOS == "darwin":
		return launchAgent{}
	case runtime.GOOS == "linux" && hasSystemd():
		return systemdUnit{}
	}
	return background{a: a, c: c}
}

// executable is the path of this program for the service and for the tool hook of agy. A path through
// the PATH comes first, because Homebrew deletes the real folder of an old version at an upgrade.
var executable = func() (string, error) {
	p, err := os.Executable()
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", err
	}
	if q, err := exec.LookPath("modeltap"); err == nil && filepath.IsAbs(q) {
		if r, err := filepath.EvalSymlinks(q); err == nil && r == real {
			return q, nil
		}
	}
	return real, nil
}

// servicePath is the PATH of the service: the folders of the configured tools and of node, which a tool
// from npm needs, and the folders of the system.
func servicePath(c *config.Config) string {
	var dirs []string
	add := func(d string) {
		if filepath.IsAbs(d) && !slices.Contains(dirs, d) {
			dirs = append(dirs, d)
		}
	}
	for _, p := range []string{c.Claude(), c.Codex(), c.Agy(), c.OpenCode()} {
		if sys.IsExecutable(p) {
			add(filepath.Dir(p))
		}
	}
	if p, err := exec.LookPath("node"); err == nil {
		add(filepath.Dir(p))
	}
	if p, err := executable(); err == nil { // the service finds its own stable path there, see executable
		add(filepath.Dir(p))
	}
	if runtime.GOOS == "linux" {
		add("/home/linuxbrew/.linuxbrew/bin")
	}
	for _, d := range []string{"/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin"} {
		add(d)
	}
	return strings.Join(dirs, string(os.PathListSeparator))
}

// checkTools stops an install that cannot start the service (FR-017.6).
func checkTools(c *config.Config) error {
	if c.HasBackend(config.BackendClaude) && !sys.IsExecutable(c.Claude()) {
		return fmt.Errorf("claude_path %s is not an executable file. modeltap install stops", c.Claude())
	}
	return c.CheckRuntime()
}

// installService writes the service of this system and starts it.
func (a *app) installService(c *config.Config) (service, error) {
	if err := checkTools(c); err != nil {
		return nil, err
	}
	exe, err := executable()
	if err != nil {
		return nil, err
	}
	cfgPath, err := filepath.Abs(a.configPath)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(c.LogDir(), 0o700); err != nil {
		return nil, err
	}
	s := newService(a, c)
	return s, s.install(exe, cfgPath, c)
}

func (a *app) install(args []string) int {
	c, err := a.load()
	if err != nil {
		return a.fail(err)
	}
	s, err := a.installService(&c)
	if err != nil {
		return a.fail(err)
	}
	if s.atLogin() {
		fmt.Fprintf(a.stdout, "Installed %s and started it. modeltap starts at login, and %s.\n", s.name(), s.after())
	} else { // FR-047.3
		fmt.Fprintf(a.stdout, "Started %s. This system has no systemd, so type `modeltap` to start it again after a restart of the computer.\n", s.name())
	}
	fmt.Fprintf(a.stdout, "Service output: %s\n", c.LogDir())
	return 0
}

// uninstall removes the service, and keeps the config and the logs (FR-017.3).
func (a *app) uninstall(args []string) int {
	c, err := a.load()
	if err != nil { // a service without a config starts and fails again and again, so it must go
		a.say("The config does not load: %v", err)
		c = config.Default()
	}
	s := newService(a, &c)
	if err := s.uninstall(); err != nil {
		return a.fail(err)
	}
	fmt.Fprintf(a.stdout, "Removed %s. Kept the config %s and the data and logs in %s.\n", s.name(), a.configPath, c.Data())
	return 0
}

// serviceDo runs one command of an installed service.
func (a *app) serviceDo(done string, do func(service) error) int {
	c, err := a.load()
	if err != nil {
		return a.fail(err)
	}
	s := newService(a, &c)
	if !s.installed() {
		fmt.Fprintf(a.stderr, "modeltap: %s is not installed. Run `modeltap install`\n", s.name())
		return 1
	}
	if err := do(s); err != nil {
		return a.fail(err)
	}
	fmt.Fprintln(a.stdout, done)
	return 0
}

func (a *app) start(args []string) int {
	return a.serviceDo("Started modeltap.", service.start)
}

func (a *app) stop(args []string) int {
	return a.serviceDo("Stopped modeltap. It starts again at login or with `modeltap start`.", service.stop)
}

func (a *app) restart(args []string) int {
	return a.serviceDo("Restarted modeltap.", service.restart)
}

// health returns the version of the running modeltap, or "" when it does not answer. The version comes from
// the control socket, which only this user can open, because any program can listen on the port and say that
// it is modeltap.
func health(c *config.Config) string {
	rep, err := server.Call(c.SocketPath(), server.ControlRequest{Cmd: "status"})
	if err != nil || rep.Status == nil || rep.Status.Listen != c.Listen { // after a change of listen, before the restart
		return ""
	}
	cl := &http.Client{Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := cl.Get("http://" + c.Listen + "/healthz")
	if err != nil {
		return ""
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return ""
	}
	return rep.Status.Version
}

// startWait is the longest time that a started service has to answer. Tests make it shorter.
var startWait = 30 * time.Second

// waitUp waits until this version of the service answers, or until gone closes because its process ended. The error names
// the last line that the service wrote.
func waitUp(c *config.Config, gone <-chan struct{}) error {
	since, ended := time.Now(), false
	for time.Since(since) < startWait && !ended {
		if health(c) == server.Version {
			return nil
		}
		select {
		case <-gone:
			ended = true
		case <-time.After(100 * time.Millisecond):
		}
	}
	msg := fmt.Sprintf("modeltap did not start. Its output is in %s", c.LogDir())
	if l := lastServiceLine(c); l != "" {
		msg += ". The last line is: " + l
	}
	return fmt.Errorf("%s", msg)
}

func lastServiceLine(c *config.Config) string {
	for _, n := range []string{"launchd.err.log", serviceLog} {
		b, err := os.ReadFile(filepath.Join(c.LogDir(), n))
		if err != nil {
			continue
		}
		if s := strings.TrimSpace(string(b)); s != "" {
			return s[strings.LastIndexByte(s, '\n')+1:]
		}
	}
	return ""
}

// waitDown waits until no modeltap process holds the data folder.
func waitDown(c *config.Config) error {
	for i := 0; i < 300; i++ {
		if l, err := lockInstance(c.Data()); err == nil {
			return l.Close()
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("modeltap did not stop in 30 seconds")
}
