// Package backend is the interface between the server and the CLIs that serve the models: claude,
// codex, agy, and opencode (FR-025). The queue, keys, log, Host checks, media checks, and error bodies
// stay in the server for every backend (FR-025.5). A backend starts one CLI process per request,
// reads its output, and reports it in the shared event model of this package.
package backend

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"modeltap/internal/api"
	"modeltap/internal/prompt"
	"modeltap/internal/runner"
	"modeltap/internal/streamjson"
)

// Errors that end a run early. Every backend returns these, so that the server maps them the same
// way (FR-013.1, FR-013.3, FR-013.6, FR-012.9).
var (
	ErrTimeout     = runner.ErrTimeout
	ErrIdle        = runner.ErrIdle
	ErrCanceled    = runner.ErrCanceled
	ErrLineTooLong = streamjson.ErrLineTooLong
)

// Backend runs requests on one CLI.
type Backend interface {
	// Name is the backend name of the config: claude, codex, agy, or opencode.
	Name() string
	// Encode renders the prompt blocks as the run input. The server checks its size before it
	// takes a run slot (FR-008.11).
	Encode(ctx context.Context, blocks []prompt.Block) ([]byte, error)
	// Run starts one run and calls onEvent for each event, in order, on the calling goroutine. It
	// returns after the run's processes have ended and its run folder is deleted.
	Run(ctx context.Context, req *Request, onEvent func(Event)) *Outcome
	// CleanStale ends the run processes that an earlier modeltap process left, and deletes their run
	// folders (FR-013.4). It returns the number of process groups that it ended.
	CleanStale() int
}

// Request is one run.
type Request struct {
	ID       string
	Model    string // the model name of the backend CLI
	Effort   string
	Schema   []byte // reply schema of FR-006.3 or FR-007.1, nil for none
	System   string
	Input    []byte // from Encode
	ExtraEnv []string
	Timeout  time.Duration
	Idle     time.Duration
	Agent    *Agent // nil for pure mode
	Image    bool   // make one image from the prompt (FR-038)
}

// Agent holds the settings of an agent-mode run (FR-011, FR-033).
type Agent struct {
	WorkDir        string // real path, checked against the key's folders (FR-011.11)
	Folder         string // real path of the agent folder of the key that WorkDir is inside
	Tools          []string
	PermissionMode string
	MaxBudgetUSD   float64
	Sandbox        string // codex sandbox mode of the key (FR-033.2)
}

// EventKind is the kind of an Event.
type EventKind int

// Event kinds.
const (
	// EventStarted: the CLI started and reported its version.
	EventStarted EventKind = iota
	// EventOutput: the model sent output. A stream may send HTTP 200 now (FR-002.5). Usage, when
	// set, is the usage at the start of the reply.
	EventOutput
	// EventText: a text block of the reply starts, grows, or ends (FR-002.2).
	EventText
	// EventRateLimit: the CLI reported the plan status.
	EventRateLimit
)

// Event is one event of the shared event model.
type Event struct {
	Kind      EventKind
	Version   string               // EventStarted
	Effort    string               // EventStarted: the effort level when it is not the requested one (FR-036.4)
	Usage     *Usage               // EventOutput
	Text      streamjson.TextEvent // EventText
	RateLimit *RateLimit           // EventRateLimit
}

// Usage holds the token counts of a run in Messages API terms.
type Usage = streamjson.Usage

// RateLimit is the plan status of a run.
type RateLimit struct {
	Status         string // "allowed", "allowed_warning", or a refusal such as "rejected"
	ResetsAt       int64  // Unix seconds, 0 when not known
	IsUsingOverage bool   // the run used paid usage (FR-024.1)
}

// Outcome is the end of one run.
type Outcome struct {
	Version  string
	ExitCode int // -1 when a signal ended the process or it did not start
	Stderr   string
	Duration time.Duration // process time, without modeltap's preparation (NFR-001.1)

	// Err is set when the run ended early: one of the errors above, a *streamjson.InitError, or
	// another error of the process or its output.
	Err error
	// Failure is set when the run ended without a successful result (FR-012.3 to FR-012.5,
	// FR-012.11).
	Failure *api.Error
	// PlanLimit is set when the failure is a plan limit that pauses new runs of the backend until
	// the reset time (FR-022.1, FR-034.2).
	PlanLimit bool

	RateLimit *RateLimit // the last plan status
	Usage     Usage
	CostUSD   float64

	Texts          []string        // the text blocks of the reply (FR-002.8, FR-002.9)
	StreamedBlocks int             // text blocks that arrived as deltas
	FinalText      string          // the final result text (FR-011.8)
	Structured     json.RawMessage // structured output (FR-006.4, FR-007.9)
	StopReason     string          // FR-001.7
	Denied         []string        // actions that the CLI or its tool hook denied (FR-030.7)
	Effort         string          // the effort level of the run when it is not the requested one (FR-036.4)
	Image          *Image          // the image of an image run (FR-038)
}

// Image is an image that a run made.
type Image struct {
	MediaType string
	Data      []byte
}

// EffortLevels returns the effort levels to try for the requested one: the level itself, then the
// other levels, nearest first and the higher one before the lower one (FR-036.4).
func EffortLevels(effort string) []string {
	out := []string{effort}
	i := slices.Index(api.Efforts, effort)
	if i < 0 {
		return out
	}
	for d := 1; d < len(api.Efforts); d++ {
		if i+d < len(api.Efforts) {
			out = append(out, api.Efforts[i+d])
		}
		if i-d >= 0 {
			out = append(out, api.Efforts[i-d])
		}
	}
	return out
}

// RetryAfter is the time until the reset of rl in seconds, at least 1, or 60 without a reset time.
func RetryAfter(rl *RateLimit, now time.Time) int {
	if rl == nil || rl.ResetsAt == 0 {
		return 60
	}
	return max(1, int(time.Unix(rl.ResetsAt, 0).Sub(now).Seconds()+0.999))
}

// CleanStale runs the stale-run cleanup of each backend (FR-013.4), with claude last: the claude
// cleanup deletes every folder left in the runs folder, so the other backends must find the process
// groups of their run folders first.
func CleanStale(backends map[string]Backend) int {
	names := make([]string, 0, len(backends))
	for n := range backends {
		if n != "claude" {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	if _, ok := backends["claude"]; ok {
		names = append(names, "claude")
	}
	n := 0
	for _, name := range names {
		n += backends[name].CleanStale()
	}
	return n
}

// AgentChecker is a backend that checks an agent-mode request before it waits for a run slot, for
// example the canary gate and the folder check of FR-033.4 and FR-033.5. folder is the agent folder of the key that
// workDir is inside. Both are real paths.
type AgentChecker interface {
	CheckAgent(folder, workDir string) *api.Error
}

// ImageMaker is a backend whose models can make images (FR-038.1).
type ImageMaker interface {
	MakesImages() bool
}

// SchemaChecker is a backend that checks a reply schema before it waits for a run slot (FR-031.3).
type SchemaChecker interface {
	CheckSchema(schema []byte) *api.Error
}

// ConfigFile returns the first of names that exists in dir or in a folder above it, as a path, or "". The
// search goes up to the repository root and to folder, the agent folder of the key, whichever is higher. A
// CLI can stop at another place, for example at the .git file of a submodule, so the search looks at all of them.
// Outside a repository it ends at folder, so that a home folder with the owner's own CLI settings does not refuse
// every folder below it (FR-033.5).
func ConfigFile(folder, dir string, names []string) string {
	var chain []string
	end := 0 // the index of the highest folder to look at
	repo := false
	for d := dir; ; {
		if d == folder {
			end = max(end, len(chain))
		}
		if st, err := os.Lstat(filepath.Join(d, ".git")); err == nil && !repo {
			end = max(end, len(chain))
			repo = st.IsDir()
		}
		chain = append(chain, d)
		up := filepath.Dir(d)
		if up == d {
			break
		}
		d = up
	}
	for _, d := range chain[:end+1] {
		for _, n := range names {
			if _, err := os.Lstat(filepath.Join(d, n)); err == nil {
				return filepath.Join(d, n)
			}
		}
	}
	return ""
}

// Canary is the record of the CLI versions that passed the agent canary of NFR-009.4, by backend.
// scripts/canary.py writes it to canary.json in the data folder.
type Canary map[string]string

// ReadCanary reads the canary record. A missing or broken file is an empty record.
func ReadCanary(path string) Canary {
	b, err := os.ReadFile(path)
	if err != nil {
		return Canary{}
	}
	c := Canary{}
	if json.Unmarshal(b, &c) != nil {
		return Canary{}
	}
	return c
}
