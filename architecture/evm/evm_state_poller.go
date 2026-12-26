package evm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/erpc/erpc/architecture/evm/integrity"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/health"
	"github.com/erpc/erpc/telemetry"
	"github.com/erpc/erpc/util"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const FullySyncedThreshold = 4

// TODO: find a clean way to pass integrity config to evm pollers for lazy-loaded
// networks (not statically configured in erpc.yaml). at the moment an "evm state poller"
// might be initiated "before" a network is physically created and configured
// (e.g. when a new network is lazy-loaded from a Repository Provider)
// Alias of the shared default so the poller counters and the health tracker
// apply the same rollback tolerance to block heads.
const DefaultToleratedBlockHeadRollback = common.DefaultToleratedBlockHeadRollback

const (
	// chainIdVerifyChainProgress is how much CHAIN PROGRESS a head move must
	// represent before it is treated as major and re-verified against a live
	// eth_chainId (see majorHeadMoveThreshold). One minute is comfortably more
	// chain than a healthy poller can miss between samples — the default state
	// poller interval is 30s — while staying far below the height difference any
	// two unrelated chains exhibit.
	chainIdVerifyChainProgress = 60 * time.Second

	// chainIdVerifyMinBlocks keeps the derived threshold off zero on a chain
	// whose measured block time is longer than the window itself.
	chainIdVerifyMinBlocks = 2

	// chainIdVerifySlowPollerMaxBlocks caps the scaled threshold when an
	// upstream explicitly configures a slow poll cadence (2*period > 60s, such
	// as 60s-300s fallback/testnet pollers or 5m finalizedPollerDebounce) so
	// fast chains advance cleanly without triggering eth_chainId on every poll
	// while cross-wired endpoints stay caught.
	chainIdVerifySlowPollerMaxBlocks = 50_000

	// chainIdCordonMatches is how many matching eth_chainId checks in a row,
	// ChainIdCordonRecheck apart, lift a chain-identity cordon: one match
	// can be a load balancer's right backend among wrong ones.
	chainIdCordonMatches = 2

	// chainIdCheckTimeout bounds the eth_chainId check of a major head move.
	chainIdCheckTimeout = 5 * time.Second
)

// askMaxCadence caps the head Ask's cadence (pollCadence).
var askMaxCadence = 12 * time.Second

// askTimeout bounds one head Ask fetch.
var askTimeout = 10 * time.Second

// The Ask's backoff cap and expiries; exported so end-to-end tests can
// shorten them.
var (
	AskMaxBackoff        = util.NewDuration(60 * time.Second)
	PollerGiveUpExpiry   = util.NewDuration(10 * time.Minute)
	ChainIdCordonRecheck = util.NewDuration(5 * time.Minute)
)

var _ common.EvmStatePoller = &EvmStatePoller{}

type EvmStatePoller struct {
	Enabled bool // stateMu guards it

	// started guards the background ticker goroutine: Bootstrap may be called
	// more than once on the same poller (upstream bootstrap tasks are retried
	// and may be re-executed against an already-registered upstream). The
	// ticker goroutine is bound to appCtx and has no other stop mechanism, so
	// spawning a duplicate would poll the upstream forever.
	started atomic.Bool
	// demand is the network's poll demand (BindDemand): the loops poll only
	// at a tick with demand. Nil until the upstream joins a network, when
	// they poll at every tick.
	demand atomic.Pointer[common.PollDemand]
	// pausedEpoch is d.WokeAt()+1 while pollLoop is parked waiting for demand,
	// 0 otherwise. Comparing against d.Active() and d.WokeAt() clears the paused
	// view immediately when a wake runs, before pollLoop unblocks.
	pausedEpoch atomic.Int64
	// bg runs every goroutine of the poller: its loop, Ask fetches,
	// verifications and probes. Wait waits for them once appCtx ended.
	bg util.Goroutines

	projectId    string
	appCtx       context.Context
	logger       *zerolog.Logger
	upstream     common.Upstream
	cfg          *common.EvmNetworkConfig
	tracker      *health.Tracker
	networkLabel string
	// polledLatest and polledFinalized count this upstream's polls,
	// bound with networkLabel (bindPolledLocked).
	polledLatest, polledFinalized prometheus.Counter
	// askCounts are the Ask counters, bound once each.
	askCounts telemetry.CounterSet[askCount]
	// stateCtx is the callState canary's context call, decided by this
	// upstream's first answer: the poller has no handle on its network's
	// state prober, which runs only from the first client request.
	stateCtx stateContext

	// When node is fully synced we don't need to query syncing state anymore.
	// A number is used so that at least X times the upstream tells us it's synced.
	// During checks, if a syncing=true is returned we must reset this counter.
	//
	// This approach slightly helps in two scenarios:
	// - When self-hosted nodes have issues flipping back and forth between syncing state.
	// - When a third-party provider is using a degraded network of upstream nodes that are in different states.
	//
	// To save memory, 0 means we haven't checked, 1+ means we have checked but it's still syncing OR
	// we haven't received enough "synced" responses to assume it's fully synced.
	synced       int8
	syncingState common.EvmSyncingState
	syncMu       sync.Mutex

	// syncingGiveUp, finalizedGiveUp and latestGiveUp are the give-ups of
	// the three poller methods (giveUp); stateMu guards them.
	syncingGiveUp, finalizedGiveUp, latestGiveUp giveUp

	// Avoid making redundant calls based on a networks block time
	// i.e. latest/finalized block is not going to change within the debounce interval
	debounceInterval time.Duration

	finalizedBlockShared data.CounterInt64SharedVariable

	// The reason to not use latestBlockTimestamp is to avoid thundering herd,
	// when a node is actively syncing and timestamp is always way in the past.
	latestBlockShared data.CounterInt64SharedVariable

	// pollSrc is set once the network binds this poller to its intake:
	// every latest header it fetches goes there (spec §6.3).
	pollSrc atomic.Pointer[pollSource]

	// headAsk is the upstream's one head fetch schedule (Ask).
	headAsk headAsk
	// clockTurn is the unix nanoseconds by which a lane's block clock
	// planned a turn of this upstream, the latest of its lanes' (ClockTurn).
	clockTurn atomic.Int64
	// pushedAt is the unix nanoseconds the upstream's last pushed head
	// passed intake (Pushed); 0 before any.
	pushedAt atomic.Int64
	// lastPollAt tracks the latest head evidence timestamp already consumed
	// by a state poll pass (poll), preserving monotonic clock precision so
	// pollLoop's next Ask requires evidence strictly newer than the prior
	// pass instead of skipping an entire interval on µs ticker jitter.
	lastPollAtMu sync.Mutex
	lastPollAt   time.Time

	// callGasCap is the upstream's measured eth_call gas cap, 0 while
	// unknown; callGasCapAt is the unix nanoseconds its last probe started,
	// dated back after one that failed without the node's answer, so a probe
	// falls due an hour after it (CallGasCap); callGasCapProbed is set once a
	// probe has ended, so an unknown cap no longer means one being measured.
	callGasCap       atomic.Uint64
	callGasCapAt     atomic.Int64
	callGasCapProbed atomic.Bool

	// chainIdRecheck is the pending eth_chainId check of a chain-identity
	// cordon, nil while none; chainIdRecheckUnwatch stops watching appCtx
	// for it; chainIdMatches counts its matching checks in a row.
	// chainIdCordonReason is the cordon's reason.
	chainIdRecheckMu      sync.Mutex
	chainIdRecheck        *time.Timer
	chainIdRecheckUnwatch func() bool
	chainIdMatches        int
	chainIdCordonReason   atomic.Value // string
	cordonHooksMu         sync.Mutex
	cordonHooks           []func()

	sharedStateRegistry data.SharedStateRegistry

	// Regional Head Mesh (works over direct peer mesh or Redis).
	sharedHead           data.SharedHeadVariable
	sharedFinalized      data.SharedHeadVariable
	headMeshCfg          *common.HeadMeshConfig
	headMeshMu           sync.RWMutex
	sharedHeadHeader     SourceHeader // newest shared head, from any pod
	sharedHeadAt         time.Time
	sharedHeadRecvAt     time.Time
	sharedLeaderBy       string    // pod of the last lease holder's head
	sharedLeaderAt       time.Time // send time of the last lease holder's head
	sharedLeaderRecvAt   time.Time // local monotonic recv time when sharedLeaderAt was accepted
	sharedLeaderRun      int       // that pod's on-time heads in a row
	headMeshLeaseUntil   time.Time // while this pod holds the lease it never follows
	headMeshBackupUntil  time.Time // while non-rank-0 HRW backup holds active backup leadership
	headMeshBackupRank   int       // HRW rank (> 0) at which backup leadership was promoted
	headMeshSilenceSince time.Time // lazy demand-anchored start of leader silence while sharedLeaderAt is zero
	headMeshLastAskAt    time.Time // last tryHeadMeshLease timestamp for idle-wake detection
	headMeshRenewing     atomic.Bool

	// Finalized head mesh state (guarded by headMeshMu).
	sharedFinAt        time.Time
	sharedFinLeaderBy  string
	sharedFinLeaderAt  time.Time
	sharedFinLeaderRun int
	finMeshLeaseUntil  time.Time

	// Optional observe-only shadow Head Mesh running side-by-side with an
	// active primary SharedStateRegistry (guarded by headMeshMu). Never mutates
	// local head state or skips live upstream fetches.
	shadowHead       data.SharedHeadVariable
	shadowHeadCfg    *common.HeadMeshConfig
	shadowHeadAt     time.Time
	shadowLeaderBy   string
	shadowLeaderAt   time.Time
	shadowLeaderRun  int
	shadowLeaseUntil time.Time

	stateMu sync.RWMutex

	// Track if updates are in progress to avoid goroutine pile-up
	finalizedUpdateInProgress sync.Mutex

	// Serializes the off-hot-path chain-identity verification for a MAJOR
	// forward jump suggested out-of-band via SuggestLatestBlock. At most one
	// verification is in flight per poller; a concurrent major suggestion is
	// dropped and re-observed on the next suggestion (or verified poll). Small
	// keep-fresh advances never touch this.
	latestMajorVerifyInProgress sync.Mutex

	// Earliest per probe tracking
	earliestByProbe              map[common.EvmAvailabilityProbeType]data.CounterInt64SharedVariable
	earliestSchedulerStarted     map[common.EvmAvailabilityProbeType]bool
	earliestInitialDetectionDone map[common.EvmAvailabilityProbeType]bool // tracks if THIS instance did initial detection
	earliestMu                   sync.RWMutex
}

// sharedCounterKey builds a shared-state counter key namespaced by the counter
// value's wire-format version (data.CounterValueSchemaVersion). Namespacing by
// version keeps erpc instances running incompatible counter formats from
// reading or writing the same key — mixing the pre-0.0.63 bare-integer format
// with the current JSON CounterInt64State on one key surfaces as an
// "expected integer" parse error and breaks block-tip coordination. Crossing a
// version boundary cold-starts the counter once; it re-seeds within a poll
// interval, so requests are unaffected.
func sharedCounterKey(parts ...string) string {
	return data.CounterValueSchemaVersion + "/" + strings.Join(parts, "/")
}

func NewEvmStatePoller(
	projectId string,
	appCtx context.Context,
	logger *zerolog.Logger,
	up common.Upstream,
	tracker *health.Tracker,
	sharedState data.SharedStateRegistry,
) *EvmStatePoller {
	networkId := up.NetworkId()
	lg := logger.With().Str("component", "evmStatePoller").Str("networkId", networkId).Logger()

	lbs := sharedState.GetCounterInt64(sharedCounterKey("latestBlock", common.UniqueUpstreamKey(up)), DefaultToleratedBlockHeadRollback)
	fbs := sharedState.GetCounterInt64(sharedCounterKey("finalizedBlock", common.UniqueUpstreamKey(up)), DefaultToleratedBlockHeadRollback)

	e := &EvmStatePoller{
		projectId:                    projectId,
		appCtx:                       appCtx,
		logger:                       &lg,
		upstream:                     up,
		tracker:                      tracker,
		latestBlockShared:            lbs,
		finalizedBlockShared:         fbs,
		sharedStateRegistry:          sharedState,
		networkLabel:                 "n/a",
		earliestByProbe:              make(map[common.EvmAvailabilityProbeType]data.CounterInt64SharedVariable),
		earliestSchedulerStarted:     make(map[common.EvmAvailabilityProbeType]bool),
		earliestInitialDetectionDone: make(map[common.EvmAvailabilityProbeType]bool),
	}
	e.bindPolledLocked()
	lbs.OnValue(func(value int64) {
		// Always pass 0 timestamp to avoid using stale/incorrect timestamps from remote updates
		// Only nodes that fetch blocks directly will emit timestamp metrics (via direct tracker update)
		e.tracker.SetLatestBlockNumber(e.upstream, value, 0)
	})
	fbs.OnValue(func(value int64) {
		e.tracker.SetFinalizedBlockNumber(e.upstream, value)
	})

	lbs.OnRewind(func(value int64) {
		e.tracker.RewindLatestBlockNumber(e.upstream, value)
	})
	lbs.OnLargeRollback(func(currentVal, newVal int64) {
		e.tracker.RecordBlockHeadLargeRollback(e.upstream, "latest", currentVal, newVal)
	})
	fbs.OnLargeRollback(func(currentVal, newVal int64) {
		e.tracker.RecordBlockHeadLargeRollback(e.upstream, "finalized", currentVal, newVal)
	})
	if tracker != nil {
		tracker.SetFetchCadence(up, e.BackedOffCadence)
		tracker.SetPollPaused(up, e.PollingPaused)
	}
	e.initHeadMesh(sharedState)

	return e
}

func (e *EvmStatePoller) Bootstrap(ctx context.Context) error {
	cfg := e.upstream.Config()
	if cfg.Evm != nil && cfg.Evm.StatePollerDebounce != 0 {
		// Guarded by stateMu: live poll goroutines read this via
		// resolveDebounce while Bootstrap may run again concurrently.
		e.stateMu.Lock()
		e.debounceInterval = cfg.Evm.StatePollerDebounce.Duration()
		e.stateMu.Unlock()
	}
	interval := cfg.Evm.StatePollerInterval.Duration()
	if interval == 0 {
		// Only the full state poll is off: the lane's block clock still
		// Asks the upstream's head.
		e.logger.Debug().Msg("skipping evm state poller for upstream as interval is 0")
		return nil
	}
	if e.skipped() {
		e.logger.Debug().Msg("skipping evm state poller for upstream as skipStatePoller is set")
		return nil
	}

	e.logger.Debug().Msgf("bootstrapping evm state poller to track upstream latest/finalized blocks and syncing states")

	if !e.startLoop(interval) {
		// A ticker goroutine is already running for this poller. Do not spawn
		// another one — just refresh the state once so the caller still gets
		// an up-to-date view.
		return e.Poll(ctx)
	}
	e.stateMu.Lock()
	e.Enabled = true
	e.stateMu.Unlock()

	err := e.Poll(ctx)
	if err == nil {
		e.logger.Info().Msgf("bootstrapped evm state poller to track upstream latest/finalized blocks and syncing states")
	}

	return err
}

// startLoop starts the poller's one poll loop unless it runs already; it
// runs until appCtx ends. Bootstrap may run again, and the started flag
// guards a loop with no other stop.
func (e *EvmStatePoller) startLoop(interval time.Duration) bool {
	if !e.started.CompareAndSwap(false, true) {
		return false
	}
	return e.bg.Go(func() { e.pollLoop(interval) })
}

// Wait waits, once appCtx ended, until no goroutine of the poller runs;
// none starts after.
func (e *EvmStatePoller) Wait() {
	if e != nil {
		if e.sharedHead != nil {
			e.sharedHead.Close()
		}
		e.bg.Wait()
	}
}

// BindDemand gates the poll loops on the network's poll demand.
func (e *EvmStatePoller) BindDemand(d *common.PollDemand) {
	if e.IsObjectNull() {
		return
	}
	e.demand.Store(d)
}

// PollingPaused reports whether this poller's head poll loop is currently
// parked waiting for network poll demand (spec §6.8). Checking both d.Active()
// and d.WokeAt() clears the paused view as soon as a wake begins, even before
// the poller goroutine resumes.
func (e *EvmStatePoller) PollingPaused() bool {
	ep := e.pausedEpoch.Load()
	if ep == 0 {
		return false
	}
	d := e.demand.Load()
	return d != nil && !d.Active() && d.WokeAt()+1 == ep
}

func randDuration(maxD time.Duration) time.Duration {
	if maxD <= 0 {
		return 0
	}
	return rand.N(maxD) // #nosec G404 -- poll scheduling jitter, not security-sensitive
}

// wakeJitter returns a bounded random stagger in [0, health.HeadReportGrace(interval))
// so upstreams waking together from a quiet spell do not stay phase-locked on
// the exact same millisecond while still never polling faster than interval.
func wakeJitter(interval time.Duration) time.Duration {
	return randDuration(health.HeadReportGrace(interval))
}

// demandWait waits for timer to fire while the network has poll demand, or for
// the wake that pays an owed tick (spec §6.8 poll demand). It returns ok=false
// once appCtx ended; woke is true when a quiet spell just ended. Whenever ok is
// true, timer has already fired and its channel is drained. When trackPause is
// true (the head poll loop), it records the quiet-spell pause so the health
// tracker does not accrue false lag or bench the upstream against peers that
// still push heads while the network is quiet.
func (e *EvmStatePoller) demandWait(timer *time.Timer, trackPause bool) (ok, woke bool) {
	// woken is set while a tick is owed: the wake that pays it closes it.
	var woken <-chan struct{}
	for {
		select {
		case <-e.appCtx.Done():
			if trackPause {
				e.pausedEpoch.Store(0)
			}
			return false, false
		case <-timer.C:
			// The network binds demand after the loop starts (the
			// upstream bootstraps before it joins): read it at the tick.
			d := e.demand.Load()
			if d == nil {
				return true, false
			}
			// Read WokeAt before Tick so any concurrent wake advances WokeAt
			// past wokeAt before ResumeHeads runs, ensuring PollingPaused
			// returns false immediately.
			wokeAt := d.WokeAt()
			if d.Tick(time.Now()) {
				if trackPause {
					e.pausedEpoch.Store(0)
				}
				return true, false
			}
			// Woken before Active: a wake latches active before it closes
			// Woken, so a wake that Active misses closes woken.
			woken = d.Woken()
			if !d.Active() {
				if trackPause {
					ep := wokeAt + 1
					if e.pausedEpoch.Swap(ep) != ep && e.tracker != nil {
						e.tracker.PauseHead(e.upstream)
					}
				}
				continue
			}
			if trackPause {
				e.pausedEpoch.Store(0)
			}
			return true, true
		case <-woken:
			if trackPause {
				e.pausedEpoch.Store(0)
			}
			return true, true
		}
	}
}

// pollLoop runs a full state poll every interval while the network has
// poll demand (spec §6.8): its latest part is met by any local fetch sent
// within latestPace, and ticks satisfied early reschedule from that fetch's
// send time rather than waiting a full extra interval.
func (e *EvmStatePoller) pollLoop(interval time.Duration) {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		ok, woke := e.demandWait(timer, true)
		if !ok {
			break
		}
		ans := e.pollPass(interval)
		timer.Reset(e.nextPollDelay(interval, ans, woke, time.Now()))
	}
	e.logger.Debug().Msg("shutting down evm state poller due to app context interruption")
}

// nextPollDelay computes how long pollLoop waits before its next pass.
// Anchoring to ans.At keeps fetches on a 1x interval cadence without HTTP RTT
// drift or 2x gaps when an off-tick fetch meets withinPace; Head Mesh
// followers target leader + a jittered offset so they read fresh pub/sub heads
// without racing the leader's RTT or stampeding on failover; waking from a
// quiet spell adds bounded wakeJitter so upstreams do not stay phase-locked.
func (e *EvmStatePoller) nextPollDelay(interval time.Duration, ans common.HeadAnswer, woke bool, now time.Time) time.Duration {
	delay := interval
	if woke {
		delay += wakeJitter(interval)
	}
	if ans.At.IsZero() {
		return delay
	}
	age := max(time.Duration(0), now.Sub(ans.At))
	minDelay := min(interval, max(e.pollCadence(), 10*time.Millisecond))
	switch ans.Outcome {
	case common.AskFetched, common.AskInflight:
		// A failed fetch, or one sent an interval ago or more (hung or slow),
		// waits a full interval: re-polling at the cadence floor would rejoin
		// the same hung fetch and run the other probes every pass. The poll's
		// own wait ending (DeadlineExceeded) is no failure: the fetch goes on.
		failed := ans.Err != nil && !errors.Is(ans.Err, context.DeadlineExceeded)
		if failed || age >= interval {
			return delay
		}
		return max(minDelay, delay-age)
	case common.AskSharedFresh:
		fb := e.headMeshFallbackAfter()
		slack := min(fb/2, interval/4)
		if age < interval {
			// Stay behind the leader's publish RTT so steady-state followers
			// resolve via zero-Redis tryHeadMeshFresh instead of racing.
			return max(minDelay, interval-age+slack/2+randDuration(slack))
		}
		// Leader is late and we skipped under the fallback budget: re-check
		// right past budget expiry (staggered across followers) instead of
		// sleeping another full interval or hammering Redis.
		return max(minDelay, min(interval, interval+fb-age+minDelay+randDuration(slack)))
	default:
		return delay
	}
}

// pollPass is one full state poll, its latest part met by any local fetch
// sent within latestPace. A panic ends the pass, never the loop.
func (e *EvmStatePoller) pollPass(interval time.Duration) (latestAns common.HeadAnswer) {
	defer e.recoverHeadPanic("poll-loop")
	// Calculate timeout based on shared state config:
	// 1. Wait for distributed lock (up to lockTtl)
	// 2. Buffer for operations (fetch block, update remote)
	const operationBuffer = 15 * time.Second
	lockTtl := e.sharedStateRegistry.GetLockTtl()
	timeout := lockTtl + operationBuffer

	// Ensure minimum timeout for basic operations
	if timeout < 30*time.Second {
		timeout = 30 * time.Second
	}

	e.logger.Debug().
		Dur("lockTtl", lockTtl).
		Dur("timeout", timeout).
		Msg("calculated poll timeout based on shared state config")

	nctx, cancel := context.WithTimeout(e.appCtx, timeout)
	defer cancel()
	var err error
	latestAns, err = e.poll(nctx, e.latestPace(interval), e.loadPollAt(), true)
	if err != nil {
		if errors.Is(nctx.Err(), context.Canceled) {
			e.logger.Info().Err(err).
				Msgf("shutting down evm state poller due to context cancellation (e.g. app exiting)")
		} else {
			e.logger.Warn().Err(err).Msgf("failed to poll evm state")
		}
	}
	return latestAns
}

func (e *EvmStatePoller) loadPollAt() time.Time {
	e.lastPollAtMu.Lock()
	at := e.lastPollAt
	e.lastPollAtMu.Unlock()
	return at
}

func (e *EvmStatePoller) recordPollAt(at time.Time, onlyIfZero bool) {
	if at.IsZero() {
		return
	}
	e.lastPollAtMu.Lock()
	if (!onlyIfZero || e.lastPollAt.IsZero()) && at.After(e.lastPollAt) {
		e.lastPollAt = at
	}
	e.lastPollAtMu.Unlock()
}

// latestPace is how old a local fetch may be and still meet a full poll's
// latest part: interval, or, while a block clock has a turn of this
// upstream planned (ClockTurn), interval plus a block, at most two
// intervals: the turn lands at most a block after it is due, so the poll
// fetches only when the clock did not send it. A clock that planned no
// turn of the upstream never holds its poll past the interval, whatever
// its block time estimate.
func (e *EvmStatePoller) latestPace(interval time.Duration) time.Duration {
	if e.tracker == nil || time.Now().UnixNano() > e.clockTurn.Load() {
		return interval
	}
	return interval + min(e.tracker.GetNetworkBlockTime(e.upstream.NetworkId()), interval)
}

// ClockTurn notes that a lane's block clock planned a turn of the
// upstream by by (spec §6.8, latestPace).
func (e *EvmStatePoller) ClockTurn(by time.Time) {
	if e.IsObjectNull() {
		return
	}
	for n := by.UnixNano(); ; {
		cur := e.clockTurn.Load()
		if cur >= n || e.clockTurn.CompareAndSwap(cur, n) {
			return
		}
	}
}

func (e *EvmStatePoller) SetNetworkConfig(cfg *common.NetworkConfig) {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	if cfg == nil || cfg.Evm == nil {
		e.logger.Warn().Msg("skipping evm state poller network config as it is nil")
		return
	}

	e.cfg = cfg.Evm
	if cfg.Alias != "" {
		e.networkLabel = cfg.Alias
	} else {
		e.networkLabel = cfg.NetworkId()
	}
	e.bindPolledLocked()
}

// bindPolledLocked binds the poll counters to networkLabel; stateMu is
// held, or e not yet shared.
func (e *EvmStatePoller) bindPolledLocked() {
	e.polledLatest = telemetry.MetricUpstreamLatestBlockPolled.WithLabelValues(e.projectId, e.upstream.VendorName(), e.networkLabel, e.upstream.Id())
	e.polledFinalized = telemetry.MetricUpstreamFinalizedBlockPolled.WithLabelValues(e.projectId, e.upstream.VendorName(), e.networkLabel, e.upstream.Id())
}

// Poll fetches the upstream's state: latest, finalized, syncing and the
// earliest probes.
func (e *EvmStatePoller) Poll(ctx context.Context) error {
	_, err := e.poll(ctx, 0, time.Time{}, false)
	return err
}

// poll is Poll with its latest part met by a local fetch sent within
// latestPace (at least the cadence) and strictly after after: requests that
// Ask the upstream often enough keep its hash vote as fresh as the interval
// poll would, and the poll sends no latest fetch of its own (spec §6.8
// periodic poll). advancePollAt advances lastPollAt unconditionally (used by
// periodic pollPass); explicit Poll calls only seed lastPollAt when still zero
// so mid-interval manual/retry polls can still satisfy the next scheduled tick.
func (e *EvmStatePoller) poll(ctx context.Context, latestPace time.Duration, after time.Time, advancePollAt bool) (common.HeadAnswer, error) {
	var wg sync.WaitGroup
	var errs []error
	ermu := &sync.Mutex{}
	var latestAns common.HeadAnswer

	// Latest: an Ask with a hash need, a local fetch (spec §6.3, §6.8):
	// a hash vote, and the block time sample of a poll-only network; the
	// block clock's turn of this upstream meets it. The poll waits for it
	// as long as for the finalized counter's refresh, and the fetch goes
	// on without it: a node that holds its answer must not hold the
	// upstream's registration.
	wg.Add(1)
	go func() {
		defer wg.Done()
		actx, cancel := context.WithTimeout(ctx, e.sharedStateRegistry.GetUpdateMaxWait())
		defer cancel()
		ans := e.Ask(actx, common.HeadNeedHash, latestPace, after, common.AskPoll)
		latestAns = ans
		e.recordPollAt(ans.At, !advancePollAt)
		err := ans.Err
		if err != nil && actx.Err() != nil && ctx.Err() == nil {
			return
		}
		if err != nil {
			e.logger.Debug().Err(err).Msg("failed to get latest block number in evm state poller")
			ermu.Lock()
			errs = append(errs, err)
			ermu.Unlock()
			return
		}
	}()

	// Fetch finalized block (if upstream supports)
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := e.PollFinalizedBlockNumber(ctx)
		if err != nil {
			e.logger.Debug().Err(err).Msg("failed to get finalized block number in evm state poller")
			ermu.Lock()
			errs = append(errs, err)
			ermu.Unlock()
		}
	}()

	// Fetch "syncing" state
	wg.Add(1)
	go func() {
		defer wg.Done()
		e.syncMu.Lock()
		defer e.syncMu.Unlock()

		upsCfg := e.upstream.Config()
		if upsCfg.Evm != nil && upsCfg.Evm.SkipSyncingCheck != nil && *upsCfg.Evm.SkipSyncingCheck {
			e.stateMu.Lock()
			e.syncingState = common.EvmSyncingStateNotSyncing
			e.stateMu.Unlock()
			return
		}

		if e.synced >= FullySyncedThreshold || e.givenUp(&e.syncingGiveUp) {
			return
		}

		syncCtx, syncCancel := context.WithTimeout(ctx, 5*time.Second)
		defer syncCancel()
		syncing, err := e.fetchSyncingState(syncCtx)
		if err != nil {
			// Any eth_syncing error counts as a refusal: a node that cannot
			// answer it gives no syncing state to wait for.
			if e.refused(&e.syncingGiveUp, "eth_syncing", err) {
				e.stateMu.Lock()
				e.syncingState = common.EvmSyncingStateUnknown
				e.stateMu.Unlock()
			}
			e.logger.Warn().Bool("syncingResult", syncing).Err(err).Msg("failed to get syncing state in evm state poller")
			ermu.Lock()
			errs = append(errs, err)
			ermu.Unlock()
			return
		}

		e.logger.Debug().Bool("syncingResult", syncing).Msg("fetched syncing state")

		e.answered(&e.syncingGiveUp)
		e.stateMu.Lock()
		defer e.stateMu.Unlock()
		if syncing {
			e.synced = 1
		} else {
			e.synced++
		}

		// By default, we don't know if the node is syncing or not.
		e.syncingState = common.EvmSyncingStateUnknown

		// if we have received enough consecutive "synced" responses, we can assume it's fully synced.
		if e.synced >= FullySyncedThreshold {
			e.syncingState = common.EvmSyncingStateNotSyncing
			e.logger.Info().Bool("syncingResult", syncing).Msg("node is marked as fully synced")
		} else if e.synced >= 0 && syncing {
			e.syncingState = common.EvmSyncingStateSyncing
			// If we have received at least one response (syncing or not-syncing) we explicitly assume it's syncing.
			e.logger.Debug().Bool("syncingResult", syncing).Msgf("node is marked as still syncing %d out of %d confirmations done so far", e.synced, FullySyncedThreshold)
		}
	}()

	// Earliest per-probe updates (only if needed by upstream bound config)
	wg.Add(1)
	go func() {
		defer wg.Done()
		e.initializeEarliestBlockDetectionAndStartScheduler(ctx)
	}()

	wg.Wait()

	if len(errs) > 0 {
		return latestAns, errors.Join(errs...)
	}

	return latestAns, nil
}

// resolveDebounce returns the debounce interval for poll methods.
// The debounce prevents redundant fetches when request traffic or other
// paths (e.g. SuggestLatestBlock) already keep the block number fresh.
//
//	user config → block time × multiplier → while the block time is unknown,
//	network FallbackStatePollerDebounce, else health.ColdBlockTime × multiplier
//
// so a cold instance polls at the cold block time's cadence (spec §6.7).
func (e *EvmStatePoller) resolveDebounce(cfg *common.EvmNetworkConfig) time.Duration {
	e.stateMu.RLock()
	dbi := e.debounceInterval
	e.stateMu.RUnlock()
	if dbi != 0 {
		return dbi
	}
	blockTime := e.tracker.GetNetworkBlockTime(e.upstream.NetworkId())
	if blockTime == 0 {
		if cfg != nil && cfg.FallbackStatePollerDebounce != 0 {
			return cfg.FallbackStatePollerDebounce.Duration()
		}
		blockTime = health.ColdBlockTime
	}
	// The multiplier (default 0.7) makes the debounce expire before the next
	// block is expected: freshness over saving RPC calls.
	return cfg.PollCadence(blockTime)
}

// resolveFinalizedDebounce widens the debounce for finalized polls to a fraction of the
// chain's finality depth in time. Finalized moves once per finality window, so a poll at
// the latest-block cadence mostly returns the number it already has; this bounds how far
// the finalized block can trail to that fraction of the window instead.
//
// An upstream behind the network's corroborated finalized block keeps the regular
// debounce: peers already saw the next finalized block, and a vendor whose load balancer
// mixes stale and fresh backends needs every sample to catch up. Finality reads the
// voters' finalized ballot, Head.Finalized, and an answer its upstream's own too (spec §6.4).
func (e *EvmStatePoller) resolveFinalizedDebounce(cfg *common.EvmNetworkConfig, debounce time.Duration) time.Duration {
	if cfg == nil || cfg.FinalizedDebounceDepthMultiplier == nil {
		return debounce
	}
	mult := *cfg.FinalizedDebounceDepthMultiplier
	networkId := e.upstream.NetworkId()
	finalized := e.finalizedBlockShared.GetValue()
	depth := e.latestBlockShared.GetValue() - finalized
	blockTime := e.tracker.GetNetworkBlockTime(networkId)
	if mult <= 0 || finalized <= 0 || depth <= 0 || blockTime <= 0 || finalized < e.tracker.GetNetworkFinalizedBlock(networkId) {
		return debounce
	}
	return max(debounce, time.Duration(float64(depth)*float64(blockTime)*mult))
}

// PollLatestBlockNumber is the upstream's latest block number after an Ask
// with a number need (spec §6.8): an availability check's, so a shared
// report within the cadence meets it; the error is the Ask's.
func (e *EvmStatePoller) PollLatestBlockNumber(ctx context.Context) (int64, error) {
	a := e.Ask(ctx, common.HeadNeedNumber, 0, time.Time{}, common.AskRefusal)
	return a.Block, a.Err
}

// headAsk is the upstream's one head fetch schedule (spec §6.8): at most
// one fetch of latest in flight, and one backoff.
type headAsk struct {
	mu sync.Mutex
	// inflight is the fetch currently in flight (a poller fetch or client
	// ReadLatest); nil while none is.
	inflight *headFetch
	// last is the newest completed real fetch (a poller fetch, or a client
	// ReadLatest that brought a block), used for debounce and backoff.
	last *headFetch
	// lastFork is the newest fork fetch, started: a fork need with a pace
	// is met only by it, since a plain poll's header does not move a vote
	// off its path (HeaderForkPolled).
	lastFork *headFetch
	// failures counts the node failures in a row (nodeFailedPoll).
	failures int
	// idle counts the answers in a row that brought no head above the
	// counter held as the fetch started, while the tracker benched the
	// upstream (endFetch): a frozen node's polls back off as a failing
	// one's do, and its first new head ends the wait. A benched node that
	// moves slower than the cadence counts idle between its blocks too,
	// so its wait reaches about twice its block interval. The wait counts
	// only while the bench holds (waits), and a halted chain benches no
	// one, so it keeps its cadence.
	idle int
}

// waits is the backoff's count of polls in a row that brought nothing:
// node failures, and idle answers while the upstream is benched. Caller
// holds a.mu.
func (a *headAsk) waits(benched bool) int {
	if benched {
		return a.failures + a.idle
	}
	return a.failures
}

// headBenched reports whether the tracker benched the upstream's head;
// read before headAsk.mu, as the tracker reads the cadence under its own.
func (e *EvmStatePoller) headBenched() bool {
	return e.tracker != nil && e.tracker.IsHeadBenched(e.upstream)
}

// headFetch is one fetch of latest. next and the answer are guarded by
// headAsk.mu; header and err are final once done is closed.
type headFetch struct {
	sent time.Time
	// recv: when its answer came; set by the fetch before it ends.
	recv time.Time
	done chan struct{}
	// fork: a fork Ask started it, so its header goes to intake as
	// HeaderForkPolled; set before it starts, never after.
	fork bool
	// clientRead: started by a client ReadLatest rather than a poller Ask.
	clientRead bool
	// next is the fork fetch queued while this one was in flight: it
	// starts once this one ends.
	next   *headFetch
	header common.EvmHeader
	err    error
	// toIntake: an intake was bound as the fetch began and took its
	// header; set by the fetch before it ends.
	toIntake bool
	// parent is the span of the Ask that started the fetch: the fetch's
	// span shows under it without taking its cancellation.
	parent trace.SpanContext
}

// Ask is the upstream's head Ask (spec §6.8). pace is the oldest evidence
// the caller accepts, never below the cadence: 0 is the cadence; after is
// the At of the answer the caller last took from this upstream, zero for
// none, and evidence taken at or before it meets no Ask (withinPace). A
// number need is met by a shared counter whose report is within the pace;
// a number or hash need by this instance's fetch in flight, or one sent
// within the pace whatever its outcome. A fork need is met only by a fork
// fetch: with pace 0 one sent after the Ask, since a header from before
// the pins moved is no evidence of the fork (spec §6.3); else one sent
// within the pace. Else it fetches latest, cache reads skipped and no rate
// permit taken, its header to intake as a hash vote. It waits for that
// fetch's answer, ctx's end or W, whichever comes first. A client read it
// met in flight that brought no block (errReadNoBlock) is no fetch: once
// the read ends, the fetch before it is the last again (endFetch), and
// the Ask is met again from there, debounce and backoff included. While
// the upstream backs off it fetches nothing and returns AskBackoff at once.
// The answer's Next is when an Ask at this pace may fetch again.
func (e *EvmStatePoller) Ask(ctx context.Context, need common.HeadNeed, pace time.Duration, after time.Time, reason common.AskReason) common.HeadAnswer {
	if e.IsObjectNull() {
		return common.HeadAnswer{Outcome: common.AskBackoff}
	}
	ctx, span := common.StartDetailSpan(ctx, "EvmStatePoller.Ask",
		trace.WithAttributes(
			attribute.String("upstream.id", e.upstream.Id()),
			attribute.String("reason", string(reason)),
		),
	)
	defer span.End()
	var a common.HeadAnswer
	var w *time.Timer
	defer func() {
		if w != nil {
			w.Stop()
		}
	}()
wait:
	for {
		var f *headFetch
		f, a.Outcome, a.At = e.ask(ctx, need, pace, after, reason)
		span.SetAttributes(attribute.String("outcome", string(a.Outcome)))
		if !e.askable() {
			return a
		}
		if f == nil {
			if a.Outcome == common.AskSharedFresh && need == common.HeadNeedHash {
				a.Header = e.latestSharedHeader()
			}
			break
		}
		if w == nil {
			w = time.NewTimer(e.freshnessWindow())
		}
		select {
		case <-f.done:
			if !errors.Is(f.err, errReadNoBlock) {
				// A queued fork fetch is sent only once the one before ends.
				a.Header, a.Err, a.At = f.header, f.err, f.sent
				break wait
			}
			// A hedge's cancel or client timeout is no evidence of the node's
			// head. A caller gone or past W asks no more.
			if a.Err = ctx.Err(); a.Err != nil {
				break wait
			}
			select {
			case <-w.C:
				a.Err = context.DeadlineExceeded
				break wait
			default:
			}
		case <-ctx.Done():
			a.Err = ctx.Err()
			break wait
		case <-w.C:
			a.Err = context.DeadlineExceeded
			break wait
		}
	}
	a.Next = e.askNext(need, pace)
	a.Block = e.LatestBlock()
	return a
}

// AskReaching is an Ask for a caller that needs block (spec §6.4 band):
// a number need at pace first; when that answer is below block and came
// from no fetch of the caller's own (the shared counter, or a fetch sent
// before the caller came), it Asks once more with a fork need, a fetch
// sent after the caller came, fresh evidence of the node's head: a counter
// a push keeps fresh over a slow link is no evidence the node lacks the
// block (spec §21). Both waits end at most W after it starts.
func (e *EvmStatePoller) AskReaching(ctx context.Context, block int64, pace time.Duration, reason common.AskReason) common.HeadAnswer {
	if e.IsObjectNull() {
		return common.HeadAnswer{Outcome: common.AskBackoff}
	}
	ctx, cancel := context.WithTimeout(ctx, e.freshnessWindow())
	defer cancel()
	a := e.Ask(ctx, common.HeadNeedNumber, pace, time.Time{}, reason)
	if a.Err == nil && a.Block < block && (a.Outcome == common.AskInflight || a.Outcome == common.AskSharedFresh) {
		a = e.Ask(ctx, common.HeadNeedFork, 0, time.Time{}, reason)
	}
	return a
}

// freshnessWindow is W of the upstream's network (health.FreshnessWindow).
func (e *EvmStatePoller) freshnessWindow() time.Duration {
	var bt time.Duration
	if e.tracker != nil {
		bt = e.tracker.GetNetworkBlockTime(e.upstream.NetworkId())
	}
	return health.FreshnessWindow(bt)
}

// AskBackground is Ask without waiting for the answer: its Outcome,
// Block, Next and At, no header.
func (e *EvmStatePoller) AskBackground(need common.HeadNeed, pace time.Duration, after time.Time, reason common.AskReason) common.HeadAnswer {
	if e.IsObjectNull() {
		return common.HeadAnswer{Outcome: common.AskBackoff}
	}
	_, outcome, at := e.ask(context.Background(), need, pace, after, reason)
	a := common.HeadAnswer{Outcome: outcome, At: at}
	if !e.askable() {
		return a
	}
	a.Next, a.Block = e.askNext(need, pace), e.LatestBlock()
	return a
}

// errReadNoBlock ends a client read's head fetch that brought no block:
// its waiters take no header, and no node failure counts, since a
// client's timeout or a hedge's cancel is no evidence its node failed a
// poll (spec §6.1). The fetch before it stays the last one (endFetch), so
// no later Ask takes the read as evidence and skips its turn.
var errReadNoBlock = errors.New("client read of latest brought no block")

// ReadLatest is common.EvmStatePoller's: the read becomes the upstream's
// head fetch when none is out (headAsk.meet then joins it), and its
// answer goes to the bound intake as a poll does (fetchLatest), its
// header without the block's body when full, as HeaderReadFull.
func (e *EvmStatePoller) ReadLatest(sent time.Time) func(block []byte, full bool) common.EvmHeader {
	if e.IsObjectNull() || !e.askable() {
		return func([]byte, bool) common.EvmHeader { return nil }
	}
	a := &e.headAsk
	var f *headFetch
	held := e.latestBlockShared.GetValue()
	a.mu.Lock()
	if a.inflight == nil {
		f = &headFetch{sent: sent, done: make(chan struct{}), toIntake: true, clientRead: true}
		a.inflight = f
	}
	a.mu.Unlock()
	return func(block []byte, full bool) (header common.EvmHeader) {
		answered := len(block) > 0
		// An answer this read cannot decode ends no idle wait it could
		// not judge: it counts as moved, the poll's cadence.
		moved := true
		if f != nil {
			defer func() {
				var err error
				if !answered {
					err = errReadNoBlock
				}
				e.endFetch(f, header, answered, moved, err)
			}()
		}
		bound := e.pollSrc.Load()
		if !answered || bound == nil && f == nil {
			return nil
		}
		raw, kind := bytes.Clone(block), HeaderPolled
		if full {
			var err error
			if raw, err = headerOf(block); err != nil {
				return nil
			}
			kind = HeaderReadFull
		}
		h, ts, err := decodeChainHeader(raw)
		if err != nil {
			return nil
		}
		if n, err := common.HexToInt64(h.Number); err == nil {
			moved = n > held
		}
		if bound == nil {
			return nil
		}
		ch, err := checkChainHeader(raw, h, ts)
		var sh SourceHeader
		if err == nil {
			sh = SourceHeader{ch}
		}
		recv := time.Now()
		if !e.observe(bound, sh, err, kind, sent, recv) {
			return nil
		}
		if !full {
			e.publishSharedHead(sh, sent, recv)
		}
		if e.tracker != nil && e.latestBlockShared.GetValue() >= int64(ch.number) {
			e.tracker.SetLatestBlockNumber(e.upstream, int64(ch.number), int64(ts))
		}
		return sh
	}
}

// errHeldNotFound: a held fetch's node answered no block for the number.
var errHeldNotFound = errors.New("node answered no block")

// FetchHeld fetches block number from the upstream for the block clock:
// a by-hash answer's proven block (spec §6.4, §6.8 proof probe), or the
// shared early fetch of
// a block reads wait for (§6.8). By number, the node answers its
// canonical block: by hash it answers a side block it saw too, which
// would vote an orphan. Its header, with an intake bound, goes to it as
// this upstream's held header (HeaderHeld), sent at the answer's At; the
// answer carries it once it passed intake's checks. It is no head fetch:
// the head schedule's single flight and backoff stay the polls' (§6.8).
func (e *EvmStatePoller) FetchHeld(ctx context.Context, number uint64) common.HeadAnswer {
	bound := e.pollSrc.Load()
	if e.IsObjectNull() || !e.askable() || e.skipped() || bound == nil {
		return common.HeadAnswer{Outcome: common.AskBackoff}
	}
	ctx, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	sent := time.Now()
	a := common.HeadAnswer{Outcome: common.AskFetched, At: sent}
	b, err := e.fetchBlock(ctx, "0x"+strconv.FormatUint(number, 16), common.UpstreamPoliciesHeadAsk)
	switch {
	case err != nil:
		a.Err = err
	case b.number == 0:
		a.Err = errHeldNotFound
	case uint64(b.number) != number:
		a.Err = fmt.Errorf("node answered block %d for number %d", b.number, number)
	case e.observe(bound, b.header, b.malformed, HeaderHeld, sent, time.Now()):
		a.Header = b.header
	}
	a.Block = e.LatestBlock()
	return a
}

// askable: the poller has a latest counter to Ask for.
func (e *EvmStatePoller) askable() bool {
	return e.latestBlockShared != nil
}

// skipped: skipStatePoller is set, so no Ask, finalized refresh or poll
// sends the upstream a request; pushed heads still land.
func (e *EvmStatePoller) skipped() bool {
	cfg := e.upstream.Config()
	return cfg != nil && cfg.Evm.StatePollerSkipped()
}

// AskHook, when set, hears how each Ask of a poller was met. Tests use it
// to check the evidence a caller's floor let in; production never sets it.
var AskHook atomic.Pointer[func(e *EvmStatePoller, m AskMet)]

// AskMet is how one Ask was met, for AskHook.
type AskMet struct {
	Reason  common.AskReason
	After   time.Time
	Outcome common.AskOutcome
	At      time.Time
	// InHand: the evidence was taken before the Ask came, a shared report
	// or an answered fetch; not a fetch in flight or started for it.
	InHand bool
}

// ask counts an Ask and returns the fetch that meets need at pace after
// after, started when none does, under ctx's span, and its evidence time;
// no fetch when the shared counter meets it or the upstream backs off, as
// it does while it has no latest counter to Ask for.
func (e *EvmStatePoller) ask(ctx context.Context, need common.HeadNeed, pace time.Duration, after time.Time, reason common.AskReason) (*headFetch, common.AskOutcome, time.Time) {
	var f *headFetch
	var at time.Time
	var inHand bool
	outcome := common.AskBackoff
	switch {
	case reason == common.AskPoll && e.pushMeets(need, pace, after):
		outcome, at, inHand = common.AskPushed, time.Unix(0, e.pushedAt.Load()), true
	case e.askable() && !e.skipped():
		f, outcome, at, inHand = e.askFetch(ctx, trace.SpanContextFromContext(ctx), need, pace, after, reason)
	}
	// An idle wait is a backoff to every caller; only the metric tells
	// it apart.
	label := outcome
	if outcome == askIdle {
		outcome = common.AskBackoff
	}
	e.askCounts.Inc(telemetry.MetricHeadAskTotal, askCount{e.projectId, e.netLabel(), e.upstream.Id(), reason, label}, askCountLabels)
	if hook := AskHook.Load(); hook != nil {
		(*hook)(e, AskMet{Reason: reason, After: after, Outcome: outcome, At: at, InHand: inHand})
	}
	return f, outcome, at
}

// Pushed notes that a head the upstream pushed passed intake at at: it
// meets the latest part of the upstream's poll for the pace (pushMeets).
func (e *EvmStatePoller) Pushed(at time.Time) {
	if e.IsObjectNull() {
		return
	}
	e.pushedAt.Store(at.UnixNano())
}

// pushMeets reports whether a pushed head meets a poll's Ask with need at
// pace after after: a push source's head is the node's head as it
// changes, so a poll fetches latest only once its pushes stopped.
func (e *EvmStatePoller) pushMeets(need common.HeadNeed, pace time.Duration, after time.Time) bool {
	at := e.pushedAt.Load()
	return at != 0 && need != common.HeadNeedFork && withinPace(time.Unix(0, at), after, time.Now(), askPace(need, pace, e.pollCadence()))
}

// askCount is one series of erpc_head_ask_total.
type askCount struct {
	project, network, upstream string
	reason                     common.AskReason
	outcome                    common.AskOutcome
}

func askCountLabels(k askCount) []string {
	return []string{k.project, k.network, k.upstream, string(k.reason), string(k.outcome)}
}

// askIdle labels, in erpc_head_ask_total only, an Ask the idle wait alone
// held back (headAsk.idle): its answer is AskBackoff, as a failure's.
const askIdle common.AskOutcome = "idle"

// askPace is the pace an Ask with need meets at: a fork need's as given,
// any other never below the cadence.
func askPace(need common.HeadNeed, pace, cadence time.Duration) time.Duration {
	if need == common.HeadNeedFork {
		return pace
	}
	return max(pace, cadence)
}

// withinPace reports whether evidence taken at meets an Ask at pace d
// from a caller that last took evidence at after: taken after it and
// younger than d. A loop that Asks every d reads its clock before its
// Asks, and each fetch is sent a few µs after that read: by age alone a
// round took the previous round's fetch and saw a new head every 2 d.
func withinPace(at, after, now time.Time, d time.Duration) bool {
	return at.After(after) && now.Sub(at) < d
}

func (e *EvmStatePoller) askFetch(ctx context.Context, parent trace.SpanContext, need common.HeadNeed, pace time.Duration, after time.Time, reason common.AskReason) (f *headFetch, outcome common.AskOutcome, at time.Time, inHand bool) {
	if e.givenUp(&e.latestGiveUp) {
		// The give-up after latest was refused as unsupported backs off
		// until its re-check.
		return nil, common.AskBackoff, time.Time{}, false
	}
	cadence, now := e.pollCadence(), time.Now()
	pace = askPace(need, pace, cadence)
	meshPace := pace
	if reason == common.AskClock {
		if minInt := e.headClockMinInterval(); minInt > meshPace {
			meshPace = minInt
		}
	}
	if need == common.HeadNeedNumber {
		if at := e.latestBlockShared.ReportAt(); withinPace(at, after, now, pace) {
			return nil, common.AskSharedFresh, at, true
		}
	}
	if at, ok := e.tryHeadMeshFresh(need, meshPace, after, now); ok {
		return nil, common.AskSharedFresh, at, true
	}
	benched := e.headBenched()
	if e.sharedHead != nil && need != common.HeadNeedFork && (reason == common.AskPoll || reason == common.AskClock) {
		// Resolve locally before touching the Redis Head Mesh lease so a pod
		// with an in-flight fetch, a fresh local fetch, or active failure/idle
		// backoff never acquires or renews the regional leader lease without
		// starting an upstream fetch.
		if f, outcome, at, inHand, handled := e.headAsk.meetExisting(need, pace, after, now, cadence, benched); handled {
			return f, outcome, at, inHand
		}
		if at, ok := e.tryHeadMeshLease(ctx, meshPace); ok {
			return nil, common.AskSharedFresh, at, true
		}
		now = time.Now()
	}
	f, outcome, at, inHand, start := e.headAsk.meet(need, pace, after, now, cadence, benched, parent)
	if start {
		e.startFetch(f)
	}
	return f, outcome, at, inHand
}

// meetExisting reports whether an in-flight fetch, a recent local fetch, or
// an active failure/idle backoff already resolves the Ask without starting a
// new upstream fetch.
func (a *headAsk) meetExisting(need common.HeadNeed, pace time.Duration, after, now time.Time, cadence time.Duration, benched bool) (f *headFetch, outcome common.AskOutcome, at time.Time, inHand, handled bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.meetExistingLocked(need, pace, after, now, cadence, benched)
}

func (a *headAsk) meetExistingLocked(need common.HeadNeed, pace time.Duration, after, now time.Time, cadence time.Duration, benched bool) (f *headFetch, outcome common.AskOutcome, at time.Time, inHand, handled bool) {
	switch {
	case need == common.HeadNeedFork && a.lastFork != nil && withinPace(a.lastFork.sent, after, now, pace):
		return a.lastFork, common.AskInflight, a.lastFork.sent, a.lastFork != a.inflight, true
	case a.inflight != nil && need != common.HeadNeedFork:
		return a.inflight, common.AskInflight, a.inflight.sent, false, true
	// Any outcome debounces for the pace; node failures and a benched
	// upstream's idle answers back off further, by age alone: a caller
	// whose after is that fetch's send still waits the backoff out.
	case a.last != nil && need != common.HeadNeedFork && withinPace(a.last.sent, after, now, pace):
		return a.last, common.AskInflight, a.last.sent, true, true
	case a.last != nil && a.waits(benched) > 0 && now.Sub(a.last.sent) < backoffDelay(cadence, a.waits(benched)):
		if a.failures == 0 {
			return nil, askIdle, time.Time{}, false, true
		}
		return nil, common.AskBackoff, time.Time{}, false, true
	}
	return nil, "", time.Time{}, false, false
}

// meet returns the fetch that meets need at pace after after, under a.mu;
// benched: the tracker benched the upstream (waits); inHand: f was
// answered already; start: f is new, sent now, and the caller starts it.
func (a *headAsk) meet(need common.HeadNeed, pace time.Duration, after, now time.Time, cadence time.Duration, benched bool, parent trace.SpanContext) (f *headFetch, outcome common.AskOutcome, at time.Time, inHand, start bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if need == common.HeadNeedFork && a.inflight != nil {
		if a.lastFork != nil && withinPace(a.lastFork.sent, after, now, pace) {
			return a.lastFork, common.AskInflight, a.lastFork.sent, a.lastFork != a.inflight, false
		}
		if a.inflight.next == nil {
			a.inflight.next = &headFetch{fork: true, done: make(chan struct{}), parent: parent}
		}
		return a.inflight.next, common.AskFetched, time.Time{}, false, false
	}
	if f, outcome, at, inHand, handled := a.meetExistingLocked(need, pace, after, now, cadence, benched); handled {
		return f, outcome, at, inHand, false
	}
	f = &headFetch{sent: now, fork: need == common.HeadNeedFork, done: make(chan struct{}), parent: parent}
	a.inflight = f
	if f.fork {
		a.lastFork = f
	}
	return f, common.AskFetched, now, false, true
}

// errPollerStopped fails a fetch the poller can no longer start: its app
// ctx ended and Wait began.
var errPollerStopped = errors.New("evm state poller stopped")

// startFetch runs f on the poller's goroutines; once they are refused, it
// fails f, so every waiter hears an outcome.
func (e *EvmStatePoller) startFetch(f *headFetch) {
	if !e.bg.Go(func() { e.runFetch(f) }) {
		e.endFetch(f, nil, false, false, errPollerStopped)
	}
}

// endFetch gives f's outcome to every waiter, records f as the last real
// fetch (a client read that brought no block leaves last untouched), and
// starts any fork fetch queued behind f. moved: the answer's head is above
// the head this poller held as f was sent.
func (e *EvmStatePoller) endFetch(f *headFetch, header common.EvmHeader, answered, moved bool, err error) {
	idle := answered && !moved && e.headBenched()
	a := &e.headAsk
	a.mu.Lock()
	f.header, f.err = header, err
	switch {
	case nodeFailedPoll(err):
		a.failures++
	case answered:
		a.failures = 0
		if idle {
			a.idle++
		} else {
			a.idle = 0
		}
	}
	if !errors.Is(err, errReadNoBlock) {
		a.last = f
	}
	next := f.next
	a.inflight = next
	if next != nil {
		next.sent, a.lastFork = time.Now(), next
	}
	// An intake bound while f was in flight saw no header (BindIntake).
	src := e.pollSrc.Load()
	sh, late := takeUnbound(f, src)
	a.mu.Unlock()
	if late {
		e.observe(src, sh, nil, HeaderPolled, f.sent, f.recv)
	}
	close(f.done)
	if next != nil {
		e.startFetch(next)
	}
}

// runFetch runs f and gives its outcome to every waiter; a panic fails
// them with an error.
func (e *EvmStatePoller) runFetch(f *headFetch) {
	var header common.EvmHeader
	var number int64
	var err error
	held := e.latestBlockShared.GetValue()
	defer func() {
		if rec := recover(); rec != nil {
			e.countHeadPanic("fetch", rec)
			header, number, err = nil, 0, fmt.Errorf("head ask of upstream %s panicked: %v", e.upstream.Id(), rec)
		}
		e.endFetch(f, header, number > 0, number > held, err)
	}()
	ctx := e.appCtx
	// A background Ask has no caller span: its fetch starts no root trace.
	if f.parent.IsValid() {
		var span trace.Span
		ctx, span = common.StartDetailSpan(trace.ContextWithSpanContext(ctx, f.parent), "EvmStatePoller.AskFetch",
			trace.WithAttributes(attribute.String("upstream.id", e.upstream.Id()), attribute.Bool("fork", f.fork)))
		defer func() {
			if err != nil {
				span.SetStatus(codes.Error, err.Error())
			}
			span.SetAttributes(attribute.Bool("header", header != nil))
			span.End()
		}()
	}
	ctx, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	header, number, err = e.fetchLatest(ctx, f)
}

// fetchLatest fetches latest for f. With an intake bound, the header goes
// to it, as a hash vote of this upstream (spec §6.3), and the counter
// moves only there, after the header passed its checks. number: the
// block number the node answered, 0 for none; header: that block past
// intake check 0. No number and no error: latest was refused as
// unsupported, the node holds no block yet (missing data, never counted:
// it is polled until it holds one), or the answer did not pass; after 10
// refusals before any success the Ask gives up for PollerGiveUpExpiry
// (latestGiveUp), and the reconciler polls other sources
// (LatestUnsupported).
func (e *EvmStatePoller) fetchLatest(ctx context.Context, f *headFetch) (header common.EvmHeader, number int64, err error) {
	published := false
	defer func() {
		if !published {
			e.clearHeadMeshBackup()
		}
	}()
	if e.logger.GetLevel() <= zerolog.TraceLevel {
		e.logger.Trace().Str("ptr", fmt.Sprintf("%p", e)).Str("stack", string(debug.Stack())).Msg("fetching latest block number for evm state poller")
	}
	e.stateMu.RLock()
	polled := e.polledLatest
	e.stateMu.RUnlock()
	polled.Inc()
	bound := e.pollSrc.Load()
	b, err := e.fetchBlock(ctx, "latest", common.UpstreamPoliciesHeadAsk)
	f.recv = time.Now()
	if err != nil || b.number == 0 {
		if common.HasErrorCode(err, common.ErrCodeEndpointMissingData) {
			e.logger.Debug().Err(err).Msg("upstream holds no latest block yet in evm state poller")
			return nil, 0, nil
		}
		if refusedPoll(err) {
			e.refused(&e.latestGiveUp, "latest", err)
			return nil, 0, nil
		}
		if nodeFailedPoll(err) && bound != nil {
			bound.intake.PollFailed(e.upstream.Id(), f.sent)
		}
		// An open circuit breaker short-circuits before tryForward
		// records the failure, which would freeze the upstream's error
		// rate; record it here. Other failures are already recorded.
		if e.tracker != nil && common.HasErrorCode(err, common.ErrCodeFailsafeCircuitBreakerOpen) {
			e.tracker.RecordUpstreamRequest(e.upstream, "eth_getBlockByNumber", common.DataFinalityStateRealtime)
			e.tracker.RecordUpstreamFailure(e.upstream, "eth_getBlockByNumber", common.DataFinalityStateRealtime, err)
		}
		e.logger.Warn().Err(err).Msg("failed to get latest block number in evm state poller")
		return nil, 0, err
	}

	e.answered(&e.latestGiveUp)

	if bound != nil {
		// Intake checks the header once (spec §13), verifies a major jump
		// and moves the counter through ObserveHead; the fetch itself must
		// not move it. The Ask answer carries the header only once it
		// passed, so no tracker holds a header intake dropped. A fork
		// Ask's fetch is a fork poll (fork is set before the fetch starts).
		f.toIntake = true
		kind := HeaderPolled
		if f.fork {
			kind = HeaderForkPolled
		}
		// A header intake refused (a cordon, another chain, a failed
		// check) is no report of the upstream's head.
		if !e.observe(bound, b.header, b.malformed, kind, f.sent, f.recv) {
			return nil, 0, nil
		}
		e.publishSharedHead(b.header, f.sent, f.recv)
		published = true
		header = b.header
		counter := e.latestBlockShared.GetValue()
		if counter >= b.number {
			e.tracker.SetLatestBlockNumber(e.upstream, b.number, b.timestamp)
		}
		e.logger.Debug().
			Int64("blockNumber", b.number).
			Int64("blockTimestamp", b.timestamp).
			Int64("counter", counter).
			Msg("fetched latest block from upstream for its intake")
		return header, b.number, nil
	}

	// A major move must pass a fresh chain-identity check before entering
	// the shared counter / tracker (see verifyChainIdOnMajorHeadMove).
	if !e.verifyChainIdOnMajorHeadMove(ctx, "latest", e.latestBlockShared.GetValue(), b.number) {
		return nil, 0, nil
	}
	if b.malformed == nil {
		header = b.header
		e.publishSharedHead(b.header, f.sent, f.recv)
		published = true
	}

	// Directly update tracker with the correct timestamp for this locally-fetched block
	// This happens BEFORE the OnValue callback is triggered, ensuring only the fetching node emits the metric
	e.tracker.SetLatestBlockNumber(e.upstream, b.number, b.timestamp)
	e.latestBlockShared.TryUpdate(ctx, b.number, f.sent)

	e.logger.Debug().
		Int64("blockNumber", b.number).
		Int64("blockTimestamp", b.timestamp).
		Msg("fetched latest block from upstream")
	return header, b.number, nil
}

// backoffDelay is how long after a fetch's send the next one may start:
// the cadence, doubled per poll in a row that brought nothing
// (headAsk.waits), at most AskMaxBackoff.
func backoffDelay(cadence time.Duration, waits int) time.Duration {
	if waits == 0 {
		return cadence
	}
	return max(cadence, min(cadence<<min(waits, 16), AskMaxBackoff.Load()))
}

// backoff is the upstream's backed-off cadence now (backoffDelay).
func (e *EvmStatePoller) backoff() time.Duration {
	cadence, benched := e.pollCadence(), e.headBenched()
	e.headAsk.mu.Lock()
	defer e.headAsk.mu.Unlock()
	return backoffDelay(cadence, e.headAsk.waits(benched))
}

// HeadBackingOff reports whether the upstream's head fetches back off: a
// node failure or, while benched, an idle answer in a row, and the last
// fetch's send plus the backed-off cadence still ahead.
func (e *EvmStatePoller) HeadBackingOff() bool {
	cadence, benched := e.pollCadence(), e.headBenched()
	a := &e.headAsk
	a.mu.Lock()
	defer a.mu.Unlock()
	n := a.waits(benched)
	return n > 0 && a.last != nil && time.Since(a.last.sent) < backoffDelay(cadence, n)
}

// askNext is when an Ask with need at pace may fetch again: the send of
// the fetch that meets the pace plus pace, or the last completed fetch's
// send plus the backed-off cadence, whichever is later; zero when it may now.
func (e *EvmStatePoller) askNext(need common.HeadNeed, pace time.Duration) time.Time {
	cadence, benched := e.pollCadence(), e.headBenched()
	pace = askPace(need, pace, cadence)
	a := &e.headAsk
	a.mu.Lock()
	var next time.Time
	paced := a.last
	if a.inflight != nil && !a.inflight.clientRead {
		paced = a.inflight
	}
	if need == common.HeadNeedFork && pace > 0 {
		paced = a.lastFork
	}
	if paced != nil && pace > 0 {
		next = paced.sent.Add(pace)
	}
	if n := a.waits(benched); n > 0 && a.last != nil {
		if b := a.last.sent.Add(backoffDelay(cadence, n)); b.After(next) {
			next = b
		}
	}
	a.mu.Unlock()
	if next.After(time.Now()) {
		return next
	}
	return time.Time{}
}

// recoverHeadPanic, deferred by a head fetch's goroutine, recovers a
// panic there (spec §6.8, #1060).
func (e *EvmStatePoller) recoverHeadPanic(where string) {
	if rec := recover(); rec != nil {
		e.countHeadPanic(where, rec)
	}
}

// countHeadPanic counts a recovered head fetch panic in
// erpc_unexpected_panic_total, scope head-ask.
func (e *EvmStatePoller) countHeadPanic(where string, rec any) {
	telemetry.MetricUnexpectedPanicTotal.WithLabelValues(
		"head-ask",
		fmt.Sprintf("project:%s network:%s upstream:%s where:%s", e.projectId, e.netLabel(), e.upstream.Id(), where),
		common.ErrorFingerprint(rec),
	).Inc()
	e.logger.Error().Interface("panic", rec).Str("where", where).Str("stack", string(debug.Stack())).
		Msg("unexpected panic in a head fetch")
}

// netLabel is the network's metric label.
func (e *EvmStatePoller) netLabel() string {
	e.stateMu.RLock()
	defer e.stateMu.RUnlock()
	return e.networkLabel
}

// nodeFailedPoll reports whether err is the node failing a poll of latest
// (spec §6.1): a transport error, a timeout, a 5xx or a 429, or the vendor
// refusing us (401, 403: a ban or a revoked key). eRPC's own refusals
// (local rate limit, open breaker, skip) are no poll.
func nodeFailedPoll(err error) bool {
	return common.HasErrorCode(err,
		common.ErrCodeEndpointTransportFailure,
		common.ErrCodeEndpointRequestTimeout,
		common.ErrCodeFailsafeTimeoutExceeded,
		common.ErrCodeEndpointServerSideException,
		common.ErrCodeEndpointCapacityExceeded,
		common.ErrCodeEndpointUnauthorized,
	)
}

// RefreshFinalized polls the finalized block when the stored one was
// reported more than the effective maxAge ago, or joins the poll in flight,
// and waits for it until ctx ends (spec §6.4 Finality), however long past the
// shared state's foreground budget it takes. For nonpositive maxAge, the base
// maxAge is the upstream's pollCadence(); for positive maxAge (e.g. a finality
// step round), the caller's maxAge is used directly. In both cases the floor
// is max(maxAge, finalizedPollFloor) (depth-derived debounce and head
// backoff apply only to periodic polls). The poll itself runs on the app's
// context, so a waiter that leaves ends no other waiter's poll. fetched is
// false when the stored one is fresh, a refresh ended within maxAge, or the
// upstream has no finalized poll to refresh: its finalized tag is given up
// (spec §6.8).
func (e *EvmStatePoller) RefreshFinalized(ctx context.Context, maxAge time.Duration) (fetched bool) {
	if e.IsObjectNull() || e.finalizedBlockShared == nil || e.skipped() || e.givenUp(&e.finalizedGiveUp) {
		return false
	}
	if maxAge <= 0 {
		maxAge = e.pollCadence()
	}
	if d := e.finalizedPollFloor(); d > maxAge {
		maxAge = d
	}
	if !e.finalizedBlockShared.IsStale(maxAge) {
		return false
	}
	e.finalizedBlockShared.UpdateIfStale(ctx, maxAge, e.fetchFinalized)
	return true
}

// FinalizedReportAt is LatestReportAt for the finalized block.
func (e *EvmStatePoller) FinalizedReportAt() time.Time {
	if e.IsObjectNull() || e.finalizedBlockShared == nil {
		return time.Time{}
	}
	return e.finalizedBlockShared.ReportAt()
}

// SuggestLatestBlock reports blockNumber as the upstream's latest, its
// evidence taken at at (spec §6.4): an answer's request send time, a
// push's receive time. A report of the counter's own value dates it anew.
func (e *EvmStatePoller) SuggestLatestBlock(blockNumber int64, at time.Time) {
	// Best-effort, non-blocking update.
	//
	// IMPORTANT:
	// - This must be fast and MUST NOT be blocked by any refresh/thundering-herd coordination.
	// - TryUpdate is local-only and schedules remote propagation asynchronously via the shared variable's
	//   deduped publish-first background push.
	// A cross-wired endpoint never moves a counter (spec §5): while its
	// chain-identity cordon holds, every head it reports is dropped; only
	// the recheck lifts the cordon.
	if e.ChainIdCordoned() {
		return
	}
	currentValue := e.latestBlockShared.GetValue()
	if blockNumber < currentValue {
		e.logger.Trace().
			Int64("blockNumber", blockNumber).
			Int64("currentValue", currentValue).
			Msg("skipping latest block suggestion as it's older")
		return
	}

	// A major forward jump from an out-of-band suggestion has the exact shape of
	// a cross-wired / poisoned upstream: a 200-OK response carrying another
	// chain's (higher) height. The verified poll path already gates such moves
	// behind a fresh chain-identity check (verifyChainIdOnMajorHeadMove); route
	// suggestions through the same gate before the sample can enter the shared
	// counter and skew every lag-based routing decision. That check makes a live
	// eth_chainId call, so it runs OFF the hot path and this function stays
	// non-blocking. Small advances (the common keep-fresh case) still apply
	// inline with zero added latency, exactly as before.
	if currentValue > 0 && blockNumber-currentValue > e.majorHeadMoveThreshold() {
		e.verifyThenSuggestLatestBlock(blockNumber, at)
		return
	}

	newValue := e.latestBlockShared.TryUpdate(e.appCtx, blockNumber, at)
	e.logger.Trace().
		Int64("blockNumber", blockNumber).
		Int64("previousValue", currentValue).
		Int64("newValue", newValue).
		Msg("latest block suggestion applied")
}

// RewindLatestBlock is the rollback write (spec §14): the counter takes
// blockNumber, published with a rewind mark, and no misbehaviour is
// counted against the upstream.
func (e *EvmStatePoller) RewindLatestBlock(blockNumber int64) {
	if e.IsObjectNull() || e.latestBlockShared == nil {
		return
	}
	from := e.latestBlockShared.GetValue()
	if e.latestBlockShared.Rewind(blockNumber) {
		e.logger.Info().Int64("from", from).Int64("to", blockNumber).
			Msg("rewound the latest block counter to the upstream's hash vote on the tracker's new branch")
	}
}

// ObserveHead is the per-upstream part of intake for a source header's
// height n, its evidence taken at at. A major jump waits for its
// chain-identity check, so a header that passes it votes now: the
// background check of SuggestLatestBlock moves only the counter, and the
// header it held back would never vote. accepted: the counter holds n
// now.
func (e *EvmStatePoller) ObserveHead(n int64, at time.Time) (accepted bool) {
	if n < 0 {
		return false
	}
	if current := e.latestBlockShared.GetValue(); current > 0 && n-current > e.majorHeadMoveThreshold() {
		ctx, cancel := context.WithTimeout(e.appCtx, chainIdCheckTimeout)
		defer cancel()
		if !e.verifyChainIdOnMajorHeadMove(ctx, "latest", current, n) {
			return false
		}
		e.latestBlockShared.TryUpdate(e.appCtx, n, at)
	} else {
		e.SuggestLatestBlock(n, at)
	}
	return e.LatestBlock() >= n
}

// pollSource is where a poller's latest headers go.
type pollSource struct {
	intake PollIntake
}

// HeaderKind is what a polled header is to intake: which call polled it.
type HeaderKind uint8

const (
	// HeaderPolled: a poll of latest, the block clock's included; it votes
	// (spec §6.3).
	HeaderPolled HeaderKind = iota
	// HeaderStreamed: a push on its source's own channel (spec §6.2).
	HeaderStreamed
	// HeaderForkPolled: the answer to a fork poll (spec §6.3), fresh
	// evidence of the node's head whatever its earlier votes say.
	HeaderForkPolled
	// HeaderCached: the cache's poll of latest at the voter's own server
	// (spec §6.8 cache head): it votes as a poll does, and reaches the
	// block clock as a push does, since no fetch of the voter brought it.
	HeaderCached
	// HeaderReadFull: a client's read of latest with its transactions,
	// sent as the tag (spec §6.4 client read): it votes as a poll does;
	// its header lacks the block's transaction hashes, so it seeds no
	// cache entry of the block (§6.8 seed).
	HeaderReadFull
	// HeaderHeld: a block the block clock fetched by number, a by-hash
	// answer's proven block or a read ahead's shared early fetch (FetchHeld,
	// spec §6.4, §6.8): it votes as a poll does, the node holds the block;
	// it says nothing of the node's head above it, so it bounds no hold of
	// a later block (§6.8 hold bounds).
	HeaderHeld
	// HeaderShared: a latest header fetched by a peer replica and broadcast
	// over the Regional Redis Head Mesh. Votes as a poll does without marking
	// the lane as a push stream.
	HeaderShared
)

// pushed: no fetch of the voter brought the header, so to the block clock
// it arrives as a push does.
func (k HeaderKind) pushed() bool { return k == HeaderStreamed || k == HeaderCached }

// label names k in metrics: the via of erpc_head_sight_delay_seconds.
func (k HeaderKind) label() string {
	switch k {
	case HeaderPolled:
		return "poll"
	case HeaderStreamed:
		return "push"
	case HeaderForkPolled:
		return "fork_poll"
	case HeaderCached:
		return "cache"
	case HeaderReadFull:
		return "read"
	case HeaderHeld:
		return "held"
	case HeaderShared:
		return "mesh"
	}
	return "unknown"
}

// Observation is the result of one head fetch or push of an upstream
// (spec §6.3): the header its node answered, or why it failed intake check
// 0 (Malformed, Header then unset); how it came (Kind); when the request
// was sent and its answer received. A push is sent as it is received.
// Every head result of a pod reaches intake as one (PollIntake.Observe).
type Observation struct {
	Upstream  string
	Header    SourceHeader
	Malformed error
	Kind      HeaderKind
	SentAt    time.Time
	RecvAt    time.Time
}

// PollIntake takes a bound poller's observations and finalized headers.
type PollIntake interface {
	// Observe takes one head observation. passed: its header passed
	// intake's header checks (spec §5.3, §13).
	Observe(o Observation) (passed bool)
	// PollFailed notes a poll of latest, sent at started, that the node
	// failed (spec §6.1).
	PollFailed(upstreamId string, started time.Time)
	// PolledFinalized takes the header a poll of finalized fetched.
	PolledFinalized(upstreamId string, h SourceHeader)
	// PushSource reports whether upstreamId pushes its heads now.
	PushSource(upstreamId string) bool
}

// observe hands one of the poller's fetch results to intake: its request
// was sent at sent and its answer received at recv.
func (e *EvmStatePoller) observe(src *pollSource, h SourceHeader, malformed error, kind HeaderKind, sent, recv time.Time) bool {
	if src == nil || src.intake == nil {
		return false
	}
	return src.intake.Observe(Observation{Upstream: e.upstream.Id(), Header: h, Malformed: malformed, Kind: kind, SentAt: sent, RecvAt: recv})
}

// BindIntake sends this poller's latest headers to intake. An upstream
// bootstraps before its network binds it: the header of a fetch answered
// unbound is its first hash vote, given to intake here or, for a fetch in
// flight now, as it ends (endFetch); both under headAsk.mu, so once.
func (e *EvmStatePoller) BindIntake(intake PollIntake) {
	src := &pollSource{intake: intake}
	a := &e.headAsk
	a.mu.Lock()
	e.pollSrc.Store(src)
	f := a.last
	sh, late := takeUnbound(f, src)
	a.mu.Unlock()
	if late {
		e.observe(src, sh, nil, HeaderPolled, f.sent, f.recv)
	} else if e.sharedHead != nil && !e.headMeshCfg.IsObserveOnly() {
		e.headMeshMu.RLock()
		msh, msent, mrecv := e.sharedHeadHeader, e.sharedHeadAt, e.sharedHeadRecvAt
		e.headMeshMu.RUnlock()
		if msh.h != nil {
			e.observe(src, msh, nil, HeaderShared, msent, mrecv)
		}
	}
}

// takeUnbound takes completed fetch f's header for src when no intake took
// it yet; under headAsk.mu.
func takeUnbound(f *headFetch, src *pollSource) (SourceHeader, bool) {
	if src == nil || f == nil || f.toIntake {
		return SourceHeader{}, false
	}
	sh, ok := f.header.(SourceHeader)
	f.toIntake = ok
	return sh, ok
}

// LatestUnsupported reports the give-up after latest was refused as
// unsupported; a retry follows PollerGiveUpExpiry after it began.
func (e *EvmStatePoller) LatestUnsupported() bool {
	return e.givenUp(&e.latestGiveUp)
}

// pollCadence is the Ask's cadence (spec §6.8): the poller's debounce
// (resolveDebounce: the learned block time ×
// dynamicBlockTimeDebounceMultiplier), at most askMaxCadence;
// statePollerDebounce overrides it, cap included.
func (e *EvmStatePoller) pollCadence() time.Duration {
	e.stateMu.RLock()
	cfg, override := e.cfg, e.debounceInterval != 0
	e.stateMu.RUnlock()
	d := e.resolveDebounce(cfg)
	if override {
		return d
	}
	return min(d, askMaxCadence)
}

// BackedOffCadence is how often this upstream's latest head reaches this
// instance at least, the head bench's cadence (spec §6.1, §6.8): a push
// source pushes every head, so its cadence; any other gets its turn of
// the block clock and its full poll every interval, so the interval or
// the backoff, the longer.
func (e *EvmStatePoller) BackedOffCadence() time.Duration {
	if b := e.pollSrc.Load(); b != nil && b.intake.PushSource(e.upstream.Id()) {
		return e.pollCadence()
	}
	c := e.upstream.Config()
	interval := time.Duration(0)
	if c != nil && c.Evm != nil {
		interval = c.Evm.StatePollerInterval.Duration()
	}
	return max(interval, e.backoff())
}

// verifyThenSuggestLatestBlock validates a MAJOR suggested forward jump with a
// fresh chain-identity check and applies it to the shared counter only if it
// passes. A proven cross-wired endpoint is cordoned by the check itself; an
// unverifiable one (a transient eth_chainId failure) drops the suggestion for
// now and it is re-observed on the next suggestion or verified poll. Runs in
// its own goroutine so the caller (response enrichment) never blocks, and at
// most one verification is in flight per poller. at is the suggestion's
// evidence time.
func (e *EvmStatePoller) verifyThenSuggestLatestBlock(blockNumber int64, at time.Time) {
	if !e.latestMajorVerifyInProgress.TryLock() {
		return
	}
	if !e.bg.Go(func() {
		defer e.latestMajorVerifyInProgress.Unlock()

		ctx, cancel := context.WithTimeout(e.appCtx, chainIdCheckTimeout)
		defer cancel()

		// Re-read: another path may have advanced the head while this was queued,
		// turning the jump into a small (or already-applied) one.
		currentValue := e.latestBlockShared.GetValue()
		if blockNumber <= currentValue {
			return
		}
		if blockNumber-currentValue > e.majorHeadMoveThreshold() &&
			!e.verifyChainIdOnMajorHeadMove(ctx, "latest", currentValue, blockNumber) {
			e.logger.Warn().
				Int64("blockNumber", blockNumber).
				Int64("currentValue", currentValue).
				Msg("dropping major latest block suggestion: chain-identity check did not pass")
			return
		}
		newValue := e.latestBlockShared.TryUpdate(e.appCtx, blockNumber, at)
		e.logger.Debug().
			Int64("blockNumber", blockNumber).
			Int64("previousValue", currentValue).
			Int64("newValue", newValue).
			Msg("verified major latest block suggestion applied")
	}) {
		e.latestMajorVerifyInProgress.Unlock()
	}
}

func (e *EvmStatePoller) LatestBlock() int64 {
	return e.latestBlockShared.GetValue()
}

// OnLatestBlock registers cb to fire on every forward advance of the latest block
// number, regardless of source — a proactive poll, a SuggestLatestBlock
// write-through from request traffic, or cross-node propagation of the shared
// counter all flow through the same callback.
//
// IMPORTANT: cb runs synchronously inside the shared-variable update path, so it
// MUST NOT block (do a non-blocking hand-off and return). Callbacks cannot be
// unregistered, so register once per long-lived consumer, never per request.
func (e *EvmStatePoller) OnLatestBlock(cb func(int64)) {
	if e.latestBlockShared != nil {
		e.latestBlockShared.OnValue(cb)
	}
}

// LatestReportAt is when the upstream's latest block report's evidence was
// taken by this instance's clock (spec §6.4, §14): a poll's send time, else
// the receive time.
func (e *EvmStatePoller) LatestReportAt() time.Time {
	if e.latestBlockShared == nil {
		return time.Time{}
	}
	return e.latestBlockShared.ReportAt()
}

// LatestAskAt is the send time of this instance's last Ask fetch of the
// upstream's latest (spec §6.8); zero before any.
func (e *EvmStatePoller) LatestAskAt() time.Time {
	if e.IsObjectNull() {
		return time.Time{}
	}
	a := &e.headAsk
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.inflight != nil && !a.inflight.clientRead {
		return a.inflight.sent
	}
	if a.last == nil {
		return time.Time{}
	}
	return a.last.sent
}

// OnFinalizedBlock is OnLatestBlock for the finalized block number.
func (e *EvmStatePoller) OnFinalizedBlock(cb func(int64)) {
	if e.finalizedBlockShared != nil {
		e.finalizedBlockShared.OnValue(cb)
	}
}

// OnChainIdCordonChanged registers cb to fire each time this poller sets or
// lifts its chain-identity cordon, which moves the upstream in or out of
// its lanes' ceiling. Like OnLatestBlock, cb MUST NOT block, and it cannot
// be unregistered.
func (e *EvmStatePoller) OnChainIdCordonChanged(cb func()) {
	e.cordonHooksMu.Lock()
	defer e.cordonHooksMu.Unlock()
	e.cordonHooks = append(e.cordonHooks, cb)
}

func (e *EvmStatePoller) chainIdCordonChanged() {
	e.cordonHooksMu.Lock()
	hooks := e.cordonHooks
	e.cordonHooksMu.Unlock()
	for _, cb := range hooks {
		cb()
	}
}

// verifyChainIdOnMajorHeadMove gates a polled head sample that moved beyond
// the shared rollback tolerance (in either direction) behind a fresh chain
// identity check. Such moves are exactly what a cross-wired endpoint — a DNS
// record or load balancer briefly answering for another chain — produces, and
// once a bogus sample enters the shared counters and the tracker, every
// lag-based routing decision is skewed until corrected. Built from existing
// primitives only: the shared tolerance constant, EvmGetChainId (always a
// real upstream call), and Cordon on proven mismatch (the selection policy
// already excludes cordoned upstreams). Legitimate deep reorgs and
// post-downtime catch-ups pass the probe and are accepted unchanged; a failed
// probe drops the sample for this cycle only — the next poll re-observes the
// same height seconds later.
//
// The out-of-band Suggest* paths gate only MAJOR (> tolerance) forward jumps,
// and do so OFF the hot path: SuggestLatestBlock hands a major jump to a single
// background verification and SuggestFinalizedBlock already runs in its own
// goroutine, so response enrichment never blocks on the live eth_chainId call.
// Small keep-fresh advances stay ungated and inline. The gate is required
// because a poisoned major suggestion does NOT reliably self-heal: a
// cross-wired upstream that never returns a correct low sample (it errors out
// or keeps serving the wrong chain) would otherwise leave the bogus head pinned
// in the shared counter and skew lag-based routing until manually corrected.
// majorHeadMoveThreshold is how far a head may move, in blocks, before the move
// counts as major and is re-verified against eth_chainId.
//
// The question it answers — "does this move represent more chain than we could
// plausibly have missed?" — is about TIME, so the threshold is
// chainIdVerifyChainProgress of chain progress converted through the network's
// measured block time. A fixed block count cannot ask it across a multi-chain
// fleet: DefaultToleratedBlockHeadRollback's 1024 blocks is ~3.4 hours of a 12s
// chain and ~4 minutes of a 4 blocks/s one, so the same constant gates almost
// nothing on the slow chains and a fair amount on the fast ones. Two chains
// cross-wired at similar heights therefore slip through on exactly the chains
// where the check is loosest.
//
// Clamped to DefaultToleratedBlockHeadRollback at the top so this can only ever
// ADD verification relative to the previous behaviour, never remove it —
// including on a sub-60ms-block chain, where a raw window would derive a LOOSER
// threshold than the old constant. While the block time is still unknown (cold
// start) it falls back to that constant, so nothing changes until there is a
// measurement to act on.
func (e *EvmStatePoller) majorHeadMoveThreshold() int64 {
	return e.majorHeadMoveThresholdFor("latest")
}

// configuredVerifyWindow returns the expected head-advance window for tag:
// at least chainIdVerifyChainProgress (60s, i.e. 2x the default 30s poller),
// scaled to 2x the upstream's configured poll period when explicitly slower
// (and including finalizedPollFloor for finalized polls) so slow pollers
// do not trigger eth_chainId on every healthy tick.
func (e *EvmStatePoller) configuredVerifyWindow(tag string) time.Duration {
	window := chainIdVerifyChainProgress
	cfg := e.upstream.Config()
	if cfg == nil || cfg.Evm == nil {
		return window
	}
	period := max(cfg.Evm.StatePollerInterval.Duration(), cfg.Evm.StatePollerDebounce.Duration())
	if tag == "finalized" {
		if d := e.finalizedPollFloor(); d > 0 {
			effective := max(d, cfg.Evm.StatePollerDebounce.Duration())
			if interval := cfg.Evm.StatePollerInterval.Duration(); interval > 0 {
				period = max(period, effective+interval)
			} else {
				period = max(period, effective)
			}
		}
	}
	if scaled := 2 * period; scaled > window {
		window = scaled
	}
	return window
}

func (e *EvmStatePoller) majorHeadMoveThresholdFor(tag string) int64 {
	blockTime := e.tracker.GetNetworkBlockTime(e.upstream.NetworkId())
	if blockTime <= 0 {
		return common.DefaultToleratedBlockHeadRollback
	}
	window := e.configuredVerifyWindow(tag)
	blocks := int64(window / blockTime)
	if blocks < chainIdVerifyMinBlocks {
		return chainIdVerifyMinBlocks
	}
	capBlocks := int64(common.DefaultToleratedBlockHeadRollback)
	if window > chainIdVerifyChainProgress {
		capBlocks = chainIdVerifySlowPollerMaxBlocks
	}
	if blocks > capBlocks {
		return capBlocks
	}
	return blocks
}

// verifyChainIdOnMajorHeadMove reports whether a polled head may enter its
// counter: never while the chain-identity cordon holds, and a major move
// only after a fresh eth_chainId check.
func (e *EvmStatePoller) verifyChainIdOnMajorHeadMove(ctx context.Context, tag string, current, polled int64) bool {
	if e.ChainIdCordoned() {
		return false
	}
	if current <= 0 || absInt64(polled-current) <= e.majorHeadMoveThresholdFor(tag) {
		return true
	}
	mismatch, err := e.checkChainId(ctx)
	if mismatch != nil {
		e.cordonForChainIdMismatch(tag, current, polled, mismatch)
		return false
	}
	if err != nil {
		e.logger.Warn().Err(err).
			Str("tag", tag).
			Int64("currentValue", current).
			Int64("polledValue", polled).
			Msg("major head move: chainId re-validation failed, dropping sample until next poll")
		return false
	}
	return true
}

// checkChainId asks the upstream for eth_chainId. mismatch is set when the
// answer proves another chain; err when the answer proves nothing. Both nil
// when it matches, or when the chain identity is not pinned yet.
func (e *EvmStatePoller) checkChainId(ctx context.Context) (mismatch, err error) {
	cfgChainId := int64(0)
	if cfg := e.upstream.Config(); cfg != nil && cfg.Evm != nil {
		cfgChainId = cfg.Evm.ChainId
	}
	if cfgChainId <= 0 {
		// Chain identity not pinned yet (auto-detection still in flight) —
		// nothing trustworthy to verify against.
		return nil, nil
	}
	eu, ok := e.upstream.(common.EvmUpstream)
	if !ok {
		return nil, nil
	}
	detected, err := eu.EvmGetChainId(ctx)
	if err != nil {
		// The gRPC BDS client surfaces a cross-wired server as a typed
		// mismatch (it compares the ChainId response itself) — treat that as
		// proof, same as a differing answer below.
		if common.HasErrorCode(err, common.ErrCodeEndpointChainIdMismatch) {
			return err, nil
		}
		return nil, err
	}
	if detected != strconv.FormatInt(cfgChainId, 10) {
		return fmt.Errorf("eth_chainId returned %s but upstream is configured for chainId %d", detected, cfgChainId), nil
	}
	return nil, nil
}

// cordonForChainIdMismatch fails loud on a proven cross-wired endpoint: the
// sample is rejected and the upstream is cordoned until eth_chainId matches
// chainIdCordonMatches times in a row, checked every ChainIdCordonRecheck.
func (e *EvmStatePoller) cordonForChainIdMismatch(tag string, current, polled int64, cause error) {
	e.logger.Error().Err(cause).
		Str("tag", tag).
		Int64("currentValue", current).
		Int64("polledValue", polled).
		Msg("major head move REJECTED: upstream answers for a different chain — cordoning upstream")
	reason := fmt.Sprintf("chain identity mismatch on major %s head move: %s", tag, cause.Error())
	e.chainIdRecheckMu.Lock()
	defer e.chainIdRecheckMu.Unlock()
	e.chainIdCordonReason.Store(reason)
	e.chainIdMatches = 0
	common.CordonClassed(e.upstream, "*", reason, common.CordonClassAvailability)
	e.chainIdCordonChanged()
	if e.chainIdRecheck != nil || e.appCtx.Err() != nil {
		return
	}
	e.chainIdRecheck = time.AfterFunc(ChainIdCordonRecheck.Load(), e.recheckChainIdCordon)
	e.chainIdRecheckUnwatch = context.AfterFunc(e.appCtx, func() {
		e.chainIdRecheckMu.Lock()
		defer e.chainIdRecheckMu.Unlock()
		if e.chainIdRecheck != nil {
			e.chainIdRecheck.Stop()
			e.chainIdRecheck = nil
		}
	})
}

// ChainIdCordoned reports whether the upstream is cordoned because it
// answers for another chain: set by cordonForChainIdMismatch, cleared only
// by the recheck's lift (spec §5), so an admin uncordon that clears the
// tracker bit does not let a cross-wired endpoint's heads in.
func (e *EvmStatePoller) ChainIdCordoned() bool {
	reason, _ := e.chainIdCordonReason.Load().(string)
	return reason != ""
}

func (e *EvmStatePoller) chainIdCordonHeld() bool {
	if e.tracker == nil {
		return false
	}
	return slices.Contains(e.tracker.CordonClasses(e.upstream, "*"), common.CordonClassAvailability)
}

// recheckChainIdCordon lifts the chain-identity cordon once eth_chainId
// matched chainIdCordonMatches checks in a row, as the consensus sit-out
// lifts its own; it clears only the availability class, so an operator or
// punishment cordon stays. A mismatch cordons again if something (an admin
// uncordon) lifted the cordon meanwhile. Until then it checks every
// ChainIdCordonRecheck. A major head move after the lift still passes
// verifyChainIdOnMajorHeadMove first.
func (e *EvmStatePoller) recheckChainIdCordon() {
	if e.appCtx.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(e.appCtx, 10*time.Second)
	mismatch, err := e.checkChainId(ctx)
	cancel()

	e.chainIdRecheckMu.Lock()
	defer e.chainIdRecheckMu.Unlock()
	if e.chainIdRecheck == nil {
		return
	}
	reason, _ := e.chainIdCordonReason.Load().(string)
	cordoned := e.chainIdCordonHeld()
	if mismatch != nil || err != nil {
		e.chainIdMatches = 0
		if mismatch != nil && !cordoned {
			common.CordonClassed(e.upstream, "*", reason, common.CordonClassAvailability)
			e.chainIdCordonChanged()
			e.logger.Warn().Err(mismatch).Msg("upstream still answers for another chain after its cordon was lifted, cordoning it again")
		}
		e.logger.Warn().Err(errors.Join(mismatch, err)).Dur("retryIn", ChainIdCordonRecheck.Load()).
			Msg("upstream still fails the chain-identity check, keeping it cordoned")
		e.chainIdRecheck.Reset(ChainIdCordonRecheck.Load())
		return
	}
	if e.chainIdMatches++; e.chainIdMatches < chainIdCordonMatches {
		e.logger.Info().Int("matches", e.chainIdMatches).Dur("recheckIn", ChainIdCordonRecheck.Load()).
			Msg("upstream answers for its configured chain again, keeping it cordoned until the next check matches too")
		e.chainIdRecheck.Reset(ChainIdCordonRecheck.Load())
		return
	}
	e.chainIdMatches = 0
	e.chainIdRecheck = nil
	e.chainIdRecheckUnwatch()
	e.chainIdCordonReason.Store("")
	if cordoned {
		common.UncordonClassed(e.upstream, "*", "evm state poller: chain identity re-validated after mismatch", common.CordonClassAvailability)
		e.chainIdCordonChanged()
		e.logger.Info().Msg("upstream answers for its configured chain again, uncordoned")
	}
}

func absInt64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

func (e *EvmStatePoller) PollFinalizedBlockNumber(ctx context.Context) (int64, error) {
	if e.skipped() || e.givenUp(&e.finalizedGiveUp) {
		return 0, nil
	}
	ctx, span := common.StartDetailSpan(ctx, "EvmStatePoller.PollFinalizedBlockNumber",
		trace.WithAttributes(
			attribute.String("upstream.id", e.upstream.Id()),
			attribute.String("network.id", e.upstream.NetworkId()),
		),
	)
	defer span.End()

	debounce := e.finalizedDebounce()
	if e.sharedFinalized != nil {
		if e.tryFinalizedMeshFresh(debounce) {
			return e.finalizedBlockShared.GetValue(), nil
		}
		return e.finalizedBlockShared.TryUpdateIfStale(ctx, debounce, func(fctx context.Context) (int64, error) {
			if e.tryFinalizedMeshSkip(fctx, debounce) {
				return e.finalizedBlockShared.GetValue(), nil
			}
			return e.fetchFinalized(fctx)
		})
	}
	return e.finalizedBlockShared.TryUpdateIfStale(ctx, debounce, e.fetchFinalized)
}

// finalizedPollFloor is the minimum spacing between this upstream's finalized
// block polls: finalizedPollerDebounce within the chain's own finality delay
// (health.Tracker.FinalizedPollFloor).
func (e *EvmStatePoller) finalizedPollFloor() time.Duration {
	if e.upstream == nil || e.tracker == nil {
		return 0
	}
	return e.tracker.FinalizedPollFloor(e.upstream)
}

// finalizedDebounce is the finalized poll's debounce (spec §6.8, #1265):
// while a benched upstream's polls bring no new head, at least the head's
// backoff, since its finalized block does not move either.
func (e *EvmStatePoller) finalizedDebounce() time.Duration {
	e.stateMu.RLock()
	cfg := e.cfg
	e.stateMu.RUnlock()
	deb := e.resolveDebounce(cfg)
	d := max(e.resolveFinalizedDebounce(cfg, deb), e.finalizedPollFloor())
	benched := e.headBenched()
	e.headAsk.mu.Lock()
	idle := benched && e.headAsk.idle > 0
	e.headAsk.mu.Unlock()
	if idle {
		return max(d, e.backoff())
	}
	return d
}

// fetchFinalized fetches the upstream's finalized block: the shared
// counter's refresh function.
func (e *EvmStatePoller) fetchFinalized(ctx context.Context) (int64, error) {
	e.stateMu.RLock()
	polled := e.polledFinalized
	e.stateMu.RUnlock()
	e.logger.Trace().Msg("fetching finalized block number for evm state poller")
	polled.Inc()

	// Actually fetch from upstream
	sent := time.Now()
	b, err := e.fetchBlock(ctx, "finalized", common.UpstreamPoliciesTimeoutOnly)
	if err != nil || b.number == 0 {
		// A node with no finalized tag can answer it as missing data, but
		// so does a node that holds no block yet: only the first counts.
		// A null round means the node supports the tag, not that it refused it.
		if _, null := NullRoundOf(err); null {
			e.logger.Debug().Err(err).Msg("finalized epoch was a null round in evm state poller")
			return 0, nil
		}
		missing := common.HasErrorCode(err, common.ErrCodeEndpointMissingData)
		if missing && e.latestBlockShared.GetValue() <= 0 {
			e.logger.Debug().Err(err).Msg("upstream holds no finalized block yet in evm state poller")
			return 0, nil
		}
		if missing || refusedPoll(err) {
			e.refused(&e.finalizedGiveUp, "finalized", err)
			return 0, nil
		} else {
			// See PollLatestBlockNumber.
			if e.tracker != nil && common.HasErrorCode(err, common.ErrCodeFailsafeCircuitBreakerOpen) {
				e.tracker.RecordUpstreamRequest(e.upstream, "eth_getBlockByNumber", common.DataFinalityStateFinalized)
				e.tracker.RecordUpstreamFailure(e.upstream, "eth_getBlockByNumber", common.DataFinalityStateFinalized, err)
			}
			e.logger.Warn().Err(err).Msg("failed to get finalized block number in evm state poller")
			return 0, err
		}
	}

	e.answered(&e.finalizedGiveUp)

	// Same chain-identity gate as the latest ratchet (see there).
	if !e.verifyChainIdOnMajorHeadMove(ctx, "finalized", e.finalizedBlockShared.GetValue(), b.number) {
		return 0, nil
	}

	e.logger.Debug().
		Int64("blockNumber", b.number).
		Msg("fetched finalized block")

	e.tracker.SetFinalizedBlockNumber(e.upstream, b.number)
	// The header is this instance's own evidence of what is final
	// (spec §6.5); another instance's poll of the shared counter is none.
	if bound := e.pollSrc.Load(); bound != nil && b.malformed == nil {
		bound.intake.PolledFinalized(e.upstream.Id(), b.header)
	}
	if b.malformed == nil && b.header.h != nil {
		e.publishSharedFinalized(b.header, sent, time.Now())
	}

	return b.number, nil
}

// SuggestFinalizedBlock reports blockNumber as the upstream's finalized
// block, its evidence taken at at (a request's send time).
func (e *EvmStatePoller) SuggestFinalizedBlock(blockNumber int64, at time.Time) {
	if e.ChainIdCordoned() {
		return
	}
	// Best-effort, non-blocking update to avoid goroutine pile-up
	// If an update is already in progress, skip this one
	if !e.finalizedUpdateInProgress.TryLock() {
		// Another update is already in progress, skip this one
		e.logger.Trace().
			Int64("blockNumber", blockNumber).
			Msg("skipping finalized block suggestion as another update is in progress")
		return
	}

	// We acquired the lock, perform the update and release when done
	if !e.bg.Go(func() {
		defer e.finalizedUpdateInProgress.Unlock()

		// Check if this update is still relevant (not older than current value)
		currentValue := e.finalizedBlockShared.GetValue()
		if blockNumber <= currentValue {
			e.logger.Trace().
				Int64("blockNumber", blockNumber).
				Int64("currentValue", currentValue).
				Msg("skipping finalized block update as it's not newer")
			return
		}
		e.logger.Trace().
			Int64("blockNumber", blockNumber).
			Int64("currentValue", currentValue).
			Msg("accepting finalized block suggestion")

		// Create a timeout context to avoid blocking forever on Redis operations
		ctx, cancel := context.WithTimeout(e.appCtx, 5*time.Second)
		defer cancel()

		// Gate a major forward jump behind a fresh chain-identity check, the same
		// protection the verified poll path and SuggestLatestBlock apply: a
		// cross-wired endpoint reporting another chain's height must not enter the
		// shared finalized counter. Already off the hot path here (own goroutine),
		// so the live eth_chainId call is safe to make.
		if blockNumber-currentValue > e.majorHeadMoveThresholdFor("finalized") &&
			!e.verifyChainIdOnMajorHeadMove(ctx, "finalized", currentValue, blockNumber) {
			e.logger.Warn().
				Int64("blockNumber", blockNumber).
				Int64("currentValue", currentValue).
				Msg("dropping major finalized block suggestion: chain-identity check did not pass")
			return
		}

		e.finalizedBlockShared.TryUpdate(ctx, blockNumber, at)
		e.logger.Trace().
			Int64("blockNumber", blockNumber).
			Msg("finalized block suggestion applied")
	}) {
		e.finalizedUpdateInProgress.Unlock()
	}
}

// FinalizedBlock is the upstream's finalized tag. Only an upstream known to
// have no finalized tag (finalizedGiveUp given) reports latest −
// fallbackFinalityDepth instead: a tagged upstream reports 0 until its tag
// first answers, so a derived guess never enters the Head.Finalized ballot
// on a chain whose real finality is slower (#1079).
func (e *EvmStatePoller) FinalizedBlock() int64 {
	if fin := e.finalizedBlockShared.GetValue(); fin > 0 {
		return fin
	}
	if !e.FinalizedTagless() {
		return 0
	}
	latest := e.latestBlockShared.GetValue()
	if latest <= 0 {
		return 0
	}
	if depth := e.fallbackFinalityDepth(); latest > depth {
		return latest - depth
	}
	return 0
}

// DerivedFinalized is FinalizedBlock while the upstream has no finalized
// tag, latest − the derived finality depth (spec §6.4); ok false while it
// has the tag.
func (e *EvmStatePoller) DerivedFinalized() (number int64, ok bool) {
	if !e.FinalizedTagless() {
		return 0, false
	}
	return e.FinalizedBlock(), true
}

// FinalizedTagless: finalized was given up and has not answered since,
// through its retries, so derived finality never flips off on a retry; its
// finalized is no attestation (spec §6.4).
func (e *EvmStatePoller) FinalizedTagless() bool {
	e.stateMu.RLock()
	defer e.stateMu.RUnlock()
	return e.finalizedGiveUp.given()
}

// refusedPoll reports whether a poll's outcome is the method refused, not
// failed: an empty answer (no error), unsupported, skipped, ignored or a
// client error. It counts towards the give-up. Missing data is no refusal:
// a node that starts with no block answers it until it holds one.
func refusedPoll(err error) bool {
	return err == nil ||
		common.HasErrorCode(err,
			common.ErrCodeUpstreamRequestSkipped,
			common.ErrCodeUpstreamMethodIgnored,
			common.ErrCodeEndpointUnsupported,
		) ||
		common.IsClientError(err)
}

func (e *EvmStatePoller) PollEarliestBlockNumber(ctx context.Context, probe common.EvmAvailabilityProbeType, staleness time.Duration) (int64, error) {
	// Initialize storage for probe
	e.earliestMu.Lock()
	if _, ok := e.earliestByProbe[probe]; !ok {
		key := fmt.Sprintf("earliestBlock/%s/%s", common.UniqueUpstreamKey(e.upstream), string(probe))
		e.earliestByProbe[probe] = e.sharedStateRegistry.GetCounterInt64(key, 0)
	}
	v := e.earliestByProbe[probe]
	e.earliestMu.Unlock()

	// Use TryUpdateIfStale for cross-instance coordination
	// Only one instance will do the binary search at a time
	return v.TryUpdateIfStale(ctx, staleness, func(ctx context.Context) (int64, error) {
		latest := e.latestBlockShared.GetValue()
		if latest == 0 {
			var err error
			latest, err = e.PollLatestBlockNumber(ctx)
			if err != nil || latest == 0 {
				e.logger.Error().
					Err(err).
					Str("probe", string(probe)).
					Str("upstreamId", e.upstream.Config().Id).
					Msg("failed to get latest block for earliest detection; block availability checks will fail-open")
				return 0, err
			}
		}

		val, err := e.binarySearchEarliest(ctx, probe, 0, latest)
		if err != nil {
			e.logger.Error().
				Err(err).
				Int64("latestBlock", latest).
				Str("probe", string(probe)).
				Str("upstreamId", e.upstream.Config().Id).
				Msg("binary search failed for earliest block detection; block availability checks will fail-open")
			return 0, err
		}

		e.logger.Debug().
			Int64("earliestBlock", val).
			Int64("latestBlock", latest).
			Str("probe", string(probe)).
			Str("upstreamId", e.upstream.Config().Id).
			Msg("binary search completed for earliest block availability bound")

		return val, nil
	})
}

func (e *EvmStatePoller) EarliestBlock(probe common.EvmAvailabilityProbeType) int64 {
	e.earliestMu.RLock()
	v, ok := e.earliestByProbe[probe]
	e.earliestMu.RUnlock()
	if ok {
		return v.GetValue()
	}
	return 0
}

// initializeEarliestBlockDetectionAndStartScheduler performs one-time earliest block detection
// for each configured probe, and starts a periodic scheduler if updateRate is configured.
// Called from Poll() but only does initial detection once per probe.
func (e *EvmStatePoller) initializeEarliestBlockDetectionAndStartScheduler(ctx context.Context) {
	e.stateMu.RLock()
	upCfg := e.upstream.Config()
	e.stateMu.RUnlock()
	if upCfg == nil || upCfg.Evm == nil || upCfg.Evm.BlockAvailability == nil {
		return
	}

	// Determine probes that require earliest updates and minimal non-zero updateRate per probe
	type probeSchedule struct {
		rate   time.Duration
		needed bool
	}
	schedules := map[common.EvmAvailabilityProbeType]*probeSchedule{}
	consider := func(b *common.EvmAvailabilityBoundConfig) {
		// Only schedule earliest work when the bound actually uses earliest.
		if b == nil || b.EarliestBlockPlus == nil {
			return
		}
		probe := b.Probe
		if probe == "" {
			probe = common.EvmProbeBlockHeader
		}
		ps, ok := schedules[probe]
		if !ok {
			ps = &probeSchedule{rate: 0, needed: true}
			schedules[probe] = ps
		}
		if b.UpdateRate > 0 {
			r := b.UpdateRate.Duration()
			if ps.rate == 0 || r < ps.rate {
				ps.rate = r
			}
		}
	}
	consider(upCfg.Evm.BlockAvailability.Lower)
	consider(upCfg.Evm.BlockAvailability.Upper)

	if len(schedules) == 0 {
		return
	}

	// Ensure earliest initialized if needed
	// If latest block is not available, try to fetch it first
	latest := e.latestBlockShared.GetValue()
	if latest == 0 {
		e.logger.Debug().Msg("latest block not available, attempting fresh poll before earliest detection")
		var err error
		latest, err = e.PollLatestBlockNumber(ctx)
		if err != nil || latest == 0 {
			// Still unavailable - log error and skip for this cycle
			// The next poll cycle will retry, and the scheduler will also keep retrying
			if err != nil {
				e.logger.Error().
					Err(err).
					Str("upstreamId", e.upstream.Config().Id).
					Msg("failed to fetch latest block for earliest bound detection; block availability checks will fail-open")
			} else {
				e.logger.Warn().
					Str("upstreamId", e.upstream.Config().Id).
					Msg("latest block still not available after fresh poll; skipping earliest detection for this cycle (will retry)")
			}
			return
		}
		e.logger.Debug().Int64("latestBlock", latest).Msg("successfully fetched latest block, proceeding with earliest detection")
	}

	for probe, ps := range schedules {
		// Read flags, make decisions, and claim work atomically under a single lock hold.
		// This prevents TOCTOU race where flags could change between reading and using them.
		e.earliestMu.Lock()

		// Initialize shared var if missing
		if _, ok := e.earliestByProbe[probe]; !ok {
			key := sharedCounterKey("earliestBlock", common.UniqueUpstreamKey(e.upstream), string(probe))
			e.earliestByProbe[probe] = e.sharedStateRegistry.GetCounterInt64(key, 0)
		}

		initialDetectionDone := e.earliestInitialDetectionDone[probe]
		schedulerStarted := e.earliestSchedulerStarted[probe]

		// Skip if this instance already did initial detection AND scheduler is running
		if initialDetectionDone && schedulerStarted {
			e.earliestMu.Unlock()
			continue
		}

		// Claim initial detection work if needed (set flag optimistically before releasing lock)
		shouldDoDetection := false
		if !initialDetectionDone {
			e.earliestInitialDetectionDone[probe] = true
			shouldDoDetection = true
		}

		// Claim scheduler start if needed (set flag before releasing lock)
		shouldStartScheduler := false
		if ps.rate > 0 && !schedulerStarted {
			e.earliestSchedulerStarted[probe] = true
			shouldStartScheduler = true
		}

		e.earliestMu.Unlock()

		// Do detection outside lock (to avoid blocking other probes/goroutines)
		if shouldDoDetection {
			earliest, err := e.PollEarliestBlockNumber(ctx, probe, 1*time.Millisecond)
			if err != nil {
				e.logger.Error().
					Err(err).
					Str("probe", string(probe)).
					Str("upstreamId", e.upstream.Config().Id).
					Msg("failed to initialize earliest block bound for probe; block availability checks will fail-open (will retry)")
				// Reset to allow retry on next Poll() cycle
				e.earliestMu.Lock()
				e.earliestInitialDetectionDone[probe] = false
				e.earliestMu.Unlock()
			} else {
				e.logger.Info().
					Int64("earliestBlock", earliest).
					Str("probe", string(probe)).
					Str("upstreamId", e.upstream.Config().Id).
					Msg("initial earliest block detection completed for this instance")
			}
		}

		// Start scheduler outside lock
		if shouldStartScheduler {
			e.logger.Info().
				Str("probe", string(probe)).
				Str("updateRate", ps.rate.String()).
				Str("upstreamId", e.upstream.Config().Id).
				Msg("started periodic scheduler for earliest block availability bound")
			e.bg.Go(func() { e.runPeriodicEarliestBlockBoundUpdateLoop(probe, ps.rate) })
		}
	}
}

// runPeriodicEarliestBlockBoundUpdateLoop runs a goroutine that periodically re-detects
// the earliest available block for a given probe. Uses TryUpdateIfStale for cross-instance
// coordination so only one container instance performs the binary search at a time.
func (e *EvmStatePoller) runPeriodicEarliestBlockBoundUpdateLoop(probe common.EvmAvailabilityProbeType, rate time.Duration) {
	timer := time.NewTimer(rate)
	defer timer.Stop()
	for {
		ok, woke := e.demandWait(timer, false)
		if !ok {
			return
		}
		// A search gets half a period. Without a deadline here it gets only
		// sharedState.fallbackTimeout (3s by default), and a node with slow
		// probes cannot finish ~30 of them in that time.
		// Staleness is a quarter period: the counter dates each attempt after
		// its tick, so with staleness = rate the next tick read it as fresh
		// and searches ran every other tick, failed ones too. A report from
		// another instance in the last quarter still skips the tick.
		ctx, cancel := context.WithTimeout(e.appCtx, rate/2)
		_, err := e.PollEarliestBlockNumber(ctx, probe, rate/4)
		cancel()
		if err != nil {
			e.logger.Debug().
				Err(err).
				Str("probe", string(probe)).
				Str("upstreamId", e.upstream.Config().Id).
				Msg("earliest block update cycle failed; will retry")
		}
		next := rate
		if woke {
			next += wakeJitter(rate)
		}
		timer.Reset(next)
	}
}

// fallbackFinalityMinAge is the minimum age, in chain time, a block must reach
// before the SYNTHETIC finalized head can cover it. It applies only on the
// fallback path — when an upstream reports no finalized block at all — and only
// ever DEEPENS the configured block depth, never shortens it.
//
// A block count alone cannot express "old enough that a reorg is implausible".
// DefaultEvmFinalityDepth's 1024 blocks is ~3.4 hours of a 12s chain but only a
// couple of minutes of a sub-second one, so the same constant is far more
// conservative than needed on slow chains and potentially SHALLOWER than the
// chain's real reorg risk on fast ones — and this value decides what erpc
// treats as immutable and therefore permanently cacheable. Getting it wrong in
// the shallow direction caches data that can still be reorged away.
//
// 30 minutes sits comfortably beyond Ethereum's ~13-minute finality and beyond
// the unsafe-head reorg windows typical L2s expose. On any chain where the
// configured block depth already represents more than this, nothing changes.
const fallbackFinalityMinAge = 30 * time.Minute

// fallbackFinalityDepth is how far below the head the synthetic finalized block
// sits: the DEEPER of the configured block count and fallbackFinalityMinAge of
// chain progress. Taking the deeper of the two is what makes this safe to ship
// unconditionally — the synthetic finalized head can only ever move further
// from the tip, never closer, so no block becomes "final" earlier than it does
// today. The age is counted at the network's block time floor, never above
// the EMA, so an estimate running long, as one does at a cold start, cannot
// make the depth shorter than fallbackFinalityMinAge (spec §6.4, §6.7). While
// the block time is unknown the cold block time stands in, as for every
// reader.
func (e *EvmStatePoller) fallbackFinalityDepth() int64 {
	e.stateMu.RLock()
	depth := int64(common.DefaultEvmFinalityDepth)
	if e.cfg != nil && e.cfg.FallbackFinalityDepth > 0 {
		depth = e.cfg.FallbackFinalityDepth
	}
	e.stateMu.RUnlock()

	blockTime := e.tracker.GetNetworkBlockTimeFloor(e.upstream.NetworkId())
	if blockTime <= 0 {
		blockTime = health.ColdBlockTime
	}
	if byAge := int64((fallbackFinalityMinAge + blockTime - 1) / blockTime); byAge > depth {
		depth = byAge
	}
	return depth
}

// IsBlockFinalized reports whether this upstream finalized blockNumber:
// at or below its finalized tag's answer, or, while it has none (its tag
// refused, given up or not yet), at or below latest − the derived depth
// (spec §6.4): an upstream still retrying its tag never makes fewer
// blocks permanent than a tagless one.
func (e *EvmStatePoller) IsBlockFinalized(blockNumber int64) (bool, error) {
	latest, tagged := e.latestBlockShared.GetValue(), e.finalizedBlockShared.GetValue()
	if latest == 0 && tagged == 0 {
		return false, common.NewErrFinalizedBlockUnavailable(blockNumber)
	}
	if tagged > 0 {
		return blockNumber <= tagged, nil
	}
	depth := e.fallbackFinalityDepth()
	return latest > depth && blockNumber <= latest-depth, nil
}

func (e *EvmStatePoller) SyncingState() common.EvmSyncingState {
	e.stateMu.RLock()
	defer e.stateMu.RUnlock()
	return e.syncingState
}

func (e *EvmStatePoller) SetSyncingState(state common.EvmSyncingState) {
	e.stateMu.Lock()
	e.syncingState = state
	e.stateMu.Unlock()
}

func (e *EvmStatePoller) IsObjectNull() bool {
	return e == nil || e.upstream == nil
}

// GetDiagnostics returns diagnostic information about the state poller including
// block bounds, probe status, and any detection issues for health check visibility.
func (e *EvmStatePoller) GetDiagnostics() *common.EvmStatePollerDiagnostics {
	if e == nil {
		return nil
	}

	// Collect state under stateMu first, then release before acquiring earliestMu
	// to avoid nested lock ordering issues (always acquire locks in consistent order).
	e.stateMu.RLock()
	diag := &common.EvmStatePollerDiagnostics{
		Enabled:        e.Enabled,
		LatestBlock:    e.latestBlockShared.GetValue(),
		FinalizedBlock: e.finalizedBlockShared.GetValue(),
		SyncingState:   e.syncingState.String(),

		// Syncing check status
		SkipSyncingCheck: e.syncingGiveUp.given(),

		// Latest block detection status
		SkipLatestBlockCheck:      e.latestGiveUp.given(),
		LatestBlockFailureCount:   e.latestGiveUp.refusals,
		LatestBlockSuccessfulOnce: e.latestGiveUp.succeeded,

		// Finalized block detection status
		SkipFinalizedCheck:           e.finalizedGiveUp.given(),
		FinalizedBlockFailureCount:   e.finalizedGiveUp.refusals,
		FinalizedBlockSuccessfulOnce: e.finalizedGiveUp.succeeded,
	}
	e.stateMu.RUnlock()

	if diag.SkipSyncingCheck {
		diag.SyncingCheckError = "syncing check given up after consecutive refusals (method may not be supported); retried every " + PollerGiveUpExpiry.Load().String()
	}
	if diag.SkipLatestBlockCheck {
		diag.LatestBlockDetectionIssue = "latest block check given up after consecutive refusals (method may not be supported); retried every " + PollerGiveUpExpiry.Load().String()
	}
	if diag.SkipFinalizedCheck {
		diag.FinalizedBlockDetectionIssue = "finalized block check given up after consecutive refusals (method may not be supported); retried every " + PollerGiveUpExpiry.Load().String()
	}
	// Also reflect operator-configured skip in diagnostics.
	if upsCfg := e.upstream.Config(); upsCfg.Evm != nil && upsCfg.Evm.SkipSyncingCheck != nil && *upsCfg.Evm.SkipSyncingCheck {
		diag.SkipSyncingCheck = true
		diag.SyncingCheckError = "syncing check disabled by upstream config (evm.skipSyncingCheck)"
	}

	// Collect earliest block bounds per probe type (separate lock)
	e.earliestMu.RLock()
	if len(e.earliestByProbe) > 0 {
		diag.EarliestByProbe = make(map[common.EvmAvailabilityProbeType]*common.EvmProbeEarliestInfo)
		for probeType, sharedVar := range e.earliestByProbe {
			info := &common.EvmProbeEarliestInfo{
				ProbeType:        probeType,
				EarliestBlock:    sharedVar.GetValue(),
				SchedulerRunning: e.earliestSchedulerStarted[probeType],
			}
			diag.EarliestByProbe[probeType] = info
		}
	}
	e.earliestMu.RUnlock()

	return diag
}

// giveUpRefusals is how many refusals before any success give a poller
// method up (spec §6.8).
const giveUpRefusals = 10

// giveUp is one poller method's give-up (latest, finalized, the syncing
// check; spec §6.8, §15.1): refused giveUpRefusals times before any
// success, the method is given up for PollerGiveUpExpiry, then retried;
// a refused retry gives it up again at once, an answer ends it for good.
// The poller's stateMu guards it.
type giveUp struct {
	refusals  int
	succeeded bool
	// at is when the method was last given up; zero while it never was
	// or once it answered.
	at time.Time
}

// holds reports whether the method is given up at now: no poll is sent.
func (g *giveUp) holds(now time.Time) bool {
	return !g.at.IsZero() && now.Sub(g.at) < PollerGiveUpExpiry.Load()
}

// given reports whether the method was given up and has not answered
// since, its retries included: what stands in for it (finality derived
// from latest) stays on.
func (g *giveUp) given() bool { return !g.at.IsZero() }

// givenUp reports whether g holds now.
func (e *EvmStatePoller) givenUp(g *giveUp) bool {
	e.stateMu.RLock()
	defer e.stateMu.RUnlock()
	return g.holds(time.Now())
}

// refused counts a refusal of method against g; true when it gives the
// method up now.
func (e *EvmStatePoller) refused(g *giveUp, method string, err error) bool {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	if g.succeeded {
		return false
	}
	g.refusals++
	if g.refusals < giveUpRefusals {
		e.logger.Debug().Err(err).Msgf("upstream refused %s in evm state poller %d times in a row, will retry", method, g.refusals)
		return false
	}
	g.at = time.Now()
	e.logger.Warn().Err(err).Dur("retryIn", PollerGiveUpExpiry.Load()).
		Msgf("upstream refused %s in evm state poller %d times with no success, giving it up", method, g.refusals)
	return true
}

// answered ends g for good: the method answered.
func (e *EvmStatePoller) answered(g *giveUp) {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	g.refusals, g.succeeded, g.at = 0, true, time.Time{}
}

// polledBlock is a polled latest or finalized block, decoded once by intake
// check 0's parser: its number and timestamp (0 when it carries none or one
// that does not parse) for the counters, and its header past check 0, or
// why it failed it.
type polledBlock struct {
	number, timestamp int64
	header            SourceHeader
	malformed         error
}

// fetchBlock fetches the block at ref, a tag (latest, finalized) or a
// number; policies are the probe's upstream policies. A zero number: the
// answer was empty.
func (e *EvmStatePoller) fetchBlock(ctx context.Context, ref string, policies common.UpstreamPolicies) (polledBlock, error) {
	pr := common.NewNormalizedRequest([]byte(
		fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"eth_getBlockByNumber","params":["%s",false]}`, util.RandomID(), ref),
	))
	pr.SetAgentName(common.AgentNameStatePoller)
	pr.SetDirectives(&common.RequestDirectives{UpstreamPolicies: policies})
	resp, err := e.upstream.Forward(ctx, pr, true, false)
	if resp != nil {
		defer resp.Release()
	}
	if err != nil {
		return polledBlock{}, err
	}
	jrr, err := resp.JsonRpcResponse()
	if err != nil {
		return polledBlock{}, err
	}
	if jrr == nil || jrr.Error != nil {
		return polledBlock{}, jrr.Error
	}

	if jrr.ResultPresence("eth_getBlockByNumber", ctx) != common.ResultPresent {
		return polledBlock{}, nil
	}

	// resp is released on return.
	raw := bytes.Clone(jrr.GetResultBytes())
	h, ts, err := decodeChainHeader(raw)
	if err == nil {
		var ch *chainHeader
		if ch, err = checkChainHeader(raw, h, ts); err == nil {
			return polledBlock{number: int64(ch.number), timestamp: int64(ts), header: SourceHeader{ch}}, nil
		}
		// A header whose number parses still feeds the counters.
		if n, nerr := common.HexToInt64(h.Number); nerr == nil && n >= 0 {
			return polledBlock{number: n, timestamp: int64(ts), malformed: err}, nil
		}
	}
	return polledBlock{}, &common.BaseError{
		Code:    "ErrEvmStatePoller",
		Message: "cannot get block number from block data",
		Details: map[string]interface{}{
			"blockRef": ref,
			"result":   string(raw),
		},
	}
}

func (e *EvmStatePoller) fetchSyncingState(ctx context.Context) (bool, error) {
	pr := common.NewProbeRequest([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"eth_syncing","params":[]}`, util.RandomID())))

	resp, err := e.upstream.Forward(ctx, pr, true, false)
	if resp != nil {
		defer resp.Release()
	}
	if err != nil {
		return false, err
	}

	jrr, err := resp.JsonRpcResponse()
	if err != nil {
		return false, err
	}

	if jrr == nil || jrr.Error != nil {
		return false, jrr.Error
	}

	result := jrr.GetResultBytes()

	var syncing interface{}
	err = common.SonicCfg.Unmarshal(result, &syncing)
	if err != nil {
		return false, &common.BaseError{
			Code:    "ErrEvmStatePoller",
			Message: "cannot parse syncing state result (must be boolean or object)",
			Details: map[string]interface{}{
				"result": result,
			},
		}
	}

	if s, ok := syncing.(bool); ok {
		return s, nil
	}

	if objectSync, ok := syncing.(map[string]interface{}); ok {
		// For some chains (e.g. Arbitrum), the syncing state is returned as an object with a "msgCount" field
		// And any value for "msgCount" means the node is syncing.
		// Ref. https://docs.arbitrum.io/build-decentralized-apps/arbitrum-vs-ethereum/rpc-methods#eth_syncing
		//
		// For other EVM chains, returning an object containing "currentBlock" means the node is syncing.
		// Ref. https://ethereum.org/en/developers/docs/apis/json-rpc/#eth_syncing
		if objectSync["currentBlock"] != nil || objectSync["msgCount"] != nil {
			return true, nil
		}
		// Handle non-standard structure {Ok: bool}
		if okVal, exists := objectSync["Ok"]; exists {
			if b, ok := okVal.(bool); ok {
				// Interpret Ok=true as not syncing, Ok=false as syncing (best-effort).
				return !b, nil
			}
		}
		if okVal, exists := objectSync["ok"]; exists { // lowercase variant just in case
			if b, ok := okVal.(bool); ok {
				return !b, nil
			}
		}
	}

	return false, &common.BaseError{
		Code:    "ErrEvmStatePoller",
		Message: "cannot parse syncing state result (must be boolean or object)",
		Details: map[string]interface{}{
			"result": result,
		},
	}
}

// --- Probes & Earliest search helpers ---

// checkProbe determines whether data for a given block is available for the given probe type.
// Returns (available, unsupported, err).
func (e *EvmStatePoller) checkProbe(ctx context.Context, probe common.EvmAvailabilityProbeType, block int64) (bool, bool, error) {
	eff := probe
	if eff == "" {
		eff = common.EvmProbeBlockHeader
	}
	e.logger.Debug().
		Int64("block", block).
		Str("probe", string(eff)).
		Str("upstreamId", e.upstream.Config().Id).
		Msg("checking probe for block availability")
	var ok bool
	var unsupported bool
	var err error
	switch eff {
	case common.EvmProbeBlockHeader:
		ok, err = e.checkBlockHeaderProbe(ctx, block)
		unsupported = false
	case common.EvmProbeEventLogs:
		ok, unsupported, err = e.checkEventLogsProbe(ctx, block)
	case common.EvmProbeCallState:
		ok, unsupported, err = e.checkCallStateProbe(ctx, block)
	case common.EvmProbeTraceData:
		ok, unsupported, err = e.checkTraceDataProbe(ctx, block)
	default:
		e.logger.Warn().
			Str("probe", string(eff)).
			Str("upstreamId", e.upstream.Config().Id).
			Msg("unknown probe type; availability detection will be less accurate")
		return false, true, nil
	}
	if unsupported {
		e.logger.Debug().
			Int64("block", block).
			Str("probe", string(eff)).
			Str("upstreamId", e.upstream.Config().Id).
			Msg("probe unsupported by upstream")
	} else {
		e.logger.Debug().
			Int64("block", block).
			Str("probe", string(eff)).
			Bool("available", ok).
			Str("upstreamId", e.upstream.Config().Id).
			Msg("probe check completed")
	}
	return ok, unsupported, err
}

func (e *EvmStatePoller) checkBlockHeaderProbe(ctx context.Context, block int64) (bool, error) {
	if block < 0 {
		return false, nil
	}
	// Build request eth_getBlockByNumber with hex number
	hex := fmt.Sprintf("0x%x", uint64(block))
	pr := common.NewProbeRequest([]byte(
		fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"eth_getBlockByNumber","params":["%s",false]}`,
			util.RandomID(), hex,
		),
	))
	resp, err := e.upstream.Forward(ctx, pr, true, false)
	if resp != nil {
		defer resp.Release()
	}
	if err != nil {
		// Treat transport/server errors as not available for probe decisions
		return false, nil
	}
	jrr, err := resp.JsonRpcResponse()
	if err != nil || jrr == nil || jrr.Error != nil {
		return false, nil
	}
	if jrr.ResultPresence("eth_getBlockByNumber", ctx) != common.ResultPresent {
		return false, nil
	}
	return true, nil
}

// fetchBlockHashByNumber returns the block hash for the given block number.
// Returns (hash, ok, err) where ok=false means the block data is not available.
func (e *EvmStatePoller) fetchBlockHashByNumber(ctx context.Context, block int64) (string, bool, error) {
	if block < 0 {
		return "", false, nil
	}
	hex := fmt.Sprintf("0x%x", uint64(block))
	pr := common.NewProbeRequest([]byte(
		fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"eth_getBlockByNumber","params":["%s",false]}`,
			util.RandomID(), hex,
		),
	))
	resp, err := e.upstream.Forward(ctx, pr, true, false)
	if resp != nil {
		defer resp.Release()
	}
	if err != nil {
		// Treat transport/server errors as not available for probe decisions
		return "", false, nil
	}
	jrr, err := resp.JsonRpcResponse()
	if err != nil || jrr == nil || jrr.Error != nil {
		return "", false, nil
	}
	if jrr.ResultPresence("eth_getBlockByNumber", ctx) != common.ResultPresent {
		return "", false, nil
	}
	hash, err := jrr.PeekStringByPath(ctx, "hash")
	if err != nil || hash == "" {
		return "", false, nil
	}
	return hash, true, nil
}

// checkEventLogsProbe verifies whether the upstream can return at least one log for the given block.
// An empty logs array is NOT considered available.
func (e *EvmStatePoller) checkEventLogsProbe(ctx context.Context, block int64) (bool, bool, error) {
	if block < 0 {
		return false, false, nil
	}
	hash, ok, _ := e.fetchBlockHashByNumber(ctx, block)
	if !ok {
		return false, false, nil
	}
	pr := common.NewProbeRequest([]byte(
		fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"eth_getLogs","params":[{"blockHash":"%s"}]}`,
			util.RandomID(), hash,
		),
	))
	resp, err := e.upstream.Forward(ctx, pr, true, false)
	if resp != nil {
		defer resp.Release()
	}
	if err != nil {
		if common.HasErrorCode(err,
			common.ErrCodeUpstreamRequestSkipped,
			common.ErrCodeUpstreamMethodIgnored,
			common.ErrCodeEndpointUnsupported,
		) {
			return false, true, nil
		}
		// Treat other errors as not available
		return false, false, nil
	}
	jrr, err := resp.JsonRpcResponse()
	if err != nil || jrr == nil {
		return false, false, nil
	}
	if jrr.Error != nil {
		// Method not found -> unsupported; otherwise treat as not-available
		if jrr.Error.Code == -32601 {
			return false, true, nil
		}
		return false, false, nil
	}
	// Expect an array of logs; require at least one entry
	var logs []interface{}
	if er := common.SonicCfg.Unmarshal(jrr.GetResultBytes(), &logs); er == nil {
		if len(logs) >= 1 {
			return true, false, nil
		}
		return false, false, nil
	}
	return false, false, nil
}

// checkCallStateProbe verifies whether historical STATE is available at the
// given block.
//
// Strong form first: the execution-context canary (stateContext, the rule
// the state prober decides by — ArbSys arbBlockNumber() where ArbSys
// answers, which is Nitro, where block.number is the parent chain's height;
// Multicall3 getBlockNumber() elsewhere) is eth_call'ed pinned at the
// block, and availability means the node EXECUTED at exactly that height.
// A node serving stale state answers eth_getBalance with a well-formed 0x0,
// but it cannot answer the canary with the pinned height — the returned
// number comes from the execution context the node actually used.
//
// Where the canary yields no evidence — not deployed at that height ("0x"),
// erroring/reverting, or answering something unparseable — this DISCOVERS the
// gap and falls back to the balance heuristic, so chains and heights without
// the canary keep exactly the previous behavior.
func (e *EvmStatePoller) checkCallStateProbe(ctx context.Context, block int64) (bool, bool, error) {
	if block < 0 {
		return false, false, nil
	}
	res, err := e.stateCtx.call(ctx, fmt.Sprintf("0x%x", uint64(block)), func(ctx context.Context, c *integrity.StateContextProbe, blockParam string) (string, error) {
		pr := common.NewProbeRequest([]byte(
			fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"eth_call","params":[{"to":"%s","data":"%s"},"%s"]}`,
				util.RandomID(), c.To, c.Data, blockParam,
			),
		))
		resp, err := e.upstream.Forward(ctx, pr, true, false)
		if resp != nil {
			defer resp.Release()
		}
		if err != nil {
			return "", err
		}
		jrr, err := resp.JsonRpcResponse()
		if err != nil || jrr == nil {
			return "", fmt.Errorf("no json-rpc response: %w", err)
		}
		if jrr.Error != nil {
			return "", jrr.Error
		}
		return string(jrr.GetResultBytes()), nil
	})
	if err != nil {
		if common.HasErrorCode(err,
			common.ErrCodeUpstreamRequestSkipped,
			common.ErrCodeUpstreamMethodIgnored,
			common.ErrCodeEndpointUnsupported,
		) {
			return false, true, nil
		}
	} else if got, ok := parseHexQuantity(res); ok {
		return got == block, false, nil
	}
	return e.checkBalanceStateProbe(ctx, block)
}

// checkBalanceStateProbe is the weak fallback behind checkCallStateProbe:
// eth_getBalance(0x0, block) accepting any non-null result. It cannot tell
// state AT the block from state anywhere (a stale node happily answers 0x0),
// which is why it is only consulted where the execution canary yields no
// evidence.
func (e *EvmStatePoller) checkBalanceStateProbe(ctx context.Context, block int64) (bool, bool, error) {
	hex := fmt.Sprintf("0x%x", uint64(block))
	pr := common.NewProbeRequest([]byte(
		fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"eth_getBalance","params":["0x0000000000000000000000000000000000000000","%s"]}`,
			util.RandomID(), hex,
		),
	))
	resp, err := e.upstream.Forward(ctx, pr, true, false)
	if resp != nil {
		defer resp.Release()
	}
	if err != nil {
		if common.HasErrorCode(err,
			common.ErrCodeUpstreamRequestSkipped,
			common.ErrCodeUpstreamMethodIgnored,
			common.ErrCodeEndpointUnsupported,
		) {
			return false, true, nil
		}
		return false, false, nil
	}
	jrr, err := resp.JsonRpcResponse()
	if err != nil || jrr == nil {
		return false, false, nil
	}
	if jrr.Error != nil {
		return false, false, nil
	}
	// Consider available if result is present and not null
	res := jrr.GetResultBytes()
	if len(res) == 0 || string(res) == "null" {
		return false, false, nil
	}
	return true, false, nil
}

// checkTraceDataProbe verifies tracing availability by attempting multiple engine-specific methods.
// It tries in order: trace_block, debug_traceBlockByHash, trace_replayBlockTransactions.
// Availability is true if any method returns a non-empty result.
func (e *EvmStatePoller) checkTraceDataProbe(ctx context.Context, block int64) (bool, bool, error) {
	if block < 0 {
		return false, false, nil
	}
	hash, ok, _ := e.fetchBlockHashByNumber(ctx, block)
	if !ok {
		return false, false, nil
	}

	attempts := 0
	unsupported := 0

	tryCall := func(methodPayload string) (bool, bool) {
		attempts++
		cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()

		pr := common.NewProbeRequest([]byte(methodPayload))
		resp, err := e.upstream.Forward(cctx, pr, true, false)
		if resp != nil {
			defer resp.Release()
		}
		if err != nil {
			if common.HasErrorCode(err,
				common.ErrCodeUpstreamRequestSkipped,
				common.ErrCodeUpstreamMethodIgnored,
				common.ErrCodeEndpointUnsupported,
			) {
				unsupported++
			}
			return false, false
		}
		jrr, jerr := resp.JsonRpcResponse()
		if jerr != nil || jrr == nil {
			return false, false
		}
		if jrr.Error != nil {
			if jrr.Error.Code == -32601 {
				unsupported++
			}
			// Otherwise, treat as not available for this attempt
			return false, false
		}
		// All three trace probe methods (trace_block, debug_traceBlockByHash,
		// trace_replayBlockTransactions) return JSON arrays of trace records.
		// Require a non-empty JSON array so scalar placeholders ("0x", "0x0")
		// or empty arrays ("[]") never prematurely advance the trace floor.
		if !jrr.HasNonEmptyArrayResult() {
			return false, false
		}
		return true, false
	}

	// 1) trace_block(hash)
	if ok, _ := tryCall(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"trace_block","params":["%s"]}`,
		util.RandomID(), hash)); ok {
		return true, false, nil
	}

	// 2) debug_traceBlockByHash(hash, {})
	if ok, _ := tryCall(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"debug_traceBlockByHash","params":["%s",{}]}`,
		util.RandomID(), hash)); ok {
		return true, false, nil
	}

	// 3) trace_replayBlockTransactions(hash, ["trace"]) (Parity-style)
	if ok, _ := tryCall(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"trace_replayBlockTransactions","params":["%s",["trace"]]}`,
		util.RandomID(), hash)); ok {
		return true, false, nil
	}

	if attempts > 0 && unsupported == attempts {
		return false, true, nil
	}
	return false, false, nil
}

var (
	// errEarliestProbeUnsupported means the upstream does not implement the
	// probe at all. That is a missing capability, not a pruned history, so it
	// must not become a block number.
	errEarliestProbeUnsupported = errors.New("upstream does not support the availability probe")
	// errEarliestBlockUnavailable means no block in the searched range answered
	// the probe, so the search observed no earliest block.
	errEarliestBlockUnavailable = errors.New("no block in the searched range answered the availability probe")
)

// binarySearchEarliest finds the first available block for the given probe in [low, high].
//
// It returns an error, not a block number, when it learns nothing: the
// upstream does not support the probe, or no probed block answers. The caller
// then keeps the bound unknown and fails open. Returning the converged value
// instead would record the tip as the earliest retained block.
func (e *EvmStatePoller) binarySearchEarliest(ctx context.Context, probe common.EvmAvailabilityProbeType, low, high int64) (int64, error) {
	eff := probe
	if eff == "" {
		eff = common.EvmProbeBlockHeader
	}
	if high < 0 {
		return 0, nil
	}
	if low < 0 {
		low = 0
	}

	// probeAt folds checkProbe's answer into (available, error). An
	// unsupported probe does not depend on the height, so the first such
	// answer ends the search.
	probeAt := func(block int64) (bool, error) {
		ok, unsupported, err := e.checkProbe(ctx, eff, block)
		if err != nil {
			return false, err
		}
		if unsupported {
			return false, fmt.Errorf("%w: probe=%s upstream=%s", errEarliestProbeUnsupported, eff, e.upstream.Config().Id)
		}
		return ok, nil
	}

	// Fast-path: block 0, then block 1.
	for _, block := range []int64{0, 1} {
		ok, err := probeAt(block)
		if err != nil {
			return 0, err
		}
		if ok {
			return block, nil
		}
	}

	l, r := low, high
	// found is true once r sits on a block that answered. The loop only moves
	// r onto such a block, so found means the converged value is available.
	found := false
	for l < r {
		mid := l + (r-l)/2
		ok, err := probeAt(mid)
		if err != nil {
			return 0, err
		}
		// Probes treat a transport error as "not available". After the
		// deadline every probe fails that way, and the search would settle
		// on the tip.
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		e.logger.Debug().
			Int64("mid", mid).
			Int64("low", l).
			Int64("high", r).
			Bool("available", ok).
			Str("probe", string(eff)).
			Str("upstreamId", e.upstream.Config().Id).
			Msg("binary search iteration")
		if ok {
			r = mid
			found = true
		} else {
			l = mid + 1
		}
	}
	if !found {
		// The loop never probes the value it converges on. Probe it now: an
		// upstream that retains only the tip answers here, and an upstream
		// that answers nothing does not.
		ok, err := probeAt(l)
		if err != nil {
			return 0, err
		}
		if !ok {
			return 0, fmt.Errorf("%w: probe=%s upstream=%s range=[%d,%d]", errEarliestBlockUnavailable, eff, e.upstream.Config().Id, low, high)
		}
	}
	return l, nil
}
