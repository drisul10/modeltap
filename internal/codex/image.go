package codex

import (
	"encoding/base64"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"modeltap/internal/api"
	"modeltap/internal/backend"
)

// imageItem holds the image fields of an imageGeneration item of codex-cli 0.180.0. A live run
// confirmed result and savedPath. failure comes from the protocol schema only (FR-038.8).
type imageItem struct {
	Result    string `json:"result"` // base64
	SavedPath string `json:"savedPath"`
	Failure   *struct {
		Type     string `json:"type"` // usageLimitExceeded
		ResetsAt int64  `json:"resetsAt"`
	} `json:"failure"`
}

var threadName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// cleanImages deletes the folder in which codex saves the images of the thread (FR-038.8), also after
// a cancelled run, which gets no finished item.
func (r *appRun) cleanImages() {
	if !r.req.Image || !threadName.MatchString(r.thread) {
		return
	}
	if err := os.RemoveAll(filepath.Join(r.c.cfg.Home, "generated_images", r.thread)); err != nil {
		r.c.cfg.Log.Error("could not delete the codex image folder", "id", r.req.ID, "error", err.Error())
	}
}

// image takes the image of a finished imageGeneration item. codex also saves it in the codex home,
// and cleanImages deletes that copy.
func (r *appRun) image(it *imageItem) {
	if f := it.Failure; f != nil {
		// The image limit is not the plan limit, so it does not pause the backend.
		rl := &backend.RateLimit{Status: "rejected", ResetsAt: f.ResetsAt}
		r.fail(&api.Error{Status: 429, Type: api.RateLimit, Message: "codex made no image: " + f.Type, RetryAfter: backend.RetryAfter(rl, time.Now())})
		return
	}
	data, err := base64.StdEncoding.DecodeString(it.Result)
	if p := filepath.Clean(it.SavedPath); strings.HasPrefix(p, filepath.Clean(r.c.cfg.Home)+string(filepath.Separator)) {
		if err != nil || len(data) == 0 {
			data, err = os.ReadFile(p)
		}
	}
	if err != nil || len(data) == 0 {
		r.c.cfg.Log.Error("codex image item has no image data", "id", r.req.ID)
		return
	}
	if t := http.DetectContentType(data); strings.HasPrefix(t, "image/") {
		r.out.Image = &backend.Image{MediaType: t, Data: data}
	}
}
