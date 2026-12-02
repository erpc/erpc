package telemetry

import "slices"

// projection maps a full-schema value tuple onto the label set a Vec exposes.
// It is resolved once per family under the installed policy, so a family
// without conditional rules pays only the identity check per observation.
type projection struct {
	// idx lists the schema positions the Vec exposes, in schema order.
	idx []int

	// conds are the exposed labels whose value depends on the series: a label
	// some series keep and others drop. Nil for a family with no such label.
	conds []condLabel

	// identity: every schema label is exposed and none is conditional, so
	// values pass through untouched.
	identity bool
}

// condLabel decides, per series, whether one exposed label keeps its value or
// is blanked to "", which collapses dropping series the way an unconditional
// drop collapses them.
type condLabel struct {
	// pos is the label's position in the projected tuple.
	pos int
	// keep is the decision of the last unconditional rule, or keep if none.
	keep bool
	// rules are the conditional rules after it, in precedence order; the last
	// one whose condition holds decides.
	rules []condRule
}

type condRule struct {
	keep bool
	when []condTerm
}

// condTerm holds when the series' value at schema position idx is one of
// values.
type condTerm struct {
	idx    int
	values []string
}

func (r condRule) holds(vals []string) bool {
	for _, t := range r.when {
		if !slices.Contains(t.values, vals[t.idx]) {
			return false
		}
	}
	return true
}

func (c condLabel) keeps(vals []string) bool {
	keep := c.keep
	for _, r := range c.rules {
		if r.holds(vals) {
			keep = r.keep
		}
	}
	return keep
}

// apply returns the values the Vec takes for the full-schema tuple vals.
func (p *projection) apply(vals []string) []string {
	if p.identity {
		return vals
	}
	out := make([]string, len(p.idx))
	for i, j := range p.idx {
		out[i] = vals[j]
	}
	for _, c := range p.conds {
		if !c.keeps(vals) {
			out[c.pos] = ""
		}
	}
	return out
}

// labels returns the label names the Vec is built with.
func (p *projection) labels(schema []string) []string {
	out := make([]string, len(p.idx))
	for i, j := range p.idx {
		out[i] = schema[j]
	}
	return out
}
