package schema

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Operand is the right side of a comparison: a literal, $user.<attribute>, $context.<field>,
// $seed.<attribute>, or a time relative to $now. A number may be written bare.
type Operand string

func (o *Operand) UnmarshalJSON(b []byte) error {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	switch x := v.(type) {
	case string:
		*o = Operand(x)
	case float64:
		*o = Operand(strconv.FormatFloat(x, 'f', -1, 64))
	default:
		return fmt.Errorf("expected a number or a string, got %s", b)
	}
	return nil
}

var plainRefRe = regexp.MustCompile(`^\$(user|context|seed)\.[A-Za-z_][A-Za-z0-9_]*$`)

// IsExpr reports whether a bound is computed, such as "$user.max_budget * 1.2", rather than a literal
// or one plain reference.
func (o Operand) IsExpr() bool {
	s := string(o)
	return strings.Contains(s, "$") && !plainRefRe.MatchString(s) && !strings.HasPrefix(s, "$now") && !strings.Contains(s, "$seed")
}

// Constraint is a hard filter; exactly one of Require or Exclude is set.
type Constraint struct {
	ID        string     `yaml:"id,omitempty"`
	For       StringList `yaml:"for,omitempty"`
	Require   *Condition `yaml:"require,omitempty"`
	Exclude   *Condition `yaml:"exclude,omitempty"`
	OnMissing string     `yaml:"on_missing,omitempty"`
}

// What a constraint does with an item when the request lacks something it reads.
const (
	MissingKeep = "keep" // the constraint does not apply
	MissingDrop = "drop" // the item is left out
)

// Condition is one test on an item, or a combination of conditions.
type Condition struct {
	All []Condition `yaml:"all,omitempty" json:"all,omitempty"`
	Any []Condition `yaml:"any,omitempty" json:"any,omitempty"`
	Not *Condition  `yaml:"not,omitempty" json:"not,omitempty"`

	Attribute string     `yaml:"attribute,omitempty" json:"attribute,omitempty"`
	Equals    any        `yaml:"equals,omitempty" json:"equals,omitempty"`
	In        StringList `yaml:"in,omitempty" json:"in,omitempty"`
	Gt        Operand    `yaml:"gt,omitempty" json:"gt,omitempty"`
	Gte       Operand    `yaml:"gte,omitempty" json:"gte,omitempty"`
	Lt        Operand    `yaml:"lt,omitempty" json:"lt,omitempty"`
	Lte       Operand    `yaml:"lte,omitempty" json:"lte,omitempty"`
	WithinKm  float64    `yaml:"within_km,omitempty" json:"within_km,omitempty"` // the attribute (a geo point) is this near Of
	Of        string     `yaml:"of,omitempty" json:"of,omitempty"`               // the place WithinKm is measured from
	Contains  string     `yaml:"contains,omitempty" json:"contains,omitempty"`

	Interacted []string `yaml:"interacted,omitempty" json:"interacted,omitempty"`
	CountGTE   int      `yaml:"count_gte,omitempty" json:"count_gte,omitempty"`
	Within     Duration `yaml:"within,omitempty" json:"within,omitempty"`

	Related   string `yaml:"related,omitempty" json:"related,omitempty"` // a relation between the viewer and To
	To        string `yaml:"to,omitempty" json:"to,omitempty"`
	Hops      int    `yaml:"hops,omitempty" json:"hops,omitempty"`
	Direction string `yaml:"direction,omitempty" json:"direction,omitempty"`

	Expr   string `yaml:"expr,omitempty" json:"-"`
	When   string `yaml:"when,omitempty" json:"-"`
	InSeed bool   `yaml:"in_seed,omitempty" json:"-"`
}

// RelationRef is the relation a `related` condition tests.
func (c *Condition) RelationRef() RelationRef {
	return RelationRef{Relation: c.Related, Hops: c.Hops, Direction: c.Direction}
}

// Walk visits the condition and every condition inside it.
func (c *Condition) Walk(fn func(*Condition)) {
	if c == nil {
		return
	}
	fn(c)
	for i := range c.All {
		c.All[i].Walk(fn)
	}
	for i := range c.Any {
		c.Any[i].Walk(fn)
	}
	c.Not.Walk(fn)
}

// Operands are the texts of the condition that may refer to the request.
func (c *Condition) operands() map[string]string {
	out := map[string]string{
		"gt": string(c.Gt), "gte": string(c.Gte), "lt": string(c.Lt), "lte": string(c.Lte),
		"contains": c.Contains, "of": c.Of, "in": strings.Join(c.In, " "),
	}
	if s, ok := c.Equals.(string); ok {
		out["equals"] = s
	}
	return out
}

func (c Constraint) condition() *Condition {
	if c.Require != nil {
		return c.Require
	}
	return c.Exclude
}

// usesSeed reports whether a constraint refers to $seed.<attribute>.
func (c Constraint) usesSeed() bool {
	found := false
	c.condition().Walk(func(cond *Condition) {
		for _, t := range cond.operands() {
			found = found || seedRefRe.MatchString(t)
		}
	})
	return found
}

// UsesRelations reports whether the condition needs the social graph.
func (c *Condition) UsesRelations() bool {
	found := false
	c.Walk(func(cond *Condition) { found = found || cond.Related != "" })
	return found
}

var nowRe = regexp.MustCompile(`^\$now(?:\s*([+-])\s*(\d+(?:\.\d+)?[smhdwy]))?$`)

// ParseNow reads a time relative to the request: $now, $now + 7d, $now - 12h. ok is false when text
// is not one.
func ParseNow(text string) (offset time.Duration, ok bool) {
	m := nowRe.FindStringSubmatch(text)
	if m == nil {
		return 0, false
	}
	if m[2] == "" {
		return 0, true
	}
	d, err := ParseDuration(m[2])
	if err != nil {
		return 0, false
	}
	if m[1] == "-" {
		return -d.Std(), true
	}
	return d.Std(), true
}

const (
	maxConditionDepth = 5
	maxConditionTests = 50
)

func (v *validator) constraints() {
	ids := map[string]bool{}
	for i, c := range v.s.Constraints {
		p := fmt.Sprintf("constraints[%d]", i)
		if c.ID != "" {
			v.ident(p+".id", c.ID)
			if ids[c.ID] {
				v.add(p+".id", "duplicate constraint id %q", c.ID)
			}
			ids[c.ID] = true
		}
		if c.OnMissing != "" && c.OnMissing != MissingKeep && c.OnMissing != MissingDrop {
			v.add(p+".on_missing", "on_missing must be keep or drop")
		}
		for _, e := range c.For {
			if !slices.Contains(v.scoredBy, e) {
				v.add(p+".for", "%q is not recommended by anything", e)
			}
		}
		switch {
		case c.Require != nil && c.Exclude != nil:
			v.add(p, "use either require or exclude, not both")
			continue
		case c.Require != nil:
			p += ".require"
		case c.Exclude != nil:
			p += ".exclude"
		default:
			v.add(p, "a constraint needs require or exclude")
			continue
		}
		ents := v.rankedN
		if len(c.For) > 0 {
			ents = c.For
		}
		v.conditionTree(p, c.condition(), ents)
	}
}

// ValidateFilter checks a condition a request sends against the schema, for the entities it filters.
func ValidateFilter(s *Schema, c *Condition, ents []string) []Issue {
	v := &validator{s: s, rankedN: ents, scoredBy: ents}
	if len(ents) > 0 {
		v.ranked = ents[0]
	}
	c.Walk(func(cond *Condition) {
		for _, t := range cond.operands() {
			if seedRefRe.MatchString(t) {
				v.add("filter", "a filter cannot refer to $seed")
			}
		}
	})
	v.conditionTree("filter", c, ents)
	return v.issues
}

func (v *validator) conditionTree(p string, c *Condition, ents []string) {
	tests := 0
	c.Walk(func(*Condition) { tests++ })
	if tests > maxConditionTests {
		v.add(p, "a condition holds at most %d tests, this one has %d", maxConditionTests, tests)
		return
	}
	v.condition(p, c, ents, 1)
}

func (v *validator) condition(p string, c *Condition, ents []string, depth int) {
	if depth > maxConditionDepth {
		v.add(p, "conditions nest at most %d deep", maxConditionDepth)
		return
	}
	if c.When != "" {
		if depth > 1 {
			v.add(p+".when", "when belongs to the outermost condition")
		}
		v.exprRefs(p+".when", c.When, ents, refUser|refContext)
	}

	hasAttr, hasInter := c.Attribute != "", len(c.Interacted) > 0
	if hasAttr && hasInter {
		v.add(p, "a condition needs either attribute or interacted")
		return
	}
	forms := 0
	for _, set := range []bool{hasAttr, hasInter, c.InSeed, c.Related != "", c.Expr != "", c.All != nil, c.Any != nil, c.Not != nil} {
		if set {
			forms++
		}
	}
	if forms > 1 {
		if c.InSeed {
			v.add(p+".in_seed", "in_seed stands alone; put other conditions in their own constraint")
		} else {
			v.add(p, "a condition is one test (attribute, interacted, related, expr, in_seed) or one of all, any, not")
		}
		return
	}
	if (c.CountGTE != 0 || c.Within != 0) && !hasInter {
		v.add(p, "count_gte and within apply only to interacted conditions")
	}
	if c.Related == "" && (c.To != "" || c.Hops != 0 || c.Direction != "") {
		v.add(p, "to, hops and direction apply only to related")
	}
	ops := 0
	for _, set := range []bool{c.Equals != nil, len(c.In) > 0, c.Gt != "", c.Gte != "", c.Lt != "", c.Lte != "", c.Contains != "", c.WithinKm != 0} {
		if set {
			ops++
		}
	}
	if !hasAttr && ops > 0 && forms > 0 {
		v.add(p, "a comparison needs attribute")
	}

	switch {
	case c.InSeed:
	case c.All != nil || c.Any != nil:
		list, name := c.All, "all"
		if c.Any != nil {
			list, name = c.Any, "any"
		}
		if len(list) == 0 {
			v.add(p+"."+name, "list at least one condition")
		}
		for i := range list {
			v.condition(fmt.Sprintf("%s.%s[%d]", p, name, i), &list[i], ents, depth+1)
		}
	case c.Not != nil:
		v.condition(p+".not", c.Not, ents, depth+1)
	case c.Expr != "":
		v.exprRefs(p+".expr", c.Expr, ents, refItem|refUser|refContext|refAge)
	case c.Related != "":
		v.relatedCondition(p, c, ents)
	case hasInter:
		for _, it := range c.Interacted {
			if _, ok := v.s.Interactions[it]; !ok {
				v.add(p+".interacted", "%q is not a declared interaction", it)
			}
		}
	case hasAttr:
		if len(ents) == 1 && ents[0] == v.ranked {
			v.rankedAttr(p+".attribute", c.Attribute)
		} else {
			v.attrIn(p+".attribute", ents, c.Attribute)
		}
		if ops != 1 {
			v.add(p, "an attribute condition needs exactly one of equals, in, gt, gte, lt, lte, contains, within_km")
		}
		v.geoCondition(p, c, ents)
		for field, text := range c.operands() {
			v.userRefs(p+"."+field, text)
			v.seedRefs(p+"."+field, text, ents)
			v.nowRefs(p+"."+field, text, c.Attribute, ents)
		}
		for field, text := range map[string]Operand{"gt": c.Gt, "gte": c.Gte, "lt": c.Lt, "lte": c.Lte} {
			if text.IsExpr() {
				v.exprRefs(p+"."+field, string(text), ents, refUser|refContext)
			}
		}
	default:
		v.add(p, "a condition needs either attribute or interacted")
	}
}

func (v *validator) relatedCondition(p string, c *Condition, ents []string) {
	v.relationRef(p+".related", c.RelationRef())
	for _, e := range ents {
		if c.To == "" {
			if e != "user" {
				v.add(p+".to", "name the attribute of %s that holds the person", e)
			}
			continue
		}
		if a, ok := v.s.Entities[e].Attributes[c.To]; !ok {
			v.add(p+".to", "%q is not an attribute of %s", c.To, e)
		} else if a.Type != TypeRef || a.Entity != "user" {
			v.add(p+".to", "%q must be a ref to user", c.To)
		}
	}
}

// nowRefs checks an operand that mentions $now: it must be $now, or $now plus or minus a duration,
// compared with a timestamp.
func (v *validator) nowRefs(p, text, attr string, ents []string) {
	if !strings.Contains(text, "$now") {
		return
	}
	if _, ok := ParseNow(text); !ok {
		v.add(p, "write $now, or $now plus or minus a duration such as $now + 7d; got %q", text)
	}
	for _, e := range ents {
		if a, ok := v.s.Entities[e].Attributes[attr]; ok && a.Type != TypeTimestamp {
			v.add(p, "$now compares with a timestamp, %q is %s", attr, a.Type)
		}
	}
}
