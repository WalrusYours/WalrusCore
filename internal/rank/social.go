package rank

import (
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/timurcravtov/walrus/internal/domain"
	"github.com/timurcravtov/walrus/internal/schema"
)

// Signals that read the social graph, and the one that looks ahead in time.

// mutuals is, per candidate user, how many people connect the requesting user to them: people the
// requester is connected to who are connected to the candidate.
type mutuals map[int]int

func prepareMutuals(s *snapshot, _ string, spec schema.SignalSpec) any {
	out := mutuals{}
	if s.typ != "user" || s.user == "" || !s.personal {
		return out
	}
	var g *graph
	if rel := str(spec.Params["relation"]); rel != "" {
		g = s.relationGraph(rel)
	} else {
		g = s.newGraph(schema.RelationSpec{Via: str(spec.Params["via"])})
	}
	for friend := range g.out[s.user] {
		for other := range g.out[friend] {
			if i, ok := s.index[domain.EntityID(other)]; ok && other != s.user {
				out[i]++
			}
		}
	}
	return out
}

func mutualConnections(rk *ranking, id string, spec schema.SignalSpec) ([]float64, func(int) string) {
	m, _ := rk.prepared[id].(mutuals)
	raw := make([]float64, len(rk.candidates))
	for c, i := range rk.candidates {
		raw[c] = math.Log1p(float64(m[i]))
	}
	return raw, func(c int) string {
		n := m[rk.candidates[c]]
		if n == 0 {
			return ""
		}
		return rk.say(spec, plural(n, "mutual connection"), map[string]string{"count": fmt.Sprint(n)})
	}
}

// activity is what the requesting user's connections did with each item.
type activity struct {
	sum    map[int]float64
	people map[int]int
}

func prepareRelatedActivity(s *snapshot, _ string, spec schema.SignalSpec) any {
	a := activity{sum: map[int]float64{}, people: map[int]int{}}
	if s.user == "" || !s.personal {
		return a
	}
	near := s.reach(s.user, schema.RelationRef{
		Relation: str(spec.Params["relation"]), Direction: str(spec.Params["direction"]), Hops: intParam(spec.Params["hops"]),
	})
	of := strList(spec.Params["of"])
	type pair struct {
		item int
		user domain.UserID
	}
	seen := map[pair]bool{}
	for _, it := range s.interactions {
		i, ok := s.index[it.Target]
		if !ok || !near[it.User] || !s.targets(it.Type) || !s.counts(it.Type, of) {
			continue
		}
		rule := s.c.Interactions[it.Type]
		w, err := rule.EdgeWeight(it.Value)
		if err != nil || w <= 0 {
			continue
		}
		a.sum[i] += fade(w, it.Type, rule.HalfLife, max(s.now.Sub(it.TS), 0), nil)
		if p := (pair{i, it.User}); !seen[p] {
			seen[p] = true
			a.people[i]++
		}
	}
	return a
}

func relatedActivity(rk *ranking, id string, spec schema.SignalSpec) ([]float64, func(int) string) {
	a, _ := rk.prepared[id].(activity)
	raw := make([]float64, len(rk.candidates))
	for c, i := range rk.candidates {
		raw[c] = math.Log1p(a.sum[i])
	}
	return raw, func(c int) string {
		n := a.people[rk.candidates[c]]
		if n == 0 {
			return ""
		}
		who := "1 person you are connected to"
		if n > 1 {
			who = fmt.Sprintf("%d people you are connected to", n)
		}
		return rk.say(spec, "Liked by "+who, map[string]string{"count": fmt.Sprint(n)})
	}
}

func mutualCandidates(s *snapshot, src schema.CandidateSource, cap int) []int {
	m, _ := s.prepared[src.Signal].(mutuals)
	score := make([]float64, len(s.items))
	for i, n := range m {
		score[i] = float64(n)
	}
	return s.top(score, cap)
}

func relatedCandidates(s *snapshot, src schema.CandidateSource, cap int) []int {
	a, _ := s.prepared[src.Signal].(activity)
	score := make([]float64, len(s.items))
	for i, v := range a.sum {
		score[i] = v
	}
	return s.top(score, cap)
}

// upcoming favours what happens soon: 2^(-time until it / half_life), and 0 once it is past.
func upcoming(rk *ranking, _ string, spec schema.SignalSpec) ([]float64, func(int) string) {
	raw := make([]float64, len(rk.candidates))
	half, ok := dur(spec.Params["half_life"])
	attr := str(spec.Params["on"])
	if !ok || half <= 0 {
		return raw, nil
	}
	until := func(c int) (time.Duration, bool) {
		t, ok := rk.items[rk.candidates[c]].Attrs[attr].AsTime()
		return t.Sub(rk.now), ok && !t.Before(rk.now)
	}
	for c := range rk.candidates {
		if d, ahead := until(c); ahead {
			raw[c] = math.Exp2(-float64(d) / float64(half))
		}
	}
	return raw, func(c int) string {
		d, ahead := until(c)
		if !ahead || slices.Contains(sensitiveAttrs(rk.snapshot), attr) {
			return ""
		}
		return rk.say(spec, "In "+span(d), map[string]string{"in": span(d)})
	}
}

func sensitiveAttrs(s *snapshot) []string {
	var out []string
	for name, a := range s.sch.Entities[s.typ].Attributes {
		if a.Sensitive {
			out = append(out, name)
		}
	}
	return out
}

// span is a length of time in words.
func span(d time.Duration) string {
	switch {
	case d < time.Hour:
		return plural(max(1, int(d/time.Minute)), "minute")
	case d < 48*time.Hour:
		return plural(int(d/time.Hour), "hour")
	}
	return plural(int(d/(24*time.Hour)), "day")
}
