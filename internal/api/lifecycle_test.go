package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/timurcravtov/walrus/internal/rank"
	"github.com/timurcravtov/walrus/internal/schema"
	"github.com/timurcravtov/walrus/internal/store"
	"github.com/timurcravtov/walrus/internal/store/memory"
)

const diarySchema = `version: 1
entities:
  user: { key: id }
  entry:
    key: id
    audience: { owner: author, who: [owner, { list: shared_with }] }
    attributes: { author: { type: ref, entity: user }, shared_with: { type: set, of: string, optional: true }, words: { type: int } }
interactions: { like: { weight: 1 } }
signals: { popular: { type: global_count, default: 1 } }
recommenders: { diary: { for: [entry], seed: user, signals: [popular], limit: { default: 2, max: 2 } } }
recommendable: entry
`

func engineOn(t *testing.T, st store.Store) *httptest.Server {
	t.Helper()
	sch, err := schema.Open(context.Background(), st)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(New(Config{AdminKey: adminKey, FailDelay: -1}, Deps{Schema: sch, Store: st, Ranker: rank.New(st)}))
	t.Cleanup(srv.Close)
	return srv
}

func call(t *testing.T, srv *httptest.Server, want int, method, path, body string) map[string]any {
	t.Helper()
	res, raw := do(t, srv, method, path, body, bearer)
	if res.StatusCode != want {
		t.Fatalf("%s %s = %d %s, want %d", method, path, res.StatusCode, raw, want)
	}
	out := map[string]any{}
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}

func listed(out map[string]any) string {
	var got []string
	items, _ := out["items"].([]any)
	for _, it := range items {
		got = append(got, it.(map[string]any)["id"].(string))
	}
	return strings.Join(got, " ")
}

func TestAudiencePagingFilterAndDeletionOverHTTP(t *testing.T) {
	st := memory.New()
	srv := engineOn(t, st)
	call(t, srv, 200, "PUT", "/v1/schema", diarySchema)
	call(t, srv, 200, "POST", "/v1/entities", `{"entities":[
		{"entity":"entry","id":"a","attributes":{"author":"ann","words":10,"shared_with":["bob"]}},
		{"entity":"entry","id":"b","attributes":{"author":"ann","words":20,"shared_with":["bob"]}},
		{"entity":"entry","id":"c","attributes":{"author":"ann","words":30,"shared_with":["bob","cat"]}},
		{"entity":"entry","id":"d","attributes":{"author":"ann","words":40}}]}`)
	call(t, srv, 200, "POST", "/v1/interactions", `{"interactions":[{"user":"cat","type":"like","target":"c"},{"user":"cat","type":"like","target":"a"},{"user":"bob","type":"like","target":"c"}]}`)

	const path = "/v1/recommenders/diary/recommend"
	first := call(t, srv, 200, "POST", path, `{"user":"bob"}`)
	if listed(first) != "c a" {
		t.Fatalf("first page = %q", listed(first))
	}
	second := call(t, srv, 200, "POST", path, `{"user":"bob","cursor":"`+first["next_cursor"].(string)+`"}`)
	if _, more := second["next_cursor"]; listed(second) != "b" || more {
		t.Errorf("second page = %q %v: d is not shared with bob", listed(second), second["next_cursor"])
	}
	if got := listed(call(t, srv, 200, "POST", path, `{"user":"cat"}`)); got != "c" {
		t.Errorf("cat sees %q", got)
	}
	if got := listed(call(t, srv, 200, "POST", path, `{"user":"ann","filter":{"attribute":"words","gte":25}}`)); got != "c d" {
		t.Errorf("filter = %q", got)
	}
	call(t, srv, 400, "POST", path, `{"user":"ann","filter":{"expr":"1 == 1"}}`)
	call(t, srv, 400, "POST", path, `{"user":"bob","cursor":"nonsense"}`)

	// an unlike, a deleted entry, a deleted person
	call(t, srv, 400, "DELETE", "/v1/interactions?type=like", "")
	call(t, srv, 400, "DELETE", "/v1/interactions?user=cat&typ=like", "")
	if n := call(t, srv, 200, "DELETE", "/v1/interactions?user=cat&type=like&target=a", "")["deleted"]; n != 1.0 {
		t.Errorf("unlike deleted %v", n)
	}
	if out := call(t, srv, 200, "DELETE", "/v1/entities/entry/c", ""); out["interactions"] != 2.0 {
		t.Errorf("%v", out)
	}
	call(t, srv, 404, "DELETE", "/v1/entities/entry/c", "")
	call(t, srv, 404, "DELETE", "/v1/entities/nothing/c", "")
	if got := listed(call(t, srv, 200, "POST", path, `{"user":"bob"}`)); got != "a b" {
		t.Errorf("after deleting c: %q", got)
	}
	res, _ := do(t, srv, "DELETE", "/v1/entities/entry/a", "", nil)
	if res.StatusCode != 401 {
		t.Errorf("deleting without a key = %d", res.StatusCode)
	}

	// a new engine on the same store has the schema and the data
	again := engineOn(t, st)
	if got := listed(call(t, again, 200, "POST", path, `{"user":"bob"}`)); got != "a b" {
		t.Errorf("after a restart: %q", got)
	}
	if v := call(t, again, 200, "GET", "/v1/schema", "")["version"]; v != 1.0 {
		t.Errorf("schema version after a restart = %v", v)
	}
	call(t, again, 200, "PUT", "/v1/schema", strings.Replace(diarySchema, "default: 1", "default: 2", 1))
	if v := call(t, again, 200, "GET", "/v1/schema", "")["version"]; v != 2.0 {
		t.Errorf("the next version = %v", v)
	}
}

type brokenStore struct{ *memory.InMemoryStore }

func (brokenStore) SaveSchema(context.Context, schema.Version) error { return errors.New("disk full") }

func TestASchemaThatCannotBeSavedIsNotApplied(t *testing.T) {
	srv := engineOn(t, brokenStore{memory.New()})
	call(t, srv, 503, "PUT", "/v1/schema", diarySchema)
	call(t, srv, 404, "GET", "/v1/schema", "")
}
