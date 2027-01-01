package backend

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"modeltap/internal/api"
	"modeltap/internal/prompt"
	"modeltap/internal/runner"
	"modeltap/internal/streamjson"
)

// Claude runs requests on `claude -p` through the v1 runner and stream-json reader.
type Claude struct {
	r       *runner.Runner
	name    string
	profile string
	log     *slog.Logger
}

// NewClaude returns the claude backend. profile is the config value, for the login error message.
func NewClaude(r *runner.Runner, profile string, log *slog.Logger) *Claude {
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Claude{r: r, name: "claude", profile: profile, log: log}
}

// NewClaudeAccount returns the backend of one more Claude login (FR-040). dir is its config folder.
func NewClaudeAccount(name string, r *runner.Runner, dir string, log *slog.Logger) *Claude {
	c := NewClaude(r, dir, log)
	c.name = name
	return c
}

// Name returns "claude", or the name of the account.
func (c *Claude) Name() string { return c.name }

// Encode builds the stream-json user message (FR-005).
func (c *Claude) Encode(_ context.Context, blocks []prompt.Block) ([]byte, error) {
	return prompt.Encode(blocks)
}

// CleanStale ends the claude runs of an earlier modeltap process (FR-013.4).
func (c *Claude) CleanStale() int { return c.r.CleanStale() }

// Run starts `claude -p`, checks its init event, and maps its stream-json events.
func (c *Claude) Run(ctx context.Context, req *Request, onEvent func(Event)) *Outcome {
	emit := func(e Event) {
		if onEvent != nil {
			onEvent(e)
		}
	}
	spec := runner.Spec{ID: req.ID, Model: req.Model, Effort: req.Effort, JSONSchema: req.Schema, System: req.System,
		Stdin: req.Input, ExtraEnv: req.ExtraEnv, Timeout: req.Timeout, Idle: req.Idle}
	if g := req.Agent; g != nil {
		spec.Agent = &runner.Agent{WorkDir: g.WorkDir, Tools: g.Tools, PermissionMode: g.PermissionMode, MaxBudgetUSD: g.MaxBudgetUSD}
	}
	tr := &streamjson.Tracker{OnText: func(e streamjson.TextEvent) { emit(Event{Kind: EventText, Text: e}) }}
	started := false
	res, err := c.r.Run(ctx, spec, func(ev *streamjson.Event) error {
		init := ev.Type == "system" && ev.Subtype == "init"
		if init {
			if err := streamjson.CheckAPIKeySource(ev); err != nil { // FR-003.7
				return err
			}
			if spec.Agent != nil {
				if err := streamjson.CheckAgentInit(ev, spec.Agent.Tools); err != nil { // FR-011.15
					return err
				}
			} else if err := streamjson.CheckPureInit(ev); err != nil { // FR-004.7
				return err
			}
			started = true
		} else if !started && (ev.Type == "stream_event" || ev.Type == "assistant" || ev.Type == "result" && !ev.IsError) {
			return &streamjson.InitError{Kind: "init"} // FR-004.7: nothing was checked
		}
		// FR-024.1: the overage refusal starts when the event arrives, not when the run ends.
		if ev.Type == "rate_limit_event" && ev.RateLimitInfo != nil {
			emit(Event{Kind: EventRateLimit, RateLimit: rateLimit(ev.RateLimitInfo)})
		}
		switch {
		case init:
			emit(Event{Kind: EventStarted, Version: ev.ClaudeCodeVersion})
		case ev.Type == "stream_event" && ev.Event != nil:
			var u *Usage
			if ev.Event.Type == "message_start" && ev.Event.Message != nil {
				u = ev.Event.Message.Usage
			}
			emit(Event{Kind: EventOutput, Usage: u})
		}
		tr.Add(ev)
		return nil
	})
	o := &Outcome{Version: tr.Version(), ExitCode: res.ExitCode, Stderr: res.Stderr, Duration: res.Duration, Err: err,
		RateLimit: rateLimit(tr.RateLimit), Texts: tr.Texts(), StreamedBlocks: tr.StreamedBlocks()}
	if r := tr.Result; r != nil {
		o.CostUSD = r.TotalCostUSD
		if r.Usage != nil {
			o.Usage = *r.Usage
		}
		o.FinalText, o.Structured, o.StopReason = r.Result, r.StructuredOutput, r.StopReason
	}
	if err != nil || (tr.Result != nil && !tr.Result.IsError && tr.Result.Subtype == "success") {
		return o
	}
	if tr.Result == nil {
		// FR-012.6: the error output goes to the process log, never to the client (FR-012.10).
		c.log.Error("claude ended without a result event", "id", req.ID, "exit_code", res.ExitCode, "stderr_tail", res.Stderr)
	}
	o.Failure = c.runError(tr)
	o.PlanLimit = o.Failure.Status == 429 && o.Failure.Type == api.RateLimit
	return o
}

// runError maps a failed run to the Anthropic error (FR-012.3, FR-012.4, FR-012.5, FR-012.11).
func (c *Claude) runError(tr *streamjson.Tracker) *api.Error {
	status := 0
	if tr.Result != nil && tr.Result.APIErrorStatus != nil {
		status = *tr.Result.APIErrorStatus
	}
	rl := tr.RateLimit
	switch {
	case tr.AssistantError == "rate_limit" || status == 429 || (rl != nil && rl.Status != "" && rl.Status != "allowed" && rl.Status != "allowed_warning"):
		return &api.Error{Status: 429, Type: api.RateLimit, Message: "the Claude plan limit is reached", RetryAfter: RetryAfter(rateLimit(rl), time.Now())}
	case tr.AssistantError == "overloaded" || status == 529:
		return &api.Error{Status: 529, Type: api.Overloaded, Message: "Claude is overloaded"}
	case tr.AssistantError == "authentication_failed" || status == 401:
		return &api.Error{Status: 500, Type: api.APIError, NoRetry: true,
			Message: fmt.Sprintf("Claude Code is not logged in for the profile %s. Log in again with that profile, for example `CLAUDE_CONFIG_DIR=%s claude`, then retry", c.profile, c.profile)}
	case tr.Result == nil:
		return &api.Error{Status: 500, Type: api.APIError, Message: "the claude process ended without a result"}
	case tr.Result.IsError:
		return &api.Error{Status: 500, Type: api.APIError, Message: tr.Result.Result}
	default:
		return &api.Error{Status: 500, Type: api.APIError, Message: fmt.Sprintf("the run ended with %s: %s", tr.Result.Subtype, strings.Join(tr.Result.Errors, "; "))}
	}
}

func rateLimit(rl *streamjson.RateLimitInfo) *RateLimit {
	if rl == nil {
		return nil
	}
	return &RateLimit{Status: rl.Status, ResetsAt: rl.ResetsAt, IsUsingOverage: rl.IsUsingOverage}
}
