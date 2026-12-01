package ingest

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/timurcravtov/walrus/internal/apperr"
	"github.com/timurcravtov/walrus/internal/domain"
	"github.com/timurcravtov/walrus/internal/store"
)

// DeleteEntity removes an entity with every event on it; for a user, every event by them too. It
// returns how many events went. A user known only from events can be deleted as well.
func (s *Service) DeleteEntity(ctx context.Context, typ string, id domain.EntityID) (int, error) {
	c := s.schema.Compiled()
	if c == nil {
		return 0, apperr.New(http.StatusConflict, "schema_missing", "no schema has been pushed yet")
	}
	if _, ok := c.Schema.Entities[typ]; !ok {
		return 0, apperr.New(http.StatusNotFound, "unknown_entity", "%q is not an entity type of the schema", typ)
	}
	var on []string // the interactions that act on this type, so the same id of another type keeps its own
	for name, it := range c.Interactions {
		if it.Target == typ {
			on = append(on, name)
		}
	}
	var cascade []store.InteractionFilter
	if len(on) > 0 {
		cascade = append(cascade, store.InteractionFilter{Types: on, Target: id})
	}
	if typ == "user" {
		cascade = append(cascade, store.InteractionFilter{User: domain.UserID(id)})
	}
	n, err := s.store.DeleteEntity(ctx, typ, id, cascade...)
	if errors.Is(err, store.ErrNotFound) {
		return 0, apperr.New(http.StatusNotFound, "unknown_entity", "no such entity")
	}
	return n, err
}

// DeleteInteractions removes the events matching every value given and returns how many. A user or a
// target is required, so a mistake cannot empty the history.
func (s *Service) DeleteInteractions(ctx context.Context, user string, types []string, target, ts string) (int, error) {
	if user == "" && target == "" {
		return 0, apperr.New(http.StatusBadRequest, "validation_error", "name a user or a target")
	}
	c := s.schema.Compiled()
	if c == nil {
		return 0, apperr.New(http.StatusConflict, "schema_missing", "no schema has been pushed yet")
	}
	for _, t := range types {
		if _, ok := c.Interactions[t]; !ok {
			return 0, apperr.New(http.StatusBadRequest, "validation_error", "unknown interaction type %q", t)
		}
	}
	f := store.InteractionFilter{User: domain.UserID(user), Types: types, Target: domain.EntityID(target)}
	if ts != "" {
		at, err := time.Parse(time.RFC3339, ts)
		if err != nil {
			return 0, apperr.New(http.StatusBadRequest, "validation_error", "ts %q is not an RFC 3339 timestamp", ts)
		}
		f.TS = at
	}
	return s.store.DeleteInteractions(ctx, f)
}
