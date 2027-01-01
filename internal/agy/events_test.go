package agy

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"modeltap/internal/backend"
	"modeltap/internal/fake"
	"modeltap/internal/streamjson"
)

// deltas returns the text_delta values of the agent responses of a fixture, by step.
func deltas(t *testing.T, lines []string) map[int][]string {
	t.Helper()
	out := map[int][]string{}
	for _, l := range lines {
		var ev event
		if err := json.Unmarshal([]byte(l), &ev); err != nil {
			t.Fatal(err)
		}
		if s := ev.StepUpdate; s != nil && s.StepType == "agent_response" && s.TextDelta != "" {
			out[s.StepIndex] = append(out[s.StepIndex], s.TextDelta)
		}
	}
	return out
}

// FR-030.1: WHEN an agy run emits a step update with a text delta, THE system SHALL send the matching
// content_block_delta event before it reads the next event. Each agent response with text is one
// text block, and a thinking delta is not text.
func TestFR030_1_AgyTextDeltas(t *testing.T) {
	for _, name := range []string{"hook_deny", "schema_finish_denied", "synthetic_thinking_first"} {
		lines := fake.AgyFixture(name)
		e := setup(t, fake.Scenario{Runs: []fake.Run{{Lines: at(lines, "a05", "/nowhere")}}}, nil)
		req := request(t, "r1")
		if name == "schema_finish_denied" {
			req.Schema = []byte(`{"type":"object"}`)
		}
		o, evs := run(e, req)
		if o.Err != nil || o.Failure != nil {
			t.Fatalf("%s: %v %+v", name, o.Err, o.Failure)
		}
		if evs[0].Kind != backend.EventStarted || evs[0].Version != "1.5.25" {
			t.Fatalf("%s: first event %+v", name, evs[0])
		}
		var got [][]string
		output := -1
		for i, ev := range evs {
			switch {
			case ev.Kind == backend.EventOutput && output < 0:
				output = i
			case ev.Kind == backend.EventText && ev.Text.Kind == streamjson.TextStart:
				if ev.Text.Index != len(got) || output < 0 {
					t.Fatalf("%s: block start %d before output %d", name, ev.Text.Index, output)
				}
				got = append(got, nil)
			case ev.Kind == backend.EventText && ev.Text.Kind == streamjson.TextDelta:
				got[ev.Text.Index] = append(got[ev.Text.Index], ev.Text.Text)
			}
		}
		want := deltas(t, lines)
		steps := make([]int, 0, len(want))
		for s := range want {
			steps = append(steps, s)
		}
		slices.Sort(steps)
		if len(got) != len(steps) || o.StreamedBlocks != len(steps) {
			t.Fatalf("%s: %d blocks, want %d", name, len(got), len(steps))
		}
		for i, s := range steps {
			if !slices.Equal(got[i], want[s]) || o.Texts[i] != strings.Join(want[s], "") {
				t.Fatalf("%s: block %d %q, want %q", name, i, got[i], want[s])
			}
		}
		if strings.Contains(strings.Join(o.Texts, ""), "Thinking about it") {
			t.Fatalf("%s: thinking became text", name)
		}
	}
}

// FR-030.3: WHEN an agy run ends, THE system SHALL report its input tokens as input_tokens, its cache
// read tokens as cache_read_input_tokens, and its output tokens, which include the thinking tokens,
// as output_tokens. The counts come from the result, which sums the steps.
func TestFR030_3_AgyUsage(t *testing.T) {
	for name, want := range map[string]backend.Usage{
		"plain":                    {InputTokens: 14531, OutputTokens: 20},
		"files":                    {InputTokens: 4178, OutputTokens: 250, CacheReadInputTokens: 26876},
		"synthetic_thinking_first": {InputTokens: 2100, OutputTokens: 60},
	} {
		e := setup(t, fake.Scenario{Runs: []fake.Run{{Lines: fake.Drop(fake.AgyFixture(name), func(m map[string]any) bool {
			su, _ := m["step_update"].(map[string]any)
			return su != nil && su["step_type"] == "tool"
		})}}}, nil)
		o, _ := run(e, request(t, "r1"))
		if o.Err != nil || o.Failure != nil || o.Usage != want || o.CostUSD != 0 {
			t.Fatalf("%s: usage %+v, want %+v (%v %+v)", name, o.Usage, want, o.Err, o.Failure)
		}
	}
}

// FR-030.5: WHEN an agy request has output_config.effort, THE system SHALL pass the value as the
// reasoning effort of the run.
func TestFR030_5_AgyEffort(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, nil)
	req := request(t, "r1")
	req.Effort = "high"
	run(e, req)
	run(e, request(t, "r2"))
	ecs := fake.Echoes(t, e.link)
	if pairs(ecs[0].Args)["--effort"] != "high" || slices.Contains(ecs[1].Args, "--effort") {
		t.Fatalf("args %q / %q", ecs[0].Args, ecs[1].Args)
	}
}

// FR-030.6: IF an agy result has the status ERROR, THEN THE system SHALL return the error of FR-012.3
// to FR-012.5 that applies, or HTTP 500 with type api_error and the error text. An unknown model gave
// "invalid model selection".
func TestFR030_6_AgyErrorResult(t *testing.T) {
	overloaded := `{"event":"result","result":{"conversation_id":"","status":"ERROR","response":"","error":"UNAVAILABLE: the model is overloaded. Try again later.","num_turns":0}}`
	noText := `{"event":"result","result":{"conversation_id":"","status":"ERROR","response":"","num_turns":0}}`
	for _, c := range []struct {
		run    fake.Run
		status int
		typ    string
		text   string
	}{
		{fake.Run{Fixture: "bad_model"}, 500, "api_error", `invalid model selection (--model "gemini-no-such-model" --effort ""): model gemini-no-such-model is not recognized as a known model or custom model in settings`},
		{fake.Run{Fixture: "image_block"}, 500, "api_error", `stream input content block type "image" is not supported (only "text")`},
		{fake.Run{Lines: []string{overloaded}}, 529, "overloaded_error", "overloaded"},
		{fake.Run{Lines: []string{noText}}, 500, "api_error", "the agy run ended with the status ERROR"},
		{fake.Run{Lines: []string{fake.AgyFixture("plain")[0]}}, 500, "api_error", "ended without a result"},
	} {
		e := setup(t, fake.Scenario{Runs: []fake.Run{c.run}}, nil)
		o, _ := run(e, request(t, "r1"))
		f := o.Failure
		if f == nil || f.Status != c.status || f.Type != c.typ || !strings.Contains(f.Message, c.text) || strings.Contains(f.Message, "\n") || o.PlanLimit {
			t.Fatalf("%+v: %+v %v", c.run.Fixture, f, o.Err)
		}
	}
}

// FR-030.7: WHEN an agy run ends with denied actions, THE system SHALL return the reply as the run
// produced it, also when it is empty, and name the denied actions. In the live agent canary agy
// denied the read outside the folder and replied with an empty text.
func TestFR030_7_AgyDeniedActions(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Lines: fake.Drop(fake.AgyFixture("agent"), func(m map[string]any) bool {
		su, _ := m["step_update"].(map[string]any)
		return su != nil && su["state"] == "DONE" && su["step_type"] == "tool"
	})}}}, nil)
	o, _ := run(e, request(t, "r1"))
	if o.Err != nil || o.Failure != nil || o.FinalText != "" || len(o.Texts) != 0 || !slices.Equal(o.Denied, []string{"read_file"}) {
		t.Fatalf("%v %+v %q %q %v", o.Err, o.Failure, o.FinalText, o.Texts, o.Denied)
	}
	if o.Usage.InputTokens != 2113 {
		t.Fatalf("usage %+v", o.Usage)
	}
}

// FR-034.2: IF an agy run ends with a usage-limit error, THEN THE system SHALL return HTTP 429 with
// type rate_limit_error and a retry-after header, and pause new runs of the backend until the reset
// time. The usage-limit text is a guess (synthetic fixture).
func TestFR034_2_AgyUsageLimit(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "synthetic_usage_limit"}}}, nil)
	start := time.Now()
	o, _ := run(e, request(t, "r1"))
	f := o.Failure
	wait := int64((2*time.Hour + 10*time.Minute).Seconds())
	if f == nil || f.Status != 429 || f.Type != "rate_limit_error" || !o.PlanLimit || f.RetryAfter < int(wait)-5 || f.RetryAfter > int(wait)+5 {
		t.Fatalf("%+v plan %v", f, o.PlanLimit)
	}
	if o.RateLimit == nil || o.RateLimit.Status != "rejected" || o.RateLimit.ResetsAt < start.Unix()+wait-5 || o.RateLimit.ResetsAt > time.Now().Unix()+wait+5 {
		t.Fatalf("rate limit %+v", o.RateLimit)
	}
	for msg, want := range map[string]time.Duration{
		"resets in 2h 10m":                    2*time.Hour + 10*time.Minute,
		"Quota exceeded. Resets in 45m.":      45 * time.Minute,
		"limit reached, reset in 30s":         30 * time.Second,
		"RESOURCE_EXHAUSTED with no time":     0,
		"resets in 1h":                        time.Hour,
		"usage limit; resets in 3h 5m 10s ok": 3*time.Hour + 5*time.Minute + 10*time.Second,
	} {
		if got := resetsIn(msg); got != want {
			t.Errorf("%q: %s, want %s", msg, got, want)
		}
	}
	// Without a reset time the 429 asks for a retry after 60 seconds, and the pause lasts that long.
	_, rl, plan := resultFailure("ERROR", "RESOURCE_EXHAUSTED: quota", nil, time.Now())
	if !plan || rl.ResetsAt != 0 || backend.RetryAfter(rl, time.Now()) != 60 {
		t.Fatalf("no reset time: %+v %v", rl, plan)
	}
}

// FR-034.2: the error for an unknown model has the name of the client in it. A name such as RESOURCE_EXHAUSTED does
// not count as a plan limit, which would pause agy for every project.
func TestFR034_2_ModelNameIsNoLimit(t *testing.T) {
	for _, name := range []string{"RESOURCE_EXHAUSTED", "unauthenticated", "UNAVAILABLE"} {
		msg := `invalid model selection (--model "` + name + `" --effort ""): model ` + name + ` is not recognized`
		if e, rl, limit := resultFailure("ERROR", msg, loginError("", "h", "p"), time.Now()); e.Status != 500 || !strings.Contains(e.Message, name) || rl != nil || limit {
			t.Errorf("%s: %+v %v %v", name, e, rl, limit)
		}
	}
}
