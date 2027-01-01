package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"modeltap/internal/api"
	"modeltap/internal/backend"
	"modeltap/internal/config"
	"modeltap/internal/prompt"
	"modeltap/internal/queue"
	"modeltap/internal/reqlog"
	"modeltap/internal/streamjson"
)

// maxSchemaBytes keeps --json-schema below the limits of the system: 1 MiB for all arguments on macOS, 128 KiB for
// one argument on Linux, and 32,767 characters for the whole command line on Windows.
var maxSchemaBytes = map[string]int{"linux": 120 << 10, "windows": 16 << 10, "darwin": 256 << 10}[runtime.GOOS]

// queueRetryAfter is the retry-after value for a full queue or a queue timeout, in seconds.
const queueRetryAfter = 5

// readBody reads the body within the configured limit (FR-008.6) and the time limit (FR-049.5).
func (s *Server) readBody(w http.ResponseWriter, r *http.Request) ([]byte, *api.Error) {
	rc := http.NewResponseController(w)
	rc.SetReadDeadline(time.Now().Add(bodyTime))
	rc.SetWriteDeadline(time.Now().Add(writeTime)) // the first read sends "100 Continue" when the client waits for it
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.cfg.Limits.MaxBodyBytes))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return nil, api.Errorf(413, api.RequestTooLarge, "the request body is larger than the limit of %d bytes", s.cfg.Limits.MaxBodyBytes)
		}
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return nil, api.Errorf(400, api.InvalidRequest, "the request body did not arrive in %s", bodyTime)
		}
		return nil, api.Errorf(400, api.InvalidRequest, "the request body could not be read")
	}
	rc.SetReadDeadline(time.Time{}) // the server reads on during the run, to see when the client goes away
	return b, nil
}

// job is one checked request, ready for a run slot.
type job struct {
	rid     string
	key     string
	req     *api.Request
	model   config.Model
	be      backend.Backend
	plan    *prompt.ToolPlan
	blocks  []prompt.Block
	spec    backend.Request
	start   time.Time
	row     *reqlog.Row
	ignored []string
	content bool // content logging (FR-015.2)
	reply   string
	status  int
	errType string
	leave   func() // ends the intake of the request
}

// messages serves POST /v1/messages (FR-001, FR-002).
func (s *Server) messages(w http.ResponseWriter, r *http.Request, rid, key string) {
	// Add before the draining check, so that shutdown never misses a request (FR-013.2).
	s.active.Add(1)
	defer s.active.Done()
	j := &job{rid: rid, key: key, start: time.Now()}
	j.row = &reqlog.Row{ID: rid, Time: j.start, KeyName: key, Mode: "pure", ExitCode: -1}
	kc := s.cfg.Key(key)
	j.content = s.cfg.Log.LogContent || kc.LogContent
	var body []byte
	defer func() { s.logJob(j, body) }()
	fail := func(e *api.Error) {
		j.status, j.errType = e.Status, e.Type
		writeError(w, rid, e)
	}
	if s.draining.Load() {
		fail(&api.Error{Status: 529, Type: api.Overloaded, Message: "modeltap is stopping", RetryAfter: queueRetryAfter})
		return
	}
	var e *api.Error
	if j.leave, e = s.enter(r.Context()); e != nil {
		j.status, j.errType = e.Status, e.Type
		return
	}
	defer j.leave()
	if body, e = s.readBody(w, r); e != nil {
		fail(e)
		return
	}
	req, e := api.ParseRequest(body)
	if e != nil {
		fail(e)
		return
	}
	j.req = req
	j.row.Model, j.row.Stream, j.row.MessageCount = req.Model, req.Stream, len(req.Messages)
	var agent *backend.Agent
	switch mode := strings.ToLower(strings.TrimSpace(r.Header.Get("x-modeltap-mode"))); mode {
	case "", "pure":
		if r.Header.Get("x-modeltap-workdir") != "" {
			j.ignored = append(j.ignored, "x-modeltap-workdir")
		}
	case "agent":
		if agent, e = s.agentSettings(r, req, kc); e != nil {
			fail(e)
			return
		}
		j.row.Mode = "agent"
	default:
		fail(api.Errorf(400, api.InvalidRequest, "x-modeltap-mode: %q is not a mode. Use pure or agent", mode))
		return
	}
	m, be, effort, e := s.findModel(req.Model)
	if e != nil {
		fail(e) // FR-006.8, FR-025.2, FR-036
		return
	}
	if req.Effort == "" {
		req.Effort = effort // FR-036.3: output_config.effort of the request wins
	}
	j.model, j.be = m, be
	j.row.Model = m.ID        // the log groups aliases under the model ID
	j.row.Backend = be.Name() // FR-025.4
	j.ignored = append(j.ignored, req.Ignored...)
	if r.Header.Get("anthropic-beta") != "" {
		j.ignored = append(j.ignored, "anthropic-beta")
	}
	provider := config.ProviderOf(be.Name())
	claude := provider == config.BackendClaude
	var extraEnv []string
	switch {
	case claude && req.Thinking == "disabled" && m.ThinkingOff:
		extraEnv = append(extraEnv, "CLAUDE_CODE_DISABLE_THINKING=1") // FR-006.11
	case req.Thinking != "":
		j.ignored = append(j.ignored, "thinking") // FR-006.12, FR-030.8
	}
	if agent != nil && !claude {
		if agent.MaxBudgetUSD > 0 { // FR-033.6: neither CLI has a budget limit
			fail(api.Errorf(403, api.Permission, "this key sets max_budget_usd, and %s has no budget limit, so agent mode on %s models is refused", be.Name(), be.Name()))
			return
		}
		agent.Sandbox = kc.CodexSandbox // FR-033.2
		if provider == config.BackendAgy {
			agent.Tools = kc.AgyAgentTools // FR-033.3
		}
		if ac, ok := be.(backend.AgentChecker); ok {
			if e := ac.CheckAgent(agent.Folder, agent.WorkDir); e != nil { // FR-033.4, FR-033.5
				fail(e)
				return
			}
		}
	}
	if agent != nil {
		// Agent mode returns the final result text (FR-011.8), so a reply schema and stop
		// sequences do not apply.
		if len(req.Format) > 0 {
			j.ignored = append(j.ignored, "output_config.format")
			req.Format = nil
		}
		if len(req.StopSequences) > 0 {
			j.ignored = append(j.ignored, "stop_sequences")
			req.StopSequences = nil
		}
	}
	if j.plan, e = prompt.PlanTools(r.Context(), req); e != nil {
		fail(e)
		return
	}
	schema := req.Format
	if j.plan != nil {
		if len(req.Format) > 0 {
			j.ignored = append(j.ignored, "output_config.format")
		}
		schema = j.plan.Schema
	}
	if len(schema) > 0 && len(req.StopSequences) > 0 {
		j.ignored = append(j.ignored, "stop_sequences")
		req.StopSequences = nil
	}
	if len(schema) > maxSchemaBytes {
		fail(api.Errorf(400, api.InvalidRequest, "the reply schema has %d bytes. The limit is %d", len(schema), maxSchemaBytes))
		return
	}
	if j.plan == nil && len(schema) > 0 { // PlanTools has checked the schemas of the tools
		if e := prompt.CheckFormat(r.Context(), schema); e != nil {
			fail(e)
			return
		}
	}
	if sc, ok := be.(backend.SchemaChecker); ok && len(schema) > 0 {
		if e := sc.CheckSchema(schema); e != nil { // FR-031.3
			fail(e)
			return
		}
	}
	if len(j.ignored) > 0 {
		w.Header().Set("x-modeltap-ignored", api.IgnoredHeader(j.ignored)) // FR-006.7
	}
	// Checks and downloads hold no run slot (FR-014.4).
	if j.row.ImageCount, e = s.d.Media.Prepare(r.Context(), req.Messages); e != nil {
		fail(e)
		return
	}
	system := prompt.SystemText(req, s.cfg.DefaultSystemPrompt)
	if agent != nil {
		system = prompt.SystemText(req, "") // appended to the default system prompt (FR-011.7)
	}
	if j.plan != nil {
		system = strings.TrimSpace(system + "\n\n" + j.plan.System)
	}
	j.blocks = prompt.Blocks(req.Messages)
	stdin, err := j.be.Encode(r.Context(), j.blocks)
	if err != nil {
		var ae *api.Error
		if errors.As(err, &ae) {
			fail(ae) // for example a PDF without a text layer on codex (FR-032.3)
		} else {
			fail(&api.Error{Status: 500, Type: api.APIError, Message: "the prompt could not be encoded"})
		}
		return
	}
	// FR-008.11 is the standard input limit of Claude Code. The other backends get their images as files.
	if claude && int64(len(stdin)) > s.cfg.Limits.MaxStdinBytes {
		fail(api.Errorf(413, api.RequestTooLarge, "the encoded prompt has %d bytes. The standard input limit is %d", len(stdin), s.cfg.Limits.MaxStdinBytes)) // FR-008.11
		return
	}
	j.spec = backend.Request{ID: rid, Model: m.ClaudeModel, Effort: req.Effort, Schema: schema, System: system, Input: stdin,
		ExtraEnv: extraEnv, Timeout: s.cfg.Limits.RunTimeout.Duration, Idle: s.cfg.Limits.IdleTimeout.Duration, Agent: agent}
	if agent != nil {
		j.spec.Timeout = s.cfg.Limits.AgentRunTimeout.Duration // FR-013.3
	}

	s.withSlot(w, r, j, kc, fail, func(ctx context.Context) {
		if req.Stream {
			s.streamReply(ctx, w, r, j)
		} else {
			s.jsonReply(ctx, w, r, j)
		}
	})
}

// logJob writes the request log row and the process log line of a request (FR-015).
func (s *Server) logJob(j *job, body []byte) {
	j.row.Status, j.row.ErrorType = j.status, j.errType
	j.row.DurationMS = time.Since(j.start).Milliseconds()
	if j.content {
		b := string(body)
		j.row.RequestBody = &b
		if j.reply != "" {
			j.row.ReplyBody = &j.reply
		}
	}
	s.d.Log.Write(*j.row)
	s.plog.Info("request", "id", j.rid, "key", j.key, "model", j.row.Model, "stream", j.row.Stream, "status", j.status,
		"error_type", j.errType, "duration_ms", j.row.DurationMS, "queue_ms", j.row.QueueMS)
}

// withSlot waits for a run slot and calls run in it. Every refusal goes to fail, and then run is not
// called.
func (s *Server) withSlot(w http.ResponseWriter, r *http.Request, j *job, kc config.KeyConfig, fail func(*api.Error), run func(context.Context)) {
	if e := s.backendRefusal(j.be.Name()); e != nil { // FR-022.1, FR-024.1, FR-034.2: fast 429, no run
		fail(e)
		return
	}
	if ok, ra := s.d.Queue.AllowRate(j.key, kc.RequestsPerMinute); !ok {
		fail(&api.Error{Status: 429, Type: api.RateLimit, Message: fmt.Sprintf("the key %q passed its limit of %d requests per minute", j.key, kc.RequestsPerMinute), RetryAfter: ra}) // FR-014.6
		return
	}
	// The registry lets ps, kill, and revoke reach the request while it waits and runs (FR-023, FR-009.8).
	reqCtx, endReq := context.WithCancelCause(r.Context())
	defer endReq(nil)
	if !s.reg.add(&entry{id: j.rid, key: j.key, mode: j.row.Mode, backend: j.be.Name(), model: j.model.ID, start: j.start, cancel: endReq}) {
		fail(api.Errorf(401, api.Authentication, "the key was revoked"))
		return
	}
	defer s.reg.remove(j.rid)
	j.leave()
	release, waited, err := s.d.Queue.Acquire(reqCtx, j.key, kc.MaxParallel)
	j.row.QueueMS = waited.Milliseconds()
	if err != nil {
		if e := s.queueError(reqCtx, err); e != nil {
			fail(e)
		} else {
			j.status = 499 // the client left the queue (FR-013.5)
		}
		return
	}
	defer release()
	s.reg.setRunning(j.rid)
	w.Header().Set("x-modeltap-queue-ms", strconv.FormatInt(waited.Milliseconds(), 10))

	ctx, cancel := context.WithCancel(reqCtx)
	defer cancel()
	stopAfter := context.AfterFunc(s.hardStop, cancel)
	defer stopAfter()
	run(ctx)
}

// queueError is the reply for a request that got no place, or nil when its client went away.
func (s *Server) queueError(ctx context.Context, err error) *api.Error {
	switch {
	case errors.Is(err, queue.ErrFull): // FR-014.5
		return &api.Error{Status: 429, Type: api.RateLimit, Message: "the run queue is full", RetryAfter: queueRetryAfter}
	case errors.Is(err, queue.ErrTimeout): // FR-014.3
		return &api.Error{Status: 429, Type: api.RateLimit, Message: fmt.Sprintf("the request waited longer than %s for a run slot", s.cfg.Limits.QueueTimeout), RetryAfter: queueRetryAfter}
	}
	return endedError(ctx) // FR-023.2, FR-009.8: removed from the queue
}

// agentSettings checks an agent-mode request before any run starts (FR-011.1 to FR-011.4,
// FR-011.10 to FR-011.12).
func (s *Server) agentSettings(r *http.Request, req *api.Request, kc config.KeyConfig) (*backend.Agent, *api.Error) {
	if !kc.Agent {
		return nil, api.Errorf(403, api.Permission, "this key does not allow agent mode") // FR-011.10
	}
	wd := r.Header.Get("x-modeltap-workdir")
	if wd == "" {
		return nil, api.Errorf(400, api.InvalidRequest, "agent mode needs the x-modeltap-workdir header")
	}
	if !filepath.IsAbs(wd) {
		return nil, api.Errorf(400, api.InvalidRequest, "x-modeltap-workdir must be an absolute path")
	}
	real, err := filepath.EvalSymlinks(wd)
	folder := ""
	if st, serr := os.Stat(real); err == nil && serr == nil && st.IsDir() {
		folder = agentFolder(real, kc.AgentFolders)
	}
	if folder == "" { // FR-011.11: one reply for every reason, so that a key cannot find out which other paths exist
		return nil, api.Errorf(403, api.Permission, "%s is not a folder inside an agent folder of this key", wd)
	}
	if len(req.Tools) > 0 {
		return nil, api.Errorf(400, api.InvalidRequest, "agent mode does not take tools. The key's tool list applies") // FR-011.12
	}
	return &backend.Agent{WorkDir: real, Folder: folder, Tools: kc.AgentTools, PermissionMode: kc.PermissionMode, MaxBudgetUSD: kc.MaxBudgetUSD}, nil
}

// agentFolder returns the real path of the first of the folders that the real path p is or is inside, or "" (FR-011.11).
func agentFolder(p string, folders []string) string {
	for _, f := range folders {
		rf, err := filepath.EvalSymlinks(config.ExpandHome(f))
		if err != nil || !filepath.IsAbs(rf) {
			continue
		}
		rel, err := filepath.Rel(rf, p)
		if err == nil && filepath.IsLocal(rel) {
			return rf
		}
	}
	return ""
}

// recheckAgent repeats the folder checks before a run starts. The folder can change while the request waits, for
// example to a link to another folder (FR-011.11, FR-033.5).
func (s *Server) recheckAgent(j *job) *api.Error {
	a := j.spec.Agent
	if a == nil {
		return nil
	}
	real, err := filepath.EvalSymlinks(a.WorkDir)
	if err != nil || real != a.WorkDir || agentFolder(real, s.cfg.Key(j.key).AgentFolders) == "" {
		return api.Errorf(403, api.Permission, "the folder %s changed while the request waited", a.WorkDir)
	}
	if ac, ok := j.be.(backend.AgentChecker); ok {
		return ac.CheckAgent(a.Folder, a.WorkDir)
	}
	return nil
}

// outcome is the end of one or two runs.
type outcome struct {
	last     *backend.Outcome // the last run
	usage    backend.Usage
	cost     float64
	version  string
	duration time.Duration
	denied   []string // FR-030.7, of every run
}

// failure maps a run end to an error, or returns nil for a successful result (FR-012, FR-013).
func (s *Server) failure(ctx context.Context, j *job, o *outcome) *api.Error {
	last := o.last
	if last.Err != nil {
		var ie *streamjson.InitError
		switch {
		case errors.Is(last.Err, backend.ErrCanceled):
			if e := endedError(ctx); e != nil {
				return e
			}
			if s.hardStop.Err() != nil {
				return &api.Error{Status: 529, Type: api.Overloaded, Message: "modeltap stopped before the run ended", RetryAfter: queueRetryAfter}
			}
			return &api.Error{Status: 499, Type: "client_closed", Message: "the client closed the connection"}
		case errors.Is(last.Err, backend.ErrTimeout):
			return &api.Error{Status: 504, Type: api.Timeout, Message: fmt.Sprintf("the run passed the time limit of %s", j.spec.Timeout), NoRetry: true} // FR-013.3
		case errors.Is(last.Err, backend.ErrIdle):
			return &api.Error{Status: 504, Type: api.Timeout, Message: fmt.Sprintf("the run sent no output for %s", j.spec.Idle), NoRetry: true} // FR-013.6
		case errors.Is(last.Err, backend.ErrLineTooLong):
			return &api.Error{Status: 500, Type: api.APIError, Message: fmt.Sprintf("the run sent an output line larger than the limit of %d bytes", s.cfg.Limits.MaxLineBytes)} // FR-012.9
		case errors.As(last.Err, &ie):
			s.plog.Error("run stopped by the init check", "id", j.rid, "kind", ie.Kind, "item", ie.Name)
			return &api.Error{Status: 500, Type: api.APIError, Message: ie.Error(), NoRetry: true} // FR-003.7, FR-004.7, FR-011.15
		default:
			s.plog.Error("run failed", "id", j.rid, "backend", j.be.Name(), "error", last.Err.Error())
			return &api.Error{Status: 500, Type: api.APIError, Message: fmt.Sprintf("the %s process could not run", j.be.Name())}
		}
	}
	return last.Failure // nil for a successful result
}

// versionHeader names the CLI version header of a backend (FR-020.1, FR-030.9).
func versionHeader(name string) string {
	if config.ProviderOf(name) == config.BackendClaude {
		return "x-modeltap-claude-version"
	}
	return "x-modeltap-backend-version"
}

// endedError is the error for a request that the owner ended with kill, or whose key was revoked.
func endedError(ctx context.Context) *api.Error {
	switch context.Cause(ctx) {
	case errKilled:
		return &api.Error{Status: 500, Type: api.APIError, Message: "the owner ended this request with modeltap kill", NoRetry: true}
	case errRevoked:
		return api.Errorf(401, api.Authentication, "the key was revoked")
	}
	return nil
}

// reply is the built Messages reply.
type reply struct {
	content    []map[string]any
	stopReason string
	stopSeq    *string
}

// execute runs the job once, or twice when the tool check fails (FR-007.6), in the slot it holds.
// onEvent gets the events of the run. The second run sends no text events.
func (s *Server) execute(ctx context.Context, j *job, onEvent func(backend.Event)) (*outcome, *reply, *api.Error) {
	spec := j.spec
	o := &outcome{last: &backend.Outcome{ExitCode: -1}}
	for attempt := 1; ; attempt++ {
		if e := s.backendRefusal(j.be.Name()); e != nil { // a pause or overage can start while the request waits
			return o, nil, e
		}
		if e := s.recheckAgent(j); e != nil {
			return o, nil, e
		}
		texts := attempt == 1
		last := j.be.Run(ctx, &spec, func(ev backend.Event) {
			// FR-024.1: the overage refusal starts when the event arrives, not when the run ends.
			if ev.Kind == backend.EventRateLimit && ev.RateLimit != nil && ev.RateLimit.IsUsingOverage {
				s.note(j.be.Name(), ev.RateLimit, false, time.Now())
			}
			if onEvent != nil && (texts || ev.Kind != backend.EventText) {
				onEvent(ev)
			}
		})
		o.last = last
		o.duration += last.Duration
		if last.Version != "" {
			o.version = last.Version
			if j.be.Name() == config.BackendClaude {
				s.SetClaudeVersion(o.version)
			} else {
				s.SetBackendVersion(j.be.Name(), o.version)
			}
		}
		o.cost += last.CostUSD
		for _, d := range last.Denied {
			if !slices.Contains(o.denied, d) {
				o.denied = append(o.denied, d)
			}
		}
		o.usage.InputTokens += last.Usage.InputTokens
		o.usage.OutputTokens += last.Usage.OutputTokens
		o.usage.CacheCreationInputTokens += last.Usage.CacheCreationInputTokens
		o.usage.CacheReadInputTokens += last.Usage.CacheReadInputTokens
		j.row.ExitCode = last.ExitCode
		e := s.failure(ctx, j, o)
		s.note(j.be.Name(), last.RateLimit, e != nil && last.PlanLimit, time.Now())
		if e != nil {
			return o, nil, e
		}
		rp, verr := s.build(ctx, j, last)
		if verr == nil {
			return o, rp, nil
		}
		var ve *prompt.ValidationError
		if !errors.As(verr, &ve) || attempt == 2 {
			return o, nil, &api.Error{Status: 500, Type: api.APIError, Message: verr.Error()} // FR-007.7
		}
		s.plog.Info("tool reply failed the check. Running once more", "id", j.rid, "problem", ve.Msg)
		blocks := append(append([]prompt.Block(nil), j.blocks...), prompt.RetryNote(ve))
		input, err := j.be.Encode(ctx, blocks)
		if err != nil || int64(len(input)) > s.cfg.Limits.MaxStdinBytes && config.ProviderOf(j.be.Name()) == config.BackendClaude {
			return o, nil, &api.Error{Status: 500, Type: api.APIError, Message: verr.Error()}
		}
		spec.Input = input
		spec.ID = j.rid + "-2"
	}
}

// build makes the reply content from a successful run.
func (s *Server) build(ctx context.Context, j *job, res *backend.Outcome) (*reply, error) {
	switch {
	case j.spec.Agent != nil:
		// FR-011.8: the final result text of the run, as one text block.
		rp := &reply{stopReason: res.StopReason, content: []map[string]any{{"type": "text", "text": res.FinalText}}}
		if rp.stopReason == "" {
			rp.stopReason = "end_turn"
		}
		return rp, nil
	case j.plan != nil:
		if len(res.Structured) == 0 || string(res.Structured) == "null" {
			return nil, &prompt.ValidationError{Msg: "the reply has no structured output"}
		}
		tp, err := j.plan.Parse(ctx, res.Structured) // FR-007.9: only structured_output counts
		if err != nil {
			return nil, err
		}
		rp := &reply{stopReason: "end_turn"}
		if tp.Text != "" || len(tp.Calls) == 0 {
			rp.content = append(rp.content, map[string]any{"type": "text", "text": tp.Text})
		}
		for _, c := range tp.Calls {
			rp.content = append(rp.content, map[string]any{"type": "tool_use", "id": c.ID, "name": c.Name, "input": c.Input})
		}
		if len(tp.Calls) > 0 {
			rp.stopReason = "tool_use" // FR-007.2
		}
		return rp, nil
	case len(j.req.Format) > 0:
		if len(res.Structured) == 0 || string(res.Structured) == "null" {
			return nil, fmt.Errorf("the run ended without structured output: %s", res.FinalText) // FR-006.9
		}
		if config.ProviderOf(j.be.Name()) != config.BackendClaude {
			// FR-031.2: Claude Code checks the schema itself. The other backends get the check of FR-007.6.
			if err := prompt.CheckJSON(ctx, j.req.Format, res.Structured); err != nil {
				return nil, err
			}
		}
		// A structured-output run ends with stop_reason tool_use inside Claude Code. For the
		// client the reply is a finished text reply (FR-006.4).
		return &reply{content: []map[string]any{{"type": "text", "text": string(res.Structured)}}, stopReason: "end_turn"}, nil
	default:
		texts := append([]string(nil), res.Texts...)
		rp := &reply{stopReason: res.StopReason} // FR-001.7
		if rp.stopReason == "" {
			rp.stopReason = "end_turn"
		}
		if i, k, seq := firstStop(texts, j.req.StopSequences); i >= 0 { // FR-006.6
			texts = append(texts[:i:i], texts[i][:k])
			rp.stopReason, rp.stopSeq = "stop_sequence", &seq
		}
		for _, t := range texts {
			rp.content = append(rp.content, map[string]any{"type": "text", "text": t})
		}
		if rp.content == nil {
			rp.content = []map[string]any{}
		}
		return rp, nil
	}
}

// firstStop finds the first stop sequence in the text blocks: block index, byte offset, sequence.
func firstStop(texts, seqs []string) (int, int, string) {
	for i, t := range texts {
		if k, seq := earliest(t, seqs); k >= 0 {
			return i, k, seq
		}
	}
	return -1, -1, ""
}

func earliest(text string, seqs []string) (int, string) {
	best, bestSeq := -1, ""
	for _, s := range seqs {
		if s == "" {
			continue
		}
		if k := strings.Index(text, s); k >= 0 && (best < 0 || k < best || (k == best && len(s) > len(bestSeq))) {
			best, bestSeq = k, s
		}
	}
	return best, bestSeq
}

func usageMap(u backend.Usage) map[string]any {
	return map[string]any{
		"input_tokens":                u.InputTokens,
		"output_tokens":               u.OutputTokens,
		"cache_creation_input_tokens": u.CacheCreationInputTokens,
		"cache_read_input_tokens":     u.CacheReadInputTokens,
	}
}

func (s *Server) logOutcome(j *job, o *outcome) {
	j.row.InputTokens, j.row.OutputTokens = o.usage.InputTokens, o.usage.OutputTokens
	j.row.CacheCreation, j.row.CacheRead = o.usage.CacheCreationInputTokens, o.usage.CacheReadInputTokens
	j.row.CostUSD = o.cost
	j.row.ClaudeVersion = o.version
	j.row.RunMS = o.duration.Milliseconds()
	j.row.Denied = strings.Join(o.denied, ",")
}

// replyHeaders sets the headers of a finished run (FR-020, FR-030).
func replyHeaders(h http.Header, j *job, o *outcome) {
	if n := config.ProviderOf(j.be.Name()); n == config.BackendClaude || n == config.BackendOpenCode {
		h.Set("x-modeltap-cost-usd", strconv.FormatFloat(o.cost, 'f', 6, 64)) // FR-020.2, FR-037.10. None for codex and agy (FR-030.4)
	}
	h.Set("x-modeltap-duration-ms", strconv.FormatInt(time.Since(j.start).Milliseconds(), 10))
	h.Set(versionHeader(j.be.Name()), o.version) // FR-020.1, FR-030.9
	if o.last.Effort != "" {
		h.Set("x-modeltap-effort", o.last.Effort) // FR-036.4
	}
	if len(o.denied) > 0 {
		h.Set("x-modeltap-denied", strings.Join(o.denied, ", ")) // FR-030.7
	}
	h.Set("Content-Type", "application/json")
}

// jsonReply serves a non-streamed request (FR-001.1, FR-001.2, FR-020).
func (s *Server) jsonReply(ctx context.Context, w http.ResponseWriter, r *http.Request, j *job) {
	o, rp, e := s.execute(ctx, j, nil)
	s.logOutcome(j, o)
	j.row.TTFBMS = time.Since(j.start).Milliseconds()
	if e != nil {
		j.status, j.errType = e.Status, e.Type
		if e.Status != 499 {
			writeError(w, j.rid, e)
		}
		return
	}
	j.row.StopReason = rp.stopReason
	msg := map[string]any{
		"id": prompt.NewID("msg_"), "type": "message", "role": "assistant", "model": j.model.ID,
		"content": rp.content, "stop_reason": rp.stopReason, "stop_sequence": rp.stopSeq, "usage": usageMap(o.usage),
	}
	b, _ := json.Marshal(msg)
	replyHeaders(w.Header(), j, o)
	w.WriteHeader(200)
	w.Write(b)
	j.status = 200
	if j.content {
		j.reply = string(b)
	}
}
