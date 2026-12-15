package policy

import (
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/health"
	"github.com/grafana/sobek"
)

// EvalContext mirrors the JS-side `ctx` argument (spec §3.2). Constructed
// per-tick and passed by value into the sobek runtime.
type EvalContext struct {
	Network       string   `json:"network"`
	Method        string   `json:"method"`
	Finality      string   `json:"finality"`
	Now           int64    `json:"now"`
	PreviousOrder []string `json:"previousOrder,omitempty"`
	LastSwitchAt  *int64   `json:"lastSwitchAt,omitempty"`
	TickCount     uint64   `json:"tickCount"`
}

func buildEvalContext(networkID, method string, state DecisionState) EvalContext {
	ctx := EvalContext{
		Network:       networkID,
		Method:        method,
		Finality:      "unknown",
		Now:           time.Now().UnixMilli(),
		PreviousOrder: state.PreviousOrder,
		TickCount:     state.TickCount,
	}
	if state.LastSwitchAt != nil {
		ms := state.LastSwitchAt.UnixMilli()
		ctx.LastSwitchAt = &ms
	}
	return ctx
}

// healthTracker is the narrow read-side interface the engine needs.
// Implemented by *health.Tracker; declared here so tests can inject a fake.
//
// `GetNetworkBlockTime` is consulted to convert block-count lag into a
// wall-clock seconds lag (`BlockHeadLagSeconds` /
// `FinalizationLagSeconds`). The tracker returns 0 until it has enough
// block-time samples; in that case the *Seconds fields stay at 0 too,
// and policies relying on time-based trips just won't fire — which is
// the correct conservative behavior on a freshly-booted engine.
type healthTracker interface {
	GetUpstreamMethodMetrics(up common.Upstream, method string, finality common.DataFinalityState) *health.TrackedMetrics
	GetUpstreamMetrics(up common.Upstream) map[string]*health.TrackedMetrics
	GetNetworkBlockTime(networkId string) time.Duration
	// CordonedReason is the effective cordon for (upstream, method) —
	// operator or automatic, wildcard shadowing the method — independent
	// of which metrics bucket the slot reads.
	CordonedReason(up common.Upstream, method string) (string, bool)
	// IsHeadFrozen: the upstream's head is benched, unchanged for its stall
	// window, and it still answers; the held ranking reads its lag as 0.
	IsHeadFrozen(up common.Upstream) bool
}

// readUpstreamMetrics builds the JS-visible metrics object for one upstream.
// Mirrors §3.1 of the spec. `finality` selects the tracker bucket — pass
// `DataFinalityStateAll` for the cross-finality rollup (used by the
// `u.metricsAcrossMethods` aggregate consumed by cross-method
// stickyPrimary picking) and the slot's specific finality for the
// per-(method, finality) view.
func readUpstreamMetrics(tr healthTracker, u common.Upstream, method string, finality common.DataFinalityState) UpstreamMetrics {
	m := tr.GetUpstreamMethodMetrics(u, method, finality)
	if m == nil {
		return UpstreamMetrics{}
	}
	out := UpstreamMetrics{
		ErrorRate:       m.ErrorRate(),
		ErrorsTotal:     m.ErrorsTotal.Load(),
		RequestsTotal:   m.RequestsTotal.Load(),
		ThrottledRate:   m.ThrottledRate(),
		MisbehaviorRate: m.MisbehaviorRate(),
		BlockHeadLag:    m.BlockHeadLag.Load(),
		FinalizationLag: m.FinalizationLag.Load(),
	}
	if m.ResponseQuantiles != nil {
		// One merge → five reads. GetQuantile calls mergedSnapshot
		// internally and each call rebuilds an ephemeral DDSketch from
		// all sub-buckets — pprof had 5× redundant merges from this
		// exact 5-line block. PolicyQuantiles shares the merge once and
		// folds in cancelled attempts as latency lower bounds.
		qs := m.PolicyQuantiles(quantileFractions[:])
		out.P50ResponseSeconds = qs[0].Seconds()
		out.P70ResponseSeconds = qs[1].Seconds()
		out.P90ResponseSeconds = qs[2].Seconds()
		out.P95ResponseSeconds = qs[3].Seconds()
		out.P99ResponseSeconds = qs[4].Seconds()
	}
	// Convert block-count lag to wall-clock seconds using the network's
	// EMA-estimated block time. Zero until the tracker has enough
	// samples — policies that trip on `*LagSeconds` thresholds will be
	// no-ops on a freshly-booted engine, by design.
	if bt := tr.GetNetworkBlockTime(u.NetworkId()); bt > 0 {
		btSec := bt.Seconds()
		out.BlockHeadLagSeconds = float64(out.BlockHeadLag) * btSec
		out.FinalizationLagSeconds = float64(out.FinalizationLag) * btSec
	}
	if r, ok := tr.CordonedReason(u, method); ok {
		out.CordonedReason = r
	}
	return out
}

// quantileFractions is the canonical p50/p70/p90/p95/p99 set
// `UpstreamMetrics` exposes. Declared once so `readUpstreamMetrics`
// and `convertTrackedMetrics` can pass the same backing array to
// `GetQuantiles` without re-allocating per call (this function runs
// in the slot tick hot path — once per (upstream, method) per tick).
var quantileFractions = [5]float64{0.50, 0.70, 0.90, 0.95, 0.99}

// sharedHelperLatencyP / sharedHelperHasTag are the property names
// `installSharedHelpers` registers on the VM's globalThis. The build
// helpers (`buildJSUpstreams`, `buildMetricsObject`) Get these once
// per tick and reuse the resulting sobek.Value for every upstream /
// metrics object — eliminating per-tick native-closure allocations.
const (
	sharedHelperLatencyP = "__sharedLatencyP"
	sharedHelperHasTag   = "__sharedHasTag"
)

// installSharedHelpers registers per-VM singleton implementations of
// `u.hasTag(tag)` (aliased as `u.is(tag)`) and `u.metrics.latencyP(q)`.
// Called ONCE per sobek runtime (by the pool's acquire) — the runtime
// outlives many ticks, so the closures here are amortized over
// thousands of slot evals.
//
// Each function uses sobek's `call.This` to read fields off the
// receiver object (the upstream or metrics view that the JS code
// invokes it on). That lets one function value serve every object
// the build helpers produce: instead of
//
//	mObj.Set("latencyP", func(call) { ... captures m.P50..m.P99 ... })  // alloc per tick × per object
//
// we do
//
//	mObj.Set("latencyP", sharedLatencyP)  // same value reused
//
// and `sharedLatencyP` reads `this.p50ResponseSeconds` etc. when
// invoked. Per-tick allocation cost for these two helpers drops to
// zero in steady state.
func installSharedHelpers(rt *common.Runtime) error {
	vm := rt.VM()
	latencyP := func(call sobek.FunctionCall) sobek.Value {
		if len(call.Arguments) == 0 || call.This == nil {
			return vm.ToValue(0.0)
		}
		this := call.This.ToObject(vm)
		if this == nil {
			return vm.ToValue(0.0)
		}
		q := call.Argument(0).ToFloat()
		if q > 1 {
			q = q / 100.0
		}
		var key string
		switch {
		case q <= 0.50:
			key = "p50ResponseSeconds"
		case q <= 0.70:
			key = "p70ResponseSeconds"
		case q <= 0.90:
			key = "p90ResponseSeconds"
		case q <= 0.95:
			key = "p95ResponseSeconds"
		default:
			key = "p99ResponseSeconds"
		}
		v := this.Get(key)
		if v == nil {
			return vm.ToValue(0.0)
		}
		return vm.ToValue(v.ToFloat() * 1000.0)
	}
	hasTag := func(call sobek.FunctionCall) sobek.Value {
		if len(call.Arguments) == 0 || call.This == nil {
			return vm.ToValue(false)
		}
		this := call.This.ToObject(vm)
		if this == nil {
			return vm.ToValue(false)
		}
		target := call.Argument(0).String()
		tagsV := this.Get("tags")
		if tagsV == nil || sobek.IsUndefined(tagsV) || sobek.IsNull(tagsV) {
			return vm.ToValue(false)
		}
		tagsObj := tagsV.ToObject(vm)
		if tagsObj == nil {
			return vm.ToValue(false)
		}
		lenV := tagsObj.Get("length")
		if lenV == nil {
			return vm.ToValue(false)
		}
		n := int(lenV.ToInteger())
		for i := 0; i < n; i++ {
			elem := tagsObj.Get(strconv.Itoa(i))
			if elem != nil && elem.String() == target {
				return vm.ToValue(true)
			}
		}
		return vm.ToValue(false)
	}
	if err := vm.GlobalObject().Set(sharedHelperLatencyP, latencyP); err != nil {
		return err
	}
	if err := vm.GlobalObject().Set(sharedHelperHasTag, hasTag); err != nil {
		return err
	}
	return nil
}

// convertTrackedMetrics is the per-method counterpart of
// readUpstreamMetrics — given an ALREADY-LOADED *TrackedMetrics
// pointer (from `tracker.GetUpstreamMetrics`), produces the same
// UpstreamMetrics view without re-reading from the tracker. Used by
// `snapshotMetrics.byMethod` to build the per-(upstream, method) map
// for the JS context's `u.metricsByMethod`.
//
// `tr` is needed for the per-network block-time lookup that converts
// block-count lag to wall-clock seconds. `u.NetworkId()` provides the
// network identity.
func convertTrackedMetrics(tr healthTracker, u common.Upstream, method string, m *health.TrackedMetrics) UpstreamMetrics {
	if m == nil {
		return UpstreamMetrics{}
	}
	out := UpstreamMetrics{
		ErrorRate:       m.ErrorRate(),
		ErrorsTotal:     m.ErrorsTotal.Load(),
		RequestsTotal:   m.RequestsTotal.Load(),
		ThrottledRate:   m.ThrottledRate(),
		MisbehaviorRate: m.MisbehaviorRate(),
		BlockHeadLag:    m.BlockHeadLag.Load(),
		FinalizationLag: m.FinalizationLag.Load(),
	}
	if m.ResponseQuantiles != nil {
		// Single merge for all 5 quantiles — see comment in
		// `readUpstreamMetrics`. This callsite multiplies by every
		// (upstream, method) in the slot, so the savings stack hard.
		qs := m.PolicyQuantiles(quantileFractions[:])
		out.P50ResponseSeconds = qs[0].Seconds()
		out.P70ResponseSeconds = qs[1].Seconds()
		out.P90ResponseSeconds = qs[2].Seconds()
		out.P95ResponseSeconds = qs[3].Seconds()
		out.P99ResponseSeconds = qs[4].Seconds()
	}
	if bt := tr.GetNetworkBlockTime(u.NetworkId()); bt > 0 {
		btSec := bt.Seconds()
		out.BlockHeadLagSeconds = float64(out.BlockHeadLag) * btSec
		out.FinalizationLagSeconds = float64(out.FinalizationLag) * btSec
	}
	if r, ok := tr.CordonedReason(u, method); ok {
		out.CordonedReason = r
	}
	return out
}

// buildJSUpstreams constructs a JS array of upstream objects ready to be
// passed to the eval function. We build via `vm.NewObject` (rather than
// letting sobek auto-convert a Go struct slice) so we can attach JS-side
// methods to each upstream — `u.hasTag(...)`, `u.is(...)`, and
// `u.metrics.latencyP(q)`.
//
// These methods exist because they read MORE naturally in policy code
// than the equivalent field-access expressions:
//
//	u.is('tier:free')           vs  u.tags.includes('tier:free')
//	u.metrics.latencyP(99)      vs  u.metrics.p99ResponseSeconds * 1000
//
// `is` is just an alias for `hasTag` (matches the engine's vocabulary
// from two directions). `latencyP` accepts either 0..1 fractions or
// 0..100 percentile numbers and returns milliseconds — it snaps to the
// nearest pre-computed quantile bucket since the underlying
// QuantileTracker isn't (and shouldn't be) exposed across the JS bridge.
// buildMetricsObject mints a JS object mirroring the `UpstreamMetrics`
// shape. Pulled out of `buildJSUpstreams` so we can build BOTH the
// slot-local view (`u.metrics`) and the cross-method aggregate
// (`u.metricsAcrossMethods`) without duplicating ~30 lines of Set calls.
func buildMetricsObject(vm *sobek.Runtime, m UpstreamMetrics, latencyPFn sobek.Value) *sobek.Object {
	mObj := vm.NewObject()
	_ = mObj.Set("errorRate", m.ErrorRate)
	_ = mObj.Set("errorsTotal", m.ErrorsTotal)
	_ = mObj.Set("requestsTotal", m.RequestsTotal)
	_ = mObj.Set("throttledRate", m.ThrottledRate)
	_ = mObj.Set("misbehaviorRate", m.MisbehaviorRate)
	_ = mObj.Set("blockHeadLag", m.BlockHeadLag)
	_ = mObj.Set("finalizationLag", m.FinalizationLag)
	_ = mObj.Set("blockHeadLagSeconds", m.BlockHeadLagSeconds)
	_ = mObj.Set("finalizationLagSeconds", m.FinalizationLagSeconds)
	_ = mObj.Set("p50ResponseSeconds", m.P50ResponseSeconds)
	_ = mObj.Set("p70ResponseSeconds", m.P70ResponseSeconds)
	_ = mObj.Set("p90ResponseSeconds", m.P90ResponseSeconds)
	_ = mObj.Set("p95ResponseSeconds", m.P95ResponseSeconds)
	_ = mObj.Set("p99ResponseSeconds", m.P99ResponseSeconds)
	if m.CordonedReason != "" {
		_ = mObj.Set("cordonedReason", m.CordonedReason)
	}
	// latencyP(quantile) → ms. Shared VM-singleton; reads
	// `this.p{50|70|90|95|99}ResponseSeconds` and snaps to bucket.
	// Same surface as before — just no per-object closure allocation
	// (installed once by the pool, see `installSharedHelpers`).
	if latencyPFn != nil {
		_ = mObj.Set("latencyP", latencyPFn)
	}
	return mObj
}

func buildJSUpstreams(vm *sobek.Runtime, ups []common.Upstream, metrics map[string]UpstreamMetrics, metricsAcrossMethods map[string]UpstreamMetrics, metricsByMethod map[string]map[string]UpstreamMetrics, evalCtx EvalContext) sobek.Value {
	// Resolve the per-VM singleton helpers once per tick — these are
	// installed by `installSharedHelpers` at pool acquire time and
	// reused for every upstream + metrics object below. nil-tolerant
	// so tests that build a bare sobek.Runtime without the pool keep
	// working.
	hasTagFn := vm.GlobalObject().Get(sharedHelperHasTag)
	latencyPFn := vm.GlobalObject().Get(sharedHelperLatencyP)

	arr := vm.NewArray()
	for i, u := range ups {
		obj := vm.NewObject()
		_ = obj.Set("id", u.Id())
		_ = obj.Set("vendor", u.VendorName())

		// Tags: expose the upstream's tag slice. `hasTag`/`is` (the
		// shared helpers) read it via `this.tags`, so we just expose
		// the data — no per-upstream closure capture needed.
		var tags []string
		if cfg := u.Config(); cfg != nil {
			_ = obj.Set("type", string(cfg.Type))
			if len(cfg.Tags) > 0 {
				tags = append(tags, cfg.Tags...)
			}
		}
		_ = obj.Set("tags", vm.ToValue(tags))

		// hasTag(tag) → bool; `is` is an alias. Shared VM-singleton
		// installed by the pool — same function value for every
		// upstream, reads `this.tags`. Zero alloc per tick (vs N native
		// closures before).
		if hasTagFn != nil {
			_ = obj.Set("hasTag", hasTagFn)
			_ = obj.Set("is", hasTagFn)
		}

		// Metrics — slot-local (`u.metrics`) and the cross-method
		// wildcard aggregate (`u.metricsAcrossMethods`) the
		// stickyPrimary scope picker reads when cohesion crosses
		// methods. When the slot itself runs at `method="*"` the two
		// are the SAME snapshot (snapshotMetrics returns a shared map
		// ref), so we expose the same object under both names to keep
		// the JS surface uniform.
		mObj := buildMetricsObject(vm, metrics[u.Id()], latencyPFn)
		_ = obj.Set("metrics", mObj)
		if metricsAcrossMethods == nil {
			_ = obj.Set("metricsAcrossMethods", mObj)
		} else if &metricsAcrossMethods != &metrics {
			_ = obj.Set("metricsAcrossMethods", buildMetricsObject(vm, metricsAcrossMethods[u.Id()], latencyPFn))
		} else {
			_ = obj.Set("metricsAcrossMethods", mObj)
		}

		// metricsByMethod — { "eth_call": {p70ms, p95ms, ...}, ... }
		// Per-method-aware predicates (`latencyDeviationAbove`) read
		// this to compare upstreams apples-to-apples on the same
		// method. Only methods with ≥1 recorded sample appear here.
		//
		// Cost-critical hot path: at 50 networks × 5 upstreams × 30
		// methods × 1 tick/sec, the previous shape (full
		// buildMetricsObject + latencyP closure per entry) generated
		// hundreds of thousands of sobek allocations per second and
		// sustained 60-80% CPU + GC pressure in prod. This minimal
		// shape exposes only what latencyDeviationAbove actually
		// reads: requestsTotal + the precomputed quantile fields as
		// plain numbers (no closure). 4 Set calls per method instead
		// of 14+closure. Users who need other per-method fields
		// (errorRate per method, etc.) can ask for an extension —
		// every additional field re-introduces a non-trivial chunk
		// of allocation pressure.
		byMethodObj := vm.NewObject()
		if perMethod := metricsByMethod[u.Id()]; perMethod != nil {
			for methodName, mm := range perMethod {
				entry := vm.NewObject()
				_ = entry.Set("requestsTotal", mm.RequestsTotal)
				_ = entry.Set("p50ms", mm.P50ResponseSeconds*1000.0)
				_ = entry.Set("p70ms", mm.P70ResponseSeconds*1000.0)
				_ = entry.Set("p90ms", mm.P90ResponseSeconds*1000.0)
				_ = entry.Set("p95ms", mm.P95ResponseSeconds*1000.0)
				_ = entry.Set("p99ms", mm.P99ResponseSeconds*1000.0)
				_ = byMethodObj.Set(methodName, entry)
			}
		}
		_ = obj.Set("metricsByMethod", byMethodObj)

		// scoreMultipliers — per-upstream weight overrides resolved for
		// THIS tick's (network, method, finality). Attached only when an
		// entry matches and carries at least one weight; `sortByScore`
		// reads it (`u.scoreMultipliers`) and merges it over the base
		// weights. ApplyDefaults inherits `upstreamDefaults.routing` onto
		// upstreams that didn't set their own, so the resolver is
		// single-source: only `u.Routing` is consulted here.
		if cfg := u.Config(); cfg != nil && cfg.Routing != nil {
			if mul := resolveScoreMultipliers(cfg.Routing, evalCtx.Network, evalCtx.Method, evalCtx.Finality); len(mul) > 0 {
				smObj := vm.NewObject()
				for k, v := range mul {
					_ = smObj.Set(k, v)
				}
				_ = obj.Set("scoreMultipliers", smObj)
			}
		}

		// creditPace / creditRemaining — account credits used this billing
		// period over the `creditAllowance` pro-rated to when the vendor's
		// count is complete (1.0 = on track to use it exactly), and allowance
		// minus credits used. Present only when the upstream sets an
		// allowance and its vendor has a usage reading, creditPace also only
		// once the count covers part of the period; the credit* predicates
		// treat absence as false.
		if usage, allowance, ok := creditUsage(u); ok {
			if pace, ok := usage.Pace(allowance); ok {
				_ = obj.Set("creditPace", pace)
			}
			_ = obj.Set("creditRemaining", allowance-usage.Used)
		}

		_ = arr.Set(strconv.Itoa(i), obj)
	}
	_ = arr.Set("length", vm.ToValue(len(ups)))
	return arr
}

// maxCreditUsageAge drops a usage reading the vendor has not refreshed for
// this long (failing usage API): the credit fields go absent and policies
// fall back to their no-allowance order rather than act on old usage.
const maxCreditUsageAge = 30 * time.Minute

func creditUsage(u common.Upstream) (common.CreditUsage, int64, bool) {
	cfg := u.Config()
	if cfg == nil || cfg.CreditAllowance == nil {
		return common.CreditUsage{}, 0, false
	}
	provider, ok := u.Vendor().(common.CreditUsageProvider)
	if !ok {
		return common.CreditUsage{}, 0, false
	}
	usage, ok := provider.CreditUsage(u.Logger(), cfg)
	if !ok || time.Since(usage.FetchedAt) > maxCreditUsageAge {
		return common.CreditUsage{}, 0, false
	}
	return usage, cfg.CreditAllowance.Credits, true
}

// resolveScoreMultipliers selects the first `routing.scoreMultipliers`
// entry whose matchers fit the current (network, method, finality) and
// returns its weights as a flat map keyed by the JS-side metric names
// (errorRate, respLatency, throttledRate, blockHeadLag, finalizationLag,
// misbehaviors) plus `overall`. Only fields the operator actually set are
// included, so `sortByScore` can distinguish "unset → inherit base" from
// "explicitly zero → drop this metric".
//
// Matcher semantics — all three must match; first matching entry wins:
//   - network / method: glob via common.WildcardMatch; empty or "*" == any.
//     A per-method entry only takes effect when the policy runs per-method
//     (evalPerMethod=true); otherwise ctx.method is the "*" wildcard slot
//     and only empty/"*" method entries apply. Likewise per-finality
//     entries need evalPerFinality=true.
//   - finality: membership in the entry's list; empty == any.
//
// Returns nil when routing is nil, has no entries, or nothing matches.
// `upstreamDefaults.routing` inheritance is handled at config-load time by
// ApplyDefaults (all-or-nothing), so this function is single-source.
func resolveScoreMultipliers(routing *common.UpstreamRoutingConfig, network, method, finality string) map[string]float64 {
	if routing == nil || len(routing.ScoreMultipliers) == 0 {
		return nil
	}
	for _, sm := range routing.ScoreMultipliers {
		if sm == nil {
			continue
		}
		if !scoreMatcherMatches(sm.Network, network) ||
			!scoreMatcherMatches(sm.Method, method) ||
			!finalityListMatches(sm.Finality, finality) {
			continue
		}
		out := make(map[string]float64, 7)
		setIf := func(key string, p *float64) {
			if p != nil {
				out[key] = *p
			}
		}
		setIf("overall", sm.Overall)
		setIf("errorRate", sm.ErrorRate)
		setIf("respLatency", sm.RespLatency)
		setIf("throttledRate", sm.ThrottledRate)
		setIf("blockHeadLag", sm.BlockHeadLag)
		setIf("finalizationLag", sm.FinalizationLag)
		setIf("misbehaviors", sm.Misbehaviors)
		// First matching entry wins even if it carries no weights — that's
		// a deliberate no-op override that shadows broader entries below it.
		if len(out) == 0 {
			return nil
		}
		return out
	}
	return nil
}

// scoreMatcherMatches treats empty / "*" as match-any and otherwise defers
// to common.WildcardMatch (the same glob engine used for method/network
// matching elsewhere). A malformed pattern fails closed (no match).
func scoreMatcherMatches(pattern, value string) bool {
	if pattern == "" || pattern == "*" {
		return true
	}
	m, err := common.WildcardMatch(pattern, value)
	return err == nil && m
}

// finalityListMatches returns true if `finality` is in the entry's list,
// or the list is empty (match-any).
func finalityListMatches(list []common.DataFinalityState, finality string) bool {
	if len(list) == 0 {
		return true
	}
	for _, f := range list {
		if f.String() == finality {
			return true
		}
	}
	return false
}

// StepEntry is one row in the per-tick step-trail the stdlib pushes
// while the JS chain executes. Captured Go-side from `__policyStepLog`
// after `runEval`. Used by diagnostic surfaces (admin endpoints, the
// simulator's "policy history" detail view) and by DEBUG-level eRPC
// logging.
//
// Wire-format-friendly: every field JSON-marshals into a stable shape.
// `Args` is held as raw JSON because the JS-side captures arbitrary
// shallow objects (predicate reasons, tag patterns, score presets) —
// we don't want to flatten through a Go struct that'd lose fields.
type StepEntry struct {
	Step      string          `json:"step"`
	Args      json.RawMessage `json:"args,omitempty"`
	InIDs     []string        `json:"inIds"`
	OutIDs    []string        `json:"outIds"`
	Dropped   []string        `json:"dropped,omitempty"`
	Added     []string        `json:"added,omitempty"`
	Reordered bool            `json:"reordered,omitempty"`
}

// EvalResult bundles everything `runEval` produces from one tick — the
// chain's final order plus the diagnostic trail. Returning a struct
// instead of a 4-tuple keeps the slot caller readable and gives the
// step-log/annotation channels somewhere to grow.
type EvalResult struct {
	OrderedIDs []string
	Scores     map[string]float64
	// StepLog is the chronological trail of stdlib steps invoked
	// during the eval. Order follows JS chain order. Empty when
	// step-log recording is disabled.
	StepLog []StepEntry
	// LeafReasons[upstreamID] = stable metric-label slugs ("error_rate_above",
	// "latency_p95_above", "block_head_lag_above", "not_<slug>", ...) for
	// each leaf predicate that contributed to dropping this upstream.
	// Always populated when `excludeIf` dropped the upstream (NOT gated by
	// stepLogEnabled — these drive a Prometheus counter, not a diagnostic
	// surface). One slug per leaf — `any(A,B)` excluding because A trips
	// gives `[A.slug]`; `all(A,B)` gives `[A.slug, B.slug]`; `not(A)`
	// gives `[not_<A.slug>]`. Cardinality bounded by the set of predicate
	// factories (~25). See option (c) in the metrics design doc.
	LeafReasons map[string][]string
	// ShadowReasons[upstreamID] = leaf slugs for predicates that would have
	// dropped the upstream had they been written as `excludeIf` instead of
	// `shadowExcludeIf`. Same slug shape as LeafReasons, same option-(c)
	// attribution semantics — drives `erpc_selection_shadow_exclusion_total`
	// so operators can audition a new (or removed) rule in production
	// before flipping it for real.
	ShadowReasons map[string][]string
	// ProbeVerdicts[upstreamID] = the probe-eligibility verdict matrix
	// accumulated by exclude-family steps (excludeIf / excludeTag /
	// removeCordoned). Eligible = at least one probe-eligible step would
	// drop the upstream; Blocking = at least one probe-blocking step
	// would. An entry exists only for upstreams some tracked step judged
	// droppable; upstreams excluded by untracked means carry no entry and
	// default to probing. Always captured (drives prober candidate
	// filtering), independent of stepLogEnabled.
	ProbeVerdicts map[string]ProbeVerdict
	// MethodBlocks[upstreamID][method] = per-method blocks recorded by
	// `blockMethods`. The upstream stays in OrderedIDs; the engine drops
	// it per request for the blocked method only. Always captured.
	MethodBlocks map[string]map[string]MethodBlock
	// StickyHeld is true when `stickyPrimary` ACTIVELY held the previous
	// primary this tick (i.e. challenger would have won under a no-sticky
	// ordering, but cooldown or hysteresis kept the incumbent). Drives
	// `erpc_selection_sticky_hold_total{upstream=<held primary>}`.
	StickyHeld bool
	// ProbeConfig is the options object the chain's `probeExcluded(...)`
	// step deposited on `__probeConfig` this tick, or nil if the step
	// wasn't called. The engine reconciles a per-network Prober against
	// this: non-nil → ensure a Prober exists with this config; nil
	// (across all of the network's slots) → tear the Prober down.
	ProbeConfig *ProbeConfig
}

// runEval executes the compiled eval program against the snapshot.
// Returns the ordered upstream IDs the eval produced AND the per-upstream
// `score` map the JS attached during scoring (via `sortByScore(...)`).
// The scores map is what makes the engine the single source of truth
// for policy ranking — diagnostics no longer need to re-implement the
// PREFER_FASTEST weight formula in Go (drift risk, e.g. p90 vs p70 quantile).
// Entries missing from the map mean "this upstream was added after the
// scoring step" (probeExcluded / forceInclude) and has no comparable
// score.
//
// `stepLogEnabled` toggles the per-step chain trail. When true, each
// stdlib step pushes an entry into a JS global that this function reads
// back and surfaces in `EvalResult.StepLog`. When false (production
// default), the JS wrapper skips the per-step record entirely — zero
// overhead beyond the function-call indirection.
func runEval(
	pool *runtimePool,
	cfg *common.SelectionPolicyConfig,
	ups []common.Upstream,
	metrics map[string]UpstreamMetrics,
	metricsAcrossMethods map[string]UpstreamMetrics,
	metricsByMethod map[string]map[string]UpstreamMetrics,
	evalCtx EvalContext,
	stepLogEnabled bool,
	sticky *stickyStore,
) (*EvalResult, error) {
	tsSentinel := common.IsTSFunctionSentinel(cfg.EvalFunc)
	if !tsSentinel && cfg.CompiledProgram == nil {
		return nil, fmt.Errorf("selectionPolicy.eval has no compiled program")
	}

	rt, err := pool.acquire()
	if err != nil {
		return nil, fmt.Errorf("acquire sobek runtime: %w", err)
	}
	defer pool.release(rt)

	vm := rt.VM()

	var fn sobek.Callable
	if tsSentinel {
		// TS path: the user's whole module was already evaluated in this
		// runtime by the pool primer, and the function is registered on
		// `globalThis.__erpcFns[id]` with its native closure scope.
		id := common.TSFunctionSentinelID(cfg.EvalFunc)
		fnsRaw := vm.GlobalObject().Get("__erpcFns")
		if fnsRaw == nil || sobek.IsUndefined(fnsRaw) || sobek.IsNull(fnsRaw) {
			return nil, fmt.Errorf("ts selectionPolicy.evalFunc lookup: __erpcFns registry not populated (user script did not run?)")
		}
		fnsObj := fnsRaw.ToObject(vm)
		if fnsObj == nil {
			return nil, fmt.Errorf("ts selectionPolicy.evalFunc lookup: __erpcFns is not an object")
		}
		fnValue := fnsObj.Get(id)
		if fnValue == nil || sobek.IsUndefined(fnValue) || sobek.IsNull(fnValue) {
			return nil, fmt.Errorf("ts selectionPolicy.evalFunc lookup: id %q not found in __erpcFns", id)
		}
		var ok bool
		fn, ok = sobek.AssertFunction(fnValue)
		if !ok {
			return nil, fmt.Errorf("%w: __erpcFns[%q] is not a function", ErrInvalidReturn, id)
		}
	} else {
		// YAML path: compile-once Program; running it returns the
		// (parens-wrapped) arrow expression which evaluates to the
		// function value.
		fnValue, err := vm.RunProgram(cfg.CompiledProgram)
		if err != nil {
			return nil, fmt.Errorf("evaluate program: %w", err)
		}
		var ok bool
		fn, ok = sobek.AssertFunction(fnValue)
		if !ok {
			return nil, fmt.Errorf("%w: expression did not evaluate to a function", ErrInvalidReturn)
		}
	}

	upsValue := buildJSUpstreams(vm, ups, metrics, metricsAcrossMethods, metricsByMethod, evalCtx)
	ctxValue := vm.ToValue(evalCtx)

	// Per-tick globals consumed by the stdlib (probeExcluded reads the full
	// input universe; sticky/cooldown read ctx). Cleared on the way out so
	// the pooled runtime cannot leak references across ticks.
	if err := vm.GlobalObject().Set("__policyCtx", ctxValue); err != nil {
		return nil, err
	}
	if err := vm.GlobalObject().Set("__policyAllUpstreams", upsValue); err != nil {
		return nil, err
	}
	// Step-log scaffolding — the stdlib wrapper around `define(name, fn)`
	// pushes one entry per chainable step when this flag is true.
	// When disabled (production default — gated by debug-level logger
	// or simulator), skip the per-tick `NewArray` allocation entirely;
	// the stdlib never reads `__policyStepLog` while `Enabled=false`
	// so it can stay undefined. Reset (rather than left over from a
	// previous enabled tick) so a flag flip doesn't leak old entries.
	if err := vm.GlobalObject().Set("__policyStepLogEnabled", stepLogEnabled); err != nil {
		return nil, err
	}
	if stepLogEnabled {
		if err := vm.GlobalObject().Set("__policyStepLog", vm.NewArray()); err != nil {
			return nil, err
		}
	} else {
		if err := vm.GlobalObject().Set("__policyStepLog", sobek.Undefined()); err != nil {
			return nil, err
		}
	}
	// Per-upstream leaf-reason slugs populated by `excludeIf`. Reset to
	// a fresh empty object each tick. Drives the
	// `erpc_selection_exclusion_total{reason}` metric with option (c)
	// leaf attribution — `any(A,B)` excluding via A attributes to A's slug.
	// Unlike StepLog, this is ALWAYS captured (it's a metric input, not a
	// diagnostic-only payload), so it ignores `stepLogEnabled`.
	if err := vm.GlobalObject().Set("__policyLeafReasons", vm.NewObject()); err != nil {
		return nil, err
	}
	// Per-upstream probe-eligibility verdicts from exclude-family steps.
	// Reset each tick; consumed by the slot to filter the prober's
	// candidate set. Always captured, independent of `stepLogEnabled`.
	if err := vm.GlobalObject().Set("__policyProbeVerdicts", vm.NewObject()); err != nil {
		return nil, err
	}
	// Per-upstream "would-have-been-excluded" leaf slugs from
	// `shadowExcludeIf`. Reset each tick; the metric emitter consumes it
	// to drive `erpc_selection_shadow_exclusion_total`. Always captured
	// (production-default), independent of `stepLogEnabled`.
	if err := vm.GlobalObject().Set("__policyShadowReasons", vm.NewObject()); err != nil {
		return nil, err
	}
	// Per-upstream, per-method blocks from `blockMethods`. Reset each tick.
	if err := vm.GlobalObject().Set("__policyMethodBlocks", vm.NewObject()); err != nil {
		return nil, err
	}
	// Cleared each tick to detect active stickyPrimary holds.
	if err := vm.GlobalObject().Set("__policyStickyHeld", false); err != nil {
		return nil, err
	}
	// Cleared each tick. `probeExcluded(opts)` deposits its options here;
	// `readProbeConfig` drains it after the eval and the engine
	// reconciles a per-network Prober against it.
	if err := vm.GlobalObject().Set("__probeConfig", sobek.Undefined()); err != nil {
		return nil, err
	}
	// Cross-slot sticky register: stickyPrimary({scope}) reads/writes
	// this via two Go-side helpers installed below. Closes over `sticky`
	// + the eval's network/method/finality so the JS caller only needs
	// to pass the scope value. Empty store on `sticky == nil` (test
	// fixtures that don't wire an engine) — reads return undefined and
	// writes no-op, so the JS falls back to slot-local sticky state.
	getShared := func(scope string) sobek.Value {
		if sticky == nil {
			return sobek.Undefined()
		}
		key := resolveStickyKey(common.EvalScope(scope), evalCtx.Network, evalCtx.Method, evalCtx.Finality)
		primary, lastSwitchAt, ok := sticky.Get(key)
		if !ok || primary == "" {
			return sobek.Undefined()
		}
		obj := vm.NewObject()
		_ = obj.Set("primary", primary)
		_ = obj.Set("lastSwitchAt", lastSwitchAt)
		return obj
	}
	setShared := func(scope, primary string, lastSwitchAt int64) {
		if sticky == nil || primary == "" {
			return
		}
		key := resolveStickyKey(common.EvalScope(scope), evalCtx.Network, evalCtx.Method, evalCtx.Finality)
		sticky.Set(key, primary, lastSwitchAt)
	}
	if err := vm.Set("__getSharedSticky", getShared); err != nil {
		return nil, err
	}
	if err := vm.Set("__setSharedSticky", setShared); err != nil {
		return nil, err
	}
	defer func() {
		_ = vm.GlobalObject().Set("__policyCtx", sobek.Undefined())
		_ = vm.GlobalObject().Set("__policyAllUpstreams", sobek.Undefined())
		_ = vm.GlobalObject().Set("__policyStepLogEnabled", false)
		_ = vm.GlobalObject().Set("__policyStepLog", sobek.Undefined())
		_ = vm.GlobalObject().Set("__policyLeafReasons", sobek.Undefined())
		_ = vm.GlobalObject().Set("__policyShadowReasons", sobek.Undefined())
		_ = vm.GlobalObject().Set("__policyProbeVerdicts", sobek.Undefined())
		_ = vm.GlobalObject().Set("__policyMethodBlocks", sobek.Undefined())
		_ = vm.GlobalObject().Set("__policyStickyHeld", false)
		_ = vm.GlobalObject().Set("__probeConfig", sobek.Undefined())
		// Stub the sticky helpers back to no-ops so the pooled runtime
		// cannot leak a closure referencing this tick's store after
		// release. (The next runEval reinstalls them.)
		_ = vm.Set("__getSharedSticky", sobek.Undefined())
		_ = vm.Set("__setSharedSticky", sobek.Undefined())
	}()

	result, err := fn(sobek.Undefined(), upsValue, ctxValue)
	if err != nil {
		return nil, fmt.Errorf("call eval: %w", err)
	}

	out, err := extractOrderedResult(vm, result, ups)
	if err != nil {
		return nil, err
	}

	if stepLogEnabled {
		// Chronological chain trail (one entry per stdlib step). Gated
		// because it allocates per-step (inIds/outIds/dropped/added) and
		// is a diagnostic surface, not a metric input.
		if steps, err := readStepLog(vm); err == nil {
			out.StepLog = steps
		}
	}

	// LeafReasons + ShadowReasons + StickyHeld are read every tick (not
	// gated by stepLogEnabled). They feed Prometheus counters in the
	// slot's emitMetrics, not the diagnostic-only step trail.
	// `LeafReasons` may contain `"@step:NAME"` sentinel entries
	// recording the primitive that dropped each upstream — split out by
	// the slot before metric emit.
	out.LeafReasons = readReasonsMap(vm, "__policyLeafReasons")
	out.ShadowReasons = readReasonsMap(vm, "__policyShadowReasons")
	out.ProbeVerdicts = readProbeVerdicts(vm)
	out.MethodBlocks = readMethodBlocks(vm)
	if heldVal := vm.GlobalObject().Get("__policyStickyHeld"); heldVal != nil && !sobek.IsUndefined(heldVal) && !sobek.IsNull(heldVal) {
		out.StickyHeld = heldVal.ToBoolean()
	}
	out.ProbeConfig = readProbeConfig(vm)

	return out, nil
}

// readProbeConfig drains the JS-side `__probeConfig` global into a Go
// ProbeConfig. Returns nil when `probeExcluded(...)` wasn't called in
// the chain. Tolerates malformed input (missing fields take defaults;
// non-object value returns nil) — a misconfigured probe step
// shouldn't fail the eval.
func readProbeConfig(vm *sobek.Runtime) *ProbeConfig {
	v := vm.GlobalObject().Get("__probeConfig")
	if v == nil || sobek.IsUndefined(v) || sobek.IsNull(v) {
		return nil
	}
	obj, ok := v.(*sobek.Object)
	if !ok {
		return nil
	}
	cfg := &ProbeConfig{
		SampleRate:       0.1,
		MinSamples:       10,
		MinSamplesWindow: 60 * time.Second,
		MaxConcurrent:    4,
		Timeout:          10 * time.Second,
	}
	if srVal := obj.Get("sampleRate"); srVal != nil && !sobek.IsUndefined(srVal) && !sobek.IsNull(srVal) {
		sr := srVal.ToFloat()
		if sr < 0 {
			sr = 0
		} else if sr > 1 {
			sr = 1
		}
		cfg.SampleRate = sr
	}
	if msVal := obj.Get("minSamples"); msVal != nil && !sobek.IsUndefined(msVal) && !sobek.IsNull(msVal) {
		ms := int(msVal.ToInteger())
		if ms < 0 {
			ms = 0
		}
		cfg.MinSamples = ms
	}
	if mswVal := obj.Get("minSamplesWindow"); mswVal != nil && !sobek.IsUndefined(mswVal) && !sobek.IsNull(mswVal) {
		switch mswVal.ExportType().String() {
		case "string":
			if d, err := time.ParseDuration(mswVal.String()); err == nil && d > 0 {
				cfg.MinSamplesWindow = d
			}
		default:
			if ms := mswVal.ToInteger(); ms > 0 {
				cfg.MinSamplesWindow = time.Duration(ms) * time.Millisecond
			}
		}
	}
	if mcVal := obj.Get("maxConcurrent"); mcVal != nil && !sobek.IsUndefined(mcVal) && !sobek.IsNull(mcVal) {
		mc := int(mcVal.ToInteger())
		if mc < 1 {
			mc = 1
		}
		cfg.MaxConcurrent = mc
	}
	if toVal := obj.Get("timeout"); toVal != nil && !sobek.IsUndefined(toVal) && !sobek.IsNull(toVal) {
		// String duration ("10s") or numeric ms.
		switch toVal.ExportType().String() {
		case "string":
			if d, err := time.ParseDuration(toVal.String()); err == nil && d > 0 {
				cfg.Timeout = d
			}
		default:
			if ms := toVal.ToInteger(); ms > 0 {
				cfg.Timeout = time.Duration(ms) * time.Millisecond
			}
		}
	}
	return cfg
}

// readReasonsMap deserializes a JS-side `{ [upstreamId]: string[] }`
// global (populated by `excludeIf` → __policyLeafReasons or
// `shadowExcludeIf` → __policyShadowReasons) into a Go map. Empty map on
// missing / malformed input — attribution is best-effort and shouldn't
// break the eval if the JS-side wiring drifts.
// ProbeVerdict is one upstream's row in the exclusion verdict matrix.
// Eligible / Blocking drive shadow probing; Lag records whether any
// lag-based exclusion rule (`blockNumberLagAbove`, `blockSecondsLagAbove`,
// `finalizationLagAbove`, `finalizationSecondsLagAbove`, or `removeByLag`)
// would drop the upstream, regardless of step order; Static records whether
// an explicit static exclusion step (`excludeTag`, `excludeId`,
// `excludeVendor`, `whereNot`) would drop it, regardless of step order.
// See EvalResult.ProbeVerdicts.
type ProbeVerdict struct {
	Eligible bool
	Blocking bool
	Lag      bool
	Static   bool
}

// ShouldProbe resolves the matrix rule: probe iff at least one
// probe-eligible step would drop the upstream AND no probe-blocking step
// would. The zero value (no verdicts) resolves to true — upstreams
// excluded only by untracked steps keep prior probe-everything behavior.
func (v ProbeVerdict) ShouldProbe() bool {
	if v.Blocking {
		return false
	}
	return true
}

func readProbeVerdicts(vm *sobek.Runtime) map[string]ProbeVerdict {
	v := vm.GlobalObject().Get("__policyProbeVerdicts")
	if v == nil || sobek.IsUndefined(v) || sobek.IsNull(v) {
		return nil
	}
	obj, ok := v.(*sobek.Object)
	if !ok {
		return nil
	}
	keys := obj.Keys()
	if len(keys) == 0 {
		return nil
	}
	out := make(map[string]ProbeVerdict, len(keys))
	for _, k := range keys {
		entryVal := obj.Get(k)
		if entryVal == nil {
			continue
		}
		entry, ok := entryVal.(*sobek.Object)
		if !ok {
			continue
		}
		pv := ProbeVerdict{}
		if e := entry.Get("e"); e != nil {
			pv.Eligible = e.ToBoolean()
		}
		if b := entry.Get("b"); b != nil {
			pv.Blocking = b.ToBoolean()
		}
		if l := entry.Get("l"); l != nil {
			pv.Lag = l.ToBoolean()
		}
		if s := entry.Get("s"); s != nil {
			pv.Static = s.ToBoolean()
		}
		out[k] = pv
	}
	return out
}

// MethodBlock is one (upstream, method) block recorded by `blockMethods`.
type MethodBlock struct {
	Probe   bool     `json:"probe"`
	Reasons []string `json:"reasons,omitempty"`
}

// readMethodBlocks drains `__policyMethodBlocks`
// ({ [upstreamId]: { [method]: { probe, reasons } } }). Malformed entries
// are skipped, like the other attribution maps.
func readMethodBlocks(vm *sobek.Runtime) map[string]map[string]MethodBlock {
	v := vm.GlobalObject().Get("__policyMethodBlocks")
	if v == nil || sobek.IsUndefined(v) || sobek.IsNull(v) {
		return nil
	}
	raw, ok := v.Export().(map[string]interface{})
	if !ok || len(raw) == 0 {
		return nil
	}
	out := make(map[string]map[string]MethodBlock, len(raw))
	for id, perMethodRaw := range raw {
		perMethod, ok := perMethodRaw.(map[string]interface{})
		if !ok {
			continue
		}
		blocks := make(map[string]MethodBlock, len(perMethod))
		for method, entryRaw := range perMethod {
			entry, ok := entryRaw.(map[string]interface{})
			if !ok {
				continue
			}
			b := MethodBlock{}
			b.Probe, _ = entry["probe"].(bool)
			if reasons, ok := entry["reasons"].([]interface{}); ok {
				for _, r := range reasons {
					if s, ok := r.(string); ok && s != "" {
						b.Reasons = append(b.Reasons, s)
					}
				}
			}
			blocks[method] = b
		}
		if len(blocks) > 0 {
			out[id] = blocks
		}
	}
	return out
}

func readReasonsMap(vm *sobek.Runtime, globalName string) map[string][]string {
	v := vm.GlobalObject().Get(globalName)
	if v == nil || sobek.IsUndefined(v) || sobek.IsNull(v) {
		return nil
	}
	obj, ok := v.(*sobek.Object)
	if !ok {
		return nil
	}
	keys := obj.Keys()
	if len(keys) == 0 {
		return nil
	}
	out := make(map[string][]string, len(keys))
	for _, k := range keys {
		arrVal := obj.Get(k)
		if arrVal == nil {
			continue
		}
		arrObj, ok := arrVal.(*sobek.Object)
		if !ok {
			continue
		}
		lenVal := arrObj.Get("length")
		if lenVal == nil {
			continue
		}
		n := int(lenVal.ToInteger())
		if n <= 0 {
			continue
		}
		slugs := make([]string, 0, n)
		for i := 0; i < n; i++ {
			item := arrObj.Get(fmt.Sprintf("%d", i))
			if item == nil || sobek.IsUndefined(item) || sobek.IsNull(item) {
				continue
			}
			s := item.String()
			if s == "" {
				continue
			}
			slugs = append(slugs, s)
		}
		if len(slugs) > 0 {
			out[k] = slugs
		}
	}
	return out
}

// readStepLog deserializes the JS-side `__policyStepLog` global into Go
// `[]StepEntry`. Tolerates a missing / non-array value (returns nil) —
// step-log is purely diagnostic and shouldn't break the request path.
func readStepLog(vm *sobek.Runtime) ([]StepEntry, error) {
	v := vm.GlobalObject().Get("__policyStepLog")
	if v == nil || sobek.IsUndefined(v) || sobek.IsNull(v) {
		return nil, nil
	}
	// Marshal the JS value to JSON then unmarshal into our struct. The
	// double-hop is cheap (the array is small — one entry per stdlib step
	// invocation, typically <30 per tick) and dodges the trickier sobek
	// "Export" path which loses untyped object fields.
	exported := v.Export()
	raw, err := json.Marshal(exported)
	if err != nil {
		return nil, err
	}
	var entries []StepEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, err
	}
	return entries, nil
}

// extractOrderedResult validates that `result` is an array of upstreams
// whose ids match the input set. Returns the ordered IDs AND a
// map of id → score (from each entry's `.score` field, set by the JS
// `sortByScore` step). Score map omits entries that don't have a
// `.score` field (typically: probed/forced-included upstreams).
func extractOrderedResult(vm *sobek.Runtime, result sobek.Value, ups []common.Upstream) (*EvalResult, error) {
	if result == nil || sobek.IsUndefined(result) || sobek.IsNull(result) {
		return nil, fmt.Errorf("%w: eval returned null/undefined", ErrInvalidReturn)
	}
	obj, ok := result.(*sobek.Object)
	if !ok {
		return nil, fmt.Errorf("%w: eval returned %T", ErrInvalidReturn, result)
	}

	known := make(map[string]bool, len(ups))
	for _, u := range ups {
		known[u.Id()] = true
	}

	lengthV := obj.Get("length")
	if lengthV == nil {
		return nil, fmt.Errorf("%w: eval result is not an array (no length)", ErrInvalidReturn)
	}
	length := int(lengthV.ToInteger())

	ids := make([]string, 0, length)
	scores := make(map[string]float64, length)
	for i := 0; i < length; i++ {
		entry := obj.Get(strconv.Itoa(i))
		if entry == nil || sobek.IsUndefined(entry) {
			continue
		}
		entryObj, ok := entry.(*sobek.Object)
		if !ok {
			return nil, fmt.Errorf("%w: result entry %d is not an object", ErrInvalidReturn, i)
		}
		idVal := entryObj.Get("id")
		if idVal == nil {
			return nil, fmt.Errorf("%w: result entry %d has no id", ErrInvalidReturn, i)
		}
		id := idVal.String()
		if !known[id] {
			return nil, fmt.Errorf("%w: result entry %d has unknown id %q", ErrInvalidReturn, i, id)
		}
		ids = append(ids, id)
		if sv := entryObj.Get("score"); sv != nil && !sobek.IsUndefined(sv) && !sobek.IsNull(sv) {
			scores[id] = sv.ToFloat()
		}
	}
	return &EvalResult{OrderedIDs: ids, Scores: scores}, nil
}
