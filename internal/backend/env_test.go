package backend

import (
	"strings"
	"testing"
)

func envMap(t *testing.T, env []string) map[string]string {
	t.Helper()
	m := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		if _, dup := m[k]; dup {
			t.Fatalf("%s is in the environment twice: %v", k, env)
		}
		m[k] = v
	}
	return m
}

var parent = []string{
	"HOME=/Users/owner", "PATH=/usr/bin", "LANG=en_US.UTF-8", "SECRET_OTHER=x",
	"OPENAI_API_KEY=sk-1", "OPENAI_BASE_URL=http://x", "CODEX_API_KEY=k", "CODEX_ACCESS_TOKEN=t", "CODEX_HOME=/Users/owner/.codex",
	"GEMINI_API_KEY=g", "GOOGLE_API_KEY=g2", "GOOGLE_GEMINI_BASE_URL=http://g", "GOOGLE_GENAI_USE_ENTERPRISE=1",
	"GOOGLE_APPLICATION_CREDENTIALS=/c.json", "AGY_ADC_AUTH=1", "AGY_ACCOUNT=a",
}

// allowAll puts every parent variable on the allowlist, so that only the removal list can drop them.
func allowAll() []string {
	var out []string
	for _, kv := range parent {
		k, _, _ := strings.Cut(kv, "=")
		out = append(out, k)
	}
	return out
}

// FR-026.3: WHEN a codex run starts, THE system SHALL remove OPENAI_API_KEY, OPENAI_BASE_URL,
// CODEX_API_KEY, CODEX_ACCESS_TOKEN, and an inherited CODEX_HOME from the child environment.
func TestFR026_3_CodexEnvRemoval(t *testing.T) {
	m := envMap(t, ChildEnv(parent, allowAll(), CodexRemovedEnv, map[string]string{"CODEX_HOME": "/modeltap/codex-home"}, []string{"X=1"}))
	for _, k := range []string{"OPENAI_API_KEY", "OPENAI_BASE_URL", "CODEX_API_KEY", "CODEX_ACCESS_TOKEN"} {
		if _, ok := m[k]; ok {
			t.Errorf("%s reached the codex run", k)
		}
	}
	if m["CODEX_HOME"] != "/modeltap/codex-home" {
		t.Errorf("CODEX_HOME is %q, not the codex home of the config", m["CODEX_HOME"])
	}
	if m["HOME"] != "/Users/owner" || m["PATH"] != "/usr/bin" || m["X"] != "1" {
		t.Errorf("allowlisted or extra variables missing: %v", m)
	}
	// Without a set value, an inherited CODEX_HOME is still removed.
	if _, ok := envMap(t, ChildEnv(parent, allowAll(), CodexRemovedEnv, nil, nil))["CODEX_HOME"]; ok {
		t.Error("an inherited CODEX_HOME reached the codex run")
	}
}

// FR-028.3: WHEN an agy run starts, THE system SHALL remove GEMINI_API_KEY, GOOGLE_API_KEY,
// GOOGLE_GEMINI_BASE_URL, GOOGLE_GENAI_USE_ENTERPRISE, GOOGLE_APPLICATION_CREDENTIALS, AGY_ADC_AUTH,
// and AGY_ACCOUNT from the child environment.
func TestFR028_3_AgyEnvRemoval(t *testing.T) {
	m := envMap(t, ChildEnv(parent, allowAll(), AgyRemovedEnv, map[string]string{"HOME": "/modeltap/agy-home"}, nil))
	for _, k := range []string{"GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_GEMINI_BASE_URL", "GOOGLE_GENAI_USE_ENTERPRISE", "GOOGLE_APPLICATION_CREDENTIALS", "AGY_ADC_AUTH", "AGY_ACCOUNT"} {
		if _, ok := m[k]; ok {
			t.Errorf("%s reached the agy run", k)
		}
	}
	if m["HOME"] != "/modeltap/agy-home" {
		t.Errorf("HOME is %q, not the agy home of the config (FR-028.2)", m["HOME"])
	}
	if m["LANG"] != "en_US.UTF-8" {
		t.Error("allowlisted variable missing")
	}
}

// The allowlist still applies: a variable that it does not name never reaches a run (FR-003.3).
func TestChildEnvAllowlist(t *testing.T) {
	m := envMap(t, ChildEnv(parent, []string{"PATH"}, CodexRemovedEnv, nil, nil))
	if len(m) != 1 || m["PATH"] != "/usr/bin" {
		t.Fatalf("env %v", m)
	}
	if strings.Join(ClaudeRemovedEnv, ",") == "" {
		t.Fatal("claude removal list is empty")
	}
}
