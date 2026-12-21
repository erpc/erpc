package stdlib_test

import (
	"context"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/health"
	"github.com/erpc/erpc/internal/policy"
	"github.com/erpc/erpc/internal/policy/stdlib"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func evalOnce(t *testing.T, eval string, ups []common.Upstream) []string {
	t.Helper()
	engine, _, _, cancel := newTestEngine(t, eval)
	defer cancel()
	defer engine.Stop()
	cfg := &common.SelectionPolicyConfig{
		EvalInterval:         0,
		EvalTimeout:          common.Duration(50 * time.Millisecond),
		EvalFunc:             eval,
		DisableTickerForTest: true,
	}
	require.NoError(t, cfg.SetDefaults())
	require.NoError(t, engine.RegisterNetwork("evm:1", "", func() []common.Upstream { return ups }, cfg))
	return ids(engine.GetOrdered("evm:1", "*", "*"))
}

func TestDemoteIf_StablePartition(t *testing.T) {
	ups := mkUps("a", "b", "c", "d")
	require.Equal(t, []string{"b", "d", "a", "c"}, evalOnce(t, `(u, ctx) => u.demoteIf(x => x.id === 'a' || x.id === 'c')`, ups))
	require.Equal(t, []string{"a", "b", "c", "d"}, evalOnce(t, `(u, ctx) => u.demoteIf(null)`, ups))
	require.Equal(t, []string{"a", "b", "c", "d"}, evalOnce(t, `(u, ctx) => u.demoteIf(() => true)`, ups))
}

func TestDefaultPolicy_DemotesThrottledAndKeepsCordonedOut(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logger := zerolog.Nop()
	tracker := health.NewTracker(&logger, "test", time.Minute)
	ups := mkUps("rpc-a", "rpc-b", "rpc-lag", "rpc-cordoned")
	rpcA, rpcB, rpcLag, rpcCordoned := ups[0], ups[1], ups[2], ups[3]

	// Seed rpc-a as healthy; rpc-b as 50% throttled (synced); rpc-lag as 25
	// blocks behind; rpc-cordoned as cordoned.
	for range 20 {
		tracker.RecordUpstreamRequest(rpcA, "*", common.DataFinalityStateUnknown)
		tracker.RecordUpstreamDuration(rpcA, "*", 10*time.Millisecond, true, "none", common.DataFinalityStateUnknown, "test")
	}
	for range 10 {
		tracker.RecordUpstreamRequest(rpcB, "*", common.DataFinalityStateUnknown)
		tracker.RecordUpstreamDuration(rpcB, "*", 5*time.Millisecond, true, "none", common.DataFinalityStateUnknown, "test")
		tracker.RecordUpstreamRequest(rpcB, "*", common.DataFinalityStateUnknown)
		tracker.RecordUpstreamRemoteRateLimited(ctx, rpcB, "*", nil)
	}
	tracker.SetLatestBlockNumber(rpcA, 1000, 0)
	tracker.SetLatestBlockNumber(rpcB, 1000, 0)
	tracker.SetLatestBlockNumber(rpcLag, 975, 0)
	tracker.Cordon(rpcCordoned, "*", "maintenance")

	cfg := &common.SelectionPolicyConfig{
		EvalInterval:         common.Duration(0),
		EvalTimeout:          common.Duration(500 * time.Millisecond),
		DisableTickerForTest: true,
	}
	require.NoError(t, cfg.SetDefaults())

	engine := policy.NewEngine(ctx, &logger, "p1", tracker, stdlib.Install, nil)
	defer engine.Stop()
	require.NoError(t, engine.RegisterNetwork("evm:1", "", func() []common.Upstream { return ups }, cfg))

	// rpc-a must be primary, rpc-b demoted to tail (still present for 429 retry),
	// rpc-lag excluded by lag rule, and rpc-cordoned excluded by removeCordoned.
	require.Equal(t, []string{"rpc-a", "rpc-b"}, ids(engine.GetOrdered("evm:1", "*", "*")))

	// Even when all uncordoned upstreams fail health excludes, whenEmpty(() => uncordoned)
	// must NOT revive rpc-cordoned.
	tracker.SetLatestBlockNumber(rpcA, 970, 0)
	tracker.SetLatestBlockNumber(rpcB, 970, 0)
	tracker.SetLatestBlockNumber(rpcCordoned, 1000, 0)
	policy.TickForTest(engine, "evm:1", "*")

	afterOutage := ids(engine.GetOrdered("evm:1", "*", "*"))
	require.NotContains(t, afterOutage, "rpc-cordoned", "whenEmpty must never revive cordoned upstreams")
	require.Contains(t, afterOutage, "rpc-a")
	require.Contains(t, afterOutage, "rpc-b")
}
