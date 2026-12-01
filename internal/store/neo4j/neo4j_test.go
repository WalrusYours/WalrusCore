package neo4j

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/timurcravtov/walrus/internal/domain"
	"github.com/timurcravtov/walrus/internal/factors"
	"github.com/timurcravtov/walrus/internal/schema"
	"github.com/timurcravtov/walrus/internal/store"
	"github.com/timurcravtov/walrus/internal/store/storetest"
)

// These tests need a database: set WALRUS_TEST_NEO4J_URI (and _PASSWORD). Each store gets its own
// namespace, removed afterwards.
var counter atomic.Int64

func testConfig(t *testing.T) Config {
	t.Helper()
	uri := os.Getenv("WALRUS_TEST_NEO4J_URI")
	if uri == "" {
		t.Skip("set WALRUS_TEST_NEO4J_URI to run against a database")
	}
	return Config{
		URI: uri, User: "neo4j", Password: os.Getenv("WALRUS_TEST_NEO4J_PASSWORD"),
		Namespace: fmt.Sprintf("t%d_%d", time.Now().UnixNano(), counter.Add(1)),
	}
}

func open(t *testing.T, cfg Config) *Store {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	s, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = s.exec(ctx, `MATCH (n) WHERE n._ns = $ns OR (n:Instance AND n._key = $ns) DETACH DELETE n`, map[string]any{"ns": s.ns})
		_ = s.Close(ctx)
	})
	return s
}

func TestNeo4jStore(t *testing.T) {
	testConfig(t)
	storetest.Run(t, func() store.Store { return open(t, testConfig(t)) })
}

// nodes counts what the database holds for a namespace, stubs included.
func nodes(t *testing.T, s *Store) int64 {
	t.Helper()
	res, err := s.exec(context.Background(), `MATCH (n:Entity {_ns: $ns}) RETURN count(n)`, map[string]any{"ns": s.ns})
	if err != nil {
		t.Fatal(err)
	}
	return res.Records[0].Values[0].(int64)
}

func TestEverythingSurvivesARestart(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	a := open(t, cfg)

	ts := time.Date(2026, 10, 1, 12, 0, 0, 123456789, time.UTC)
	half := 0.5
	ent := domain.Entity{Type: "track", ID: "a/b \"c\"", Attrs: map[string]domain.Value{
		"title": domain.Str("Ночь"), "energy": domain.Num(5), "explicit": domain.Bool(false), "created_at": domain.Time(ts),
		"genres": domain.Set("rock", "metal"), "none": domain.Set(), "vec": domain.Vec(0.1, -2, 0), "gone": domain.Null(),
	}}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(a.UpsertEntities(ctx, []domain.Entity{ent, {Type: "user", ID: "u1", Attrs: map[string]domain.Value{}}}))
	events := []domain.Interaction{
		{User: "u1", Type: "play", Target: "a/b \"c\"", TargetType: "track", TS: ts, Value: &half, Fields: map[string]string{"list": "p|1"}},
		{User: "u2", Type: "play", Target: "never_sent", TargetType: "track", TS: ts},
		{User: "u1", Type: "follow", Target: "u2", TargetType: "user", TS: ts},
	}
	check(a.UpsertInteractions(ctx, events[:2]))
	check(a.UpsertInteractions(ctx, events[2:]))
	check(a.SaveSchema(ctx, schema.Version{Version: 1, Hash: "h", Author: "admin", At: ts, Verdict: "additive", YAML: "version: 1\n# ünï"}))
	check(a.SaveSchema(ctx, schema.Version{Version: 2, Hash: "h2", At: ts, YAML: "version: 2"}))
	id, err := a.InstanceID(ctx, "first")
	check(err)
	m, err := factors.NewModel(factors.Params{Factors: 2, Regularization: 0.1, Alpha: 10, Iterations: 3, Seed: 7}, []domain.EntityID{"x", "y"}, []float32{0.1, 0.2, 0.3, 0.4})
	check(err)
	m.Of, m.Loss, m.TrainedAt = []string{"play"}, 1.5, ts
	_, err = a.SaveModel(ctx, "taste", m)
	check(err)
	_, err = a.SaveModel(ctx, "taste", m)
	check(err)

	b := open(t, cfg)
	got, err := b.Entity(ctx, "track", ent.ID)
	check(err)
	for name, want := range ent.Attrs {
		if !got.Attrs[name].Equal(want) {
			t.Errorf("%s = %v, want %v", name, got.Attrs[name], want)
		}
	}
	back, _ := b.Interactions(ctx)
	if len(back) != 3 {
		t.Fatalf("events = %+v", back)
	}
	for i, x := range back {
		w := events[i]
		if x.User != w.User || x.Type != w.Type || x.Target != w.Target || x.TargetType != w.TargetType || !x.TS.Equal(w.TS) || x.Fields["list"] != w.Fields["list"] {
			t.Errorf("event %d = %+v, want %+v", i, x, w)
		}
	}
	if back[0].Value == nil || *back[0].Value != 0.5 || back[1].Value != nil {
		t.Errorf("values = %v, %v", back[0].Value, back[1].Value)
	}
	if n, _ := b.CountEntities(ctx); n["track"] != 1 || n["user"] != 1 {
		t.Errorf("counts = %v: a user or item known only from an event is not an entity", n)
	}
	sv, _ := b.Schemas(ctx)
	if len(sv) != 2 || sv[0].YAML != "version: 1\n# ünï" || sv[1].Version != 2 || !sv[0].At.Equal(ts) {
		t.Errorf("schemas = %+v", sv)
	}
	if again, _ := b.InstanceID(ctx, "second"); again != id {
		t.Errorf("instance id = %q, want the first one, %q", again, id)
	}
	bm, err := b.Model(ctx, "taste")
	check(err)
	if bm.Version != 2 || !slices.Equal(bm.Items, m.Items) || !slices.Equal(bm.Vecs, m.Vecs) || bm.Params != m.Params || bm.Loss != 1.5 || !bm.TrainedAt.Equal(ts) {
		t.Errorf("model = %+v", bm)
	}
	if row, ok := bm.Row("y"); !ok || row != 1 {
		t.Error("the model lost its index")
	}
}

func TestDeletionLeavesNothingInTheDatabase(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	a := open(t, cfg)
	ts := time.Now().UTC()
	_ = a.UpsertEntities(ctx, []domain.Entity{{Type: "post", ID: "p", Attrs: map[string]domain.Value{}}})
	err := a.UpsertInteractions(ctx, []domain.Interaction{
		{User: "ghost", Type: "like", Target: "p", TargetType: "post", TS: ts}, // ghost was never sent as an entity
		{User: "other", Type: "like", Target: "p", TargetType: "post", TS: ts},
	})
	if err != nil {
		t.Fatal(err)
	}
	if n := nodes(t, a); n != 3 {
		t.Fatalf("nodes = %d", n)
	}
	if n, err := a.DeleteEntity(ctx, "user", "ghost", store.InteractionFilter{User: "ghost"}); err != nil || n != 1 {
		t.Fatalf("delete = %d, %v", n, err)
	}
	if n := nodes(t, a); n != 2 {
		t.Errorf("nodes = %d: a person known only from events must leave no node", n)
	}
	// deleting the post without its remaining event keeps the event, on a bare node
	if _, err := a.DeleteEntity(ctx, "post", "p"); err != nil {
		t.Fatal(err)
	}
	b := open(t, cfg)
	if n, _ := b.CountEntities(ctx); len(n) != 0 {
		t.Errorf("entities after a restart = %v", n)
	}
	if x, _ := b.Interactions(ctx); len(x) != 1 || x[0].User != "other" {
		t.Errorf("events after a restart = %+v", x)
	}
	if n, err := b.DeleteInteractions(ctx, store.InteractionFilter{Target: "p"}); err != nil || n != 1 {
		t.Fatalf("delete = %d, %v", n, err)
	}
	if n := nodes(t, b); n != 0 {
		t.Errorf("nodes = %d, want none", n)
	}
}

func TestAWriteTheDatabaseRefusesChangesNothing(t *testing.T) {
	ctx := context.Background()
	a := open(t, testConfig(t))
	_ = a.UpsertEntities(ctx, []domain.Entity{{Type: "post", ID: "p", Attrs: map[string]domain.Value{}}})
	before, _ := a.Version(ctx)
	_ = a.Close(ctx) // the database is gone
	if err := a.UpsertEntities(ctx, []domain.Entity{{Type: "post", ID: "q", Attrs: map[string]domain.Value{}}}); err == nil {
		t.Fatal("a write without a database must fail")
	}
	if _, err := a.DeleteEntity(ctx, "post", "p"); err == nil {
		t.Fatal("a delete without a database must fail")
	}
	if after, _ := a.Version(ctx); after != before {
		t.Error("a failed write changed the copy")
	}
}

func TestAWrongPasswordFailsAtOnce(t *testing.T) {
	cfg := testConfig(t)
	open(t, cfg) // wait until the database is up
	cfg.Password = "wrong"
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	start := time.Now()
	if _, err := Open(ctx, cfg); err == nil || time.Since(start) > 10*time.Second {
		t.Errorf("err = %v after %v", err, time.Since(start))
	}
}
