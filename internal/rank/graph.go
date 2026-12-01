package rank

import (
	"slices"
	"time"

	"github.com/timurcravtov/walrus/internal/domain"
	"github.com/timurcravtov/walrus/internal/schema"
)

type people map[domain.UserID]bool

// graph is one relation between users, as it stands now.
type graph struct {
	out map[domain.UserID]people // who each person is connected to
	in  map[domain.UserID]people // who is connected to each person
}

func (g *graph) link(a, b domain.UserID) {
	if g.out[a] == nil {
		g.out[a] = people{}
	}
	if g.in[b] == nil {
		g.in[b] = people{}
	}
	g.out[a][b], g.in[b][a] = true, true
}

// next is who one step from a person reaches: those the person is connected to, or, backwards, those
// connected to the person.
func (g *graph) next(u domain.UserID, backwards bool) people {
	if backwards {
		return g.in[u]
	}
	return g.out[u]
}

// relationGraph is a declared relation's graph, built once per snapshot.
func (s *snapshot) relationGraph(name string) *graph {
	if g, ok := s.graphs[name]; ok {
		return g
	}
	g := s.newGraph(s.sch.Relations[name])
	s.graphs[name] = g
	return g
}

// newGraph replays a relation's events: the latest of a starting and an ending one decides.
func (s *snapshot) newGraph(spec schema.RelationSpec) *graph {
	type pair struct{ a, b domain.UserID }
	type state struct {
		on bool
		at time.Time
	}
	mode := spec.EffectiveMode()
	states := map[pair]state{}
	for _, it := range s.interactions {
		starts, ends := it.Type == spec.Via, slices.Contains(spec.Ends, it.Type)
		other := domain.UserID(it.Target)
		if !starts && !ends || it.User == other {
			continue
		}
		p := pair{it.User, other}
		if mode == schema.RelationSymmetric && p.b < p.a { // either of the two can start or end it
			p = pair{p.b, p.a}
		}
		if old, seen := states[p]; !seen || !it.TS.Before(old.at) {
			states[p] = state{on: starts, at: it.TS}
		}
	}
	g := &graph{out: map[domain.UserID]people{}, in: map[domain.UserID]people{}}
	for p, st := range states {
		switch {
		case !st.on:
		case mode == schema.RelationSymmetric:
			g.link(p.a, p.b)
			g.link(p.b, p.a)
		case mode == schema.RelationMutual:
			if states[pair{p.b, p.a}].on {
				g.link(p.a, p.b)
			}
		default:
			g.link(p.a, p.b)
		}
	}
	return g
}

// reach is everyone a relation connects the person to, themselves left out.
func (s *snapshot) reach(u domain.UserID, ref schema.RelationRef) people {
	type key struct {
		u   domain.UserID
		ref schema.RelationRef
	}
	k := key{u, ref}
	if got, ok := s.reached[k]; ok {
		return got
	}
	out := people{}
	if u != "" {
		g, back := s.relationGraph(ref.Relation), ref.Direction == schema.DirectionFromOwner
		for a := range g.next(u, back) {
			out[a] = true
			if ref.Hops == 2 {
				for b := range g.next(a, back) {
					out[b] = true
				}
			}
		}
		delete(out, u)
	}
	s.reached[k] = out
	return out
}

// viewer is someone the list must be fit to show: the requesting user, or everyone in a group.
type viewer struct {
	id    domain.UserID
	attrs map[string]domain.Value
}

// mayView reports whether the request's viewers may see an item. What cannot be established is
// denied, and a request with no viewer sees only what everyone may.
func (s *snapshot) mayView(typ string, e domain.Entity) bool {
	a := s.sch.Entities[typ].Audience
	if a == nil {
		return true
	}
	owner := domain.UserID("")
	switch a.Owner {
	case "":
	case schema.OwnerSelf:
		owner = domain.UserID(e.ID)
	default:
		id, _ := e.Attrs[a.Owner].AsString()
		owner = domain.UserID(id)
	}
	level := ""
	if a.Visibility != "" {
		level, _ = e.Attrs[a.Visibility].AsString()
	}
	grants := a.GrantsFor(level)
	if len(s.viewers) == 0 {
		return slices.ContainsFunc(grants, func(g schema.Grant) bool { return g.Name == schema.GrantEveryone })
	}
	for _, v := range s.viewers {
		if !s.admits(a, grants, owner, v, e) {
			return false
		}
	}
	return true
}

func (s *snapshot) admits(a *schema.AudienceSpec, grants schema.Grants, owner domain.UserID, v viewer, e domain.Entity) bool {
	if owner != "" && v.id == owner {
		return true
	}
	if owner != "" {
		for _, r := range a.Except {
			g := s.relationGraph(r)
			if g.out[v.id][owner] || g.in[v.id][owner] {
				return false
			}
		}
	}
	return slices.ContainsFunc(grants, func(g schema.Grant) bool {
		switch {
		case g.Name == schema.GrantEveryone:
			return true
		case g.Relation != "":
			return owner != "" && s.reach(v.id, g.RelationRef)[owner]
		case g.List != "":
			list, _ := e.Attrs[g.List].AsSet()
			return slices.Contains(list, string(v.id))
		case g.Shares != "":
			return overlap(e.Attrs[g.Shares], v.attrs[userAttr(g.With)])
		}
		return false
	})
}

func userAttr(ref string) string { return ref[len("$user."):] }

// live reports whether an item is active, has started and has not expired.
func (s *snapshot) live(i int) bool {
	lc := s.sch.Entities[s.typ].Lifecycle
	if lc == nil {
		return true
	}
	attrs := s.items[i].Attrs
	if lc.Active != nil && !slices.Contains(lc.Active.In, text(attrs[lc.Active.Attribute])) {
		return false
	}
	if t, ok := attrs[lc.Starts].AsTime(); ok && t.After(s.now) {
		return false
	}
	if t, ok := attrs[lc.Expires].AsTime(); ok && !t.After(s.now) {
		return false
	}
	return true
}
