package svm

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
	"github.com/erpc/erpc/mesh/transport/direct"
	"github.com/erpc/erpc/util"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/require"
)

type skipTestSvmUpstream struct {
	*scriptedUpstream
	poller common.SvmStatePoller
}

func (u *skipTestSvmUpstream) Id() string                           { return u.cfg.Id }
func (u *skipTestSvmUpstream) SvmStatePoller() common.SvmStatePoller { return u.poller }

func newWarmRolloutSharedState(t *testing.T) data.SharedStateRegistry {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	cfg := &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: common.DriverMemory,
			Memory: &common.MemoryConnectorConfig{MaxItems: 1000, MaxTotalSize: "1MB"},
		},
		LockMaxWait:     common.Duration(50 * time.Millisecond),
		UpdateMaxWait:   common.Duration(50 * time.Millisecond),
		FallbackTimeout: common.Duration(1 * time.Second),
		LockTtl:         common.Duration(2 * time.Second),
	}
	cfg.SetDefaults("test-warm-rollout")
	ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, cfg)
	require.NoError(t, err)
	return ssr
}

// skipStatePoller stops the poller from sending any background request and keeps
// the upstream strictly slot-unknown and healthy so slot filters never drop it.
func TestSvmStatePollerSkip(t *testing.T) {
	up := newScriptedUpstream()
	up.cfg = &common.UpstreamConfig{
		Id:       "test-poller",
		Type:     common.UpstreamTypeSvm,
		Endpoint: "http://x",
		Svm:      &common.SvmUpstreamConfig{Cluster: "mainnet-beta", SkipStatePoller: util.BoolPtr(true)},
	}
	p := newPollerWithUpstream(t, up)
	require.NoError(t, p.Bootstrap(context.Background()))
	require.NoError(t, p.Poll(context.Background()))

	time.Sleep(6 * DefaultPollInterval)

	for _, key := range []string{"getSlot:processed", "getSlot:finalized", "getHealth", "getMaxShredInsertSlot", "oldestBlock"} {
		require.Zerof(t, up.callCount(key), "a skipped poller must not call %s", key)
	}
	require.Zero(t, p.LatestSlot())
	require.Zero(t, p.FinalizedSlot())
	floor, known := p.FirstAvailableSlot()
	require.False(t, known)
	require.Zero(t, floor)
	require.True(t, p.IsHealthy(), "a never-polled upstream must read healthy")

	// Live-traffic context.slot suggestions must not freeze a positive slot on a
	// skipped poller (which has no background loop to advance it later).
	p.SuggestLatestSlot(12345)
	p.SuggestFinalizedSlot(12300)
	require.Zero(t, p.LatestSlot())
	require.Zero(t, p.FinalizedSlot())
}

// Warm-rollout regression test: deploying skipStatePoller=true over a shared-state
// backend that already holds old pods' slot counters (and receives draining-pod
// counter updates) must not feed frozen slots into health.Tracker or slot filters.
func TestSvmStatePollerSkip_WarmRolloutIgnoresRetainedSharedStateAndStaysSelectable(t *testing.T) {
	runScenario := func(t *testing.T, skip bool) (
		poller *SvmStatePoller,
		tracker *health.Tracker,
		targetUp *skipTestSvmUpstream,
		peerUp *skipTestSvmUpstream,
	) {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)

		ssr := newWarmRolloutSharedState(t)
		tracker = health.NewTracker(&log.Logger, "test", time.Minute)

		targetBase := newScriptedUpstream()
		targetBase.cfg = &common.UpstreamConfig{
			Id:       "onfinality-solana-mainnet",
			Type:     common.UpstreamTypeSvm,
			Endpoint: "http://onfinality.invalid",
			Svm: &common.SvmUpstreamConfig{
				Cluster:         "mainnet-beta",
				SkipStatePoller: util.BoolPtr(skip),
			},
		}
		targetUp = &skipTestSvmUpstream{scriptedUpstream: targetBase}

		peerBase := newScriptedUpstream()
		peerBase.cfg = &common.UpstreamConfig{
			Id:       "quicknode-solana-mainnet",
			Type:     common.UpstreamTypeSvm,
			Endpoint: "http://quicknode.invalid",
			Svm:      &common.SvmUpstreamConfig{Cluster: "mainnet-beta"},
		}
		peerUp = &skipTestSvmUpstream{scriptedUpstream: peerBase}

		peerBase2 := newScriptedUpstream()
		peerBase2.cfg = &common.UpstreamConfig{
			Id:       "alchemy-solana-mainnet",
			Type:     common.UpstreamTypeSvm,
			Endpoint: "http://alchemy.invalid",
			Svm:      &common.SvmUpstreamConfig{Cluster: "mainnet-beta"},
		}
		peerUp2 := &skipTestSvmUpstream{scriptedUpstream: peerBase2}

		// Simulate pre-existing Redis/shared-state counters left behind by old
		// pods before skipStatePoller was enabled.
		key := common.UniqueUpstreamKey(targetUp)
		preLatest := ssr.GetCounterInt64(fmt.Sprintf("svm/latestSlot/%s", key), DefaultToleratedSlotRollback)
		preFinalized := ssr.GetCounterInt64(fmt.Sprintf("svm/finalizedSlot/%s", key), DefaultToleratedSlotRollback)
		preFloor := ssr.GetCounterInt64(fmt.Sprintf("svm/firstAvailableSlot/%s", key), 0)
		now := time.Now()
		require.Equal(t, int64(1000), preLatest.TryUpdate(ctx, 1000, now))
		require.Equal(t, int64(970), preFinalized.TryUpdate(ctx, 970, now))
		require.Equal(t, int64(500), preFloor.TryUpdate(ctx, 500, now))

		// Register method metrics slots in health.Tracker so lag rollups populate.
		tracker.RecordUpstreamRequest(targetUp, "getSignaturesForAddress", common.DataFinalityStateRealtime)
		tracker.RecordUpstreamRequest(peerUp, "getSignaturesForAddress", common.DataFinalityStateRealtime)
		tracker.RecordUpstreamRequest(peerUp2, "getSignaturesForAddress", common.DataFinalityStateRealtime)

		poller = NewSvmStatePoller("test", ctx, &log.Logger, targetUp, tracker, ssr)
		targetUp.poller = poller
		peerPoller := NewSvmStatePoller("test", ctx, &log.Logger, peerUp, tracker, ssr)
		peerUp.poller = peerPoller
		peerPoller2 := NewSvmStatePoller("test", ctx, &log.Logger, peerUp2, tracker, ssr)
		peerUp2.poller = peerPoller2

		// Simulate a draining old pod publishing one final slot update during the
		// rolling update after the new pod constructed its poller.
		preLatest.TryUpdate(ctx, 1005, now.Add(time.Second))
		preFinalized.TryUpdate(ctx, 975, now.Add(time.Second))
		preFloor.TryUpdate(ctx, 510, now.Add(time.Second))

		// Also simulate a lone live-traffic suggestion arriving on the backup.
		poller.SuggestLatestSlot(1006)
		poller.SuggestFinalizedSlot(976)

		// Advance two active peers past the 16-slot lag exclusion threshold so
		// health.Tracker's second-highest network head reaches 1100 (finalized 1070).
		peerPoller.SuggestLatestSlot(1100)
		peerPoller.SuggestFinalizedSlot(1070)
		peerPoller2.SuggestLatestSlot(1100)
		peerPoller2.SuggestFinalizedSlot(1070)

		return poller, tracker, targetUp, peerUp
	}

	t.Run("skipStatePoller true ignores retained and rolling-update slots and stays selectable", func(t *testing.T) {
		poller, tracker, targetUp, peerUp := runScenario(t, true)
		require.NoError(t, poller.Bootstrap(context.Background()))

		require.Zero(t, poller.LatestSlot())
		require.Zero(t, poller.FinalizedSlot())
		floor, known := poller.FirstAvailableSlot()
		require.False(t, known)
		require.Zero(t, floor)

		// health.Tracker must see upsValue<=0 -> BlockHeadLag=0 & FinalizationLag=0
		// at both per-method and wildcard network grains (never tripping blockNumberLagAbove(16)).
		methodMetrics := tracker.GetUpstreamMethodMetrics(targetUp, "getSignaturesForAddress", common.DataFinalityStateAll)
		require.Zero(t, methodMetrics.BlockHeadLag.Load(), "skipped backup must not accrue head lag")
		require.Zero(t, methodMetrics.FinalizationLag.Load(), "skipped backup must not accrue finalization lag")

		wildcardMetrics := tracker.GetUpstreamMethodMetrics(targetUp, "*", common.DataFinalityStateAll)
		require.Zero(t, wildcardMetrics.BlockHeadLag.Load(), "wildcard grain must keep head lag at 0")
		require.Zero(t, wildcardMetrics.FinalizationLag.Load(), "wildcard grain must keep finalization lag at 0")

		// SVM slot filters must keep the skipped backup selectable and unpenalized.
		filtered := FilterByFinalizedSlotLag([]common.Upstream{peerUp, targetUp}, 16, 1070)
		require.Equal(t, []common.Upstream{peerUp, targetUp}, filtered)

		ordered, moved := OrderByMinContextSlot(&fakeNetwork{}, []common.Upstream{targetUp, peerUp}, 1100, false)
		require.Zero(t, moved)
		require.Equal(t, []common.Upstream{targetUp, peerUp}, ordered)
	})

	t.Run("control: skipStatePoller false still restores shared slots and accrues lag when frozen", func(t *testing.T) {
		poller, tracker, targetUp, peerUp := runScenario(t, false)

		require.Equal(t, int64(1006), poller.LatestSlot())
		require.Equal(t, int64(976), poller.FinalizedSlot())
		floor, known := poller.FirstAvailableSlot()
		require.True(t, known)
		require.Equal(t, int64(510), floor)

		methodMetrics := tracker.GetUpstreamMethodMetrics(targetUp, "getSignaturesForAddress", common.DataFinalityStateAll)
		require.Greater(t, methodMetrics.BlockHeadLag.Load(), int64(16), "control non-skipped poller must accrue lag > 16")
		filtered := FilterByFinalizedSlotLag([]common.Upstream{peerUp, targetUp}, 16, 1070)
		require.Equal(t, []common.Upstream{peerUp}, filtered)
	})
}

// Warm-rollout Peer Mesh regression test: a draining polling pod broadcasting
// svmSlot updates over Peer Mesh must not populate a new pod whose upstream has
// skipStatePoller=true.
func TestSvmStatePollerSkip_WarmRolloutIgnoresSlotMeshBroadcast(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lg := zerolog.Nop()

	enabled := true
	makeNode := func(id string) (*mesh.Mesh, *discovery.StaticDiscoverer, data.SharedStateRegistry) {
		disc := discovery.NewStaticDiscoverer(nil)
		tr, err := direct.New(direct.Options{
			Self:           discovery.Peer{ID: id, Region: "eu-central-1"},
			Listen:         "127.0.0.1:0",
			Discoverer:     disc,
			RequestTimeout: 50 * time.Millisecond,
		})
		require.NoError(t, err)
		m, err := mesh.New(mesh.Options{Transport: tr, Logger: &lg})
		require.NoError(t, err)
		require.NoError(t, m.Start(ctx))
		t.Cleanup(func() { _ = m.Close() })

		reg := mesh.NewSharedStateRegistry(ctx, &lg, m, &common.SharedStateConfig{
			ClusterKey: "mesh-skip-test",
			HeadMesh: &common.HeadMeshConfig{
				Enabled:       &enabled,
				SvmSlots:      &enabled,
				LeaseTtl:      common.Duration(5 * time.Second),
				FallbackAfter: common.Duration(250 * time.Millisecond),
			},
		})
		return m, disc, reg
	}

	mOld, dOld, regOld := makeNode("old-pod")
	mNew, dNew, regNew := makeNode("new-pod")
	peers := []discovery.Peer{mOld.Self(), mNew.Self()}
	dOld.Update(peers)
	dNew.Update(peers)

	oldUp := &countingSvmUpstream{}
	oldUp.slot.Store(500000)
	oldPoller := NewSvmStatePoller("prj", ctx, &lg, oldUp, health.NewTracker(&lg, "prj", time.Minute), regOld)

	newUpBase := newScriptedUpstream()
	newUpBase.cfg = &common.UpstreamConfig{
		Id:       "test-poller",
		Type:     common.UpstreamTypeSvm,
		Endpoint: "http://x",
		Svm:      &common.SvmUpstreamConfig{Cluster: "mainnet-beta", SkipStatePoller: util.BoolPtr(true)},
	}
	newUp := &skipTestSvmUpstream{scriptedUpstream: newUpBase}
	require.Equal(t, common.UniqueUpstreamKey(oldUp), common.UniqueUpstreamKey(newUp), "old and new pods must address the same upstream key")
	newTracker := health.NewTracker(&lg, "prj", time.Minute)
	newTracker.RecordUpstreamRequest(newUp, "getSignaturesForAddress", common.DataFinalityStateRealtime)
	newPoller := NewSvmStatePoller("prj", ctx, &lg, newUp, newTracker, regNew)
	newUp.poller = newPoller
	require.Nil(t, newPoller.sharedSlot, "skipped poller must not join SVM slot mesh")

	// Draining old pod polls and broadcasts over the mesh.
	require.NoError(t, oldPoller.Poll(ctx))
	require.Equal(t, int64(500000), oldPoller.LatestSlot())
	time.Sleep(100 * time.Millisecond)

	require.Zero(t, newPoller.LatestSlot())
	require.Zero(t, newPoller.FinalizedSlot())
	floor, known := newPoller.FirstAvailableSlot()
	require.False(t, known)
	require.Zero(t, floor)

	// Advance two distinct active peers on the new pod's tracker so the network
	// head reaches 500200; the skipped upstream must stay at BlockHeadLag=0.
	for _, id := range []string{"active-peer-1", "active-peer-2"} {
		peerBase := newScriptedUpstream()
		peerBase.cfg = &common.UpstreamConfig{
			Id:       id,
			Type:     common.UpstreamTypeSvm,
			Endpoint: "http://" + id + ".invalid",
			Svm:      &common.SvmUpstreamConfig{Cluster: "mainnet-beta"},
		}
		peer := &skipTestSvmUpstream{scriptedUpstream: peerBase}
		newTracker.RecordUpstreamRequest(peer, "getSignaturesForAddress", common.DataFinalityStateRealtime)
		newTracker.SetLatestBlockNumber(peer, 500200, 0)
	}
	require.Zero(t, newTracker.GetUpstreamMethodMetrics(newUp, "getSignaturesForAddress", common.DataFinalityStateAll).BlockHeadLag.Load())
	require.Zero(t, newTracker.GetUpstreamMethodMetrics(newUp, "*", common.DataFinalityStateAll).BlockHeadLag.Load())
}

// The control: without the option the same upstream is polled.
func TestSvmStatePollerPollsByDefault(t *testing.T) {
	up := newScriptedUpstream()
	up.script("getHealth", []byte(`"ok"`))
	up.script("getSlot:processed", []byte(`100`))
	up.script("getSlot:finalized", []byte(`90`))
	up.script("getMaxShredInsertSlot", []byte(`100`))
	up.script("oldestBlock", []byte(`[1]`))
	p := newPollerWithUpstream(t, up)
	require.NoError(t, p.Bootstrap(context.Background()))

	require.Eventually(t, func() bool { return up.callCount("getSlot:processed") > 0 },
		3*time.Second, 20*time.Millisecond, "an enabled poller must issue getSlot")
}

func TestSvmSkipStatePollerInheritsFromUpstreamDefaults(t *testing.T) {
	u := &common.UpstreamConfig{Svm: &common.SvmUpstreamConfig{Cluster: "mainnet-beta"}}
	require.NoError(t, u.ApplyDefaults(&common.UpstreamConfig{Svm: &common.SvmUpstreamConfig{SkipStatePoller: util.BoolPtr(true)}}))
	require.True(t, *u.Svm.SkipStatePoller)
}
