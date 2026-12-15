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
		EvalFunc:             `(upstreams, _ctx) => upstreams.removeCordoned().excludeIf(u => u.id !== 'p-routed')`,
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

	t.Run("throttled fallback remains in reserve when healthy primary exists", func(t *testing.T) {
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
			{id: "fb-throttled", tags: []string{common.TagTierFallback}},
		})
		engine := policy.NewEngine(ctx, &logger, "p1", tracker, stdlib.Install, nil)
		defer engine.Stop()
		require.NoError(t, engine.RegisterNetwork("evm:1", "", func() []common.Upstream { return ups }, cfg))

		seedClean(tracker, ups[0], "*", 100, 10*time.Millisecond)
		seedThrottled(tracker, ups[1], "*", 50, 50, 10*time.Millisecond)

		policy.TickForTest(engine, "evm:1", "*")
		require.Equal(t, []string{"p-1"}, ids(engine.GetOrdered("evm:1", "*", "*")))
		require.Equal(t, []string{"fb-throttled"}, reserveIDs(engine.ReserveInLane("evm:1", "*", "*", nil)),
			"throttled tier:fallback dropped by preferTag must remain reserve-eligible")
	})
}

func TestReserveInLane_SkipsStaticFiltersRescuesDynamicAndPrefer(t *testing.T) {
	specs := []struct {
		id     string
		vendor string
		tags   []string
	}{
		{id: "p-main", vendor: "acme", tags: []string{"tier:main", "region:us"}},
		{id: "p-banned-tag", vendor: "acme", tags: []string{"tier:restricted", "region:us"}},
		{id: "p-banned-id", vendor: "acme", tags: []string{"tier:main", "region:us"}},
		{id: "p-banned-vendor", vendor: "blocked-vendor", tags: []string{"tier:main", "region:us"}},
		{id: "p-erroring", vendor: "acme", tags: []string{"tier:main", "region:us"}},
		{id: "fb-soft", vendor: "acme", tags: []string{common.TagTierFallback, "region:us"}},
	}

	cases := []struct {
		name        string
		eval        string
		errorIDs    []string
		wantOrdered []string
		wantReserve []string
	}{
		{
			name:        "excludeTag never bypassed while excludeIf and preferTag are rescued",
			eval:        `(u) => u.excludeTag('tier:restricted').excludeIf(all(samplesAbove(10), errorRateAbove(0.7))).preferTag('!tier:fallback', { minHealthy: 1, fallback: 'tier:fallback' })`,
			errorIDs:    []string{"p-erroring", "p-banned-tag"},
			wantOrdered: []string{"p-main", "p-banned-id", "p-banned-vendor"},
			wantReserve: []string{"p-erroring", "fb-soft"},
		},
		{
			name:        "excludeIf before excludeTag still blocks static tag from reserve",
			eval:        `(u) => u.excludeIf(all(samplesAbove(10), errorRateAbove(0.7))).excludeTag('tier:restricted').preferTag('!tier:fallback', { minHealthy: 1, fallback: 'tier:fallback' })`,
			errorIDs:    []string{"p-erroring", "p-banned-tag"},
			wantOrdered: []string{"p-main", "p-banned-id", "p-banned-vendor"},
			wantReserve: []string{"p-erroring", "fb-soft"},
		},
		{
			name:        "byTag never bypassed while preferTag is rescued",
			eval:        `(u) => u.byTag(['tier:main', 'tier:fallback']).preferTag('!tier:fallback', { minHealthy: 1, fallback: 'tier:fallback' })`,
			wantOrdered: []string{"p-main", "p-banned-id", "p-banned-vendor", "p-erroring"},
			wantReserve: []string{"fb-soft"},
		},
		{
			name:        "excludeId never bypassed even when also excluded by excludeIf",
			eval:        `(u) => u.excludeIf(all(samplesAbove(10), errorRateAbove(0.7))).excludeId('p-banned-id').excludeId('p-erroring')`,
			errorIDs:    []string{"p-erroring"},
			wantOrdered: []string{"p-main", "p-banned-tag", "p-banned-vendor", "fb-soft"},
			wantReserve: nil,
		},
		{
			name:        "byId never bypassed",
			eval:        `(u) => u.byId(['p-main', 'p-erroring']).excludeIf(all(samplesAbove(10), errorRateAbove(0.7)))`,
			errorIDs:    []string{"p-erroring"},
			wantOrdered: []string{"p-main"},
			wantReserve: []string{"p-erroring"},
		},
		{
			name:        "excludeVendor never bypassed",
			eval:        `(u) => u.excludeVendor('blocked-vendor').excludeIf(all(samplesAbove(10), errorRateAbove(0.7)))`,
			errorIDs:    []string{"p-erroring"},
			wantOrdered: []string{"p-main", "p-banned-tag", "p-banned-id", "fb-soft"},
			wantReserve: []string{"p-erroring"},
		},
		{
			name:        "byVendor never bypassed",
			eval:        `(u) => u.byVendor('acme').excludeIf(all(samplesAbove(10), errorRateAbove(0.7)))`,
			errorIDs:    []string{"p-erroring"},
			wantOrdered: []string{"p-main", "p-banned-tag", "p-banned-id", "fb-soft"},
			wantReserve: []string{"p-erroring"},
		},
		{
			name:        "byType never bypassed",
			eval:        `(u) => u.byType('svm')`,
			wantOrdered: []string{},
			wantReserve: nil,
		},
		{
			name:        "where never bypassed",
			eval:        `(u) => u.where({ vendor: 'acme', tag: 'tier:main' }).excludeIf(all(samplesAbove(10), errorRateAbove(0.7)))`,
			errorIDs:    []string{"p-erroring"},
			wantOrdered: []string{"p-main", "p-banned-id"},
			wantReserve: []string{"p-erroring"},
		},
		{
			name:        "whereNot never bypassed",
			eval:        `(u) => u.whereNot({ tag: 'tier:restricted', vendor: 'blocked-vendor' }).excludeIf(all(samplesAbove(10), errorRateAbove(0.7)))`,
			errorIDs:    []string{"p-erroring"},
			wantOrdered: []string{"p-main", "p-banned-id", "fb-soft"},
			wantReserve: []string{"p-erroring"},
		},
		{
			name:        "preferVendor soft preference IS rescued",
			eval:        `(u) => u.preferVendor('acme', { minHealthy: 1, fallback: 'blocked-vendor' })`,
			wantOrdered: []string{"p-main", "p-banned-tag", "p-banned-id", "p-erroring", "fb-soft"},
			wantReserve: []string{"p-banned-vendor"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			logger := zerolog.Nop()
			tracker := health.NewTracker(&logger, "p1", time.Minute)
			ups := mkUpsWithTags(specs)

			errSet := map[string]bool{}
			for _, id := range tc.errorIDs {
				errSet[id] = true
			}

			cfg := &common.SelectionPolicyConfig{
				EvalInterval:         0,
				EvalTimeout:          common.Duration(500 * time.Millisecond),
				EvalFunc:             tc.eval,
				DisableTickerForTest: true,
			}
			require.NoError(t, cfg.SetDefaults())

			engine := policy.NewEngine(ctx, &logger, "p1", tracker, stdlib.Install, nil)
			defer engine.Stop()
			require.NoError(t, engine.RegisterNetwork("evm:1", "", func() []common.Upstream { return ups }, cfg))

			for _, u := range ups {
				if errSet[u.Id()] {
					seedErrors(tracker, u, "*", 5, 25, 10*time.Millisecond)
				} else {
					seedClean(tracker, u, "*", 30, 10*time.Millisecond)
				}
			}

			policy.TickForTest(engine, "evm:1", "*")
			require.Equal(t, tc.wantOrdered, ids(engine.GetOrdered("evm:1", "*", "*")))
			if tc.wantReserve == nil {
				require.Empty(t, engine.ReserveInLane("evm:1", "*", "*", nil))
			} else {
				require.Equal(t, tc.wantReserve, reserveIDs(engine.ReserveInLane("evm:1", "*", "*", nil)))
			}
		})
	}
}

func TestStdlib_DemoteIf(t *testing.T) {
	t.Run("stably moves matching upstreams to tail without excluding and records step log", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		logger := zerolog.Nop()
		tracker := health.NewTracker(&logger, "p1", time.Minute)

		ups := mkUps("u1", "u2", "u3", "u4")
		cfg := &common.SelectionPolicyConfig{
			EvalInterval:         0,
			EvalTimeout:          common.Duration(500 * time.Millisecond),
			EvalFunc:             `(upstreams) => upstreams.demoteIf(all(samplesAbove(10), throttleRateAbove(0.4)))`,
			DisableTickerForTest: true,
		}
		require.NoError(t, cfg.SetDefaults())

		engine := policy.NewEngine(ctx, &logger, "p1", tracker, stdlib.Install, nil)
		defer engine.Stop()
		engine.SetStepLogEnabled(true)
		require.NoError(t, engine.RegisterNetwork("evm:1", "", func() []common.Upstream { return ups }, cfg))

		seedThrottled(tracker, ups[0], "*", 10, 20, 10*time.Millisecond) // u1 throttled
		seedClean(tracker, ups[1], "*", 30, 10*time.Millisecond)         // u2 clean
		seedThrottled(tracker, ups[2], "*", 10, 20, 10*time.Millisecond) // u3 throttled
		seedClean(tracker, ups[3], "*", 30, 10*time.Millisecond)         // u4 clean

		policy.TickForTest(engine, "evm:1", "*")
		require.Equal(t, []string{"u2", "u4", "u1", "u3"}, ids(engine.GetOrdered("evm:1", "*", "*")),
			"demoteIf must preserve relative order in both kept and demoted halves")
		require.Empty(t, engine.GetExcluded("evm:1", "*", "*"), "demoteIf must not exclude upstreams")
		require.Empty(t, engine.ReserveInLane("evm:1", "*", "*", nil))

		decisions := engine.RecentDecisions("evm:1", "*", "*", 1)
		require.Len(t, decisions, 1)
		require.Len(t, decisions[0].Output.StepLog, 1)
		step := decisions[0].Output.StepLog[0]
		assert.Equal(t, "demoteIf", step.Step)
		assert.True(t, step.Reordered)
		assert.Empty(t, step.Dropped)
		assert.Empty(t, step.Added)
		assert.Equal(t, []string{"u1", "u2", "u3", "u4"}, step.InIDs)
		assert.Equal(t, []string{"u2", "u4", "u1", "u3"}, step.OutIDs)
	})

	t.Run("demoteIf followed by stickyPrimary yields demoted incumbent and keeps remaining peers sticky", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		logger := zerolog.Nop()
		tracker := health.NewTracker(&logger, "p1", time.Minute)

		ups := mkUps("u1", "u2", "u3")
		cfg := &common.SelectionPolicyConfig{
			EvalInterval: 0,
			EvalTimeout:  common.Duration(500 * time.Millisecond),
			EvalFunc: `(upstreams) => upstreams
				.sortByScore(PREFER_FASTEST)
				.demoteIf(all(samplesAbove(10), throttleRateAbove(0.4)))
				.stickyPrimary({ hysteresis: 0.30, minSwitchInterval: '30s' })`,
			DisableTickerForTest: true,
		}
		require.NoError(t, cfg.SetDefaults())

		engine := policy.NewEngine(ctx, &logger, "p1", tracker, stdlib.Install, nil)
		defer engine.Stop()
		require.NoError(t, engine.RegisterNetwork("evm:1", "", func() []common.Upstream { return ups }, cfg))

		seedClean(tracker, ups[0], "*", 30, 10*time.Millisecond)
		seedClean(tracker, ups[1], "*", 30, 20*time.Millisecond)
		seedClean(tracker, ups[2], "*", 30, 30*time.Millisecond)

		// Tick 1: u1 becomes sticky primary.
		policy.TickForTest(engine, "evm:1", "*")
		require.Equal(t, []string{"u1", "u2", "u3"}, ids(engine.GetOrdered("evm:1", "*", "*")))

		// Tick 2: u1 becomes throttled while inside the 30s sticky cooldown -> u2 takes over immediately.
		seedThrottled(tracker, ups[0], "*", 0, 50, 10*time.Millisecond)
		policy.TickForTest(engine, "evm:1", "*")
		require.Equal(t, []string{"u2", "u3", "u1"}, ids(engine.GetOrdered("evm:1", "*", "*")))

		// Tick 3: u3 gets slightly faster than u2, still inside cooldown -> u2 stays sticky (no flapping).
		for i := 0; i < 30; i++ {
			tracker.RecordUpstreamRequest(ups[1], "*", common.DataFinalityStateUnknown)
			tracker.RecordUpstreamDuration(ups[1], "*", 40*time.Millisecond, true, "none", common.DataFinalityStateUnknown, "n/a")
			tracker.RecordUpstreamRequest(ups[2], "*", common.DataFinalityStateUnknown)
			tracker.RecordUpstreamDuration(ups[2], "*", 5*time.Millisecond, true, "none", common.DataFinalityStateUnknown, "n/a")
		}
		policy.TickForTest(engine, "evm:1", "*")
		require.Equal(t, []string{"u2", "u3", "u1"}, ids(engine.GetOrdered("evm:1", "*", "*")),
			"u2 must hold stickyPrimary once u1 yields via demoteIf")
	})

	t.Run("non-function predicate is a graceful no-op", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		logger := zerolog.Nop()
		tracker := health.NewTracker(&logger, "p1", time.Minute)

		ups := mkUps("u1", "u2")
		cfg := &common.SelectionPolicyConfig{
			EvalInterval:         0,
			EvalTimeout:          common.Duration(500 * time.Millisecond),
			EvalFunc:             `(upstreams) => upstreams.demoteIf(null)`,
			DisableTickerForTest: true,
		}
		require.NoError(t, cfg.SetDefaults())

		engine := policy.NewEngine(ctx, &logger, "p1", tracker, stdlib.Install, nil)
		defer engine.Stop()
		require.NoError(t, engine.RegisterNetwork("evm:1", "", func() []common.Upstream { return ups }, cfg))
		policy.TickForTest(engine, "evm:1", "*")
		require.Equal(t, []string{"u1", "u2"}, ids(engine.GetOrdered("evm:1", "*", "*")))
	})
}
