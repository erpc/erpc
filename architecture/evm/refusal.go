package evm

import (
	"bytes"
	"context"
	"strings"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/health"
)

// headRefuser is the network's side of the refusal rule (spec §6.4, §6.8):
// its block time, whether its lane's view pins a block, the near-future
// wait for the ceiling, and the band block's read ahead
// (ChainTracker.ReadAhead). None of them Asks an upstream.
type headRefuser interface {
	EvmBlockTime() time.Duration
	EvmPinned(selector string, block int64) bool
	EvmAwaitCeiling(ctx context.Context, selector string, block int64) (ceiling int64, oldestReportAt time.Time)
	EvmAskBand(selector string, block int64)
}

// HeadRefusalOf is the refusal verdict for rq's block, decided once: by the
// network before dispatch, else by its first reader. A request naming no
// concrete block number gets HeadServe for block 0, so a block number its
// answer carries later is never judged as asked.
func HeadRefusalOf(ctx context.Context, rq *common.NormalizedRequest) *common.HeadRefusal {
	if rq == nil {
		return nil
	}
	if v := rq.HeadRefusal(); v != nil {
		return v
	}
	nw := rq.Network()
	if nw == nil {
		return nil
	}
	_, bn, err := ExtractBlockReferenceFromRequest(ctx, rq)
	if err != nil || bn <= 0 {
		return rq.TakeHeadRefusal(&common.HeadRefusal{})
	}
	sel := ""
	if d := rq.Directives(); d != nil {
		sel = d.UseUpstream
	}
	return rq.TakeHeadRefusal(DecideHeadRefusal(ctx, nw, common.EvmHeadOf(nw, ctx, rq), sel, bn, !AnswersAtOnce(rq), rq))
}

// AnswersAtOnce reports whether rq is a numbered eth_getBlockByNumber,
// which never waits for a block above Latest (spec §6.4): not for the
// ceiling (near future), not for a band miss's holder after its sweep; a
// thin block, which Latest announced, still waits. It answers what the
// upstreams answer, as every node and the old image do: held toward W for
// a block nobody served yet, tip reads on 2 s chains took 1.2-1.4 s at p99
// on 3614c258, and 36 s on a 12 s chain timed clients out.
func AnswersAtOnce(rq *common.NormalizedRequest) bool {
	method, _ := rq.Method()
	return strings.EqualFold(method, "eth_getBlockByNumber")
}

// NullTxLookup reports whether rq looks a transaction up by its hash
// (eth_getTransactionReceipt, eth_getTransactionByHash), whose null from
// every routed upstream is the answer where integrity enables
// integrity.NullTxLookup (NullTxLookupOn, spec §6.4 null tx lookup). A block
// or a mempool may gain it later, which the client's next ask finds; asked
// again within the request, the same upstreams find it only if it landed
// during the request.
func NullTxLookup(rq *common.NormalizedRequest) bool {
	method, _ := rq.Method()
	return strings.EqualFold(method, "eth_getTransactionReceipt") || strings.EqualFold(method, "eth_getTransactionByHash")
}

// ShortCircuitsFuture reports whether a future block on rq gets null with
// no dispatch: a numbered eth_getBlockByNumber (AnswersAtOnce) on a network
// with shortCircuitFutureBlocks (spec §6.4, #1238).
func ShortCircuitsFuture(rq *common.NormalizedRequest) bool {
	nw := rq.Network()
	if nw == nil {
		return false
	}
	if cfg := nw.Config(); cfg == nil || !cfg.Evm.ShortCircuitFutureBlocksEnabled() {
		return false
	}
	return AnswersAtOnce(rq)
}

// RefusalMiss reports whether result, method's answer for a block above
// Firm, is a node's miss of that block (spec §6.4): null or nothing, what
// a node lacking the block answers a lookup by block (the block, its
// receipts, a transaction in it); for a range query (eth_getLogs,
// trace_filter), also an empty array, what a node behind the range
// answers. Any other empty value is the block's answer: eth_call's 0x, a
// zero balance or nonce, an empty block's [] receipts or traces; a node
// that lacks the block errors instead. Counted as misses, arc-mainnet's
// `eth_call`s of 0x at a thin Head took 2-5 attempts each (277
// thin_missing on image 22).
func RefusalMiss(method string, result []byte) bool {
	switch r := bytes.TrimSpace(result); {
	case len(r) == 0 || bytes.Equal(r, []byte("null")):
		return true
	case bytes.Equal(r, []byte("[]")):
		return IsRangeQuery(method)
	}
	return false
}

// IsRangeQuery reports whether method queries a block range (eth_getLogs,
// trace_filter), whose upstreams the range check admits (spec §6.4 Sites).
func IsRangeQuery(method string) bool {
	return method == "eth_getLogs" || isTraceFilterMethod(method)
}

func isRangeRequest(rq *common.NormalizedRequest) bool {
	if rq == nil {
		return true
	}
	method, _ := rq.Method()
	return IsRangeQuery(method)
}

// DecideHeadRefusal applies the refusal rule to block n on head h of
// selector sel's lane; nothing on it Asks an upstream (spec §6.4). A block
// above Firm that the lane's view pins exists: it is thin and Held,
// whatever h's Latest and ceiling, which a method only some upstreams
// serve keeps below it (spec §6.4 held). Above the ceiling, a block beyond
// the near future (nearFuture), whose bound counts the blocks the chain
// can have made since each counted report, is future at once: no counted
// upstream can hold it yet, however stale its report, and none is Asked.
// A report age that is unknown bounds nothing, and until the first block
// time sample none is known (spec §6.4). A near n at most 2 above the
// ceiling on a non-range single-block read enters the band at once — a node
// can hold such a block before a poll-only instance's report shows it, and a
// non-AnswersAtOnce miss still sweeps and waits via bandNext instead of
// short-circuiting to null. With wait, any other near n (range queries, or
// single-block reads more than 2 above the ceiling) waits for the ceiling to
// reach it, at most W, as the lane's read ahead, whose one head fetch every
// such read shares, and is decided again on the ceiling the wait saw: still
// above it, n is future; Latest stays the request's own (spec §7). Without
// wait, a near n above a report 1 bt old or older is also in the band, the
// cheaper way to be wrong. A band block is the lane's read ahead too, in the
// background. rq, the request whose block n is, reads the pin once for all its
// readers (NormalizedRequest.EvmPinned); nil for a range's bound.
func DecideHeadRefusal(ctx context.Context, nw common.Network, h common.EvmHead, sel string, n int64, wait bool, rq *common.NormalizedRequest) *common.HeadRefusal {
	net, _ := nw.(headRefuser)
	bt, cold := health.ColdBlockTime, true
	if net != nil {
		if b := net.EvmBlockTime(); b > 0 {
			bt, cold = b, false
		}
	}
	if cold {
		h.OldestReportAt, h.ReachAt = time.Time{}, time.Time{}
	}
	now := time.Now()
	v := &common.HeadRefusal{Block: n, Latest: h.Latest, Rule: h.Rule(n, bt, now)}
	if v.Rule != common.HeadServe && net != nil && rq.EvmPinned(func() bool { return net.EvmPinned(sel, n) }) {
		v.Rule, v.Held, v.Ceiling = common.HeadThin, true, h.Ceiling
		return v
	}
	if v.Rule == common.HeadFuture || v.Rule == common.HeadStale {
		switch {
		case !nearFuture(h, bt, n, now):
			v.Rule = common.HeadFuture
		case n-h.Ceiling <= 2 && (!wait || !isRangeRequest(rq)):
			// A node can hold such a block before its report shows it, and
			// an instance with no push feed reads reports late. Range queries
			// still wait for the ceiling so a lagging node is never asked for
			// a partial range.
			v.Rule = common.HeadBand
		case wait && net != nil:
			h.Ceiling, h.OldestReportAt = net.EvmAwaitCeiling(ctx, sel, n)
			if cold {
				h.OldestReportAt = time.Time{}
			}
			v.Rule, v.Waited = h.Rule(n, bt, time.Now()), true
			if v.Rule == common.HeadStale {
				v.Rule = common.HeadFuture
			}
		}
	}
	if v.Rule == common.HeadStale {
		v.Rule = common.HeadBand
	}
	v.Ceiling = h.Ceiling
	if v.Rule == common.HeadBand && net != nil {
		net.EvmAskBand(sel, n)
	}
	return v
}

// nearFuture reports whether n, above h's ceiling, waits for it (spec §6.4
// near future): n is at most W of chain plus 2 blocks above where the
// counted reports put the chain now, the report furthest along once the
// blocks made since each are counted (Reach). The margin is the block the
// chain may have made right after a report, and one for a reporter that
// trailed it by a block. A report with no time bounds nothing.
func nearFuture(h common.EvmHead, bt time.Duration, n int64, now time.Time) bool {
	if h.ReachAt.IsZero() {
		return true
	}
	reach := h.Reach + int64(max(0, now.Sub(h.ReachAt))/bt)
	return n-reach <= int64(health.FreshnessWindow(bt)/bt)+2
}

// EmptyResultBeyondConfidence reports whether an empty answer for rq is its answer rather
// than missing data, so it is neither retried nor marked: a block the
// refusal rule calls future, or a band block after its first miss, whose
// sweep the network's loop runs (spec §6.4 band sweep). With
// emptyResultConfidence finalizedBlock, also any block above
// Head.Finalized. false for requests naming no concrete block, and while
// the head is unknown.
func EmptyResultBeyondConfidence(ctx context.Context, rq *common.NormalizedRequest) bool {
	v := HeadRefusalOf(ctx, rq)
	return v != nil && (aboveEmptyConfidence(ctx, rq, v) || v.Final())
}

// aboveEmptyConfidence reports whether rq's block, v's, is above
// Head.Finalized under emptyResultConfidence finalizedBlock: there the
// operator takes an empty answer as the answer.
func aboveEmptyConfidence(ctx context.Context, rq *common.NormalizedRequest, v *common.HeadRefusal) bool {
	cfg := rq.Network().Config()
	if cfg == nil || cfg.Evm == nil || cfg.Evm.EmptyResultConfidence != common.AvailbilityConfidenceFinalized {
		return false
	}
	f := common.EvmHeadOf(rq.Network(), ctx, rq).Finalized
	return f > 0 && v.Block > f
}
