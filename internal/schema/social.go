package schema

import (
	"fmt"
	"slices"

	"gopkg.in/yaml.v3"
)

// Relation modes: what one event of the relation's `via` interaction connects.
const (
	RelationDirected  = "directed"  // only the person who did it is connected to the other
	RelationSymmetric = "symmetric" // one event connects both
	RelationMutual    = "mutual"    // both must have done it
)

var RelationModes = []string{RelationDirected, RelationSymmetric, RelationMutual}

// RelationSpec says which interactions between users connect them: friends, follows, blocks.
type RelationSpec struct {
	Via  string     `yaml:"via"`
	Mode string     `yaml:"mode,omitempty"`
	Ends StringList `yaml:"ends,omitempty"` // interactions that undo it; the later event wins
}

func (r RelationSpec) EffectiveMode() string {
	if r.Mode == "" {
		return RelationDirected
	}
	return r.Mode
}

// Directions of a directed relation, seen from the viewer.
const (
	DirectionToOwner   = "to_owner"   // the viewer did it: "people who follow the owner"
	DirectionFromOwner = "from_owner" // the owner did it: "people the owner follows"
)

// RelationRef is a use of a relation: which one, how far, and in which direction.
type RelationRef struct {
	Relation  string `yaml:"relation,omitempty"`
	Hops      int    `yaml:"hops,omitempty"`
	Direction string `yaml:"direction,omitempty"`
}

// Grants that name no relation.
const (
	GrantEveryone = "everyone"
	GrantOwner    = "owner"
)

// Grant admits some people to an item. Exactly one form is set: everyone, owner, a relation to the
// owner, a list of user ids on the item, or an attribute the item and the user share.
type Grant struct {
	Name        string `yaml:"-"` // everyone or owner
	RelationRef `yaml:",inline"`
	List        string `yaml:"list,omitempty"`
	Shares      string `yaml:"shares,omitempty"`
	With        string `yaml:"with,omitempty"`
}

func (g *Grant) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		switch n.Value {
		case GrantEveryone, GrantOwner:
			*g = Grant{Name: n.Value}
		default:
			*g = Grant{RelationRef: RelationRef{Relation: n.Value}}
		}
		return nil
	}
	type plain Grant
	var p plain
	if err := strictDecode(n, &p); err != nil {
		return err
	}
	*g = Grant(p)
	return nil
}

func (g Grant) MarshalYAML() (any, error) {
	switch {
	case g.Name != "":
		return g.Name, nil
	case g == (Grant{RelationRef: RelationRef{Relation: g.Relation}}):
		return g.Relation, nil
	}
	type plain Grant
	return plain(g), nil
}

// Grants is one grant or a list of them; any one admits.
type Grants []Grant

func (gs *Grants) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.SequenceNode {
		var list []Grant
		if err := n.Decode(&list); err != nil {
			return err
		}
		*gs = list
		return nil
	}
	var g Grant
	if err := g.UnmarshalYAML(n); err != nil {
		return err
	}
	*gs = Grants{g}
	return nil
}

func (gs Grants) MarshalYAML() (any, error) {
	if len(gs) == 1 {
		return gs[0].MarshalYAML()
	}
	return []Grant(gs), nil
}

// OwnerSelf is the owner of a `user` entity: the person themselves.
const OwnerSelf = "self"

// AudienceSpec says who may see an entity's items. It is not a constraint: nothing can switch it off,
// and what it cannot establish it denies.
type AudienceSpec struct {
	Owner      string            `yaml:"owner,omitempty"`
	Visibility string            `yaml:"visibility,omitempty"`
	Levels     map[string]Grants `yaml:"levels,omitempty"`
	Default    Grants            `yaml:"default,omitempty"`
	Who        Grants            `yaml:"who,omitempty"`
	Except     StringList        `yaml:"except,omitempty"`
}

// GrantsFor is who may see an item whose visibility attribute holds value ("" when it has none).
func (a AudienceSpec) GrantsFor(value string) Grants {
	if a.Visibility == "" {
		return a.Who
	}
	if g, ok := a.Levels[value]; ok {
		return g
	}
	if len(a.Default) > 0 {
		return a.Default
	}
	return Grants{{Name: GrantOwner}}
}

func (a AudienceSpec) allGrants() Grants {
	out := slices.Concat(a.Who, a.Default)
	for _, level := range sortedKeys(a.Levels) {
		out = append(out, a.Levels[level]...)
	}
	return out
}

func (v *validator) relations() {
	for _, name := range sortedKeys(v.s.Relations) {
		r := v.s.Relations[name]
		p := "relations." + name
		v.ident(p, name)
		if name == GrantEveryone || name == GrantOwner {
			v.add(p, "%q is reserved in an audience; rename the relation", name)
		}
		v.betweenUsers(p+".via", r.Via)
		for i, end := range r.Ends {
			v.betweenUsers(fmt.Sprintf("%s.ends[%d]", p, i), end)
			if end == r.Via {
				v.add(p+".ends", "%q starts the relation; it cannot also end it", end)
			}
		}
		if r.Mode != "" && !slices.Contains(RelationModes, r.Mode) {
			v.add(p+".mode", "mode must be directed, symmetric or mutual")
		}
	}
}

func (v *validator) betweenUsers(p, interaction string) {
	spec, ok := v.s.Interactions[interaction]
	switch {
	case !ok:
		v.add(p, "%q is not a declared interaction", interaction)
	case spec.Target != "user":
		v.add(p, "%q must have target: user to connect people", interaction)
	}
}

// relationRef checks a use of a relation.
func (v *validator) relationRef(p string, r RelationRef) {
	spec, ok := v.s.Relations[r.Relation]
	if !ok {
		v.add(p, "%q is not a declared relation", r.Relation)
	}
	if r.Hops < 0 || r.Hops > 2 {
		v.add(p+".hops", "hops is 1 or 2")
	}
	if r.Direction != "" {
		if r.Direction != DirectionToOwner && r.Direction != DirectionFromOwner {
			v.add(p+".direction", "direction must be to_owner or from_owner")
		} else if ok && spec.EffectiveMode() != RelationDirected {
			v.add(p+".direction", "%s goes both ways; direction applies to a directed relation", r.Relation)
		}
	}
}

func (v *validator) audience(base, entity string, e EntitySpec) {
	a := e.Audience
	if a == nil {
		return
	}
	p := base + ".audience"
	attr := func(key, name string, want AttrType) {
		spec, ok := e.Attributes[name]
		switch {
		case !ok:
			v.add(p+"."+key, "%q is not an attribute of %s", name, entity)
		case want != "" && spec.Type != want:
			v.add(p+"."+key, "%q must be a %s, it is %s", name, want, spec.Type)
		}
	}
	switch {
	case a.Owner == "":
	case a.Owner == OwnerSelf:
		if entity != "user" {
			v.add(p+".owner", "owner: self applies to the user entity; name the attribute that holds the owner")
		}
	default:
		attr("owner", a.Owner, TypeRef)
		if spec, ok := e.Attributes[a.Owner]; ok && spec.Type == TypeRef && spec.Entity != "user" {
			v.add(p+".owner", "owner must refer to a user, %q refers to %s", a.Owner, spec.Entity)
		}
	}

	if a.Visibility != "" {
		if spec, ok := e.Attributes[a.Visibility]; !ok {
			v.add(p+".visibility", "%q is not an attribute of %s", a.Visibility, entity)
		} else if spec.Type != TypeCategorical && spec.Type != TypeString {
			v.add(p+".visibility", "visibility must be a categorical or string attribute, %q is %s", a.Visibility, spec.Type)
		}
		if len(a.Levels) == 0 {
			v.add(p+".levels", "say who each value of %s admits", a.Visibility)
		}
		if len(a.Who) > 0 {
			v.add(p+".who", "use either who (one audience for every item) or visibility with levels")
		}
	} else {
		if len(a.Levels) > 0 || len(a.Default) > 0 {
			v.add(p+".levels", "levels and default need visibility: <the attribute that picks one>")
		}
		if len(a.Who) == 0 {
			v.add(p, "an audience needs who, or visibility with levels")
		}
	}

	check := func(gp string, grants Grants) {
		for i, g := range grants {
			ip := fmt.Sprintf("%s[%d]", gp, i)
			forms := 0
			for _, set := range []bool{g.Name != "", g.Relation != "", g.List != "", g.Shares != "" || g.With != ""} {
				if set {
					forms++
				}
			}
			if forms != 1 {
				v.add(ip, "a grant is everyone, owner, a relation, { list: <set attribute> } or { shares: <attribute>, with: $user.<attribute> }")
				continue
			}
			switch {
			case g.Relation != "":
				v.relationRef(ip, g.RelationRef)
			case g.List != "":
				attr("list", g.List, TypeSet)
			case g.Shares != "" || g.With != "":
				attr("shares", g.Shares, "")
				m := userRefRe.FindStringSubmatch(g.With)
				if m == nil || m[0] != g.With {
					v.add(ip+".with", "with is $user.<attribute>")
				} else {
					v.userRefs(ip+".with", g.With)
				}
			}
			if (g.Name == GrantOwner || g.Relation != "") && a.Owner == "" {
				v.add(p+".owner", "owner is required: %s is about the item's owner", ip)
			}
		}
	}
	check(p+".who", a.Who)
	check(p+".default", a.Default)
	for _, level := range sortedKeys(a.Levels) {
		check(p+".levels."+level, a.Levels[level])
		if len(a.Levels[level]) == 0 {
			v.add(p+".levels."+level, "say who this level admits")
		}
	}
	for _, r := range a.Except {
		if _, ok := v.s.Relations[r]; !ok {
			v.add(p+".except", "%q is not a declared relation", r)
		}
	}
	if len(a.Except) > 0 && a.Owner == "" {
		v.add(p+".owner", "owner is required: except is about people related to the owner")
	}
}

// UsesRelations reports whether ranking an entity needs the social graph for its audience.
func (a *AudienceSpec) UsesRelations() bool {
	if a == nil {
		return false
	}
	return len(a.Except) > 0 || slices.ContainsFunc(a.allGrants(), func(g Grant) bool { return g.Relation != "" })
}
