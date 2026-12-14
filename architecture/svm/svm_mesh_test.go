package svm

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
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
	slot        atomic.Int64
	getSlotCnt  atomic.Int32
}

func (u *countingSvmUpstream) Forward(_ context.Context, req *common.NormalizedRequest, _ bool, _ bool) (*common.NormalizedResponse, error) {
	jrq, err := req.JsonRpcRequest()
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(jrq.Method, "getSlot") {
		u.getSlotCnt.Add(1)
		s := u.slot.Load()
		return common.NewNormalizedResponse().WithJsonRpcResponse(
			common.MustNewJsonRpcResponseFromBytes([]byte("1"), []byte(fmt.Sprintf("%d", s)), nil),
		), nil
	}
	if strings.EqualFold(jrq.Method, "getMaxShredInsertSlot") {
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

	// ObserveOnly shadow mode emits svm_shadow_follower_skip without skipping local getSlot polls.
	followerIdx := (leaderIdx + 1) % n
	observe := true
	pollers[followerIdx].slotMeshCfg.ObserveOnly = &observe
	beforeShadowCalls := ups[followerIdx].getSlotCnt.Load()
	beforeShadowMetric := testutil.ToFloat64(telemetry.CounterHandle(
		telemetry.MetricHeadMeshEventsTotal, "prj", ups[followerIdx].NetworkId(), "svm_shadow_follower_skip",
	))
	time.Sleep(25 * time.Millisecond)
	require.NoError(t, pollers[followerIdx].Poll(ctx))
	require.Greater(t, ups[followerIdx].getSlotCnt.Load(), beforeShadowCalls, "observeOnly must still run local getSlot poll")
	require.Equal(t, beforeShadowMetric+1, testutil.ToFloat64(telemetry.CounterHandle(
		telemetry.MetricHeadMeshEventsTotal, "prj", ups[followerIdx].NetworkId(), "svm_shadow_follower_skip",
	)))
	pollers[followerIdx].slotMeshCfg.ObserveOnly = nil

	// If leader goes silent past DefaultPollInterval (400ms) + FallbackAfter (250ms),
	// follower automatically falls back to local getSlot polling.
	time.Sleep(720 * time.Millisecond)
	ups[followerIdx].slot.Store(500100)
	before := ups[followerIdx].getSlotCnt.Load()
	require.NoError(t, pollers[followerIdx].Poll(ctx))
	require.Greater(t, ups[followerIdx].getSlotCnt.Load(), before, "follower must resume local getSlot polling when leader stops")
}
