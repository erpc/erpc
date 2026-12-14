package erpc

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/mesh"
	"github.com/erpc/erpc/mesh/discovery"
	"github.com/erpc/erpc/mesh/transport"
	"github.com/erpc/erpc/mesh/transport/direct"
	redistransport "github.com/erpc/erpc/mesh/transport/redis"
	"github.com/erpc/erpc/telemetry"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestHealthMeshHub_ColdWarmupAntiPoisoningAndExpiry(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lg := zerolog.Nop()

	upsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":"0x1"}`)
	}))
	defer upsSrv.Close()

	// Spin up 3 direct HTTP/2 mesh nodes + 3 ProjectsRegistries with real trackers & upstreams.
	const n = 3
	meshes := make([]*mesh.Mesh, n)
	discs := make([]*discovery.StaticDiscoverer, n)
	erpcs := make([]*ERPC, n)
	hubs := make([]*HealthMeshHub, n)
	nws := make([]*Network, n)

	for i := 0; i < n; i++ {
		discs[i] = discovery.NewStaticDiscoverer(nil)
		tr, err := direct.New(direct.Options{
			Self:       discovery.Peer{ID: fmt.Sprintf("pod-%d", i), Region: "us-east-1"},
			Listen:     "127.0.0.1:0",
			Discoverer: discs[i],
		})
		require.NoError(t, err)
		m, err := mesh.New(mesh.Options{Transport: tr, Logger: &lg})
		require.NoError(t, err)
		require.NoError(t, m.Start(ctx))
		meshes[i] = m

		cfg := &common.Config{
			Projects: []*common.ProjectConfig{{
				Id: "main",
				Networks: []*common.NetworkConfig{{
					Architecture: common.ArchitectureEvm,
					Evm:          &common.EvmNetworkConfig{ChainId: 1},
				}},
				Upstreams: []*common.UpstreamConfig{
					{Id: "rpc-bad", Endpoint: upsSrv.URL, Evm: &common.EvmUpstreamConfig{ChainId: 1, StatePollerInterval: common.Duration(time.Hour)}},
					{Id: "rpc-good", Endpoint: upsSrv.URL, Evm: &common.EvmUpstreamConfig{ChainId: 1, StatePollerInterval: common.Duration(time.Hour)}},
					{Id: "rpc-warm", Endpoint: upsSrv.URL, Evm: &common.EvmUpstreamConfig{ChainId: 1, StatePollerInterval: common.Duration(time.Hour)}},
				},
			}},
		}
		require.NoError(t, cfg.SetDefaults(nil))
		e, err := NewERPC(ctx, &lg, nil, nil, nil, cfg)
		require.NoError(t, err)
		e.Bootstrap(ctx)
		erpcs[i] = e

		h := NewHealthMeshHub(ctx, m, &common.MeshHealthHintsPipelineConfig{
			PublishInterval: common.Duration(100 * time.Millisecond),
			CordonTtl:       common.Duration(350 * time.Millisecond),
			MinPeerQuorum:   2,
		})
		hubs[i] = h

		pp, err := e.GetProject("main")
		require.NoError(t, err)
		h.RegisterProject(pp)

		require.Eventually(t, func() bool {
			nw, gerr := e.GetNetwork(ctx, "main", "evm:1")
			if gerr != nil || nw == nil {
				return false
			}
			nws[i] = nw
			return len(pp.upstreamsRegistry.GetAllUpstreams()) == 3
		}, 3*time.Second, 20*time.Millisecond)
		nws[i].healthHub = h
		h.RegisterNetwork(nws[i])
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

	pp0, _ := erpcs[0].GetProject("main")
	pp1, _ := erpcs[1].GetProject("main")
	pp2, _ := erpcs[2].GetProject("main")
	tr0 := pp0.networksRegistry.metricsTracker
	tr1 := pp1.networksRegistry.metricsTracker
	tr2 := pp2.networksRegistry.metricsTracker

	upBad0 := findUpstreamByID(pp0, "rpc-bad")
	upBad1 := findUpstreamByID(pp1, "rpc-bad")
	upGood0 := findUpstreamByID(pp0, "rpc-good")
	upGood1 := findUpstreamByID(pp1, "rpc-good")
	upWarm0 := findUpstreamByID(pp0, "rpc-warm")
	upWarm1 := findUpstreamByID(pp1, "rpc-warm")
	upWarm2 := findUpstreamByID(pp2, "rpc-warm")

	// 1. Cold-pod warmup: Pod 0 cordons rpc-bad and learns eth_getLogs cap 500.
	// Cold Pod 1 (zero local traffic to rpc-bad) warms up immediately!
	tr0.CordonClass(upBad0, "*", "dead-poller", common.CordonClassAvailability)
	nws[0].NoteGetLogsRangeLimit("rpc-bad", 500)

	require.Eventually(t, func() bool {
		return tr1.IsCordoned(upBad1, "*") && nws[1].LearnedGetLogsMaxRange("rpc-bad") == 500
	}, time.Second, 15*time.Millisecond, "cold pod must inherit availability cordon and learned getLogs cap")

	// 2. Anti-poisoning #1 (local fresh proof wins):
	// Pod 0 claims rpc-good is cordoned, then Pod 1 observes a fresher local success -> Pod 1 ignores Pod 0!
	staleTs := time.Now().Add(-50 * time.Millisecond).UnixMilli()
	tr1.RecordUpstreamDuration(upGood1, "eth_call", 5*time.Millisecond, true, "", common.DataFinalityStateUnfinalized, "")
	hubs[1].handleBatch("pod-0", healthHintBatch{
		ProjectId: "main",
		Cordons: []cordonHintItem{{
			UpstreamId:  upGood0.Id(),
			UpstreamKey: common.UniqueUpstreamKey(upGood0),
			Method:      "*",
			Class:       common.CordonClassAvailability,
			Reason:      "partitioned-peer-false-alarm",
			SetAtMs:     staleTs,
			Active:      true,
		}},
	})
	require.False(t, tr1.IsCordoned(upGood1, "*"), "local fresh success must override peer cordon hint")

	// 3. Anti-poisoning #2 (warm pod requires quorum=2):
	// Pod 1 had a local success on rpc-warm 20ms ago.
	tr1.RecordUpstreamDuration(upWarm1, "eth_call", 5*time.Millisecond, true, "", common.DataFinalityStateUnfinalized, "")
	time.Sleep(15 * time.Millisecond)

	// Single peer (Pod 0) cordons rpc-warm -> warm Pod 1 MUST NOT cordon yet (quorum=2)!
	tr0.CordonClass(upWarm0, "*", "single-peer-error", common.CordonClassAvailability)
	time.Sleep(120 * time.Millisecond)
	require.False(t, tr1.IsCordoned(upWarm1, "*"), "1 peer must not cordon an upstream on a warm pod when quorum=2")

	// Second distinct peer (Pod 2) agrees -> now quorum=2 is met and Pod 1 applies advisory cordon!
	tr2.CordonClass(upWarm2, "*", "second-peer-error", common.CordonClassAvailability)
	require.Eventually(t, func() bool {
		return tr1.IsCordoned(upWarm1, "*")
	}, time.Second, 15*time.Millisecond, "2 agreeing peers must meet quorum=2 on warm pod")

	// 4. Automatic TTL expiry: clear Pod 0's local cordon on rpc-bad (stopping periodic refresh)
	// and verify Pod 1's advisory mesh-hint cordon expires automatically!
	tr0.UncordonClass(upBad0, "*", "recovered", common.CordonClassAvailability)
	require.Eventually(t, func() bool {
		return !tr1.IsCordoned(upBad1, "*")
	}, time.Second, 20*time.Millisecond, "advisory mesh-hint cordon must lift on uncordon / TTL expiry")

	// 5. Unknown cordon class (e.g. "future-unknown" or operator) MUST be rejected at the mesh boundary.
	hubs[1].handleBatch("pod-0", healthHintBatch{
		ProjectId: "main",
		Cordons: []cordonHintItem{
			{
				UpstreamId:   upBad0.Id(),
				UpstreamKey:  common.UniqueUpstreamKey(upBad0),
				Method:       "*",
				Class:        common.CordonClass("future-unknown"),
				Reason:       "unknown-future-class",
				SetAtMs:      time.Now().UnixMilli(),
				ObservedAtMs: time.Now().UnixMilli(),
				Active:       true,
			},
			{
				UpstreamId:   upBad0.Id(),
				UpstreamKey:  common.UniqueUpstreamKey(upBad0),
				Method:       "*",
				Class:        common.CordonClassOperator,
				Reason:       "operator-override",
				SetAtMs:      time.Now().UnixMilli(),
				ObservedAtMs: time.Now().UnixMilli(),
				Active:       true,
			},
		},
	})
	require.False(t, tr1.IsCordoned(upBad1, "*"), "unknown or operator cordon class must leave cordon mask unchanged")

	// 6. Long-running active cordon (SetAtMs older than cordonTtl, fresh ObservedAtMs) warms up a cold peer.
	cfgCold := &common.Config{
		Projects: []*common.ProjectConfig{{
			Id: "main",
			Networks: []*common.NetworkConfig{{
				Architecture: common.ArchitectureEvm,
				Evm:          &common.EvmNetworkConfig{ChainId: 1},
			}},
			Upstreams: []*common.UpstreamConfig{
				{Id: "rpc-bad", Endpoint: upsSrv.URL, Evm: &common.EvmUpstreamConfig{ChainId: 1, StatePollerInterval: common.Duration(time.Hour)}},
			},
		}},
	}
	require.NoError(t, cfgCold.SetDefaults(nil))
	eCold, err := NewERPC(ctx, &lg, nil, nil, nil, cfgCold)
	require.NoError(t, err)
	eCold.Bootstrap(ctx)
	ppCold, err := eCold.GetProject("main")
	require.NoError(t, err)
	var upBadCold common.Upstream
	require.Eventually(t, func() bool {
		upBadCold = findUpstreamByID(ppCold, "rpc-bad")
		return upBadCold != nil
	}, 2*time.Second, 15*time.Millisecond)
	trCold := ppCold.networksRegistry.metricsTracker

	hubCold := NewHealthMeshHub(ctx, meshes[1], &common.MeshHealthHintsPipelineConfig{
		PublishInterval: common.Duration(time.Hour),
		CordonTtl:       common.Duration(120 * time.Millisecond),
		MinPeerQuorum:   2,
	})
	hubCold.RegisterProject(ppCold)
	coldNow := time.Now()
	hubCold.handleBatchAt("pod-0", healthHintBatch{
		ProjectId: "main",
		Cordons: []cordonHintItem{{
			UpstreamId:   upBadCold.Id(),
			UpstreamKey:  common.UniqueUpstreamKey(upBadCold),
			Method:       "*",
			Class:        common.CordonClassAvailability,
			Reason:       "long-running-outage",
			SetAtMs:      coldNow.Add(-160 * time.Millisecond).UnixMilli(),
			ObservedAtMs: coldNow.UnixMilli(),
			Active:       true,
		}},
	}, coldNow, func(string) int64 { return 0 })
	require.True(t, trCold.IsCordoned(upBadCold, "*"), "cold peer must learn long-running cordon via fresh ObservedAtMs")

	// 7. Late-joining peer: Pod 2 starts seeing snapshots AFTER Pod 0 learned rpc-good=400 locally.
	// Reset Pod 2's cap to 0, learn locally on Pod 0, then wait for Pod 0's periodic snapshot to warm Pod 2.
	nws[0].NoteGetLogsRangeLimit("rpc-good", 400)
	time.Sleep(25 * time.Millisecond)
	nws[2].getLogsMaxRange.mu.Lock()
	delete(nws[2].getLogsMaxRange.limits, "rpc-good")
	nws[2].getLogsMaxRange.mu.Unlock()
	require.Equal(t, int64(0), nws[2].LearnedGetLogsMaxRange("rpc-good"))

	require.Eventually(t, func() bool {
		return nws[2].LearnedGetLogsMaxRange("rpc-good") == 400
	}, time.Second, 20*time.Millisecond, "periodic snapshot must warm late-joining peer with locally learned range caps")
}

func newIsolatedHealthTestNode(t *testing.T, ctx context.Context, peerID string, hubCfg *common.MeshHealthHintsPipelineConfig) (*HealthMeshHub, *PreparedProject, *Network, common.Upstream, common.Upstream) {
	t.Helper()
	lg := zerolog.Nop()
	upsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":"0x1"}`)
	}))
	t.Cleanup(upsSrv.Close)

	disc := discovery.NewStaticDiscoverer(nil)
	tr, err := direct.New(direct.Options{
		Self:       discovery.Peer{ID: peerID, Region: "us-east-1"},
		Listen:     "127.0.0.1:0",
		Discoverer: disc,
	})
	require.NoError(t, err)
	m, err := mesh.New(mesh.Options{Transport: tr, Logger: &lg})
	require.NoError(t, err)
	require.NoError(t, m.Start(ctx))
	t.Cleanup(func() { _ = m.Close() })

	cfg := &common.Config{
		Projects: []*common.ProjectConfig{{
			Id: "main",
			Networks: []*common.NetworkConfig{{
				Architecture: common.ArchitectureEvm,
				Evm:          &common.EvmNetworkConfig{ChainId: 1},
			}},
			Upstreams: []*common.UpstreamConfig{
				{Id: "rpc-a", Endpoint: upsSrv.URL, Evm: &common.EvmUpstreamConfig{ChainId: 1, StatePollerInterval: common.Duration(time.Hour)}},
				{Id: "rpc-b", Endpoint: upsSrv.URL, Evm: &common.EvmUpstreamConfig{ChainId: 1, StatePollerInterval: common.Duration(time.Hour)}},
			},
		}},
	}
	require.NoError(t, cfg.SetDefaults(nil))
	e, err := NewERPC(ctx, &lg, nil, nil, nil, cfg)
	require.NoError(t, err)
	e.Bootstrap(ctx)

	hub := NewHealthMeshHub(ctx, m, hubCfg)
	pp, err := e.GetProject("main")
	require.NoError(t, err)
	hub.RegisterProject(pp)

	var nw *Network
	require.Eventually(t, func() bool {
		var gerr error
		nw, gerr = e.GetNetwork(ctx, "main", "evm:1")
		return gerr == nil && nw != nil && len(pp.upstreamsRegistry.GetAllUpstreams()) == 2
	}, 3*time.Second, 15*time.Millisecond)
	nw.healthHub = hub
	hub.RegisterNetwork(nw)

	return hub, pp, nw, findUpstreamByID(pp, "rpc-a"), findUpstreamByID(pp, "rpc-b")
}

func TestHealthMeshHub_ObserveOnlyShadowDoesNotMutate(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	trueVal := true
	hub, pp, nw, upA, _ := newIsolatedHealthTestNode(t, ctx, "shadow-pod", &common.MeshHealthHintsPipelineConfig{
		PublishInterval: common.Duration(time.Hour),
		CordonTtl:       common.Duration(time.Minute),
		MinPeerQuorum:   2,
		ObserveOnly:     &trueVal,
	})
	tr := pp.networksRegistry.metricsTracker

	beforeCordonShadow := testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "cordon", "shadow_would_apply"))
	beforeRangeShadow := testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "getlogs_range", "shadow_would_apply"))

	shadowNow := time.Now()
	hub.handleBatchAt("pod-0", healthHintBatch{
		ProjectId: "main",
		Ranges: []rangeLimitHintItem{{
			NetworkId:   "evm:1",
			UpstreamId:  "rpc-a",
			UpstreamKey: common.UniqueUpstreamKey(upA),
			MaxBlocks:   250,
		}},
		Cordons: []cordonHintItem{{
			UpstreamId:   upA.Id(),
			UpstreamKey:  common.UniqueUpstreamKey(upA),
			Method:       "*",
			Class:        common.CordonClassAvailability,
			Reason:       "shadow-test",
			SetAtMs:      shadowNow.UnixMilli(),
			ObservedAtMs: shadowNow.UnixMilli(),
			Active:       true,
		}},
	}, shadowNow, func(string) int64 { return 0 })

	require.False(t, tr.IsCordoned(upA, "*"), "observeOnly must not apply cordon locally")
	require.Equal(t, int64(0), nw.LearnedGetLogsMaxRange("rpc-a"), "observeOnly must not mutate local range cap")
	require.Equal(t, beforeCordonShadow+1, testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "cordon", "shadow_would_apply")))
	require.Equal(t, beforeRangeShadow+1, testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "getlogs_range", "shadow_would_apply")))
}

func TestHealthMeshHub_LocalSuccessInvalidatesPriorWarmVote(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	hub, pp, _, upA, _ := newIsolatedHealthTestNode(t, ctx, "quorum-pod", &common.MeshHealthHintsPipelineConfig{
		PublishInterval: common.Duration(time.Hour),
		CordonTtl:       common.Duration(30 * time.Second),
		MinPeerQuorum:   2,
	})
	tr := pp.networksRegistry.metricsTracker

	// Deterministic timestamps with zero sleeps:
	// T0 = local success (receiver is warm)
	// T1 = peer-A votes (valid, 1/2 quorum)
	// T2 = fresh local success (> T1, invalidates peer-A's prior vote)
	// T3 = peer-B votes (> T2, only 1 post-T2 vote -> MUST NOT reach quorum 2)
	// T4 = peer-C votes (> T2, now 2 post-T2 votes -> reaches quorum 2)
	base := time.UnixMilli(1_700_000_000_000)
	curNow := base.Add(10 * time.Second)
	var curLastOkMs int64 = base.UnixMilli() // T0
	lastOkFn := func(string) int64 { return curLastOkMs }

	t1 := base.Add(1 * time.Second).UnixMilli()
	t2 := base.Add(5 * time.Second).UnixMilli()
	t3 := base.Add(6 * time.Second).UnixMilli()
	t4 := base.Add(7 * time.Second).UnixMilli()

	// Peer A votes while warm (SetAtMs = T1 > T0): 1 vote < quorum=2.
	upAKey := common.UniqueUpstreamKey(upA)
	hub.handleBatchAt("peer-A", healthHintBatch{
		ProjectId: "main",
		Cordons: []cordonHintItem{{
			UpstreamId:   upA.Id(),
			UpstreamKey:  upAKey,
			Method:       "*",
			Class:        common.CordonClassAvailability,
			Reason:       "peer-a-outage",
			SetAtMs:      t1,
			ObservedAtMs: curNow.UnixMilli(),
			Active:       true,
		}},
	}, curNow, lastOkFn)
	require.False(t, tr.IsCordoned(upA, "*"), "single vote on warm receiver must not cordon")

	// Local request succeeds at T2 > T1, contradicting peer-A's vote.
	curLastOkMs = t2

	// Peer B votes at T3 > T2: peer-A's contradicted vote (T1 <= T2) MUST NOT count toward quorum!
	hub.handleBatchAt("peer-B", healthHintBatch{
		ProjectId: "main",
		Cordons: []cordonHintItem{{
			UpstreamId:   upA.Id(),
			UpstreamKey:  upAKey,
			Method:       "*",
			Class:        common.CordonClassAvailability,
			Reason:       "peer-b-outage",
			SetAtMs:      t3,
			ObservedAtMs: curNow.UnixMilli(),
			Active:       true,
		}},
	}, curNow, lastOkFn)
	require.False(t, tr.IsCordoned(upA, "*"), "vote contradicted by newer local success must not count toward warm quorum")

	// Peer C votes at T4 > T2: now peer-B and peer-C both postdate T2 -> quorum=2 reached!
	hub.handleBatchAt("peer-C", healthHintBatch{
		ProjectId: "main",
		Cordons: []cordonHintItem{{
			UpstreamId:   upA.Id(),
			UpstreamKey:  upAKey,
			Method:       "*",
			Class:        common.CordonClassAvailability,
			Reason:       "peer-c-outage",
			SetAtMs:      t4,
			ObservedAtMs: curNow.UnixMilli(),
			Active:       true,
		}},
	}, curNow, lastOkFn)
	require.True(t, tr.IsCordoned(upA, "*"), "two votes newer than local success must meet quorum=2")
}

func TestHealthMeshHub_IndependentLocalAndRemoteRangeCaps(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	hub, _, nw, upA, upB := newIsolatedHealthTestNode(t, ctx, "range-pod", &common.MeshHealthHintsPipelineConfig{
		PublishInterval: common.Duration(time.Hour),
		RangeLimitTtl:   common.Duration(120 * time.Millisecond),
	})

	// Learn 500 locally (10m local TTL), then receive tighter remote cap 100 (120ms remote TTL)
	// on the same upstream, plus a remote-only cap 300 on rpc-b.
	nw.NoteGetLogsRangeLimit("rpc-a", 500)
	hub.handleBatch("pod-0", healthHintBatch{
		ProjectId: "main",
		Ranges: []rangeLimitHintItem{
			{NetworkId: "evm:1", UpstreamId: "rpc-a", UpstreamKey: common.UniqueUpstreamKey(upA), MaxBlocks: 100},
			{NetworkId: "evm:1", UpstreamId: "rpc-b", UpstreamKey: common.UniqueUpstreamKey(upB), MaxBlocks: 300},
		},
	})

	require.Equal(t, int64(100), nw.LearnedGetLogsMaxRange("rpc-a"), "tighter active remote cap must take effect immediately")
	require.Equal(t, int64(300), nw.LearnedGetLogsMaxRange("rpc-b"))
	// Periodic snapshot must still expose the local 500 cap (not erased by remote 100, and not echoing remote-only rpc-b).
	localSnaps := nw.localGetLogsRangeLimits(time.Now())
	require.Len(t, localSnaps, 1)
	require.Equal(t, "rpc-a", localSnaps[0].upstreamId)
	require.Equal(t, int64(500), localSnaps[0].maxBlocks)

	// After the 120ms remote TTL elapses, rpc-a falls back to its still-valid local 500 cap and rpc-b expires to 0.
	time.Sleep(160 * time.Millisecond)
	require.Equal(t, int64(500), nw.LearnedGetLogsMaxRange("rpc-a"), "expiring remote cap must not erase still-valid local cap")
	require.Equal(t, int64(0), nw.LearnedGetLogsMaxRange("rpc-b"), "remote-only cap must expire after rangeLimitTtl")

	// Unknown peer-only upstream ID must be ignored and never insert a dead entry into limits.
	hub.handleBatch("pod-0", healthHintBatch{
		ProjectId: "main",
		Ranges: []rangeLimitHintItem{
			{NetworkId: "evm:1", UpstreamId: "peer-only-unknown-upstream", UpstreamKey: "peer-only-unknown-upstream/deadbeef", MaxBlocks: 50},
		},
	})
	nw.getLogsMaxRange.mu.RLock()
	_, insertedUnknown := nw.getLogsMaxRange.limits["peer-only-unknown-upstream"]
	nw.getLogsMaxRange.mu.RUnlock()
	require.False(t, insertedUnknown, "unknown peer-only upstream ID must not create an entry in range memory")
}

func TestHealthMeshHub_ExpiryIndependentOfPublishIntervalAndAtomicOwnership(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// PublishInterval is 1h, CordonTtl is 120ms: hint expiry must NOT wait for publishInterval.
	hub, pp, _, upA, upB := newIsolatedHealthTestNode(t, ctx, "expiry-pod", &common.MeshHealthHintsPipelineConfig{
		PublishInterval: common.Duration(time.Hour),
		CordonTtl:       common.Duration(120 * time.Millisecond),
		MinPeerQuorum:   2,
	})
	tr := pp.networksRegistry.metricsTracker
	upAKey := common.UniqueUpstreamKey(upA)
	upBKey := common.UniqueUpstreamKey(upB)

	nowMs := time.Now().UnixMilli()
	hub.handleBatch("pod-0", healthHintBatch{
		ProjectId: "main",
		Cordons: []cordonHintItem{
			{
				UpstreamId:   upA.Id(),
				UpstreamKey:  upAKey,
				Method:       "*",
				Class:        common.CordonClassAvailability,
				Reason:       "silent-sender-cordon",
				SetAtMs:      nowMs,
				ObservedAtMs: nowMs,
				Active:       true,
			},
			{
				UpstreamId:   upB.Id(),
				UpstreamKey:  upBKey,
				Method:       "*",
				Class:        common.CordonClassAvailability,
				Reason:       "peer-hint-before-local",
				SetAtMs:      nowMs,
				ObservedAtMs: nowMs,
				Active:       true,
			},
		},
	})
	require.True(t, tr.IsCordoned(upA, "*"))
	require.True(t, tr.IsCordoned(upB, "*"))

	// Local detector takes over upB with a local reason; subsequent hint retraction and expiry MUST NOT clear it.
	tr.CordonClass(upB, "*", "local-detector-dead", common.CordonClassAvailability)
	hub.handleBatch("pod-0", healthHintBatch{
		ProjectId: "main",
		Cordons: []cordonHintItem{{
			UpstreamId:  upB.Id(),
			UpstreamKey: upBKey,
			Method:      "*",
			Class:       common.CordonClassAvailability,
			Active:      false,
		}},
	})
	require.True(t, tr.IsCordoned(upB, "*"), "hint retraction must never clear a local cordon")
	require.Equal(t, "local-detector-dead", tr.CordonClassReason(upB, "*", common.CordonClassAvailability))

	// upA (never uncordoned by sender) must expire automatically well before the 1h PublishInterval.
	require.Eventually(t, func() bool {
		return !tr.IsCordoned(upA, "*")
	}, 800*time.Millisecond, 25*time.Millisecond, "hint cordon must expire on cordonTtl even when publishInterval is 1h")
	require.True(t, tr.IsCordoned(upB, "*"), "hint expiry sweep must never clear a local cordon")

	// Two peers reporting different hint reasons for the same class must retire the
	// earlier reason gauge on update, clear the final gauge on expiry, and NEVER
	// publish echo cordons/retractions from the receiver.
	beforePubCount := testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "cordon", "published"))
	t0 := time.Now()
	hub.handleBatchAt("pod-0", healthHintBatch{
		ProjectId: "main",
		Cordons: []cordonHintItem{{
			UpstreamId:   upA.Id(),
			UpstreamKey:  upAKey,
			Method:       "*",
			Class:        common.CordonClassAvailability,
			Reason:       "reason-alpha",
			SetAtMs:      t0.UnixMilli(),
			ObservedAtMs: t0.UnixMilli(),
			Active:       true,
		}},
	}, t0, func(string) int64 { return 0 })
	hub.handleBatchAt("pod-2", healthHintBatch{
		ProjectId: "main",
		Cordons: []cordonHintItem{{
			UpstreamId:   upA.Id(),
			UpstreamKey:  upAKey,
			Method:       "*",
			Class:        common.CordonClassAvailability,
			Reason:       "reason-beta",
			SetAtMs:      t0.UnixMilli(),
			ObservedAtMs: t0.UnixMilli(),
			Active:       true,
		}},
	}, t0, func(string) int64 { return 0 })
	require.Equal(t, float64(0), testutil.ToFloat64(telemetry.MetricUpstreamCordoned.WithLabelValues("main", upA.VendorName(), upA.NetworkLabel(), upA.Id(), "*", "mesh-hint:reason-alpha")), "earlier hint reason gauge must be retired when replaced")
	require.Equal(t, float64(1), testutil.ToFloat64(telemetry.MetricUpstreamCordoned.WithLabelValues("main", upA.VendorName(), upA.NetworkLabel(), upA.Id(), "*", "mesh-hint:reason-beta")))

	// Retract one peer, then let the second peer's vote expire: both gauges must be 0 and
	// zero cordon publications may have been echoed by the receiver.
	hub.handleBatch("pod-0", healthHintBatch{
		ProjectId: "main",
		Cordons: []cordonHintItem{{
			UpstreamId:  upA.Id(),
			UpstreamKey: upAKey,
			Method:      "*",
			Class:       common.CordonClassAvailability,
			Active:      false,
		}},
	})
	require.Eventually(t, func() bool {
		return !tr.IsCordoned(upA, "*")
	}, 800*time.Millisecond, 25*time.Millisecond)
	require.Equal(t, float64(0), testutil.ToFloat64(telemetry.MetricUpstreamCordoned.WithLabelValues("main", upA.VendorName(), upA.NetworkLabel(), upA.Id(), "*", "mesh-hint:reason-beta")), "final hint reason gauge must be cleared on expiry")
	require.Equal(t, beforePubCount, testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "cordon", "published")), "receiver apply, retraction, and expiry must never echo cordon publications")
}

type slowRedisBackend struct {
	publishDelay time.Duration
	publishErr   error
	publishCalls atomic.Int64
	blockCh      chan struct{}
}

func (s *slowRedisBackend) Get(_ context.Context, _, _, _ string, _ interface{}) ([]byte, error) {
	return nil, common.NewErrRecordNotFound("p", "r", "slow-redis")
}
func (s *slowRedisBackend) Set(_ context.Context, _, _ string, _ []byte, _ *time.Duration) error {
	return nil
}
func (s *slowRedisBackend) PublishRaw(ctx context.Context, _ string, _ []byte) error {
	s.publishCalls.Add(1)
	if s.blockCh != nil {
		select {
		case <-s.blockCh:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if s.publishDelay > 0 {
		select {
		case <-time.After(s.publishDelay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return s.publishErr
}
func (s *slowRedisBackend) SubscribeRaw(_ context.Context, _ string) (<-chan []byte, func(), error) {
	ch := make(chan []byte)
	var once sync.Once
	return ch, func() { once.Do(func() { close(ch) }) }, nil
}
func (s *slowRedisBackend) TryAcquireHeadLease(_ context.Context, _, _ string, _ time.Duration) (bool, error) {
	return false, nil
}

func TestHealthMeshHub_RedisPublishNeverBlocksRequestOrCordonPath(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lg := zerolog.Nop()

	// 1. Failing slow Redis backend: PublishRangeLimit must never block AND must count
	// publish_error (never published) when the transport returns an error.
	errBackend := &slowRedisBackend{
		publishDelay: 40 * time.Millisecond,
		publishErr:   errors.New("redis publish failed"),
	}
	trErr, err := redistransport.New(redistransport.Options{
		Self:    discovery.Peer{ID: "redis-pod-err", Region: "us-east-1"},
		Backend: errBackend,
	})
	require.NoError(t, err)
	mErr, err := mesh.New(mesh.Options{Transport: trErr, Logger: &lg})
	require.NoError(t, err)
	require.NoError(t, mErr.Start(ctx))
	defer mErr.Close()

	hubErr := NewHealthMeshHub(ctx, mErr, &common.MeshHealthHintsPipelineConfig{
		PublishInterval: common.Duration(time.Hour),
	})

	beforePub := testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "getlogs_range", "published"))
	beforeErr := testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "getlogs_range", "publish_error"))

	start := time.Now()
	hubErr.PublishRangeLimit("main", "evm:1", "rpc-slow", "rpc-slow/hash", 250, time.Minute)
	require.Less(t, time.Since(start), 20*time.Millisecond, "request-path range limit publish must not block on slow Redis")
	require.Equal(t, beforePub, testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "getlogs_range", "published")), "published must not increment before transport completes")

	require.Eventually(t, func() bool {
		return testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "getlogs_range", "publish_error")) == beforeErr+1
	}, time.Second, 10*time.Millisecond, "transport failure must increment publish_error")
	require.Equal(t, beforePub, testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "getlogs_range", "published")), "failed publish must never increment published")

	// 2. Saturated publish queue: drops must not block and must increment dropped_queue_full (not published).
	gate := make(chan struct{})
	fullBackend := &slowRedisBackend{blockCh: gate}
	trFull, err := redistransport.New(redistransport.Options{
		Self:    discovery.Peer{ID: "redis-pod-full", Region: "us-east-1"},
		Backend: fullBackend,
	})
	require.NoError(t, err)
	mFull, err := mesh.New(mesh.Options{Transport: trFull, Logger: &lg})
	require.NoError(t, err)
	require.NoError(t, mFull.Start(ctx))
	defer mFull.Close()

	hubFull := NewHealthMeshHub(ctx, mFull, &common.MeshHealthHintsPipelineConfig{
		PublishInterval: common.Duration(time.Hour),
	})

	beforeDrop := testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "getlogs_range", "dropped_queue_full"))
	beforePub2 := testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "getlogs_range", "published"))

	// Send first item so the worker blocks inside PublishRaw on gate, then overflow pubCh.
	hubFull.PublishRangeLimit("main", "evm:1", "rpc-slow", "rpc-slow/hash", 250, time.Minute)
	require.Eventually(t, func() bool { return fullBackend.publishCalls.Load() >= 1 }, time.Second, 5*time.Millisecond)
	fillStart := time.Now()
	for i := 0; i < healthPublishQueueSize+5; i++ {
		hubFull.PublishRangeLimit("main", "evm:1", "rpc-slow", "rpc-slow/hash", 250, time.Minute)
	}
	require.Less(t, time.Since(fillStart), 50*time.Millisecond, "overflowing queue must never block caller")
	require.GreaterOrEqual(t, testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "getlogs_range", "dropped_queue_full")), beforeDrop+5, "overflow items must be counted as dropped_queue_full")
	require.Equal(t, beforePub2, testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "getlogs_range", "published")), "blocked/dropped publishes must not increment published")

	// Unblock gate and verify successful publishes increment published after completion.
	close(gate)
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "getlogs_range", "published")) > beforePub2
	}, 2*time.Second, 15*time.Millisecond, "successful publishes must increment published after transport succeeds")
}

func TestHealthMeshHub_RejectsSameIDDifferentEndpoint(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lg := zerolog.Nop()

	upsSrv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":"0x1"}`)
	}))
	defer upsSrv1.Close()

	upsSrv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":"0x1"}`)
	}))
	defer upsSrv2.Close()

	// Both peers share the same project ("main") and upstream ID ("rpc-same-id"),
	// but point it to DIFFERENT endpoints (upsSrv1 vs upsSrv2). They also share
	// "rpc-shared" pointing to the same upsSrv1 to prove live mesh delivery works.
	type node struct {
		m    *mesh.Mesh
		disc *discovery.StaticDiscoverer
		e    *ERPC
		pp   *PreparedProject
		nw   *Network
		hub  *HealthMeshHub
	}
	nodes := make([]node, 2)
	endpoints := []string{upsSrv1.URL, upsSrv2.URL}
	for i := 0; i < 2; i++ {
		disc := discovery.NewStaticDiscoverer(nil)
		tr, err := direct.New(direct.Options{
			Self:       discovery.Peer{ID: fmt.Sprintf("ep-pod-%d", i), Region: "us-east-1"},
			Listen:     "127.0.0.1:0",
			Discoverer: disc,
		})
		require.NoError(t, err)
		m, err := mesh.New(mesh.Options{Transport: tr, Logger: &lg})
		require.NoError(t, err)
		require.NoError(t, m.Start(ctx))
		t.Cleanup(func() { _ = m.Close() })

		cfg := &common.Config{
			Projects: []*common.ProjectConfig{{
				Id: "main",
				Networks: []*common.NetworkConfig{{
					Architecture: common.ArchitectureEvm,
					Evm:          &common.EvmNetworkConfig{ChainId: 1},
				}},
				Upstreams: []*common.UpstreamConfig{
					{Id: "rpc-same-id", Endpoint: endpoints[i], Evm: &common.EvmUpstreamConfig{ChainId: 1, StatePollerInterval: common.Duration(time.Hour)}},
					{Id: "rpc-shared", Endpoint: upsSrv1.URL, Evm: &common.EvmUpstreamConfig{ChainId: 1, StatePollerInterval: common.Duration(time.Hour)}},
				},
			}},
		}
		require.NoError(t, cfg.SetDefaults(nil))
		e, err := NewERPC(ctx, &lg, nil, nil, nil, cfg)
		require.NoError(t, err)
		e.Bootstrap(ctx)

		pp, err := e.GetProject("main")
		require.NoError(t, err)
		hub := NewHealthMeshHub(ctx, m, &common.MeshHealthHintsPipelineConfig{
			PublishInterval: common.Duration(80 * time.Millisecond),
			CordonTtl:       common.Duration(30 * time.Second),
			MinPeerQuorum:   1,
		})
		hub.RegisterProject(pp)

		var nw *Network
		require.Eventually(t, func() bool {
			var gerr error
			nw, gerr = e.GetNetwork(ctx, "main", "evm:1")
			return gerr == nil && nw != nil && len(pp.upstreamsRegistry.GetAllUpstreams()) == 2
		}, 3*time.Second, 15*time.Millisecond)
		nw.healthHub = hub
		hub.RegisterNetwork(nw)

		nodes[i] = node{m: m, disc: disc, e: e, pp: pp, nw: nw, hub: hub}
	}

	peers := []discovery.Peer{nodes[0].m.Self(), nodes[1].m.Self()}
	nodes[0].disc.Update(peers)
	nodes[1].disc.Update(peers)
	for i := 0; i < 2; i++ {
		m := nodes[i].m
		require.Eventually(t, func() bool { return len(m.Peers(transport.ScopeRegion)) == 1 }, time.Second, 5*time.Millisecond)
	}

	upDiff0 := findUpstreamByID(nodes[0].pp, "rpc-same-id")
	upDiff1 := findUpstreamByID(nodes[1].pp, "rpc-same-id")
	upShared0 := findUpstreamByID(nodes[0].pp, "rpc-shared")
	upShared1 := findUpstreamByID(nodes[1].pp, "rpc-shared")
	require.NotEqual(t, common.UniqueUpstreamKey(upDiff0), common.UniqueUpstreamKey(upDiff1))
	require.Equal(t, common.UniqueUpstreamKey(upShared0), common.UniqueUpstreamKey(upShared1))

	// Ensure cordon SetAtMs strictly postdates any bootstrap probe on Pod 1.
	time.Sleep(10 * time.Millisecond)

	// Pod 0 cordons BOTH rpc-same-id (different endpoint) and rpc-shared (identical endpoint)
	// and learns getLogs caps on BOTH.
	nodes[0].pp.networksRegistry.metricsTracker.CordonClass(upDiff0, "*", "ep1-down", common.CordonClassAvailability)
	nodes[0].nw.NoteGetLogsRangeLimit("rpc-same-id", 150)
	nodes[0].pp.networksRegistry.metricsTracker.CordonClass(upShared0, "*", "shared-down", common.CordonClassAvailability)
	nodes[0].nw.NoteGetLogsRangeLimit("rpc-shared", 350)

	// Wait until rpc-shared propagates (proving live mesh delivery + periodic snapshot completed).
	require.Eventually(t, func() bool {
		return nodes[1].pp.networksRegistry.metricsTracker.IsCordoned(upShared1, "*") &&
			nodes[1].nw.LearnedGetLogsMaxRange("rpc-shared") == 350
	}, 2*time.Second, 15*time.Millisecond, "identical-config upstream must still propagate hints")

	// Pod 1's rpc-same-id MUST remain completely unaffected (neither cordoned nor range-capped).
	require.False(t, nodes[1].pp.networksRegistry.metricsTracker.IsCordoned(upDiff1, "*"), "cordon hint from different endpoint with same upstreamId must be rejected")
	require.Equal(t, int64(0), nodes[1].nw.LearnedGetLogsMaxRange("rpc-same-id"), "range cap hint from different endpoint with same upstreamId must be rejected")

	// Hints missing UpstreamKey entirely must also be rejected.
	nowMs := time.Now().UnixMilli()
	nodes[1].hub.handleBatch("ep-pod-0", healthHintBatch{
		ProjectId: "main",
		Ranges:    []rangeLimitHintItem{{NetworkId: "evm:1", UpstreamId: "rpc-same-id", MaxBlocks: 50}},
		Cordons: []cordonHintItem{{
			UpstreamId:   "rpc-same-id",
			Method:       "*",
			Class:        common.CordonClassAvailability,
			Reason:       "unkeyed-hint",
			SetAtMs:      nowMs,
			ObservedAtMs: nowMs,
			Active:       true,
		}},
	})
	require.False(t, nodes[1].pp.networksRegistry.metricsTracker.IsCordoned(upDiff1, "*"))
	require.Equal(t, int64(0), nodes[1].nw.LearnedGetLogsMaxRange("rpc-same-id"))
}

func TestHealthMeshHub_LocalSuccessClearsAppliedMeshCordon(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	hub, pp, _, upA, upB := newIsolatedHealthTestNode(t, ctx, "local-ok-pod", &common.MeshHealthHintsPipelineConfig{
		PublishInterval: common.Duration(time.Hour),
		CordonTtl:       common.Duration(time.Minute),
		MinPeerQuorum:   2,
	})
	tr := pp.networksRegistry.metricsTracker
	upAKey := common.UniqueUpstreamKey(upA)
	upBKey := common.UniqueUpstreamKey(upB)

	// 1. Warm receiver reaches quorum=2 on upA via two peer cordon hints postdating bootstrap.
	time.Sleep(10 * time.Millisecond)
	cordonAt := time.Now()
	for _, peer := range []string{"pod-0", "pod-2"} {
		hub.handleBatchAt(peer, healthHintBatch{
			ProjectId: "main",
			Cordons: []cordonHintItem{{
				UpstreamId:   upA.Id(),
				UpstreamKey:  upAKey,
				Method:       "*",
				Class:        common.CordonClassAvailability,
				Reason:       "peer-outage",
				SetAtMs:      cordonAt.UnixMilli(),
				ObservedAtMs: cordonAt.UnixMilli(),
				Version:      1,
				Active:       true,
			}},
		}, cordonAt, nil)
	}
	require.True(t, tr.IsCordoned(upA, "*"), "receiver must apply mesh-hint cordon once quorum is met")

	// An already-in-flight local request on upA succeeds AFTER the hint was applied.
	// The mesh-hint cordon must clear immediately without waiting for TTL or sender retraction.
	time.Sleep(5 * time.Millisecond)
	tr.RecordUpstreamDuration(upA, "eth_call", 5*time.Millisecond, true, "", common.DataFinalityStateUnfinalized, "")
	require.False(t, tr.IsCordoned(upA, "*"), "local success after application must immediately clear mesh-hint cordon")

	// 2. Ownership guard: if upB was subsequently cordoned locally, local success must NOT clear the local cordon.
	for _, peer := range []string{"pod-0", "pod-2"} {
		hub.handleBatchAt(peer, healthHintBatch{
			ProjectId: "main",
			Cordons: []cordonHintItem{{
				UpstreamId:   upB.Id(),
				UpstreamKey:  upBKey,
				Method:       "*",
				Class:        common.CordonClassAvailability,
				Reason:       "peer-outage-b",
				SetAtMs:      cordonAt.UnixMilli(),
				ObservedAtMs: cordonAt.UnixMilli(),
				Version:      1,
				Active:       true,
			}},
		}, cordonAt, nil)
	}
	require.True(t, tr.IsCordoned(upB, "*"))
	tr.CordonClass(upB, "*", "local-detector-proof", common.CordonClassAvailability)
	time.Sleep(5 * time.Millisecond)
	tr.RecordUpstreamDuration(upB, "eth_call", 5*time.Millisecond, true, "", common.DataFinalityStateUnfinalized, "")
	require.True(t, tr.IsCordoned(upB, "*"), "local success re-evaluation must never clear a locally-owned cordon")
	require.Equal(t, "local-detector-proof", tr.CordonClassReason(upB, "*", common.CordonClassAvailability))

	// 3. Deterministic override path: handleBatchAt re-evaluates and clears an already-applied hint
	// when a newer local success invalidates its votes even if no OnLocalSuccess hook ran.
	base := time.Now().Add(time.Second)
	curLastOkMs := int64(0)
	lastOkFn := func(string) int64 { return curLastOkMs }
	hub.handleBatchAt("pod-3", healthHintBatch{
		ProjectId: "main",
		Cordons: []cordonHintItem{{
			UpstreamId:   upA.Id(),
			UpstreamKey:  upAKey,
			Method:       "*",
			Class:        common.CordonClassAvailability,
			Reason:       "peer-3-outage",
			SetAtMs:      base.UnixMilli(),
			ObservedAtMs: base.UnixMilli(),
			Version:      1,
			Active:       true,
		}},
	}, base, lastOkFn)
	require.True(t, tr.IsCordoned(upA, "*"))

	curLastOkMs = base.Add(10 * time.Millisecond).UnixMilli()
	hub.handleBatchAt("pod-3", healthHintBatch{
		ProjectId: "main",
		Cordons: []cordonHintItem{{
			UpstreamId:   upA.Id(),
			UpstreamKey:  upAKey,
			Method:       "*",
			Class:        common.CordonClassAvailability,
			Reason:       "peer-3-outage",
			SetAtMs:      base.UnixMilli(),
			ObservedAtMs: base.Add(20 * time.Millisecond).UnixMilli(),
			Version:      1,
			Active:       true,
		}},
	}, base.Add(20*time.Millisecond), lastOkFn)
	require.False(t, tr.IsCordoned(upA, "*"), "local-fresh branch must clear already-applied mesh hint when quorum no longer holds")
}

func TestHealthMeshHub_PerSenderVersionOrdering(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	hub, pp, _, upA, _ := newIsolatedHealthTestNode(t, ctx, "order-pod", &common.MeshHealthHintsPipelineConfig{
		PublishInterval: common.Duration(time.Hour),
		CordonTtl:       common.Duration(120 * time.Millisecond),
		MinPeerQuorum:   2,
	})
	tr := pp.networksRegistry.metricsTracker
	upAKey := common.UniqueUpstreamKey(upA)
	coldFn := func(string) int64 { return 0 }
	now := time.Now()

	// Order 1: Newer retraction (v=2) arrives BEFORE delayed older active snapshot (v=1).
	// Both messages are fresh within CordonTtl; delayed v=1 MUST NOT reinstall the cordon.
	hub.handleBatchAt("pod-0", healthHintBatch{
		ProjectId: "main",
		Cordons: []cordonHintItem{{
			UpstreamId:   upA.Id(),
			UpstreamKey:  upAKey,
			Method:       "*",
			Class:        common.CordonClassAvailability,
			SetAtMs:      now.UnixMilli(),
			ObservedAtMs: now.UnixMilli(),
			Version:      2,
			Active:       false,
		}},
	}, now, coldFn)
	hub.handleBatchAt("pod-0", healthHintBatch{
		ProjectId: "main",
		Cordons: []cordonHintItem{{
			UpstreamId:   upA.Id(),
			UpstreamKey:  upAKey,
			Method:       "*",
			Class:        common.CordonClassAvailability,
			Reason:       "delayed-v1-snapshot",
			SetAtMs:      now.Add(-10 * time.Millisecond).UnixMilli(),
			ObservedAtMs: now.UnixMilli(),
			Version:      1,
			Active:       true,
		}},
	}, now, coldFn)
	require.False(t, tr.IsCordoned(upA, "*"), "delayed older active snapshot must not override newer retraction")

	// Newer re-cordon (v=3) from the same sender MUST apply normally.
	hub.handleBatchAt("pod-0", healthHintBatch{
		ProjectId: "main",
		Cordons: []cordonHintItem{{
			UpstreamId:   upA.Id(),
			UpstreamKey:  upAKey,
			Method:       "*",
			Class:        common.CordonClassAvailability,
			Reason:       "v3-recordon",
			SetAtMs:      now.UnixMilli(),
			ObservedAtMs: now.UnixMilli(),
			Version:      3,
			Active:       true,
		}},
	}, now, coldFn)
	require.True(t, tr.IsCordoned(upA, "*"), "strictly newer active transition must apply")

	// Order 2: Newer active transition (v=5) arrives BEFORE delayed older retraction (v=4).
	// Delayed v=4 retraction MUST NOT clear the newer v=5 vote/cordon.
	hub.handleBatchAt("pod-0", healthHintBatch{
		ProjectId: "main",
		Cordons: []cordonHintItem{{
			UpstreamId:   upA.Id(),
			UpstreamKey:  upAKey,
			Method:       "*",
			Class:        common.CordonClassAvailability,
			Reason:       "v5-active",
			SetAtMs:      now.UnixMilli(),
			ObservedAtMs: now.UnixMilli(),
			Version:      5,
			Active:       true,
		}},
	}, now, coldFn)
	hub.handleBatchAt("pod-0", healthHintBatch{
		ProjectId: "main",
		Cordons: []cordonHintItem{{
			UpstreamId:   upA.Id(),
			UpstreamKey:  upAKey,
			Method:       "*",
			Class:        common.CordonClassAvailability,
			SetAtMs:      now.Add(-5 * time.Millisecond).UnixMilli(),
			ObservedAtMs: now.UnixMilli(),
			Version:      4,
			Active:       false,
		}},
	}, now, coldFn)
	require.True(t, tr.IsCordoned(upA, "*"), "delayed older retraction must not delete newer active vote")

	// Newer retraction (v=6) DOES clear the v=5 cordon.
	hub.handleBatchAt("pod-0", healthHintBatch{
		ProjectId: "main",
		Cordons: []cordonHintItem{{
			UpstreamId:   upA.Id(),
			UpstreamKey:  upAKey,
			Method:       "*",
			Class:        common.CordonClassAvailability,
			SetAtMs:      now.UnixMilli(),
			ObservedAtMs: now.UnixMilli(),
			Version:      6,
			Active:       false,
		}},
	}, now, coldFn)
	require.False(t, tr.IsCordoned(upA, "*"), "newer retraction must clear active vote")

	// Bounded marker lifetime: peerSeq entry must be swept after CordonTtl elapses.
	require.Eventually(t, func() bool {
		hub.mu.RLock()
		defer hub.mu.RUnlock()
		return len(hub.peerSeq) == 0
	}, 800*time.Millisecond, 25*time.Millisecond, "bounded per-sender ordering markers must be swept after CordonTtl")
}
