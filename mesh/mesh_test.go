package mesh_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/mesh"
	"github.com/erpc/erpc/mesh/discovery"
	"github.com/erpc/erpc/mesh/transport"
	"github.com/erpc/erpc/mesh/transport/direct"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestMesh_ZeroRedisSharedStateAndHeadMeshOverDirectHTTP2(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lg := zerolog.Nop()

	const n = 3
	meshes := make([]*mesh.Mesh, n)
	discs := make([]*discovery.StaticDiscoverer, n)
	regs := make([]data.SharedStateRegistry, n)

	for i := 0; i < n; i++ {
		discs[i] = discovery.NewStaticDiscoverer(nil)
		tr, err := direct.New(direct.Options{
			Self: discovery.Peer{
				ID:     fmt.Sprintf("pod-%d", i),
				Region: "us-east-1",
			},
			Listen:         "127.0.0.1:0",
			Discoverer:     discs[i],
			RequestTimeout: 25 * time.Millisecond,
		})
		require.NoError(t, err)
		m, err := mesh.New(mesh.Options{Transport: tr, Logger: &lg})
		require.NoError(t, err)
		require.NoError(t, m.Start(ctx))
		meshes[i] = m
		regs[i] = mesh.NewSharedStateRegistry(ctx, &lg, m, nil)
	}
	t.Cleanup(func() {
		for _, m := range meshes {
			_ = m.Close()
		}
	})

	all := make([]discovery.Peer, n)
	for i := 0; i < n; i++ {
		all[i] = meshes[i].Self()
	}
	for i := 0; i < n; i++ {
		discs[i].Update(all)
	}
	for i := 0; i < n; i++ {
		m := meshes[i]
		require.Eventually(t, func() bool {
			return len(m.Peers(transport.ScopeRegion)) == n-1
		}, time.Second, 5*time.Millisecond)
	}

	// 1. CounterInt64 propagates across all 3 pods with ZERO Redis.
	c0 := regs[0].GetCounterInt64("evm/latest/up1", 1024)
	c1 := regs[1].GetCounterInt64("evm/latest/up1", 1024)
	c2 := regs[2].GetCounterInt64("evm/latest/up1", 1024)
	time.Sleep(30 * time.Millisecond) // allow bootstrap WatchCounterInt64 tasks to attach

	c0.TryUpdate(ctx, 123456, time.Now())
	require.Eventually(t, func() bool {
		return c1.GetValue() == 123456 && c2.GetValue() == 123456
	}, 2*time.Second, 10*time.Millisecond)

	// 2. SharedHeadVariable (Head Mesh) elects 1 leader and broadcasts raw headers to followers.
	hm0 := regs[0].(data.HeadMeshRegistry).GetSharedHead("latestHead/up1")
	hm1 := regs[1].(data.HeadMeshRegistry).GetSharedHead("latestHead/up1")
	hm2 := regs[2].(data.HeadMeshRegistry).GetSharedHead("latestHead/up1")
	time.Sleep(30 * time.Millisecond)

	got1 := make(chan data.SharedHeadState, 1)
	got2 := make(chan data.SharedHeadState, 1)
	hm1.OnHeader(func(st data.SharedHeadState) { got1 <- st })
	hm2.OnHeader(func(st data.SharedHeadState) { got2 <- st })

	// Exactly one pod acquires the HRW lease.
	leases := 0
	for _, hm := range []data.SharedHeadVariable{hm0, hm1, hm2} {
		won, err := hm.TryAcquireLease(ctx, 15*time.Second)
		require.NoError(t, err)
		if won {
			leases++
		}
	}
	require.Equal(t, 1, leases)

	// Broadcast header from pod-0; pod-1 and pod-2 receive verbatim RawHeader.
	err := hm0.Publish(ctx, data.SharedHeadState{
		Number:    999,
		Hash:      "0xabc",
		RawHeader: []byte(`{"number":"0x3e7","hash":"0xabc"}`),
		SentAt:    time.Now().UnixNano(),
		Leader:    true,
	}, time.Minute)
	require.NoError(t, err)

	for _, ch := range []chan data.SharedHeadState{got1, got2} {
		select {
		case st := <-ch:
			require.Equal(t, int64(999), st.Number)
			require.Equal(t, "0xabc", st.Hash)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for peer-to-peer shared head")
		}
	}
}
