package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"modeltap/internal/api"
	"modeltap/internal/config"
	"modeltap/internal/reqlog"
)

// jevClient sends the requests to TypeSafe. It follows no redirect, because the key would go along.
var jevClient = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// jevReplyHeaders are the headers of a TypeSafe reply that the client gets.
var jevReplyHeaders = []string{"Content-Type", "Retry-After", "Retry-After-Ms", "X-Typesafe-Request-Id"}

// maxJevReply is the size limit of a TypeSafe reply.
const maxJevReply = 8 << 20

// At most jevParallel Jev requests run, and jevWaiting more wait for a place. The bodies of all of them together have at
// most maxJevHeld bytes.
const (
	jevParallel = 16
	jevWaiting  = 200
	maxJevHeld  = 256 << 20
)

// jev serves POST /v1/systemone (FR-041). It sends the body to TypeSafe unchanged, with the key of the
// owner in place of the modeltap key, and returns the reply unchanged. No CLI runs, so a request takes no
// run slot. It takes a place of its own queue before modeltap reads the body.
func (s *Server) jev(w http.ResponseWriter, r *http.Request, rid, key string) {
	s.active.Add(1) // before the draining check (FR-013.2)
	defer s.active.Done()
	j := &job{rid: rid, key: key, start: time.Now()}
	j.row = &reqlog.Row{ID: rid, Time: j.start, KeyName: key, Mode: "pure", Backend: config.BackendJev, Model: config.BackendJev, ExitCode: -1}
	kc := s.cfg.Key(key)
	j.content = s.cfg.Log.LogContent || kc.LogContent
	var body []byte
	defer func() { s.logJob(j, body) }()
	fail := func(e *api.Error) {
		j.status, j.errType = e.Status, e.Type
		writeError(w, rid, e)
	}
	if s.draining.Load() {
		fail(&api.Error{Status: 529, Type: api.Overloaded, Message: "modeltap is stopping", RetryAfter: queueRetryAfter})
		return
	}
	secret, e := s.cfg.JevKey()
	if e != nil {
		fail(e)
		return
	}
	if ok, ra := s.d.Queue.AllowRate(key, kc.RequestsPerMinute); !ok {
		fail(&api.Error{Status: 429, Type: api.RateLimit, Message: fmt.Sprintf("the key %q passed its limit of %d requests per minute", key, kc.RequestsPerMinute), RetryAfter: ra}) // FR-014.6
		return
	}
	reqCtx, endReq := context.WithCancelCause(r.Context())
	defer endReq(nil)
	if !s.reg.add(&entry{id: rid, key: key, mode: j.row.Mode, backend: config.BackendJev, model: config.BackendJev, start: j.start, cancel: endReq}) {
		fail(api.Errorf(401, api.Authentication, "the key was revoked"))
		return
	}
	defer s.reg.remove(rid)
	// The body comes before the wait for a place. Go sees that a client is gone only after the end of the body, and a
	// request that nobody waits for must not cost money.
	leave, e := s.enter(r.Context())
	if e != nil {
		j.status, j.errType = e.Status, e.Type
		return
	}
	body, e = s.readBody(w, r)
	leave()
	if e != nil {
		fail(e)
		return
	}
	size := int64(len(body))
	defer s.jevHeld.Add(-size)
	if held := s.jevHeld.Add(size); held > maxJevHeld && held > size {
		fail(&api.Error{Status: 429, Type: api.RateLimit, Message: "too many large Jev requests wait at the same time", RetryAfter: queueRetryAfter})
		return
	}
	release, waited, err := s.jevQueue.Acquire(reqCtx, key, kc.MaxParallel)
	j.row.QueueMS = waited.Milliseconds()
	if err != nil {
		if e := s.queueError(reqCtx, err); e != nil {
			fail(e)
		} else {
			j.status, j.errType = 499, "client_closed"
		}
		return
	}
	defer release()
	s.reg.setRunning(rid)
	ctx, cancel := context.WithTimeout(reqCtx, s.cfg.Limits.RunTimeout.Duration)
	defer cancel()
	stopAfter := context.AfterFunc(s.hardStop, cancel)
	defer stopAfter()

	url := strings.TrimRight(s.cfg.JevURL, "/") + "/v1/systemone"
	if r.URL.RawQuery != "" {
		url += "?" + r.URL.RawQuery
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		fail(api.Errorf(400, api.InvalidRequest, "the request could not be sent to TypeSafe"))
		return
	}
	for name, v := range r.Header { // for example TypeSafe-Danger-Zone-Images
		if name == "Content-Type" || name == "Content-Encoding" || strings.HasPrefix(name, "Typesafe-") {
			req.Header[name] = v
		}
	}
	req.Header.Set("Authorization", "Bearer "+secret)
	req.Header.Set("User-Agent", "modeltap/"+Version)
	res, err := jevClient.Do(req)
	var reply []byte
	if err == nil {
		defer res.Body.Close()
		reply, err = io.ReadAll(io.LimitReader(res.Body, maxJevReply+1))
	}
	j.row.RunMS = time.Since(j.start).Milliseconds()
	switch {
	case err != nil:
		if e := endedError(reqCtx); e != nil {
			fail(e) // FR-023.2, FR-009.8
			return
		}
		if r.Context().Err() != nil {
			j.status, j.errType = 499, "client_closed"
			return
		}
		s.plog.Error("the TypeSafe request failed", "id", rid, "error", err.Error())
		if errors.Is(err, context.DeadlineExceeded) {
			fail(&api.Error{Status: 504, Type: api.Timeout, Message: fmt.Sprintf("TypeSafe did not answer in %s", s.cfg.Limits.RunTimeout)})
			return
		}
		fail(&api.Error{Status: 502, Type: api.APIError, Message: "modeltap could not reach TypeSafe"})
		return
	case len(reply) > maxJevReply:
		fail(&api.Error{Status: 502, Type: api.APIError, Message: "the TypeSafe reply is too large"})
		return
	case res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden:
		// The modeltap key was right, so a 401 would send the client to the wrong key.
		fail(&api.Error{Status: 500, Type: api.APIError, NoRetry: true, Message: fmt.Sprintf("TypeSafe refused the key in %s", s.cfg.JevKeyFile)})
		return
	case res.StatusCode >= 300 && res.StatusCode < 400:
		fail(&api.Error{Status: 502, Type: api.APIError, Message: "TypeSafe answered with a redirect. Check jev_url in the modeltap config"})
		return
	}
	var meta struct {
		Model string `json:"model"`
		Usage struct {
			InputTokens  int64 `json:"input_tokens"`
			OutputTokens int64 `json:"output_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(reply, &meta) == nil && meta.Model != "" {
		j.row.Model, j.row.InputTokens, j.row.OutputTokens = meta.Model, meta.Usage.InputTokens, meta.Usage.OutputTokens
	}
	h := w.Header()
	for _, name := range jevReplyHeaders {
		if v := res.Header.Get(name); v != "" {
			h.Set(name, v)
		}
	}
	h.Set("x-modeltap-duration-ms", fmt.Sprint(time.Since(j.start).Milliseconds()))
	j.status, j.row.TTFBMS = res.StatusCode, time.Since(j.start).Milliseconds()
	if res.StatusCode >= 400 {
		j.errType = "typesafe_error"
	}
	if j.content {
		j.reply = string(reply)
	}
	w.WriteHeader(res.StatusCode)
	w.Write(reply)
}
