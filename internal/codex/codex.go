// Package codex runs requests on the Codex CLI with the owner's ChatGPT login (FR-026, FR-027).
// It drives `codex app-server` over JSON-RPC on standard input and output, one process per request,
// in the codex home that modeltap owns. `codex exec --json` is the fallback driver.
package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"modeltap/internal/api"
	"modeltap/internal/backend"
	"modeltap/internal/proc"
	"modeltap/internal/prompt"
	"modeltap/internal/streamjson"
)

// Drivers of FR-026.1.
const (
	DriverAppServer = "app-server"
	DriverExec      = "exec"
)

// Config is what the codex backend needs from the modeltap config.
type Config struct {
	Path         string // absolute path (FR-026.1)
	Home         string // CODEX_HOME (FR-026.2)
	Account      string // name of the account, "" for the default one (FR-040)
	Driver       string // DriverAppServer or DriverExec
	EnvAllowlist []string
	RunsDir      string // the modeltap runs folder. codex runs use its subfolder "codex"
	CancelGrace  time.Duration
	MaxLineBytes int
	ClientName   string // clientInfo name of initialize
	Version      string // the modeltap version, for clientInfo
	CanaryFile   string // the canary record of NFR-009.4 (FR-033.4)
	Log          *slog.Logger
}

// Codex is the codex backend.
type Codex struct {
	cfg        Config
	installDir string
	version    string // installed version, for the canary gate
}

// New returns the codex backend.
func New(cfg Config) *Codex {
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if cfg.Driver == "" {
		cfg.Driver = DriverAppServer
	}
	if cfg.ClientName == "" {
		cfg.ClientName = "modeltap"
	}
	if cfg.MaxLineBytes <= 0 {
		cfg.MaxLineBytes = 32 << 20
	}
	c := &Codex{cfg: cfg}
	c.installDir = installFolder(cfg)
	return c
}

// sharedDirs hold the programs and settings of more than one program.
var sharedDirs = []string{"/", "/usr", "/usr/local", "/usr/lib", "/opt", "/opt/homebrew", "/home/linuxbrew/.linuxbrew"}

// installFolder is the Codex install folder of the permission profile, which an agent run can read (FR-033.2): the
// release folder that holds the resolved program. When that folder is shared or holds the files of the owner, for
// example with the program in ~/.local/bin, only the program itself counts.
func installFolder(cfg Config) string {
	real, err := filepath.EvalSymlinks(cfg.Path)
	if err != nil {
		return cfg.Path
	}
	home, _ := os.UserHomeDir()
	private := []string{cfg.Home, cfg.RunsDir}
	if home != "" {
		private = append(private, home, filepath.Join(home, ".local", "bin"), filepath.Join(home, ".local", "share"), filepath.Join(home, ".config"))
	}
	dir := filepath.Dir(filepath.Dir(real))
	if slices.Contains(sharedDirs, dir) || dir == filepath.Dir(dir) {
		return real
	}
	for _, p := range private {
		if p == "" {
			continue
		}
		if r, err := filepath.EvalSymlinks(p); err == nil {
			p = r
		}
		if rel, err := filepath.Rel(dir, p); err == nil && filepath.IsLocal(rel) {
			return real
		}
	}
	return dir
}

// Name returns "codex", or the name of the account.
func (c *Codex) Name() string {
	if c.cfg.Account != "" {
		return c.cfg.Account
	}
	return "codex"
}

// Encode renders the prompt blocks (FR-032).
func (c *Codex) Encode(ctx context.Context, blocks []prompt.Block) ([]byte, error) {
	return encode(ctx, blocks)
}

// runsDir is the folder of the codex run folders.
func (c *Codex) runsDir() string { return filepath.Join(c.cfg.RunsDir, "codex") }

// CleanStale ends the codex runs of an earlier modeltap process (FR-013.4, FR-026.10).
func (c *Codex) CleanStale() int { return proc.CleanStale(c.runsDir(), c.cfg.Log) }

// Env returns the child environment (FR-026.2, FR-026.3).
func (c *Codex) Env(extra []string) []string {
	return backend.ChildEnv(os.Environ(), c.cfg.EnvAllowlist, backend.CodexRemovedEnv, map[string]string{"CODEX_HOME": c.cfg.Home}, extra)
}

// agentRun holds the settings of an agent run (FR-033.2).
type agentRun struct {
	workDir, installDir, sandbox, instructions string
}

// errStopped ends a run whose failure modeltap already recorded.
var errStopped = errors.New("modeltap stopped the codex run")

// MakesImages reports whether codex models can make images: only with the app-server driver
// (FR-038.1).
func (c *Codex) MakesImages() bool { return c.cfg.Driver == DriverAppServer }

// Run runs one request on the configured driver.
func (c *Codex) Run(ctx context.Context, req *backend.Request, onEvent func(backend.Event)) *backend.Outcome {
	if f := HomeConfig(c.cfg.Home); f != "" { // NFR-009.3: before any start
		c.cfg.Log.Error("codex run refused: the codex home has a global instruction file", "id", req.ID, "file", f)
		return &backend.Outcome{ExitCode: -1, Failure: homeFailure(f)}
	}
	if c.cfg.Driver == DriverExec {
		return c.runExec(ctx, req, onEvent)
	}
	return c.runAppServer(ctx, req, onEvent)
}

// message is one JSON-RPC message from the app-server.
type message struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// Request IDs of the four calls of a run, in the order of the recorded client.
const (
	idInit   = 1
	idLimits = 2
	idThread = 3
	idTurn   = 4
)

// appRun is the state of one app-server run.
type appRun struct {
	c       *Codex
	req     *backend.Request
	emit    func(backend.Event)
	p       *proc.Proc
	stdin   io.WriteCloser
	out     *backend.Outcome
	agent   *agentRun
	tr      textTracker
	strict  *strictSchema
	thread  string // the thread ID
	kill    *time.Timer
	output  bool // EventOutput sent
	limits  *snapshot
	turnOK  bool
	lastErr *turnError
	closed  bool
}

func (r *appRun) send(id int, method string, params any) {
	m := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		m["params"] = params
	}
	if id > 0 {
		m["id"] = id
	}
	b, _ := json.Marshal(m)
	r.stdin.Write(append(b, '\n'))
}

// finish closes standard input, which ends the app-server, and ends the process group if it has
// not exited 100 ms later, so that a finished reply does not wait for it (NFR-011.1). The real
// app-server exited 0.01 s after its standard input closed.
func (r *appRun) finish() {
	if r.closed {
		return
	}
	r.closed = true
	r.stdin.Close()
	r.kill = time.AfterFunc(100*time.Millisecond, r.p.Kill)
}

// fail records the failure and ends the run.
func (r *appRun) fail(e *api.Error) {
	if r.out.Failure == nil {
		r.out.Failure = e
	}
	r.p.Stop(errStopped)
}

func (c *Codex) runAppServer(ctx context.Context, req *backend.Request, onEvent func(backend.Event)) *backend.Outcome {
	out := &backend.Outcome{ExitCode: -1}
	emit := func(e backend.Event) {
		if onEvent != nil {
			onEvent(e)
		}
	}
	dir, err := proc.MakeRunDir(c.runsDir(), req.ID)
	if err != nil {
		out.Err = err
		return out
	}
	defer os.RemoveAll(dir) // FR-027.3
	input, _, err := materialize(dir, req.Input)
	if err != nil {
		out.Err = err
		return out
	}
	strict, err := strictOf(req.Schema)
	if err != nil {
		out.Failure = api.Errorf(400, api.InvalidRequest, "%s", err.Error())
		return out
	}
	var agent *agentRun
	work := dir
	if g := req.Agent; g != nil {
		agent = &agentRun{workDir: g.WorkDir, installDir: c.installDir, sandbox: g.Sandbox, instructions: req.System}
		work = g.WorkDir
	}
	p, err := proc.Start(ctx, proc.Spec{Path: c.cfg.Path, Args: appServerArgs(dir, agent, req.Image), Dir: work, Env: c.Env(req.ExtraEnv),
		RunDir: dir, Timeout: req.Timeout, Idle: req.Idle, CancelGrace: c.cfg.CancelGrace})
	if err != nil {
		out.Err = err
		return out
	}
	r := &appRun{c: c, req: req, emit: emit, p: p, stdin: p.Stdin, out: out, agent: agent, strict: strict}
	lines := proc.ReadLines(p.Stdout, c.cfg.MaxLineBytes, p)
	r.send(idInit, "initialize", map[string]any{"clientInfo": map[string]any{"name": c.cfg.ClientName, "version": c.cfg.Version}})
	for line := range lines {
		m := &message{}
		if err := json.Unmarshal(line, m); err != nil {
			c.cfg.Log.Debug("skipped a codex line that does not parse", "run", req.ID, "bytes", len(line))
			continue
		}
		r.handle(m, input, work)
	}
	res, reason := p.Wait()
	if r.kill != nil {
		r.kill.Stop()
	}
	r.cleanImages()
	out.ExitCode, out.Stderr, out.Duration = res.ExitCode, res.Stderr, res.Duration
	switch {
	case reason == nil, errors.Is(reason, errStopped):
	default:
		out.Err = reason
	}
	out.Texts, out.StreamedBlocks, out.FinalText = r.tr.result()
	out.Structured = structured(strict, out.FinalText, c.cfg.Log, req.ID)
	out.StopReason = "end_turn"
	if out.Err == nil && out.Failure == nil && !r.turnOK {
		// FR-012.6: the error output goes to the process log, never to the client (FR-012.10).
		c.cfg.Log.Error("codex ended without a completed turn", "id", req.ID, "exit_code", res.ExitCode, "stderr_tail", res.Stderr)
		out.Failure = &api.Error{Status: 500, Type: api.APIError, Message: "the codex process ended without a completed turn"}
	}
	return out
}

// handle takes one message. Responses move the run through initialize, the rate-limit check,
// thread/start, and turn/start.
func (r *appRun) handle(m *message, input []userInput, work string) {
	if r.out.Failure != nil {
		return // the run is stopping. A later message must not start a turn or change the failure
	}
	switch {
	case len(m.ID) > 0 && m.Method != "":
		// A request of the server, such as an approval or a token refresh. modeltap answers none, so
		// codex starts no sign-in flow and no approved action (FR-026.7).
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32601, "message": "modeltap does not answer " + m.Method}})
		r.stdin.Write(append(b, '\n'))
		r.c.cfg.Log.Info("codex sent a request that modeltap declined", "id", r.req.ID, "method", m.Method)
	case len(m.ID) > 0:
		r.response(m, input, work)
	default:
		r.notification(m)
	}
}

func (r *appRun) response(m *message, input []userInput, work string) {
	var id int
	json.Unmarshal(m.ID, &id)
	if m.Error != nil {
		switch id {
		case idLimits:
			// The account could not be read, for example without a sign-in.
			r.c.cfg.Log.Error("codex account check failed", "id", r.req.ID, "error", m.Error.Message)
			r.fail(loginError(r.c.cfg.Home))
		default:
			r.fail(&api.Error{Status: 500, Type: api.APIError, Message: "codex refused the request: " + m.Error.Message})
		}
		r.finish()
		return
	}
	switch id {
	case idInit:
		var res struct {
			UserAgent string `json:"userAgent"`
		}
		json.Unmarshal(m.Result, &res)
		r.out.Version = versionOf(res.UserAgent)
		r.emit(backend.Event{Kind: backend.EventStarted, Version: r.out.Version})
		r.send(0, "initialized", nil)
		r.send(idLimits, "account/rateLimits/read", map[string]any{}) // FR-034.1
	case idLimits:
		var l limitsResult
		json.Unmarshal(m.Result, &l)
		r.limits = l.RateLimits
		if why := l.refusal(); why != "" {
			r.out.RateLimit = l.RateLimits.rateLimit(true)
			e := &api.Error{Status: 429, Type: api.RateLimit, Message: "codex starts no turn: " + why, RetryAfter: backend.RetryAfter(r.out.RateLimit, time.Now())}
			r.c.cfg.Log.Warn("codex rate limits refuse the run", "id", r.req.ID, "reason", why)
			r.fail(e)
			r.finish()
			return
		}
		r.out.RateLimit = l.RateLimits.rateLimit(false)
		r.send(idThread, "thread/start", r.threadParams(work))
	case idThread:
		var res struct {
			Thread struct {
				ID string `json:"id"`
			} `json:"thread"`
		}
		json.Unmarshal(m.Result, &res)
		r.thread = res.Thread.ID
		tp := map[string]any{"threadId": res.Thread.ID, "input": input}
		if r.req.Effort != "" {
			tp["effort"] = r.req.Effort // FR-030.5
		}
		if r.strict != nil {
			tp["outputSchema"] = json.RawMessage(r.strict.Schema) // FR-031.1
		}
		r.send(idTurn, "turn/start", tp) // FR-027.6: the prompt goes on standard input
	}
}

// threadParams start an ephemeral thread in the working folder with no approvals (FR-026.6).
func (r *appRun) threadParams(work string) map[string]any {
	tp := map[string]any{"model": r.req.Model, "cwd": work, "ephemeral": true, "approvalPolicy": "never"}
	if r.agent == nil {
		tp["sandbox"] = "read-only"
		tp["baseInstructions"] = r.req.System // FR-027.2
	} else {
		// No sandbox mode: the permission profile of the arguments sets the file access. A
		// sandbox mode here replaced the profile, and the read-only mode let the shell read a file
		// outside the folder.
		tp["developerInstructions"] = r.req.System // FR-033.2: the Codex default prompt stays
	}
	return tp
}

// allowedPure are the item types of a pure-mode run. Any other item is a tool call (FR-027.4).
var allowedPure = map[string]bool{"userMessage": true, "agentMessage": true, "reasoning": true, "contextCompaction": true}

// allowedAgent adds the shell, file changes, and plans of an agent run (FR-033.2). An image view is not one of them:
// no check showed that it keeps to the folder of the permission profile.
var allowedAgent = map[string]bool{"userMessage": true, "agentMessage": true, "reasoning": true, "contextCompaction": true,
	"commandExecution": true, "fileChange": true, "plan": true}

type itemParams struct {
	Item struct {
		Type string `json:"type"`
		ID   string `json:"id"`
		Text string `json:"text"`
		imageItem
	} `json:"item"`
	ItemID string `json:"itemId"`
	Delta  string `json:"delta"`
}

func (r *appRun) notification(m *message) {
	switch m.Method {
	case "item/started", "item/completed":
		var ip itemParams
		json.Unmarshal(m.Params, &ip)
		allowed := allowedPure
		if r.agent != nil {
			allowed = allowedAgent
		}
		if r.req.Image && ip.Item.Type == "imageGeneration" {
			r.outputStarted()
			if m.Method == "item/completed" {
				r.image(&ip.Item.imageItem)
			}
			return
		}
		if !allowed[ip.Item.Type] {
			r.c.cfg.Log.Error("codex run stopped at a tool item", "id", r.req.ID, "item", ip.Item.Type)
			r.fail(&api.Error{Status: 500, Type: api.APIError, NoRetry: true, Message: fmt.Sprintf("the codex run started the item %q, which this mode does not allow", ip.Item.Type)})
			return
		}
		if ip.Item.Type == "agentMessage" || ip.Item.Type == "reasoning" {
			r.outputStarted()
		}
		if ip.Item.Type != "agentMessage" {
			return
		}
		if m.Method == "item/started" {
			r.tr.start(ip.Item.ID, r.emit)
		} else {
			r.tr.complete(ip.Item.ID, ip.Item.Text, r.emit)
		}
	case "item/agentMessage/delta":
		var ip itemParams
		json.Unmarshal(m.Params, &ip)
		r.outputStarted()
		r.tr.delta(ip.ItemID, ip.Delta, r.emit) // FR-030.1
	case "thread/tokenUsage/updated":
		var u struct {
			TokenUsage struct {
				Total struct {
					InputTokens       int64 `json:"inputTokens"`
					CachedInputTokens int64 `json:"cachedInputTokens"`
					OutputTokens      int64 `json:"outputTokens"`
				} `json:"total"`
			} `json:"tokenUsage"`
		}
		json.Unmarshal(m.Params, &u)
		t := u.TokenUsage.Total
		// FR-030.2: codex counts cached input inside the input. Reasoning output is not added.
		r.out.Usage = backend.Usage{InputTokens: t.InputTokens - t.CachedInputTokens, CacheReadInputTokens: t.CachedInputTokens, OutputTokens: t.OutputTokens}
	case "account/rateLimits/updated":
		var p struct {
			RateLimits *snapshot `json:"rateLimits"`
		}
		json.Unmarshal(m.Params, &p)
		if p.RateLimits != nil {
			r.limits = p.RateLimits
			r.out.RateLimit = p.RateLimits.rateLimit(false)
		}
	case "account/updated":
		var p struct {
			AuthMode *string `json:"authMode"`
		}
		json.Unmarshal(m.Params, &p)
		if p.AuthMode != nil && *p.AuthMode != "chatgpt" { // FR-026.5
			r.c.cfg.Log.Error("codex run stopped: not the ChatGPT login", "id", r.req.ID, "auth_mode", *p.AuthMode)
			r.fail(&api.Error{Status: 500, Type: api.APIError, NoRetry: true, Message: fmt.Sprintf("codex uses the sign-in mode %q, not the ChatGPT login (\"chatgpt\")", *p.AuthMode)})
		}
	case "mcpServer/startupStatus/updated":
		var p struct {
			Name string `json:"name"`
		}
		json.Unmarshal(m.Params, &p)
		// FR-027.5: no MCP server may start. Keys allow none in agent mode either.
		r.c.cfg.Log.Error("codex run stopped: an MCP server started", "id", r.req.ID, "server", p.Name)
		r.fail(&api.Error{Status: 500, Type: api.APIError, NoRetry: true, Message: fmt.Sprintf("the codex run started the MCP server %q, which modeltap does not allow", p.Name)})
	case "warning", "error":
		// FR-026.9: written to the process log. Only a failed turn ends the run as a failure.
		var p struct {
			Message string     `json:"message"`
			Error   *turnError `json:"error"`
		}
		json.Unmarshal(m.Params, &p)
		msg := p.Message
		if p.Error != nil {
			msg = p.Error.Message
			r.lastErr = p.Error
		}
		r.c.cfg.Log.Warn("codex "+m.Method, "id", r.req.ID, "message", msg)
	case "turn/completed":
		var p struct {
			Turn struct {
				Status string     `json:"status"`
				Error  *turnError `json:"error"`
			} `json:"turn"`
		}
		json.Unmarshal(m.Params, &p)
		switch p.Turn.Status {
		case "completed":
			r.turnOK = true
		default:
			e := p.Turn.Error
			if e == nil {
				e = r.lastErr
			}
			if e == nil {
				e = &turnError{Message: "the codex turn ended with the status " + p.Turn.Status}
			}
			f, plan := turnFailure(e, r.limits.rateLimit(false), r.c.cfg.Home)
			r.out.PlanLimit = plan
			if r.out.Failure == nil {
				r.out.Failure = f
			}
		}
		r.finish()
	}
}

func (r *appRun) outputStarted() {
	if !r.output {
		r.output = true
		r.emit(backend.Event{Kind: backend.EventOutput})
	}
}

// versionOf reads the codex version from the user agent of initialize, "<client>/<version> (...)".
func versionOf(ua string) string {
	first, _, _ := strings.Cut(ua, " ")
	_, v, ok := strings.Cut(first, "/")
	if !ok {
		return ""
	}
	return v
}

// textTracker numbers the agent messages as text blocks from 0 (FR-030.1).
type textTracker struct {
	index map[string]int
	texts []strings.Builder
	open  map[int]bool
}

func (t *textTracker) start(id string, emit func(backend.Event)) {
	if t.index == nil {
		t.index, t.open = map[string]int{}, map[int]bool{}
	}
	if _, ok := t.index[id]; ok {
		return
	}
	i := len(t.texts)
	t.index[id] = i
	t.texts = append(t.texts, strings.Builder{})
	t.open[i] = true
	emit(backend.Event{Kind: backend.EventText, Text: streamjson.TextEvent{Kind: streamjson.TextStart, Index: i}})
}

func (t *textTracker) delta(id, s string, emit func(backend.Event)) {
	t.start(id, emit)
	i := t.index[id]
	if !t.open[i] || s == "" {
		return
	}
	t.texts[i].WriteString(s)
	emit(backend.Event{Kind: backend.EventText, Text: streamjson.TextEvent{Kind: streamjson.TextDelta, Index: i, Text: s}})
}

// complete ends the block. A message that came without deltas sends its text now.
func (t *textTracker) complete(id, text string, emit func(backend.Event)) {
	t.start(id, emit)
	i := t.index[id]
	if !t.open[i] {
		return
	}
	if t.texts[i].Len() == 0 && text != "" {
		t.texts[i].WriteString(text)
		emit(backend.Event{Kind: backend.EventText, Text: streamjson.TextEvent{Kind: streamjson.TextDelta, Index: i, Text: text}})
	}
	t.open[i] = false
	emit(backend.Event{Kind: backend.EventText, Text: streamjson.TextEvent{Kind: streamjson.TextStop, Index: i}})
}

// result returns the text blocks, the number that arrived as deltas, and the last block.
func (t *textTracker) result() ([]string, int, string) {
	out := make([]string, len(t.texts))
	for i := range t.texts {
		out[i] = t.texts[i].String()
	}
	last := ""
	if len(out) > 0 {
		last = out[len(out)-1]
	}
	// Every block went out as text events, also a message that came without deltas.
	return out, len(out), last
}

// strictOf converts the reply schema of the request, or returns nil without one (FR-031.1).
func strictOf(schema []byte) (*strictSchema, error) {
	if len(schema) == 0 {
		return nil, nil
	}
	return newStrict(schema)
}

// structured turns the final reply back into the client form (FR-031.2). A reply that does not
// convert stays as it came, so that the check of the server finds the problem (FR-007.6).
func structured(s *strictSchema, text string, log *slog.Logger, id string) json.RawMessage {
	if s == nil {
		return nil
	}
	text = strings.TrimSpace(text)
	b, err := s.Back([]byte(text))
	if err != nil {
		log.Info("codex reply does not convert back to the client schema", "id", id, "problem", err.Error())
		return json.RawMessage(text)
	}
	return b
}
