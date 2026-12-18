package mesh

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/erpc/erpc/mesh/discovery"
	"github.com/erpc/erpc/mesh/transport"
	"github.com/rs/zerolog"
)

// Mesh is the core domain-agnostic peer sharing coordinator.
// It owns a single Transport (direct HTTP/2 or Redis fallback) and exposes
// generic typed pipelines: Topic[T] (async push), Store (pull-on-miss KV),
// and Lease (soft single-owner coordination).
type Mesh struct {
	tr           transport.Transport
	logger       zerolog.Logger
	followerOnly bool
	metrics      MetricsHooks

	mu             sync.RWMutex
	closed         bool
	peerChangeCbs  []func()
}

// MetricsHooks lets callers (e.g., telemetry wiring) observe mesh counters and
// latencies without creating circular imports.
type MetricsHooks struct {
	OnTopicMessage func(topic, direction, outcome string)
	OnStoreRequest func(namespace, direction, outcome string, dur time.Duration)
	OnPeersActive  func(scope string, count int)
}

// Options configures a Mesh instance.
type Options struct {
	Transport    transport.Transport
	FollowerOnly bool
	Logger       *zerolog.Logger
	Metrics      MetricsHooks
}

func New(opts Options) (*Mesh, error) {
	if opts.Transport == nil {
		return nil, fmt.Errorf("mesh requires a transport")
	}
	lg := zerolog.Nop()
	if opts.Logger != nil {
		lg = opts.Logger.With().Str("component", "mesh").Logger()
	}
	return &Mesh{
		tr:           opts.Transport,
		logger:       lg,
		followerOnly: opts.FollowerOnly,
		metrics:      opts.Metrics,
	}, nil
}

type peerChangeNotifier interface {
	SetOnPeersChanged(fn func())
}

func (m *Mesh) refreshPeersActiveGauge() {
	if m.metrics.OnPeersActive == nil {
		return
	}
	m.metrics.OnPeersActive(string(transport.ScopeRegion), len(m.tr.Peers(transport.ScopeRegion)))
	m.metrics.OnPeersActive(string(transport.ScopeGlobal), len(m.tr.Peers(transport.ScopeGlobal)))
}

// OnPeersChanged registers a callback invoked whenever the transport's active
// peer membership changes (in addition to the built-in active-peers gauge).
func (m *Mesh) OnPeersChanged(fn func()) {
	if m == nil || fn == nil {
		return
	}
	m.mu.Lock()
	m.peerChangeCbs = append(m.peerChangeCbs, fn)
	m.mu.Unlock()
}

func (m *Mesh) handlePeersChanged() {
	m.refreshPeersActiveGauge()
	m.mu.RLock()
	cbs := append([]func(){}, m.peerChangeCbs...)
	m.mu.RUnlock()
	for _, cb := range cbs {
		cb()
	}
}

func (m *Mesh) Start(ctx context.Context) error {
	if notifier, ok := m.tr.(peerChangeNotifier); ok {
		notifier.SetOnPeersChanged(m.handlePeersChanged)
	}
	if err := m.tr.Start(ctx); err != nil {
		return err
	}
	m.handlePeersChanged()
	return nil
}

func (m *Mesh) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	m.mu.Unlock()
	return m.tr.Close()
}

func (m *Mesh) Self() discovery.Peer {
	return m.tr.Self()
}

func (m *Mesh) Peers(scope transport.Scope) []discovery.Peer {
	peers := m.tr.Peers(scope)
	if m.metrics.OnPeersActive != nil {
		m.metrics.OnPeersActive(string(transport.NormalizeScope(scope)), len(peers))
	}
	return peers
}

func (m *Mesh) Transport() transport.Transport {
	return m.tr
}

func (m *Mesh) IsFollowerOnly() bool {
	return m.followerOnly
}

// ---------------------------------------------------------------------------
// Generic Topic[T] — async fire-and-forget push pipeline (0 ms client path)
// ---------------------------------------------------------------------------

// Topic[T] is a typed pub/sub channel over Mesh. Messages are JSON-encoded and
// delivered asynchronously to peers in the configured Scope.
type Topic[T any] struct {
	mesh  *Mesh
	name  string
	scope transport.Scope
}

func NewTopic[T any](m *Mesh, name string, scope transport.Scope) *Topic[T] {
	return &Topic[T]{
		mesh:  m,
		name:  name,
		scope: transport.NormalizeScope(scope),
	}
}

// Publish encodes val and hands it to the transport for asynchronous delivery.
// On topic metrics, direction="sent",outcome="ok" records local publish
// acceptance (enqueueing on direct transport or broker publish on Redis),
// whereas peer-side direction="received",outcome="ok" and erpc_mesh_peers_active
// provide end-to-end peer handshake and delivery evidence.
func (t *Topic[T]) Publish(ctx context.Context, key string, val T) error {
	payload, err := json.Marshal(val)
	if err != nil {
		t.record("sent", "error")
		return err
	}
	if err := t.mesh.tr.Publish(ctx, t.scope, t.name, key, payload); err != nil {
		t.record("sent", "error")
		return err
	}
	t.record("sent", "ok")
	return nil
}

func (t *Topic[T]) Subscribe(handler func(sender, key string, val T)) {
	if handler == nil {
		return
	}
	t.mesh.tr.RegisterTopic(t.name, func(_ context.Context, msg transport.Message) {
		var val T
		if err := json.Unmarshal(msg.Payload, &val); err != nil {
			t.record("received", "error")
			return
		}
		t.record("received", "ok")
		handler(msg.Sender, msg.Key, val)
	})
}

func (t *Topic[T]) record(direction, outcome string) {
	if t.mesh.metrics.OnTopicMessage != nil {
		t.mesh.metrics.OnTopicMessage(t.name, direction, outcome)
	}
}

// ---------------------------------------------------------------------------
// Generic Store — pull-on-miss KV pipeline with hard timeout & breaker
// ---------------------------------------------------------------------------

// Store provides bounded-latency pull-on-miss KV lookups across peers in scope.
type Store struct {
	mesh      *Mesh
	namespace string
	scope     transport.Scope
}

func NewStore(m *Mesh, namespace string, scope transport.Scope) *Store {
	return &Store{
		mesh:      m,
		namespace: namespace,
		scope:     transport.NormalizeScope(scope),
	}
}

// RegisterLocal binds local read/write callbacks so remote peers can pull
// directly from local subsystem memory (e.g., ChainTracker) without extra copies.
func (s *Store) RegisterLocal(getter transport.StoreGetter, putter transport.StorePutter) {
	wrappedGet := getter
	if getter != nil && s.mesh.metrics.OnStoreRequest != nil {
		wrappedGet = func(ctx context.Context, key string) ([]byte, bool, error) {
			start := time.Now()
			val, found, err := getter(ctx, key)
			outcome := "miss"
			if err != nil {
				outcome = "error"
			} else if found {
				outcome = "hit"
			}
			s.mesh.metrics.OnStoreRequest(s.namespace, "server", outcome, time.Since(start))
			return val, found, err
		}
	}
	s.mesh.tr.RegisterStore(s.namespace, wrappedGet, putter)
}

func (s *Store) Get(ctx context.Context, key string, opts *transport.GetOptions) (val []byte, peerID string, found bool) {
	start := time.Now()
	val, peerID, found, err := s.mesh.tr.Get(ctx, s.scope, s.namespace, key, opts)
	outcome := "miss"
	if err != nil {
		outcome = "error"
	} else if found {
		outcome = "hit"
	}
	if s.mesh.metrics.OnStoreRequest != nil {
		s.mesh.metrics.OnStoreRequest(s.namespace, "client", outcome, time.Since(start))
	}
	return val, peerID, found
}

func (s *Store) Put(ctx context.Context, key string, val []byte, ttl time.Duration) error {
	return s.mesh.tr.Put(ctx, s.scope, s.namespace, key, val, ttl)
}

// ---------------------------------------------------------------------------
// Generic Lease — soft single-owner coordination (Zero-RTT HRW on direct)
// ---------------------------------------------------------------------------

// Lease coordinates single-owner background tasks across peers in scope.
// Callers always pair Lease with trust-before-skip fallback so brief owner
// handoffs cause redundant work rather than stale data.
type Lease struct {
	mesh      *Mesh
	namespace string
	scope     transport.Scope
}

func NewLease(m *Mesh, namespace string, scope transport.Scope) *Lease {
	return &Lease{
		mesh:      m,
		namespace: namespace,
		scope:     transport.NormalizeScope(scope),
	}
}

func (l *Lease) Owner(key string) (discovery.Peer, bool) {
	return l.mesh.tr.Owner(l.scope, l.namespace+"/"+key)
}

// RankOwners returns eligible lease owners for key ordered by deterministic
// HRW priority when the underlying transport supports stateless local ranking
// (DirectTransport). Returns (nil, false) on brokered transports (e.g. Redis).
func (l *Lease) RankOwners(key string) ([]discovery.Peer, bool) {
	ranker, ok := l.mesh.tr.(transport.LeaseRanker)
	if !ok {
		return nil, false
	}
	return ranker.RankLeaseOwners(l.scope, l.namespace+"/"+key), true
}

func (l *Lease) TryAcquire(ctx context.Context, key string, ttl time.Duration) (bool, error) {
	if l.mesh.IsFollowerOnly() {
		return false, nil
	}
	return l.mesh.tr.TryAcquireLease(ctx, l.scope, l.namespace+"/"+key, ttl)
}
