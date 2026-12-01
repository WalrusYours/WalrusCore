// Package rank is the engine's Ranker. A request is ranked in two layers:
//
//   - A snapshot holds everything that does not depend on weights: the catalogue and interactions
//     read from the store, the seed, the candidates (generated, then filtered by the hard
//     constraints), the similarities between candidates and seed items, and what each signal can
//     work out in advance. Snapshots are cached, keyed by the schema, the store's version and what
//     the request is about (recommender, seed, user, context).
//   - A ranking combines a snapshot with the request's weights into scores, explanations and the
//     final order.
//
// Moving a Tune slider changes only weights, so the next request reuses the snapshot and only
// re-scores. That is the instant re-rank.
package rank

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/timurcravtov/walrus/internal/domain"
	"github.com/timurcravtov/walrus/internal/recommend"
	"github.com/timurcravtov/walrus/internal/schema"
	"github.com/timurcravtov/walrus/internal/store"
)

type Ranker struct {
	store  store.Store
	cache  *snapshotCache
	warned sync.Map
	now    func() time.Time
	builds atomic.Int64 // snapshots built, so tests can see the cache at work
}

var (
	_ recommend.Ranker  = (*Ranker)(nil)
	_ recommend.Facts   = (*Ranker)(nil)
	_ recommend.Checker = (*Ranker)(nil)
	_ recommend.History = (*Ranker)(nil)
)

func New(st store.Store) *Ranker {
	return &Ranker{store: st, cache: newSnapshotCache(512, 2*time.Minute), now: time.Now}
}

// Rank ranks each entity type the recommender returns on its own, since types have their own attributes
// and candidates, and then mixes them.
func (r *Ranker) Rank(ctx context.Context, in recommend.RankInput) (recommend.RankOutput, error) {
	if in.Compiled == nil {
		return recommend.RankOutput{}, errors.New("rank: no schema")
	}
	types := rankedTypes(in)
	if len(types) == 0 {
		return recommend.RankOutput{}, errNoType
	}
	lists := make([][]domain.ScoredItem, len(types))
	total := 0
	for t, typ := range types {
		snap, err := r.snapshotFor(ctx, in, typ)
		if err != nil {
			return recommend.RankOutput{}, err
		}
		rk := newRanking(snap, in)
		for _, c := range rk.applyRules(rk.score()) {
			lists[t] = append(lists[t], c.item)
		}
		total += len(lists[t])
	}
	return recommend.RankOutput{Items: mix(in, types, lists), Candidates: total}, nil
}

// mix makes one list of several types: by their shares when the recommender declares them (a knob may
// move a share), else by score, which is comparable because every signal is normalised.
func mix(in recommend.RankInput, types []string, lists [][]domain.ScoredItem) []domain.ScoredItem {
	if len(lists) == 1 {
		return lists[0]
	}
	var out []domain.ScoredItem
	if m := in.Spec.Mix; m == nil || m.By != "entity" {
		for _, l := range lists {
			out = append(out, l...)
		}
		sort.SliceStable(out, func(a, b int) bool { return out[a].Score > out[b].Score })
		return out
	}
	share := make([]float64, len(types))
	for t, typ := range types {
		share[t] = in.Spec.Mix.Shares[typ]
		if v, ok := in.Meta["recommenders."+in.Recommender+".mix."+typ]; ok {
			share[t] = max(v, 0)
		}
	}
	next := make([]int, len(types))
	for {
		pick, most := -1, math.Inf(-1)
		for t := range types {
			if next[t] < len(lists[t]) {
				if behind := share[t]*float64(len(out)+1) - float64(next[t]); behind > most {
					pick, most = t, behind
				}
			}
		}
		if pick < 0 {
			return out
		}
		out = append(out, lists[pick][next[pick]])
		next[pick]++
	}
}

// Eligible reports which items the request may still show: the viewers may see them, they are live, and
// they pass the constraints. It is how a later page drops what changed since the first.
func (r *Ranker) Eligible(ctx context.Context, in recommend.RankInput) (func(typ string, id domain.EntityID) bool, error) {
	snaps := map[string]*snapshot{}
	for _, typ := range rankedTypes(in) {
		s, err := r.snapshotFor(ctx, in, typ)
		if err != nil {
			return nil, err
		}
		snaps[typ] = s
	}
	return func(typ string, id domain.EntityID) bool {
		s, ok := snaps[typ]
		if !ok {
			return false
		}
		i, ok := s.index[id]
		return ok && s.allowed[i]
	}, nil
}

// UserAttrs are the requesting user's own attributes; nil for a user the store has never seen.
func (r *Ranker) UserAttrs(ctx context.Context, user domain.UserID) (map[string]domain.Value, error) {
	u, err := r.store.Entity(ctx, "user", domain.EntityID(user))
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	return u.Attrs, err
}

// Items are stored items of the given types, by id, for what expressions say about the seed.
func (r *Ranker) Items(ctx context.Context, types []string, ids []domain.EntityID) ([]domain.Entity, error) {
	var out []domain.Entity
	for _, typ := range types {
		got, err := r.store.Entities(ctx, typ, ids)
		if err != nil {
			return nil, err
		}
		out = append(out, got...)
	}
	return out, nil
}

// ProfileSize is how many distinct items the user reacted to positively, for `profile.size`.
func (r *Ranker) ProfileSize(ctx context.Context, c *schema.Compiled, user domain.UserID) (int, error) {
	history, err := r.store.UserInteractions(ctx, user)
	if err != nil {
		return 0, err
	}
	liked := map[domain.EntityID]bool{}
	for _, it := range history {
		if spec, ok := c.Schema.Interactions[it.Type]; ok && spec.Positive() {
			liked[it.Target] = true
		}
	}
	return len(liked), nil
}

// noteOnce logs something worth an operator's attention once per process and key: a state the engine
// handles by itself, such as a signal with no trained model yet.
func (r *Ranker) noteOnce(key, msg string, args ...any) {
	if _, seen := r.warned.LoadOrStore("note/"+key, true); !seen {
		slog.Warn(msg, args...)
	}
}

// warnOnce reports a schema feature the ranker does not support yet, once per feature.
func (r *Ranker) warnOnce(kind, name string) {
	if _, seen := r.warned.LoadOrStore(kind+"/"+name, true); !seen {
		slog.Warn("rank: not supported yet, skipped", "kind", kind, "name", name)
	}
}
