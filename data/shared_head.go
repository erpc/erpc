package data

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/telemetry"
	"github.com/erpc/erpc/util"
)

// HeadMeshSchemaVersion namespaces Regional Redis Head Mesh keys and pub/sub
// channels so incompatible wire formats never collide across rolling upgrades.
const HeadMeshSchemaVersion = "v1"

// SharedHeadState is the compact JSON payload broadcast over Redis pub/sub and
// stored under head:<key> for Regional Redis Head Mesh replicas.
type SharedHeadState struct {
	Number    int64           `json:"n"`
	Hash      string          `json:"h"`
	RawHeader json.RawMessage `json:"raw"`
	SentAt    int64           `json:"s"` // unix nanoseconds when leader sent the upstream poll
	RecvAt    int64           `json:"r"` // unix nanoseconds when leader received the response
	UpdatedBy string          `json:"b,omitempty"`
	// Leader is set when the publisher held the upstream's lease: only such
	// heads build a follower's trust in the leader.
	Leader bool `json:"l,omitempty"`
}

func parseSharedHeadState(raw []byte) (SharedHeadState, bool) {
	var st SharedHeadState
	if err := common.SonicCfg.Unmarshal(raw, &st); err != nil {
		return SharedHeadState{}, false
	}
	if st.Number <= 0 || st.Hash == "" || len(st.RawHeader) == 0 || st.SentAt <= 0 {
		return SharedHeadState{}, false
	}
	return st, true
}

// HeadMeshConnector is optionally implemented by SharedState connectors (such
// as RedisConnector) that support real-time header pub/sub and atomic
// single-pod leader leases.
type HeadMeshConnector interface {
	WatchSharedHead(ctx context.Context, key string) (<-chan SharedHeadState, func(), error)
	PublishSharedHead(ctx context.Context, key string, state SharedHeadState, ttl time.Duration) error
	TryAcquireHeadLease(ctx context.Context, key string, owner string, ttl time.Duration) (bool, error)
}

// HeadMeshRanker is optionally implemented by HeadMeshConnector backends with
// deterministic local HRW ranking (direct P2P mesh).
type HeadMeshRanker interface {
	HeadLeaseRank(key string) (rank int, active bool)
	PeerLeaseRank(key, peerID string) int
}

// SharedHeadVariable coordinates regional head-header sharing and leader
// election for a single upstream key.
type SharedHeadVariable interface {
	OnHeader(cb func(SharedHeadState))
	Publish(ctx context.Context, state SharedHeadState, ttl time.Duration) error
	TryAcquireLease(ctx context.Context, ttl time.Duration) (bool, error)
	Latest() (SharedHeadState, bool)
	Close()
}

// StatelessHeadLeaseChecker is optionally implemented by SharedHeadVariable
// backends with deterministic local HRW ranking (direct P2P mesh).
type StatelessHeadLeaseChecker interface {
	HeadLeaseRank() (rank int, active bool)
	PeerLeaseRank(peerID string) int
}

// HeadMeshRegistry is optionally implemented by SharedStateRegistry instances
// that expose Regional Redis Head Mesh primitives.
type HeadMeshRegistry interface {
	HeadMeshConfig() *common.HeadMeshConfig
	HeadMeshInstanceID() string
	GetSharedHead(key string) SharedHeadVariable
}

// ShadowHeadMeshProvider is optionally implemented by a SharedStateRegistry
// when an observe-only secondary Head Mesh (e.g., direct HTTP/2 Peer Mesh)
// shadows an active primary SharedStateRegistry side by side for production
// telemetry comparison without altering live traffic.
type ShadowHeadMeshProvider interface {
	ShadowHeadMeshRegistry() HeadMeshRegistry
}

type sharedHeadVariable struct {
	registry  *sharedStateRegistry
	connector HeadMeshConnector
	key       string

	mu        sync.RWMutex
	latest    SharedHeadState
	hasLatest bool
	callbacks []func(SharedHeadState)
	closed    bool
	cancel    context.CancelFunc
	watchCtx  context.Context
	started   atomic.Bool
}

func newSharedHeadVariable(r *sharedStateRegistry, hmc HeadMeshConnector, key string) *sharedHeadVariable {
	watchCtx, cancel := context.WithCancel(r.appCtx)
	return &sharedHeadVariable{
		registry:  r,
		connector: hmc,
		key:       key,
		watchCtx:  watchCtx,
		cancel:    cancel,
	}
}

func (v *sharedHeadVariable) startWatch() {
	if !v.started.CompareAndSwap(false, true) {
		return
	}
	taskName := "headMeshSync/" + v.key
	go func() {
		err := v.registry.initializer.ExecuteTasks(
			v.watchCtx,
			util.NewBootstrapTask(taskName, func(ctx context.Context) error {
				return v.initSync(taskName)
			}),
		)
		if err != nil && v.watchCtx.Err() == nil {
			v.registry.logger.Warn().Err(err).Str("key", v.key).Msg("failed to setup shared head mesh sync on initial attempt (will retry in background)")
		}
	}()
}

func (v *sharedHeadVariable) initSync(taskName string) error {
	defer func() {
		if rc := recover(); rc != nil {
			telemetry.MetricUnexpectedPanicTotal.WithLabelValues(
				"shared-state-head-sync",
				fmt.Sprintf("connector:%s cluster:%s", v.registry.connector.Id(), v.registry.clusterKey),
				common.ErrorFingerprint(rc),
			).Inc()
			v.registry.logger.Error().
				Interface("panic", rc).
				Str("stack", string(debug.Stack())).
				Str("key", v.key).
				Msg("unexpected panic in shared head mesh sync")
			v.registry.initializer.MarkTaskAsFailed(taskName, fmt.Errorf("panic in shared head mesh sync: %v", rc))
		}
	}()

	updates, cleanup, err := v.connector.WatchSharedHead(v.watchCtx, v.key)
	if err != nil {
		return err
	}

	go func() {
		if cleanup != nil {
			defer cleanup()
		}
		for {
			select {
			case <-v.watchCtx.Done():
				return
			case st, ok := <-updates:
				if !ok {
					if v.watchCtx.Err() == nil {
						v.registry.initializer.MarkTaskAsFailed(taskName, errors.New("shared head mesh sync channel closed unexpectedly"))
					}
					return
				}
				v.processRemote(st)
			}
		}
	}()
	return nil
}

func (v *sharedHeadVariable) processRemote(st SharedHeadState) {
	if st.Number <= 0 || st.Hash == "" || len(st.RawHeader) == 0 || st.SentAt <= 0 {
		return
	}
	// Ignore our own echoes from pub/sub or initial GET.
	if st.UpdatedBy != "" && st.UpdatedBy == v.registry.instanceId {
		return
	}
	st.RawHeader = bytes.Clone(st.RawHeader)

	v.mu.Lock()
	if v.closed {
		v.mu.Unlock()
		return
	}
	// An older head still reaches the callbacks when it is the leader's: a
	// fallback fetch sent after it may have landed first, and followers
	// count the leader's heads toward trust.
	newer := !v.hasLatest || st.SentAt > v.latest.SentAt
	if !newer && !st.Leader {
		v.mu.Unlock()
		return
	}
	if newer {
		v.latest = st
		v.hasLatest = true
	}
	cbs := make([]func(SharedHeadState), len(v.callbacks))
	copy(cbs, v.callbacks)
	v.mu.Unlock()

	for _, cb := range cbs {
		if cb != nil {
			cb(st)
		}
	}
}

func (v *sharedHeadVariable) OnHeader(cb func(SharedHeadState)) {
	if cb == nil {
		return
	}
	v.mu.Lock()
	if v.closed {
		v.mu.Unlock()
		return
	}
	v.callbacks = append(v.callbacks, cb)
	hasLatest := v.hasLatest
	latest := v.latest
	if hasLatest {
		latest.RawHeader = bytes.Clone(latest.RawHeader)
	}
	v.mu.Unlock()

	if hasLatest {
		cb(latest)
	}
}

func (v *sharedHeadVariable) Publish(ctx context.Context, state SharedHeadState, ttl time.Duration) error {
	if state.Number <= 0 || state.Hash == "" || len(state.RawHeader) == 0 || state.SentAt <= 0 {
		return errors.New("invalid shared head state")
	}
	state.UpdatedBy = v.registry.instanceId
	return v.connector.PublishSharedHead(ctx, v.key, state, ttl)
}

var _ StatelessHeadLeaseChecker = (*sharedHeadVariable)(nil)

func (v *sharedHeadVariable) TryAcquireLease(ctx context.Context, ttl time.Duration) (bool, error) {
	if ttl <= 0 {
		ttl = 15 * time.Second
	}
	return v.connector.TryAcquireHeadLease(ctx, v.key, v.registry.instanceId, ttl)
}

func (v *sharedHeadVariable) HeadLeaseRank() (int, bool) {
	if ranker, ok := v.connector.(HeadMeshRanker); ok {
		return ranker.HeadLeaseRank(v.key)
	}
	return -1, false
}

func (v *sharedHeadVariable) PeerLeaseRank(peerID string) int {
	if ranker, ok := v.connector.(HeadMeshRanker); ok {
		return ranker.PeerLeaseRank(v.key, peerID)
	}
	return -1
}

func (v *sharedHeadVariable) Latest() (SharedHeadState, bool) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if !v.hasLatest {
		return SharedHeadState{}, false
	}
	cp := v.latest
	cp.RawHeader = bytes.Clone(cp.RawHeader)
	return cp, true
}

func (v *sharedHeadVariable) Close() {
	v.mu.Lock()
	if v.closed {
		v.mu.Unlock()
		return
	}
	v.closed = true
	v.callbacks = nil
	v.mu.Unlock()
	v.cancel()
}

// ---------------------------------------------------------------------------
// In-memory multi-pod HeadMesh hub for deterministic unit & race tests
// ---------------------------------------------------------------------------

// InMemoryHeadMeshHub simulates a shared regional Redis instance for head
// pub/sub and atomic leader leases across multiple in-process eRPC replicas.
type InMemoryHeadMeshHub struct {
	mu         sync.Mutex
	leases     map[string]inMemoryHeadLease
	heads      map[string]SharedHeadState
	subs       map[string][]*headSubscriberChannel
	leaseErr   error
	publishErr error
	dropPubSub bool
	nowFn      func() time.Time
}

type inMemoryHeadLease struct {
	owner     string
	expiresAt time.Time
}

// NewInMemoryHeadMeshHub constructs an in-memory multi-pod HeadMesh hub.
func NewInMemoryHeadMeshHub() *InMemoryHeadMeshHub {
	return &InMemoryHeadMeshHub{
		leases: make(map[string]inMemoryHeadLease),
		heads:  make(map[string]SharedHeadState),
		subs:   make(map[string][]*headSubscriberChannel),
		nowFn:  time.Now,
	}
}

func (h *InMemoryHeadMeshHub) now() time.Time {
	if h.nowFn != nil {
		return h.nowFn()
	}
	return time.Now()
}

// SetLeaseError injects an error returned by TryAcquireHeadLease (nil clears).
func (h *InMemoryHeadMeshHub) SetLeaseError(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.leaseErr = err
}

// SetDropPubSub simulates Redis pub/sub stalls when true (headers are not delivered).
func (h *InMemoryHeadMeshHub) SetDropPubSub(drop bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.dropPubSub = drop
}

// ExpireAllLeases immediately expires all leader leases (simulating TTL expiry).
func (h *InMemoryHeadMeshHub) ExpireAllLeases() {
	h.mu.Lock()
	defer h.mu.Unlock()
	clear(h.leases)
}

// NewConnector returns a Connector backed by a local MemoryConnector plus this
// shared HeadMesh hub, suitable for NewSharedStateRegistryWithConnector in tests.
func (h *InMemoryHeadMeshHub) NewConnector(appCtx context.Context, base Connector) Connector {
	return &inMemoryHeadMeshConnector{Connector: base, hub: h}
}

type inMemoryHeadMeshConnector struct {
	Connector
	hub *InMemoryHeadMeshHub
}

func (c *inMemoryHeadMeshConnector) WatchSharedHead(ctx context.Context, key string) (<-chan SharedHeadState, func(), error) {
	sc := newHeadSubscriberChannel()
	c.hub.mu.Lock()
	c.hub.subs[key] = append(c.hub.subs[key], sc)
	initial, hasInitial := c.hub.heads[key]
	drop := c.hub.dropPubSub
	c.hub.mu.Unlock()

	if hasInitial && !drop {
		initial.RawHeader = bytes.Clone(initial.RawHeader)
		sc.sendKeepLatest(initial)
	}

	cleanup := func() {
		c.hub.mu.Lock()
		list := c.hub.subs[key]
		out := list[:0]
		for _, item := range list {
			if item != sc {
				out = append(out, item)
			}
		}
		if len(out) == 0 {
			delete(c.hub.subs, key)
		} else {
			c.hub.subs[key] = out
		}
		c.hub.mu.Unlock()
		sc.close()
	}
	return sc.ch, cleanup, nil
}

func (c *inMemoryHeadMeshConnector) PublishSharedHead(ctx context.Context, key string, state SharedHeadState, ttl time.Duration) error {
	c.hub.mu.Lock()
	if c.hub.publishErr != nil {
		err := c.hub.publishErr
		c.hub.mu.Unlock()
		return err
	}
	state.RawHeader = bytes.Clone(state.RawHeader)
	c.hub.heads[key] = state
	drop := c.hub.dropPubSub
	subs := make([]*headSubscriberChannel, len(c.hub.subs[key]))
	copy(subs, c.hub.subs[key])
	c.hub.mu.Unlock()

	if !drop {
		for _, sc := range subs {
			cp := state
			cp.RawHeader = bytes.Clone(state.RawHeader)
			sc.sendKeepLatest(cp)
		}
	}
	return nil
}

func (c *inMemoryHeadMeshConnector) TryAcquireHeadLease(ctx context.Context, key string, owner string, ttl time.Duration) (bool, error) {
	c.hub.mu.Lock()
	defer c.hub.mu.Unlock()
	if c.hub.leaseErr != nil {
		return false, c.hub.leaseErr
	}
	now := c.hub.now()
	cur, exists := c.hub.leases[key]
	if !exists || !now.Before(cur.expiresAt) || cur.owner == owner {
		c.hub.leases[key] = inMemoryHeadLease{owner: owner, expiresAt: now.Add(ttl)}
		return true, nil
	}
	return false, nil
}
