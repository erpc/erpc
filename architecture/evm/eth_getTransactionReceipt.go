package evm

import (
	"context"
	"strings"
	"time"

	"github.com/erpc/erpc/common"
	"go.opentelemetry.io/otel/trace"
)

// nullReceiptProbeTimeout caps the eth_getTransactionByHash lookup behind
// evm.probeNullReceipts. The lookup is a network request of its own, not part
// of the upstream attempt that saw the null: under that attempt's deadline one
// slow or cancelled leg would fail it, and the request would stop escalating.
const nullReceiptProbeTimeout = 3 * time.Second

// upstreamPostForward_eth_getTransactionReceipt decides whether a null receipt
// is the answer or missing data.
//
// A null receipt is the right answer for a pending or unknown transaction. With
// evm.probeNullReceipts on, the first null receipt of a request asks the
// network for the transaction (eth_getTransactionByHash). If it is mined, the
// receipt exists and the upstreams answering null just don't hold it (pruned,
// or not indexed yet), so every null receipt of that request becomes missing
// data and the request moves on as for any other missing data, up to the
// fallback tier. The null is still the last valid response, so it is served
// when no upstream has the receipt.
//
// The verdict is one per request, not one per upstream: the upstreams differ
// (one may have pruned its transaction index, another only the receipt), and a
// null left as it is by one of them would settle the lookup before the others'
// missing data could escalate it. The lookup is routed as any
// eth_getTransactionByHash, so it finds the transaction on whichever upstream
// has it.
//
// The probe runs only where it can change the outcome. Without failover every
// routed upstream is already tried on a null, so the lookup would buy nothing.
// In a consensus slot a missing-data verdict would make the participants agree
// on an error instead of null (the rule SVM's history sweep follows too). Any
// doubt (no hash, the lookup fails, the transaction is pending or unknown)
// keeps the null.
func upstreamPostForward_eth_getTransactionReceipt(
	ctx context.Context,
	n common.Network,
	u common.Upstream,
	rq *common.NormalizedRequest,
	rs *common.NormalizedResponse,
	re error,
) (*common.NormalizedResponse, error) {
	if re != nil || rs == nil || rs.IsObjectNull() || rs.ResultPresence(ctx) == common.ResultPresent {
		return rs, re
	}
	hash, ok := shouldProbeNullReceipt(ctx, n, rq)
	if !ok {
		return rs, re
	}
	if rq.ResolveTxMined(ctx, func() (bool, bool) { return txMined(ctx, n, hash) }) {
		return rs, common.NewErrEndpointMissingData(
			common.NewErrJsonRpcExceptionInternal(
				0,
				common.JsonRpcErrorMissingData,
				"upstream returned a null receipt for a mined transaction",
				nil,
				map[string]interface{}{"method": "eth_getTransactionReceipt", "transactionHash": hash},
			),
			u,
		)
	}
	return rs, re
}

// shouldProbeNullReceipt returns the transaction hash to probe when
// evm.probeNullReceipts is on, the network has failover, the request is not a
// consensus participant, and its first param is a transaction hash.
func shouldProbeNullReceipt(ctx context.Context, n common.Network, rq *common.NormalizedRequest) (string, bool) {
	if n == nil || n.Config() == nil || !n.Config().Evm.ProbeNullReceiptsEnabled() {
		return "", false
	}
	if !n.Config().Failover.Enabled() || common.IsConsensusSlot(ctx) {
		return "", false
	}
	hash := txHashParam(ctx, rq)
	return hash, hash != ""
}

// txMined asks the network whether the transaction is mined: its
// eth_getTransactionByHash answers for this hash with a blockNumber.
// conclusive is false when the lookup gave no answer to rely on (an error, a
// timeout, another transaction's object); a transaction object without a
// blockNumber (pending) and a null (unknown) are conclusive and not mined.
//
// The lookup carries ctx's trace only. It is a request of its own, so it takes
// neither the calling attempt's deadline and cancellation nor that attempt's
// routing state (hedge leg, sweep iteration), and nullReceiptProbeTimeout
// bounds it instead.
func txMined(ctx context.Context, n common.Network, hash string) (mined, conclusive bool) {
	probeCtx, cancel := context.WithTimeout(
		trace.ContextWithSpan(context.Background(), trace.SpanFromContext(ctx)),
		nullReceiptProbeTimeout,
	)
	defer cancel()

	tr, err := n.Forward(probeCtx, buildGetTransactionByHashRequest(hash))
	if tr != nil {
		defer tr.Release()
	}
	if err != nil || tr == nil {
		return false, false
	}
	jrr, err := tr.JsonRpcResponse(probeCtx)
	if err != nil || jrr == nil || jrr.Error != nil {
		return false, false
	}
	switch jrr.ResultPresence("eth_getTransactionByHash", probeCtx) {
	case common.ResultPresent:
	case common.ResultAbsent:
		return false, true
	default:
		return false, false
	}
	if h, err := jrr.PeekStringByPath(probeCtx, "hash"); err != nil || !strings.EqualFold(h, hash) {
		return false, false
	}
	bn, err := jrr.PeekStringByPath(probeCtx, "blockNumber")
	return err == nil && bn != "", true
}

// txHashParam returns the request's first param when it is a 32-byte hex
// hash (0x + 64 hex digits), else "".
func txHashParam(ctx context.Context, rq *common.NormalizedRequest) string {
	if rq == nil {
		return ""
	}
	jrq, err := rq.JsonRpcRequest(ctx)
	if err != nil || jrq == nil {
		return ""
	}
	jrq.RLock()
	defer jrq.RUnlock()
	if len(jrq.Params) == 0 {
		return ""
	}
	h, _ := jrq.Params[0].(string)
	if len(h) != 66 || h[0] != '0' || (h[1] != 'x' && h[1] != 'X') {
		return ""
	}
	for _, c := range h[2:] {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return ""
		}
	}
	return h
}
