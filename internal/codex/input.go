package codex

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"modeltap/internal/api"
	"modeltap/internal/proc"
	"modeltap/internal/prompt"
	"modeltap/internal/worker"
)

// item is one part of the rendered prompt: text, or an image whose bytes go to a file in the run
// folder when the run starts (FR-032.1).
type item struct {
	Type      string `json:"type"` // "text" or "image"
	Text      string `json:"text,omitempty"`
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"` // base64
}

// encode renders the prompt blocks for codex. Text documents and the text layer of PDF documents
// become text in their place (FR-032.2, FR-032.3). Images stay in their place (FR-032.1).
func encode(ctx context.Context, blocks []prompt.Block) ([]byte, error) {
	return EncodeInput(ctx, blocks, "codex")
}

// pdfTime is the time limit for all PDF documents of a request together.
const pdfTime = time.Minute

// maxText is the size limit of the text of all documents of a request.
const maxText = 16 << 20

// EncodeInput is encode for a backend that reads images as files and PDF documents as text. name goes
// into the error messages.
func EncodeInput(ctx context.Context, blocks []prompt.Block, name string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, pdfTime)
	defer cancel()
	var items []item
	var text strings.Builder
	docs := 0
	endText := func() {
		if text.Len() > 0 {
			items = append(items, item{Type: "text", Text: text.String()})
			text.Reset()
		}
	}
	for _, b := range blocks {
		switch b["type"] {
		case "text":
			text.WriteString(fmt.Sprint(b["text"]))
		case "image":
			src, _ := b["source"].(*api.Source)
			if src == nil || src.Type != "base64" {
				return nil, api.Errorf(400, api.InvalidRequest, "an image block has no image data")
			}
			endText()
			items = append(items, item{Type: "image", MediaType: src.MediaType, Data: src.Data})
		case "document":
			t, e := documentText(ctx, b, name)
			if e != nil {
				return nil, e
			}
			text.WriteString(t)
			if docs += len(t); docs > maxText { // a small PDF can hold a large text
				return nil, api.Errorf(413, api.RequestTooLarge, "the documents have more than %d bytes of text", maxText)
			}
		}
	}
	endText()
	return json.Marshal(items)
}

// documentText renders a document block as text with its title and context.
func documentText(ctx context.Context, b prompt.Block, name string) (string, *api.Error) {
	src, _ := b["source"].(*api.Source)
	if src == nil {
		return "", api.Errorf(400, api.InvalidRequest, "a document block has no source")
	}
	var body string
	switch src.Type {
	case "text":
		body = src.Data
	case "base64":
		raw, err := base64.StdEncoding.DecodeString(src.Data)
		if err != nil {
			return "", api.Errorf(400, api.InvalidRequest, "document data is not valid base64")
		}
		t, err := worker.PDFText(ctx, raw)
		if errors.Is(err, worker.ErrLimit) || ctx.Err() != nil {
			return "", api.Errorf(400, api.InvalidRequest, "the PDF document takes too much time or memory to read")
		}
		if err != nil || strings.TrimSpace(t) == "" {
			// FR-032.3: the CLI reads no PDF input, so a PDF without a text layer cannot run.
			return "", api.Errorf(400, api.InvalidRequest, "the PDF document has no text layer. %s models read only the text of a PDF", name)
		}
		body = t
	default:
		return "", api.Errorf(400, api.InvalidRequest, "document source type %q is not supported on %s models. Send the text or a base64 PDF", src.Type, name)
	}
	return prompt.DocumentText(b, body), nil
}

// userInput is one input of turn/start.
type userInput struct {
	Type string `json:"type"` // "text" or "localImage"
	Text string `json:"text,omitempty"`
	Path string `json:"path,omitempty"`
}

var imageExt = map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/gif": ".gif", "image/webp": ".webp"}

// materialize writes the images of the rendered prompt to the run folder with mode 0600 and returns
// the turn input, with each image as a local image in its place (FR-032.1).
func materialize(dir string, input []byte) ([]userInput, []string, error) {
	var items []item
	if err := json.Unmarshal(input, &items); err != nil {
		return nil, nil, fmt.Errorf("the rendered prompt does not parse: %w", err)
	}
	var out []userInput
	var images []string
	for _, it := range items {
		switch it.Type {
		case "text":
			out = append(out, userInput{Type: "text", Text: it.Text})
		case "image":
			raw, err := base64.StdEncoding.DecodeString(it.Data)
			if err != nil {
				return nil, nil, err
			}
			p := filepath.Join(dir, fmt.Sprintf("image-%d%s", len(images)+1, imageExt[it.MediaType]))
			if err := proc.WriteFile(p, raw); err != nil {
				return nil, nil, err
			}
			images = append(images, p)
			out = append(out, userInput{Type: "localImage", Path: p})
		}
	}
	return out, images, nil
}

// Materialize writes the images of an EncodeInput prompt to dir and returns the prompt text, with a
// marker in the place of each image, and the image files in order.
func Materialize(dir string, input []byte) (string, []string, error) {
	in, images, err := materialize(dir, input)
	return promptText(in), images, err
}

// promptText is the input as one text, for the exec fallback, which takes the images with -i.
func promptText(in []userInput) string {
	var b strings.Builder
	n := 0
	for _, u := range in {
		if u.Type == "text" {
			b.WriteString(u.Text)
		} else {
			n++
			fmt.Fprintf(&b, "[image %d]\n", n)
		}
	}
	return b.String()
}
