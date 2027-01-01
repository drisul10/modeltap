package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"modeltap/internal/backend"
	"modeltap/internal/prompt"
	"modeltap/internal/streamjson"
)

// sse writes server-sent events. One mutex covers the run events and the pings (FR-002.3).
type sse struct {
	mu        sync.Mutex
	w         http.ResponseWriter
	rc        *http.ResponseController
	committed bool
	closed    bool
	last      time.Time
}

// send writes one event and flushes it (FR-002.2). The caller holds mu.
func (st *sse) send(name string, data any) {
	if st.closed {
		return
	}
	b, _ := json.Marshal(data)
	fmt.Fprintf(st.w, "event: %s\ndata: %s\n\n", name, b)
	st.rc.Flush()
	st.last = time.Now()
}

// stopFilter cuts streamed text at the first stop sequence (FR-006.6). It holds back the text
// that could be the start of a stop sequence until the next delta shows whether it is one.
type stopFilter struct {
	seqs    []string
	keep    int
	pending string
	stopped bool
}

func newStopFilter(seqs []string) *stopFilter {
	f := &stopFilter{seqs: seqs}
	for _, s := range seqs {
		f.keep = max(f.keep, len(s)-1)
	}
	return f
}

func (f *stopFilter) feed(text string) string {
	if f.stopped {
		return ""
	}
	f.pending += text
	if k, _ := earliest(f.pending, f.seqs); k >= 0 {
		out := f.pending[:k]
		f.pending, f.stopped = "", true
		return out
	}
	cut := len(f.pending) - f.keep
	if cut <= 0 {
		return ""
	}
	for cut < len(f.pending) && cut > 0 && !utf8.RuneStart(f.pending[cut]) {
		cut-- // do not split a UTF-8 character
	}
	out := f.pending[:cut]
	f.pending = f.pending[cut:]
	return out
}

func (f *stopFilter) flush() string {
	out := f.pending
	f.pending = ""
	return out
}

// streamReply serves a streamed request (FR-002). The commit delay starts when the run starts, so
// queue errors stay plain HTTP errors (FR-002.5, FR-002.6).
func (s *Server) streamReply(ctx context.Context, w http.ResponseWriter, r *http.Request, j *job) {
	st := &sse{w: w, rc: http.NewResponseController(w)}
	msgID := prompt.NewID("msg_")
	var startUsage backend.Usage
	var version, effort string
	var text strings.Builder

	commit := func() { // caller holds st.mu
		if st.committed || st.closed {
			return
		}
		h := w.Header()
		h.Set("Content-Type", "text/event-stream")
		h.Set("Cache-Control", "no-cache")
		if version != "" {
			h.Set(versionHeader(j.be.Name()), version)
		}
		if effort != "" {
			h.Set("x-modeltap-effort", effort) // FR-036.4
		}
		w.WriteHeader(200)
		st.committed = true
		j.status = 200
		j.row.TTFBMS = time.Since(j.start).Milliseconds()
		st.send("message_start", map[string]any{"type": "message_start", "message": map[string]any{
			"id": msgID, "type": "message", "role": "assistant", "model": j.model.ID, "content": []any{},
			"stop_reason": nil, "stop_sequence": nil, "usage": usageMap(startUsage)}})
	}

	done := make(chan struct{})
	var bg sync.WaitGroup
	bg.Add(1)
	go func() {
		defer bg.Done()
		commitTimer := time.NewTimer(s.cfg.Limits.CommitDelay.Duration)
		defer commitTimer.Stop()
		interval := s.cfg.Limits.PingInterval.Duration
		ticker := time.NewTicker(max(interval/4, 10*time.Millisecond))
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-commitTimer.C:
				st.mu.Lock()
				commit()
				st.mu.Unlock()
			case <-ticker.C:
				st.mu.Lock()
				if st.committed && time.Since(st.last) >= interval {
					st.send("ping", map[string]string{"type": "ping"})
				}
				st.mu.Unlock()
			}
		}
	}()
	defer func() {
		close(done)
		bg.Wait()
	}()

	// Agent runs send pings and then the final result text (FR-011.9).
	buffered := j.plan != nil || len(j.req.Format) > 0 || j.spec.Agent != nil
	filter := newStopFilter(j.req.StopSequences)
	open := map[int]bool{}
	onText := func(e streamjson.TextEvent) { // caller holds st.mu
		switch e.Kind {
		case streamjson.TextStart:
			if filter.stopped {
				return
			}
			open[e.Index] = true
			st.send("content_block_start", map[string]any{"type": "content_block_start", "index": e.Index, "content_block": map[string]any{"type": "text", "text": ""}})
		case streamjson.TextDelta:
			if !open[e.Index] {
				return
			}
			if out := filter.feed(e.Text); out != "" {
				text.WriteString(out)
				st.send("content_block_delta", map[string]any{"type": "content_block_delta", "index": e.Index, "delta": map[string]any{"type": "text_delta", "text": out}})
			}
			if filter.stopped {
				delete(open, e.Index)
				st.send("content_block_stop", map[string]any{"type": "content_block_stop", "index": e.Index})
			}
		case streamjson.TextStop:
			if !open[e.Index] {
				return
			}
			if out := filter.flush(); out != "" {
				text.WriteString(out)
				st.send("content_block_delta", map[string]any{"type": "content_block_delta", "index": e.Index, "delta": map[string]any{"type": "text_delta", "text": out}})
			}
			delete(open, e.Index)
			st.send("content_block_stop", map[string]any{"type": "content_block_stop", "index": e.Index})
		}
	}

	onEvent := func(ev backend.Event) {
		st.mu.Lock()
		defer st.mu.Unlock()
		switch ev.Kind {
		case backend.EventStarted:
			version, effort = ev.Version, ev.Effort
		case backend.EventOutput:
			if !st.committed && ev.Usage != nil {
				startUsage = *ev.Usage
			}
			commit()
		case backend.EventText:
			if !buffered {
				onText(ev.Text)
			}
		}
	}

	o, rp, e := s.execute(ctx, j, onEvent)
	s.logOutcome(j, o)

	st.mu.Lock()
	defer st.mu.Unlock()
	if e != nil {
		j.errType = e.Type
		switch {
		case e.Status == 499:
			j.status = 499
		case !st.committed:
			j.status = e.Status
			writeError(w, j.rid, e) // FR-002.6
		default:
			st.send("error", map[string]any{"type": "error", "error": map[string]string{"type": e.Type, "message": e.Message}}) // FR-002.4
		}
		st.closed = true
		return
	}
	commit()
	for idx := range open { // a block that the run did not close
		st.send("content_block_stop", map[string]any{"type": "content_block_stop", "index": idx})
	}
	streamed := o.last.StreamedBlocks > 0 && !buffered
	if !streamed {
		// FR-002.9 and FR-007.5: the blocks come from the final reply.
		for i, c := range rp.content {
			switch c["type"] {
			case "text":
				t := c["text"].(string)
				text.WriteString(t)
				st.send("content_block_start", map[string]any{"type": "content_block_start", "index": i, "content_block": map[string]any{"type": "text", "text": ""}})
				st.send("content_block_delta", map[string]any{"type": "content_block_delta", "index": i, "delta": map[string]any{"type": "text_delta", "text": t}})
			case "tool_use":
				st.send("content_block_start", map[string]any{"type": "content_block_start", "index": i, "content_block": map[string]any{"type": "tool_use", "id": c["id"], "name": c["name"], "input": map[string]any{}}})
				st.send("content_block_delta", map[string]any{"type": "content_block_delta", "index": i, "delta": map[string]any{"type": "input_json_delta", "partial_json": string(c["input"].(json.RawMessage))}})
			}
			st.send("content_block_stop", map[string]any{"type": "content_block_stop", "index": i})
		}
	}
	j.row.StopReason = rp.stopReason
	// FR-002.10: stop_reason and the token counts of the result event.
	st.send("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": rp.stopReason, "stop_sequence": rp.stopSeq}, "usage": usageMap(o.usage)})
	st.send("message_stop", map[string]any{"type": "message_stop"})
	st.closed = true
	if j.content {
		j.reply = text.String()
	}
}
