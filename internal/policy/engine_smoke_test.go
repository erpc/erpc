package policy_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/health"
	"github.com/erpc/erpc/internal/policy"
	policystdlib "github.com/erpc/erpc/internal/policy/stdlib"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

// fakeUpstream is a minimal `common.Upstream` for engine smoke tests.
type fakeUpstream struct {
	id           string
	tier         string
	ignoreMethod string
}

func (f *fakeUpstream) Id() string           { return f.id }
func (f *fakeUpstream) VendorName() string   { return "test" }
func (f *fakeUpstream) NetworkId() string    { return "evm:1" }
func (f *fakeUpstream) NetworkLabel() string { return "evm:1" }
func (f *fakeUpstream) Config() *common.UpstreamConfig {
	cfg := &common.UpstreamConfig{Id: f.id}
	if f.tier != "" {
		cfg.Tags = []string{"tier:" + f.tier}
	}
	return cfg
}
func (f *fakeUpstream) Logger() *zerolog.Logger { l := zerolog.Nop(); return &l }
func (f *fakeUpstream) Vendor() common.Vendor   { return nil }
func (f *fakeUpstream) Tracker() common.HealthTracker {
	return nil
}
func (f *fakeUpstream) Forward(ctx context.Context, nq *common.NormalizedRequest, byPassMethodExclusion, isHedgeAttempt bool) (*common.NormalizedResponse, error) {
	return nil, nil
}
func (f *fakeUpstream) Cordon(method, reason string)   {}
func (f *fakeUpstream) Uncordon(method, reason string) {}
func (f *fakeUpstream) IgnoreMethod(method string)     {}
func (f *fakeUpstream) ShouldHandleMethod(method string) (bool, error) {
	if f.ignoreMethod != "" && method == f.ignoreMethod {
		return false, nil
	}
	return true, nil
}

// TestEngine_IdentityPolicy_PassesThrough runs the simplest possible eval —
// `(upstreams, ctx) => upstreams` — and verifies the engine returns the
// upstreams in registration order.
func TestEngine_IdentityPolicy_PassesThrough(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logger := zerolog.Nop()
	tracker := health.NewTracker(&logger, "test", time.Minute)

	cfg := &common.SelectionPolicyConfig{
		EvalInterval: common.Duration(50 * time.Millisecond),
		EvalTimeout:  common.Duration(10 * time.Millisecond),
		// Distinct from `common.DefaultSelectionPolicySource` so the engine
		// does NOT auto-upgrade to the rich default policy.
		EvalFunc: "(ups, _ctx) => ups",
	}
	require.NoError(t, cfg.SetDefaults())
	require.NoError(t, cfg.Validate())

	engine := policy.NewEngine(ctx, &logger, "p1", tracker, nil, nil)
	defer engine.Stop()

	ups := []common.Upstream{
		&fakeUpstream{id: "rpc1", tier: "main"},
		&fakeUpstream{id: "rpc2", tier: "main"},
		&fakeUpstream{id: "rpc3", tier: "fallback"},
	}
	require.NoError(t, engine.RegisterNetwork("evm:1", "", func() []common.Upstream { return ups }, cfg))

	ordered := engine.GetOrdered("evm:1", "*", "*")
	require.Len(t, ordered, 3)
	require.Equal(t, "rpc1", ordered[0].Id())
	require.Equal(t, "rpc2", ordered[1].Id())
	require.Equal(t, "rpc3", ordered[2].Id())
}

// TestEngine_OverrideOrderForTest exercises the test-only helper that the
// retry/hedge/failsafe migration depends on (Phase 2.3).
func TestEngine_OverrideOrderForTest(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logger := zerolog.Nop()
	tracker := health.NewTracker(&logger, "test", time.Minute)

	cfg := &common.SelectionPolicyConfig{
		EvalInterval: common.Duration(0), // frozen: only manual ticks
		EvalTimeout:  common.Duration(10 * time.Millisecond),
	}
	require.NoError(t, cfg.SetDefaults())

	engine := policy.NewEngine(ctx, &logger, "p1", tracker, nil, nil)
	defer engine.Stop()

	ups := []common.Upstream{
		&fakeUpstream{id: "rpc1"},
		&fakeUpstream{id: "rpc2"},
		&fakeUpstream{id: "rpc3"},
	}
	require.NoError(t, engine.RegisterNetwork("evm:1", "", func() []common.Upstream { return ups }, cfg))

	policy.OverrideOrderForTest(engine, "evm:1", "rpc3", "rpc1")
	ordered := engine.GetOrdered("evm:1", "*", "*")
	require.Len(t, ordered, 2)
	require.Equal(t, "rpc3", ordered[0].Id())
	require.Equal(t, "rpc1", ordered[1].Id())
}

// TestEngine_SweepIdleSlots verifies the engine evicts narrow slots
// that have gone silent past `idleEvictionAfter`. Defends against
// method-flood: a malicious client hitting random JSON-RPC method
// names would otherwise grow the slot map unbounded (one slot per
// distinct method × finality combo when evalScope opts in).
//
// Properties asserted:
//
//  1. Narrow slots (specific method, with evalScope=network-method)
//     lazy-create on first GetOrdered and DO get evicted after
//     idleEvictionAfter elapses.
//  2. The network wildcard slot (`("*", "*")`) is NEVER evicted, no
//     matter how long it sits idle — it's the cold-start fallback.
//  3. A hot narrow slot (re-touched on every sweep cycle) survives.
func TestEngine_SweepIdleSlots(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logger := zerolog.Nop()
	tracker := health.NewTracker(&logger, "test", time.Minute)

	cfg := &common.SelectionPolicyConfig{
		// EvalInterval=0 freezes auto-ticking — combined with
		// DisableTickerForTest=true, slot timestamps don't refresh
		// behind our back while we wait for the idle threshold to
		// elapse. The initial sync tick at RegisterNetwork still runs
		// (it's separate from the ticker), so the wildcard slot's
		// cache is populated for the GetOrdered fallback to hit.
		EvalInterval:         common.Duration(0),
		EvalTimeout:          common.Duration(500 * time.Millisecond),
		EvalScope:            common.EvalScopeNetworkMethod, // lazy per-method slots
		EvalFunc:             `(ups, _ctx) => ups`,          // trivial pass-through
		DisableTickerForTest: true,
	}
	require.NoError(t, cfg.SetDefaults())

	engine := policy.NewEngine(ctx, &logger, "p1", tracker, nil, nil)
	defer engine.Stop()
	// Aggressive threshold so the sweep test doesn't have to wait an hour.
	engine.SetIdleEvictionAfter(50 * time.Millisecond)

	ups := []common.Upstream{
		&fakeUpstream{id: "rpc1"},
		&fakeUpstream{id: "rpc2"},
	}
	require.NoError(t, engine.RegisterNetwork("evm:1", "", func() []common.Upstream { return ups }, cfg))

	// Simulate the method-flood: 50 unique JSON-RPC method names, each
	// touched once via GetOrdered (which lazy-creates the slot).
	for i := 0; i < 50; i++ {
		_ = engine.GetOrdered("evm:1", fmt.Sprintf("eth_random%d", i), "*")
	}
	// One method that we'll keep alive across the wait.
	const hotMethod = "eth_blockNumber"
	_ = engine.GetOrdered("evm:1", hotMethod, "*")

	// Wildcard slot (created at RegisterNetwork) + 50 random + 1 hot = 52.
	require.Equal(t, 52, policy.SlotCountForTest(engine),
		"flood should have lazy-created 50 narrow slots plus the hot one + wildcard")

	// Wait past the idle threshold, then sweep.
	time.Sleep(100 * time.Millisecond)
	// Re-touch the hot slot RIGHT BEFORE the sweep so it survives.
	_ = engine.GetOrdered("evm:1", hotMethod, "*")
	policy.SweepIdleSlotsForTest(engine)

	// Now: wildcard + hot = 2.
	got := policy.SlotCountForTest(engine)
	require.Equal(t, 2, got,
		"after sweep, only the wildcard slot + the hot method's slot should remain (got %d)", got)

	// Sanity: the wildcard slot is still alive AND its slot key
	// remains in the engine's map.
	wildcardOK := false
	wildcardCacheLen := -1
	policy.WalkSlotsForTest(engine, func(network, method, finality string, cacheLen int) {
		if network == "evm:1" && method == "*" && finality == "*" {
			wildcardOK = true
			wildcardCacheLen = cacheLen
		}
	})
	require.True(t, wildcardOK, "wildcard slot ('*', '*') must NOT be evicted")
	// Initial RegisterNetwork tick populated the cache, sweep didn't
	// touch it — the wildcard cache should still hold both upstreams.
	require.Equal(t, 2, wildcardCacheLen,
		"wildcard cache should still hold both upstreams after the sweep (got %d)", wildcardCacheLen)
}

// TestEngine_PerMethodSlotFiltersNonServingUpstreams verifies independently of
// Forward that a network-method slot excludes method-ignoring upstreams before
// running selection rules, so whenEmpty sees an empty pool and restores the
// serving upstream instead of leaving only the ignoring upstream.
func TestEngine_PerMethodSlotFiltersNonServingUpstreams(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logger := zerolog.Nop()
	tracker := health.NewTracker(&logger, "test", time.Minute)
	const method = "debug_traceBlockByNumber"

	ignorer := &fakeUpstream{id: "rpc-ignorer", ignoreMethod: method}
	tracer := &fakeUpstream{id: "rpc-tracer"}

	// Give the serving upstream a 100% error rate on the method so excludeIf
	// drops it, while the ignoring upstream has zero samples and zero errors.
	for range 5 {
		tracker.RecordUpstreamRequest(tracer, method, common.DataFinalityStateUnknown)
		tracker.RecordUpstreamFailure(tracer, method, common.DataFinalityStateUnknown, fmt.Errorf("upstream failed"))
	}

	cfg := &common.SelectionPolicyConfig{
		EvalInterval:         common.Duration(0),
		EvalTimeout:          common.Duration(500 * time.Millisecond),
		EvalScope:            common.EvalScopeNetworkMethod,
		EvalFunc:             `(upstreams, _ctx) => upstreams.excludeIf(u => u.metrics.errorRate > 0.5).whenEmpty(() => upstreams)`,
		DisableTickerForTest: true,
	}
	require.NoError(t, cfg.SetDefaults())

	engine := policy.NewEngine(ctx, &logger, "p1", tracker, policystdlib.Install, nil)
	defer engine.Stop()

	ups := []common.Upstream{ignorer, tracer}
	require.NoError(t, engine.RegisterNetwork("evm:1", "", func() []common.Upstream { return ups }, cfg))

	// Touch the method slot so it is created, then tick it directly.
	_ = engine.GetOrdered("evm:1", method, "*")
	policy.TickForTest(engine, "evm:1", method)

	ordered := engine.GetOrdered("evm:1", method, "*")
	require.Len(t, ordered, 1, "method slot must contain only the serving upstream restored by whenEmpty")
	require.Equal(t, "rpc-tracer", ordered[0].Id())
}

func TestEngine_GetOrderedForSubset(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logger := zerolog.Nop()
	tracker := health.NewTracker(&logger, "test", time.Minute)

	fast := &fakeUpstream{id: "rpc-fast", tier: "main", ignoreMethod: "trace_block"}
	traceSynced := &fakeUpstream{id: "rpc-trace-synced", tier: "main"}
	traceLag := &fakeUpstream{id: "rpc-trace-lag", tier: "main"}
	traceCordoned := &fakeUpstream{id: "rpc-trace-cordoned", tier: "main"}
	traceFallback := &fakeUpstream{id: "rpc-trace-fallback", tier: "fallback"}

	// Network tip is 1000; rpc-trace-lag is 30 blocks behind.
	tracker.SetLatestBlockNumber(fast, 1000, 0)
	tracker.SetLatestBlockNumber(traceSynced, 1000, 0)
	tracker.SetLatestBlockNumber(traceLag, 970, 0)
	tracker.SetLatestBlockNumber(traceCordoned, 1000, 0)
	tracker.SetLatestBlockNumber(traceFallback, 1000, 0)
	tracker.Cordon(traceCordoned, "*", "operator")

	// Make rpc-fast fastest so the wildcard slot selects it as network sticky primary.
	for range 15 {
		tracker.RecordUpstreamRequest(fast, "*", common.DataFinalityStateUnknown)
		tracker.RecordUpstreamDuration(fast, "*", 5*time.Millisecond, true, "none", common.DataFinalityStateUnknown, "test")
		tracker.RecordUpstreamRequest(traceSynced, "*", common.DataFinalityStateUnknown)
		tracker.RecordUpstreamDuration(traceSynced, "*", 40*time.Millisecond, true, "none", common.DataFinalityStateUnknown, "test")
	}

	cfg := &common.SelectionPolicyConfig{
		EvalInterval:         common.Duration(0),
		EvalTimeout:          common.Duration(500 * time.Millisecond),
		DisableTickerForTest: true,
	}
	require.NoError(t, cfg.SetDefaults())

	engine := policy.NewEngine(ctx, &logger, "p1", tracker, policystdlib.Install, nil)
	defer engine.Stop()
	engine.SetIdleEvictionAfter(40 * time.Millisecond)

	all := []common.Upstream{fast, traceSynced, traceLag, traceCordoned, traceFallback}
	require.NoError(t, engine.RegisterNetwork("evm:1", "", func() []common.Upstream { return all }, cfg))

	// Wildcard slot primary is rpc-fast.
	wildBefore := engine.GetOrdered("evm:1", "*", "*")
	require.NotEmpty(t, wildBefore)
	require.Equal(t, fast.Id(), wildBefore[0].Id())

	// Concurrent first calls to GetOrderedForSubset must be race-free and return
	// the policy's exact order immediately on the very first call:
	// - rpc-trace-cordoned dropped by removeCordoned()
	// - rpc-trace-lag dropped by blockNumberLagAbove(16)
	// - rpc-trace-fallback kept out of primary tier by preferTag('!tier:fallback')
	// leaving only rpc-trace-synced.
	subsetIDs := []string{traceFallback.Id(), traceLag.Id(), traceCordoned.Id(), traceSynced.Id()}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, _ := engine.GetOrderedForSubset("evm:1", "trace_block", "*", subsetIDs)
			require.Len(t, got, 1)
			require.Equal(t, traceSynced.Id(), got[0].Id())
		}()
	}
	wg.Wait()

	// Subset slot uses local stickiness and must NOT overwrite the wildcard
	// slot's sticky primary even after another tick.
	policy.TickForTest(engine, "evm:1", "*")
	wildAfter := engine.GetOrdered("evm:1", "*", "*")
	require.NotEmpty(t, wildAfter)
	require.Equal(t, fast.Id(), wildAfter[0].Id(), "subset slot must not disturb network-wide sticky primary")

	// Idle subset slot is swept cleanly by the engine's idle eviction loop.
	require.Equal(t, 2, policy.SlotCountForTest(engine))
	time.Sleep(60 * time.Millisecond)
	policy.SweepIdleSlotsForTest(engine)
	require.Equal(t, 1, policy.SlotCountForTest(engine), "idle capability-subset slot must be evicted")
}
