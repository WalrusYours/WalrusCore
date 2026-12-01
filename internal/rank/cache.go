package rank

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/timurcravtov/walrus/internal/recommend"
)

// snapshotCache keeps recent snapshots for a short time, oldest dropped first when it is full.
// Anything written to the store changes its version and so every key, so a cached snapshot never
// outlives the data it was built from; the time limit only bounds how stale "now" can get for
// time-based signals.
type snapshotCache struct {
	mu      sync.Mutex
	version uint64
	shared  map[string]*catalogue // per entity type, for the version
	max     int
	ttl     time.Duration
	entries map[string]cached
	order   []string
}

type cached struct {
	snap *snapshot
	at   time.Time
}

func newSnapshotCache(max int, ttl time.Duration) *snapshotCache {
	return &snapshotCache{max: max, ttl: ttl, entries: map[string]cached{}}
}

func (c *snapshotCache) get(key string, now time.Time) (*snapshot, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok || now.Sub(e.at) > c.ttl {
		return nil, false
	}
	return e.snap, true
}

// turn moves the cache to a store version. Nothing built from another version can be asked for again,
// so it is let go at once: deleted data must not linger here.
func (c *snapshotCache) turn(version uint64) {
	if version == c.version && c.shared != nil {
		return
	}
	c.version, c.shared = version, map[string]*catalogue{}
	clear(c.entries)
	c.order = nil
}

func (c *snapshotCache) catalogue(typ string, version uint64) (*catalogue, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cat, ok := c.shared[typ]
	return cat, ok && c.version == version
}

func (c *snapshotCache) putCatalogue(typ string, version uint64, cat *catalogue) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if version < c.version {
		return // a newer one is already here
	}
	c.turn(version)
	c.shared[typ] = cat
}

func (c *snapshotCache) put(key string, version uint64, s *snapshot, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if version < c.version {
		return
	}
	c.turn(version)
	if _, ok := c.entries[key]; !ok {
		c.order = append(c.order, key)
	}
	c.entries[key] = cached{snap: s, at: now}
	for len(c.order) > c.max {
		delete(c.entries, c.order[0])
		c.order = c.order[1:]
	}
}

// snapshotKey names everything a snapshot depends on. Weights, knobs, the limit and the locale are
// left out on purpose: they only change scoring.
func snapshotKey(in recommend.RankInput, version uint64) string {
	var b strings.Builder
	// the compiled schema is cached per version and experiment variant, so its address names both
	// ids are quoted: two requests must never share a key because an id contains a separator
	fmt.Fprintf(&b, "%p|%d|%s|%q|%s|%q|%t", in.Compiled, version, in.Recommender, in.User, in.Seed.Kind, in.Seed.Item, in.NoProfile)
	for _, id := range in.Seed.Items {
		fmt.Fprintf(&b, "|i:%q", id)
	}
	for _, u := range in.Seed.Users {
		fmt.Fprintf(&b, "|u:%q", u)
	}
	if in.Filter != nil {
		raw, _ := json.Marshal(in.Filter)
		fmt.Fprintf(&b, "|f:%s", raw)
	}
	names := make([]string, 0, len(in.Context))
	for n := range in.Context {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		raw, _ := json.Marshal(in.Context[n])
		fmt.Fprintf(&b, "|c:%s=%s", n, raw)
	}
	return b.String()
}
