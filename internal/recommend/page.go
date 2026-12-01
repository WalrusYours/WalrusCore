package recommend

import (
	"context"
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/timurcravtov/walrus/internal/domain"
)

// A cursor continues a list that was already ranked: the next page is the next slice of the same
// order, so nothing repeats and nothing jumps. What may no longer be shown is left out.

// maxPagedItems is how deep a list can be paged and explained.
const maxPagedItems = 1000

func encodeCursor(recID string, offset int) string {
	return base64.RawURLEncoding.EncodeToString([]byte(recID + ":" + strconv.Itoa(offset)))
}

func decodeCursor(cursor string) (recID string, offset int, ok bool) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return "", 0, false
	}
	recID, num, found := strings.Cut(string(raw), ":")
	offset, err = strconv.Atoi(num)
	return recID, offset, found && err == nil && offset >= 0
}

func (s *Service) page(ctx context.Context, req Request) (*Response, error) {
	started := time.Now()
	recID, offset, ok := decodeCursor(req.Cursor)
	if !ok {
		return nil, fail(http.StatusBadRequest, "validation_error", "cursor is not one this engine gave out")
	}
	if req.Item != "" || req.Items != nil || req.Session != nil || req.Users != nil || req.Context != nil || req.Exclude != nil ||
		req.Knobs != nil || req.Preset != "" || req.Filter != nil || req.Scores != nil {
		return nil, fail(http.StatusBadRequest, "validation_error", "a cursor continues a list as it was asked for; send only user, cursor, limit, locale and explain, or ask for a new first page")
	}
	expired := fail(http.StatusGone, "cursor_expired", "this list can no longer be continued; ask for the first page again")
	st, found := s.results.get(recID)
	if !found {
		return nil, expired
	}
	if st.Recommender != req.Recommender || string(st.User) != req.User {
		return nil, fail(http.StatusBadRequest, "cursor_mismatch", "this cursor belongs to another recommender or user")
	}
	if c := s.schema.Compiled(); c == nil || c.Hash != st.SchemaHash {
		return nil, expired
	}

	may := func(string, domain.EntityID) bool { return true }
	if checker, can := s.ranker.(Checker); can {
		var err error
		if may, err = checker.Eligible(ctx, st.Input); err != nil {
			return nil, fail(http.StatusInternalServerError, "internal", "checking the list: %v", err)
		}
	}
	limit := st.Limit
	if req.Limit > 0 {
		limit = min(req.Limit, st.MaxLimit)
	}
	var shown []domain.ScoredItem
	for ; offset < len(st.Items) && len(shown) < limit; offset++ {
		if it := st.Items[offset]; may(it.Type, it.Item) {
			shown = append(shown, it)
		}
	}
	next := ""
	for rest := offset; rest < len(st.Items); rest++ {
		if it := st.Items[rest]; may(it.Type, it.Item) {
			next = encodeCursor(recID, rest)
			break
		}
	}

	if req.Explain {
		if err := s.wordsFor(ctx, st, shown, offset, req.Locale); err != nil {
			return nil, err
		}
	}
	res := st.response(shown, req.Explain)
	res.NextCursor = next
	res.TookMS = float64(time.Since(started).Microseconds()) / 1000
	return res, nil
}

// wordsFor fills in the reasons of items further down a list than the first request put into words.
func (s *Service) wordsFor(ctx context.Context, st *stored, shown []domain.ScoredItem, depth int, locale string) error {
	in := st.Input
	in.Limit = depth
	if locale != "" {
		in.Locale = locale
	}
	out, err := s.ranker.Rank(ctx, in)
	if err != nil {
		return fail(http.StatusInternalServerError, "internal", "ranking failed: %v", err)
	}
	type key struct {
		typ string
		id  domain.EntityID
	}
	fresh := make(map[key]domain.ScoredItem, len(out.Items))
	for _, it := range out.Items {
		fresh[key{it.Type, it.Item}] = it
	}
	for i, it := range shown {
		if f, ok := fresh[key{it.Type, it.Item}]; ok && f.Reason != "" {
			shown[i].Reason, shown[i].Because = f.Reason, f.Because
		}
	}
	s.results.describe(st.RecID, shown)
	return nil
}

// response shapes part of a stored list as an answer.
func (st *stored) response(shown []domain.ScoredItem, explain bool) *Response {
	items := make([]Item, len(shown))
	for i, it := range shown {
		items[i] = Item{ID: string(it.Item), Type: it.Type, Score: it.Score}
		if explain {
			items[i].Reason = it.Reason
		}
	}
	return &Response{
		Recommender: st.Recommender, Used: st.Used, RecID: st.RecID, Items: items, Weights: st.Weights,
		Knobs: st.Knobs, Clamped: st.Clamped, Experiment: st.Experiment, Holdout: st.Holdout,
		CandidatesConsidered: st.Candidates,
	}
}
