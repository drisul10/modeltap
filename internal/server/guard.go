package server

import (
	"context"
	"fmt"
	"net/http"
	"runtime/debug"
	"sync"
	"time"

	"modeltap/internal/api"
)

// These limits keep a client that sends or reads slowly from holding a connection, memory, or a run slot
// (FR-049.5). Tests make them shorter.
var (
	headTime  = 5 * time.Second  // for the rest of a request without a checked key
	bodyTime  = 60 * time.Second // for the body of a request with a key
	writeTime = 30 * time.Second // for each part of a reply
	idleTime  = 2 * time.Minute  // for a connection between two requests
	closeTime = 5 * time.Second  // for the replies of the runs that a shutdown ended
)

const (
	writePart = 1 << 20
	maxIntake = 16 // requests whose bodies modeltap reads and checks at the same time
)

// guard is the ResponseWriter of a request. Each part of a reply has its own time limit.
type guard struct {
	http.ResponseWriter
	rc    *http.ResponseController
	wrote bool
}

func newGuard(w http.ResponseWriter) *guard {
	g := &guard{ResponseWriter: w, rc: http.NewResponseController(w)}
	g.rc.SetReadDeadline(time.Now().Add(headTime))
	g.extend()
	return g
}

func (g *guard) extend() { g.rc.SetWriteDeadline(time.Now().Add(writeTime)) }

// Unwrap lets http.ResponseController reach the connection.
func (g *guard) Unwrap() http.ResponseWriter { return g.ResponseWriter }

func (g *guard) WriteHeader(status int) {
	g.wrote = true
	g.extend()
	g.ResponseWriter.WriteHeader(status)
}

func (g *guard) Write(b []byte) (int, error) {
	g.wrote = true
	n := 0
	for {
		g.extend()
		k, err := g.ResponseWriter.Write(b[n:min(n+writePart, len(b))])
		if n += k; err != nil || n >= len(b) {
			return n, err
		}
	}
}

// FlushError sends the buffered part of the reply.
func (g *guard) FlushError() error {
	g.extend()
	return g.rc.Flush()
}

// caught answers a request whose handler panicked. The other requests go on (FR-049.6).
func (s *Server) caught(g *guard, rid string) {
	v := recover()
	if v == nil {
		return
	}
	if v == http.ErrAbortHandler {
		panic(v)
	}
	s.plog.Error("a request ended with a panic", "id", rid, "panic", fmt.Sprint(v), "stack", string(debug.Stack()))
	if g.wrote {
		panic(http.ErrAbortHandler) // closes the connection, so that the client sees a broken reply
	}
	writeError(g, rid, &api.Error{Status: 500, Type: api.APIError, Message: "internal error"})
}

// enter waits for one of the places for requests that modeltap reads and checks, so that many large requests at the
// same time cannot use all memory. The returned function leaves the place, and a second call does nothing.
func (s *Server) enter(ctx context.Context) (func(), *api.Error) {
	select {
	case s.intake <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-s.intake }) }, nil
	case <-ctx.Done():
		return nil, &api.Error{Status: 499, Type: "client_closed", Message: "the client closed the connection"}
	}
}
