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
		p.stateMu.Lock()
		p.debounceInterval = 20 * time.Millisecond
		p.stateMu.Unlock()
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

	// Simulate leader stopping: after budget (debounce 20ms + fallbackAfter 300ms), follower falls back locally!
	followerIdx := (leaderIdx + 1) % n
	time.Sleep(400 * time.Millisecond)
	ups[followerIdx].blockNum.Store(1010)
	beforeFallback := ups[followerIdx].calls.Load()
	_, err := pollers[followerIdx].PollFinalizedBlockNumber(ctx)
	require.NoError(t, err)
	require.Greater(t, ups[followerIdx].calls.Load(), beforeFallback, "follower must fall back locally when leader goes stale")
	_ = data.HeadMeshSchemaVersion
}

func TestEvmStatePoller_FinalizedMeshObserveOnlyKeepsLocalPoll(t *testing.T) {
	ctx := t.Context()
	lg := zerolog.Nop()
	hub := data.NewInMemoryHeadMeshHub()
	en, obs := true, true

	makePoller := func(podID string, observeOnly bool) (*EvmStatePoller, *meshFakeUpstream) {
		mem, err := data.NewMemoryConnector(ctx, &lg, "mem-"+podID, &common.MemoryConnectorConfig{MaxItems: 100, MaxTotalSize: "1MB"})
		require.NoError(t, err)
		hmCfg := &common.HeadMeshConfig{
			Enabled:       &en,
			LeaseTtl:      common.Duration(5 * time.Second),
			FallbackAfter: common.Duration(500 * time.Millisecond),
		}
		if observeOnly {
			hmCfg.ObserveOnly = &obs
		}
		reg := data.NewSharedStateRegistryWithConnector(ctx, &lg, &common.SharedStateConfig{
			ClusterKey: "fin-obs",
			HeadMesh:   hmCfg,
		}, podID, hub.NewConnector(ctx, mem))
		u := newMeshFakeUpstream("rpc-fin-obs", "http://rpc-fin-obs.local", 2000)
		u.cfg.Evm.StatePollerDebounce = common.Duration(15 * time.Millisecond)
		u.cfg.Evm.FinalizedPollerDebounce = common.Duration(15 * time.Millisecond)
		p := NewEvmStatePoller("prj", ctx, &lg, u, health.NewTracker(&lg, "prj", time.Minute), reg)
		p.stateMu.Lock()
		p.debounceInterval = 15 * time.Millisecond
		p.stateMu.Unlock()
		return p, u
	}

	pLeader, uLeader := makePoller("leader-fin", false)
	pShadow, uShadow := makePoller("shadow-fin", true)
	time.Sleep(30 * time.Millisecond)

	// Leader builds finalizedMeshTrustRun consecutive on-time updates; the final update
	// arrives right before the shadow follower's due local poll.
	for round := int64(1); round <= 3; round++ {
		uLeader.blockNum.Store(2000 + round)
		_, err := pLeader.PollFinalizedBlockNumber(ctx)
		require.NoError(t, err)
		time.Sleep(25 * time.Millisecond)
	}

	require.Eventually(t, func() bool {
		pShadow.headMeshMu.RLock()
		defer pShadow.headMeshMu.RUnlock()
		return pShadow.sharedFinLeaderRun >= finalizedMeshTrustRun
	}, time.Second, 10*time.Millisecond)

	// Shadow follower must still execute its local finalized poll even immediately after
	// receiving a fresh peer finalized update, while emitting finalized_shadow_follower_skip.
	beforeCalls := uShadow.calls.Load()
	beforeShadow := testutil.ToFloat64(telemetry.CounterHandle(
		telemetry.MetricHeadMeshEventsTotal, "prj", pShadow.netLabel(), "finalized_shadow_follower_skip",
	))
	_, err := pShadow.PollFinalizedBlockNumber(ctx)
	require.NoError(t, err)
	require.Greater(t, uShadow.calls.Load(), beforeCalls, "observeOnly must still run local finalized poll right after peer update")
	require.Equal(t, beforeShadow+1, testutil.ToFloat64(telemetry.CounterHandle(
		telemetry.MetricHeadMeshEventsTotal, "prj", pShadow.netLabel(), "finalized_shadow_follower_skip",
	)))
	require.False(t, pShadow.HeadMeshCovers(time.Now()))
}

func TestEvmStatePoller_FinalizedMeshLongPollIntervalBudgetAndShadowMaxWait(t *testing.T) {
	ctx := t.Context()
	lg := zerolog.Nop()
	hub := data.NewInMemoryHeadMeshHub()
	en, obs := true, true

	// 1. StatePollerInterval (160ms) > FinalizedPollerDebounce (15ms) + FallbackAfter (40ms):
	// leader publishes ~150ms apart (normal full-poll cadence) and follower must still earn trust!
	makeFullPollPair := func(podID string, observeOnly bool, updateMaxWait time.Duration) (*EvmStatePoller, *meshFakeUpstream) {
		mem, err := data.NewMemoryConnector(ctx, &lg, "mem-full-"+podID, &common.MemoryConnectorConfig{MaxItems: 100, MaxTotalSize: "1MB"})
		require.NoError(t, err)
		hmCfg := &common.HeadMeshConfig{
			Enabled:       &en,
			LeaseTtl:      common.Duration(5 * time.Second),
			FallbackAfter: common.Duration(40 * time.Millisecond),
		}
		if observeOnly {
			hmCfg.ObserveOnly = &obs
		}
		reg := data.NewSharedStateRegistryWithConnector(ctx, &lg, &common.SharedStateConfig{
			ClusterKey:      "fin-long-pace",
			UpdateMaxWait:   common.Duration(updateMaxWait),
			FallbackTimeout: common.Duration(time.Second),
			HeadMesh:        hmCfg,
		}, podID, hub.NewConnector(ctx, mem))
		u := newMeshFakeUpstream("rpc-fin-pace", "http://rpc-fin-pace.local", 3000)
		u.cfg.Evm.StatePollerInterval = common.Duration(160 * time.Millisecond)
		u.cfg.Evm.StatePollerDebounce = common.Duration(15 * time.Millisecond)
		u.cfg.Evm.FinalizedPollerDebounce = common.Duration(15 * time.Millisecond)
		p := NewEvmStatePoller("prj", ctx, &lg, u, health.NewTracker(&lg, "prj", time.Minute), reg)
		p.stateMu.Lock()
		p.debounceInterval = 15 * time.Millisecond
		p.stateMu.Unlock()
		return p, u
	}

	pLeader, uLeader := makeFullPollPair("leader-pace", false, 50*time.Millisecond)
	pFollower, uFollower := makeFullPollPair("follower-pace", false, 50*time.Millisecond)
	time.Sleep(25 * time.Millisecond)

	// Two leader publishes spaced 110ms apart (> debounce 15ms + fallback 40ms = 55ms,
	// but < StatePollerInterval 160ms + fallback 40ms = 200ms).
	uLeader.blockNum.Store(3001)
	_, err := pLeader.PollFinalizedBlockNumber(ctx)
	require.NoError(t, err)
	time.Sleep(110 * time.Millisecond)
	uLeader.blockNum.Store(3002)
	_, err = pLeader.PollFinalizedBlockNumber(ctx)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		pFollower.headMeshMu.RLock()
		defer pFollower.headMeshMu.RUnlock()
		return pFollower.sharedFinLeaderRun >= finalizedMeshTrustRun
	}, time.Second, 10*time.Millisecond, "follower must earn trust when leader publishes on full-poll cadence")

	beforeSkip := uFollower.calls.Load()
	_, err = pFollower.PollFinalizedBlockNumber(ctx)
	require.NoError(t, err)
	require.Equal(t, beforeSkip, uFollower.calls.Load(), "follower must skip finalized poll on full-poll cadence")

	// 2. Shadow mode preserves UpdateMaxWait foreground cap with a slow finalized upstream response.
	pShadow, uShadow := makeFullPollPair("shadow-slow", true, 25*time.Millisecond)
	slowDelay := func(fctx context.Context) {
		select {
		case <-time.After(180 * time.Millisecond):
		case <-fctx.Done():
		}
	}
	// Wrap Forward delay by triggering onLatest? meshFakeUpstream only calls onLatest on "latest",
	// so test pollFinalizedShadow timeout using a slow upstream wrapper directly!
	_ = slowDelay
	_ = uShadow
	slowUp := &slowFinalizedUpstream{meshFakeUpstream: newMeshFakeUpstream("rpc-slow-fin", "http://rpc-slow-fin.local", 4000), delay: 180 * time.Millisecond}
	pSlowShadow := NewEvmStatePoller("prj", ctx, &lg, slowUp, health.NewTracker(&lg, "prj", time.Minute), pShadow.sharedStateRegistry)
	pSlowShadow.stateMu.Lock()
	pSlowShadow.debounceInterval = 15 * time.Millisecond
	pSlowShadow.stateMu.Unlock()

	start := time.Now()
	_, err = pSlowShadow.PollFinalizedBlockNumber(ctx)
	elapsed := time.Since(start)
	require.NoError(t, err)
	require.Less(t, elapsed, 90*time.Millisecond, "shadow PollFinalizedBlockNumber must respect UpdateMaxWait foreground budget")
	pSlowShadow.Wait()
}

type slowFinalizedUpstream struct {
	*meshFakeUpstream
	delay time.Duration
}

func (u *slowFinalizedUpstream) Forward(ctx context.Context, req *common.NormalizedRequest, a, b bool) (*common.NormalizedResponse, error) {
	select {
	case <-time.After(u.delay):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return u.meshFakeUpstream.Forward(ctx, req, a, b)
}

func TestEvmStatePoller_IndependentPipelineEnableFlags(t *testing.T) {
	ctx := t.Context()
	lg := zerolog.Nop()
	hub := data.NewInMemoryHeadMeshHub()

	en := true
	off := false
	makePoller := func(podID string, latest, fin *bool) *EvmStatePoller {
		mem, err := data.NewMemoryConnector(ctx, &lg, "mem-"+podID, &common.MemoryConnectorConfig{MaxItems: 100, MaxTotalSize: "1MB"})
		require.NoError(t, err)
		reg := data.NewSharedStateRegistryWithConnector(ctx, &lg, &common.SharedStateConfig{
			ClusterKey: "flag-test",
			HeadMesh: &common.HeadMeshConfig{
				Enabled:      &en,
				EvmLatest:    latest,
				EvmFinalized: fin,
			},
		}, podID, hub.NewConnector(ctx, mem))
		u := newMeshFakeUpstream("rpc1", "http://rpc1.local", 100)
		return NewEvmStatePoller("prj", ctx, &lg, u, health.NewTracker(&lg, "prj", time.Minute), reg)
	}

	pOnlyFin := makePoller("p-fin", &off, &en)
	require.Nil(t, pOnlyFin.sharedHead, "evmLatest: false must not subscribe to latestHead")
	require.NotNil(t, pOnlyFin.sharedFinalized, "evmFinalized: true must still subscribe to finalizedHead")

	pOnlyLatest := makePoller("p-lat", &en, &off)
	require.NotNil(t, pOnlyLatest.sharedHead, "evmLatest: true must subscribe to latestHead")
	require.Nil(t, pOnlyLatest.sharedFinalized, "evmFinalized: false must not subscribe to finalizedHead")
}
