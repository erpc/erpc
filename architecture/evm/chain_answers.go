package evm

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/erpc/erpc/architecture/evm/logfilter"
	"github.com/erpc/erpc/common"
)

const (
	// maxPeerLogBlockPulls caps how many unheld tip blocks a multi-block
	// eth_getLogs range may pull from peers within its single bounded budget.
	maxPeerLogBlockPulls = 4
	// peerHeldAnswerBudget bounds total wall-clock peer pull time on a client
	// read before falling through to cache/upstream.
	peerHeldAnswerBudget = 5 * time.Millisecond
)

// SetReceiptMeshHub attaches the peer mesh receipt store to t.
func (t *ChainTracker) SetReceiptMeshHub(hub *ReceiptMeshHub) {
	if t == nil {
		return
	}
	t.receiptHub.Store(hub)
}

// SetServeHeldAnswers enables or disables maintaining the per-transaction
// receipt index on t. Disabled by default so deployments without mesh held
// answers incur zero extra receipt decoding or map allocations on holdReceipts.
func (t *ChainTracker) SetServeHeldAnswers(enabled bool) {
	if t == nil {
		return
	}
	t.indexTxReceipts.Store(enabled)
}

// txReceipt extracts the verbatim JSON of a single transaction receipt from
// full heldReceipts, building a lazy map once on first lookup for that block.
func (r *heldReceipts) txReceipt(txHashLower string) (json.RawMessage, bool) {
	if r == nil || r.fromLogs || len(r.raw) == 0 {
		return nil, false
	}
	r.txOnce.Do(func() {
		var raws []json.RawMessage
		if common.SonicCfg.Unmarshal(r.raw, &raws) != nil {
			return
		}
		m := make(map[string]json.RawMessage, len(raws))
		for _, item := range raws {
			var meta struct {
				TransactionHash string `json:"transactionHash"`
			}
			if common.SonicCfg.Unmarshal(item, &meta) == nil && meta.TransactionHash != "" {
				m[strings.ToLower(meta.TransactionHash)] = item
			}
		}
		r.txByHash = m
	})
	if r.txByHash == nil {
		return nil, false
	}
	raw, ok := r.txByHash[txHashLower]
	return raw, ok
}

func extractReceiptTxHashes(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var items []struct {
		TransactionHash string `json:"transactionHash"`
	}
	if common.SonicCfg.Unmarshal(raw, &items) != nil || len(items) == 0 {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, it := range items {
		if it.TransactionHash != "" {
			out = append(out, strings.ToLower(it.TransactionHash))
		}
	}
	return out
}

// storePeerReceipts hands verified peer receipts into the tracker's mailbox so
// subsequent local reads hit memory in microseconds.
func (t *ChainTracker) storePeerReceipts(r *heldReceipts) {
	if t == nil || r == nil || t.ctx.Err() != nil {
		return
	}
	t.mb.put(trackerMsg{kind: msgCall, fn: func() {
		if t.heldReceiptsOf(r.hash) == nil {
			t.holdReceipts(r, "")
		}
	}})
}

// resolveHeldHeader locates a complete held header in memory by block number
// (requiring a canonical pin) or by 32-byte block hash (requiring a canonical
// pin only when requireCanonical is true).
func (t *ChainTracker) resolveHeldHeader(ref string, byHash, requireCanonical bool) *chainHeader {
	if t == nil || ref == "" {
		return nil
	}
	var hash [32]byte
	if byHash {
		if len(ref) != 66 || (!strings.HasPrefix(ref, "0x") && !strings.HasPrefix(ref, "0X")) {
			return nil
		}
		if !decodeHex32(ref, &hash) {
			return nil
		}
	} else {
		bn, err := common.HexToInt64(ref)
		if err != nil || bn < 0 {
			return nil
		}
		c, pinned := t.View().PinAt(uint64(bn))
		if !pinned {
			return nil
		}
		hash = c.Hash
	}

	h := t.heldHeader(hash)
	if !h.isCompleteForRPC() {
		return nil
	}
	if byHash && requireCanonical {
		pin, pinned := t.View().PinAt(h.number)
		if !pinned || pin.Hash != hash {
			return nil
		}
	}
	return h
}

// HasHeldHeader reports whether ref matches a complete held header in memory
// without encoding its JSON payload. Used by observeOnly shadow mode for
// zero-encoding coverage measurement.
func (t *ChainTracker) HasHeldHeader(ref string, byHash, requireCanonical bool) bool {
	return t.resolveHeldHeader(ref, byHash, requireCanonical) != nil
}

// HeldHeader answers eth_getHeaderByNumber and eth_getHeaderByHash from a
// complete locally held chainHeader in memory. A miss always returns
// (nil, "", false) — it never synthesizes null.
func (t *ChainTracker) HeldHeader(ref string, byHash, requireCanonical bool) (json.RawMessage, string, bool) {
	h := t.resolveHeldHeader(ref, byHash, requireCanonical)
	if h == nil {
		return nil, "", false
	}
	raw, err := h.rpcHeaderJSON()
	if err != nil || len(raw) == 0 {
		return nil, "", false
	}
	return raw, "local", true
}

// HeldBlockReceipts answers eth_getBlockReceipts for a concrete block number
// (hex string) or 32-byte block hash from locally held full upstream receipts
// or an empty-block proof. When requireCanonical is true on a hash lookup, the
// block must currently be pinned on the canonical view (never an orphan).
// Peer-pulled receipts are log-authenticated only (fromLogs=true) and never
// serve verbatim RPC receipt fields (such as effectiveGasPrice or from/to).
func (t *ChainTracker) HeldBlockReceipts(_ context.Context, ref string, requireCanonical bool) (json.RawMessage, string, bool) {
	if t == nil || ref == "" {
		return nil, "", false
	}
	var hash [32]byte
	var ok bool
	byHash := false
	if len(ref) == 66 && (strings.HasPrefix(ref, "0x") || strings.HasPrefix(ref, "0X")) {
		ok = decodeHex32(ref, &hash)
		byHash = ok
	} else if bn, err := common.HexToInt64(ref); err == nil && bn >= 0 {
		if c, pinned := t.View().PinAt(uint64(bn)); pinned {
			hash, ok = c.Hash, true
		}
	}
	if !ok {
		return nil, "", false
	}

	h := t.heldHeader(hash)
	if byHash && requireCanonical {
		if h == nil {
			return nil, "", false
		}
		pin, pinned := t.View().PinAt(h.number)
		if !pinned || pin.Hash != hash {
			return nil, "", false
		}
	}

	if r := t.heldReceiptsOf(hash); r != nil && !r.fromLogs && len(r.raw) > 0 {
		return r.raw, "local", true
	}

	if h != nil && t.fetch != nil && t.fetch.bloom != nil && t.fetch.bloom.emptySkips(h) {
		return json.RawMessage("[]"), "bloom_empty", true
	}

	return nil, "", false
}

func (t *ChainTracker) heldTxReceiptRecord(txHash string) (*heldReceipts, string, bool) {
	if t == nil || txHash == "" {
		return nil, "", false
	}
	norm := strings.ToLower(strings.TrimSpace(txHash))
	v, ok := t.txIndex.Load(norm)
	if !ok {
		return nil, "", false
	}
	blockKey, ok := v.(string)
	if !ok {
		return nil, "", false
	}
	rv, ok := t.receipts.Load(blockKey)
	if !ok {
		return nil, "", false
	}
	r := rv.(*heldReceipts)
	if r == nil || r.fromLogs || len(r.raw) == 0 || r.number < 0 {
		return nil, "", false
	}
	// Never serve or count a transaction receipt from an orphaned/reorged-out block:
	// require the receipt's block to still be pinned on the canonical view.
	pin, pinned := t.View().PinAt(uint64(r.number))
	if !pinned || pin.Hash != r.hash {
		return nil, "", false
	}
	return r, norm, true
}

// HasHeldTxReceipt reports whether txHash is indexed in a canonically pinned
// full heldReceipts block without decoding the block's receipts or initializing
// the lazy per-tx map. Used by observeOnly shadow mode for O(1) zero-decode
// coverage measurement.
func (t *ChainTracker) HasHeldTxReceipt(txHash string) bool {
	_, _, ok := t.heldTxReceiptRecord(txHash)
	return ok
}

// HeldTxReceipt answers eth_getTransactionReceipt from held full block receipts
// in memory. A miss always returns (nil, false) — it never synthesizes null.
func (t *ChainTracker) HeldTxReceipt(txHash string) (json.RawMessage, bool) {
	r, norm, ok := t.heldTxReceiptRecord(txHash)
	if !ok {
		return nil, false
	}
	return r.txReceipt(norm)
}

// HeldLogs answers eth_getLogs for a concrete blockHash or a concrete
// [fromBlock..toBlock] range fully covered by pinned headers in the tracker
// window. Every block in the query must be either proven empty via bloomGate,
// held locally in memory, or pulled & verified from a peer within the bounded
// 5ms budget; partial coverage always returns (nil, "", false) to fall through.
func (t *ChainTracker) HeldLogs(ctx context.Context, f *logfilter.LogsFilter, allowPeer bool) (json.RawMessage, string, bool) {
	return t.heldLogs(ctx, f, allowPeer, false)
}

// CheckHeldLogsShadow evaluates whether eth_getLogs filter f would be answered
// from held ChainTracker state or a verified peer pull in observeOnly shadow
// mode. It is strictly non-mutating, trust-neutral (never schedules bloom trust
// receipt fetches), and zero-serialization (counts encoded response bytes to
// enforce GetLogsMaxResponseBytes without allocating a response buffer).
func (t *ChainTracker) CheckHeldLogsShadow(ctx context.Context, f *logfilter.LogsFilter, allowPeer bool) (string, bool) {
	_, source, ok := t.heldLogs(ctx, f, allowPeer, true)
	return source, ok
}

// CanPeerPullLogs reports quickly (pure in-memory, zero I/O) whether f targets
// a held blockHash or a concrete pinned range inside the tracker window so
// async shadow probes skip historical queries without spawning goroutines.
func (t *ChainTracker) CanPeerPullLogs(f *logfilter.LogsFilter) bool {
	if t == nil || f == nil || t.fetch == nil || t.fetch.bloom == nil {
		return false
	}
	if f.BlockHash != "" {
		var hash [32]byte
		if !decodeHex32(f.BlockHash, &hash) {
			return false
		}
		return t.heldHeader(hash) != nil
	}
	if f.FromBlock < 0 || f.ToBlock < f.FromBlock {
		return false
	}
	span := f.ToBlock - f.FromBlock + 1
	if span > int64(t.window) {
		return false
	}
	v := t.View()
	if _, pinned := v.PinAt(uint64(f.FromBlock)); !pinned {
		return false
	}
	if _, pinned := v.PinAt(uint64(f.ToBlock)); !pinned {
		return false
	}
	return true
}

func (t *ChainTracker) heldLogs(ctx context.Context, f *logfilter.LogsFilter, allowPeer, shadow bool) (json.RawMessage, string, bool) {
	if t == nil || f == nil || t.fetch == nil || t.fetch.bloom == nil {
		return nil, "", false
	}
	gate := t.fetch.bloom
	provesNoLogs := func(h *chainHeader) bool {
		if shadow {
			no, _ := gate.provesNoLogs(h, f.MayMatch)
			return no
		}
		return t.provesNoLogs(h, f.MayMatch)
	}
	var maxResponseBytes int64
	if t.network != nil {
		if cfg := t.network.Config(); cfg != nil && cfg.Evm != nil {
			maxResponseBytes = cfg.Evm.GetLogsMaxResponseBytes
		}
	}

	// Case 1: Single block by blockHash.
	if f.BlockHash != "" {
		var hash [32]byte
		if !decodeHex32(f.BlockHash, &hash) {
			return nil, "", false
		}
		h := t.heldHeader(hash)
		if h != nil {
			// Never mask a known-reorged orphan blockHash as [] or cached logs:
			// per EIP-234, nodes return an unknown-block error for pruned orphans.
			if pin, pinned := t.View().PinAt(h.number); pinned && pin.Hash != hash {
				return nil, "", false
			}
			if provesNoLogs(h) {
				if shadow {
					return nil, "bloom_empty", true
				}
				return json.RawMessage("[]"), "bloom_empty", true
			}
		}
		if r := t.heldReceiptsOf(hash); r != nil {
			if r.number >= 0 {
				if pin, pinned := t.View().PinAt(uint64(r.number)); pinned && pin.Hash != hash {
					return nil, "", false
				}
			}
			items := r.matchNoMemo(f)
			if maxResponseBytes > 0 && rawArrayEncodedBytes(items) > maxResponseBytes {
				return nil, "", false
			}
			if shadow {
				return nil, "local", true
			}
			return encodeRawArray(items), "local", true
		}
		if allowPeer && h != nil {
			if hub := t.receiptHub.Load(); hub != nil && hub.HasAvail(t.projectId(), t.network.Id(), hash) {
				pctx, cancel := context.WithTimeout(ctx, hub.pullBudget())
				r, _, hit := hub.PullReceipts(pctx, t.projectId(), t.network.Id(), hash, h, gate, true)
				cancel()
				if hit && r != nil {
					if !shadow {
						t.storePeerReceipts(r)
					}
					items := r.matchNoMemo(f)
					if maxResponseBytes > 0 && rawArrayEncodedBytes(items) > maxResponseBytes {
						return nil, "", false
					}
					if shadow {
						return nil, "peer", true
					}
					return encodeRawArray(items), "peer", true
				}
			}
		}
		return nil, "", false
	}

	// Case 2: Concrete block range [FromBlock..ToBlock] inside the pinned window.
	if f.FromBlock < 0 || f.ToBlock < f.FromBlock {
		return nil, "", false
	}
	span := f.ToBlock - f.FromBlock + 1
	if span > int64(t.window) {
		return nil, "", false
	}

	v := t.View()
	var matched []json.RawMessage
	var matchedCount int
	var matchedBytes int64 = 2 // '[' and ']'
	usedLocal := false
	usedPeer := false
	usedBloomEmpty := false
	peerPulls := 0

	appendMatched := func(items []json.RawMessage) bool {
		for _, it := range items {
			add := int64(len(it))
			if matchedCount > 0 {
				add++ // comma
			}
			if maxResponseBytes > 0 && matchedBytes+add > maxResponseBytes {
				return false
			}
			matchedBytes += add
			matchedCount++
			if !shadow {
				matched = append(matched, it)
			}
		}
		return true
	}

	var peerCtx context.Context
	var peerCancel context.CancelFunc
	defer func() {
		if peerCancel != nil {
			peerCancel()
		}
	}()

	hub := t.receiptHub.Load()
	for bn := f.FromBlock; bn <= f.ToBlock; bn++ {
		c, pinned := v.PinAt(uint64(bn))
		if !pinned {
			return nil, "", false
		}
		h := t.heldHeader(c.Hash)
		if h != nil {
			if provesNoLogs(h) {
				usedBloomEmpty = true
				continue
			}
		}
		if r := t.heldReceiptsOf(c.Hash); r != nil {
			if !appendMatched(r.matchNoMemo(f)) {
				return nil, "", false
			}
			usedLocal = true
			continue
		}
		if allowPeer && hub != nil && h != nil && peerPulls < maxPeerLogBlockPulls && hub.HasAvail(t.projectId(), t.network.Id(), c.Hash) {
			if peerCtx == nil {
				peerCtx, peerCancel = context.WithTimeout(ctx, hub.pullBudget())
			}
			if peerCtx.Err() != nil {
				return nil, "", false
			}
			peerPulls++
			r, _, hit := hub.PullReceipts(peerCtx, t.projectId(), t.network.Id(), c.Hash, h, gate, true)
			if hit && r != nil {
				if !shadow {
					t.storePeerReceipts(r)
				}
				if !appendMatched(r.matchNoMemo(f)) {
					return nil, "", false
				}
				usedPeer = true
				continue
			}
		}
		// Never serve a partial range: any unresolved block falls through completely.
		return nil, "", false
	}

	source := "local"
	switch {
	case usedPeer:
		source = "peer"
	case !usedLocal && usedBloomEmpty:
		source = "bloom_empty"
	}
	if shadow {
		return nil, source, true
	}
	return encodeRawArray(matched), source, true
}

func rawArrayEncodedBytes(items []json.RawMessage) int64 {
	if len(items) == 0 {
		return 2
	}
	total := int64(2 + len(items) - 1)
	for _, it := range items {
		total += int64(len(it))
	}
	return total
}

func encodeRawArray(items []json.RawMessage) json.RawMessage {
	if len(items) == 0 {
		return json.RawMessage("[]")
	}
	var buf bytes.Buffer
	buf.Grow(len(items)*128 + 2)
	buf.WriteByte('[')
	for i, it := range items {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.Write(it)
	}
	buf.WriteByte(']')
	return json.RawMessage(buf.Bytes())
}
