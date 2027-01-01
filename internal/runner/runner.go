// Package runner starts one `claude -p` process per request (FR-003, FR-004, FR-013).
package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"modeltap/internal/streamjson"
	"modeltap/internal/sys"
)

// Config is what the runner needs from the modeltap config.
type Config struct {
	ClaudePath   string   // absolute path (FR-003.1)
	ProfileDir   string   // "" leaves CLAUDE_CONFIG_DIR unset (FR-003.2)
	EnvAllowlist []string // FR-003.3
	RunsDir      string
	CancelGrace  time.Duration
	MaxLineBytes int
	Log          *slog.Logger
}

// Spec describes one pure-mode run.
type Spec struct {
	ID         string
	Model      string
	Effort     string
	JSONSchema []byte
	System     string
	Stdin      []byte
	ExtraEnv   []string // KEY=VALUE, for example CLAUDE_CODE_DISABLE_THINKING=1
	Timeout    time.Duration
	Idle       time.Duration
	Agent      *Agent // nil for pure mode
}

// Agent holds the settings of an agent-mode run (FR-011).
type Agent struct {
	WorkDir        string // real path, checked against the key's folders (FR-011.11)
	Tools          []string
	PermissionMode string
	MaxBudgetUSD   float64
}

// Result describes how the process ended.
type Result struct {
	ExitCode int // -1 when a signal ended it
	Stderr   string
	Duration time.Duration // from the process start to its end, without modeltap's preparation
}

// Errors that end a run early.
var (
	ErrTimeout  = errors.New("the run passed its time limit")
	ErrIdle     = errors.New("the run sent no output within the idle limit")
	ErrCanceled = errors.New("the run was cancelled")
)

// RemovedEnv are never given to a run, even when the allowlist names them (FR-003.4).
var RemovedEnv = []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL", "CLAUDE_CODE_OAUTH_TOKEN", "CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT", "CLAUDE_CONFIG_DIR"}

// Runner starts runs.
type Runner struct {
	cfg Config
}

// New returns a runner.
func New(cfg Config) *Runner {
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if cfg.CancelGrace <= 0 {
		cfg.CancelGrace = 3 * time.Second
	}
	return &Runner{cfg: cfg}
}

// Args returns the pure-mode arguments that live runs confirmed (FR-004.1, FR-004.2, FR-006),
// or the agent-mode arguments when s.Agent is set.
func Args(dir string, s Spec) []string {
	if s.Agent != nil {
		return agentArgs(dir, s)
	}
	a := []string{
		"-p",
		"--input-format", "stream-json", "--output-format", "stream-json", "--verbose", "--include-partial-messages",
		"--safe-mode", "--setting-sources", "",
		"--tools", "", "--strict-mcp-config", "--disable-slash-commands", "--no-session-persistence",
		"--system-prompt-file", filepath.Join(dir, "system.txt"),
		"--model", s.Model,
	}
	if s.Effort != "" {
		a = append(a, "--effort", s.Effort)
	}
	if len(s.JSONSchema) > 0 {
		a = append(a, "--json-schema", string(s.JSONSchema))
	}
	return a
}

// agentArgs keeps the owner's and the folder's configuration off (FR-011.5, FR-011.6), confines the
// file tools to the working folder (FR-011.14), and keeps the default system prompt (FR-011.7).
// system.txt is always on the command line, because CleanStale finds a run by it.
func agentArgs(dir string, s Spec) []string {
	g := s.Agent
	a := []string{
		"-p",
		"--input-format", "stream-json", "--output-format", "stream-json", "--verbose", "--include-partial-messages",
		"--safe-mode", "--setting-sources", "", "--restricted",
		"--tools", strings.Join(g.Tools, ","),
		"--permission-mode", g.PermissionMode, "--permission-prompts", "none",
		"--strict-mcp-config", "--disable-slash-commands", "--no-session-persistence",
		"--append-system-prompt-file", filepath.Join(dir, "system.txt"),
		"--model", s.Model,
	}
	if s.Effort != "" {
		a = append(a, "--effort", s.Effort)
	}
	if g.MaxBudgetUSD > 0 {
		a = append(a, "--max-budget-usd", strconv.FormatFloat(g.MaxBudgetUSD, 'f', -1, 64)) // FR-011.4
	}
	return a
}

// Env returns the child environment: allowlisted parent variables, without the removed ones,
// plus CLAUDE_CONFIG_DIR and the spec variables (FR-003.2, FR-003.3, FR-003.4).
func (r *Runner) Env(s Spec) []string {
	allowed := map[string]bool{}
	for _, k := range slices.Concat(sys.NeededEnv, r.cfg.EnvAllowlist) {
		allowed[sys.EnvName(k)] = true
	}
	for _, k := range RemovedEnv {
		delete(allowed, k)
	}
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if allowed[sys.EnvName(k)] {
			env = append(env, kv)
		}
	}
	if r.cfg.ProfileDir != "" {
		env = append(env, "CLAUDE_CONFIG_DIR="+r.cfg.ProfileDir)
	}
	env = append(env, "CLAUDE_CODE_DISABLE_FILE_MENTIONS=1") // FR-049.4, also set in the message
	return append(env, s.ExtraEnv...)
}

// tail keeps the last bytes of the error output (FR-012.6).
type tail struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = t.buf[len(t.buf)-t.max:]
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

// Run starts the process, writes the message to standard input, and calls onEvent for each known
// event in order. It returns after the process group has ended and the run folder is deleted.
// An error from onEvent ends the run and is returned.
func (r *Runner) Run(ctx context.Context, s Spec, onEvent func(*streamjson.Event) error) (Result, error) {
	if err := os.MkdirAll(r.cfg.RunsDir, 0o700); err != nil {
		return Result{ExitCode: -1}, err
	}
	dir := filepath.Join(r.cfg.RunsDir, s.ID)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return Result{ExitCode: -1}, err
	}
	defer os.RemoveAll(dir) // FR-004.4
	if err := os.Chmod(dir, 0o700); err != nil {
		return Result{ExitCode: -1}, err
	}
	if err := writeFile(filepath.Join(dir, "system.txt"), []byte(s.System)); err != nil {
		return Result{ExitCode: -1}, err
	}

	cmd := exec.Command(r.cfg.ClaudePath, Args(dir, s)...)
	cmd.Dir = dir
	if s.Agent != nil {
		cmd.Dir = s.Agent.WorkDir // FR-011.1
	}
	cmd.Env = r.Env(s)
	errTail := &tail{max: 4096}
	cmd.Stderr = errTail
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return Result{ExitCode: -1}, err
	}
	start := time.Now()
	run, err := sys.Start(cmd)
	if err != nil {
		return Result{ExitCode: -1}, fmt.Errorf("start claude: %w", err)
	}
	stdout, group := run.Stdout, run.Group
	defer run.Close()
	// The process group ID lets a later modeltap process end this run (FR-013.4).
	writeFile(filepath.Join(dir, "pgid"), []byte(strconv.Itoa(group.ID())))

	go func() {
		stdin.Write(s.Stdin)
		stdin.Close()
	}()

	var lastLine atomic.Int64
	lastLine.Store(time.Now().UnixNano())
	var reason atomic.Value // error
	stop := make(chan error, 1)
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		r.watch(ctx, s, run, &lastLine, stop, &reason)
	}()
	requestStop := func(err error) {
		select {
		case stop <- err:
		default:
		}
	}

	dec := streamjson.NewDecoder(stdout, r.cfg.MaxLineBytes)
read:
	for {
		ev, err := dec.Next()
		if err == io.EOF {
			break
		}
		lastLine.Store(time.Now().UnixNano())
		var se *streamjson.SyntaxError
		switch {
		case errors.As(err, &se):
			r.cfg.Log.Debug("skipped a stream-json line that does not parse", "run", s.ID, "bytes", se.Size)
		case err != nil: // ErrLineTooLong (FR-012.9) or a read error
			requestStop(err)
			io.Copy(io.Discard, stdout) // drain until the process group closes standard output
			break read
		case !ev.Known():
			r.cfg.Log.Debug("skipped a stream-json event of unknown type", "run", s.ID, "type", ev.Type) // FR-012.7
		default:
			if cbErr := onEvent(ev); cbErr != nil {
				requestStop(cbErr)
				io.Copy(io.Discard, stdout)
				break read
			}
		}
	}
	<-run.Ended
	<-watchDone
	// End any process that the run left in its group (NFR-002).
	group.Kill()

	res := Result{ExitCode: cmd.ProcessState.ExitCode(), Stderr: errTail.String(), Duration: time.Since(start)}
	if res.ExitCode != 0 {
		r.cfg.Log.Debug("claude exited", "run", s.ID, "exit_code", res.ExitCode)
	}
	if v := reason.Load(); v != nil {
		return res, v.(error)
	}
	return res, nil
}

// watch ends the run on cancel, time limit, idle limit, or a stop request (FR-013.1, FR-013.3, FR-013.6).
func (r *Runner) watch(ctx context.Context, s Spec, run *sys.Run, lastLine *atomic.Int64, stop <-chan error, reason *atomic.Value) {
	total := time.NewTimer(s.Timeout)
	defer total.Stop()
	tick := time.Duration(0)
	if s.Idle > 0 {
		tick = max(s.Idle/10, 10*time.Millisecond)
		tick = min(tick, time.Second)
	} else {
		tick = time.Hour
	}
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	var why error
	for why == nil {
		select {
		case <-run.Ended:
			return
		case <-ctx.Done():
			why = ErrCanceled
		case <-total.C:
			why = ErrTimeout
		case err := <-stop:
			why = err
		case <-ticker.C:
			if s.Idle > 0 && time.Since(time.Unix(0, lastLine.Load())) > s.Idle {
				why = ErrIdle
			}
		}
	}
	reason.Store(why)
	run.End(r.cfg.CancelGrace)
}

func writeFile(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// CleanStale ends the run processes that an earlier modeltap process left, and deletes their run
// folders (FR-013.4). It returns the number of process groups that it ended.
func (r *Runner) CleanStale() int {
	ents, err := os.ReadDir(r.cfg.RunsDir)
	if err != nil {
		return 0
	}
	ended := 0
	for _, e := range ents {
		if !e.IsDir() {
			continue // only run folders; other files stay
		}
		dir := filepath.Join(r.cfg.RunsDir, e.Name())
		if b, err := os.ReadFile(filepath.Join(dir, "pgid")); err == nil {
			if pgid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && sys.KillStale(pgid, filepath.Join(dir, "system.txt")) {
				ended++
				r.cfg.Log.Warn("ended a run process from an earlier modeltap process", "pgid", pgid, "run", e.Name())
			}
		}
		os.RemoveAll(dir)
	}
	return ended
}
