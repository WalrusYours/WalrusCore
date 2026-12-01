package rank

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/timurcravtov/walrus/internal/schema"
)

// Unsupported lists what a valid schema asks for that this ranker does not do yet. The schema is
// still accepted, since the language allows it, but the platform is told up front instead of
// finding out from a log line.
func (r *Ranker) Unsupported(sch *schema.Schema) []schema.Issue {
	var out []schema.Issue
	add := func(path, format string, args ...any) {
		out = append(out, schema.Issue{Path: path, Message: fmt.Sprintf(format, args...)})
	}

	for _, id := range sch.SignalIDs() {
		if t := sch.Signals[id].Type; signalTypes[t].score == nil {
			add("signals."+id+".type", "signal type %s is accepted but not ranked yet; it is skipped", t)
		}
	}
	for _, name := range sortedNames(sch.Recommenders) {
		rec := sch.Recommenders[name]
		p := "recommenders." + name
		for i, src := range rec.Candidates {
			if _, ok := sources[src.Source]; !ok {
				add(fmt.Sprintf("%s.candidates[%d].source", p, i), "candidate source %s is not built yet; it adds no candidates", src.Source)
			}
		}
		if rec.Rerank != nil {
			add(p+".rerank", "re-ranking is not built yet; the list keeps its score order")
		}
		if rec.EffectiveSeed() == schema.SeedUsers {
			add(p+".seed", "group seeds are not built yet; the list is not personal (but holds only what everyone in the group may see)")
		}
		if rec.Group != nil {
			add(p+".group", "group recommendations are not built yet")
		}
		if rec.Reciprocal != nil {
			add(p+".reciprocal", "reciprocal matching is not built yet")
		}
	}
	for i, rule := range sch.Rules {
		if _, ok := rules[ruleKind(rule)]; !ok {
			add(fmt.Sprintf("rules[%d]", i), "rule %s (%s) is not built yet; it is skipped", rule.ID, ruleKind(rule))
		}
	}
	for _, name := range sch.InteractionTypes() {
		it := sch.Interactions[name]
		if it.Dedupe != "" && it.Dedupe != "none" {
			add("interactions."+name+".dedupe", "dedupe is not applied yet; every event counts")
		}
		if it.Retention != 0 {
			add("interactions."+name+".retention", "events are not deleted by age yet")
		}
	}
	for i, k := range sch.Knobs {
		for _, target := range sortedNames(k.Maps) {
			if inert(target) {
				add(fmt.Sprintf("knobs[%d].maps.%s", i, target), "what this knob moves is not built yet; moving it changes nothing")
			}
		}
	}
	for _, name := range sortedNames(sch.Experiments) {
		x := sch.Experiments[name]
		p := "experiments." + name
		if x.Method != "" && x.Method != "ab" {
			add(p+".method", "%s is not built yet; the variants are assigned as an A/B test", x.Method)
		}
		if x.Unit == "session" {
			add(p+".unit", "requests carry no session id yet, so nobody is assigned")
		}
		if x.ShadowPrecompute {
			add(p+".shadow_precompute", "shadow precompute is not built yet")
		}
	}
	for path, declared := range map[string]bool{
		"metrics":    len(sch.Metrics) > 0,
		"evaluation": sch.Evaluation != nil,
		"feedback":   sch.Feedback != nil,
		"recurrence": sch.Recurrence != nil,
	} {
		if declared {
			add(path, "this section is accepted but does nothing yet")
		}
	}
	if sch.Privacy != nil && sch.Privacy.Retention != nil {
		add("privacy.retention", "events are not deleted by age yet")
	}
	slices.SortStableFunc(out, func(a, b schema.Issue) int { return strings.Compare(section(a.Path), section(b.Path)) })
	return out
}

func sortedNames[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }

// inert reports whether a knob target is something the ranker does not read yet.
func inert(target string) bool {
	return target == "constraint.energy_center" || strings.HasPrefix(target, "rules.") ||
		strings.HasPrefix(target, "recommenders.") && strings.HasSuffix(target, ".diversity")
}

func section(path string) string {
	s, _, _ := strings.Cut(path, ".")
	s, _, _ = strings.Cut(s, "[")
	return s
}
