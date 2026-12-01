// Package api is the HTTP layer: routing, authentication and JSON. Handlers stay thin and
// call the services.
package api

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/timurcravtov/walrus/internal/ingest"
	"github.com/timurcravtov/walrus/internal/learn"
	"github.com/timurcravtov/walrus/internal/recommend"
	"github.com/timurcravtov/walrus/internal/schema"
	"github.com/timurcravtov/walrus/internal/store"
)

const sessionCookie = "walrus_session"

type Config struct {
	AdminKey     string
	InstanceID   string
	InstanceName string
	Version      string
	// MaxSchemaBytes caps a pushed schema. Zero means 1 MiB.
	MaxSchemaBytes int64
	// FailDelay slows a wrong sign-in attempt. Zero means 250 ms; negative disables it.
	FailDelay  time.Duration
	SessionTTL time.Duration
}

type Server struct {
	cfg      Config
	schema   *schema.Service
	rec      *recommend.Service
	ingest   *ingest.Service
	store    store.Store
	trainer  *learn.Runner
	checker  SchemaChecker
	sessions *sessions
	mux      *http.ServeMux
}

// Deps are the parts the server is built from. The command chooses them; the HTTP layer does not.
type Deps struct {
	Schema *schema.Service
	Store  store.Store
	Ranker recommend.Ranker
	// Profiles supplies users' saved knob values. Optional.
	Profiles recommend.Profiles
	// Trainer runs model training in the background. Optional: without one the server makes its own,
	// which only the API starts; pass one to share it with a schedule.
	Trainer *learn.Runner
}

// SchemaChecker reports what a valid schema asks for that the engine does not do yet. A Ranker that
// implements it has its findings added to schema push answers as warnings.
type SchemaChecker interface {
	Unsupported(sch *schema.Schema) []schema.Issue
}

func New(cfg Config, d Deps) http.Handler {
	if d.Schema == nil || d.Store == nil || d.Ranker == nil {
		panic("api.New needs a schema service, a store and a ranker")
	}
	if cfg.MaxSchemaBytes == 0 {
		cfg.MaxSchemaBytes = 1 << 20
	}
	if cfg.FailDelay == 0 {
		cfg.FailDelay = 250 * time.Millisecond
	}
	if cfg.SessionTTL == 0 {
		cfg.SessionTTL = 8 * time.Hour
	}
	rec := recommend.NewService(d.Schema, d.Ranker)
	if d.Profiles != nil {
		rec.WithProfiles(d.Profiles)
	}
	if h, ok := d.Ranker.(recommend.History); ok {
		rec.WithHistory(h)
	}
	checker, _ := d.Ranker.(SchemaChecker)
	trainer := d.Trainer
	if trainer == nil {
		trainer = learn.NewRunner(d.Store, d.Schema.Compiled)
	}
	s := &Server{
		cfg: cfg, schema: d.Schema, rec: rec, ingest: ingest.NewService(d.Schema, d.Store), store: d.Store,
		trainer: trainer, checker: checker, sessions: newSessions(cfg.SessionTTL), mux: http.NewServeMux(),
	}

	s.mux.HandleFunc("GET /health", s.health)
	s.mux.HandleFunc("GET /v1/health", s.health)

	s.mux.HandleFunc("POST /v1/admin/session", s.login)
	s.mux.HandleFunc("GET /v1/admin/session", s.requireAdmin(s.sessionStatus))
	s.mux.HandleFunc("DELETE /v1/admin/session", s.logout)

	s.mux.HandleFunc("PUT /v1/schema", s.requireAdmin(s.putSchema))
	s.mux.HandleFunc("GET /v1/schema", s.requireAdmin(s.getSchema))
	s.mux.HandleFunc("GET /v1/schema/history", s.requireAdmin(s.schemaHistory))

	s.routeEntities()
	s.routeKnobs()
	s.routeRecommend()
	s.routeModels()
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	s.mux.ServeHTTP(rec, r)
	slog.Info("request", "method", r.Method, "path", r.URL.Path, "status", rec.status, "ms", time.Since(start).Milliseconds())
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// ---- helpers ----

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}

func equalKeys(a, b string) bool {
	ha, hb := sha256.Sum256([]byte(a)), sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1
}

func (s *Server) isAdmin(r *http.Request) bool {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		return equalKeys(strings.TrimPrefix(h, "Bearer "), s.cfg.AdminKey)
	}
	if c, err := r.Cookie(sessionCookie); err == nil {
		return s.sessions.valid(c.Value)
	}
	return false
}

func (s *Server) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.isAdmin(r) {
			writeError(w, http.StatusUnauthorized, "unauthorized", "sign in or send Authorization: Bearer <admin key>")
			return
		}
		next(w, r)
	}
}

func isSecure(r *http.Request) bool {
	return r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"
}

// ---- handlers ----

func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{
		"status":        "ok",
		"version":       s.cfg.Version,
		"instance_id":   s.cfg.InstanceID,
		"instance_name": s.cfg.InstanceName,
	})
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Key string `json:"key"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", `send {"key": "<admin key>"}`)
		return
	}
	if !equalKeys(body.Key, s.cfg.AdminKey) {
		if s.cfg.FailDelay > 0 {
			time.Sleep(s.cfg.FailDelay)
		}
		writeError(w, http.StatusUnauthorized, "unauthorized", "wrong key")
		return
	}
	token, expires := s.sessions.create()
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: token, Path: "/", Expires: expires,
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: isSecure(r),
	})
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) sessionStatus(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		s.sessions.delete(c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	w.WriteHeader(http.StatusNoContent)
}

func queryBool(r *http.Request, name string) bool {
	switch strings.ToLower(r.URL.Query().Get(name)) {
	case "1", "true", "yes":
		return true
	}
	return false
}

func (s *Server) putSchema(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.cfg.MaxSchemaBytes))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, http.StatusRequestEntityTooLarge, "too_large", "schema exceeds the size limit")
			return
		}
		writeError(w, http.StatusBadRequest, "bad_request", "could not read the request body")
		return
	}
	res := s.schema.Load(body, schema.LoadOptions{
		DryRun:          queryBool(r, "dry_run"),
		ConfirmBreaking: queryBool(r, "confirm_breaking"),
		Author:          "admin",
	})
	if res.OK && s.checker != nil {
		if sch, err := schema.Parse(body); err == nil {
			res.Warnings = s.checker.Unsupported(sch)
		}
	}
	status := http.StatusOK
	switch {
	case res.Unsaved:
		status = http.StatusServiceUnavailable
	case res.NeedsConfirm:
		status = http.StatusConflict
	case !res.OK:
		status = http.StatusBadRequest
	}
	writeJSON(w, status, res)
}

func (s *Server) getSchema(w http.ResponseWriter, _ *http.Request) {
	v, ok := s.schema.Current()
	if !ok {
		writeError(w, http.StatusNotFound, "no_schema", "no schema has been pushed yet")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"yaml": v.YAML, "version": v.Version, "hash": v.Hash})
}

func (s *Server) schemaHistory(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.schema.History())
}
