package agy

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"modeltap/internal/backend"
)

// maxImageBytes is the largest image file that modeltap reads into a reply.
const maxImageBytes = 32 << 20

// brainDir is the folder in which agy keeps the transcript and the images of a conversation.
func (a *Agy) brainDir(id string) string {
	return filepath.Join(a.cfg.Home, ".gemini", "antigravity-cli", "brain", id)
}

// image reads the newest image file in the folders of the conversations, or returns nil (FR-038.7).
// It does not use the path in the reply text, because the model writes that text.
func (a *Agy) image(ids []string) *backend.Image {
	var best *backend.Image
	var newest time.Time
	for _, id := range ids {
		if !convID.MatchString(id) {
			continue
		}
		ents, err := os.ReadDir(a.brainDir(id))
		if err != nil {
			continue
		}
		for _, e := range ents {
			fi, err := e.Info()
			if err != nil || !fi.Mode().IsRegular() || fi.Size() > maxImageBytes || !fi.ModTime().After(newest) {
				continue
			}
			b, err := os.ReadFile(filepath.Join(a.brainDir(id), e.Name()))
			if err != nil {
				continue
			}
			if t := http.DetectContentType(b); strings.HasPrefix(t, "image/") {
				best, newest = &backend.Image{MediaType: t, Data: b}, fi.ModTime()
			}
		}
	}
	return best
}
