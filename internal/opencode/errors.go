package opencode

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"modeltap/internal/api"
	"modeltap/internal/backend"
)

// runError is the error of an `error` or `retry` event.
type runError struct {
	Type    string `json:"type"` // for example provider.auth, provider.no-route, provider.rate-limit, provider.free-limit
	Message string `json:"message"`
	Status  int    `json:"status"` // the HTTP status of the provider, 0 without one
	// RetryAfterMS is the wait until a usage limit ends, 0 when not known.
	RetryAfterMS int64 `json:"retryAfterMs"`
}

// limit reports a rate limit or a usage limit.
func (e *runError) limit() bool {
	return e.Status == 429 || strings.HasSuffix(e.Type, "-limit")
}

func (e *runError) retryAfter() int {
	if e.RetryAfterMS > 0 {
		return int((e.RetryAfterMS + 999) / 1000)
	}
	return backend.RetryAfter(nil, time.Now())
}

// noVariant reports that the model does not have the effort level. OpenCode calls the levels variants.
func (e *runError) noVariant() bool {
	return e.Type == "provider.no-route" && strings.HasPrefix(e.Message, "Variant unavailable")
}

// failure maps an OpenCode error to the Anthropic error (FR-037.11). A limit does not pause the
// backend, because each OpenCode provider has its own limits.
func (r *run) failure(e *runError) *api.Error {
	msg := firstLine(e.Message)
	provider, _, _ := strings.Cut(r.model, "/")
	switch {
	case e.Type == "provider.no-route":
		return api.Errorf(404, api.NotFound, "model: OpenCode has no model %s. Check the name. If the provider needs a sign-in, run `%s`", r.model, signIn(r.o.cfg.Home, r.o.cfg.Path, provider))
	case e.Type == "provider.auth" || e.Status == 401:
		return loginError(r.o.cfg.Home, r.o.cfg.Path, provider)
	case e.limit():
		return &api.Error{Status: 429, Type: api.RateLimit, Message: "the OpenCode provider reports a limit: " + msg, RetryAfter: e.retryAfter()}
	case e.Status >= 502 && e.Status <= 504, e.Status == 529:
		return &api.Error{Status: 529, Type: api.Overloaded, Message: "the OpenCode provider is overloaded: " + msg}
	case e.Status == 400 || e.Status == 413 || e.Status == 422:
		return api.Errorf(400, api.InvalidRequest, "the OpenCode provider refused the request: %s", msg)
	case msg == "":
		msg = "the opencode run ended with the error " + e.Type
	}
	return &api.Error{Status: 500, Type: api.APIError, Message: msg}
}

// signIn is the command for the owner. The OpenCode account serves the opencode and opencode-go models.
// The integration opencode-go takes an API key only.
func signIn(home, path, provider string) string {
	if provider == "opencode-go" || provider == "opencode" {
		provider = "opencode --method device"
	}
	return fmt.Sprintf("HOME=%s %s auth login %s --standalone", home, path, provider)
}

// loginError tells the owner to sign in once in the OpenCode home. modeltap starts no sign-in.
func loginError(home, path, provider string) *api.Error {
	return &api.Error{Status: 500, Type: api.APIError, NoRetry: true,
		Message: fmt.Sprintf("OpenCode is not signed in to %s in the opencode home. Sign in once in a terminal with `%s`, then retry", provider, signIn(home, path, provider))}
}

// agentFailure refuses agent mode (FR-037.6).
func agentFailure() *api.Error {
	return api.Errorf(403, api.Permission, "agent mode is not available on opencode models")
}

// CheckAgent refuses agent mode before a request waits for a run slot (FR-037.6).
func (o *OpenCode) CheckAgent(_, _ string) *api.Error { return agentFailure() }

// HomeConfig returns the first file or folder of the OpenCode home that OpenCode loads into every
// run and that modeltap does not turn off, or "". A test run found the text of the global AGENTS.md in the
// request to the model. The home belongs to modeltap, so such a file is a mistake (NFR-009.3).
func HomeConfig(home string) string {
	for _, n := range []string{"AGENTS.md", "opencode.json", "opencode.jsonc", "config.json", "agent", "agents", "command", "commands",
		"mode", "modes", "plugin", "plugins", "skill", "skills", "tool", "tools"} {
		p := filepath.Join(home, ".config", "opencode", n)
		fi, err := os.Lstat(p)
		if err != nil {
			continue
		}
		if fi.IsDir() {
			if ents, err := os.ReadDir(p); err == nil && len(ents) == 0 {
				continue
			}
		}
		return p
	}
	return ""
}

// homeFailure refuses a run while the OpenCode home has a global configuration (NFR-009.3).
func homeFailure(path string) *api.Error {
	return &api.Error{Status: 500, Type: api.APIError, NoRetry: true,
		Message: fmt.Sprintf("the opencode home has %s, which OpenCode loads into every run. Remove it to run opencode requests", path)}
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}
