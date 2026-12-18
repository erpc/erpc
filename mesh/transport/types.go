package transport

import (
	"context"
	"time"

	"github.com/erpc/erpc/mesh/discovery"
)

// Scope controls which peers participate in a pipeline operation.
type Scope string

const (
	// ScopeRegion restricts operations to peers sharing the same topology region.
	// This is the default for latency-sensitive regional coordination (state
	// pollers, tip receipts, upstream health hints).
	ScopeRegion Scope = "region"
	// ScopeGlobal allows operations across all discovered regions, preferring
	// same-zone, then same-region, then remote-region peers.
	ScopeGlobal Scope = "global"
)

// NormalizeScope defaults empty or unrecognized scopes to ScopeRegion.
func NormalizeScope(s Scope) Scope {
	if s == ScopeGlobal {
		return ScopeGlobal
	}
	return ScopeRegion
}

// Message is the transport-level envelope for Topic pushes.
type Message struct {
	ID      string `json:"id,omitempty"`
	Topic   string `json:"topic"`
	Key     string `json:"key,omitempty"`
	Sender  string `json:"sender"`
	Region  string `json:"region,omitempty"`
	SentAt  int64  `json:"sentAt"`
	TTL     uint8  `json:"ttl,omitempty"`
	Payload []byte `json:"payload"`
}

// TopicHandler receives inbound Topic messages from remote peers.
type TopicHandler func(ctx context.Context, msg Message)

// StoreGetter resolves a local key on behalf of a requesting remote peer.
// Returning found=false signals a local miss (HTTP 404).
type StoreGetter func(ctx context.Context, key string) (val []byte, found bool, err error)

// StorePutter accepts a best-effort remote replication write for a local namespace.
type StorePutter func(ctx context.Context, key string, val []byte, ttl time.Duration) error

// GetOptions tunes a single Store.Get call.
type GetOptions struct {
	// PreferredPeer optionally hints a specific peer ID (e.g., from an
	// availability notification) to try before HRW rendezvous candidates.
	PreferredPeer string
	// Timeout overrides the transport's default regional/cross-region budget.
	Timeout time.Duration
}

// Transport moves opaque messages, pull-on-miss KV entries, and soft leases
// across mesh peers. Implementations (direct HTTP/2, Redis fallback, in-memory)
// are completely decoupled from domain pipelines.
type Transport interface {
	Start(ctx context.Context) error
	Close() error
	Self() discovery.Peer
	// Peers returns remote ready peers visible in scope (excluding Self).
	Peers(scope Scope) []discovery.Peer

	RegisterTopic(topic string, handler TopicHandler)
	Publish(ctx context.Context, scope Scope, topic, key string, payload []byte) error

	RegisterStore(namespace string, getter StoreGetter, putter StorePutter)
	Get(ctx context.Context, scope Scope, namespace, key string, opts *GetOptions) (val []byte, peerID string, found bool, err error)
	Put(ctx context.Context, scope Scope, namespace, key string, val []byte, ttl time.Duration) error

	// Owner returns the deterministic rendezvous owner for key among live peers
	// in scope (including Self).
	Owner(scope Scope, key string) (discovery.Peer, bool)
	// TryAcquireLease reports whether Self holds the soft leader lease for key.
	// Direct transport resolves this in 0 RTT via Rendezvous Hashing; Redis
	// transport uses atomic SET NX PX.
	TryAcquireLease(ctx context.Context, scope Scope, key string, ttl time.Duration) (bool, error)
}

// LeaseRanker is optionally implemented by deterministic stateless transports
// (such as DirectTransport) that rank eligible lease owners locally via
// Rendezvous Hashing in 0 RTT.
type LeaseRanker interface {
	RankLeaseOwners(scope Scope, key string) []discovery.Peer
}
