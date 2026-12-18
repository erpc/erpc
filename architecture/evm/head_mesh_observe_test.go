package evm

import (
	"context"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/health"
	"github.com/erpc/erpc/telemetry"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestHeadMesh_ObserveOnlyKeepsLocalPollAndDoesNotMutateHead(t *testing.T) {
	ctx := t.Context()
	hub := data.NewInMemoryHeadMeshHub()
	en := true
	obs := true

	leaderCfg := &common.HeadMeshConfig{
		Enabled:       &en,
		LeaseTtl:      common.Duration(15 * time.Second),
		FallbackAfter: common.Duration(500 * time.Millisecond),
	}
	shadowCfg := &common.HeadMeshConfig{
		Enabled:       &en,
		ObserveOnly:   &obs,
		LeaseTtl:      common.Duration(15 * time.Second),
		FallbackAfter: common.Duration(500 * time.Millisecond),
	}

	// Same upstream endpoint -> identical UniqueUpstreamKey; separate fake counters to track each pod's upstream polls.
	upLeader := newMeshFakeUpstream("rpc-obs", "https://rpc-obs.example", 500)
	upShadow := newMeshFakeUpstream("rpc-obs", "https://rpc-obs.example", 500)
	pLeader, _ := newHeadMeshTestPoller(t, hub, "pod-leader", upLeader, leaderCfg)
	pShadow, inShadow := newHeadMeshTestPoller(t, hub, "pod-shadow", upShadow, shadowCfg)

	// Leader acquires lease and publishes headMeshTrustRun consecutive fresh heads.
	for i := int64(0); i < headMeshTrustRun; i++ {
		upLeader.blockNum.Store(500 + i)
		ans := pLeader.Ask(ctx, common.HeadNeedHash, 10*time.Millisecond, time.Time{}, common.AskPoll)
		require.NoError(t, ans.Err)
		require.Equal(t, common.AskFetched, ans.Outcome)
		time.Sleep(15 * time.Millisecond)
	}

	// Wait for shadow follower to receive leader updates into its observation/trust state.
	require.Eventually(t, func() bool {
		pShadow.headMeshMu.RLock()
		defer pShadow.headMeshMu.RUnlock()
		return pShadow.sharedLeaderRun >= headMeshTrustRun
	}, 2*time.Second, 5*time.Millisecond)

	// 1. ObserveOnly must NOT apply shared peer heads to live intake, replay on BindIntake, or report HeadMeshCovers.
	_, hadObs := inShadow.last()
	require.False(t, hadObs, "observeOnly must not feed shared peer heads into live intake")
	require.False(t, pShadow.HeadMeshCovers(time.Now()), "observeOnly must never report HeadMeshCovers")
	require.Nil(t, pShadow.latestSharedHeader(), "observeOnly must never expose cached peer header to BindIntake replay")

	// Binding a fresh intake after peer heads arrived must not replay them as live votes.
	lateIntake := &recordingIntake{}
	pShadow.BindIntake(lateIntake)
	_, replayed := lateIntake.last()
	require.False(t, replayed, "BindIntake must not replay shadow-mode peer heads as live votes")

	// 2. Ask on the shadow follower must still execute a local upstream poll while incrementing shadow_follower_skip.
	beforeCalls := upShadow.calls.Load()
	beforeShadow := testutil.ToFloat64(telemetry.CounterHandle(
		telemetry.MetricHeadMeshEventsTotal, "test-proj", pShadow.netLabel(), "shadow_follower_skip",
	))
	ansShadow := pShadow.Ask(ctx, common.HeadNeedHash, time.Second, time.Time{}, common.AskPoll)
	require.NoError(t, ansShadow.Err)
	require.Equal(t, common.AskFetched, ansShadow.Outcome)
	require.Greater(t, upShadow.calls.Load(), beforeCalls, "observeOnly follower must still execute local upstream poll")
	afterShadow := testutil.ToFloat64(telemetry.CounterHandle(
		telemetry.MetricHeadMeshEventsTotal, "test-proj", pShadow.netLabel(), "shadow_follower_skip",
	))
	require.Greater(t, afterShadow, beforeShadow, "observeOnly must emit shadow_follower_skip metric")
}

type testDualShadowRegistry struct {
	data.SharedStateRegistry
	primaryHM data.HeadMeshRegistry
	shadowHM  data.HeadMeshRegistry
}

func (w *testDualShadowRegistry) HeadMeshConfig() *common.HeadMeshConfig {
	if w.primaryHM != nil {
		return w.primaryHM.HeadMeshConfig()
	}
	return nil
}

func (w *testDualShadowRegistry) HeadMeshInstanceID() string {
	if w.primaryHM != nil {
		return w.primaryHM.HeadMeshInstanceID()
	}
	return ""
}

func (w *testDualShadowRegistry) GetSharedHead(key string) data.SharedHeadVariable {
	if w.primaryHM != nil {
		return w.primaryHM.GetSharedHead(key)
	}
	return nil
}

func (w *testDualShadowRegistry) ShadowHeadMeshRegistry() data.HeadMeshRegistry {
	return w.shadowHM
}

func TestHeadMesh_DualRunShadowSideBySideWithActivePrimary(t *testing.T) {
	ctx := t.Context()
	lg := zerolog.Nop()
	primaryHub := data.NewInMemoryHeadMeshHub()
	shadowHub := data.NewInMemoryHeadMeshHub()
	en := true
	obs := true

	primaryCfg := &common.HeadMeshConfig{
		Enabled:       &en,
		LeaseTtl:      common.Duration(15 * time.Second),
		FallbackAfter: common.Duration(500 * time.Millisecond),
	}
	shadowCfg := &common.HeadMeshConfig{
		Enabled:       &en,
		ObserveOnly:   &obs,
		LeaseTtl:      common.Duration(15 * time.Second),
		FallbackAfter: common.Duration(500 * time.Millisecond),
	}

	makeDualPoller := func(podID string, up *meshFakeUpstream) (*EvmStatePoller, *recordingIntake) {
		mem1, err := data.NewMemoryConnector(ctx, &lg, "mem-primary-"+podID, &common.MemoryConnectorConfig{MaxItems: 1000, MaxTotalSize: "10MB"})
		require.NoError(t, err)
		mem2, err := data.NewMemoryConnector(ctx, &lg, "mem-shadow-"+podID, &common.MemoryConnectorConfig{MaxItems: 1000, MaxTotalSize: "10MB"})
		require.NoError(t, err)
		primaryReg := data.NewSharedStateRegistryWithConnector(ctx, &lg, &common.SharedStateConfig{
			ClusterKey:      "dual-primary",
			FallbackTimeout: common.Duration(2 * time.Second),
			LockTtl:         common.Duration(5 * time.Second),
			LockMaxWait:     common.Duration(100 * time.Millisecond),
			UpdateMaxWait:   common.Duration(50 * time.Millisecond),
			HeadMesh:        primaryCfg,
		}, podID, primaryHub.NewConnector(ctx, mem1))
		shadowReg := data.NewSharedStateRegistryWithConnector(ctx, &lg, &common.SharedStateConfig{
			ClusterKey:      "dual-shadow",
			FallbackTimeout: common.Duration(2 * time.Second),
			LockTtl:         common.Duration(5 * time.Second),
			LockMaxWait:     common.Duration(100 * time.Millisecond),
			UpdateMaxWait:   common.Duration(50 * time.Millisecond),
			HeadMesh:        shadowCfg,
		}, podID, shadowHub.NewConnector(ctx, mem2))

		wrapped := &testDualShadowRegistry{
			SharedStateRegistry: primaryReg,
			primaryHM:           primaryReg.(data.HeadMeshRegistry),
			shadowHM:            shadowReg.(data.HeadMeshRegistry),
		}
		tracker := health.NewTracker(&lg, "dual-proj", time.Minute)
		up.tracker = tracker
		p := NewEvmStatePoller("dual-proj", ctx, &lg, up, tracker, wrapped)
		p.stateMu.Lock()
		p.debounceInterval = 10 * time.Millisecond
		p.stateMu.Unlock()
		in := &recordingIntake{}
		p.BindIntake(in)
		t.Cleanup(p.Wait)
		return p, in
	}

	upLeader := newMeshFakeUpstream("rpc-dual", "https://rpc-dual.example", 800)
	upFollower := newMeshFakeUpstream("rpc-dual", "https://rpc-dual.example", 800)
	pLeader, _ := makeDualPoller("pod-0", upLeader)
	pFollower, inFollower := makeDualPoller("pod-1", upFollower)

	beforeShadowPub := testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricHeadMeshEventsTotal, "dual-proj", pLeader.netLabel(), "shadow_published"))
	beforeShadowRecv := testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricHeadMeshEventsTotal, "dual-proj", pFollower.netLabel(), "shadow_received"))
	beforeShadowSkip := testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricHeadMeshEventsTotal, "dual-proj", pFollower.netLabel(), "shadow_follower_skip"))
	beforeShadowClock := testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricHeadMeshEventsTotal, "dual-proj", pFollower.netLabel(), "shadow_clock_skip"))

	// Seed follower's local latest block to 799 so block 800+ triggers shadow_peer_ahead / equal comparison.
	pFollower.latestBlockShared.TryUpdateIfStale(ctx, 0, func(context.Context) (int64, error) { return 799, nil })

	// Leader polls headMeshTrustRun blocks; primary Head Mesh delivers live heads AND
	// shadow Head Mesh mirrors every head side-by-side.
	for i := int64(0); i < headMeshTrustRun; i++ {
		upLeader.blockNum.Store(800 + i)
		ans := pLeader.Ask(ctx, common.HeadNeedHash, 10*time.Millisecond, time.Time{}, common.AskPoll)
		require.NoError(t, ans.Err)
		require.Equal(t, common.AskFetched, ans.Outcome)
		time.Sleep(15 * time.Millisecond)
	}

	require.Eventually(t, func() bool {
		pFollower.headMeshMu.RLock()
		run := pFollower.shadowLeaderRun
		pFollower.headMeshMu.RUnlock()
		o, ok := inFollower.last()
		return run >= headMeshTrustRun && ok && o.Header.Cursor().Number == uint64(800+headMeshTrustRun-1)
	}, 2*time.Second, 5*time.Millisecond, "both live primary and side-by-side shadow head mesh must receive leader heads")

	// Live primary Head Mesh still deduplicates follower polls AND reports HeadMeshCovers=true
	// side-effect-free, while HeadMeshSkipClockTurn emits shadow_clock_skip metrics!
	require.True(t, pFollower.HeadMeshCovers(time.Now()), "active primary head mesh must keep covering clock turns")
	require.Equal(t, beforeShadowClock, testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricHeadMeshEventsTotal, "dual-proj", pFollower.netLabel(), "shadow_clock_skip")),
		"HeadMeshCovers must be side-effect-free and not increment shadow_clock_skip")
	require.True(t, pFollower.HeadMeshSkipClockTurn(time.Now()), "HeadMeshSkipClockTurn must report coverage and emit shadow_clock_skip")
	ansFollower := pFollower.Ask(ctx, common.HeadNeedHash, time.Second, time.Time{}, common.AskPoll)
	require.NoError(t, ansFollower.Err)
	require.Equal(t, common.AskSharedFresh, ansFollower.Outcome, "active primary head mesh must keep deduplicating follower polls")
	require.Equal(t, int32(0), upFollower.calls.Load(), "follower must still perform zero upstream RPCs under active primary")

	require.Greater(t, testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricHeadMeshEventsTotal, "dual-proj", pLeader.netLabel(), "shadow_published")), beforeShadowPub)
	require.Greater(t, testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricHeadMeshEventsTotal, "dual-proj", pFollower.netLabel(), "shadow_received")), beforeShadowRecv)
	require.Greater(t, testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricHeadMeshEventsTotal, "dual-proj", pFollower.netLabel(), "shadow_follower_skip")), beforeShadowSkip)
	require.Greater(t, testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricHeadMeshEventsTotal, "dual-proj", pFollower.netLabel(), "shadow_clock_skip")), beforeShadowClock)

	// Verify peer-vs-local head comparison counter fired on shadow arrival.
	ahead := testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricHeadMeshEventsTotal, "dual-proj", pFollower.netLabel(), "shadow_peer_ahead"))
	equal := testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricHeadMeshEventsTotal, "dual-proj", pFollower.netLabel(), "shadow_peer_equal"))
	behind := testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricHeadMeshEventsTotal, "dual-proj", pFollower.netLabel(), "shadow_peer_behind"))
	require.Greater(t, ahead+equal+behind, float64(0), "shadow head arrival must record peer-vs-local freshness comparison")
}

func TestHeadMesh_ObserveOnlyOverDirectTransport(t *testing.T) {
	ctx := t.Context()
	en := true
	obs := true
	const (
		interval      = 100 * time.Millisecond
		fallbackAfter = 60 * time.Millisecond
	)
	activeCfg := &common.HeadMeshConfig{
		Enabled:       &en,
		KeyPrefix:     "obs-direct",
		LeaseTtl:      common.Duration(time.Second),
		FallbackAfter: common.Duration(fallbackAfter),
	}
	obsCfg := &common.HeadMeshConfig{
		Enabled:       &en,
		ObserveOnly:   &obs,
		KeyPrefix:     "obs-direct",
		LeaseTtl:      common.Duration(time.Second),
		FallbackAfter: common.Duration(fallbackAfter),
	}

	makeUp := func() *meshFakeUpstream {
		u := newMeshFakeUpstream("obs-direct-up", "https://obs-direct.example/rpc", 900)
		u.cfg.Evm.StatePollerInterval = common.Duration(interval)
		return u
	}
	pod0 := newDirectHeadMeshPod(t, "obs-dir-0", "obs-dir-cluster", makeUp(), activeCfg)
	pod1 := newDirectHeadMeshPod(t, "obs-dir-1", "obs-dir-cluster", makeUp(), activeCfg)
	connectDirectHeadMeshPods(t, pod0, pod1)

	ranked := podsByHRWRank(t, []*directHeadMeshPod{pod0, pod1})
	rank0, rank1 := ranked[0], ranked[1]
	// Configure rank1 as ObserveOnly so we exercise stateless HRW follower observe-only mode.
	rank1.poller.headMeshCfg = obsCfg

	for i := int64(0); i < headMeshTrustRun; i++ {
		rank0.up.blockNum.Store(900 + i)
		ans := rank0.poller.Ask(ctx, common.HeadNeedHash, 10*time.Millisecond, time.Time{}, common.AskPoll)
		require.NoError(t, ans.Err)
		require.Equal(t, common.AskFetched, ans.Outcome)
		time.Sleep(15 * time.Millisecond)
	}

	require.Eventually(t, func() bool {
		rank1.poller.headMeshMu.RLock()
		defer rank1.poller.headMeshMu.RUnlock()
		return rank1.poller.sharedLeaderRun >= headMeshTrustRun
	}, 2*time.Second, 5*time.Millisecond)

	// ObserveOnly over DirectTransport must not mutate live intake, report HeadMeshCovers,
	// or expose HeadMeshLeaderAt.
	_, hadObs := rank1.intake.last()
	require.False(t, hadObs)
	require.True(t, rank1.poller.HeadMeshLeaderAt().IsZero())

	beforeClockSkip := testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricHeadMeshEventsTotal, "test-proj", rank1.poller.netLabel(), "shadow_clock_skip"))
	require.False(t, rank1.poller.HeadMeshCovers(time.Now()))
	require.Equal(t, beforeClockSkip, testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricHeadMeshEventsTotal, "test-proj", rank1.poller.netLabel(), "shadow_clock_skip")),
		"HeadMeshCovers must not emit shadow_clock_skip")
	require.False(t, rank1.poller.HeadMeshSkipClockTurn(time.Now()))
	require.Equal(t, beforeClockSkip+1, testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricHeadMeshEventsTotal, "test-proj", rank1.poller.netLabel(), "shadow_clock_skip")),
		"HeadMeshSkipClockTurn must emit shadow_clock_skip once in observeOnly mode")

	// AskPoll in observeOnly must still execute local upstream fetch and emit shadow_follower_skip.
	beforeSkip := testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricHeadMeshEventsTotal, "test-proj", rank1.poller.netLabel(), "shadow_follower_skip"))
	ansObs := rank1.poller.Ask(ctx, common.HeadNeedHash, time.Second, time.Time{}, common.AskPoll)
	require.NoError(t, ansObs.Err)
	require.Equal(t, common.AskFetched, ansObs.Outcome)
	require.Equal(t, int32(1), rank1.up.latestCalls.Load())
	require.Greater(t, testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricHeadMeshEventsTotal, "test-proj", rank1.poller.netLabel(), "shadow_follower_skip")), beforeSkip)

	// Even when rank0 stays silent past promoBudget, observeOnly rank1 must NEVER promote as backup.
	time.Sleep(interval + fallbackAfter + 30*time.Millisecond)
	ansAfterSilent := rank1.poller.Ask(ctx, common.HeadNeedHash, interval, time.Time{}, common.AskPoll)
	require.NoError(t, ansAfterSilent.Err)
	require.Equal(t, common.AskFetched, ansAfterSilent.Outcome)
	rank1.poller.headMeshMu.RLock()
	require.Zero(t, rank1.poller.headMeshBackupRank, "observeOnly pod must never promote as backup leader")
	rank1.poller.headMeshMu.RUnlock()
}
