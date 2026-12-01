package recommend

import (
	"context"
	"slices"

	"github.com/timurcravtov/walrus/internal/domain"
	"github.com/timurcravtov/walrus/internal/schema"
)

// Facts reads what request-time expressions may ask about: the requesting user and the seed items. A
// Ranker that implements it is used; without one, $user values and seed statistics are unknown.
type Facts interface {
	UserAttrs(ctx context.Context, user domain.UserID) (map[string]domain.Value, error)
	Items(ctx context.Context, types []string, ids []domain.EntityID) ([]domain.Entity, error)
}

// Checker says which items of a list may still be shown. A Ranker that implements it is asked before a
// later page is served.
type Checker interface {
	Eligible(ctx context.Context, in RankInput) (func(typ string, id domain.EntityID) bool, error)
}

// seedStats is seed.mean.<attribute> and seed.median.<attribute> over the seed's items.
func seedStats(items []domain.Entity) map[string]domain.Value {
	vals := map[string][]float64{}
	for _, e := range items {
		for name, v := range e.Attrs {
			if f, ok := v.AsFloat(); ok {
				vals[name] = append(vals[name], f)
			}
		}
	}
	out := make(map[string]domain.Value, 2*len(vals))
	for name, list := range vals {
		out["seed.mean."+name] = domain.Num(Mean(list))
		out["seed.median."+name] = domain.Num(Median(list))
	}
	return out
}

// Mean of a non-empty list.
func Mean(v []float64) float64 {
	sum := 0.0
	for _, x := range v {
		sum += x
	}
	return sum / float64(len(v))
}

// Median of a non-empty list.
func Median(v []float64) float64 {
	v = slices.Sorted(slices.Values(v))
	if n := len(v); n%2 == 0 {
		return (v[n/2-1] + v[n/2]) / 2
	}
	return v[len(v)/2]
}

// optedOut reports whether the user chose not to be profiled, by the schema's privacy.opt_out.
func optedOut(sch *schema.Schema, user map[string]domain.Value) bool {
	if sch.Privacy == nil || sch.Privacy.OptOut == nil {
		return false
	}
	o := sch.Privacy.OptOut
	have, ok := user[o.Attribute]
	if !ok {
		return false
	}
	switch want := o.Equals.(type) {
	case bool:
		return have.Equal(domain.Bool(want))
	case string:
		return have.Equal(domain.Str(want))
	case int:
		return have.Equal(domain.Num(float64(want)))
	case float64:
		return have.Equal(domain.Num(want))
	}
	return false
}
