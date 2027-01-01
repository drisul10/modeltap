package agy

import (
	"modeltap/internal/api"
	"modeltap/internal/backend"
)

// ConfigNames are the files and folders that agy loads from a working folder and the folders above
// it up to the repository root, and that modeltap cannot turn off (FR-033.5).
var ConfigNames = []string{".agents", ".agent", "_agents", "_agent", "GEMINI.md", "AGENTS.md"}

// CheckAgent refuses agent mode before the queue (FR-033.4, FR-033.5).
func (a *Agy) CheckAgent(folder, workDir string) *api.Error {
	// FR-033.4: only an agy version that passed the agent canary of NFR-009.4 runs agent mode.
	if a.version == "" || backend.ReadCanary(a.cfg.CanaryFile)["agy"] != a.version {
		v := a.version
		if v == "" {
			v = "of unknown version"
		}
		return api.Errorf(403, api.Permission, "agy %s has not passed the agent canary check, so agent mode on agy is off", v)
	}
	if f := backend.ConfigFile(folder, workDir, ConfigNames); f != "" {
		return api.Errorf(403, api.Permission, "the folder has agy settings that modeltap cannot turn off: %s", f)
	}
	return nil
}
