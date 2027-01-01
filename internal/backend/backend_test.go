package backend

import (
	"context"
	"reflect"
	"testing"
	"time"

	"modeltap/internal/prompt"
)

type orderBackend struct {
	name  string
	calls *[]string
}

func (b orderBackend) Name() string { return b.name }
func (b orderBackend) Encode(_ context.Context, blocks []prompt.Block) ([]byte, error) {
	return nil, nil
}
func (b orderBackend) Run(context.Context, *Request, func(Event)) *Outcome {
	return &Outcome{}
}
func (b orderBackend) CleanStale() int { *b.calls = append(*b.calls, b.name); return 1 }

// FR-013.4: the stale-run cleanup of each backend runs, with claude last, because the claude cleanup
// deletes every folder in the runs folder.
func TestFR013_4_CleanStaleOrder(t *testing.T) {
	var calls []string
	bs := map[string]Backend{}
	for _, n := range []string{"claude", "codex", "agy"} {
		bs[n] = orderBackend{name: n, calls: &calls}
	}
	if n := CleanStale(bs); n != 3 {
		t.Fatalf("ended %d", n)
	}
	if !reflect.DeepEqual(calls, []string{"agy", "codex", "claude"}) {
		t.Fatalf("order %v", calls)
	}
}

func TestRetryAfter(t *testing.T) {
	now := time.Unix(1000, 0)
	if RetryAfter(nil, now) != 60 || RetryAfter(&RateLimit{}, now) != 60 {
		t.Fatal("default")
	}
	if RetryAfter(&RateLimit{ResetsAt: 1010}, now) != 10 || RetryAfter(&RateLimit{ResetsAt: 900}, now) != 1 {
		t.Fatal("reset time")
	}
}
