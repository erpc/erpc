package evm

import (
	"context"
	"strings"

	"github.com/erpc/erpc/common"
)

// NormalizeRangeAbsentResponse applies the client-boundary compatibility
// rewrite (`null` -> `[]`) for EVM range queries (eth_getLogs, trace_filter,
// arbtrace_filter) when an upstream returned JSON null. Both network
// post-forward hooks and shadow response comparison invoke this so primary and
// shadow answers are compared at the same client-visible stage.
func NormalizeRangeAbsentResponse(
	ctx context.Context,
	rq *common.NormalizedRequest,
	rs *common.NormalizedResponse,
) (*common.NormalizedResponse, error) {
	if rs == nil || rs.IsObjectNull(ctx) || rq == nil {
		return rs, nil
	}
	// Preserve JSON-RPC error envelopes (e.g. configured staticResponses error
	// rules returned with err == nil and a null result) intact.
	jrr, err := rs.JsonRpcResponse(ctx)
	if err != nil || jrr == nil || jrr.Error != nil {
		return rs, nil
	}
	method, err := rq.Method()
	if err != nil {
		return rs, nil
	}
	switch strings.ToLower(method) {
	case "eth_getlogs", "trace_filter", "arbtrace_filter":
		// Rewrite ONLY literal JSON null to [] for client compatibility;
		// preserve malformed non-array payloads (e.g. `{"logs":[]}`) so
		// downstream decoders surface a protocol error instead of silently
		// serving an empty range.
		if jrr.IsNullResult() {
			return normalizeEmptyArrayResponse(ctx, rs.Upstream(), rq, rs)
		}
	}
	return rs, nil
}

// normalizeEmptyArrayResponse returns a new NormalizedResponse with result `[]`,
// inheriting metadata from rs. Takes ownership of rs (calls Release()).
func normalizeEmptyArrayResponse(
	ctx context.Context,
	u common.Upstream,
	rq *common.NormalizedRequest,
	rs *common.NormalizedResponse,
) (*common.NormalizedResponse, error) {
	jrr, err := common.NewJsonRpcResponse(rq.ID(), []interface{}{}, nil)
	if err != nil {
		return nil, err
	}
	nnr := common.NewNormalizedResponse().WithRequest(rq).WithJsonRpcResponse(jrr)
	nnr.SetFromCache(rs.FromCache())
	nnr.SetEvmBlockRef(rs.EvmBlockRef())
	nnr.SetEvmBlockNumber(rs.EvmBlockNumber())
	nnr.SetDuration(rs.Duration())
	nnr.SetAttempts(rs.Attempts())
	nnr.SetRetries(rs.Retries())
	nnr.SetHedges(rs.Hedges())
	nnr.SetUpstream(u)
	rq.SetLastValidResponse(ctx, nnr)
	// Release asynchronously so a pending background cache write holding rs
	// via pendingOps cannot block the client response path.
	go rs.Release()
	return nnr, nil
}
