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

// HeldBlockReceipts answers eth_getBlockReceipts for a concrete block number
// (hex string) or 32-byte block hash from held tracker memory, empty-block
// proof, or (when allowPeer is true) a bounded <=5ms verified peer mesh pull.
// Returns (raw, source, true) on hit where source is "local", "bloom_empty", or "peer".
func (t *ChainTracker) HeldBlockReceipts(ctx context.Context, ref string, allowPeer bool) (json.RawMessage, string, bool) {
	if t == nil || ref == "" {
		return nil, "", false
	}
	var hash [32]byte
	var ok bool
	if len(ref) == 66 && (strings.HasPrefix(ref, "0x") || strings.HasPrefix(ref, "0X")) {
		ok = decodeHex32(ref, &hash)
	} else if bn, err := common.HexToInt64(ref); err == nil && bn >= 0 {
		if c, pinned := t.View().PinAt(uint64(bn)); pinned {
			hash, ok = c.Hash, true
		}
	}
	if !ok {
		return nil, "", false
	}

	if r := t.heldReceiptsOf(hash); r != nil && !r.fromLogs && len(r.raw) > 0 {
		return r.raw, "local", true
	}

	h := t.heldHeader(hash)
	if h != nil && t.fetch != nil && t.fetch.bloom != nil && t.fetch.bloom.emptySkips(h) {
		return json.RawMessage("[]"), "bloom_empty", true
	}

	if allowPeer && h != nil {
		if hub := t.receiptHub.Load(); hub != nil {
			pctx, cancel := context.WithTimeout(ctx, peerHeldAnswerBudget)
			r, _, hit := hub.PullReceipts(pctx, t.projectId(), t.network.Id(), hash, h, t.fetch.bloom, false)
			cancel()
			if hit && r != nil && !r.fromLogs && len(r.raw) > 0 {
				t.storePeerReceipts(r)
				return r.raw, "peer", true
			}
		}
	}
	return nil, "", false
}

// HeldTxReceipt answers eth_getTransactionReceipt from held full block receipts
// in memory. A miss always returns (nil, false) — it never synthesizes null.
func (t *ChainTracker) HeldTxReceipt(txHash string) (json.RawMessage, bool) {
	if t == nil || txHash == "" {
		return nil, false
	}
	norm := strings.ToLower(strings.TrimSpace(txHash))
	v, ok := t.txIndex.Load(norm)
	if !ok {
		return nil, false
	}
	blockKey, ok := v.(string)
	if !ok {
		return nil, false
	}
	rv, ok := t.receipts.Load(blockKey)
	if !ok {
		return nil, false
	}
	r := rv.(*heldReceipts)
	if r == nil || r.fromLogs || r.number < 0 {
		return nil, false
	}
	// Never serve a transaction receipt from an orphaned/reorged-out block:
	// require the receipt's block to still be pinned on the canonical view.
	pin, pinned := t.View().PinAt(uint64(r.number))
	if !pinned || pin.Hash != r.hash {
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
	if t == nil || f == nil || t.fetch == nil || t.fetch.bloom == nil {
		return nil, "", false
	}
	gate := t.fetch.bloom

	// Case 1: Single block by blockHash.
	if f.BlockHash != "" {
		var hash [32]byte
		if !decodeHex32(f.BlockHash, &hash) {
			return nil, "", false
		}
		h := t.heldHeader(hash)
		if h != nil {
			if no, _ := gate.provesNoLogs(h, f.MayMatch); no {
				return json.RawMessage("[]"), "bloom_empty", true
			}
		}
		if r := t.heldReceiptsOf(hash); r != nil {
			return encodeRawArray(r.matchNoMemo(f)), "local", true
		}
		if allowPeer && h != nil {
			if hub := t.receiptHub.Load(); hub != nil {
				pctx, cancel := context.WithTimeout(ctx, peerHeldAnswerBudget)
				r, _, hit := hub.PullReceipts(pctx, t.projectId(), t.network.Id(), hash, h, gate, true)
				cancel()
				if hit && r != nil {
					t.storePeerReceipts(r)
					return encodeRawArray(r.matchNoMemo(f)), "peer", true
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
	usedLocal := false
	usedPeer := false
	usedBloomEmpty := false
	peerPulls := 0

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
			if no, _ := gate.provesNoLogs(h, f.MayMatch); no {
				usedBloomEmpty = true
				continue
			}
		}
		if r := t.heldReceiptsOf(c.Hash); r != nil {
			matched = append(matched, r.matchNoMemo(f)...)
			usedLocal = true
			continue
		}
		if allowPeer && hub != nil && h != nil && peerPulls < maxPeerLogBlockPulls {
			if peerCtx == nil {
				peerCtx, peerCancel = context.WithTimeout(ctx, peerHeldAnswerBudget)
			}
			if peerCtx.Err() != nil {
				return nil, "", false
			}
			peerPulls++
			r, _, hit := hub.PullReceipts(peerCtx, t.projectId(), t.network.Id(), c.Hash, h, gate, true)
			if hit && r != nil {
				t.storePeerReceipts(r)
				matched = append(matched, r.matchNoMemo(f)...)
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
	return encodeRawArray(matched), source, true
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
