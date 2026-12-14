package evm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/mesh"
	"github.com/erpc/erpc/mesh/transport"
	"github.com/erpc/erpc/telemetry"
	gethcommon "github.com/ethereum/go-ethereum/common"
	gethtypes "github.com/ethereum/go-ethereum/core/types"
	gethtrie "github.com/ethereum/go-ethereum/trie"
)

const (
	chainReceiptsNamespace  = "chain/receipts"
	chainReceiptsAvailTopic = "chain/receipts/avail"
	receiptAvailRingCap     = 2048
)

type receiptAvailHint struct {
	Key    string `json:"k"`
	PeerID string `json:"p"`
}

// ReceiptMeshHub shares verified tip block receipts across eRPC instances over
// the generic mesh Store (pull-on-miss, zstd-compressed over HTTP/2 or Redis)
// plus tiny (< 128B) async availability hints.
//
// Security invariant: every receipt payload pulled from a peer is re-verified
// locally via parseReceipts + logsBloom against the receiving instance's own
// held header before it is accepted or served.
type ReceiptMeshHub struct {
	mesh       *mesh.Mesh
	scope      transport.Scope
	store      *mesh.Store
	availTopic *mesh.Topic[receiptAvailHint]
	ttl        time.Duration

	mu       sync.RWMutex
	trackers map[string]*ChainTracker // "<projectId>/<networkId>" -> network-wide tracker

	availMu   sync.Mutex
	availMap  map[string]string        // fullKey -> peerID
	availRing []string
	availPos  int
	waiters   map[string][]chan string // fullKey -> channels woken immediately when avail arrives
}

func NewReceiptMeshHub(m *mesh.Mesh, scope transport.Scope, ttl time.Duration) *ReceiptMeshHub {
	if m == nil {
		return nil
	}
	if ttl <= 0 {
		ttl = 2 * time.Minute
	}
	scope = transport.NormalizeScope(scope)
	hub := &ReceiptMeshHub{
		mesh:       m,
		scope:      scope,
		store:      mesh.NewStore(m, chainReceiptsNamespace, scope),
		availTopic: mesh.NewTopic[receiptAvailHint](m, chainReceiptsAvailTopic, scope),
		ttl:        ttl,
		trackers:   make(map[string]*ChainTracker),
		availMap:   make(map[string]string, receiptAvailRingCap),
		availRing:  make([]string, receiptAvailRingCap),
		waiters:    make(map[string][]chan string),
	}

	hub.store.RegisterLocal(hub.serveLocalReceipts, nil)
	hub.availTopic.Subscribe(func(sender, _ string, hint receiptAvailHint) {
		peerID := hint.PeerID
		if peerID == "" {
			peerID = sender
		}
		if hint.Key != "" && peerID != "" {
			hub.noteAvail(hint.Key, peerID)
		}
	})
	return hub
}

func trackerScopeKey(projectId, networkId string) string {
	return projectId + "/" + networkId
}

func receiptStoreKey(projectId, networkId, hashHex string) string {
	return projectId + "/" + networkId + "/" + strings.ToLower(hashHex)
}

func (h *ReceiptMeshHub) RegisterTracker(projectId, networkId string, t *ChainTracker) {
	if h == nil || t == nil {
		return
	}
	h.mu.Lock()
	h.trackers[trackerScopeKey(projectId, networkId)] = t
	h.mu.Unlock()
	t.SetReceiptMeshHub(h)
}

func (h *ReceiptMeshHub) UnregisterTracker(projectId, networkId string, t *ChainTracker) {
	if h == nil {
		return
	}
	h.mu.Lock()
	k := trackerScopeKey(projectId, networkId)
	if h.trackers[k] == t {
		delete(h.trackers, k)
	}
	h.mu.Unlock()
}

// serveLocalReceipts serves full verified receipts directly out of the owning
// ChainTracker's in-memory map (zero duplicate RAM cache).
func (h *ReceiptMeshHub) serveLocalReceipts(_ context.Context, key string) ([]byte, bool, error) {
	idx := strings.LastIndexByte(key, '/')
	if idx <= 0 || idx >= len(key)-1 {
		return nil, false, nil
	}
	scopeKey := key[:idx]
	hashHex := strings.ToLower(key[idx+1:])

	h.mu.RLock()
	t := h.trackers[scopeKey]
	h.mu.RUnlock()
	if t == nil {
		return nil, false, nil
	}
	v, ok := t.receipts.Load(hashHex)
	if !ok {
		return nil, false, nil
	}
	r := v.(*heldReceipts)
	if r == nil || r.fromLogs || len(r.raw) == 0 {
		return nil, false, nil
	}
	return r.raw, true, nil
}

// NotifyHeld announces that this instance holds full verified receipts for hash.
// On direct transport this emits a tiny (< 128B) async availability hint so
// peers know which instance already holds the block. On Redis transport it also
// best-effort writes the zstd-compressed receipts to Redis so peers can pull.
func (h *ReceiptMeshHub) NotifyHeld(ctx context.Context, projectId, networkId string, hash [32]byte, raw json.RawMessage) {
	if h == nil || len(raw) == 0 {
		return
	}
	key := receiptStoreKey(projectId, networkId, hexHash(hash))
	selfID := h.mesh.Self().ID
	_ = h.availTopic.Publish(ctx, key, receiptAvailHint{Key: key, PeerID: selfID})

	// If running over a brokered transport (no direct peers, e.g., Redis),
	// best-effort write the value into the shared store asynchronously.
	if len(h.mesh.Peers(transport.ScopeGlobal)) == 0 {
		_ = h.store.Put(ctx, key, raw, h.ttl)
	}
}

// PullReceipts attempts a bounded-latency pull-on-miss for block hash from a
// peer in the mesh, then cryptographically authenticates the receipt batch
// against localHeader's receiptsRoot, logsBloom, and block metadata before
// accepting it. Payloads that fail verification, use unsupported receipt types,
// or complete after ctx expires are always rejected so callers fall through.
func (h *ReceiptMeshHub) PullReceipts(
	ctx context.Context,
	projectId, networkId string,
	hash [32]byte,
	localHeader *chainHeader,
	gate *bloomGate,
	wantIndex bool,
) (*heldReceipts, string, bool) {
	if h == nil || localHeader == nil || ctx.Err() != nil {
		return nil, "", false
	}
	key := receiptStoreKey(projectId, networkId, hexHash(hash))
	preferred := h.lookupAvail(key)
	raw, peerID, found := h.store.Get(ctx, key, &transport.GetOptions{
		PreferredPeer: preferred,
	})
	if !found || len(raw) == 0 || ctx.Err() != nil {
		return nil, "", false
	}

	if gate != nil && gate.prof().foreignRoots {
		return nil, peerID, false
	}
	if err := verifyPeerReceipts(ctx, raw, hash, localHeader); err != nil {
		telemetry.CounterHandle(telemetry.MetricMeshStoreRequestsTotal, chainReceiptsNamespace, "client", "verify_failed").Inc()
		return nil, peerID, false
	}
	if ctx.Err() != nil {
		return nil, peerID, false
	}

	empty := gate != nil && gate.empty(localHeader)
	r, err := parseReceipts(raw, hash, localHeader, empty, wantIndex)
	if err != nil || (gate != nil && r.bloom == bloomMismatch && gate.checking()) || ctx.Err() != nil {
		telemetry.CounterHandle(telemetry.MetricMeshStoreRequestsTotal, chainReceiptsNamespace, "client", "verify_failed").Inc()
		return nil, peerID, false
	}
	return r, peerID, true
}

var errPeerReceiptsUnauthenticated = errors.New("peer receipts failed commitment verification")

// verifyPeerReceipts cryptographically authenticates raw JSON-RPC receipts
// against a hash-verified local block header by recomputing each receipt's
// logsBloom, checking RPC block/tx/log metadata consistency, and deriving the
// Ethereum MPT receiptsRoot via types.DeriveSha. Unverified headers, foreign
// root formats, and receipt types that cannot reproduce receiptsRoot fail
// closed so callers fall through safely to upstream.
func verifyPeerReceipts(ctx context.Context, raw json.RawMessage, expectedHash [32]byte, localHeader *chainHeader) error {
	if localHeader == nil {
		return errPeerReceiptsUnauthenticated
	}
	hdr := localHeader.verifiedCopy.Load()
	if hdr == nil && localHeader.hashRecomputes() {
		hdr = localHeader.verifiedCopy.Load()
	}
	if hdr == nil || !localHeader.verified.Load() || hdr.hash != expectedHash || hdr.parsed == nil || hdr.parsed.ReceiptsRoot == "" {
		return errPeerReceiptsUnauthenticated
	}
	var wantRootBytes [32]byte
	if !decodeHex32(hdr.parsed.ReceiptsRoot, &wantRootBytes) {
		return errPeerReceiptsUnauthenticated
	}
	wantRoot := gethcommon.BytesToHash(wantRootBytes[:])

	var raws []json.RawMessage
	if err := common.SonicCfg.Unmarshal(raw, &raws); err != nil {
		return err
	}

	if len(raws) == 0 {
		if wantRoot != gethtypes.EmptyReceiptsHash {
			return errPeerReceiptsUnauthenticated
		}
		if len(hdr.parsed.RawTransactions) > 0 {
			return errPeerReceiptsUnauthenticated
		}
		for _, b := range hdr.bloom {
			if b != 0 {
				return errPeerReceiptsUnauthenticated
			}
		}
		return ctx.Err()
	}

	// If the local header already includes string transaction hashes, enforce
	// exact transaction count and per-index hash equality.
	var headerTxHashes []string
	if len(hdr.parsed.RawTransactions) > 0 {
		allStrings := true
		headerTxHashes = make([]string, 0, len(hdr.parsed.RawTransactions))
		for _, tx := range hdr.parsed.RawTransactions {
			s, ok := tx.(string)
			if !ok || s == "" {
				allStrings = false
				break
			}
			headerTxHashes = append(headerTxHashes, s)
		}
		if !allStrings {
			headerTxHashes = nil
		} else if len(headerTxHashes) != len(raws) {
			return errPeerReceiptsUnauthenticated
		}
	}

	receipts := make(gethtypes.Receipts, len(raws))
	var combinedBloom gethtypes.Bloom
	var expectedLogIdx int64

	for i, item := range raws {
		if i&15 == 0 && ctx.Err() != nil {
			return ctx.Err()
		}
		var meta struct {
			BlockHash        string `json:"blockHash"`
			BlockNumber      string `json:"blockNumber"`
			TransactionHash  string `json:"transactionHash"`
			TransactionIndex string `json:"transactionIndex"`
			Logs             []struct {
				BlockHash        string `json:"blockHash"`
				BlockNumber      string `json:"blockNumber"`
				TransactionHash  string `json:"transactionHash"`
				TransactionIndex string `json:"transactionIndex"`
				LogIndex         string `json:"logIndex"`
			} `json:"logs"`
		}
		if err := common.SonicCfg.Unmarshal(item, &meta); err != nil {
			return err
		}
		if !strings.EqualFold(meta.BlockHash, hdr.hashHex) || meta.TransactionHash == "" {
			return errPeerReceiptsUnauthenticated
		}
		bn, err := common.HexToInt64(meta.BlockNumber)
		if err != nil || bn < 0 || uint64(bn) != hdr.number {
			return errPeerReceiptsUnauthenticated
		}
		txIdx, err := common.HexToInt64(meta.TransactionIndex)
		if err != nil || txIdx != int64(i) {
			return errPeerReceiptsUnauthenticated
		}
		if headerTxHashes != nil && !strings.EqualFold(meta.TransactionHash, headerTxHashes[i]) {
			return errPeerReceiptsUnauthenticated
		}
		for _, lg := range meta.Logs {
			if !strings.EqualFold(lg.BlockHash, hdr.hashHex) || !strings.EqualFold(lg.TransactionHash, meta.TransactionHash) {
				return errPeerReceiptsUnauthenticated
			}
			lbn, err := common.HexToInt64(lg.BlockNumber)
			if err != nil || lbn < 0 || uint64(lbn) != hdr.number {
				return errPeerReceiptsUnauthenticated
			}
			ltxIdx, err := common.HexToInt64(lg.TransactionIndex)
			if err != nil || ltxIdx != int64(i) {
				return errPeerReceiptsUnauthenticated
			}
			li, err := common.HexToInt64(lg.LogIndex)
			if err != nil || li != expectedLogIdx {
				return errPeerReceiptsUnauthenticated
			}
			expectedLogIdx++
		}

		var rcpt gethtypes.Receipt
		if err := rcpt.UnmarshalJSON(item); err != nil {
			return err
		}
		// Recompute per-receipt logsBloom from the actual logs so a peer cannot
		// spoof a matching bloom alongside modified logs.
		if rcpt.Bloom != gethtypes.CreateBloom(&rcpt) {
			return errPeerReceiptsUnauthenticated
		}
		for bIdx := range combinedBloom {
			combinedBloom[bIdx] |= rcpt.Bloom[bIdx]
		}
		receipts[i] = &rcpt
	}

	if len(hdr.bloom) == len(combinedBloom) && !bytes.Equal(combinedBloom[:], hdr.bloom) {
		return errPeerReceiptsUnauthenticated
	}

	gotRoot := gethtypes.DeriveSha(receipts, gethtrie.NewStackTrie(nil))
	if gotRoot != wantRoot {
		return errPeerReceiptsUnauthenticated
	}
	return ctx.Err()
}

func (h *ReceiptMeshHub) noteAvail(key, peerID string) {
	h.availMu.Lock()
	if _, exists := h.availMap[key]; !exists {
		if old := h.availRing[h.availPos]; old != "" {
			delete(h.availMap, old)
		}
		h.availRing[h.availPos] = key
		h.availPos = (h.availPos + 1) % len(h.availRing)
	}
	h.availMap[key] = peerID
	waiters := h.waiters[key]
	if len(waiters) > 0 {
		delete(h.waiters, key)
	}
	h.availMu.Unlock()

	for _, ch := range waiters {
		select {
		case ch <- peerID:
		default:
		}
	}
}

// IsReceiptOwner reports whether this instance is the deterministic HRW owner
// for fetching block hash's background receipts (0 RTT). Non-owners briefly
// wait for the owner's availability hint before launching duplicate vendor RPCs.
func (h *ReceiptMeshHub) IsReceiptOwner(projectId, networkId string, hash [32]byte) bool {
	if h == nil || h.mesh == nil {
		return true
	}
	if len(h.mesh.Peers(h.scope)) == 0 {
		return true
	}
	key := receiptStoreKey(projectId, networkId, hexHash(hash))
	owner, ok := h.mesh.Transport().Owner(h.scope, chainReceiptsNamespace+"/"+key)
	if !ok {
		return true
	}
	return owner.ID == h.mesh.Self().ID
}

// WaitForAvail blocks until an availability hint arrives for block hash or ctx
// expires. Wakes in <1ms the instant the owning peer finishes its fetch.
func (h *ReceiptMeshHub) WaitForAvail(ctx context.Context, projectId, networkId string, hash [32]byte) (string, bool) {
	if h == nil {
		return "", false
	}
	key := receiptStoreKey(projectId, networkId, hexHash(hash))
	h.availMu.Lock()
	if peerID, ok := h.availMap[key]; ok && peerID != "" {
		h.availMu.Unlock()
		return peerID, true
	}
	ch := make(chan string, 1)
	h.waiters[key] = append(h.waiters[key], ch)
	h.availMu.Unlock()

	select {
	case peerID := <-ch:
		return peerID, peerID != ""
	case <-ctx.Done():
		h.availMu.Lock()
		ws := h.waiters[key]
		for i, c := range ws {
			if c == ch {
				h.waiters[key] = append(ws[:i], ws[i+1:]...)
				break
			}
		}
		if len(h.waiters[key]) == 0 {
			delete(h.waiters, key)
		}
		h.availMu.Unlock()
		return "", false
	}
}

func (h *ReceiptMeshHub) lookupAvail(key string) string {
	h.availMu.Lock()
	defer h.availMu.Unlock()
	return h.availMap[key]
}
