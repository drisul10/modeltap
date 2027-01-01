package queue

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// FR-014.1: at the limit, requests wait in a first-in, first-out queue.
func TestFR014_1_FIFOQueueAtLimit(t *testing.T) {
	q := New(1, 10, 5*time.Second)
	rel, _, err := q.Acquire(context.Background(), "k", 0)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var order []int
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r, _, err := q.Acquire(context.Background(), "k", 0)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			order = append(order, i)
			mu.Unlock()
			r()
		}(i)
		for q.Stats().Waiting != i+1 { // enqueue in a known order
			time.Sleep(time.Millisecond)
		}
	}
	if s := q.Stats(); s.Active != 1 || s.Waiting != 5 {
		t.Fatalf("%+v", s)
	}
	rel()
	wg.Wait()
	for i, v := range order {
		if v != i {
			t.Fatalf("order %v", order)
		}
	}
}

// FR-014.2: a key limit lower than the global limit applies, and other keys can still run.
func TestFR014_2_KeyLimit(t *testing.T) {
	q := New(3, 10, 200*time.Millisecond)
	r1, _, _ := q.Acquire(context.Background(), "slow", 1)
	if _, _, err := q.Acquire(context.Background(), "slow", 1); !errors.Is(err, ErrTimeout) {
		t.Fatalf("second run of a key with limit 1: %v", err)
	}
	r2, _, err := q.Acquire(context.Background(), "other", 0)
	if err != nil {
		t.Fatal("other key blocked")
	}
	r1()
	r2()
	// A key limit above the global limit does not raise it.
	q = New(1, 10, 100*time.Millisecond)
	r, _, _ := q.Acquire(context.Background(), "k", 5)
	if _, _, err := q.Acquire(context.Background(), "k", 5); !errors.Is(err, ErrTimeout) {
		t.Fatal("key limit raised the global limit")
	}
	r()
}

// FR-014.3: a request that waits longer than the queue time gets ErrTimeout.
func TestFR014_3_QueueTimeout(t *testing.T) {
	q := New(1, 10, 150*time.Millisecond)
	r, _, _ := q.Acquire(context.Background(), "k", 0)
	defer r()
	start := time.Now()
	_, waited, err := q.Acquire(context.Background(), "k", 0)
	if !errors.Is(err, ErrTimeout) || time.Since(start) < 150*time.Millisecond || waited < 150*time.Millisecond {
		t.Fatalf("%v after %v", err, time.Since(start))
	}
	if q.Stats().Waiting != 0 {
		t.Fatal("timed-out request still queued")
	}
}

// FR-014.5: a full queue gives ErrFull at once.
func TestFR014_5_FullQueue(t *testing.T) {
	q := New(1, 2, 5*time.Second)
	r, _, _ := q.Acquire(context.Background(), "k", 0)
	defer r()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for i := 0; i < 2; i++ {
		go q.Acquire(ctx, "k", 0)
	}
	for q.Stats().Waiting != 2 {
		time.Sleep(time.Millisecond)
	}
	start := time.Now()
	if _, _, err := q.Acquire(context.Background(), "k", 0); !errors.Is(err, ErrFull) || time.Since(start) > 50*time.Millisecond {
		t.Fatalf("%v", err)
	}
}

// FR-013.5: a client that leaves the queue is removed and gets no slot.
func TestFR013_5_LeaveQueue(t *testing.T) {
	q := New(1, 5, 5*time.Second)
	r, _, _ := q.Acquire(context.Background(), "k", 0)
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { _, _, err := q.Acquire(ctx, "k", 0); errc <- err }()
	for q.Stats().Waiting != 1 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if s := q.Stats(); s.Waiting != 0 || s.Active != 1 {
		t.Fatalf("%+v", s)
	}
	r()
	if s := q.Stats(); s.Active != 0 {
		t.Fatalf("slot given to a request that left: %+v", s)
	}
}

// FR-014.6: a key over its limit per minute is refused with the seconds to wait.
func TestFR014_6_RequestsPerMinute(t *testing.T) {
	q := New(3, 10, time.Second)
	now := time.Unix(1000, 0)
	q.now = func() time.Time { return now }
	for i := 0; i < 3; i++ {
		if ok, _ := q.AllowRate("k", 3); !ok {
			t.Fatalf("request %d refused", i)
		}
		now = now.Add(10 * time.Second)
	}
	ok, wait := q.AllowRate("k", 3)
	if ok || wait != 30 {
		t.Fatalf("ok=%v wait=%d", ok, wait)
	}
	if ok, _ := q.AllowRate("other", 3); !ok {
		t.Fatal("other key refused")
	}
	now = now.Add(31 * time.Second)
	if ok, _ := q.AllowRate("k", 3); !ok {
		t.Fatal("refused after the window moved")
	}
	if ok, _ := q.AllowRate("k", 0); !ok {
		t.Fatal("no limit refused")
	}
}

func TestReleaseOnceAndManyParallel(t *testing.T) {
	q := New(3, 100, 5*time.Second)
	var wg sync.WaitGroup
	var mu sync.Mutex
	peak, cur := 0, 0
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, _, err := q.Acquire(context.Background(), "k", 0)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			cur++
			peak = max(peak, cur)
			mu.Unlock()
			time.Sleep(time.Millisecond)
			mu.Lock()
			cur--
			mu.Unlock()
			r()
			r()
		}()
	}
	wg.Wait()
	if peak > 3 || q.Stats().Active != 0 {
		t.Fatalf("peak %d active %d", peak, q.Stats().Active)
	}
}
