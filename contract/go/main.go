// SDK contract suite for the official Anthropic Go SDK (FR-001.3, NFR-006.1).
//
// The Go test internal/contract starts modeltap with a fake CLI and runs this program with
// ANTHROPIC_BASE_URL and ANTHROPIC_API_KEY set. The fake picks its fixture by the "case:" text.
// This folder is a Go module of its own, so the SDK is not a dependency of modeltap.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime/debug"
	"slices"
	"strings"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
)

const png = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="

var (
	// The model and the reply text of the "case:plain" fixture of the backend under test.
	model = envOr("MODELTAP_MODEL", "claude-haiku-5-5")
	ok    = envOr("MODELTAP_TEXT", "OK")

	ctx     = context.Background()
	c       = anthropic.NewClient()
	weather = []anthropic.ToolUnionParam{{OfTool: &anthropic.ToolParam{
		Name:        "get_weather",
		Description: anthropic.String("Current weather for a city."),
		InputSchema: anthropic.ToolInputSchemaParam{
			Properties: map[string]any{"city": map[string]any{"type": "string"}},
			Required:   []string{"city"},
		},
	}}}
)

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func params(maxTokens int64, text string) anthropic.MessageNewParams {
	return anthropic.MessageNewParams{Model: anthropic.Model(model), MaxTokens: maxTokens,
		Messages: []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock(text))}}
}

func check(cond bool, msg any) error {
	if cond {
		return nil
	}
	return fmt.Errorf("%v", msg)
}

// stream reads a streamed reply. It returns the text of the deltas and the final message.
func stream(p anthropic.MessageNewParams) (string, anthropic.Message, error) {
	s := c.Messages.NewStreaming(ctx, p)
	defer s.Close()
	var text strings.Builder
	var final anthropic.Message
	for s.Next() {
		ev := s.Current()
		if err := final.Accumulate(ev); err != nil {
			return "", final, err
		}
		if d, is := ev.AsAny().(anthropic.ContentBlockDeltaEvent); is {
			text.WriteString(d.Delta.Text)
		}
	}
	return text.String(), final, s.Err()
}

func toolUses(m anthropic.Message) []anthropic.ToolUseBlock {
	var out []anthropic.ToolUseBlock
	for _, b := range m.Content {
		if tu, is := b.AsAny().(anthropic.ToolUseBlock); is {
			out = append(out, tu)
		}
	}
	return out
}

func isParis(input json.RawMessage) bool {
	var in map[string]any
	return json.Unmarshal(input, &in) == nil && len(in) == 1 && in["city"] == "Paris"
}

// apiError checks that err is an API error with this status and error type.
func apiError(err error, status int, typ string) (*anthropic.Error, error) {
	var e *anthropic.Error
	if !errors.As(err, &e) {
		return nil, fmt.Errorf("no API error: %v", err)
	}
	return e, check(e.StatusCode == status && string(e.Type()) == typ, e)
}

func textReply() error {
	r, err := c.Messages.New(ctx, params(50, "case:plain Hi"))
	if err != nil {
		return err
	}
	return check(r.Type == "message" && r.Role == "assistant" && len(r.Content) > 0 && r.Content[0].Type == "text" && r.Content[0].Text == ok &&
		r.StopReason == anthropic.StopReasonEndTurn && r.Usage.OutputTokens > 0, r.RawJSON())
}

func streamReply() error {
	text, final, err := stream(params(50, "case:plain Hi"))
	if err != nil {
		return err
	}
	return check(text == ok && len(final.Content) > 0 && final.Content[0].Text == ok && final.StopReason == anthropic.StopReasonEndTurn, text)
}

func thinkingFirstStream() error {
	text, final, err := stream(params(50, "case:thinking Hi"))
	if err != nil {
		return err
	}
	other := slices.ContainsFunc(final.Content, func(b anthropic.ContentBlockUnion) bool { return b.Type != "text" })
	return check(text != "" && !other, final.Content)
}

func structuredOutput() error {
	p := params(100, "case:structured Answer")
	p.OutputConfig = anthropic.OutputConfigParam{Format: anthropic.JSONOutputFormatParam{Schema: map[string]any{
		"type": "object", "properties": map[string]any{"answer": map[string]any{"type": "string"}},
		"required": []string{"answer"}, "additionalProperties": false}}}
	r, err := c.Messages.New(ctx, p)
	if err != nil {
		return err
	}
	var obj map[string]any
	return check(len(r.Content) > 0 && json.Unmarshal([]byte(r.Content[0].Text), &obj) == nil && r.StopReason == anthropic.StopReasonEndTurn, r.RawJSON())
}

func toolUse() error {
	p := params(200, "case:tool What is the weather in Paris?")
	p.Tools = weather
	r, err := c.Messages.New(ctx, p)
	if err != nil {
		return err
	}
	tu := toolUses(*r)
	return check(r.StopReason == anthropic.StopReasonToolUse && len(tu) == 1 && tu[0].Name == "get_weather" && isParis(tu[0].Input) &&
		strings.HasPrefix(tu[0].ID, "toolu_"), r.RawJSON())
}

func toolUseStream() error {
	p := params(200, "case:tool What is the weather in Paris?")
	p.Tools = weather
	_, final, err := stream(p)
	if err != nil {
		return err
	}
	tu := toolUses(final)
	return check(final.StopReason == anthropic.StopReasonToolUse && len(tu) == 1 && isParis(tu[0].Input), final.Content)
}

func imageInput() error {
	p := params(100, "")
	p.Messages = []anthropic.MessageParam{anthropic.NewUserMessage(
		anthropic.NewImageBlockBase64("image/png", png), anthropic.NewTextBlock("case:media What is in the image?"))}
	r, err := c.Messages.New(ctx, p)
	if err != nil {
		return err
	}
	return check(len(r.Content) > 0 && r.Content[0].Type == "text" && r.Content[0].Text != "", r.RawJSON())
}

func modelsList() error {
	var ids []string
	pager := c.Models.ListAutoPaging(ctx, anthropic.ModelListParams{})
	for pager.Next() {
		ids = append(ids, pager.Current().ID)
	}
	if err := pager.Err(); err != nil {
		return err
	}
	if err := check(slices.Contains(ids, model) && slices.Contains(ids, "claude-sonnet-5-5"), ids); err != nil {
		return err
	}
	m, err := c.Models.Get(ctx, "haiku", anthropic.ModelGetParams{})
	if err != nil {
		return err
	}
	return check(m.ID == "claude-haiku-5-5", "alias lookup "+m.ID)
}

func authError() error {
	bad := anthropic.NewClient(option.WithAPIKey("mt-not-a-key"))
	_, err := bad.Messages.New(ctx, params(10, "case:plain Hi"))
	_, err = apiError(err, 401, "authentication_error")
	return err
}

func notFound() error {
	p := params(10, "case:plain Hi")
	p.Model = "no-such-model"
	_, err := c.Messages.New(ctx, p)
	_, err = apiError(err, 404, "not_found_error")
	return err
}

func unsupportedEndpoint() error {
	_, err := c.Messages.CountTokens(ctx, anthropic.MessageCountTokensParams{Model: anthropic.Model(model),
		Messages: []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock("Hi"))}})
	e, err := apiError(err, 404, "not_found_error")
	if err != nil {
		return err
	}
	return check(strings.Contains(e.Error(), "Supported endpoints"), e)
}

func planLimit() error {
	_, err := c.Messages.New(ctx, params(10, "case:planlimit Hi"), option.WithMaxRetries(0))
	e, err := apiError(err, 429, "rate_limit_error")
	if err != nil {
		return err
	}
	return check(e.Response.Header.Get("retry-after") != "", "no retry-after header")
}

func main() {
	failed := false
	for _, t := range []struct {
		name string
		run  func() error
	}{
		{"text_reply", textReply}, {"stream_reply", streamReply}, {"thinking_first_stream", thinkingFirstStream},
		{"structured_output", structuredOutput}, {"tool_use", toolUse}, {"tool_use_stream", toolUseStream},
		{"image_input", imageInput}, {"models_list", modelsList}, {"auth_error", authError}, {"not_found", notFound},
		{"unsupported_endpoint", unsupportedEndpoint}, {"plan_limit", planLimit},
	} {
		if err := t.run(); err != nil { // report every case, then fail
			failed = true
			fmt.Printf("FAIL %s %.300s\n", t.name, err)
			continue
		}
		fmt.Println("PASS", t.name)
	}
	if info, is := debug.ReadBuildInfo(); is {
		for _, d := range info.Deps {
			if strings.HasSuffix(d.Path, "/anthropic-sdk-go") {
				fmt.Println("anthropic-sdk-go", d.Version)
			}
		}
	}
	if failed {
		os.Exit(1)
	}
}
