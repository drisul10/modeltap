package api

import (
	"encoding/json"
	"sort"
	"strings"
)

// ImageRequest is a request of POST /v1/images/generations in the OpenAI Images format (FR-038.2).
type ImageRequest struct {
	Model  string
	Prompt string
	Size   string // "" when absent or "auto"
	// Ignored lists the fields that modeltap accepts and does not apply.
	Ignored []string
}

// ParseImageRequest decodes and checks an image request (FR-038.2, FR-038.3).
func ParseImageRequest(body []byte) (*ImageRequest, *Error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, Errorf(400, InvalidRequest, "the request body is not a JSON object")
	}
	r := &ImageRequest{}
	for k, v := range raw {
		if string(v) == "null" {
			continue
		}
		bad := func(what string) (*ImageRequest, *Error) { return nil, Errorf(400, InvalidRequest, "%s: %s", k, what) }
		switch k {
		case "model":
			if json.Unmarshal(v, &r.Model) != nil {
				return bad("must be a string")
			}
		case "prompt":
			if json.Unmarshal(v, &r.Prompt) != nil {
				return bad("must be a string")
			}
		case "size":
			if json.Unmarshal(v, &r.Size) != nil {
				return bad("must be a string")
			}
			if r.Size == "auto" {
				r.Size = ""
			}
		case "n":
			var n float64
			if json.Unmarshal(v, &n) != nil || n != 1 {
				return bad("modeltap makes one image per request. Use 1")
			}
		case "response_format":
			var f string
			if json.Unmarshal(v, &f) != nil || f != "b64_json" {
				return bad("modeltap returns the image in the reply. Use b64_json")
			}
		case "stream":
			var s bool
			if json.Unmarshal(v, &s) != nil || s {
				return bad("streaming is not supported for images")
			}
		default:
			r.Ignored = append(r.Ignored, k)
		}
	}
	sort.Strings(r.Ignored)
	if r.Model == "" {
		return nil, Errorf(400, InvalidRequest, "model: field required")
	}
	if e := checkModel(r.Model); e != nil {
		return nil, e
	}
	if strings.TrimSpace(r.Prompt) == "" {
		return nil, Errorf(400, InvalidRequest, "prompt: field required")
	}
	return r, nil
}
