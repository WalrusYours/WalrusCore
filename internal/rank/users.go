package rank

import (
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/timurcravtov/walrus/internal/domain"
	"github.com/timurcravtov/walrus/internal/schema"
)

// User-to-user similarity is separate from item-to-item similarity. The item side compares what
// items are (their attributes) or how they are used together (co-occurrence). This side compares
// people by what they interacted with: two users are alike when they like the same things, so what
// one likes is a suggestion for the other.

const (
	defaultUserK         = 50
	defaultUserMinShared = 1
)

// vector is one user's taste: each liked item with how strongly. Items of the ranked type are numbered
// by their position in the catalogue, items of other types after them.
type vector map[int]float64

// userSettings are the schema's `similarity.user` settings.
type userSettings struct {
	k         int
	minShared int
	of, from  []string
	damp      bool
	jaccard   bool
}

func (s *snapshot) userSettings() userSettings {
	u := userSettings{k: defaultUserK, minShared: defaultUserMinShared}
	for _, t := range s.sch.Similarity["user"] {
		if t.Via != "interactions" {
			continue
		}
		u.of, u.from, u.damp, u.jaccard = t.Of, t.From, t.DampPopular, t.Metric == schema.MetricJaccard
		if t.K > 0 {
			u.k = t.K
		}
		if t.MinShared > 0 {
			u.minShared = t.MinShared
		}
		break
	}
	return u
}

type holding struct {
	user   domain.UserID
	weight float64
}

// userData is every user's taste vector over some interactions and entity types, and who holds each
// item. None of it depends on weights.
type userData struct {
	profiles map[domain.UserID]vector
	norms    map[domain.UserID]float64
	holders  map[int][]holding
	damp     map[int]float64 // what an item's weight is divided by; nil for no damping
}

// userProfiles is the taste of everyone in the ranked type, by the schema's similarity.user settings.
func (s *snapshot) userProfiles() *userData {
	u := s.userSettings()
	return s.profilesOf(u.of, []string{s.typ}, u.damp)
}

// profilesOf builds userData once per snapshot and setting. Each interaction counts with its schema
// weight times its transformed value, fading with its half-life. of lists the interactions that count
// (any positive one when empty), from the entity types.
func (s *snapshot) profilesOf(of, from []string, damp bool) *userData {
	key := strings.Join(of, ",") + "|" + strings.Join(from, ",")
	if damp {
		key += "|damp"
	}
	if d, ok := s.users[key]; ok {
		return d
	}
	d := &userData{profiles: map[domain.UserID]vector{}, norms: map[domain.UserID]float64{}, holders: map[int][]holding{}}
	for _, it := range s.interactions {
		rule, known := s.c.Interactions[it.Type]
		if !known || !slices.Contains(from, rule.Target) || !s.counts(it.Type, of) {
			continue
		}
		i, ok := s.number(itemKey{rule.Target, it.Target})
		if !ok {
			continue
		}
		w, err := rule.EdgeWeight(it.Value)
		if err != nil || w <= 0 {
			continue
		}
		w = fade(w, it.Type, rule.HalfLife, max(s.now.Sub(it.TS), 0), nil)
		if d.profiles[it.User] == nil {
			d.profiles[it.User] = vector{}
		}
		d.profiles[it.User][i] += w
	}
	if damp {
		n := map[int]int{}
		for _, v := range d.profiles {
			for i := range v {
				n[i]++
			}
		}
		d.damp = make(map[int]float64, len(n))
		for i, c := range n {
			d.damp[i] = math.Log(2 + float64(c))
		}
	}
	for user, v := range d.profiles {
		for i := range v {
			if d.damp != nil {
				v[i] /= d.damp[i]
			}
			d.holders[i] = append(d.holders[i], holding{user, v[i]})
		}
		d.norms[user] = norm(v)
	}
	s.users[key] = d
	return d
}

// number is an item's position in taste vectors; false for an item of the ranked type that is not in
// the catalogue.
func (s *snapshot) number(k itemKey) (int, bool) {
	if k.typ == s.typ {
		i, ok := s.index[k.id]
		return i, ok
	}
	i, ok := s.universe[k]
	if !ok {
		i = len(s.items) + len(s.universe)
		s.universe[k] = i
	}
	return i, true
}

// counts reports whether an interaction type feeds user similarity: the types the schema lists, or
// any positive one when it lists none.
func (s *snapshot) counts(interaction string, of []string) bool {
	if len(of) > 0 {
		return contains(of, interaction)
	}
	return s.positive(interaction)
}

type neighbour struct {
	user domain.UserID
	sim  float64
	vec  vector // what they like of the ranked type
}

type userModel struct {
	neighbours []neighbour
	holders    map[int]int // item -> how many neighbours have it, for the reason shown
	totalSim   float64
}

// peopleSpec is how one signal (or the candidate source) compares people.
type peopleSpec struct {
	userSettings
	signal string
	liked  []string // the interactions that make a neighbour's item a suggestion
}

func (s *snapshot) peopleSpec(id string, spec schema.SignalSpec) peopleSpec {
	p := peopleSpec{userSettings: s.userSettings(), signal: id}
	p.liked = strList(spec.Params["of"])
	if len(p.liked) == 0 {
		p.liked = p.of
	}
	p.from = s.historyTypes(p.from, spec.From)
	return p
}

// prepare builds what neighboursFor reads, so that scoring only reads.
func (s *snapshot) preparePeople(p peopleSpec) {
	s.profilesOf(p.of, p.from, p.damp)
	s.profilesOf(p.liked, []string{s.typ}, p.damp)
	for _, a := range s.taste {
		s.number(a.item)
	}
}

// ownVector is the requesting user's taste with the request's half-life and weight scales.
func (s *snapshot) ownVector(p peopleSpec, d *userData, meta map[string]float64) vector {
	v := vector{}
	for _, a := range s.taste {
		if !slices.Contains(p.from, a.item.typ) || !s.counts(a.typ, p.of) {
			continue
		}
		i, ok := s.index[a.item.id]
		if a.item.typ != s.typ {
			i, ok = s.universe[a.item]
		}
		w := a.faded(meta) * fromScale(meta, p.signal, a.item.typ)
		if !ok || w <= 0 {
			continue
		}
		if d.damp != nil && d.damp[i] > 0 {
			w /= d.damp[i]
		}
		v[i] += w
	}
	return v
}

// fromScale is how much a knob lets one entity type's history count in a signal.
func fromScale(meta map[string]float64, signal, typ string) float64 {
	if v, ok := meta["signals."+signal+".from."+typ]; ok {
		return max(v, 0)
	}
	return 1
}

// neighboursFor finds the users most like the query. For a user seed that is the user's own taste;
// otherwise the seed items, plus the requesting user's taste scaled by blend. The requester is never
// their own neighbour.
func (s *snapshot) neighboursFor(p peopleSpec, blend float64, meta map[string]float64) *userModel {
	d, likes := s.profilesOf(p.of, p.from, p.damp), s.profilesOf(p.liked, []string{s.typ}, p.damp)
	var q vector
	if s.spec.EffectiveSeed() == schema.SeedUser {
		q = s.ownVector(p, d, meta)
	} else {
		q = vector{}
		for _, seedItem := range s.seed {
			q[seedItem] = 1
		}
		if blend > 0 {
			own, top := s.ownVector(p, d, meta), 0.0
			for _, w := range own {
				top = max(top, w)
			}
			for i, w := range own {
				q[i] += blend * w / top
			}
		}
	}

	dot, shared := map[domain.UserID]float64{}, map[domain.UserID]int{}
	for i, w := range q {
		for _, h := range d.holders[i] {
			dot[h.user] += w * h.weight
			shared[h.user]++
		}
	}
	var found []neighbour
	qNorm := norm(q)
	for user, x := range dot {
		if user == s.user || shared[user] < p.minShared || x <= 0 {
			continue
		}
		sim := x / (qNorm * d.norms[user])
		if p.jaccard {
			sim = float64(shared[user]) / float64(len(q)+len(d.profiles[user])-shared[user])
		}
		found = append(found, neighbour{user: user, sim: sim, vec: likes.profiles[user]})
	}
	sort.Slice(found, func(a, b int) bool {
		if found[a].sim != found[b].sim {
			return found[a].sim > found[b].sim
		}
		return found[a].user < found[b].user
	})
	found = found[:min(len(found), p.k)]

	m := &userModel{neighbours: found, holders: map[int]int{}}
	for _, n := range found {
		m.totalSim += n.sim
		for i := range n.vec {
			m.holders[i]++
		}
	}
	return m
}

// likedByNeighbours are the items the most similar users have, strongest first. It uses the blend
// the schema declares, not the knob, so candidates stay independent of weights.
func (s *snapshot) likedByNeighbours(cap int) []int {
	blend := 0.0
	if s.spec.BlendUser != nil {
		blend = *s.spec.BlendUser
	}
	p := s.peopleSpec("", schema.SignalSpec{})
	for _, id := range s.signalIDs() {
		if spec := s.sch.Signals[id]; spec.Type == "user_neighbors" {
			p = s.peopleSpec(id, spec)
			break
		}
	}
	s.preparePeople(p)
	m := s.neighboursFor(p, blend, nil)
	score := make([]float64, len(s.items))
	for _, n := range m.neighbours {
		for i, w := range n.vec {
			score[i] += n.sim * w
		}
	}
	return s.top(score, cap)
}

// blendUser is how much of the requesting user's own taste joins the seed in this request.
func (rk *ranking) blendUser() float64 {
	if v, ok := rk.in.Meta["recommenders."+rk.recommender+".blend_user"]; ok {
		return max(0, v)
	}
	if rk.spec.BlendUser != nil {
		return max(0, *rk.spec.BlendUser)
	}
	return 0
}

func norm(v vector) float64 {
	sum := 0.0
	for _, w := range v {
		sum += w * w
	}
	return math.Sqrt(sum)
}
