package common

import (
	"slices"
	"sync"
	"time"

	"github.com/erpc/erpc/telemetry"
	"github.com/rs/zerolog"
)

// Invariant is one chain-tracking invariant (spec §15.3) counted by
// erpc_chain_tracker_invariant_violations_total (§17).
type Invariant string

const (
	InvariantSentAboveHead    Invariant = "sent_above_head"
	InvariantTapGap           Invariant = "tap_gap"
	InvariantRemovedUnsent    Invariant = "removed_unsent"
	InvariantPinsUnlinked     Invariant = "pins_unlinked"
	InvariantFinalHashChanged Invariant = "final_hash_changed"
	InvariantLatestRegressed  Invariant = "latest_regressed"
)

var invariants = []Invariant{
	InvariantSentAboveHead, InvariantTapGap, InvariantRemovedUnsent,
	InvariantPinsUnlinked, InvariantFinalHashChanged, InvariantLatestRegressed,
}

// tapPromiseMethods are the block reads erpc_tap_promise_broken_total
// judges (§17): by number or by hash, eth_getLogs by blockHash.
var tapPromiseMethods = []string{"eth_getBlockByNumber", "eth_getBlockByHash", "eth_getBlockReceipts", "eth_getLogs"}

// TapPromiseMethod reports whether erpc_tap_promise_broken_total judges
// method's reads.
func TapPromiseMethod(method string) bool { return slices.Contains(tapPromiseMethods, method) }

// ExportInvariants creates every invariant series of a network at 0, and
// every tap-promise series, so a network that never violated one still
// shows it holds. The series bypass the counter handle cache, whose idle
// sweep would delete them.
func ExportInvariants(projectId, network string) {
	for _, inv := range invariants {
		telemetry.MetricChainTrackerInvariantViolationsTotal.WithLabelValues(projectId, network, string(inv))
	}
	for _, m := range tapPromiseMethods {
		telemetry.MetricTapPromiseBrokenTotal.WithLabelValues(projectId, network, m)
	}
}

// BreakTapPromise counts one read of method that answered null or missing
// data for a block a tap of an instance sharing state already wrote.
func BreakTapPromise(projectId, network, method string) {
	telemetry.MetricTapPromiseBrokenTotal.WithLabelValues(projectId, network, method).Inc()
}

// ViolateInvariant counts one violation of inv and returns its log line,
// rate limited like every transition; the caller adds the numbers and
// hashes, then sends it.
func ViolateInvariant(l *zerolog.Logger, projectId, network string, inv Invariant) *zerolog.Event {
	telemetry.MetricChainTrackerInvariantViolationsTotal.WithLabelValues(projectId, network, string(inv)).Inc()
	return TransitionLog(l, zerolog.ErrorLevel, network, "invariant_violation").Str("invariant", string(inv))
}

// TransitionLogPeriod is how often one (network, kind) of transition logs
// a line: the first transition of each period does (spec §17); metrics
// count every one.
var TransitionLogPeriod = 10 * time.Second

type transitionKey struct{ network, kind string }

var transitionSamplers sync.Map // transitionKey -> *zerolog.BurstSampler

// TransitionLog is l's event at level for one state transition of kind on
// network, nil (a no-op event) when (network, kind) already logged within
// TransitionLogPeriod.
func TransitionLog(l *zerolog.Logger, level zerolog.Level, network, kind string) *zerolog.Event {
	k := transitionKey{network, kind}
	v, ok := transitionSamplers.Load(k)
	if !ok {
		v, _ = transitionSamplers.LoadOrStore(k, &zerolog.BurstSampler{Burst: 1, Period: TransitionLogPeriod})
	}
	sl := l.Sample(v.(*zerolog.BurstSampler))
	return sl.WithLevel(level).Str("network", network).Str("transition", kind)
}
