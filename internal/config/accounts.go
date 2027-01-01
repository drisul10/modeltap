package config

import (
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"modeltap/internal/signin"
)

// BackendJev is the name of Jev in the log and in a model name (FR-041). It is not a CLI backend.
const BackendJev = "jev"

// AccountProviders are the providers that can have more than one login.
var AccountProviders = []string{BackendClaude, BackendCodex, BackendAgy}

// Account is one more login of a provider, next to the default one (FR-040). Its name is the provider
// name of a model, for example agy-team in "agy-team/gemini-4-neon:low".
type Account struct {
	Name     string
	Provider string // claude, codex, or agy
	Dir      string // claude and codex: the config folder. agy: the folder that holds antigravity-cli
}

var accountName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,31}$`)

// Accounts finds the accounts of this user (FR-040.1): the folders of account_folders, and in the home
// folder ~/.claude-<name> with a Claude Code config, ~/.codex-<name> with a Codex sign-in or config, and
// ~/.agy-<name>/gemini or ~/.agy-<name>/.gemini with the data folder of agy. It looks at the folders each
// time, so that a new account works without a config change and without a restart.
func (c *Config) Accounts() []Account {
	found := map[string]Account{}
	add := func(name, dir string) {
		p, _, _ := strings.Cut(name, "-")
		if d, ok := AccountDir(p, dir); ok {
			found[name] = Account{Name: name, Provider: p, Dir: d}
		}
	}
	if home, err := os.UserHomeDir(); err == nil && c.DiscoverAccounts {
		ents, _ := os.ReadDir(home)
		for _, e := range ents {
			name := strings.TrimPrefix(e.Name(), ".")
			if p, n, ok := strings.Cut(name, "-"); ok && name != e.Name() && slices.Contains(AccountProviders, p) && accountName.MatchString(n) {
				add(name, filepath.Join(home, e.Name()))
			}
		}
	}
	for name, dir := range c.AccountFolders {
		add(name, ExpandHome(dir))
	}
	out := make([]Account, 0, len(found))
	for _, n := range slices.Sorted(maps.Keys(found)) {
		out = append(out, found[n])
	}
	return out
}

// AccountDir returns the folder that a tool of the provider gets, when dir belongs to such a tool.
func AccountDir(provider, dir string) (string, bool) {
	file := func(p string) bool {
		fi, err := os.Stat(p)
		return err == nil && fi.Mode().IsRegular()
	}
	switch provider {
	case BackendClaude:
		return dir, file(filepath.Join(dir, ".claude.json"))
	case BackendCodex:
		return dir, signin.HasCodex(dir) || file(filepath.Join(dir, "config.toml"))
	case BackendAgy:
		for _, sub := range []string{"gemini", ".gemini", ""} {
			if fi, err := os.Stat(filepath.Join(dir, sub, signin.AgyData)); err == nil && fi.IsDir() {
				return filepath.Join(dir, sub), true
			}
		}
	}
	return "", false
}

// FindAccount returns the account with the name.
func (c *Config) FindAccount(name string) (Account, bool) {
	if !strings.Contains(name, "-") {
		return Account{}, false
	}
	for _, a := range c.Accounts() {
		if a.Name == name {
			return a, true
		}
	}
	return Account{}, false
}

// AccountNames lists the names of the accounts.
func (c *Config) AccountNames() []string {
	var out []string
	for _, a := range c.Accounts() {
		out = append(out, a.Name)
	}
	return out
}

// ProviderOf returns the provider of a backend name: agy for "agy" and for the account "agy-team".
func ProviderOf(name string) string {
	if p, _, ok := strings.Cut(name, "-"); ok && slices.Contains(Backends, p) {
		return p
	}
	return name
}
