package rank

import (
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/timurcravtov/walrus/internal/domain"
	"github.com/timurcravtov/walrus/internal/geo"
	"github.com/timurcravtov/walrus/internal/schema"
	"github.com/timurcravtov/walrus/internal/schema/expr"
)

// truth is the answer to a condition. unknown means the request lacks something the condition reads.
type truth int8

const (
	no truth = iota
	yes
	unknown
)

func truthOf(b bool) truth {
	if b {
		return yes
	}
	return no
}

// filterItems works out which items may be in the list at all: those the viewers may see, that are
// live, and that pass the recommender's constraints and the request's filter. It runs before candidate
// generation, so a source's cap is spent on items that can be shown. Weights never come into it, and
// nothing a user moves can bring a removed item back.
//
// A recommender that does not list `constraints` uses every constraint the schema declares, so a
// filter is never skipped by leaving it out; listing `constraints: []` opts out of all of them.
// The implicit `default` recommender of a schema with no `recommenders` section lists none, so it
// applies them all. The audience and the lifecycle always apply.
func (s *snapshot) filterItems() {
	var active []schema.Constraint
	for _, c := range s.sch.Constraints {
		if s.spec.Constraints != nil && !slices.Contains(s.spec.Constraints, c.ID) {
			continue
		}
		if len(c.For) > 0 && !slices.Contains(c.For, s.typ) {
			continue
		}
		if cond := conditionOf(c); cond == nil || cond.When != "" && !s.holds(cond.When) {
			continue
		}
		active = append(active, c)
	}

	ev := s.newItemEval()
	s.visible, s.allowed = make([]bool, len(s.items)), make([]bool, len(s.items))
	for i := range s.items {
		s.visible[i] = s.mayView(s.typ, s.items[i])
		s.allowed[i] = s.visible[i] && s.live(i) &&
			!slices.ContainsFunc(active, func(c schema.Constraint) bool { return !s.passes(c, i, ev) }) &&
			(s.filter == nil || s.test(s.filter, i, ev) == yes)
	}
}

func conditionOf(c schema.Constraint) *schema.Condition {
	if c.Exclude != nil {
		return c.Exclude
	}
	return c.Require
}

// passes reports whether item i satisfies the constraint. One that is unknown does not apply, unless
// the constraint says to drop what it cannot decide.
func (s *snapshot) passes(c schema.Constraint, i int, ev *itemEval) bool {
	switch s.test(conditionOf(c), i, ev) {
	case unknown:
		return c.OnMissing != schema.MissingDrop
	case yes:
		return c.Exclude == nil
	}
	return c.Exclude != nil
}

// holds evaluates a request-level condition of the schema. One that cannot be evaluated does not hold.
func (s *snapshot) holds(src string) bool { return s.evalBool(src, s.env) == yes }

func (s *snapshot) evalBool(src string, env expr.Env) truth {
	e, err := s.c.Expr(src)
	if err != nil {
		return unknown
	}
	v, err := e.Eval(env)
	if err != nil {
		return unknown
	}
	b, ok := v.AsBool()
	if !ok {
		return unknown
	}
	return truthOf(b)
}

// itemEval evaluates expressions over one item after another, reusing one environment. Not for
// concurrent use.
type itemEval struct {
	s     *snapshot
	env   expr.Env
	attrs []string
}

func (s *snapshot) newItemEval() *itemEval {
	ev := &itemEval{s: s, env: make(expr.Env, len(s.env)+8)}
	maps.Copy(ev.env, s.env)
	for name := range s.sch.Entities[s.typ].Attributes {
		ev.attrs = append(ev.attrs, name)
	}
	return ev
}

func (ev *itemEval) test(src string, i int) truth {
	attrs := ev.s.items[i].Attrs
	for _, a := range ev.attrs {
		ev.env["$item."+a] = attrs[a]
	}
	delete(ev.env, "age")
	if lc := ev.s.sch.Entities[ev.s.typ].Lifecycle; lc != nil {
		if t, ok := attrs[lc.Created].AsTime(); ok {
			ev.env["age"] = domain.Num(ev.s.now.Sub(t).Seconds())
		}
	}
	got := ev.s.evalBool(src, ev.env)
	if got == unknown && !ev.lacksRequestData(src) {
		return no // the item lacks a value, which is an answer: it does not match
	}
	return got
}

// lacksRequestData reports whether an expression reads something this request does not have, as
// opposed to something this item does not have.
func (ev *itemEval) lacksRequestData(src string) bool {
	e, err := ev.s.c.Expr(src)
	if err != nil {
		return true
	}
	return slices.ContainsFunc(e.Vars(), func(name string) bool {
		return !strings.HasPrefix(name, "$item.") && name != "age" && ev.env[name].IsNull()
	})
}

// test answers a condition for item i.
func (s *snapshot) test(c *schema.Condition, i int, ev *itemEval) truth {
	switch {
	case c.All != nil:
		out := yes
		for k := range c.All {
			switch s.test(&c.All[k], i, ev) {
			case no:
				return no
			case unknown:
				out = unknown
			}
		}
		return out

	case c.Any != nil:
		out := no
		for k := range c.Any {
			switch s.test(&c.Any[k], i, ev) {
			case yes:
				return yes
			case unknown:
				out = unknown
			}
		}
		return out

	case c.Not != nil:
		switch s.test(c.Not, i, ev) {
		case yes:
			return no
		case no:
			return yes
		}
		return unknown

	case c.Expr != "":
		return ev.test(c.Expr, i)

	case c.InSeed:
		return truthOf(s.inSeed[i])

	case c.Related != "":
		if s.user == "" {
			return unknown
		}
		other := string(s.items[i].ID)
		if c.To != "" {
			other, _ = s.items[i].Attrs[c.To].AsString()
		}
		return truthOf(s.reach(s.user, c.RelationRef())[domain.UserID(other)])

	case len(c.Interacted) > 0:
		if s.user == "" {
			return unknown
		}
		since := time.Time{}
		if c.Within > 0 {
			since = s.now.Add(-c.Within.Std())
		}
		n := 0
		for _, it := range s.mine[s.items[i].ID] {
			if slices.Contains(c.Interacted, it.Type) && !it.TS.Before(since) {
				n++
			}
		}
		return truthOf(n >= max(c.CountGTE, 1))

	case c.Attribute != "":
		return s.compare(c, s.items[i].Attrs[c.Attribute])
	}
	return unknown
}

func (s *snapshot) compare(c *schema.Condition, have domain.Value) truth {
	switch {
	case c.Contains != "":
		want, ok := s.resolve(c.Contains)
		if !ok {
			return unknown
		}
		if isSet(want) || isSet(have) {
			return truthOf(overlap(have, want))
		}
		text, _ := want.AsString()
		str, _ := have.AsString()
		return truthOf(strings.Contains(str, text))

	case c.Equals != nil:
		want, ok := s.literal(c.Equals)
		if !ok {
			return unknown
		}
		if isSet(want) {
			return truthOf(overlap(have, want))
		}
		return truthOf(have.Equal(want))

	case len(c.In) > 0:
		out := no
		for _, ref := range c.In {
			want, ok := s.resolve(ref)
			switch {
			case !ok:
				out = unknown
			case overlap(have, want):
				return yes
			}
		}
		return out

	case c.WithinKm > 0:
		from, ok := s.resolve(c.Of)
		if !ok {
			return unknown
		}
		km, located := geo.Km(have, from)
		return truthOf(located && km <= c.WithinKm)
	}

	for _, cmp := range []struct {
		op   schema.Operand
		test func(order int) bool
	}{
		{c.Gt, func(o int) bool { return o > 0 }},
		{c.Gte, func(o int) bool { return o >= 0 }},
		{c.Lt, func(o int) bool { return o < 0 }},
		{c.Lte, func(o int) bool { return o <= 0 }},
	} {
		if cmp.op == "" {
			continue
		}
		bound, ok := s.bound(cmp.op)
		if !ok {
			return unknown
		}
		order, comparable := orderOf(have, bound)
		return truthOf(comparable && cmp.test(order))
	}
	return unknown
}

// bound is the number or time an ordering compares with.
func (s *snapshot) bound(op schema.Operand) (domain.Value, bool) {
	text := string(op)
	if op.IsExpr() {
		e, err := s.c.Expr(text)
		if err != nil {
			return domain.Null(), false
		}
		v, err := e.Eval(s.env)
		return v, err == nil && !v.IsNull()
	}
	if f, err := strconv.ParseFloat(text, 64); err == nil {
		return domain.Num(f), true
	}
	for _, layout := range []string{time.RFC3339, time.DateOnly} {
		if t, err := time.Parse(layout, text); err == nil {
			return domain.Time(t), true
		}
	}
	v, ok := s.resolve(text)
	if set, is := v.AsSet(); is && len(set) == 1 { // $seed.<a number>, from one seed
		f, err := strconv.ParseFloat(set[0], 64)
		return domain.Num(f), err == nil
	}
	return v, ok
}

func orderOf(a, b domain.Value) (order int, ok bool) {
	if x, isNum := a.AsFloat(); isNum {
		y, same := b.AsFloat()
		switch {
		case x < y:
			return -1, same
		case x > y:
			return 1, same
		}
		return 0, same
	}
	if x, isTime := a.AsTime(); isTime {
		y, same := b.AsTime()
		return x.Compare(y), same
	}
	return 0, false
}

func isSet(v domain.Value) bool {
	_, ok := v.AsSet()
	return ok
}

// text is a single value as the string a schema would write for it; "" for anything else.
func text(v domain.Value) string {
	if m := members(v); len(m) == 1 && !isSet(v) {
		return m[0]
	}
	return ""
}

// members are the strings a value stands for: its elements for a set, itself for a single value.
func members(v domain.Value) []string {
	switch v.Kind() {
	case domain.KindSet:
		set, _ := v.AsSet()
		return set
	case domain.KindString:
		s, _ := v.AsString()
		return []string{s}
	case domain.KindFloat:
		f, _ := v.AsFloat()
		return []string{strconv.FormatFloat(f, 'f', -1, 64)}
	case domain.KindBool:
		b, _ := v.AsBool()
		return []string{strconv.FormatBool(b)}
	}
	return nil
}

// overlap reports whether two values share a member.
func overlap(a, b domain.Value) bool {
	want := members(b)
	return slices.ContainsFunc(members(a), func(m string) bool { return slices.Contains(want, m) })
}

// resolve reads a $-reference from the request, or takes the text as it is. $seed.<attr> is the set
// of that attribute's values on the seed items, and $now may be moved by a duration.
func (s *snapshot) resolve(ref string) (domain.Value, bool) {
	if offset, ok := schema.ParseNow(ref); ok {
		return domain.Time(s.now.Add(offset)), true
	}
	switch {
	case strings.HasPrefix(ref, "$seed."):
		return s.seedValues(strings.TrimPrefix(ref, "$seed."))
	case strings.HasPrefix(ref, "$"):
		v, ok := s.env[ref]
		return v, ok && !v.IsNull()
	}
	return domain.Str(ref), true
}

// seedValues is the distinct values of an attribute over the seed items, as a set; false when the
// seed has none.
func (s *snapshot) seedValues(attr string) (domain.Value, bool) {
	var vals []string
	for _, i := range s.seed {
		vals = append(vals, members(s.items[i].Attrs[attr])...)
	}
	if len(vals) == 0 {
		return domain.Null(), false
	}
	return domain.Set(vals...), true
}

func (s *snapshot) literal(v any) (domain.Value, bool) {
	switch t := v.(type) {
	case bool:
		return domain.Bool(t), true
	case int:
		return domain.Num(float64(t)), true
	case float64:
		return domain.Num(t), true
	case string:
		return s.resolve(t)
	}
	return domain.Value{}, false
}
