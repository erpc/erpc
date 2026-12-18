package mesh

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/mesh/transport"
	"github.com/rs/zerolog"
)

const (
	sharedCounterTopicName = "shared/counter"
	sharedHeadTopicName    = "poller/evm/latest"
	sharedKVNamespace      = "shared/kv"
	headLeaseNamespace     = "poller/evm/latest"
)

type counterEnvelope struct {
	Key   string                 `json:"k"`
	State data.CounterInt64State `json:"s"`
}

type headEnvelope struct {
	Key   string               `json:"k"`
	State data.SharedHeadState `json:"s"`
}

type kvRecord struct {
	val       []byte
	expiresAt time.Time
}

// ConnectorAdapter implements data.Connector and data.HeadMeshConnector directly
// on top of a generic Mesh (Topic + Store + Lease). This lets state pollers,
// shared counters, and Head Mesh run completely without Redis when using direct
// peer-to-peer transport, or seamlessly over Redis when configured.
type ConnectorAdapter struct {
	mesh         *Mesh
	scope        transport.Scope
	counterTopic *Topic[counterEnvelope]
	headTopic    *Topic[headEnvelope]
	kvStore      *Store
	lockLease    *Lease
	headLease    *Lease

	kvMu sync.RWMutex
	kv   map[string]kvRecord

	subMu       sync.RWMutex
	counterSubs map[string]map[uint64]chan data.CounterInt64State
	headSubs    map[string]map[uint64]chan data.SharedHeadState
	nextSubID   uint64

	headCacheMu sync.RWMutex
	latestHeads map[string]data.SharedHeadState

	peerAdmitMu  sync.Mutex
	seenPeerIDs  map[string]struct{}
	peerAdmitCbs []func()
}

var (
	_ data.Connector             = (*ConnectorAdapter)(nil)
	_ data.HeadMeshConnector     = (*ConnectorAdapter)(nil)
	_ data.HeadMeshRanker        = (*ConnectorAdapter)(nil)
	_ data.CounterOwnerPersister = (*ConnectorAdapter)(nil)
	_ data.PeerAdmissionNotifier = (*ConnectorAdapter)(nil)
)

// NewConnectorAdapter creates a data.Connector + data.HeadMeshConnector backed
// by m. It registers handlers on m before returning.
func NewConnectorAdapter(m *Mesh, scope transport.Scope) *ConnectorAdapter {
	scope = transport.NormalizeScope(scope)
	a := &ConnectorAdapter{
		mesh:         m,
		scope:        scope,
		counterTopic: NewTopic[counterEnvelope](m, sharedCounterTopicName, scope),
		headTopic:    NewTopic[headEnvelope](m, sharedHeadTopicName, scope),
		kvStore:      NewStore(m, sharedKVNamespace, scope),
		// Share the KV namespace so the elected lock owner and KV owner for any
		// counter key are always the exact same instance on direct transport.
		lockLease:   NewLease(m, sharedKVNamespace, scope),
		headLease:   NewLease(m, headLeaseNamespace, scope),
		kv:           make(map[string]kvRecord),
		counterSubs: make(map[string]map[uint64]chan data.CounterInt64State),
		headSubs:    make(map[string]map[uint64]chan data.SharedHeadState),
		latestHeads: make(map[string]data.SharedHeadState),
		seenPeerIDs: make(map[string]struct{}),
	}

	for _, p := range m.Peers(scope) {
		a.seenPeerIDs[p.ID] = struct{}{}
	}
	m.OnPeersChanged(a.onPeersChanged)

	a.counterTopic.Subscribe(func(_ string, _ string, env counterEnvelope) {
		a.dispatchCounter(env.Key, env.State)
	})
	a.headTopic.Subscribe(func(_ string, _ string, env headEnvelope) {
		a.dispatchHead(env.Key, env.State)
	})
	a.kvStore.RegisterLocal(a.localGet, a.localPut)
	return a
}

// NewSharedStateRegistry constructs a full data.SharedStateRegistry (which also
// implements data.HeadMeshRegistry) backed entirely by Mesh.
func NewSharedStateRegistry(
	appCtx context.Context,
	logger *zerolog.Logger,
	m *Mesh,
	cfg *common.SharedStateConfig,
) data.SharedStateRegistry {
	if cfg == nil {
		enabled := true
		followerOnly := m.IsFollowerOnly()
		cfg = &common.SharedStateConfig{
			ClusterKey: "mesh",
			HeadMesh: &common.HeadMeshConfig{
				Enabled:      &enabled,
				FollowerOnly: &followerOnly,
			},
		}
	}
	adapter := NewConnectorAdapter(m, transport.ScopeRegion)
	return data.NewSharedStateRegistryWithConnector(appCtx, logger, cfg, m.Self().ID, adapter)
}

type shadowHeadMeshWrapper struct {
	data.SharedStateRegistry
	primaryHeadMesh data.HeadMeshRegistry
	shadowHeadMesh  data.HeadMeshRegistry
}

var (
	_ data.SharedStateRegistry    = (*shadowHeadMeshWrapper)(nil)
	_ data.HeadMeshRegistry       = (*shadowHeadMeshWrapper)(nil)
	_ data.ShadowHeadMeshProvider = (*shadowHeadMeshWrapper)(nil)
)

func (w *shadowHeadMeshWrapper) HeadMeshConfig() *common.HeadMeshConfig {
	if w.primaryHeadMesh != nil {
		return w.primaryHeadMesh.HeadMeshConfig()
	}
	return nil
}

func (w *shadowHeadMeshWrapper) HeadMeshInstanceID() string {
	if w.primaryHeadMesh != nil {
		return w.primaryHeadMesh.HeadMeshInstanceID()
	}
	return ""
}

func (w *shadowHeadMeshWrapper) GetSharedHead(key string) data.SharedHeadVariable {
	if w.primaryHeadMesh != nil {
		return w.primaryHeadMesh.GetSharedHead(key)
	}
	return nil
}

func (w *shadowHeadMeshWrapper) ShadowHeadMeshRegistry() data.HeadMeshRegistry {
	return w.shadowHeadMesh
}

// WithShadowHeadMesh wraps primary so all live SharedStateRegistry and
// HeadMeshRegistry operations continue targeting primary (for example, an
// existing Redis shared state) untouched, while EvmStatePoller also mirrors
// heads through shadow in strict observe-only mode for side-by-side telemetry.
func WithShadowHeadMesh(primary data.SharedStateRegistry, shadow data.HeadMeshRegistry) data.SharedStateRegistry {
	if primary == nil || shadow == nil {
		return primary
	}
	primaryHM, _ := primary.(data.HeadMeshRegistry)
	return &shadowHeadMeshWrapper{
		SharedStateRegistry: primary,
		primaryHeadMesh:     primaryHM,
		shadowHeadMesh:      shadow,
	}
}

func (w *shadowHeadMeshWrapper) Wait() {
	if w.SharedStateRegistry != nil {
		w.SharedStateRegistry.Wait()
	}
	if reg, ok := w.shadowHeadMesh.(data.SharedStateRegistry); ok {
		reg.Wait()
	}
}

type activeHeadMeshWrapper struct {
	data.SharedStateRegistry
	activeHeadMesh data.HeadMeshRegistry
}

var (
	_ data.SharedStateRegistry = (*activeHeadMeshWrapper)(nil)
	_ data.HeadMeshRegistry    = (*activeHeadMeshWrapper)(nil)
)

func (w *activeHeadMeshWrapper) HeadMeshConfig() *common.HeadMeshConfig {
	if w.activeHeadMesh != nil {
		return w.activeHeadMesh.HeadMeshConfig()
	}
	return nil
}

func (w *activeHeadMeshWrapper) HeadMeshInstanceID() string {
	if w.activeHeadMesh != nil {
		return w.activeHeadMesh.HeadMeshInstanceID()
	}
	return ""
}

func (w *activeHeadMeshWrapper) GetSharedHead(key string) data.SharedHeadVariable {
	if w.activeHeadMesh != nil {
		return w.activeHeadMesh.GetSharedHead(key)
	}
	return nil
}

func (w *activeHeadMeshWrapper) Wait() {
	if w.SharedStateRegistry != nil {
		w.SharedStateRegistry.Wait()
	}
	if reg, ok := w.activeHeadMesh.(data.SharedStateRegistry); ok {
		reg.Wait()
	}
}

// WithActiveHeadMesh wraps primary so durable SharedStateRegistry counters
// (such as operator cordons and finalized watermarks) and configured timing
// budgets (updateMaxWait, lockTtl, lockMaxWait) remain on primary (for example
// Redis), while active HeadMeshRegistry operations (head leases and live head
// broadcasts) run directly over the Peer Mesh.
func WithActiveHeadMesh(primary data.SharedStateRegistry, active data.HeadMeshRegistry) data.SharedStateRegistry {
	if primary == nil || active == nil {
		return primary
	}
	return &activeHeadMeshWrapper{
		SharedStateRegistry: primary,
		activeHeadMesh:      active,
	}
}

func (a *ConnectorAdapter) Id() string {
	return "mesh-" + a.mesh.Self().ID
}

func (a *ConnectorAdapter) localGet(_ context.Context, key string) ([]byte, bool, error) {
	a.kvMu.RLock()
	rec, ok := a.kv[key]
	a.kvMu.RUnlock()
	if !ok {
		return nil, false, nil
	}
	if !rec.expiresAt.IsZero() && time.Now().After(rec.expiresAt) {
		a.kvMu.Lock()
		delete(a.kv, key)
		a.kvMu.Unlock()
		return nil, false, nil
	}
	return bytes.Clone(rec.val), true, nil
}

func (a *ConnectorAdapter) localPut(_ context.Context, key string, val []byte, ttl time.Duration) error {
	var exp time.Time
	if ttl > 0 {
		exp = time.Now().Add(ttl)
	}
	a.kvMu.Lock()
	a.kv[key] = kvRecord{val: bytes.Clone(val), expiresAt: exp}
	a.kvMu.Unlock()
	return nil
}

func kvKey(partitionKey, rangeKey string) string {
	return partitionKey + "|" + rangeKey
}

func (a *ConnectorAdapter) Get(ctx context.Context, _, partitionKey, rangeKey string, _ interface{}) ([]byte, error) {
	k := kvKey(partitionKey, rangeKey)
	// Read authoritative state from the HRW owner (or shared broker when no
	// direct peers exist) so counter reconciliation does not rely on a stale
	// peer-local copy. Fall back to local cache if the remote store misses.
	peers := a.mesh.Peers(a.scope)
	isLocalOwner := false
	var preferredPeer string
	if len(peers) > 0 {
		if owner, ok := a.mesh.Transport().Owner(a.scope, sharedKVNamespace+"/"+k); ok {
			if owner.ID == a.mesh.Self().ID {
				isLocalOwner = true
			} else {
				preferredPeer = owner.ID
			}
		}
	}
	if isLocalOwner {
		if val, ok, _ := a.localGet(ctx, k); ok {
			return val, nil
		}
	}
	var opts *transport.GetOptions
	if preferredPeer != "" {
		opts = &transport.GetOptions{PreferredPeer: preferredPeer}
	}
	if val, _, ok := a.kvStore.Get(ctx, k, opts); ok {
		_ = a.localPut(ctx, k, val, 2*time.Minute)
		return val, nil
	}
	if !isLocalOwner {
		if val, ok, _ := a.localGet(ctx, k); ok {
			return val, nil
		}
	}
	return nil, common.NewErrRecordNotFound(partitionKey, rangeKey, a.Id())
}

func (a *ConnectorAdapter) Set(ctx context.Context, partitionKey, rangeKey string, value []byte, ttl *time.Duration) error {
	var d time.Duration
	if ttl != nil {
		d = *ttl
	}
	k := kvKey(partitionKey, rangeKey)
	_ = a.localPut(ctx, k, value, d)
	// Best-effort replication to HRW owner / Redis backing store.
	_ = a.kvStore.Put(ctx, k, value, d)
	return nil
}

func (a *ConnectorAdapter) Delete(_ context.Context, partitionKey, rangeKey string) error {
	a.kvMu.Lock()
	delete(a.kv, kvKey(partitionKey, rangeKey))
	a.kvMu.Unlock()
	return nil
}

func (a *ConnectorAdapter) List(_ context.Context, _ string, _ int, _ string) ([]data.KeyValuePair, string, error) {
	return nil, "", nil
}

type noopMeshLock struct{}

func (noopMeshLock) Unlock(_ context.Context) error { return nil }
func (noopMeshLock) IsNil() bool                    { return false }

// OnPeerAdmitted implements data.PeerAdmissionNotifier so registries that
// initialized counters before the first peer handshake completed can re-fetch
// existing snapshots once peers join.
func (a *ConnectorAdapter) OnPeerAdmitted(fn func()) {
	if a == nil || fn == nil {
		return
	}
	a.peerAdmitMu.Lock()
	a.peerAdmitCbs = append(a.peerAdmitCbs, fn)
	a.peerAdmitMu.Unlock()
}

func (a *ConnectorAdapter) onPeersChanged() {
	peers := a.mesh.Peers(a.scope)
	a.peerAdmitMu.Lock()
	admittedNew := false
	for _, p := range peers {
		if _, seen := a.seenPeerIDs[p.ID]; !seen {
			a.seenPeerIDs[p.ID] = struct{}{}
			admittedNew = true
		}
	}
	var cbs []func()
	if admittedNew {
		cbs = append(cbs, a.peerAdmitCbs...)
	}
	a.peerAdmitMu.Unlock()

	for _, cb := range cbs {
		cb()
	}
}

// IsCounterOwner implements data.CounterOwnerPersister. Returns true on direct
// P2P clusters when this instance is the single HRW KV owner for key.
func (a *ConnectorAdapter) IsCounterOwner(key string) bool {
	if len(a.mesh.Peers(a.scope)) == 0 {
		return false
	}
	owner, ok := a.mesh.Transport().Owner(a.scope, sharedKVNamespace+"/"+kvKey(key, "value"))
	return ok && owner.ID == a.mesh.Self().ID
}

func (a *ConnectorAdapter) Lock(ctx context.Context, key string, ttl, _ time.Duration) (data.DistributedLock, error) {
	k := kvKey(key, "value")
	var acquired bool
	var err error
	if len(a.mesh.Peers(a.scope)) == 0 {
		// On brokered transports (e.g. Redis) with no direct peer ring, allow
		// even follower-only pods to take the short counter-reconciliation lock
		// so one-shot admin updates persist to Redis while followerOnly still
		// prevents them from leading state pollers.
		acquired, err = a.mesh.Transport().TryAcquireLease(ctx, a.scope, sharedKVNamespace+"/"+k, ttl)
	} else {
		acquired, err = a.lockLease.TryAcquire(ctx, k, ttl)
	}
	if err != nil {
		return nil, err
	}
	if !acquired {
		return nil, errors.New("lock already taken")
	}
	return noopMeshLock{}, nil
}

func (a *ConnectorAdapter) WatchCounterInt64(_ context.Context, key string) (<-chan data.CounterInt64State, func(), error) {
	ch := make(chan data.CounterInt64State, 64)
	a.subMu.Lock()
	id := a.nextSubID
	a.nextSubID++
	if a.counterSubs[key] == nil {
		a.counterSubs[key] = make(map[uint64]chan data.CounterInt64State)
	}
	a.counterSubs[key][id] = ch
	a.subMu.Unlock()

	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			a.subMu.Lock()
			if m := a.counterSubs[key]; m != nil {
				delete(m, id)
				if len(m) == 0 {
					delete(a.counterSubs, key)
				}
			}
			a.subMu.Unlock()
			close(ch)
		})
	}
	return ch, cleanup, nil
}

func (a *ConnectorAdapter) PublishCounterInt64(ctx context.Context, key string, value data.CounterInt64State) error {
	return a.counterTopic.Publish(ctx, key, counterEnvelope{Key: key, State: value})
}

func (a *ConnectorAdapter) dispatchCounter(key string, st data.CounterInt64State) {
	// Deliver broadcasts only to live counter subscribers, which validate st
	// through counter.processNewState before persisting via CounterOwnerPersister.
	// Unsubscribed owners never blindly persist unvalidated broadcasts into KV.
	a.subMu.RLock()
	for _, ch := range a.counterSubs[key] {
		select {
		case ch <- st:
		default:
		}
	}
	a.subMu.RUnlock()
}

func (a *ConnectorAdapter) WatchSharedHead(_ context.Context, key string) (<-chan data.SharedHeadState, func(), error) {
	ch := make(chan data.SharedHeadState, 64)
	a.subMu.Lock()
	id := a.nextSubID
	a.nextSubID++
	if a.headSubs[key] == nil {
		a.headSubs[key] = make(map[uint64]chan data.SharedHeadState)
	}
	a.headSubs[key][id] = ch
	a.subMu.Unlock()

	// Seed immediately if we already heard a recent head for key.
	a.headCacheMu.RLock()
	if latest, ok := a.latestHeads[key]; ok {
		cp := latest
		cp.RawHeader = bytes.Clone(latest.RawHeader)
		select {
		case ch <- cp:
		default:
		}
	}
	a.headCacheMu.RUnlock()

	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			a.subMu.Lock()
			if m := a.headSubs[key]; m != nil {
				delete(m, id)
				if len(m) == 0 {
					delete(a.headSubs, key)
				}
			}
			a.subMu.Unlock()
			close(ch)
		})
	}
	return ch, cleanup, nil
}

func (a *ConnectorAdapter) PublishSharedHead(ctx context.Context, key string, state data.SharedHeadState, _ time.Duration) error {
	a.headCacheMu.Lock()
	cp := state
	cp.RawHeader = bytes.Clone(state.RawHeader)
	a.latestHeads[key] = cp
	a.headCacheMu.Unlock()
	return a.headTopic.Publish(ctx, key, headEnvelope{Key: key, State: state})
}

func (a *ConnectorAdapter) TryAcquireHeadLease(ctx context.Context, key string, _ string, ttl time.Duration) (bool, error) {
	return a.headLease.TryAcquire(ctx, key, ttl)
}

// HeadLeaseRank implements data.HeadMeshRanker. Returns active=true for
// stateless HRW transports (DirectTransport, including single-pod scale-down
// where self ranks 0) and active=false on brokered transports (e.g. Redis).
func (a *ConnectorAdapter) HeadLeaseRank(key string) (int, bool) {
	ranked, ok := a.headLease.RankOwners(key)
	if !ok {
		return -1, false
	}
	if a.mesh.IsFollowerOnly() {
		return -1, true
	}
	self := a.mesh.Self()
	selfID := self.ID
	if selfID == "" {
		selfID = self.Addr
	}
	for i, p := range ranked {
		pid := p.ID
		if pid == "" {
			pid = p.Addr
		}
		if pid == selfID {
			return i, true
		}
	}
	return -1, true
}

// PeerLeaseRank implements data.HeadMeshRanker. Returns the peer's 0-based
// HRW lease rank for key, or -1 if stateless ranking is inactive or peerID is
// not an eligible lease owner.
func (a *ConnectorAdapter) PeerLeaseRank(key, peerID string) int {
	if peerID == "" {
		return -1
	}
	ranked, ok := a.headLease.RankOwners(key)
	if !ok {
		return -1
	}
	for i, p := range ranked {
		pid := p.ID
		if pid == "" {
			pid = p.Addr
		}
		if pid == peerID {
			return i
		}
	}
	return -1
}

func (a *ConnectorAdapter) dispatchHead(key string, st data.SharedHeadState) {
	a.headCacheMu.Lock()
	cp := st
	cp.RawHeader = bytes.Clone(st.RawHeader)
	a.latestHeads[key] = cp
	a.headCacheMu.Unlock()

	a.subMu.RLock()
	for _, ch := range a.headSubs[key] {
		select {
		case ch <- st:
		default:
		}
	}
	a.subMu.RUnlock()
}
