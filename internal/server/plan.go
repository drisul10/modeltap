package server

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"modeltap/internal/api"
	"modeltap/internal/backend"
	"modeltap/internal/config"
)

// overageHold is how long modeltap refuses runs after an overage run whose event has no reset time.
// It is longer than the plan-limit default, because each run in that state can be paid usage.
const overageHold = 15 * time.Minute

// maxPause is the longest pause. The reset time comes from the output of a CLI, and a wrong one must not stop a
// provider for years.
const maxPause = 31 * 24 * time.Hour

// resetTime is the reset time of rl when it is in the future, or now plus def. It is at most maxPause away.
func resetTime(rl *backend.RateLimit, now time.Time, def time.Duration) time.Time {
	u := now.Add(def)
	if rl != nil && rl.ResetsAt > 0 && time.Unix(rl.ResetsAt, 0).After(now) {
		u = time.Unix(rl.ResetsAt, 0)
	}
	if last := now.Add(maxPause); u.After(last) {
		u = last
	}
	return u
}

// LimitHold is the pause after a plan-limit stop without a reset time. It is the retry-after time of the 429. The
// SDK tests make it shorter.
var LimitHold = time.Minute

// planState holds the pause after a plan-limit stop (FR-022.1) and the refusal during paid
// overage (FR-024.1).
// The state is saved in the data folder, so that a restart does not start a paid run during an
// overage hold.
type planState struct {
	mu           sync.Mutex
	path         string // "" keeps the state in memory only
	pauseUntil   time.Time
	overageUntil time.Time
	// backends holds the pause of each other backend after a usage-limit stop (FR-034.2).
	backends map[string]time.Time
}

type planFile struct {
	PauseUntil   time.Time `json:"pause_until"`
	OverageUntil time.Time `json:"overage_until"`
	// Backends is the pause per backend other than claude. A v1 file has none.
	Backends map[string]time.Time `json:"backends,omitempty"`
}

// load reads the saved state. A missing or broken file leaves no pause.
func (p *planState) load() {
	if p.path == "" {
		return
	}
	b, err := os.ReadFile(p.path)
	if err != nil {
		return
	}
	var f planFile
	if json.Unmarshal(b, &f) == nil {
		p.pauseUntil, p.overageUntil, p.backends = f.PauseUntil, f.OverageUntil, f.Backends
	}
}

// save writes the state. The caller holds mu.
func (p *planState) save() {
	if p.path == "" {
		return
	}
	b, _ := json.Marshal(planFile{PauseUntil: p.pauseUntil, OverageUntil: p.overageUntil, Backends: p.backends})
	tmp := p.path + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		os.Rename(tmp, p.path)
	}
}

// PlanBlock describes why new runs are refused, for `modeltap status` (FR-022.2, FR-024.2).
type PlanBlock struct {
	Reason string    `json:"reason"` // "plan_limit" or "overage"
	Until  time.Time `json:"until"`
}

// note records the plan status of a finished run. planLimit is true when the run ended with a
// plan-limit stop.
func (p *planState) note(rl *backend.RateLimit, planLimit bool, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	changed := false
	if planLimit {
		// Until resetsAt (FR-022.1). Without a future reset time: the retry-after time of the 429.
		if u := resetTime(rl, now, LimitHold); u.After(p.pauseUntil) {
			p.pauseUntil, changed = u, true
		}
	}
	if rl != nil && rl.IsUsingOverage {
		if u := resetTime(rl, now, overageHold); u.After(p.overageUntil) {
			p.overageUntil, changed = u, true
		}
	}
	if changed {
		p.save()
	}
}

// block returns the active refusal, overage first, or nil.
func (p *planState) block(now time.Time) *PlanBlock {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case now.Before(p.overageUntil):
		return &PlanBlock{Reason: "overage", Until: p.overageUntil}
	case now.Before(p.pauseUntil):
		return &PlanBlock{Reason: "plan_limit", Until: p.pauseUntil}
	}
	return nil
}

// noteBackend pauses a backend other than claude after a usage-limit stop, until the reset time of
// rl, or for the time def without one (FR-034.2).
func (p *planState) noteBackend(name string, rl *backend.RateLimit, def time.Duration, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	u := resetTime(rl, now, def)
	if p.backends == nil {
		p.backends = map[string]time.Time{}
	}
	if u.After(p.backends[name]) {
		p.backends[name] = u
		p.save()
	}
}

// backendBlock returns the pause of a backend other than claude, or nil.
func (p *planState) backendBlock(name string, now time.Time) *PlanBlock {
	p.mu.Lock()
	defer p.mu.Unlock()
	if u := p.backends[name]; now.Before(u) {
		return &PlanBlock{Reason: "plan_limit", Until: u}
	}
	return nil
}

// backendNames lists the backends and accounts that had a pause.
func (p *planState) backendNames() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Sorted(maps.Keys(p.backends))
}

// note records the end of a run of the backend.
func (s *Server) note(name string, rl *backend.RateLimit, planLimit bool, now time.Time) {
	if name == config.BackendClaude {
		s.plan.note(rl, planLimit, now)
		return
	}
	// Paid overage on a Claude account pauses that account (FR-024.1, FR-040.4).
	switch {
	case config.ProviderOf(name) == config.BackendClaude && rl != nil && rl.IsUsingOverage:
		s.plan.noteBackend(name, rl, overageHold, now)
	case planLimit:
		s.plan.noteBackend(name, rl, LimitHold, now)
	}
}

// BackendBlocks returns the pauses of the backends other than claude, for the status command
// (FR-034.3).
func (s *Server) BackendBlocks() map[string]*PlanBlock {
	now := time.Now()
	out := map[string]*PlanBlock{}
	for _, name := range s.plan.backendNames() {
		if _, ok := s.backends[name]; !ok && config.ProviderOf(name) == name {
			continue // the backend is off
		}
		if b := s.plan.backendBlock(name, now); b != nil {
			out[name] = b
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// backendRefusal is the HTTP 429 for a request on a paused backend other than claude (FR-034.2).
func (s *Server) backendRefusal(name string) *api.Error {
	if name == config.BackendClaude {
		return s.planRefusal()
	}
	now := time.Now()
	b := s.plan.backendBlock(name, now)
	if b == nil {
		return nil
	}
	ra := max(1, int(b.Until.Sub(now).Seconds()+0.999))
	return &api.Error{Status: 429, Type: api.RateLimit, RetryAfter: ra,
		Message: fmt.Sprintf("the %s plan limit is reached. modeltap starts no %s run until %s", name, name, b.Until.UTC().Format(time.RFC3339))}
}

// planRefusal is the HTTP 429 for a request that arrives while runs are refused. No run starts.
func (s *Server) planRefusal() *api.Error {
	now := time.Now()
	b := s.plan.block(now)
	if b == nil {
		return nil
	}
	ra := max(1, int(b.Until.Sub(now).Seconds()+0.999))
	if b.Reason == "overage" {
		return &api.Error{Status: 429, Type: api.RateLimit, RetryAfter: ra, // FR-024.1
			Message: fmt.Sprintf("the last run used paid overage. modeltap starts no run until %s", b.Until.UTC().Format(time.RFC3339))}
	}
	return &api.Error{Status: 429, Type: api.RateLimit, RetryAfter: ra, // FR-022.1
		Message: fmt.Sprintf("the Claude plan limit is reached. modeltap starts no run until %s", b.Until.UTC().Format(time.RFC3339))}
}

// SavedPlanBlock reads the saved state of the data folder and returns the active refusal, or nil.
// `modeltap doctor --live` uses it, so that no run starts outside the server during a block.
func SavedPlanBlock(dataDir string) *PlanBlock {
	p := &planState{path: filepath.Join(dataDir, "plan.json")}
	p.load()
	return p.block(time.Now())
}

// SavedBackendBlock reads the saved pause of a backend other than claude, or nil, for `modeltap doctor`.
func SavedBackendBlock(dataDir, name string) *PlanBlock {
	p := &planState{path: filepath.Join(dataDir, "plan.json")}
	p.load()
	return p.backendBlock(name, time.Now())
}

// PlanBlock returns the active refusal for the status command, or nil.
func (s *Server) PlanBlock() *PlanBlock { return s.plan.block(time.Now()) }
