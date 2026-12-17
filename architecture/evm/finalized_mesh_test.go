package evm

import (
	"context"
	"fmt"
	"strings"
	"sync"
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
				EvmFinalized:  &enabled,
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
			EvmFinalized:  &en,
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
			EvmFinalized:  &en,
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
	// so test shadow PollFinalizedBlockNumber timeout using a slow upstream wrapper directly!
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

	// Legacy database.sharedState.headMesh: {enabled: true} without explicit evmFinalized
	// must remain latest-only so upgrades preserve backward compatibility.
	pLegacy := makePoller("p-legacy", nil, nil)
	require.NotNil(t, pLegacy.sharedHead, "legacy headMesh.enabled: true must keep latestHead enabled")
	require.Nil(t, pLegacy.sharedFinalized, "legacy headMesh.enabled: true without evmFinalized must stay latest-only")
}

type delayedLeaseHeadMeshConnector struct {
	data.Connector
	hm         data.HeadMeshConnector
	leaseDelay time.Duration
}

func (d *delayedLeaseHeadMeshConnector) WatchSharedHead(ctx context.Context, key string) (<-chan data.SharedHeadState, func(), error) {
	return d.hm.WatchSharedHead(ctx, key)
}

func (d *delayedLeaseHeadMeshConnector) PublishSharedHead(ctx context.Context, key string, state data.SharedHeadState, ttl time.Duration) error {
	return d.hm.PublishSharedHead(ctx, key, state, ttl)
}

func (d *delayedLeaseHeadMeshConnector) TryAcquireHeadLease(ctx context.Context, key, owner string, ttl time.Duration) (bool, error) {
	select {
	case <-time.After(d.leaseDelay):
	case <-ctx.Done():
		return false, ctx.Err()
	}
	return d.hm.TryAcquireHeadLease(ctx, key, owner, ttl)
}

func TestEvmStatePoller_FinalizedMeshDelayedLeaseCallerDeadlineAndLatestOnlyShadow(t *testing.T) {
	ctx := t.Context()
	lg := zerolog.Nop()
	hub := data.NewInMemoryHeadMeshHub()
	en, off, obs := true, false, true

	// 1. Delayed lease (160ms) + slow upstream (110ms > FallbackTimeout 70ms, < caller deadline 600ms)
	// in shadow mode (UpdateMaxWait 25ms): foreground MUST return within UpdateMaxWait,
	// AND the background refresh MUST honor the caller's longer deadline and populate FinalizedBlock.
	mem1, err := data.NewMemoryConnector(ctx, &lg, "mem-delay-shadow", &common.MemoryConnectorConfig{MaxItems: 100, MaxTotalSize: "1MB"})
	require.NoError(t, err)
	baseConn1 := hub.NewConnector(ctx, mem1)
	slowLease1 := &delayedLeaseHeadMeshConnector{Connector: baseConn1, hm: baseConn1.(data.HeadMeshConnector), leaseDelay: 160 * time.Millisecond}
	regShadow := data.NewSharedStateRegistryWithConnector(ctx, &lg, &common.SharedStateConfig{
		ClusterKey:      "fin-delay-shadow",
		UpdateMaxWait:   common.Duration(25 * time.Millisecond),
		FallbackTimeout: common.Duration(70 * time.Millisecond),
		HeadMesh: &common.HeadMeshConfig{
			Enabled:      &en,
			EvmFinalized: &en,
			ObserveOnly:  &obs,
			LeaseTtl:     common.Duration(5 * time.Second),
		},
	}, "shadow-delay-pod", slowLease1)
	slowUp1 := &slowFinalizedUpstream{meshFakeUpstream: newMeshFakeUpstream("rpc-delay-1", "http://rpc-delay-1.local", 4500), delay: 110 * time.Millisecond}
	slowUp1.cfg.Evm.FinalizedPollerDebounce = common.Duration(15 * time.Millisecond)
	pShadow := NewEvmStatePoller("prj", ctx, &lg, slowUp1, health.NewTracker(&lg, "prj", time.Minute), regShadow)
	pShadow.stateMu.Lock()
	pShadow.debounceInterval = 15 * time.Millisecond
	pShadow.stateMu.Unlock()

	callerCtx, callerCancel := context.WithTimeout(ctx, 600*time.Millisecond)
	defer callerCancel()
	start := time.Now()
	_, err = pShadow.PollFinalizedBlockNumber(callerCtx)
	require.NoError(t, err)
	require.Less(t, time.Since(start), 90*time.Millisecond, "delayed lease + slow upstream must not exceed UpdateMaxWait foreground cap")

	require.Eventually(t, func() bool {
		return pShadow.FinalizedBlock() == 4500
	}, time.Second, 15*time.Millisecond, "shadow background refresh must honor caller deadline longer than FallbackTimeout")
	pShadow.Wait()

	// 2. Delayed lease (160ms) in ACTIVE mode (UpdateMaxWait 25ms): foreground MUST still return
	// within UpdateMaxWait instead of blocking on lease I/O.
	mem2, err := data.NewMemoryConnector(ctx, &lg, "mem-delay-active", &common.MemoryConnectorConfig{MaxItems: 100, MaxTotalSize: "1MB"})
	require.NoError(t, err)
	baseConn2 := hub.NewConnector(ctx, mem2)
	slowLease2 := &delayedLeaseHeadMeshConnector{Connector: baseConn2, hm: baseConn2.(data.HeadMeshConnector), leaseDelay: 160 * time.Millisecond}
	regActive := data.NewSharedStateRegistryWithConnector(ctx, &lg, &common.SharedStateConfig{
		ClusterKey:      "fin-delay-active",
		UpdateMaxWait:   common.Duration(25 * time.Millisecond),
		FallbackTimeout: common.Duration(500 * time.Millisecond),
		HeadMesh: &common.HeadMeshConfig{
			Enabled:      &en,
			EvmFinalized: &en,
			LeaseTtl:     common.Duration(5 * time.Second),
		},
	}, "active-delay-pod", slowLease2)
	upActive := newMeshFakeUpstream("rpc-delay-2", "http://rpc-delay-2.local", 4600)
	upActive.cfg.Evm.FinalizedPollerDebounce = common.Duration(15 * time.Millisecond)
	pActive := NewEvmStatePoller("prj", ctx, &lg, upActive, health.NewTracker(&lg, "prj", time.Minute), regActive)
	pActive.stateMu.Lock()
	pActive.debounceInterval = 15 * time.Millisecond
	pActive.stateMu.Unlock()

	startActive := time.Now()
	_, err = pActive.PollFinalizedBlockNumber(ctx)
	require.NoError(t, err)
	require.Less(t, time.Since(startActive), 90*time.Millisecond, "active PollFinalizedBlockNumber must keep lease I/O off the foreground path")
	require.Eventually(t, func() bool {
		return pActive.FinalizedBlock() == 4600
	}, time.Second, 15*time.Millisecond)
	pActive.Wait()

	// 3. Latest-only shadow mode (evmLatest: true, evmFinalized: false, observeOnly: true):
	// must keep the shared finalized counter freshness decision instead of adding local finalized RPCs.
	mem3, err := data.NewMemoryConnector(ctx, &lg, "mem-latest-only-obs", &common.MemoryConnectorConfig{MaxItems: 100, MaxTotalSize: "1MB"})
	require.NoError(t, err)
	regLatestOnly := data.NewSharedStateRegistryWithConnector(ctx, &lg, &common.SharedStateConfig{
		ClusterKey: "latest-only-obs",
		HeadMesh: &common.HeadMeshConfig{
			Enabled:      &en,
			ObserveOnly:  &obs,
			EvmLatest:    &en,
			EvmFinalized: &off,
		},
	}, "latest-only-pod", hub.NewConnector(ctx, mem3))
	upLatestOnly := newMeshFakeUpstream("rpc-latest-only", "http://rpc-latest-only.local", 5000)
	upLatestOnly.cfg.Evm.FinalizedPollerDebounce = common.Duration(time.Minute)
	pLatestOnly := NewEvmStatePoller("prj", ctx, &lg, upLatestOnly, health.NewTracker(&lg, "prj", time.Minute), regLatestOnly)
	pLatestOnly.stateMu.Lock()
	pLatestOnly.debounceInterval = time.Minute
	pLatestOnly.stateMu.Unlock()

	// Seed a fresh shared finalized value (as if refreshed by another pod).
	pLatestOnly.finalizedBlockShared.TryUpdate(ctx, 5000, time.Now())
	val, err := pLatestOnly.PollFinalizedBlockNumber(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(5000), val)
	require.Equal(t, int32(0), upLatestOnly.calls.Load(), "latest-only observeOnly must not run extra finalized RPCs when shared finalized value is fresh")

	// 4. finalizedDebounce + concurrent SetNetworkConfig must never deadlock on recursive stateMu.RLock.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			_ = pLatestOnly.finalizedDebounce()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			pLatestOnly.SetNetworkConfig(&common.NetworkConfig{Architecture: common.ArchitectureEvm, Evm: &common.EvmNetworkConfig{ChainId: 1}})
		}
	}()
	wg.Wait()

	// 5. Rollback during delayed shadow fetch: observation timestamp is captured at fetch START,
	// so a pre-rollback response finishing after Rewind is rejected via takenBeforeDrop(started).
	mem4, err := data.NewMemoryConnector(ctx, &lg, "mem-shadow-rewind", &common.MemoryConnectorConfig{MaxItems: 100, MaxTotalSize: "1MB"})
	require.NoError(t, err)
	regRewind := data.NewSharedStateRegistryWithConnector(ctx, &lg, &common.SharedStateConfig{
		ClusterKey:      "shadow-rewind",
		UpdateMaxWait:   common.Duration(20 * time.Millisecond),
		FallbackTimeout: common.Duration(time.Second),
		HeadMesh: &common.HeadMeshConfig{
			Enabled:      &en,
			EvmFinalized: &en,
			ObserveOnly:  &obs,
			LeaseTtl:     common.Duration(5 * time.Second),
		},
	}, "shadow-rewind-pod", hub.NewConnector(ctx, mem4))
	slowRewindUp := &slowFinalizedUpstream{meshFakeUpstream: newMeshFakeUpstream("rpc-rewind", "http://rpc-rewind.local", 5050), delay: 140 * time.Millisecond}
	slowRewindUp.cfg.Evm.FinalizedPollerDebounce = common.Duration(10 * time.Millisecond)
	pRewind := NewEvmStatePoller("prj", ctx, &lg, slowRewindUp, health.NewTracker(&lg, "prj", time.Minute), regRewind)
	pRewind.stateMu.Lock()
	pRewind.debounceInterval = 10 * time.Millisecond
	pRewind.stateMu.Unlock()

	// Seed a stale finalized value (> debounce=10ms) so PollFinalizedBlockNumber genuinely
	// starts a background fetch of 5050 via TryUpdateIfStale.
	pRewind.finalizedBlockShared.TryUpdate(ctx, 5000, time.Now().Add(-time.Second))
	_, err = pRewind.PollFinalizedBlockNumber(ctx) // returns after 20ms while 140ms fetch of 5050 is in flight
	require.NoError(t, err)

	// Rewind to 4900 while the fetch of 5050 (started earlier) is still in flight!
	time.Sleep(25 * time.Millisecond)
	require.True(t, pRewind.finalizedBlockShared.Rewind(4900))
	// Join the in-flight TryUpdateIfStale background refresh without starting a new one.
	_ = pRewind.finalizedBlockShared.UpdateIfStale(ctx, time.Hour, func(context.Context) (int64, error) {
		return 0, nil
	})
	pRewind.Wait()
	require.Equal(t, int32(1), slowRewindUp.calls.Load(), "background shadow fetch must have executed")
	require.Equal(t, int64(4900), pRewind.FinalizedBlock(), "stale pre-rollback shadow response must be rejected by start-time timestamp")
}

func TestEvmStatePoller_FinalizedObserveOnlyOverrideAndDelayedPreDropTrackerGuard(t *testing.T) {
	ctx := t.Context()
	lg := zerolog.Nop()
	hub := data.NewInMemoryHeadMeshHub()
	en, off := true, false

	// 1. Active evmLatest (observeOnly: false) + shadow evmFinalizedObserveOnly: true:
	// finalized shadow receives leader headers, emits finalized_shadow_follower_skip,
	// never mutates finalizedBlockShared or tracker, and still runs local finalized RPCs.
	makePoller := func(podID string, finShadow bool) (*EvmStatePoller, *meshFakeUpstream, *health.Tracker) {
		mem, err := data.NewMemoryConnector(ctx, &lg, "mem-fin-override-"+podID, &common.MemoryConnectorConfig{MaxItems: 100, MaxTotalSize: "1MB"})
		require.NoError(t, err)
		hm := &common.HeadMeshConfig{
			Enabled:       &en,
			ObserveOnly:   &off,
			EvmLatest:     &en,
			EvmFinalized:  &en,
			LeaseTtl:      common.Duration(5 * time.Second),
			FallbackAfter: common.Duration(400 * time.Millisecond),
		}
		if finShadow {
			hm.EvmFinalizedObserveOnly = &en
		}
		reg := data.NewSharedStateRegistryWithConnector(ctx, &lg, &common.SharedStateConfig{
			ClusterKey:    "fin-override",
			UpdateMaxWait: common.Duration(50 * time.Millisecond),
			HeadMesh:      hm,
		}, podID, hub.NewConnector(ctx, mem))
		u := newMeshFakeUpstream("rpc-fin-ovr", "http://rpc-fin-ovr.local", 6000)
		u.cfg.Evm.StatePollerDebounce = common.Duration(15 * time.Millisecond)
		u.cfg.Evm.FinalizedPollerDebounce = common.Duration(15 * time.Millisecond)
		tr := health.NewTracker(&lg, "prj", time.Minute)
		p := NewEvmStatePoller("prj", ctx, &lg, u, tr, reg)
		p.stateMu.Lock()
		p.debounceInterval = 15 * time.Millisecond
		p.stateMu.Unlock()
		return p, u, tr
	}

	pLeader, uLeader, _ := makePoller("leader", false)
	pShadow, uShadow, trShadow := makePoller("shadow-follower", true)
	time.Sleep(30 * time.Millisecond)

	for round := int64(1); round <= 3; round++ {
		uLeader.blockNum.Store(6000 + round)
		_, err := pLeader.PollFinalizedBlockNumber(ctx)
		require.NoError(t, err)
		time.Sleep(25 * time.Millisecond)
	}

	require.Eventually(t, func() bool {
		pShadow.headMeshMu.RLock()
		defer pShadow.headMeshMu.RUnlock()
		return pShadow.sharedFinLeaderRun >= finalizedMeshTrustRun
	}, time.Second, 10*time.Millisecond)

	// Shadow follower must not mutate finalized counter or tracker on peer receipt.
	require.Equal(t, int64(0), pShadow.FinalizedBlock())
	require.Equal(t, int64(0), trShadow.GetNetworkFinalizedBlock(uShadow.NetworkId()))
	require.False(t, pShadow.tryFinalizedMeshFresh(15*time.Millisecond), "evmFinalizedObserveOnly must never fast-skip finalized polls")

	beforeCalls := uShadow.calls.Load()
	beforeShadowSkip := testutil.ToFloat64(telemetry.CounterHandle(
		telemetry.MetricHeadMeshEventsTotal, "prj", pShadow.netLabel(), "finalized_shadow_follower_skip",
	))
	_, err := pShadow.PollFinalizedBlockNumber(ctx)
	require.NoError(t, err)
	pShadow.Wait()
	require.Greater(t, uShadow.calls.Load(), beforeCalls, "evmFinalizedObserveOnly must still execute local finalized poll")
	require.Equal(t, beforeShadowSkip+1, testutil.ToFloat64(telemetry.CounterHandle(
		telemetry.MetricHeadMeshEventsTotal, "prj", pShadow.netLabel(), "finalized_shadow_follower_skip",
	)))

	// 2. Active finalized mode: delayed pre-rollback peer sample rejected by takenBeforeDrop
	// must NOT advance the health tracker to the rejected higher height either.
	pActive, uActive, trActive := makePoller("active-rewind", false)
	preDrop := time.Now().Add(-500 * time.Millisecond)
	pActive.finalizedBlockShared.TryUpdate(ctx, 6950, time.Now())
	require.True(t, pActive.finalizedBlockShared.Rewind(6900))
	require.Equal(t, int64(6950), trActive.GetNetworkFinalizedBlock(uActive.NetworkId()))

	raw7000 := []byte(`{"number":"0x1b58","hash":"0x0000000000000000000000000000000000000000000000000000000000007000","parentHash":"0x0000000000000000000000000000000000000000000000000000000000006fff","timestamp":"0x65f00000","logsBloom":"0x` + strings.Repeat("00", 256) + `"}`)
	pActive.onSharedFinalized(data.SharedHeadState{
		Number:    7000,
		Hash:      "0x0000000000000000000000000000000000000000000000000000000000007000",
		RawHeader: raw7000,
		SentAt:    preDrop.UnixNano(),
		UpdatedBy: "leader",
		Leader:    true,
	})
	pActive.Wait()
	require.Equal(t, int64(6900), pActive.FinalizedBlock(), "delayed pre-drop sample must not override rewound counter")
	require.Equal(t, int64(6950), trActive.GetNetworkFinalizedBlock(uActive.NetworkId()), "delayed pre-drop sample must not advance tracker finalized height to 7000")
}

type inMemoryCounterBus struct {
	mu   sync.Mutex
	subs map[string]map[chan data.CounterInt64State]struct{}
}

func newInMemoryCounterBus() *inMemoryCounterBus {
	return &inMemoryCounterBus{
		subs: make(map[string]map[chan data.CounterInt64State]struct{}),
	}
}

func (b *inMemoryCounterBus) watch(ctx context.Context, key string) (<-chan data.CounterInt64State, func(), error) {
	ch := make(chan data.CounterInt64State, 32)
	b.mu.Lock()
	if b.subs[key] == nil {
		b.subs[key] = make(map[chan data.CounterInt64State]struct{})
	}
	b.subs[key][ch] = struct{}{}
	b.mu.Unlock()
	cleanup := func() {
		b.mu.Lock()
		if m := b.subs[key]; m != nil {
			delete(m, ch)
		}
		b.mu.Unlock()
	}
	go func() {
		<-ctx.Done()
		cleanup()
	}()
	return ch, cleanup, nil
}

func (b *inMemoryCounterBus) publish(key string, st data.CounterInt64State) {
	b.mu.Lock()
	var targets []chan data.CounterInt64State
	for ch := range b.subs[key] {
		targets = append(targets, ch)
	}
	b.mu.Unlock()
	for _, ch := range targets {
		select {
		case ch <- st:
		default:
		}
	}
}

type pubsubCounterHeadMeshConnector struct {
	data.Connector
	hm  data.HeadMeshConnector
	bus *inMemoryCounterBus
}

func (c *pubsubCounterHeadMeshConnector) WatchSharedHead(ctx context.Context, key string) (<-chan data.SharedHeadState, func(), error) {
	return c.hm.WatchSharedHead(ctx, key)
}

func (c *pubsubCounterHeadMeshConnector) PublishSharedHead(ctx context.Context, key string, state data.SharedHeadState, ttl time.Duration) error {
	return c.hm.PublishSharedHead(ctx, key, state, ttl)
}

func (c *pubsubCounterHeadMeshConnector) TryAcquireHeadLease(ctx context.Context, key, owner string, ttl time.Duration) (bool, error) {
	return c.hm.TryAcquireHeadLease(ctx, key, owner, ttl)
}

func (c *pubsubCounterHeadMeshConnector) WatchCounterInt64(ctx context.Context, key string) (<-chan data.CounterInt64State, func(), error) {
	return c.bus.watch(ctx, key)
}

func (c *pubsubCounterHeadMeshConnector) PublishCounterInt64(_ context.Context, key string, value data.CounterInt64State) error {
	c.bus.publish(key, value)
	return nil
}

func TestEvmStatePoller_FinalizedShadowRespectsFreshSharedCounter(t *testing.T) {
	ctx := t.Context()
	lg := zerolog.Nop()
	hub := data.NewInMemoryHeadMeshHub()
	bus := newInMemoryCounterBus()
	en, off := true, false
	const debounce = 120 * time.Millisecond

	makePoller := func(podID string, finShadow bool) (*EvmStatePoller, *meshFakeUpstream) {
		mem, err := data.NewMemoryConnector(ctx, &lg, "mem-counter-shadow-"+podID, &common.MemoryConnectorConfig{MaxItems: 100, MaxTotalSize: "1MB"})
		require.NoError(t, err)
		base := hub.NewConnector(ctx, mem)
		conn := &pubsubCounterHeadMeshConnector{
			Connector: base,
			hm:        base.(data.HeadMeshConnector),
			bus:       bus,
		}
		hm := &common.HeadMeshConfig{
			Enabled:       &en,
			ObserveOnly:   &off,
			EvmLatest:     &en,
			EvmFinalized:  &en,
			LeaseTtl:      common.Duration(5 * time.Second),
			FallbackAfter: common.Duration(500 * time.Millisecond),
		}
		if finShadow {
			hm.EvmFinalizedObserveOnly = &en
		}
		reg := data.NewSharedStateRegistryWithConnector(ctx, &lg, &common.SharedStateConfig{
			ClusterKey:      "fin-shadow-counter-fresh",
			UpdateMaxWait:   common.Duration(100 * time.Millisecond),
			FallbackTimeout: common.Duration(500 * time.Millisecond),
			HeadMesh:        hm,
		}, podID, conn)
		u := newMeshFakeUpstream("rpc-fin-counter", "http://rpc-fin-counter.local", 7000)
		u.cfg.Evm.StatePollerDebounce = common.Duration(debounce)
		u.cfg.Evm.FinalizedPollerDebounce = common.Duration(debounce)
		p := NewEvmStatePoller("prj", ctx, &lg, u, health.NewTracker(&lg, "prj", time.Minute), reg)
		p.stateMu.Lock()
		p.debounceInterval = debounce
		p.stateMu.Unlock()
		return p, u
	}

	pLeader, uLeader := makePoller("leader-counter", false)
	pShadow, uShadow := makePoller("shadow-counter", true)
	time.Sleep(30 * time.Millisecond)

	// 1. Leader takes the finalized lease first at 7000; once that shared-counter
	// report expires, shadow-counter performs one local poll at 7000 (without holding
	// the lease) and lets its own local poll go strictly stale.
	val, err := pLeader.PollFinalizedBlockNumber(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(7000), val)

	time.Sleep(debounce + 30*time.Millisecond)

	val, err = pShadow.PollFinalizedBlockNumber(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(7000), val)
	require.Equal(t, int32(1), uShadow.calls.Load())

	time.Sleep(debounce + 30*time.Millisecond)

	// 2. Leader polls twice across two debounce windows (7001, then 7002):
	// this builds mesh trust (finalizedMeshTrustRun=2) AND pushes 7002
	// over the shared counter bus (like Redis pub/sub) to shadow-counter.
	uLeader.blockNum.Store(7001)
	_, err = pLeader.PollFinalizedBlockNumber(ctx)
	require.NoError(t, err)
	time.Sleep(debounce + 20*time.Millisecond)
	uLeader.blockNum.Store(7002)
	_, err = pLeader.PollFinalizedBlockNumber(ctx)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		pShadow.headMeshMu.RLock()
		run := pShadow.sharedFinLeaderRun
		pShadow.headMeshMu.RUnlock()
		return run >= finalizedMeshTrustRun && pShadow.FinalizedBlock() == 7002
	}, time.Second, 10*time.Millisecond, "shadow pod must receive both leader mesh trust and remote shared counter update 7002")

	// 3. With a fresh shared-counter report (7002) and a stale local poll timestamp (>2*debounce old),
	// PollFinalizedBlockNumber MUST NOT add an upstream RPC or inflate finalized_shadow_follower_skip.
	callsBeforeFresh := uShadow.calls.Load()
	shadowBeforeFresh := testutil.ToFloat64(telemetry.CounterHandle(
		telemetry.MetricHeadMeshEventsTotal, "prj", pShadow.netLabel(), "finalized_shadow_follower_skip",
	))
	val, err = pShadow.PollFinalizedBlockNumber(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(7002), val)
	require.Equal(t, callsBeforeFresh, uShadow.calls.Load(), "finalized shadow must not send an upstream RPC when shared counter report is fresh")
	require.Equal(t, shadowBeforeFresh, testutil.ToFloat64(telemetry.CounterHandle(
		telemetry.MetricHeadMeshEventsTotal, "prj", pShadow.netLabel(), "finalized_shadow_follower_skip",
	)), "finalized shadow must not count a shadow skip when shared counter already suppressed the poll")

	// 4. Once the shared counter goes stale while the finalized block stays at 7002
	// (no new shared-counter change published, but mesh leader publishes a fresh heartbeat),
	// shadow runs the same local poll as non-shadow and records the true incremental shadow skip.
	uShadow.blockNum.Store(7002)
	time.Sleep(debounce + 30*time.Millisecond)
	_, err = pLeader.PollFinalizedBlockNumber(ctx)
	require.NoError(t, err)
	time.Sleep(25 * time.Millisecond)

	val, err = pShadow.PollFinalizedBlockNumber(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(7002), val)
	require.Equal(t, callsBeforeFresh+1, uShadow.calls.Load(), "stale shared counter must execute local finalized poll in observeOnly mode")
	require.Equal(t, shadowBeforeFresh+1, testutil.ToFloat64(telemetry.CounterHandle(
		telemetry.MetricHeadMeshEventsTotal, "prj", pShadow.netLabel(), "finalized_shadow_follower_skip",
	)), "stale shared counter with fresh mesh leader must record true incremental finalized_shadow_follower_skip")
}
