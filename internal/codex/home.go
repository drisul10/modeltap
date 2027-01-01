package codex

import (
	"fmt"
	"os"
	"path/filepath"

	"modeltap/internal/api"
)

// homeFiles are the files of the codex home that codex loads into every run as global instructions.
// No override turns them off: the live canary found a marker of AGENTS.md in a pure-mode reply
// with every override of FR-027.1 (NFR-009.3).
var homeFiles = []string{"AGENTS.md", "AGENTS.override.md"}

// HomeConfig returns the first file of the codex home that codex loads into every run and that modeltap
// cannot turn off, or "". The home belongs to modeltap, so such a file is a mistake.
func HomeConfig(home string) string {
	for _, n := range homeFiles {
		p := filepath.Join(home, n)
		if _, err := os.Lstat(p); err == nil {
			return p
		}
	}
	return ""
}

// homeFailure refuses a run while the codex home has a global instruction file (NFR-009.3).
func homeFailure(path string) *api.Error {
	return &api.Error{Status: 500, Type: api.APIError, NoRetry: true,
		Message: fmt.Sprintf("the codex home has %s, which codex loads into every run and modeltap cannot turn off. Remove it to run codex requests", path)}
}
