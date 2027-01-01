package codex

import (
	"bytes"
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"modeltap/internal/backend"
	"modeltap/internal/fake"
	"modeltap/internal/prompt"
)

// imageTurn is the recorded turn with an imageGeneration item in front of its end. The item has the
// fields of a live run of codex-cli 0.180.0. The failure field comes from the protocol schema.
func imageTurn(item map[string]any) []string {
	item["type"], item["id"], item["status"] = "imageGeneration", "exec-1", "completed"
	item["revisedPrompt"], item["transparentBackground"] = "A red circle.", false
	line := fake.JSON(map[string]any{"jsonrpc": "2.0", "method": "item/completed", "params": map[string]any{"item": item}})
	var out []string
	for _, l := range fake.Drop(fake.CodexFixture("appserver_turn"), func(m map[string]any) bool { return m["method"] == "mcpServer/startupStatus/updated" }) {
		if strings.Contains(l, `"turn/completed"`) {
			out = append(out, line)
		}
		out = append(out, l)
	}
	return out
}

// FR-038.8: an image run leaves image generation and the code-mode host on and the other tools off. It
// returns the image of the item and deletes the image folder of the thread in the codex home, also
// when the run ends without an image. It does not touch the folder of another thread. A normal run still stops at such an item (FR-027.4).
func TestFR038_8_Image(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\n a png")
	b64 := base64.StdEncoding.EncodeToString(png)
	run := func(item map[string]any, image bool, saved bool) (*env, *backend.Outcome, string) {
		e := setup(t, fake.Scenario{Runs: []fake.Run{{Fixture: "appserver_turn"}}}, nil)
		copyPath := filepath.Join(e.home, "generated_images", "thr_fake_1", "exec-1.png")
		other := filepath.Join(e.home, "generated_images", "thr_other", "b.png")
		for _, p := range []string{copyPath, other} {
			os.MkdirAll(filepath.Dir(p), 0o700)
			os.WriteFile(p, png, 0o600)
		}
		if saved {
			item["savedPath"] = copyPath
		}
		fake.SetScenario(t, e.link, fake.Scenario{Runs: []fake.Run{{Lines: imageTurn(item)}}})
		req := request(t, "r1", prompt.Block{"type": "text", "text": "A red circle"})
		req.Image = image
		out := e.c.Run(context.Background(), req, nil)
		if _, err := os.Stat(other); err != nil {
			t.Fatal("the folder of another thread is gone")
		}
		return e, out, filepath.Dir(copyPath)
	}
	for _, saved := range []bool{false, true} {
		item := map[string]any{"result": b64}
		if saved {
			item = map[string]any{"result": ""}
		}
		e, out, p := run(item, true, saved)
		if out.Failure != nil || out.Image == nil || out.Image.MediaType != "image/png" || !bytes.Equal(out.Image.Data, png) {
			t.Fatalf("saved %v: %+v", saved, out)
		}
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatal("the image folder of the thread is left")
		}
		if a := strings.Join(fake.Echoes(t, e.link)[0].Args, " "); strings.Contains(a, "image_generation") || strings.Contains(a, "code_mode_host") || !strings.Contains(a, "--disable shell_tool") {
			t.Fatalf("args %s", a)
		}
	}
	e, out, _ := run(map[string]any{"result": b64}, false, false)
	if out.Failure == nil || !strings.Contains(out.Failure.Message, "imageGeneration") || !strings.Contains(strings.Join(fake.Echoes(t, e.link)[0].Args, " "), "--disable image_generation") || !strings.Contains(strings.Join(fake.Echoes(t, e.link)[0].Args, " "), "--disable code_mode_host") {
		t.Fatalf("a normal run took an image item: %+v", out)
	}
	_, out, p := run(map[string]any{"result": "", "failure": map[string]any{"type": "usageLimitExceeded", "limitId": "x"}}, true, false)
	if out.Failure == nil || out.Failure.Status != 429 || out.PlanLimit {
		t.Fatalf("image limit: %+v", out)
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatal("the image folder is left after a run without an image")
	}
}
