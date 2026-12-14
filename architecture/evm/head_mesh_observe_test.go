package evm

import (
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/telemetry"
	"github.com/prometheus/client_golang/prometheus/testutil"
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
