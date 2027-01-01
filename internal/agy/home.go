package agy

import (
	"fmt"
	"os"
	"path/filepath"

	"modeltap/internal/api"
)

// HomeConfig returns the first file or folder of the agy home that agy loads into every run as a
// global rule, skill, workflow, or plugin, and that modeltap cannot turn off, or "". The live
// canary found markers of .gemini/GEMINI.md, of a skill in .gemini/config/skills, and of a skill in
// .agents/skills of the home in pure-mode replies (NFR-009.3). The home belongs to modeltap, so such
// a file is a mistake. The hooks.json of agent mode (FR-033.3) and the files of the sign-in stay allowed.
func HomeConfig(home string) string {
	// The home is also a customization root, like a working folder: the canary found a skill of
	// <home>/.agents/skills in a reply.
	if p := RootConfig(home); p != "" {
		return p
	}
	for _, n := range []string{"GEMINI.md", "AGENTS.md"} {
		p := filepath.Join(home, ".gemini", n)
		if _, err := os.Lstat(p); err == nil {
			return p
		}
	}
	var dirs []string
	for _, d := range []string{"skills", "global_workflows", "workflows", "plugins", "rules"} {
		dirs = append(dirs, filepath.Join(home, ".gemini", "config", d))
	}
	for _, p := range append(dirs, filepath.Join(home, ".gemini", "antigravity-cli", "skills")) {
		if ents, err := os.ReadDir(p); err == nil && len(ents) > 0 {
			return p
		}
	}
	return ""
}

// RootConfig returns the first rule or skill folder that agy loads because it lies in the home folder
// itself, or "".
func RootConfig(home string) string {
	for _, n := range ConfigNames {
		p := filepath.Join(home, n)
		if fi, err := os.Lstat(p); err == nil {
			if !fi.IsDir() {
				return p
			}
			if ents, err := os.ReadDir(p); err != nil || len(ents) > 0 {
				return p
			}
		}
	}
	return ""
}

// homeFailure refuses a run while the agy home has a global configuration (NFR-009.3).
func homeFailure(path string, shared bool) *api.Error {
	if shared {
		return &api.Error{Status: 500, Type: api.APIError, NoRetry: true,
			Message: fmt.Sprintf("agy loads %s into every run while modeltap shares your agy sign-in. Run `modeltap setup` to give modeltap its own sign-in", path)}
	}
	return &api.Error{Status: 500, Type: api.APIError, NoRetry: true,
		Message: fmt.Sprintf("the agy home has %s, which agy loads into every run and modeltap cannot turn off. Remove it to run agy requests", path)}
}
