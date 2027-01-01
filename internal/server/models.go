package server

import (
	"net/http"
	"net/url"

	"modeltap/internal/api"
	"modeltap/internal/backend"
	"modeltap/internal/config"
)

// findModel finds the model of a request name, its backend, and the effort level in the name
// (FR-036). A model of a backend without a home folder (FR-025.2) or without a runner in this modeltap is
// not found, so it gets HTTP 404 (FR-006.8).
func (s *Server) findModel(name string) (config.Model, backend.Backend, string, *api.Error) {
	m, effort, e := s.cfg.ResolveModel(name)
	if e != nil {
		return config.Model{}, nil, "", e
	}
	if m.Account != "" && s.d.Account != nil { // FR-040.2
		b, e := s.d.Account(m.Account)
		if e != nil {
			return config.Model{}, nil, "", e
		}
		return m, b, effort, nil
	}
	b, ok := s.backends[m.BackendName()]
	if !ok || m.Account != "" {
		return config.Model{}, nil, "", api.Errorf(404, api.NotFound, "model: %s", name)
	}
	return m, b, effort, nil
}

// models returns the listed models that findModel finds, in config order.
func (s *Server) models() []config.Model {
	var out []config.Model
	for _, m := range s.cfg.ActiveModels() {
		if _, ok := s.backends[m.BackendName()]; ok {
			out = append(out, m)
		}
	}
	return out
}

func modelObject(m config.Model) map[string]any {
	name := m.DisplayName
	if name == "" {
		name = m.ID
	}
	created := m.CreatedAt
	if created == "" {
		created = "1970-01-01T00:00:00Z"
	}
	return map[string]any{"type": "model", "id": m.ID, "display_name": name, "created_at": created}
}

// listModels returns the model list in the Anthropic list format (FR-016.1).
func (s *Server) listModels(w http.ResponseWriter) {
	ms := s.models()
	data := make([]map[string]any, 0, len(ms))
	for _, m := range ms {
		data = append(data, modelObject(m))
	}
	var first, last any
	if len(data) > 0 {
		first, last = data[0]["id"], data[len(data)-1]["id"]
	}
	writeJSON(w, 200, map[string]any{"data": data, "has_more": false, "first_id": first, "last_id": last})
}

// getModel returns one model by ID or alias (FR-016.2, FR-016.3).
func (s *Server) getModel(w http.ResponseWriter, rid, id string) {
	if u, err := url.PathUnescape(id); err == nil {
		id = u
	}
	m, _, _, e := s.findModel(id)
	if e != nil {
		writeError(w, rid, e)
		return
	}
	writeJSON(w, 200, modelObject(m))
}
