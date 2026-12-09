package erpc

import (
	"bytes"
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
) (*networkExecutor, error) {
	if cfg == nil {
		return &networkExecutor{
			method:                       "*",
			logger:                       logger,
			emptyResultAccept:            common.DefaultEmptyResultAccept(),
			dynamicBlockUnavailableDelay: dynamicBlockUnavailableDelay,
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
	}
	if e.method == "" {
		e.method = "*"
	}
	if cfg.Timeout != nil {
		e.timeout = common.NewTimeoutFunc(logger, cfg.Timeout)
	}
	if cfg.Retry != nil && cfg.Retry.EmptyResultAccept != nil {
		e.emptyResultAccept = cfg.Retry.EmptyResultAccept
	} else {
		e.emptyResultAccept = common.DefaultEmptyResultAccept()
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
// A single-dispatch write (requestAirdrop) must never enter consensus: the
// executor spawns maxParticipants slots in parallel, each drawing a
// DISTINCT upstream, so one client call would mint once per participant and
// then report a dispute over the signatures it just created. Falling
// through to retry(hedge(sweep)) keeps the single-dispatch guard that the
// hedge gate and the SVM post-forward write guard already enforce.
// Tx broadcasts stay consensus-eligible on purpose — consensus
// short-circuits them to the first valid signature.
func (e *networkExecutor) runsConsensus(req *common.NormalizedRequest) bool {
	if !e.HasConsensus() || e.consensus == nil {
		return false
	}
	if rds := req.Directives(); rds != nil && rds.SkipConsensus {
		return false
	}
	m, err := req.Method()
	return err != nil || !svm.IsSingleDispatchWriteMethod(m)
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

// EmptyResultAccept returns the configured empty-result accept list.
func (e *networkExecutor) EmptyResultAccept() []string {
	if e == nil {
		return common.DefaultEmptyResultAccept()
	}
	return e.emptyResultAccept
}

// acceptsEmptyResult reports whether resp, an empty answer of method, is the
// request's answer: method is in the accept list, or, while no explicit list
// replaced the default, the pinned header proves the block empty.
func (e *networkExecutor) acceptsEmptyResult(method string, resp *common.NormalizedResponse) bool {
	if slices.Contains(e.EmptyResultAccept(), method) {
		return true
	}
	if !emptyForEmptyBlock(method) ||
		(e != nil && e.cfg != nil && e.cfg.Retry != nil && e.cfg.Retry.EmptyResultAccept != nil) {
		return false
	}
	return isEmptyArray(resp) && evm.HasVerifiedEmptyBlock(resp.Request())
}

// emptyForEmptyBlock reports whether method, asked by block number, answers
// an empty array for a block with no transactions.
func emptyForEmptyBlock(method string) bool {
	return method == "debug_traceBlockByNumber" || method == "eth_getBlockReceipts"
}

func isEmptyArray(resp *common.NormalizedResponse) bool {
	if resp == nil {
		return false
	}
	jrr, err := resp.JsonRpcResponse()
	if err != nil || jrr == nil {
		return false
	}
	result := jrr.GetResultBytes()
	if len(result) == 0 {
		var buf bytes.Buffer
		if _, err := jrr.WriteResultTo(&buf, false); err != nil {
			return false
		}
		result = buf.Bytes()
	}
	result = bytes.Trim(result, " \t\r\n")
	return len(result) >= 2 && result[0] == '[' && result[len(result)-1] == ']' &&
		len(bytes.Trim(result[1:len(result)-1], " \t\r\n")) == 0
}

func isEmptyNetworkResult(method string, resp *common.NormalizedResponse) bool {
	return resp.IsResultEmptyish() || (emptyForEmptyBlock(method) && isEmptyArray(resp))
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
			return e.runRetryHedge(slotCtx, slotReq, tryOneUpstream, true, common.SlotPaceOf(slotCtx))
		}
		return e.consensus.Run(ctx, req, slotInner)
	}

	// Non-consensus branch: retry(hedge(runUpstreamSweep)).
	return e.runRetryHedge(ctx, req, runUpstreamSweep, false, nil)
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
	return e.runRetry(ctx, req, hedgeWrapped, pace)
}

func (e *networkExecutor) runRetry(
	ctx context.Context,
	req *common.NormalizedRequest,
	hedged func(ctx context.Context, attempt int) (*common.NormalizedResponse, error),
	pace *common.SlotPace,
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
			retryReason = e.shouldRetryWithReason(req, resp, err, attempt)
		}
		if attempt+1 >= maxAttempts || retryReason == "" {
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
		if resp != nil {
			if bestResp != nil {
				bestResp.Release()
			}
			bestResp = resp
		}

		d := e.computeDelay(req, resp, err, attempt)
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
	return e.shouldRetryWithReason(req, resp, err, attempt) != ""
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
func (e *networkExecutor) shouldRetryWithReason(req *common.NormalizedRequest, resp *common.NormalizedResponse, err error, attempt int) string {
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
	if err != nil {
		// Every upstream already gave a final answer (e.g. each rejected a
		// transaction): another round would select no upstream, only wait.
		if req != nil && req.AllUpstreamsFailedPermanently() {
			return ""
		}
		if isCorroboratedClientError(req, err) {
			return ""
		}
		if common.HasErrorCode(err, common.ErrCodeEndpointExecutionException) {
			if common.IsRetryableExecutionException(err) {
				return "execution_exception_retryable"
			}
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
			// ErrUpstreamsExhausted must be checked before ErrCodeEndpointMissingData:
			// HasErrorCode walks the cause chain and returns true for exhausted errors
			// where all upstreams returned missing-data, so it would match the block
			// below and hit the RetryEmpty gate — which should not apply here.
			// When ALL causes are missing-data (every provider returns -32004 because
			// the block isn't indexed yet), retry with delay so the block has time to
			// be indexed.
			if ue, ok := err.(*common.ErrUpstreamsExhausted); ok {
				causes := ue.Errors()
				allMissing := len(causes) > 0
				for _, c := range causes {
					if !common.HasErrorCode(c, common.ErrCodeEndpointMissingData) {
						allMissing = false
						break
					}
				}
				if allMissing {
					if req != nil {
						if rds := req.Directives(); rds != nil && !rds.RetryEmpty {
							return ""
						}
					}
					// A time-delayed re-sweep only helps data that will *appear*
					// later (a not-yet-indexed block as the tip advances). When
					// every provider reports the slot permanently skipped/absent
					// (SVM -32007/-32009), the cross-provider sweep already ran and
					// waiting cannot change the verdict — surface it now instead of
					// burning another retry round.
					permanent := true
					for _, c := range causes {
						if !common.IsPermanentlyMissingData(c) {
							permanent = false
							break
						}
					}
					if permanent {
						return ""
					}
					if e.dataUnavailableCapReached(attempt) {
						return ""
					}
					return "missing_data"
				}
			}
		}
		if common.HasErrorCode(err, common.ErrCodeEndpointMissingData) {
			// MissingData = "the upstream doesn't have this data".
			// Respect the EXPLICIT RetryEmpty=false directive (caller
			// said "don't retry"). When the directive is unset, retry
			// — another upstream may have the data.
			if req != nil {
				if rds := req.Directives(); rds != nil && !rds.RetryEmpty {
					return ""
				}
			}
			// A permanently-absent slot (skipped/authoritative) will not appear
			// on a wait-and-retry — surface it now.
			if common.IsPermanentlyMissingData(err) {
				return ""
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

	// resp != nil case — directive-based retry on empty results and pending
	// transactions.
	if resp == nil || resp.IsObjectNull() {
		return ""
	}
	if req == nil {
		return ""
	}
	rds := req.Directives()

	// RetryEmpty directive on emptyish responses.
	if rds != nil && rds.RetryEmpty {
		method, _ := req.Method()
		if isEmptyNetworkResult(method, resp) {
			// Respect the shared "data not available yet" cap.
			if e.dataUnavailableCapReached(attempt) {
				return ""
			}
			if e.acceptsEmptyResult(method, resp) || answeredNull(req, e.HasConsensus()) {
				return ""
			}
			return "empty_result"
		}
	}

	// RetryPending tries another upstream only while a transaction lookup
	// has no inclusion block. A confirmed response must finish immediately.
	if rds != nil && rds.RetryPending {
		method, _ := req.Method()
		switch method {
		case "eth_getTransactionReceipt",
			"eth_getTransactionByHash",
			"eth_getTransactionByBlockHashAndIndex",
			"eth_getTransactionByBlockNumberAndIndex":
			if jrr, err := resp.JsonRpcResponse(); err == nil && jrr != nil {
				if number, err := jrr.PeekStringByPath(context.Background(), "blockNumber"); err == nil && number != "" {
					return ""
				}
			}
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

func (e *networkExecutor) computeDelay(req *common.NormalizedRequest, resp *common.NormalizedResponse, err error, attempt int) time.Duration {
	if e.cfg == nil || e.cfg.Retry == nil {
		return 0
	}
	cfg := e.cfg.Retry
	// "Data not yet available" retries — a block/tx the upstream hasn't indexed
	// (ErrUpstreamBlockUnavailable), a point-lookup marked empty-as-missing
	// (ErrEndpointMissingData), or a plain emptyish result — all want the same
	// thing: wait about one block before retrying, since that's when the data
	// usually appears. Use the EMA-block-time-relative delay
	// (blockTime × BlockUnavailableDelayMultiplier) once it's warmed up, else the
	// relevant fixed fallback. One mechanism covers both cases; there is no
	// separate per-policy empty-result multiplier.
	isBlockUnavailable := common.HasRetryableBlockUnavailable(err)
	method, _ := req.Method()
	isEmptyResult := (resp != nil && !resp.IsObjectNull() && isEmptyNetworkResult(method, resp)) ||
		(err != nil && common.HasErrorCode(err, common.ErrCodeEndpointMissingData))
	if isBlockUnavailable || isEmptyResult {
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
	// 0-based attempt index (attempt 0 = first retry). Previously hardcoded to 0,
	// which silently disabled backoffFactor / backoffMaxDelay on this path.
	_ = req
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
			if m, _ := req.Method(); err != nil || r != nil && isEmptyNetworkResult(m, r) {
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
		// Reject unavailable empty results without cancelling usable siblings.
		// Consensus slots keep an empty vote only when the selected policy
		// opts into waiveAgreementOnEmptyOutsideRetention and the method
		// has block evidence the waiver can prove.
		method, _ := req.Method()
		if isEmptyNetworkResult(method, r) {
			if consensusSlot && r.IsResultEmptyish(ctx) && e.consensusKeepsEmptyAsSlotVote(req) {
				kept = true
				return true
			}
			if !e.acceptsEmptyResult(method, r) && !answeredNull(req, consensusSlot) {
				return false
			}
		}
		kept = true
		return true
	}
	release := func(r *common.NormalizedResponse) {
		if r != nil {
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
				hasMoreRetries && e.shouldRetryWithReason(req, nil, err, attempt) != "" {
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
				// transiently errored). Keep the scheduled recovery hedge unless
				// every upstream answered empty or an outer retry is guaranteed
				// to take over.
				if !req.EveryUpstreamAnsweredEmpty() &&
					(!hasMoreRetries || e.shouldRetryWithReason(req, nr, nil, attempt) == "") {
					return false
				}
				return true
			}
			if uxe, ok := err.(*common.ErrUpstreamsExhausted); ok && len(uxe.Upstreams()) > 0 {
				// For retryable exhausted sweeps (e.g. a fast transient 503), only
				// skip the scheduled recovery hedge when an outer retry attempt is
				// guaranteed to take over; non-retryable exhausted sweeps can exit
				// immediately.
				if common.IsRetryableTowardNetwork(err) &&
					(!hasMoreRetries || e.shouldRetryWithReason(req, nil, err, attempt) == "") {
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
	return !consensusSlot && req.EveryUpstreamAnsweredEmpty() && evm.NullTxLookupOn(req.Network(), req)
}
