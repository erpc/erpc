package svm

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/health"
	"github.com/erpc/erpc/telemetry"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog"
)

const DefaultToleratedSlotRollback = 1024

// DefaultPollInterval matches the Solana block time (~400ms). Ticks any faster burn
// upstream RPC quota without materially improving freshness.
const DefaultPollInterval = 400 * time.Millisecond

// maxConsecutiveSlotPollSkips bounds how many consecutive ticks the traffic
// gate may skip the two getSlot calls. Live traffic proves freshness, but the
// poller must periodically observe on its own — a stream of suggestions from a
// single busy method must never fully starve independent verification.
// ponytail: fixed bound mirrors the relay-skip cap proven in Lava-derived
// routers; make it configurable only if a real workload needs it.
const maxConsecutiveSlotPollSkips = 4

// deadPollsBeforeUnhealthy is how many consecutive ALL-failed polls cordon an
// upstream. A poll is alive when any probe answers (anything short of
// transport silence — a JSON-RPC error, a 429, or a 5xx all prove the
// endpoint is alive), or when the traffic gate skipped the getSlot calls
// (live traffic is proof of life). One all-failed poll can be a transient
// blip hitting all probes at once; two in a row means nothing is answering.
//
// The other two call sites are deliberately NOT throttled either, because
// their VALUES move at chain rate (~2.5-3.7 slots/sec, measured) and each is
// a live bound:
//
//   - getSlot(finalized) IS the getBlock guard's bound at finalized commitment
//     — which includes every request that pins no commitment — so a staler tip
//     directly widens the window of requests that escape to upstreams.
//   - getSlot(processed) is the bound for non-finalized routing.
//   - getMaxShredInsertSlot bounds every commitment level, and
//     tipStalenessMargin is derived from the assumption that this snapshot is
//     at most ONE debounce old. Throttling it without widening that margin
//     would silently start rejecting slots the upstreams actually hold.
//
// ponytail: fixed bound, promote to SvmNetworkConfig only if a deployment
// needs a different dead-detection latency than ~2 polls.
const deadPollsBeforeUnhealthy = 2

// floorRetryInterval spaces floor probes (getBlocksWithLimit(0, 1)) per
// upstream until the first observation lands. After that the floor is frozen,
// as EVM's earliestBlockPlus is at updateRate 0, unless a firstAvailableSlotPlus
// bound's updateRate asks for re-probes (floorUpdateRate).
//
// Freezing is safe for routing: a pruning node's floor only rises, so a frozen
// floor is LOWER than the true one. It can only under-exclude — one wasted round
// trip the sweep already absorbs — and never wrongly exclude. A floor DROP (a
// node re-provisioned with longer history behind a stable endpoint) is seen
// only on restart or with updateRate set.
const floorRetryInterval = 30 * time.Second

// Static request payloads — avoid allocating on every tick.
var (
	reqGetSlotProcessed      = []byte(`{"jsonrpc":"2.0","id":1,"method":"getSlot","params":[{"commitment":"processed"}]}`)
	reqGetSlotFinalized      = []byte(`{"jsonrpc":"2.0","id":1,"method":"getSlot","params":[{"commitment":"finalized"}]}`)
	reqGetMaxShredInsertSlot = []byte(`{"jsonrpc":"2.0","id":1,"method":"getMaxShredInsertSlot","params":[]}`)
	reqGetOldestStoredBlock  = []byte(`{"jsonrpc":"2.0","id":1,"method":"getBlocksWithLimit","params":[0,1]}`)
)

var _ common.SvmStatePoller = (*SvmStatePoller)(nil)

type SvmStatePoller struct {
	projectId string
	appCtx    context.Context
	logger    *zerolog.Logger
	upstream  common.Upstream
	tracker   *health.Tracker

	latestSlotShared    data.CounterInt64SharedVariable
	finalizedSlotShared data.CounterInt64SharedVariable

	// firstAvailableSlotShared is this upstream's LEDGER FLOOR — the lowest
	// slot it can still serve, the oldest block getBlocksWithLimit returns.
	// Created with ignoreRollbackOf = 0 so a DECREASE is accepted: a node
	// re-provisioned from a longer snapshot, or a vendor enabling long-term
	// storage, legitimately drops its floor. The error asymmetry forces that
	// choice — a floor stuck too HIGH excludes an upstream that can serve,
	// while a floor stuck too LOW costs one wasted round trip.
	firstAvailableSlotShared data.CounterInt64SharedVariable

	// firstAvailableSlotKnown separates "observed floor of 0" from "never
	// observed". The counter cannot: GetValue() returns 0 for both, and 0 is a
	// real answer — a genesis-backed archive reports it. Conflating them would
	// make a full-history upstream read as "history starts at MIN(others)",
	// i.e. unknown reading as unavailable.
	firstAvailableSlotKnown atomic.Bool

	// firstAvailableSlotPending is set when a stale refresh timed out (or
	// otherwise returned without establishing known). TryUpdateIfStale's
	// UpdateMaxWait path marks the counter fresh with a nil error while the
	// fetch continues asynchronously — that freshness must NOT be read as a
	// peer-seeded observation on the next tick's fast path.
	firstAvailableSlotPending atomic.Bool

	// shredInsertSlotShared is the upstream's getMaxShredInsertSlot. Only
	// polls report it, so its freshness tells that a peer polled within the
	// debounce (see Poll).
	shredInsertSlotShared data.CounterInt64SharedVariable
	// sharedState takes the poll turns at turnKey (see Poll).
	sharedState           data.SharedStateRegistry
	turnKey               string
	maxShredInsertSlotLag atomic.Int64
	healthy               atomic.Bool

	// debounceInterval is the GATE: the minimum wall-clock interval between
	// network polls (see SvmNetworkConfig.StatePollerDebounce). The ticker fires
	// at the fixed, cheap DefaultPollInterval; this gate throttles the actual
	// fan-out. Stored as nanoseconds so SetDebounceInterval can update it
	// race-free while Poll reads it. NB: it must NOT also drive the ticker period
	// — a ticker firing at exactly the gate value skips every other tick (the
	// gate compares against lastPollAt recorded at poll completion, always a hair
	// under the interval), halving the effective cadence.
	debounceInterval atomic.Int64
	lastPollAt       atomic.Int64

	// lastExternalLatestAt / lastExternalFinalizedAt stamp (UnixMilli) the most
	// recent EXTERNAL slot observation (live-traffic context.slot harvest or
	// shared-state suggestion) per commitment view. The poll loop uses them as
	// the traffic gate: when both views are fresher than the debounce window,
	// the two getSlot calls are skipped. Only the public Suggest* entry points
	// stamp these — the poller's own fetches go through the private variants,
	// so a poll can never satisfy its own gate.
	lastExternalLatestAt    atomic.Int64
	lastExternalFinalizedAt atomic.Int64
	// slotPollSkips counts consecutive traffic-gated skips; guarded by pollMu.
	slotPollSkips int
	// consecutiveDeadPolls counts the polls in a row with no probe
	// answering, as the upstream's turn record holds it for every instance
	// that shares state (SharedStateRegistry.EndTurn), else as this instance
	// counted. probeNoSignal polls move it neither way. healthy is false
	// from deadPollsBeforeUnhealthy on. Guarded by pollMu.
	consecutiveDeadPolls int
	pollMu               sync.Mutex

	// skipProcessed gates the getSlot(processed) probe
	// (svm.skipProcessedSlotProbe, default false = poll): true skips the
	// probe and lets the finalized probe feed LatestSlot — only safe on
	// ~1-slot finality chains. Atomic zero value is "poll", matching the
	// config default.
	skipProcessed atomic.Bool

	// loopStarted guards the polling goroutine. Bootstrap is retried on the
	// SAME poller instance (the upstream initializer reuses a pending Upstream
	// and re-runs the whole bootstrap task after a failed genesis validation),
	// and every unguarded `go e.loop(...)` leaks a ticker goroutine that only
	// appCtx cancellation can stop. pollMu and the debounce gate suppress the
	// duplicate I/O but not the goroutine growth. Mirrors EvmStatePoller.started.
	loopStarted atomic.Bool
	// loopsRunning counts LIVE polling goroutines. Invariant: never above 1;
	// back to 0 once appCtx cancellation tears the loop down.
	loopsRunning atomic.Int32

	// demand is the network's poll demand (BindDemand): a tick probes only
	// while it has demand. Nil until the upstream joins a network.
	demand atomic.Pointer[common.PollDemand]

	// cordonedByHealth records whether THIS poller took the upstream out of
	// rotation, making cordon/uncordon edge-triggered and keeping a recovery
	// from lifting an operator's manual cordon. See applyHealthToRouting.
	cordonedByHealth atomic.Bool
}

func NewSvmStatePoller(
	projectId string,
	appCtx context.Context,
	logger *zerolog.Logger,
	up common.Upstream,
	tracker *health.Tracker,
	sharedState data.SharedStateRegistry,
) *SvmStatePoller {
	networkId := up.NetworkId()
	lg := logger.With().Str("component", "svmStatePoller").Str("networkId", networkId).Logger()

	latestKey := fmt.Sprintf("svm/latestSlot/%s", common.UniqueUpstreamKey(up))
	finalizedKey := fmt.Sprintf("svm/finalizedSlot/%s", common.UniqueUpstreamKey(up))
	shredInsertKey := fmt.Sprintf("svm/maxShredInsertSlot/%s", common.UniqueUpstreamKey(up))
	turnKey := fmt.Sprintf("svm/pollTurn/%s", common.UniqueUpstreamKey(up))

	firstAvailableKey := fmt.Sprintf("svm/firstAvailableSlot/%s", common.UniqueUpstreamKey(up))

	latestShared := sharedState.GetCounterInt64(latestKey, DefaultToleratedSlotRollback)
	finalizedShared := sharedState.GetCounterInt64(finalizedKey, DefaultToleratedSlotRollback)
	// ignoreRollbackOf = 0: the shred watermark drops when a load balancer
	// swaps in a node behind, and the lag must follow it down at once, as it
	// did when the watermark was a local field.
	shredInsertShared := sharedState.GetCounterInt64(shredInsertKey, 0)
	// ignoreRollbackOf = 0 accepts every change, including decreases, and also
	// disables the non-positive guard — required here, because 0 is a legal
	// floor. DefaultToleratedSlotRollback is for fork detection on a HEAD; a
	// floor has no forks. No OnLargeRollback callback either: a floor decrease
	// is normal operation, not the wrong-node signal that callback reports.
	firstAvailableShared := sharedState.GetCounterInt64(firstAvailableKey, 0)

	e := &SvmStatePoller{
		projectId:             projectId,
		appCtx:                appCtx,
		logger:                &lg,
		upstream:              up,
		tracker:               tracker,
		latestSlotShared:      latestShared,
		finalizedSlotShared:   finalizedShared,
		shredInsertSlotShared: shredInsertShared,
		sharedState:           sharedState,
		turnKey:               turnKey,

		firstAvailableSlotShared: firstAvailableShared,
	}

	// Any accepted floor CHANGE marks the floor known and refreshes the gauge,
	// whatever produced it (this instance's fetch, or a peer's push). OnValue
	// is edge-triggered: it cannot cover an initial load that raced this
	// registration, nor a propagated value equal to the counter's current one
	// (a peer's floor of 0 into a zero-valued counter). Those paths are closed
	// by refreshFirstAvailableSlot's not-stale fast path — but ONLY when no
	// local refresh is still pending a real observation (see
	// firstAvailableSlotPending).
	firstAvailableShared.OnValue(func(v int64) {
		e.firstAvailableSlotPending.Store(false)
		e.firstAvailableSlotKnown.Store(true)
		e.gauge(telemetry.MetricUpstreamSvmFirstAvailableSlot).Set(float64(v))
	})

	// Counter callbacks, mirroring EvmStatePoller (evm_state_poller.go:157-171).
	// OnValue is the ONLY tracker feed for slots: it fires once per ACCEPTED
	// value whatever the source — this poller's fetch, a live-traffic
	// context.slot suggestion, or cross-instance propagation of the shared
	// counter — and stays silent when the counter rejects a lower slot, so the
	// tracker can never be fed a slot the counter itself refused.
	if tracker != nil {
		latestShared.OnValue(func(value int64) {
			// Processed-slot lag drives score-based upstream selection on every
			// path, not just the consensus slot-lag pre-filter. Solana slots
			// carry no block timestamp, so pass 0 (EVM passes 0 here too, to
			// avoid attributing a remote update's timestamp locally).
			e.tracker.SetLatestBlockNumber(e.upstream, value, 0)
		})
		finalizedShared.OnValue(func(value int64) {
			e.tracker.SetFinalizedBlockNumber(e.upstream, value)
		})

		// A slot jump backwards past DefaultToleratedSlotRollback is the
		// non-canonical / wrong-node signal: a load balancer swapping in a node
		// on another fork, a snapshot restore, or a cross-wired endpoint.
		latestShared.OnLargeRollback(func(currentVal, newVal int64) {
			e.tracker.RecordBlockHeadLargeRollback(e.upstream, "latest", currentVal, newVal)
		})
		finalizedShared.OnLargeRollback(func(currentVal, newVal int64) {
			e.tracker.RecordBlockHeadLargeRollback(e.upstream, "finalized", currentVal, newVal)
		})
	}

	// A latest report ends the wake's wait the moment it lands: this poll's
	// processed answer, traffic, or a peer's push (refreshed).
	latestShared.OnReport(e.refreshed)

	// Start healthy — flipped to false only after deadPollsBeforeUnhealthy
	// consecutive all-failed polls. "Not yet observed" must never read as
	// unhealthy (see applyHealthToRouting).
	e.healthy.Store(true)
	// skipProcessed stays at its zero value (false = poll). Skipping is
	// correct only on ~1-slot-finality chains and is strictly opt-in
	// (svm.skipProcessedSlotProbe: true).
	return e
}

func (e *SvmStatePoller) IsObjectNull() bool {
	return e == nil
}

// recoverPanic keeps a panic in a poll tick or fan-out goroutine from taking
// down the whole erpc process (which serves every other network too).
func (e *SvmStatePoller) recoverPanic(where string) {
	if r := recover(); r != nil {
		e.recoverPanicValue(where, r)
	}
}

func (e *SvmStatePoller) recoverPanicValue(where string, r interface{}) {
	e.logger.Error().
		Interface("panic", r).
		Str("where", where).
		Bytes("stack", debug.Stack()).
		Msg("recovered from panic in svm state poller")
}

func (e *SvmStatePoller) Bootstrap(ctx context.Context) error {
	// The debounce gate defaults to one slot when not configured. It may have
	// already been set via SetDebounceInterval (config can arrive before
	// Bootstrap), so only fill the default when still unset.
	if e.debounceInterval.Load() <= 0 {
		e.debounceInterval.Store(int64(DefaultPollInterval))
	}
	e.logger.Debug().
		Dur("tickInterval", DefaultPollInterval).
		Dur("debounce", time.Duration(e.debounceInterval.Load())).
		Msg("bootstrapping svm state poller")

	// The ticker stays at the fixed one-slot cadence (cheap, no I/O); the
	// debounce gate in Poll throttles the actual network fan-out to the
	// configured rate.
	//
	// Idempotent w.r.t. the loop: at most one goroutine per poller instance no
	// matter how many times Bootstrap runs. Genesis validation (the caller's
	// fail-closed gate) may still be retried freely.
	if !e.loopStarted.CompareAndSwap(false, true) {
		e.logger.Debug().Msg("svm state poller loop already running; skipping duplicate start")
		return nil
	}

	go e.loop(DefaultPollInterval)
	return nil
}

// SetDebounceInterval wires the effective poll-throttle gate (per-upstream
// override when set, else SvmNetworkConfig.StatePollerDebounce — see
// upstream.SetNetworkConfig). Callable at any time; takes effect on the next
// ticker fire.
func (e *SvmStatePoller) SetDebounceInterval(d time.Duration) {
	if d > 0 {
		e.debounceInterval.Store(int64(d))
	}
}

// SetSkipProcessedSlotProbe wires SvmNetworkConfig.SkipProcessedSlotProbe
// (see upstream.SetNetworkConfig). Callable at any time; takes effect on
// the next poll. Default false (probe runs).
func (e *SvmStatePoller) SetSkipProcessedSlotProbe(v bool) {
	e.skipProcessed.Store(v)
}

// BindDemand gates the poll loop on the network's poll demand.
func (e *SvmStatePoller) BindDemand(d *common.PollDemand) {
	e.demand.Store(d)
}

// loop polls at each tick with poll demand (spec §6.8 poll demand); a tick
// without it is owed, and the wake pays it. The first tick polls without
// demand, as EvmStatePoller.Bootstrap does: the floors and tips the first
// request routes on are known by then. The ticker and Poll's debounce gate
// bound the rate, so a paid tick needs no reset.
func (e *SvmStatePoller) loop(interval time.Duration) {
	e.loopsRunning.Add(1)
	defer e.loopsRunning.Add(-1)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	warm := true
	// woken is set while a tick is owed: the wake that pays it closes it.
	var woken <-chan struct{}
	for {
		select {
		case <-e.appCtx.Done():
			e.logger.Debug().Msg("shutting down svm state poller due to app context interruption")
			return
		case <-ticker.C:
			// The network binds demand after the loop starts (the
			// upstream bootstraps before it joins): read it at the tick.
			if d := e.demand.Load(); !warm && d != nil && !d.Tick(time.Now()) {
				// Woken before Active: a wake latches active before it
				// closes Woken, so a wake that Active misses closes woken.
				woken = d.Woken()
				if !d.Active() {
					continue
				}
			}
		case <-woken:
		}
		warm, woken = false, nil
		func() {
			defer e.recoverPanic("loop")
			nctx, cancel := context.WithTimeout(e.appCtx, 15*time.Second)
			defer cancel()
			if err := e.Poll(nctx); err != nil && !errors.Is(nctx.Err(), context.Canceled) {
				e.logger.Warn().Err(err).Msg("svm state poll failed")
			}
			// The woken poll may reuse a view reported before the wake that
			// is due after it (Poll): no report lands then. A probe that
			// answers with no slot (a 429, a 5xx, a JSON-RPC error) leaves
			// the view the quiet spell left, however fresh.
			e.refreshed(e.latestSlotShared.ReportAt())
		}()
	}
}

// refreshed tells the network's poll demand that the latest view reported
// at at stands until its next poll is due, a debounce on: a view due at or
// after the wake ends the wait of reads sent since the wake (spec §6.8).
// Routing never reads a shadow's view.
func (e *SvmStatePoller) refreshed(at time.Time) {
	if d := e.demand.Load(); d != nil && !e.upstream.Config().IsShadow() {
		d.Refreshed(at.Add(time.Duration(e.debounceInterval.Load())))
	}
}

// Poll fans out up to three RPC calls in parallel. Each result updates its own
// field so a single failure doesn't blank the others. Shred-insert lag is
// computed after the fan-out joins — otherwise the getMaxShredInsertSlot
// goroutine races against the getSlot goroutine and reads a stale (or zero)
// latest slot.
//
// Traffic gate: when live traffic has refreshed BOTH the latest and finalized
// slot views within the debounce window (via SuggestLatestSlot /
// SuggestFinalizedSlot, fed by upstreamPostForward_trackContextSlot), the two
// getSlot calls are skipped this tick — traffic already proved slot freshness,
// and on paid vendor RPCs the poller is the dominant background cost.
// Bounded by maxConsecutiveSlotPollSkips so suggestions can never fully
// replace the poller's own observations.
//
// getMaxShredInsertSlot always runs: traffic carries no such signal, and the
// watermark advances at chain rate, so a throttled snapshot would go stale
// against indexedTipStalenessMargin and start rejecting servable slots.
//
// Liveness derives from these same probes (see deadPollsBeforeUnhealthy):
// alive when any probe answers, or when the traffic gate skipped the getSlot
// calls. No dedicated health probe — its verdict was redundant with probe
// outcomes plus the shred-lag cordon, and on a dead endpoint its failure
// re-probe was the poller's most expensive path.
//
// Instances sharing state take turns. A fresh shred-insert slot means a peer
// polled within the debounce, as only polls report it: its pushes already
// fed the shared slot views, and its answer is liveness evidence here too.
// Otherwise the poll first takes the upstream's turn
// (SharedStateRegistry.TakeTurn), so two instances that tick before either
// answer never both poll: the one that finds a peer's turn sends nothing.
// Each claimed poll records in the turn whether it found the upstream dead,
// in claim order, and an instance that finds a peer's turn takes its
// liveness verdict from that record: every instance counts the same dead
// polls in a row, so one that never wins a turn still cordons a dead
// upstream. It also reads the peer's slot reports from the store, as a store
// can watch them later than a debounce. An instance's first poll runs
// whatever a peer did, so the instance gets its own first answer; with no
// claim of its own, its outcome stays its own. Each store exchange of the
// turn waits at most turnWait: a slow store costs the turn, never the
// poll's pace.
func (e *SvmStatePoller) Poll(ctx context.Context) error {
	e.pollMu.Lock()
	defer e.pollMu.Unlock()

	d := time.Duration(e.debounceInterval.Load())
	last := e.lastPollAt.Load()
	if d > 0 && last > 0 && time.Since(time.UnixMilli(last)) < d {
		return nil
	}
	peerPolled := d > 0 && last > 0 && !e.shredInsertSlotShared.IsStale(d)
	var claim int64
	if !peerPolled {
		tctx, cancel := context.WithTimeout(ctx, turnWait(d))
		turn := e.sharedState.TakeTurn(tctx, e.turnKey, d)
		cancel()
		if !turn.Taken && last > 0 {
			if turn.Known {
				e.consecutiveDeadPolls = turn.FailedInARow
				e.healthy.Store(e.consecutiveDeadPolls < deadPollsBeforeUnhealthy)
				e.applyHealthToRouting()
			}
			// DynamoDB's watch brings the peer's reports up to 5 s late, so a
			// read this instance's wake holds would wait W for them. The
			// shred-insert slot first: once fresh it skips polls on the
			// peer's (peerPolled), and the peer published its views before it.
			// A wait of their own: a peer's held turn lock spends the turn's.
			pctx, pcancel := context.WithTimeout(ctx, turnWait(d))
			defer pcancel()
			e.shredInsertSlotShared.Pull(pctx)
			e.latestSlotShared.Pull(pctx)
			e.finalizedSlotShared.Pull(pctx)
			return nil
		}
		claim = turn.Claim
	}

	skipSlots := false
	if !peerPolled && d > 0 && e.slotPollSkips < maxConsecutiveSlotPollSkips {
		nowMs := time.Now().UnixMilli()
		window := d.Milliseconds()
		latestAt := e.lastExternalLatestAt.Load()
		finalizedAt := e.lastExternalFinalizedAt.Load()
		if window > 0 &&
			latestAt > 0 && nowMs-latestAt < window &&
			finalizedAt > 0 && nowMs-finalizedAt < window {
			skipSlots = true
		}
	}
	switch {
	case peerPolled:
	case skipSlots:
		e.slotPollSkips++
	default:
		e.slotPollSkips = 0
	}

	var wg sync.WaitGroup

	// Probe outcomes for the liveness verdict: each fan-out goroutine writes
	// only its own outcome and all are read after wg.Wait() — no atomics
	// needed, wg.Wait() is the happens-before barrier.
	var outLatest, outFinalized, outShred probeOutcome

	// Shared variable for shred → filled by the shred goroutine, read after Wait.
	// Only the shred goroutine writes, so no atomics needed.
	var shredSlot int64

	if !skipSlots && !peerPolled {
		// skipProcessedSlotProbe:true (Alpenglow mode): the finalized
		// probe feeds the latest view too, saving one call per poll.
		// A skipped probe is probeNoSignal — never dispatched — so its
		// zero-value probeDead cannot invent a dead streak when the
		// remaining probes are themselves no-signal.
		skipProcessed := e.skipProcessed.Load()
		if !skipProcessed {
			wg.Add(2)
			go func() {
				defer wg.Done()
				defer e.recoverPanic("fetchSlot.processed")
				slot, outcome := e.fetchSlot(ctx, reqGetSlotProcessed)
				outLatest = outcome
				if slot > 0 {
					e.suggestLatestSlot(slot)
				}
			}()
		} else {
			outLatest = probeNoSignal
			wg.Add(1)
		}

		go func() {
			defer wg.Done()
			defer e.recoverPanic("fetchSlot.finalized")
			slot, outcome := e.fetchSlot(ctx, reqGetSlotFinalized)
			outFinalized = outcome
			if slot > 0 {
				e.suggestFinalizedSlot(slot)
				if skipProcessed {
					// The root trails the processed tip by ~1 slot, so the
					// finalized sample is also a valid latest-view
					// observation (same rule the traffic harvest applies).
					e.suggestLatestSlot(slot)
				}
			}
		}()
	}

	if !peerPolled {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer e.recoverPanic("fetchSlot.maxShredInsert")
			shred, outcome := e.fetchSlot(ctx, reqGetMaxShredInsertSlot)
			outShred = outcome
			if shred > 0 {
				shredSlot = shred
			}
		}()
	}

	wg.Wait()
	if skipSlots {
		// Traffic dated the slot views, and TryUpdate publishes no
		// unchanged slot: publish them, so a peer that skips its poll on
		// this one dates them as this instance does.
		e.latestSlotShared.Publish()
		e.finalizedSlotShared.Publish()
	}
	// Reported after the slot views: a peer that skips its poll on this
	// report (peerPolled) finds them published first.
	if shredSlot > 0 {
		e.shredInsertSlotShared.Report(shredSlot, time.Now())
	}

	// Liveness verdict from the probe outcomes: see deadPollsBeforeUnhealthy.
	// probeNoSignal on every probe carries no evidence — the count and the
	// last verdict stand.
	anyAnswered := outLatest == probeAnswered || outFinalized == probeAnswered || outShred == probeAnswered
	anyDead := outLatest == probeDead || outFinalized == probeDead || outShred == probeDead
	switch {
	case peerPolled:
		// Only an answer reports the shred-insert slot: the peer's poll
		// answered, and recorded so.
		e.consecutiveDeadPolls = 0
	case skipSlots || anyAnswered:
		e.consecutiveDeadPolls = e.endTurn(claim, false, d)
	case anyDead:
		e.consecutiveDeadPolls = e.endTurn(claim, true, d)
	}
	e.healthy.Store(e.consecutiveDeadPolls < deadPollsBeforeUnhealthy)

	// Safe to read the latest slot now — the processed-slot goroutine has
	// joined (and on a skipped tick the shared value is traffic-fed and
	// current). Both sides are the shared values, so every instance reads
	// the same lag. Each must be fresh by its own report: after a quiet
	// spell, a processed probe that failed leaves the slot as old as the
	// spell, and the whole gap would read as ingestion lag. The last
	// verdict then stands.
	if shredSlot > 0 || peerPolled {
		if shred, latest := e.ShredInsertSlot(), e.LatestSlot(); shred > 0 && latest > 0 {
			// getMaxShredInsertSlot is the BLOCKSTORE-INGESTION watermark and is
			// structurally >= the replayed (processed) slot, so ingestion lag is
			// `maxShredInsertSlot - processedSlot` (DESIGN-MULTI-CHAIN-SOLANA.md §9.2).
			// That subtraction IS the silent-stale detector: shreds keep arriving
			// while replay stalls, so the watermark runs away from the processed
			// slot while the node still answers its state probes "ok". Subtracting the
			// other way inverts it — a degraded node then yields a negative
			// number that clamps to zero and the detector can never fire.
			lag := shred - latest
			if lag < 0 {
				// A watermark BEHIND the processed slot is structurally
				// impossible on one node, so this is a skewed pair of samples:
				// the processed slot came from a later traffic suggestion, or a
				// shared-state peer wrote a higher slot for this upstream. Skew
				// is not evidence of ingestion lag — report none rather than
				// invent a positive lag out of sampling noise.
				lag = 0
			}
			e.maxShredInsertSlotLag.Store(lag)
		}
	}

	// The floor is probed for every upstream: history routing compares floors
	// across the pool (history_sweep.go), and a declared firstAvailableSlotPlus
	// bound anchors on it. Observing it gates nothing by itself.
	//
	// It runs AFTER the fan-out joins, not inside it, because its
	// edge validation compares the sampled floor against this upstream's own
	// head — and inside the fan-out that read races the getSlot goroutine, so
	// LatestSlot() would still be 0 and the check would silently never fire.
	// The cost of serialising it is bounded: TryUpdateIfStale returns on a fast
	// path while the value is fresh, and when it does refresh, the foreground
	// wait is capped by SharedStateConfig.UpdateMaxWait with the fetch
	// continuing asynchronously.
	func() {
		defer e.recoverPanic("fetchFirstAvailableSlot")
		e.refreshFirstAvailableSlot(ctx)
	}()

	// A health verdict nobody routes on is not a defense; publish it.
	e.applyHealthToRouting()

	if !peerPolled {
		e.lastPollAt.Store(time.Now().UnixMilli())
	}
	return nil
}

// turnWait bounds each store exchange of a poll's turn (TakeTurn and its
// reads of the peer's reports, EndTurn) at a quarter of the debounce d, so
// the two exchanges of a poll add at most half a debounce to it. A slower
// store answers as a failed one: the poll goes on without the turn.
func turnWait(d time.Duration) time.Duration { return d / 4 }

// endTurn records whether this poll found the upstream dead in its turn
// record and returns the dead polls in a row that every instance counts.
// Without a claim, or with the record out of reach within turnWait(d), it
// counts from what this instance last knew.
func (e *SvmStatePoller) endTurn(claim int64, dead bool, d time.Duration) int {
	// Not the poll's context: a dead poll can spend all of it.
	ctx, cancel := context.WithTimeout(e.appCtx, turnWait(d))
	defer cancel()
	if n, ok := e.sharedState.EndTurn(ctx, e.turnKey, claim, dead); ok {
		return n
	}
	if dead {
		return e.consecutiveDeadPolls + 1
	}
	return 0
}

// probeOutcome is the per-probe liveness signal.
type probeOutcome int

const (
	// probeDead: nothing came back (transport failure, timeout, canceled) —
	// the only evidence AGAINST the endpoint.
	probeDead probeOutcome = iota
	// probeAnswered: any answer — a JSON-RPC error, 429, or 5xx all mean the
	// endpoint answered.
	probeAnswered
	// probeNoSignal: rejected locally before dispatch (circuit breaker, own
	// rate-limit budget). Never reached the wire — evidence of nothing.
	probeNoSignal
)

// fetchSlot probes one of the slot endpoints and reports the parsed slot plus
// the probe's liveness outcome. Upstream.Forward drops the response on ANY
// error, so the outcome classifies by error kind. The slot views consume
// only the parsed value, which is 0 for error/garbage answers.
func (e *SvmStatePoller) fetchSlot(ctx context.Context, payload []byte) (slot int64, outcome probeOutcome) {
	resp, err := e.call(ctx, payload)
	if resp != nil {
		defer resp.Release()
	}
	if err != nil {
		switch {
		case common.HasErrorCode(err,
			common.ErrCodeEndpointTransportFailure,
			common.ErrCodeEndpointRequestTimeout,
			common.ErrCodeEndpointRequestCanceled,
			common.ErrCodeFailsafeTimeoutExceeded,
		) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled):
			// Bare deadline/cancel surfaces when retry backoff sleeps past the
			// poll's 15s context (runRetry returns SleepCtx's serr unwrapped).
			// Treating that as probeAnswered would reset the dead streak every
			// tick and never cordon an unreachable upstream.
			return 0, probeDead
		case common.HasErrorCode(err, preDispatchErrorCodes...):
			return 0, probeNoSignal
		default:
			return 0, probeAnswered
		}
	}
	if resp == nil {
		return 0, probeDead
	}
	jrr, err := resp.JsonRpcResponse()
	if err != nil || jrr == nil {
		return 0, probeAnswered
	}
	if jrr.Error != nil {
		return 0, probeAnswered
	}
	raw := string(jrr.GetResultBytes())
	if raw == "" || raw == "null" {
		return 0, probeAnswered
	}
	// getSlot / getMaxShredInsertSlot return a bare integer.
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, probeAnswered
	}
	return v, probeAnswered
}

func (e *SvmStatePoller) call(ctx context.Context, payload []byte) (*common.NormalizedResponse, error) {
	req := common.NewNormalizedRequest(payload)
	req.SetAgentName(common.AgentNameStatePoller)
	return e.upstream.Forward(ctx, req, true, false)
}

// LatestSlot, FinalizedSlot and ShredInsertSlot read 0 (unknown, which every
// caller fails open on) once nothing observed the upstream within
// viewFreshness, or when the view is the one the last quiet spell left (due
// before the wake): the poller does not probe while its network is idle, and
// guards sized for one debounce of staleness must not judge the first
// request after an idle spell against the slots it left behind.
func (e *SvmStatePoller) LatestSlot() int64 {
	return e.fresh(e.latestSlotShared)
}

func (e *SvmStatePoller) FinalizedSlot() int64 {
	return e.fresh(e.finalizedSlotShared)
}

func (e *SvmStatePoller) ShredInsertSlot() int64 {
	return e.fresh(e.shredInsertSlotShared)
}

// viewFreshness is how old a slot observation may be and still bound
// routing: one debounce between polls plus a freshness window for the poll
// itself to land.
func (e *SvmStatePoller) viewFreshness() time.Duration {
	return time.Duration(e.debounceInterval.Load()) + health.FreshnessWindow(DefaultPollInterval)
}

// fresh dates a view by its own report: a poll's answer for that view, an
// unchanged one included (Report publishes it, so a peer dates it too), or
// a traffic observation. Another probe's answer never vouches for it: a
// poll whose finalized probe failed leaves the root as old as its last
// answer, and a stalled replay still reads as its stale slot.
func (e *SvmStatePoller) fresh(c data.CounterInt64SharedVariable) int64 {
	v, at := c.Reported()
	if time.Since(at) > e.viewFreshness() {
		return 0
	}
	// A woken poll's slow or failed probe leaves its view as the spell left
	// it, younger than viewFreshness after a short spell.
	if d := e.demand.Load(); d != nil && d.SpellLeft(at.Add(time.Duration(e.debounceInterval.Load()))) {
		return 0
	}
	return v
}

func (e *SvmStatePoller) MaxShredInsertSlotLag() int64 {
	return e.maxShredInsertSlotLag.Load()
}

// IsHealthy reports both probe-derived liveness (see deadPollsBeforeUnhealthy)
// and shred-insert-lag health. Nodes that receive shreds but don't process
// them keep answering state probes while serving stale reads, so both signals
// are required.
//
// Consumed by applyHealthToRouting on every poll tick: a false verdict cordons
// the upstream out of selection. Do not weaken it into a diagnostic-only flag.
func (e *SvmStatePoller) IsHealthy() bool {
	if !e.healthy.Load() {
		return false
	}
	if e.maxShredInsertSlotLag.Load() > common.MaxShredInsertSlotLagThreshold {
		return false
	}
	return true
}

// refreshFirstAvailableSlot re-reads this upstream's ledger floor, debounced by
// the counter itself rather than by the poll gate. TryUpdateIfStale returns on
// a fast path when the value is fresh, so calling it every tick costs one
// atomic load, and it coordinates the actual fetch across erpc instances
// through the counter's updatedAt.
//
// It sits OUTSIDE the skipSlots traffic gate for the same reason
// getMaxShredInsertSlot is: live traffic carries no floor signal, so a busy
// method must never suppress this observation.
//
// known is set only from a successful fetch, OnValue, or a not-stale fast path
// that is NOT still waiting on a timed-out refresh. TryUpdateIfStale's
// UpdateMaxWait timeout returns (initialValue, nil) while the RPC continues
// asynchronously — treating that nil as an observation would mark slot 0 known
// on a cold poller and leave firstAvailableSlotPlus enforcing from genesis if
// the async fetch later fails.
func (e *SvmStatePoller) refreshFirstAvailableSlot(ctx context.Context) {
	staleness := e.floorUpdateRate()
	if staleness == 0 {
		if e.firstAvailableSlotKnown.Load() {
			return
		}
		staleness = floorRetryInterval
	}
	wasStale := e.firstAvailableSlotShared.IsStale(staleness)
	slot, err := e.firstAvailableSlotShared.TryUpdateIfStale(ctx, staleness,
		func(ctx context.Context) (slot int64, err error) {
			// The shared counter may run this on its own goroutine, outside
			// Poll's recoverPanic; a panicking transport must not crash the process.
			defer func() {
				if r := recover(); r != nil {
					e.recoverPanicValue("fetchFirstAvailableSlot", r)
					slot, err = 0, fmt.Errorf("panic in floor probe: %v", r)
				}
			}()
			slot, err = e.fetchFirstAvailableSlot(ctx)
			if err != nil {
				// Includes -32601 from an upstream that does not implement the
				// method, and null/empty results. Returning the error leaves
				// the previous value and the known flag untouched, so that
				// upstream is never excluded.
				return 0, err
			}
			if slot < 0 {
				return 0, fmt.Errorf("negative first available slot %d", slot)
			}
			// A node's floor cannot exceed its own head. Validating that here
			// is what stops one buggy or hostile upstream from advertising a
			// floor near MaxInt64 and self-evicting from every slot-named
			// read. When LatestSlot is still 0 the check is skipped, so a cold
			// poller cannot reject a legitimate sample.
			if latest := e.latestSlotShared.GetValue(); latest > 0 && slot > latest {
				return 0, fmt.Errorf("first available slot %d is above own latest slot %d", slot, latest)
			}
			e.firstAvailableSlotPending.Store(false)
			e.firstAvailableSlotKnown.Store(true)
			e.gauge(telemetry.MetricUpstreamSvmFirstAvailableSlot).Set(float64(slot))
			return slot, nil
		})
	if err != nil {
		// A failed fetch still marks the counter fresh (markFreshAttempt), so
		// the next tick takes the fast path below. Pending keeps that path
		// from promoting the untouched 0 to an observation.
		if !e.firstAvailableSlotKnown.Load() {
			e.firstAvailableSlotPending.Store(true)
		}
		return
	}
	if e.firstAvailableSlotKnown.Load() {
		e.firstAvailableSlotPending.Store(false)
		e.gauge(telemetry.MetricUpstreamSvmFirstAvailableSlot).Set(float64(slot))
		return
	}
	if !wasStale {
		// Fast path: counter was already fresh before this call. Timeout
		// cannot produce this branch on the tick that timed out. A prior
		// timeout's markFreshAttempt CAN make a later tick look fresh with
		// no observation — firstAvailableSlotPending refuses to promote that
		// zero. Peer-seeded freshness (including a propagated 0 that fired
		// no OnValue) has pending=false and is trusted here.
		if e.firstAvailableSlotPending.Load() {
			return
		}
		e.firstAvailableSlotKnown.Store(true)
		e.gauge(telemetry.MetricUpstreamSvmFirstAvailableSlot).Set(float64(slot))
		return
	}
	// wasStale and still unknown: the foreground wait timed out (or the
	// closure never established known). Remember so a subsequent fast path
	// does not treat markFreshAttempt as a peer observation. Async success
	// clears pending via the closure / OnValue.
	e.firstAvailableSlotPending.Store(true)
}

// floorUpdateRate is the smallest updateRate set on a firstAvailableSlotPlus
// bound of this upstream, else 0 (freeze after the first observation). Same
// field, default and min-of-bounds rule as EVM's earliestBlockPlus schedule.
func (e *SvmStatePoller) floorUpdateRate() time.Duration {
	if e.upstream == nil {
		return 0
	}
	cfg := e.upstream.Config()
	if cfg == nil || cfg.Svm == nil || cfg.Svm.BlockAvailability == nil {
		return 0
	}
	var rate time.Duration
	for _, b := range []*common.SvmAvailabilityBoundConfig{cfg.Svm.BlockAvailability.Lower, cfg.Svm.BlockAvailability.Upper} {
		if b == nil || b.FirstAvailableSlotPlus == nil || b.UpdateRate <= 0 {
			continue
		}
		if r := b.UpdateRate.Duration(); rate == 0 || r < rate {
			rate = r
		}
	}
	return rate
}

// fetchFirstAvailableSlot reads the oldest block this upstream can actually
// serve: the first element of getBlocksWithLimit(0, 1). Agave answers it from
// the same storage getBlock reads — long-term storage (BigTable) when the start
// is below the local ledger, else the local ledger's first rooted slot — so the
// slot it names is servable and the one before it is not. getFirstAvailableBlock
// is NOT used: it reports only the local ledger, so a BigTable-backed node
// (Alchemy devnet: 509M) reports a floor far above slots it serves (116M).
// An empty list (no stored block, or a swallowed long-term-storage error) is no
// observation, not a floor.
func (e *SvmStatePoller) fetchFirstAvailableSlot(ctx context.Context) (int64, error) {
	resp, err := e.call(ctx, reqGetOldestStoredBlock)
	if resp != nil {
		defer resp.Release()
	}
	if err != nil {
		return 0, err
	}
	jrr, err := resp.JsonRpcResponse()
	if err != nil {
		return 0, err
	}
	if jrr.Error != nil {
		return 0, jrr.Error
	}
	var slots []int64
	if err := common.SonicCfg.Unmarshal(jrr.GetResultBytes(), &slots); err != nil {
		return 0, fmt.Errorf("parse getBlocksWithLimit result: %w", err)
	}
	if len(slots) == 0 {
		return 0, errors.New("getBlocksWithLimit(0, 1) returned no block")
	}
	return slots[0], nil
}

// gauge resolves a per-upstream gauge for this poller's upstream. Labels match
// the tracker's convention so SVM series join with the generic upstream ones.
func (e *SvmStatePoller) gauge(vec *prometheus.GaugeVec) prometheus.Gauge {
	if e.upstream == nil {
		// Same guard applyHealthToRouting applies: a poller without an
		// upstream has nothing to label a series with.
		return vec.WithLabelValues(e.projectId, "", "", "")
	}
	return vec.WithLabelValues(
		e.projectId,
		e.upstream.VendorName(),
		e.upstream.NetworkLabel(),
		e.upstream.Id(),
	)
}

// FirstAvailableSlot reports this upstream's ledger floor.
//
// known=false means never observed — a cold poller, a failed fetch, or an
// upstream without the method — and callers MUST read that as "no constraint",
// never as "nothing available".
func (e *SvmStatePoller) FirstAvailableSlot() (int64, bool) {
	if !e.firstAvailableSlotKnown.Load() {
		return 0, false
	}
	return e.firstAvailableSlotShared.GetValue(), true
}

// applyHealthToRouting publishes the poller's verdict to upstream selection.
// Cordon is the established mechanism — the default selection policy runs
// `.removeCordoned()`, so a cordoned upstream is dropped from routing for every
// request until it recovers; EvmStatePoller.cordonForChainIdMismatch is the
// precedent. Without this, IsHealthy() has no production consumer and neither
// a dead upstream nor a runaway shred-insert lag affects where traffic goes.
//
// EDGE-TRIGGERED via cordonedByHealth: Cordon/Uncordon fire only on a
// transition, never once per tick. Re-cordoning every 400ms would restamp the
// reason (spawning a fresh `erpc_upstream_cordoned` gauge series per tick and
// resetting the cordon-duration observation), and the flag also means a
// recovering poller lifts only ITS OWN cordon, never an operator's manual one.
//
// A cold poller cannot cordon: healthy starts true and maxShredInsertSlotLag
// stays 0 until a real getMaxShredInsertSlot sample lands, so "not yet
// observed" reads as healthy. Unknown != unhealthy.
//
// Recovery is observable because Upstream.Forward does not consult cordon state
// (only the selection policy does), so the poller keeps polling while cordoned.
func (e *SvmStatePoller) applyHealthToRouting() {
	if e.upstream == nil {
		return
	}
	if e.IsHealthy() {
		if e.cordonedByHealth.CompareAndSwap(true, false) {
			e.logger.Info().
				Int64("shredInsertSlotLag", e.maxShredInsertSlotLag.Load()).
				Msg("svm upstream recovered; uncordoning")
			common.UncordonClassed(e.upstream, "*", "svm state poller: probes answering and shred-insert lag back within threshold", common.CordonClassAvailability)
		}
		return
	}
	if !e.cordonedByHealth.CompareAndSwap(false, true) {
		return
	}
	reason := fmt.Sprintf("svm state poller: upstream not answering state probes (%d consecutive dead polls)", e.consecutiveDeadPolls)
	if e.healthy.Load() {
		reason = fmt.Sprintf(
			"svm state poller: shred-insert lag %d slots exceeds threshold %d (node ingests shreds but does not replay them)",
			e.maxShredInsertSlotLag.Load(), common.MaxShredInsertSlotLagThreshold,
		)
	}
	e.logger.Warn().
		Int64("shredInsertSlot", e.shredInsertSlotShared.GetValue()).
		Int64("shredInsertSlotLag", e.maxShredInsertSlotLag.Load()).
		Int64("latestSlot", e.latestSlotShared.GetValue()).
		Str("reason", reason).
		Msg("svm upstream unhealthy; cordoning out of rotation")
	common.CordonClassed(e.upstream, "*", reason, common.CordonClassAvailability)
}

// SuggestLatestSlot ingests an externally-observed processed/latest slot —
// live-traffic context.slot harvesting (upstreamPostForward_trackContextSlot)
// or a shared-state neighbor. External observations double as freshness
// evidence for the poll traffic gate; the poller's own fetches use the private
// variant so a poll never satisfies its own gate.
func (e *SvmStatePoller) SuggestLatestSlot(slot int64) {
	if slot <= 0 {
		return
	}
	e.lastExternalLatestAt.Store(time.Now().UnixMilli())
	e.latestSlotShared.TryUpdate(e.appCtx, slot, time.Now())
	// Tracker feed lives in the counter's OnValue callback (NewSvmStatePoller):
	// it also covers traffic-fed and cross-instance updates, and skips values
	// the counter rejected.
}

// suggestLatestSlot reports a poll's own answer: Report publishes it unchanged
// too, so a peer dates the view by this poll (fresh).
func (e *SvmStatePoller) suggestLatestSlot(slot int64) {
	if slot <= 0 {
		return
	}
	e.latestSlotShared.Report(slot, time.Now())
}

// SuggestFinalizedSlot is the finalized-commitment sibling of
// SuggestLatestSlot; same external-vs-internal split.
func (e *SvmStatePoller) SuggestFinalizedSlot(slot int64) {
	if slot <= 0 {
		return
	}
	e.lastExternalFinalizedAt.Store(time.Now().UnixMilli())
	e.finalizedSlotShared.TryUpdate(e.appCtx, slot, time.Now())
}

func (e *SvmStatePoller) suggestFinalizedSlot(slot int64) {
	if slot <= 0 {
		return
	}
	e.finalizedSlotShared.Report(slot, time.Now())
}
