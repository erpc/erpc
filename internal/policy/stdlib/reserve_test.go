package stdlib_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/health"
	"github.com/erpc/erpc/internal/policy"
	"github.com/erpc/erpc/internal/policy/stdlib"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func reserveIDs(entries []policy.ReserveEntry) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.Upstream.Id()
	}
	return out
}

func seedClean(tracker *health.Tracker, u common.Upstream, method string, count int, latency time.Duration) {
	for i := 0; i < count; i++ {
		tracker.RecordUpstreamRequest(u, method, common.DataFinalityStateUnknown)
		tracker.RecordUpstreamDuration(u, method, latency, true, "none", common.DataFinalityStateUnknown, "n/a")
	}
}

func seedThrottled(tracker *health.Tracker, u common.Upstream, method string, okCount, throttledCount int, latency time.Duration) {
	seedClean(tracker, u, method, okCount, latency)
	for i := 0; i < throttledCount; i++ {
		tracker.RecordUpstreamRequest(u, method, common.DataFinalityStateUnknown)
		tracker.RecordUpstreamRemoteRateLimited(context.Background(), u, method, nil)
	}
}

func seedErrors(tracker *health.Tracker, u common.Upstream, method string, okCount, errCount int, latency time.Duration) {
	seedClean(tracker, u, method, okCount, latency)
	for i := 0; i < errCount; i++ {
		tracker.RecordUpstreamRequest(u, method, common.DataFinalityStateUnknown)
		tracker.RecordUpstreamFailure(u, method, common.DataFinalityStateUnknown, fmt.Errorf("synth failure"))
	}
}

func TestReserveInLane_ScoreOrderedAndTiered(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logger := zerolog.Nop()
	tracker := health.NewTracker(&logger, "p1", time.Minute)

	// Deliberately register upstreams in worst-first / inverted tier order so
	// registry order would put fb-slow first and p-fast near the end.
	ups := mkUpsWithTags([]struct {
		id     string
		vendor string
		tags   []string
	}{
		{id: "fb-slow", tags: []string{common.TagTierFallback}},
		{id: "fb-fast", tags: []string{common.TagTierFallback}},
		{id: "p-err", tags: []string{"tier:main"}},
		{id: "p-slow", tags: []string{"tier:main"}},
		{id: "p-fast", tags: []string{"tier:main"}},
		{id: "p-cordoned", tags: []string{"tier:main"}},
		{id: "p-routed", tags: []string{"tier:main"}},
	})
	byID := map[string]common.Upstream{}
	for _, u := range ups {
		byID[u.Id()] = u
	}

	cfg := &common.SelectionPolicyConfig{
		EvalInterval:         0,
		EvalTimeout:          common.Duration(500 * time.Millisecond),
		EvalFunc:             `(upstreams, _ctx) => upstreams.removeCordoned().byId('p-routed')`,
		DisableTickerForTest: true,
	}
	require.NoError(t, cfg.SetDefaults())

	engine := policy.NewEngine(ctx, &logger, "p1", tracker, stdlib.Install, nil)
	defer engine.Stop()
	require.NoError(t, engine.RegisterNetwork("evm:1", "", func() []common.Upstream { return ups }, cfg))

	seedClean(tracker, byID["p-routed"], "*", 50, 5*time.Millisecond)
	seedClean(tracker, byID["p-fast"], "*", 50, 10*time.Millisecond)
	seedClean(tracker, byID["p-slow"], "*", 50, 500*time.Millisecond)
	seedErrors(tracker, byID["p-err"], "*", 5, 45, 500*time.Millisecond)
	seedClean(tracker, byID["fb-fast"], "*", 50, 10*time.Millisecond)
	seedClean(tracker, byID["fb-slow"], "*", 50, 500*time.Millisecond)
	tracker.CordonClass(byID["p-cordoned"], "*", "operator maintenance", common.CordonClassOperator)

	policy.TickForTest(engine, "evm:1", "*")

	require.Equal(t, []string{"p-routed"}, ids(engine.GetOrdered("evm:1", "*", "*")))

	reserve := engine.ReserveInLane("evm:1", "*", "*", nil)
	require.Equal(t, []string{"p-fast", "p-slow", "p-err", "fb-fast", "fb-slow"}, reserveIDs(reserve),
		"reserve must exclude cordoned, rank non-fallback before tier:fallback, and sort by health score rather than registry order")

	for _, e := range reserve {
		assert.False(t, e.LagExcluded, "%s should not be marked LagExcluded", e.Upstream.Id())
		assert.Equal(t, e.Upstream.Id() == "fb-fast" || e.Upstream.Id() == "fb-slow", e.FallbackTier)
	}
}

func TestReserveInLane_LagExcludedTracking(t *testing.T) {
	t.Run("excludeIf lag predicates and order-independent multi-reason", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		logger := zerolog.Nop()
		tracker := health.NewTracker(&logger, "p1", time.Minute)

		ups := mkUps("healthy", "err-only", "lag-only", "err-and-lag", "fin-lag")
		cfg := &common.SelectionPolicyConfig{
			EvalInterval: 0,
			EvalTimeout:  common.Duration(500 * time.Millisecond),
			EvalFunc: `(upstreams, _ctx) => upstreams
				.excludeIf(all(samplesAbove(10), errorRateAbove(0.7)))
				.excludeIf(any(blockNumberLagAbove(16), finalizationLagAbove(20)), { probe: false })`,
			DisableTickerForTest: true,
		}
		require.NoError(t, cfg.SetDefaults())

		engine := policy.NewEngine(ctx, &logger, "p1", tracker, stdlib.Install, nil)
		defer engine.Stop()
		require.NoError(t, engine.RegisterNetwork("evm:1", "", func() []common.Upstream { return ups }, cfg))

		seedClean(tracker, ups[0], "*", 30, 10*time.Millisecond)
		seedErrors(tracker, ups[1], "*", 5, 25, 10*time.Millisecond)
		seedClean(tracker, ups[2], "*", 30, 10*time.Millisecond)
		tracker.GetUpstreamMethodMetrics(ups[2], "*", common.DataFinalityStateAll).BlockHeadLag.Store(30)
		// Dropped first by errorRateAbove AND also lagging by 40 blocks.
		seedErrors(tracker, ups[3], "*", 5, 25, 10*time.Millisecond)
		tracker.GetUpstreamMethodMetrics(ups[3], "*", common.DataFinalityStateAll).BlockHeadLag.Store(40)
		seedClean(tracker, ups[4], "*", 30, 10*time.Millisecond)
		tracker.GetUpstreamMethodMetrics(ups[4], "*", common.DataFinalityStateAll).FinalizationLag.Store(25)

		policy.TickForTest(engine, "evm:1", "*")
		require.Equal(t, []string{"healthy"}, ids(engine.GetOrdered("evm:1", "*", "*")))

		byID := map[string]policy.ReserveEntry{}
		for _, e := range engine.ReserveInLane("evm:1", "*", "*", nil) {
			byID[e.Upstream.Id()] = e
		}
		require.Len(t, byID, 4)
		assert.False(t, byID["err-only"].LagExcluded, "error-only exclusion must not be marked LagExcluded")
		assert.True(t, byID["lag-only"].LagExcluded, "blockNumberLagAbove exclusion must be marked LagExcluded")
		assert.True(t, byID["err-and-lag"].LagExcluded, "upstream dropped earlier by errorRateAbove that also lags must still be marked LagExcluded")
		assert.True(t, byID["fin-lag"].LagExcluded, "finalizationLagAbove exclusion must be marked LagExcluded")
	})

	t.Run("removeByLag step sets LagExcluded", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		logger := zerolog.Nop()
		tracker := health.NewTracker(&logger, "p1", time.Minute)

		ups := mkUps("synced", "lagging")
		cfg := &common.SelectionPolicyConfig{
			EvalInterval:         0,
			EvalTimeout:          common.Duration(500 * time.Millisecond),
			EvalFunc:             `(upstreams, _ctx) => upstreams.removeByLag({ blockHead: 10 })`,
			DisableTickerForTest: true,
		}
		require.NoError(t, cfg.SetDefaults())

		engine := policy.NewEngine(ctx, &logger, "p1", tracker, stdlib.Install, nil)
		defer engine.Stop()
		require.NoError(t, engine.RegisterNetwork("evm:1", "", func() []common.Upstream { return ups }, cfg))

		seedClean(tracker, ups[0], "*", 20, 10*time.Millisecond)
		seedClean(tracker, ups[1], "*", 20, 10*time.Millisecond)
		tracker.GetUpstreamMethodMetrics(ups[1], "*", common.DataFinalityStateAll).BlockHeadLag.Store(25)

		policy.TickForTest(engine, "evm:1", "*")
		reserve := engine.ReserveInLane("evm:1", "*", "*", nil)
		require.Len(t, reserve, 1)
		assert.Equal(t, "lagging", reserve[0].Upstream.Id())
		assert.True(t, reserve[0].LagExcluded)
	})
}

func TestReserveInLane_BlockMethodsAndBoundaryLane(t *testing.T) {
	t.Run("method-blocked tip upstream surfaces in ReserveInLane for that method", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		logger := zerolog.Nop()
		tracker := health.NewTracker(&logger, "p1", time.Minute)

		ups := mkUpsWithTags([]struct {
			id     string
			vendor string
			tags   []string
		}{
			{id: "p-fast", tags: []string{"tier:main"}},
			{id: "p-slow-trace", tags: []string{"tier:main"}},
			{id: "fb-1", tags: []string{common.TagTierFallback}},
		})
		cfg := &common.SelectionPolicyConfig{
			EvalInterval: 0,
			EvalTimeout:  common.Duration(500 * time.Millisecond),
			EvalFunc: `(upstreams, _ctx) => upstreams
				.preferTag('!tier:fallback', { minHealthy: 1, fallback: 'tier:fallback' })
				.blockMethods({ match: ['debug_trace*'], when: all(samplesAbove(5), latencyAbove(1000, 99)) })`,
			DisableTickerForTest: true,
		}
		require.NoError(t, cfg.SetDefaults())

		engine := policy.NewEngine(ctx, &logger, "p1", tracker, stdlib.Install, nil)
		defer engine.Stop()
		require.NoError(t, engine.RegisterNetwork("evm:1", "", func() []common.Upstream { return ups }, cfg))

		seedClean(tracker, ups[0], "debug_traceCall", 10, 20*time.Millisecond)
		seedClean(tracker, ups[1], "debug_traceCall", 10, 2500*time.Millisecond)
		seedClean(tracker, ups[2], "debug_traceCall", 10, 20*time.Millisecond)

		policy.TickForTest(engine, "evm:1", "*")

		require.Equal(t, []string{"p-fast"}, ids(engine.GetOrdered("evm:1", "debug_traceCall", "*")))
		// For debug_traceCall, p-slow-trace (non-fallback, method-blocked) precedes fb-1 (tier:fallback).
		resTrace := engine.ReserveInLane("evm:1", "debug_traceCall", "*", nil)
		require.Equal(t, []string{"p-slow-trace", "fb-1"}, reserveIDs(resTrace))
		assert.False(t, resTrace[0].LagExcluded)
		assert.False(t, resTrace[0].FallbackTier)
		assert.True(t, resTrace[1].FallbackTier)

		// For eth_call, p-slow-trace is not method-blocked so reserve holds only fb-1.
		resCall := engine.ReserveInLane("evm:1", "eth_call", "*", nil)
		require.Equal(t, []string{"fb-1"}, reserveIDs(resCall))
	})

	t.Run("per-boundary lane keeps reserve scoped to lane upstreams", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		logger := zerolog.Nop()
		tracker := health.NewTracker(&logger, "p1", time.Minute)

		ups := mkUpsWithTags([]struct {
			id     string
			vendor string
			tags   []string
		}{
			{id: "p-full", tags: []string{"tier:main"}},
			{id: "p-arch", tags: []string{"tier:main"}},
			{id: "fb-arch", tags: []string{common.TagTierFallback}},
		})
		on := true
		cfg := &common.SelectionPolicyConfig{
			EvalInterval:    common.Duration(50 * time.Millisecond),
			EvalTimeout:     common.Duration(500 * time.Millisecond),
			EvalPerBoundary: &on,
			EvalFunc:        `(upstreams, _ctx) => upstreams.preferTag('!tier:fallback', { minHealthy: 1, fallback: 'tier:fallback' })`,
		}
		require.NoError(t, cfg.SetDefaults())

		engine := policy.NewEngine(ctx, &logger, "p1", tracker, stdlib.Install, nil)
		defer engine.Stop()
		require.NoError(t, engine.RegisterNetwork("evm:1", "", func() []common.Upstream { return ups }, cfg))

		lane := []string{"p-arch", "fb-arch"}
		_, _ = engine.GetOrderedInLane("evm:1", "*", "*", lane)
		engine.UpstreamsChanged("evm:1")

		ordered, _ := engine.GetOrderedInLane("evm:1", "*", "*", lane)
		require.Equal(t, []string{"p-arch"}, ids(ordered))
		res := engine.ReserveInLane("evm:1", "*", "*", lane)
		require.Equal(t, []string{"fb-arch"}, reserveIDs(res))
	})
}

func TestDefaultPolicy_DemotesThrottledKeepsLagAndErrorExcluded(t *testing.T) {
	t.Run("throttled synced primary demoted to tail while lagging erroring cordoned stay excluded", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		logger := zerolog.Nop()
		tracker := health.NewTracker(&logger, "p1", time.Minute)
		cfg := &common.SelectionPolicyConfig{}
		require.NoError(t, cfg.SetDefaults())

		ups := mkUpsWithTags([]struct {
			id     string
			vendor string
			tags   []string
		}{
			{id: "p-clean", tags: []string{"tier:main"}},
			{id: "p-throttled", tags: []string{"tier:main"}},
			{id: "p-lagging", tags: []string{"tier:main"}},
			{id: "p-throttled-lagging", tags: []string{"tier:main"}},
			{id: "p-erroring", tags: []string{"tier:main"}},
			{id: "p-cordoned", tags: []string{"tier:main"}},
			{id: "fb-clean", tags: []string{common.TagTierFallback}},
		})
		byID := map[string]common.Upstream{}
		for _, u := range ups {
			byID[u.Id()] = u
		}

		engine := policy.NewEngine(ctx, &logger, "p1", tracker, stdlib.Install, nil)
		defer engine.Stop()
		require.NoError(t, engine.RegisterNetwork("evm:1", "", func() []common.Upstream { return ups }, cfg))

		seedClean(tracker, byID["p-clean"], "*", 100, 10*time.Millisecond)
		seedThrottled(tracker, byID["p-throttled"], "*", 50, 50, 10*time.Millisecond)
		seedClean(tracker, byID["p-lagging"], "*", 100, 10*time.Millisecond)
		tracker.GetUpstreamMethodMetrics(byID["p-lagging"], "*", common.DataFinalityStateAll).BlockHeadLag.Store(30)
		seedThrottled(tracker, byID["p-throttled-lagging"], "*", 50, 50, 10*time.Millisecond)
		tracker.GetUpstreamMethodMetrics(byID["p-throttled-lagging"], "*", common.DataFinalityStateAll).BlockHeadLag.Store(30)
		seedErrors(tracker, byID["p-erroring"], "*", 15, 85, 10*time.Millisecond)
		tracker.CordonClass(byID["p-cordoned"], "*", "ops", common.CordonClassOperator)
		seedClean(tracker, byID["fb-clean"], "*", 100, 10*time.Millisecond)

		policy.TickForTest(engine, "evm:1", "*")

		ordered := ids(engine.GetOrdered("evm:1", "*", "*"))
		require.Equal(t, []string{"p-clean", "p-throttled"}, ordered,
			"synced throttled primary must be demoted behind unthrottled primary; lagging, erroring, cordoned, and tier:fallback must remain excluded")

		reserve := engine.ReserveInLane("evm:1", "*", "*", nil)
		resByID := map[string]policy.ReserveEntry{}
		for _, e := range reserve {
			resByID[e.Upstream.Id()] = e
		}
		assert.NotContains(t, resByID, "p-cordoned")
		assert.Contains(t, resByID, "p-erroring")
		assert.False(t, resByID["p-erroring"].LagExcluded)
		assert.Contains(t, resByID, "p-lagging")
		assert.True(t, resByID["p-lagging"].LagExcluded)
		assert.Contains(t, resByID, "p-throttled-lagging")
		assert.True(t, resByID["p-throttled-lagging"].LagExcluded)
		assert.Contains(t, resByID, "fb-clean")
		assert.False(t, resByID["fb-clean"].LagExcluded)
		assert.True(t, resByID["fb-clean"].FallbackTier)
	})

	t.Run("throttled incumbent does not hijack stickyPrimary", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		logger := zerolog.Nop()
		tracker := health.NewTracker(&logger, "p1", time.Minute)
		cfg := &common.SelectionPolicyConfig{}
		require.NoError(t, cfg.SetDefaults())

		ups := mkUps("p-a", "p-b")
		engine := policy.NewEngine(ctx, &logger, "p1", tracker, stdlib.Install, nil)
		defer engine.Stop()
		require.NoError(t, engine.RegisterNetwork("evm:1", "", func() []common.Upstream { return ups }, cfg))

		seedClean(tracker, ups[0], "*", 30, 10*time.Millisecond)
		seedClean(tracker, ups[1], "*", 30, 10*time.Millisecond)

		// Tick 1: p-a becomes sticky primary via alphabetical tiebreak.
		policy.TickForTest(engine, "evm:1", "*")
		require.Equal(t, []string{"p-a", "p-b"}, ids(engine.GetOrdered("evm:1", "*", "*")))

		// Immediately throttle p-a (>40%) while still inside the 30s sticky cooldown.
		seedThrottled(tracker, ups[0], "*", 0, 50, 10*time.Millisecond)
		policy.TickForTest(engine, "evm:1", "*")
		require.Equal(t, []string{"p-b", "p-a"}, ids(engine.GetOrdered("evm:1", "*", "*")),
			"throttled incumbent must immediately yield position 0 to unthrottled peer and move to tail")
	})

	t.Run("all primaries throttled activates healthy fallback ahead of throttled primaries", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		logger := zerolog.Nop()
		tracker := health.NewTracker(&logger, "p1", time.Minute)
		cfg := &common.SelectionPolicyConfig{}
		require.NoError(t, cfg.SetDefaults())

		ups := mkUpsWithTags([]struct {
			id     string
			vendor string
			tags   []string
		}{
			{id: "p-1", tags: []string{"tier:main"}},
			{id: "p-2", tags: []string{"tier:main"}},
			{id: "fb-1", tags: []string{common.TagTierFallback}},
		})
		engine := policy.NewEngine(ctx, &logger, "p1", tracker, stdlib.Install, nil)
		defer engine.Stop()
		require.NoError(t, engine.RegisterNetwork("evm:1", "", func() []common.Upstream { return ups }, cfg))

		seedThrottled(tracker, ups[0], "*", 50, 50, 10*time.Millisecond)
		seedThrottled(tracker, ups[1], "*", 40, 60, 10*time.Millisecond)
		seedClean(tracker, ups[2], "*", 100, 10*time.Millisecond)

		policy.TickForTest(engine, "evm:1", "*")
		require.Equal(t, []string{"fb-1", "p-1", "p-2"}, ids(engine.GetOrdered("evm:1", "*", "*")))
	})

	t.Run("every upstream throttled keeps primary tier ahead of tier:fallback", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		logger := zerolog.Nop()
		tracker := health.NewTracker(&logger, "p1", time.Minute)
		cfg := &common.SelectionPolicyConfig{}
		require.NoError(t, cfg.SetDefaults())

		ups := mkUpsWithTags([]struct {
			id     string
			vendor string
			tags   []string
		}{
			{id: "p-1", tags: []string{"tier:main"}},
			{id: "fb-1", tags: []string{common.TagTierFallback}},
		})
		engine := policy.NewEngine(ctx, &logger, "p1", tracker, stdlib.Install, nil)
		defer engine.Stop()
		require.NoError(t, engine.RegisterNetwork("evm:1", "", func() []common.Upstream { return ups }, cfg))

		seedThrottled(tracker, ups[0], "*", 50, 50, 10*time.Millisecond)
		seedThrottled(tracker, ups[1], "*", 50, 50, 10*time.Millisecond)

		policy.TickForTest(engine, "evm:1", "*")
		require.Equal(t, []string{"p-1"}, ids(engine.GetOrdered("evm:1", "*", "*")))
		require.Equal(t, []string{"fb-1"}, reserveIDs(engine.ReserveInLane("evm:1", "*", "*", nil)))
	})
}
