package rank

import (
	"math"
	"slices"
	"time"

	"github.com/timurcravtov/walrus/internal/domain"
	"github.com/timurcravtov/walrus/internal/schema"
)

// pairing counts how often items appear in the same group of events: songs in one playlist, products
// in one basket, or whatever one person bought. Only pairs with a seed item are counted.
type pairing struct {
	groups  int                 // how many groups there are
	n       map[int]int         // item -> groups it is in
	co      map[int]map[int]int // seed item -> item -> groups they share
	measure string
	support int // pairs seen together fewer times count as nothing
}

func (s *snapshot) newPairing(spec schema.SignalSpec) *pairing {
	types := strList(spec.Params["of"])
	groupBy := str(spec.Params["group_by"])
	byUser := groupBy == "" || groupBy == "user"
	after := str(spec.Params["order"]) == "after"
	window, _ := dur(spec.Params["window"])

	members := map[string]map[int][]time.Time{}
	for _, it := range s.interactions {
		i, ok := s.index[it.Target]
		if !ok || !contains(types, it.Type) || !s.targets(it.Type) {
			continue
		}
		key := it.Fields[groupBy]
		if byUser {
			key = string(it.User)
			if it.User == s.user && it.User != domain.UserID("") {
				continue // the user's own choices are the seed, not evidence about it
			}
		}
		if key == "" {
			continue
		}
		if members[key] == nil {
			members[key] = map[int][]time.Time{}
		}
		members[key][i] = append(members[key][i], it.TS)
	}

	p := &pairing{groups: len(members), n: map[int]int{}, co: map[int]map[int]int{}, measure: str(spec.Params["measure"]), support: max(1, intParam(spec.Params["min_support"]))}
	for _, group := range members {
		for i, when := range group {
			p.n[i]++
			if !s.inSeed[i] {
				continue
			}
			for j, other := range group {
				if j == i || !together(when, other, after, window) {
					continue
				}
				if p.co[i] == nil {
					p.co[i] = map[int]int{}
				}
				p.co[i][j]++
			}
		}
	}
	return p
}

// together reports whether some event of b goes with some event of a: after it when order matters, and
// within the window when there is one.
func together(a, b []time.Time, after bool, window time.Duration) bool {
	if !after && window <= 0 {
		return true
	}
	return slices.ContainsFunc(a, func(x time.Time) bool {
		return slices.ContainsFunc(b, func(y time.Time) bool {
			gap := y.Sub(x)
			if after && gap <= 0 {
				return false
			}
			return window <= 0 || gap.Abs() <= window
		})
	})
}

// pairingFor returns the pairing of a co_occurrence signal, counting it once per snapshot.
func (s *snapshot) pairingFor(signal string) (*pairing, bool) {
	if p, ok := s.pairings[signal]; ok {
		return p, true
	}
	spec, ok := s.sch.Signals[signal]
	if !ok || spec.Type != "co_occurrence" {
		return nil, false
	}
	p := s.newPairing(spec)
	s.pairings[signal] = p
	return p, true
}

// value is how strongly item c goes with seed item seedItem: lift by default, or the plain count, or
// cosine over the groups.
func (p *pairing) value(seedItem, c int) float64 {
	both := p.co[seedItem][c]
	if both < p.support {
		return 0
	}
	switch p.measure {
	case "count":
		return float64(both)
	case "cosine":
		return float64(both) / math.Sqrt(float64(p.n[seedItem])*float64(p.n[c]))
	}
	return float64(both) * float64(p.groups) / (float64(p.n[seedItem]) * float64(p.n[c]))
}
