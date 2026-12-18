package erpc

import (
	"context"
	"sync"
	"time"

	"github.com/erpc/erpc/mesh"
	"github.com/erpc/erpc/mesh/transport"
)

const (
	demandTopicName           = "poller/demand"
	defaultDemandPubThrottle  = 30 * time.Second
	minDemandPubThrottle      = 25 * time.Millisecond
	demandPublishQueueSize    = 256
)

type demandHeartbeat struct {
	ProjectId string `json:"p"`
	NetworkId string `json:"n"`
}

// DemandMeshHub broadcasts throttled per-network poll-demand heartbeats across
// regional mesh peers so freshly scaled instances warm up active networks
// immediately while idle networks stay quiet fleet-wide.
//
// Publishing runs asynchronously over a bounded non-blocking queue so even
// brokered transports (e.g. Redis) never add I/O latency to ClientRequested().
type DemandMeshHub struct {
	ctx   context.Context
	topic *mesh.Topic[demandHeartbeat]
	pubCh chan demandHeartbeat

	mu       sync.RWMutex
	networks map[string]*Network // "<projectId>/<networkId>" -> *Network
}

func NewDemandMeshHub(ctx context.Context, m *mesh.Mesh) *DemandMeshHub {
	if m == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	hub := &DemandMeshHub{
		ctx:      ctx,
		topic:    mesh.NewTopic[demandHeartbeat](m, demandTopicName, transport.ScopeRegion),
		pubCh:    make(chan demandHeartbeat, demandPublishQueueSize),
		networks: make(map[string]*Network),
	}
	hub.topic.Subscribe(func(_ string, _ string, hb demandHeartbeat) {
		if hb.ProjectId == "" || hb.NetworkId == "" {
			return
		}
		hub.mu.RLock()
		nw := hub.networks[hb.ProjectId+"/"+hb.NetworkId]
		hub.mu.RUnlock()
		if nw != nil {
			nw.applyRemoteDemand()
		}
	})
	go hub.publishLoop()
	return hub
}

func (h *DemandMeshHub) publishLoop() {
	for {
		select {
		case <-h.ctx.Done():
			return
		case hb := <-h.pubCh:
			ctx, cancel := context.WithTimeout(h.ctx, 200*time.Millisecond)
			_ = h.topic.Publish(ctx, hb.ProjectId+"/"+hb.NetworkId, hb)
			cancel()
		}
	}
}

func (h *DemandMeshHub) RegisterNetwork(n *Network) {
	if h == nil || n == nil {
		return
	}
	h.mu.Lock()
	h.networks[n.projectId+"/"+n.networkId] = n
	h.mu.Unlock()
	n.notifyLocalTapDemand()
}

func (h *DemandMeshHub) PublishDemand(_ context.Context, projectId, networkId string) {
	if h == nil || projectId == "" || networkId == "" {
		return
	}
	select {
	case h.pubCh <- demandHeartbeat{ProjectId: projectId, NetworkId: networkId}:
	default:
		// Best-effort drop when publish queue is saturated; never block request path.
	}
}

// demandPublishThrottleFor returns the heartbeat publish throttle for n, capped
// well below n's configured pollDemandCooldown (cooldown/3) so steady traffic
// on one instance keeps sibling pollers continuously awake across cooldown
// windows.
func (n *Network) demandPublishThrottle() time.Duration {
	throttle := defaultDemandPubThrottle
	if n.pollDemand != nil {
		if cd := n.pollDemand.Cooldown(); cd > 0 {
			if capped := cd / 3; capped < throttle {
				throttle = capped
			}
			// Never let the floor exceed the configured cooldown window.
			if throttle < time.Millisecond {
				throttle = time.Millisecond
			}
			return throttle
		}
	}
	if throttle < minDemandPubThrottle {
		throttle = minDemandPubThrottle
	}
	return throttle
}

// notifyPeerDemand publishes a throttled demand heartbeat when local client
// traffic touches this network. Lock-free atomic fast path (~2ns) with async
// non-blocking dispatch.
func (n *Network) notifyPeerDemand() {
	if n.demandHub == nil {
		return
	}
	nowMs := time.Now().UnixMilli()
	prev := n.lastDemandPubMs.Load()
	throttleMs := n.demandPublishThrottle().Milliseconds()
	if prev > 0 && nowMs-prev < throttleMs {
		return
	}
	if !n.lastDemandPubMs.CompareAndSwap(prev, nowMs) {
		return
	}
	n.demandHub.PublishDemand(n.appCtx, n.projectId, n.networkId)
}

// notifyLocalTapDemand publishes an immediate demand heartbeat when a local
// tap holds pollDemand open and renews it on the network's publish throttle
// until all local taps close (never renewing on the strength of remote heartbeats).
func (n *Network) notifyLocalTapDemand() {
	if n == nil || n.demandHub == nil || n.pollDemand == nil || !n.pollDemand.Held() {
		return
	}
	n.notifyPeerDemand()
	if !n.tapDemandRenewing.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer func() {
			n.tapDemandRenewing.Store(false)
			if n.appCtx != nil && n.appCtx.Err() == nil && n.pollDemand.Held() {
				n.notifyLocalTapDemand()
			}
		}()
		interval := n.demandPublishThrottle()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-n.appCtx.Done():
				return
			case <-ticker.C:
				if !n.pollDemand.Held() {
					return
				}
				n.notifyPeerDemand()
			}
		}
	}()
}

// applyRemoteDemand renews local pollDemand from a peer's heartbeat without
// re-broadcasting or starting permanent local-only hooks (such as integrity
// follow taps), so the receiver goes idle again once remote demand stops.
func (n *Network) applyRemoteDemand() {
	if n.pollDemand != nil {
		n.pollDemand.Request()
	}
}
