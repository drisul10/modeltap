package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"modeltap/internal/fake"
)

// minimalPDF is a one-page PDF with a text layer.
func minimalPDF(text string) []byte {
	stream := fmt.Sprintf("BT /F1 18 Tf 20 80 Td (%s) Tj ET", text)
	objs := []string{"<< /Type /Catalog /Pages 2 0 R >>", "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 400 144] /Contents 4 0 R /Resources << /Font << /F1 5 0 R >> >> >>",
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(stream), stream), "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>"}
	out := []byte("%PDF-1.4\n")
	var offs []int
	for i, o := range objs {
		offs = append(offs, len(out))
		out = append(out, fmt.Sprintf("%d 0 obj\n%s\nendobj\n", i+1, o)...)
	}
	xref := len(out)
	out = append(out, fmt.Sprintf("xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)...)
	for _, o := range offs {
		out = append(out, fmt.Sprintf("%010d 00000 n \n", o)...)
	}
	return append(out, fmt.Sprintf("trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, xref)...)
}

// The app-server turns that were recorded from the installed modeltap with codex 0.173.0 replay through
// the server: FR-030.1 (deltas), FR-030.2 (usage), FR-031.1 and FR-031.2 (strict schema and the
// reply back), FR-031.5 (one tool call), FR-032.1 (an image), and FR-032.3 (the text of a PDF).
func TestFR030_1_FR031_5_FR032_RecordedCodexTurns(t *testing.T) {
	user := func(content string) string {
		return `{"model":"gpt-6-luna","max_tokens":300,"messages":[{"role":"user","content":` + content + `}]`
	}
	t.Run("stream", func(t *testing.T) {
		h, _ := codexHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "appserver_stream"}}})
		resp := h.open(context.Background(), user(`"Count from one to five, in words, on one line."`)+`,"stream":true}`, nil)
		evs := readSSE(t, resp.Body)
		resp.Body.Close()
		var text strings.Builder
		n := 0
		for _, e := range evs {
			if e.name == "content_block_delta" {
				n++
				text.WriteString(e.data["delta"].(map[string]any)["text"].(string))
			}
		}
		u := evs[len(evs)-2].data["usage"].(map[string]any)
		if resp.StatusCode != 200 || n != 10 || text.String() != "One, two, three, four, five." || u["input_tokens"] != float64(243) || u["cache_read_input_tokens"] != float64(1920) {
			t.Fatalf("%d: %d deltas %q usage %v", resp.StatusCode, n, text.String(), u)
		}
	})
	t.Run("structured", func(t *testing.T) {
		h, _ := codexHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "appserver_structured"}}})
		schema := `{"type":"object","properties":{"capital":{"type":"string"},"population_millions":{"type":"number"}},"required":["capital"],"additionalProperties":false}`
		resp, b := h.post(user(`"What is the capital of France?"`)+`,"output_config":{"format":{"type":"json_schema","schema":`+schema+`}}}`, nil)
		if resp.StatusCode != 200 || !strings.Contains(string(b), `"text":"{\"capital\":\"Paris\"}"`) {
			t.Fatalf("%d %s", resp.StatusCode, b)
		}
	})
	t.Run("tool", func(t *testing.T) {
		h, _ := codexHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "appserver_tool"}}})
		resp, b := h.post(toolsBody, nil)
		var msg struct {
			StopReason string           `json:"stop_reason"`
			Content    []map[string]any `json:"content"`
		}
		json.Unmarshal(b, &msg)
		if resp.StatusCode != 200 || msg.StopReason != "tool_use" || len(msg.Content) != 1 || msg.Content[0]["input"].(map[string]any)["city"] != "Paris" {
			t.Fatalf("%d %s", resp.StatusCode, b)
		}
	})
	t.Run("image", func(t *testing.T) {
		h, _ := codexHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "appserver_image"}}})
		resp, b := h.post(user(`[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"`+pngData+`"}},{"type":"text","text":"Colors?"}]`)+`}`, nil)
		if resp.StatusCode != 200 || !strings.Contains(string(b), "Left half") {
			t.Fatalf("%d %s", resp.StatusCode, b)
		}
	})
	t.Run("pdf", func(t *testing.T) {
		h, _ := codexHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "appserver_pdf"}}})
		pdf := base64.StdEncoding.EncodeToString(minimalPDF("The secret word is PELICAN-1234."))
		resp, b := h.post(user(`[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"`+pdf+`"}},{"type":"text","text":"The secret word?"}]`)+`}`, nil)
		if resp.StatusCode != 200 || !strings.Contains(string(b), "PELICAN-") {
			t.Fatalf("%d %s", resp.StatusCode, b)
		}
	})
}
