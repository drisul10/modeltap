package backend

import (
	"slices"
	"sort"
	"strings"

	"modeltap/internal/runner"
	"modeltap/internal/sys"
)

// ClaudeRemovedEnv are never given to a claude run (FR-003.4).
var ClaudeRemovedEnv = runner.RemovedEnv

// CodexRemovedEnv are never given to a codex run: API keys and endpoints, and an inherited
// CODEX_HOME, because modeltap sets its own (FR-026.3).
var CodexRemovedEnv = []string{"OPENAI_API_KEY", "OPENAI_BASE_URL", "CODEX_API_KEY", "CODEX_ACCESS_TOKEN", "CODEX_HOME"}

// AgyRemovedEnv are never given to an agy run: API keys, endpoints, and account selectors (FR-028.3).
var AgyRemovedEnv = []string{"GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_GEMINI_BASE_URL", "GOOGLE_GENAI_USE_ENTERPRISE",
	"GOOGLE_APPLICATION_CREDENTIALS", "AGY_ADC_AUTH", "AGY_ACCOUNT"}

// OpenCodeRemovedEnv are never given to an opencode run: variables that select another home,
// database, or config, and API keys, because OpenCode turns a provider on when it finds its key (FR-037.3).
var OpenCodeRemovedEnv = []string{"OPENCODE_API_KEY", "OPENCODE_AUTH_CONTENT", "OPENCODE_CONFIG", "OPENCODE_CONFIG_CONTENT", "OPENCODE_CONFIG_DIR",
	"OPENCODE_DB", "OPENCODE_PERMISSION", "OPENCODE_SERVER_PASSWORD", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME",
	"ANTHROPIC_API_KEY", "OPENAI_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_GENERATIVE_AI_API_KEY", "DEEPSEEK_API_KEY", "OPENROUTER_API_KEY"}

// ChildEnv builds the environment of a run from the parent environment: the allowlisted variables
// (FR-003.3), without the removed ones, even when the allowlist names them. The variables of set
// replace inherited values of the same name, for example HOME for agy (FR-028.2) or CODEX_HOME for
// codex (FR-026.2). extra (KEY=VALUE) comes last.
func ChildEnv(parent, allowlist, removed []string, set map[string]string, extra []string) []string {
	allowed := map[string]bool{}
	for _, k := range slices.Concat(sys.NeededEnv, allowlist) {
		allowed[sys.EnvName(k)] = true
	}
	for _, k := range removed {
		delete(allowed, k)
	}
	for k := range set {
		delete(allowed, k)
	}
	var env []string
	for _, kv := range parent {
		k, _, _ := strings.Cut(kv, "=")
		if allowed[sys.EnvName(k)] {
			env = append(env, kv)
		}
	}
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		env = append(env, k+"="+set[k])
	}
	return append(env, extra...)
}
