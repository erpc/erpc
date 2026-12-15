package evm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/mesh"
	"github.com/erpc/erpc/mesh/transport"
	"github.com/erpc/erpc/telemetry"
	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	gethtypes "github.com/ethereum/go-ethereum/core/types"
	gethtrie "github.com/ethereum/go-ethereum/trie"
)

const (
	chainReceiptsNamespace  = "chain/receipts"
	chainReceiptsAvailTopic = "chain/receipts/avail"
	receiptAvailRingCap     = 16384
	receiptShadowProbeLimit = 16
	bgReceiptPullBudget     = 100 * time.Millisecond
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
	ttl            time.Duration
	pullBudgetNs   atomic.Int64
	bgPullBudgetNs atomic.Int64
	observeOnly    atomic.Bool
	shadowSem      chan struct{}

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
		shadowSem:  make(chan struct{}, receiptShadowProbeLimit),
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

// SetPullBudget overrides the per-request peer pull budget used when serving
// held tip answers from peers. Passing <= 0 restores the default 5ms budget.
func (h *ReceiptMeshHub) SetPullBudget(d time.Duration) {
	if h == nil {
		return
	}
	h.pullBudgetNs.Store(int64(d))
}

func (h *ReceiptMeshHub) pullBudget() time.Duration {
	if h != nil {
		if d := time.Duration(h.pullBudgetNs.Load()); d > 0 {
			return d
		}
	}
	return peerHeldAnswerBudget
}

// PullBudget returns the bounded wall-clock timeout for client-path peer receipt pulls.
func (h *ReceiptMeshHub) PullBudget() time.Duration {
	return h.pullBudget()
}

// SetBackgroundPullBudget overrides the wall-clock timeout used by background
// ChainTracker receipt fetch jobs when pulling verified receipts from peers.
// Passing <= 0 restores the default 100ms background pull budget.
func (h *ReceiptMeshHub) SetBackgroundPullBudget(d time.Duration) {
	if h == nil {
		return
	}
	h.bgPullBudgetNs.Store(int64(d))
}

// BackgroundPullBudget returns the bounded wall-clock timeout for background
// ChainTracker receipt jobs. Background jobs otherwise incur a full upstream
// RPC round trip, so they use a larger budget than the 5ms client-path cap
// to avoid aborting cryptographic verification on large blocks.
func (h *ReceiptMeshHub) BackgroundPullBudget() time.Duration {
	if h != nil {
		if d := time.Duration(h.bgPullBudgetNs.Load()); d > 0 {
			return d
		}
		if d := time.Duration(h.pullBudgetNs.Load()); d > bgReceiptPullBudget {
			return d
		}
	}
	return bgReceiptPullBudget
}

// SetObserveOnly toggles shadow/observe-only mode on the receipt hub. When
// enabled, ChainTracker background receipt jobs never stagger or skip upstream
// fetches and client shadow probes run read-only without mutating local state.
func (h *ReceiptMeshHub) SetObserveOnly(v bool) {
	if h == nil {
		return
	}
	h.observeOnly.Store(v)
}

// IsObserveOnly reports whether the receipt hub is running in shadow mode.
func (h *ReceiptMeshHub) IsObserveOnly() bool {
	return h != nil && h.observeOnly.Load()
}

// TryAcquireShadowSlot reserves a bounded concurrency slot for an async shadow
// peer probe. Returns false immediately when saturated so shadow telemetry can
// never accumulate unbounded goroutines under request bursts.
func (h *ReceiptMeshHub) TryAcquireShadowSlot() bool {
	if h == nil || h.shadowSem == nil {
		return false
	}
	select {
	case h.shadowSem <- struct{}{}:
		return true
	default:
		return false
	}
}

// ReleaseShadowSlot releases a slot acquired via TryAcquireShadowSlot.
func (h *ReceiptMeshHub) ReleaseShadowSlot() {
	if h == nil || h.shadowSem == nil {
		return
	}
	select {
	case <-h.shadowSem:
	default:
	}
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
// peers know which instance already holds the block (its local getter already
// serves the bytes). On brokered transports (e.g. Redis, zero direct peers) it
// writes the zstd-compressed receipts to the shared store FIRST and publishes
// the availability hint ONLY after Put succeeds, so waiting non-owners wake up
// to a ready value instead of racing Put and falling back upstream.
func (h *ReceiptMeshHub) NotifyHeld(ctx context.Context, projectId, networkId string, hash [32]byte, raw json.RawMessage) {
	if h == nil || len(raw) == 0 {
		return
	}
	key := receiptStoreKey(projectId, networkId, hexHash(hash))
	selfID := h.mesh.Self().ID

	if len(h.mesh.Peers(transport.ScopeGlobal)) == 0 {
		if err := h.store.Put(ctx, key, raw, h.ttl); err != nil {
			return
		}
		_ = h.availTopic.Publish(ctx, key, receiptAvailHint{Key: key, PeerID: selfID})
		return
	}
	_ = h.availTopic.Publish(ctx, key, receiptAvailHint{Key: key, PeerID: selfID})
}

// headerCanVerifyPeerReceipts reports whether localHeader carries a verified
// block header that can cryptographically authenticate peer receipts for hash.
// Headers from eth_subscribe("newHeads") verify their block hash but omit
// RawTransactions; non-empty blocks require locally sourced transaction hashes
// to authenticate peer receipts, so they fail closed before issuing peer RPCs.
func headerCanVerifyPeerReceipts(localHeader *chainHeader, hash [32]byte) (*chainHeader, gethcommon.Hash, bool) {
	if localHeader == nil {
		return nil, gethcommon.Hash{}, false
	}
	hdr := localHeader.verifiedCopy.Load()
	if hdr == nil && localHeader.hashRecomputes() {
		hdr = localHeader.verifiedCopy.Load()
	}
	if hdr == nil || !localHeader.verified.Load() || hdr.hash != hash || hdr.parsed == nil || hdr.parsed.ReceiptsRoot == "" {
		return nil, gethcommon.Hash{}, false
	}
	var wantRootBytes [32]byte
	if !decodeHex32(hdr.parsed.ReceiptsRoot, &wantRootBytes) {
		return nil, gethcommon.Hash{}, false
	}
	wantRoot := gethcommon.BytesToHash(wantRootBytes[:])
	if wantRoot != gethtypes.EmptyReceiptsHash && len(hdr.parsed.RawTransactions) == 0 {
		return nil, gethcommon.Hash{}, false
	}
	return hdr, wantRoot, true
}

// HasAvail reports whether a peer (or brokered shared store) is known to hold
// receipts for hash. On direct peer transports with active peers, hot paths
// skip blind peer store RPCs until a peer advertises the block via NotifyHeld;
// on brokered transports (zero direct peers) it returns true so callers still
// query the shared store.
func (h *ReceiptMeshHub) HasAvail(projectId, networkId string, hash [32]byte) bool {
	if h == nil || h.mesh == nil {
		return false
	}
	if len(h.mesh.Peers(h.scope)) == 0 {
		return true
	}
	return h.lookupAvail(receiptStoreKey(projectId, networkId, hexHash(hash))) != ""
}

// PullReceipts attempts a wall-clock-bounded pull-on-miss for block hash from a
// peer in the mesh, cryptographically authenticates the receipts against the
// receiving instance's own hash-verified header (receiptsRoot via DeriveSha +
// RawTransactions tx hashes + logsBloom), and reconstructs canonical log-only
// records (fromLogs=true) from ONLY authenticated fields. Unauthenticated
// RPC-only receipt fields (e.g. effectiveGasPrice, from, to) are never copied
// or served from peer pulls. Both transport I/O and synchronous verification
// are bounded by ctx's wall-clock deadline.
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
	if gate != nil && gate.prof().foreignRoots {
		return nil, "", false
	}
	// Pre-gate on local header hash verification and transaction hash availability
	// before issuing any peer store RPC so unverified or newHeads-only headers
	// never waste peer I/O or inflate verify_failed metrics.
	if _, _, ok := headerCanVerifyPeerReceipts(localHeader, hash); !ok {
		return nil, "", false
	}

	type pullResult struct {
		r      *heldReceipts
		peerID string
		hit    bool
	}
	resCh := make(chan pullResult, 1)
	go func() {
		key := receiptStoreKey(projectId, networkId, hexHash(hash))
		preferred := h.lookupAvail(key)
		raw, peerID, found := h.store.Get(ctx, key, &transport.GetOptions{
			PreferredPeer: preferred,
		})
		if !found || len(raw) == 0 {
			resCh <- pullResult{}
			return
		}
		if ctx.Err() != nil {
			telemetry.CounterHandle(telemetry.MetricMeshStoreRequestsTotal, chainReceiptsNamespace, "client", "timeout").Inc()
			resCh <- pullResult{peerID: peerID}
			return
		}
		r, err := verifyAndBuildPeerLogs(ctx, raw, hash, localHeader, wantIndex)
		if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			telemetry.CounterHandle(telemetry.MetricMeshStoreRequestsTotal, chainReceiptsNamespace, "client", "timeout").Inc()
			resCh <- pullResult{peerID: peerID}
			return
		}
		if errors.Is(err, errPeerReceiptsUnsupported) {
			telemetry.CounterHandle(telemetry.MetricMeshStoreRequestsTotal, chainReceiptsNamespace, "client", "unsupported").Inc()
			resCh <- pullResult{peerID: peerID}
			return
		}
		if err != nil || (gate != nil && r.bloom == bloomMismatch && gate.checking()) {
			telemetry.CounterHandle(telemetry.MetricMeshStoreRequestsTotal, chainReceiptsNamespace, "client", "verify_failed").Inc()
			resCh <- pullResult{peerID: peerID}
			return
		}
		resCh <- pullResult{r: r, peerID: peerID, hit: true}
	}()

	select {
	case res := <-resCh:
		return res.r, res.peerID, res.hit
	case <-ctx.Done():
		return nil, "", false
	}
}

var (
	errPeerReceiptsUnauthenticated = errors.New("peer receipts failed commitment verification")
	errPeerReceiptsUnsupported     = errors.New("peer receipts use unsupported transaction type")
)

type verifiedPeerLogJSON struct {
	Address          string   `json:"address"`
	Topics           []string `json:"topics"`
	Data             string   `json:"data"`
	BlockHash        string   `json:"blockHash"`
	BlockNumber      string   `json:"blockNumber"`
	BlockTimestamp   string   `json:"blockTimestamp,omitempty"`
	TransactionHash  string   `json:"transactionHash"`
	TransactionIndex string   `json:"transactionIndex"`
	LogIndex         string   `json:"logIndex"`
	Removed          bool     `json:"removed"`
}

// verifyAndBuildPeerLogs cryptographically authenticates raw JSON-RPC receipts
// against a hash-verified local block header and reconstructs a fromLogs=true
// *heldReceipts containing ONLY fields proven by VerifyBlockHash + receiptsRoot
// + local header transaction hashes. Any unverified header, missing tx hashes,
// mismatched bloom/receiptsRoot, or custom unencodable receipt type fails closed.
func verifyAndBuildPeerLogs(
	ctx context.Context,
	raw json.RawMessage,
	expectedHash [32]byte,
	localHeader *chainHeader,
	wantIndex bool,
) (*heldReceipts, error) {
	hdr, wantRoot, ok := headerCanVerifyPeerReceipts(localHeader, expectedHash)
	if !ok {
		return nil, errPeerReceiptsUnauthenticated
	}

	var raws []json.RawMessage
	if err := common.SonicCfg.Unmarshal(raw, &raws); err != nil {
		return nil, err
	}

	if len(raws) == 0 {
		if wantRoot != gethtypes.EmptyReceiptsHash || len(hdr.parsed.RawTransactions) > 0 {
			return nil, errPeerReceiptsUnauthenticated
		}
		for _, b := range hdr.bloom {
			if b != 0 {
				return nil, errPeerReceiptsUnauthenticated
			}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return parseLogs([]byte("[]"), expectedHash, hdr, true, true, true, wantIndex)
	}

	// Require the locally fetched block header to supply string tx hashes
	// matching len(raws). Trust note: header hash verification proves
	// transactionsRoot and receiptsRoot (which cryptographically authenticates
	// every log's address, topics, data, order, and receipt bloom), while
	// RawTransactions is locally sourced from the receiving instance's own
	// upstream eth_getBlockByNumber(..., false) fetch rather than from peers.
	if len(hdr.parsed.RawTransactions) != len(raws) {
		return nil, errPeerReceiptsUnauthenticated
	}
	headerTxHashes := make([]string, len(raws))
	for i, tx := range hdr.parsed.RawTransactions {
		var s string
		switch v := tx.(type) {
		case string:
			s = v
		case map[string]any:
			s, _ = v["hash"].(string)
		}
		if len(s) != 66 {
			return nil, errPeerReceiptsUnauthenticated
		}
		var txBytes [32]byte
		if !decodeHex32(s, &txBytes) {
			return nil, errPeerReceiptsUnauthenticated
		}
		headerTxHashes[i] = strings.ToLower(s)
	}

	receipts := make(gethtypes.Receipts, len(raws))
	var combinedBloom gethtypes.Bloom
	var prevCumGas uint64

	for i, item := range raws {
		if i&15 == 0 && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var meta struct {
			Type             string `json:"type"`
			BlockHash        string `json:"blockHash"`
			BlockNumber      string `json:"blockNumber"`
			TransactionHash  string `json:"transactionHash"`
			TransactionIndex string `json:"transactionIndex"`
			GasUsed          string `json:"gasUsed"`
		}
		if err := common.SonicCfg.Unmarshal(item, &meta); err != nil {
			return nil, err
		}
		if !strings.EqualFold(meta.BlockHash, hdr.hashHex) || !strings.EqualFold(meta.TransactionHash, headerTxHashes[i]) {
			return nil, errPeerReceiptsUnauthenticated
		}
		bn, err := common.HexToInt64(meta.BlockNumber)
		if err != nil || bn < 0 || uint64(bn) != hdr.number {
			return nil, errPeerReceiptsUnauthenticated
		}
		txIdx, err := common.HexToInt64(meta.TransactionIndex)
		if err != nil || txIdx != int64(i) {
			return nil, errPeerReceiptsUnauthenticated
		}
		// Classify custom L2 deposit/system receipt types (> EIP-7702) before
		// invoking standard go-ethereum Receipt JSON decoding so non-standard
		// L2 receipt schemas fail closed as unsupported rather than verify_failed.
		if meta.Type != "" {
			txType, terr := common.HexToInt64(meta.Type)
			if terr != nil || txType < 0 {
				return nil, errPeerReceiptsUnauthenticated
			}
			if txType > int64(gethtypes.SetCodeTxType) {
				return nil, errPeerReceiptsUnsupported
			}
		}

		var rcpt gethtypes.Receipt
		if err := rcpt.UnmarshalJSON(item); err != nil {
			return nil, err
		}
		// Standard Ethereum trie commitment verification only supports legacy
		// through EIP-7702 receipt types; custom L2 deposit/system receipt types
		// fail closed without inflating cryptographic verify_failed alerts.
		if rcpt.Type > gethtypes.SetCodeTxType {
			return nil, errPeerReceiptsUnsupported
		}
		// Reject malformed/null log entries before invoking geth's CreateBloom
		// (which dereferences every *types.Log pointer in rcpt.Logs).
		for _, lg := range rcpt.Logs {
			if lg == nil {
				return nil, errPeerReceiptsUnauthenticated
			}
		}
		if rcpt.CumulativeGasUsed < prevCumGas {
			return nil, errPeerReceiptsUnauthenticated
		}
		if meta.GasUsed != "" {
			gu, gerr := common.HexToInt64(meta.GasUsed)
			if gerr != nil || gu < 0 || uint64(gu) != rcpt.CumulativeGasUsed-prevCumGas {
				return nil, errPeerReceiptsUnauthenticated
			}
		}
		prevCumGas = rcpt.CumulativeGasUsed

		// Recompute per-receipt logsBloom from the actual logs so a peer cannot
		// spoof a matching bloom alongside modified logs.
		if rcpt.Bloom != gethtypes.CreateBloom(&rcpt) {
			return nil, errPeerReceiptsUnauthenticated
		}
		for bIdx := range combinedBloom {
			combinedBloom[bIdx] |= rcpt.Bloom[bIdx]
		}
		receipts[i] = &rcpt
	}

	if len(hdr.bloom) == len(combinedBloom) && !bytes.Equal(combinedBloom[:], hdr.bloom) {
		return nil, errPeerReceiptsUnauthenticated
	}

	gotRoot := gethtypes.DeriveSha(receipts, gethtrie.NewStackTrie(nil))
	if gotRoot != wantRoot {
		return nil, errPeerReceiptsUnauthenticated
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	// Reconstruct canonical log JSON exclusively from cryptographically verified
	// receipt logs + authenticated header/tx fields (zero unverified peer bytes).
	blockNumHex := hexutil.EncodeUint64(hdr.number)
	var logList []verifiedPeerLogJSON
	var logIdx uint64
	for i, rcpt := range receipts {
		txIdxHex := hexutil.EncodeUint64(uint64(i))
		txHashHex := headerTxHashes[i]
		for _, lg := range rcpt.Logs {
			topics := make([]string, len(lg.Topics))
			for ti, tp := range lg.Topics {
				topics[ti] = strings.ToLower(tp.Hex())
			}
			dataHex := "0x"
			if len(lg.Data) > 0 {
				dataHex = hexutil.Encode(lg.Data)
			}
			logList = append(logList, verifiedPeerLogJSON{
				Address:          strings.ToLower(lg.Address.Hex()),
				Topics:           topics,
				Data:             dataHex,
				BlockHash:        hdr.hashHex,
				BlockNumber:      blockNumHex,
				BlockTimestamp:   hdr.parsed.Timestamp,
				TransactionHash:  txHashHex,
				TransactionIndex: txIdxHex,
				LogIndex:         hexutil.EncodeUint64(logIdx),
				Removed:          false,
			})
			logIdx++
		}
	}
	if logList == nil {
		logList = []verifiedPeerLogJSON{}
	}
	canonicalLogs, err := common.SonicCfg.Marshal(logList)
	if err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return parseLogs(canonicalLogs, expectedHash, hdr, len(logList) == 0, true, true, wantIndex)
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

// IsReceiptOwner reports whether this instance owns fetching block hash's
// background receipts. Direct P2P uses zero-RTT HRW ranking; brokered transports
// without direct peer lists (e.g. Redis) use a short-lived transport lease so
// cold misses also deduplicate across instances.
func (h *ReceiptMeshHub) IsReceiptOwner(ctx context.Context, projectId, networkId string, hash [32]byte) bool {
	if h == nil || h.mesh == nil {
		return true
	}
	key := receiptStoreKey(projectId, networkId, hexHash(hash))
	if len(h.mesh.Peers(h.scope)) == 0 {
		lctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
		won, err := h.mesh.Transport().TryAcquireLease(lctx, h.scope, chainReceiptsNamespace+"/"+key, 5*time.Second)
		cancel()
		if err != nil {
			return true
		}
		return won
	}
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
