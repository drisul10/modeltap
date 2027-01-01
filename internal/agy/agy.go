// Package agy runs requests on the agy CLI with the owner's Google login (FR-028, FR-029). Each
// request starts one `agy -p ""` process with stream-json input and output, in the agy home that
// modeltap owns. A PreToolUse hook that runs `modeltap hook agy` gates every tool call, and
// the runner stops a run after a tool that ran without the policy's permission (FR-029.3).
package agy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"modeltap/internal/api"
	"modeltap/internal/backend"
	"modeltap/internal/proc"
	"modeltap/internal/prompt"
	"modeltap/internal/signin"
	"modeltap/internal/streamjson"
	"modeltap/internal/sys"
)

// Config is what the agy backend needs from the modeltap config.
type Config struct {
	Path         string // absolute path (FR-028.1)
	Home         string // HOME of every run (FR-028.2)
	Account      string // the account name, for example agy-team, or "" (FR-040)
	Shared       bool   // use the sign-in that the owner has outside of Home (FR-044.3)
	EnvAllowlist []string
	// RunsDir holds the agy run folders. It is outside the home, under TMPDIR, because agy loads
	// rules, skills, and hooks from the folders above its working folder. CleanStale deletes
	// every folder in it, so no other program may use it.
	RunsDir string
	// HookCommand is the absolute path of the modeltap executable, which agy starts as the PreToolUse
	// hook `modeltap hook agy`.
	HookCommand  string
	CancelGrace  time.Duration
	MaxLineBytes int
	CanaryFile   string        // the canary record of NFR-009.4 (FR-033.4)
	CleanTimeout time.Duration // limit of one `agy conversations clean`
	Log          *slog.Logger
}

// Agy is the agy backend.
type Agy struct {
	cfg     Config
	version string       // installed version, from `agy --version`
	cleans  atomic.Int64 // conversation deletions that run
}

// New returns the agy backend.
func New(cfg Config) *Agy {
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if cfg.MaxLineBytes <= 0 {
		cfg.MaxLineBytes = 32 << 20
	}
	if cfg.CleanTimeout <= 0 {
		cfg.CleanTimeout = 15 * time.Second
	}
	return &Agy{cfg: cfg}
}

// Name returns "agy", or the name of the account.
func (a *Agy) Name() string {
	if a.cfg.Account != "" {
		return a.cfg.Account
	}
	return "agy"
}

// Encode renders the prompt blocks (FR-029.4, FR-032).
func (a *Agy) Encode(_ context.Context, blocks []prompt.Block) ([]byte, error) {
	return encode(blocks)
}

// CleanStale ends the agy runs of an earlier modeltap process and deletes their run folders
// (FR-013.4, FR-028.8).
func (a *Agy) CleanStale() int { return proc.CleanStale(a.cfg.RunsDir, a.cfg.Log) }

// SetVersion records the installed agy version. The agy stream does not report it, so the server
// headers (FR-030.9) and the canary gate (FR-033.4) use this value.
func (a *Agy) SetVersion(v string) { a.version = v }

// Env returns the child environment (FR-028.2, FR-028.3). policy names the policy file of the run
// for the hook.
func (a *Agy) Env(policy string, extra []string) []string {
	set := map[string]string{}
	home := a.cfg.Home
	if a.cfg.Shared {
		home = userHome()
	} else if a.cfg.Account != "" || UsesFile(a.cfg.Home) {
		set[FileLogin] = "1" // FR-040.3, FR-044.3
	}
	sys.SetHome(set, home)
	if policy != "" {
		set[PolicyEnv] = policy
	}
	return backend.ChildEnv(os.Environ(), a.cfg.EnvAllowlist, backend.AgyRemovedEnv, set, extra)
}

// FileLogin makes agy use the sign-in in its data folder. The other place for it is one entry per user
// of the computer, which cannot hold more than one account.
const FileLogin = "AGY_CLI_FORCE_FILE_TOKEN_STORAGE"

// UsesFile reports whether the sign-in of an agy home is in its data folder: when the folder is a link,
// and always outside of macOS, where a service cannot rely on a key store of the desktop.
func UsesFile(home string) bool { return runtime.GOOS != "darwin" || signin.AgyLinked(home) }

// userHome is the home folder of the owner.
func userHome() string {
	h, _ := os.UserHomeDir()
	return h
}

// command returns the arguments of an agy command. With the shared sign-in, agy runs in the home folder
// of the owner and gets the folder of modeltap for its settings and its data (FR-044.3).
func (a *Agy) command(args ...string) []string {
	if a.cfg.Shared {
		return append([]string{"--gemini_dir=" + filepath.Join(a.cfg.Home, ".gemini")}, args...)
	}
	return args
}

// homeConfig returns a global configuration that agy would load into a run, or "" (NFR-009.3).
func (a *Agy) homeConfig() string {
	if f := HomeConfig(a.cfg.Home); f != "" || !a.cfg.Shared {
		return f
	}
	return RootConfig(userHome())
}

// loginError tells the owner how to sign in to the home or the account.
func (a *Agy) loginError() *api.Error {
	if a.cfg.Account == "" && (a.cfg.Shared || signin.AgyLinked(a.cfg.Home)) {
		return &api.Error{Status: 500, Type: api.APIError, NoRetry: true,
			Message: fmt.Sprintf("agy is not signed in. Sign in once in a terminal with `%s login`, then retry", a.cfg.Path)}
	}
	return loginError(a.cfg.Account, a.cfg.Home, a.cfg.Path)
}

// Drain waits until the conversation deletions of ended runs are done, at most for d. It reports
// whether all of them ended.
func (a *Agy) Drain(d time.Duration) bool {
	deadline := time.Now().Add(d)
	for a.cleans.Load() > 0 {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
	return true
}

// sessionSettings are the session settings of FR-028.5. agentMode plan is also used in agent mode,
// because the live agent canary ran with it.
const sessionSettings = `{"agentMode":"plan","allowNonWorkspaceAccess":false,"useG1Credits":false}`

// args builds the command line (FR-028.1, FR-028.5, FR-028.8, FR-030.5, FR-031.4). `-p ""` must
// come before the format flags. The log file puts the run folder on the command line, so
// that CleanStale finds the run of an earlier modeltap process.
func args(req *backend.Request, dir string) []string {
	a := []string{"-p", "", "--input-format", "stream-json", "--output-format", "stream-json", "--disable-slash-commands", "--model", req.Model}
	if req.Effort != "" {
		a = append(a, "--effort", req.Effort)
	}
	if len(req.Schema) > 0 {
		a = append(a, "--json-schema", string(req.Schema))
	}
	return append(a, "--settings", sessionSettings, "--log-file", filepath.Join(dir, "agy.log"))
}

// repositoryAbove returns agy settings that apply to the run folders because they are in a repository, or "". In a
// shared temporary folder, another user can make both. Without a repository, agy looks only at its working folder.
func repositoryAbove(dir string) string {
	for d := dir; ; {
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
			return backend.ConfigFile(dir, dir, ConfigNames)
		}
		up := filepath.Dir(d)
		if up == d {
			return ""
		}
		d = up
	}
}

// instructionMarker is the element around the system text of an agent run.
var instructionMarker = regexp.MustCompile(`(?i)<(/?instructions\b)`)

// include is the start of a file that agy adds to its rules, such as @[label](path) or @./path.
var include = regexp.MustCompile(`@([\[./~])`)

// noIncludes keeps the system text of a client from naming files that agy adds to it (FR-049.4).
func noIncludes(s string) string { return include.ReplaceAllString(s, "@ $1") }

// errStopped ends a run whose failure modeltap already recorded.
var errStopped = errors.New("modeltap stopped the agy run")

// levelSuffix is the effort level at the end of an agy model name, such as gemini-4-neon-low.
var levelSuffix = regexp.MustCompile(`-(low|medium|high|xhigh|max)$`)

// noLevelText is the refusal of agy for an effort level that the model does not have. It comes
// before any model call.
var noLevelText = regexp.MustCompile(`has no "[a-z]+" effort \(available: ([a-z, ]+)\)`)

// Run runs one request. agy refuses --effort together with a model name that ends with a level, so
// the requested level replaces the one in the name. When the model does not have the level, modeltap
// starts agy again with the nearest one (FR-036.4).
func (a *Agy) Run(ctx context.Context, req *backend.Request, onEvent func(backend.Event)) *backend.Outcome {
	if req.Effort == "" {
		return a.run(ctx, req, onEvent)
	}
	q := *req
	q.Model = levelSuffix.ReplaceAllString(req.Model, "")
	out := a.run(ctx, &q, onEvent)
	if out.Failure == nil {
		return out
	}
	m := noLevelText.FindStringSubmatch(out.Failure.Message)
	if m == nil {
		return out
	}
	have := strings.Split(m[1], ", ")
	for _, level := range backend.EffortLevels(req.Effort) {
		if !slices.Contains(have, level) {
			continue
		}
		spent := out.Duration
		q.Effort = level
		out = a.run(ctx, &q, func(e backend.Event) {
			if e.Kind == backend.EventStarted {
				e.Effort = level
			}
			if onEvent != nil {
				onEvent(e)
			}
		})
		out.Duration += spent
		out.Effort = level
		return out
	}
	return out
}

// MakesImages reports that agy models can make images (FR-038.1).
func (a *Agy) MakesImages() bool { return true }

// run starts agy once.
func (a *Agy) run(ctx context.Context, req *backend.Request, onEvent func(backend.Event)) *backend.Outcome {
	out := &backend.Outcome{ExitCode: -1, Version: a.version}
	emit := func(e backend.Event) {
		if onEvent != nil {
			onEvent(e)
		}
	}
	if runtime.GOOS == "windows" { // FR-047.7: agy runs a tool when its hook fails, and the hook is a sh command
		out.Failure = api.Errorf(400, api.InvalidRequest, "agy models do not run on Windows yet, because modeltap cannot check the tool calls of agy there")
		return out
	}
	if a.cfg.HookCommand == "" {
		out.Err = errors.New("agy runs need the path of the modeltap executable for the tool hook")
		return out
	}
	if f := a.homeConfig(); f != "" { // NFR-009.3, before any start
		a.cfg.Log.Error("agy run refused: the agy home has a global configuration", "id", req.ID, "file", f)
		out.Failure = homeFailure(f, a.cfg.Shared)
		return out
	}
	if name := configuredMCPServer(a.cfg.Home); name != "" { // FR-029.5, before any start
		a.cfg.Log.Error("agy run refused: the agy home configures an MCP server", "id", req.ID, "server", name)
		out.Failure = mcpFailure(name)
		return out
	}
	dir, err := proc.MakeRunDir(a.cfg.RunsDir, req.ID)
	if err != nil {
		out.Err = err
		return out
	}
	defer os.RemoveAll(dir) // FR-029.1
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		out.Err = err
		return out
	}
	if f := repositoryAbove(filepath.Dir(real)); f != "" {
		a.cfg.Log.Error("agy run refused: a folder above the run folder has agy settings", "id", req.ID, "file", f)
		out.Failure = &api.Error{Status: 500, Type: api.APIError, NoRetry: true,
			Message: fmt.Sprintf("agy would load %s, which is above the run folder of modeltap. Remove it to run agy requests", f)}
		return out
	}
	text, files, err := materialize(real, req.Input)
	if err != nil {
		out.Err = err
		return out
	}
	pol := &Policy{Mode: ModePure, Root: real, Finish: len(req.Schema) > 0, Files: files}
	work := real
	if g := req.Agent; g != nil {
		pol.Mode, pol.Root, pol.Folder, pol.Tools = ModeAgent, g.WorkDir, g.WorkDir, g.Tools
		work = g.WorkDir
		// No GEMINI.md may go into the owner's folder (FR-033.5), so the system text leads the
		// prompt in agent mode.
		if s := strings.TrimSpace(req.System); s != "" {
			text = "<instructions>\n" + s + "\n</instructions>\n\n" + instructionMarker.ReplaceAllString(text, "&lt;$1") // FR-049.3
		}
		if err := writeGlobalHook(a.cfg.Home, a.cfg.HookCommand); err != nil { // FR-033.3
			out.Err = err
			return out
		}
	} else if req.Image { // FR-038.7: the image tools, in the run folder
		pol.Mode, pol.Folder, pol.Tools, pol.Image = ModeAgent, real, imageTools, true
	}
	if req.Agent != nil {
		// The system text is in the prompt.
	} else if err := proc.WriteFile(filepath.Join(real, "GEMINI.md"), []byte(noIncludes(req.System))); err != nil { // FR-029.1
		out.Err = err
		return out
	}
	policy := filepath.Join(real, policyFile)
	if err := writePolicy(policy, pol); err != nil {
		out.Err = err
		return out
	}
	if req.Agent == nil {
		if err := writeWorkspaceHook(real, a.cfg.HookCommand, policy); err != nil { // FR-029.2
			out.Err = err
			return out
		}
	}
	p, err := proc.Start(ctx, proc.Spec{Path: a.cfg.Path, Args: a.command(args(req, dir)...), Dir: work, Env: a.Env(policy, req.ExtraEnv),
		RunDir: dir, Timeout: req.Timeout, Idle: req.Idle, CancelGrace: a.cfg.CancelGrace})
	if err != nil {
		out.Err = err
		return out
	}
	r := &agyRun{a: a, req: req, emit: emit, p: p, out: out, pol: pol}
	defer func() { // FR-028.6: also after a failed run
		for _, id := range append([]string{r.conv}, r.subs...) {
			a.clean(id)
		}
	}()
	// FR-029.4: one stream-json user message with text blocks only. Standard input then closes,
	// which ends the input of print mode.
	line, _ := json.Marshal(map[string]any{"event": "user", "message": map[string]any{"role": "user",
		"content": []map[string]any{{"type": "text", "text": text}}}})
	go func() {
		p.Stdin.Write(append(line, '\n'))
		p.Stdin.Close()
	}()
	for l := range proc.ReadLines(p.Stdout, a.cfg.MaxLineBytes, p) {
		r.handle(l)
	}
	res, reason := p.Wait()
	if r.kill != nil {
		r.kill.Stop()
	}
	if !r.resAt.IsZero() {
		// The time that agy took to exit after its result counts as process time (NFR-011.1).
		a.cfg.Log.Info("agy run ended", "id", req.ID, "exit_after_result_ms", time.Since(r.resAt).Milliseconds(), "exit_code", res.ExitCode)
	}
	out.ExitCode, out.Stderr, out.Duration = res.ExitCode, res.Stderr, res.Duration
	switch {
	case reason == nil, errors.Is(reason, errStopped):
	default:
		out.Err = reason
	}
	r.finish()
	return out
}

// convID is the form of an agy conversation ID. Only such an ID goes to `agy conversations clean`,
// because the command without an ID cleans by age and size.
var convID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// clean deletes the conversation of a run in the background (FR-028.6, NFR-010.1), so that the
// reply does not wait for a second agy start (NFR-011.1).
func (a *Agy) clean(id string) {
	if !convID.MatchString(id) {
		a.cfg.Log.Info("the agy run reported no conversation ID, so no conversation was deleted", "conversation", id)
		return
	}
	a.cleans.Add(1)
	go func() {
		defer a.cleans.Add(-1)
		ctx, cancel := context.WithTimeout(context.Background(), a.cfg.CleanTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, a.cfg.Path, a.command("conversations", "clean", "--yes", id)...)
		cmd.Env = a.Env("", nil)
		cmd.Dir = a.cfg.Home
		sys.KillOnCancel(cmd)
		cmd.WaitDelay = time.Second
		b, err := cmd.CombinedOutput()
		if err != nil {
			a.cfg.Log.Warn("could not delete the agy conversation", "conversation", id, "error", err.Error(), "output", lastLine(string(b)))
			return
		}
		// agy leaves the folder with the transcript and the images of the conversation (NFR-010.1).
		if err := os.RemoveAll(a.brainDir(id)); err != nil {
			a.cfg.Log.Warn("could not delete the agy conversation folder", "conversation", id, "error", err.Error())
		}
		a.cfg.Log.Debug("deleted the agy conversation", "conversation", id)
	}()
}

// event is one stream-json line of agy.
type event struct {
	Event          string `json:"event"`
	ConversationID string `json:"conversation_id"`
	Init           *struct {
		Model      string          `json:"model"`
		Cwd        string          `json:"cwd"`
		MCPServers json.RawMessage `json:"mcp_servers"` // not in a recording: the name is a guess
	} `json:"init"`
	StepUpdate *step   `json:"step_update"`
	Result     *result `json:"result"`
}

type step struct {
	ConversationID string `json:"conversation_id"`
	StepIndex      int    `json:"step_index"`
	State          string `json:"state"` // ACTIVE, DONE, or ERROR
	StepType       string `json:"step_type"`
	ToolName       string `json:"tool_name"`
	TextDelta      string `json:"text_delta"`
	SubagentInfo   *struct {
		Subagents []struct {
			TypeName       string `json:"type_name"`
			ConversationID string `json:"conversation_id"`
		} `json:"subagents"`
	} `json:"subagent_info"`
	ToolInfo *struct {
		Name       string         `json:"name"`
		Parameters map[string]any `json:"parameters"`
		Error      *struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	} `json:"tool_info"`
}

type result struct {
	ConversationID   string          `json:"conversation_id"`
	Status           string          `json:"status"` // SUCCESS or ERROR
	Response         string          `json:"response"`
	Error            string          `json:"error"`
	StructuredOutput json.RawMessage `json:"structured_output"`
	Usage            *struct {
		InputTokens     int64 `json:"input_tokens"`
		OutputTokens    int64 `json:"output_tokens"` // includes the thinking tokens
		ThinkingTokens  int64 `json:"thinking_tokens"`
		CacheReadTokens int64 `json:"cache_read_tokens"`
	} `json:"usage"`
	DeniedActions []struct {
		Action      string `json:"action"`
		DisplayName string `json:"display_name"`
	} `json:"denied_actions"`
}

// agyRun is the state of one run.
type agyRun struct {
	a      *Agy
	req    *backend.Request
	emit   func(backend.Event)
	p      *proc.Proc
	out    *backend.Outcome
	pol    *Policy
	tr     tracker
	conv   string
	subs   []string // conversations of the sub-agents of an image run
	output bool
	res    *result
	resAt  time.Time // when the result line arrived
	denied []string
	kill   *time.Timer
}

func (r *agyRun) fail(e *api.Error) {
	if r.out.Failure == nil {
		r.out.Failure = e
	}
	r.p.Stop(errStopped)
}

func (r *agyRun) handle(line []byte) {
	var ev event
	if err := json.Unmarshal(line, &ev); err != nil {
		r.a.cfg.Log.Debug("skipped an agy line that does not parse", "id", r.req.ID, "bytes", len(line))
		return
	}
	if r.conv == "" {
		r.conv = ev.ConversationID
	}
	if r.out.Failure != nil {
		// The run is stopping. Later lines only give the conversation ID for the deletion.
		if r.conv == "" && ev.Result != nil {
			r.conv = ev.Result.ConversationID
		}
		return
	}
	switch ev.Event {
	case "init":
		r.emit(backend.Event{Kind: backend.EventStarted, Version: r.a.version})
		if ev.Init != nil {
			if name := firstName(ev.Init.MCPServers); name != "" { // FR-029.5
				r.a.cfg.Log.Error("agy run stopped: an MCP server started", "id", r.req.ID, "server", name)
				r.fail(mcpFailure(name))
			}
		}
	case "step_update":
		if s := ev.StepUpdate; s != nil {
			if r.conv == "" {
				r.conv = s.ConversationID
			}
			r.step(s)
		}
	case "result":
		if ev.Result == nil {
			return
		}
		r.res, r.resAt = ev.Result, time.Now()
		if r.conv == "" {
			r.conv = ev.Result.ConversationID
		}
		r.tr.closeOpen(r.emit)
		// The reply is complete. A process that does not exit on its own does not hold it up.
		r.kill = time.AfterFunc(time.Second, r.p.Kill)
	}
}

func (r *agyRun) step(s *step) {
	switch s.StepType {
	case "user_input", "system_message":
		return
	case "agent_response":
		// A thinking_delta is not text. Its tokens are in the output count (FR-030.3).
		if s.TextDelta != "" {
			if !r.output {
				r.output = true
				r.emit(backend.Event{Kind: backend.EventOutput})
			}
			r.tr.delta(s.StepIndex, s.TextDelta, r.emit) // FR-030.1
		}
		if s.State == "DONE" || s.State == "ERROR" {
			r.tr.stop(s.StepIndex, r.emit)
		}
		return
	}
	// Every other step is a tool, named by tool_name, or by the step type as for finish.
	name := s.ToolName
	var params map[string]any
	if s.ToolInfo != nil {
		if name == "" {
			name = s.ToolInfo.Name
		}
		params = s.ToolInfo.Parameters
	}
	if name == "" {
		name = s.StepType
	}
	calls := []map[string]any{params}
	if s.SubagentInfo != nil && len(s.SubagentInfo.Subagents) > 0 {
		calls = nil // one check for each sub-agent
		for _, sub := range s.SubagentInfo.Subagents {
			calls = append(calls, map[string]any{"TypeName": sub.TypeName})
			if id := sub.ConversationID; id != "" && id != r.conv && !slices.Contains(r.subs, id) {
				r.subs = append(r.subs, id)
			}
		}
	}
	switch s.State {
	case "DONE":
		// FR-029.3, FR-033.3: agy runs a tool when its hook fails, so a tool that ran is
		// checked again against the policy of the run.
		for _, call := range calls {
			if ok, why := r.pol.Decide(name, call); !ok {
				r.a.cfg.Log.Error("agy run stopped: a tool ran that the policy does not allow", "id", r.req.ID, "tool", name, "reason", why)
				r.fail(&api.Error{Status: 500, Type: api.APIError, NoRetry: true,
					Message: fmt.Sprintf("the agy run ran the tool %q, which modeltap does not allow in this mode", name)})
				return
			}
		}
	case "ERROR":
		if s.ToolInfo != nil && s.ToolInfo.Error != nil && strings.Contains(strings.ToLower(s.ToolInfo.Error.Message), "denied") {
			r.addDenied(name)
		}
	}
}

func (r *agyRun) addDenied(name string) {
	for _, d := range r.denied {
		if d == name {
			return
		}
	}
	r.denied = append(r.denied, name)
}

// finish fills the outcome after the process ended.
func (r *agyRun) finish() {
	out := r.out
	r.tr.closeOpen(r.emit)
	out.Texts, out.StreamedBlocks = r.tr.result()
	out.StopReason = "end_turn"
	if res := r.res; res != nil {
		if u := res.Usage; u != nil {
			// FR-030.3: agy counts the input without the cache reads, and the output with the thinking.
			out.Usage = backend.Usage{InputTokens: u.InputTokens, CacheReadInputTokens: u.CacheReadTokens, OutputTokens: u.OutputTokens}
		}
		out.FinalText = res.Response // FR-011.8, FR-033.1
		if len(out.Texts) == 0 && res.Response != "" {
			out.Texts = []string{res.Response} // a reply without deltas (FR-002.9)
		}
		if len(res.StructuredOutput) > 0 && string(res.StructuredOutput) != "null" {
			out.Structured = res.StructuredOutput // FR-031.4
		}
		for _, d := range res.DeniedActions {
			r.addDenied(d.Action) // FR-030.7
		}
	}
	out.Denied = r.denied
	if r.req.Image {
		out.Image = r.a.image(append([]string{r.conv}, r.subs...)) // FR-038.7
	}
	if out.Err != nil || out.Failure != nil {
		return
	}
	switch {
	case r.res == nil:
		r.a.cfg.Log.Error("agy ended without a result", "id", r.req.ID, "exit_code", out.ExitCode, "stderr_tail", out.Stderr)
		if signInText.MatchString(out.Stderr) {
			out.Failure = r.a.loginError() // FR-028.7
			return
		}
		out.Failure = &api.Error{Status: 500, Type: api.APIError, Message: "the agy process ended without a result"}
	case r.res.Status != "SUCCESS":
		r.a.cfg.Log.Error("agy result has an error status", "id", r.req.ID, "status", r.res.Status, "error", r.res.Error)
		out.Failure, out.RateLimit, out.PlanLimit = resultFailure(r.res.Status, r.res.Error, r.a.loginError(), time.Now())
	}
}

// tracker numbers the agent responses with text as text blocks from 0 (FR-030.1).
type tracker struct {
	index  map[int]int // step index -> block
	texts  []strings.Builder
	open   int
	isOpen bool
}

func (t *tracker) delta(step int, s string, emit func(backend.Event)) {
	if t.index == nil {
		t.index = map[int]int{}
	}
	i, ok := t.index[step]
	if !ok {
		t.closeOpen(emit)
		i = len(t.texts)
		t.index[step] = i
		t.texts = append(t.texts, strings.Builder{})
		t.open, t.isOpen = i, true
		emit(backend.Event{Kind: backend.EventText, Text: streamjson.TextEvent{Kind: streamjson.TextStart, Index: i}})
	}
	if !t.isOpen || t.open != i {
		return // a closed block gets no more text
	}
	t.texts[i].WriteString(s)
	emit(backend.Event{Kind: backend.EventText, Text: streamjson.TextEvent{Kind: streamjson.TextDelta, Index: i, Text: s}})
}

func (t *tracker) stop(step int, emit func(backend.Event)) {
	if i, ok := t.index[step]; ok && t.isOpen && t.open == i {
		t.closeOpen(emit)
	}
}

func (t *tracker) closeOpen(emit func(backend.Event)) {
	if t.isOpen {
		t.isOpen = false
		emit(backend.Event{Kind: backend.EventText, Text: streamjson.TextEvent{Kind: streamjson.TextStop, Index: t.open}})
	}
}

func (t *tracker) result() ([]string, int) {
	out := make([]string, len(t.texts))
	for i := range t.texts {
		out[i] = t.texts[i].String()
	}
	return out, len(out)
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}
