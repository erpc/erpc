package discovery

import (
	"context"
	"sync"
)

type subscriberHub struct {
	mu    sync.RWMutex
	peers []Peer
	subs  map[uint64]chan []Peer
	next  uint64
}

func (h *subscriberHub) set(peers []Peer) bool {
	norm := NormalizePeers(peers)
	h.mu.Lock()
	if PeersEqual(h.peers, norm) {
		h.mu.Unlock()
		return false
	}
	h.peers = norm
	subs := make([]chan []Peer, 0, len(h.subs))
	for _, ch := range h.subs {
		subs = append(subs, ch)
	}
	h.mu.Unlock()

	for _, ch := range subs {
		snap := clonePeers(norm)
		select {
		case ch <- snap:
		default:
			// Replace stale unread snapshot so subscribers always get latest view.
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- snap:
			default:
			}
		}
	}
	return true
}

func (h *subscriberHub) get() []Peer {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return clonePeers(h.peers)
}

func (h *subscriberHub) subscribe() (<-chan []Peer, func()) {
	ch := make(chan []Peer, 1)
	h.mu.Lock()
	if h.subs == nil {
		h.subs = make(map[uint64]chan []Peer)
	}
	id := h.next
	h.next++
	h.subs[id] = ch
	if len(h.peers) > 0 {
		// Seed initial snapshot while holding h.mu so a concurrent set() cannot
		// fill the 1-slot buffer before subscribe() queues the seed.
		ch <- clonePeers(h.peers)
	}
	h.mu.Unlock()

	unsub := func() {
		h.mu.Lock()
		delete(h.subs, id)
		h.mu.Unlock()
	}
	return ch, unsub
}

func (h *subscriberHub) closeAll() {
	h.mu.Lock()
	for id, ch := range h.subs {
		close(ch)
		delete(h.subs, id)
	}
	h.mu.Unlock()
}

func clonePeers(in []Peer) []Peer {
	if len(in) == 0 {
		return nil
	}
	out := make([]Peer, len(in), len(in))
	for i := range in {
		out[i] = in[i].Clone()
	}
	return out
}

// StaticDiscoverer serves a fixed list of peers (useful on bare metal, VMs,
// Docker Compose, cross-region gateways, and tests).
type StaticDiscoverer struct {
	hub subscriberHub
}

// NewStaticDiscoverer creates a Discoverer backed by a static peer list.
func NewStaticDiscoverer(peers []Peer) *StaticDiscoverer {
	d := &StaticDiscoverer{}
	initial := make([]Peer, 0, len(peers))
	for _, p := range peers {
		p.Ready = true
		initial = append(initial, p)
	}
	d.hub.set(initial)
	return d
}

func (d *StaticDiscoverer) Start(_ context.Context) error {
	return nil
}

func (d *StaticDiscoverer) Peers() []Peer {
	return d.hub.get()
}

func (d *StaticDiscoverer) Subscribe() (<-chan []Peer, func()) {
	return d.hub.subscribe()
}

// Update replaces the static peer list dynamically (helpful in tests or config reloads).
func (d *StaticDiscoverer) Update(peers []Peer) {
	initial := make([]Peer, 0, len(peers))
	for _, p := range peers {
		p.Ready = true
		initial = append(initial, p)
	}
	d.hub.set(initial)
}

func (d *StaticDiscoverer) Close() error {
	d.hub.closeAll()
	return nil
}
