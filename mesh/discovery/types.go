package discovery

import (
	"context"
	"maps"
	"slices"
	"strings"
)

// Peer describes a single eRPC instance participating in the peer mesh.
type Peer struct {
	ID           string            `json:"id"`
	Addr         string            `json:"addr"`
	Region       string            `json:"region,omitempty"`
	Zone         string            `json:"zone,omitempty"`
	FollowerOnly bool              `json:"followerOnly,omitempty"`
	Meta         map[string]string `json:"meta,omitempty"`
	Ready        bool              `json:"ready"`
}

// Clone returns a shallow copy with an independent Meta map.
func (p Peer) Clone() Peer {
	if p.Meta != nil {
		p.Meta = maps.Clone(p.Meta)
	}
	return p
}

// Discoverer resolves and watches live peer instances in a mesh.
// Discovery is completely decoupled from transport and domain pipelines.
type Discoverer interface {
	Start(ctx context.Context) error
	Peers() []Peer
	Subscribe() (<-chan []Peer, func())
	Close() error
}

// NormalizePeers deduplicates peers by Addr (falling back to ID), removes
// empty entries, and sorts deterministically by ID then Addr so subscribers
// receive stable snapshots.
func NormalizePeers(in []Peer) []Peer {
	if len(in) == 0 {
		return nil
	}
	byKey := make(map[string]Peer, len(in))
	for _, p := range in {
		p.Addr = strings.TrimSpace(p.Addr)
		p.ID = strings.TrimSpace(p.ID)
		p.Region = strings.TrimSpace(p.Region)
		p.Zone = strings.TrimSpace(p.Zone)
		if p.Addr == "" && p.ID == "" {
			continue
		}
		if p.ID == "" {
			p.ID = p.Addr
		}
		key := p.Addr
		if key == "" {
			key = p.ID
		}
		byKey[key] = p.Clone()
	}
	out := make([]Peer, 0, len(byKey))
	for _, p := range byKey {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b Peer) int {
		if a.ID != b.ID {
			return strings.Compare(a.ID, b.ID)
		}
		return strings.Compare(a.Addr, b.Addr)
	})
	return out
}

// PeersEqual reports whether two normalized peer slices have identical members
// and topology metadata.
func PeersEqual(a, b []Peer) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID ||
			a[i].Addr != b[i].Addr ||
			a[i].Region != b[i].Region ||
			a[i].Zone != b[i].Zone ||
			a[i].FollowerOnly != b[i].FollowerOnly ||
			a[i].Ready != b[i].Ready ||
			!maps.Equal(a[i].Meta, b[i].Meta) {
			return false
		}
	}
	return true
}
