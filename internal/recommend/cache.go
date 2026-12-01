package recommend

import (
	"net/http"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/timurcravtov/walrus/internal/domain"
)

// stored is one served list, kept so that explain is free.
type stored struct {
	RecID       string
	Recommender string
	Used        string
	User        domain.UserID
	Items       []domain.ScoredItem
	Weights     map[string]float64
	Meta        map[string]float64
	Knobs       map[string]float64
	Clamped     []string
	Experiment  *Assignment
	Holdout     bool
	At          time.Time

	// for later pages
	Input      RankInput
	SchemaHash string
	Limit      int
	MaxLimit   int
	Candidates int
}

// resultCache holds lists by rec_id for a short time, bounded in size.
type resultCache struct {
	mu    sync.Mutex
	m     map[string]*stored
	order []string
	max   int
	ttl   time.Duration
	now   func() time.Time
	items int // held by all lists together
}

// maxHeldItems bounds the memory of kept lists, however long each is.
const maxHeldItems = 500_000

func newResultCache(max int, ttl time.Duration) *resultCache {
	return &resultCache{m: map[string]*stored{}, max: max, ttl: ttl, now: time.Now}
}

func (c *resultCache) put(s *stored) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.m[s.RecID] = s
	c.order = append(c.order, s.RecID)
	c.items += len(s.Items)
	for len(c.order) > 1 { // oldest first; the newest always stays
		old, held := c.m[c.order[0]]
		if held && len(c.order) <= c.max && c.items <= maxHeldItems && c.now().Sub(old.At) <= c.ttl {
			break
		}
		c.drop(c.order[0])
		c.order = c.order[1:]
	}
}

// drop removes a list. The caller holds the lock; its place in order goes when it gets there.
func (c *resultCache) drop(id string) {
	if s, ok := c.m[id]; ok {
		c.items -= len(s.Items)
		delete(c.m, id)
	}
}

// describe adds the words of items that were put into words later than the rest of their list.
func (c *resultCache) describe(id string, items []domain.ScoredItem) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s, ok := c.m[id]
	if !ok {
		return
	}
	next := *s // readers may hold the old one
	next.Items = slices.Clone(s.Items)
	for _, d := range items {
		for i, it := range next.Items {
			if it.Item == d.Item && it.Type == d.Type {
				next.Items[i].Reason, next.Items[i].Because = d.Reason, d.Because
			}
		}
	}
	c.m[id] = &next
}

// forget removes a deleted entity from every kept list, and every list made for a deleted user.
func (c *resultCache) forget(typ string, id domain.EntityID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for rec, s := range c.m {
		if typ == "user" && s.User == domain.UserID(id) {
			c.drop(rec)
			continue
		}
		gone := func(it domain.ScoredItem) bool { return it.Item == id && it.Type == typ }
		if slices.ContainsFunc(s.Items, gone) {
			next := *s
			next.Items = slices.DeleteFunc(slices.Clone(s.Items), gone)
			c.items -= len(s.Items) - len(next.Items)
			c.m[rec] = &next
		}
	}
}

// Forget drops a deleted entity from what the service keeps for explaining and paging.
func (s *Service) Forget(typ string, id domain.EntityID) { s.results.forget(typ, id) }

func (c *resultCache) get(id string) (*stored, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s, ok := c.m[id]
	if !ok {
		return nil, false
	}
	if c.now().Sub(s.At) > c.ttl {
		c.drop(id)
		return nil, false
	}
	return s, true
}

type SignalShare struct {
	Signal  string  `json:"signal"`
	Value   float64 `json:"value"`
	Because string  `json:"because,omitempty"`
}

type Breakdown struct {
	RecID       string             `json:"rec_id"`
	Item        string             `json:"item"`
	Recommender string             `json:"recommender"`
	Used        string             `json:"used"`
	Score       float64            `json:"score"`
	Position    int                `json:"position"`
	Reason      string             `json:"reason,omitempty"`
	Breakdown   []SignalShare      `json:"breakdown"`
	WeightsUsed map[string]float64 `json:"weights_used"`
	Experiment  *Assignment        `json:"experiment,omitempty"`
	Holdout     bool               `json:"holdout,omitempty"`
}

// ExplainRec explains one item of one exact list, from the stored result: the contributions are
// the ones that produced the score, so the breakdown cannot disagree with the ranking.
func (s *Service) ExplainRec(recID string, item string) (*Breakdown, error) {
	st, ok := s.results.get(recID)
	if !ok {
		return nil, fail(http.StatusNotFound, "unknown_recommendation", "%q is not a recent recommendation (lists are kept for 15 minutes)", recID)
	}
	for i, it := range st.Items {
		if string(it.Item) != item {
			continue
		}
		parts := make([]SignalShare, 0, len(it.Signals))
		for sig, v := range it.Signals {
			parts = append(parts, SignalShare{Signal: sig, Value: v, Because: it.Because[sig]})
		}
		sort.Slice(parts, func(a, b int) bool {
			if parts[a].Value != parts[b].Value {
				return parts[a].Value > parts[b].Value
			}
			return parts[a].Signal < parts[b].Signal
		})
		return &Breakdown{
			RecID: recID, Item: item, Recommender: st.Recommender, Used: st.Used, Score: it.Score,
			Position: i + 1, Reason: it.Reason, Breakdown: parts, WeightsUsed: st.Weights,
			Experiment: st.Experiment, Holdout: st.Holdout,
		}, nil
	}
	return nil, fail(http.StatusNotFound, "unknown_item", "%q is not in that list", item)
}
