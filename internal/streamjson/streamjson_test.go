package streamjson

import (
	"errors"
	"io"
	"strings"
	"testing"

	"modeltap/internal/fake"
)

func decodeAll(t *testing.T, lines []string) (*Tracker, []*Event) {
	t.Helper()
	d := NewDecoder(strings.NewReader(strings.Join(lines, "\n")+"\n"), 32<<20)
	tr := &Tracker{}
	var all []*Event
	for {
		ev, err := d.Next()
		if err == io.EOF {
			return tr, all
		}
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, ev)
		tr.Add(ev)
	}
}

// FR-012.8: a line up to the limit parses, including a 2 MiB line.
func TestFR012_8_LinesUpToLimitParse(t *testing.T) {
	big := `{"type":"fake_big","pad":"` + strings.Repeat("x", 2<<20) + `"}`
	lines := append([]string{big}, fake.Fixture("plain")...)
	_, evs := decodeAll(t, lines)
	if evs[0].Type != "fake_big" || evs[len(evs)-1].Type != "result" {
		t.Fatalf("first %q last %q", evs[0].Type, evs[len(evs)-1].Type)
	}
	exact := strings.Repeat("y", 100)
	d := NewDecoder(strings.NewReader(exact+"\n"+exact), 100)
	for i := 0; i < 2; i++ {
		if l, err := d.ReadLine(); err != nil || len(l) != 100 {
			t.Fatalf("line %d: %d %v", i, len(l), err)
		}
	}
}

// FR-012.9: a line larger than the limit gives ErrLineTooLong.
func TestFR012_9_LineOverLimitFails(t *testing.T) {
	d := NewDecoder(strings.NewReader(strings.Repeat("z", 200<<10)+"\n{}\n"), 100<<10)
	if _, err := d.Next(); !errors.Is(err, ErrLineTooLong) {
		t.Fatalf("err %v", err)
	}
}

// FR-012.7: an event of an unknown type parses and reports Known() false, so the run skips it.
func TestFR012_7_UnknownEventTypeSkipped(t *testing.T) {
	_, evs := decodeAll(t, []string{`{"type":"brand_new_event","x":1}`, `{"type":"result","subtype":"success","result":"ok"}`})
	if evs[0].Known() || !evs[1].Known() {
		t.Fatal("Known() wrong")
	}
	d := NewDecoder(strings.NewReader("not json\n{\"type\":\"result\"}\n"), 1024)
	_, err := d.Next()
	var se *SyntaxError
	if !errors.As(err, &se) {
		t.Fatalf("err %v", err)
	}
	if ev, err := d.Next(); err != nil || ev.Type != "result" {
		t.Fatal("decoder did not go on after a bad line")
	}
}

// FR-003.7: an apiKeySource other than "none" fails the check.
func TestFR003_7_APIKeySourceMustBeNone(t *testing.T) {
	tr, _ := decodeAll(t, fake.Fixture("plain"))
	if err := CheckAPIKeySource(tr.Init); err != nil {
		t.Fatalf("recorded subscription run failed: %v", err)
	}
	tr.Init.APIKeySource = "ANTHROPIC_API_KEY"
	err := CheckAPIKeySource(tr.Init)
	var ie *InitError
	if !errors.As(err, &ie) || ie.Name != "ANTHROPIC_API_KEY" {
		t.Fatalf("err %v", err)
	}
}

// FR-004.7: the pure-mode init check allows StructuredOutput and builtin plugins, and names any other item.
func TestFR004_7_PureInitCheck(t *testing.T) {
	for _, name := range []string{"plain", "structured", "media", "tool_direct_call", "thinking_first"} {
		tr, _ := decodeAll(t, fake.Fixture(name))
		if err := CheckPureInit(tr.Init); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	tr, _ := decodeAll(t, fake.Fixture("structured"))
	if len(tr.Init.Tools) != 1 || tr.Init.Tools[0] != "StructuredOutput" {
		t.Fatalf("structured fixture tools %v", tr.Init.Tools)
	}
	cases := []struct {
		edit       func(m map[string]any)
		kind, name string
	}{
		{func(m map[string]any) { m["tools"] = []string{"Bash"} }, "tool", "Bash"},
		{func(m map[string]any) {
			m["mcp_servers"] = []map[string]string{{"name": "github", "status": "connected"}}
		}, "MCP server", "github"},
		{func(m map[string]any) {
			m["plugins"] = []map[string]string{{"name": "x", "path": "builtin"}, {"name": "caveman", "path": "/HOME/.claude/plugins/caveman"}}
		}, "plugin", "caveman"},
		{func(m map[string]any) { m["skills"] = []string{"humanizer"} }, "skill", "humanizer"},
		{func(m map[string]any) { m["slash_commands"] = []string{"review"} }, "skill", "review"},
	}
	for _, c := range cases {
		tr, _ := decodeAll(t, fake.Edit(fake.Fixture("plain"), "system", "init", c.edit))
		err := CheckPureInit(tr.Init)
		var ie *InitError
		if !errors.As(err, &ie) || ie.Kind != c.kind || ie.Name != c.name {
			t.Fatalf("want %s %s, got %v", c.kind, c.name, err)
		}
	}
}

// FR-012.11: a result with is_error true and subtype success parses as an error result.
func TestFR012_11_IsErrorWithSubtypeSuccess(t *testing.T) {
	tr, _ := decodeAll(t, fake.Fixture("output_limit"))
	r := tr.Result
	if r == nil || !r.IsError || r.Subtype != "success" || !strings.Contains(r.Result, "output token maximum") {
		t.Fatalf("%+v", r)
	}
}

// FR-002.7: thinking blocks are left out, and the text blocks are numbered from 0.
func TestFR002_7_ThinkingLeftOutTextFromZero(t *testing.T) {
	var got []TextEvent
	tr := &Tracker{OnText: func(e TextEvent) { got = append(got, e) }}
	d := NewDecoder(strings.NewReader(strings.Join(fake.Fixture("thinking_first"), "\n")), 1<<20)
	for {
		ev, err := d.Next()
		if err != nil {
			break
		}
		tr.Add(ev)
	}
	if len(got) < 3 || got[0].Kind != TextStart || got[0].Index != 0 || got[len(got)-1].Kind != TextStop {
		t.Fatalf("%+v", got)
	}
	for _, e := range got {
		if e.Index != 0 {
			t.Fatalf("index %d", e.Index)
		}
	}
	if txt := tr.Texts(); len(txt) != 1 || txt[0] != "208" {
		t.Fatalf("texts %q", txt)
	}
}

// FR-002.8: text from an assistant event after deltas is not counted twice.
func TestFR002_8_AssistantTextNotDuplicated(t *testing.T) {
	tr, _ := decodeAll(t, fake.Fixture("plain"))
	if txt := tr.Texts(); len(txt) != 1 || txt[0] != "OK" {
		t.Fatalf("texts %q", txt)
	}
}

// FR-002.9: without text deltas, the text comes from the assistant event, then from the result.
func TestFR002_9_TextFromAssistantOrResult(t *testing.T) {
	noDeltas := fake.Drop(fake.Fixture("plain"), func(m map[string]any) bool { return m["type"] == "stream_event" })
	tr, _ := decodeAll(t, noDeltas)
	if txt := tr.Texts(); len(txt) != 1 || txt[0] != "OK" || tr.StreamedBlocks() != 0 {
		t.Fatalf("texts %q", txt)
	}
	onlyResult := fake.Drop(noDeltas, func(m map[string]any) bool { return m["type"] == "assistant" })
	tr, _ = decodeAll(t, onlyResult)
	if txt := tr.Texts(); len(txt) != 1 || txt[0] != "OK" {
		t.Fatalf("texts %q", txt)
	}
}

func TestTrackerKeepsRateLimitRetriesAndErrors(t *testing.T) {
	tr, _ := decodeAll(t, fake.Fixture("synthetic_api_retry"))
	if tr.Retries != 2 || tr.RateLimit == nil || tr.RateLimit.Status != "allowed" || tr.Version() == "" {
		t.Fatalf("%+v", tr)
	}
	tr, _ = decodeAll(t, fake.Fixture("synthetic_login_error"))
	if tr.AssistantError != "authentication_failed" {
		t.Fatal(tr.AssistantError)
	}
}

func TestMain(m *testing.M) {
	fake.MainIfFake()
	m.Run()
}
