package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"modeltap/internal/agy"
	"modeltap/internal/api"
	"modeltap/internal/backend"
	"modeltap/internal/codex"
	"modeltap/internal/config"
	"modeltap/internal/runner"
	"modeltap/internal/server"
	"modeltap/internal/signin"
	"modeltap/internal/sys"
)

// accounts makes the backends of the accounts on their first use (FR-040.2).
type accounts struct {
	c    *config.Config
	log  *slog.Logger
	mu   sync.Mutex
	made map[string]backend.Backend
}

func newAccounts(c *config.Config, log *slog.Logger) *accounts {
	return &accounts{c: c, log: log, made: map[string]backend.Backend{}}
}

// get returns the backend of an account.
func (x *accounts) get(name string) (backend.Backend, *api.Error) {
	acc, ok := x.c.FindAccount(name) // each time, so that a removed folder ends the account
	if !ok {
		return nil, api.Errorf(404, api.NotFound, "model: there is no account %s", name)
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	if b, ok := x.made[name]; ok {
		return b, nil
	}
	b, err := x.make(acc)
	if err != nil {
		x.log.Error("could not set up the account", "account", name, "error", err.Error())
		return nil, &api.Error{Status: 500, Type: api.APIError, Message: fmt.Sprintf("the account %s could not be set up: %s", name, err)}
	}
	x.made[name] = b
	return b, nil
}

func (x *accounts) make(acc config.Account) (backend.Backend, error) {
	if acc.Provider == config.BackendClaude {
		return backend.NewClaudeAccount(acc.Name, x.runner(acc), acc.Dir, x.log), nil
	}
	if acc.Provider == config.BackendCodex {
		return x.makeCodex(acc)
	}
	if !sys.IsExecutable(x.c.Agy()) {
		return nil, fmt.Errorf("agy_path %s is not an executable file", x.c.Agy())
	}
	home := filepath.Join(x.c.Data(), "accounts", acc.Name)
	if err := signin.LinkAgy(home, acc.Dir); err != nil {
		return nil, err
	}
	exe, err := hookPath()
	if err != nil {
		return nil, err
	}
	cfg := agyConfig(x.c, home, exe, x.log)
	cfg.Account = acc.Name
	ag := agy.New(cfg)
	if v, err := agyVersion(x.c.Agy(), home); err == nil {
		ag.SetVersion(v)
	} else {
		x.log.Warn("could not read the agy version", "account", acc.Name, "error", err.Error())
	}
	return ag, nil
}

// makeCodex makes the backend of a codex account: its own home, with a link to the sign-in (FR-040.7).
func (x *accounts) makeCodex(acc config.Account) (backend.Backend, error) {
	if !sys.IsExecutable(x.c.Codex()) {
		return nil, fmt.Errorf("codex_path %s is not an executable file", x.c.Codex())
	}
	home := filepath.Join(x.c.Data(), "accounts", acc.Name)
	if err := signin.LinkCodex(home, acc.Dir); err != nil {
		return nil, err
	}
	cfg := codexConfig(x.c, home, x.log)
	cfg.Account = acc.Name
	cx := codex.New(cfg)
	if v, err := codexVersion(x.c.Codex()); err == nil {
		cx.SetVersion(v)
	} else {
		x.log.Warn("could not read the codex version", "account", acc.Name, "error", err.Error())
	}
	return cx, nil
}

// codexConfig is the config of a codex backend with the home folder.
func codexConfig(c *config.Config, home string, log *slog.Logger) codex.Config {
	return codex.Config{Path: c.Codex(), Home: home, Driver: c.CodexDriver, EnvAllowlist: c.EnvAllowlist, RunsDir: c.RunsDir(),
		CancelGrace: c.Limits.CancelGrace.Duration, MaxLineBytes: int(c.Limits.MaxLineBytes), Version: server.Version,
		CanaryFile: filepath.Join(c.Data(), "canary.json"), Log: log}
}

// runner starts claude with the config folder of the account.
func (x *accounts) runner(acc config.Account) *runner.Runner {
	return runner.New(runner.Config{ClaudePath: x.c.Claude(), ProfileDir: acc.Dir, EnvAllowlist: x.c.EnvAllowlist, RunsDir: x.c.RunsDir(),
		CancelGrace: x.c.Limits.CancelGrace.Duration, MaxLineBytes: int(x.c.Limits.MaxLineBytes), Log: x.log})
}

// drain waits for the conversation deletions of the agy accounts (FR-028.6).
func (x *accounts) drain(d time.Duration) {
	x.mu.Lock()
	defer x.mu.Unlock()
	for _, b := range x.made {
		if ag, ok := b.(*agy.Agy); ok {
			ag.Drain(d)
		}
	}
}

// signIn checks the sign-in of an account without a model request (FR-040.5).
func (x *accounts) signIn(acc config.Account) (string, error) {
	if acc.Provider == config.BackendClaude {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, x.c.Claude(), "auth", "status")
		cmd.Env = x.runner(acc).Env(runner.Spec{})
		cmd.Dir = acc.Dir
		out, err := cmd.Output() // exit code 1 when signed out, with the same JSON
		var st struct {
			LoggedIn *bool `json:"loggedIn"`
		}
		if json.Unmarshal(bytes.TrimSpace(out), &st) != nil || st.LoggedIn == nil {
			return "", fmt.Errorf("claude auth status printed no sign-in state: %v", err)
		}
		if !*st.LoggedIn {
			return "", fmt.Errorf("not signed in. Sign in with `CLAUDE_CONFIG_DIR=%s claude auth login`", acc.Dir)
		}
		return "signed in", nil
	}
	b, e := x.get(acc.Name)
	if e != nil {
		return "", e
	}
	var s string
	if cx, ok := b.(*codex.Codex); ok {
		s, e = cx.SignIn(context.Background())
	} else {
		s, e = b.(*agy.Agy).Quota(context.Background())
	}
	if e != nil {
		return "", e
	}
	return s, nil
}

// agyConfig is the config of an agy backend with the home folder.
func agyConfig(c *config.Config, home, hook string, log *slog.Logger) agy.Config {
	return agy.Config{Path: c.Agy(), Home: home, Shared: c.AgySignIn == config.SignInShared && home == c.AgyHomeDir(), EnvAllowlist: c.EnvAllowlist, RunsDir: agyRunsDir(c), HookCommand: hook,
		CancelGrace: c.Limits.CancelGrace.Duration, MaxLineBytes: int(c.Limits.MaxLineBytes),
		CanaryFile: filepath.Join(c.Data(), "canary.json"), Log: log}
}

// hookPath is the path of the modeltap executable, which agy runs as its tool hook.
func hookPath() (string, error) {
	exe, err := executable()
	if err != nil {
		return "", fmt.Errorf("the path of the modeltap executable, which agy runs as its tool hook: %w", err)
	}
	return exe, nil
}

// accountChecks prints one line per account. An account that is not signed in is no fault of the
// setup, so it does not fail the doctor (FR-040.5).
func (d *doctorRun) accountChecks(c *config.Config) {
	list := c.Accounts()
	x := newAccounts(c, discardLog())
	msgs, errs := make([]string, len(list)), make([]error, len(list))
	var wg sync.WaitGroup
	for i, acc := range list {
		wg.Add(1)
		go func() {
			defer wg.Done()
			msgs[i], errs[i] = x.signIn(acc)
		}()
	}
	wg.Wait()
	for i, acc := range list {
		if errs[i] != nil {
			d.skip(acc.Name, errs[i].Error())
			continue
		}
		d.ok(acc.Name, msgs[i])
	}
}

// jevCheck checks the key file of Jev as a request does (FR-041.3). It sends no request.
func (d *doctorRun) jevCheck(c *config.Config) {
	_, e := c.JevKey()
	switch {
	case e == nil:
		d.ok("jev", "TypeSafe key in "+c.JevKeyFile)
	case e.Status == 404:
		d.skip("jev", "no TypeSafe key in "+c.JevKeyFile)
	default:
		d.fail("jev", e.Message)
	}
}
