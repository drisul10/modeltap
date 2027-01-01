// Package api holds the Anthropic Messages API types that modeltap reads and writes.
package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"unicode"
)

// Error is an Anthropic error response.
type Error struct {
	Status     int
	Type       string
	Message    string
	NoRetry    bool // add x-should-retry: false (FR-012.2)
	RetryAfter int  // seconds, for the retry-after header when above 0
}

func (e *Error) Error() string { return fmt.Sprintf("%d %s: %s", e.Status, e.Type, e.Message) }

// Errorf makes an error. HTTP 400, 401, 403, 404, and 413 always get NoRetry (FR-012.2).
func Errorf(status int, typ, format string, args ...any) *Error {
	e := &Error{Status: status, Type: typ, Message: fmt.Sprintf(format, args...)}
	switch status {
	case 400, 401, 403, 404, 413:
		e.NoRetry = true
	}
	return e
}

// Error types of the Anthropic API.
const (
	InvalidRequest  = "invalid_request_error"
	Authentication  = "authentication_error"
	Permission      = "permission_error"
	NotFound        = "not_found_error"
	RequestTooLarge = "request_too_large"
	RateLimit       = "rate_limit_error"
	APIError        = "api_error"
	Overloaded      = "overloaded_error"
	Timeout         = "timeout_error"
)

// ErrorBody is the JSON body of an error response.
func ErrorBody(e *Error, requestID string) []byte {
	b, _ := json.Marshal(map[string]any{
		"type":       "error",
		"error":      map[string]string{"type": e.Type, "message": e.Message},
		"request_id": requestID,
	})
	return b
}

// Request is a Messages request after decoding.
type Request struct {
	Model         string
	Messages      []Message
	MaxTokens     int64
	System        []Block // text blocks only (FR-004.8)
	HasSystem     bool
	Stream        bool
	StopSequences []string
	Tools         []Tool
	ToolChoice    ToolChoice
	Effort        string
	Format        json.RawMessage // output_config.format.schema
	Thinking      string          // thinking.type, "" when absent
	// Ignored lists the fields that modeltap accepts and does not apply (FR-006.7).
	Ignored []string
}

// Efforts are the effort levels of every provider, lowest first (FR-036.3).
var Efforts = []string{"low", "medium", "high", "xhigh", "max"}

// Message is one turn.
type Message struct {
	Role    string
	Content []Block
}

// Block is a content block. Unknown fields are not kept.
type Block struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	Source    *Source         `json:"source,omitempty"`
	Title     string          `json:"title,omitempty"`
	Context   string          `json:"context,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   *ToolContent    `json:"content,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
	Thinking  string          `json:"thinking,omitempty"`
	Signature string          `json:"signature,omitempty"`
	Data      string          `json:"data,omitempty"`
	// CacheControl is read only to name it in x-modeltap-ignored.
	CacheControl json.RawMessage `json:"cache_control,omitempty"`
}

// Source is the source of an image or document block.
type Source struct {
	Type      string          `json:"type"`
	MediaType string          `json:"media_type,omitempty"`
	Data      string          `json:"data,omitempty"`
	URL       string          `json:"url,omitempty"`
	FileID    string          `json:"file_id,omitempty"`
	Content   json.RawMessage `json:"content,omitempty"`
}

// ToolContent is the content of a tool_result: a string or blocks.
type ToolContent struct {
	Text   string
	Blocks []Block
	IsText bool
}

// UnmarshalJSON accepts a string or an array of blocks. The blocks of a tool result hold no tool result, so their
// content field stays unread. Without this, each level of a nested body is read twice, and the time doubles with it.
func (c *ToolContent) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		c.IsText = true
		return json.Unmarshal(b, &c.Text)
	}
	var flat []struct {
		Block
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(b, &flat); err != nil {
		return err
	}
	for _, f := range flat {
		c.Blocks = append(c.Blocks, f.Block)
	}
	return nil
}

// MarshalJSON writes the string or the blocks.
func (c ToolContent) MarshalJSON() ([]byte, error) {
	if c.IsText {
		return json.Marshal(c.Text)
	}
	return json.Marshal(c.Blocks)
}

// Tool is a tool definition of the request.
type Tool struct {
	Type        string          `json:"type,omitempty"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
}

// ToolChoice is tool_choice. Type is "auto" when absent.
type ToolChoice struct {
	Type                   string `json:"type"`
	Name                   string `json:"name,omitempty"`
	DisableParallelToolUse bool   `json:"disable_parallel_tool_use,omitempty"`
}

// ContentTypes are the block types that modeltap accepts (FR-008.4).
var ContentTypes = map[string]bool{
	"text": true, "image": true, "document": true, "tool_use": true, "tool_result": true,
	"thinking": true, "redacted_thinking": true,
}

var appliedFields = map[string]bool{
	"model": true, "messages": true, "system": true, "stream": true, "stop_sequences": true,
	"tools": true, "tool_choice": true, "output_config": true, "thinking": true, "max_tokens": true,
}

// ParseRequest decodes and checks a Messages request body (FR-001.4, FR-004.8, FR-005.5, FR-008.4).
func ParseRequest(body []byte) (*Request, *Error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, Errorf(400, InvalidRequest, "the body is not a valid JSON object: %v", err)
	}
	r := &Request{}
	for _, f := range []string{"model", "messages", "max_tokens"} {
		if v, ok := raw[f]; !ok || string(v) == "null" {
			return nil, Errorf(400, InvalidRequest, "%s: field required", f)
		}
	}
	if err := json.Unmarshal(raw["model"], &r.Model); err != nil || r.Model == "" {
		return nil, Errorf(400, InvalidRequest, "model: must be a non-empty string")
	}
	if e := checkModel(r.Model); e != nil {
		return nil, e
	}
	if err := json.Unmarshal(raw["max_tokens"], &r.MaxTokens); err != nil || r.MaxTokens < 1 {
		return nil, Errorf(400, InvalidRequest, "max_tokens: must be an integer of 1 or more")
	}
	r.Ignored = append(r.Ignored, "max_tokens") // FR-006.5
	var msgs []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(raw["messages"], &msgs); err != nil {
		return nil, Errorf(400, InvalidRequest, "messages: must be an array of messages: %v", err)
	}
	if len(msgs) == 0 {
		return nil, Errorf(400, InvalidRequest, "messages: at least one message is required")
	}
	cacheControl := false
	for i, m := range msgs {
		if m.Role != "user" && m.Role != "assistant" {
			return nil, Errorf(400, InvalidRequest, "messages.%d.role: must be \"user\" or \"assistant\"", i)
		}
		blocks, err := parseContent(m.Content)
		if err != nil {
			return nil, Errorf(400, InvalidRequest, "messages.%d.content: %v", i, err)
		}
		for j, b := range blocks {
			if e := checkBlock(b, fmt.Sprintf("messages.%d.content.%d", i, j)); e != nil {
				return nil, e
			}
			cacheControl = cacheControl || hasCacheControl(b)
		}
		r.Messages = append(r.Messages, Message{Role: m.Role, Content: blocks})
	}
	if r.Messages[len(r.Messages)-1].Role == "assistant" {
		return nil, Errorf(400, InvalidRequest, "the last message has the role \"assistant\". Current models do not accept a prefilled assistant turn")
	}
	if v, ok := raw["system"]; ok && string(v) != "null" {
		r.HasSystem = true
		blocks, err := parseContent(v)
		if err != nil {
			return nil, Errorf(400, InvalidRequest, "system: %v", err)
		}
		for i, b := range blocks {
			if b.Type != "text" {
				return nil, Errorf(400, InvalidRequest, "system.%d: block type %q is not supported in system. Use text blocks", i, b.Type)
			}
			cacheControl = cacheControl || len(b.CacheControl) > 0
		}
		r.System = blocks
	}
	if v, ok := raw["stream"]; ok && string(v) != "null" {
		if err := json.Unmarshal(v, &r.Stream); err != nil {
			return nil, Errorf(400, InvalidRequest, "stream: must be a boolean")
		}
	}
	if v, ok := raw["stop_sequences"]; ok && string(v) != "null" {
		if err := json.Unmarshal(v, &r.StopSequences); err != nil {
			return nil, Errorf(400, InvalidRequest, "stop_sequences: must be an array of strings")
		}
	}
	if v, ok := raw["tools"]; ok && string(v) != "null" {
		var tools []map[string]json.RawMessage
		if err := json.Unmarshal(v, &tools); err != nil {
			return nil, Errorf(400, InvalidRequest, "tools: must be an array of tools")
		}
		for i, tm := range tools {
			var t Tool
			b, _ := json.Marshal(tm)
			json.Unmarshal(b, &t)
			if t.Type != "" && t.Type != "custom" {
				return nil, Errorf(400, InvalidRequest, "tools.%d: server tool type %q is not supported. modeltap emulates client tools only", i, t.Type)
			}
			if t.Name == "" {
				return nil, Errorf(400, InvalidRequest, "tools.%d.name: field required", i)
			}
			if len(t.InputSchema) == 0 {
				return nil, Errorf(400, InvalidRequest, "tools.%d.input_schema: field required", i)
			}
			if _, ok := tm["cache_control"]; ok {
				cacheControl = true
			}
			r.Tools = append(r.Tools, t)
		}
	}
	r.ToolChoice.Type = "auto"
	if v, ok := raw["tool_choice"]; ok && string(v) != "null" {
		if err := json.Unmarshal(v, &r.ToolChoice); err != nil {
			return nil, Errorf(400, InvalidRequest, "tool_choice: %v", err)
		}
		switch r.ToolChoice.Type {
		case "auto", "any", "none":
		case "tool":
			if !r.hasTool(r.ToolChoice.Name) {
				return nil, Errorf(400, InvalidRequest, "tool_choice.name: no tool named %q", r.ToolChoice.Name)
			}
		default:
			return nil, Errorf(400, InvalidRequest, "tool_choice.type: unknown type %q", r.ToolChoice.Type)
		}
	}
	if v, ok := raw["output_config"]; ok && string(v) != "null" {
		var oc map[string]json.RawMessage
		if err := json.Unmarshal(v, &oc); err != nil {
			return nil, Errorf(400, InvalidRequest, "output_config: must be an object")
		}
		for k, f := range oc {
			switch k {
			case "effort":
				if err := json.Unmarshal(f, &r.Effort); err != nil {
					return nil, Errorf(400, InvalidRequest, "output_config.effort: must be a string")
				}
				if !slices.Contains(Efforts, r.Effort) {
					return nil, Errorf(400, InvalidRequest, "output_config.effort: unknown level %q", r.Effort)
				}
			case "format":
				var fm struct {
					Type   string          `json:"type"`
					Schema json.RawMessage `json:"schema"`
				}
				if err := json.Unmarshal(f, &fm); err != nil || fm.Type != "json_schema" || len(fm.Schema) == 0 {
					return nil, Errorf(400, InvalidRequest, "output_config.format: must be {\"type\": \"json_schema\", \"schema\": {...}}")
				}
				var obj map[string]any
				if err := json.Unmarshal(fm.Schema, &obj); err != nil || obj == nil {
					return nil, Errorf(400, InvalidRequest, "output_config.format.schema: must be a JSON object")
				}
				var buf bytes.Buffer
				json.Compact(&buf, fm.Schema)
				r.Format = buf.Bytes()
			default:
				r.Ignored = append(r.Ignored, "output_config."+k)
			}
		}
	}
	if v, ok := raw["thinking"]; ok && string(v) != "null" {
		var th struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(v, &th); err != nil || th.Type == "" {
			return nil, Errorf(400, InvalidRequest, "thinking: must be an object with a type")
		}
		r.Thinking = th.Type
	}
	for k := range raw {
		if !appliedFields[k] {
			r.Ignored = append(r.Ignored, k)
		}
	}
	if cacheControl {
		r.Ignored = append(r.Ignored, "cache_control")
	}
	return r, nil
}

// checkModel refuses a name that would fill the log or break its lines.
func checkModel(name string) *Error {
	if len(name) > 200 || strings.ContainsFunc(name, unicode.IsControl) {
		return Errorf(400, InvalidRequest, "model: must have at most 200 characters and no control characters")
	}
	return nil
}

func (r *Request) hasTool(name string) bool {
	for _, t := range r.Tools {
		if t.Name == name {
			return true
		}
	}
	return false
}

// IgnoredHeader returns the x-modeltap-ignored value: sorted, without duplicates.
func IgnoredHeader(fields []string) string {
	seen := map[string]bool{}
	var out []string
	for _, f := range fields {
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	sort.Strings(out)
	return strings.Join(out, ", ")
}

// parseContent reads a string as one text block (FR-001.6), or an array of blocks.
func parseContent(v json.RawMessage) ([]Block, error) {
	v = bytes.TrimSpace(v)
	if len(v) > 0 && v[0] == '"' {
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			return nil, err
		}
		return []Block{{Type: "text", Text: s}}, nil
	}
	var blocks []Block
	if err := json.Unmarshal(v, &blocks); err != nil {
		return nil, fmt.Errorf("must be a string or an array of content blocks")
	}
	return blocks, nil
}

func checkBlock(b Block, path string) *Error {
	if !ContentTypes[b.Type] {
		return Errorf(400, InvalidRequest, "%s: content block type %q is not supported", path, b.Type)
	}
	switch b.Type {
	case "image", "document":
		if b.Source == nil {
			return Errorf(400, InvalidRequest, "%s.source: field required", path)
		}
	case "tool_use":
		if b.ID == "" || b.Name == "" {
			return Errorf(400, InvalidRequest, "%s: tool_use needs id and name", path)
		}
	case "tool_result":
		if b.ToolUseID == "" {
			return Errorf(400, InvalidRequest, "%s.tool_use_id: field required", path)
		}
		if b.Content != nil {
			for i, c := range b.Content.Blocks {
				if c.Type != "text" && c.Type != "image" && c.Type != "document" {
					return Errorf(400, InvalidRequest, "%s.content.%d: block type %q is not supported in tool_result", path, i, c.Type)
				}
				if (c.Type == "image" || c.Type == "document") && c.Source == nil {
					return Errorf(400, InvalidRequest, "%s.content.%d.source: field required", path, i)
				}
			}
		}
	}
	return nil
}

func hasCacheControl(b Block) bool {
	if len(b.CacheControl) > 0 {
		return true
	}
	if b.Content != nil {
		for _, c := range b.Content.Blocks {
			if len(c.CacheControl) > 0 {
				return true
			}
		}
	}
	return false
}
