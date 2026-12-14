package transport

import (
	"slices"
	"strings"

	"github.com/erpc/erpc/mesh/discovery"
)

// FilterPeersByScope returns ready peers matching scope relative to self.
// If includeSelf is true, self is included (marked Ready) and deduplicated.
func FilterPeersByScope(self discovery.Peer, peers []discovery.Peer, scope Scope, includeSelf bool) []discovery.Peer {
	scope = NormalizeScope(scope)
	out := make([]discovery.Peer, 0, len(peers)+1)
	seen := make(map[string]struct{}, len(peers)+1)

	add := func(p discovery.Peer) {
		if p.ID == "" {
			p.ID = p.Addr
		}
		if p.ID == "" {
			return
		}
		if _, dup := seen[p.ID]; dup {
			return
		}
		seen[p.ID] = struct{}{}
		out = append(out, p)
	}

	if includeSelf && (self.ID != "" || self.Addr != "") {
		s := self
		s.Ready = true
		add(s)
	}

	for _, p := range peers {
		if !p.Ready {
			continue
		}
		if isSelfPeer(self, p) {
			continue
		}
		if scope == ScopeRegion && self.Region != "" && p.Region != "" && p.Region != self.Region {
			continue
		}
		add(p)
	}
	return out
}

func isSelfPeer(self, candidate discovery.Peer) bool {
	if self.ID != "" && candidate.ID != "" && self.ID == candidate.ID {
		return true
	}
	if self.Addr != "" && candidate.Addr != "" && self.Addr == candidate.Addr {
		return true
	}
	return false
}

// LocalityRank returns 0 for same-zone, 1 for same-region, 2 for cross-region.
func LocalityRank(self, peer discovery.Peer) int {
	if self.Region != "" && peer.Region != "" && self.Region != peer.Region {
		return 2
	}
	if self.Zone != "" && peer.Zone != "" && self.Zone == peer.Zone {
		return 0
	}
	return 1
}

// SortByLocality orders peers same-zone -> same-region -> cross-region,
// breaking ties deterministically by peer ID.
func SortByLocality(self discovery.Peer, peers []discovery.Peer) []discovery.Peer {
	out := slices.Clone(peers)
	slices.SortFunc(out, func(a, b discovery.Peer) int {
		ra, rb := LocalityRank(self, a), LocalityRank(self, b)
		if ra != rb {
			return ra - rb
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

// RankHRW orders peers by Highest Random Weight (Rendezvous) hash score for key.
// Moving one peer in or out of an N-peer pool only remaps ~1/N of keys.
func RankHRW(peers []discovery.Peer, key string) []discovery.Peer {
	if len(peers) <= 1 {
		return slices.Clone(peers)
	}
	type scored struct {
		peer  discovery.Peer
		score uint64
	}
	items := make([]scored, len(peers))
	for i, p := range peers {
		id := p.ID
		if id == "" {
			id = p.Addr
		}
		items[i] = scored{peer: p, score: hrwScore(id, key)}
	}
	slices.SortFunc(items, func(a, b scored) int {
		if a.score > b.score {
			return -1
		}
		if a.score < b.score {
			return 1
		}
		return strings.Compare(a.peer.ID, b.peer.ID)
	})
	out := make([]discovery.Peer, len(items))
	for i := range items {
		out[i] = items[i].peer
	}
	return out
}

// OwnerHRW returns the single highest-scoring rendezvous owner for key.
func OwnerHRW(peers []discovery.Peer, key string) (discovery.Peer, bool) {
	if len(peers) == 0 {
		return discovery.Peer{}, false
	}
	best := peers[0]
	bestID := best.ID
	if bestID == "" {
		bestID = best.Addr
	}
	bestScore := hrwScore(bestID, key)
	for i := 1; i < len(peers); i++ {
		p := peers[i]
		id := p.ID
		if id == "" {
			id = p.Addr
		}
		s := hrwScore(id, key)
		if s > bestScore || (s == bestScore && id < bestID) {
			best = p
			bestID = id
			bestScore = s
		}
	}
	return best, true
}

// hrwScore computes a well-mixed 64-bit hash over (peerID, key) using FNV-1a
// followed by SplitMix64 avalanche finalization (zero heap allocations).
func hrwScore(peerID, key string) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	var h uint64 = offset64
	for i := 0; i < len(peerID); i++ {
		h ^= uint64(peerID[i])
		h *= prime64
	}
	h ^= 0xff
	h *= prime64
	for i := 0; i < len(key); i++ {
		h ^= uint64(key[i])
		h *= prime64
	}
	// SplitMix64 finalizer for strong uniform distribution across short keys.
	h ^= h >> 30
	h *= 0xbf58476d1ce4e5b9
	h ^= h >> 27
	h *= 0x94d049bb133111eb
	h ^= h >> 31
	return h
}
