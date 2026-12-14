package erpc

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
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
			UpstreamId: upGood0.Id(),
			Method:     "*",
			Class:      common.CordonClassAvailability,
			Reason:     "partitioned-peer-false-alarm",
			SetAtMs:    staleTs,
			Active:     true,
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

	// 5. ObserveOnly shadow mode evaluates hints and emits shadow_would_apply without mutating local state.
	hubs[1].observeOnly = true
	beforeCordonShadow := testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "cordon", "shadow_would_apply"))
	beforeRangeShadow := testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "getlogs_range", "shadow_would_apply"))
	hubs[1].handleBatch("pod-0", healthHintBatch{
		ProjectId: "main",
		Ranges: []rangeLimitHintItem{{
			NetworkId:  "evm:1",
			UpstreamId: "rpc-good",
			MaxBlocks:  250,
		}},
		Cordons: []cordonHintItem{{
			UpstreamId: upBad0.Id(),
			Method:     "*",
			Class:      common.CordonClassAvailability,
			Reason:     "shadow-test",
			SetAtMs:    time.Now().UnixMilli(),
			Active:     true,
		}},
	})
	require.False(t, tr1.IsCordoned(upBad1, "*"), "observeOnly must not apply cordon locally")
	require.Equal(t, int64(0), nws[1].LearnedGetLogsMaxRange("rpc-good"), "observeOnly must not mutate local range cap")
	require.Equal(t, beforeCordonShadow+1, testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "cordon", "shadow_would_apply")))
	require.Equal(t, beforeRangeShadow+1, testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "getlogs_range", "shadow_would_apply")))
	hubs[1].observeOnly = false

	// 6. Unknown cordon class (e.g. CordonClass(99) or operator) MUST be rejected at the mesh boundary.
	hubs[1].handleBatch("pod-0", healthHintBatch{
		ProjectId: "main",
		Cordons: []cordonHintItem{
			{
				UpstreamId:   upBad0.Id(),
				Method:       "*",
				Class:        common.CordonClass("future-unknown"),
				Reason:       "unknown-future-class",
				SetAtMs:      time.Now().UnixMilli(),
				ObservedAtMs: time.Now().UnixMilli(),
				Active:       true,
			},
			{
				UpstreamId:   upBad0.Id(),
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

	// 7. Long-running active cordon (SetAtMs older than cordonTtl, fresh ObservedAtMs) warms up a cold peer.
	// Wait past a short 120ms cordonTtl after boot so eCold has no recent local success, then send a
	// snapshot whose SetAtMs is 160ms old (> cordonTtl, but after boot) and ObservedAtMs is now.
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
	time.Sleep(220 * time.Millisecond)

	hubCold := NewHealthMeshHub(ctx, meshes[1], &common.MeshHealthHintsPipelineConfig{
		PublishInterval: common.Duration(time.Hour),
		CordonTtl:       common.Duration(120 * time.Millisecond),
		MinPeerQuorum:   2,
	})
	hubCold.RegisterProject(ppCold)
	hubCold.handleBatch("pod-0", healthHintBatch{
		ProjectId: "main",
		Cordons: []cordonHintItem{{
			UpstreamId:   upBadCold.Id(),
			Method:       "*",
			Class:        common.CordonClassAvailability,
			Reason:       "long-running-outage",
			SetAtMs:      time.Now().Add(-160 * time.Millisecond).UnixMilli(),
			ObservedAtMs: time.Now().UnixMilli(),
			Active:       true,
		}},
	})
	require.True(t, trCold.IsCordoned(upBadCold, "*"), "cold peer must learn long-running cordon via fresh ObservedAtMs")

	// 8. Remote RangeLimitTtl is honored independently of local getLogsRangeLimitTTL,
	// and periodic snapshots warm up a late-joining peer with unexpired locally learned caps.
	hubs[1].rangeLimitTtl = 120 * time.Millisecond
	nws[1].NoteGetLogsRangeLimit("rpc-warm", 750) // locally learned -> 10m TTL
	hubs[1].handleBatch("pod-0", healthHintBatch{
		ProjectId: "main",
		Ranges: []rangeLimitHintItem{{
			NetworkId:  "evm:1",
			UpstreamId: "rpc-good",
			MaxBlocks:  300, // remote hint -> 120ms rangeLimitTtl
		}},
	})
	require.Equal(t, int64(300), nws[1].LearnedGetLogsMaxRange("rpc-good"))
	require.Equal(t, int64(750), nws[1].LearnedGetLogsMaxRange("rpc-warm"))
	time.Sleep(150 * time.Millisecond)
	require.Equal(t, int64(0), nws[1].LearnedGetLogsMaxRange("rpc-good"), "remote cap must expire after rangeLimitTtl")
	require.Equal(t, int64(750), nws[1].LearnedGetLogsMaxRange("rpc-warm"), "local cap must keep its local TTL")

	// Late-joining peer: Pod 2 starts seeing snapshots AFTER Pod 0 learned rpc-good=400 locally.
	// Reset Pod 2's cap to 0, learn locally on Pod 0, then wait for Pod 0's periodic snapshot to warm Pod 2!
	nws[0].NoteGetLogsRangeLimit("rpc-good", 400)
	// Clear Pod 2 after initial publish so ONLY periodic snapshot can deliver it:
	time.Sleep(25 * time.Millisecond)
	nws[2].getLogsMaxRange.mu.Lock()
	delete(nws[2].getLogsMaxRange.limits, "rpc-good")
	nws[2].getLogsMaxRange.mu.Unlock()
	require.Equal(t, int64(0), nws[2].LearnedGetLogsMaxRange("rpc-good"))

	require.Eventually(t, func() bool {
		return nws[2].LearnedGetLogsMaxRange("rpc-good") == 400
	}, time.Second, 20*time.Millisecond, "periodic snapshot must warm late-joining peer with locally learned range caps")
}

type slowRedisBackend struct {
	publishDelay time.Duration
}

func (s *slowRedisBackend) Get(_ context.Context, _, _, _ string, _ interface{}) ([]byte, error) {
	return nil, common.NewErrRecordNotFound("p", "r", "slow-redis")
}
func (s *slowRedisBackend) Set(_ context.Context, _, _ string, _ []byte, _ *time.Duration) error {
	return nil
}
func (s *slowRedisBackend) PublishRaw(ctx context.Context, _ string, _ []byte) error {
	select {
	case <-time.After(s.publishDelay):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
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

	tr, err := redistransport.New(redistransport.Options{
		Self:    discovery.Peer{ID: "redis-pod", Region: "us-east-1"},
		Backend: &slowRedisBackend{publishDelay: 150 * time.Millisecond},
	})
	require.NoError(t, err)
	m, err := mesh.New(mesh.Options{Transport: tr, Logger: &lg})
	require.NoError(t, err)
	require.NoError(t, m.Start(ctx))
	defer m.Close()

	hub := NewHealthMeshHub(ctx, m, &common.MeshHealthHintsPipelineConfig{
		PublishInterval: common.Duration(time.Hour),
	})
	nw := &Network{
		appCtx:    ctx,
		projectId: "main",
		networkId: "evm:1",
		cfg:       &common.NetworkConfig{Architecture: common.ArchitectureEvm},
		healthHub: hub,
	}

	// NoteGetLogsRangeLimit must enqueue asynchronously without waiting on the 150ms Redis PUBLISH!
	start := time.Now()
	nw.NoteGetLogsRangeLimit("rpc-slow", 250)
	require.Less(t, time.Since(start), 25*time.Millisecond, "request-path range limit note must not block on Redis publish")
}
