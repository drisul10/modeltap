package codex

import (
	"encoding/json"
	"fmt"
	"time"

	"modeltap/internal/api"
	"modeltap/internal/backend"
	"modeltap/internal/signin"
)

// window is a rate-limit window of the account.
type window struct {
	UsedPercent        int    `json:"usedPercent"`
	WindowDurationMins *int64 `json:"windowDurationMins"`
	ResetsAt           *int64 `json:"resetsAt"`
}

// snapshot is the rate-limit state of the account.
type snapshot struct {
	Primary              *window `json:"primary"`
	Secondary            *window `json:"secondary"`
	RateLimitReachedType *string `json:"rateLimitReachedType"`
	SpendControlReached  *bool   `json:"spendControlReached"`
	PlanType             string  `json:"planType"`
	Credits              *struct {
		HasCredits bool `json:"hasCredits"`
	} `json:"credits"`
}

// limitsResult is the answer of account/rateLimits/read.
type limitsResult struct {
	OrdinaryUsageAllowed *bool     `json:"ordinaryUsageAllowed"`
	RateLimits           *snapshot `json:"rateLimits"`
}

// refusal checks the limits before a turn (FR-034.1). Ordinary usage that is not allowed, a
// reached limit type, a spend control stop, or a window at 100% refuses the run, because the next
// turn could then use paid credits. A null ordinaryUsageAllowed means unknown and does not
// refuse by itself. It returns the reason, or "".
func (l *limitsResult) refusal() string {
	if l.OrdinaryUsageAllowed != nil && !*l.OrdinaryUsageAllowed {
		return "ordinary usage of the ChatGPT plan is not allowed now"
	}
	s := l.RateLimits
	if s == nil {
		return ""
	}
	if s.RateLimitReachedType != nil && *s.RateLimitReachedType != "" {
		return "the ChatGPT plan reports " + *s.RateLimitReachedType
	}
	if s.SpendControlReached != nil && *s.SpendControlReached {
		return "the spend control of the ChatGPT plan is reached"
	}
	for _, w := range []*window{s.Primary, s.Secondary} {
		if w != nil && w.UsedPercent >= 100 {
			return fmt.Sprintf("a usage limit window of the ChatGPT plan is at %d%%", w.UsedPercent)
		}
	}
	return ""
}

// rateLimit returns the plan status with the reset time of the most used window.
func (s *snapshot) rateLimit(refused bool) *backend.RateLimit {
	if s == nil {
		return nil
	}
	rl := &backend.RateLimit{Status: "allowed"}
	if refused {
		rl.Status = "rejected"
	}
	var best *window
	for _, w := range []*window{s.Primary, s.Secondary} {
		if w != nil && w.ResetsAt != nil && (best == nil || w.UsedPercent > best.UsedPercent) {
			best = w
		}
	}
	if best != nil {
		rl.ResetsAt = *best.ResetsAt
	}
	return rl
}

// turnError is the error of a failed turn.
type turnError struct {
	Message        string          `json:"message"`
	CodexErrorInfo json.RawMessage `json:"codexErrorInfo"`
}

func (e *turnError) info() string {
	var s string
	if json.Unmarshal(e.CodexErrorInfo, &s) == nil {
		return s
	}
	return ""
}

// turnFailure maps a failed turn to an Anthropic error (FR-030.6, FR-034.2). plan is true for a
// usage-limit error, which pauses the codex backend.
func turnFailure(e *turnError, rl *backend.RateLimit, home string) (*api.Error, bool) {
	if e == nil {
		return &api.Error{Status: 500, Type: api.APIError, Message: "the codex turn failed without an error"}, false
	}
	switch e.info() {
	case "usageLimitExceeded":
		return &api.Error{Status: 429, Type: api.RateLimit, Message: "the ChatGPT plan limit of codex is reached", RetryAfter: backend.RetryAfter(rl, time.Now())}, true
	case "serverOverloaded":
		return &api.Error{Status: 529, Type: api.Overloaded, Message: "codex reports that the OpenAI servers are overloaded"}, false
	case "unauthorized":
		return loginError(home), false
	}
	return &api.Error{Status: 500, Type: api.APIError, Message: e.Message}, false
}

func loginError(home string) *api.Error {
	home = signin.CodexFolder(home)
	return &api.Error{Status: 500, Type: api.APIError, NoRetry: true,
		Message: fmt.Sprintf("codex is not signed in with ChatGPT in the folder %s. Sign in with `CODEX_HOME=%s codex login`, then retry", home, home)}
}
