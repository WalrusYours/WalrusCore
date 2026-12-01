package rank

import (
	"slices"
	"testing"
	"time"

	"github.com/timurcravtov/walrus/internal/ingest"
	"github.com/timurcravtov/walrus/internal/recommend"
)

// The shipped friends.yml does what its comments say, and asks for nothing that is not built.
func TestFriendsExample(t *testing.T) {
	f := engine(t, "friends.yml")
	if w := f.ranks.Unsupported(f.sch.Compiled().Schema); len(w) > 0 {
		t.Errorf("warnings: %v", w)
	}
	person := func(id string, age any) ingest.Raw {
		a := map[string]any{"name": id, "personalization": true}
		if age != nil {
			a["age"] = age
		}
		return ingest.Raw{Entity: "user", ID: id, Attributes: a}
	}
	post := func(id, author, to string, more ...any) ingest.Raw {
		a := map[string]any{"author_id": author, "visible_to": to, "topics": g("t"), "status": "active", "created_at": in(-time.Hour)}
		for i := 0; i < len(more); i += 2 {
			a[more[i].(string)] = more[i+1]
		}
		return ingest.Raw{Entity: "post", ID: id, Attributes: a}
	}
	f.entities([]ingest.Raw{
		person("ann", 30.0), person("bob", 30.0), person("kid", 12.0), person("who", nil),
		post("all", "ann", "public"), post("fr", "ann", "friends"), post("sel", "ann", "selected", "selected_people", g("who")),
		post("adult", "ann", "public", "min_age", 18.0),
		post("planned", "ann", "public", "publish_at", in(time.Hour)), post("story", "ann", "public", "expires_at", in(-time.Minute)),
		post("party", "ann", "public", "happens_at", in(2*day)), post("wedding", "ann", "public", "happens_at", in(30*day)),
	})
	f.did("ann", "befriend", "bob", 60)
	f.did("ann", "befriend", "kid", 60)

	for who, want := range map[string][]string{
		"bob": {"adult", "all", "fr", "party", "wedding"},
		"kid": {"all", "fr", "party", "wedding"},
		"who": {"all", "party", "sel", "wedding"}, // no age on file: the adult post stays out
	} {
		if got := f.sees("home", who); !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", who, got, want)
		}
	}
	if got := f.sees("friends", "who"); len(got) != 0 {
		t.Errorf("who has no friends: %v", got)
	}
	if got := f.sees("events", "bob"); !slices.Equal(got, []string{"party"}) {
		t.Errorf("this week: %v", got)
	}
	res := f.must(recommend.Request{Recommender: "people_you_may_know", User: "bob"})
	if !slices.Equal(ids(res), []string{"kid"}) || res.Items[0].Reason != "1 friends in common" {
		t.Errorf("%+v", res.Items)
	}
	f.did("kid", "block", "bob", 1)
	if got := f.sees("people_you_may_know", "bob"); len(got) != 0 {
		t.Errorf("kid blocked bob: %v", got)
	}
}
