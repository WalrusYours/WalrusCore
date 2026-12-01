package store

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/timurcravtov/walrus/internal/domain"
	"github.com/timurcravtov/walrus/internal/factors"
	"github.com/timurcravtov/walrus/internal/schema"
)

var (
	ErrNotFound    = errors.New("store: not found")
	ErrEmptyFilter = errors.New("store: an empty filter would match every interaction")
)

// InteractionFilter matches interactions on every field that is set.
type InteractionFilter struct {
	User   domain.UserID
	Types  []string
	Target domain.EntityID
	TS     time.Time
}

func (f InteractionFilter) Empty() bool {
	return f.User == "" && len(f.Types) == 0 && f.Target == "" && f.TS.IsZero()
}

func (f InteractionFilter) Matches(x domain.Interaction) bool {
	return (f.User == "" || x.User == f.User) &&
		(len(f.Types) == 0 || slices.Contains(f.Types, x.Type)) &&
		(f.Target == "" || x.Target == f.Target) &&
		(f.TS.IsZero() || x.TS.Equal(f.TS))
}

type Store interface {
	UpsertEntities(ctx context.Context, entities []domain.Entity) error
	Entity(ctx context.Context, typ string, id domain.EntityID) (domain.Entity, error)
	Entities(ctx context.Context, typ string, ids []domain.EntityID) ([]domain.Entity, error)
	ListEntities(ctx context.Context, typ string) ([]domain.Entity, error)
	CountEntities(ctx context.Context) (map[string]int, error)

	UpsertInteractions(ctx context.Context, interactions []domain.Interaction) error
	Interactions(ctx context.Context, types ...string) ([]domain.Interaction, error)
	// UserInteractions returns one user's interactions in the order they arrived.
	UserInteractions(ctx context.Context, user domain.UserID) ([]domain.Interaction, error)
	CountInteractions(ctx context.Context) (map[string]int, error)

	// SaveModel makes m the active trained model called name (the id of an embedding signal) and
	// returns the version it was given: 1 for the first model under that name, then one more each
	// time. The model the caller passed is not changed. A request in flight keeps the model it
	// already read; readers never see a mix of two.
	SaveModel(ctx context.Context, name string, m *factors.Model) (version int, err error)
	// Model returns the active model called name, or ErrNotFound when none has been trained.
	Model(ctx context.Context, name string) (*factors.Model, error)

	// DeleteEntity removes an entity and, in the same write, every interaction a filter in cascade
	// matches. It returns how many interactions went with it, and ErrNotFound when there was neither
	// an entity nor an interaction to remove.
	DeleteEntity(ctx context.Context, typ string, id domain.EntityID, cascade ...InteractionFilter) (int, error)
	// DeleteInteractions removes the interactions the filter matches and returns how many. An empty
	// filter is refused.
	DeleteInteractions(ctx context.Context, f InteractionFilter) (int, error)

	// SaveSchema records a schema version; Schemas returns every recorded one, oldest first.
	SaveSchema(ctx context.Context, v schema.Version) error
	Schemas(ctx context.Context) ([]schema.Version, error)

	// InstanceID is the installation's id: the first one offered is kept, and returned ever after.
	InstanceID(ctx context.Context, offered string) (string, error)

	// Version changes whenever anything is written, a model included, so a reader can tell
	// whether what it computed from the store is still current.
	Version(ctx context.Context) (uint64, error)
}
