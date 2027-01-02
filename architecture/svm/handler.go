package svm

import (
	"context"
	"fmt"
	"strings"

	"github.com/erpc/erpc/common"
)

func init() {
	common.RegisterArchitecture(common.ArchitectureSvm, &SvmArchitectureHandler{})
}

// SvmArchitectureHandler is the registry hook that exposes SVM's pre/post-forward
// hooks and error extractor to the generic pipeline. Each method is a thin wrapper;
// real logic lives in the architecture/svm subpackage.
type SvmArchitectureHandler struct{}

func (h *SvmArchitectureHandler) HandleProjectPreForward(ctx context.Context, network common.Network, req *common.NormalizedRequest) (bool, *common.NormalizedResponse, error) {
	// First: an id a Solana node cannot read decides the reply on its own.
	if handled, resp, nerr := projectPreForward_negativeId(ctx, req); handled {
		return handled, resp, nerr
	}
	method, err := req.Method()
	if err != nil {
		return false, nil, err
	}
	if handled, resp, perr := projectPreForward_ping(method); handled {
		return handled, resp, perr
	}
	if common.IsEvmNamespaceMethod(method) && !hasSvmStaticResponse(ctx, network, req, method) {
		return true, nil, common.NewErrEndpointUnsupported(
			common.NewErrJsonRpcExceptionInternal(
				0,
				common.JsonRpcErrorUnsupportedException,
				fmt.Sprintf("The method %s does not exist/is not available", method),
				nil,
				nil,
			),
		)
	}
	if handled, resp, perr := projectPreForward_u64Params(ctx, req, method); handled {
		return handled, resp, perr
	}
	projectPreForward_scanCursor(ctx, req, method)
	switch method {
	case "getGenesisHash":
		if handled, resp, gerr := projectPreForward_getGenesisHash(ctx, network, req); handled || gerr != nil {
			return handled, resp, gerr
		}
	}

	// Commitment injection runs here — at the project layer, BEFORE the
	// network-layer cache read — rather than in HandleNetworkPreForward. It
	// mutates params and invalidates the memoized CacheHash, so running it after
	// the cache GET would key the read on pre-injection params and the write on
	// post-injection params: a permanent cache miss for commitment-defaulted
	// requests. It is upstream-agnostic (needs only network config), so the
	// project layer is the correct, earliest-safe place. Non-short-circuiting.
	if handled, resp, ierr := networkPreForward_injectCommitment(ctx, network, req); handled || ierr != nil {
		return handled, resp, ierr
	}
	// Write/effectful methods (sendTransaction, simulateTransaction,
	// requestAirdrop) carry commitment via their own config field rather than the
	// read-path "commitment" param, so normalize those too. The read and write
	// method sets are disjoint, so only one of these mutates any given request.
	return networkPreForward_injectWriteCommitment(ctx, network, req)
}

func (h *SvmArchitectureHandler) HandleNetworkPreForward(ctx context.Context, network common.Network, upstreams []common.Upstream, req *common.NormalizedRequest) (bool, *common.NormalizedResponse, error) {
	// Per-method validation gates that can short-circuit the request. Commitment
	// injection deliberately does NOT happen here — see HandleProjectPreForward.
	method, err := req.Method()
	if err != nil {
		return false, nil, err
	}
	switch method {
	case "getBlock", "getConfirmedBlock":
		return networkPreForward_getBlock(ctx, network, req)
	case "getBlockTime":
		return networkPreForward_getBlockTime(ctx, network, req)
	}
	return networkPreForward_minContextSlot(ctx, network, req)
}

func (h *SvmArchitectureHandler) HandleNetworkPostForward(ctx context.Context, network common.Network, req *common.NormalizedRequest, resp *common.NormalizedResponse, err error) (*common.NormalizedResponse, error) {
	if err != nil || resp == nil {
		return resp, err
	}
	method, mErr := req.Method()
	if mErr != nil {
		return resp, err
	}
	switch strings.ToLower(method) {
	case "getslot":
		// getBlockHeight is deliberately NOT routed here. Solana's block height
		// and slot number are different counters — block height trails the slot
		// number by the count of skipped slots (tens of millions on
		// mainnet-beta) — so applying the slot-tip floor to a getBlockHeight
		// response would replace it with a slot number. That breaks the
		// canonical transaction-expiry check (getBlockHeight vs
		// lastValidBlockHeight from getLatestBlockhash), which would then see
		// every transaction as permanently expired.
		return networkPostForward_getSlot(ctx, network, req, resp, err)
	}
	return resp, err
}

func (h *SvmArchitectureHandler) HandleUpstreamPreForward(ctx context.Context, network common.Network, upstream common.Upstream, req *common.NormalizedRequest, skipCacheRead bool) (bool, *common.NormalizedResponse, error) {
	return false, nil, nil
}

func (h *SvmArchitectureHandler) HandleUpstreamPostForward(ctx context.Context, network common.Network, upstream common.Upstream, req *common.NormalizedRequest, resp *common.NormalizedResponse, err error, skipCacheRead bool) (*common.NormalizedResponse, error) {
	method, mErr := req.Method()
	if mErr != nil {
		return resp, err
	}
	// Idempotent tx broadcast: convert AlreadyProcessed preflight rejections
	// into synthetic success carrying the signed transaction's primary signature.
	if common.IsTxBroadcastMethod(method) {
		resp, err = upstreamPostForward_sendTransaction(ctx, network, req, resp, err)
		if err == nil {
			return resp, nil
		}
	}
	// Non-idempotent write guard: requestAirdrop MINTS per call, so a failover
	// after an effective first attempt mints twice. Gate on
	// IsNonRetryableWriteMethod rather than re-listing method names here so the
	// set cannot drift between call sites. Signed transaction broadcasts
	// (sendTransaction / sendRawTransaction) are cryptographically idempotent
	// and handled symmetrically with EVM eth_sendRawTransaction: transient
	// infrastructure errors (429/5xx/timeouts/-32005) fail over cleanly while
	// deterministic client rejections (-32002/-32003/-32006/-32013/-32602) stay
	// non-retryable directly from JsonRpcErrorExtractor.
	if IsNonRetryableWriteMethod(method) {
		return upstreamPostForward_nonRetryableWrite(resp, err)
	}
	// Opportunistic slot tracking — uses response.context.slot to keep the
	// upstream's SvmStatePoller fresh between polling ticks (and to feed the
	// poller's traffic gate). The hook itself filters to the methods whose
	// result actually carries a context envelope (see contextSlotMethods), so
	// this never walks a multi-megabyte getBlock payload. Silent on miss.
	if err == nil {
		upstreamPostForward_trackContextSlot(ctx, network, upstream, req, resp)
		upstreamPostForward_scanCursor(ctx, req, resp, method)
		if method == "getBlockTime" {
			return resp, upstreamPostForward_getBlockTimeNull(ctx, network, upstream, req, resp)
		}
		// History sweep: a 200 answer that is provably incomplete for what the
		// caller asked becomes MissingData so the sweep tries the next upstream.
		return upstreamPostForward_historySweep(ctx, upstream, req, resp)
	}
	return resp, err
}

func hasSvmStaticResponse(ctx context.Context, n common.Network, r *common.NormalizedRequest, method string) bool {
	if n == nil {
		return false
	}
	cfg := n.Config()
	if cfg == nil || len(cfg.StaticResponses) == 0 {
		return false
	}
	jrq, err := r.JsonRpcRequest(ctx)
	if err != nil || jrq == nil {
		return false
	}
	jrq.RLock()
	params := jrq.Params
	jrq.RUnlock()
	return common.FindStaticResponseMatch(cfg.StaticResponses, method, params) != nil
}

func (h *SvmArchitectureHandler) NewJsonRpcErrorExtractor() common.JsonRpcErrorExtractor {
	return NewJsonRpcErrorExtractor()
}
