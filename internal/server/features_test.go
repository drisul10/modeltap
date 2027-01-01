package server

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"modeltap/internal/config"
	"modeltap/internal/fake"
	"modeltap/internal/prompt"
)

var pngData = base64.StdEncoding.EncodeToString(append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 64)...))

func stdinContent(t *testing.T, h *harness) []map[string]any {
	t.Helper()
	var m struct {
		Message struct {
			Content []map[string]any `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal([]byte(h.lastEcho().Stdin), &m); err != nil {
		t.Fatal(err)
	}
	return m.Message.Content
}

// FR-008.1, FR-008.3: base64 images, PDFs, and text documents reach the run in the stream-json message.
func TestFR008_1_MediaInStreamJSON(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "media"}}}, nil)
	body := `{"model":"haiku","max_tokens":50,"messages":[{"role":"user","content":[{"type":"text","text":"Describe."},
		{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + pngData + `"}},
		{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0xLjQK"}},
		{"type":"document","title":"Note","source":{"type":"text","media_type":"text/plain","data":"The magic word is PELICAN."}}]}]}`
	resp, b := h.post(body, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	c := stdinContent(t, h)
	if len(c) != 4 || c[1]["type"] != "image" || c[2]["type"] != "document" || c[3]["title"] != "Note" {
		t.Fatalf("%v", c)
	}
	if src := c[1]["source"].(map[string]any); src["data"] != pngData || src["media_type"] != "image/png" {
		t.Fatalf("%v", src)
	}
	if r := h.lastRow(); r["image_count"] != int64(1) {
		t.Fatalf("%v", r["image_count"])
	}
	if txt := decodeMsg(t, b).Content[0]["text"].(string); !strings.Contains(txt, "PELICAN") {
		t.Fatalf("%q", txt)
	}
}

// FR-008.3: a PDF document reaches the run unchanged.
func TestFR008_3_PDFDocumentPasses(t *testing.T) {
	h := newHarness(t, plain, nil)
	h.post(`{"model":"haiku","max_tokens":5,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0xLjQK"}}]}]}`, nil)
	c := stdinContent(t, h)
	if src := c[0]["source"].(map[string]any); c[0]["type"] != "document" || src["data"] != "JVBERi0xLjQK" {
		t.Fatalf("%v", c)
	}
}

// FR-008.2: a URL image is downloaded and passed to the run as base64.
func TestFR008_2_URLImageAsBase64(t *testing.T) {
	img, _ := base64.StdEncoding.DecodeString(pngData)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write(img)
	}))
	defer srv.Close()
	h := newHarness(t, plain, func(c *config.Config) { c.Media.AllowLocalImageURLs = true })
	resp, b := h.post(`{"model":"haiku","max_tokens":5,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"url","url":"`+srv.URL+`/i.png"}}]}]}`, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	src := stdinContent(t, h)[0]["source"].(map[string]any)
	if src["type"] != "base64" || src["data"] != pngData {
		t.Fatalf("%v", src)
	}
}

// FR-008.10: by default a local image URL is refused with HTTP 400, and nothing is downloaded or run.
func TestFR008_10_LocalURLRefusedByDefault(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer srv.Close()
	h := newHarness(t, plain, nil)
	resp, b := h.post(`{"model":"haiku","max_tokens":5,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"url","url":"`+srv.URL+`/i.png"}}]}]}`, nil)
	if typ, _ := errType(t, b); resp.StatusCode != 400 || typ != "invalid_request_error" || hits != 0 || h.starts() != 0 {
		t.Fatalf("%d %s hits %d", resp.StatusCode, b, hits)
	}
}

// FR-008.5: a failed image download gives HTTP 400 with the URL.
func TestFR008_5_FailedDownloadOverHTTP(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	h := newHarness(t, plain, func(c *config.Config) { c.Media.AllowLocalImageURLs = true })
	resp, b := h.post(`{"model":"haiku","max_tokens":5,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"url","url":"`+srv.URL+`/gone.png"}}]}]}`, nil)
	if _, msg := errType(t, b); resp.StatusCode != 400 || !strings.Contains(msg, srv.URL+"/gone.png") {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
}

// FR-008.4, FR-008.7, FR-008.9: block type, media type, and image count checks give HTTP 400 and no run.
func TestFR008_7_MediaChecksOverHTTP(t *testing.T) {
	h := newHarness(t, plain, func(c *config.Config) { c.Media.MaxImages = 2 })
	img := `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + pngData + `"}}`
	for name, content := range map[string]string{
		"FR-008.4 block type": `[{"type":"container_upload","file_id":"f"}]`,
		"FR-008.7 media type": `[{"type":"image","source":{"type":"base64","media_type":"image/tiff","data":"` + pngData + `"}}]`,
		"FR-008.7 bytes":      `[{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"` + pngData + `"}}]`,
		"FR-008.9 count":      `[` + img + `,` + img + `,` + img + `]`,
	} {
		resp, b := h.post(`{"model":"haiku","max_tokens":5,"messages":[{"role":"user","content":`+content+`}]}`, nil)
		if typ, _ := errType(t, b); resp.StatusCode != 400 || typ != "invalid_request_error" {
			t.Fatalf("%s: %d %s", name, resp.StatusCode, b)
		}
	}
	if h.starts() != 0 {
		t.Fatal("a run started")
	}
}

// FR-008.6: a body over the limit gives HTTP 413 request_too_large.
func TestFR008_6_BodyLimit(t *testing.T) {
	h := newHarness(t, plain, func(c *config.Config) { c.Limits.MaxBodyBytes = 1000 })
	resp, b := h.post(`{"model":"haiku","max_tokens":5,"messages":[{"role":"user","content":"`+strings.Repeat("x", 2000)+`"}]}`, nil)
	if typ, _ := errType(t, b); resp.StatusCode != 413 || typ != "request_too_large" || h.starts() != 0 {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
}

// FR-008.8: an image over the size limit gives HTTP 413.
func TestFR008_8_ImageSizeOverHTTP(t *testing.T) {
	h := newHarness(t, plain, func(c *config.Config) { c.Media.MaxImageBytes = 32 })
	resp, b := h.post(`{"model":"haiku","max_tokens":5,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"`+pngData+`"}}]}]}`, nil)
	if typ, _ := errType(t, b); resp.StatusCode != 413 || typ != "request_too_large" {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
}

// FR-008.11: an encoded message over the standard input limit gives HTTP 413 and no run.
func TestFR008_11_StdinLimit(t *testing.T) {
	h := newHarness(t, plain, func(c *config.Config) { c.Limits.MaxStdinBytes = 500 })
	resp, b := h.post(`{"model":"haiku","max_tokens":5,"messages":[{"role":"user","content":"`+strings.Repeat("y", 600)+`"}]}`, nil)
	if typ, _ := errType(t, b); resp.StatusCode != 413 || typ != "request_too_large" || h.starts() != 0 {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
}

const formatBody = `{"model":"haiku","max_tokens":50,"output_config":{"format":{"type":"json_schema","schema":{"type":"object","properties":{"answer":{"type":"integer"}},"required":["answer"],"additionalProperties":false}}},"messages":[{"role":"user","content":"What is 6 times 7?"}]}`

// FR-006.3: output_config.format goes to the run with --json-schema as inline JSON.
func TestFR006_3_JSONSchemaFlag(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "structured"}}}, nil)
	h.post(formatBody, nil)
	v, ok := argValue(h.lastEcho().Args, "--json-schema")
	if !ok || v != `{"type":"object","properties":{"answer":{"type":"integer"}},"required":["answer"],"additionalProperties":false}` {
		t.Fatalf("%q", v)
	}
}

// FR-006.4: the structured_output value comes back as the JSON text of one text block, with stop_reason end_turn.
func TestFR006_4_StructuredOutputAsText(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "structured"}}}, nil)
	resp, b := h.post(formatBody, nil)
	m := decodeMsg(t, b)
	if resp.StatusCode != 200 || len(m.Content) != 1 || m.Content[0]["text"] != `{"answer":42}` || *m.StopReason != "end_turn" {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	// The streamed reply is built from the final result (one text block).
	_, evs := stream(t, h, strings.Replace(formatBody, `"max_tokens":50,`, `"max_tokens":50,"stream":true,`, 1))
	if deltaText(evs) != `{"answer":42}` || strings.Contains(strings.Join(names(evs), ","), "input_json") {
		t.Fatalf("%v %q", names(evs), deltaText(evs))
	}
}

// FR-006.9: a structured-output run without structured_output gives HTTP 500 with the result text.
func TestFR006_9_MissingStructuredOutput(t *testing.T) {
	lines := fake.Edit(fake.Fixture("structured"), "result", "", func(m map[string]any) {
		delete(m, "structured_output")
		m["result"] = "I could not do that."
	})
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Lines: lines}}}, nil)
	resp, b := h.post(formatBody, nil)
	if typ, msg := errType(t, b); resp.StatusCode != 500 || typ != "api_error" || !strings.Contains(msg, "I could not do that.") {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
}

// FR-006.6: the reply is cut before the first stop sequence, with stop_reason stop_sequence.
func TestFR006_6_StopSequences(t *testing.T) {
	lines := fake.Edit(fake.Fixture("plain"), "stream_event", "", func(m map[string]any) {
		ev := m["event"].(map[string]any)
		if d, ok := ev["delta"].(map[string]any); ok && d["type"] == "text_delta" {
			if d["text"] == "O" {
				d["text"] = "Hello wor"
			} else {
				d["text"] = "ld. END more text"
			}
		}
	})
	lines = fake.Edit(lines, "assistant", "", func(m map[string]any) {
		m["message"].(map[string]any)["content"] = []map[string]any{{"type": "text", "text": "Hello world. END more text"}}
	})
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Lines: lines}}}, nil)
	body := `{"model":"haiku","max_tokens":50,"stop_sequences":["NOPE","world. E"],"messages":[{"role":"user","content":"x"}]}`
	_, b := h.post(body, nil)
	m := decodeMsg(t, b)
	if m.Content[0]["text"] != "Hello " || *m.StopReason != "stop_sequence" || m.StopSequence == nil || *m.StopSequence != "world. E" {
		t.Fatalf("non-streamed: %s", b)
	}
	_, evs := stream(t, h, strings.Replace(body, `"max_tokens":50,`, `"max_tokens":50,"stream":true,`, 1))
	if deltaText(evs) != "Hello " {
		t.Fatalf("streamed text %q", deltaText(evs))
	}
	for _, e := range evs {
		if e.name == "message_delta" {
			d := e.data["delta"].(map[string]any)
			if d["stop_reason"] != "stop_sequence" || d["stop_sequence"] != "world. E" {
				t.Fatalf("%v", d)
			}
		}
	}
	got := strings.Join(withoutPings(evs), ",")
	for strings.Contains(got, "content_block_delta,content_block_delta") {
		got = strings.ReplaceAll(got, "content_block_delta,content_block_delta", "content_block_delta")
	}
	if got != "message_start,content_block_start,content_block_delta,content_block_stop,message_delta,message_stop" {
		t.Fatal(got)
	}
}

func TestStopFilterKeepsUTF8(t *testing.T) {
	f := newStopFilter([]string{"ÿÿÿ"})
	var out strings.Builder
	for _, part := range []string{"añ", "b€", "c", "dÿÿ", "x"} {
		out.WriteString(f.feed(part))
	}
	out.WriteString(f.flush())
	if out.String() != "añb€cdÿÿx" || f.stopped {
		t.Fatalf("%q", out.String())
	}
	f = newStopFilter([]string{"ÿÿÿ"})
	got := f.feed("abÿÿ") + f.feed("ÿzz")
	if got != "ab" || !f.stopped {
		t.Fatalf("%q", got)
	}
}

const toolBody = `{"model":"haiku","max_tokens":200,"tools":[{"name":"get_weather","description":"Current weather for a city.","input_schema":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}],"messages":[{"role":"user","content":"What is the weather in Paris?"}]}`

func toolResult(structured string) []string {
	return fake.Edit(fake.Fixture("structured"), "result", "", func(m map[string]any) {
		var v any
		json.Unmarshal([]byte(structured), &v)
		m["structured_output"] = v
		m["result"] = structured
	})
}

// FR-007.1: tools become a client-function description in the system prompt and a reply schema.
func TestFR007_1_ToolEmulationRun(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "tool_direct_call"}}}, nil)
	h.post(toolBody, nil)
	ec := h.lastEcho()
	p, _ := argValue(ec.Args, "--system-prompt-file")
	if sys := ec.FileText[p]; !strings.Contains(sys, "The client application can run these functions") || !strings.Contains(sys, "get_weather") || !strings.HasPrefix(sys, "You are a helpful assistant.") {
		t.Fatalf("%q", sys)
	}
	if s, _ := argValue(ec.Args, "--json-schema"); !strings.Contains(s, `"tool_calls"`) || !strings.Contains(s, `"get_weather"`) {
		t.Fatalf("%q", s)
	}
}

// FR-007.2, FR-007.9: tool calls come back as tool_use blocks with new IDs and stop_reason tool_use.
// The recorded run first called get_weather directly; that refused call is not in the reply.
func TestFR007_2_ToolUseReply(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "tool_direct_call"}}}, nil)
	resp, b := h.post(toolBody, nil)
	m := decodeMsg(t, b)
	if resp.StatusCode != 200 || *m.StopReason != "tool_use" || len(m.Content) != 1 {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	c := m.Content[0]
	in, _ := json.Marshal(c["input"])
	if c["type"] != "tool_use" || c["name"] != "get_weather" || string(in) != `{"city":"Paris"}` || !strings.HasPrefix(c["id"].(string), "toolu_") || c["id"] == "toolu_fixture01" {
		t.Fatalf("%v", c)
	}
	if h.starts() != 1 {
		t.Fatal("FR-007.9: the direct call caused another run")
	}
}

// FR-007.3, FR-007.4: tool_choice and disable_parallel_tool_use shape the reply schema of the run.
func TestFR007_3_ToolChoiceInSchema(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Lines: toolResult(`{"type":"tool_use","tool_calls":[{"name":"get_weather","input":{"city":"Oslo"}}]}`)}}}, nil)
	body := strings.Replace(toolBody, `"messages"`, `"tool_choice":{"type":"tool","name":"get_weather","disable_parallel_tool_use":true},"messages"`, 1)
	resp, b := h.post(body, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	s, _ := argValue(h.lastEcho().Args, "--json-schema")
	var sch map[string]any
	json.Unmarshal([]byte(s), &sch)
	calls := sch["properties"].(map[string]any)["tool_calls"].(map[string]any)
	if calls["minItems"] != float64(1) || calls["maxItems"] != float64(1) || fmt.Sprint(sch["required"]) != "[type tool_calls]" {
		t.Fatalf("%s", s)
	}
}

// FR-007.4: with disable_parallel_tool_use, a reply with two calls fails the check.
func TestFR007_4_OneCallAtMost(t *testing.T) {
	two := `{"type":"tool_use","tool_calls":[{"name":"get_weather","input":{"city":"A"}},{"name":"get_weather","input":{"city":"B"}}]}`
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Lines: toolResult(two)}}}, nil)
	body := strings.Replace(toolBody, `"messages"`, `"tool_choice":{"type":"auto","disable_parallel_tool_use":true},"messages"`, 1)
	resp, b := h.post(body, nil)
	if resp.StatusCode != 500 || h.starts() != 2 {
		t.Fatalf("%d %s starts %d", resp.StatusCode, b, h.starts())
	}
}

// FR-007.5: a streamed tool reply is sent after the run ends, built from the final reply.
func TestFR007_5_StreamedToolReply(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "tool_direct_call"}}}, nil)
	_, evs := stream(t, h, strings.Replace(toolBody, `"max_tokens":200,`, `"max_tokens":200,"stream":true,`, 1))
	got := strings.Join(withoutPings(evs), ",")
	if got != "message_start,content_block_start,content_block_delta,content_block_stop,message_delta,message_stop" {
		t.Fatal(got)
	}
	start := evs[1].data["content_block"].(map[string]any)
	delta := evs[2].data["delta"].(map[string]any)
	if start["type"] != "tool_use" || start["name"] != "get_weather" || delta["type"] != "input_json_delta" || delta["partial_json"] != `{"city":"Paris"}` {
		t.Fatalf("%v %v", start, delta)
	}
	for _, e := range evs {
		if e.name == "message_delta" && e.data["delta"].(map[string]any)["stop_reason"] != "tool_use" {
			t.Fatalf("%v", e.data)
		}
	}
}

// FR-007.6: an invalid tool call runs the request once more with the validation error in the prompt.
func TestFR007_6_RetryWithValidationError(t *testing.T) {
	bad := toolResult(`{"type":"tool_use","tool_calls":[{"name":"get_weather","input":{"town":"Paris"}}]}`)
	good := toolResult(`{"type":"tool_use","tool_calls":[{"name":"get_weather","input":{"city":"Paris"}}]}`)
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Lines: bad}, {Lines: good}}}, func(c *config.Config) { c.Limits.MaxParallel = 1 })
	resp, b := h.post(toolBody, nil)
	if resp.StatusCode != 200 || h.starts() != 2 || *decodeMsg(t, b).StopReason != "tool_use" {
		t.Fatalf("%d %s starts %d", resp.StatusCode, b, h.starts())
	}
	ec := fake.Echoes(t, h.link)
	if !strings.Contains(ec[1].Stdin, "Your previous reply was not valid") || !strings.Contains(ec[1].Stdin, "city") || strings.Contains(ec[0].Stdin, "not valid") {
		t.Fatalf("second stdin %q", ec[1].Stdin)
	}
	// Usage covers both runs.
	if u := decodeMsg(t, b).Usage; u["output_tokens"] != 104 {
		t.Fatalf("usage %v", u)
	}
}

// FR-007.7: a second invalid reply gives HTTP 500 api_error with the validation error.
func TestFR007_7_SecondFailure500(t *testing.T) {
	bad := toolResult(`{"type":"tool_use","tool_calls":[{"name":"launch","input":{}}]}`)
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Lines: bad}}}, nil)
	resp, b := h.post(toolBody, nil)
	if typ, msg := errType(t, b); resp.StatusCode != 500 || typ != "api_error" || !strings.Contains(msg, "launch") || h.starts() != 2 {
		t.Fatalf("%d %s starts %d", resp.StatusCode, b, h.starts())
	}
}

// FR-007.8: a server tool gives HTTP 400 with the tool type and no run.
func TestFR007_8_ServerToolOverHTTP(t *testing.T) {
	h := newHarness(t, plain, nil)
	resp, b := h.post(`{"model":"haiku","max_tokens":5,"tools":[{"type":"web_search_20260209","name":"web_search"}],"messages":[{"role":"user","content":"x"}]}`, nil)
	if _, msg := errType(t, b); resp.StatusCode != 400 || !strings.Contains(msg, "web_search_20260209") || h.starts() != 0 {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
}

// FR-007.9: a text reply in tool mode is one text block with stop_reason end_turn, from structured_output only.
func TestFR007_9_TextReplyInToolMode(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Lines: toolResult(`{"type":"text","text":"It is sunny."}`)}}}, nil)
	_, b := h.post(toolBody, nil)
	m := decodeMsg(t, b)
	if len(m.Content) != 1 || m.Content[0]["text"] != "It is sunny." || *m.StopReason != "end_turn" {
		t.Fatalf("%s", b)
	}
}

// FR-005.2 over HTTP: the tool history of a follow-up request reaches the run in the flattened prompt.
func TestToolHistoryFollowUp(t *testing.T) {
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Lines: toolResult(`{"type":"text","text":"Sunny, 21 C."}`)}}}, nil)
	body := `{"model":"haiku","max_tokens":200,"tools":[{"name":"get_weather","input_schema":{"type":"object","properties":{"city":{"type":"string"}}}}],"messages":[
		{"role":"user","content":"Weather in Paris?"},
		{"role":"assistant","content":[{"type":"tool_use","id":"toolu_A","name":"get_weather","input":{"city":"Paris"}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_A","content":"Sunny, 21 C"}]}]}`
	resp, b := h.post(body, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	stdin := h.lastEcho().Stdin
	if !strings.Contains(stdin, prompt.HistoryIntro[:40]) || !strings.Contains(stdin, `tool_use_id=\"toolu_A\"`) {
		t.Fatalf("%s", stdin)
	}
}
