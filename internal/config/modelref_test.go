package config

import (
	"strings"
	"testing"
)

// FR-036.1, FR-036.2: a request can name any model as <provider>/<model>, with or without an entry in
// the model list. FR-036.3: the name can end with an effort level.
func TestFR036_1_2_3_ResolveModel(t *testing.T) {
	withAgy(t)
	c, err := Parse([]byte(Template))
	if err != nil {
		t.Fatal(err)
	}
	c.CodexHome, c.AgyHome, c.OpenCodeHome = "/x", "/x", "/x"
	for _, tc := range []struct{ name, id, backend, native, effort string }{
		{"claude-opus-5-5", "claude-opus-5-5", "claude", "claude-opus-5-5", ""},
		{"sonnet", "claude-sonnet-5-5", "claude", "claude-sonnet-5-5", ""},
		{"sonnet:high", "claude-sonnet-5-5", "claude", "claude-sonnet-5-5", "high"},
		{"claude/sonnet:max", "claude-sonnet-5-5", "claude", "claude-sonnet-5-5", "max"},
		{"claude/claude-new-9", "claude/claude-new-9", "claude", "claude-new-9", ""},
		{"claude/claude-new-9[1m]:low", "claude/claude-new-9[1m]", "claude", "claude-new-9[1m]", "low"},
		{"codex/gpt-6-luna:medium", "gpt-6-luna", "codex", "gpt-6-luna", "medium"},
		{"codex/gpt-9", "codex/gpt-9", "codex", "gpt-9", ""},
		{"agy/gemini-4-neon:xhigh", "agy/gemini-4-neon", "agy", "gemini-4-neon", "xhigh"},
		{"opencode/deepseek-v4.1-flash:high", "opencode/deepseek-v4.1-flash", "opencode", "deepseek-v4.1-flash", "high"},
		{"opencode/openrouter/deepseek/chat:free", "opencode/openrouter/deepseek/chat:free", "opencode", "openrouter/deepseek/chat:free", ""},
		{"opencode/openrouter/deepseek/chat:free:low", "opencode/openrouter/deepseek/chat:free", "opencode", "openrouter/deepseek/chat:free", "low"},
	} {
		m, effort, e := c.ResolveModel(tc.name)
		if e != nil {
			t.Errorf("%s: %s", tc.name, e.Message)
			continue
		}
		if m.ID != tc.id || m.BackendName() != tc.backend || m.ClaudeModel != tc.native || effort != tc.effort {
			t.Errorf("%s: %+v effort %q", tc.name, m, effort)
		}
	}
	for name, want := range map[string]struct {
		status int
		text   string
	}{
		"no-such-model":                      {404, "model: no-such-model"},
		"mistral/large":                      {404, "model: mistral/large"},
		"claude/":                            {404, "is not a model name"},
		"claude/--settings":                  {404, "is not a model name"},
		"claude/a b":                         {404, "is not a model name"},
		"codex/gpt-9:hgh":                    {400, `unknown effort level "hgh"`},
		"opencode/-x":                        {404, "is not a model name"},
		"opencode/a#high":                    {404, "is not a model name"},
		"claude/" + strings.Repeat("a", 300): {404, "is not a model name"},
	} {
		if _, _, e := c.ResolveModel(name); e == nil || e.Status != want.status || !strings.Contains(e.Message, want.text) {
			t.Errorf("%s: %+v", name, e)
		}
	}
	c.OpenCodeHome = ""
	if _, _, e := c.ResolveModel("opencode/deepseek-v4.1-flash"); e == nil || e.Status != 404 || !strings.Contains(e.Message, "Set opencode_home") {
		t.Errorf("provider that is not set up: %+v", e)
	}
}
