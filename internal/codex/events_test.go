package codex

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"modeltap/internal/backend"
	"modeltap/internal/fake"
	"modeltap/internal/streamjson"
)

// The exec fallback: the reply, the usage, the overrides, a failed turn, and no agent mode.
func TestCodexExecFallback(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "exec_ref"}, {Fixture: "exec_bad_model"}}}, func(c *Config) { c.Driver = DriverExec })
	req := request(t, "r1")
	req.Effort = "low"
	o, evs := run(e, req)
	if o.Err != nil || o.Failure != nil || o.FinalText != "OK" || strings.Join(o.Texts, "|") != "OK" {
		t.Fatalf("%v %+v %q", o.Err, o.Failure, o.Texts)
	}
	if o.Usage.InputTokens != 6742-2432 || o.Usage.CacheReadInputTokens != 2432 || o.Usage.OutputTokens != 5 {
		t.Fatalf("usage %+v", o.Usage)
	}
	if len(evs) == 0 || evs[0].Kind != backend.EventStarted {
		t.Fatalf("events %+v", evs)
	}
	ec := fake.Echoes(t, e.link)[0]
	pairs := argPairs(ec.Args)
	for _, want := range []string{"exec --json", "-s read-only", "-m gpt-6-luna", `-c model_reasoning_effort="low"`, "--disable shell_snapshot"} {
		if !pairs[want] {
			t.Errorf("argument %q missing: %v", want, ec.Args)
		}
	}
	if ec.Args[len(ec.Args)-1] != "-" || ec.Stdin != "Hi" || ec.FileText["system.txt"] != "Reply with OK." ||
		!strings.Contains(strings.Join(ec.Args, " "), "model_instructions_file=") {
		t.Fatalf("stdin %q files %v args %v", ec.Stdin, ec.FileText, ec.Args)
	}
	o, _ = run(e, request(t, "r2"))
	if o.Failure == nil || o.Failure.Status != 500 || !strings.Contains(o.Failure.Message, "not supported when using Codex with a ChatGPT account") {
		t.Fatalf("bad model: %+v", o.Failure)
	}
	req = request(t, "r3")
	req.Agent = &backend.Agent{WorkDir: t.TempDir(), Sandbox: "read-only"}
	if o, _ := run(e, req); o.Failure == nil || o.Failure.Status != 403 {
		t.Fatalf("agent mode on exec: %+v", o.Failure)
	}
}

// FR-030.1: WHEN a codex run emits an agent message delta, THE system SHALL send the matching
// content_block_delta event to a streaming client before it reads the next event. Here: each delta
// is an EventText event in order, one block, after the output event.
func TestFR030_1_CodexDeltas(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Lines: clean()}}}, nil)
	o, evs := run(e, request(t, "r1"))
	var kinds []string
	var text strings.Builder
	n := 0
	for _, ev := range evs {
		switch ev.Kind {
		case backend.EventStarted:
			kinds = append(kinds, "started:"+ev.Version)
		case backend.EventOutput:
			kinds = append(kinds, "output")
		case backend.EventText:
			if ev.Text.Index != 0 {
				t.Fatalf("block index %d", ev.Text.Index)
			}
			switch ev.Text.Kind {
			case streamjson.TextStart:
				kinds = append(kinds, "start")
			case streamjson.TextDelta:
				n++
				text.WriteString(ev.Text.Text)
			case streamjson.TextStop:
				kinds = append(kinds, "stop")
			}
		}
	}
	if strings.Join(kinds, ",") != "started:0.173.0,output,start,stop" || n != 68 {
		t.Fatalf("events %v, %d deltas", kinds, n)
	}
	if text.String() != o.FinalText || o.StreamedBlocks != 1 || o.Version != "0.173.0" || !strings.HasSuffix(o.FinalText, "thirty") {
		t.Fatalf("text %q streamed %d version %q", o.FinalText, o.StreamedBlocks, o.Version)
	}
}

// FR-030.2: WHEN a codex turn completes, THE system SHALL report its input tokens minus its cached
// input tokens as input_tokens, its cached input tokens as cache_read_input_tokens, and its output
// tokens as output_tokens, and SHALL NOT add its reasoning output tokens.
func TestFR030_2_CodexUsage(t *testing.T) {
	lines := edit(clean(), "thread/tokenUsage/updated", func(p map[string]any) {
		p["tokenUsage"].(map[string]any)["total"] = map[string]any{"totalTokens": 6900, "inputTokens": 6742, "cachedInputTokens": 2432,
			"cacheWriteInputTokens": 0, "outputTokens": 72, "reasoningOutputTokens": 30}
	})
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Lines: lines}}}, nil)
	o, _ := run(e, request(t, "r1"))
	if o.Usage != (backend.Usage{InputTokens: 4310, CacheReadInputTokens: 2432, OutputTokens: 72}) {
		t.Fatalf("usage %+v", o.Usage)
	}
	if o.CostUSD != 0 { // FR-030.4
		t.Fatal("codex reported a cost")
	}
}

// FR-030.6: IF a codex turn fails, THEN THE system SHALL return the error of FR-012.3 to FR-012.5
// that applies, or HTTP 500 with type api_error and the error text.
func TestFR030_6_CodexFailedTurn(t *testing.T) {
	failed := func(info, msg string) []string {
		end := fmt.Sprintf(`{"method":"turn/completed","params":{"threadId":"thr_fake_1","turn":{"id":"turn_fake_1","items":[],"status":"failed","error":{"message":%q,"codexErrorInfo":%q}}}}`, msg, info)
		var out []string
		for _, l := range clean() {
			if strings.Contains(l, `"method":"item/`) || strings.Contains(l, `"method":"turn/completed"`) {
				continue
			}
			out = append(out, l)
		}
		return append(out, end)
	}
	cases := []struct {
		info, msg string
		status    int
		typ, text string
		plan      bool
	}{
		{"modelNotFound", "The 'gpt-x' model is not supported when using Codex with a ChatGPT account.", 500, "api_error", "not supported when using Codex", false},
		{"serverOverloaded", "busy", 529, "overloaded_error", "overloaded", false},
		{"unauthorized", "401", 500, "api_error", "codex login", false},
		{"usageLimitExceeded", "You've hit your usage limit.", 429, "rate_limit_error", "plan limit", true},
		{"other", "SOMETHING-ELSE", 500, "api_error", "SOMETHING-ELSE", false},
	}
	for _, tc := range cases {
		e := setup(t, fake.Scenario{Runs: []fake.Run{{Lines: failed(tc.info, tc.msg)}}}, nil)
		o, _ := run(e, request(t, "r1"))
		f := o.Failure
		if f == nil || f.Status != tc.status || f.Type != tc.typ || !strings.Contains(f.Message, tc.text) || o.PlanLimit != tc.plan {
			t.Fatalf("%s: %+v plan %v", tc.info, f, o.PlanLimit)
		}
	}
}

// FR-034.1: WHEN a codex run starts, THE system SHALL read the account rate limits, and IF ordinary
// usage is not allowed or a limit is reached, THEN THE system SHALL return HTTP 429 with type
// rate_limit_error and a retry-after header from the reset time of that limit window, and start no
// turn.
func TestFR034_1_CodexLimitsBeforeTurn(t *testing.T) {
	reset := time.Now().Add(90 * time.Minute).Unix()
	base := fake.CodexFixture("appserver_turn")[2] // the recorded answer: usage allowed
	variant := func(f func(res map[string]any)) string {
		m := map[string]any{}
		mustUnmarshal(t, base, &m)
		res := m["result"].(map[string]any)
		rl := res["rateLimits"].(map[string]any)
		rl["primary"].(map[string]any)["resetsAt"] = reset
		rl["secondary"].(map[string]any)["resetsAt"] = reset + 3600
		f(res)
		return fake.JSON(m)
	}
	// The retry-after time comes from the most used window: the weekly window at 6% in the recording,
	// or the 5-hour window when it is at 100%.
	cases := map[string]struct {
		f    func(res map[string]any)
		wait int
	}{
		"ordinary usage not allowed": {func(res map[string]any) { res["ordinaryUsageAllowed"] = false }, 9000},
		"window at 100%": {func(res map[string]any) {
			res["rateLimits"].(map[string]any)["primary"].(map[string]any)["usedPercent"] = 100
		}, 5400},
		"limit reached type": {func(res map[string]any) {
			res["rateLimits"].(map[string]any)["rateLimitReachedType"] = "rate_limit_reached"
		}, 9000},
		"spend control": {func(res map[string]any) { res["rateLimits"].(map[string]any)["spendControlReached"] = true }, 9000},
	}
	for name, tc := range cases {
		f := tc.f
		lines := []string{fake.CodexFixture("appserver_turn")[0], variant(f)}
		e := setup(t, fake.Scenario{Runs: []fake.Run{{Lines: lines}}}, nil)
		o, _ := run(e, request(t, "r1"))
		if o.Failure == nil || o.Failure.Status != 429 || o.Failure.Type != "rate_limit_error" || o.PlanLimit {
			t.Fatalf("%s: %+v", name, o.Failure)
		}
		if ra := o.Failure.RetryAfter; ra < tc.wait-100 || ra > tc.wait+1 {
			t.Fatalf("%s: retry-after %d, want about %d", name, ra, tc.wait)
		}
		if slices.Contains(methods(reqs(t, e)), "turn/start") || slices.Contains(methods(reqs(t, e)), "thread/start") {
			t.Fatalf("%s: a turn started: %v", name, methods(reqs(t, e)))
		}
	}
	// A null ordinaryUsageAllowed alone does not refuse.
	lines := clean()
	lines[2] = variant(func(res map[string]any) { res["ordinaryUsageAllowed"] = nil })
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Lines: lines}}}, nil)
	if o, _ := run(e, request(t, "r1")); o.Failure != nil {
		t.Fatalf("null ordinaryUsageAllowed refused: %+v", o.Failure)
	}
	// The account read fails without a sign-in.
	e = setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "synthetic_login_error"}}}, nil)
	if o, _ := run(e, request(t, "r1")); o.Failure == nil || o.Failure.Status != 500 || !strings.Contains(o.Failure.Message, "codex login") {
		t.Fatalf("login error: %+v", o.Failure)
	}
}

// FR-034.2 (backend part): a usage-limit turn returns 429 with a retry-after from the reset time of
// the most used window, and marks the plan limit that pauses the backend.
func TestFR034_2_CodexUsageLimitTurn(t *testing.T) {
	reset := time.Now().Add(2 * time.Hour).Unix()
	lines := fake.CodexFixture("synthetic_usage_limit_turn")
	m := map[string]any{}
	mustUnmarshal(t, lines[1], &m)
	rl := m["result"].(map[string]any)["rateLimits"].(map[string]any)
	rl["primary"].(map[string]any)["resetsAt"] = reset
	rl["primary"].(map[string]any)["usedPercent"] = 99
	lines[1] = fake.JSON(m)
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Lines: lines}}}, nil)
	o, _ := run(e, request(t, "r1"))
	if o.Failure == nil || o.Failure.Status != 429 || !o.PlanLimit || o.RateLimit == nil || o.RateLimit.ResetsAt != reset {
		t.Fatalf("%+v %+v", o.Failure, o.RateLimit)
	}
	if ra := o.Failure.RetryAfter; ra < 7100 || ra > 7201 {
		t.Fatalf("retry-after %d", ra)
	}
}

// Reasoning before the reply is not sent as text (FR-002.7 on codex).
func TestCodexReasoningFirst(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "synthetic_reasoning_first"}}}, nil)
	o, _ := run(e, request(t, "r1"))
	if o.Failure != nil || strings.Join(o.Texts, "|") != "OK" || o.Usage.OutputTokens != 9 {
		t.Fatalf("%+v %q %+v", o.Failure, o.Texts, o.Usage)
	}
}

func mustUnmarshal(t *testing.T, s string, v any) {
	t.Helper()
	if err := json.Unmarshal([]byte(s), v); err != nil {
		t.Fatal(err)
	}
}
