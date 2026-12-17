package erpc

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/mesh/transport"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestNewERPC_ActivePeerMeshHeadMeshPreservesPrimarySharedStateCountersAndBudgets(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lg := zerolog.Nop()

	// Primary durable sharedState with explicit timing budgets and pre-existing counter (e.g. operator cordon).
	primaryCfg := &common.SharedStateConfig{
		ClusterKey:    "durable-primary",
		LockTtl:       common.Duration(30 * time.Second),
		LockMaxWait:   common.Duration(200 * time.Millisecond),
		UpdateMaxWait: common.Duration(2 * time.Second),
		Connector: &common.ConnectorConfig{
			Driver: "memory",
			Memory: &common.MemoryConnectorConfig{MaxItems: 1000, MaxTotalSize: "10MB"},
		},
	}
	require.NoError(t, primaryCfg.SetDefaults(primaryCfg.ClusterKey))
	primaryReg, err := data.NewSharedStateRegistry(ctx, &lg, primaryCfg)
	require.NoError(t, err)
	cordonKey := "v2/operatorCordon/main/up-1"
	primaryCordon := primaryReg.GetCounterInt64(cordonKey, 0)
	primaryCordon.TryUpdate(ctx, 1700000000, time.Now())
	require.Equal(t, int64(1700000000), primaryCordon.GetValue())

	enabled := true
	observeOnly := false
	evmLatest := true
	makeCfg := func(instanceID string, staticPeers []*common.MeshStaticPeer) *common.Config {
		cfg := &common.Config{
			ClusterKey: "edge-test",
			Mesh: &common.MeshConfig{
				Enabled:    &enabled,
				InstanceId: instanceID,
				Region:     "us-east-1",
				Listen:     "127.0.0.1:0",
				Discovery: &common.MeshDiscoveryConfig{
					Driver: "static",
				},
				Transport: &common.MeshTransportConfig{
					Driver: "direct",
				},
				Pipelines: &common.MeshPipelinesConfig{
					StatePollers: &common.MeshStatePollersPipelineConfig{
						Enabled:     &enabled,
						ObserveOnly: &observeOnly,
						EvmLatest:   &evmLatest,
					},
				},
			},
			Projects: []*common.ProjectConfig{{Id: "main"}},
		}
		if len(staticPeers) > 0 {
			cfg.Mesh.Discovery.Static = &common.MeshStaticDiscovery{Peers: staticPeers}
		}
		return cfg
	}

	instA, err := NewERPC(ctx, &lg, primaryReg, nil, nil, makeCfg("active-hm-a", nil))
	require.NoError(t, err)
	require.NotNil(t, instA.PeerMesh())

	selfA := instA.PeerMesh().Self()
	instB, err := NewERPC(ctx, &lg, primaryReg, nil, nil, makeCfg("active-hm-b", []*common.MeshStaticPeer{
		{ID: selfA.ID, Addr: selfA.Addr, Region: "us-east-1"},
	}))
	require.NoError(t, err)
	require.NotNil(t, instB.PeerMesh())

	require.Eventually(t, func() bool {
		return len(instB.PeerMesh().Peers(transport.ScopeRegion)) == 1
	}, 2*time.Second, 10*time.Millisecond)

	// 1. Primary SharedState budgets and existing durable counters (e.g. operator cordons) are preserved.
	ssrA := instA.projectsRegistry.sharedState
	require.Equal(t, 2*time.Second, ssrA.GetUpdateMaxWait())
	require.Equal(t, 30*time.Second, ssrA.GetLockTtl())
	require.Equal(t, int64(1700000000), ssrA.GetCounterInt64(cordonKey, 0).GetValue())

	// 2. Active HeadMesh routes through Peer Mesh (observeOnly=false), NOT shadow wrapper.
	_, isShadow := ssrA.(data.ShadowHeadMeshProvider)
	require.False(t, isShadow, "active mode must not expose ShadowHeadMeshProvider")
	hmrA, ok := ssrA.(data.HeadMeshRegistry)
	require.True(t, ok)
	require.Equal(t, "active-hm-a", hmrA.HeadMeshInstanceID())
	require.False(t, hmrA.HeadMeshConfig().IsObserveOnly())

	hmrB, ok := instB.projectsRegistry.sharedState.(data.HeadMeshRegistry)
	require.True(t, ok)
	require.Equal(t, "active-hm-b", hmrB.HeadMeshInstanceID())

	// 3. Head broadcast from pod B (which discovered pod A) reaches pod A over direct HTTP/2 Peer Mesh.
	headA := hmrA.GetSharedHead("latestHead/up-1")
	headB := hmrB.GetSharedHead("latestHead/up-1")
	received := make(chan int64, 4)
	headA.OnHeader(func(st data.SharedHeadState) {
		received <- st.Number
	})
	require.Eventually(t, func() bool {
		nowNs := time.Now().UnixNano()
		headB.Publish(ctx, data.SharedHeadState{
			Number:    424242,
			Hash:      "0xabc",
			RawHeader: json.RawMessage(`{"number":"0x67932"}`),
			SentAt:    nowNs,
			RecvAt:    nowNs,
			UpdatedBy: "active-hm-b",
			Leader:    true,
		}, time.Minute)
		select {
		case n := <-received:
			return n == 424242
		case <-time.After(25 * time.Millisecond):
			return false
		}
	}, 2*time.Second, 25*time.Millisecond, "pod A must receive active head mesh broadcast from pod B over peer mesh")
}
