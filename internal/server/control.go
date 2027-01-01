package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"sort"
	"sync"
	"time"
)

// Causes of a cancelled request that the client still waits for.
var (
	errKilled  = errors.New("ended by modeltap kill")
	errRevoked = errors.New("the key was revoked")
)

// entry is a queued or running request (FR-023.1).
type entry struct {
	id, key, mode, backend, model string
	start                         time.Time
	running                       bool
	cancel                        context.CancelCauseFunc
}

// registry lists the queued and running requests, so that ps, kill, and revoke reach them.
type registry struct {
	mu      sync.Mutex
	m       map[string]*entry
	revoked map[string]time.Time // key name -> revoke time
}

func newRegistry() *registry {
	return &registry{m: map[string]*entry{}, revoked: map[string]time.Time{}}
}

// add registers a request. It returns false when the key was revoked after the request arrived.
func (g *registry) add(e *entry) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if t, ok := g.revoked[e.key]; ok && !e.start.After(t) {
		return false
	}
	g.m[e.id] = e
	return true
}

func (g *registry) remove(id string) {
	g.mu.Lock()
	delete(g.m, id)
	g.mu.Unlock()
}

func (g *registry) setRunning(id string) {
	g.mu.Lock()
	if e, ok := g.m[id]; ok {
		e.running = true
	}
	g.mu.Unlock()
}

// end cancels the requests that match, with the cause, and returns their IDs.
func (g *registry) end(match func(*entry) bool, cause error) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	ids := []string{}
	for id, e := range g.m {
		if match(e) {
			e.cancel(cause)
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// PSEntry is one row of `modeltap ps` (FR-023.1).
type PSEntry struct {
	ID        string `json:"id"`
	Key       string `json:"key"`
	Mode      string `json:"mode"`
	Backend   string `json:"backend"` // FR-025.4
	Model     string `json:"model"`
	State     string `json:"state"` // "queued" or "running"
	ElapsedMS int64  `json:"elapsed_ms"`
}

func (g *registry) list(now time.Time) []PSEntry {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]PSEntry, 0, len(g.m))
	for _, e := range g.m {
		st := "queued"
		if e.running {
			st = "running"
		}
		out = append(out, PSEntry{ID: e.id, Key: e.key, Mode: e.mode, Backend: e.backend, Model: e.model, State: st, ElapsedMS: now.Sub(e.start).Milliseconds()})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ElapsedMS > out[j].ElapsedMS || (out[i].ElapsedMS == out[j].ElapsedMS && out[i].ID < out[j].ID)
	})
	return out
}

// ControlRequest is one command on the control socket (FR-023.3).
type ControlRequest struct {
	Cmd string `json:"cmd"` // status, ps, kill, revoke, stop
	ID  string `json:"id,omitempty"`
	All bool   `json:"all,omitempty"`
	Key string `json:"key,omitempty"`
}

// Status is the reply to the status command (FR-017.4, FR-022.2, FR-024.2).
type Status struct {
	State         string     `json:"state"` // running or stopping
	Version       string     `json:"version"`
	PID           int        `json:"pid"`
	Listen        string     `json:"listen"`
	Port          string     `json:"port"`
	Active        int        `json:"active"`
	Queued        int        `json:"queued"`
	ClaudeVersion string     `json:"claude_version"`
	Profile       string     `json:"profile"`
	Started       time.Time  `json:"started"`
	Block         *PlanBlock `json:"block,omitempty"`
	// BackendBlocks are the pauses of the codex and agy backends (FR-034.3).
	BackendBlocks map[string]*PlanBlock `json:"backend_blocks,omitempty"`
	// BackendVersions are the CLI versions of the codex and agy backends.
	BackendVersions map[string]string `json:"backend_versions,omitempty"`
}

// ControlReply is the reply on the control socket.
type ControlReply struct {
	Error    string    `json:"error,omitempty"`
	Status   *Status   `json:"status,omitempty"`
	Requests []PSEntry `json:"requests,omitempty"`
	Ended    []string  `json:"ended,omitempty"`
}

// SetClaudeVersion records the Claude Code version for the status command.
func (s *Server) SetClaudeVersion(v string) {
	if v == "" {
		return
	}
	s.vmu.Lock()
	s.claudeVersion = v
	s.vmu.Unlock()
}

// SetBackendVersion records the CLI version of a backend other than claude.
func (s *Server) SetBackendVersion(name, v string) {
	if v == "" {
		return
	}
	s.vmu.Lock()
	if s.versions == nil {
		s.versions = map[string]string{}
	}
	s.versions[name] = v
	s.vmu.Unlock()
}

func (s *Server) backendVersions() map[string]string {
	s.vmu.Lock()
	defer s.vmu.Unlock()
	if len(s.versions) == 0 {
		return nil
	}
	out := map[string]string{}
	for k, v := range s.versions {
		out[k] = v
	}
	return out
}

func (s *Server) claudeVer() string {
	s.vmu.Lock()
	defer s.vmu.Unlock()
	return s.claudeVersion
}

// Control answers one control request.
func (s *Server) Control(req ControlRequest) ControlReply {
	switch req.Cmd {
	case "status":
		st := s.d.Queue.Stats()
		state := "running"
		if s.draining.Load() {
			state = "stopping"
		}
		return ControlReply{Status: &Status{State: state, Version: Version, PID: os.Getpid(), Listen: s.cfg.Listen, Port: s.cfg.Port(),
			Active: st.Active, Queued: st.Waiting, ClaudeVersion: s.claudeVer(), Profile: s.cfg.Profile, Started: s.started, Block: s.PlanBlock(),
			BackendBlocks: s.BackendBlocks(), BackendVersions: s.backendVersions()}}
	case "stop": // FR-047.3
		if s.d.Stop == nil {
			return ControlReply{Error: "this server has no stop command"}
		}
		s.d.Stop()
		return ControlReply{}
	case "ps":
		return ControlReply{Requests: s.reg.list(time.Now())}
	case "kill": // FR-023.2
		switch {
		case req.All:
			return ControlReply{Ended: s.reg.end(func(*entry) bool { return true }, errKilled)}
		case req.ID != "":
			ids := s.reg.end(func(e *entry) bool { return e.id == req.ID }, errKilled)
			if len(ids) == 0 {
				return ControlReply{Error: "no queued or running request has the ID " + req.ID}
			}
			return ControlReply{Ended: ids}
		}
		return ControlReply{Error: "kill needs an ID or all"}
	case "revoke": // FR-009.8
		if req.Key == "" {
			return ControlReply{Error: "revoke needs a key name"}
		}
		s.reg.mu.Lock()
		s.reg.revoked[req.Key] = time.Now()
		s.reg.mu.Unlock()
		return ControlReply{Ended: s.reg.end(func(e *entry) bool { return e.key == req.Key }, errRevoked)}
	}
	return ControlReply{Error: "unknown command " + req.Cmd}
}

// ServeControl answers control requests on the Unix socket ln until ctx ends (FR-023.3).
// Each connection carries one JSON request line and gets one JSON reply line.
func (s *Server) ServeControl(ctx context.Context, ln net.Listener) {
	go func() {
		<-ctx.Done()
		ln.Close()
	}()
	for {
		c, err := ln.Accept()
		if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil { // for example too many open files. Without this socket, revoke and kill do nothing
			s.plog.Error("the control socket could not take a connection", "error", err.Error())
			time.Sleep(200 * time.Millisecond)
			continue
		}
		go func() {
			defer c.Close()
			c.SetDeadline(time.Now().Add(10 * time.Second))
			var req ControlRequest
			line, err := bufio.NewReader(io.LimitReader(c, 64<<10)).ReadBytes('\n')
			if err != nil && len(line) == 0 {
				return
			}
			rep := ControlReply{Error: "the request is not JSON"}
			if json.Unmarshal(line, &req) == nil {
				rep = s.Control(req)
			}
			b, _ := json.Marshal(rep)
			c.Write(append(b, '\n'))
		}()
	}
}

// Call sends one control request to the socket at path and returns the reply.
func Call(path string, req ControlRequest) (ControlReply, error) {
	c, err := net.DialTimeout("unix", path, 2*time.Second)
	if err != nil {
		return ControlReply{}, err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	b, _ := json.Marshal(req)
	if _, err := c.Write(append(b, '\n')); err != nil {
		return ControlReply{}, err
	}
	var rep ControlReply
	line, err := bufio.NewReader(c).ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return ControlReply{}, err
	}
	if err := json.Unmarshal(line, &rep); err != nil {
		return ControlReply{}, err
	}
	return rep, nil
}

// ListenControl opens the control socket with mode 0600. The caller holds the instance lock, so a
// socket file that is left from an earlier process can be removed.
func ListenControl(path string) (net.Listener, error) {
	os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}
