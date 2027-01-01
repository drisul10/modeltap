package config

import (
	"regexp"
	"slices"
	"strings"

	"modeltap/internal/api"
)

// modelName is the form of a model name that goes to a CLI. It never starts with "-", so it cannot
// become a flag.
var modelName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@\[\]-]{0,199}$`)

// ResolveModel finds the model of a request and the effort level in its name (FR-036). It takes, in
// this order:
//
//	<id or alias>                    a model of the config list
//	<id or alias>:<effort>           the same with an effort level
//	<provider>/<model>               any model of claude, codex, agy, or opencode
//	<provider>/<model>:<effort>      the same with an effort level
//
// The provider can also be an account, such as agy-team (FR-040).
// The effort is "" when the name has none.
func (c *Config) ResolveModel(name string) (Model, string, *api.Error) {
	if m, ok := c.FindModel(name); ok {
		return m, "", nil
	}
	base, effort := name, ""
	if i := strings.LastIndexByte(name, ':'); i >= 0 && slices.Contains(api.Efforts, name[i+1:]) {
		base, effort = name[:i], name[i+1:]
		if m, ok := c.FindModel(base); ok {
			return m, effort, nil
		}
	}
	provider, rest, ok := strings.Cut(base, "/")
	account := ""
	if ok && !knownBackend(provider) {
		if provider == BackendJev { // FR-041.6
			return Model{}, "", api.Errorf(400, api.InvalidRequest, "model: %s. Jev writes no text. It answers typed questions on POST /v1/systemone", name)
		}
		if p := ProviderOf(provider); p != provider {
			a, found := c.FindAccount(provider)
			if !found {
				return Model{}, "", api.Errorf(404, api.NotFound, "model: %s. There is no account %s. The accounts of this modeltap are: %s", name, provider, orNone(c.AccountNames()))
			}
			provider, account = a.Provider, a.Name
		}
	}
	if !ok || !knownBackend(provider) {
		return Model{}, "", api.Errorf(404, api.NotFound, "model: %s", name) // FR-006.8
	}
	if account == "" && !c.HasBackend(provider) {
		return Model{}, "", api.Errorf(404, api.NotFound, "model: %s. The provider %s is not set up. Set %s_home in the modeltap config", name, provider, provider)
	}
	models := c.ActiveModels()
	if account != "" {
		models = c.Models // an account works without the default account of its provider
	}
	if m, ok := findModel(models, rest); ok && m.BackendName() == provider {
		m.Account = account
		return m, effort, nil
	}
	if !modelName.MatchString(rest) {
		return Model{}, "", api.Errorf(404, api.NotFound, "model: %s. %q is not a model name", name, rest)
	}
	// Only OpenCode has model names with a colon. On the others the part after it is a wrong level.
	if _, level, ok := strings.Cut(rest, ":"); ok && provider != BackendOpenCode {
		return Model{}, "", api.Errorf(400, api.InvalidRequest, "model: unknown effort level %q. Use %s", level, strings.Join(api.Efforts, ", "))
	}
	id := provider
	if account != "" {
		id = account
	}
	return Model{ID: id + "/" + rest, Backend: provider, ClaudeModel: rest, Account: account}, effort, nil
}

func orNone(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}
