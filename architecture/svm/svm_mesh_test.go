package svm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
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

type countingSvmUpstream struct {
	fakeUpstreamForPoller
	slot          atomic.Int64
	getSlotCnt    atomic.Int32
	procCnt       atomic.Int32
	finCnt        atomic.Int32
	failFinalized atomic.Bool
	failShred     atomic.Bool
	failAll       atomic.Bool
}

func (u *countingSvmUpstream) Forward(_ context.Context, req *common.NormalizedRequest, _ bool, _ bool) (*common.NormalizedResponse, error) {
	if u.failAll.Load() {
		return nil, context.DeadlineExceeded
	}
	jrq, err := req.JsonRpcRequest()
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(jrq.Method, "getSlot") {
		u.getSlotCnt.Add(1)
		isFinalized := false
		if len(jrq.Params) > 0 {
			if m, ok := jrq.Params[0].(map[string]any); ok && m["commitment"] == "finalized" {
				isFinalized = true
			}
		}
		if isFinalized {
			u.finCnt.Add(1)
			if u.failFinalized.Load() {
				return nil, errors.New("finalized probe timeout")
			}
		} else {
			u.procCnt.Add(1)
		}
		s := u.slot.Load()
		return common.NewNormalizedResponse().WithJsonRpcResponse(
			common.MustNewJsonRpcResponseFromBytes([]byte("1"), []byte(fmt.Sprintf("%d", s)), nil),
		), nil
	}
	if strings.EqualFold(jrq.Method, "getMaxShredInsertSlot") {
		if u.failShred.Load() {
			return nil, errors.New("shred probe timeout")
		}
		s := u.slot.Load()
		return common.NewNormalizedResponse().WithJsonRpcResponse(
			common.MustNewJsonRpcResponseFromBytes([]byte("1"), []byte(fmt.Sprintf("%d", s)), nil),
		), nil
	}
	return common.NewNormalizedResponse().WithJsonRpcResponse(
		common.MustNewJsonRpcResponseFromBytes([]byte("1"), []byte("null"), nil),
	), nil
}

func TestSvmStatePoller_SlotMeshZeroRedisAndLeaderFailover(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lg := zerolog.Nop()

	const n = 3
	meshes := make([]*mesh.Mesh, n)
	discs := make([]*discovery.StaticDiscoverer, n)
	ups := make([]*countingSvmUpstream, n)
	pollers := make([]*SvmStatePoller, n)

	enabled := true
	for i := 0; i < n; i++ {
		discs[i] = discovery.NewStaticDiscoverer(nil)
		tr, err := direct.New(direct.Options{
			Self:           discovery.Peer{ID: fmt.Sprintf("svm-pod-%d", i), Region: "us-west-2"},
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
			ClusterKey: "mesh-svm",
			HeadMesh: &common.HeadMeshConfig{
				Enabled:       &enabled,
				SvmSlots:      &enabled,
				LeaseTtl:      common.Duration(5 * time.Second),
				FallbackAfter: common.Duration(250 * time.Millisecond),
			},
		}
		reg := mesh.NewSharedStateRegistry(ctx, &lg, m, ssCfg)

		u := &countingSvmUpstream{}
		u.slot.Store(500000)
		ups[i] = u

		p := NewSvmStatePoller("prj", ctx, &lg, u, health.NewTracker(&lg, "prj", time.Minute), reg)
		p.SetDebounceInterval(20 * time.Millisecond)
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
	time.Sleep(40 * time.Millisecond)

	// Identify the single HRW slot lease leader.
	leaderIdx := -1
	for i := 0; i < n; i++ {
		won, err := pollers[i].sharedSlot.TryAcquireLease(ctx, 5*time.Second)
		require.NoError(t, err)
		if won {
			leaderIdx = i
		}
	}
	require.NotEqual(t, -1, leaderIdx)

	// Leader polls 3 times to build trust on followers.
	for round := int64(1); round <= 3; round++ {
		for _, u := range ups {
			u.slot.Store(500000 + round)
		}
		require.NoError(t, pollers[leaderIdx].Poll(ctx))
		time.Sleep(30 * time.Millisecond)
	}

	// Followers receive slots from leader and skip getSlot RPCs completely!
	for i := 0; i < n; i++ {
		if i == leaderIdx {
			continue
		}
		require.Eventually(t, func() bool {
			return pollers[i].LatestSlot() >= 500003 && pollers[i].FinalizedSlot() >= 500003
		}, time.Second, 10*time.Millisecond)

		before := ups[i].getSlotCnt.Load()
		for k := 0; k < 4; k++ {
			time.Sleep(25 * time.Millisecond)
			require.NoError(t, pollers[i].Poll(ctx))
		}
		require.Equal(t, before, ups[i].getSlotCnt.Load(), "follower svm-pod-%d must skip getSlot while leader is fresh", i)
	}

	// Partial leader failure: leader keeps getting processed slots while its finalized probe fails.
	// Follower must still skip processed ONLY and continue polling finalized locally!
	followerIdx := (leaderIdx + 1) % n
	ups[leaderIdx].failFinalized.Store(true)
	ups[leaderIdx].slot.Store(500030)
	time.Sleep(25 * time.Millisecond)
	require.NoError(t, pollers[leaderIdx].Poll(ctx))
	time.Sleep(30 * time.Millisecond)

	pollers[followerIdx].lastExternalLatestAt.Store(0)
	pollers[followerIdx].lastExternalFinalizedAt.Store(0)
	beforeProc := ups[followerIdx].procCnt.Load()
	beforeFin := ups[followerIdx].finCnt.Load()
	require.NoError(t, pollers[followerIdx].Poll(ctx))
	require.Equal(t, beforeProc, ups[followerIdx].procCnt.Load(), "follower still skips processed while leader provides processed")
	require.Greater(t, ups[followerIdx].finCnt.Load(), beforeFin, "follower must poll finalized locally when leader stops providing finalized")
	ups[leaderIdx].failFinalized.Store(false)

	// Local liveness isolation: even while leader keeps publishing fresh healthy slots BEFORE
	// EACH failing tick on the follower, peer observations must NOT stamp local traffic timestamps
	// or reset consecutiveDeadPolls when the follower's local upstream path fails!
	for round := int64(1); round <= 2; round++ {
		ups[leaderIdx].slot.Store(500040 + round)
		time.Sleep(25 * time.Millisecond)
		require.NoError(t, pollers[leaderIdx].Poll(ctx))
	}
	time.Sleep(25 * time.Millisecond)
	ups[followerIdx].failAll.Store(true)
	for k := 0; k < deadPollsBeforeUnhealthy; k++ {
		// Leader keeps publishing a brand-new slot right before every failing follower tick.
		ups[leaderIdx].slot.Store(500050 + int64(k))
		time.Sleep(25 * time.Millisecond)
		require.NoError(t, pollers[leaderIdx].Poll(ctx))
		time.Sleep(20 * time.Millisecond)

		require.NoError(t, pollers[followerIdx].Poll(ctx))
		require.Equal(t, k+1, pollers[followerIdx].consecutiveDeadPolls, "fresh peer slot messages must not reset consecutiveDeadPolls on local probe failure")
	}
	require.False(t, pollers[followerIdx].healthy.Load(), "mesh slot skip must not mask local upstream failure")
	ups[followerIdx].failAll.Store(false)
	time.Sleep(25 * time.Millisecond)
	require.NoError(t, pollers[followerIdx].Poll(ctx))
	require.True(t, pollers[followerIdx].healthy.Load())

	// If leader goes silent past DefaultPollInterval (400ms) + FallbackAfter (250ms),
	// follower automatically falls back to local getSlot polling.
	time.Sleep(720 * time.Millisecond)
	ups[followerIdx].slot.Store(500100)
	before := ups[followerIdx].getSlotCnt.Load()
	require.NoError(t, pollers[followerIdx].Poll(ctx))
	require.Greater(t, ups[followerIdx].getSlotCnt.Load(), before, "follower must resume local getSlot polling when leader stops")
}

func TestSvmStatePoller_SlotMeshObserveOnlyKeepsLocalPoll(t *testing.T) {
	ctx := t.Context()
	lg := zerolog.Nop()
	hub := data.NewInMemoryHeadMeshHub()
	en, obs := true, true

	makePoller := func(podID string, observeOnly bool) (*SvmStatePoller, *countingSvmUpstream) {
		mem, err := data.NewMemoryConnector(ctx, &lg, "mem-"+podID, &common.MemoryConnectorConfig{MaxItems: 100, MaxTotalSize: "1MB"})
		require.NoError(t, err)
		hmCfg := &common.HeadMeshConfig{
			Enabled:       &en,
			SvmSlots:      &en,
			LeaseTtl:      common.Duration(5 * time.Second),
			FallbackAfter: common.Duration(500 * time.Millisecond),
		}
		if observeOnly {
			hmCfg.ObserveOnly = &obs
		}
		reg := data.NewSharedStateRegistryWithConnector(ctx, &lg, &common.SharedStateConfig{
			ClusterKey: "svm-obs",
			HeadMesh:   hmCfg,
		}, podID, hub.NewConnector(ctx, mem))
		u := &countingSvmUpstream{}
		u.slot.Store(600000)
		p := NewSvmStatePoller("prj", ctx, &lg, u, health.NewTracker(&lg, "prj", time.Minute), reg)
		p.SetDebounceInterval(20 * time.Millisecond)
		return p, u
	}

	pLeader, uLeader := makePoller("svm-leader", false)
	pShadow, uShadow := makePoller("svm-shadow", true)
	time.Sleep(30 * time.Millisecond)

	for round := int64(1); round <= 3; round++ {
		uLeader.slot.Store(600000 + round)
		require.NoError(t, pLeader.Poll(ctx))
		time.Sleep(25 * time.Millisecond)
	}

	require.Eventually(t, func() bool {
		pShadow.slotMeshMu.RLock()
		defer pShadow.slotMeshMu.RUnlock()
		return pShadow.procLeaderRun >= svmMeshTrustRun && pShadow.finLeaderRun >= svmMeshTrustRun
	}, time.Second, 10*time.Millisecond)

	// Peer update arrived immediately before due local poll; observeOnly must NOT call Suggest*Slot
	// and must still execute local getSlot RPCs while emitting svm_shadow_follower_skip.
	beforeCalls := uShadow.getSlotCnt.Load()
	beforeShadow := testutil.ToFloat64(telemetry.CounterHandle(
		telemetry.MetricHeadMeshEventsTotal, "prj", uShadow.NetworkId(), "svm_shadow_follower_skip",
	))
	require.NoError(t, pShadow.Poll(ctx))
	require.Greater(t, uShadow.getSlotCnt.Load(), beforeCalls, "observeOnly must still run local getSlot poll right after peer sample")
	require.Equal(t, beforeShadow+1, testutil.ToFloat64(telemetry.CounterHandle(
		telemetry.MetricHeadMeshEventsTotal, "prj", uShadow.NetworkId(), "svm_shadow_follower_skip",
	)))
}

func TestSvmStatePoller_SvmSlotsEnableFlag(t *testing.T) {
	ctx := t.Context()
	lg := zerolog.Nop()
	hub := data.NewInMemoryHeadMeshHub()
	mem, err := data.NewMemoryConnector(ctx, &lg, "mem-svm-flag", &common.MemoryConnectorConfig{MaxItems: 100, MaxTotalSize: "1MB"})
	require.NoError(t, err)
	en, off := true, false
	reg := data.NewSharedStateRegistryWithConnector(ctx, &lg, &common.SharedStateConfig{
		ClusterKey: "svm-flag",
		HeadMesh: &common.HeadMeshConfig{
			Enabled:  &en,
			SvmSlots: &off,
		},
	}, "pod-svm-off", hub.NewConnector(ctx, mem))
	p := NewSvmStatePoller("prj", ctx, &lg, &countingSvmUpstream{}, health.NewTracker(&lg, "prj", time.Minute), reg)
	require.Nil(t, p.sharedSlot, "svmSlots: false must disable SVM slot mesh even when HeadMesh is enabled")

	// Legacy database.sharedState.headMesh: {enabled: true} without explicit svmSlots
	// must NOT opt into SVM slot mesh on upgrade.
	memLeg, err := data.NewMemoryConnector(ctx, &lg, "mem-svm-legacy", &common.MemoryConnectorConfig{MaxItems: 100, MaxTotalSize: "1MB"})
	require.NoError(t, err)
	regLeg := data.NewSharedStateRegistryWithConnector(ctx, &lg, &common.SharedStateConfig{
		ClusterKey: "svm-legacy",
		HeadMesh:   &common.HeadMeshConfig{Enabled: &en},
	}, "pod-svm-legacy", hub.NewConnector(ctx, memLeg))
	pLeg := NewSvmStatePoller("prj", ctx, &lg, &countingSvmUpstream{}, health.NewTracker(&lg, "prj", time.Minute), regLeg)
	require.Nil(t, pLeg.sharedSlot, "legacy headMesh.enabled: true without explicit svmSlots must keep SVM slot mesh off")
}

func TestSvmStatePoller_TrafficSkipLeaderPublishesAndShredLagFollowerRecoversLocally(t *testing.T) {
	ctx := t.Context()
	lg := zerolog.Nop()
	hub := data.NewInMemoryHeadMeshHub()
	en := true

	makePoller := func(podID string) (*SvmStatePoller, *countingSvmUpstream) {
		mem, err := data.NewMemoryConnector(ctx, &lg, "mem-"+podID, &common.MemoryConnectorConfig{MaxItems: 100, MaxTotalSize: "1MB"})
		require.NoError(t, err)
		reg := data.NewSharedStateRegistryWithConnector(ctx, &lg, &common.SharedStateConfig{
			ClusterKey: "svm-traffic-shred",
			HeadMesh: &common.HeadMeshConfig{
				Enabled:       &en,
				SvmSlots:      &en,
				LeaseTtl:      common.Duration(5 * time.Second),
				FallbackAfter: common.Duration(400 * time.Millisecond),
			},
		}, podID, hub.NewConnector(ctx, mem))
		u := &countingSvmUpstream{}
		u.slot.Store(700000)
		p := NewSvmStatePoller("prj", ctx, &lg, u, health.NewTracker(&lg, "prj", time.Minute), reg)
		p.SetDebounceInterval(30 * time.Millisecond)
		return p, u
	}

	pLeader, uLeader := makePoller("svm-busy-leader")
	pFollower, uFollower := makePoller("svm-quiet-follower")
	time.Sleep(30 * time.Millisecond)

	// 1. Busy leader gets fresh local traffic (SuggestLatestSlot + SuggestFinalizedSlot),
	// so Poll takes trafficSkip with ZERO getSlot RPCs — yet MUST still publish those fresh
	// traffic-observed slots so the quiet follower earns its 2-sample trust run!
	for round := int64(1); round <= 3; round++ {
		pLeader.SuggestLatestSlot(700000 + round)
		pLeader.SuggestFinalizedSlot(700000 + round)
		require.NoError(t, pLeader.Poll(ctx))
		time.Sleep(35 * time.Millisecond)
	}
	require.Equal(t, int32(0), uLeader.getSlotCnt.Load(), "busy leader must take trafficSkip with zero getSlot RPCs")
	require.Eventually(t, func() bool {
		pFollower.slotMeshMu.RLock()
		defer pFollower.slotMeshMu.RUnlock()
		return pFollower.procLeaderRun >= svmMeshTrustRun && pFollower.finLeaderRun >= svmMeshTrustRun
	}, time.Second, 10*time.Millisecond, "quiet follower must earn trust from busy leader's traffic-skip publications")

	// 2. Shred-lag recovery: leader keeps publishing stalled processed slot 700003 while
	// follower's local backend advances past MaxShredInsertSlotLagThreshold. Follower's
	// IsHealthy() turns false (even though transport healthy==true), so follower MUST refuse
	// peer skip, run its own processed probe, and recover IsHealthy()==true!
	advancedSlot := int64(700003) + common.MaxShredInsertSlotLagThreshold + 25
	uFollower.slot.Store(advancedSlot)

	// First tick: follower trusts stale peer processed slot (700003), skips getSlot, runs
	// local shred probe (advancedSlot), and detects shred lag -> IsHealthy() becomes false!
	require.NoError(t, pFollower.Poll(ctx))
	require.True(t, pFollower.healthy.Load(), "transport liveness remains true because shred answered")
	require.False(t, pFollower.IsHealthy(), "shred lag against stale peer slot must mark IsHealthy() false")

	// Leader continues publishing stale slot 700003 right before follower's next tick.
	pLeader.SuggestLatestSlot(700003)
	pLeader.SuggestFinalizedSlot(700003)
	require.NoError(t, pLeader.Poll(ctx))
	time.Sleep(35 * time.Millisecond)

	// Next tick: because !IsHealthy(), follower refuses peer skip, polls local getSlot
	// (getting advancedSlot), clears lag, and recovers IsHealthy()==true!
	beforeProc := uFollower.procCnt.Load()
	require.NoError(t, pFollower.Poll(ctx))
	require.Greater(t, uFollower.procCnt.Load(), beforeProc, "shred-lagged follower must probe local processed slot despite continuing peer reports")
	require.True(t, pFollower.IsHealthy(), "local processed probe must recover follower health")

	// 3. Delayed peer slot message stamped BEFORE a local Rewind must NOT restore the
	// old higher processed or finalized slot via takenBeforeDrop(sentAt).
	preDropSentAt := time.Now().Add(-500 * time.Millisecond)
	pFollower.latestSlotShared.TryUpdate(ctx, 800000, time.Now())
	pFollower.finalizedSlotShared.TryUpdate(ctx, 799900, time.Now())
	require.True(t, pFollower.latestSlotShared.Rewind(799000))
	require.True(t, pFollower.finalizedSlotShared.Rewind(798900))

	pFollower.onSharedSlot(data.SharedHeadState{
		Number:    800000,
		RawHeader: []byte(`{"p":800000,"f":799900}`),
		SentAt:    preDropSentAt.UnixNano(),
		UpdatedBy: "svm-busy-leader",
		Leader:    true,
	})
	require.Equal(t, int64(799000), pFollower.LatestSlot(), "delayed pre-drop peer processed slot must not override local rewind")
	require.Equal(t, int64(798900), pFollower.FinalizedSlot(), "delayed pre-drop peer finalized slot must not override local rewind")
}

func TestSvmStatePoller_SvmSlotsObserveOnlyOverride(t *testing.T) {
	ctx := t.Context()
	lg := zerolog.Nop()
	hub := data.NewInMemoryHeadMeshHub()
	en, off := true, false

	makePoller := func(podID string, svmShadow bool) (*SvmStatePoller, *countingSvmUpstream) {
		mem, err := data.NewMemoryConnector(ctx, &lg, "mem-svm-ovr-"+podID, &common.MemoryConnectorConfig{MaxItems: 100, MaxTotalSize: "1MB"})
		require.NoError(t, err)
		hm := &common.HeadMeshConfig{
			Enabled:       &en,
			ObserveOnly:   &off,
			SvmSlots:      &en,
			LeaseTtl:      common.Duration(5 * time.Second),
			FallbackAfter: common.Duration(400 * time.Millisecond),
		}
		if svmShadow {
			hm.SvmSlotsObserveOnly = &en
		}
		reg := data.NewSharedStateRegistryWithConnector(ctx, &lg, &common.SharedStateConfig{
			ClusterKey: "svm-ovr",
			HeadMesh:   hm,
		}, podID, hub.NewConnector(ctx, mem))
		u := &countingSvmUpstream{}
		u.slot.Store(900000)
		p := NewSvmStatePoller("prj", ctx, &lg, u, health.NewTracker(&lg, "prj", time.Minute), reg)
		p.SetDebounceInterval(20 * time.Millisecond)
		return p, u
	}

	pLeader, uLeader := makePoller("leader", false)
	pShadow, uShadow := makePoller("shadow", true)
	time.Sleep(25 * time.Millisecond)

	for round := int64(1); round <= 3; round++ {
		uLeader.slot.Store(900000 + round)
		require.NoError(t, pLeader.Poll(ctx))
		time.Sleep(25 * time.Millisecond)
	}

	require.Eventually(t, func() bool {
		pShadow.slotMeshMu.RLock()
		defer pShadow.slotMeshMu.RUnlock()
		return pShadow.procLeaderRun >= svmMeshTrustRun && pShadow.finLeaderRun >= svmMeshTrustRun
	}, time.Second, 10*time.Millisecond)

	require.Equal(t, int64(0), pShadow.LatestSlot(), "svmSlotsObserveOnly must not mutate local latest slot")
	require.Equal(t, int64(0), pShadow.FinalizedSlot(), "svmSlotsObserveOnly must not mutate local finalized slot")

	beforeCalls := uShadow.getSlotCnt.Load()
	beforeSkip := testutil.ToFloat64(telemetry.CounterHandle(
		telemetry.MetricHeadMeshEventsTotal, "prj", uShadow.NetworkId(), "svm_shadow_follower_skip",
	))
	require.NoError(t, pShadow.Poll(ctx))
	require.Greater(t, uShadow.getSlotCnt.Load(), beforeCalls, "svmSlotsObserveOnly must still run local getSlot poll")
	require.Equal(t, beforeSkip+1, testutil.ToFloat64(telemetry.CounterHandle(
		telemetry.MetricHeadMeshEventsTotal, "prj", uShadow.NetworkId(), "svm_shadow_follower_skip",
	)))
}
