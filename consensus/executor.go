package consensus

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"runtime/debug"
	"strconv"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/telemetry"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/time/rate"
)

var (
	errNoJsonRpcResponse = errors.New("no json-rpc response available on result")
	errNotConsensusValid = errors.New("error is not consensus-valid")
	errPanicInConsensus  = errors.New("panic in consensus execution")
)

type metricsLabels struct {
	method      string
	category    string
	networkId   string
	projectId   string
	userId      string
	agentName   string
	finalityStr string
	// finality is the enum form of `finalityStr` — needed for tracker
	// writes (RecordUpstreamMisbehavior) which now stratify per
	// (method, finality) when the engine has opted in via
	// EnableFinalityTracking. Kept alongside the string form to avoid
	// re-parsing on the hot path.
	finality common.DataFinalityState
}

// participantInfo represents a single upstream's participation details in consensus
type participantInfo struct {
	upstreamId          string
	upstream            common.Upstream
	responseType        ResponseType
	responseHash        string
	responseSize        int
	responseBody        []byte // Full response content for debugging disputes
	errorMessage        string
	agreesWithConsensus bool
}

// ResponseType classifies the type of response for clear decision making.
type ResponseType int

const (
	ResponseTypeNonEmpty ResponseType = iota
	ResponseTypeEmpty
	ResponseTypeConsensusError
	ResponseTypeInfrastructureError
)

func (rt ResponseType) String() string {
	switch rt {
	case ResponseTypeNonEmpty:
		return "non_empty"
	case ResponseTypeEmpty:
		return "empty"
	case ResponseTypeConsensusError:
		return "consensus_error"
	case ResponseTypeInfrastructureError:
		return "infrastructure_error"
	default:
		return "unknown"
	}
}

// executor orchestrates the consensus fan-out: spawns N participant
// goroutines per slot, collects responses, hands them to the analyzer,
// and resolves the winner.
type executor struct {
	*consensusPolicy
}

// inner is the per-slot worker signature passed in by the network
// executor (or directly by *Consensus.Run).
type inner = func(ctx context.Context, req *common.NormalizedRequest) (*common.NormalizedResponse, error)

// sitoutEntry identifies one punishment sit-out. The id lets a recovery clear
// only the sit-out its snapshot saw (a newer punishment has a new id), and the
// timer expiry CompareAndDeletes its own entry so a stale callback cannot tear
// down a reset or newer punishment.
type sitoutEntry struct {
	id    string
	timer *time.Timer
}

var sitoutCounter atomic.Uint64

func newSitoutId() string {
	return strconv.FormatUint(sitoutCounter.Add(1), 36)
}

// execResult holds the result from a single upstream execution with cached analysis.
type execResult struct {
	Result   *common.NormalizedResponse
	Err      error
	Upstream common.Upstream

	// Cached values to avoid re-computation
	CachedHash         string
	CachedResponseType ResponseType
	CachedResponseSize int
	classifiedConfig   *config
	// Index of the attempt that produced this result
	Index int
}

// consensusOutcome is the atomic handoff from the analyzer goroutine to the
// caller's select. All fields must be fully populated before the send so the
// caller always receives a consistent snapshot.
type consensusOutcome struct {
	winner         *slotResult
	analysis       *consensusAnalysis
	shortCircuited bool
}

// Run is the main entry point for the consensus executor.
// It delegates to executeConsensus which decouples caller-visible
// latency from analysis completion (see runAnalyzer).
func (e *executor) Run(
	ctx context.Context,
	originalReq *common.NormalizedRequest,
	in inner,
) (*common.NormalizedResponse, error) {
	startTime := time.Now()

	if originalReq == nil {
		e.logger.Error().Msg("Unexpected nil request in consensus policy")
		return in(ctx, originalReq)
	}

	// Tag-based participant quota (opt-in). Front-load enough tag-matching
	// upstreams so the first maxParticipants drawn by the slots below
	// include the configured minimum from each required group. Runs at the
	// very top of consensus, before any participant slot consumes an
	// upstream (req.UpstreamIdx is still 0), so the reorder takes effect.
	// Best-effort: shortfalls fall through to lowParticipantsBehavior /
	// agreementThreshold like organic low participation.
	promotedCount := 0
	if len(e.config.requiredParticipants) > 0 {
		var reordered []common.Upstream
		reordered, promotedCount = reorderForParticipantQuotaWithCount(originalReq.Upstreams(), e.config.requiredParticipants)
		if len(reordered) > 0 {
			originalReq.SetUpstreams(reordered)
		}
	}

	// Gate hedge empty-as-slot-vote on the selected policy's empty-waiver
	// opt-in AND a block the waiver can judge: one the request names, one a
	// hash lookup's answer names for a non-winner to confirm, or one the
	// method's blockEvidenceFields read. Keeping empty hedge winners for every
	// other request would change prior recovery behavior when the waiver can
	// never fire.
	if st := originalReq.ExecState(); st != nil {
		keep := false
		if anyEmptyOutsideRetentionOptIn(e.config.requiredParticipants) {
			keep = e.emptyWaiverHasBlock(ctx, originalReq, upstreamsHistoryEvidence(originalReq.Upstreams()))
		}
		st.SetKeepEmptyConsensusSlot(keep)
		st.SetMissingDataAbstainers(missingDataAbstainers(e.config.requiredParticipants, originalReq.Upstreams()))
	}

	labels := e.extractMetricsLabels(ctx, originalReq)
	ctx, consensusSpan := e.startConsensusSpan(ctx, labels)
	defer consensusSpan.End()

	lg := e.logger.With().
		Interface("id", originalReq.ID()).
		Str("component", "consensus").
		Str("networkId", labels.networkId).
		Logger()

	out := e.executeConsensus(
		ctx,
		&lg,
		originalReq,
		labels,
		in,
		startTime,
		consensusSpan,
		promotedCount,
	)
	if out == nil {
		return nil, nil
	}
	return out.Result, out.Error
}

// executeConsensus decouples two distinct concerns:
//
//  1. Caller-visible latency: the caller must return promptly when its context
//     is cancelled (HTTP disconnect, upstream deadline, shutdown).
//  2. Analysis completeness: misbehavior tracking and metrics must see every
//     participant's response, even ones that arrive after the caller gave up.
//
// The analyzer goroutine owns (2); the caller's select owns (1). They
// communicate through a single-buffered outcomeCh so neither side blocks the
// other. Analyzer lifetime is bounded by the slowest participant's lifetime,
// which is already bounded by failsafe policy timeouts and HTTP client
// timeouts — no new magic-number budget is required.
func (e *executor) executeConsensus(
	ctx context.Context,
	lg *zerolog.Logger,
	originalReq *common.NormalizedRequest,
	labels metricsLabels,
	in inner,
	startTime time.Time,
	consensusSpan trace.Span,
	promotedCount int,
) *slotResult {
	ctx, collectionSpan := common.StartDetailSpan(ctx, "Consensus.CollectResponses")
	// NOTE: collectionSpan.End() is owned by runAnalyzer (in its deferred
	// cleanup), not this function. The analyzer outlives executeConsensus on
	// the caller-cancel path, and ending the span here would drop late
	// attributes (short_circuited, responses.collected).

	// For fire-and-forget mode, detach from parent context cancellation so background
	// requests continue even after the HTTP response is sent. This is critical for
	// transaction broadcasting where we want all nodes to receive the transaction.
	// For normal mode, inherit parent cancellation for proper resource cleanup.
	var baseCtx context.Context
	if e.config.fireAndForget {
		baseCtx = context.WithoutCancel(ctx)
	} else {
		baseCtx = ctx
	}

	cancellableCtx, cancelFunc := context.WithCancel(baseCtx)
	var cancelOnce sync.Once
	cancelRemaining := func() {
		cancelOnce.Do(cancelFunc)
	}

	// Cancel remaining requests on exit, unless fire-and-forget mode is enabled.
	// In fire-and-forget mode we want background requests to complete naturally.
	// sync.Once ensures cancel is called at most once even if called explicitly earlier.
	defer func() {
		if !e.config.fireAndForget {
			cancelRemaining()
		}
	}()

	// Spawn only as many participants as configured by policy. In lazyParticipants
	// mode, launch the minimum initial wave that can reach an unassailable quorum
	// and hold reserve tiebreaker slots until a failure, empty result, dispute, or
	// tiebreakerDelay requires them.
	maxToSpawn := e.maxParticipants
	if maxToSpawn <= 0 {
		maxToSpawn = 1
	}
	method, _ := originalReq.Method()
	initialWave := e.computeInitialParticipants(maxToSpawn, method, promotedCount)
	lazyMode := initialWave < maxToSpawn

	responseChan := make(chan *execResult, maxToSpawn)
	pace := newRoundPace(maxToSpawn)
	// Per-slot cancellable child contexts let us cancel losers explicitly.
	// Each slot inherits the shared cancellableCtx (which is cancelled
	// when the analyzer signals a winner / fire-and-forget exits / etc.)
	// AND has the request bound for downstream helpers that read
	// common.RequestContextKey.
	attemptCancels := make([]context.CancelFunc, maxToSpawn)
	spawnSlot := func(idx int) {
		// Record on the request's ExecState how many participants actually ran
		// (read by X-ERPC-Consensus-Slots and diagnostic surfaces).
		if st := originalReq.ExecState(); st != nil {
			st.ConsensusSlots.Add(1)
		}
		slotCtx := context.WithValue(cancellableCtx, common.RequestContextKey, originalReq)
		// Mark the slot so upstream attempts made under it are attributed to
		// consensus fan-out (Reason = consensus_slot) in the attempt log,
		// the X-ERPC-Upstreams trace, and erpc_upstream_selection_total.
		slotCtx = common.WithConsensusSlot(slotCtx)
		slotCtx = common.WithSlotPace(slotCtx, pace.slots[idx])
		slotCtx, attemptCancels[idx] = context.WithCancel(slotCtx)
		go e.executeParticipant(slotCtx, lg, labels, in, originalReq, idx, responseChan, pace)
	}
	for i := 0; i < initialWave; i++ {
		spawnSlot(i)
	}

	// outcomeCh is buffered so the analyzer can signal the caller and
	// continue to tracking/release without blocking on the caller still being
	// there. If the caller abandons on ctx.Done() before receiving, a drain
	// goroutine takes the buffered value and releases the winner.
	outcomeCh := make(chan consensusOutcome, 1)
	// analyzerDone closes when the analyzer has finished every read of the
	// winner (tracking, misbehavior export, releaseNonWinningResponses). The
	// abandon-path drain goroutine waits on this before releasing the winner
	// to avoid racing trackAndPunishMisbehavingUpstreams on winner.Result.
	analyzerDone := make(chan struct{})
	// Count before the goroutine starts. Counting inside runAnalyzer lets
	// CloseAll observe zero, close exporters, then the analyzer exports into
	// a closed file.
	inflightAnalyzers.add()
	go e.runAnalyzer(
		ctx, cancellableCtx, lg, originalReq, labels,
		responseChan, attemptCancels, initialWave, maxToSpawn, lazyMode,
		spawnSlot, cancelRemaining,
		outcomeCh, analyzerDone, collectionSpan, pace,
	)

	// Caller's select: prefer winner when available; bail on ctx cancel.
	select {
	case outcome := <-outcomeCh:
		e.recordMetricsAndTracing(originalReq, startTime, outcome.winner, outcome.analysis, labels, consensusSpan)
		return outcome.winner
	case <-ctx.Done():
		// Close the race where outcomeCh was sent to but Go's select picked
		// ctx.Done() first (both cases ready → random choice). Non-blocking
		// try-receive: if the analyzer already has a winner, take it.
		select {
		case outcome := <-outcomeCh:
			e.recordMetricsAndTracing(originalReq, startTime, outcome.winner, outcome.analysis, labels, consensusSpan)
			return outcome.winner
		default:
			// Caller abandoned before the analyzer published an outcome.
			// The analyzer is still going to publish exactly one outcome to
			// the (buffered) outcomeCh and then finish its own cleanup.
			// Since we will NOT return the winner up the stack, nobody else
			// will call winner.Result.Release() — the winner is explicitly
			// skipped by releaseNonWinningResponses. Leaking the winner
			// means leaking the response body/JSON-RPC buffer. Spawn a
			// drain goroutine that waits for the analyzer to finish reading
			// the winner (analyzerDone), then releases it.
			go e.drainAbandonedOutcome(outcomeCh, analyzerDone)
			return e.handleCallerAbandoned(lg, originalReq, labels, startTime, consensusSpan, ctx.Err())
		}
	}
}

// drainAbandonedOutcome releases the winner response when the caller has
// abandoned consensus before receiving. It waits for analyzerDone to be
// closed so analyzer-side reads of winner.Result (misbehavior tracking,
// buildMisbehaviorRecord, releaseNonWinningResponses skip-check) have
// completed before we free the underlying buffers.
func (e *executor) drainAbandonedOutcome(
	outcomeCh <-chan consensusOutcome,
	analyzerDone <-chan struct{},
) {
	outcome := <-outcomeCh
	<-analyzerDone
	if outcome.winner == nil {
		return
	}
	wr, ok := any(outcome.winner.Result).(*common.NormalizedResponse)
	if !ok || wr == nil {
		return
	}
	wr.Release()
}

// handleCallerAbandoned records caller-abandon metrics and returns an error
// result to the caller. The analyzer goroutine continues in the background
// and will emit MetricConsensusResponsesCollected / MetricConsensusShortCircuit
// plus run trackAndPunishMisbehavingUpstreams when all participants finish.
func (e *executor) handleCallerAbandoned(
	lg *zerolog.Logger,
	_ *common.NormalizedRequest,
	labels metricsLabels,
	startTime time.Time,
	consensusSpan trace.Span,
	cancelErr error,
) *slotResult {
	telemetry.MetricConsensusCancellations.
		WithLabelValues(labels.projectId, labels.networkId, labels.category, "caller_abandoned", labels.finalityStr, labels.userId, labels.agentName).
		Inc()
	telemetry.MetricConsensusTotal.
		WithLabelValues(labels.projectId, labels.networkId, labels.category, "caller_abandoned", labels.finalityStr, labels.userId, labels.agentName).
		Inc()
	telemetry.MetricConsensusDuration.
		WithLabelValues(labels.projectId, labels.networkId, labels.category, "caller_abandoned", labels.finalityStr, labels.userId, labels.agentName).
		Observe(time.Since(startTime).Seconds())
	common.SetTraceSpanError(consensusSpan, cancelErr)
	consensusSpan.SetAttributes(attribute.String("consensus.outcome", "caller_abandoned"))
	lg.Warn().Err(cancelErr).Msg("consensus caller abandoned; analysis continues in background")
	return &slotResult{Error: cancelErr}
}

// runAnalyzer owns all consensus work downstream of participant dispatch:
// collection, analysis, winner determination, misbehavior tracking, and
// response memory release. It always runs to completion regardless of caller
// context state.
//
// Its lifetime is bounded by the slowest participant's lifetime, which is
// itself bounded by the failsafe timeout policy and the HTTP client timeout
// (see clients/http_json_rpc_client.go). No new budget is introduced.
//
// INVARIANT: exactly one consensusOutcome is sent to outcomeCh before this
// function returns, so the caller's select never deadlocks. The deferred
// panic handler preserves this invariant.
func (e *executor) runAnalyzer(
	ctx context.Context,
	roundCtx context.Context,
	lg *zerolog.Logger,
	originalReq *common.NormalizedRequest,
	labels metricsLabels,
	responseChan <-chan *execResult,
	attemptCancels []context.CancelFunc,
	initialSpawned int,
	maxToSpawn int,
	lazyMode bool,
	spawnSlot func(idx int),
	cancelRemaining func(),
	outcomeCh chan<- consensusOutcome,
	analyzerDone chan<- struct{},
	collectionSpan trace.Span,
	pace *roundPace,
) {
	defer inflightAnalyzers.done()

	outcomeSent := false
	sendOutcomeOnce := func(o consensusOutcome) {
		if outcomeSent {
			return
		}
		outcomeCh <- o // non-blocking: outcomeCh is buffered size 1
		outcomeSent = true
	}

	// analyzerDone is closed LAST (defers run LIFO). This signals to the
	// abandon-path drain goroutine that all analyzer-side reads of
	// winner.Result have completed and releasing it is now safe.
	defer close(analyzerDone)

	defer func() {
		// Recover from any panic before ending the span so a panic in
		// analysis doesn't leak the span and — critically — doesn't
		// deadlock the caller waiting on outcomeCh.
		if r := recover(); r != nil {
			lg.Error().
				Interface("panic", r).
				Str("stack", string(debug.Stack())).
				Msg("panic in consensus analyzer")
			telemetry.MetricConsensusPanics.
				WithLabelValues(labels.projectId, labels.networkId, labels.category, labels.finalityStr, labels.userId, labels.agentName).
				Inc()
			sendOutcomeOnce(consensusOutcome{
				winner: &slotResult{Error: errPanicInConsensus},
			})
		}
		collectionSpan.End()
	}()

	responses := make([]*execResult, 0, maxToSpawn)
	var winner *slotResult
	var analysis *consensusAnalysis
	// analysisResponses is how many responses the last analysis covered; the
	// post-loop recompute skips a rebuild when the bag did not grow.
	analysisResponses := -1
	var shortCircuitReason string
	shortCircuited := false
	waitCapped := false

	// Resolve the wait caps once per round. AdaptiveDuration.ResolveForRequest
	// looks up per-method latency quantiles via the request's network;
	// returns 0 when the spec is zero/nil or no data is available — the
	// arm-timer logic treats 0 as "no cap".
	maxWaitOnResult := e.config.maxWaitOnResult.ResolveForRequest(originalReq)
	maxWaitOnEmpty := e.config.maxWaitOnEmpty.ResolveForRequest(originalReq)
	tiebreakerDelay := e.config.tiebreakerDelay.ResolveForRequest(originalReq)
	spawned := initialSpawned

	var waitDeadline time.Time
	var waitCapBudget time.Duration
	var waitTimer *time.Timer
	var tiebreakerDeadline time.Time
	var tiebreakerTimer *time.Timer
	stopTiebreakerTimer := func() {
		if tiebreakerTimer != nil {
			if !tiebreakerTimer.Stop() {
				select {
				case <-tiebreakerTimer.C:
				default:
				}
			}
			tiebreakerTimer = nil
		}
		tiebreakerDeadline = time.Time{}
	}
	armTiebreaker := func(d time.Time) {
		if !lazyMode || spawned >= maxToSpawn || d.IsZero() {
			return
		}
		if !tiebreakerDeadline.IsZero() && !d.Before(tiebreakerDeadline) {
			return
		}
		tiebreakerDeadline = d
		remaining := time.Until(tiebreakerDeadline)
		if remaining < 0 {
			remaining = 0
		}
		if tiebreakerTimer == nil {
			tiebreakerTimer = time.NewTimer(remaining)
		} else {
			if !tiebreakerTimer.Stop() {
				select {
				case <-tiebreakerTimer.C:
				default:
				}
			}
			tiebreakerTimer.Reset(remaining)
		}
	}
	tiebreakerTimerC := func() <-chan time.Time {
		if tiebreakerTimer == nil {
			return nil
		}
		return tiebreakerTimer.C
	}
	// extendWaitCapForReserve preserves the full vote budget of whichever wait
	// cap armed waitDeadline when a lazy reserve slot launches, so an agreeing
	// reserve with normal latency (< active cap) does not miss the cap and turn
	// an eager quorum into low-participants, while never switching to a longer
	// secondary cap (e.g. extending a 40ms maxWaitOnEmpty cap to 200ms maxWaitOnResult).
	extendWaitCapForReserve := func() {
		if waitDeadline.IsZero() || waitCapBudget <= 0 {
			return
		}
		extended := time.Now().Add(waitCapBudget)
		if !extended.After(waitDeadline) {
			return
		}
		waitDeadline = extended
		remaining := time.Until(waitDeadline)
		if remaining < 0 {
			remaining = 0
		}
		if waitTimer == nil {
			waitTimer = time.NewTimer(remaining)
		} else {
			if !waitTimer.Stop() {
				select {
				case <-waitTimer.C:
				default:
				}
			}
			waitTimer.Reset(remaining)
		}
	}
	spawnReserve := func() bool {
		if spawned >= maxToSpawn || roundCtx.Err() != nil {
			return false
		}
		spawnSlot(spawned)
		spawned++
		extendWaitCapForReserve()
		if spawned >= maxToSpawn {
			stopTiebreakerTimer()
		}
		return true
	}
	if lazyMode && spawned < maxToSpawn && tiebreakerDelay > 0 {
		armTiebreaker(time.Now().Add(tiebreakerDelay))
	}

	// waitDeadline tracks the earliest of:
	//   - first-response-ever  + maxWaitOnEmpty   (only set when > 0)
	//   - first-non-empty-resp + maxWaitOnResult  (only set when > 0)
	// A zero value means "no cap, wait for every participant".
	defer func() {
		if waitTimer != nil {
			waitTimer.Stop()
		}
		stopTiebreakerTimer()
	}()
	armTimer := func(d time.Time, budget time.Duration) {
		if d.IsZero() {
			return
		}
		if !waitDeadline.IsZero() && !d.Before(waitDeadline) {
			return
		}
		waitDeadline = d
		waitCapBudget = budget
		remaining := time.Until(waitDeadline)
		if remaining < 0 {
			remaining = 0
		}
		if waitTimer == nil {
			waitTimer = time.NewTimer(remaining)
		} else {
			if !waitTimer.Stop() {
				select {
				case <-waitTimer.C:
				default:
				}
			}
			waitTimer.Reset(remaining)
		}
	}
	timerC := func() <-chan time.Time {
		if waitTimer == nil {
			return nil
		}
		return waitTimer.C
	}
	considerWaitCap := func(resp *execResult) {
		if maxWaitOnEmpty <= 0 && maxWaitOnResult <= 0 {
			return
		}
		// Tx broadcasts short-circuit immediately on the first valid tx
		// hash/signature (sendrawtx_first_success). Transient infrastructure
		// failures (429/503/500/timeouts/-32005/unsupported/missing-data) and
		// malformed acks carry no signal about tx validity and must never arm
		// maxWaitOnEmpty to cut off slower broadcasters. Genuine deterministic
		// client/nonce/execution rejections still arm maxWaitOnEmpty so invalid
		// transactions stay latency-bounded across wide fan-out sets while
		// giving peers until the cap to accept on mempool/nonce/blockhash skew.
		if isTxBroadcastMethod(labels.method) {
			if resp == nil || resp.Err == nil {
				return
			}
			isTxRejection := common.HasErrorCode(
				resp.Err,
				common.ErrCodeEndpointClientSideException,
				common.ErrCodeEndpointNonceException,
			) || isConsensusValidError(resp.Err)
			if !isTxRejection {
				return
			}
		}
		// Results that never reached an upstream (config-static skips like
		// ignored methods or shadow upstreams, and empty-cursor outcomes —
		// see isNoAttemptResult) are produced locally in microseconds and
		// carry no signal about how long the round's real participants
		// need. Arming the caps off them would start the countdown before
		// any live attempt exists: under fan-out configs where some
		// upstreams statically skip the method, the round would resolve
		// with only non-votable infrastructure errors while the real
		// participants are still in flight. The collection loop still
		// counts these results toward maxToSpawn, so rounds where every
		// participant skips terminate immediately without any cap.
		// Local pre-execution refusals (-38026 ClientLimitExceededError) also
		// return in milliseconds before executing EVM gas and carry no signal
		// about how long a higher-cap participant needs to run the simulation;
		// arming maxWaitOnEmpty off them would cancel a capable node mid-run.
		if isNoAttemptResult(resp) || (resp != nil && isClientLimitExceededError(resp.Err)) {
			return
		}
		// The caps mean "a usable answer is in hand; stragglers get this
		// much longer". With minAgreement quotas, a response set that
		// cannot yet satisfy the winner-composition quota is NOT a usable
		// answer — arming the countdown off it would resolve the round
		// before the required tagged upstream responds, converting every
		// such round into a retryable composition dispute. Hold arming
		// until the collected responses cover every quota tag with
		// DISTINCT upstreams (resultsSatisfyAgreementQuotas dedupes by ID
		// — the raw slice may hold the same upstream twice via hedge).
		// Slot timeouts and the overall request timeout still bound the
		// round. Deliberate ceiling: an errored or dissenting tagged
		// response counts as coverage. When several tagged upstreams are
		// in the round, an early tagged error/dissent can arm the cap and
		// time out a slower tagged sibling that would have completed the
		// quota — the failure is a retryable composition dispute, and the
		// alternative (hold caps until a tagged vote joins the WINNER)
		// would disable the caps on every genuine-disagreement round.
		if anyAgreementQuota(e.config.requiredParticipants) &&
			!resultsSatisfyAgreementQuotas(responses, e.config.requiredParticipants) {
			return
		}
		now := time.Now()
		// First response from an actual upstream attempt arms maxWaitOnEmpty.
		if maxWaitOnEmpty > 0 && waitDeadline.IsZero() {
			armTimer(now.Add(maxWaitOnEmpty), maxWaitOnEmpty)
		}
		// A non-empty result arms (or tightens) maxWaitOnResult.
		if maxWaitOnResult > 0 && resp != nil && resp.Err == nil && resp.Result != nil {
			isNonEmpty := resp.CachedResponseType == ResponseTypeNonEmpty
			if resp.classifiedConfig != e.config {
				isNonEmpty = resultResponseType(ctx, resp.Result) == ResponseTypeNonEmpty
			}
			if isNonEmpty {
				armTimer(now.Add(maxWaitOnResult), maxWaitOnResult)
			}
		}
	}

	cancelAttempts := func() {
		cancelRemaining()
		for ai := range attemptCancels {
			if attemptCancels[ai] != nil {
				attemptCancels[ai]()
			}
		}
	}
	// idleCapped marks a round the wait cap ended before it fired: every
	// slot still out was idle past the cap, so none could answer in time.
	idleCapped := false
	// capFired marks an expired wait cap. The loop then takes the replies
	// already delivered and stops once none is left: select picks at random
	// among ready cases, so the timer can beat a reply that arrived while
	// the loop analysed an earlier one.
	capFired := false
	endIfIdle := func(received int) bool {
		if shortCircuited || capFired || !pace.idleThrough(waitDeadline, received, spawned) {
			return false
		}
		// If every currently-spawned slot still out is sleeping past waitDeadline
		// and reserve tiebreaker slots exist, wake a reserve slot instead of
		// ending the round prematurely.
		if lazyMode && spawned < maxToSpawn {
			if spawnReserve() {
				if spawned < maxToSpawn {
					if tiebreakerDelay > 0 {
						armTiebreaker(time.Now().Add(tiebreakerDelay))
					}
					if !waitDeadline.IsZero() {
						armTiebreaker(time.Now().Add(time.Until(waitDeadline) / 2))
					}
				}
				return false
			}
		}
		waitCapped = true
		idleCapped = true
		pace.done.Store(true)
		if !e.config.fireAndForget {
			cancelAttempts()
		}
		return true
	}

	syncTiebreakerWithWaitDeadline := func() {
		if !lazyMode || spawned >= maxToSpawn || waitDeadline.IsZero() {
			return
		}
		rem := time.Until(waitDeadline)
		if rem <= 0 {
			return
		}
		armTiebreaker(time.Now().Add(rem / 2))
	}

	// Collect responses. Every spawned participant is guaranteed to write exactly
	// once to responseChan (see executeParticipant: all exit paths + panic
	// recovery write; channel is buffered to maxToSpawn so writes never block).
	for received := 0; received < spawned; {
		var resp *execResult
		if capFired {
			select {
			case resp = <-responseChan:
				received++
			default:
				waitCapped = true
				pace.done.Store(true)
				if !e.config.fireAndForget {
					cancelAttempts()
				}
			}
		} else {
			select {
			case resp = <-responseChan:
				received++
			case <-timerC():
				capFired = true
				stopTiebreakerTimer()
			case <-tiebreakerTimerC():
				tiebreakerTimer = nil
				tiebreakerDeadline = time.Time{}
				if !shortCircuited && spawned < maxToSpawn {
					if spawnReserve() && spawned < maxToSpawn {
						if tiebreakerDelay > 0 {
							armTiebreaker(time.Now().Add(tiebreakerDelay))
						}
						syncTiebreakerWithWaitDeadline()
					}
				}
			case <-pace.wake:
				endIfIdle(received)
			}
		}
		if waitCapped {
			break
		}
		if resp == nil {
			continue
		}

		if shortCircuited {
			// Analysis is frozen at the short-circuit moment. Any response
			// that arrives after is NOT in analysis.groups, so
			// releaseNonWinningResponses won't cover it. Release it here.
			if resp.Result != nil {
				resp.Result.Release()
			}
			continue
		}

		responses = append(responses, resp)
		considerWaitCap(resp)

		// Track how many responses the last analysis covered so the post-loop
		// recompute can skip rebuilding when the bag did not grow (review
		// finding — re-running determineWinner double-counts waiver metrics).
		analysis = newConsensusAnalysis(e.logger, ctx, e.config, responses)
		analysisResponses = len(responses)
		winner = e.determineWinner(ctx, lg, analysis)
		if reason, ok := e.shouldShortCircuit(winner, analysis); ok &&
			(!lazyMode ||
				(reason != "unassailable_lead" && reason != "consensus_error_threshold") ||
				(reason == "unassailable_lead" && spawned >= maxToSpawn) ||
				hasStrictLeadOverRemaining(analysis, maxToSpawn)) {
			shortCircuited = true
			shortCircuitReason = reason
			pace.done.Store(true)
			stopTiebreakerTimer()

			markWinningParticipants(originalReq, winner, analysis)
			// Release caller immediately. The winner won't change even if
			// more responses arrive.
			sendOutcomeOnce(consensusOutcome{winner: winner, analysis: analysis, shortCircuited: true})

			if e.config.fireAndForget {
				lg.Debug().
					Str("reason", reason).
					Int("remaining", spawned-received).
					Msg("fire-and-forget mode: remaining requests complete in background")
			} else {
				cancelAttempts()
			}
		} else if lazyMode && !capFired && spawned < maxToSpawn {
			target := e.neededParticipants(analysis, received, spawned, maxToSpawn)
			for spawned < target {
				if !spawnReserve() {
					break
				}
			}
			if spawned < maxToSpawn {
				syncTiebreakerWithWaitDeadline()
			}
		}
		// A slot may have gone idle before this response armed the cap.
		if endIfIdle(received) {
			break
		}
	}
	if waitTimer != nil {
		waitTimer.Stop()
	}
	stopTiebreakerTimer()

	// All participants accounted for, or wait-cap returned early with a
	// partial bag. If no short-circuit already released the caller,
	// compute/recompute the final winner now.
	//
	// Waivers stay fail-closed on wait-cap: cancelling remaining contexts
	// is not a round-completion barrier (a result may already be buffered,
	// or the upstream call may ignore cancel — wait-cap tests intentionally
	// use such calls). Sealing a partial bag could waive MissingData /
	// empty-outside-retention while an omitted tagged response still holds
	// non-empty data. Only a fully collected bag (every slot wrote) makes
	// hasRemaining false without an explicit seal.
	if !shortCircuited {
		// Rebuild only when the bag grew since the last in-loop analysis; a
		// fully-collected final response already produced the final winner,
		// and re-running determineWinner would fire waiver metrics twice.
		if analysis == nil || analysisResponses != len(responses) {
			analysis = newConsensusAnalysis(e.logger, ctx, e.config, responses)
			winner = e.determineWinner(ctx, lg, analysis)
		}
		markWinningParticipants(originalReq, winner, analysis)
	}
	sendOutcomeOnce(consensusOutcome{winner: winner, analysis: analysis, shortCircuited: shortCircuited})

	// Emit collection-phase attributes and metrics. These run after the
	// outcome has been sent, so they don't block the caller.
	collectionSpan.SetAttributes(
		attribute.Bool("short_circuited", shortCircuited),
		attribute.Bool("wait_capped", waitCapped),
		attribute.Bool("idle_capped", idleCapped),
		attribute.Bool("lazy_participants", lazyMode),
		attribute.Int("participants.spawned", spawned),
		attribute.Int("responses.collected", len(responses)),
	)

	vendorNames := []string{}
	for _, response := range responses {
		if response != nil && response.Upstream != nil {
			vendorNames = append(vendorNames, response.Upstream.VendorName())
		}
	}
	sort.Strings(vendorNames)

	telemetry.MetricConsensusResponsesCollected.
		WithLabelValues(
			labels.projectId,
			labels.networkId,
			labels.category,
			strings.Join(vendorNames, ","),
			strconv.FormatBool(shortCircuited),
			labels.finalityStr,
			labels.userId,
			labels.agentName,
		).
		Observe(float64(len(responses)))
	if shortCircuited {
		reason := shortCircuitReason
		if reason == "" {
			reason = "unknown"
		}
		telemetry.MetricConsensusShortCircuit.
			WithLabelValues(labels.projectId, labels.networkId, labels.category, reason, labels.finalityStr, labels.userId, labels.agentName).
			Inc()
	}
	if waitCapped {
		// Trigger label distinguishes why the round stopped waiting:
		// maxWaitOnResult (at least one non-empty in the bag), maxWaitOnEmpty
		// (only empty/error responses so far), or idle (every slot still out
		// was idle past the cap, so the round ended before the cap fired).
		trigger := "empty"
		for _, r := range responses {
			if r != nil && r.Err == nil && r.Result != nil && resultResponseType(ctx, r.Result) == ResponseTypeNonEmpty {
				trigger = "result"
				break
			}
		}
		if idleCapped {
			trigger = "idle"
		}
		telemetry.MetricConsensusWaitCapped.
			WithLabelValues(labels.projectId, labels.networkId, labels.category, trigger, labels.finalityStr, labels.userId, labels.agentName).
			Inc()
	}

	// Track misbehavior with the final winner + analysis. Previously this
	// ran synchronously in Apply(). Moving it here guarantees it sees every
	// response, even ones that arrived after the caller abandoned.
	e.trackAndPunishMisbehavingUpstreams(lg, originalReq, labels, winner, analysis)

	// Release non-winning response objects. Previously inlined in Apply().
	e.releaseNonWinningResponses(responses, winner)
}

// releaseNonWinningResponses releases the Result pointers on every non-winning
// execResult collected this round. It iterates the raw responses slice (not
// analysis.groups) so responses dropped by upstream-deduplication are released
// too — they never appear in any group.
func (e *executor) releaseNonWinningResponses(
	responses []*execResult,
	winner *slotResult,
) {
	var winnerResp *common.NormalizedResponse
	if winner != nil {
		if wr, ok := any(winner.Result).(*common.NormalizedResponse); ok {
			winnerResp = wr
		}
	}
	for _, result := range responses {
		if result != nil && result.Result != nil && result.Result != winnerResp {
			result.Result.Release()
		}
	}
}

// isNoAttemptResult reports whether a participant's result was produced
// without any network call to an upstream: config-static skips (method
// ignored/not allowed, shadow upstreams, syncing nodes, use-upstream
// directive mismatch) and empty-cursor outcomes (no upstreams left to
// select, exhausted lists where every recorded error is itself a skip).
// Such results are decided locally in microseconds, so they say nothing
// about how long the round's real participants need — the wait caps must
// not be armed off them. Genuine attempt failures (timeouts, 5xx,
// connection resets) are NOT no-attempt: they prove the round is live and
// should keep arming the caps.
func isNoAttemptResult(r *execResult) bool {
	if r == nil {
		return true
	}
	if r.Err == nil {
		return false
	}
	return isNoAttemptError(r.Err)
}

func isNoAttemptError(err error) bool {
	se, ok := err.(common.StandardError)
	if !ok {
		return false
	}
	base := se.Base()
	if base == nil {
		return false
	}
	switch base.Code {
	case common.ErrCodeUpstreamRequestSkipped,
		common.ErrCodeUpstreamMethodIgnored,
		common.ErrCodeUpstreamShadowing,
		common.ErrCodeUpstreamSyncing,
		common.ErrCodeUpstreamNotAllowed,
		common.ErrCodeNoUpstreamsLeftToSelect:
		return true
	case common.ErrCodeUpstreamsExhausted:
		// Wrapper: the verdict follows the recorded child errors. No
		// children at all means no upstream was ever tried.
		cause := se.GetCause()
		if cause == nil {
			return true
		}
		return isNoAttemptCause(cause)
	case common.ErrCodeFailsafeRetryExceeded:
		// Wrapper: retry-exceeded always carries the last attempt's error;
		// the verdict follows it.
		cause := se.GetCause()
		if cause == nil {
			return false
		}
		return isNoAttemptCause(cause)
	}
	return false
}

// isNoAttemptCause unwraps a wrapper's cause, which may be an errors.Join
// multi-error (e.g. ErrUpstreamsExhausted joining ErrorsByUpstream): ALL
// children must be no-attempt for the wrapper to count as no-attempt — a
// single real attempt failure means the round is live.
func isNoAttemptCause(cause error) bool {
	if multi, ok := cause.(interface{ Unwrap() []error }); ok {
		children := multi.Unwrap()
		if len(children) == 0 {
			return true
		}
		for _, child := range children {
			if !isNoAttemptError(child) {
				return false
			}
		}
		return true
	}
	return isNoAttemptError(cause)
}

// roundPace tracks the slots of one consensus round still out, so the round
// stops waiting once none of them can answer before its wait cap.
type roundPace struct {
	slots []*common.SlotPace
	// delivered[i] is set before slot i writes its result to the round.
	delivered []atomic.Bool
	// wake signals that some slot went idle.
	wake chan struct{}
	// done is set once the analyzer short-circuits or wait-caps so late
	// participants skip eager hashing on responses that will be discarded.
	done atomic.Bool
}

func newRoundPace(n int) *roundPace {
	p := &roundPace{
		slots:     make([]*common.SlotPace, n),
		delivered: make([]atomic.Bool, n),
		wake:      make(chan struct{}, 1),
	}
	for i := range p.slots {
		p.slots[i] = common.NewSlotPace(p.wake)
	}
	return p
}

// idleThrough reports whether no slot still out can answer before deadline:
// at least one slot is out, every slot that delivered was received, and every
// other slot is idle until deadline or later. Ending the round then returns
// what the wait cap returns at deadline, only sooner. If the request timeout
// falls before deadline, the cap never fires: the round returns what it holds
// instead of a timeout error, since no slot could answer before either. A zero
// deadline means no cap is armed: the round waits for every slot.
func (p *roundPace) idleThrough(deadline time.Time, received int, spawned int) bool {
	if deadline.IsZero() {
		return false
	}
	if spawned > len(p.slots) {
		spawned = len(p.slots)
	}
	delivered := 0
	for i := 0; i < spawned; i++ {
		if p.delivered[i].Load() {
			delivered++
			continue
		}
		if !p.slots[i].IdleThrough(deadline) {
			return false
		}
	}
	return delivered == received && delivered < spawned
}

// hasStrictLeadOverRemaining reports whether the leading non-empty valid group
// holds a STRICT lead over every other valid group plus all remaining
// uncollected participants (lead > maxToSpawn - collected). Required before
// skipping unspawned lazy reserves so an even-N split quorum (e.g. A/A vs B/B
// in 2-of-4) cannot be silently suppressed.
func hasStrictLeadOverRemaining(a *consensusAnalysis, maxToSpawn int) bool {
	if a == nil {
		return false
	}
	best := a.getBestByCount()
	if best == nil || (best.ResponseType != ResponseTypeNonEmpty && best.ResponseType != ResponseTypeConsensusError) {
		return false
	}
	secondCount := 0
	for _, g := range a.getValidGroups() {
		if g.Hash == best.Hash {
			continue
		}
		if g.Count > secondCount {
			secondCount = g.Count
		}
	}
	remaining := maxToSpawn - a.collectedResponses
	return best.Count-secondCount > remaining
}

// computeInitialParticipants returns the number of consensus participant slots
// to launch at t=0. When lazyParticipants is disabled or short-circuiting /
// wait-cap arming depends on full composition (fireAndForget,
// preferLargerResponses, tx broadcasts, preferHighestValueFor on this method,
// or requiredParticipants with minAgreement > 0), it returns maxToSpawn (eager).
// Otherwise it returns the smallest wave that can satisfy agreementThreshold,
// achieve a STRICT majority over all unspawned reserves (2*W > maxToSpawn, so
// an even-N split quorum can never be suppressed), and include all promoted
// participation-only requiredParticipants upfront.
func (e *executor) computeInitialParticipants(maxToSpawn int, method string, promotedCount int) int {
	if !e.config.lazyParticipants || maxToSpawn <= 1 {
		return maxToSpawn
	}
	if e.config.fireAndForget || e.config.preferLargerResponses || isTxBroadcastMethod(method) {
		return maxToSpawn
	}
	if _, ok := methodFields(e.config.preferHighestValueFor, method); ok {
		return maxToSpawn
	}
	if anyAgreementQuota(e.config.requiredParticipants) {
		return maxToSpawn
	}
	threshold := e.config.agreementThreshold
	if threshold < 1 {
		threshold = 1
	}
	initial := threshold
	if strictMajorityMin := maxToSpawn/2 + 1; strictMajorityMin > initial {
		initial = strictMajorityMin
	}
	if promotedCount > initial {
		initial = promotedCount
	}
	if initial >= maxToSpawn {
		return maxToSpawn
	}
	return initial
}

// neededParticipants computes the minimum total spawned participant count
// needed for the round to still reach a strictly unassailable quorum (or
// advance after the current wave finishes without short-circuiting). Never
// shrinks below spawned and never exceeds maxToSpawn.
func (e *executor) neededParticipants(analysis *consensusAnalysis, received, spawned, maxToSpawn int) int {
	target := spawned
	if received >= spawned && spawned < maxToSpawn {
		target = spawned + 1
	}
	if analysis == nil {
		if target > maxToSpawn {
			return maxToSpawn
		}
		return target
	}

	threshold := e.config.agreementThreshold
	if threshold < 1 {
		threshold = 1
	}

	var bestNonEmptyGroup *responseGroup
	for _, g := range analysis.getValidGroups() {
		if g.ResponseType == ResponseTypeNonEmpty && (bestNonEmptyGroup == nil || g.Count > bestNonEmptyGroup.Count) {
			bestNonEmptyGroup = g
		}
	}
	bestNonEmpty := 0
	if bestNonEmptyGroup != nil {
		bestNonEmpty = bestNonEmptyGroup.Count
	}
	secondOtherForNonEmpty := 0
	for _, g := range analysis.getValidGroups() {
		if bestNonEmptyGroup != nil && g.Hash == bestNonEmptyGroup.Hash {
			continue
		}
		if g.Count > secondOtherForNonEmpty {
			secondOtherForNonEmpty = g.Count
		}
	}

	needThreshold := received + max(threshold-bestNonEmpty, 0)
	// Require strict lead over all remaining unspawned slots:
	// (bestNonEmpty + spawned - received) - secondOther > maxToSpawn - spawned
	// <=> 2*spawned > maxToSpawn + received + secondOther - bestNonEmpty
	needLead := (maxToSpawn+received+secondOtherForNonEmpty-bestNonEmpty)/2 + 1
	need := max(needThreshold, needLead)

	acceptMostCommon := e.config.disputeBehavior == common.ConsensusDisputeBehaviorAcceptMostCommonValidResult ||
		e.config.lowParticipantsBehavior == common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult
	canShortCircuitErr := !(acceptMostCommon && (e.config.preferNonEmpty || e.config.preferLargerResponses))
	if canShortCircuitErr {
		var bestErrGroup *responseGroup
		for _, g := range analysis.getValidGroups() {
			if g.ResponseType == ResponseTypeConsensusError && (bestErrGroup == nil || g.Count > bestErrGroup.Count) {
				bestErrGroup = g
			}
		}
		// Only let an actual observed consensus-error group reduce the
		// replacement target; a hypothetical error quorum (bestErr == 0) must
		// not postpone recovering from an infrastructure failure, and the
		// error group must also achieve a strict lead over unspawned reserves
		// so reserves that could outvote it (e.g. E/E/A + A/A) are never skipped.
		if bestErrGroup != nil && bestErrGroup.Count > 0 {
			bestErr := bestErrGroup.Count
			secondOtherForErr := 0
			for _, g := range analysis.getValidGroups() {
				if g.Hash == bestErrGroup.Hash {
					continue
				}
				if g.Count > secondOtherForErr {
					secondOtherForErr = g.Count
				}
			}
			needErrThreshold := received + max(threshold-bestErr, 0)
			needErrLead := (maxToSpawn+received+secondOtherForErr-bestErr)/2 + 1
			needErr := max(needErrThreshold, needErrLead)
			if needErr < need {
				need = needErr
			}
		}
	}

	if need > target {
		target = need
	}
	if target > maxToSpawn {
		target = maxToSpawn
	}
	return target
}

// executeParticipant runs a single upstream request within a goroutine.
func (e *executor) executeParticipant(
	ctx context.Context,
	lg *zerolog.Logger,
	labels metricsLabels,
	in inner,
	req *common.NormalizedRequest,
	index int,
	responseChan chan<- *execResult,
	pace *roundPace,
) {
	// Panic recovery
	defer func() {
		if r := recover(); r != nil {
			lg.Error().
				Interface("panic", r).
				Int("index", index).
				Str("stack", string(debug.Stack())).
				Msg("Panic in consensus participant")
			telemetry.MetricConsensusPanics.WithLabelValues(labels.projectId, labels.networkId, labels.category, labels.finalityStr, labels.userId, labels.agentName).Inc()
			pace.delivered[index].Store(true)
			responseChan <- &execResult{Err: errPanicInConsensus}
		}
	}()

	// Check for cancellation before execution
	if ctx.Err() != nil {
		telemetry.MetricConsensusCancellations.
			WithLabelValues(labels.projectId, labels.networkId, labels.category, "before_execution", labels.finalityStr, labels.userId, labels.agentName).
			Inc()
		pace.delivered[index].Store(true)
		responseChan <- nil
		return
	}

	// Execute the slot inner — returns (response, error) directly.
	respObj, respErr := in(ctx, req)

	// Track post-execution cancellations for observability, but do NOT discard
	// the result. The result is still valid and should participate in
	// consensus analysis.
	if ctx.Err() != nil {
		telemetry.MetricConsensusCancellations.
			WithLabelValues(labels.projectId, labels.networkId, labels.category, "after_execution", labels.finalityStr, labels.userId, labels.agentName).
			Inc()
	}

	if respObj == nil && respErr == nil {
		pace.delivered[index].Store(true)
		responseChan <- nil
		return
	}

	var upstream common.Upstream
	if respObj != nil {
		upstream = respObj.Upstream()
	}
	if upstream == nil && respErr != nil {
		var uae interface{ Upstream() common.Upstream }
		if errors.As(respErr, &uae) {
			upstream = uae.Upstream()
		}
		var uxe *common.ErrUpstreamsExhausted
		if errors.As(respErr, &uxe) {
			if ups := uxe.Upstreams(); len(ups) > 0 {
				upstream = ups[0]
			}
		}
	}

	er := &execResult{
		Result:   respObj,
		Err:      respErr,
		Upstream: upstream,
		Index:    index,
	}
	// Pre-classify and hash in the participant goroutine when the response is
	// already materialized (all HTTP/WS/gRPC upstreams parse JsonRpcResponse
	// before returning) so multi-megabyte payloads hash concurrently instead of
	// blocking the single analyzer loop. Skip when cancelled, finished, or
	// holding an unparsed lazy body stream.
	if ctx.Err() == nil && (pace == nil || !pace.done.Load()) &&
		(er.Err != nil || (er.Result != nil && er.Result.HasParsedJsonRpcResponse())) {
		method := ""
		if req != nil {
			method, _ = req.Method()
		}
		classifyAndHashResponseWithMethod(er, ctx, e.config, method)
	}

	pace.delivered[index].Store(true)
	responseChan <- er
}

// shouldShortCircuit decides if remaining requests can be safely cancelled.
// This happens if one group's lead over the second-place group is greater
// than the number of remaining responses.
func (e *executor) shouldShortCircuit(winner *slotResult, analysis *consensusAnalysis) (string, bool) {
	// A composition dispute is provisional while more responses can still
	// arrive: a later response may join the leading group (or grow another
	// group) and satisfy the minAgreement quota. Never cancel remaining
	// participants because of it — the final pass after collection decides.
	if winner != nil && winner.Error != nil && analysis.hasRemaining() &&
		common.HasErrorCode(winner.Error, common.ErrCodeConsensusCompositionDispute) {
		return "", false
	}
	for _, rule := range shortCircuitRules {
		if rule.Condition(winner, analysis) {
			return rule.Reason, true
		}
	}
	return "", false
}

// determineWinner applies configured policies to the analysis to produce a final result.
// It uses a rules-based approach for clear, maintainable decision logic.
// markWinningParticipants flags every UpstreamAttempt whose response
// landed in the winning consensus group as Won. Operators see these in
// the response headers / spans as `:won` — multiple participants when
// agreement was reached, none when a dispute resolved without one.
// Safe to call when winner/analysis is nil (no-op).
func markWinningParticipants(req *common.NormalizedRequest, winner *slotResult, analysis *consensusAnalysis) {
	if req == nil || winner == nil || winner.Result == nil || analysis == nil {
		return
	}
	st := req.ExecState()
	if st == nil {
		return
	}
	winnerResp, ok := any(winner.Result).(*common.NormalizedResponse)
	if !ok || winnerResp == nil {
		return
	}
	// Find the group that contains the winning response; every member of
	// that group voted with the winner and counts as a contributor.
	var winningGroup *responseGroup
	for _, group := range analysis.groups {
		for _, result := range group.Results {
			if result != nil && result.Result == winnerResp {
				winningGroup = group
				break
			}
		}
		if winningGroup != nil {
			break
		}
	}
	if winningGroup == nil {
		return
	}
	for _, result := range winningGroup.Results {
		if result == nil || result.Upstream == nil {
			continue
		}
		st.MarkUpstreamAttemptWon(result.Upstream.Id())
	}
}

func (e *executor) determineWinner(ctx context.Context, lg *zerolog.Logger, analysis *consensusAnalysis) *slotResult {
	// Since we know R is *common.NormalizedResponse at runtime, we can safely work with it
	// Evaluate rules in priority order
	for _, rule := range consensusRules {
		// We need to check the condition with the proper type
		// Since the rules are defined for *common.NormalizedResponse, we need to handle this carefully
		if rule.Condition(analysis) {
			lg.Debug().
				Str("rule", rule.Description).
				Msg("consensus rule matched")
			return e.enforceWinnerComposition(ctx, lg, analysis, rule.Action(analysis))
		}
	}

	// Ultimate fallback (should never reach here due to no-winner rule)
	lg.Error().Msg("no consensus rule matched - using fallback")
	return &slotResult{
		Error: common.NewErrConsensusDispute("no consensus rule matched", nil, nil),
	}
}

// enforceWinnerComposition applies the winner-composition quotas
// (`requiredParticipants[].minAgreement`) to the winner produced by the
// rules engine. This is the single enforcement point: every rule's output
// flows through here, so no individual rule needs to be composition-aware.
//
//   - Opt-in: no-op unless some entry sets minAgreement > 0.
//   - eth_sendRawTransaction is exempt: a broadcast accepted by any node
//     propagates network-wide, so winner composition proves nothing there
//     (mirrors the dedicated first-success rule/short-circuit).
//   - Synthesized winners (dispute/low-participants errors) and
//     infrastructure-error groups pass through: they never assert data
//     correctness, and converting one error into another would only mask
//     the original failure.
//   - A failing winner becomes ErrConsensusCompositionDispute. While
//     responses are still outstanding the dispute is provisional — see the
//     guard in shouldShortCircuit — because a later response can still
//     complete the quota.
func (e *executor) enforceWinnerComposition(ctx context.Context, lg *zerolog.Logger, analysis *consensusAnalysis, winner *slotResult) *slotResult {
	if winner == nil || !anyAgreementQuota(e.config.requiredParticipants) {
		return winner
	}
	if isTxBroadcastMethod(analysis.method) {
		return winner
	}
	g := analysis.groupOf(winner)
	if g == nil || g.ResponseType == ResponseTypeInfrastructureError {
		// A synthesized winner (dispute/low-participants error) normally passes
		// through untouched. But the rules engine synthesizes ErrConsensusDispute
		// for the default mixed-node tie — a lone non-empty group tying an
		// equally-sized empty group at agreementThreshold (e.g. 2 empty internals
		// vs 2 agreeing archives) — and that dispute never reaches the waiver
		// machinery below because it has no backing group. When the empty side is
		// a unanimous, proven-outside-retention abstention, the lone non-empty
		// group is the real winner; rescue it here. Every waiver guard still
		// applies, so this cannot mask a genuine non-empty disagreement.
		if winner.Error != nil {
			if promoted := e.promoteAbstentionWinner(ctx, lg, analysis); promoted != nil {
				return promoted
			}
		}
		return winner
	}
	agreeing := e.agreeingResults(analysis, g)
	if resultsSatisfyAgreementQuotas(agreeing, e.config.requiredParticipants) {
		return winner
	}
	// Round-complete waivers (safety net). A quota entry can opt into releasing
	// its minAgreement for THIS round under one of two abstention signals:
	// missing-data (≥ minAgreement tag-matching participants returned
	// ErrEndpointMissingData) or empty-outside-retention (≥ minAgreement
	// tag-matching participants returned empty AND the requested block is
	// older than the entry's retained range, proving those abstainers
	// legitimately pruned it). Both are round-complete by design and only
	// change the outcome when releasing them makes the winner decisive, so
	// neither can mask a real disagreement.
	if reasons := e.waivedQuotas(ctx, analysis, g); len(reasons) > 0 {
		waived := make(map[*common.ConsensusRequiredParticipant]struct{}, len(reasons))
		for req := range reasons {
			waived[req] = struct{}{}
		}
		if resultsSatisfyAgreementQuotasExcept(agreeing, e.config.requiredParticipants, waived) {
			e.recordCompositionWaivers(lg, analysis, agreeing, reasons)
			return winner
		}
	}
	// If the count-winner failed composition and is itself a MissingData
	// abstention group (e.g. 3 pruned internals outnumbering 2 archives
	// agreeing on a block or on missingdata:permanent), let the waiver
	// promote the lone unblocked winner before failing composition.
	if groupIsMissingDataAbstention(g) {
		if promoted := e.promoteAbstentionWinner(ctx, lg, analysis); promoted != nil {
			return promoted
		}
	}
	// A quota tag matching zero participants in the ENTIRE round (not just
	// the winning group) means the config is structurally unable to ever
	// satisfy the quota right now — a typo'd tag or every tagged upstream
	// down. That is an outage, not a routine dispute: escalate to Warn so
	// operators see it without debug logging. Only when the round is
	// complete (nothing can still arrive): this gate also runs on every
	// mid-collection analysis, where a slower tagged upstream simply hasn't
	// answered yet — warning there would fire on every healthy
	// mixed-latency round.
	for _, req := range e.config.requiredParticipants {
		if req == nil || req.MinAgreement <= 0 {
			continue
		}
		matchedAnywhere := false
		for _, og := range analysis.groups {
			for _, r := range og.Results {
				if r != nil && r.Upstream != nil && upstreamMatchesTag(r.Upstream, req.Tag) {
					matchedAnywhere = true
					break
				}
			}
			if matchedAnywhere {
				break
			}
		}
		if !matchedAnywhere && !analysis.hasRemaining() {
			lg.Warn().
				Str("tag", req.Tag).
				Int("minAgreement", req.MinAgreement).
				Msg("minAgreement quota tag matched ZERO participants this round — check for a typo'd tag or unavailable tagged upstreams; consensus cannot succeed while this persists")
		}
	}
	// When the empty-outside-retention waiver is opted in but did NOT fire, the
	// silent fail-closed branches are a zero chain head (network tip and
	// participant pollers both unknown) or no block to judge (the request
	// names none and no non-winner confirmed the answer's) — each leaves the
	// waiver without proof.
	// Surface them so a dispute on a supposedly-pruned block is diagnosable
	// without code changes, rather than looking like an unexplained composition
	// failure.
	e.logEmptyWaiverUnproven(ctx, lg, analysis, g)
	lg.Debug().
		Str("hash", g.Hash).
		Int("count", g.Count).
		Msg("winning group does not satisfy minAgreement composition quotas")
	return &slotResult{
		Error: common.NewErrConsensusCompositionDispute(
			"winning group does not satisfy requiredParticipants minAgreement quotas",
			analysis.participants(),
			nil,
		),
	}
}

// promoteAbstentionWinner rescues a synthesized dispute (no backing group) or
// a composition-failing MissingData abstention majority when opted-in
// abstainers are the sole reason no winner emerged. The rules engine
// synthesizes ErrConsensusDispute when a lone winner ties an equally-sized
// empty or ConsensusError (MissingData) group at agreementThreshold — the
// default mixed-node shape (e.g. 2 empty/MissingData internals tying 2
// agreeing archives returning either a block or missingdata:permanent). That
// dispute never reaches enforceWinnerComposition's backed-group waiver path
// because groupOf(winner) is nil.
//
// It returns a promoted winner only when EVERY guard passes:
//   - opt-in present (empty-outside-retention and/or MissingData), so configs
//     without either waiver are completely unaffected;
//   - if any non-empty group meets agreementThreshold: exactly ONE non-empty
//     group meets it (two disagreeing non-empty groups is a real dispute),
//     waivedQuotas fires for it, every competing at-threshold group is a
//     covered abstention, and releasing waived quotas satisfies composition;
//   - otherwise, when waiveAgreementOnMissingData is opted in and NO non-empty
//     group meets threshold: a lone permanent-MissingData group meets
//     threshold, missingDataWaivedQuotas fires (round-complete, no matching
//     non-empty vote), every competing at-threshold group is a MissingData
//     abstention whose unwaived members fall below threshold (so unwaived
//     external permanence ties still dispute), and releasing waived quotas
//     satisfies composition.
//
// On success the candidate's waived quotas are recorded and its largest result
// (or permanent representative error) becomes the winner. Otherwise it returns
// nil and the caller keeps the dispute unchanged.
func (e *executor) promoteAbstentionWinner(ctx context.Context, lg *zerolog.Logger, analysis *consensusAnalysis) *slotResult {
	if !anyEmptyOutsideRetentionOptIn(e.config.requiredParticipants) &&
		!anyMissingDataWaiverOptIn(e.config.requiredParticipants) {
		return nil
	}
	var cand *responseGroup
	for _, g := range analysis.groups {
		if g == nil || g.ResponseType != ResponseTypeNonEmpty || g.Count < e.config.agreementThreshold {
			continue
		}
		if cand != nil {
			// More than one non-empty group meets threshold: a genuine
			// disagreement between data answers, not an abstention standoff.
			return nil
		}
		cand = g
	}
	if cand == nil {
		return e.promotePermanentMissingDataWinner(lg, analysis)
	}
	reasons := e.waivedQuotas(ctx, analysis, cand)
	if len(reasons) == 0 {
		// When waiveAgreementOnMissingData is opted in, rules.go synthesizes
		// ErrConsensusDispute on a NonEmpty-vs-MissingData tie so this path
		// can decide it. If the lone NonEmpty candidate ALREADY strictly
		// satisfies every requiredParticipants quota (no waiver needed — e.g.
		// moving-tip lag where 1 internal + 1 external have the finalized
		// block while 1 internal + 1 external return transient -32004),
		// promote it once the round is complete and every competing
		// at-threshold group is transient MissingData (never permanent
		// MissingData, Empty, or execution revert).
		if anyMissingDataWaiverOptIn(e.config.requiredParticipants) &&
			!analysis.hasRemaining() &&
			competingAtThresholdGroupsAreTransientMissingData(analysis, cand, e.config.agreementThreshold) {
			agreeing := e.agreeingResults(analysis, cand)
			if resultsSatisfyAgreementQuotas(agreeing, e.config.requiredParticipants) {
				lg.Debug().
					Str("hash", cand.Hash).
					Int("count", cand.Count).
					Msg("promoted lone quota-satisfying non-empty group over tied transient missing-data abstention")
				return &slotResult{Result: cand.LargestResult}
			}
		}
		e.logEmptyWaiverUnproven(ctx, lg, analysis, cand)
		return nil
	}
	// A waiver that fires for an unrelated abstention must not promote past a
	// competing at-threshold group that is not itself a covered abstention
	// (e.g. MissingData on a fifth upstream must not mask a tied execution
	// revert vs NonEmpty standoff).
	if !competingAtThresholdGroupsCoveredByWaiver(analysis, cand, e.config.agreementThreshold, reasons) {
		return nil
	}
	waived := make(map[*common.ConsensusRequiredParticipant]struct{}, len(reasons))
	for req := range reasons {
		waived[req] = struct{}{}
	}
	agreeing := e.agreeingResults(analysis, cand)
	if !resultsSatisfyAgreementQuotasExcept(agreeing, e.config.requiredParticipants, waived) {
		return nil
	}
	e.recordCompositionWaivers(lg, analysis, agreeing, reasons)
	lg.Debug().
		Str("hash", cand.Hash).
		Int("count", cand.Count).
		Msg("promoted lone non-empty group over proven-outside-retention empty abstention")
	return &slotResult{Result: cand.LargestResult}
}

// promotePermanentMissingDataWinner promotes a lone at-threshold
// missingdata:permanent group when no non-empty group meets threshold and the
// MissingData waiver releases the competing transient abstainers (e.g. 2 pruned
// internals returning -32001 tying 2 archives returning -32009 on a skipped
// Solana slot). Keeping the permanence hash split preserves 3-vs-1 transient
// majorities, prevents pruned internals + 1 bad archive from outvoting a
// healthy archive, and keeps unwaived permanence ties disputing.
func (e *executor) promotePermanentMissingDataWinner(lg *zerolog.Logger, analysis *consensusAnalysis) *slotResult {
	if !anyMissingDataWaiverOptIn(e.config.requiredParticipants) {
		return nil
	}
	var permCand *responseGroup
	for _, g := range analysis.groups {
		if g == nil || g.ResponseType != ResponseTypeConsensusError || g.Count < e.config.agreementThreshold {
			continue
		}
		if !groupIsPermanentMissingData(g) {
			continue
		}
		if permCand != nil {
			return nil
		}
		permCand = g
	}
	if permCand == nil || permCand.RepresentativeError == nil {
		return nil
	}
	waived := missingDataWaivedQuotas(analysis, e.config.requiredParticipants)
	if len(waived) == 0 {
		return nil
	}
	reasons := make(map[*common.ConsensusRequiredParticipant]string, len(waived))
	for req := range waived {
		reasons[req] = waiverReasonMissingData
	}
	if !competingAtThresholdGroupsCoveredByWaiver(analysis, permCand, e.config.agreementThreshold, reasons) {
		return nil
	}
	// A competing transient MissingData group may only be cleared when removing
	// waived-tag abstainers drops it below threshold; unwaived peers disagreeing
	// on permanence (e.g. 2 externals -32004 vs 2 externals -32009) must still
	// dispute.
	if !competingMissingDataGroupsWaivedBelowThreshold(analysis, permCand, e.config.agreementThreshold, waived) {
		return nil
	}
	agreeing := e.agreeingResults(analysis, permCand)
	if !resultsSatisfyAgreementQuotasExcept(agreeing, e.config.requiredParticipants, waived) {
		return nil
	}
	e.recordCompositionWaivers(lg, analysis, agreeing, reasons)
	lg.Debug().
		Str("hash", permCand.Hash).
		Int("count", permCand.Count).
		Msg("promoted permanent missing-data group over waived transient missing-data abstention")
	return &slotResult{Error: permCand.RepresentativeError}
}

func groupIsPermanentMissingData(g *responseGroup) bool {
	if g == nil || len(g.Results) == 0 {
		return false
	}
	for _, r := range g.Results {
		if r == nil || r.Err == nil || !common.IsPermanentlyMissingData(r.Err) {
			return false
		}
	}
	return true
}

func groupIsTransientMissingData(g *responseGroup) bool {
	if g == nil || len(g.Results) == 0 {
		return false
	}
	for _, r := range g.Results {
		if r == nil || r.Err == nil || !common.HasErrorCode(r.Err, common.ErrCodeEndpointMissingData) || common.IsPermanentlyMissingData(r.Err) {
			return false
		}
	}
	return true
}

func competingAtThresholdGroupsAreTransientMissingData(
	analysis *consensusAnalysis,
	cand *responseGroup,
	threshold int,
) bool {
	for _, g := range analysis.groups {
		if g == nil || g == cand || g.Count < threshold {
			continue
		}
		if g.ResponseType != ResponseTypeConsensusError || !groupIsTransientMissingData(g) {
			return false
		}
	}
	return true
}

func competingMissingDataGroupsWaivedBelowThreshold(
	analysis *consensusAnalysis,
	cand *responseGroup,
	threshold int,
	waived map[*common.ConsensusRequiredParticipant]struct{},
) bool {
	for _, g := range analysis.groups {
		if g == nil || g == cand || g.Count < threshold {
			continue
		}
		unwaived := 0
		for _, r := range g.Results {
			if r == nil || r.Upstream == nil {
				unwaived++
				continue
			}
			matchedWaived := false
			for req := range waived {
				if upstreamMatchesTag(r.Upstream, req.Tag) {
					matchedWaived = true
					break
				}
			}
			if !matchedWaived {
				unwaived++
			}
		}
		if unwaived >= threshold {
			return false
		}
	}
	return true
}

// competingAtThresholdGroupsCoveredByWaiver reports whether every response
// group other than cand that meets agreementThreshold is an abstention the
// fired waiver covers: Empty under empty-outside-retention, or ConsensusError
// whose every result is ErrEndpointMissingData under the MissingData waiver.
// An at-threshold execution-revert ConsensusError (or any other shape) blocks
// promotion so an unrelated MissingData waiver cannot mask it.
func competingAtThresholdGroupsCoveredByWaiver(
	analysis *consensusAnalysis,
	cand *responseGroup,
	threshold int,
	reasons map[*common.ConsensusRequiredParticipant]string,
) bool {
	hasMissingData := false
	hasEmpty := false
	for _, reason := range reasons {
		switch reason {
		case waiverReasonMissingData:
			hasMissingData = true
		case waiverReasonEmptyOutsideRetention:
			hasEmpty = true
		}
	}
	for _, g := range analysis.groups {
		if g == nil || g == cand || g.Count < threshold {
			continue
		}
		switch g.ResponseType {
		case ResponseTypeEmpty:
			if !hasEmpty {
				return false
			}
		case ResponseTypeConsensusError:
			if !hasMissingData || !groupIsMissingDataAbstention(g) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func groupIsMissingDataAbstention(g *responseGroup) bool {
	if g == nil || len(g.Results) == 0 {
		return false
	}
	for _, r := range g.Results {
		if r == nil || r.Err == nil || !common.HasErrorCode(r.Err, common.ErrCodeEndpointMissingData) {
			return false
		}
	}
	return true
}

// missingDataWaivedQuotas returns the requiredParticipants entries whose
// minAgreement quota is waived for THIS round under the MissingData waiver.
// An entry qualifies when it opts in (waiveAgreementOnMissingData), carries a
// real quota (minAgreement > 0), at least minAgreement distinct
// tag-matching participants this round returned ErrEndpointMissingData, and
// no matching participant returned non-empty data. Sibling errors (transport, …)
// and empty successes do not block the count; a matching non-empty value vote
// does — that is disagreement, not abstention, and waiving would mask it.
//
// The waiver is round-complete by design: while any response can still arrive
// (analysis.hasRemaining) a slower tagged upstream could still return data, so
// this reports no waivers and the caller keeps the quota strict. Wait-cap
// cancel alone does not clear hasRemaining — only a fully collected bag or an
// explicit seal after every slot acknowledged does. It scans all groups (the
// entire round), not just the winning group.
func missingDataWaivedQuotas(analysis *consensusAnalysis, reqs []*common.ConsensusRequiredParticipant) map[*common.ConsensusRequiredParticipant]struct{} {
	if analysis == nil || analysis.hasRemaining() {
		return nil
	}
	var waived map[*common.ConsensusRequiredParticipant]struct{}
	for _, req := range reqs {
		if req == nil || !req.WaiveAgreementOnMissingData || req.MinAgreement <= 0 {
			continue
		}
		missing := 0
		var seen map[string]struct{}
		dataMatch := false
		for _, g := range analysis.groups {
			for _, r := range g.Results {
				if r == nil || r.Upstream == nil || !upstreamMatchesTag(r.Upstream, req.Tag) {
					continue
				}
				id := r.Upstream.Id()
				if seen == nil {
					seen = make(map[string]struct{}, req.MinAgreement)
				}
				if _, dup := seen[id]; dup {
					continue
				}
				seen[id] = struct{}{}
				// Only a non-empty value vote holds the quota (feature §7.1).
				// Empty successes are a separate abstention shape handled by
				// waiveAgreementOnEmptyOutsideRetention — they must not block
				// MissingData waiver when ≥ minAgreement MissingData replies exist.
				if r.Err == nil && r.CachedResponseType == ResponseTypeNonEmpty {
					dataMatch = true
					continue
				}
				if r.Err == nil {
					continue
				}
				if !common.HasErrorCode(r.Err, common.ErrCodeEndpointMissingData) {
					continue
				}
				missing++
			}
		}
		if dataMatch || missing < req.MinAgreement {
			continue
		}
		if waived == nil {
			waived = make(map[*common.ConsensusRequiredParticipant]struct{}, len(reqs))
		}
		waived[req] = struct{}{}
	}
	return waived
}

// recordCompositionWaivers logs and counts each waiver that actually fired —
// i.e. an entry that was waived AND would have failed its quota strictly, so
// releasing it is what made the winner decisive. Entries that were satisfied
// anyway are skipped so the metric reflects real waiver events only.
func (e *executor) recordCompositionWaivers(
	lg *zerolog.Logger,
	analysis *consensusAnalysis,
	agreeing []*execResult,
	waived map[*common.ConsensusRequiredParticipant]string,
) {
	projectId, networkId := "", ""
	if analysis != nil && analysis.originalRequest != nil {
		networkId = analysis.originalRequest.NetworkLabel()
		if net := analysis.originalRequest.Network(); net != nil {
			projectId = net.ProjectId()
		}
	}
	for req, reason := range waived {
		if resultsSatisfyAgreementQuotas(agreeing, []*common.ConsensusRequiredParticipant{req}) {
			continue // quota was met on its own; the waiver was not needed for it
		}
		lg.Info().
			Str("tag", req.Tag).
			Int("minAgreement", req.MinAgreement).
			Str("reason", reason).
			Msg("waived requiredParticipants minAgreement quota")
		telemetry.MetricConsensusCompositionWaived.WithLabelValues(projectId, networkId, req.Tag, reason).Inc()
	}
}

// waiverReason* are the reason labels reported on
// consensus_composition_waived_total{reason} and the waiver log line.
const (
	waiverReasonMissingData           = "missing_data"
	waiverReasonEmptyOutsideRetention = "empty_outside_retention"
)

// waivedQuotas resolves the set of requiredParticipants entries whose
// minAgreement quota is waived for THIS round, mapping each to the reason it
// was released. It merges the two round-complete waivers; a missing-data
// waiver takes precedence in the (mutually-exclusive in practice) case an
// entry qualifies for both, since it is the stronger explicit abstention signal.
func (e *executor) waivedQuotas(ctx context.Context, analysis *consensusAnalysis, g *responseGroup) map[*common.ConsensusRequiredParticipant]string {
	reasons := make(map[*common.ConsensusRequiredParticipant]string)
	if p := e.waiverBlock(ctx, analysis, g); p.block != nil {
		for req := range emptyOutsideRetentionWaivedQuotas(analysis, e.config.requiredParticipants, p.block, e.chainHead(ctx, analysis, g)) {
			reasons[req] = waiverReasonEmptyOutsideRetention
		}
	}
	for req := range missingDataWaivedQuotas(analysis, e.config.requiredParticipants) {
		reasons[req] = waiverReasonMissingData
	}
	return reasons
}

// chainHead returns the observed "latest" block for the round, or 0 when
// unknown. The chain's corroborated head comes first: a value a quorum of the
// network's voters backs, including ones that did not participate in this
// round (EVM: only under servedTip.quorum "majority", since the default
// quorum (2) can still be one voter's report on a small pool). When it is
// unknown, fall back to the MIN latest among this round's own participants
// (at least two distinct upstreams with a positive latest, at least one
// outside the winning group). A zero head from both sources means the
// empty-outside-retention waiver cannot prove a block is outside range, so it
// holds the quota — fail closed.
func (e *executor) chainHead(ctx context.Context, analysis *consensusAnalysis, winner *responseGroup) int64 {
	ev := analysis.historyEvidence()
	if ev == nil {
		return 0
	}
	if req := analysis.originalRequest; req != nil {
		if head := ev.CorroboratedHead(ctx, req); head > 0 {
			return head
		}
	}
	var agreeing []*execResult
	if winner != nil {
		agreeing = e.agreeingResults(analysis, winner)
	}
	return participantLatestBlock(analysis, agreeing)
}

// logEmptyWaiverUnproven emits the fail-closed diagnostic when the
// empty-outside-retention waiver is opted in but could not be evaluated
// (unknown head, no finite abstainer availability lower bound, or no block:
// the request names none and no upstream outside the winners confirmed the
// answer's). Shared by the backed-group composition-dispute
// path and the synthesized-tie path so a silent hold is diagnosable on both.
func (e *executor) logEmptyWaiverUnproven(ctx context.Context, lg *zerolog.Logger, analysis *consensusAnalysis, g *responseGroup) {
	if !anyEmptyOutsideRetentionOptIn(e.config.requiredParticipants) {
		return
	}
	method := ""
	projectId, networkId := "", ""
	if analysis != nil {
		method = analysis.method
		if analysis.originalRequest != nil {
			networkId = analysis.originalRequest.NetworkLabel()
			if net := analysis.originalRequest.Network(); net != nil {
				projectId = net.ProjectId()
			}
		}
	}
	// Mid-round hold: proof inputs may look ready, but waivers deliberately
	// defer while a slower slot could still return data. Debug only — this
	// fires once per collected response, so Info/metrics would drown real
	// fail-closed (no proof) events.
	if analysis != nil && analysis.hasRemaining() {
		lg.Debug().
			Str("method", method).
			Str("reason", waiverUnprovenReasonRoundIncomplete).
			Msg("empty-outside-retention waiver deferred — responses still outstanding")
		return
	}
	head := e.chainHead(ctx, analysis, g)
	proof := e.waiverBlock(ctx, analysis, g)
	reqBlock := proof.block
	// Claimed answer block is already inside every opted-in retention window
	// (and avail bounds cannot prove outside either): we skipped the confirmer
	// probe on purpose. That is an evaluated hold, not missing proof.
	if proof.reason == waiverUnprovenReasonBlockInsideRetention {
		return
	}
	finiteBounds, matchingEmpties := countFiniteAvailLowerBounds(analysis, e.config.requiredParticipants)
	// Proven evaluation paths: requested block + (finite avail bounds for every
	// matching empty OR a known chain head). Inside-retention holds are not
	// "unproven" — only missing proof inputs are.
	availProofReady := reqBlock != nil && matchingEmpties > 0 && finiteBounds == matchingEmpties
	headProofReady := reqBlock != nil && head > 0
	if availProofReady || headProofReady {
		return
	}
	reason := waiverUnprovenReasonNoHead
	switch {
	case reqBlock == nil:
		reason = proof.reason
	case matchingEmpties == 0 || finiteBounds < matchingEmpties:
		reason = waiverUnprovenReasonNoAvailBound
	case head <= 0:
		reason = waiverUnprovenReasonNoHead
	}
	// A non-winner holding a different block than the winners describe is
	// evidence against the winners, not a missing input.
	ev := lg.Info()
	if reason == waiverUnprovenReasonBlockContradicted {
		ev = lg.Warn()
	}
	ev.
		Str("method", method).
		Int64("chainHead", head).
		Bool("requestBlockKnown", reqBlock != nil).
		Int("availBoundFiniteCount", finiteBounds).
		Int("matchingEmpties", matchingEmpties).
		Str("reason", reason).
		Msg("empty-outside-retention waiver could not be evaluated — waiver holds the quota, fail closed")
	telemetry.MetricConsensusCompositionWaiverUnproven.WithLabelValues(projectId, networkId, reason).Inc()
}

// countFiniteAvailLowerBounds returns how many empty tag-matching participants
// (across any empty-outside-retention opted-in quota) expose a finite
// availability lower bound, and the total number of such matching empties.
func countFiniteAvailLowerBounds(analysis *consensusAnalysis, reqs []*common.ConsensusRequiredParticipant) (finite int, matchingEmpties int) {
	ev := analysis.historyEvidence()
	if ev == nil {
		return 0, 0
	}
	seen := make(map[string]struct{})
	for _, req := range reqs {
		if req == nil || !req.WaiveAgreementOnEmptyOutsideRetention {
			continue
		}
		for _, g := range analysis.groups {
			if g == nil {
				continue
			}
			for _, r := range g.Results {
				if r == nil || r.Upstream == nil || !upstreamMatchesTag(r.Upstream, req.Tag) {
					continue
				}
				if r.Err != nil || r.CachedResponseType != ResponseTypeEmpty {
					continue
				}
				id := r.Upstream.Id()
				if _, dup := seen[id]; dup {
					continue
				}
				seen[id] = struct{}{}
				matchingEmpties++
				if ev.UpstreamLowerBound(r.Upstream) != math.MinInt64 {
					finite++
				}
			}
		}
	}
	return finite, matchingEmpties
}

const (
	waiverUnprovenReasonNoRequestBlock       = "no_request_block"
	waiverUnprovenReasonBlockUnconfirmed     = "block_unconfirmed"
	waiverUnprovenReasonBlockContradicted    = "block_contradicted"
	waiverUnprovenReasonBlockInsideRetention = "block_inside_retention"
	waiverUnprovenReasonNoAvailBound         = "no_avail_bound"
	waiverUnprovenReasonNoHead               = "no_head"
	waiverUnprovenReasonRoundIncomplete      = "round_incomplete"
)

// participantLatestBlock is the chain-head fallback when the network's
// corroborated head is 0. It requires at least two distinct participants to
// have reported a positive latest, at least one of them outside the winning
// group, then takes the MIN. Neither a single inflator nor the winning group
// alone can raise the head the winner's own block is judged against. Returns
// 0 (fail closed) otherwise, e.g. when the only non-winners are pruned
// internals without a poller; operators then need servedTip quorum
// "majority" or a finite blockAvailability lower bound on those internals.
func participantLatestBlock(analysis *consensusAnalysis, agreeing []*execResult) int64 {
	ev := analysis.historyEvidence()
	if ev == nil {
		return 0
	}
	winners := make(map[string]struct{}, len(agreeing))
	for _, r := range agreeing {
		if r != nil && r.Upstream != nil {
			winners[r.Upstream.Id()] = struct{}{}
		}
	}
	var min int64
	pollers := 0
	outside := false
	seen := make(map[string]struct{})
	for _, g := range analysis.groups {
		if g == nil {
			continue
		}
		for _, r := range g.Results {
			if r == nil || r.Upstream == nil {
				continue
			}
			id := r.Upstream.Id()
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			b := ev.UpstreamLatestBlock(r.Upstream)
			if b <= 0 {
				continue
			}
			if _, in := winners[id]; !in {
				outside = true
			}
			if pollers == 0 || b < min {
				min = b
			}
			pollers++
		}
	}
	if pollers < 2 || !outside {
		return 0
	}
	return min
}

// requestBlock is the block number the client's own request names. It never
// reads a participant's answer: upstreams that agree on a fabricated block
// number could otherwise prove the data is old. It returns nil when the
// request names no concrete block (a hash lookup, a tag, an omitted range
// bound); waiverBlock then needs a non-winner to confirm the answer's block.
func requestBlock(ctx context.Context, analysis *consensusAnalysis) *big.Int {
	ev := analysis.historyEvidence()
	if ev == nil || analysis.originalRequest == nil {
		return nil
	}
	bn, ok := ev.RequestedBlock(ctx, analysis.originalRequest)
	if !ok {
		return nil
	}
	return big.NewInt(bn)
}

// emptyOutsideRetentionWaivedQuotas returns the requiredParticipants entries
// whose minAgreement quota is waived for THIS round under the empty-waiver
// (v1.1). An entry qualifies when it opts in
// (waiveAgreementOnEmptyOutsideRetention), carries a real quota
// (minAgreement > 0), at least minAgreement distinct tag-matching participants
// this round returned an EMPTY result, no matching participant returned a
// non-empty result, and the requested block is proven outside retention.
// Sibling errors do not block the empty count; a matching non-empty result
// does — that is a real vote, not a prune, and waiving would mask it.
//
// Proof (prefer first that succeeds), evaluated over the empty matches only:
//  1. Availability lower bound — every counted empty upstream exposes a finite
//     EvmBlockAvailabilityBounds lower bound and reqBlock < that bound
//     (typically poller.latest − latestBlockMinus). No network served tip needed.
//  2. Chain head — head - reqBlock > retentionBlocks, with head from
//     majority served tip / corroborated participant pollers.
//
// The block proof is the anti-fabrication guard: a null on a recent block
// (inside retention / bounds) fails the proof and holds the quota, so
// correlated externals cannot outvote an internal on data the internal should
// still have. The block comes from the client's request or, for a hash
// lookup, from an upstream outside the winners (waiverBlock), so the externals
// cannot move it.
//
// Round-complete by design (mirrors missingDataWaivedQuotas): while any
// response can still arrive, a slower tagged upstream could still return data,
// so this reports no waivers. Wait-cap cancel alone does not clear
// hasRemaining. Without a requested block and neither proof source, it reports
// none — fail closed.
func emptyOutsideRetentionWaivedQuotas(analysis *consensusAnalysis, reqs []*common.ConsensusRequiredParticipant, reqBlock *big.Int, head int64) map[*common.ConsensusRequiredParticipant]struct{} {
	if analysis == nil || analysis.hasRemaining() {
		return nil
	}
	if reqBlock == nil {
		return nil
	}
	var waived map[*common.ConsensusRequiredParticipant]struct{}
	for _, req := range reqs {
		empties := abstainingEmpties(analysis, req)
		if empties == nil {
			continue
		}
		// Feature §7.1: prefer finite availability lower bounds; only fall
		// back to chain-head depth when that preferred evidence is unavailable.
		// A finite bound that places the requested block inside the served range
		// is positive contradictory evidence — never override it with head depth.
		proves, contradicts := availabilityBoundProofState(analysis.historyEvidence(), empties, reqBlock)
		if proves || (!contradicts && chainHeadProvesOutsideRetention(reqBlock, head, req.RetentionBlocks)) {
			if waived == nil {
				waived = make(map[*common.ConsensusRequiredParticipant]struct{}, len(reqs))
			}
			waived[req] = struct{}{}
		}
	}
	return waived
}

// abstainingEmpties returns the distinct tag-matching participants that
// returned EMPTY for an opted-in entry with a real quota and a retention
// range, or nil when the entry cannot be waived this round: fewer than
// minAgreement empties, or a matching participant returned a non-empty
// result (a real vote, not a prune).
func abstainingEmpties(analysis *consensusAnalysis, req *common.ConsensusRequiredParticipant) []*execResult {
	if req == nil || !req.WaiveAgreementOnEmptyOutsideRetention || req.MinAgreement <= 0 || req.RetentionBlocks <= 0 {
		return nil
	}
	var empties []*execResult
	seen := make(map[string]struct{}, req.MinAgreement)
	for _, g := range analysis.groups {
		for _, r := range g.Results {
			if r == nil || r.Upstream == nil || !upstreamMatchesTag(r.Upstream, req.Tag) {
				continue
			}
			id := r.Upstream.Id()
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			if r.Err == nil && r.CachedResponseType == ResponseTypeNonEmpty {
				return nil
			}
			if r.Err != nil || r.CachedResponseType != ResponseTypeEmpty {
				continue
			}
			empties = append(empties, r)
		}
	}
	if len(empties) < req.MinAgreement {
		return nil
	}
	return empties
}

// anyEmptyOutsideRetentionAbstention reports whether some entry has the
// abstainers the empty-outside-retention waiver could release this round.
func anyEmptyOutsideRetentionAbstention(analysis *consensusAnalysis, reqs []*common.ConsensusRequiredParticipant) bool {
	for _, req := range reqs {
		if abstainingEmpties(analysis, req) != nil {
			return true
		}
	}
	return false
}

// availabilityBoundProofState classifies preferred empty-waiver proof from
// abstainers' blockAvailability lower bounds (feature §7.1):
//   - proves: every matching empty has a finite lower and reqBlock < lower
//   - contradicts: at least one finite lower has reqBlock >= lower (in range)
//
// When neither (bounds unavailable), the caller may fall back to chain-head depth.
func availabilityBoundProofState(ev common.HistoryEvidence, matching []*execResult, reqBlock *big.Int) (proves, contradicts bool) {
	if ev == nil || reqBlock == nil || len(matching) == 0 {
		return false, false
	}
	allFiniteProve := true
	anyFinite := false
	for _, r := range matching {
		if r == nil || r.Upstream == nil {
			return false, false
		}
		lower := ev.UpstreamLowerBound(r.Upstream)
		if lower == math.MinInt64 {
			allFiniteProve = false
			continue
		}
		anyFinite = true
		if reqBlock.Cmp(big.NewInt(lower)) >= 0 {
			return false, true
		}
	}
	if allFiniteProve && anyFinite {
		return true, false
	}
	return false, false
}

// chainHeadProvesOutsideRetention is the original v1.1 head-depth proof:
// outside iff head - reqBlock > retentionBlocks.
func chainHeadProvesOutsideRetention(reqBlock *big.Int, head int64, retentionBlocks int64) bool {
	if reqBlock == nil || head <= 0 || retentionBlocks <= 0 {
		return false
	}
	depth := new(big.Int).Sub(big.NewInt(head), reqBlock)
	return depth.Cmp(big.NewInt(retentionBlocks)) > 0
}

// agreeingResults returns every result that agrees with the winning group.
// Normally that is exactly the group's own results, but when
// preferHighestValueFor is configured for the method, agreement is counted
// by numeric value — the same value with a different encoding (0x5 vs 0x05)
// hashes into a different group, and its upstream must still count toward
// the composition quota.
func (e *executor) agreeingResults(analysis *consensusAnalysis, g *responseGroup) []*execResult {
	fields, _ := methodFields(e.config.preferHighestValueFor, analysis.method)
	if len(fields) == 0 {
		return g.Results
	}
	winnerValues := extractFieldValues(g.LargestResult, fields)
	if winnerValues == nil {
		return g.Results
	}
	agreeing := append([]*execResult(nil), g.Results...)
	for _, og := range analysis.getValidGroups() {
		if og == g {
			continue
		}
		for _, r := range og.Results {
			if r == nil || r.Result == nil || r.Err != nil {
				continue
			}
			if v := extractFieldValues(r.Result, fields); v != nil && compareValueChains(v, winnerValues) == 0 {
				agreeing = append(agreeing, r)
			}
		}
	}
	return agreeing
}

// --- Tracing, Metrics, and Punishment ---

func (e *executor) trackAndPunishMisbehavingUpstreams(lg *zerolog.Logger, req *common.NormalizedRequest, labels metricsLabels, winner *slotResult, analysis *consensusAnalysis) {
	// Skip tracking when there are no valid participants (all infra errors)
	if analysis.validParticipants == 0 {
		return
	}
	// A composition dispute means the count-majority itself was rejected as
	// untrustworthy (insufficient quota-tagged members). Falling through
	// would pick that same majority as the "consensus" group and punish the
	// quota-tagged dissenters — inverting the trust boundary minAgreement
	// enforces. No one is punishable in this state.
	if winner != nil && winner.Error != nil &&
		common.HasErrorCode(winner.Error, common.ErrCodeConsensusCompositionDispute) {
		return
	}

	// Determine the consensus group based on the actual winner result
	// This ensures we track misbehavior against what was actually returned, not just the majority
	var consensusGroup *responseGroup

	// If we have a successful response, find the group that contains it
	if winner != nil && winner.Result != nil {
		if winnerResp, ok := any(winner.Result).(*common.NormalizedResponse); ok && winnerResp != nil {
			// Find the group containing this exact response
			for _, group := range analysis.groups {
				for _, result := range group.Results {
					if result != nil && result.Result == winnerResp {
						consensusGroup = group
						break
					}
				}
				if consensusGroup != nil {
					break
				}
			}
		}
	} else if winner != nil && winner.Error != nil {
		// Resolve error winners (including promoted permanent missing-data groups)
		// to their backing group rather than falling back to map-order count ties.
		consensusGroup = analysis.groupOf(winner)
	}

	// If no consensus group found from winner result, use the best group by count
	if consensusGroup == nil {
		for _, g := range analysis.getValidGroups() {
			if consensusGroup == nil || g.Count > consensusGroup.Count {
				consensusGroup = g
			}
		}
	}

	if consensusGroup == nil {
		return
	}

	// Track different types of disagreements
	consensusSize := consensusGroup.ResponseSize

	// Determine if the dispute log level would be emitted by the current logger level
	shouldLog := e.logger.GetLevel() <= e.disputeLogLevel

	// Collect participants when either logging is enabled OR exporter is configured
	collectParticipants := shouldLog || e.exporter != nil
	var allParticipants []participantInfo
	misbehavingParticipants := ""
	if collectParticipants {
		allParticipants = make([]participantInfo, 0, analysis.totalParticipants)
	}
	var misbehavingCount int

	for _, group := range analysis.groups {
		agreesWithConsensus := group.Hash == consensusGroup.Hash
		largerThanConsensus := group.ResponseSize > consensusSize
		largerThanConsensusStr := strconv.FormatBool(largerThanConsensus)

		for _, result := range group.Results {
			if result == nil || result.Upstream == nil {
				continue
			}

			upstreamId := result.Upstream.Id()

			// Collect participant details when needed for export or logging
			if collectParticipants {
				var responseHash string
				var responseSize int
				var responseBody []byte
				var errorMessage string

				responseHash = result.CachedHash
				responseSize = result.CachedResponseSize

				if result.Result != nil {
					if jrr, err := result.Result.JsonRpcResponse(); err == nil && jrr != nil {
						// Full response body for export/logging
						responseBody = jrr.GetResultBytes()

						// Only do extra checks/logs if we actually log
						if shouldLog {
							// Debug: Log if we have a mismatch between absent result and non-empty type
							if group.ResponseType == ResponseTypeNonEmpty && result.Result.ResultPresence() == common.ResultAbsent {
								lg.Warn().
									Str("upstream", upstreamId).
									Str("responseType", group.ResponseType.String()).
									RawJSON("result", responseBody).
									Msg("WARN: Response marked as non_empty but ResultPresence is absent")
							}
						}
					} else {
						// Couldn't extract JsonRpcResponse
						responseBody, _ = common.SonicCfg.Marshal(map[string]interface{}{
							"error": fmt.Sprintf("<error extracting response: %v>", err),
						})
					}
				} else if result.Err != nil {
					// For errors, include the full error details as the "body"
					responseBody, _ = common.SonicCfg.Marshal(map[string]interface{}{
						"error": fmt.Sprintf("<error: %v>", result.Err),
					})
				}

				if result.Err != nil {
					errorMessage = common.ErrorSummary(result.Err)
				}

				// Add to participants list for export/logging
				allParticipants = append(allParticipants, participantInfo{
					upstreamId:          upstreamId,
					upstream:            result.Upstream,
					responseType:        group.ResponseType,
					responseHash:        responseHash,
					responseSize:        responseSize,
					responseBody:        responseBody,
					errorMessage:        errorMessage,
					agreesWithConsensus: agreesWithConsensus,
				})

				if shouldLog && !agreesWithConsensus {
					if misbehavingParticipants == "" {
						misbehavingParticipants = upstreamId
					} else {
						misbehavingParticipants += fmt.Sprintf(",%s", upstreamId)
					}
				}
			}

			// Track errors separately - these are NOT misbehavior
			if group.ResponseType == ResponseTypeConsensusError || group.ResponseType == ResponseTypeInfrastructureError {
				// Extract error code
				errorCode := "unknown"
				if result.Err != nil {
					if common.HasErrorCode(result.Err, common.ErrCodeEndpointMissingData) {
						errorCode = "ErrEndpointMissingData"
					} else if common.HasErrorCode(result.Err, common.ErrCodeEndpointServerSideException) {
						errorCode = "ErrEndpointServerSideException"
					} else if se, ok := result.Err.(common.StandardError); ok {
						if base := se.Base(); base != nil {
							errorCode = string(base.Code)
						}
					} else {
						// Try to extract from error string
						errStr := result.Err.Error()
						if strings.Contains(errStr, "block not found") {
							errorCode = "block_not_found"
						} else if strings.Contains(errStr, "timeout") {
							errorCode = "timeout"
						} else {
							errorCode = common.ErrorFingerprint(result.Err)
						}
					}
				}

				if !agreesWithConsensus {
					// Track as error, not misbehavior
					telemetry.MetricConsensusUpstreamErrors.
						WithLabelValues(
							labels.projectId,
							labels.networkId,
							upstreamId,
							labels.category,
							labels.finalityStr,
							group.ResponseType.String(),
							errorCode,
							labels.userId,
							labels.agentName,
						).Inc()
				}

				continue // Don't track as misbehavior
			}

			// Only track actual data disagreements as misbehavior
			// This includes: empty vs non-empty, or different non-empty responses
			if !agreesWithConsensus && (group.ResponseType == ResponseTypeEmpty || group.ResponseType == ResponseTypeNonEmpty) {
				// Only count as misbehavior if consensus is also data (not error)
				if consensusGroup.ResponseType == ResponseTypeEmpty || consensusGroup.ResponseType == ResponseTypeNonEmpty {
					misbehavingCount++

					// Record metric
					telemetry.MetricConsensusMisbehaviorDetected.
						WithLabelValues(
							labels.projectId,
							labels.networkId,
							upstreamId,
							labels.category,
							labels.finalityStr,
							group.ResponseType.String(),
							largerThanConsensusStr,
							labels.userId,
							labels.agentName,
						).Inc()

					// Record misbehavior in tracker for score calculation.
					// Consensus reasoning happens after the per-attempt
					// finality is captured into `labels` — pass it through
					// so per-(method, finality) misbehavior counters
					// stratify correctly when finality tracking is on.
					if result.Upstream != nil && result.Upstream.Tracker() != nil {
						result.Upstream.Tracker().RecordUpstreamMisbehavior(result.Upstream, labels.method, labels.finality)
					}

					// Apply punishment only if configured and conditions are met
					if e.shouldPunishUpstream(lg, consensusGroup, analysis) {
						limiter := e.createRateLimiter(lg, upstreamId)
						if !limiter.Allow() {
							e.handleMisbehavingUpstream(lg, result.Upstream, upstreamId, labels)
						}
					}
				}
			}
		}
	}

	// Export and log participants if misbehavior was found
	if misbehavingCount > 0 {
		// Export full event if configured
		if e.exporter != nil {
			if recBytes, err := e.buildMisbehaviorRecord(labels, req, winner, analysis, consensusGroup, allParticipants); err == nil {
				if err2 := e.exporter.AppendWithMetadata(recBytes, labels.method, labels.networkId); err2 != nil {
					lg.Warn().Err(err2).Msg("failed to append misbehavior record")
				}
			} else {
				lg.Warn().Err(err).Msg("failed to encode misbehavior record")
			}
		}

		if shouldLog {
			// Get consensus response data (compact)
			consensusHash := consensusGroup.Hash
			consensusSize := consensusGroup.ResponseSize
			var consensusBody []byte

			// Get the consensus response body for comparison
			if consensusGroup.LargestResult != nil {
				if jrr, err := consensusGroup.LargestResult.JsonRpcResponse(); err == nil && jrr != nil {
					consensusBody = jrr.GetResultBytes()
				} else {
					consensusBody, _ = common.SonicCfg.Marshal(map[string]interface{}{
						"error": fmt.Sprintf("<error extracting consensus response: %v>", err),
					})
				}
			} else if consensusGroup.RepresentativeError != nil {
				consensusBody, _ = common.SonicCfg.Marshal(map[string]interface{}{
					"error": fmt.Sprintf("<consensus error: %v>", consensusGroup.RepresentativeError),
				})
			}

			logEvent := e.logger.WithLevel(e.disputeLogLevel).
				Str("projectId", labels.projectId).
				Str("networkId", labels.networkId).
				Str("category", labels.category).
				Str("finality", labels.finalityStr).
				Int("consensusCount", consensusGroup.Count).
				Int("totalParticipants", analysis.totalParticipants).
				Int("validParticipants", analysis.validParticipants).
				Int("misbehavingCount", misbehavingCount).
				Str("misbehavingParticipants", misbehavingParticipants).
				Str("consensusResponseType", consensusGroup.ResponseType.String()).
				Str("consensusHash", consensusHash).
				Int("consensusSize", consensusSize).
				RawJSON("consensusResponse", consensusBody).
				Object("request", req)

				// Add ALL participants with numbered keys
			for i, participant := range allParticipants {
				idx := strconv.Itoa(i + 1)
				logEvent = logEvent.
					Str("upstream"+idx, participant.upstreamId).
					Str("responseType"+idx, participant.responseType.String()).
					Bool("agreesWithConsensus"+idx, participant.agreesWithConsensus).
					Str("responseHash"+idx, participant.responseHash).
					Int("responseSize"+idx, participant.responseSize).
					RawJSON("response"+idx, participant.responseBody)

				if participant.errorMessage != "" {
					logEvent = logEvent.Str("error"+idx, participant.errorMessage)
				}
			}

			logEvent.Msg("consensus misbehavior detected - upstreams differ from consensus")
		}
	}
}

// buildMisbehaviorRecord converts current context into JSONL bytes without truncation
func (e *executor) buildMisbehaviorRecord(labels metricsLabels, req *common.NormalizedRequest, winner *slotResult, analysis *consensusAnalysis, consensusGroup *responseGroup, allParticipants []participantInfo) ([]byte, error) {
	// Request raw
	var reqRaw []byte
	if jrq, _ := req.JsonRpcRequest(); jrq != nil {
		// Rebuild raw request minimal form
		m := map[string]interface{}{"jsonrpc": "2.0", "id": jrq.ID, "method": jrq.Method, "params": jrq.Params}
		b, _ := common.SonicCfg.Marshal(m)
		reqRaw = b
	} else if body := req.Body(); len(body) > 0 {
		reqRaw = body
	}

	// Winner snapshot
	var win winnerSnapshot
	if winner != nil {
		if wr, ok := any(winner.Result).(*common.NormalizedResponse); ok && wr != nil {
			if jrr, err := wr.JsonRpcResponse(); err == nil && jrr != nil {
				size, _ := jrr.Size()
				hash, _ := jrr.CanonicalHashForMethod(analysis.method)
				rtype := resultResponseType(context.Background(), wr)
				win = winnerSnapshot{
					ResponseType: rtype.String(),
					Hash:         hash,
					Size:         size,
				}
				if ups := wr.Upstream(); ups != nil {
					win.UpstreamID = ups.Id()
				}
			}
		} else if winner.Error != nil {
			// Winner is error
			win = winnerSnapshot{ResponseType: ResponseTypeConsensusError.String(), Hash: errorToConsensusHash(winner.Error)}
		}
	}

	// Analysis snapshot
	as := analysisSnapshot{
		TotalParticipants: analysis.totalParticipants,
		ValidParticipants: analysis.validParticipants,
		Groups:            make([]groupSnapshot, 0, len(analysis.groups)),
	}
	if best := analysis.getBestByCount(); best != nil {
		as.BestByCount = &groupSnapshot{
			Hash:         best.Hash,
			Count:        best.Count,
			IsTie:        best.IsTie,
			ResponseType: best.ResponseType.String(),
			ResponseSize: best.ResponseSize,
		}
	}
	for _, g := range analysis.groups {
		as.Groups = append(as.Groups, groupSnapshot{
			Hash:         g.Hash,
			Count:        g.Count,
			IsTie:        g.IsTie,
			ResponseType: g.ResponseType.String(),
			ResponseSize: g.ResponseSize,
		})
	}

	// Participants
	parts := make([]participantSnapshot, 0, len(allParticipants))
	for _, p := range allParticipants {
		ps := participantSnapshot{
			UpstreamID:   p.upstreamId,
			ResponseType: p.responseType.String(),
			ResponseHash: p.responseHash,
			ResponseSize: p.responseSize,
		}
		if p.upstream != nil && p.upstream.Config() != nil {
			ps.Vendor = p.upstream.Config().VendorName
		}
		if len(p.responseBody) > 0 {
			ps.Response = append([]byte(nil), p.responseBody...)
		} else if p.errorMessage != "" {
			ps.Error = p.errorMessage
		}
		parts = append(parts, ps)
	}

	// Policy snapshot
	pol := policySnapshot{
		MaxParticipants:         e.maxParticipants,
		AgreementThreshold:      e.agreementThreshold,
		DisputeBehavior:         e.disputeBehavior,
		LowParticipantsBehavior: e.lowParticipantsBehavior,
		PreferNonEmpty:          e.preferNonEmpty,
		PreferLargerResponses:   e.preferLargerResponses,
		IgnoreFields:            e.ignoreFields,
	}

	rec := misbehaviorRecord{
		TimestampMs:  time.Now().UnixMilli(),
		ProjectID:    labels.projectId,
		UserId:       labels.userId,
		NetworkID:    labels.networkId,
		Method:       labels.method,
		Finality:     labels.finalityStr,
		Policy:       pol,
		Request:      reqRaw,
		Winner:       win,
		Analysis:     as,
		Participants: parts,
	}

	return common.SonicCfg.Marshal(rec)
}

// shouldPunishUpstream determines if punishment should be applied based on configuration and consensus strength
func (e *executor) shouldPunishUpstream(lg *zerolog.Logger, consensusGroup *responseGroup, analysis *consensusAnalysis) bool {
	// Check if punishment is configured
	if e.punishMisbehavior == nil || e.punishMisbehavior.DisputeThreshold == 0 {
		return false
	}

	// Guard against invalid DisputeWindow to avoid creating invalid rate limiters
	if e.punishMisbehavior.DisputeWindow.Duration() <= 0 {
		lg.Debug().Msg("punishment disabled: DisputeWindow is zero or negative")
		return false
	}

	// Only punish if we have a clear majority (>50% of valid participants)
	return consensusGroup.Count > analysis.validParticipants/2
}

func (e *executor) handleMisbehavingUpstream(logger *zerolog.Logger, upstream common.Upstream, upstreamId string, labels metricsLabels) {
	// Create a placeholder value to claim ownership atomically
	placeholder := &struct{}{}

	// Try to claim ownership of punishing this upstream
	if _, loaded := e.misbehavingUpstreamsSitoutTimer.LoadOrStore(upstreamId, placeholder); loaded {
		logger.Debug().
			Str("upstream", upstreamId).
			Msg("upstream already in sitout, skipping")
		return
	}

	logger.Warn().
		Str("upstream", upstreamId).
		Msg("misbehaviour limit exhausted, punishing upstream")

	// Record punishment metric
	telemetry.MetricConsensusUpstreamPunished.WithLabelValues(labels.projectId, labels.networkId, upstreamId, labels.userId, labels.agentName).Inc()

	// Cordon the upstream first. Consensus misbehavior is a PUNISHMENT cordon:
	// the selector reads this typed class (never the reason string) and pins the
	// network to the strictest policy while any upstream is punished.
	common.CordonClassed(upstream, "*", "misbehaving in consensus", common.CordonClassPunishment)

	// Create the timer. The entry identifies this exact sit-out, so expiry only
	// clears the cordon and deletes the entry when this exact sit-out is still
	// the one stored — an admin-uncordon reset or a newer punishment that
	// replaced the entry cannot be torn down by this stale callback (Copilot
	// finding: Timer.Stop does not wait for an expiry callback already running).
	// The id lets a recovery clear only the sit-out its snapshot saw.
	entry := &sitoutEntry{id: newSitoutId()}
	var timer *time.Timer
	timer = time.AfterFunc(e.punishMisbehavior.SitOutPenalty.Duration(), func() {
		if !e.misbehavingUpstreamsSitoutTimer.CompareAndDelete(upstreamId, entry) {
			return
		}
		common.UncordonClassed(upstream, "*", "end of consensus penalty", common.CordonClassPunishment)
	})
	entry.timer = timer

	// Replace the placeholder with the actual entry
	e.misbehavingUpstreamsSitoutTimer.Store(upstreamId, entry)
}

func (e *executor) createRateLimiter(logger *zerolog.Logger, upstreamId string) *rate.Limiter {
	// Try to get existing limiter
	if limiter, ok := e.misbehavingUpstreamsLimiter.Load(upstreamId); ok {
		return limiter.(*rate.Limiter)
	}

	logger.Info().
		Str("upstream", upstreamId).
		Uint("disputeThreshold", e.punishMisbehavior.DisputeThreshold).
		Str("disputeWindow", e.punishMisbehavior.DisputeWindow.String()).
		Msg("creating new dispute limiter")

	// Bursty rate limiter: `threshold` tokens per `window` (token-bucket).
	window := e.punishMisbehavior.DisputeWindow.Duration()
	burst := int(e.punishMisbehavior.DisputeThreshold)
	if burst < 1 {
		burst = 1
	}
	var lim *rate.Limiter
	if window > 0 {
		lim = rate.NewLimiter(rate.Every(window/time.Duration(burst)), burst)
	} else {
		lim = rate.NewLimiter(rate.Inf, burst)
	}

	// Use LoadOrStore to handle concurrent creation
	actual, _ := e.misbehavingUpstreamsLimiter.LoadOrStore(upstreamId, lim)
	return actual.(*rate.Limiter)
}

func (e *executor) extractMetricsLabels(ctx context.Context, req *common.NormalizedRequest) metricsLabels {
	method := "unknown"
	if m, err := req.Method(); err == nil {
		method = m
	}
	projectId := ""
	if req.Network() != nil {
		projectId = req.Network().ProjectId()
	}
	finality := req.Finality(ctx)
	return metricsLabels{
		method:      method,
		category:    method,
		networkId:   req.NetworkLabel(),
		projectId:   projectId,
		userId:      req.UserId(),
		agentName:   req.AgentName(),
		finalityStr: finality.String(),
		finality:    finality,
	}
}

func (e *executor) startConsensusSpan(ctx context.Context, labels metricsLabels) (context.Context, trace.Span) {
	return common.StartSpan(ctx, "Consensus.Run",
		trace.WithAttributes(
			attribute.String("network.id", labels.networkId),
			attribute.String("request.method", labels.method),
		),
	)
}

func (e *executor) recordMetricsAndTracing(req *common.NormalizedRequest, startTime time.Time, result *slotResult, analysis *consensusAnalysis, labels metricsLabels, span trace.Span) {
	// Defensive: analysis is nil on the catastrophic-path where the analyzer
	// goroutine panicked before any responses could be classified. Emit
	// minimal metrics and mark the span error rather than nil-dereferencing.
	if analysis == nil {
		outcome := "generic_error"
		if result != nil && result.Error != nil {
			common.SetTraceSpanError(span, result.Error)
		}
		span.SetAttributes(attribute.String("consensus.outcome", outcome))
		duration := time.Since(startTime).Seconds()
		telemetry.MetricConsensusTotal.
			WithLabelValues(labels.projectId, labels.networkId, labels.category, outcome, labels.finalityStr, labels.userId, labels.agentName).
			Inc()
		telemetry.MetricConsensusDuration.
			WithLabelValues(labels.projectId, labels.networkId, labels.category, outcome, labels.finalityStr, labels.userId, labels.agentName).
			Observe(duration)
		telemetry.MetricConsensusErrors.
			WithLabelValues(labels.projectId, labels.networkId, labels.category, outcome, labels.finalityStr, labels.userId, labels.agentName).
			Inc()
		return
	}

	// Determine if consensus was achieved based on the highest count group
	best := analysis.getBestByCount()
	hasConsensus := best != nil && best.Count >= e.agreementThreshold
	isLowParticipants := analysis.isLowParticipants(e.agreementThreshold)
	isDispute := !hasConsensus && !isLowParticipants

	// A composition dispute means the count-winner failed the minAgreement
	// quota — label it distinctly so operators can alert on it and measure
	// how often composition (not vote count) rejected a winner.
	isCompositionDispute := result.Error != nil &&
		common.HasErrorCode(result.Error, common.ErrCodeConsensusCompositionDispute)

	outcome := "success"
	if result.Error != nil {
		if isCompositionDispute {
			outcome = "dispute_composition"
		} else if hasConsensus {
			outcome = "consensus_on_error"
		} else if isDispute {
			outcome = "dispute"
		} else if isLowParticipants {
			outcome = "low_participants"
		} else {
			outcome = "generic_error"
		}
		common.SetTraceSpanError(span, result.Error)
	} else {
		span.SetStatus(codes.Ok, "Consensus successful")
	}

	span.SetAttributes(
		attribute.String("consensus.outcome", outcome),
		attribute.Bool("consensus.achieved", hasConsensus),
		attribute.Bool("consensus.low_participants", isLowParticipants),
		attribute.Bool("consensus.dispute", isDispute),
		attribute.Int("participants.total", analysis.totalParticipants),
		attribute.Int("participants.valid", analysis.validParticipants),
	)

	duration := time.Since(startTime).Seconds()
	telemetry.MetricConsensusTotal.WithLabelValues(labels.projectId, labels.networkId, labels.category, outcome, labels.finalityStr, labels.userId, labels.agentName).Inc()
	telemetry.MetricConsensusDuration.WithLabelValues(labels.projectId, labels.networkId, labels.category, outcome, labels.finalityStr, labels.userId, labels.agentName).Observe(duration)
	// Record agreement count histogram when available
	if best != nil && best.Count > 0 {
		telemetry.MetricConsensusAgreementCount.
			WithLabelValues(labels.projectId, labels.networkId, labels.category, labels.finalityStr, labels.userId, labels.agentName).
			Observe(float64(best.Count))
	}
	// Record categorized error counters for failure modes, but only for
	// alert-worthy severities (warning/critical). Deterministic client/execution
	// errors (severity info) are the caller's failure that upstreams merely
	// agreed on (e.g. nonce-too-low on eth_sendRawTransaction broadcast), not a
	// consensus failure — keep them out of the error counter.
	severity := common.ClassifySeverity(result.Error)
	if result.Error != nil && (severity == common.SeverityWarning || severity == common.SeverityCritical) {
		errLabel := "generic_error"
		if isCompositionDispute {
			errLabel = "dispute_composition"
		} else if hasConsensus {
			errLabel = "consensus_on_error"
		} else if isDispute {
			errLabel = "dispute"
		} else if isLowParticipants {
			errLabel = "low_participants"
		}
		telemetry.MetricConsensusErrors.
			WithLabelValues(labels.projectId, labels.networkId, labels.category, errLabel, labels.finalityStr, labels.userId, labels.agentName).
			Inc()
	}
}
