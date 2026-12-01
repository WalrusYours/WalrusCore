package rank

import (
	"sort"
	"time"

	"github.com/timurcravtov/walrus/internal/schema"
)

// A candidate source proposes items for the request. Sources never read weights.
type sourceFn func(s *snapshot, src schema.CandidateSource, cap int) []int

// sources holds every candidate source the ranker knows, by the name a schema uses.
var sources = map[string]sourceFn{
	"item_neighbors": func(s *snapshot, _ schema.CandidateSource, cap int) []int { return s.neighbours(cap) },
	"co_occurrence":  coListedWithSeed,
	"user_neighbors": func(s *snapshot, _ schema.CandidateSource, cap int) []int { return s.likedByNeighbours(cap) },
	"factors":        func(s *snapshot, src schema.CandidateSource, cap int) []int { return s.factorCandidates(src, cap) },
	"mutuals":        mutualCandidates,
	"related":        relatedCandidates,
	"popular":        func(s *snapshot, _ schema.CandidateSource, cap int) []int { return s.popular(cap) },
	"fresh":          func(s *snapshot, _ schema.CandidateSource, cap int) []int { return s.fresh(cap) },
}

// generate builds the candidate set from the recommender's sources. With no sources declared, every
// item of the type is a candidate.
func (s *snapshot) generate() {
	seen := map[int]bool{}
	add := func(idxs []int) {
		for _, i := range idxs {
			if !seen[i] {
				seen[i] = true
				s.candidates = append(s.candidates, i)
			}
		}
	}

	if len(s.spec.Candidates) == 0 {
		for i := range s.items {
			if s.allowed[i] && len(s.candidates) < maxCandidates {
				s.candidates = append(s.candidates, i)
			}
		}
		return
	}
	for _, src := range s.spec.Candidates {
		fn, ok := sources[src.Source]
		if !ok {
			s.ranker.warnOnce("candidate source", src.Source)
			continue
		}
		cap := src.Cap
		if cap <= 0 {
			cap = defaultCap
		}
		add(fn(s, src, cap))
	}
	s.candidates = s.candidates[:min(len(s.candidates), maxCandidates)]
}

// neighbours are the items most similar to any seed item or anything the user likes, on the schema's own term weights.
func (s *snapshot) neighbours(cap int) []int {
	best := make([]float64, len(s.items))
	for k := range s.refs {
		r := &s.refs[k]
		if r.weight(nil) <= 0 {
			continue // a dislike
		}
		terms := s.termsFor(r.typ)
		weights, all := weightsOf(terms), make([]bool, len(terms))
		for t := range all {
			all[t] = true
		}
		for i := range s.items {
			if !s.inSeed[i] && s.allowed[i] {
				best[i] = max(best[i], weighted(s.compareRef(i, r), weights, all))
			}
		}
	}
	return s.top(best, cap)
}

func coListedWithSeed(s *snapshot, src schema.CandidateSource, cap int) []int {
	p, ok := s.pairingFor(src.Signal)
	if !ok {
		s.ranker.warnOnce("candidate source", src.Source+" without a co_occurrence signal")
		return nil
	}
	best := make([]float64, len(s.items))
	for _, seedItem := range s.seed {
		for c := range p.co[seedItem] {
			best[c] = max(best[c], p.value(seedItem, c))
		}
	}
	return s.top(best, cap)
}

// popular are the items with the most positive interactions.
func (s *snapshot) popular(cap int) []int {
	counts := make([]float64, len(s.items))
	for _, it := range s.interactions {
		if i, ok := s.index[it.Target]; ok && s.targets(it.Type) && s.positive(it.Type) {
			counts[i]++
		}
	}
	return s.top(counts, cap)
}

// fresh are the newest items, by the entity's lifecycle.created attribute. An entity with no
// lifecycle.created has no newest.
func (s *snapshot) fresh(cap int) []int {
	attr := ""
	if lc := s.sch.Entities[s.typ].Lifecycle; lc != nil {
		attr = lc.Created
	}
	var when []time.Time
	idxs := make([]int, 0, len(s.items))
	for i, e := range s.items {
		if t, ok := e.Attrs[attr].AsTime(); ok && !s.inSeed[i] && s.allowed[i] {
			idxs = append(idxs, i)
			when = append(when, t)
		}
	}
	order := make([]int, len(idxs))
	for k := range order {
		order[k] = k
	}
	sort.SliceStable(order, func(a, b int) bool { return when[order[a]].After(when[order[b]]) })
	out := make([]int, 0, min(cap, len(order)))
	for _, k := range order[:min(cap, len(order))] {
		out = append(out, idxs[k])
	}
	return out
}

// top are the items with the highest positive scores, at most cap of them: never a seed item, nor one
// that may not be shown.
func (s *snapshot) top(score []float64, cap int) []int {
	idxs := make([]int, 0, len(score))
	for i, v := range score {
		if v > 0 && !s.inSeed[i] && s.allowed[i] {
			idxs = append(idxs, i)
		}
	}
	sort.SliceStable(idxs, func(a, b int) bool { return score[idxs[a]] > score[idxs[b]] })
	return idxs[:min(len(idxs), cap)]
}
