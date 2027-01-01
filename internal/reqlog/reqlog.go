// Package reqlog writes one SQLite row per request (FR-015) and rotates the process log.
package reqlog

import (
	"database/sql"
	"log/slog"
	"sync"
	"time"
)

// Row is one request (FR-015.1). RequestBody and ReplyBody are set only when content logging is
// on for the key (FR-015.2).
type Row struct {
	ID            string
	Time          time.Time
	KeyName       string
	Mode          string
	Backend       string // claude, codex, or agy. Empty when the request failed before the model lookup (FR-025.4)
	Model         string
	Stream        bool
	Status        int
	ErrorType     string
	StopReason    string
	MessageCount  int
	ImageCount    int
	InputTokens   int64
	OutputTokens  int64
	CacheCreation int64
	CacheRead     int64
	CostUSD       float64
	QueueMS       int64
	DurationMS    int64
	RunMS         int64 // time of the claude processes, for NFR-001.1
	TTFBMS        int64
	ExitCode      int
	ClaudeVersion string
	Denied        string // the actions that the run denied, comma-separated (FR-030.7)
	RequestBody   *string
	ReplyBody     *string
}

// Log writes rows and deletes old rows.
type Log struct {
	db        *sql.DB
	plog      *slog.Logger
	retention time.Duration
	mu        sync.Mutex
	lastPrune time.Time
	now       func() time.Time
}

// New returns a log that keeps rows for retentionDays.
func New(db *sql.DB, plog *slog.Logger, retentionDays int) *Log {
	return &Log{db: db, plog: plog, retention: time.Duration(retentionDays) * 24 * time.Hour, now: time.Now}
}

// Write stores the row. A failure goes to the process log and does not fail the request (FR-015.6).
func (l *Log) Write(r Row) {
	_, err := l.db.Exec(`INSERT INTO requests(id, time, key_name, mode, backend, model, stream, status, error_type, stop_reason,
		message_count, image_count, input_tokens, output_tokens, cache_creation_tokens, cache_read_tokens, cost_usd,
		queue_ms, duration_ms, run_ms, ttfb_ms, exit_code, claude_version, denied, request_body, reply_body)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.ID, r.Time.UTC().Format(time.RFC3339Nano), r.KeyName, r.Mode, r.Backend, r.Model, r.Stream, r.Status, r.ErrorType, r.StopReason,
		r.MessageCount, r.ImageCount, r.InputTokens, r.OutputTokens, r.CacheCreation, r.CacheRead, r.CostUSD,
		r.QueueMS, r.DurationMS, r.RunMS, r.TTFBMS, r.ExitCode, r.ClaudeVersion, r.Denied, r.RequestBody, r.ReplyBody)
	if err != nil {
		l.plog.Error("request log write failed", "request", r.ID, "error", err.Error())
	}
	l.mu.Lock()
	due := l.now().Sub(l.lastPrune) > time.Hour
	if due {
		l.lastPrune = l.now()
	}
	l.mu.Unlock()
	if due {
		if _, err := l.Prune(); err != nil {
			l.plog.Error("request log prune failed", "error", err.Error())
		}
	}
}

// Prune deletes the rows older than the retention time (FR-015.4).
func (l *Log) Prune() (int64, error) {
	cut := l.now().Add(-l.retention).UTC().Format(time.RFC3339Nano)
	res, err := l.db.Exec(`DELETE FROM requests WHERE time < ?`, cut)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
