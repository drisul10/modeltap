package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"modeltap/internal/api"
	"modeltap/internal/backend"
	"modeltap/internal/prompt"
	"modeltap/internal/reqlog"
)

// imageSystem is the system prompt of an image run (FR-038.4).
const imageSystem = "You make images. Make exactly one image that matches the description of the user, with your image generator. " +
	"Do not ask questions. When the image exists, reply with one short sentence."

// images serves POST /v1/images/generations in the OpenAI Images format (FR-038).
func (s *Server) images(w http.ResponseWriter, r *http.Request, rid, key string) {
	s.active.Add(1) // before the draining check (FR-013.2)
	defer s.active.Done()
	j := &job{rid: rid, key: key, start: time.Now()}
	j.row = &reqlog.Row{ID: rid, Time: j.start, KeyName: key, Mode: "image", MessageCount: 1, ExitCode: -1}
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
	var e *api.Error
	if j.leave, e = s.enter(r.Context()); e != nil {
		j.status, j.errType = e.Status, e.Type
		return
	}
	defer j.leave()
	if body, e = s.readBody(w, r); e != nil {
		fail(e)
		return
	}
	req, e := api.ParseImageRequest(body)
	if e != nil {
		fail(e)
		return
	}
	j.row.Model = req.Model
	m, be, effort, e := s.findModel(req.Model)
	if e != nil {
		fail(e)
		return
	}
	j.model, j.be = m, be
	j.row.Model, j.row.Backend = m.ID, be.Name()
	if im, ok := be.(backend.ImageMaker); !ok || !im.MakesImages() { // FR-038.5
		fail(api.Errorf(400, api.InvalidRequest, "model: %s makes no images. The providers with image output are: %s", req.Model, or(strings.Join(s.imageProviders(), ", "), "none in this modeltap")))
		return
	}
	if len(req.Ignored) > 0 {
		w.Header().Set("x-modeltap-ignored", api.IgnoredHeader(req.Ignored))
	}
	text := req.Prompt
	if req.Size != "" {
		text += "\n\nImage size: " + req.Size + ". Use the nearest shape that you can make."
	}
	input, err := be.Encode(r.Context(), []prompt.Block{{"type": "text", "text": text}})
	if err != nil {
		fail(asAPIError(err))
		return
	}
	j.spec = backend.Request{ID: rid, Model: m.ClaudeModel, Effort: effort, System: imageSystem, Input: input, Image: true,
		Timeout: s.cfg.Limits.RunTimeout.Duration, Idle: s.cfg.Limits.IdleTimeout.Duration}
	s.withSlot(w, r, j, kc, fail, func(ctx context.Context) { s.imageReply(ctx, w, j, fail) })
}

// imageReply runs the job and writes the image (FR-038.2).
func (s *Server) imageReply(ctx context.Context, w http.ResponseWriter, j *job, fail func(*api.Error)) {
	if e := s.backendRefusal(j.be.Name()); e != nil { // a pause can start while the request waits
		fail(e)
		return
	}
	last := j.be.Run(ctx, &j.spec, nil)
	o := &outcome{last: last, usage: last.Usage, cost: last.CostUSD, version: last.Version, duration: last.Duration, denied: last.Denied}
	if o.version != "" {
		s.SetBackendVersion(j.be.Name(), o.version)
	}
	j.row.ExitCode = last.ExitCode
	s.logOutcome(j, o)
	e := s.failure(ctx, j, o)
	s.note(j.be.Name(), last.RateLimit, e != nil && last.PlanLimit, time.Now())
	switch {
	case e != nil && e.Status == 499:
		j.status, j.errType = 499, e.Type
		return
	case e != nil:
		fail(e)
		return
	case last.Image == nil: // FR-038.6
		msg := "the run made no image"
		if t := strings.TrimSpace(last.FinalText); t != "" {
			msg += ". The model replied: " + t
		}
		fail(&api.Error{Status: 500, Type: api.APIError, Message: msg})
		return
	}
	u := o.usage
	in := u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens
	b, _ := json.Marshal(map[string]any{
		"created":       time.Now().Unix(),
		"data":          []map[string]any{{"b64_json": base64.StdEncoding.EncodeToString(last.Image.Data)}},
		"output_format": strings.TrimPrefix(last.Image.MediaType, "image/"),
		"usage":         map[string]any{"input_tokens": in, "output_tokens": u.OutputTokens, "total_tokens": in + u.OutputTokens},
	})
	replyHeaders(w.Header(), j, o)
	w.WriteHeader(200)
	w.Write(b)
	j.status = 200
	j.row.ImageCount = 1
	j.row.TTFBMS = time.Since(j.start).Milliseconds()
}

// imageProviders lists the providers of this modeltap that make images.
func (s *Server) imageProviders() []string {
	var out []string
	for name, b := range s.backends {
		if im, ok := b.(backend.ImageMaker); ok && im.MakesImages() {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
