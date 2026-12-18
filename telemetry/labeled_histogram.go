package telemetry

import (
	"fmt"
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
)

// LabeledHistogram wraps a prometheus.HistogramVec whose label set is the
// intersection of a canonical schema and what the metrics customizations retain.
// Call sites always pass values for the full schema (in schema order); the
// wrapper forwards only the retained positions to the underlying Vec.
type LabeledHistogram struct {
	opts       prometheus.HistogramOpts
	metricName string
	schema     []string

	// configBuckets records that the declaration left Buckets empty, meaning
	// this histogram takes whatever metrics.histogramBuckets resolves to. The
	// histograms that declare their own buckets do so because the global
	// latency buckets resolve their range poorly, and must keep them.
	configBuckets bool

	// state holds the Vec and its matching label projection as one immutable
	// value, swapped atomically by rebuildInPlace so a concurrent reader never
	// pairs a Vec with the wrong projection.
	state atomic.Pointer[histogramState]
}

// histogramState is the mutable set a rebuild replaces: the underlying Vec, the
// projection that matches its label set, and the holds on its projected series
// (nil when the projection is the identity).
type histogramState struct {
	proj  *projection
	vec   *prometheus.HistogramVec
	holds *seriesHolds
}

// NewLabeledHistogram creates a HistogramVec under the current policy without
// registering it. Production histograms go through DefineLabeledHistogram, which
// hands the result to the manager; call this directly only when you need custom
// registration (e.g. a private registry in tests).
func NewLabeledHistogram(opts prometheus.HistogramOpts, schema []string) *LabeledHistogram {
	lh := &LabeledHistogram{
		opts:          opts,
		metricName:    opts.Name,
		schema:        schema,
		configBuckets: len(opts.Buckets) == 0,
	}
	lh.state.Store(buildHistogramState(opts, schema))
	return lh
}

// buildHistogramState resolves the label projection under the current policy
// and builds a Vec projected onto it, using the buckets in opts.
func buildHistogramState(opts prometheus.HistogramOpts, schema []string) *histogramState {
	family := familyName(opts.Namespace, opts.Subsystem, opts.Name)
	proj := currentPolicy().projectionFor(family, kindHistogram, schema)
	return &histogramState{
		proj:  proj,
		vec:   prometheus.NewHistogramVec(opts, proj.labels(schema)),
		holds: newSeriesHolds(proj),
	}
}

// rebuildInPlace re-creates the underlying HistogramVec under the CURRENT policy.
// `buckets` replaces the declared boundaries when `explicit` — a customization
// named this family's buckets — or when the declaration left them empty and takes
// whatever metrics.histogramBuckets resolves to. Keeps this pointer's identity so
// the package-level var and every call site that captured it stay valid, and
// publishes the new Vec with a single atomic store. Must run before
// registration, for the same dimHashesByName reason as
// LabeledCounter.rebuildInPlace.
func (lh *LabeledHistogram) rebuildInPlace(buckets []float64, explicit bool) {
	opts := lh.opts
	if explicit || lh.configBuckets {
		opts.Buckets = buckets
	}
	lh.state.Store(buildHistogramState(opts, lh.schema))
}

func (lh *LabeledHistogram) Describe(ch chan<- *prometheus.Desc) { lh.state.Load().vec.Describe(ch) }
func (lh *LabeledHistogram) Collect(ch chan<- prometheus.Metric) { lh.state.Load().vec.Collect(ch) }

// WithLabelValues accepts values for the FULL schema and projects them onto
// the labels the current policy retains. Panics on length mismatch to
// surface miswired call sites immediately.
func (lh *LabeledHistogram) WithLabelValues(vals ...string) prometheus.Observer {
	if len(vals) != len(lh.schema) {
		panic(fmt.Sprintf("labeled_histogram: %s expected %d label values (%v), got %d",
			lh.metricName, len(lh.schema), lh.schema, len(vals)))
	}
	st := lh.state.Load()
	return st.vec.WithLabelValues(st.proj.apply(vals)...)
}

// Reset removes every series, and with them every hold.
func (lh *LabeledHistogram) Reset() {
	st := lh.state.Load()
	st.holds.reset(st.vec.Reset)
}

// AcquireLabelValues is WithLabelValues for a caller that keeps the returned
// Observer for the full tuple vals and releases it with DeleteLabelValues once
// idle. Acquire each full tuple once per release: the projected series stays
// while any full tuple mapped onto it is held.
func (lh *LabeledHistogram) AcquireLabelValues(vals ...string) prometheus.Observer {
	if len(vals) != len(lh.schema) {
		panic(fmt.Sprintf("labeled_histogram: %s expected %d label values (%v), got %d",
			lh.metricName, len(lh.schema), lh.schema, len(vals)))
	}
	st := lh.state.Load()
	if st.holds == nil {
		return st.vec.WithLabelValues(vals...)
	}
	return acquireSeries(st.holds, st.proj.apply(vals), st.vec.WithLabelValues)
}

// DeleteLabelValues releases the FULL-schema tuple vals, in the same schema
// order as WithLabelValues, and removes its series from the underlying
// HistogramVec once no full tuple acquired onto that series is still held.
// Without projection every tuple is its own series and is removed at once.
//
// Returns true if a series existed and was deleted, false if no such
// label combination was registered or other holds keep it.
//
// Used by the health tracker's idle-sweep loop to release Prometheus
// series for label combinations (method × userId × agentName, …) that
// haven't been observed in `idleEvictionAfter` — bounds the
// `/metrics` page's cardinality under method-flood attacks.
func (lh *LabeledHistogram) DeleteLabelValues(vals ...string) bool {
	if len(vals) != len(lh.schema) {
		panic(fmt.Sprintf("labeled_histogram: %s expected %d label values (%v), got %d",
			lh.metricName, len(lh.schema), lh.schema, len(vals)))
	}
	st := lh.state.Load()
	if st.holds == nil {
		return st.vec.DeleteLabelValues(vals...)
	}
	return st.holds.release(st.proj.apply(vals), st.vec.DeleteLabelValues)
}

// ActiveLabelValues projects full-schema values onto the values the underlying
// Vec takes. Useful for callers that want to key their own caches on the
// effective (post-projection) labels so multiple full-label tuples that resolve
// to the same underlying series share a single cache entry.
func (lh *LabeledHistogram) ActiveLabelValues(vals []string) []string {
	if len(vals) != len(lh.schema) {
		panic(fmt.Sprintf("labeled_histogram: %s expected %d label values (%v), got %d",
			lh.metricName, len(lh.schema), lh.schema, len(vals)))
	}
	return lh.state.Load().proj.apply(vals)
}
