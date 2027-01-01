package streamjson

import (
	"fmt"
	"strings"
)

// InitError is a failed system/init check (FR-003.7, FR-004.7).
type InitError struct {
	Kind  string // "apiKeySource", "tool", "MCP server", "plugin", "skill", or "init" for a missing init event
	Name  string
	Agent bool // the check of an agent-mode run (FR-011.15)
}

func (e *InitError) Error() string {
	if e.Kind == "apiKeySource" {
		return fmt.Sprintf("the run uses apiKeySource %q, not the subscription login (\"none\")", e.Name)
	}
	if e.Kind == "init" {
		return "the run sent output before its init event, so modeltap could not check its tools"
	}
	if e.Agent {
		return fmt.Sprintf("the agent run lists the %s %q, which the key does not allow", e.Kind, e.Name)
	}
	return fmt.Sprintf("the run lists the %s %q, which pure mode does not allow", e.Kind, e.Name)
}

// CheckAPIKeySource stops a run that does not use the subscription login (FR-003.7).
func CheckAPIKeySource(init *Event) error {
	if init.APIKeySource != "none" {
		return &InitError{Kind: "apiKeySource", Name: init.APIKeySource}
	}
	return nil
}

// CheckPureInit stops a pure-mode run that lists a tool, MCP server, plugin, or skill (FR-004.7).
// The StructuredOutput tool and the plugins with the path "builtin" are allowed.
func CheckPureInit(init *Event) error {
	for _, t := range init.Tools {
		if t != "StructuredOutput" {
			return &InitError{Kind: "tool", Name: t}
		}
	}
	for _, m := range init.MCPServers {
		return &InitError{Kind: "MCP server", Name: m.Name}
	}
	for _, p := range init.Plugins {
		if p.Path != "builtin" {
			return &InitError{Kind: "plugin", Name: p.Name}
		}
	}
	for _, s := range init.Skills {
		return &InitError{Kind: "skill", Name: s}
	}
	for _, s := range init.SlashCommands {
		return &InitError{Kind: "skill", Name: s}
	}
	return nil
}

// CheckAgentInit stops an agent-mode run that lists a tool that is not on the key's tool list, an MCP
// server, a plugin that is not builtin, or a skill (FR-011.15). Keys allow no MCP servers, plugins, or
// skills in v1.
func CheckAgentInit(init *Event, tools []string) error {
	allowed := map[string]bool{}
	for _, t := range tools {
		allowed[t] = true
	}
	for _, t := range init.Tools {
		if !allowed[t] {
			return &InitError{Kind: "tool", Name: t, Agent: true}
		}
	}
	for _, m := range init.MCPServers {
		return &InitError{Kind: "MCP server", Name: m.Name, Agent: true}
	}
	for _, p := range init.Plugins {
		if p.Path != "builtin" {
			return &InitError{Kind: "plugin", Name: p.Name, Agent: true}
		}
	}
	for _, s := range append(append([]string(nil), init.Skills...), init.SlashCommands...) {
		return &InitError{Kind: "skill", Name: s, Agent: true}
	}
	return nil
}

// TextKind is the kind of a TextEvent.
type TextKind int

// Text event kinds.
const (
	TextStart TextKind = iota
	TextDelta
	TextStop
)

// TextEvent is a text block event of the reply, with the block index as the client sees it.
type TextEvent struct {
	Kind  TextKind
	Index int
	Text  string
}

// Tracker follows the events of one run and keeps what the reply needs.
type Tracker struct {
	Init           *Event
	Result         *Event
	RateLimit      *RateLimitInfo
	AssistantError string
	Retries        int
	// OnText gets the text block events as they arrive (FR-002.2). It may be nil.
	OnText func(TextEvent)

	deltaBlocks    []strings.Builder
	assistantTexts []string
	open           map[int]int
	sawStream      bool
}

// Add takes the next event.
func (t *Tracker) Add(ev *Event) {
	switch ev.Type {
	case "system":
		switch ev.Subtype {
		case "init":
			t.Init = ev
		case "api_retry":
			t.Retries++
		}
	case "rate_limit_event":
		if ev.RateLimitInfo != nil {
			t.RateLimit = ev.RateLimitInfo
		}
	case "result":
		t.Result = ev
	case "assistant":
		if !ev.MainThread() {
			return
		}
		if ev.Error != "" {
			t.AssistantError = ev.Error
		}
		if ev.Message != nil {
			for _, b := range ev.Message.Content {
				if b.Type == "text" {
					t.assistantTexts = append(t.assistantTexts, b.Text)
				}
			}
		}
	case "stream_event":
		if ev.Event == nil || !ev.MainThread() {
			return
		}
		t.sawStream = true
		t.stream(ev.Event)
	}
}

// stream numbers the text blocks of all API messages of the run from 0 and skips thinking and
// tool blocks (FR-002.7).
func (t *Tracker) stream(se *StreamEvent) {
	switch se.Type {
	case "message_start":
		t.open = map[int]int{}
	case "content_block_start":
		if se.ContentBlock == nil || se.ContentBlock.Type != "text" {
			return
		}
		if t.open == nil {
			t.open = map[int]int{}
		}
		ci := len(t.deltaBlocks)
		t.deltaBlocks = append(t.deltaBlocks, strings.Builder{})
		t.open[se.Index] = ci
		t.emit(TextEvent{Kind: TextStart, Index: ci})
		if se.ContentBlock.Text != "" {
			t.deltaBlocks[ci].WriteString(se.ContentBlock.Text)
			t.emit(TextEvent{Kind: TextDelta, Index: ci, Text: se.ContentBlock.Text})
		}
	case "content_block_delta":
		ci, ok := t.open[se.Index]
		if !ok || se.Delta == nil || se.Delta.Type != "text_delta" {
			return
		}
		t.deltaBlocks[ci].WriteString(se.Delta.Text)
		t.emit(TextEvent{Kind: TextDelta, Index: ci, Text: se.Delta.Text})
	case "content_block_stop":
		if ci, ok := t.open[se.Index]; ok {
			delete(t.open, se.Index)
			t.emit(TextEvent{Kind: TextStop, Index: ci})
		}
	}
}

func (t *Tracker) emit(e TextEvent) {
	if t.OnText != nil {
		t.OnText(e)
	}
}

// StreamedBlocks is the number of text blocks that arrived as stream events.
func (t *Tracker) StreamedBlocks() int { return len(t.deltaBlocks) }

// Texts returns the text blocks of the reply. The stream deltas win. Without deltas, the text
// comes from the assistant events, and then from the result event (FR-002.8, FR-002.9).
func (t *Tracker) Texts() []string {
	if len(t.deltaBlocks) > 0 {
		out := make([]string, len(t.deltaBlocks))
		for i := range t.deltaBlocks {
			out[i] = t.deltaBlocks[i].String()
		}
		return out
	}
	if len(t.assistantTexts) > 0 {
		return append([]string(nil), t.assistantTexts...)
	}
	if t.Result != nil && t.Result.Result != "" {
		return []string{t.Result.Result}
	}
	return nil
}

// Version is the Claude Code version from system/init.
func (t *Tracker) Version() string {
	if t.Init == nil {
		return ""
	}
	return t.Init.ClaudeCodeVersion
}
