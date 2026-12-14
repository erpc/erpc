package erpc

import (
	"context"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/mesh"
	"github.com/erpc/erpc/mesh/discovery"
	"github.com/erpc/erpc/mesh/transport"
	"github.com/erpc/erpc/mesh/transport/direct"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestDemandMeshHub_WarmsPeerAndSustainsShortCooldownAcrossWindows(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lg := zerolog.Nop()

	discA := discovery.NewStaticDiscoverer(nil)
	discB := discovery.NewStaticDiscoverer(nil)
	trA, err := direct.New(direct.Options{Self: discovery.Peer{ID: "pod-a", Region: "us-east-1"}, Listen: "127.0.0.1:0", Discoverer: discA})
	require.NoError(t, err)
	trB, err := direct.New(direct.Options{Self: discovery.Peer{ID: "pod-b", Region: "us-east-1"}, Listen: "127.0.0.1:0", Discoverer: discB})
	require.NoError(t, err)

	mA, err := mesh.New(mesh.Options{Transport: trA, Logger: &lg})
	require.NoError(t, err)
	mB, err := mesh.New(mesh.Options{Transport: trB, Logger: &lg})
	require.NoError(t, err)
	require.NoError(t, mA.Start(ctx))
	require.NoError(t, mB.Start(ctx))
	defer mA.Close()
	defer mB.Close()

	all := []discovery.Peer{mA.Self(), mB.Self()}
	discA.Update(all)
	discB.Update(all)
	require.Eventually(t, func() bool {
		return len(mA.Peers(transport.ScopeRegion)) == 1 && len(mB.Peers(transport.ScopeRegion)) == 1
	}, time.Second, 5*time.Millisecond)

	hubA := NewDemandMeshHub(ctx, mA)
	hubB := NewDemandMeshHub(ctx, mB)

	// Short pollDemandCooldown (180ms): publish throttle must scale down (< cooldown/3 = 60ms)
	// so steady traffic on Pod A keeps Pod B continuously active across multiple cooldown windows!
	const shortCooldown = 180 * time.Millisecond
	nwActiveA := &Network{
		appCtx:     ctx,
		projectId:  "main",
		networkId:  "evm:1",
		pollDemand: common.NewPollDemand(shortCooldown, nil),
		demandHub:  hubA,
	}
	nwActiveB := &Network{
		appCtx:     ctx,
		projectId:  "main",
		networkId:  "evm:1",
		pollDemand: common.NewPollDemand(shortCooldown, nil),
		demandHub:  hubB,
	}
	nwIdleB := &Network{
		appCtx:     ctx,
		projectId:  "main",
		networkId:  "evm:999",
		pollDemand: common.NewPollDemand(shortCooldown, nil),
		demandHub:  hubB,
	}
	hubA.RegisterNetwork(nwActiveA)
	hubB.RegisterNetwork(nwActiveB)
	hubB.RegisterNetwork(nwIdleB)

	require.False(t, nwActiveB.PollDemandActive())
	require.False(t, nwIdleB.PollDemandActive())

	// 1. Initial client request on Pod A wakes Pod B's evm:1 while evm:999 stays quiet.
	nwActiveA.ClientRequested()
	require.Eventually(t, func() bool {
		return nwActiveB.PollDemandActive()
	}, time.Second, 10*time.Millisecond)
	require.False(t, nwIdleB.PollDemandActive(), "idle network must stay quiet")

	// 2. Sustain traffic on Pod A for 3x shortCooldown (540ms), ticking Pod B every 35ms.
	// Pod B must NEVER go quiet because heartbeats renew every <= 60ms.
	deadline := time.Now().Add(3 * shortCooldown)
	for time.Now().Before(deadline) {
		nwActiveA.ClientRequested()
		time.Sleep(35 * time.Millisecond)
		nwActiveB.pollDemand.Tick(time.Now())
		require.True(t, nwActiveB.PollDemandActive(), "sustained traffic on Pod A must keep Pod B active across cooldown windows")
	}

	// 3. Very short cooldown (10ms) must scale the throttle floor below cooldown (<= 3ms), never 25ms.
	nwTiny := &Network{pollDemand: common.NewPollDemand(10*time.Millisecond, nil)}
	require.Less(t, nwTiny.demandPublishThrottle(), 10*time.Millisecond)
	require.Equal(t, 10*time.Millisecond/3, nwTiny.demandPublishThrottle())
}

func TestNewERPC_StatePollersIndependentEnableFlags(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lg := zerolog.Nop()

	en, off := true, false
	cfg := &common.Config{
		ClusterKey: "flag-wiring",
		Mesh: &common.MeshConfig{
			Enabled:    &en,
			InstanceId: "pod-flags",
			Region:     "us-east-1",
			Listen:     "127.0.0.1:0",
			Discovery:  &common.MeshDiscoveryConfig{Driver: "static"},
			Pipelines: &common.MeshPipelinesConfig{
				StatePollers: &common.MeshStatePollersPipelineConfig{
					Enabled:      &en,
					EvmLatest:    &off,
					EvmFinalized: &en,
					SvmSlots:     &off,
				},
			},
		},
	}
	require.NoError(t, cfg.SetDefaults(nil))

	e, err := NewERPC(ctx, &lg, nil, nil, nil, cfg)
	require.NoError(t, err)
	defer e.PeerMesh().Close()

	hmr, ok := e.projectsRegistry.sharedState.(data.HeadMeshRegistry)
	require.True(t, ok)
	hmCfg := hmr.HeadMeshConfig()
	require.True(t, hmCfg.IsEnabled(), "HeadMesh must stay enabled when any poller pipeline is enabled")
	require.False(t, hmCfg.IsEvmLatestEnabled())
	require.True(t, hmCfg.IsEvmFinalizedEnabled())
	require.False(t, hmCfg.IsSvmSlotsEnabled())
}
