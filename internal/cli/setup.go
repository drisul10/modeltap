package cli

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"modeltap/internal/config"
	"modeltap/internal/server"
	"modeltap/internal/sys"
)

// setup finds the tools, asks what to use, writes the config, starts the service, adds accounts, and
// connects a project (FR-042). With a text it only does what the text asks for (FR-043).
func (a *app) setup(args []string) int {
	if !a.tty {
		fmt.Fprintln(a.stderr, "modeltap: the setup asks questions. Run `modeltap` in a terminal window")
		return 1
	}
	if err := a.runSetup(strings.TrimSpace(strings.Join(args, " "))); err != nil {
		return a.fail(err)
	}
	return 0
}

// setup is one run of the setup. text is the config file, which the setup writes before it starts the
// service.
type setup struct {
	a       *app
	c       config.Config
	text    string
	first   bool
	changed bool
	base    string // text of the file when the setup read it
	set     map[string]string
	folders map[string]string
	tools   map[string]tool
}

func (a *app) runSetup(text string) error {
	s := &setup{a: a}
	if err := s.load(); err != nil {
		return err
	}
	a.say("Looking for Claude Code, Codex, agy, and OpenCode.")
	s.tools = findTools()
	if s.first {
		if err := s.firstTools(); err != nil {
			return err
		}
	} else if text == "" {
		if err := s.moreTools(); err != nil {
			return err
		}
	}
	if err := s.start(); err != nil {
		return err
	}
	if text == "" {
		if names := s.accounts(); names != "" {
			a.say("Accounts: %s", names)
		}
	}
	if err := s.wishes(text); err != nil {
		return err
	}
	if text != "" {
		return nil
	}
	if err := s.project(); err != nil {
		return err
	}
	a.say("\nmodeltap runs on http://%s. Type `modeltap` to see its state, and `modeltap connect` in a project folder to connect it.", s.c.Listen)
	return nil
}

func (s *setup) load() error {
	b, err := os.ReadFile(s.a.configPath)
	switch {
	case os.IsNotExist(err):
		s.text = config.Template
	case err != nil:
		return err
	default:
		s.text = string(b)
	}
	s.base = string(b)
	if s.c, err = config.Parse([]byte(s.text)); err != nil {
		return err
	}
	s.first = s.c.Profile == ""
	return nil
}

// change changes config values. start writes them to the file.
func (s *setup) change(set, folders map[string]string) error {
	text, err := config.Set(s.text, set, folders)
	if err != nil {
		return err
	}
	c, err := config.Parse([]byte(text))
	if err != nil {
		return err
	}
	s.changed = s.changed || text != s.text
	s.text, s.c = text, c
	if s.set == nil {
		s.set, s.folders = map[string]string{}, map[string]string{}
	}
	maps.Copy(s.set, set)
	maps.Copy(s.folders, folders)
	return nil
}

// write saves the config. When the user changed the file while a question waited, the changes of the setup
// go into the new text.
func (s *setup) write() error {
	if b, err := os.ReadFile(s.a.configPath); err == nil && string(b) != s.base {
		text, err := config.Set(string(b), s.set, s.folders)
		if err != nil {
			return err
		}
		c, err := config.Parse([]byte(text))
		if err != nil {
			return fmt.Errorf("the config changed during the setup: %w", err)
		}
		s.text, s.c = text, c
	}
	if err := writeConfig(s.a.configPath, s.text); err != nil {
		return err
	}
	s.base = s.text
	return nil
}

var numbers = []string{"", "it", "both", "these three", "these four"}

// firstTools shows the tools of this computer and asks which ones to use (FR-042.1, FR-042.2).
func (s *setup) firstTools() error {
	a := s.a
	var states []string
	var usable []tool
	for _, n := range config.Backends {
		if t := s.tools[n]; t.path != "" {
			states = append(states, t.state())
			if t.problem == "" {
				usable = append(usable, t)
			}
		}
	}
	if len(states) > 0 {
		a.say("Found: %s", strings.Join(states, ", "))
	}
	if len(usable) == 0 {
		return errors.New("modeltap needs one of these tools: Claude Code (claude), Codex (codex), Antigravity CLI (agy), or OpenCode 2 (opencode). Install one, sign in, and run `modeltap` again")
	}
	all, err := a.yes(fmt.Sprintf("Use %s?", numbers[len(usable)]), true)
	if err != nil {
		return err
	}
	set := map[string]string{"profile": config.ProfileOff, "listen": freeListen(s.c.Listen)} // Claude Code replaces "off"
	if set["listen"] != s.c.Listen {
		a.say("Port %s is in use, so modeltap uses %s.", s.c.Port(), set["listen"][strings.LastIndexByte(set["listen"], ':')+1:])
	}
	if err := s.change(set, nil); err != nil {
		return err
	}
	for _, t := range usable {
		use := all
		if !all && len(usable) > 1 {
			if use, err = a.yes("Use "+t.name+"?", true); err != nil {
				return err
			}
		}
		if use {
			if err := s.add(t); err != nil {
				return err
			}
		}
	}
	if len(s.c.Providers()) == 0 {
		return errors.New("modeltap needs at least one tool with a sign-in. Run `modeltap` again to choose one")
	}
	return nil
}

// moreTools offers the tools that the config does not use yet, and a new sign-in for the others.
func (s *setup) moreTools() error {
	a := s.a
	a.say("In use: %s", strings.Join(s.c.Providers(), ", "))
	for _, n := range config.Backends {
		t := s.tools[n]
		if t.path == "" || t.problem != "" {
			continue
		}
		if s.c.HasBackend(n) {
			if sys.IsExecutable(toolPath(&s.c, n)) && signedIn(n, toolPath(&s.c, n), runPlace(&s.c, n)) && s.sharedOK(n) {
				continue
			}
			if err := s.add(t); err != nil {
				return err
			}
			continue
		}
		ok, err := a.yes(fmt.Sprintf("Also found: %s. Use it?", t.state()), true)
		if err != nil {
			return err
		}
		if ok {
			if err := s.add(t); err != nil {
				return err
			}
		}
	}
	return nil
}

// sharedOK reports whether agy can go on with the sign-in of the owner. A skill in the home folder of the
// owner stops that (FR-044.3).
func (s *setup) sharedOK(name string) bool {
	return name != config.BackendAgy || s.c.AgySignIn != config.SignInShared || !ownerSkills()
}

// add puts a tool into the config, and runs its sign-in when it has none (FR-042.4, FR-044).
func (s *setup) add(t tool) error {
	a := s.a
	leave := func(err error) error {
		if err != nil {
			a.say("%v", err)
		}
		a.say("modeltap leaves out %s. Run `modeltap setup` to add it later.", t.name)
		return nil
	}
	if !t.signedIn {
		ok, err := a.yes(t.name+" is not signed in. Sign in now?", true)
		if err != nil {
			return err
		}
		if !ok {
			return leave(nil)
		}
		if err := a.signIn(t.name, t.path, ownerPlace()); err != nil {
			return leave(err)
		}
	}
	set := map[string]string{}
	own, err := link(&s.c, t, set)
	if err != nil {
		return leave(err)
	}
	if own {
		text, err := config.Set(s.text, set, nil)
		if err != nil {
			return err
		}
		next, err := config.Parse([]byte(text))
		if err != nil {
			return err
		}
		ok, err := a.yes(fmt.Sprintf("modeltap cannot share the sign-in of %s on this computer. Sign in once more, for modeltap?", t.name), true)
		if err != nil {
			return err
		}
		if !ok {
			return leave(nil)
		}
		if err := a.signIn(t.name, t.path, runPlace(&next, t.name)); err != nil {
			return leave(err)
		}
	}
	return s.change(set, nil)
}

// start writes a changed config, and starts the service with it (FR-042.6).
func (s *setup) start() error {
	a := s.a
	if s.changed {
		if err := s.write(); err != nil {
			return err
		}
	}
	svc := newService(a, &s.c)
	running := health(&s.c) != ""
	if running && !s.first && !s.changed && svc.installed() {
		return nil
	}
	if running {
		if rep, err := a.call(&s.c, server.ControlRequest{Cmd: "status"}); err == nil && rep.Status.Active > 0 {
			ok, err := a.yes(fmt.Sprintf("The change needs a restart of the service, and %d requests are running. Restart now?", rep.Status.Active), false)
			if err != nil {
				return err
			}
			if !ok {
				a.say("Run `modeltap restart` later, so that the change works.")
				return nil
			}
		}
	}
	// An install and not only a restart, because the PATH of the service has the folders of the tools.
	if _, err := a.installService(&s.c); err != nil {
		return err
	}
	if err := waitUp(&s.c, nil); err != nil {
		return err
	}
	switch {
	case !s.first:
		a.say("The service runs with the new settings.")
	case svc.atLogin():
		a.say("The service runs, and it starts at login.")
	default:
		a.say("The service runs. Type `modeltap` to start it again after a restart of the computer.")
	}
	s.first, s.changed = false, false
	return nil
}

// accounts lists the accounts with their state.
func (s *setup) accounts() string {
	list := s.c.Accounts()
	out := make([]string, len(list))
	var wg sync.WaitGroup
	for i, acc := range list {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out[i] = tool{name: acc.Name, signedIn: s.hasSignIn(acc)}.state()
		}()
	}
	wg.Wait()
	return strings.Join(out, ", ")
}

func (s *setup) hasSignIn(acc config.Account) bool {
	path := s.path(acc.Provider)
	return path != "" && signedIn(acc.Provider, path, accountPlace(acc.Provider, acc.Dir))
}

// path is the program of a provider: the one of the config, or the one that the setup found.
func (s *setup) path(provider string) string {
	if p := toolPath(&s.c, provider); sys.IsExecutable(p) {
		return p
	}
	return s.tools[provider].path
}

// project offers to connect a first project (FR-042.7).
func (s *setup) project() error {
	a := s.a
	db, ks, err := openKeys(&s.c)
	if err != nil {
		return err
	}
	defer db.Close()
	root := projectRoot(a.dir)
	q := "Connect a project? Write its folder, or press Return for none:"
	if root != "" {
		q = fmt.Sprintf("Connect a project? Folder [%s], or n for none:", tilde(root))
	}
	for {
		f, err := a.ask(q)
		if err != nil {
			return err
		}
		if f == "" {
			f = root
		}
		switch strings.ToLower(f) {
		case "", "n", "no", "none":
			return nil
		}
		p, err := openProject(ks, f)
		if err != nil {
			a.say("%v", err)
			continue
		}
		if err := a.connectAsk(&s.c, ks, p); err != nil {
			if errors.Is(err, errStopped) {
				return err
			}
			a.say("%v", err)
		}
		return nil
	}
}

// freeListen returns the address when its port is free, or the next free port.
func freeListen(addr string) string {
	host, port, _ := net.SplitHostPort(addr)
	first, _ := strconv.Atoi(port)
	for p := first; p < first+50 && p < 65536; p++ {
		try := net.JoinHostPort(host, strconv.Itoa(p))
		if ln, err := net.Listen("tcp4", try); err == nil {
			ln.Close()
			return try
		}
	}
	return addr
}

// writeConfig replaces the config file in one step. A link to the file stays a link.
func writeConfig(path, text string) error {
	if r, err := filepath.EvalSymlinks(path); err == nil {
		path = r
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return replaceFile(path, text, 0o600)
}
