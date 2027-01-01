package codex

import (
	"modeltap/internal/api"
	"modeltap/internal/backend"
)

// SetVersion records the installed codex version, from `codex --version`, for the canary gate.
func (c *Codex) SetVersion(v string) { c.version = v }

// CheckAgent refuses agent mode before the queue (FR-033.4, FR-033.5).
func (c *Codex) CheckAgent(folder, workDir string) *api.Error {
	if c.cfg.Driver == DriverExec {
		return api.Errorf(403, api.Permission, "agent mode on codex needs the app-server driver")
	}
	// FR-033.4: only a codex version that passed the agent canary of NFR-009.4 runs agent mode.
	if c.version == "" || backend.ReadCanary(c.cfg.CanaryFile)["codex"] != c.version {
		v := c.version
		if v == "" {
			v = "of unknown version"
		}
		return api.Errorf(403, api.Permission, "codex %s has not passed the agent canary check, so agent mode on codex is off", v)
	}
	// FR-033.5: codex loads .codex/ project settings that modeltap cannot turn off.
	if f := backend.ConfigFile(folder, workDir, []string{".codex"}); f != "" {
		return api.Errorf(403, api.Permission, "the folder has codex settings that modeltap cannot turn off: %s", f)
	}
	return nil
}
