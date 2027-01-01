// Package streamjson reads the stream-json output of `claude -p`.
package streamjson

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// ErrLineTooLong means a line passed the line limit (FR-012.9).
var ErrLineTooLong = errors.New("stream-json line is larger than the line limit")

// Decoder reads one JSON object per line, up to a size limit per line.
type Decoder struct {
	r   *bufio.Reader
	max int
	buf []byte
}

// NewDecoder returns a decoder with the line limit max in bytes (FR-012.8).
func NewDecoder(r io.Reader, max int) *Decoder {
	return &Decoder{r: bufio.NewReaderSize(r, 64<<10), max: max}
}

// ReadLine returns the next non-empty line without its newline. It returns io.EOF at the end,
// and ErrLineTooLong when a line passes the limit. It does not keep a line in memory past the limit.
func (d *Decoder) ReadLine() ([]byte, error) {
	for {
		d.buf = d.buf[:0]
		for {
			chunk, err := d.r.ReadSlice('\n')
			if len(d.buf)+len(chunk) > d.max+1 { // +1 for the newline
				return nil, ErrLineTooLong
			}
			d.buf = append(d.buf, chunk...)
			if err == bufio.ErrBufferFull {
				continue
			}
			if err != nil {
				if err == io.EOF && len(bytes.TrimSpace(d.buf)) > 0 {
					return bytes.TrimSpace(d.buf), nil
				}
				return nil, err
			}
			break
		}
		line := bytes.TrimSpace(d.buf)
		if len(line) > 0 {
			return line, nil
		}
	}
}

// Next reads and parses the next event. A line that is not a JSON object returns an error of
// type *SyntaxError, and the caller can go on reading.
func (d *Decoder) Next() (*Event, error) {
	line, err := d.ReadLine()
	if err != nil {
		return nil, err
	}
	ev := &Event{}
	if err := json.Unmarshal(line, ev); err != nil {
		return nil, &SyntaxError{Err: err, Size: len(line)}
	}
	return ev, nil
}

// SyntaxError is a line that did not parse.
type SyntaxError struct {
	Err  error
	Size int
}

func (e *SyntaxError) Error() string {
	return fmt.Sprintf("stream-json line of %d bytes: %v", e.Size, e.Err)
}

// Event is one stream-json line. Only the fields that modeltap reads are decoded.
type Event struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype"`

	// system/init
	Tools             []string    `json:"tools"`
	MCPServers        []NamedItem `json:"mcp_servers"`
	Plugins           []NamedItem `json:"plugins"`
	Skills            []string    `json:"skills"`
	SlashCommands     []string    `json:"slash_commands"`
	APIKeySource      string      `json:"apiKeySource"`
	ClaudeCodeVersion string      `json:"claude_code_version"`
	Model             string      `json:"model"`
	PermissionMode    string      `json:"permissionMode"`

	// stream_event
	Event           *StreamEvent `json:"event"`
	ParentToolUseID *string      `json:"parent_tool_use_id"`

	// assistant and user
	Message *Message `json:"message"`
	Error   string   `json:"error"` // assistant error kind, and system/api_retry error kind

	// rate_limit_event
	RateLimitInfo *RateLimitInfo `json:"rate_limit_info"`

	// system/api_retry
	Attempt     int  `json:"attempt"`
	ErrorStatus *int `json:"error_status"`

	// result
	IsError          bool            `json:"is_error"`
	Result           string          `json:"result"`
	StructuredOutput json.RawMessage `json:"structured_output"`
	StopReason       string          `json:"stop_reason"`
	Usage            *Usage          `json:"usage"`
	TotalCostUSD     float64         `json:"total_cost_usd"`
	APIErrorStatus   *int            `json:"api_error_status"`
	TerminalReason   string          `json:"terminal_reason"`
	NumTurns         int             `json:"num_turns"`
	Errors           []string        `json:"errors"`
}

// NamedItem is an MCP server or a plugin in system/init.
type NamedItem struct {
	Name   string `json:"name"`
	Path   string `json:"path"`
	Status string `json:"status"`
}

// StreamEvent is an Anthropic stream event inside a stream_event line.
type StreamEvent struct {
	Type         string        `json:"type"`
	Index        int           `json:"index"`
	ContentBlock *ContentBlock `json:"content_block"`
	Delta        *Delta        `json:"delta"`
	Message      *Message      `json:"message"`
	Usage        *Usage        `json:"usage"`
}

// ContentBlock is a block in content_block_start or in an assistant message.
type ContentBlock struct {
	Type  string          `json:"type"`
	Text  string          `json:"text"`
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

// Delta is the delta of content_block_delta or message_delta.
type Delta struct {
	Type        string `json:"type"`
	Text        string `json:"text"`
	PartialJSON string `json:"partial_json"`
	StopReason  string `json:"stop_reason"`
}

// Message is the message of an assistant or user line, or of message_start.
type Message struct {
	ID         string         `json:"id"`
	Model      string         `json:"model"`
	Role       string         `json:"role"`
	Content    MessageContent `json:"content"`
	StopReason string         `json:"stop_reason"`
	Usage      *Usage         `json:"usage"`
}

// MessageContent is a content array. A string content becomes one text block.
type MessageContent []ContentBlock

// UnmarshalJSON accepts a string or an array.
func (c *MessageContent) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*c = MessageContent{{Type: "text", Text: s}}
		return nil
	}
	var blocks []ContentBlock
	if err := json.Unmarshal(b, &blocks); err != nil {
		return err
	}
	*c = blocks
	return nil
}

// Usage holds token counts.
type Usage struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
}

// RateLimitInfo is the plan status of a rate_limit_event.
type RateLimitInfo struct {
	Status         string  `json:"status"`
	ResetsAt       int64   `json:"resetsAt"`
	RateLimitType  string  `json:"rateLimitType"`
	Utilization    float64 `json:"utilization"`
	IsUsingOverage bool    `json:"isUsingOverage"`
}

// Known reports whether modeltap handles the event type. Other types are skipped (FR-012.7).
func (e *Event) Known() bool {
	switch e.Type {
	case "system", "stream_event", "assistant", "user", "rate_limit_event", "result":
		return true
	}
	return false
}

// MainThread reports whether the event belongs to the main conversation, not to a subagent.
func (e *Event) MainThread() bool { return e.ParentToolUseID == nil || *e.ParentToolUseID == "" }
