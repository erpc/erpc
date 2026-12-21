package evm

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/telemetry"
)

// blockHashNumberResolver resolves a 32-byte block hash to its block number
// purely from in-memory state (chain tracker and passive block-hash index),
// returning 0 when unknown.
type blockHashNumberResolver interface {
	ResolveBlockHashNumber(hash string) int64
}

// reachedHeadProvider returns an upstream's uncredited reached head for
// block-availability checks that run in architecture/evm hooks.
type reachedHeadProvider interface {
	EvmReachedHead(u common.Upstream) int64
}

// rangeHolder is the network's side of the range check (spec §6.4): the
// wait for an upstream to hold a range's toBlock, its counter below need,
// toBlock or toBlock plus the upstream's latestBlockMinus margin.
type rangeHolder interface {
	EvmAwaitRangeHolder(ctx context.Context, req *common.NormalizedRequest, u common.Upstream, toBlock, need int64) bool
}

// CheckBlockRangeAvailability verifies that both fromBlock and toBlock are available
// on the given upstream. This is used for range-based methods like eth_getLogs,
// trace_filter, and arbtrace_filter.
//
// It checks:
//  1. toBlock (upper bound) by the one head predicate on the upstream's
//     counter; below it, within its configured bounds, the network waits
//     until the upstream's evidence shows toBlock, at most W
//     (EvmAwaitRangeHolder, spec §6.4 range check). A toBlock above the
//     lane's Latest is the lane's read ahead, whose one shared fetch
//     brings it; once the lane holds toBlock, an untried holder goes
//     first, else the upstream is Asked for its need once, one Ask per
//     upstream and block. A toBlock the refusal rule calls future never
//     gets here: the network refuses it before dispatch.
//  2. fromBlock (lower bound) against the configured window.
//
// Returns nil if both blocks are available, otherwise returns an appropriate error.
func CheckBlockRangeAvailability(
	ctx context.Context,
	nw common.Network,
	req *common.NormalizedRequest,
	up common.EvmUpstream,
	method string,
	fromBlock, toBlock int64,
) error {
	statePoller := up.EvmStatePoller()
	if statePoller == nil || statePoller.IsObjectNull() {
		return common.NewErrUpstreamInitialization(
			fmt.Errorf("upstream evm state poller is not available"),
			up.Id(),
		)
	}

	available, err := up.EvmAssertBlockAvailability(ctx, method, common.AvailbilityConfidenceBlockHead, false, toBlock)
	if err != nil {
		return err
	}
	if !available {
		// Behind by its counter only, not by its configured bounds: a
		// latestBlockMinus upper bound moves with the head, so the
		// upstream holds toBlock once its head reaches toBlock plus that
		// margin.
		need := toBlock
		minBound, maxBound := up.EvmBlockAvailabilityBounds()
		if m := upperLatestMinus(up); m != nil {
			need, maxBound = toBlock+*m, toBlock
		}
		if toBlock >= minBound && toBlock <= maxBound && !common.EvmHeadReaches(up, statePoller.LatestBlock(), need) {
			if h, ok := nw.(rangeHolder); ok {
				available = h.EvmAwaitRangeHolder(ctx, req, up, toBlock, need)
			}
		}
	}
	if !available {
		latestBlock := statePoller.LatestBlock()
		finalizedBlock := statePoller.FinalizedBlock()

		// This is a transient condition (not missing data): the upstream is simply behind its head/finality.
		// Use a retryable upstream-level error code so network-level retries can re-attempt
		// the SAME upstream after a short delay.
		return &common.ErrUpstreamBlockUnavailable{
			BaseError: common.BaseError{
				Code:    common.ErrCodeUpstreamBlockUnavailable,
				Message: fmt.Sprintf("block not found for %s, requested toBlock %d is not yet available on the node (latestBlock: %d, finalizedBlock: %d)", method, toBlock, latestBlock, finalizedBlock),
				Details: map[string]interface{}{
					"upstreamId":     up.Id(),
					"blockNumber":    toBlock,
					"latestBlock":    latestBlock,
					"finalizedBlock": finalizedBlock,
				},
			},
		}
	}

	// Check lower bound (fromBlock) - this is historical data. A fromBlock
	// above the counter, its toBlock admitted above, is above any window
	// the bounds keep: only a configured lower bound can refuse it, and
	// read against the counter it refused a one-block range the wait had
	// admitted.
	if fromBlock > statePoller.LatestBlock() {
		if minBound, _ := up.EvmBlockAvailabilityBounds(); fromBlock >= minBound {
			return nil
		}
	}
	available, err = up.EvmAssertBlockAvailability(ctx, method, common.AvailbilityConfidenceBlockHead, false, fromBlock)
	if err != nil {
		return err
	}
	if !available {
		latestBlock := statePoller.LatestBlock()
		finalizedBlock := statePoller.FinalizedBlock()

		return &common.ErrUpstreamBlockUnavailable{
			BaseError: common.BaseError{
				Code:    common.ErrCodeUpstreamBlockUnavailable,
				Message: fmt.Sprintf("block not found for %s, requested fromBlock %d is not available on the node (latestBlock: %d, finalizedBlock: %d)", method, fromBlock, latestBlock, finalizedBlock),
				Details: map[string]interface{}{
					"upstreamId":     up.Id(),
					"blockNumber":    fromBlock,
					"latestBlock":    latestBlock,
					"finalizedBlock": finalizedBlock,
				},
			},
		}
	}

	return nil
}

// upperLatestMinus is up's latestBlockMinus upper bound, nil when its
// upper bound is none or of another kind.
func upperLatestMinus(up common.Upstream) *int64 {
	if up == nil {
		return nil
	}
	cfg := up.Config()
	if cfg == nil || cfg.Evm == nil || cfg.Evm.BlockAvailability == nil {
		return nil
	}
	if b := cfg.Evm.BlockAvailability.Upper; b != nil && b.ExactBlock == nil && b.EarliestBlockPlus == nil {
		return b.LatestBlockMinus
	}
	return nil
}

// IsHeadUpperBound reports whether u's blockAvailability.upper is a live head
// guard (latestBlockMinus: 0 with no exactBlock or earliestBlockPlus).
func IsHeadUpperBound(u common.Upstream) bool {
	m := upperLatestMinus(u)
	return m != nil && *m == 0
}

func reachedHeadOf(n common.Network, up common.Upstream) int64 {
	if rp, ok := n.(reachedHeadProvider); ok {
		return rp.EvmReachedHead(up)
	}
	if eu, ok := up.(common.EvmUpstream); ok {
		if sp := eu.EvmStatePoller(); sp != nil && !sp.IsObjectNull() {
			return sp.LatestBlock()
		}
	}
	return 0
}

// maxRetryableBlockDistanceProvider exposes Network.maxRetryableBlockDistance
// to architecture/evm block-availability hooks.
type maxRetryableBlockDistanceProvider interface {
	EvmMaxRetryableBlockDistance() int64
}

type logsProbeReaskKey struct{}

// WithLogsProbeReask marks ctx as a logsProbe same-upstream re-ask so
// checkBlockHashAvailability does not soft-skip the upstream being re-asked.
func WithLogsProbeReask(ctx context.Context) context.Context {
	return context.WithValue(ctx, logsProbeReaskKey{}, true)
}

// IsLogsProbeReask reports whether ctx is a logsProbe same-upstream re-ask.
func IsLogsProbeReask(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(logsProbeReaskKey{}).(bool)
	return v
}

const softHeadGuardSkipDetailKey = "softHeadGuardSkip"

// IsSoftHeadGuardSkip reports whether err is a soft deferral of a behind
// upper.latestBlockMinus: 0 upstream in favor of an untried peer that holds
// the target block. Callers may defer the upstream once and retry it in the
// same sweep if all peers fail.
func IsSoftHeadGuardSkip(err error) bool {
	if err == nil {
		return false
	}
	var bu *common.ErrUpstreamBlockUnavailable
	if !errors.As(err, &bu) || bu == nil || bu.Details == nil {
		return false
	}
	v, _ := bu.Details[softHeadGuardSkipDetailKey].(bool)
	return v
}

func isFallbackTier(u common.Upstream) bool {
	return u != nil && u.Config() != nil && u.Config().HasTag(common.TagTierFallback)
}

func isExpensiveTier(u common.Upstream) bool {
	return u != nil && u.Config() != nil && u.Config().HasTag("tier:expensive")
}

func maxRetryableBlockDistanceOf(n common.Network) int64 {
	if p, ok := n.(maxRetryableBlockDistanceProvider); ok {
		return p.EvmMaxRetryableBlockDistance()
	}
	if n != nil {
		if cfg := n.Config(); cfg != nil && cfg.Evm != nil && cfg.Evm.MaxRetryableBlockDistance != nil {
			return *cfg.Evm.MaxRetryableBlockDistance
		}
	}
	return 128
}

// effectiveUpperBound lifts a latestBlockMinus > 0 upper bound by any positive
// difference between up's uncredited reached head and its state-poller latest.
func effectiveUpperBound(up common.EvmUpstream, maxBound, reached int64) int64 {
	if maxBound == math.MaxInt64 {
		return maxBound
	}
	if m := upperLatestMinus(up); m != nil && *m > 0 {
		var latest int64
		if sp := up.EvmStatePoller(); sp != nil && !sp.IsObjectNull() {
			latest = sp.LatestBlock()
		}
		if lift := reached - latest; lift > 0 {
			maxBound += lift
		}
	}
	return maxBound
}

// checkBlockHashAvailability enforces up's configured blockAvailability bounds
// for an EIP-234 eth_getLogs({blockHash}) filter when the block number is
// already known in memory (0 RPC calls). It never mutates req.EvmBlockNumber,
// never rewrites blockHash, and never waits on EvmAwaitRangeHolder.
func checkBlockHashAvailability(
	ctx context.Context,
	n common.Network,
	nrq *common.NormalizedRequest,
	up common.EvmUpstream,
	blockHash string,
) error {
	resolver, ok := n.(blockHashNumberResolver)
	if !ok {
		return nil
	}
	bn := resolver.ResolveBlockHashNumber(blockHash)
	if bn <= 0 {
		return nil
	}

	headUpper := IsHeadUpperBound(up)
	minBound, maxBound := up.EvmBlockAvailabilityBounds()
	if minBound == math.MinInt64 && maxBound == math.MaxInt64 && !headUpper {
		return nil
	}

	var latestBlock, finalizedBlock int64
	if sp := up.EvmStatePoller(); sp != nil && !sp.IsObjectNull() {
		latestBlock = sp.LatestBlock()
		finalizedBlock = sp.FinalizedBlock()
	}

	// Below configured lower bound: permanent skip (pruned/out-of-window).
	// Wrap in ErrUpstreamRequestSkipped so the upstream is permanently excluded
	// for this request rather than retried on subsequent attempts.
	if minBound != math.MinInt64 && bn < minBound {
		telemetry.MetricUpstreamStaleLowerBound.WithLabelValues(
			n.ProjectId(), up.VendorName(), n.Label(), up.Id(), "eth_getLogs", common.AvailbilityConfidenceBlockHead.String(),
		).Inc()
		return common.NewErrUpstreamRequestSkipped(
			common.NewErrUpstreamBlockUnavailable(up.Id(), bn, latestBlock, finalizedBlock),
			up.Id(),
		)
	}

	reached := reachedHeadOf(n, up)

	// Static or margin upper bound (!IsHeadUpperBound): hard-skip when bn exceeds
	// maxBound, wrapping non-retryable skips in ErrUpstreamRequestSkipped to
	// match checkEvmUpstreamBlockAvailability.
	if !headUpper {
		effMax := effectiveUpperBound(up, maxBound, reached)
		if effMax != math.MaxInt64 && bn > effMax {
			telemetry.MetricUpstreamStaleUpperBound.WithLabelValues(
				n.ProjectId(), up.VendorName(), n.Label(), up.Id(), "eth_getLogs", common.AvailbilityConfidenceBlockHead.String(),
			).Inc()
			blockErr := common.NewErrUpstreamBlockUnavailable(up.Id(), bn, latestBlock, finalizedBlock)
			var upper *common.EvmAvailabilityBoundConfig
			if cfg := up.Config(); cfg != nil && cfg.Evm != nil && cfg.Evm.BlockAvailability != nil {
				upper = cfg.Evm.BlockAvailability.Upper
			}
			if !common.UpperBoundSkipRetryable(bn, effMax, maxRetryableBlockDistanceOf(n), upper.Moves(), false) {
				return common.NewErrUpstreamRequestSkipped(blockErr, up.Id())
			}
			return blockErr
		}
		return nil
	}

	// Never soft-skip a live-head-guarded upstream inside a consensus slot or
	// during its own logsProbe re-ask.
	if common.RunsConsensus(n, ctx, nrq) || IsLogsProbeReask(ctx) {
		return nil
	}

	// Live head guard (upper.latestBlockMinus: 0): if uncredited evidence does
	// not reach bn, soft-defer immediately (0ms wait) ONLY when another healthy,
	// untried selectable peer of same-or-higher tier priority has a known head
	// reaching bn. If no such peer remains, let up try so we never falsely fail.
	if (reached <= 0 || !common.EvmHeadReaches(up, reached, bn)) && hasUntriedBlockHashPeer(ctx, n, nrq, up, bn) {
		telemetry.MetricUpstreamStaleUpperBound.WithLabelValues(
			n.ProjectId(), up.VendorName(), n.Label(), up.Id(), "eth_getLogs", common.AvailbilityConfidenceBlockHead.String(),
		).Inc()
		skipErr := common.NewErrUpstreamBlockUnavailable(up.Id(), bn, latestBlock, finalizedBlock)
		if bu, ok := skipErr.(*common.ErrUpstreamBlockUnavailable); ok {
			if bu.Details == nil {
				bu.Details = map[string]interface{}{}
			}
			bu.Details[softHeadGuardSkipDetailKey] = true
		}
		return skipErr
	}
	return nil
}

// hasUntriedBlockHashPeer reports whether nrq still has another healthy,
// untried selectable upstream (not excluded by hedge skipTags, same or higher
// tier priority than up, within configured bounds, with known uncredited head
// reaching bn) capable of serving block bn.
func hasUntriedBlockHashPeer(ctx context.Context, n common.Network, nrq *common.NormalizedRequest, up common.Upstream, bn int64) bool {
	if nrq == nil {
		return false
	}
	skipTags := common.HedgeSkipTagsOf(ctx)
	finality := nrq.Finality(ctx)
	upFallback := isFallbackTier(up)
	upExpensive := isExpensiveTier(up)
	for _, v := range nrq.SelectableUpstreams() {
		if v == nil || v.Id() == up.Id() || !nrq.Untried(v) {
			continue
		}
		if len(skipTags) > 0 && common.UpstreamMatchesAnyTag(v, skipTags) {
			continue
		}
		if isFallbackTier(v) && !upFallback {
			continue
		}
		if isExpensiveTier(v) && !upExpensive {
			continue
		}
		if d, ok := v.(interface {
			IsDown(string, common.DataFinalityState) bool
		}); ok && d.IsDown("eth_getLogs", finality) {
			continue
		}
		if ok, _ := v.ShouldHandleMethod("eth_getLogs"); !ok {
			continue
		}
		ev, ok := v.(common.EvmUpstream)
		if !ok {
			continue
		}
		minB, maxB := ev.EvmBlockAvailabilityBounds()
		if minB != math.MinInt64 && bn < minB {
			continue
		}
		vReached := reachedHeadOf(n, v)
		if vReached <= 0 || !common.EvmHeadReaches(v, vReached, bn) {
			continue
		}
		if !IsHeadUpperBound(v) {
			if effMax := effectiveUpperBound(ev, maxB, vReached); effMax != math.MaxInt64 && bn > effMax {
				continue
			}
		}
		return true
	}
	return false
}
