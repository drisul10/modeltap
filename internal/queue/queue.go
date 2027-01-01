// Package queue limits parallel runs with a first-in, first-out queue (FR-014).
package queue

import (
	"container/list"
	"context"
	"errors"
	"sync"
	"time"
)

// Errors of Acquire.
var (
	ErrFull    = errors.New("the queue is full")
	ErrTimeout = errors.New("the request waited in the queue longer than the queue time")
)

// Queue hands out run slots.
type Queue struct {
	mu       sync.Mutex
	max      int
	maxQueue int
	wait     time.Duration
	active   int
	perKey   map[string]int
	waiters  *list.List
	rpm      map[string][]time.Time
	now      func() time.Time
}

type waiter struct {
	key      string
	keyLimit int
	ready    chan struct{}
	granted  bool
}

// New returns a queue with max parallel runs, maxQueue waiting requests, and the longest wait.
func New(max, maxQueue int, wait time.Duration) *Queue {
	return &Queue{max: max, maxQueue: maxQueue, wait: wait, perKey: map[string]int{}, waiters: list.New(), rpm: map[string][]time.Time{}, now: time.Now}
}

// Stats is the queue state.
type Stats struct {
	Active  int
	Waiting int
}

// Stats returns the active and waiting counts.
func (q *Queue) Stats() Stats {
	q.mu.Lock()
	defer q.mu.Unlock()
	return Stats{Active: q.active, Waiting: q.waiters.Len()}
}

// limit is the lower value of the key limit and the global limit (FR-014.2).
func (q *Queue) limit(keyLimit int) int {
	if keyLimit > 0 && keyLimit < q.max {
		return keyLimit
	}
	return q.max
}

func (q *Queue) canRun(key string, keyLimit int) bool {
	return q.active < q.max && q.perKey[key] < q.limit(keyLimit)
}

// Acquire waits for a run slot (FR-014.1). It returns ErrFull at once when the queue is full
// (FR-014.5), ErrTimeout after the queue time (FR-014.3), and the context error when the client
// leaves (FR-013.5). The caller calls release once when the run ends.
func (q *Queue) Acquire(ctx context.Context, key string, keyLimit int) (release func(), waited time.Duration, err error) {
	start := q.now()
	q.mu.Lock()
	// Waiters that remain are blocked by their key limit, so a request that can run goes first.
	if q.canRun(key, keyLimit) {
		q.take(key)
		q.mu.Unlock()
		return q.releaser(key), 0, nil
	}
	if q.waiters.Len() >= q.maxQueue {
		q.mu.Unlock()
		return nil, 0, ErrFull
	}
	w := &waiter{key: key, keyLimit: keyLimit, ready: make(chan struct{})}
	el := q.waiters.PushBack(w)
	q.mu.Unlock()

	timer := time.NewTimer(q.wait)
	defer timer.Stop()
	select {
	case <-w.ready:
		return q.releaser(key), q.now().Sub(start), nil
	case <-ctx.Done():
		err = ctx.Err()
	case <-timer.C:
		err = ErrTimeout
	}
	q.mu.Lock()
	if w.granted {
		q.mu.Unlock()
		if err == ErrTimeout {
			return q.releaser(key), q.now().Sub(start), nil
		}
		q.releaser(key)()
		return nil, q.now().Sub(start), err
	}
	q.waiters.Remove(el)
	q.mu.Unlock()
	return nil, q.now().Sub(start), err
}

func (q *Queue) take(key string) {
	q.active++
	q.perKey[key]++
}

func (q *Queue) releaser(key string) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			q.mu.Lock()
			q.active--
			q.perKey[key]--
			if q.perKey[key] == 0 {
				delete(q.perKey, key)
			}
			q.dispatch()
			q.mu.Unlock()
		})
	}
}

// dispatch gives free slots to the waiters in arrival order.
func (q *Queue) dispatch() {
	for el := q.waiters.Front(); el != nil && q.active < q.max; {
		next := el.Next()
		w := el.Value.(*waiter)
		if q.canRun(w.key, w.keyLimit) {
			q.take(w.key)
			w.granted = true
			q.waiters.Remove(el)
			close(w.ready)
		}
		el = next
	}
}

// AllowRate counts a request of the key against its limit per minute (FR-014.6). When the key is
// over the limit, it returns false and the seconds until a request can pass.
func (q *Queue) AllowRate(key string, perMinute int) (bool, int) {
	if perMinute <= 0 {
		return true, 0
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	now := q.now()
	cut := now.Add(-time.Minute)
	ts := q.rpm[key]
	i := 0
	for i < len(ts) && !ts[i].After(cut) {
		i++
	}
	ts = ts[i:]
	if len(ts) >= perMinute {
		q.rpm[key] = ts
		wait := ts[0].Add(time.Minute).Sub(now)
		return false, max(1, int((wait+time.Second-1)/time.Second))
	}
	q.rpm[key] = append(ts, now)
	return true, 0
}
