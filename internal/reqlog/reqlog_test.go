package reqlog

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"modeltap/internal/fake"
	"modeltap/internal/store"
)

func newLog(t *testing.T) (*Log, *bytes.Buffer) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "modeltap.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	var buf bytes.Buffer
	return New(db, slog.New(slog.NewTextHandler(&buf, nil)), 90), &buf
}

// FR-015.1: one row per request with the listed fields.
func TestFR015_1_OneRowPerRequest(t *testing.T) {
	l, _ := newLog(t)
	l.Write(Row{ID: "req_1", Time: time.Now(), KeyName: "k", Mode: "pure", Model: "claude-haiku-5-5", Stream: true, Status: 200,
		StopReason: "end_turn", MessageCount: 3, ImageCount: 1, InputTokens: 10, OutputTokens: 4, CacheCreation: 597, CacheRead: 2,
		CostUSD: 0.0001, QueueMS: 5, DurationMS: 1700, TTFBMS: 900, ExitCode: 0, ClaudeVersion: "2.1.337"})
	var key, mode, model, stop, version string
	var stream bool
	var status, msgs, imgs, exit int
	var in, out, cc, cr, q, d, ttfb int64
	var cost float64
	var reqBody *string
	err := l.db.QueryRow(`SELECT key_name, mode, model, stream, status, stop_reason, message_count, image_count, input_tokens, output_tokens,
		cache_creation_tokens, cache_read_tokens, cost_usd, queue_ms, duration_ms, ttfb_ms, exit_code, claude_version, request_body FROM requests WHERE id='req_1'`).
		Scan(&key, &mode, &model, &stream, &status, &stop, &msgs, &imgs, &in, &out, &cc, &cr, &cost, &q, &d, &ttfb, &exit, &version, &reqBody)
	if err != nil {
		t.Fatal(err)
	}
	if key != "k" || !stream || status != 200 || msgs != 3 || imgs != 1 || in != 10 || cc != 597 || d != 1700 || ttfb != 900 || version != "2.1.337" || reqBody != nil {
		t.Fatal("row differs")
	}
}

// FR-015.2: the bodies are stored only when the row carries them (content logging on).
func TestFR015_2_ContentColumns(t *testing.T) {
	l, _ := newLog(t)
	b, r := `{"messages":[]}`, `{"content":[]}`
	l.Write(Row{ID: "with", Time: time.Now(), RequestBody: &b, ReplyBody: &r})
	l.Write(Row{ID: "without", Time: time.Now()})
	var n int
	l.db.QueryRow(`SELECT COUNT(*) FROM requests WHERE request_body IS NOT NULL AND reply_body IS NOT NULL`).Scan(&n)
	if n != 1 {
		t.Fatalf("%d rows with content", n)
	}
}

// FR-015.4: rows older than the retention time are deleted.
func TestFR015_4_Retention(t *testing.T) {
	l, _ := newLog(t)
	now := time.Now()
	l.now = func() time.Time { return now }
	l.lastPrune = now
	l.Write(Row{ID: "old", Time: now.Add(-91 * 24 * time.Hour)})
	l.Write(Row{ID: "new", Time: now.Add(-89 * 24 * time.Hour)})
	n, err := l.Prune()
	if err != nil || n != 1 {
		t.Fatalf("deleted %d: %v", n, err)
	}
	var id string
	l.db.QueryRow(`SELECT id FROM requests`).Scan(&id)
	if id != "new" {
		t.Fatal(id)
	}
	// Write prunes on its own once an hour.
	l.Write(Row{ID: "older", Time: now.Add(-100 * 24 * time.Hour)})
	now = now.Add(2 * time.Hour)
	l.Write(Row{ID: "x", Time: now})
	var c int
	l.db.QueryRow(`SELECT COUNT(*) FROM requests WHERE id='older'`).Scan(&c)
	if c != 0 {
		t.Fatal("hourly prune did not run")
	}
}

// FR-015.6: a failed write goes to the process log and does not stop the caller.
func TestFR015_6_WriteFailureLogged(t *testing.T) {
	l, buf := newLog(t)
	l.db.Close()
	l.Write(Row{ID: "lost", Time: time.Now()})
	if !strings.Contains(buf.String(), "request log write failed") || !strings.Contains(buf.String(), "lost") {
		t.Fatalf("process log: %s", buf.String())
	}
}

// FR-015.7: the process log rotates past its size and keeps the configured number of old files.
func TestFR015_7_ProcessLogRotation(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "modeltap.log")
	r, err := OpenRotator(p, 100, 2)
	if err != nil {
		t.Fatal(err)
	}
	line := []byte(strings.Repeat("x", 39) + "\n")
	for i := 0; i < 20; i++ {
		r.Write(line)
	}
	r.Close()
	files, _ := filepath.Glob(p + "*")
	sort.Strings(files)
	if len(files) != 3 {
		t.Fatalf("files %v", files)
	}
	for _, f := range files {
		st, _ := os.Stat(f)
		if st.Size() > 100 || st.Mode().Perm() != fake.Mode(0o600) {
			t.Fatalf("%s size %d mode %o", f, st.Size(), st.Mode().Perm())
		}
	}
}

// The median time of one log write, printed for the driver choice.
func TestMedianWriteTime(t *testing.T) {
	l, _ := newLog(t)
	var d []time.Duration
	for i := 0; i < 101; i++ {
		start := time.Now()
		l.Write(Row{ID: "m" + string(rune('a'+i%26)) + time.Now().Format("150405.000000000"), Time: time.Now(), KeyName: "k", Model: "m", Status: 200})
		d = append(d, time.Since(start))
	}
	sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
	t.Logf("median request log write: %v (above 10ms, use another SQLite driver)", d[50])
	if d[50] > 10*time.Millisecond {
		t.Errorf("median write %v is above 10ms", d[50])
	}
}
