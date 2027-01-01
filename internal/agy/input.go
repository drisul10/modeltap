package agy

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"modeltap/internal/api"
	"modeltap/internal/proc"
	"modeltap/internal/prompt"
)

// item is one part of the rendered prompt: text, or an image or a PDF whose bytes go to a file in
// the run folder when the run starts (FR-032.4).
type item struct {
	Type      string `json:"type"` // "text", "image", or "pdf"
	Text      string `json:"text,omitempty"`
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"` // base64
	Title     string `json:"title,omitempty"`
}

// encode renders the prompt blocks for agy. Text documents become text in their place (FR-032.2).
// Images and PDF documents stay in their place as attachments (FR-032.4).
func encode(blocks []prompt.Block) ([]byte, error) {
	var items []item
	var text strings.Builder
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
			src, _ := b["source"].(*api.Source)
			if src == nil {
				return nil, api.Errorf(400, api.InvalidRequest, "a document block has no source")
			}
			title, _ := b["title"].(string)
			switch src.Type {
			case "text":
				text.WriteString(prompt.DocumentText(b, src.Data))
			case "base64":
				if _, err := base64.StdEncoding.DecodeString(src.Data); err != nil {
					return nil, api.Errorf(400, api.InvalidRequest, "document data is not valid base64")
				}
				endText()
				items = append(items, item{Type: "pdf", MediaType: "application/pdf", Data: src.Data, Title: prompt.Title(title)})
			default:
				return nil, api.Errorf(400, api.InvalidRequest, "document source type %q is not supported on agy models. Send the text or a base64 PDF", src.Type)
			}
		}
	}
	endText()
	return json.Marshal(items)
}

var imageExt = map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/gif": ".gif", "image/webp": ".webp"}

// materialize writes the attachments of the rendered prompt to the run folder dir with mode 0600 and
// returns the prompt text, which names each file in its place, and the file paths (FR-032.4). agy
// reads a file through read_file or view_file, which the hook allows for these files only (FR-029.2).
func materialize(dir string, input []byte) (string, []string, error) {
	var items []item
	if err := json.Unmarshal(input, &items); err != nil {
		return "", nil, fmt.Errorf("the rendered prompt does not parse: %w", err)
	}
	var b strings.Builder
	var files []string
	images, docs := 0, 0
	attach := func(name, what string, data string) error {
		raw, err := base64.StdEncoding.DecodeString(data)
		if err != nil {
			return err
		}
		p := filepath.Join(dir, name)
		if err := proc.WriteFile(p, raw); err != nil {
			return err
		}
		files = append(files, p)
		if s := b.String(); s != "" && !strings.HasSuffix(s, "\n") {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "[Attached %s: the file %s. Read the file to see it.]\n", what, p)
		return nil
	}
	for _, it := range items {
		var err error
		switch it.Type {
		case "text":
			b.WriteString(it.Text)
		case "image":
			images++
			err = attach(fmt.Sprintf("image-%d%s", images, imageExt[it.MediaType]), "image", it.Data)
		case "pdf":
			docs++
			what := "PDF document"
			if it.Title != "" {
				what = fmt.Sprintf("PDF document %q", it.Title)
			}
			err = attach(fmt.Sprintf("document-%d.pdf", docs), what, it.Data)
		}
		if err != nil {
			return "", nil, err
		}
	}
	return b.String(), files, nil
}
