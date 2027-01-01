package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"modeltap/internal/agy"
	"modeltap/internal/backend"
	"modeltap/internal/config"
	"modeltap/internal/signin"
	"modeltap/internal/sys"
)

// tool is an AI command line tool on this computer (FR-042.1).
type tool struct {
	name     string // the provider name
	path     string // "" when modeltap did not find it
	signedIn bool
	problem  string // why modeltap cannot use the tool
}

func (t tool) state() string {
	switch {
	case t.problem != "":
		return t.name + " (" + t.problem + ")"
	case t.signedIn:
		return t.name + " (signed in)"
	}
	return t.name + " (not signed in)"
}

// findTools looks for the four tools and their sign-ins, without a model request.
func findTools() map[string]tool {
	out := map[string]tool{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, name := range config.Backends {
		wg.Add(1)
		go func() {
			defer wg.Done()
			t := tool{name: name, path: findTool(name)}
			if t.path != "" {
				if t.problem = tooOld(name, t.path); !config.Runs(name) {
					t.problem = "does not work with modeltap on Windows yet" // FR-047.7
				}
				t.signedIn = t.problem == "" && signedIn(name, t.path, ownerPlace())
			}
			mu.Lock()
			defer mu.Unlock()
			out[name] = t
		}()
	}
	wg.Wait()
	return out
}

// findTool returns the executable file of a tool: from the PATH, or from a folder in which the installers
// put it. The PATH of a login service is short, so the config needs the full path.
func findTool(name string) string {
	if p, err := exec.LookPath(name); err == nil && filepath.IsAbs(p) {
		if strings.Contains(p, "fnm_multishells") { // a link that fnm makes for one shell
			if d, err := filepath.EvalSymlinks(filepath.Dir(p)); err == nil {
				p = filepath.Join(d, filepath.Base(p))
			}
		}
		if p = nativeTool(name, p, runtime.GOOS); sys.IsExecutable(p) {
			return p
		}
	}
	for _, d := range toolDirs(name) {
		for _, ext := range []string{"", ".exe", ".cmd"} {
			if ext != "" && runtime.GOOS != "windows" {
				break
			}
			p := filepath.Join(d, name+ext)
			if _, err := os.Stat(p); err != nil {
				continue
			}
			if p = nativeTool(name, p, runtime.GOOS); sys.IsExecutable(p) {
				return p
			}
		}
	}
	return ""
}

// toolDirs are the folders of the installers of the tools, of Homebrew, and of npm. A variable, so that a
// test does not find the tools of the user.
var toolDirs = func(name string) []string {
	home, _ := os.UserHomeDir()
	dirs := []string{filepath.Join(home, ".local", "bin"), filepath.Join(home, "."+name, "bin"), filepath.Join(home, "."+name, "local"),
		filepath.Join(home, "bin"), filepath.Join(home, ".npm-global", "bin"), filepath.Join(home, ".bun", "bin")}
	if runtime.GOOS == "windows" {
		return append(dirs, filepath.Join(os.Getenv("APPDATA"), "npm"), filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs", name))
	}
	return append(dirs, "/opt/homebrew/bin", "/usr/local/bin", "/home/linuxbrew/.linuxbrew/bin")
}

// npmTools are the places of the program file under the npm folder, from which the .cmd file of npm starts it.
var npmTools = map[string][]string{
	"claude": {"@anthropic-ai/claude-code/bin/claude.exe"},
	"codex": {"@openai/codex/node_modules/@openai/codex-win32-*/vendor/*/bin/codex.exe", "@openai/codex-win32-*/vendor/*/bin/codex.exe",
		"@openai/codex/vendor/*/codex/codex.exe"},
	"opencode": {"opencode-ai/bin/opencode.exe"},
}

// nativeTool returns the program file of a tool. On Windows, npm makes a .cmd file, and modeltap does not
// start one, because cmd.exe can run parts of an argument as a command (FR-047.6).
func nativeTool(name, path, goos string) string {
	if goos != "windows" || strings.EqualFold(filepath.Ext(path), ".exe") {
		return path
	}
	for _, pattern := range npmTools[name] {
		if m, _ := filepath.Glob(filepath.Join(filepath.Dir(path), "node_modules", filepath.FromSlash(pattern))); len(m) > 0 {
			return m[0]
		}
	}
	return path
}

// tooOld checks the version of a tool that has an older line without the commands that modeltap uses.
func tooOld(name, path string) string {
	if name != config.BackendOpenCode {
		return ""
	}
	home, _ := os.UserHomeDir()
	v, err := openCodeVersion(path, home)
	if err != nil {
		return "does not start"
	}
	major, _, _ := strings.Cut(v, ".")
	if n, _ := strconv.Atoi(major); n < 2 {
		return v + " is too old, modeltap needs 2.0 or newer"
	}
	return ""
}

// place is where a tool looks for a sign-in: the variables and the first arguments of its commands.
type place struct {
	env  []string
	args []string
}

// ownerEnv is the environment of the shell without the keys that would hide the sign-in of a tool. A run
// does not get these keys either.
func ownerEnv(extra ...string) []string {
	var out []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "ANTHROPIC_") || strings.HasPrefix(k, "OPENAI_") || strings.HasPrefix(k, "CODEX_A") || k == "CLAUDE_CODE_OAUTH_TOKEN" {
			continue
		}
		out = append(out, kv)
	}
	return append(out, extra...)
}

// ownerPlace is the sign-in that the owner has in the shell.
func ownerPlace() place { return place{env: ownerEnv()} }

// accountPlace is the sign-in of an account (FR-040).
func accountPlace(provider, dir string) place {
	switch provider {
	case config.BackendClaude:
		return place{env: ownerEnv("CLAUDE_CONFIG_DIR=" + dir)}
	case config.BackendCodex:
		return place{env: ownerEnv("CODEX_HOME=" + dir)}
	}
	return place{env: ownerEnv(agy.FileLogin + "=1"), args: []string{"--gemini_dir=" + dir}}
}

// runPlace is the sign-in that the runs of a provider use, with the variables that a run gets.
func runPlace(c *config.Config, provider string) place {
	env := func(home string, extra ...string) []string {
		set := map[string]string{}
		sys.SetHome(set, home)
		return backend.ChildEnv(os.Environ(), config.DefaultEnvAllowlist, nil, set, extra)
	}
	user, _ := os.UserHomeDir()
	switch provider {
	case config.BackendClaude:
		if d := c.ProfileDir(); d != "" {
			return place{env: env(user, "CLAUDE_CONFIG_DIR="+d)}
		}
		return place{env: env(user)}
	case config.BackendCodex:
		return place{env: env(user, "CODEX_HOME="+c.CodexHomeDir())}
	case config.BackendAgy:
		home := c.AgyHomeDir()
		switch {
		case c.AgySignIn == config.SignInShared:
			return place{env: env(user), args: []string{"--gemini_dir=" + filepath.Join(home, ".gemini")}}
		case agy.UsesFile(home):
			return place{env: env(home, agy.FileLogin+"=1")}
		}
		return place{env: env(home)}
	}
	return place{env: env(c.OpenCodeHomeDir(), "OPENCODE_DISABLE_AUTOUPDATE=1")}
}

// signedIn asks a tool for its sign-in state. It sends no model request.
func signedIn(provider, path string, p place) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	args := map[string][]string{config.BackendClaude: {"auth", "status"}, config.BackendCodex: {"login", "status"},
		config.BackendAgy: {"login", "--status"}, config.BackendOpenCode: {"auth", "list", "--standalone"}}[provider]
	cmd := exec.CommandContext(ctx, path, append(append([]string(nil), p.args...), args...)...)
	cmd.Env = p.env
	cmd.Dir = workDir()
	sys.KillOnCancel(cmd)
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	switch provider {
	case config.BackendClaude: // exit code 1 when signed out, with the same JSON
		var st struct {
			LoggedIn bool `json:"loggedIn"`
		}
		return json.Unmarshal(bytes.TrimSpace(out), &st) == nil && st.LoggedIn
	case config.BackendOpenCode:
		return err == nil && len(bytes.TrimSpace(out)) > 0 && !bytes.Contains(out, []byte("No authenticated"))
	}
	return err == nil
}

// signIn runs the sign-in of a tool in the terminal of the user. The tool shows its own questions, and
// modeltap sees neither the password nor the sign-in (FR-042.4).
func (a *app) signIn(provider, path string, p place) error {
	args := []string{"login"}
	if provider == config.BackendClaude || provider == config.BackendOpenCode {
		args = []string{"auth", "login"}
	}
	cmd := exec.Command(path, append(append([]string(nil), p.args...), args...)...)
	cmd.Env, cmd.Dir = p.env, workDir()
	if a.term != nil {
		cmd.Stdin = a.term
	}
	cmd.Stdout, cmd.Stderr = a.stdout, a.stderr
	keep := make(chan os.Signal, 1) // Ctrl-C ends the sign-in, and not modeltap
	signal.Notify(keep, os.Interrupt)
	defer signal.Stop(keep)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("the sign-in of %s ended without a result: %v", provider, err)
	}
	if !signedIn(provider, path, p) {
		return fmt.Errorf("%s is still not signed in", provider)
	}
	return nil
}

// link gives the runs of a tool the sign-in of the owner, and puts the config values into set (FR-044). It
// returns true when the tool needs one more sign-in, in the folder of modeltap.
func link(c *config.Config, t tool, set map[string]string) (bool, error) {
	user, err := os.UserHomeDir()
	if err != nil {
		return false, err
	}
	set[t.name+"_path"] = short(t.path)
	if t.name == config.BackendClaude {
		set["profile"] = "default"
		if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
			set["profile"] = short(d)
		}
		return false, nil
	}
	key := t.name + "_home"
	home := map[string]string{config.BackendCodex: c.CodexHomeDir(), config.BackendAgy: c.AgyHomeDir(), config.BackendOpenCode: c.OpenCodeHomeDir()}[t.name]
	if home == "" {
		home = filepath.Join(c.Data(), t.name+"-home")
	}
	set[key] = short(home)
	if err := os.MkdirAll(home, 0o700); err != nil {
		return false, err
	}
	now := *c // the config after this step, for the check of the sign-in
	switch t.name {
	case config.BackendCodex:
		src := or(os.Getenv("CODEX_HOME"), filepath.Join(user, ".codex"))
		if signin.HasCodex(src) {
			if err := signin.LinkCodex(home, src); err == nil {
				return false, nil
			} else if runtime.GOOS != "windows" && !errors.Is(err, signin.ErrOwn) {
				return false, err
			} // Windows can refuse a link to a file. Then the home gets its own sign-in.
		}
		now.CodexHome = home
	case config.BackendOpenCode:
		data := signin.OpenCodeData(user)
		if d := os.Getenv("XDG_DATA_HOME"); d != "" {
			data = filepath.Join(d, "opencode")
		}
		if err := signin.LinkOpenCode(home, data); err != nil && !errors.Is(err, signin.ErrOwn) {
			return false, err
		}
		return false, nil
	case config.BackendAgy:
		now.AgyHome, now.AgySignIn = home, config.SignInOwn
		set["agy_sign_in"] = config.SignInOwn
		if _, err := os.Lstat(filepath.Join(home, ".gemini", signin.AgyData)); err == nil && !signin.AgyLinked(home) && signedIn(t.name, t.path, runPlace(&now, t.name)) {
			return false, nil // the home has its own sign-in
		}
		if account := filepath.Join(user, ".gemini"); signin.HasAgyFile(account) {
			if err := signin.LinkAgy(home, account); err == nil {
				return false, nil
			} else if !errors.Is(err, signin.ErrOwn) {
				return false, err
			}
		}
		if !ownerSkills() { // else the skills of the owner would reach every run
			shared := now
			shared.AgySignIn = config.SignInShared
			if signedIn(t.name, t.path, runPlace(&shared, t.name)) {
				set["agy_sign_in"] = config.SignInShared
				return false, nil
			}
		}
	}
	return !signedIn(t.name, t.path, runPlace(&now, t.name)), nil
}

// ownerSkills reports whether the home folder of the owner has rules or skills that agy loads into each run.
func ownerSkills() bool {
	user, _ := os.UserHomeDir()
	return agy.RootConfig(user) != ""
}

// short writes a path for the config: with ~ for the home folder, and with / on every system.
func short(p string) string { return filepath.ToSlash(tilde(p)) }
