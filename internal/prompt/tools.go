package prompt

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strings"

	"modeltap/internal/api"
	"modeltap/internal/worker"
)

// ToolPlan is the stateless tool emulation of one request (FR-007).
type ToolPlan struct {
	System string                     // text to append to the system prompt
	Schema []byte                     // reply schema for --json-schema
	tools  map[string]json.RawMessage // input schema of each tool
	choice api.ToolChoice
}

// PlanTools returns nil when the request has no tools or tool_choice is "none".
// It returns HTTP 400 when an input_schema does not compile.
func PlanTools(ctx context.Context, r *api.Request) (*ToolPlan, *api.Error) {
	if len(r.Tools) == 0 || r.ToolChoice.Type == "none" {
		return nil, nil
	}
	p := &ToolPlan{tools: map[string]json.RawMessage{}, choice: r.ToolChoice}
	var names []string
	var schemas []json.RawMessage
	var desc strings.Builder
	for i, t := range r.Tools {
		if _, dup := p.tools[t.Name]; dup {
			return nil, api.Errorf(400, api.InvalidRequest, "tools.%d.name: %q is listed twice", i, t.Name)
		}
		p.tools[t.Name] = t.InputSchema
		schemas = append(schemas, t.InputSchema)
		names = append(names, t.Name)
		var compact bytes.Buffer
		json.Compact(&compact, t.InputSchema)
		fmt.Fprintf(&desc, "- %s: %s\n  Input JSON schema: %s\n", t.Name, oneLine(t.Description), compact.String())
	}
	if bad, err := worker.CheckSchemas(ctx, schemas, nil); err != nil {
		return nil, api.Errorf(400, api.InvalidRequest, "tools: the input schemas could not be checked: %v", err)
	} else if bad != nil {
		return nil, api.Errorf(400, api.InvalidRequest, "tools.%d.input_schema: %s", bad.Index, bad.Msg)
	}
	var rule string
	switch r.ToolChoice.Type {
	case "any":
		rule = "You must call at least one function in this reply."
	case "tool":
		rule = fmt.Sprintf("You must call the function %s in this reply.", r.ToolChoice.Name)
	}
	if r.ToolChoice.DisableParallelToolUse {
		rule = strings.TrimSpace(rule + " Call one function at most.")
	}
	// The wording describes functions that the client runs, because a model that sees the word
	// "tool" tries to call it directly (FR-007.1).
	p.System = "You are an assistant inside a client application. The client application can run these functions for you:\n" +
		desc.String() +
		"You cannot run these functions yourself, and you have no tool for them. To ask the client to run functions, " +
		"give your reply with \"type\" set to \"tool_use\" and the calls in \"tool_calls\", each with the function name and an input " +
		"that matches its input JSON schema. The client runs them and sends the results in the next message. " +
		"If you need no function, give your reply with \"type\" set to \"text\" and your reply in \"text\"."
	if rule != "" {
		p.System += " " + rule
	}
	p.Schema = replySchema(names, r.ToolChoice)
	return p, nil
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if s == "" {
		return "(no description)"
	}
	return s
}

// replySchema allows text or tool calls (FR-007.1), requires a call for "any" and "tool"
// (FR-007.3), and allows one call at most when parallel calls are off (FR-007.4).
// The input stays a free object: client schemas can hold $ref paths that break when nested, so
// modeltap checks the input against the client schema after the run (FR-007.6).
func replySchema(names []string, tc api.ToolChoice) []byte {
	allowed := names
	types := []string{"text", "tool_use"}
	required := []string{"type"}
	calls := map[string]any{
		"type": "array",
		"items": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":  map[string]any{"type": "string", "enum": allowed},
				"input": map[string]any{"type": "object"},
			},
			"required":             []string{"name", "input"},
			"additionalProperties": false,
		},
	}
	switch tc.Type {
	case "any":
		types = []string{"tool_use"}
		required = []string{"type", "tool_calls"}
		calls["minItems"] = 1
	case "tool":
		types = []string{"tool_use"}
		required = []string{"type", "tool_calls"}
		calls["minItems"] = 1
		calls["items"].(map[string]any)["properties"].(map[string]any)["name"] = map[string]any{"type": "string", "enum": []string{tc.Name}}
	}
	if tc.DisableParallelToolUse {
		calls["maxItems"] = 1
	}
	b, _ := json.Marshal(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"type":       map[string]any{"type": "string", "enum": types},
			"text":       map[string]any{"type": "string"},
			"tool_calls": calls,
		},
		"required":             required,
		"additionalProperties": false,
	})
	return b
}

// ToolCall is one call from the reply.
type ToolCall struct {
	ID    string
	Name  string
	Input json.RawMessage
}

// ToolReply is the parsed reply of a tool emulation run.
type ToolReply struct {
	Text  string
	Calls []ToolCall
}

// ValidationError is a reply that fails the tool definitions (FR-007.6).
type ValidationError struct{ Msg string }

func (e *ValidationError) Error() string { return e.Msg }

// Parse reads the structured_output value of the run and checks each call against the tool
// definitions (FR-007.2, FR-007.6). Only structured_output counts: a direct call that Claude Code
// refused is not in it (FR-007.9).
func (p *ToolPlan) Parse(ctx context.Context, structured json.RawMessage) (*ToolReply, error) {
	var v struct {
		Type      string `json:"type"`
		Text      string `json:"text"`
		ToolCalls []struct {
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		} `json:"tool_calls"`
	}
	if err := json.Unmarshal(structured, &v); err != nil {
		return nil, &ValidationError{Msg: fmt.Sprintf("the reply is not the expected JSON object: %v", err)}
	}
	out := &ToolReply{Text: v.Text}
	if v.Type != "tool_use" {
		if p.choice.Type == "any" || p.choice.Type == "tool" {
			return nil, &ValidationError{Msg: "the reply has no function call, but a call is required"}
		}
		return out, nil
	}
	if len(v.ToolCalls) == 0 && (p.choice.Type == "any" || p.choice.Type == "tool") {
		return nil, &ValidationError{Msg: "the reply has no function call, but a call is required"}
	}
	if p.choice.DisableParallelToolUse && len(v.ToolCalls) > 1 {
		return nil, &ValidationError{Msg: fmt.Sprintf("the reply has %d function calls, but one call at most is allowed", len(v.ToolCalls))}
	}
	var schemas []json.RawMessage
	var values []worker.Value
	for i, c := range v.ToolCalls {
		sch, ok := p.tools[c.Name]
		if !ok {
			return nil, &ValidationError{Msg: fmt.Sprintf("call %d names the unknown function %q", i, c.Name)}
		}
		if p.choice.Type == "tool" && c.Name != p.choice.Name {
			return nil, &ValidationError{Msg: fmt.Sprintf("call %d names %q, but the function %q is required", i, c.Name, p.choice.Name)}
		}
		input := c.Input
		if len(input) == 0 || string(input) == "null" {
			input = json.RawMessage("{}")
		}
		schemas = append(schemas, sch)
		values = append(values, worker.Value{Schema: i, JSON: input})
		var compact bytes.Buffer
		json.Compact(&compact, input)
		out.Calls = append(out.Calls, ToolCall{ID: NewID("toolu_"), Name: c.Name, Input: compact.Bytes()})
	}
	if len(values) == 0 {
		return out, nil
	}
	bad, err := worker.CheckSchemas(ctx, schemas, values)
	if err != nil {
		return nil, fmt.Errorf("the function calls could not be checked: %w", err)
	}
	if bad != nil {
		return nil, &ValidationError{Msg: fmt.Sprintf("call %d (%s) has input that fails its input JSON schema: %s", bad.Index, v.ToolCalls[bad.Index].Name, oneLine(bad.Msg))}
	}
	return out, nil
}

// CheckFormat returns HTTP 400 when the reply schema of a request does not compile, or has a $ref to a file or a
// URL. The CLI gets the schema only after this check (FR-049.2).
func CheckFormat(ctx context.Context, schema json.RawMessage) *api.Error {
	bad, err := worker.CheckSchemas(ctx, []json.RawMessage{schema}, nil)
	if err != nil {
		return api.Errorf(400, api.InvalidRequest, "output_config.format.schema could not be checked: %v", err)
	}
	if bad != nil {
		return api.Errorf(400, api.InvalidRequest, "output_config.format.schema: %s", bad.Msg)
	}
	return nil
}

// CheckJSON checks a reply against a client schema. A reply that fails gets a *ValidationError, so
// that the run goes once more (FR-007.6, FR-031.2).
func CheckJSON(ctx context.Context, schema, reply json.RawMessage) error {
	if !json.Valid(reply) {
		return &ValidationError{Msg: "the reply is not JSON"}
	}
	bad, err := worker.CheckSchemas(ctx, []json.RawMessage{schema}, []worker.Value{{JSON: reply}})
	switch {
	case err != nil:
		return fmt.Errorf("the reply could not be checked: %w", err)
	case bad == nil:
		return nil
	case !bad.InValue:
		return fmt.Errorf("the reply schema does not compile: %s", bad.Msg)
	}
	return &ValidationError{Msg: "the reply fails the JSON schema: " + oneLine(bad.Msg)}
}

// RetryNote is the text block that a second run gets after a failed check (FR-007.6).
func RetryNote(err error) Block {
	return Block{"type": "text", "text": "\n\nYour previous reply was not valid: " + err.Error() +
		". Give the reply again and fix this problem."}
}

const idChars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"

// NewID returns prefix followed by 24 random letters and digits.
func NewID(prefix string) string {
	b := make([]byte, 24)
	rand.Read(b)
	for i := range b {
		b[i] = idChars[int(b[i])%len(idChars)]
	}
	return prefix + string(b)
}
