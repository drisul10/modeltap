package server

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"modeltap/internal/config"
	"modeltap/internal/fake"
)

// NFR-010.2: THE system SHALL leave 0 codex and agy processes 5 seconds after each of 50 cancelled
// test requests per backend. Half of the requests stream. MODELTAP_MEASURE=1 turns it on.
func TestNFR010_2_FiftyCancelsPerBackend(t *testing.T) {
	if os.Getenv("MODELTAP_MEASURE") != "1" {
		t.Skip("set MODELTAP_MEASURE=1 to run the 50-cancel measurement")
	}
	for _, b := range []struct{ name, model string }{{"codex", "gpt-6-luna"}, {"agy", "gemini-4-neon-low"}} {
		h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, func(c *config.Config) { c.CodexHome, c.AgyHome = t.TempDir(), t.TempDir() })
		var link string
		if b.name == "codex" {
			link = withCodex(t, h, fake.Scenario{Runs: []fake.Run{{Lines: codexLines(), StopAfter: 8, Hang: true}}}, nil)
		} else {
			link, _ = withAgy(t, h, fake.Scenario{Runs: []fake.Run{{Lines: fake.AgyFixture("plain")[:2], Hang: true}}}, nil)
		}
		count := func() int {
			out, _ := exec.Command("pgrep", "-f", link).Output()
			return len(strings.Fields(string(out)))
		}
		body := strings.Replace(simpleBody, "claude-haiku-5-5", b.model, 1)
		var worst time.Duration
		for i := 0; i < 50; i++ {
			bd := body
			if i%2 == 1 {
				bd = strings.Replace(body, `"max_tokens":100,`, `"max_tokens":100,"stream":true,`, 1)
			}
			ctx, cancel := context.WithCancel(context.Background())
			r, _ := http.NewRequestWithContext(ctx, "POST", h.base+"/v1/messages", strings.NewReader(bd))
			r.Header.Set("x-api-key", h.key)
			r.Header.Set("content-type", "application/json")
			go func() {
				if resp, err := http.DefaultClient.Do(r); err == nil {
					resp.Body.Close()
				}
			}()
			waitFor(t, "the run", func() bool { return fake.Starts(link) == i+1 })
			time.Sleep(50 * time.Millisecond) // the run has read its first lines
			cancel()
			t0 := time.Now()
			for count() > 0 {
				if time.Since(t0) > 5*time.Second {
					t.Fatalf("%s request %d: %d processes 5 s after the cancel", b.name, i+1, count())
				}
				time.Sleep(10 * time.Millisecond)
			}
			worst = max(worst, time.Since(t0))
		}
		fmt.Printf("MEASURE NFR-010.2 backend=%s cancels=50 worst_ms=%d\n", b.name, worst.Milliseconds())
	}
}
