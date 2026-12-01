package rank

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/timurcravtov/walrus/internal/domain"
	"github.com/timurcravtov/walrus/internal/ingest"
	"github.com/timurcravtov/walrus/internal/recommend"
	"github.com/timurcravtov/walrus/internal/schema"
)

const circleSchema = `version: 1
entities:
  user:
    key: id
    attributes: { groups: { type: set, of: string, optional: true } }
  note:
    key: id
    audience:
      owner: author_id
      visibility: seen_by
      levels:
        public: everyone
        friends: friends
        wider: { relation: friends, hops: 2 }
        followers: followers
        following: { relation: followers, direction: from_owner }
        close: mutuals
        group: { shares: group_id, with: "$user.groups" }
        picked: [ { list: shared_with }, friends ]
        me: owner
      except: [blocked]
    attributes:
      title:       { type: string }
      author_id:   { type: ref, entity: user }
      seen_by:     { type: categorical, optional: true }
      group_id:    { type: string, optional: true }
      shared_with: { type: set, of: string, optional: true }
      tags:        { type: set, of: string }
interactions:
  like:     { weight: 1, target: note }
  befriend: { weight: 0, target: user }
  unfriend: { weight: 0, target: user }
  follow:   { weight: 0, target: user }
  trust:    { weight: 0, target: user }
  block:    { kind: negative, weight: -1, target: user }
relations:
  friends:   { via: befriend, mode: symmetric, ends: [unfriend] }
  followers: { via: follow }
  mutuals:   { via: trust, mode: mutual }
  blocked:   { via: block }
similarity:
  note: [ { on: tags, metric: jaccard, weight: 1 } ]
signals:
  content:    { type: item_neighbors, for: [note], default: 1 }
  popular:    { type: global_count, for: [note], of: [like], default: 1 }
  by_friends: { type: related_activity, for: [note], relation: friends, of: [like], default: 1 }
  in_common:  { type: mutual_connections, for: [user], relation: friends, default: 1 }
constraints:
  - { id: by_my_friends, for: [note], require: { related: friends, to: author_id } }
  - { id: not_self, for: [user], exclude: { in_seed: true } }
  - { id: not_friend, for: [user], exclude: { related: friends } }
recommenders:
  all:      { for: [note], seed: none, signals: [popular], constraints: [] }
  mine:     { for: [note], seed: user, signals: [content, popular], constraints: [] }
  friends:  { for: [note], seed: user, signals: [popular], constraints: [by_my_friends] }
  liked:    { for: [note], seed: user, signals: [by_friends], constraints: [], candidates: [ { source: related, signal: by_friends } ] }
  like_it:  { for: [note], seed: item, signals: [content], constraints: [] }
  group:    { for: [note], seed: users, signals: [popular], constraints: [] }
  meet:     { for: [user], seed: user, signals: [in_common], constraints: [not_self, not_friend], candidates: [ { source: mutuals, signal: in_common } ] }
recommendable: [note, user]
`

func note(id, author, seenBy string, more ...any) ingest.Raw {
	a := map[string]any{"title": "Title " + id, "author_id": author, "tags": g("t")}
	if seenBy != "" {
		a["seen_by"] = seenBy
	}
	for i := 0; i < len(more); i += 2 {
		a[more[i].(string)] = more[i+1]
	}
	return ingest.Raw{Entity: "note", ID: id, Attributes: a}
}

func member(id string, groups ...any) ingest.Raw {
	return ingest.Raw{Entity: "user", ID: id, Attributes: map[string]any{"groups": groups}}
}

// did sends an event that happened so many minutes ago.
func (f *fixture) did(user, what, target string, ago int) {
	f.t.Helper()
	f.events(ingest.RawInteraction{User: user, Type: what, Target: target, TS: time.Now().UTC().Add(-time.Duration(ago) * time.Minute).Format(time.RFC3339)})
}

func (f *fixture) sees(recommender, user string) []string {
	f.t.Helper()
	return sorted(ids(f.must(recommend.Request{Recommender: recommender, User: user, Limit: 100})))
}

func circle(t *testing.T) *fixture {
	f := engineText(t, circleSchema)
	f.entities([]ingest.Raw{
		member("ann"), member("bob", "g1"), member("cat"), member("dan", "g1", "g2"), member("eve"),
		note("pub", "ann", "public"), note("fri", "ann", "friends"), note("wide", "ann", "wider"), note("fol", "ann", "followers"),
		note("fng", "ann", "following"), note("close", "ann", "close"), note("grp", "ann", "group", "group_id", "g1"),
		note("pick", "ann", "picked", "shared_with", g("eve")), note("priv", "ann", "me"),
		note("unset", "ann", ""), note("odd", "ann", "no_such_level"),
	})
	return f
}

func TestAnItemIsSeenOnlyByThoseItsLevelAdmits(t *testing.T) {
	f := circle(t)
	f.did("ann", "befriend", "bob", 50) // ann and bob are friends
	f.did("cat", "befriend", "bob", 50) // cat is a friend of a friend
	f.did("dan", "follow", "ann", 50)   // dan follows ann
	f.did("ann", "follow", "cat", 50)   // ann follows cat
	f.did("eve", "trust", "ann", 50)    // one-sided
	f.did("ann", "trust", "dan", 50)
	f.did("dan", "trust", "ann", 50) // both sides

	for who, want := range map[string][]string{
		"ann": {"close", "fng", "fol", "fri", "grp", "odd", "pick", "priv", "pub", "unset", "wide"}, // the owner sees everything
		"bob": {"fri", "grp", "pick", "pub", "wide"},
		"cat": {"fng", "pub", "wide"},
		"dan": {"close", "fol", "grp", "pub"},
		"eve": {"pick", "pub"},
		"":    {"pub"}, // nobody in particular
		"new": {"pub"}, // a user the engine has never heard of
	} {
		if got := f.sees("all", who); !slices.Equal(got, want) {
			t.Errorf("%q sees %v, want %v", who, got, want)
		}
	}
}

func TestAnAudienceHoldsOnEveryRoute(t *testing.T) {
	f := circle(t)
	f.did("cat", "like", "priv", 5) // cat liked it before it was made private
	f.did("bob", "like", "priv", 5)
	f.did("cat", "befriend", "bob", 50)
	for _, rec := range []string{"all", "mine", "liked"} {
		if got := f.sees(rec, "cat"); slices.Contains(got, "priv") {
			t.Errorf("%s shows cat a private note: %v", rec, got)
		}
	}
	// a seed the viewer may not see is no seed, and is never named
	res := f.must(recommend.Request{Recommender: "like_it", User: "cat", Item: "priv", Limit: 100})
	for _, it := range res.Items {
		if it.ID == "priv" || strings.Contains(it.Reason, "Title priv") {
			t.Errorf("%+v", it)
		}
	}
	mine := f.must(recommend.Request{Recommender: "mine", User: "cat", Limit: 100})
	for _, it := range mine.Items {
		for _, row := range f.breakdown(mine, it.ID).Breakdown {
			if strings.Contains(row.Because, "Title priv") {
				t.Errorf("%s is explained by a note cat may not see: %q", it.ID, row.Because)
			}
		}
	}
	// the request cannot widen it either
	wide := &schema.Condition{Any: []schema.Condition{{Attribute: "seen_by", Equals: "me"}, {Attribute: "seen_by", Equals: "public"}}}
	if got := ids(f.must(recommend.Request{Recommender: "all", User: "cat", Filter: wide, Limit: 100})); !slices.Equal(got, []string{"pub"}) {
		t.Errorf("a filter showed %v", got)
	}
}

func TestAGroupSeesOnlyWhatEveryMemberMay(t *testing.T) {
	f := circle(t)
	got := ids(f.must(recommend.Request{Recommender: "group", Users: []string{"bob", "dan"}, Limit: 100}))
	if !slices.Equal(sorted(got), []string{"grp", "pub"}) {
		t.Errorf("bob and dan share only group g1: %v", got)
	}
	got = ids(f.must(recommend.Request{Recommender: "group", Users: []string{"bob", "eve"}, Limit: 100}))
	if !slices.Equal(sorted(got), []string{"pub"}) {
		t.Errorf("eve is in no group: %v", got)
	}
}

func TestFriendshipsStartEndAndStartAgain(t *testing.T) {
	f := circle(t)
	has := func() bool { return slices.Contains(f.sees("all", "bob"), "fri") }
	for _, step := range []struct {
		do   func()
		want bool
	}{
		{func() {}, false},
		{func() { f.did("bob", "befriend", "ann", 50) }, true}, // either side can start it
		{func() { f.did("ann", "unfriend", "bob", 40) }, false},
		{func() { f.did("ann", "befriend", "bob", 45) }, false}, // an older event that arrives late does not undo it
		{func() { f.did("ann", "befriend", "bob", 30) }, true},
		{func() { // deleting the events ends it too
			for _, u := range []string{"ann", "bob"} {
				if _, err := f.ing.DeleteInteractions(context.Background(), u, []string{"befriend"}, "", ""); err != nil {
					t.Fatal(err)
				}
			}
		}, false},
	} {
		step.do()
		if has() != step.want {
			t.Fatalf("bob sees the friends-only note = %v, want %v", has(), step.want)
		}
	}
}

func TestABlockWorksBothWaysAndBeatsEverythingButOwnership(t *testing.T) {
	f := circle(t)
	f.did("ann", "befriend", "bob", 50)
	f.did("bob", "block", "ann", 10)
	if got := f.sees("all", "bob"); len(got) != 0 {
		t.Errorf("bob blocked ann and still sees %v", got)
	}
	f.did("ann", "block", "cat", 10)
	if got := f.sees("all", "cat"); len(got) != 0 {
		t.Errorf("ann blocked cat, who still sees %v", got)
	}
	if got := f.sees("all", "ann"); len(got) != 11 {
		t.Errorf("ann sees her own notes whatever happens: %v", got)
	}
}

func TestAFeedOfFriendsAndWhatTheyLiked(t *testing.T) {
	f := circle(t)
	f.entities([]ingest.Raw{note("by_bob", "bob", "public"), note("by_eve", "eve", "public")})
	f.did("ann", "befriend", "bob", 50)
	if got := f.sees("friends", "ann"); !slices.Equal(got, []string{"by_bob"}) {
		t.Errorf("only friends' notes: %v", got)
	}
	f.did("bob", "like", "by_eve", 5)
	f.did("dan", "like", "by_bob", 5) // not a friend
	res := f.must(recommend.Request{Recommender: "liked", User: "ann"})
	if !slices.Equal(ids(res), []string{"by_eve"}) {
		t.Fatalf("what friends liked: %v", ids(res))
	}
	if r := res.Items[0].Reason; !strings.Contains(r, "1 person") || strings.Contains(r, "bob") {
		t.Errorf("reason = %q: a number, never a name", r)
	}
}

func TestPeopleYouMayKnow(t *testing.T) {
	f := circle(t)
	f.did("ann", "befriend", "bob", 50)
	f.did("ann", "befriend", "cat", 50)
	f.did("dan", "befriend", "bob", 50)
	f.did("dan", "befriend", "cat", 50)
	f.did("eve", "befriend", "bob", 50)
	f.did("bob", "befriend", "cat", 50)
	res := f.must(recommend.Request{Recommender: "meet", User: "ann"})
	if !slices.Equal(ids(res), []string{"dan", "eve"}) {
		t.Errorf("dan shares two friends with ann, eve one; friends and ann herself are left out: %v", ids(res))
	}
	if r := res.Items[0].Reason; r != "2 mutual connections" {
		t.Errorf("reason = %q", r)
	}
}

func TestAudienceAndRelationMistakesAreRefused(t *testing.T) {
	for old, bad := range map[string][2]string{
		"owner: author_id":          {"owner: title", "must be a ref"},
		"visibility: seen_by":       {"visibility: tags", "categorical or string"},
		"public: everyone":          {"public: nobody", "not a declared relation"},
		"{ list: shared_with }":     {"{ list: title }", "must be a set"},
		`with: "$user.groups"`:      {`with: "$user.nothing"`, "not an attribute of user"},
		"except: [blocked]":         {"except: [enemies]", "not a declared relation"},
		"{ via: follow }":           {"{ via: like }", "target: user"},
		"mode: symmetric":           {"mode: sideways", "mode must be"},
		"hops: 2":                   {"hops: 9", "hops is 1 or 2"},
		"related: friends, to:":     {"related: foes, to:", "not a declared relation"},
		"to: author_id":             {"to: title", "ref to user"},
		"direction: from_owner":     {"direction: up", "to_owner or from_owner"},
		"relation: friends, of:":    {"relation: foes, of:", "not a declared relation"},
		"picked: [":                 {"picked: [ {}, ", "a grant is"},
		"    audience:\n":           {"    audience:\n      who: owner\n", "either who"},
		"      owner: author_id\n":  {"", "owner is required"},
		"relation: friends, hops: ": {"relation: friends, direction: to_owner, hops: ", "goes both ways"},
	} {
		text := strings.Replace(circleSchema, old, bad[0], 1)
		if text == circleSchema {
			t.Fatalf("test setup: %q not found", old)
		}
		res := schema.NewService().Load([]byte(text), schema.LoadOptions{})
		if res.OK || !strings.Contains(fmt.Sprint(res.Errors), bad[1]) {
			t.Errorf("%q -> %q: ok=%v %v, want %q", old, bad[0], res.OK, res.Errors, bad[1])
		}
	}
}

func TestLooseningWhoMaySeeNeedsConfirming(t *testing.T) {
	svc := schema.NewService()
	if res := svc.Load([]byte(circleSchema), schema.LoadOptions{}); !res.OK {
		t.Fatal(res.Errors)
	}
	for _, change := range [][2]string{{"friends: friends\n", "friends: everyone\n"}, {"      except: [blocked]\n", ""}, {"mode: mutual", "mode: symmetric"}} {
		res := svc.Load([]byte(strings.Replace(circleSchema, change[0], change[1], 1)), schema.LoadOptions{})
		if !res.NeedsConfirm {
			t.Errorf("%q went through without confirming: %+v", change[0], res)
		}
	}
	if res := svc.Load([]byte(strings.Replace(circleSchema, "default: 1", "default: 2", 1)), schema.LoadOptions{}); !res.OK {
		t.Errorf("an ordinary change should not need it: %+v", res)
	}
}

func TestAnExperimentCannotChangeWhoSeesWhat(t *testing.T) {
	for _, path := range []string{"entities.note.audience.levels.friends", "relations.friends.mode"} {
		if tier := schema.PathTier(path); tier != schema.TierT0 {
			t.Errorf("%s is %s", path, tier)
		}
	}
}

// Two viewers must never share a cached answer, whatever characters their ids hold.
func TestCachedAnswersAreNotSharedBetweenViewers(t *testing.T) {
	a := recommend.RankInput{Recommender: "r", User: `a|user|"b"`}
	b := recommend.RankInput{Recommender: "r", User: "a", Seed: recommend.Seed{Kind: "user", Item: domain.EntityID("b")}}
	if snapshotKey(a, 1) == snapshotKey(b, 1) {
		t.Error("two requests share a key")
	}
	f := circle(t)
	if got := f.sees("all", "ann"); len(got) != 11 {
		t.Fatal(got)
	}
	if got := f.sees("all", "eve"); len(got) != 2 {
		t.Errorf("eve got %v", got)
	}
}
