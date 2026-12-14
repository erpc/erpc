package erpc

import (
	"context"
	"sync"
	"time"

	"github.com/erpc/erpc/architecture/evm"
	"github.com/erpc/erpc/mesh"
	"github.com/erpc/erpc/mesh/transport"
)

const (
	demandTopicName        = "poller/demand"
	demandPublishThrottle  = 30 * time.Second
)

type demandHeartbeat struct {
	ProjectId string `json:"p"`
	NetworkId string `json:"n"`
}

// DemandMeshHub broadcasts throttled per-network poll-demand heartbeats across
// regional mesh peers so freshly scaled instances warm up active networks
// immediately while idle networks stay quiet fleet-wide.
type DemandMeshHub struct {
	topic *mesh.Topic[demandHeartbeat]

	mu       sync.RWMutex
	networks map[string]*Network // "<projectId>/<networkId>" -> *Network
}

func NewDemandMeshHub(m *mesh.Mesh) *DemandMeshHub {
	if m == nil {
		return nil
	}
	hub := &DemandMeshHub{
		topic:    mesh.NewTopic[demandHeartbeat](m, demandTopicName, transport.ScopeRegion),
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
	return hub
}

func (h *DemandMeshHub) RegisterNetwork(n *Network) {
	if h == nil || n == nil {
		return
	}
	h.mu.Lock()
	h.networks[n.projectId+"/"+n.networkId] = n
	h.mu.Unlock()
}

func (h *DemandMeshHub) PublishDemand(ctx context.Context, projectId, networkId string) {
	if h == nil || projectId == "" || networkId == "" {
		return
	}
	_ = h.topic.Publish(ctx, projectId+"/"+networkId, demandHeartbeat{
		ProjectId: projectId,
		NetworkId: networkId,
	})
}

// notifyPeerDemand publishes a throttled (30s) demand heartbeat when local
// client traffic touches this network. Lock-free atomic fast path: ~2ns.
func (n *Network) notifyPeerDemand() {
	if n.demandHub == nil {
		return
	}
	nowMs := time.Now().UnixMilli()
	prev := n.lastDemandPubMs.Load()
	if prev > 0 && nowMs-prev < demandPublishThrottle.Milliseconds() {
		return
	}
	if !n.lastDemandPubMs.CompareAndSwap(prev, nowMs) {
		return
	}
	n.demandHub.PublishDemand(n.appCtx, n.projectId, n.networkId)
}

// applyRemoteDemand activates local pollDemand from a peer's heartbeat without
// re-broadcasting (preventing gossip loops).
func (n *Network) applyRemoteDemand() {
	if n.pollDemand != nil {
		n.pollDemand.Request()
	}
	evm.ClientRequested(n)
}
