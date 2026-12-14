package erpc

import (
	"context"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/mesh"
	"github.com/erpc/erpc/mesh/discovery"
	"github.com/erpc/erpc/mesh/transport"
	"github.com/erpc/erpc/mesh/transport/direct"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestDemandMeshHub_WarmsPeerWithoutWakingIdleNetwork(t *testing.T) {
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

	hubA := NewDemandMeshHub(mA)
	hubB := NewDemandMeshHub(mB)

	nwActiveA := &Network{
		appCtx:     ctx,
		projectId:  "main",
		networkId:  "evm:1",
		pollDemand: common.NewPollDemand(time.Hour, nil),
		demandHub:  hubA,
	}
	nwActiveB := &Network{
		appCtx:     ctx,
		projectId:  "main",
		networkId:  "evm:1",
		pollDemand: common.NewPollDemand(time.Hour, nil),
		demandHub:  hubB,
	}
	nwIdleB := &Network{
		appCtx:     ctx,
		projectId:  "main",
		networkId:  "evm:999",
		pollDemand: common.NewPollDemand(time.Hour, nil),
		demandHub:  hubB,
	}
	hubA.RegisterNetwork(nwActiveA)
	hubB.RegisterNetwork(nwActiveB)
	hubB.RegisterNetwork(nwIdleB)

	require.False(t, nwActiveB.PollDemandActive())
	require.False(t, nwIdleB.PollDemandActive())

	// Client request on Pod A wakes Pod B's evm:1 via mesh heartbeat while evm:999 stays quiet.
	nwActiveA.ClientRequested()
	require.Eventually(t, func() bool {
		return nwActiveB.PollDemandActive()
	}, time.Second, 10*time.Millisecond)
	require.False(t, nwIdleB.PollDemandActive(), "idle network must stay quiet")
}
