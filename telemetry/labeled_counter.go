package telemetry

import (
	"fmt"
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
)

// LabeledCounter wraps a prometheus.CounterVec whose label set is the
// intersection of a canonical schema and what the metrics customizations retain.
// Call sites always pass values for the full schema (in schema order); the
// wrapper forwards only the retained positions to the underlying Vec.
//
// Counters need label customization more than histograms do: dropping a label
// from a histogram only removes buckets, while a counter label like a
// caller-supplied user-agent is frequently the single largest contributor to
// /metrics size. And some counter labels are load-bearing for billing or
// attribution pipelines, so the choice has to be made per deployment rather than
// baked in.
//
// Dropping a label collapses every series that differed only in that label
// into one. The counters remain correct — their sums are preserved — but the
// dropped dimension is no longer queryable. Check downstream consumers before
// dropping a label that a billing or attribution pipeline groups by.
type LabeledCounter struct {
	opts       prometheus.CounterOpts
	metricName string
	schema     []string
	// state holds the Vec and its matching label projection as one immutable
	// value. rebuildInPlace swaps the whole thing atomically so readers never
	// see a Vec paired with the wrong projection; the two must move together.
	state atomic.Pointer[counterState]
}

// counterState is the mutable set a rebuild replaces: the underlying Vec, the
// projection that matches its label set, and the holds on its projected series
// (nil when the projection is the identity).
type counterState struct {
	proj  *projection
	vec   *prometheus.CounterVec
	holds *seriesHolds
}

// newLabeledCounterUnregistered builds the counter without registering it. This
// is the only way production counters are built: Prometheus freezes a metric's
// label-set hash for the life of the registry, so registering at package init
// would make label customizations impossible to apply later.
// DefineLabeledCounter hands the result to the manager, which registers it once
// Configure has installed the policy.
func newLabeledCounterUnregistered(opts prometheus.CounterOpts, schema []string) *LabeledCounter {
	lc := &LabeledCounter{
		opts:       opts,
		metricName: opts.Name,
		schema:     schema,
	}
	lc.state.Store(lc.buildState())
	return lc
}

// buildState resolves the label projection under the current policy and
// builds a Vec projected onto it.
func (lc *LabeledCounter) buildState() *counterState {
	family := familyName(lc.opts.Namespace, lc.opts.Subsystem, lc.opts.Name)
	proj := currentPolicy().projectionFor(family, kindCounter, lc.schema)
	return &counterState{
		proj:  proj,
		vec:   prometheus.NewCounterVec(lc.opts, proj.labels(lc.schema)),
		holds: newSeriesHolds(proj),
	}
}

// rebuildInPlace re-creates the underlying CounterVec under the CURRENT policy,
// keeping this pointer's identity so the package-level var and every call site
// that captured it stay valid. The new Vec is published with a single atomic
// store, so a concurrent WithLabelValues/Collect/Describe reader sees either the
// old state or the new one, never a torn mix of the two.
//
// Prometheus freezes dimHashesByName for a metric's fqName even after
// Unregister, so a label-set change cannot be applied by unregister+re-register:
// the rebuild has to happen while the counter is still unregistered. The manager
// is what guarantees that ordering — it rebuilds only definitions it has not yet
// registered.
func (lc *LabeledCounter) rebuildInPlace() {
	lc.state.Store(lc.buildState())
}

func (lc *LabeledCounter) Describe(ch chan<- *prometheus.Desc) { lc.state.Load().vec.Describe(ch) }
func (lc *LabeledCounter) Collect(ch chan<- prometheus.Metric) { lc.state.Load().vec.Collect(ch) }

// Reset removes every series, and with them every hold.
func (lc *LabeledCounter) Reset() {
	st := lc.state.Load()
	st.holds.reset(st.vec.Reset)
}

func (lc *LabeledCounter) assertArity(vals []string) {
	if len(vals) != len(lc.schema) {
		panic(fmt.Sprintf("labeled_counter: %s expected %d label values (%v), got %d",
			lc.metricName, len(lc.schema), lc.schema, len(vals)))
	}
}

// WithLabelValues accepts values for the FULL schema and projects them onto
// the labels the current policy retains. Panics on length mismatch to
// surface miswired call sites immediately.
func (lc *LabeledCounter) WithLabelValues(vals ...string) prometheus.Counter {
	lc.assertArity(vals)
	st := lc.state.Load()
	return st.vec.WithLabelValues(st.proj.apply(vals)...)
}

// AcquireLabelValues is WithLabelValues for a caller that keeps the returned
// Counter for the full tuple vals and releases it with DeleteLabelValues once
// idle. Acquire each full tuple once per release: the projected series stays
// while any full tuple mapped onto it is held.
func (lc *LabeledCounter) AcquireLabelValues(vals ...string) prometheus.Counter {
	lc.assertArity(vals)
	st := lc.state.Load()
	if st.holds == nil {
		return st.vec.WithLabelValues(vals...)
	}
	return acquireSeries(st.holds, st.proj.apply(vals), st.vec.WithLabelValues)
}

// DeleteLabelValues releases the FULL-schema tuple vals, honoring the same
// convention as WithLabelValues, and removes its series once no full tuple
// acquired onto it is still held. Returns true if a series existed and was
// deleted. Used by the idle sweeps to release series for label combinations
// that have gone quiet.
func (lc *LabeledCounter) DeleteLabelValues(vals ...string) bool {
	lc.assertArity(vals)
	st := lc.state.Load()
	if st.holds == nil {
		return st.vec.DeleteLabelValues(vals...)
	}
	return st.holds.release(st.proj.apply(vals), st.vec.DeleteLabelValues)
}

// ActiveLabelValues projects full-schema values onto the values the underlying
// Vec takes, so callers can key their own caches on the effective
// (post-projection) labels. This is what lets multiple full-label tuples that
// now resolve to the same series share one handle-cache entry instead of
// fighting over it.
func (lc *LabeledCounter) ActiveLabelValues(vals []string) []string {
	lc.assertArity(vals)
	return lc.state.Load().proj.apply(vals)
}
