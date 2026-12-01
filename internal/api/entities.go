package api

import (
	"errors"
	"net/http"
	"slices"

	"github.com/timurcravtov/walrus/internal/domain"
	"github.com/timurcravtov/walrus/internal/ingest"
	"github.com/timurcravtov/walrus/internal/store"
)

const maxImportBytes = 64 << 20

func (s *Server) routeEntities() {
	s.mux.HandleFunc("POST /v1/entities", s.requireAdmin(s.postEntities))
	s.mux.HandleFunc("GET /v1/entities", s.requireAdmin(s.countEntities))
	s.mux.HandleFunc("GET /v1/entities/{type}/{id}", s.requireAdmin(s.getEntity))
	s.mux.HandleFunc("PUT /v1/entities/{type}/{id}", s.requireAdmin(s.putEntity))
	s.mux.HandleFunc("DELETE /v1/entities/{type}/{id}", s.requireAdmin(s.deleteEntity))
	s.mux.HandleFunc("POST /v1/import", s.requireAdmin(s.importEntities))
	s.mux.HandleFunc("POST /v1/interactions", s.requireAdmin(s.postInteractions))
	s.mux.HandleFunc("GET /v1/interactions", s.requireAdmin(s.countInteractions))
	s.mux.HandleFunc("DELETE /v1/interactions", s.requireAdmin(s.deleteInteractions))
}

// putEntity creates or replaces one entity: 201 when it is new, 200 when it replaced one.
func (s *Server) putEntity(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Attributes map[string]any `json:"attributes"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	typ, id := r.PathValue("type"), r.PathValue("id")
	_, err := s.store.Entity(r.Context(), typ, domain.EntityID(id))
	existed := err == nil
	if err := s.ingest.One(r.Context(), typ, id, body.Attributes); err != nil {
		writeServiceError(w, err)
		return
	}
	e, err := s.store.Entity(r.Context(), typ, domain.EntityID(id))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	status := http.StatusCreated
	if existed {
		status = http.StatusOK
	}
	writeJSON(w, status, entityView(e))
}

// deleteEntity removes an entity with every event on it, and for a user every event by them.
func (s *Server) deleteEntity(w http.ResponseWriter, r *http.Request) {
	typ, id := r.PathValue("type"), domain.EntityID(r.PathValue("id"))
	n, err := s.ingest.DeleteEntity(r.Context(), typ, id)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	s.rec.Forget(typ, id)
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "interactions": n})
}

// deleteInteractions removes the events that match every field given: ?user=&type=&target=&ts=.
func (s *Server) deleteInteractions(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	for name := range q {
		if !slices.Contains([]string{"user", "type", "target", "ts"}, name) {
			writeError(w, http.StatusBadRequest, "validation_error", "unknown parameter "+name+"; use user, type, target and ts")
			return
		}
	}
	n, err := s.ingest.DeleteInteractions(r.Context(), q.Get("user"), q["type"], q.Get("target"), q.Get("ts"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": n})
}

// importEntities reads JSON Lines, one entity per line, for loading a whole catalogue.
func (s *Server) importEntities(w http.ResponseWriter, r *http.Request) {
	res, err := s.ingest.Import(r.Context(), http.MaxBytesReader(w, r.Body, maxImportBytes))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// postEntities answers 200 even when some entities are rejected: the rejected list says which.
func (s *Server) postEntities(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Entities []ingest.Raw `json:"entities"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	res, err := s.ingest.Entities(r.Context(), body.Entities)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) countEntities(w http.ResponseWriter, r *http.Request) {
	counts, err := s.store.CountEntities(r.Context())
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"counts": counts})
}

func (s *Server) getEntity(w http.ResponseWriter, r *http.Request) {
	e, err := s.store.Entity(r.Context(), r.PathValue("type"), domain.EntityID(r.PathValue("id")))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "unknown_entity", "no such entity")
		return
	}
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, entityView(e))
}

func entityView(e domain.Entity) any {
	return struct {
		Entity     string                  `json:"entity"`
		ID         string                  `json:"id"`
		Attributes map[string]domain.Value `json:"attributes"`
	}{e.Type, string(e.ID), e.Attrs}
}

// postInteractions answers 200 even when some events are rejected, like postEntities.
func (s *Server) postInteractions(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Interactions []ingest.RawInteraction `json:"interactions"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	res, err := s.ingest.Interactions(r.Context(), body.Interactions)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) countInteractions(w http.ResponseWriter, r *http.Request) {
	counts, err := s.store.CountInteractions(r.Context())
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"counts": counts})
}
