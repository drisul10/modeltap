package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"modeltap/internal/api"
	"modeltap/internal/proc"
	"modeltap/internal/prompt"
)

// SignIn checks the sign-in of the codex home without a model request (FR-035.1). It starts the
// app-server, reads the account rate limits as a run does before its turn (FR-034.1), and ends. It
// returns the plan status, or the error that a run would get.
func (c *Codex) SignIn(ctx context.Context) (string, *api.Error) {
	dir, err := proc.MakeRunDir(c.runsDir(), "doctor-"+prompt.NewID(""))
	if err != nil {
		return "", &api.Error{Status: 500, Type: api.APIError, Message: err.Error()}
	}
	defer os.RemoveAll(dir)
	p, err := proc.Start(ctx, proc.Spec{Path: c.cfg.Path, Args: appServerArgs(dir, nil, false), Dir: dir, Env: c.Env(nil),
		RunDir: dir, Timeout: time.Minute, Idle: 30 * time.Second, CancelGrace: c.cfg.CancelGrace})
	if err != nil {
		return "", &api.Error{Status: 500, Type: api.APIError, Message: err.Error()}
	}
	send := func(id int, method string, params any) {
		m := map[string]any{"jsonrpc": "2.0", "method": method}
		if params != nil {
			m["params"] = params
		}
		if id > 0 {
			m["id"] = id
		}
		b, _ := json.Marshal(m)
		p.Stdin.Write(append(b, '\n'))
	}
	var status string
	var fail *api.Error
	done := false
	end := func() {
		if !done {
			done = true
			p.Stdin.Close()
			time.AfterFunc(100*time.Millisecond, p.Kill)
		}
	}
	send(idInit, "initialize", map[string]any{"clientInfo": map[string]any{"name": c.cfg.ClientName, "version": c.cfg.Version}})
	for line := range proc.ReadLines(p.Stdout, c.cfg.MaxLineBytes, p) {
		m := &message{}
		if json.Unmarshal(line, m) != nil {
			continue
		}
		var id int
		json.Unmarshal(m.ID, &id)
		switch {
		case m.Method == "account/updated":
			var a struct {
				AuthMode *string `json:"authMode"`
			}
			json.Unmarshal(m.Params, &a)
			if a.AuthMode != nil && *a.AuthMode != "chatgpt" { // FR-026.5
				fail = &api.Error{Status: 500, Type: api.APIError, Message: fmt.Sprintf("codex uses the sign-in mode %q, not the ChatGPT login (\"chatgpt\")", *a.AuthMode)}
				end()
			}
		case len(m.ID) > 0 && m.Method != "":
			// A request of the server, such as a token refresh or a sign-in: declined (FR-026.7).
			b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32601, "message": "modeltap does not answer " + m.Method}})
			p.Stdin.Write(append(b, '\n'))
		case id == idInit && m.Error == nil:
			send(0, "initialized", nil)
			send(idLimits, "account/rateLimits/read", map[string]any{})
		case id == idInit || (id == idLimits && m.Error != nil):
			if fail == nil {
				fail = loginError(c.cfg.Home)
			}
			end()
		case id == idLimits:
			var l limitsResult
			json.Unmarshal(m.Result, &l)
			status = l.describe()
			if why := l.refusal(); why != "" {
				status += ". Runs are refused now: " + why
			}
			end()
		}
	}
	res, reason := p.Wait()
	if fail != nil {
		return "", fail
	}
	if status == "" {
		msg := "the codex app-server ended before it answered the account check"
		if reason != nil && !errors.Is(reason, proc.ErrCanceled) {
			msg += ": " + reason.Error()
		}
		if s := strings.TrimSpace(res.Stderr); s != "" {
			msg += ": " + lastLine(s)
		}
		return "", &api.Error{Status: 500, Type: api.APIError, Message: msg}
	}
	return status, nil
}

// describe prints the plan type and the use of each limit window.
func (l *limitsResult) describe() string {
	s := l.RateLimits
	if s == nil {
		return "signed in with ChatGPT, no plan limits reported"
	}
	out := "signed in with ChatGPT"
	if s.PlanType != "" {
		out += ", plan " + s.PlanType
	}
	for _, w := range []*window{s.Primary, s.Secondary} {
		if w == nil {
			continue
		}
		name := "a window"
		if w.WindowDurationMins != nil {
			name = fmt.Sprintf("the %s window", windowName(*w.WindowDurationMins))
		}
		out += fmt.Sprintf(", %s %d%% used", name, w.UsedPercent)
	}
	return out
}

func windowName(mins int64) string {
	switch {
	case mins%(7*24*60) == 0:
		return fmt.Sprintf("%d-week", mins/(7*24*60))
	case mins%60 == 0:
		return fmt.Sprintf("%d-hour", mins/60)
	}
	return fmt.Sprintf("%d-minute", mins)
}

func lastLine(s string) string {
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}
