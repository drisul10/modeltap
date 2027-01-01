package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"modeltap/internal/api"
	"modeltap/internal/backend"
	"modeltap/internal/proc"
)

// execEvent is one line of `codex exec --json`.
type execEvent struct {
	Type string `json:"type"`
	Item *struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Message string `json:"message"`
	} `json:"item"`
	Usage *struct {
		InputTokens       int64 `json:"input_tokens"`
		CachedInputTokens int64 `json:"cached_input_tokens"`
		OutputTokens      int64 `json:"output_tokens"`
	} `json:"usage"`
	Message string     `json:"message"`
	Error   *turnError `json:"error"`
}

// execItems maps the item types of exec to the app-server names of allowedPure.
var execItems = map[string]string{"agent_message": "agentMessage", "reasoning": "reasoning", "error": "error"}

// runExec runs a pure-mode request on `codex exec --json` (the fallback driver). It sends no text deltas,
// and it cannot read the rate limits before the turn, so FR-034.1 does not hold on this driver.
func (c *Codex) runExec(ctx context.Context, req *backend.Request, onEvent func(backend.Event)) *backend.Outcome {
	out := &backend.Outcome{ExitCode: -1, StopReason: "end_turn"}
	emit := func(e backend.Event) {
		if onEvent != nil {
			onEvent(e)
		}
	}
	if req.Agent != nil {
		out.Failure = api.Errorf(403, api.Permission, "agent mode on codex needs the app-server driver")
		return out
	}
	dir, err := proc.MakeRunDir(c.runsDir(), req.ID)
	if err != nil {
		out.Err = err
		return out
	}
	defer os.RemoveAll(dir)
	input, images, err := materialize(dir, req.Input)
	if err == nil {
		err = proc.WriteFile(filepath.Join(dir, "system.txt"), []byte(req.System))
	}
	schemaFile := ""
	strict, serr := strictOf(req.Schema)
	if serr != nil {
		out.Failure = api.Errorf(400, api.InvalidRequest, "%s", serr.Error())
		return out
	}
	if err == nil && strict != nil {
		schemaFile = filepath.Join(dir, "schema.json")
		err = proc.WriteFile(schemaFile, strict.Schema) // FR-031.1
	}
	if err != nil {
		out.Err = err
		return out
	}
	p, err := proc.Start(ctx, proc.Spec{Path: c.cfg.Path, Args: execArgs(dir, req.Model, req.Effort, schemaFile, images), Dir: dir,
		Env: c.Env(req.ExtraEnv), RunDir: dir, Timeout: req.Timeout, Idle: req.Idle, CancelGrace: c.cfg.CancelGrace})
	if err != nil {
		out.Err = err
		return out
	}
	go func() {
		p.Stdin.Write([]byte(promptText(input))) // FR-027.6
		p.Stdin.Close()
	}()
	var texts []string
	completed := false
	for line := range proc.ReadLines(p.Stdout, c.cfg.MaxLineBytes, p) {
		ev := &execEvent{}
		if err := json.Unmarshal(line, ev); err != nil {
			c.cfg.Log.Debug("skipped a codex line that does not parse", "run", req.ID, "bytes", len(line))
			continue
		}
		if ev.Type == "thread.started" {
			emit(backend.Event{Kind: backend.EventStarted})
		}
		stop, done := c.execLine(ev, out, &texts, emit)
		if stop != nil && out.Failure == nil {
			out.Failure = stop
			p.Stop(errStopped)
		}
		completed = completed || done
	}
	res, reason := p.Wait()
	out.ExitCode, out.Stderr, out.Duration = res.ExitCode, res.Stderr, res.Duration
	if reason != nil && !errors.Is(reason, errStopped) {
		out.Err = reason
	}
	out.Texts = texts
	if len(texts) > 0 {
		out.FinalText = texts[len(texts)-1]
	}
	out.Structured = structured(strict, out.FinalText, c.cfg.Log, req.ID)
	if out.Err == nil && out.Failure == nil && !completed {
		c.cfg.Log.Error("codex ended without a completed turn", "id", req.ID, "exit_code", res.ExitCode, "stderr_tail", res.Stderr)
		out.Failure = &api.Error{Status: 500, Type: api.APIError, Message: "the codex process ended without a completed turn"}
	}
	return out
}

// execLine maps one exec line onto the outcome. It returns the failure that stops the run, and
// whether the turn completed. exec sends the reply in one item, so the text goes out at the end.
func (c *Codex) execLine(ev *execEvent, out *backend.Outcome, texts *[]string, emit func(backend.Event)) (stop *api.Error, completed bool) {
	switch ev.Type {
	case "item.started", "item.completed":
		if ev.Item == nil {
			return nil, false
		}
		name, ok := execItems[ev.Item.Type]
		if !ok || !(allowedPure[name] || name == "error") {
			return &api.Error{Status: 500, Type: api.APIError, NoRetry: true, Message: fmt.Sprintf("the codex run started the item %q, which this mode does not allow", ev.Item.Type)}, false
		}
		switch {
		case name == "error":
			c.cfg.Log.Warn("codex error item", "message", ev.Item.Message) // FR-026.9
		case name == "agentMessage" && ev.Type == "item.completed":
			*texts = append(*texts, ev.Item.Text)
			emit(backend.Event{Kind: backend.EventOutput})
		}
	case "turn.completed":
		if u := ev.Usage; u != nil {
			out.Usage = backend.Usage{InputTokens: u.InputTokens - u.CachedInputTokens, CacheReadInputTokens: u.CachedInputTokens, OutputTokens: u.OutputTokens}
		}
		return nil, true
	case "turn.failed":
		f, plan := turnFailure(ev.Error, nil, c.cfg.Home)
		out.PlanLimit = plan
		return f, false
	case "error":
		c.cfg.Log.Warn("codex error", "message", strings.TrimSpace(ev.Message))
	}
	return nil, false
}
