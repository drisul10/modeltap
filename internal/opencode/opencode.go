// Package opencode runs requests on the OpenCode CLI (FR-037). Each request starts one
// `opencode run --format json` process with a private server, in the OpenCode home that modeltap owns.
// The config of the run denies every tool and sets the system prompt. The session is deleted after
// the run.
package opencode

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
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"modeltap/internal/api"
	"modeltap/internal/backend"
	"modeltap/internal/codex"
	"modeltap/internal/proc"
	"modeltap/internal/prompt"
	"modeltap/internal/streamjson"
	"modeltap/internal/sys"
)

// Config is what the opencode backend needs from the modeltap config.
type Config struct {
	Path         string // absolute path (FR-037.1)
	Home         string // HOME of every run (FR-037.2)
	Provider     string // the provider of a model name without one (FR-036.2)
	EnvAllowlist []string
	RunsDir      string // the modeltap runs folder. opencode runs use its subfolder "opencode"
	CancelGrace  time.Duration
	MaxLineBytes int
	CleanTimeout time.Duration // limit of one `opencode session delete`
	Log          *slog.Logger
}

// OpenCode is the opencode backend.
type OpenCode struct {
	cfg     Config
	version string       // installed version, from `opencode --version`
	cleans  atomic.Int64 // session deletions that run
	efforts sync.Map     // model + " " + requested effort -> effort that the model has
}

// New returns the opencode backend.
func New(cfg Config) *OpenCode {
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if cfg.MaxLineBytes <= 0 {
		cfg.MaxLineBytes = 32 << 20
	}
	if cfg.CleanTimeout <= 0 {
		cfg.CleanTimeout = 15 * time.Second
	}
	return &OpenCode{cfg: cfg}
}

// Name returns "opencode".
func (o *OpenCode) Name() string { return "opencode" }

// Encode renders the prompt blocks. Images go as files, and PDF documents as their text (FR-037.8).
func (o *OpenCode) Encode(ctx context.Context, blocks []prompt.Block) ([]byte, error) {
	return codex.EncodeInput(ctx, blocks, "opencode")
}

func (o *OpenCode) runsDir() string { return filepath.Join(o.cfg.RunsDir, "opencode") }

// CleanStale ends the opencode runs of an earlier modeltap process (FR-013.4).
func (o *OpenCode) CleanStale() int { return proc.CleanStale(o.runsDir(), o.cfg.Log) }

// SetVersion records the installed version. The run output does not report it.
func (o *OpenCode) SetVersion(v string) { o.version = v }

// Env returns the child environment (FR-037.2, FR-037.3). config is the config file of the run.
func (o *OpenCode) Env(config string, extra []string) []string {
	set := map[string]string{"OPENCODE_DISABLE_AUTOUPDATE": "1", "OPENCODE_DISABLE_PROJECT_CONFIG": "1", "OPENCODE_DISABLE_CLAUDE_CODE": "1"}
	sys.SetHome(set, o.cfg.Home)
	if config != "" {
		set["OPENCODE_CONFIG"] = config
	}
	return backend.ChildEnv(os.Environ(), o.cfg.EnvAllowlist, backend.OpenCodeRemovedEnv, set, extra)
}

// Drain waits until the session deletions of ended runs are done, at most for d. It reports whether
// all of them ended.
func (o *OpenCode) Drain(d time.Duration) bool {
	deadline := time.Now().Add(d)
	for o.cleans.Load() > 0 {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
	return true
}

// agentName is the OpenCode agent of every run.
const agentName = "modeltap"

// runConfig is the OpenCode config of one run (FR-037.4): no tools, no sharing, and the system
// prompt. OpenCode replaces {file:...} and {env:...} in the text of a config file, so a client's
// system prompt could read a file of the owner. modeltap writes each "{" of a JSON string as \u007b,
// which means the same in JSON and which that replacement does not find.
func runConfig(system string) []byte {
	if strings.TrimSpace(system) == "" {
		system = "You are a helpful assistant." // an empty prompt gives the OpenCode agent prompt
	}
	quoted, _ := json.Marshal(system)
	return []byte(`{"$schema":"https://opencode.ai/config.json","share":"disabled","autoupdate":false,"permission":{"*":"deny"},` +
		`"agent":{"` + agentName + `":{"mode":"primary","permission":{"*":"deny"},"prompt":` + strings.ReplaceAll(string(quoted), "{", `\u007b`) + `}}}`)
}

// native returns the OpenCode model name, "<provider>/<model>" (FR-036.2).
func (o *OpenCode) native(model string) string {
	if strings.Contains(model, "/") {
		return model
	}
	return o.cfg.Provider + "/" + model
}

// args builds the command line (FR-037.1, FR-037.5). The title stops OpenCode from asking the model
// for one, and it puts the run folder on the command line, so that CleanStale finds the run of an
// earlier modeltap process.
func args(dir, session, model, effort string, images []string) []string {
	if effort != "" {
		model += "#" + effort
	}
	a := []string{"run", "--standalone", "--format", "json", "--archived", "--session", session, "--title", dir + "/", "--agent", agentName, "--model", model}
	for _, f := range images {
		a = append(a, "--file", f)
	}
	return a
}

// schemaNote asks for a reply that matches the schema, because `opencode run` has no schema option
// (FR-037.7).
func schemaNote(schema []byte) string {
	return "\n\nGive your whole reply as one JSON value that matches the JSON schema below. Write only the JSON value, " +
		"with no other text and no code fence.\n" + string(schema)
}

// errStopped ends a run whose failure modeltap already recorded.
var errStopped = errors.New("modeltap stopped the opencode run")

// Run runs one request. OpenCode refuses an effort level that a model does not have before it calls
// the model, so modeltap starts it again with the nearest level (FR-036.4).
func (o *OpenCode) Run(ctx context.Context, req *backend.Request, onEvent func(backend.Event)) *backend.Outcome {
	if f := HomeConfig(o.cfg.Home); f != "" { // NFR-009.3: before any start
		o.cfg.Log.Error("opencode run refused: the opencode home has a global configuration", "id", req.ID, "file", f)
		return &backend.Outcome{ExitCode: -1, Version: o.version, Failure: homeFailure(f)}
	}
	if req.Agent != nil { // FR-037.6
		return &backend.Outcome{ExitCode: -1, Version: o.version, Failure: agentFailure()}
	}
	model := o.native(req.Model)
	key := model + " " + req.Effort
	try := []string{""}
	if req.Effort != "" {
		try = append(backend.EffortLevels(req.Effort), "")
	}
	if e, ok := o.efforts.Load(key); ok {
		try = []string{e.(string)}
	}
	var spent time.Duration
	for i, effort := range try {
		out, noLevel := o.run(ctx, req, model, effort, onEvent)
		out.Duration += spent
		if !noLevel || i == len(try)-1 {
			if !noLevel && req.Effort != "" && out.Err == nil && out.Failure == nil {
				o.efforts.Store(key, effort)
			}
			return out
		}
		spent = out.Duration
	}
	return nil // not reached: there is at least one level
}

// run starts OpenCode once. noLevel reports that the model does not have the effort level.
func (o *OpenCode) run(ctx context.Context, req *backend.Request, model, effort string, onEvent func(backend.Event)) (out *backend.Outcome, noLevel bool) {
	out = &backend.Outcome{ExitCode: -1, Version: o.version, StopReason: "end_turn"}
	dir, err := proc.MakeRunDir(o.runsDir(), req.ID)
	if err != nil {
		out.Err = err
		return out, false
	}
	defer os.RemoveAll(dir)
	text, images, err := codex.Materialize(dir, req.Input)
	if err != nil {
		out.Err = err
		return out, false
	}
	system := req.System
	if len(req.Schema) > 0 {
		system += schemaNote(req.Schema)
	}
	config := filepath.Join(dir, "opencode-run.json")
	if err := proc.WriteFile(config, runConfig(system)); err != nil {
		out.Err = err
		return out, false
	}
	// modeltap picks the session ID, so that it can delete the session of a run that stopped before its
	// first output line (FR-037.5).
	session := prompt.NewID("ses_")
	// No idle limit: `opencode run` prints a text block only when it is complete, so a long reply
	// has no output for a long time. The run time limit still applies (FR-013.3).
	p, err := proc.Start(ctx, proc.Spec{Path: o.cfg.Path, Args: args(dir, session, model, effort, images), Dir: dir, Env: o.Env(config, req.ExtraEnv),
		RunDir: dir, Timeout: req.Timeout, CancelGrace: o.cfg.CancelGrace})
	if err != nil {
		out.Err = err
		return out, false
	}
	r := &run{o: o, req: req, session: session, model: model, effort: effort, p: p, out: out, emit: func(e backend.Event) {
		if onEvent != nil {
			onEvent(e)
		}
	}}
	defer func() { o.clean(r.session) }() // FR-037.5: also after a failed run
	go func() {
		io.WriteString(p.Stdin, text) // FR-037.1: the prompt goes on standard input
		p.Stdin.Close()
	}()
	for l := range proc.ReadLines(p.Stdout, o.cfg.MaxLineBytes, p) {
		r.handle(l)
	}
	res, reason := p.Wait()
	out.ExitCode, out.Stderr, out.Duration = res.ExitCode, res.Stderr, res.Duration
	if reason != nil && !errors.Is(reason, errStopped) {
		out.Err = reason
	}
	r.finish()
	return out, r.noLevel
}

// sessionID is the form of an OpenCode session ID.
var sessionID = regexp.MustCompile(`^ses_[A-Za-z0-9]+$`)

// clean deletes the session of a run in the background (FR-037.5), so that the reply does not wait
// for a second OpenCode start.
func (o *OpenCode) clean(id string) {
	o.cleans.Add(1)
	go func() {
		defer o.cleans.Add(-1)
		b, err := o.command(o.cfg.CleanTimeout, "session", "delete", "--standalone", id)
		if err != nil && !strings.Contains(string(b), "Session not found") { // the run stopped before it made one
			o.cfg.Log.Warn("could not delete the opencode session", "session", id, "error", err.Error(), "output", firstLine(string(b)))
		}
	}()
}

// command runs an OpenCode command that calls no model, in the OpenCode home.
func (o *OpenCode) command(limit time.Duration, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, o.cfg.Path, args...)
	cmd.Env = o.Env("", nil)
	cmd.Dir = o.cfg.Home
	sys.KillOnCancel(cmd)
	cmd.WaitDelay = time.Second
	return cmd.CombinedOutput()
}

// SignIn reports the sign-in state for `modeltap doctor`, without a model request. It names no account
// (FR-037.9).
func (o *OpenCode) SignIn() (string, *api.Error) {
	b, err := o.command(20*time.Second, "auth", "list", "--standalone")
	if err != nil {
		return "", &api.Error{Status: 500, Type: api.APIError, Message: fmt.Sprintf("opencode auth list failed: %v", err)}
	}
	if n := len(strings.Fields(string(b))); n == 0 || strings.Contains(string(b), "No authenticated") {
		return "", loginError(o.cfg.Home, o.cfg.Path, o.cfg.Provider)
	}
	return "signed in", nil
}

// event is one line of `opencode run --format json`.
type event struct {
	Type      string `json:"type"` // step_start, text, step_finish, retry, error, or a tool event
	SessionID string `json:"sessionID"`
	Attempt   int    `json:"attempt"`
	Part      *struct {
		Text   string  `json:"text"`
		Tool   string  `json:"tool"`
		Reason string  `json:"reason"`
		Cost   float64 `json:"cost"`
		Tokens *struct {
			Input     int64 `json:"input"`  // without the cache reads
			Output    int64 `json:"output"` // without the reasoning
			Reasoning int64 `json:"reasoning"`
			Cache     struct {
				Read  int64 `json:"read"`
				Write int64 `json:"write"`
			} `json:"cache"`
		} `json:"tokens"`
	} `json:"part"`
	Error *runError `json:"error"`
}

// run is the state of one OpenCode process.
type run struct {
	o       *OpenCode
	req     *backend.Request
	model   string
	effort  string
	emit    func(backend.Event)
	p       *proc.Proc
	out     *backend.Outcome
	session string
	started bool
	done    bool // a step finished
	noLevel bool
}

// maxAttempts is the number of tries that OpenCode gets when the provider is overloaded. OpenCode
// itself does not stop.
const maxAttempts = 3

func (r *run) fail(e *api.Error) {
	if r.out.Failure == nil {
		r.out.Failure = e
	}
	r.p.Stop(errStopped)
}

func (r *run) handle(line []byte) {
	var ev event
	if err := json.Unmarshal(line, &ev); err != nil {
		r.o.cfg.Log.Debug("skipped an opencode line that does not parse", "id", r.req.ID, "bytes", len(line))
		return
	}
	if sessionID.MatchString(ev.SessionID) {
		r.session = ev.SessionID
	}
	if r.out.Failure != nil {
		return
	}
	switch ev.Type {
	case "step_start":
		if !r.started {
			r.started = true
			if r.effort != r.req.Effort {
				r.out.Effort = or(r.effort, "default")
			}
			r.emit(backend.Event{Kind: backend.EventStarted, Version: r.o.version, Effort: r.out.Effort})
		}
	case "text":
		if ev.Part == nil || ev.Part.Text == "" {
			return
		}
		i := len(r.out.Texts)
		r.out.Texts = append(r.out.Texts, ev.Part.Text)
		r.out.StreamedBlocks++
		r.emit(backend.Event{Kind: backend.EventOutput})
		for _, e := range []streamjson.TextEvent{{Kind: streamjson.TextStart, Index: i}, {Kind: streamjson.TextDelta, Index: i, Text: ev.Part.Text}, {Kind: streamjson.TextStop, Index: i}} {
			r.emit(backend.Event{Kind: backend.EventText, Text: e})
		}
	case "step_finish":
		r.done = true
		if ev.Part == nil {
			return
		}
		if t := ev.Part.Tokens; t != nil { // FR-037.10
			r.out.Usage.InputTokens += t.Input
			r.out.Usage.OutputTokens += t.Output + t.Reasoning
			r.out.Usage.CacheReadInputTokens += t.Cache.Read
			r.out.Usage.CacheCreationInputTokens += t.Cache.Write
		}
		r.out.CostUSD += ev.Part.Cost
		if ev.Part.Reason == "length" {
			r.out.StopReason = "max_tokens"
		}
	case "retry":
		// OpenCode tries again without a limit, with longer and longer waits.
		if ev.Error != nil && (ev.Error.limit() || ev.Attempt > maxAttempts) {
			r.fail(r.failure(ev.Error))
		}
	case "error":
		if ev.Error == nil {
			ev.Error = &runError{Message: "the opencode run ended with an error"}
		}
		if r.noLevel = r.effort != "" && ev.Error.noVariant(); r.noLevel {
			return
		}
		r.o.cfg.Log.Error("opencode run failed", "id", r.req.ID, "type", ev.Error.Type, "status", ev.Error.Status, "message", ev.Error.Message)
		r.out.Failure = r.failure(ev.Error)
	default:
		if ev.Part != nil && ev.Part.Tool != "" { // FR-037.4
			r.o.cfg.Log.Error("opencode run stopped at a tool call", "id", r.req.ID, "tool", ev.Part.Tool)
			r.fail(&api.Error{Status: 500, Type: api.APIError, NoRetry: true,
				Message: fmt.Sprintf("the opencode run called the tool %q, which modeltap does not allow", ev.Part.Tool)})
		}
	}
}

// finish fills the outcome after the process ended.
func (r *run) finish() {
	out := r.out
	if n := len(out.Texts); n > 0 {
		out.FinalText = out.Texts[n-1]
	}
	if len(r.req.Schema) > 0 && strings.TrimSpace(out.FinalText) != "" {
		out.Structured = jsonReply(out.FinalText)
	}
	if out.Err != nil || out.Failure != nil || r.noLevel || r.done {
		return
	}
	// FR-012.6: the error output goes to the process log, never to the client (FR-012.10).
	r.o.cfg.Log.Error("opencode ended without a finished step", "id", r.req.ID, "exit_code", out.ExitCode, "stderr_tail", out.Stderr)
	out.Failure = &api.Error{Status: 500, Type: api.APIError, Message: "the opencode process ended without a result"}
}

// jsonReply takes the JSON value out of a reply that has a code fence or text around it. A reply
// without a JSON object stays as it is, so that the check of the server finds the problem (FR-007.6).
func jsonReply(text string) json.RawMessage {
	text = strings.TrimSpace(text)
	if json.Valid([]byte(text)) {
		return json.RawMessage(text)
	}
	i, k := strings.IndexByte(text, '{'), strings.LastIndexByte(text, '}')
	if i >= 0 && k > i && json.Valid([]byte(text[i:k+1])) {
		return json.RawMessage(text[i : k+1])
	}
	return json.RawMessage(text)
}

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
