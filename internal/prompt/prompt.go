// Package prompt builds the system prompt and the one stream-json user message of a run (FR-004, FR-005).
package prompt

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"modeltap/internal/api"
)

// SystemText joins the system text blocks with a blank line (FR-004.5), or returns def when the
// request has no system field (FR-004.6).
func SystemText(r *api.Request, def string) string {
	if !r.HasSystem {
		return def
	}
	parts := make([]string, 0, len(r.System))
	for _, b := range r.System {
		parts = append(parts, b.Text)
	}
	return strings.Join(parts, "\n\n")
}

// Block is a content block as the run gets it.
type Block map[string]any

// HistoryIntro is the first line of a flattened history.
const HistoryIntro = "The conversation so far is below, oldest turn first. Each turn is in a <turn> element. " +
	"Write the next assistant turn as your reply. Do not write <turn> markers in your reply."

// Blocks renders the messages as the content of one user message (FR-005).
// One user message with only text, image, and document blocks goes as it is (FR-005.6).
func Blocks(msgs []api.Message) []Block {
	if len(msgs) == 1 && msgs[0].Role == "user" && plainBlocks(msgs[0].Content) {
		out := make([]Block, 0, len(msgs[0].Content))
		for _, b := range msgs[0].Content {
			out = append(out, clean(b))
		}
		return out
	}
	names := map[string]string{}
	for _, m := range msgs {
		for _, b := range m.Content {
			if b.Type == "tool_use" {
				names[b.ID] = b.Name
			}
		}
	}
	f := &flattener{}
	f.text(HistoryIntro + "\n")
	for _, m := range msgs {
		f.text(fmt.Sprintf("\n<turn role=%q>\n", m.Role))
		for _, b := range m.Content {
			f.block(b, names)
		}
		f.text("</turn>\n")
	}
	return f.done()
}

func plainBlocks(bs []api.Block) bool {
	for _, b := range bs {
		if b.Type != "text" && b.Type != "image" && b.Type != "document" {
			return false
		}
	}
	return true
}

// clean keeps the fields that the run needs and drops cache_control and citations.
func clean(b api.Block) Block {
	switch b.Type {
	case "text":
		return Block{"type": "text", "text": b.Text}
	default: // image, document
		out := Block{"type": b.Type, "source": b.Source}
		if b.Title != "" {
			out["title"] = b.Title
		}
		if b.Context != "" {
			out["context"] = b.Context
		}
		return out
	}
}

// markers are the elements that modeltap writes around the turns and the tool results.
var markers = regexp.MustCompile(`(?i)<(/?(?:turn|tool_use|tool_result)\b)`)

// inert changes the markers in the text of a client, so that the text of a web page or a file cannot end its
// turn and speak as the user (FR-049.3).
func inert(s string) string { return markers.ReplaceAllString(s, "&lt;$1") }

// documentMarker has the element of a document too. The text of a message can have this element, because it cannot end a
// turn or a tool result there.
var documentMarker = regexp.MustCompile(`(?i)<(/?(?:document|turn|tool_use|tool_result)\b)`)

// Title changes the markers in the title or the text of a document (FR-049.3).
func Title(s string) string { return documentMarker.ReplaceAllString(s, "&lt;$1") }

// DocumentText renders a text document with its title and context, for a CLI that takes text only (FR-032.2).
func DocumentText(b Block, body string) string {
	attrs := ""
	if t, _ := b["title"].(string); t != "" {
		attrs += fmt.Sprintf(" title=%q", t)
	}
	if c, _ := b["context"].(string); c != "" {
		attrs += fmt.Sprintf(" context=%q", c)
	}
	return fmt.Sprintf("<document%s>\n%s\n</document>\n", Title(attrs), strings.TrimRight(Title(body), "\n"))
}

type flattener struct {
	out []Block
	buf strings.Builder
}

func (f *flattener) text(s string) { f.buf.WriteString(s) }

func (f *flattener) flush() {
	if f.buf.Len() > 0 {
		f.out = append(f.out, Block{"type": "text", "text": f.buf.String()})
		f.buf.Reset()
	}
}

// media keeps an image or document block in its place among the turns (FR-005.7).
func (f *flattener) media(b api.Block) {
	f.flush()
	f.out = append(f.out, clean(b))
	f.text("\n")
}

func (f *flattener) block(b api.Block, names map[string]string) {
	switch b.Type {
	case "text":
		f.text(inert(b.Text) + "\n")
	case "image", "document":
		f.media(b)
	case "thinking", "redacted_thinking":
		// FR-005.3: left out.
	case "tool_use":
		input := string(b.Input)
		if input == "" {
			input = "{}"
		}
		f.text(fmt.Sprintf("<tool_use id=%q name=%q>\n%s\n</tool_use>\n", inert(b.ID), inert(b.Name), inert(input)))
	case "tool_result":
		f.text(fmt.Sprintf("<tool_result tool_use_id=%q name=%q is_error=\"%t\">\n", inert(b.ToolUseID), inert(names[b.ToolUseID]), b.IsError))
		if b.Content != nil {
			if b.Content.IsText {
				f.text(inert(b.Content.Text) + "\n")
			}
			for _, c := range b.Content.Blocks {
				f.block(c, names)
			}
		}
		f.text("</tool_result>\n")
	}
}

func (f *flattener) done() []Block {
	f.flush()
	return f.out
}

// Encode returns the stream-json user message line for standard input (FR-005.4). client_composed tells Claude
// Code to take the text as it is. Without it, Claude Code opens a file whose path stands behind an @ in the
// text, and the text of a request can come from anywhere (FR-049.4).
func Encode(blocks []Block) ([]byte, error) {
	b, err := json.Marshal(map[string]any{
		"type":            "user",
		"message":         map[string]any{"role": "user", "content": blocks},
		"client_composed": true,
	})
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}
