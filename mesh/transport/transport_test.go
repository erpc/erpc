package transport

import (
	"fmt"
	"testing"
	"time"

	"github.com/erpc/erpc/mesh/discovery"
	"github.com/stretchr/testify/require"
)

func TestHRW_BalanceAndMinimalChurn(t *testing.T) {
	peers5 := []discovery.Peer{
		{ID: "pod-1", Addr: "10.0.0.1:4090", Region: "us-east-1", Ready: true},
		{ID: "pod-2", Addr: "10.0.0.2:4090", Region: "us-east-1", Ready: true},
		{ID: "pod-3", Addr: "10.0.0.3:4090", Region: "us-east-1", Ready: true},
		{ID: "pod-4", Addr: "10.0.0.4:4090", Region: "us-east-1", Ready: true},
		{ID: "pod-5", Addr: "10.0.0.5:4090", Region: "us-east-1", Ready: true},
	}
	peers4 := peers5[:4]

	counts := make(map[string]int)
	moved := 0
	const total = 5000
	for i := 0; i < total; i++ {
		key := fmt.Sprintf("eth/upstream-%d", i)
		o5, ok := OwnerHRW(peers5, key)
		require.True(t, ok)
		counts[o5.ID]++

		o4, ok := OwnerHRW(peers4, key)
		require.True(t, ok)
		if o5.ID != o4.ID {
			moved++
			// Only keys owned by the removed pod-5 should move.
			require.Equal(t, "pod-5", o5.ID)
		}
	}
	for id, c := range counts {
		require.InDelta(t, float64(total)/5.0, float64(c), 150, "uneven HRW share for %s", id)
	}
	require.InDelta(t, float64(total)/5.0, float64(moved), 150)
}

func TestFilterPeersByScopeAndLocality(t *testing.T) {
	self := discovery.Peer{ID: "pod-a", Addr: "10.0.0.1:4090", Region: "us-east-1", Zone: "us-east-1a", Ready: true}
	all := []discovery.Peer{
		self,
		{ID: "pod-b", Addr: "10.0.0.2:4090", Region: "us-east-1", Zone: "us-east-1b", Ready: true},
		{ID: "pod-c", Addr: "10.0.0.3:4090", Region: "us-east-1", Zone: "us-east-1a", Ready: true},
		{ID: "pod-d", Addr: "10.0.1.1:4090", Region: "eu-central-1", Zone: "eu-central-1a", Ready: true},
		{ID: "pod-unready", Addr: "10.0.0.9:4090", Region: "us-east-1", Ready: false},
	}

	reg := FilterPeersByScope(self, all, ScopeRegion, false)
	require.Len(t, reg, 2)

	glob := SortByLocality(self, FilterPeersByScope(self, all, ScopeGlobal, false))
	require.Len(t, glob, 3)
	require.Equal(t, "pod-c", glob[0].ID) // same zone first
	require.Equal(t, "pod-b", glob[1].ID) // same region next
	require.Equal(t, "pod-d", glob[2].ID) // cross-region last

	// Unnamed region ("") is its own distinct region, NEVER a wildcard matching named regions.
	unnamedSelf := discovery.Peer{ID: "pod-default-1", Addr: "10.0.2.1:4090", Region: "", Ready: true}
	mixed := []discovery.Peer{
		unnamedSelf,
		{ID: "pod-default-2", Addr: "10.0.2.2:4090", Region: "", Ready: true},
		{ID: "pod-use1", Addr: "10.0.0.1:4090", Region: "us-east-1", Ready: true},
		{ID: "pod-euc1", Addr: "10.0.1.1:4090", Region: "eu-central-1", Ready: true},
	}
	unnamedReg := FilterPeersByScope(unnamedSelf, mixed, ScopeRegion, false)
	require.Len(t, unnamedReg, 1, "unnamed region must only include other unnamed-region peers")
	require.Equal(t, "pod-default-2", unnamedReg[0].ID)
	require.Equal(t, 2, LocalityRank(unnamedSelf, mixed[2]), "unnamed vs named region must be cross-region")
	require.Equal(t, 1, LocalityRank(unnamedSelf, mixed[1]), "two unnamed peers share the unnamed region")

	namedReg := FilterPeersByScope(mixed[2], mixed, ScopeRegion, false)
	require.Empty(t, namedReg, "named region must not include unnamed-region peers in ScopeRegion")
}

func TestPeerBreaker_OpenHalfOpenClose(t *testing.T) {
	b := NewPeerBreaker(3, 5*time.Second)
	t0 := time.Now()

	require.True(t, b.Allow("p1", t0))
	require.False(t, b.RecordFailure("p1", t0))
	require.False(t, b.RecordFailure("p1", t0))
	require.True(t, b.RecordFailure("p1", t0)) // 3rd opens breaker

	require.Equal(t, 1, b.OpenCount(t0))
	require.False(t, b.Allow("p1", t0.Add(2*time.Second)))

	// After cooldown, exactly one half-open probe is admitted.
	tAfter := t0.Add(6 * time.Second)
	require.True(t, b.Allow("p1", tAfter))
	require.False(t, b.Allow("p1", tAfter))

	// Probe failure re-opens immediately.
	b.RecordFailure("p1", tAfter)
	require.False(t, b.Allow("p1", tAfter.Add(time.Second)))

	// Probe success closes cleanly.
	tRecover := tAfter.Add(6 * time.Second)
	require.True(t, b.Allow("p1", tRecover))
	b.RecordSuccess("p1")
	require.Equal(t, 0, b.OpenCount(tRecover))
	require.True(t, b.Allow("p1", tRecover))
}
