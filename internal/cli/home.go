package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"modeltap/internal/config"
	"modeltap/internal/keys"
	"modeltap/internal/server"
	"modeltap/internal/sys"
)

// home is `modeltap` without a command (FR-046): the setup on a new computer, and after that the start of
// the service and a short state.
func (a *app) home() int {
	if _, err := os.Stat(a.configPath); os.IsNotExist(err) {
		return a.setup(nil)
	}
	c, err := a.load()
	if err != nil {
		return a.fail(err)
	}
	if c.Profile == "" {
		return a.setup(nil)
	}
	if err := a.ensureService(&c); err != nil {
		return a.fail(err)
	}
	db, ks, err := openKeys(&c)
	if err != nil {
		return a.fail(err)
	}
	defer db.Close()
	list, err := ks.List(false)
	if err != nil {
		return a.fail(err)
	}
	a.say("modeltap runs on http://%s", c.Listen)
	a.say("Sign-ins: %s", or(strings.Join(signIns(&c), ", "), "none"))
	a.say("Projects: %d (`modeltap projects` lists them)", len(list))
	if err := a.thisProject(&c, ks); err != nil {
		return a.fail(err)
	}
	return 0
}

// ensureService starts a stopped service. After an update of the program it also replaces the running
// version, when no request runs (FR-046.2, FR-046.3).
func (a *app) ensureService(c *config.Config) error {
	v := health(c)
	if v == server.Version {
		return nil
	}
	if v != "" {
		if rep, err := a.call(c, server.ControlRequest{Cmd: "status"}); err == nil && rep.Status.Active+rep.Status.Queued > 0 {
			a.say("Version %s still runs, because it works on %d requests. Run `modeltap` again later to start version %s.", v, rep.Status.Active+rep.Status.Queued, server.Version)
			return nil
		}
	}
	// An install also corrects the path of the program, for example after a change from npm to Homebrew.
	if _, err := a.installService(c); err != nil {
		return err
	}
	if err := waitUp(c, nil); err != nil {
		return err
	}
	if v == "" {
		a.say("Started the service.")
	} else {
		a.say("Updated the service from version %s to %s.", v, server.Version)
	}
	return nil
}

// signIns lists the providers and the accounts, and marks the ones that need a sign-in. It sends no model
// request.
func signIns(c *config.Config) []string {
	type entry struct {
		name, provider string
		at             place
	}
	var list []entry
	for _, p := range c.Providers() {
		list = append(list, entry{p, p, runPlace(c, p)})
	}
	for _, acc := range c.Accounts() {
		list = append(list, entry{acc.Name, acc.Provider, accountPlace(acc.Provider, acc.Dir)})
	}
	out := make([]string, len(list))
	var wg sync.WaitGroup
	for i, e := range list {
		wg.Add(1)
		go func() {
			defer wg.Done()
			path := toolPath(c, e.provider)
			switch {
			case !sys.IsExecutable(path):
				out[i] = e.name + " (" + tilde(path) + " is missing, run `modeltap setup`)"
			case !signedIn(e.provider, path, e.at):
				out[i] = e.name + " (not signed in)"
			default:
				out[i] = e.name
			}
		}()
	}
	wg.Wait()
	slices.SortStableFunc(out, func(x, y string) int { return strings.Compare(providerOrder(x), providerOrder(y)) })
	return out
}

// providerOrder puts each account behind its provider.
func providerOrder(name string) string {
	p := config.ProviderOf(strings.Fields(name)[0])
	return fmt.Sprint(slices.Index(config.Backends, p))
}

func toolPath(c *config.Config, provider string) string {
	switch provider {
	case config.BackendClaude:
		return c.Claude()
	case config.BackendCodex:
		return c.Codex()
	case config.BackendAgy:
		return c.Agy()
	}
	return c.OpenCode()
}

// thisProject shows the project of the working folder, or offers to connect it (FR-046.4).
func (a *app) thisProject(c *config.Config, ks *keys.Store) error {
	root := projectRoot(a.dir)
	if root == "" {
		return nil
	}
	p, err := openProject(ks, root)
	if err != nil { // for example a .env file that is a link
		a.say("This folder cannot be connected: %v.", err)
		return nil
	}
	if p.key != "" {
		return a.connectOpen(c, ks, p, "", "", false)
	}
	if !a.tty {
		a.say("%s has no key. Run `modeltap connect` in it to connect it.", tilde(root))
		return nil
	}
	a.say("")
	ok, err := a.yes(fmt.Sprintf("Connect the project %s?", tilde(root)), true)
	if err != nil || !ok {
		return nil // the state is already on the screen
	}
	return a.connectAsk(c, ks, p)
}

// connectAsk asks for the model of a project, and connects it.
func (a *app) connectAsk(c *config.Config, ks *keys.Store, p *project) error {
	if p.key != "" {
		return a.connectOpen(c, ks, p, "", "", false)
	}
	if err := notHome(p.folder); err != nil {
		return err
	}
	if p.git() == gitTracked {
		return errTracked
	}
	model := ""
	for model == "" {
		def := suggestedModel(c)
		s, err := a.ask(fmt.Sprintf("Model [%s], or ? for the list:", def))
		if err != nil {
			return err
		}
		if s == "?" {
			for _, m := range c.ActiveModels() {
				a.say("  %s", modelRef(m))
			}
			a.say("An effort level can follow, for example %s:low.", def)
			continue
		}
		s = or(s, def)
		if _, _, err := projectModel(c, s); err != nil {
			a.say("%v", err)
			continue
		}
		model = s
	}
	_, vars, _ := projectModel(c, model)
	if t := p.taken(vars); len(t) > 0 {
		ok, err := a.yes(fmt.Sprintf("%s already sets %s. Replace it? The old lines stay as comments.", tilde(filepath.Join(p.folder, ".env")), strings.Join(t, " and ")), false)
		if err != nil {
			return err
		}
		if !ok {
			a.say("Changed nothing in %s.", tilde(p.folder))
			return nil
		}
	}
	return a.connectOpen(c, ks, p, "", model, true)
}

// modelRef is the name of a listed model with its provider.
func modelRef(m config.Model) string {
	if strings.HasPrefix(m.ID, m.BackendName()+"/") {
		return m.ID
	}
	return m.BackendName() + "/" + m.ID
}
