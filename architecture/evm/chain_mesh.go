package evm

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/erpc/erpc/mesh"
	"github.com/erpc/erpc/mesh/transport"
	"github.com/erpc/erpc/telemetry"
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
// peer in the mesh, then runs full local verification against localHeader and
// gate before returning. Invalid or bloom-mismatching peer payloads are always
// rejected.
func (h *ReceiptMeshHub) PullReceipts(
	ctx context.Context,
	projectId, networkId string,
	hash [32]byte,
	localHeader *chainHeader,
	gate *bloomGate,
	wantIndex bool,
) (*heldReceipts, string, bool) {
	if h == nil || localHeader == nil {
		return nil, "", false
	}
	key := receiptStoreKey(projectId, networkId, hexHash(hash))
	preferred := h.lookupAvail(key)
	raw, peerID, found := h.store.Get(ctx, key, &transport.GetOptions{
		PreferredPeer: preferred,
	})
	if !found || len(raw) == 0 {
		return nil, "", false
	}

	empty := gate != nil && gate.empty(localHeader)
	r, err := parseReceipts(raw, hash, localHeader, empty, wantIndex)
	if err != nil || (gate != nil && r.bloom == bloomMismatch && gate.checking()) {
		telemetry.CounterHandle(telemetry.MetricMeshStoreRequestsTotal, chainReceiptsNamespace, "client", "verify_failed").Inc()
		return nil, peerID, false
	}
	return r, peerID, true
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
