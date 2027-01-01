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

	"modeltap/internal/fake"
)

// NFR-002.1: 50 cancelled test requests leave 0 run processes 5 seconds after each cancel. It is
// opt-in (MODELTAP_MEASURE=1), because it takes about a minute.
func TestNFR002_1_FiftyCancelledRequests(t *testing.T) {
	if os.Getenv("MODELTAP_MEASURE") != "1" {
		t.Skip("set MODELTAP_MEASURE=1 to run the 50-cancel measurement")
	}
	h := newHarness(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain", StopAfter: 3, Hang: true}}}, nil)
	count := func() int {
		out, _ := exec.Command("pgrep", "-f", h.link).Output()
		return len(strings.Fields(string(out)))
	}
	var worst time.Duration
	for i := 0; i < 50; i++ {
		body := simpleBody
		if i%2 == 1 {
			body = strings.Replace(simpleBody, `"max_tokens":100,`, `"max_tokens":100,"stream":true,`, 1)
		}
		ctx, cancel := context.WithCancel(context.Background())
		r, _ := http.NewRequestWithContext(ctx, "POST", h.base+"/v1/messages", strings.NewReader(body))
		r.Header.Set("x-api-key", h.key)
		r.Header.Set("content-type", "application/json")
		go func() {
			if resp, err := http.DefaultClient.Do(r); err == nil {
				resp.Body.Close()
			}
		}()
		waitFor(t, "the run", func() bool { return h.starts() == i+1 })
		cancel()
		t0 := time.Now()
		for count() > 0 {
			if time.Since(t0) > 5*time.Second {
				t.Fatalf("request %d: %d run processes 5 s after the cancel", i+1, count())
			}
			time.Sleep(10 * time.Millisecond)
		}
		worst = max(worst, time.Since(t0))
	}
	fmt.Printf("MEASURE NFR-002.1 cancels=50 worst_ms=%d\n", worst.Milliseconds())
}
