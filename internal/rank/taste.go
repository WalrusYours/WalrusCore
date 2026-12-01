package rank

import (
	"context"
	"errors"
	"math"
	"slices"
	"sort"
	"time"

	"github.com/timurcravtov/walrus/internal/domain"
	"github.com/timurcravtov/walrus/internal/store"
)

// maxDislikes is how many disliked items taste compares with, newest first.
const maxDislikes = 25

// tasteAction is one thing the requesting user did, with how strongly it counts before it fades. A
// dislike has a negative weight.
type tasteAction struct {
	item     itemKey
	typ      string // the interaction type
	weight   float64
	halfLife time.Duration
	at       time.Time
	age      time.Duration
}

// faded is the action's weight now. meta holds the request's resolved meta-parameters (the half-life
// and weight scales a knob can move); nil means the schema's own numbers.
func (a tasteAction) faded(meta map[string]float64) float64 {
	return fade(a.weight, a.typ, a.halfLife, a.age, meta)
}

func fade(weight float64, typ string, halfLife, age time.Duration, meta map[string]float64) float64 {
	weight *= metaScale(meta, "interactions."+typ+".weight_scale")
	if halfLife > 0 {
		half := float64(halfLife) * metaScale(meta, "interactions.half_life_scale") * metaScale(meta, "interactions."+typ+".half_life_scale")
		weight *= math.Exp2(-float64(age) / half)
	}
	return weight
}

// ref is an item that similarity compares candidates with: a seed item, or something the user liked
// or disliked.
type ref struct {
	typ     string
	ent     domain.Entity
	pos     int           // position in items, for the ranked type
	actions []tasteAction // what the user did with it; none for an item the request named
}

// weight is how much the ref counts: 1 for an item the request named, the faded sum of what the user
// did otherwise, negative for a dislike.
func (r *ref) weight(meta map[string]float64) float64 {
	if r.actions == nil {
		return 1
	}
	sum := 0.0
	for _, a := range r.actions {
		sum += a.faded(meta)
	}
	return sum
}

// tasteRefs turns the user's history into refs: what they like of the ranked type, newest first, which
// is also the seed; then what they dislike; then what they like of other types a signal learns from.
func (s *snapshot) tasteRefs(ctx context.Context) error {
	byItem := map[itemKey][]tasteAction{}
	var order []itemKey
	for _, a := range s.taste {
		if _, seen := byItem[a.item]; !seen {
			order = append(order, a.item)
		}
		byItem[a.item] = append(byItem[a.item], a)
	}
	latest := func(k itemKey) (t time.Time) {
		for _, a := range byItem[k] {
			if a.at.After(t) {
				t = a.at
			}
		}
		return t
	}
	slices.Reverse(order) // among events of the same moment, the one that arrived last is newer
	sort.SliceStable(order, func(a, b int) bool { return latest(order[a]).After(latest(order[b])) })

	var dislikes, foreign []ref
	from := s.learnsFrom()
	for _, k := range order {
		r := ref{typ: k.typ, actions: byItem[k], pos: -1}
		net := r.weight(nil)
		if k.typ != s.typ {
			if net == 0 || len(foreign) >= maxSeedMembers || !slices.Contains(from, k.typ) {
				continue
			}
			ent, err := s.ranker.store.Entity(ctx, k.typ, k.id)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if r.ent = ent; s.mayView(k.typ, ent) {
				foreign = append(foreign, r)
			}
			continue
		}
		i, ok := s.index[k.id]
		if !ok || !s.mayView(s.typ, s.items[i]) {
			continue
		}
		r.ent, r.pos = s.items[i], i
		switch {
		case net > 0 && len(s.seed) < maxSeedMembers:
			s.seed, s.inSeed[i] = append(s.seed, i), true
			s.refs = append(s.refs, r)
		case net < 0 && len(dislikes) < maxDislikes:
			dislikes = append(dislikes, r)
		}
	}
	s.refs = append(s.refs, dislikes...)
	s.refs = append(s.refs, foreign...)
	return nil
}

// foreignSeeds adds seed items of other types, which cross terms can compare with.
func (s *snapshot) foreignSeeds(ctx context.Context, ids []domain.EntityID) error {
	for _, id := range ids {
		for _, typ := range s.learnsFrom() {
			ent, err := s.ranker.store.Entity(ctx, typ, id)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if s.mayView(typ, ent) {
				s.refs = append(s.refs, ref{typ: typ, ent: ent, pos: -1})
			}
			break
		}
	}
	return nil
}

// learnsFrom is the other entity types that item similarity may learn from in this request, and fills
// the terms that compare them.
func (s *snapshot) learnsFrom() []string {
	if s.crossTerms == nil {
		s.crossTerms = map[string][]term{}
		if s.crossConsent() {
			for _, id := range s.signalIDs() {
				sg := s.sch.Signals[id]
				if sg.Type != "item_neighbors" {
					continue
				}
				for _, typ := range sg.From {
					if typ != s.typ {
						if terms := s.crossTermsWith(typ); len(terms) > 0 {
							s.crossTerms[typ] = terms
						}
					}
				}
			}
		}
	}
	return sortedNames(s.crossTerms)
}

// crossConsent reports whether the user lets one type's history shape another type's list, where the
// schema asks for that.
func (s *snapshot) crossConsent() bool {
	p := s.sch.Privacy
	if p == nil || p.CrossTypeConsent == nil || !slices.Contains(p.CrossTypeConsent.RequiredFor, "from") {
		return true
	}
	agreed, ok := s.env["$user."+p.CrossTypeConsent.Attribute].AsBool()
	return ok && agreed
}

// historyTypes is whose history a people comparison uses: what `similarity.user` says, else what the
// signal says, else the ranked type. Without consent only the ranked type is left.
func (s *snapshot) historyTypes(simFrom, signalFrom []string) []string {
	from := simFrom
	if len(from) == 0 {
		from = signalFrom
	}
	if len(from) == 0 || !s.crossConsent() {
		return []string{s.typ}
	}
	return from
}
