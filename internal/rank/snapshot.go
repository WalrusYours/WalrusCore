package rank

import (
	"context"
	"errors"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/timurcravtov/walrus/internal/domain"
	"github.com/timurcravtov/walrus/internal/factors"
	"github.com/timurcravtov/walrus/internal/recommend"
	"github.com/timurcravtov/walrus/internal/schema"
	"github.com/timurcravtov/walrus/internal/schema/expr"
	"github.com/timurcravtov/walrus/internal/store"
)

const (
	defaultCap     = 200
	maxCandidates  = 2000
	maxSeedMembers = 50
	gapSample      = 200
)

// snapshot is everything about a request, for one entity type it returns, that weights cannot change.
// Once built it is only read, so concurrent requests share it safely.
type snapshot struct {
	ranker      *Ranker
	c           *schema.Compiled
	sch         *schema.Schema
	recommender string
	spec        schema.RecommenderSpec
	typ         string // the entity type ranked
	user        domain.UserID
	viewers     []viewer // everyone the list must be fit to show
	personal    bool     // false: the user's own history must not shape the list
	now         time.Time
	env         expr.Env          // what constraint and rule conditions read
	filter      *schema.Condition // the request's own filter

	items        []domain.Entity
	index        map[domain.EntityID]int // item id to position in items
	interactions []domain.Interaction
	mine         map[domain.EntityID][]domain.Interaction // the user's events on items of this type

	graphs  map[string]*graph // per relation
	reached map[any]people
	visible []bool // per item: may the viewers see it
	allowed []bool // per item: may it be in the list

	seed   []int // positions in items
	inSeed map[int]bool
	refs   []ref         // what item similarity compares with: the seed, then dislikes, then other types
	taste  []tasteAction // the user's own events, when the list may be personal

	terms      []term                    // the type's item similarity terms
	crossTerms map[string][]term         // per other entity type, the terms that compare it with this one
	scales     map[string][2]float64     // smallest and largest value of each numeric attribute
	prepared   map[string]any            // per signal id, what its type works out in advance
	models     map[string]*factors.Model // per embedding signal id, its trained model, when there is one
	pairings   map[string]*pairing       // per co_occurrence signal id
	users      map[string]*userData      // interaction profiles, when the recommender compares people
	universe   map[itemKey]int           // items of other types in those profiles
	candidates []int                     // positions in items
	sims       map[int][][]float64       // candidate -> position in refs -> term position; NaN: no value
	gaps       map[string]float64        // typical gap between two candidates on a numeric attribute
}

type itemKey struct {
	typ string
	id  domain.EntityID
}

// catalogue is what every snapshot of one entity type and store version shares.
type catalogue struct {
	items        []domain.Entity
	index        map[domain.EntityID]int
	interactions []domain.Interaction
}

func (r *Ranker) catalogueFor(ctx context.Context, typ string, version uint64) (*catalogue, error) {
	if c, ok := r.cache.catalogue(typ, version); ok {
		return c, nil
	}
	c := &catalogue{}
	var err error
	if c.items, err = r.store.ListEntities(ctx, typ); err != nil {
		return nil, err
	}
	if c.interactions, err = r.store.Interactions(ctx); err != nil {
		return nil, err
	}
	c.index = make(map[domain.EntityID]int, len(c.items))
	for i, e := range c.items {
		c.index[e.ID] = i
	}
	r.cache.putCatalogue(typ, version, c)
	return c, nil
}

func (r *Ranker) snapshotFor(ctx context.Context, in recommend.RankInput, typ string) (*snapshot, error) {
	version, err := r.store.Version(ctx)
	if err != nil {
		return nil, err
	}
	key := typ + "|" + snapshotKey(in, version)
	if s, ok := r.cache.get(key, r.now()); ok {
		return s, nil
	}
	s, err := r.buildType(ctx, in, typ)
	if err != nil {
		return nil, err
	}
	r.builds.Add(1)
	r.cache.put(key, version, s, r.now())
	return s, nil
}

// rankedTypes are the entity types a recommender returns.
func rankedTypes(in recommend.RankInput) []string {
	if len(in.Spec.For) > 0 {
		return in.Spec.For
	}
	if t, ok := in.Compiled.Schema.Ranked(); ok {
		return []string{t}
	}
	return nil
}

// build makes the snapshot of the recommender's first type.
func (r *Ranker) build(ctx context.Context, in recommend.RankInput) (*snapshot, error) {
	types := rankedTypes(in)
	if len(types) == 0 {
		return nil, errNoType
	}
	return r.buildType(ctx, in, types[0])
}

var errNoType = errors.New("rank: the recommender ranks no entity type")

func (r *Ranker) buildType(ctx context.Context, in recommend.RankInput, typ string) (*snapshot, error) {
	s := &snapshot{
		ranker: r, c: in.Compiled, sch: in.Compiled.Schema, recommender: in.Recommender, spec: in.Spec, typ: typ,
		user: in.User, personal: !in.NoProfile, filter: in.Filter, now: r.now().UTC(),
		prepared: map[string]any{}, pairings: map[string]*pairing{}, graphs: map[string]*graph{}, reached: map[any]people{},
		users: map[string]*userData{}, universe: map[itemKey]int{},
	}
	version, err := r.store.Version(ctx)
	if err != nil {
		return nil, err
	}
	cat, err := r.catalogueFor(ctx, typ, version)
	if err != nil {
		return nil, err
	}
	s.items, s.index, s.interactions = cat.items, cat.index, cat.interactions

	s.env = make(expr.Env, len(in.Env)+8)
	maps.Copy(s.env, in.Env)
	s.env["$now"] = domain.Time(s.now)
	if err := s.readViewers(ctx, in.Seed.Users); err != nil {
		return nil, err
	}
	s.readHistory()

	s.scales = s.numericScales()
	s.terms = s.itemTerms()
	if err := s.findSeed(ctx, in.Seed); err != nil {
		return nil, err
	}
	if err := s.loadModels(ctx); err != nil {
		return nil, err
	}
	s.filterItems()
	s.prepareSignals()
	s.generate()
	s.sims = s.refSims()
	s.gaps = s.candidateGaps()
	return s, nil
}

// readHistory collects the requesting user's events: those on items of the ranked type, for
// constraints, and all of them as taste, when the list may be personal.
func (s *snapshot) readHistory() {
	s.mine = map[domain.EntityID][]domain.Interaction{}
	if s.user == "" {
		return
	}
	for _, it := range s.interactions {
		rule, known := s.c.Interactions[it.Type]
		if it.User != s.user || !known {
			continue
		}
		if rule.Target == s.typ {
			s.mine[it.Target] = append(s.mine[it.Target], it)
		}
		if !s.personal {
			continue
		}
		w, err := rule.EdgeWeight(it.Value)
		if err != nil { // the event came without its value; it still happened
			w = rule.Weight
		}
		if w == 0 || math.IsNaN(w) || math.IsInf(w, 0) {
			continue
		}
		s.taste = append(s.taste, tasteAction{
			item: itemKey{rule.Target, it.Target}, typ: it.Type, weight: w, halfLife: rule.HalfLife,
			at: it.TS, age: max(s.now.Sub(it.TS), 0),
		})
	}
}

// findSeed maps the request's seed to stored items. Ids the store does not know, and items the viewers
// may not see, are ignored. A user seed is the items the user likes, newest first.
func (s *snapshot) findSeed(ctx context.Context, seed recommend.Seed) error {
	s.inSeed = map[int]bool{}
	var foreign []domain.EntityID // seed items that are not of the ranked type
	add := func(id domain.EntityID) {
		i, ok := s.index[id]
		switch {
		case !ok:
			foreign = append(foreign, id)
		case !s.inSeed[i] && s.mayView(s.typ, s.items[i]):
			s.inSeed[i] = true
			s.seed = append(s.seed, i)
			s.refs = append(s.refs, ref{typ: s.typ, ent: s.items[i], pos: i})
		}
	}
	switch seed.Kind {
	case schema.SeedItem:
		add(seed.Item)
	case schema.SeedItems, schema.SeedSession:
		for _, id := range seed.Items {
			add(id)
		}
	case schema.SeedUser:
		if i, ok := s.index[domain.EntityID(s.user)]; ok && s.typ == "user" {
			s.inSeed[i] = true // people are not suggested to themselves
		}
		if err := s.tasteRefs(ctx); err != nil {
			return err
		}
		return nil
	}
	return s.foreignSeeds(ctx, foreign)
}

// numericScales finds the range of every number attribute of the ranked type, for metrics and
// signals that compare numbers on the catalogue's scale.
func (s *snapshot) numericScales() map[string][2]float64 {
	out := map[string][2]float64{}
	for name, a := range s.sch.Entities[s.typ].Attributes {
		if a.Type != schema.TypeFloat && a.Type != schema.TypeInt {
			continue
		}
		lo, hi := math.Inf(1), math.Inf(-1)
		for _, e := range s.items {
			if f, ok := e.Attrs[name].AsFloat(); ok {
				lo, hi = min(lo, f), max(hi, f)
			}
		}
		if lo <= hi {
			out[name] = [2]float64{lo, hi}
		}
	}
	return out
}

func (s *snapshot) scale(attr string) (lo, hi float64) {
	r := s.scales[attr]
	return r[0], r[1]
}

func (s *snapshot) positive(interaction string) bool {
	spec, ok := s.sch.Interactions[interaction]
	return ok && spec.Positive()
}

// targets reports whether an interaction acts on the ranked type.
func (s *snapshot) targets(interaction string) bool {
	rule, ok := s.c.Interactions[interaction]
	return ok && rule.Target == s.typ
}

// prepareSignals lets every signal type of the recommender work out what it can before weights are
// known, so re-scoring after a knob change reads it instead of recomputing it.
func (s *snapshot) prepareSignals() {
	ids := slices.Clone(s.signalIDs())
	for _, src := range s.spec.Candidates { // a source may use a signal the recommender does not score by
		if src.Signal != "" && !slices.Contains(ids, src.Signal) {
			ids = append(ids, src.Signal)
		}
	}
	for _, id := range ids {
		spec, ok := s.sch.Signals[id]
		if !ok {
			continue
		}
		if t, ok := signalTypes[spec.Type]; ok && t.prepare != nil {
			s.prepared[id] = t.prepare(s, id, spec)
		}
	}
}

// signalIDs are the recommender's signals that score the ranked type, or every such signal when it
// lists none.
func (s *snapshot) signalIDs() []string {
	ids := s.spec.Signals
	if len(ids) == 0 {
		ids = s.sch.SignalIDs()
	}
	return slices.DeleteFunc(slices.Clone(ids), func(id string) bool {
		of := s.sch.Signals[id].For
		return len(of) > 0 && !slices.Contains(of, s.typ)
	})
}

// refSims is the value of every similarity term between each candidate and each ref.
func (s *snapshot) refSims() map[int][][]float64 {
	out := make(map[int][][]float64, len(s.candidates))
	if len(s.refs) == 0 {
		return out
	}
	for _, c := range s.candidates {
		rows := make([][]float64, len(s.refs))
		for k := range s.refs {
			rows[k] = s.compareRef(c, &s.refs[k])
		}
		out[c] = rows
	}
	return out
}

// compareRef is the value of each term between item i and a ref; NaN where there is none.
func (s *snapshot) compareRef(i int, r *ref) []float64 {
	terms := s.termsFor(r.typ)
	row := make([]float64, len(terms))
	for t := range terms {
		v, ok := s.pairValue(s.items[i], r.ent, terms[t])
		if !ok {
			v = math.NaN()
		}
		row[t] = v
	}
	return row
}

// candidateGaps is the average difference between two candidates on each numeric attribute, from a
// sample of them. Explanations use it to tell a remarkable match from an ordinary one.
func (s *snapshot) candidateGaps() map[string]float64 {
	out := map[string]float64{}
	sample := s.candidates[:min(len(s.candidates), gapSample)]
	for attr := range s.scales {
		var vals []float64
		for _, i := range sample {
			if f, ok := s.items[i].Attrs[attr].AsFloat(); ok {
				vals = append(vals, f)
			}
		}
		sum, pairs := 0.0, 0
		for i := range vals {
			for j := i + 1; j < len(vals); j++ {
				sum += math.Abs(vals[i] - vals[j])
				pairs++
			}
		}
		if pairs > 0 {
			out[attr] = sum / float64(pairs)
		}
	}
	return out
}

// name is how an item is called in explanations: its title or name attribute, else its id. A sensitive
// attribute is never used.
func (s *snapshot) name(i int) string { return s.nameOf(s.typ, s.items[i]) }

func (s *snapshot) nameOf(typ string, e domain.Entity) string {
	for _, attr := range []string{"title", "name"} {
		if v, ok := e.Attrs[attr].AsString(); ok && v != "" && !s.sch.Entities[typ].Attributes[attr].Sensitive {
			return v
		}
	}
	return string(e.ID)
}

// readViewers exposes the requesting user's attributes as $user.<attribute> to the schema's
// conditions, and lists everyone the result must be fit to show. A user the store has never seen has
// no attributes, and conditions that read them do not apply.
func (s *snapshot) readViewers(ctx context.Context, group []domain.UserID) error {
	ids := slices.Clone(group)
	if s.user != "" && !slices.Contains(ids, s.user) {
		ids = append(ids, s.user)
	}
	for _, id := range ids {
		u, err := s.ranker.store.Entity(ctx, "user", domain.EntityID(id))
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		s.viewers = append(s.viewers, viewer{id: id, attrs: u.Attrs})
		if id == s.user {
			for name, v := range u.Attrs {
				s.env["$user."+name] = v
			}
		}
	}
	return nil
}
