package evm

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/health"
	"github.com/erpc/erpc/mesh"
	"github.com/erpc/erpc/mesh/discovery"
	"github.com/erpc/erpc/mesh/transport"
	"github.com/erpc/erpc/mesh/transport/direct"
	"github.com/erpc/erpc/telemetry"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestEvmStatePoller_FinalizedMeshZeroRedisAndLeaderFailover(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lg := zerolog.Nop()

	const n = 3
	meshes := make([]*mesh.Mesh, n)
	discs := make([]*discovery.StaticDiscoverer, n)
	ups := make([]*meshFakeUpstream, n)
	pollers := make([]*EvmStatePoller, n)

	enabled := true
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

		ssCfg := &common.SharedStateConfig{
			ClusterKey: "mesh-fin",
			HeadMesh: &common.HeadMeshConfig{
				Enabled:       &enabled,
				LeaseTtl:      common.Duration(5 * time.Second),
				FallbackAfter: common.Duration(300 * time.Millisecond),
			},
		}
		reg := mesh.NewSharedStateRegistry(ctx, &lg, m, ssCfg)

		u := newMeshFakeUpstream("rpc1", "http://rpc1.local", 1000)
		u.cfg.Evm.StatePollerInterval = common.Duration(40 * time.Millisecond)
		u.cfg.Evm.StatePollerDebounce = common.Duration(20 * time.Millisecond)
		u.cfg.Evm.FinalizedPollerDebounce = common.Duration(20 * time.Millisecond)
		ups[i] = u

		trkr := health.NewTracker(&lg, "prj", time.Minute)
		p := NewEvmStatePoller("prj", ctx, &lg, u, trkr, reg)
		p.debounceInterval = 20 * time.Millisecond
		pollers[i] = p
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
	time.Sleep(40 * time.Millisecond) // let WatchSharedHead tasks attach

	// Find which pod HRW elected as finalized lease leader.
	leaderIdx := -1
	for i := 0; i < n; i++ {
		won, err := pollers[i].sharedFinalized.TryAcquireLease(ctx, 5*time.Second)
		require.NoError(t, err)
		if won {
			leaderIdx = i
		}
	}
	require.NotEqual(t, -1, leaderIdx, "expected exactly one HRW finalized leader")

	// Leader polls finalized twice to establish trust run (finalizedMeshTrustRun = 2).
	for round := int64(1); round <= 3; round++ {
		for _, u := range ups {
			u.blockNum.Store(1000 + round)
		}
		_, err := pollers[leaderIdx].PollFinalizedBlockNumber(ctx)
		require.NoError(t, err)
		time.Sleep(35 * time.Millisecond)
	}

	// Followers must now skip their own upstream finalized polls while keeping up to date!
	for i := 0; i < n; i++ {
		if i == leaderIdx {
			continue
		}
		require.Eventually(t, func() bool {
			return pollers[i].FinalizedBlock() >= 1003
		}, time.Second, 10*time.Millisecond)

		before := ups[i].calls.Load()
		for k := 0; k < 4; k++ {
			_, err := pollers[i].PollFinalizedBlockNumber(ctx)
			require.NoError(t, err)
			time.Sleep(25 * time.Millisecond)
		}
		require.Equal(t, before, ups[i].calls.Load(), "follower pod-%d must skip finalized RPCs while leader is fresh", i)
	}

	// ObserveOnly shadow mode emits finalized_shadow_follower_skip without skipping local polls.
	followerIdx := (leaderIdx + 1) % n
	observe := true
	pollers[followerIdx].headMeshCfg.ObserveOnly = &observe
	beforeShadowCalls := ups[followerIdx].calls.Load()
	beforeShadowMetric := testutil.ToFloat64(telemetry.CounterHandle(
		telemetry.MetricHeadMeshEventsTotal, "prj", pollers[followerIdx].netLabel(), "finalized_shadow_follower_skip",
	))
	time.Sleep(25 * time.Millisecond)
	_, err := pollers[followerIdx].PollFinalizedBlockNumber(ctx)
	require.NoError(t, err)
	require.Greater(t, ups[followerIdx].calls.Load(), beforeShadowCalls, "observeOnly must still run local finalized poll")
	require.Equal(t, beforeShadowMetric+1, testutil.ToFloat64(telemetry.CounterHandle(
		telemetry.MetricHeadMeshEventsTotal, "prj", pollers[followerIdx].netLabel(), "finalized_shadow_follower_skip",
	)))
	require.False(t, pollers[followerIdx].HeadMeshCovers(time.Now()), "observeOnly must not report HeadMeshCovers")
	pollers[followerIdx].headMeshCfg.ObserveOnly = nil

	// Simulate leader stopping: after budget (debounce 20ms + fallbackAfter 300ms), follower falls back locally!
	time.Sleep(400 * time.Millisecond)
	ups[followerIdx].blockNum.Store(1010)
	beforeFallback := ups[followerIdx].calls.Load()
	_, err = pollers[followerIdx].PollFinalizedBlockNumber(ctx)
	require.NoError(t, err)
	require.Greater(t, ups[followerIdx].calls.Load(), beforeFallback, "follower must fall back locally when leader goes stale")
	_ = data.HeadMeshSchemaVersion
}
