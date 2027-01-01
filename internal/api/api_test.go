package api

import (
	"strings"
	"testing"
	"time"
)

// FR-008.4: tool results inside each other are refused fast. Reading each level twice would double the work per level.
func TestFR008_4_NestedToolResults(t *testing.T) {
	const open, end = `{"type":"tool_result","tool_use_id":"a","content":[`, `]}`
	body := `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":[` + strings.Repeat(open, 3000) + `{"type":"text","text":"` +
		strings.Repeat("a", 4<<20) + `"}` + strings.Repeat(end, 3000) + `]}]}`
	start := time.Now()
	if _, e := ParseRequest([]byte(body)); e == nil || e.Status != 400 {
		t.Fatalf("%+v", e)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("took %s", d)
	}
	r, e := ParseRequest([]byte(`{"model":"m","max_tokens":1,"messages":[{"role":"user","content":[` + open + `{"type":"text","text":"x","cache_control":{}}` + end + `]}]}`))
	if e != nil || r.Messages[0].Content[0].Content.Blocks[0].Text != "x" || strings.Join(r.Ignored, ",") != "max_tokens,cache_control" {
		t.Fatalf("%+v %+v", r, e)
	}
}
