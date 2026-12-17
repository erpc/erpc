package erpc

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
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

	// 4. Open local tap holds demand on Pod A WITHOUT any ClientRequested() calls:
	// Pod A must renew regional heartbeats while the tap stays open (keeping Pod B awake
	// across cooldown windows), and once Pod A closes the tap, Pod B must go idle again.
	time.Sleep(shortCooldown + 30*time.Millisecond)
	nwActiveB.pollDemand.Tick(time.Now())
	require.False(t, nwActiveB.PollDemandActive(), "Pod B must go quiet before tap renewal test")

	nwActiveA.pollDemand.Hold(func() bool { return true })
	nwActiveA.notifyLocalTapDemand()
	require.Eventually(t, func() bool {
		return nwActiveB.PollDemandActive()
	}, time.Second, 10*time.Millisecond, "opening a local tap on Pod A must wake sibling Pod B")

	tapDeadline := time.Now().Add(2*shortCooldown + 40*time.Millisecond)
	for time.Now().Before(tapDeadline) {
		time.Sleep(35 * time.Millisecond)
		nwActiveB.pollDemand.Tick(time.Now())
		require.True(t, nwActiveB.PollDemandActive(), "held local tap on Pod A must sustain Pod B beyond cooldown with zero JSON-RPC requests")
	}

	// Closing the local tap stops renewal; Pod B must go quiet after shortCooldown!
	nwActiveA.pollDemand.Hold(func() bool { return false })
	require.Eventually(t, func() bool {
		nwActiveB.pollDemand.Tick(time.Now())
		return !nwActiveB.PollDemandActive()
	}, time.Second, 20*time.Millisecond, "Pod B must return to idle after Pod A closes its local tap")
}

func TestDemandMeshHub_ReceiverWithFollowEnabledReturnsToIdle(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lg := zerolog.Nop()

	upsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":"0x1"}`)
	}))
	defer upsSrv.Close()

	en := true
	const shortCooldown = 140 * time.Millisecond
	cfg := &common.Config{
		Projects: []*common.ProjectConfig{{
			Id: "main",
			Networks: []*common.NetworkConfig{{
				Architecture:       common.ArchitectureEvm,
				PollDemandCooldown: common.Duration(shortCooldown),
				Evm:                &common.EvmNetworkConfig{ChainId: 1},
				Integrity: &common.IntegrityConfig{
					IntegritySettings: common.IntegritySettings{
						Follow: &common.IntegrityFollowConfig{Enabled: &en},
					},
				},
			}},
			Upstreams: []*common.UpstreamConfig{{
				Id:       "rpc1",
				Endpoint: upsSrv.URL,
				Evm:      &common.EvmUpstreamConfig{ChainId: 1, StatePollerInterval: common.Duration(time.Hour)},
			}},
		}},
	}
	require.NoError(t, cfg.SetDefaults(nil))
	e, err := NewERPC(ctx, &lg, nil, nil, nil, cfg)
	require.NoError(t, err)
	e.Bootstrap(ctx)

	var nw *Network
	require.Eventually(t, func() bool {
		var gerr error
		nw, gerr = e.GetNetwork(ctx, "main", "evm:1")
		return gerr == nil && nw != nil && nw.pollDemand != nil
	}, 3*time.Second, 20*time.Millisecond)

	// Delivering a remote heartbeat wakes pollDemand without starting a permanent
	// ChainTracker.follow tap, so the receiver goes idle again after shortCooldown!
	nw.applyRemoteDemand()
	require.True(t, nw.PollDemandActive())
	require.False(t, nw.pollDemand.Held(), "remote demand heartbeat must not hold a permanent local follow tap")
	require.Eventually(t, func() bool {
		nw.pollDemand.Tick(time.Now())
		return !nw.PollDemandActive()
	}, time.Second, 20*time.Millisecond, "receiver with integrity.follow enabled must return to idle after remote demand stops")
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
					Enabled:                 &en,
					ObserveOnly:             &off,
					EvmLatest:               &off,
					EvmFinalized:            &en,
					EvmFinalizedObserveOnly: &en,
					SvmSlots:                &off,
					SvmSlotsObserveOnly:     &en,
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
	require.False(t, hmCfg.IsObserveOnly())
	require.True(t, hmCfg.IsEvmFinalizedObserveOnly())
	require.True(t, hmCfg.IsSvmSlotsObserveOnly())
	require.False(t, hmCfg.IsEvmLatestEnabled())
	require.True(t, hmCfg.IsEvmFinalizedEnabled())
	require.False(t, hmCfg.IsSvmSlotsEnabled())

	// Legacy database.sharedState.headMesh: {enabled: true} without top-level mesh
	// must keep evmLatest enabled while leaving evmFinalized and svmSlots OFF.
	legacyCfg := &common.Config{
		ClusterKey: "legacy-hm",
		Database: &common.DatabaseConfig{
			SharedState: &common.SharedStateConfig{
				ClusterKey: "legacy-hm",
				HeadMesh:   &common.HeadMeshConfig{Enabled: &en},
			},
		},
	}
	require.NoError(t, legacyCfg.SetDefaults(nil))
	require.True(t, legacyCfg.Database.SharedState.HeadMesh.IsEvmLatestEnabled())
	require.False(t, legacyCfg.Database.SharedState.HeadMesh.IsEvmFinalizedEnabled(), "legacy headMesh must not opt into evmFinalized on upgrade")
	require.False(t, legacyCfg.Database.SharedState.HeadMesh.IsSvmSlotsEnabled(), "legacy headMesh must not opt into svmSlots on upgrade")
}
