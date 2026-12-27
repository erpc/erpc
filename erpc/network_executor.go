package erpc

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/erpc/erpc/architecture/evm"
	"github.com/erpc/erpc/architecture/svm"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/consensus"
	"github.com/erpc/erpc/failsafe"
	"github.com/erpc/erpc/telemetry"
	"github.com/rs/zerolog"
)

// networkExecutor owns retry / hedge / timeout / consensus
// orchestration for one (method-pattern, finality) match at the
// network scope.
//
// Consensus is referenced opaquely (via the consensusRunner interface)
// so this file does not import consensus/ directly — that avoids a
// circular dependency between erpc/ and consensus/.
type networkExecutor struct {
	cfg     *common.NetworkFailsafeConfig
	logger  *zerolog.Logger
	timeout common.TimeoutFunc

	// consensus is optional. When non-nil, the executor branches into
	// consensus(retry(hedge(slotInner))) per spec §11.2.
	consensus consensusRunner

	method      string
	finalities  []common.DataFinalityState
	commitments []string

	emptyResultAccept []string

	dynamicBlockUnavailableDelay func() time.Duration

	// cacheRecheck re-reads the cache for req; nil when the network has no
	// cache. Used only when Retry.EmptyResultRecheckCache is on and the
	// retry is a data-not-yet-available catch-up (see runRetry).
	cacheRecheck func(ctx context.Context, req *common.NormalizedRequest) (*common.NormalizedResponse, error)
}

// consensusRunner is the minimal interface this package needs from
// consensus.*Consensus. consensus/ will implement Run via its existing
// executor machinery; this file does not import consensus/.
type consensusRunner interface {
	Run(
		ctx context.Context,
		req *common.NormalizedRequest,
		inner func(ctx context.Context, req *common.NormalizedRequest) (*common.NormalizedResponse, error),
	) (*common.NormalizedResponse, error)
	// HasSelector reports whether a pre-round customPolicy selector is
	// configured. The request path skips building selector inputs when false.
	HasSelector() bool
}

// NewNetworkExecutor builds a per-(method, finality) network executor.
func NewNetworkExecutor(
	cfg *common.NetworkFailsafeConfig,
	logger *zerolog.Logger,
	consensus consensusRunner,
	dynamicBlockUnavailableDelay func() time.Duration,
	cacheRecheck func(ctx context.Context, req *common.NormalizedRequest) (*common.NormalizedResponse, error),
) (*networkExecutor, error) {
	if cfg == nil {
		return &networkExecutor{
			method:                       "*",
			logger:                       logger,
			dynamicBlockUnavailableDelay: dynamicBlockUnavailableDelay,
			cacheRecheck:                 cacheRecheck,
		}, nil
	}

	if cfg.CircuitBreaker != nil {
		return nil, common.NewErrFailsafeConfiguration(
			errors.New("circuit breaker does not make sense for network-level requests"),
			map[string]interface{}{"policy": cfg.CircuitBreaker},
		)
	}

	e := &networkExecutor{
		cfg:                          cfg,
		logger:                       logger,
		method:                       cfg.MatchMethod,
		finalities:                   cfg.MatchFinality,
		commitments:                  cfg.MatchCommitment,
		consensus:                    consensus,
		dynamicBlockUnavailableDelay: dynamicBlockUnavailableDelay,
		cacheRecheck:                 cacheRecheck,
	}
	if e.method == "" {
		e.method = "*"
	}
	if cfg.Timeout != nil {
		e.timeout = common.NewTimeoutFunc(logger, cfg.Timeout)
	}
	if cfg.Retry != nil && len(cfg.Retry.EmptyResultAccept) > 0 {
		e.emptyResultAccept = cfg.Retry.EmptyResultAccept
	}
	return e, nil
}

// MatchMethod returns the configured method pattern.
func (e *networkExecutor) MatchMethod() string { return e.method }

// MatchFinality returns the configured finality filter.
func (e *networkExecutor) MatchFinality() []common.DataFinalityState { return e.finalities }

// MatchCommitment returns the configured commitment filter (nil/empty = any).
func (e *networkExecutor) MatchCommitment() []string { return e.commitments }

// Timeout exposes the configured TimeoutFunc (nil when no timeout).
func (e *networkExecutor) Timeout() common.TimeoutFunc { return e.timeout }

// HasTimeout returns whether a timeout policy is configured.
func (e *networkExecutor) HasTimeout() bool { return e != nil && e.timeout != nil }

// HasConsensus returns whether consensus is configured.
func (e *networkExecutor) HasConsensus() bool {
	if e == nil || e.cfg == nil {
		return false
	}
	return e.cfg.Consensus != nil
}

// runsConsensus reports whether Run votes req through the consensus policy.
// The SkipConsensus directive (header `X-ERPC-Skip-Consensus: true`, query
// `?skip-consensus=true`, or `directiveDefaults.skipConsensus: true`) falls
// through to the standard retry+hedge path; retry, hedge, breaker and timeout
// still apply.
//
// A non-idempotent write (e.g. SVM requestAirdrop, EVM eth_sendTransaction and
// stateful filter creation) must never enter consensus: the executor spawns
// maxParticipants slots in parallel, each drawing a DISTINCT upstream, so one
// client call would trigger duplicate side-effects and then dispute the
// distinct results it produced. Signed tx broadcasts (eth_sendRawTransaction,
// sendTransaction, sendRawTransaction) stay consensus-eligible on purpose —
// consensus short-circuits them to the first valid tx hash or signature.
func (e *networkExecutor) runsConsensus(req *common.NormalizedRequest) bool {
	if !e.HasConsensus() || e.consensus == nil {
		return false
	}
	if req != nil {
		if rds := req.Directives(); rds != nil && rds.SkipConsensus {
			return false
		}
		if m, err := req.Method(); err == nil && (evm.IsNonRetryableWriteMethod(m) || svm.IsNonRetryableWriteMethod(m)) {
			return false
		}
	}
	return true
}

// consensusKeepsEmptyAsSlotVote reports whether the selected consensus policy
// opted into empty-outside-retention waiver for this request's method, so a
// consensus-slot hedge must keep an emptyish result as the slot's vote
// (feature §7.1.4). The flag is stamped by consensus.executor once the
// policy for the round is known — only when the waiver can get a block (the
// request's, or a hash lookup's answer block) — before participant hedges run.
func (e *networkExecutor) consensusKeepsEmptyAsSlotVote(req *common.NormalizedRequest) bool {
	if req == nil {
		return false
	}
	return req.ExecState().KeepEmptyConsensusSlot()
}

// EmptyResultAccept returns the operator-configured additive empty-result accept list.
func (e *networkExecutor) EmptyResultAccept() []string {
	if e == nil {
		return nil
	}
	return e.emptyResultAccept
}

// acceptsResult reports whether resp is a complete, acceptable answer for method
// that should end upstream sweeping, hedging, and empty-result retries immediately:
//
//   - ResultPresent (including valid scalar zeros "0x0", "0x", 0, false and all
//     unlisted/unknown methods): ALWAYS accepted.
//   - ResultEmptySet ("[]" on collection methods): accepted for EVM/account
//     range queries (above-Firm EVM range queries are guarded upstream by
//     rangeHeld; eth_getLogs is guarded by logsGate), for block collections when
//     the pinned header proves the block empty (HasVerifiedEmptyBlock, including
//     opaque chains opted in via integrity.trustUnverifiedEmptyBlockHeaders), or
//     when explicitly listed in retry.emptyResultAccept. Solana ledger-history
//     range queries (getBlocks, getBlocksWithLimit, getSignaturesForAddress) are
//     NOT auto-accepted because lagging or shallower nodes can answer "[]".
//   - ResultAbsent ("null" / empty body / "{}" on point-object lookups): accepted
//     only when explicitly listed in retry.emptyResultAccept.
func (e *networkExecutor) acceptsResult(ctx context.Context, method string, resp *common.NormalizedResponse) bool {
	if resp == nil || resp.IsObjectNull(ctx) {
		return false
	}
	if common.IsTxBroadcastMethod(method) {
		jrr, jerr := resp.JsonRpcResponse(ctx)
		return jerr == nil && jrr != nil && common.IsValidTxBroadcastAck(method, jrr.GetResultBytes())
	}
	switch resp.ResultPresence(ctx) {
	case common.ResultPresent:
		return true
	case common.ResultEmptySet:
		if slices.Contains(e.EmptyResultAccept(), method) {
			return true
		}
		if common.IsRangeQueryMethod(method) {
			// Solana getBlocks / getBlocksWithLimit / getSignaturesForAddress can
			// answer "[]" from a node behind the range or missing a `before`
			// cursor; sweep unless explicitly opted in via emptyResultAccept.
			return !svm.IsLedgerRangeMethod(method)
		}
		if common.IsEmptyBlockProvableMethod(method) {
			return common.HasVerifiedEmptyBlock(resp.Request())
		}
		if common.IsBlockCollectionMethod(method) {
			// Per-block collections whose empty [] cannot be proven from
			// transactionsRoot + gasUsed alone (e.g. trace_block on PoW blocks
			// that still emit reward traces) are NOT accepted via the empty-block
			// proof shortcut unless explicitly opted in via emptyResultAccept.
			return false
		}
		return true
	default: // ResultAbsent
		return slices.Contains(e.EmptyResultAccept(), method)
	}
}

// HasHedge returns whether hedge is configured.
func (e *networkExecutor) HasHedge() bool {
	if e == nil || e.cfg == nil {
		return false
	}
	return e.cfg.Hedge != nil && e.cfg.Hedge.MaxCount > 0
}

// HasRetry returns whether retry is configured.
func (e *networkExecutor) HasRetry() bool {
	if e == nil || e.cfg == nil {
		return false
	}
	return e.cfg.Retry != nil && e.cfg.Retry.MaxAttempts > 0
}

// Run applies consensus + retry + hedge + timeout for one network-scope
// request. The caller supplies `tryUpstream` — a function that picks one
// upstream and forwards the request (preflight + Upstream.Forward +
// postflight).
//
// Composition per spec §11.2:
//   - When consensus is configured: consensus(retry(hedge(tryOneUpstream)))
//     where tryOneUpstream picks ONE upstream (via NextUpstream) per slot.
//   - When consensus is NOT configured: retry(hedge(runUpstreamSweep))
//     where runUpstreamSweep tries all upstreams within one execution.
//
// The caller is responsible for providing tryOneUpstream / runUpstreamSweep
// closures that match the integration shape; the executor only orchestrates.
func (e *networkExecutor) Run(
	ctx context.Context,
	req *common.NormalizedRequest,
	tryOneUpstream func(ctx context.Context, req *common.NormalizedRequest) (*common.NormalizedResponse, error),
	runUpstreamSweep func(ctx context.Context, req *common.NormalizedRequest) (*common.NormalizedResponse, error),
) (*common.NormalizedResponse, error) {
	if e == nil {
		return runUpstreamSweep(ctx, req)
	}

	// Apply lifecycle timeout that wraps the entire executor invocation.
	if e.timeout != nil {
		if td := e.timeout(ctx, req); td != nil {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeoutCause(ctx, *td, common.ErrDynamicTimeoutExceeded)
			defer cancel()
		}
	}

	// Consensus branch: each slot is retry(hedge(tryOneUpstream)).
	if e.runsConsensus(req) {
		slotInner := func(slotCtx context.Context, slotReq *common.NormalizedRequest) (*common.NormalizedResponse, error) {
			// No cache recheck inside a consensus slot: a cached answer has
			// no upstream and would be an unattributed vote.
			return e.runRetryHedge(slotCtx, slotReq, tryOneUpstream, true, common.SlotPaceOf(slotCtx), nil)
		}
		return e.consensus.Run(ctx, req, slotInner)
	}

	// Non-consensus branch: retry(hedge(runUpstreamSweep)).
	return e.runRetryHedge(ctx, req, runUpstreamSweep, false, nil, e.cacheRecheckIfEnabled())
}

// cacheRecheckIfEnabled returns the cache re-read hook when the retry policy
// opts in (emptyResultRecheckCache) and the network has a cache; nil otherwise.
func (e *networkExecutor) cacheRecheckIfEnabled() func(ctx context.Context, req *common.NormalizedRequest) (*common.NormalizedResponse, error) {
	if e.cacheRecheck == nil || e.cfg == nil || e.cfg.Retry == nil {
		return nil
	}
	if on := e.cfg.Retry.EmptyResultRecheckCache; on == nil || !*on {
		return nil
	}
	return e.cacheRecheck
}

// runRetryHedge runs retry(hedge(inner)). pace, when set, learns each wait
// with no attempt in flight, so a consensus round can stop waiting for a
// slot that cannot answer before its wait cap.
func (e *networkExecutor) runRetryHedge(
	ctx context.Context,
	req *common.NormalizedRequest,
	inner func(ctx context.Context, req *common.NormalizedRequest) (*common.NormalizedResponse, error),
	consensusSlot bool,
	pace *common.SlotPace,
	cacheRecheck func(ctx context.Context, req *common.NormalizedRequest) (*common.NormalizedResponse, error),
) (*common.NormalizedResponse, error) {
	skipOnRetry := e.cfg != nil && e.cfg.Hedge != nil && e.cfg.Hedge.SkipOnRetry
	maxAttempts := 1
	if e.cfg != nil && e.cfg.Retry != nil && e.cfg.Retry.MaxAttempts > 0 {
		maxAttempts = e.cfg.Retry.MaxAttempts
	}
	hedgeWrapped := func(ctx context.Context, attempt int) (*common.NormalizedResponse, error) {
		if attempt > 0 && skipOnRetry {
			return inner(ctx, req)
		}
		return e.runHedge(ctx, req, inner, consensusSlot, pace, attempt, attempt+1 < maxAttempts)
	}
	return e.runRetry(ctx, req, hedgeWrapped, pace, cacheRecheck)
}

func (e *networkExecutor) runRetry(
	ctx context.Context,
	req *common.NormalizedRequest,
	hedged func(ctx context.Context, attempt int) (*common.NormalizedResponse, error),
	pace *common.SlotPace,
	cacheRecheck func(ctx context.Context, req *common.NormalizedRequest) (*common.NormalizedResponse, error),
) (*common.NormalizedResponse, error) {
	maxAttempts := 1
	if e.cfg != nil && e.cfg.Retry != nil && e.cfg.Retry.MaxAttempts > 0 {
		maxAttempts = e.cfg.Retry.MaxAttempts
	}
	startTime := time.Now()
	st := req.ExecState()

	var bestResp *common.NormalizedResponse
	var lastErr error
	// firstInformativeErr captures the first attempt's error that
	// contains real upstream details (ErrUpstreamsExhausted with
	// children, ErrExecutionException, etc.) — subsequent retry
	// attempts can degenerate into bare ErrNoUpstreamsLeftToSelect
	// which loses that info; the final wrap uses this instead.
	var firstInformativeErr error
	retriesAttempted := 0

	for attempt := 0; attempt < maxAttempts; attempt++ {
		// Bail out early if the lifecycle context has fired — the timeout
		// owns the classification, not retry-exhausted.
		if ctxErr := ctx.Err(); ctxErr != nil {
			cause := context.Cause(ctx)
			if cause != nil {
				return bestResp, cause
			}
			return bestResp, ctxErr
		}

		if attempt > 0 && st != nil {
			st.NetworkRetries.Add(1)
			retriesAttempted++
		}
		if st != nil {
			st.NetworkAttempts.Add(1)
		}

		resp, err := hedged(ctx, attempt)

		// If the lifecycle context fired during the attempt, surface the
		// ctx cause directly instead of wrapping as retry-exhausted.
		if ctxErr := ctx.Err(); ctxErr != nil {
			cause := context.Cause(ctx)
			if cause != nil {
				return bestResp, cause
			}
			return bestResp, ctxErr
		}

		// If this is the last attempt OR shouldRetry says no, return.
		retryReason := ""
		if attempt+1 < maxAttempts {
			retryReason = e.shouldRetryWithReason(ctx, req, resp, err, attempt)
		}
		if attempt+1 >= maxAttempts || retryReason == "" {
			if err != nil && common.HasErrorCode(err, common.ErrCodeEndpointResponseTooLarge) {
				if bestResp != nil {
					req.ClearLastValidResponseIf(bestResp)
					bestResp.Release()
					bestResp = nil
				}
				return nil, err
			}
			if err != nil && retriesAttempted > 0 {
				if bestResp != nil {
					return bestResp, nil
				}
				// Surface the most informative error: if later attempts
				// degenerated into ErrNoUpstreamsLeftToSelect (all
				// previously-tried upstreams were marked consumed),
				// prefer the first attempt's richer error.
				surfaceErr := err
				if common.HasErrorCode(err, common.ErrCodeNoUpstreamsLeftToSelect) && firstInformativeErr != nil {
					surfaceErr = firstInformativeErr
				}
				// eth_sendRawTransaction's execution-reverted and a corroborated
				// client-side exception are the REAL answers — surface the
				// original error instead of wrapping it as retry-exhausted.
				method, _ := req.Method()
				if (strings.EqualFold(method, "eth_sendRawTransaction") &&
					common.HasErrorCode(surfaceErr, common.ErrCodeEndpointExecutionException)) ||
					isCorroboratedClientError(req, surfaceErr) {
					return nil, surfaceErr
				}
				return nil, common.NewErrFailsafeRetryExceeded(common.ScopeNetwork, surfaceErr, &startTime)
			}
			if err == nil && resp != nil && bestResp != nil {
				return pickHigherRankedResponse(ctx, req, bestResp, resp, true), nil
			}
			return resp, err
		}
		// Emit retry-reason metric (operators see WHY a retry fired).
		if req != nil && req.Network() != nil {
			method, _ := req.Method()
			finality := req.Finality(ctx)
			telemetry.MetricNetworkRetryAttemptTotal.WithLabelValues(
				req.Network().ProjectId(),
				req.NetworkLabel(),
				method,
				retryReason,
				finality.String(),
			).Inc()
		}
		lastErr = err
		// Capture the first informative error (anything other than the
		// degenerate ErrNoUpstreamsLeftToSelect / empty exhausted) so
		// later retry attempts can recover specific cause info on the
		// final wrap.
		if firstInformativeErr == nil && err != nil &&
			!common.HasErrorCode(err, common.ErrCodeNoUpstreamsLeftToSelect) {
			firstInformativeErr = err
		}
		// Compute retry delay BEFORE pickHigherRankedResponse may release resp
		// (e.g. when a higher-ranked [] retained from round 1 outranks a null
		// from round 2) so computeDelay inspects the live round outcome.
		d := e.computeDelay(ctx, req, resp, err, attempt)
		if resp != nil {
			bestResp = pickHigherRankedResponse(ctx, req, bestResp, resp, true)
		}

		if d > 0 {
			// Attribute deliberate catch-up waits (data-not-yet-available
			// retries) so operators can see how much retry latency is chain
			// catch-up vs genuine-error failover. The count side is
			// network_retry_attempt_total{reason}; this is the duration side.
			if isDataUnavailableReason(retryReason) && req != nil && req.Network() != nil {
				method, _ := req.Method()
				telemetry.MetricNetworkDataUnavailableWaitSeconds.WithLabelValues(
					req.Network().ProjectId(),
					req.NetworkLabel(),
					method,
					retryReason,
					req.Finality(ctx).String(),
				).Observe(d.Seconds())
			}
			pace.IdleUntil(time.Now().Add(d))
			serr := failsafe.SleepCtx(ctx, d)
			pace.Busy()
			if serr != nil {
				// SleepCtx returns ctx.Err(). Get the cause for typed wrapping.
				if cause := context.Cause(ctx); cause != nil {
					return bestResp, cause
				}
				return bestResp, serr
			}
			// After a catch-up wait, a block-backed cache may hold the data the
			// upstreams lacked a block ago: read it before paying for another
			// sweep. A cached empty or absent value is no better than bestResp,
			// so only a ResultPresent hit ends the retry.
			if cacheRecheck != nil && isDataUnavailableReason(retryReason) {
				if cached, cerr := cacheRecheck(ctx, req); cerr == nil && cached != nil {
					if !cached.IsObjectNull(ctx) && cached.ResultPresence(ctx) == common.ResultPresent {
						if bestResp != nil {
							req.ClearLastValidResponseIf(bestResp)
							bestResp.Release()
						}
						return cached, nil
					}
					cached.Release()
				}
			}
		}
	}

	if lastErr != nil {
		if bestResp != nil {
			return bestResp, nil
		}
		return nil, common.NewErrFailsafeRetryExceeded(common.ScopeNetwork, lastErr, &startTime)
	}
	return bestResp, nil
}

// shouldRetry decides whether a (resp, err) outcome from `inner` should
// trigger another retry attempt. Returning true causes the caller to
// emit a `network_retry_attempt_total{reason}` metric.
func (e *networkExecutor) shouldRetry(req *common.NormalizedRequest, resp *common.NormalizedResponse, err error, attempt int) bool {
	return e.shouldRetryWithReason(context.Background(), req, resp, err, attempt) != ""
}

// spentAnswer reports whether an outcome with err is req's answer under
// the refusal rule (spec §6.4): the request is spent, and err is none or
// missing data.
func spentAnswer(req *common.NormalizedRequest, err error) bool {
	return req != nil && req.HeadRefusal().Spent() && (err == nil || common.HasErrorCode(err, common.ErrCodeEndpointMissingData))
}

// dataUnavailableCapReached reports whether the EmptyResultMaxAttempts cap — the
// single bound on retries when the requested data simply isn't on the upstream yet
// (empty/missing-data point-lookups, pending tx-lookups, and
// ErrUpstreamBlockUnavailable) — has been reached. It is intentionally separate
// from MaxAttempts, which governs genuine-error failover.
func (e *networkExecutor) dataUnavailableCapReached(attempt int) bool {
	if e.cfg == nil || e.cfg.Retry == nil {
		return false
	}
	limit := e.cfg.Retry.EmptyResultMaxAttempts
	return limit > 0 && attempt+1 >= limit
}

// blockSkipsAllFinal reports whether every cause of err is a block-availability
// skip the gate judged final: it wraps those in ErrUpstreamRequestSkipped (see
// handleBlockSkip). Waiting cannot change such a round, so retrying it only
// repeats the same skips.
func blockSkipsAllFinal(err error) bool {
	causes := []error{err}
	if ue, ok := err.(*common.ErrUpstreamsExhausted); ok {
		causes = ue.Errors()
	}
	for _, c := range causes {
		if !common.HasErrorCode(c, common.ErrCodeUpstreamRequestSkipped) ||
			!common.HasErrorCode(c, common.ErrCodeUpstreamBlockUnavailable) {
			return false
		}
	}
	return len(causes) > 0
}

// pickHigherRankedResponse selects the richer response by ResultPresence.Rank
// (Present > EmptySet > Absent) and safely releases whichever response is
// discarded when it is not borrowed by req.LastValidResponse. When replaceOnTie
// is true (across retry rounds), a newer equal-rank response replaces prev so
// refreshed responses (e.g. RetryPending) stay current; when false (within a
// single sweep), prev is kept on tie to match NormalizedRequest.SetLastValidResponse.
func pickHigherRankedResponse(ctx context.Context, req *common.NormalizedRequest, prev, next *common.NormalizedResponse, replaceOnTie bool) *common.NormalizedResponse {
	if next == nil || next.IsObjectNull(ctx) {
		return prev
	}
	if prev == nil || prev.IsObjectNull(ctx) {
		return next
	}
	if prev == next {
		return prev
	}
	nextRank := next.ResultPresence(ctx).Rank()
	prevRank := prev.ResultPresence(ctx).Rank()
	if nextRank > prevRank || (replaceOnTie && nextRank == prevRank) {
		if req == nil || req.LastValidResponse() != prev {
			prev.Release()
		}
		return next
	}
	if req == nil || req.LastValidResponse() != next {
		next.Release()
	}
	return prev
}

// isRetryableNonMissingPeerErr reports whether err is a transient peer failure
// (e.g. 503, timeout, transport error) that NextUpstream can re-select on a
// subsequent retry round, rather than missing data or a per-upstream terminal
// verdict (unsupported/ignored method, pre-dispatch skip, cancellation,
// client-side exception, or an error not retryable toward the upstream such as
// a gas-cap/nonce execution exception or capacity/auth/billing rejection).
func isRetryableNonMissingPeerErr(err error) bool {
	if err == nil {
		return false
	}
	return !common.HasErrorCode(err, common.ErrCodeEndpointMissingData) &&
		!common.HasErrorCode(err, common.ErrCodeEndpointUnsupported) &&
		!common.HasErrorCode(err, common.ErrCodeUpstreamMethodIgnored) &&
		!common.HasErrorCode(err, common.ErrCodeUpstreamRequestSkipped) &&
		!common.HasErrorCode(err, common.ErrCodeEndpointRequestCanceled) &&
		!common.HasErrorCode(err, common.ErrCodeEndpointClientSideException) &&
		common.IsRetryableTowardNetwork(err) &&
		common.IsRetryableTowardsUpstream(err)
}

// classifyExhaustedCauses partitions an ErrUpstreamsExhausted's per-upstream
// causes into whether any non-missing-data peer suffered a retryable failure
// (e.g. 503, 429, timeout) versus whether any peer returned missing-data (and
// whether every missing-data verdict was permanent). Method-unsupported,
// method-ignored, and pre-dispatch skipped peers are treated as non-retryable
// verdicts rather than transient peer failures.
func classifyExhaustedCauses(ue *common.ErrUpstreamsExhausted) (hasRetryablePeerErr, hasMissing, allMissingPermanent bool) {
	allMissingPermanent = true
	for _, c := range ue.Errors() {
		if common.HasErrorCode(c, common.ErrCodeEndpointMissingData) {
			hasMissing = true
			if !common.IsPermanentlyMissingData(c) {
				allMissingPermanent = false
			}
			continue
		}
		if isRetryableNonMissingPeerErr(c) {
			hasRetryablePeerErr = true
		}
	}
	return hasRetryablePeerErr, hasMissing, allMissingPermanent
}

// isConfirmedFinalized reports whether the request targets data proven to be
// finalized on chain (not merely requested with Solana finalized commitment
// ahead of the rooted tip).
func isConfirmedFinalized(ctx context.Context, req *common.NormalizedRequest) bool {
	if req == nil || req.Finality(ctx) != common.DataFinalityStateFinalized {
		return false
	}
	if n := req.Network(); n != nil && n.Architecture() == common.ArchitectureSvm {
		return svm.IsSlotProvenRooted(ctx, n, req)
	}
	return true
}

// isCorroboratedClientError reports whether err is a non-compat client-side
// exception that at least two distinct upstreams have already returned for req.
func isCorroboratedClientError(req *common.NormalizedRequest, err error) bool {
	return err != nil &&
		common.HasErrorCode(err, common.ErrCodeEndpointClientSideException) &&
		!common.IsExplicitlyRetryableTowardNetwork(err) &&
		req != nil && req.HasCorroboratedClientError()
}

// shouldRetryWithReason returns the reason for retrying, or "" if no
// retry should fire. The reason becomes the `reason` label of the
// retry metric so operators can see which retry-path is busy.
func (e *networkExecutor) shouldRetryWithReason(ctx context.Context, req *common.NormalizedRequest, resp *common.NormalizedResponse, err error, attempt int) string {
	if err == nil && resp == nil {
		return ""
	}
	if req != nil && req.IsCompositeRequest() {
		return ""
	}
	// The refusal rule allows one retryable miss for a band block and none
	// for a future one (spec §6.4); a spent request's empty or missing
	// answer is its answer.
	if spentAnswer(req, err) {
		return ""
	}
	isFinalized := isConfirmedFinalized(ctx, req)
	if err != nil {
		// Every upstream already gave a final answer (e.g. each rejected a
		// transaction): another round would select no upstream, only wait.
		if req != nil && req.AllUpstreamsFailedPermanently() {
			return ""
		}
		if isCorroboratedClientError(req, err) {
			return ""
		}
		if blockSkipsAllFinal(err) {
			return ""
		}
		if common.HasRetryableBlockUnavailable(err) {
			if e.dataUnavailableCapReached(attempt) {
				return ""
			}
			return "block_unavailable"
		}
		if common.HasErrorCode(err, common.ErrCodeUpstreamsExhausted) {
			// ErrUpstreamsExhausted must be evaluated BEFORE single-cause checks
			// (ErrCodeEndpointExecutionException, ErrCodeEndpointMissingData):
			// HasErrorCode and DeepSearch descend into the bundle's children, so
			// a per-upstream terminal execution exception that only sets
			// retryableTowardNetwork=true for in-sweep failover (e.g. OutOfGas,
			// gas exceeds provider limit, -38026) would otherwise trigger
			// post-sweep network retries even though that peer cannot be
			// re-selected.
			//
			// Partition the per-upstream causes cleanly:
			//  1. If any non-missing-data peer suffered a transient failure that
			//     NextUpstream can actually re-select (e.g. 503, timeout), retry
			//     immediately as "retryable_error" — never let another peer's
			//     missing-data verdict suppress retrying a failed peer.
			//  2. If no peer had a retryable failure and at least one returned
			//     missing-data, apply the missing-data catch-up rule (skip finalized
			//     unless SVM -32014 indexing-in-progress; skip permanent missing-data;
			//     enforce RetryEmpty and dataUnavailableCapReached).
			//  3. If no peer had a retryable failure and none returned missing-data
			//     (e.g. all upstreams returned per-upstream terminal verdicts such
			//     as OutOfGas, -38026, unsupported, or client-side exceptions), no
			//     upstream can be re-selected — stop retrying.
			var ue *common.ErrUpstreamsExhausted
			if errors.As(err, &ue) {
				hasRetryablePeerErr, hasMissing, allMissingPermanent := classifyExhaustedCauses(ue)
				if hasRetryablePeerErr {
					return "retryable_error"
				}
				if hasMissing {
					indexingInProgress := req != nil && req.Network() != nil &&
						req.Network().Architecture() == common.ArchitectureSvm &&
						svm.IsBlockStatusNotAvailableYet(err)
					if !e.runsConsensus(req) && isFinalized && !indexingInProgress {
						return ""
					}
					if req != nil {
						if rds := req.Directives(); rds != nil && !rds.RetryEmpty {
							return ""
						}
					}
					if allMissingPermanent {
						return ""
					}
					if e.dataUnavailableCapReached(attempt) {
						return ""
					}
					return "missing_data"
				}
				return ""
			}
		}
		if common.HasErrorCode(err, common.ErrCodeEndpointExecutionException) {
			if common.IsRetryableExecutionException(err) {
				return "execution_exception_retryable"
			}
			return ""
		}
		if common.HasErrorCode(err, common.ErrCodeEndpointMissingData) {
			// A permanently-absent slot (skipped/authoritative) will not appear
			// on a wait-and-retry — surface it now.
			if common.IsPermanentlyMissingData(err) {
				return ""
			}
			// Respect RetryEmpty=false universally (including consensus slots)
			// so tip-polling MissingData (-32004) does not waste retry rounds
			// or wrap in ErrFailsafeRetryExceeded when RetryEmpty is disabled.
			if req != nil {
				if rds := req.Directives(); rds != nil && !rds.RetryEmpty {
					return ""
				}
			}
			// On non-consensus sweeps every upstream was already tried once:
			// skip delayed re-sweeps when finalized (except SVM -32014 indexing-
			// in-progress). In a consensus slot (oneUpstreamOnly) with
			// RetryEmpty=true, allow rotating to another upstream on transient
			// MissingData even when finalized.
			if !e.runsConsensus(req) {
				indexingInProgress := req != nil && req.Network() != nil &&
					req.Network().Architecture() == common.ArchitectureSvm &&
					svm.IsBlockStatusNotAvailableYet(err)
				if isFinalized && !indexingInProgress {
					return ""
				}
			}
			if e.dataUnavailableCapReached(attempt) {
				return ""
			}
			return "missing_data"
		}
		if common.IsRetryableTowardNetwork(err) {
			return "retryable_error"
		}
		return ""
	}

	// resp != nil case — directive-based retry on unaccepted non-present
	// results and pending transactions.
	if resp == nil || resp.IsObjectNull(ctx) {
		return ""
	}
	if req == nil {
		return ""
	}
	rds := req.Directives()

	// RetryEmpty directive on unaccepted ResultAbsent / ResultEmptySet responses.
	if rds != nil && rds.RetryEmpty {
		method, _ := req.Method()
		if !e.acceptsResult(ctx, method, resp) {
			// Finalized non-consensus requests (including requests that
			// bypassed consensus via X-ERPC-Skip-Consensus) already swept every
			// selectable upstream + fallback tier once; never sleep blockTime to re-ask.
			if !e.runsConsensus(req) && isFinalized {
				return ""
			}
			// Respect the shared "data not available yet" cap.
			if e.dataUnavailableCapReached(attempt) {
				return ""
			}
			if answeredNull(req, e.runsConsensus(req)) || evm.EmptyResultBeyondConfidence(ctx, req) {
				return ""
			}
			return "empty_result"
		}
	}

	// RetryPending directive on tx-lookup methods retries to fish a
	// fresh upstream that has the tx confirmed.
	if rds != nil && rds.RetryPending {
		method, _ := req.Method()
		switch method {
		case "eth_getTransactionReceipt",
			"eth_getTransactionByHash",
			"eth_getTransactionByBlockHashAndIndex",
			"eth_getTransactionByBlockNumberAndIndex":
			if e.dataUnavailableCapReached(attempt) {
				return ""
			}
			return "pending_tx"
		}
	}

	return ""
}

// isDataUnavailableReason reports whether a retry reason is a "block not on the
// upstream yet" catch-up wait rather than genuine-error failover. These are
// exactly the reasons that take computeDelay's block-time-relative delay path
// (isBlockUnavailable || isEmptyResult); their wall-clock cost is attributed to
// chain catch-up via network_data_unavailable_wait_seconds. pending_tx is
// deliberately excluded — it retries on exponential backoff, not the block-time
// catch-up delay, so recording it here would mislabel backoff as catch-up.
func isDataUnavailableReason(reason string) bool {
	switch reason {
	case "block_unavailable", "empty_result", "missing_data":
		return true
	default:
		return false
	}
}

func (e *networkExecutor) computeDelay(ctx context.Context, req *common.NormalizedRequest, resp *common.NormalizedResponse, err error, attempt int) time.Duration {
	if e.cfg == nil || e.cfg.Retry == nil {
		return 0
	}
	cfg := e.cfg.Retry
	// "Data not yet available" retries — an unfinalized block/tx the upstream
	// hasn't indexed yet (ErrUpstreamBlockUnavailable, ErrEndpointMissingData,
	// or an unaccepted ResultAbsent/ResultEmptySet) — wait about one block before
	// retrying. Finalized data never takes a block-time catch-up sleep.
	isFinalized := isConfirmedFinalized(ctx, req)
	indexingInProgress := req != nil && req.Network() != nil &&
		req.Network().Architecture() == common.ArchitectureSvm &&
		svm.IsBlockStatusNotAvailableYet(err)
	isBlockUnavailable := common.HasRetryableBlockUnavailable(err)
	method, _ := req.Method()
	isMissingDataErr := false
	if err != nil && common.HasErrorCode(err, common.ErrCodeEndpointMissingData) {
		var ue *common.ErrUpstreamsExhausted
		if errors.As(err, &ue) {
			hasRetryablePeerErr, hasMissing, _ := classifyExhaustedCauses(ue)
			isMissingDataErr = hasMissing && !hasRetryablePeerErr
		} else {
			isMissingDataErr = true
		}
	}
	isEmptyResult := (resp != nil && !resp.IsObjectNull(ctx) && !e.acceptsResult(ctx, method, resp)) || isMissingDataErr
	if (!isFinalized || indexingInProgress) && (isBlockUnavailable || isEmptyResult) {
		if e.dynamicBlockUnavailableDelay != nil {
			if d := e.dynamicBlockUnavailableDelay(); d > 0 {
				return d
			}
		}
		// Single fixed fallback before the block-time estimate warms up — covers
		// both empty/missing-data and block-unavailable (same root cause).
		if ed := cfg.EmptyResultDelay.Duration(); ed > 0 {
			return ed
		}
	}
	// Default: exponential backoff for genuine retryable errors, using the real
	// 0-based attempt index (attempt 0 = first retry).
	return failsafe.ComputeBackoff(cfg, attempt)
}

func (e *networkExecutor) runHedge(
	ctx context.Context,
	req *common.NormalizedRequest,
	inner func(ctx context.Context, req *common.NormalizedRequest) (*common.NormalizedResponse, error),
	consensusSlot bool,
	pace *common.SlotPace,
	attempt int,
	hasMoreRetries bool,
) (*common.NormalizedResponse, error) {
	if e.cfg == nil || e.cfg.Hedge == nil || e.cfg.Hedge.MaxCount <= 0 {
		return inner(ctx, req)
	}
	if req != nil && req.IsCompositeRequest() {
		return inner(ctx, req)
	}
	// Write methods are not safe to hedge (non-idempotent broadcasts cause
	// duplicate side-effects). eth_sendRawTransaction has its own consensus
	// fan-out elsewhere. SVM names are bare (sendTransaction, requestAirdrop),
	// so both architecture sets are checked.
	if req != nil {
		if m, _ := req.Method(); m != "" && (evm.IsNonRetryableWriteMethod(m) || svm.IsNonRetryableWriteMethod(m)) {
			return inner(ctx, req)
		}
	}

	// Hedge delay is the unified AdaptiveDuration — scalar Base for fixed
	// delays, Quantile for adaptive timing, Min/Max for floor/ceiling.
	// ResolveForRequest looks up per-method latency via the network's
	// QuantileTracker; returns Base alone when no data is available
	// (cold start, no quantile, or no network on the request). Resolved
	// once, so every fire reads the same delay.
	delay := e.cfg.Hedge.Delay.ResolveForRequest(req)
	delayFn := func(int) time.Duration {
		return delay
	}
	skipTags := e.cfg.Hedge.SkipTags
	wrapInner := func(hctx context.Context) (*common.NormalizedResponse, error) {
		if failsafe.HedgeAttemptIndex(hctx) > 0 && len(skipTags) > 0 {
			hctx = common.WithHedgeSkipTags(hctx, skipTags)
		}
		return inner(hctx, req)
	}
	// A consensus slot casts one vote. The race returned its kept or last
	// leg's answer, often a leg that re-asked another seat's failing
	// upstream or found none left: that replaced this seat's own answer,
	// and a tie's verdict then hung on which leg finished last. The slot
	// never votes below the best answer it got, ranked as the round ranks
	// votes (consensus.SlotVoteRank): the earliest on a tie, the race's
	// answer over an equal one.
	var (
		vote        *common.NormalizedResponse
		voteErr     error
		voteRank    int
		voted       bool
		lastRealErr error
	)
	keep := func(r *common.NormalizedResponse, err error) bool {
		if consensusSlot {
			if rank := consensus.SlotVoteRank(ctx, r, err); !voted || rank > voteRank {
				vote, voteErr, voteRank, voted = r, err, rank, true
			}
		} else if err != nil && !common.HasErrorCode(err, common.ErrCodeNoUpstreamsLeftToSelect) {
			lastRealErr = err
		}
		kept := false
		defer func() {
			if !kept || r == nil || r.Upstream() == nil {
				return
			}
			// Record the hedge-race winner. Operators use this to
			// detect skew: is one upstream consistently winning hedges?
			if req == nil || req.Network() == nil {
				return
			}
			method, _ := req.Method()
			finality := req.Finality(ctx)
			telemetry.MetricNetworkHedgeWinnerTotal.WithLabelValues(
				req.Network().ProjectId(),
				req.NetworkLabel(),
				r.Upstream().Id(),
				method,
				finality.String(),
			).Inc()
		}()
		// An eth_getBlockByNumber above Latest, unpinned, that the refusal
		// rule spent has its answer, its null or missing data included
		// (spec §6.4 band): no sibling hedge is waited for. Kept waiting,
		// it answered a hedge delay late (optimism: 500 ms).
		if v := req.HeadRefusal(); spentAnswer(req, err) && v.Unannounced() && evm.AnswersAtOnce(req) {
			if err != nil || (r != nil && r.ResultPresence(ctx) != common.ResultPresent) {
				kept = true
				return true
			}
		}
		if err != nil {
			// No sibling can select an upstream any more, or two distinct
			// upstreams already corroborated a client-side exception: end the
			// race now instead of waiting for remaining hedge timers.
			if (req != nil && req.AllUpstreamsFailedPermanently()) || isCorroboratedClientError(req, err) {
				kept = true
				return true
			}
			// ErrNoUpstreamsLeftToSelect: this fan-out exhausted its share —
			// terminal for this leg, but the race continues if siblings have
			// not yet returned. Same applies for an empty ErrUpstreamsExhausted
			// (no upstreams ever tried) — treat as "this leg is done, but
			// siblings might still produce a result".
			if common.HasErrorCode(err, common.ErrCodeNoUpstreamsLeftToSelect) {
				return false
			}
			if uxe, ok := err.(*common.ErrUpstreamsExhausted); ok {
				if uxe.Upstreams() == nil || len(uxe.Upstreams()) == 0 {
					return false
				}
			}
			// Underlying-retryable wrapped errors (e.g. ErrUpstreamsExhausted
			// wrapping a 5xx) should continue racing for a healthier sibling.
			kept = !common.IsRetryableTowardNetwork(err)
			return kept
		}
		if r == nil || r.IsObjectNull(ctx) {
			return false
		}
		// Reject unaccepted non-present results without cancelling usable siblings.
		// Consensus slots keep a non-present vote only when the selected policy
		// opts into waiveAgreementOnEmptyOutsideRetention and the method
		// has block evidence the waiver can prove.
		method, _ := req.Method()
		if common.IsTxBroadcastMethod(method) {
			jrr, jerr := r.JsonRpcResponse(ctx)
			if jerr != nil || jrr == nil || !common.IsValidTxBroadcastAck(method, jrr.GetResultBytes()) {
				return false
			}
		}
		if r.ResultPresence(ctx) != common.ResultPresent {
			if consensusSlot && e.consensusKeepsEmptyAsSlotVote(req) {
				kept = true
				return true
			}
			if !e.acceptsResult(ctx, method, r) && !answeredNull(req, consensusSlot) {
				return false
			}
		}
		kept = true
		return true
	}
	release := func(r *common.NormalizedResponse) {
		if r != nil {
			req.ClearLastValidResponseIf(r)
			r.Release()
		}
	}
	hooks := failsafe.HedgeHooks{
		OnFire: func(fireIdx int, d time.Duration) {
			pace.Busy()
			if st := req.ExecState(); st != nil {
				// Each hedge fire is an extra inner invocation at the
				// network scope: counts as both an attempt and a hedge.
				// Totals (Snapshot.Attempts / Hedges) sum across scopes.
				st.NetworkAttempts.Add(1)
				st.NetworkHedges.Add(1)
			}
		},
		OnIdle: pace.IdleUntil,
	}
	if !consensusSlot {
		stopOnFastFailure := e.cfg.Hedge.StopOnFastFailure
		hooks.StopWhenIdle = func(r any, err error) bool {
			// When a single upstream returns a generic client-side exception and
			// an outer retry will probe a second upstream, hand off immediately
			// instead of sleeping for the hedge timer.
			if err != nil &&
				common.HasErrorCode(err, common.ErrCodeEndpointClientSideException) &&
				!common.IsExplicitlyRetryableTowardNetwork(err) &&
				hasMoreRetries && e.shouldRetryWithReason(ctx, req, nil, err, attempt) != "" {
				return true
			}
			if !stopOnFastFailure {
				return false
			}
			// Gate idle exit strictly on explicit completed-sweep outcomes so an
			// early mid-sweep error cannot skip a scheduled recovery hedge.
			if nr, _ := r.(*common.NormalizedResponse); err == nil && nr != nil {
				// A non-nil response reaching StopWhenIdle was declined by keep()
				// (e.g. an inconclusive null-tx-lookup where another upstream
				// transiently errored or NullTxLookupOn is false). Keep the
				// scheduled recovery hedge unless answeredNull settled the
				// lookup or an outer retry is guaranteed to take over.
				if !answeredNull(req, consensusSlot) &&
					(!hasMoreRetries || e.shouldRetryWithReason(ctx, req, nr, nil, attempt) == "") {
					return false
				}
				return true
			}
			if uxe, ok := err.(*common.ErrUpstreamsExhausted); ok && len(uxe.Upstreams()) > 0 {
				// For retryable exhausted sweeps (e.g. a fast transient 503), only
				// skip the scheduled recovery hedge when an outer retry attempt is
				// guaranteed to take over or every selectable upstream (plus any
				// tried fallback and untried fallback escape candidates) has
				// already failed permanently; non-retryable exhausted sweeps can
				// exit immediately.
				if common.IsRetryableTowardNetwork(err) &&
					!allUpstreamsExhaustedPermanently(ctx, req, uxe) &&
					(!hasMoreRetries || e.shouldRetryWithReason(ctx, req, nil, err, attempt) == "") {
					return false
				}
				return true
			}
			return false
		}
	}
	resp, err := failsafe.RunHedged[*common.NormalizedResponse](
		ctx, e.cfg.Hedge.MaxCount, delayFn, wrapInner, keep, release, hooks,
	)
	if consensusSlot && voted && ctx.Err() == nil && consensus.SlotVoteRank(ctx, resp, err) < voteRank {
		if resp != nil {
			resp.Release()
		}
		return vote, voteErr
	}
	if !consensusSlot && resp == nil && common.HasErrorCode(err, common.ErrCodeNoUpstreamsLeftToSelect) && lastRealErr != nil {
		return nil, lastRealErr
	}
	return resp, err
}

// answeredNull reports whether req's empty result ends its hedge race: a
// transaction lookup whose integrity enables integrity.NullTxLookup
// (evm.NullTxLookupOn), outside a consensus slot, that every upstream it may
// select answered empty, the answer itself (spec §6.4 null tx lookup). An
// upstream still in flight in a sibling leg, or one that failed
// transiently, may hold what the others lack, so the race waits for it.
// Held for the hedge, every null waited a hedge delay and a second sweep for
// a transaction that a block or mempool rarely brought within it.
func answeredNull(req *common.NormalizedRequest, consensusSlot bool) bool {
	return !consensusSlot && (req.NullTxSettled() || req.EveryUpstreamAnsweredEmpty()) && evm.NullTxLookupOn(req.Network(), req)
}

func allUpstreamsExhaustedPermanently(ctx context.Context, req *common.NormalizedRequest, uxe *common.ErrUpstreamsExhausted) bool {
	if !req.AllUpstreamsFailedPermanently() {
		return false
	}
	if uxe != nil {
		for _, ue := range uxe.Errors() {
			if ue == nil {
				continue
			}
			permanent := !common.IsRetryableTowardsUpstream(ue) ||
				common.HasErrorCode(ue, common.ErrCodeEndpointClientSideException) ||
				common.IsPermanentlyMissingData(ue)
			if !permanent {
				return false
			}
		}
	}
	return !hasUntriedFallbackEscape(ctx, req)
}

func hasUntriedFallbackEscape(ctx context.Context, req *common.NormalizedRequest) bool {
	if req == nil || req.EscalatedToFallbacks() {
		return false
	}
	net, ok := req.Network().(*Network)
	if !ok || net == nil || net.upstreamsRegistry == nil {
		return false
	}
	method, _ := req.Method()
	var selector string
	if d := req.Directives(); d != nil {
		selector = d.UseUpstream
	}
	for _, fb := range net.upstreamsRegistry.GetFallbackEscapeUpstreams(ctx, net.networkId, method, req.Finality(ctx)) {
		if selector != "" {
			if matches, _ := common.UpstreamMatchesSelector(selector, fb); !matches {
				continue
			}
		}
		if _, tried := req.ErrorsByUpstream.Load(fb); !tried {
			return true
		}
	}
	return false
}
