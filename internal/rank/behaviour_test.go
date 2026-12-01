package rank

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/timurcravtov/walrus/internal/ingest"
	"github.com/timurcravtov/walrus/internal/recommend"
	"github.com/timurcravtov/walrus/internal/schema"
)

// clipSchema is a small schema the tests below add one section to.
const clipSchema = `version: 1
entities:
  user: { key: id, attributes: { age: { type: int, optional: true }, tz: { type: string, optional: true }, personal: { type: bool, optional: true }, budget: { type: float, optional: true } } }
  clip:
    key: id
    lifecycle: { created: created_at, starts: starts_at, expires: expires_at, active: { attribute: status, in: [active] } }
    attributes:
      tags:       { type: set, of: string }
      topic:      { type: categorical }
      energy:     { type: float, range: [0, 1] }
      price:      { type: float, optional: true }
      promo:      { type: bool, optional: true }
      status:     { type: categorical }
      created_at: { type: timestamp }
      starts_at:  { type: timestamp, optional: true }
      expires_at: { type: timestamp, optional: true }
      event_at:   { type: timestamp, optional: true }
interactions:
  view:    { weight: 1, half_life: 1d }
  like:    { weight: 4, half_life: 30d }
  dislike: { weight: -5 }
  shown:   { kind: exposure }
similarity:
  clip: [ { on: tags, metric: jaccard, weight: 1 } ]
  user: [ { via: interactions, metric: cosine } ]
recommendable: clip
`

func clips(t *testing.T, section string) *fixture { return engineText(t, clipSchema+section) }

func clip(id, tag string, more ...any) ingest.Raw {
	a := map[string]any{"tags": g(tag), "topic": tag, "energy": 0.5, "status": "active", "created_at": "2026-01-01T00:00:00Z"}
	for i := 0; i < len(more); i += 2 {
		a[more[i].(string)] = more[i+1]
	}
	return ingest.Raw{Entity: "clip", ID: id, Attributes: a}
}

func in(d time.Duration) string { return time.Now().UTC().Add(d).Format(time.RFC3339) }

func (f *fixture) scores(req recommend.Request) map[string]float64 {
	f.t.Helper()
	if req.Recommender == "" {
		req.Recommender = "default"
	}
	if req.Limit == 0 {
		req.Limit = 100
	}
	out := map[string]float64{}
	for _, it := range f.must(req).Items {
		out[it.ID] = it.Score
	}
	return out
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

const day = 24 * time.Hour

// ---- lifecycle and time

func TestOnlyLiveItemsAreListed(t *testing.T) {
	f := clips(t, "signals: { recent: { type: age_decay, half_life: 5d, default: 1 } }")
	f.entities([]ingest.Raw{
		clip("ok", "a"), clip("sold", "a", "status", "sold"),
		clip("over", "a", "expires_at", in(-time.Hour)), clip("still", "a", "expires_at", in(time.Hour)),
		clip("later", "a", "starts_at", in(time.Hour)), clip("begun", "a", "starts_at", in(-time.Hour)),
	})
	if got := f.sees("default", "u"); !slices.Equal(got, []string{"begun", "ok", "still"}) {
		t.Errorf("%v", got)
	}
}

func TestNowInConditions(t *testing.T) {
	f := clips(t, `signals: { soon: { type: upcoming, on: event_at, half_life: 1d, default: 1, normalise: none } }
constraints:
  - { require: { all: [ { attribute: event_at, gte: "$now" }, { attribute: event_at, lt: "$now + 7d" } ] } }`)
	f.entities([]ingest.Raw{
		clip("past", "a", "event_at", in(-time.Hour)), clip("today", "a", "event_at", in(time.Hour)), clip("tomorrow", "a", "event_at", in(day)),
		clip("far", "a", "event_at", in(8*day)), clip("none", "a"),
	})
	res := f.must(recommend.Request{Recommender: "default", User: "u"})
	if !slices.Equal(ids(res), []string{"today", "tomorrow"}) {
		t.Fatalf("this week's, soonest first: %v", ids(res))
	}
	if s := res.Items[1].Score; math.Abs(s-0.5) > 0.01 {
		t.Errorf("a day away at a half life of a day = %v", s)
	}
	if r := res.Items[1].Reason; !strings.HasPrefix(r, "In 2") {
		t.Errorf("reason = %q", r)
	}
}

func TestTimeInExpressions(t *testing.T) {
	f := clips(t, `signals: { recent: { type: age_decay, half_life: 5d, default: 1 } }
constraints:
  - { require: { expr: "age < days(30) || $item.promo" } }
  - { exclude: { expr: "$item.event_at - $now < hours(2)" } }`)
	f.entities([]ingest.Raw{
		clip("new", "a", "created_at", in(-day)), clip("old", "a"), clip("old_promo", "a", "promo", true),
		clip("too_soon", "a", "created_at", in(-day), "event_at", in(time.Hour)), clip("fine", "a", "created_at", in(-day), "event_at", in(3*time.Hour)),
	})
	if got := f.sees("default", "u"); !slices.Equal(got, []string{"fine", "new", "old_promo"}) {
		t.Errorf("%v", got)
	}
}

func TestAFutureDateIsNotFresherThanNow(t *testing.T) {
	f := clips(t, "signals: { recent: { type: age_decay, half_life: 1d, default: 1, normalise: none } }")
	f.entities([]ingest.Raw{clip("now", "a", "created_at", in(0)), clip("future", "a", "created_at", in(30*day))})
	s := f.scores(recommend.Request{User: "u"})
	if s["future"] > 1 || math.Abs(s["future"]-s["now"]) > 0.01 {
		t.Errorf("%v", s)
	}
}

func TestBadTimeOperandsAreRefused(t *testing.T) {
	for cond, want := range map[string]string{
		`{ attribute: event_at, gt: "$now + soon" }`:                                        "$now plus or minus",
		`{ attribute: price, gt: "$now" }`:                                                  "compares with a timestamp",
		`{ expr: "$item.nothing > 1" }`:                                                     "not an attribute",
		`{ any: [] }`:                                                                       "at least one",
		`{ any: [ { attribute: price, gt: 1 } ], attribute: price }`:                        "one test",
		`{ not: { attribute: price, gt: 1, when: "$user.age > 3" } }`:                       "outermost",
		`{ not: { not: { not: { not: { not: { not: { attribute: price, gt: 1 } } } } } } }`: "at most 5 deep",
	} {
		res := schema.NewService().Load([]byte(clipSchema+"signals: { p: { type: global_count, default: 1 } }\nconstraints: [ { require: "+cond+" } ]"), schema.LoadOptions{})
		if res.OK || !strings.Contains(fmt.Sprint(res.Errors), want) {
			t.Errorf("%s: ok=%v %v, want %q", cond, res.OK, res.Errors, want)
		}
	}
}

// ---- filters

func TestCombinedConditionsAndWhatMissingMeans(t *testing.T) {
	items := []ingest.Raw{
		clip("cheap", "a", "price", 5.0), clip("dear", "a", "price", 50.0), clip("free", "b", "price", 99.0, "promo", true), clip("unpriced", "c"),
	}
	for _, c := range []struct {
		name, constraint string
		budget           any
		want             []string
	}{
		{"any", `require: { any: [ { attribute: price, lte: 10 }, { attribute: promo, equals: true } ] }`, nil, []string{"cheap", "free"}},
		{"all", `require: { all: [ { attribute: price, gt: 10 }, { attribute: topic, in: [a, c] } ] }`, nil, []string{"dear"}},
		{"not", `require: { not: { attribute: topic, equals: a } }`, nil, []string{"free", "unpriced"}},
		{"literal bound", `exclude: { attribute: price, gte: 50 }`, nil, []string{"cheap", "unpriced"}},
		{"computed bound", `exclude: { attribute: price, gt: "$user.budget * 2" }`, 10.0, []string{"cheap", "unpriced"}},
		{"computed bound without the value", `exclude: { attribute: price, gt: "$user.budget * 2" }`, nil, []string{"cheap", "dear", "free", "unpriced"}},
		{"missing keeps", `require: { attribute: price, lte: "$user.budget" }`, nil, []string{"cheap", "dear", "free", "unpriced"}},
		{"missing drops", `require: { attribute: price, lte: "$user.budget" }, on_missing: drop`, nil, []string{}},
		{"missing drops an exclude too", `exclude: { attribute: price, gt: "$user.budget" }, on_missing: drop`, nil, []string{}},
		{"known is not missing", `require: { attribute: price, lte: "$user.budget" }, on_missing: drop`, 10.0, []string{"cheap"}},
		{"one true part decides", `require: { any: [ { attribute: promo, equals: true }, { attribute: price, lte: "$user.budget" } ] }, on_missing: drop`, nil, []string{"free"}},
		{"null guard off", `exclude: { attribute: price, gt: 10, when: "$user.budget != null" }`, nil, []string{"cheap", "dear", "free", "unpriced"}},
		{"null guard on", `exclude: { attribute: price, gt: 10, when: "$user.budget != null" }`, 1.0, []string{"cheap", "unpriced"}},
	} {
		f := clips(t, "signals: { p: { type: global_count, default: 1 } }\nconstraints: [ { "+c.constraint+" } ]")
		f.entities(items)
		if c.budget != nil {
			f.entities([]ingest.Raw{{Entity: "user", ID: "u", Attributes: map[string]any{"budget": c.budget}}})
		}
		if got := f.sees("default", "u"); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

func TestARequestFilterNarrowsAndIsChecked(t *testing.T) {
	f := clips(t, `signals: { p: { type: global_count, default: 1 } }
constraints: [ { exclude: { attribute: topic, equals: hidden } } ]
recommenders: { top: { for: [clip], seed: none, signals: [p], candidates: [ { source: popular, cap: 2 } ] } }`)
	f.entities([]ingest.Raw{clip("a1", "a", "price", 1.0), clip("a2", "a", "price", 9.0), clip("b1", "b", "price", 1.0), clip("x", "hidden", "price", 1.0)})
	for i := range 5 {
		for n, id := range []string{"a1", "a2", "x", "b1"} {
			if i > n {
				f.did(fmt.Sprint("u", i), "like", id, 1)
			}
		}
	}
	ask := func(filter string) (*recommend.Response, error) {
		var c schema.Condition
		if err := json.Unmarshal([]byte(filter), &c); err != nil {
			t.Fatalf("%s: %v", filter, err)
		}
		return f.recommend(recommend.Request{Recommender: "top", Filter: &c})
	}
	// b1 is the least popular: the source's cap of 2 must be spent on what passes the filter
	for filter, want := range map[string][]string{
		`{"attribute":"topic","equals":"b"}`:         {"b1"},
		`{"attribute":"topic","in":["b","hidden"]}`:  {"b1"},
		`{"attribute":"price","lt":5}`:               {"a1", "b1"},
		`{"not":{"attribute":"topic","equals":"a"}}`: {"b1"},
		`{"any":[{"attribute":"topic","equals":"b"},{"all":[{"attribute":"topic","equals":"a"},{"attribute":"price","gt":5}]}]}`: {"a2", "b1"},
		`{"interacted":["like"]}`: {}, // no user to ask about: a filter leaves out what it cannot decide
	} {
		res, err := ask(filter)
		if err != nil || !slices.Equal(sorted(ids(res)), want) {
			t.Errorf("%s: %v %v, want %v", filter, ids(res), err, want)
		}
	}
	for _, bad := range []string{`{"attribute":"nothing","equals":1}`, `{"attribute":"topic"}`, `{}`, `{"attribute":"topic","equals":"$seed.topic"}`, `{"interacted":["nothing"]}`} {
		if _, err := ask(bad); err == nil || !strings.Contains(err.Error(), "filter") {
			t.Errorf("%s: %v", bad, err)
		}
	}
}

// ---- paging

func pagedEngine(t *testing.T) *fixture {
	f := clips(t, `signals: { recent: { type: age_decay, half_life: 30d, default: 1 }, p: { type: global_count, default: 0.5 } }
constraints: [ { exclude: { interacted: [dislike] } } ]
recommenders: { feed: { for: [clip], seed: user, signals: [recent, p], limit: { default: 4, max: 8 } } }`)
	var raws []ingest.Raw
	for i := range 10 {
		raws = append(raws, clip(fmt.Sprintf("c%d", i), "a", "created_at", in(-time.Duration(i)*day)))
	}
	f.entities(raws)
	return f
}

func (f *fixture) page(res *recommend.Response, limit int) (*recommend.Response, error) {
	return f.recommend(recommend.Request{Recommender: "feed", User: "u", Cursor: res.NextCursor, Limit: limit})
}

func TestPagesContinueOneList(t *testing.T) {
	f := pagedEngine(t)
	res := f.must(recommend.Request{Recommender: "feed", User: "u"})
	var all []string
	rec := res.RecID
	for {
		for _, it := range res.Items {
			all = append(all, it.ID)
			if it.Reason == "" {
				t.Errorf("%s has no reason", it.ID)
			}
			if b := f.breakdown(res, it.ID); b.Position != len(all) {
				t.Errorf("%s is at %d, want %d", it.ID, b.Position, len(all))
			}
		}
		if res.RecID != rec {
			t.Errorf("a page changed the list: %s, %s", rec, res.RecID)
		}
		if res.NextCursor == "" {
			break
		}
		// new favourites in between must not shuffle or repeat anything
		f.did("someone", "like", "c9", 1)
		var err error
		if res, err = f.page(res, 0); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"c0", "c1", "c2", "c3", "c4", "c5", "c6", "c7", "c8", "c9"}
	if !slices.Equal(all, want) {
		t.Errorf("%v", all)
	}
}

func TestLaterPagesLeaveOutWhatMayNoLongerBeShown(t *testing.T) {
	f := pagedEngine(t)
	res := f.must(recommend.Request{Recommender: "feed", User: "u", Limit: 2})
	f.did("u", "dislike", "c2", 1)
	if _, err := f.ing.DeleteEntity(context.Background(), "clip", "c3"); err != nil {
		t.Fatal(err)
	}
	f.entities([]ingest.Raw{clip("c4", "a", "status", "sold")})
	next, err := f.page(res, 3)
	if err != nil || !slices.Equal(ids(next), []string{"c5", "c6", "c7"}) {
		t.Errorf("%v %v", next, err)
	}
	// the same cursor again gives the same page
	if again, err := f.page(res, 3); err != nil || !slices.Equal(ids(again), ids(next)) {
		t.Errorf("%v %v", again, err)
	}
	if big, _ := f.page(res, 100); len(big.Items) > 8 {
		t.Errorf("a page is held to limit.max: %d", len(big.Items))
	}
	// when all that is left may not be shown, there is no next page to ask for
	last, _ := f.page(res, 4) // c5..c8
	f.did("u", "dislike", "c9", 1)
	last, err = f.page(res, 4)
	if err != nil || last.NextCursor != "" {
		t.Errorf("next = %q, %v", last.NextCursor, err)
	}
}

func TestCursorMisuse(t *testing.T) {
	f := pagedEngine(t)
	res := f.must(recommend.Request{Recommender: "feed", User: "u"})
	for name, c := range map[string]struct {
		req  recommend.Request
		code string
	}{
		"garbage":        {recommend.Request{Recommender: "feed", User: "u", Cursor: "!!"}, "validation_error"},
		"unknown list":   {recommend.Request{Recommender: "feed", User: "u", Cursor: "cmVjX3g6NA"}, "cursor_expired"},
		"another user":   {recommend.Request{Recommender: "feed", User: "v", Cursor: res.NextCursor}, "cursor_mismatch"},
		"no user":        {recommend.Request{Recommender: "feed", Cursor: res.NextCursor}, "cursor_mismatch"},
		"changed knobs":  {recommend.Request{Recommender: "feed", User: "u", Cursor: res.NextCursor, Knobs: map[string]float64{"k": 1}}, "validation_error"},
		"changed filter": {recommend.Request{Recommender: "feed", User: "u", Cursor: res.NextCursor, Filter: &schema.Condition{}}, "validation_error"},
	} {
		_, err := f.recommend(c.req)
		if e, ok := err.(*recommend.Error); !ok || e.Code != c.code {
			t.Errorf("%s: %v, want %s", name, err, c.code)
		}
	}
	if r := f.sch.Load([]byte(clipSchema+"signals: { recent: { type: age_decay, half_life: 30d, default: 1 } }\nrecommenders: { feed: { for: [clip], seed: user, signals: [recent] } }"), schema.LoadOptions{ConfirmBreaking: true}); !r.OK {
		t.Fatal(r.Errors)
	}
	if _, err := f.page(res, 0); err == nil || err.(*recommend.Error).Status != 410 {
		t.Errorf("a list ranked by another schema: %v", err)
	}
}

func TestADeletedUsersListsAreForgotten(t *testing.T) {
	f := pagedEngine(t)
	res := f.must(recommend.Request{Recommender: "feed", User: "u"})
	f.svc.Forget("clip", "c0")
	if _, err := f.svc.ExplainRec(res.RecID, "c0"); err == nil {
		t.Error("a deleted item can still be explained")
	}
	if _, err := f.svc.ExplainRec(res.RecID, "c1"); err != nil {
		t.Errorf("the rest of the list stays: %v", err)
	}
	f.svc.Forget("user", "u")
	if _, err := f.page(res, 0); err == nil {
		t.Error("a deleted user's list can still be paged")
	}
}

// ---- deletion

func TestDeletingAUserRemovesTheirInfluence(t *testing.T) {
	f := clips(t, "signals: { p: { type: global_count, default: 1, normalise: none } }")
	f.entities([]ingest.Raw{clip("x", "a"), {Entity: "user", ID: "u", Attributes: map[string]any{}}})
	f.did("u", "like", "x", 1)
	f.did("v", "like", "x", 1)
	before := f.scores(recommend.Request{User: "w"})["x"]
	n, err := f.ing.DeleteEntity(context.Background(), "user", "u")
	if err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
	if after := f.scores(recommend.Request{User: "w"})["x"]; !near(before, math.Log1p(2)) || !near(after, math.Log1p(1)) {
		t.Errorf("%v then %v", before, after)
	}
	if _, err := f.ing.DeleteEntity(context.Background(), "user", "u"); err == nil {
		t.Error("deleting twice should say there is nothing")
	}
	if _, err := f.ing.DeleteInteractions(context.Background(), "", []string{"like"}, "", ""); err == nil {
		t.Error("deleting every like of everyone must not be one call away")
	}
	if n, err := f.ing.DeleteInteractions(context.Background(), "v", []string{"like"}, "x", ""); n != 1 || err != nil {
		t.Errorf("unlike = %d %v", n, err)
	}
}

// ---- privacy

const optOutSection = `signals:
  content: { type: item_neighbors, default: 1 }
  crowd:   { type: user_neighbors, normalise: none, default: 1 }
  p:       { type: global_count, default: 1 }
constraints: [ { id: hidden, exclude: { interacted: [dislike] } } ]
recommenders:
  home:  { for: [clip], seed: user, signals: [content] }
  plain: { for: [clip], seed: none, signals: [p] }
  like:  { for: [clip], seed: item, signals: [crowd], blend_user: 1 }
privacy: { opt_out: { attribute: personal, equals: false, use: plain } }`

// "More like this" is not a profile, but mixing the user's own taste into it is.
func TestOptingOutKeepsTasteOutOfOtherSeedsToo(t *testing.T) {
	f := clips(t, optOutSection)
	f.entities([]ingest.Raw{clip("x", "a"), clip("y", "a"), clip("z", "b"), clip("seed", "c"), {Entity: "user", ID: "out", Attributes: map[string]any{"personal": false}}})
	for _, u := range []string{"out", "in", "like_minded"} {
		f.did(u, "like", "x", 1)
	}
	f.did("like_minded", "like", "z", 1)
	if s := f.scores(recommend.Request{Recommender: "like", User: "in", Item: "seed"}); !(s["z"] > 0) {
		t.Fatalf("control: the user's own taste joins the seed: %v", s)
	}
	if s := f.scores(recommend.Request{Recommender: "like", User: "out", Item: "seed"}); s["z"] != 0 {
		t.Errorf("a user who opted out was profiled: %v", s)
	}
}

func TestOptingOutTurnsProfilingOff(t *testing.T) {
	f := clips(t, optOutSection)
	f.entities([]ingest.Raw{clip("x", "a"), clip("y", "a"), clip("z", "b"),
		{Entity: "user", ID: "out", Attributes: map[string]any{"personal": false}}, {Entity: "user", ID: "in", Attributes: map[string]any{"personal": true}}})
	for _, u := range []string{"out", "in"} {
		f.did(u, "like", "x", 1)
		f.did(u, "dislike", "z", 1)
	}
	out := f.must(recommend.Request{Recommender: "home", User: "out"})
	if out.Used != "plain" || out.Recommender != "home" {
		t.Errorf("used = %s", out.Used)
	}
	if slices.Contains(ids(out), "z") {
		t.Error("opting out of profiling does not bring back what the user hid")
	}
	if in := f.must(recommend.Request{Recommender: "home", User: "in"}); in.Used != "home" {
		t.Errorf("used = %s", in.Used)
	}
	if anon := f.must(recommend.Request{Recommender: "home", User: "unknown"}); anon.Used != "home" {
		t.Errorf("nobody said no: %s", anon.Used)
	}
}

// ---- taste

func TestTasteIsSignedWeightedAndFades(t *testing.T) {
	f := clips(t, `signals: { content: { type: item_neighbors, normalise: none, default: 1 } }
knobs:
  - { id: horizon, label: h, range: [0, 1], default: 0.5, maps: { interactions.half_life_scale: "lerp(0.05, 20, x)" } }
  - { id: views, label: v, range: [0, 10], default: 1, maps: { interactions.view.weight_scale: "x" } }`)
	f.entities([]ingest.Raw{clip("liked", "a"), clip("a2", "a"), clip("viewed", "b"), clip("b2", "b"), clip("hated", "c"), clip("c2", "c"), clip("old", "d"), clip("d2", "d"), clip("other", "e")})
	f.did("u", "like", "liked", 1)
	f.did("u", "view", "viewed", 60*24) // a day: half
	f.did("u", "view", "old", 60*24*30)
	f.did("u", "dislike", "hated", 1)
	s := f.scores(recommend.Request{User: "u"})
	if !(s["a2"] > s["b2"] && s["b2"] > s["d2"] && s["d2"] >= s["other"] && s["other"] > s["c2"]) {
		t.Errorf("a like beats a view beats an old view beats nothing beats a dislike: %v", s)
	}
	if s["c2"] >= 0 {
		t.Errorf("what is like a disliked item is pushed down: %v", s["c2"])
	}
	short := f.scores(recommend.Request{User: "u", Knobs: map[string]float64{"horizon": 0}})
	long := f.scores(recommend.Request{User: "u", Knobs: map[string]float64{"horizon": 1}})
	if !(long["b2"] > short["b2"] && long["d2"] > short["d2"]) {
		t.Errorf("a longer memory should raise older taste: %v then %v", short, long)
	}
	if more := f.scores(recommend.Request{User: "u", Knobs: map[string]float64{"views": 10}}); more["b2"] <= s["b2"] {
		t.Errorf("counting views more should raise what was viewed: %v then %v", s["b2"], more["b2"])
	}
	if builds := f.ranks.builds.Load(); builds != 1 {
		t.Errorf("%d snapshots: these knobs only re-score", builds)
	}
}

func TestTheHorizonMovesPeopleLikeYouToo(t *testing.T) {
	f := clips(t, `signals: { crowd: { type: user_neighbors, normalise: none, default: 1 } }
knobs: [ { id: horizon, label: h, range: [0, 1], maps: { interactions.half_life_scale: "lerp(0.05, 20, x)" } } ]`)
	f.entities([]ingest.Raw{clip("new", "a"), clip("old", "b"), clip("n2", "a"), clip("o2", "b")})
	f.did("u", "view", "new", 1)
	f.did("u", "view", "old", 60*24*5)
	f.did("likes_new", "like", "new", 1)
	f.did("likes_new", "like", "n2", 1)
	f.did("likes_old", "like", "old", 1)
	f.did("likes_old", "like", "o2", 1)
	short := f.scores(recommend.Request{User: "u", Knobs: map[string]float64{"horizon": 0}})
	long := f.scores(recommend.Request{User: "u", Knobs: map[string]float64{"horizon": 1}})
	if !(short["n2"] > short["o2"]) || !(long["o2"] > short["o2"]) {
		t.Errorf("short memory %v, long memory %v", short, long)
	}
}

// ---- expressions over the user and the seed

func TestWeightsMayReadTheUserAndTheSeed(t *testing.T) {
	for w, want := range map[string]float64{
		"$user.age / 100": 0.3, "seed.mean.energy": 0.4, "seed.median.energy": 0.4, "0.1 * seed.size": 0.2,
		"$user.budget": 0.7, // missing: the signal keeps its own weight
	} {
		f := clips(t, `signals: { p: { type: global_count, default: 0.7 } }
recommenders: { add: { for: [clip], seed: items, signals: [p], weights: { p: "`+w+`" } } }`)
		f.entities([]ingest.Raw{clip("x", "a", "energy", 0.2), clip("y", "a", "energy", 0.6), {Entity: "user", ID: "u", Attributes: map[string]any{"age": 30.0}}})
		res := f.must(recommend.Request{Recommender: "add", User: "u", Items: []string{"x", "y"}})
		if !near(res.Weights["p"], want) {
			t.Errorf("%s = %v, want %v", w, res.Weights["p"], want)
		}
	}
}

func TestFallbacksMayReadTheUser(t *testing.T) {
	f := clips(t, `signals: { p: { type: global_count, default: 1 } }
recommenders:
  home: { for: [clip], seed: user, signals: [p], fallback: [ { when: "$user.age < 18", use: kids } ] }
  kids: { for: [clip], seed: none, signals: [p] }`)
	f.entities([]ingest.Raw{clip("x", "a"), {Entity: "user", ID: "kid", Attributes: map[string]any{"age": 10.0}}, {Entity: "user", ID: "adult", Attributes: map[string]any{"age": 40.0}}})
	for who, want := range map[string]string{"kid": "kids", "adult": "home", "unknown": "home"} {
		if got := f.must(recommend.Request{Recommender: "home", User: who}).Used; got != want {
			t.Errorf("%s: %s, want %s", who, got, want)
		}
	}
}

// ---- co-occurrence

func TestBoughtTogetherByPersonAndInOrder(t *testing.T) {
	ask := func(extra string) map[string]float64 {
		f := clips(t, `signals: { co: { type: co_occurrence, of: [like], normalise: none, default: 1, measure: count`+extra+` } }
recommenders: { with: { for: [clip], seed: item, signals: [co] } }`)
		f.entities([]ingest.Raw{clip("x", "a"), clip("y", "a"), clip("z", "a"), clip("w", "a")})
		for i := range 3 { // y before x, z soon after x, w long after x
			u := fmt.Sprint("u", i)
			f.did(u, "like", "y", 50*60)
			f.did(u, "like", "x", 48*60)
			f.did(u, "like", "z", 47*60)
			f.did(u, "like", "w", 1)
		}
		return f.scores(recommend.Request{Recommender: "with", Item: "x"})
	}
	for extra, want := range map[string]map[string]float64{
		"":                            {"y": 3, "z": 3, "w": 3},
		", group_by: user":            {"y": 3, "z": 3, "w": 3},
		", order: after":              {"y": 0, "z": 3, "w": 3},
		", order: after, window: 12h": {"y": 0, "z": 3, "w": 0},
		", window: 12h":               {"y": 3, "z": 3, "w": 0},
		", min_support: 4":            {"y": 0, "z": 0, "w": 0},
	} {
		got := ask(extra)
		for id, w := range want {
			if !near(got[id], w) {
				t.Errorf("%q: %s = %v, want %v", extra, id, got[id], w)
			}
		}
	}
}

// ---- several types

const mediaSchema = `version: 1
entities:
  user: { key: id, attributes: { share: { type: bool, optional: true } } }
  book: { key: id, attributes: { title: { type: string }, genres: { type: set, of: string, vocab: genre } } }
  film: { key: id, attributes: { title: { type: string }, genres: { type: set, of: string, vocab: genre } } }
interactions:
  read:  { weight: 1, target: book }
  watch: { weight: 1, target: film }
  hate:  { weight: -1, target: book }
similarity:
  book: [ { on: genres, metric: jaccard, weight: 1 } ]
  film: [ { on: genres, metric: jaccard, weight: 1 } ]
  user: [ { via: interactions, metric: cosine } ]
  cross: [ { between: [book, film], on: genres, metric: jaccard, weight: 1 } ]
signals:
  crowd: { type: user_neighbors, from: [book, film], normalise: none, default: 1 }
  taste: { type: item_neighbors, from: [book, film], normalise: none, default: 1 }
recommenders:
  shelf: { for: [film, book], seed: user, signals: [crowd], mix: { by: entity, shares: { film: 0.75, book: 0.25 } } }
  films: { for: [film], seed: user, signals: [crowd] }
  fits:  { for: [film], seed: user, signals: [taste] }
  like_this_book: { for: [film], seed: item, signals: [taste] }
%s
recommendable: [book, film]
`

func media(t *testing.T, extra string) *fixture {
	f := engineText(t, fmt.Sprintf(mediaSchema, extra))
	var raws []ingest.Raw
	for i := range 4 {
		genre := []string{"noir", "space"}[i%2]
		raws = append(raws,
			ingest.Raw{Entity: "book", ID: fmt.Sprint("b", i), Attributes: map[string]any{"title": fmt.Sprint("Book ", i), "genres": g(genre)}},
			ingest.Raw{Entity: "film", ID: fmt.Sprint("f", i), Attributes: map[string]any{"title": fmt.Sprint("Film ", i), "genres": g(genre)}},
			ingest.Raw{Entity: "book", ID: fmt.Sprint("same", i), Attributes: map[string]any{"title": "x", "genres": g("none")}},
		)
	}
	f.entities(raws)
	f.did("u", "read", "b0", 1)
	f.did("v", "read", "b0", 1)
	f.did("v", "watch", "f3", 1)
	f.did("w", "watch", "f1", 1)
	return f
}

func TestAListOfSeveralTypesFollowsItsShares(t *testing.T) {
	f := media(t, "")
	res := f.must(recommend.Request{Recommender: "shelf", User: "u", Limit: 4})
	n := map[string]int{}
	for _, it := range res.Items {
		n[it.Type]++
	}
	if n["film"] != 3 || n["book"] != 1 {
		t.Errorf("three films to a book: %v", res.Items)
	}
	all := f.must(recommend.Request{Recommender: "shelf", User: "u", Limit: 100})
	if len(all.Items) != 12 {
		t.Errorf("when films run out books go on: %d items", len(all.Items))
	}
}

func TestTasteCrossesTypes(t *testing.T) {
	f := media(t, "")
	if s := f.scores(recommend.Request{Recommender: "films", User: "u"}); !(s["f3"] > 0) || s["f1"] != 0 {
		t.Errorf("v reads what u reads, and watched f3: %v", s)
	}
	s := f.scores(recommend.Request{Recommender: "fits", User: "u"})
	if !(s["f0"] > 0 && s["f2"] > 0) || s["f1"] != 0 {
		t.Errorf("u reads noir, so noir films fit: %v", s)
	}
	f.did("u", "hate", "b1", 1)
	if s := f.scores(recommend.Request{Recommender: "fits", User: "u"}); !(s["f1"] < 0) {
		t.Errorf("u hates a space book, so space films fit less: %v", s)
	}
	res := f.must(recommend.Request{Recommender: "like_this_book", Item: "b1"})
	if res.Items[0].ID != "f1" || !strings.Contains(res.Items[0].Reason, "Book 1") {
		t.Errorf("films like a book: %+v", res.Items)
	}
}

func TestOneTypesHistoryNeedsConsentToShapeAnother(t *testing.T) {
	f := media(t, "privacy: { cross_type_consent: { attribute: share, required_for: [from] } }")
	for _, c := range []struct {
		share any
		want  bool
	}{{nil, false}, {false, false}, {true, true}} {
		attrs := map[string]any{}
		if c.share != nil {
			attrs["share"] = c.share
		}
		f.entities([]ingest.Raw{{Entity: "user", ID: "u", Attributes: attrs}})
		crowd := f.scores(recommend.Request{Recommender: "films", User: "u"})["f3"] > 0
		taste := f.scores(recommend.Request{Recommender: "fits", User: "u"})["f0"] > 0
		if crowd != c.want || taste != c.want {
			t.Errorf("share=%v: crowd %v, taste %v, want %v", c.share, crowd, taste, c.want)
		}
	}
}

// ---- signal keys, rules, warnings

func TestSignalKeysTakeEffect(t *testing.T) {
	score := func(keys string) map[string]float64 {
		f := clips(t, "signals: { p: { type: global_count, default: 1, "+keys+" } }")
		f.entities([]ingest.Raw{clip("x", "a"), clip("y", "a"), clip("z", "a")})
		f.did("1", "like", "x", 1)
		f.did("2", "like", "x", 1)
		f.did("2", "view", "y", 1)
		return f.scores(recommend.Request{User: "u"})
	}
	if s := score("normalise: none, cap: 0.1"); !near(s["x"], 0.1) {
		t.Errorf("cap: %v", s)
	}
	if s := score(`normalise: none, transform: "v * 100"`); !near(s["x"], 100*math.Log1p(2)) {
		t.Errorf("transform: %v", s)
	}
	z := score("normalise: zscore")
	if !near(z["x"]+z["y"]+z["z"], 0) || !(z["x"] > 1) {
		t.Errorf("zscore: %v", z)
	}
	if s := score("normalise: none, of: like"); !near(s["y"], 0) || !near(s["x"], math.Log1p(2)) {
		t.Errorf("one name is as good as a list of one: %v", s)
	}
}

func TestExposureCountsWhatWasShown(t *testing.T) {
	f := clips(t, "signals: { e: { type: low_exposure, of: [shown], normalise: none, default: 1 } }")
	f.entities([]ingest.Raw{clip("x", "a"), clip("y", "a")})
	f.did("1", "shown", "x", 1)
	f.did("1", "like", "y", 1)
	if s := f.scores(recommend.Request{User: "u"}); !near(s["x"], 1/math.Sqrt(2)) || !near(s["y"], 1) {
		t.Errorf("%v", s)
	}
}

func TestARuleMayDependOnTheItem(t *testing.T) {
	f := clips(t, `signals: { p: { type: global_count, default: 1 } }
rules: [ { id: promo_cap, when: "$item.promo", quota: { attribute: topic, max: 1, per: 3 } } ]
recommenders: { home: { for: [clip], seed: none, signals: [p], rules: [promo_cap] } }`)
	f.entities([]ingest.Raw{clip("a1", "a", "promo", true), clip("a2", "a", "promo", true), clip("a3", "a"), clip("b", "b", "promo", true)})
	got := ids(f.must(recommend.Request{Recommender: "home"}))
	if !slices.Equal(got, []string{"a1", "a3", "b", "a2"}) {
		t.Errorf("a second promoted `a` waits, an ordinary one does not: %v", got)
	}
}

func TestWhatIsAcceptedButNotBuiltIsSaid(t *testing.T) {
	f := clips(t, `signals: { p: { type: global_count, default: 1 } }
rules: [ { id: up, when: "$item.promo", boost: 2 } ]
knobs: [ { id: k, label: k, range: [0, 1], maps: { rules.up.strength: "x", recommenders.home.diversity: "x" } } ]
recommenders:
  home:  { for: [clip], seed: user, signals: [p], rules: [up], rerank: { diversity: { on: topic, lambda: 0.5 } } }
  plain: { for: [clip], seed: none, signals: [p] }
metrics: { d: { list: ild } }
privacy: { retention: { default: 30d }, opt_out: { attribute: personal, equals: false, use: plain } }
feedback: { reasons: { no_thanks: { label: No, applies_to: item, effect: hide } } }
`)
	got := fmt.Sprint(f.ranks.Unsupported(f.sch.Compiled().Schema))
	for _, want := range []string{"rules[0]", "knobs[0].maps.rules.up.strength", "knobs[0].maps.recommenders.home.diversity", "recommenders.home.rerank", "metrics", "privacy.retention", "feedback"} {
		if !strings.Contains(got, want) {
			t.Errorf("no warning for %s in %s", want, got)
		}
	}
	if strings.Contains(got, "opt_out") || strings.Contains(got, "lifecycle") {
		t.Errorf("warns about what is built: %s", got)
	}
}

func TestReasonsAreNotAboutMusic(t *testing.T) {
	f := clips(t, `signals:
  recent: { type: age_decay, half_life: 5d, default: 1 }
  e:      { type: low_exposure, default: 1 }
  crowd:  { type: user_neighbors, default: 1 }
  content: { type: item_neighbors, default: 1, explain: "Because of {seed_items}" }`)
	f.entities([]ingest.Raw{clip("x", "a"), clip("y", "a"), clip("z", "b", "created_at", in(-3*day))})
	f.did("u", "like", "x", 1)
	f.did("v", "like", "x", 1)
	f.did("v", "like", "y", 1)
	res := f.must(recommend.Request{Recommender: "default", User: "u"})
	said := ""
	for _, it := range res.Items {
		for _, row := range f.breakdown(res, it.ID).Breakdown {
			said += row.Because + "\n"
		}
	}
	for _, word := range []string{"playlist", "play", "song", "sound", "Released"} {
		if strings.Contains(said, word) {
			t.Errorf("%q in:\n%s", word, said)
		}
	}
	if !strings.Contains(said, "Because of x") || !strings.Contains(said, "similar taste") || !strings.Contains(said, "3 days ago") {
		t.Errorf("said:\n%s", said)
	}
}

func TestDerivedTimeIsLocal(t *testing.T) {
	f := clips(t, `signals: { p: { type: global_count, default: 1 } }
context: { hour: { type: int, derive: hour, tz: "$user.tz" }, day_there: { type: int, derive: weekday, tz: Asia/Tokyo } }
recommenders:
  home: { for: [clip], seed: user, signals: [p], weights: { p: "$context.hour + 0.5" } }`)
	f.entities([]ingest.Raw{clip("x", "a")})
	for user, zone := range map[string]string{"utc": "", "tokyo": "Asia/Tokyo", "ny": "America/New_York", "bad": "Not/AZone"} {
		if zone != "" {
			f.entities([]ingest.Raw{{Entity: "user", ID: user, Attributes: map[string]any{"tz": zone}}})
		}
		loc, err := time.LoadLocation(zone)
		if err != nil {
			loc = time.UTC
		}
		want := float64(time.Now().In(loc).Hour()) + 0.5
		if got := f.must(recommend.Request{Recommender: "home", User: user}).Weights["p"]; !near(got, want) {
			t.Errorf("%s: %v, want %v", user, got, want)
		}
	}
	bad := strings.Replace(clipSchema, "recommendable", "context: { hour: { type: int, derive: hour, tz: Mars/Base } }\nrecommendable", 1)
	if res := schema.NewService().Load([]byte(bad+"signals: { p: { type: global_count, default: 1 } }"), schema.LoadOptions{}); res.OK {
		t.Error("an unknown zone was accepted")
	}
}
