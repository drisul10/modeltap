// Package server is the modeltap HTTP server.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"modeltap/internal/api"
	"modeltap/internal/backend"
	"modeltap/internal/config"
	"modeltap/internal/keys"
	"modeltap/internal/media"
	"modeltap/internal/prompt"
	"modeltap/internal/queue"
	"modeltap/internal/reqlog"
	"modeltap/internal/runner"
	"modeltap/internal/sys"
)

// Version is the modeltap version.
const Version = "0.1.0"

// Endpoints lists the served endpoints for the 404 message (FR-021.1).
var Endpoints = []string{"POST /v1/messages", "POST /v1/images/generations", "POST /v1/systemone", "GET /v1/models", "GET /v1/models/{model_id}", "GET /healthz"}

// Deps are the parts that the server uses.
type Deps struct {
	Keys   *keys.Store
	Runner *runner.Runner // the claude runner, used when Backends has no claude entry
	// Backends serve the models by backend name (FR-025.1). A model whose backend has no
	// entry here is not found (FR-006.8).
	Backends map[string]backend.Backend
	// Account returns the backend of an account such as agy-team (FR-040.2).
	Account func(name string) (backend.Backend, *api.Error)
	Media   *media.Processor
	Queue   *queue.Queue
	Log     *reqlog.Log
	PLog    *slog.Logger
	Stop    func() // ends the server, for the stop command of the control socket (FR-047.3)
}

// Server serves the Messages API.
type Server struct {
	cfg      *config.Config
	d        Deps
	plog     *slog.Logger
	backends map[string]backend.Backend

	draining atomic.Bool
	// hardStop ends the active runs at the end of the shutdown grace time (FR-013.2).
	hardStop   context.Context
	hardCancel context.CancelFunc
	active     sync.WaitGroup
	intake     chan struct{}
	jevQueue   *queue.Queue // the places for Jev requests
	jevHeld    atomic.Int64 // bytes of the Jev bodies in memory

	plan          planState
	reg           *registry
	started       time.Time
	vmu           sync.Mutex
	claudeVersion string
	versions      map[string]string // CLI versions of the other backends
}

// New returns a server.
func New(cfg *config.Config, d Deps) *Server {
	if d.PLog == nil {
		d.PLog = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{cfg: cfg, d: d, plog: d.PLog, hardStop: ctx, hardCancel: cancel, reg: newRegistry(), started: time.Now(),
		backends: map[string]backend.Backend{}, intake: make(chan struct{}, maxIntake),
		jevQueue: queue.New(jevParallel, jevWaiting, cfg.Limits.QueueTimeout.Duration)}
	for name, b := range d.Backends {
		s.backends[name] = b
	}
	if _, ok := s.backends[config.BackendClaude]; !ok && d.Runner != nil {
		s.backends[config.BackendClaude] = backend.NewClaude(d.Runner, cfg.Profile, d.PLog)
	}
	s.plan.path = filepath.Join(cfg.Data(), "plan.json")
	s.plan.load()
	return s
}

// Listen opens the loopback socket (FR-010.1).
func Listen(cfg *config.Config) (net.Listener, error) {
	ln, err := net.Listen("tcp4", cfg.Listen)
	if sys.PortInUse(err) {
		return nil, fmt.Errorf("the port %s is in use by another program, so modeltap does not start (FR-017.11)", cfg.Port())
	}
	if err != nil {
		return nil, fmt.Errorf("cannot listen on %s: %w", cfg.Listen, err)
	}
	return ln, nil
}

// Serve serves on ln until ctx ends, then shuts down as FR-013.2 says.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	hs := &http.Server{
		Handler:           s,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       idleTime,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          slog.NewLogLogger(s.plog.Handler(), slog.LevelDebug),
	}
	errc := make(chan error, 1)
	go func() { errc <- hs.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	s.plog.Info("shutdown started", "grace", s.cfg.Limits.ShutdownGrace.String())
	s.draining.Store(true)
	done := make(chan struct{})
	go func() { s.active.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(s.cfg.Limits.ShutdownGrace.Duration):
		s.plog.Warn("shutdown grace time passed. Ending the remaining runs")
		s.hardCancel()
		select {
		case <-done:
		case <-time.After(closeTime + 2*s.cfg.Limits.CancelGrace.Duration): // a client that does not read its reply
			hs.Close()
			<-done
		}
	}
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hs.Shutdown(sctx)
	return nil
}

// Drain makes new requests get HTTP 529 (FR-013.2). Serve calls it at shutdown.
func (s *Server) Drain() { s.draining.Store(true) }

func (s *Server) hostAllowed(host string) bool {
	h, port, err := net.SplitHostPort(host)
	if err != nil || port != s.cfg.Port() {
		return false
	}
	if h == "127.0.0.1" || h == "localhost" {
		return true
	}
	for _, a := range s.cfg.AllowedHosts {
		if strings.EqualFold(a, h) {
			return true
		}
	}
	return false
}

func (s *Server) originAllowed(origin string) bool {
	for _, a := range s.cfg.AllowedOrigins {
		if a == origin {
			return true
		}
	}
	return false
}

// ServeHTTP checks Host and Origin, routes, and checks the key (FR-009, FR-010, FR-021).
// It sets no CORS header on any response (FR-010.2).
func (s *Server) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	rid := prompt.NewID("req_")
	w := newGuard(rw)
	defer s.caught(w, rid)
	w.Header().Set("request-id", rid)
	if !s.hostAllowed(r.Host) {
		writeError(w, rid, api.Errorf(403, api.Permission, "the Host header %q is not allowed", r.Host))
		return
	}
	if o := r.Header.Get("Origin"); o != "" && !s.originAllowed(o) {
		writeError(w, rid, api.Errorf(403, api.Permission, "the Origin %q is not allowed", o))
		return
	}
	path := r.URL.Path
	switch {
	case path == "/healthz" && r.Method == http.MethodGet:
		s.healthz(w)
	case path == "/v1/messages" && r.Method == http.MethodPost:
		if name, ok := s.auth(w, r, rid); ok {
			s.messages(w, r, rid, name)
		}
	case path == "/v1/images/generations" && r.Method == http.MethodPost:
		if name, ok := s.auth(w, r, rid); ok {
			s.images(w, r, rid, name)
		}
	case path == "/v1/systemone" && r.Method == http.MethodPost:
		if name, ok := s.auth(w, r, rid); ok {
			s.jev(w, r, rid, name)
		}
	case path == "/v1/models" && r.Method == http.MethodGet:
		if _, ok := s.auth(w, r, rid); ok {
			s.listModels(w)
		}
	case strings.HasPrefix(path, "/v1/models/") && r.Method == http.MethodGet:
		if _, ok := s.auth(w, r, rid); ok {
			s.getModel(w, rid, strings.TrimPrefix(path, "/v1/models/"))
		}
	default:
		writeError(w, rid, api.Errorf(404, api.NotFound, "%s %s is not served by modeltap. Supported endpoints: %s", r.Method, path, strings.Join(Endpoints, ", ")))
	}
}

// auth reads the key from x-api-key or Authorization: Bearer (FR-009.1, FR-009.5).
func (s *Server) auth(w http.ResponseWriter, r *http.Request, rid string) (string, bool) {
	key := r.Header.Get("x-api-key")
	if key == "" {
		if a := r.Header.Get("Authorization"); len(a) > 7 && strings.EqualFold(a[:7], "bearer ") {
			key = strings.TrimSpace(a[7:])
		}
	}
	if key == "" {
		writeError(w, rid, api.Errorf(401, api.Authentication, "no key. Send a modeltap key in the x-api-key header"))
		return "", false
	}
	name, err := s.d.Keys.Check(key)
	if err != nil {
		s.plog.Error("key check failed", "error", err.Error())
		writeError(w, rid, &api.Error{Status: 500, Type: api.APIError, Message: "the key check failed"})
		return "", false
	}
	if name == "" {
		writeError(w, rid, api.Errorf(401, api.Authentication, "invalid key"))
		return "", false
	}
	return name, true
}

func (s *Server) healthz(w http.ResponseWriter) {
	state := "ok"
	if s.draining.Load() {
		state = "stopping"
	}
	writeJSON(w, 200, map[string]string{"status": state, "version": Version})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(b)
}

// writeError writes an Anthropic error body and the retry headers (FR-012.2).
func writeError(w http.ResponseWriter, rid string, e *api.Error) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	if e.NoRetry {
		h.Set("x-should-retry", "false")
	}
	if e.RetryAfter > 0 {
		h.Set("retry-after", fmt.Sprint(e.RetryAfter))
	}
	w.WriteHeader(e.Status)
	w.Write(api.ErrorBody(e, rid))
}

func asAPIError(err error) *api.Error {
	var e *api.Error
	if errors.As(err, &e) {
		return e
	}
	return &api.Error{Status: 500, Type: api.APIError, Message: "internal error"}
}
