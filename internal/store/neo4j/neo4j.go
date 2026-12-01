// Package neo4j is the durable store. Neo4j holds everything: entities as nodes, interactions as
// relationships from the user to what they acted on, schema versions and trained models. Reads are
// answered from a copy in memory, loaded when the store opens, and every write goes to the database
// first and to the copy only once the database has committed it. So a write that was acknowledged
// survives a restart, and one that failed changed nothing.
//
// One engine owns one namespace: a second engine writing to the same one would not see the first
// one's writes until it restarts.
package neo4j

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	driver "github.com/neo4j/neo4j-go-driver/v5/neo4j"

	"github.com/timurcravtov/walrus/internal/domain"
	"github.com/timurcravtov/walrus/internal/factors"
	"github.com/timurcravtov/walrus/internal/schema"
	"github.com/timurcravtov/walrus/internal/store"
	"github.com/timurcravtov/walrus/internal/store/memory"
)

type Config struct {
	URI      string
	User     string
	Password string
	// Namespace keeps one installation's data apart from another's in the same database. Empty means
	// "default".
	Namespace string
}

// Store answers reads from the embedded copy; every method that writes is overridden here.
type Store struct {
	*memory.InMemoryStore
	db driver.DriverWithContext
	ns string

	write sync.Mutex // writes reach the database and the copy in the same order
	seq   int64      // arrival order of the last interaction
}

var _ store.Store = (*Store)(nil)

// Names that reach Cypher text must be identifiers; everything else is a parameter.
var identRe = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// Open connects, waiting until ctx ends for a database that is still starting, and loads the copy.
func Open(ctx context.Context, cfg Config) (*Store, error) {
	if cfg.Namespace == "" {
		cfg.Namespace = "default"
	}
	if !identRe.MatchString(cfg.Namespace) {
		return nil, fmt.Errorf("neo4j: namespace %q must match %s", cfg.Namespace, identRe)
	}
	db, err := driver.NewDriverWithContext(cfg.URI, driver.BasicAuth(cfg.User, cfg.Password, ""))
	if err != nil {
		return nil, fmt.Errorf("neo4j: %w", err)
	}
	s := &Store{InMemoryStore: memory.New(), db: db, ns: cfg.Namespace}
	for {
		// a database that is still starting may accept a connection and then say nothing
		try, cancel := context.WithTimeout(ctx, 5*time.Second)
		err = db.VerifyConnectivity(try)
		cancel()
		if err == nil {
			break
		}
		var refused *driver.Neo4jError
		if errors.As(err, &refused) && strings.HasPrefix(refused.Code, "Neo.ClientError.Security") {
			_ = db.Close(context.Background())
			return nil, fmt.Errorf("neo4j: %w", err)
		}
		select {
		case <-ctx.Done():
			_ = db.Close(context.Background())
			return nil, fmt.Errorf("neo4j: cannot reach %s: %w", cfg.URI, err)
		case <-time.After(time.Second):
		}
	}
	if err := s.prepare(ctx); err != nil {
		_ = db.Close(context.Background())
		return nil, err
	}
	if err := s.load(ctx); err != nil {
		_ = db.Close(context.Background())
		return nil, fmt.Errorf("neo4j: loading: %w", err)
	}
	return s, nil
}

func (s *Store) Close(ctx context.Context) error { return s.db.Close(ctx) }

func (s *Store) exec(ctx context.Context, cypher string, params map[string]any) (*driver.EagerResult, error) {
	res, err := driver.ExecuteQuery(ctx, s.db, cypher, params, driver.EagerResultTransformer, driver.ExecuteQueryWithDatabase("neo4j"))
	if err != nil {
		return nil, fmt.Errorf("neo4j: %w", err)
	}
	return res, nil
}

func (s *Store) prepare(ctx context.Context) error {
	for _, q := range []string{
		`CREATE CONSTRAINT walrus_entity IF NOT EXISTS FOR (n:Entity) REQUIRE n._key IS UNIQUE`,
		`CREATE CONSTRAINT walrus_schema IF NOT EXISTS FOR (n:SchemaVersion) REQUIRE n._key IS UNIQUE`,
		`CREATE CONSTRAINT walrus_model IF NOT EXISTS FOR (n:Model) REQUIRE n._key IS UNIQUE`,
		`CREATE CONSTRAINT walrus_instance IF NOT EXISTS FOR (n:Instance) REQUIRE n._key IS UNIQUE`,
		`CREATE INDEX walrus_entity_ns IF NOT EXISTS FOR (n:Entity) ON (n._ns)`,
		`CREATE INDEX walrus_did_key IF NOT EXISTS FOR ()-[r:DID]-() ON (r._key)`,
		`CREATE INDEX walrus_did_ns IF NOT EXISTS FOR ()-[r:DID]-() ON (r._ns)`,
	} {
		if _, err := s.exec(ctx, q, nil); err != nil {
			return err
		}
	}
	return nil
}

// ---- keys and values ----

// Properties the store adds start with an underscore, which no schema identifier can.
func (s *Store) key(typ string, id string) string { return s.ns + "/" + typ + "/" + id }

// nodeProps is an entity's node: its attributes as native properties, readable in the Neo4j browser.
func (s *Store) nodeProps(e domain.Entity) map[string]any {
	p := map[string]any{"_key": s.key(e.Type, string(e.ID)), "_ns": s.ns, "_type": e.Type, "_id": string(e.ID)}
	for name, v := range e.Attrs {
		if x := toProp(v); x != nil {
			p[name] = x
		}
	}
	return p
}

func toProp(v domain.Value) any {
	switch v.Kind() {
	case domain.KindString:
		x, _ := v.AsString()
		return x
	case domain.KindFloat:
		x, _ := v.AsFloat()
		return x
	case domain.KindBool:
		x, _ := v.AsBool()
		return x
	case domain.KindTime:
		x, _ := v.AsTime()
		return x
	case domain.KindSet:
		x, _ := v.AsSet()
		if x == nil {
			x = []string{}
		}
		return x
	case domain.KindVector:
		x, _ := v.AsVector()
		out := make([]float64, len(x))
		for i, f := range x {
			out[i] = float64(f)
		}
		return out
	}
	return nil
}

func fromProp(raw any) domain.Value {
	switch x := raw.(type) {
	case string:
		return domain.Str(x)
	case float64:
		return domain.Num(x)
	case int64:
		return domain.Num(float64(x))
	case bool:
		return domain.Bool(x)
	case time.Time:
		return domain.Time(x)
	case []any:
		if len(x) > 0 {
			if _, isNum := x[0].(float64); isNum {
				vec := make([]float32, len(x))
				for i, f := range x {
					n, _ := f.(float64)
					vec[i] = float32(n)
				}
				return domain.Vec(vec...)
			}
		}
		return domain.Set(strs(x)...)
	}
	return domain.Null()
}

func strs(list []any) []string {
	out := make([]string, 0, len(list))
	for _, v := range list {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func num(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int64:
		return float64(n)
	}
	return 0
}

// ---- loading ----

const loadChunk = 1000

func (s *Store) load(ctx context.Context) error {
	ses := s.db.NewSession(ctx, driver.SessionConfig{AccessMode: driver.AccessModeRead, DatabaseName: "neo4j"})
	defer ses.Close(ctx)

	var entities []domain.Entity
	flush := func() error {
		defer func() { entities = entities[:0] }()
		return s.InMemoryStore.UpsertEntities(ctx, entities)
	}
	err := s.stream(ctx, ses, `MATCH (n:Entity {_ns: $ns}) WHERE n._stub IS NULL RETURN properties(n) AS p`, func(r *driver.Record) error {
		p, _ := r.Values[0].(map[string]any)
		e := domain.Entity{Type: str(p["_type"]), ID: domain.EntityID(str(p["_id"])), Attrs: map[string]domain.Value{}}
		for name, raw := range p {
			if !strings.HasPrefix(name, "_") {
				e.Attrs[name] = fromProp(raw)
			}
		}
		if entities = append(entities, e); len(entities) >= loadChunk {
			return flush()
		}
		return nil
	})
	if err == nil {
		err = flush()
	}
	if err != nil {
		return err
	}

	var events []domain.Interaction
	flush = func() error {
		defer func() { events = events[:0] }()
		return s.InMemoryStore.UpsertInteractions(ctx, events)
	}
	err = s.stream(ctx, ses, `MATCH (u:Entity)-[r:DID {_ns: $ns}]->(t:Entity)
		RETURN u._id, t._id, t._type, properties(r) ORDER BY r._seq`, func(r *driver.Record) error {
		p, _ := r.Values[3].(map[string]any)
		x := domain.Interaction{
			User: domain.UserID(str(r.Values[0])), Target: domain.EntityID(str(r.Values[1])), Type: str(p["type"]),
		}
		if typ := str(r.Values[2]); typ != unknownType {
			x.TargetType = typ
		}
		if ts, ok := p["ts"].(time.Time); ok {
			x.TS = ts.UTC()
		}
		if v, ok := p["value"]; ok {
			f := num(v)
			x.Value = &f
		}
		if raw := str(p["fields"]); raw != "" {
			if err := json.Unmarshal([]byte(raw), &x.Fields); err != nil {
				return err
			}
		}
		s.seq = max(s.seq, int64(num(p["_seq"])))
		if events = append(events, x); len(events) >= loadChunk {
			return flush()
		}
		return nil
	})
	if err == nil {
		err = flush()
	}
	if err != nil {
		return err
	}

	err = s.stream(ctx, ses, `MATCH (n:SchemaVersion {_ns: $ns}) RETURN properties(n) ORDER BY n.version`, func(r *driver.Record) error {
		p, _ := r.Values[0].(map[string]any)
		v := schema.Version{
			Version: int(num(p["version"])), Hash: str(p["hash"]), Author: str(p["author"]),
			Verdict: schema.Verdict(str(p["verdict"])), YAML: str(p["yaml"]),
		}
		if at, ok := p["at"].(time.Time); ok {
			v.At = at.UTC()
		}
		return s.InMemoryStore.SaveSchema(ctx, v)
	})
	if err != nil {
		return err
	}

	return s.stream(ctx, ses, `MATCH (n:Model {_ns: $ns}) RETURN properties(n)`, func(r *driver.Record) error {
		p, _ := r.Values[0].(map[string]any)
		m, err := modelFrom(p)
		if err != nil {
			return fmt.Errorf("model %q: %w", str(p["name"]), err)
		}
		s.InMemoryStore.RestoreModel(str(p["name"]), m)
		return nil
	})
}

func (s *Store) stream(ctx context.Context, ses driver.SessionWithContext, cypher string, each func(*driver.Record) error) error {
	res, err := ses.Run(ctx, cypher, map[string]any{"ns": s.ns})
	if err != nil {
		return err
	}
	for res.Next(ctx) {
		if err := each(res.Record()); err != nil {
			return err
		}
	}
	return res.Err()
}

// ---- writing ----

// commit applies to the copy what the database has just committed; the request being cancelled in
// between must not leave the two apart.
func commit(ctx context.Context) context.Context { return context.WithoutCancel(ctx) }

func (s *Store) UpsertEntities(ctx context.Context, entities []domain.Entity) error {
	byType := map[string][]map[string]any{}
	for i, e := range entities {
		if e.Type == "" || e.ID == "" {
			return fmt.Errorf("store: entity %d has no type or id", i)
		}
		if !identRe.MatchString(e.Type) {
			return fmt.Errorf("store: entity type %q is not an identifier", e.Type)
		}
		byType[e.Type] = append(byType[e.Type], s.nodeProps(e))
	}
	if len(entities) == 0 {
		return nil
	}
	s.write.Lock()
	defer s.write.Unlock()
	err := s.tx(ctx, func(tx driver.ManagedTransaction) error {
		for typ, rows := range byType {
			// the type is also a label, so the graph can be browsed by it; identRe made it safe to name
			q := "UNWIND $rows AS row MERGE (n:Entity {_key: row._key}) SET n = row SET n:`" + typ + "`"
			if err := run(ctx, tx, q, map[string]any{"rows": rows}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return s.InMemoryStore.UpsertEntities(commit(ctx), entities)
}

// unknownType stands in for the target type of an event that does not say.
const unknownType = "_"

func (s *Store) UpsertInteractions(ctx context.Context, interactions []domain.Interaction) error {
	if len(interactions) == 0 {
		return nil
	}
	for i, x := range interactions {
		if x.User == "" || x.Type == "" || x.Target == "" {
			return fmt.Errorf("store: interaction %d has no user, type or target", i)
		}
	}
	s.write.Lock()
	defer s.write.Unlock()
	rows := make([]map[string]any, len(interactions))
	for i, x := range interactions {
		typ := x.TargetType
		if typ == "" {
			typ = unknownType
		}
		props := map[string]any{"type": x.Type, "ts": x.TS.UTC()}
		if x.Value != nil {
			props["value"] = *x.Value
		}
		if len(x.Fields) > 0 {
			raw, err := json.Marshal(x.Fields)
			if err != nil {
				return err
			}
			props["fields"] = string(raw)
		}
		rows[i] = map[string]any{
			"key": memory.Key(x), "seq": s.seq + int64(i) + 1, "props": props,
			"user": s.stub("user", string(x.User)), "target": s.stub(typ, string(x.Target)),
		}
	}
	// An event may name a user or an item that was never sent; its node is a stub until it is.
	_, err := s.exec(ctx, `
		UNWIND $rows AS row
		MERGE (u:Entity {_key: row.user._key}) ON CREATE SET u = row.user
		MERGE (t:Entity {_key: row.target._key}) ON CREATE SET t = row.target
		MERGE (u)-[r:DID {_key: row.key}]->(t) ON CREATE SET r._seq = row.seq
		SET r._ns = $ns, r.value = null, r.fields = null, r += row.props`, map[string]any{"rows": rows, "ns": s.ns})
	if err != nil {
		return err
	}
	s.seq += int64(len(interactions))
	return s.InMemoryStore.UpsertInteractions(commit(ctx), interactions)
}

func (s *Store) stub(typ, id string) map[string]any {
	return map[string]any{"_key": s.key(typ, id), "_ns": s.ns, "_type": typ, "_id": id, "_stub": true}
}

func (s *Store) DeleteEntity(ctx context.Context, typ string, id domain.EntityID, cascade ...store.InteractionFilter) (int, error) {
	for _, f := range cascade {
		if f.Empty() {
			return 0, store.ErrEmptyFilter
		}
	}
	s.write.Lock()
	defer s.write.Unlock()
	keys, err := s.matching(ctx, cascade)
	if err != nil {
		return 0, err
	}
	err = s.tx(ctx, func(tx driver.ManagedTransaction) error {
		if err := s.deleteEvents(ctx, tx, keys); err != nil {
			return err
		}
		// events the cascade leaves keep a bare node to hang on
		return run(ctx, tx, `MATCH (n:Entity {_key: $stub._key})
			FOREACH (_ IN CASE WHEN (n)--() THEN [1] ELSE [] END | SET n = $stub)
			WITH n WHERE NOT (n)--() DELETE n`, map[string]any{"stub": s.stub(typ, string(id))})
	})
	if err != nil {
		return 0, err
	}
	return s.InMemoryStore.DeleteEntity(commit(ctx), typ, id, cascade...)
}

func (s *Store) DeleteInteractions(ctx context.Context, f store.InteractionFilter) (int, error) {
	if f.Empty() {
		return 0, store.ErrEmptyFilter
	}
	s.write.Lock()
	defer s.write.Unlock()
	keys, err := s.matching(ctx, []store.InteractionFilter{f})
	if err != nil || len(keys) == 0 {
		return 0, err
	}
	if err := s.tx(ctx, func(tx driver.ManagedTransaction) error { return s.deleteEvents(ctx, tx, keys) }); err != nil {
		return 0, err
	}
	return s.InMemoryStore.DeleteInteractions(commit(ctx), f)
}

// matching is the keys of the events any filter matches. The copy decides, so the database and the
// copy lose the same ones.
func (s *Store) matching(ctx context.Context, filters []store.InteractionFilter) ([]string, error) {
	all, err := s.InMemoryStore.Interactions(ctx)
	if err != nil {
		return nil, err
	}
	var keys []string
	for _, x := range all {
		if slices.ContainsFunc(filters, func(f store.InteractionFilter) bool { return f.Matches(x) }) {
			keys = append(keys, memory.Key(x))
		}
	}
	return keys, nil
}

// deleteEvents removes the events, and the stubs nothing hangs on any more: a person known only
// through their events must leave no trace.
func (s *Store) deleteEvents(ctx context.Context, tx driver.ManagedTransaction, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	res, err := tx.Run(ctx, `UNWIND $keys AS k
		MATCH (u:Entity)-[r:DID]->(t:Entity) WHERE r._key = k AND r._ns = $ns
		DELETE r
		RETURN collect(DISTINCT u._key) + collect(DISTINCT t._key)`, map[string]any{"keys": keys, "ns": s.ns})
	if err != nil {
		return err
	}
	rec, err := res.Single(ctx)
	if err != nil {
		return err
	}
	return run(ctx, tx, `UNWIND $ends AS k MATCH (n:Entity {_key: k}) WHERE n._stub AND NOT (n)--() DELETE n`,
		map[string]any{"ends": rec.Values[0]})
}

func (s *Store) tx(ctx context.Context, work func(tx driver.ManagedTransaction) error) error {
	ses := s.db.NewSession(ctx, driver.SessionConfig{DatabaseName: "neo4j"})
	defer ses.Close(commit(ctx))
	_, err := ses.ExecuteWrite(ctx, func(tx driver.ManagedTransaction) (any, error) { return nil, work(tx) })
	if err != nil {
		return fmt.Errorf("neo4j: %w", err)
	}
	return nil
}

func run(ctx context.Context, tx driver.ManagedTransaction, cypher string, params map[string]any) error {
	res, err := tx.Run(ctx, cypher, params)
	if err != nil {
		return err
	}
	_, err = res.Consume(ctx)
	return err
}

func (s *Store) SaveSchema(ctx context.Context, v schema.Version) error {
	s.write.Lock()
	defer s.write.Unlock()
	_, err := s.exec(ctx, `CREATE (n:SchemaVersion) SET n = $p`, map[string]any{"p": map[string]any{
		"_key": fmt.Sprintf("%s/%d", s.ns, v.Version), "_ns": s.ns, "version": v.Version, "hash": v.Hash,
		"author": v.Author, "at": v.At.UTC(), "verdict": string(v.Verdict), "yaml": v.YAML,
	}})
	if err != nil {
		return err
	}
	return s.InMemoryStore.SaveSchema(commit(ctx), v)
}

func (s *Store) InstanceID(ctx context.Context, offered string) (string, error) {
	s.write.Lock()
	defer s.write.Unlock()
	res, err := s.exec(ctx, `MERGE (n:Instance {_key: $ns}) ON CREATE SET n.id = $id RETURN n.id`, map[string]any{"ns": s.ns, "id": offered})
	if err != nil {
		return "", err
	}
	return s.InMemoryStore.InstanceID(commit(ctx), str(res.Records[0].Values[0]))
}

// ---- models ----

func (s *Store) SaveModel(ctx context.Context, name string, m *factors.Model) (int, error) {
	if name == "" || m == nil {
		return 0, fmt.Errorf("store: a model needs a name and a body")
	}
	s.write.Lock()
	defer s.write.Unlock()
	version := 1
	if old, err := s.InMemoryStore.Model(ctx, name); err == nil {
		version = old.Version + 1
	} else if !errors.Is(err, store.ErrNotFound) {
		return 0, err
	}
	items := make([]string, len(m.Items))
	for i, id := range m.Items {
		items[i] = string(id)
	}
	vecs := make([]float64, len(m.Vecs))
	for i, f := range m.Vecs {
		vecs[i] = float64(f)
	}
	of := m.Of
	if of == nil {
		of = []string{}
	}
	_, err := s.exec(ctx, `MERGE (n:Model {_key: $p._key}) SET n = $p`, map[string]any{"p": map[string]any{
		"_key": s.ns + "/" + name, "_ns": s.ns, "name": name, "version": version, "items": items, "vecs": vecs, "of": of,
		"factors": m.Factors, "regularization": m.Regularization, "alpha": m.Alpha, "iterations": m.Iterations,
		"seed": int64(m.Seed), "trained_at": m.TrainedAt.UTC(), "interactions": m.Interactions, "users": m.Users, "loss": m.Loss,
	}})
	if err != nil {
		return 0, err
	}
	return s.InMemoryStore.SaveModel(commit(ctx), name, m)
}

func modelFrom(p map[string]any) (*factors.Model, error) {
	rawItems, _ := p["items"].([]any)
	rawVecs, _ := p["vecs"].([]any)
	of, _ := p["of"].([]any)
	items := make([]domain.EntityID, 0, len(rawItems))
	for _, id := range strs(rawItems) {
		items = append(items, domain.EntityID(id))
	}
	vecs := make([]float32, len(rawVecs))
	for i, f := range rawVecs {
		vecs[i] = float32(num(f))
	}
	seed, _ := p["seed"].(int64)
	m, err := factors.NewModel(factors.Params{
		Factors: int(num(p["factors"])), Regularization: num(p["regularization"]), Alpha: num(p["alpha"]),
		Iterations: int(num(p["iterations"])), Seed: uint64(seed),
	}, items, vecs)
	if err != nil {
		return nil, err
	}
	m.Version, m.Of = int(num(p["version"])), strs(of)
	m.Interactions, m.Users, m.Loss = int(num(p["interactions"])), int(num(p["users"])), num(p["loss"])
	if at, ok := p["trained_at"].(time.Time); ok {
		m.TrainedAt = at.UTC()
	}
	return m, nil
}
