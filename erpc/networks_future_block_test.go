package erpc

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/architecture/evm"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/consensus"
	"github.com/erpc/erpc/telemetry"
	"github.com/erpc/erpc/test/chainsim"
	"github.com/erpc/erpc/util"
	"github.com/h2non/gock"
	promUtil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mockGetBlockByNumberNonNull makes every listed upstream answer
// eth_getBlockByNumber with a NON-null sentinel block (number 0x270f). The
// future-block short-circuit, when it fires, never dispatches — so the caller
// sees null. Asserting null vs. the sentinel cleanly distinguishes
// "short-circuited" from "dispatched". (eth_chainId is mocked by the setup
// helper already.)
func mockGetBlockByNumberNonNull(ids ...string) {
	for _, id := range ids {
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					return strings.Contains(util.SafeReadBody(r), "eth_getBlockByNumber")
				}).
				Reply(200).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":{"number":"0x270f","hash":"0xabc"}}`))
		})
	}
}

// A concrete block number beyond every eligible upstream's head can be served by
// no upstream yet, so erpc must return the truthful null immediately instead of
// dispatching + hedging across upstreams that all return empty.
func TestForward_FutureBlock_ShortCircuitsToNull(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	network, _ := setupServedTipNetwork(t, ctx, []servedTipFixture{
		{id: "fb1", chainID: 123, latestBlock: 100},
		{id: "fb2", chainID: 123, latestBlock: 99},
		{id: "fb3", chainID: 123, latestBlock: 98},
	})
	network.cfg.Evm.ShortCircuitFutureBlocks = util.BoolPtr(true)
	sampleBlockTime(t, network)
	mockGetBlockByNumberNonNull("fb1", "fb2", "fb3")

	// max observed head = 100; block 105 (0x69) is beyond every upstream.
	req := common.NewNormalizedRequest([]byte(
		`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["0x69",false]}`))
	resp, err := network.Forward(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, common.ResultAbsent, resp.ResultPresence(ctx),
		"block 105 > max head 100 must short-circuit to null without dispatch")
}

// A block far above the ceiling whose reports are older than 1 bt is
// decided again after the stale ones are Asked (spec §6.4). A report that
// was fresh when the Ask began, and so was not Asked, ages past 1 bt while
// the Ask runs; the block is still future, null with no dispatch (row K7):
// the Ask refreshed what was stale at its start.
func TestForward_FutureBlock_ShortCircuitSurvivesSlowStaleAsk(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	network, ups := setupServedTipNetwork(t, ctx, []servedTipFixture{
		{id: "fs1", chainID: 123, latestBlock: 100},
		{id: "fs2", chainID: 123, latestBlock: 100},
		{id: "fs3", chainID: 123, latestBlock: 100},
	})
	network.cfg.Evm.ShortCircuitFutureBlocks = util.BoolPtr(true)
	sampleBlockTime(t, network) // bt 1s
	// fs2 and fs3 answer an Ask half a block time later.
	for _, id := range []string{"fs2", "fs3"} {
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					return r.URL.Host == id+".localhost" && strings.Contains(body, "eth_getBlockByNumber") && strings.Contains(body, `"latest"`)
				}).
				Reply(200).
				Delay(500 * time.Millisecond).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":{"number":"0x65","timestamp":"0x6702a8f0"}}`))
		})
	}
	var dispatched atomic.Int64
	mockGetBlockByNumberAt("0x44d", futureBlockSentinel, &dispatched, "fs1", "fs2", "fs3")

	// fs2 and fs3 last reported at setup, more than 1 bt ago; fs1 reports
	// now and is 0.7 bt old when the request arrives.
	time.Sleep(1200 * time.Millisecond)
	ups[0].EvmStatePoller().SuggestLatestBlock(101, time.Now())
	time.Sleep(700 * time.Millisecond)

	resp := forwardGetBlockByNumber(t, ctx, network, "0x44d") // 1101
	assert.Equal(t, common.ResultAbsent, resp.ResultPresence(ctx), "a block 1000 above the ceiling is null")
	assert.Zero(t, dispatched.Load(), "and never dispatched")
}

// On a halted chain every report ages. A block far above where the
// reports put the chain now, the blocks made since each counted (spec
// §6.4 near future), is future at once: null with no dispatch on every
// request, and no stale upstream is Asked for it.
func TestForward_FutureBlock_HaltedChainFarBlockAsksNothing(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ids := []string{"hc1", "hc2", "hc3"}
	network, _ := setupServedTipNetwork(t, ctx, []servedTipFixture{
		{id: ids[0], chainID: 123, latestBlock: 100},
		{id: ids[1], chainID: 123, latestBlock: 100},
		{id: ids[2], chainID: 123, latestBlock: 100},
	})
	network.cfg.Evm.ShortCircuitFutureBlocks = util.BoolPtr(true)
	sampleBlockTime(t, network)
	// The fixture chain's header times feed the sample too: bt is near 1s.
	bt := network.EvmBlockTime()
	// As a registry's network does: every poll's header goes through intake.
	network.sources.start(ctx)
	var polls atomic.Int64
	for _, id := range ids {
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					if r.URL.Host != id+".localhost" || !strings.Contains(body, "eth_getBlockByNumber") || !strings.Contains(body, `"latest"`) {
						return false
					}
					polls.Add(1)
					return true
				}).
				Reply(200).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":` + string(tipHead("a", 100)) + `}`))
		})
	}
	var dispatched atomic.Int64
	mockGetBlockByNumberAt("0x44d", futureBlockSentinel, &dispatched, ids...)

	for round := 1; round <= 3; round++ {
		// Every report is older than 1 bt: the request still Asks none.
		time.Sleep(bt + 200*time.Millisecond)
		before := polls.Load()
		resp := forwardGetBlockByNumber(t, ctx, network, "0x44d") // 1101
		assert.Zero(t, polls.Load()-before, "round %d: the request Asks no stale upstream", round)
		assert.Equal(t, common.ResultAbsent, resp.ResultPresence(ctx), "round %d: a block 1001 above a halted chain is null", round)
		assert.Zero(t, dispatched.Load(), "round %d: and never dispatched", round)
	}
}

// A request at (or below) the max observed head must dispatch normally — the
// short-circuit must not over-fire and swallow blocks an upstream actually has.
func TestForward_FutureBlock_AtMaxHead_Dispatches(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	network, _ := setupServedTipNetwork(t, ctx, []servedTipFixture{
		{id: "fb1", chainID: 123, latestBlock: 100},
		{id: "fb2", chainID: 123, latestBlock: 99},
		{id: "fb3", chainID: 123, latestBlock: 98},
	})
	mockGetBlockByNumberNonNull("fb1", "fb2", "fb3")

	// block 100 (0x64) == max head → not future → dispatched → sentinel block.
	req := common.NewNormalizedRequest([]byte(
		`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["0x64",false]}`))
	resp, err := network.Forward(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, resp)
	jrr, err := resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Contains(t, jrr.GetResultString(), "0x270f",
		"block at the head must be dispatched (served from upstream), not short-circuited")
}

func TestForward_FutureBlock_MixedStaticCapDispatchesWithinAvailableRange(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	network, _ := setupServedTipNetwork(t, ctx, []servedTipFixture{
		{id: "live", chainID: 123, latestBlock: 900},
		{id: "archive", chainID: 123, latestBlock: 1_200, upperExactBlock: 1_000},
	})
	mockGetBlockByNumberNonNull("live", "archive")

	req := common.NewNormalizedRequest([]byte(
		`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["0x3b6",false]}`))
	resp, err := network.Forward(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, resp)
	jrr, err := resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Contains(t, jrr.GetResultString(), "0x270f")
}

// The short-circuit is opt-in via evm.shortCircuitFutureBlocks; the default
// config (here: nil servedTip, no flag) must dispatch.
func TestForward_FutureBlock_ServedTipDisabled_Dispatches(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	network, _ := setupServedTipNetworkWith(t, ctx, []servedTipFixture{
		{id: "fb1", chainID: 123, latestBlock: 100},
		{id: "fb2", chainID: 123, latestBlock: 99},
		{id: "fb3", chainID: 123, latestBlock: 98},
	}, nil) // nil served-tip config => feature disabled
	mockGetBlockByNumberNonNull("fb1", "fb2", "fb3")

	req := common.NewNormalizedRequest([]byte(
		`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["0x69",false]}`))
	resp, err := network.Forward(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, resp)
	jrr, err := resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Contains(t, jrr.GetResultString(), "0x270f",
		"with served-tip disabled the short-circuit is off; request must dispatch")
}

// A "latest" tag carries no concrete future number (it resolves to a real block
// the upstream has), so it must never be short-circuited.
func TestForward_FutureBlock_LatestTag_Dispatches(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	network, _ := setupServedTipNetwork(t, ctx, []servedTipFixture{
		{id: "fb1", chainID: 123, latestBlock: 100},
		{id: "fb2", chainID: 123, latestBlock: 99},
		{id: "fb3", chainID: 123, latestBlock: 98},
	})
	mockGetBlockByNumberNonNull("fb1", "fb2", "fb3")

	req := common.NewNormalizedRequest([]byte(
		`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["latest",false]}`))
	resp, err := network.Forward(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, resp)
	jrr, err := resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Contains(t, jrr.GetResultString(), "0x270f",
		"latest tag has no concrete future number; must dispatch normally")
}

// mockGetBlockByNumberAt makes every listed upstream answer
// eth_getBlockByNumber for blockHex only, counting each dispatch. Matching the
// concrete number keeps the state poller's latest/finalized polls off it, so it
// can be registered before the network is set up.
func mockGetBlockByNumberAt(blockHex, result string, dispatched *atomic.Int64, ids ...string) {
	for _, id := range ids {
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					// gock runs every mock's filter on each request.
					if r.URL.Host != id+".localhost" {
						return false
					}
					body := util.SafeReadBody(r)
					if !strings.Contains(body, "eth_getBlockByNumber") || !strings.Contains(body, `"`+blockHex+`"`) {
						return false
					}
					dispatched.Add(1)
					return true
				}).
				Reply(200).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":` + result + `}`))
		})
	}
}

const futureBlockSentinel = `{"number":"0x270f","hash":"0xabc"}`

func forwardGetBlockByNumber(t *testing.T, ctx context.Context, network *Network, blockHex string) *common.NormalizedResponse {
	t.Helper()
	req := common.NewNormalizedRequest([]byte(
		`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["` + blockHex + `",false]}`))
	resp, err := network.Forward(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, resp)
	return resp
}

// evm.shortCircuitFutureBlocks enables the short-circuit without served-tip: a
// block above every head returns null and reaches no upstream.
func TestForward_FutureBlock_OptInWithoutServedTip_ShortCircuitsToNull(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()
	var dispatched atomic.Int64
	mockGetBlockByNumberAt("0x69", "null", &dispatched, "fb1", "fb2", "fb3")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	network, _ := setupServedTipNetworkWith(t, ctx, []servedTipFixture{
		{id: "fb1", chainID: 123, latestBlock: 100},
		{id: "fb2", chainID: 123, latestBlock: 99},
		{id: "fb3", chainID: 123, latestBlock: 98},
	}, nil)
	network.cfg.Evm.ShortCircuitFutureBlocks = util.BoolPtr(true)
	sampleBlockTime(t, network)

	// max head = 100; block 105 (0x69) is beyond every upstream.
	resp := forwardGetBlockByNumber(t, ctx, network, "0x69")
	assert.Equal(t, common.ResultAbsent, resp.ResultPresence(ctx),
		"block 105 > max head 100 must short-circuit to null")
	assert.Zero(t, dispatched.Load(),
		"a block beyond every upstream's head must not be dispatched to any upstream")
}

// Without served-tip "latest" is the corroborated (second-highest) head, but a
// block only the most-ahead upstream has is still servable: with the opt-in it
// must be dispatched, not nulled. One failed poll of the most-ahead upstream,
// a 429, is no failing poll (spec §6.1, §6.4 ceiling): its head stays in the
// ceiling, so the block is still dispatched.
func TestForward_FutureBlock_OptInWithoutServedTip_OnlyMostAheadHasBlock_Dispatches(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()
	var dispatched atomic.Int64
	mockGetBlockByNumberAt("0x64", futureBlockSentinel, &dispatched, "fb1", "fb2", "fb3")
	// Registered before the network starts, since building a gock mock
	// while pollers match requests is a data race; armed only around the Ask.
	var rateLimited atomic.Bool
	gockWhole("http://fb1.localhost", func(req *gock.Request) {
		req.Post("").
			Persist().
			Filter(func(r *http.Request) bool {
				if !rateLimited.Load() {
					return false
				}
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_getBlockByNumber") && strings.Contains(body, `"latest"`)
			}).
			Reply(429).
			JSON([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32005,"message":"rate limited"}}`))
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	network, ups := setupServedTipNetworkWith(t, ctx, []servedTipFixture{
		{id: "fb1", chainID: 123, latestBlock: 100},
		{id: "fb2", chainID: 123, latestBlock: 99},
		{id: "fb3", chainID: 123, latestBlock: 98},
	}, nil)
	network.cfg.Evm.ShortCircuitFutureBlocks = util.BoolPtr(true)

	// block 100 (0x64) is above the corroborated head (99) but fb1 has it.
	resp := forwardGetBlockByNumber(t, ctx, network, "0x64")
	jrr, err := resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Contains(t, jrr.GetResultString(), "0x270f",
		"a block the most-ahead upstream has must be dispatched, not short-circuited")

	sampleBlockTime(t, network)
	rateLimited.Store(true)
	a := ups[0].EvmStatePoller().Ask(ctx, common.HeadNeedFork, 0, time.Time{}, common.AskRefusal)
	rateLimited.Store(false)
	require.Error(t, a.Err, "fb1's latest poll answered 429")
	network.refreshHeads()

	resp = forwardGetBlockByNumber(t, ctx, network, "0x64")
	jrr, err = resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Contains(t, jrr.GetResultString(), "0x270f",
		"one 429 keeps fb1 in the ceiling: a block at its head is dispatched, not nulled")
}

// Every upstream of the network counts toward the ceiling, syncing ones
// included: a block at or below a syncing upstream's head must be dispatched.
func TestForward_FutureBlock_OptIn_SyncingUpstreamAhead_Dispatches(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()
	var dispatched atomic.Int64
	mockGetBlockByNumberAt("0x69", futureBlockSentinel, &dispatched, "fb1", "fb2", "sync1")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	network, _ := setupServedTipNetworkWith(t, ctx, []servedTipFixture{
		{id: "fb1", chainID: 123, latestBlock: 100},
		{id: "fb2", chainID: 123, latestBlock: 99},
		{id: "sync1", chainID: 123, latestBlock: 110, syncing: true},
	}, nil)
	network.cfg.Evm.ShortCircuitFutureBlocks = util.BoolPtr(true)

	// block 105 (0x69) is above every non-syncing head (100) but below sync1's.
	resp := forwardGetBlockByNumber(t, ctx, network, "0x69")
	jrr, err := resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Contains(t, jrr.GetResultString(), "0x270f",
		"a syncing upstream may have the block; it must be dispatched")
}

// An upstream with no known head may already have the block, so the
// short-circuit fails open and the request is dispatched.
func TestForward_FutureBlock_OptIn_UpstreamWithUnknownHead_Dispatches(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()
	var dispatched atomic.Int64
	mockGetBlockByNumberAt("0x65", futureBlockSentinel, &dispatched, "fb1", "fb2", "nohead")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	network, _ := setupServedTipNetworkWith(t, ctx, []servedTipFixture{
		{id: "fb1", chainID: 123, latestBlock: 100},
		{id: "fb2", chainID: 123, latestBlock: 99},
		// no latestBlock: the poller never learns a head for this upstream
		{id: "nohead", chainID: 123},
	}, nil)
	network.cfg.Evm.ShortCircuitFutureBlocks = util.BoolPtr(true)

	// block 101 (0x65) is above every known head (100).
	resp := forwardGetBlockByNumber(t, ctx, network, "0x65")
	jrr, err := resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Contains(t, jrr.GetResultString(), "0x270f",
		"an upstream with an unknown head may have the block; it must be dispatched")
	assert.Positive(t, dispatched.Load())
}

// emptyResultConfidence: finalizedBlock decides how an empty upstream answer is
// treated, not whether an upstream can have the block. A block between the
// finalized and latest heads must still be dispatched.
func TestForward_FutureBlock_OptIn_FinalizedConfidence_UnfinalizedBlock_Dispatches(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()
	var dispatched atomic.Int64
	mockGetBlockByNumberAt("0x5f", futureBlockSentinel, &dispatched, "fb1", "fb2", "fb3")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	network, ups := setupServedTipNetworkWith(t, ctx, []servedTipFixture{
		{id: "fb1", chainID: 123, latestBlock: 100},
		{id: "fb2", chainID: 123, latestBlock: 99},
		{id: "fb3", chainID: 123, latestBlock: 98},
	}, nil)
	network.cfg.Evm.ShortCircuitFutureBlocks = util.BoolPtr(true)
	network.cfg.Evm.EmptyResultConfidence = common.AvailbilityConfidenceFinalized
	for _, u := range ups {
		u.EvmStatePoller().SuggestFinalizedBlock(90, time.Now())
	}

	// block 95 (0x5f) is above every finalized head (90) but below the latest ones.
	resp := forwardGetBlockByNumber(t, ctx, network, "0x5f")
	jrr, err := resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Contains(t, jrr.GetResultString(), "0x270f",
		"an unfinalized block the upstreams already have must be dispatched")
}

// A fallback the selection policy cordons off can still serve through the
// per-request escape, so its head counts toward the ceiling: a block between
// the primaries' head and the fallbacks' head is dispatched, not nulled.
func TestForward_FutureBlock_OptIn_CordonedFallbackAhead_Dispatches(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	t.Cleanup(util.ResetGock)

	var dispatched atomic.Int64
	network, _, _ := setupFailoverFixture(t, ctx, failoverFixtureOpts{
		primaryLatest:  "0x64", // 100
		fallbackLatest: "0x6e", // 110
		enableFailover: true,
		mocks: func() {
			mockGetBlockByNumberAt("0x69", "null", &dispatched, "rpc1", "rpc2", "rpc3", "rpc4")
		},
		network: func(cfg *common.NetworkConfig) {
			cfg.Evm.ShortCircuitFutureBlocks = util.BoolPtr(true)
		},
	})

	// block 105 (0x69) is above the primaries' head but below the fallbacks'.
	forwardGetBlockByNumber(t, ctx, network, "0x69")
	assert.Positive(t, dispatched.Load(),
		"a block a cordoned fallback may have must be dispatched, not short-circuited")
}

// The default selection policy mirrors sampled requests to the upstreams it
// excludes (probeExcluded). A short-circuited request is never dispatched, so it
// must not be mirrored either.
func TestForward_FutureBlock_OptIn_ShortCircuitNotMirroredToExcluded(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	t.Cleanup(util.ResetGock)

	var dispatched atomic.Int64
	network, _, _ := setupFailoverFixture(t, ctx, failoverFixtureOpts{
		primaryLatest:  "0x64", // 100
		fallbackLatest: "0x64", // 100, cordoned by the default policy
		enableFailover: true,
		mocks: func() {
			mockGetBlockByNumberAt("0x69", "null", &dispatched, "rpc1", "rpc2", "rpc3", "rpc4")
		},
		network: func(cfg *common.NetworkConfig) {
			cfg.Evm.ShortCircuitFutureBlocks = util.BoolPtr(true)
		},
	})
	sampleBlockTime(t, network)

	for i := 0; i < 5; i++ {
		resp := forwardGetBlockByNumber(t, ctx, network, "0x69")
		assert.Equal(t, common.ResultAbsent, resp.ResultPresence(ctx))
	}
	// Mirrors are asynchronous; give the prober time to dispatch any.
	time.Sleep(500 * time.Millisecond)
	assert.Zero(t, dispatched.Load(),
		"a short-circuited request must reach no upstream, mirrored probes included")
}

// A band miss of eth_getBlockByNumber asks the upstreams whose head
// evidence reaches the block, else, on the leg's first miss, its one retry
// on an upstream no leg asked (spec §6.4 band sweep), and a miss in one
// leg never stops another. A block 1 above the ceiling, which a node
// holds before its report shows it, is in the band, not future: an
// instance with no push feed serves the block another instance just
// announced, with fresh reports under shortCircuitFutureBlocks and with
// reports 1 bt old. Hedges: the first leg routes to the upstream whose
// head reaches the block (slow); each hedge gets a null below it and asks
// no upstream below the block again, and no hedge's null wins over the
// block. Consensus slots, each pinned to one upstream: all three slots'
// upstreams miss; the fourth's node holds the block but reports a head
// below it, so the slot whose upstream reported the block retries on it
// and the read gets the block at once, waiting for no poller. Once its
// head evidence reaches the block, the next read asks it first. A slot's
// retry picks only the upstreams the request may still select: one whose
// answer was final (#1348) is not asked again.
func TestForward_BandBlock_MissAsksHoldersThenOneRetry(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// tm1 lacks blocks 101 and 102, tm2's node holds them; both report
	// 100. Each read names a new block: tm2's answer for 101 is evidence
	// that it holds 101, which would route the next read of 101 to it.
	var tmBehind, tmAhead atomic.Int64
	for _, b := range []string{"0x65", "0x66"} {
		mockGetBlockByNumberAt(b, "null", &tmBehind, "tm1")
		mockGetBlockByNumberAt(b, futureBlockSentinel, &tmAhead, "tm2")
	}
	tip, _ := setupServedTipNetwork(t, ctx, []servedTipFixture{
		{id: "tm1", chainID: 123, latestBlock: 100},
		{id: "tm2", chainID: 123, latestBlock: 100},
	})
	tip.cfg.Evm.ShortCircuitFutureBlocks = util.BoolPtr(true)
	sampleBlockTime(t, tip)
	require.Equal(t, int64(100), servedHead(tip, ctx).Ceiling)
	for i, read := range []struct {
		block string
		wait  time.Duration
	}{{"0x65", 0}, {"0x66", tip.EvmBlockTime() + 200*time.Millisecond}} {
		time.Sleep(read.wait)
		resp := forwardGetBlockByNumber(t, ctx, tip, read.block)
		jrr, err := resp.JsonRpcResponse(ctx)
		require.NoError(t, err)
		assert.Contains(t, jrr.GetResultString(), "0x270f", "read %d: the block a node holds above the ceiling, not null", i)
		assert.Equal(t, int64(i+1), tmBehind.Load(), "read %d: the upstream that lacks it, asked once", i)
		assert.Equal(t, int64(i+1), tmAhead.Load(), "read %d: the leg's one retry asks the holder", i)
	}

	// Consensus (1 of 3) over four upstreams: cs1 reports 101 but lacks it,
	// cs2 and cs3 are at 100, cs4's node holds 101 while it reports 100
	// until csHead moves; once csSlow is set, cs3 answers a head fetch
	// only after W/2 (cold W 3s).
	var csHead atomic.Int64
	csHead.Store(100)
	var csSlow atomic.Bool
	heads := map[string]func() int64{
		"cs1": func() int64 { return 101 },
		"cs2": func() int64 { return 100 },
		"cs3": func() int64 { return 100 },
		"cs4": csHead.Load,
	}
	var csReported, csBelow, csHolder atomic.Int64
	for _, id := range []string{"cs1", "cs2", "cs3", "cs4"} {
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					return r.URL.Host == id+".localhost" && strings.Contains(body, "eth_getBlockByNumber") && strings.Contains(body, `"latest"`)
				}).
				Reply(200).
				Map(func(res *http.Response) *http.Response {
					if id == "cs3" && csSlow.Load() {
						time.Sleep(1500 * time.Millisecond)
					}
					body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":{"number":"0x%x","timestamp":"0x6702a8f0"}}`, heads[id]())
					res.Body = io.NopCloser(strings.NewReader(body))
					res.ContentLength = int64(len(body))
					return res
				})
		})
		result, calls := "null", &csBelow
		switch id {
		case "cs1":
			calls = &csReported
		case "cs4":
			result, calls = futureBlockSentinel, &csHolder
		}
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					if r.URL.Host != id+".localhost" || !strings.Contains(body, "eth_getBlockByNumber") || !strings.Contains(body, `"0x65"`) {
						return false
					}
					calls.Add(1)
					return true
				}).
				Reply(200).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":` + result + `}`))
		})
	}
	// Consensus (1 of 3) over three upstreams: cf1 reports 101 but lacks
	// it, cf2 and cf3 do not support the method, a final answer.
	var finalAnswers atomic.Int64
	for _, id := range []string{"cf1", "cf2", "cf3"} {
		head := int64(100)
		if id == "cf1" {
			head = 101
		}
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					return r.URL.Host == id+".localhost" && strings.Contains(body, "eth_getBlockByNumber") && strings.Contains(body, `"latest"`)
				}).
				Reply(200).
				JSON([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":{"number":"0x%x","timestamp":"0x6702a8f0"}}`, head)))
		})
		answer := `"result":null`
		if id != "cf1" {
			answer = `"error":{"code":-32601,"message":"the method eth_getBlockByNumber does not exist/is not available"}`
		}
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					if r.URL.Host != id+".localhost" || !strings.Contains(body, "eth_getBlockByNumber") || !strings.Contains(body, `"0x65"`) {
						return false
					}
					if id != "cf1" {
						finalAnswers.Add(1)
					}
					return true
				}).
				Reply(200).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,` + answer + `}`))
		})
	}
	network, _ := setupServedTipNetwork(t, ctx, []servedTipFixture{
		{id: "bh1", chainID: 123, latestBlock: 100},
		{id: "bh2", chainID: 123, latestBlock: 100},
		{id: "bh3", chainID: 123, latestBlock: 100},
		{id: "bh4", chainID: 123, latestBlock: 101},
	})
	ex, err := NewNetworkExecutor(&common.FailsafeConfig{
		MatchMethod: "*",
		Hedge:       &common.HedgePolicyConfig{Delay: common.NewStaticDuration(20 * time.Millisecond), MaxCount: 2},
	}, network.logger, nil, nil)
	require.NoError(t, err)
	network.failsafeExecutors = []*networkExecutor{ex}

	var below, holder atomic.Int64
	// bh1 answers at once, so the first hedge takes the miss; its retry
	// lands on bh2 or bh3 and runs past the second hedge's start, and bh4
	// answers long after both.
	for i, id := range []string{"bh1", "bh2", "bh3"} {
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					if r.URL.Host != id+".localhost" {
						return false
					}
					body := util.SafeReadBody(r)
					if !strings.Contains(body, "eth_getBlockByNumber") || !strings.Contains(body, `"0x65"`) {
						return false
					}
					below.Add(1)
					return true
				}).
				Reply(200).
				Delay(time.Duration(min(i, 1)) * 60 * time.Millisecond).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":null}`))
		})
	}
	gockWhole("http://bh4.localhost", func(req *gock.Request) {
		req.Post("").
			Persist().
			Filter(func(r *http.Request) bool {
				if r.URL.Host != "bh4.localhost" {
					return false
				}
				body := util.SafeReadBody(r)
				if !strings.Contains(body, "eth_getBlockByNumber") || !strings.Contains(body, `"0x65"`) {
					return false
				}
				holder.Add(1)
				return true
			}).
			Reply(200).
			// Slow, within aboveLatestFloor: a holder that answers.
			Delay(150 * time.Millisecond).
			JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":` + futureBlockSentinel + `}`))
	})

	resp := forwardGetBlockByNumber(t, ctx, network, "0x65")
	jrr, err := resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Contains(t, jrr.GetResultString(), "0x270f", "the band block from the upstream whose head reaches it, not a hedge's null")
	assert.Equal(t, int64(1), holder.Load(), "the upstream at the block, asked once")
	assert.Equal(t, int64(2), below.Load(), "each hedge's own upstream: a miss asks no upstream below the block again")

	// An eth_call's 0x is the block's answer, never a node's miss of it: a
	// node lacking the block errors (arc-mainnet: 277 thin_missing, 2-5
	// attempts each). It is served at once, with no retry.
	var calls atomic.Int64
	for _, id := range []string{"bh1", "bh2", "bh3", "bh4"} {
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					if r.URL.Host != id+".localhost" || !strings.Contains(util.SafeReadBody(r), "eth_call") {
						return false
					}
					calls.Add(1)
					return true
				}).
				Reply(200).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x"}`))
		})
	}
	callReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0xcA11bde05977b3631167028862bE2a173976CA11","data":"0x42cbb15c"},"0x65"]}`))
	resp, err = network.Forward(ctx, callReq)
	require.NoError(t, err)
	jrr, err = resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Equal(t, `"0x"`, string(jrr.GetResultBytes()), "the call's empty answer, as the upstream gave it")
	assert.Equal(t, int64(1), calls.Load(), "an empty eth_call answer is no miss: no retry")

	slots, csUps := setupServedTipNetwork(t, ctx, []servedTipFixture{
		{id: "cs1", chainID: 123, latestBlock: 101},
		{id: "cs2", chainID: 123, latestBlock: 100},
		{id: "cs3", chainID: 123, latestBlock: 100},
		{id: "cs4", chainID: 123, latestBlock: 100},
	})
	// A tip log policy's shape: 1 of 3, non-empty preferred, the most
	// common valid result on a dispute or too few participants.
	consCfg := &common.ConsensusPolicyConfig{
		MaxParticipants: 3, AgreementThreshold: 1, PreferNonEmpty: util.BoolPtr(true),
		DisputeBehavior:         common.ConsensusDisputeBehaviorAcceptMostCommonValidResult,
		LowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult,
	}
	require.NoError(t, consCfg.SetDefaults())
	cons, err := consensus.NewConsensus(consCfg, slots.logger, "test")
	require.NoError(t, err)
	ex, err = NewNetworkExecutor(&common.FailsafeConfig{MatchMethod: "*", Consensus: consCfg}, slots.logger, cons, nil)
	require.NoError(t, err)
	slots.failsafeExecutors = []*networkExecutor{ex}
	require.Equal(t, int64(100), servedHead(slots, ctx).Latest)

	csSlow.Store(true)
	start := time.Now()
	resp = forwardGetBlockByNumber(t, ctx, slots, "0x65")
	took := time.Since(start)
	jrr, err = resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Contains(t, jrr.GetResultString(), "0x270f", "the slot that missed on cs1 takes its one retry on cs4, which holds the block")
	assert.Equal(t, int64(1), csHolder.Load(), "cs4, the one upstream no slot asked, asked once")
	assert.Equal(t, int64(2), csBelow.Load(), "cs2 and cs3 asked once each, by their own slots: no retry below the block")
	assert.Positive(t, csReported.Load(), "cs1, whose report reaches the block, is asked")
	assert.Less(t, took, 500*time.Millisecond, "the block comes at once, not after the slow poller's W/2")
	csSlow.Store(false)

	csHead.Store(101)
	csUps[3].EvmStatePoller().SuggestLatestBlock(101, time.Now())
	require.Eventually(t, func() bool { return csUps[3].EvmStatePoller().LatestBlock() == 101 }, time.Second, 10*time.Millisecond)
	resp = forwardGetBlockByNumber(t, ctx, slots, "0x65")
	jrr, err = resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Contains(t, jrr.GetResultString(), "0x270f", "once its head evidence reaches the block, the holder serves it")
	assert.Equal(t, int64(2), csHolder.Load(), "the holder, asked once more")

	final, _ := setupServedTipNetwork(t, ctx, []servedTipFixture{
		{id: "cf1", chainID: 123, latestBlock: 101},
		{id: "cf2", chainID: 123, latestBlock: 100},
		{id: "cf3", chainID: 123, latestBlock: 100},
	})
	cons, err = consensus.NewConsensus(consCfg, final.logger, "test")
	require.NoError(t, err)
	ex, err = NewNetworkExecutor(&common.FailsafeConfig{MatchMethod: "*", Consensus: consCfg}, final.logger, cons, nil)
	require.NoError(t, err)
	final.failsafeExecutors = []*networkExecutor{ex}
	require.Equal(t, int64(100), servedHead(final, ctx).Latest)

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["0x65",false]}`))
	_, _ = final.Forward(ctx, req)
	assert.Equal(t, int64(2), finalAnswers.Load(), "each upstream that gave a final answer, asked once")

	// The one holder (hn2) holds the read until the block exists: its
	// attempt ends at its bound (aboveLatestFloor, no round trip known), a
	// cut that leaves the leg's retry, so the leg asks both upstreams below
	// the block, and their null is the answer at once: no hedge (500 ms)
	// waited for.
	var heldNull, held atomic.Int64
	for id, calls := range map[string]*atomic.Int64{"hn1": &heldNull, "hn2": &held, "hn3": &heldNull} {
		delay := time.Duration(0)
		if id == "hn2" {
			delay = 2 * time.Second
		}
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					if r.URL.Host != id+".localhost" || !strings.Contains(body, "eth_getBlockByNumber") || !strings.Contains(body, `"0x65"`) {
						return false
					}
					calls.Add(1)
					return true
				}).
				Reply(200).
				Delay(delay).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":null}`))
		})
	}
	hedged, _ := setupServedTipNetwork(t, ctx, []servedTipFixture{
		{id: "hn1", chainID: 123, latestBlock: 100},
		{id: "hn2", chainID: 123, latestBlock: 101},
		{id: "hn3", chainID: 123, latestBlock: 100},
	})
	ex, err = NewNetworkExecutor(&common.FailsafeConfig{
		MatchMethod: "*",
		Hedge:       &common.HedgePolicyConfig{Delay: common.NewStaticDuration(500 * time.Millisecond), MaxCount: 1},
	}, hedged.logger, nil, nil)
	require.NoError(t, err)
	hedged.failsafeExecutors = []*networkExecutor{ex}
	require.Equal(t, int64(100), servedHead(hedged, ctx).Latest)

	start = time.Now()
	resp = forwardGetBlockByNumber(t, ctx, hedged, "0x65")
	took = time.Since(start)
	jrr, err = resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Equal(t, "null", jrr.GetResultString(), "no upstream served the block: null")
	assert.Less(t, took, 450*time.Millisecond, "the held attempt ends at its bound, and no hedge is waited for")
	assert.Equal(t, int64(2), heldNull.Load(), "the cut and the one retry: both upstreams below the block")
	assert.Equal(t, int64(1), held.Load(), "the holder, asked once")

	// A held block's eth_call that misses on its retry too sweeps for a
	// holder, as an eth_getBlockByNumber does: the view pins 0x65, so the
	// block exists, and the retry's missing-data error was served at a
	// block Latest had just announced (P21-avax: 0-3 failed reads a run).
	// The first two eth_calls of it miss, whichever upstreams they reach;
	// the third finds it.
	var heldCalls atomic.Int64
	for _, id := range []string{"hc1", "hc2", "hc3"} {
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					return r.URL.Host == id+".localhost" && strings.Contains(body, "eth_call") && strings.Contains(body, "0x42cbb15c") && strings.Contains(body, `"0x65"`)
				}).
				Reply(200).
				Map(func(res *http.Response) *http.Response {
					body := `{"jsonrpc":"2.0","id":1,"result":"0x2a"}`
					if heldCalls.Add(1) <= 2 {
						body = `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"header not found"}}`
					}
					res.Body = io.NopCloser(strings.NewReader(body))
					res.ContentLength = int64(len(body))
					return res
				})
		})
	}
	// hx1 and hx2 serve no eth_call: with hc1 they pin 0x65, while the
	// call's Head is capped at the block 2 of its 3 servers hold, 100.
	pinned, pinnedUps := setupServedTipNetwork(t, ctx, []servedTipFixture{
		{id: "hc1", chainID: 123, latestBlock: 100},
		{id: "hc2", chainID: 123, latestBlock: 100},
		{id: "hc3", chainID: 123, latestBlock: 100},
		{id: "hx1", chainID: 123, latestBlock: 100, ignoreMethods: []string{"eth_call"}},
		{id: "hx2", chainID: 123, latestBlock: 100, ignoreMethods: []string{"eth_call"}},
	})
	for _, u := range pinnedUps {
		voteHead(t, pinned, u, 100)
	}
	for _, i := range []int{0, 3, 4} {
		voteHead(t, pinned, pinnedUps[i], 0x65)
	}
	callReq = common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0xcA11bde05977b3631167028862bE2a173976CA11","data":"0x42cbb15c"},"0x65"]}`))
	callReq.SetNetwork(pinned)
	require.Equal(t, int64(100), pinned.requestHead(ctx, callReq).Latest, "the call's Head: 2 of its 3 servers hold 100")
	require.True(t, pinned.EvmPinned("", 0x65), "the view pins the block: the call is held")
	resp, err = pinned.Forward(ctx, callReq)
	require.NoError(t, err, "a held block's call: a holder answers it")
	jrr, err = resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Equal(t, `"0x2a"`, string(jrr.GetResultBytes()), "the third attempt's answer")
	assert.Equal(t, int64(3), heldCalls.Load(), "both misses, then the sweep's pick")

	// On a network whose upstreams gave no answer at 0x65 yet: a held call
	// every upstream misses asks each at most twice, its miss and one
	// retry on its hold wait, and fails. And a held block's index lookup
	// answered null is the block's answer (no transaction at that index),
	// not a node lacking it: no sweep.
	var indexCalls atomic.Int64
	lackCalls := map[string]*atomic.Int64{"hl1": {}, "hl2": {}, "hl3": {}}
	for _, id := range []string{"hl1", "hl2", "hl3"} {
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					if r.URL.Host != id+".localhost" || !strings.Contains(body, "eth_getTransactionByBlockNumberAndIndex") || !strings.Contains(body, `"0x65"`) {
						return false
					}
					indexCalls.Add(1)
					return true
				}).
				Reply(200).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":null}`))
		})
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					if r.URL.Host != id+".localhost" || !strings.Contains(body, "eth_call") || !strings.Contains(body, `"0x65"`) {
						return false
					}
					lackCalls[id].Add(1)
					return true
				}).
				Reply(200).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"header not found"}}`))
		})
	}
	lacking, lackUps := setupServedTipNetwork(t, ctx, []servedTipFixture{
		{id: "hl1", chainID: 123, latestBlock: 100},
		{id: "hl2", chainID: 123, latestBlock: 100},
		{id: "hl3", chainID: 123, latestBlock: 100},
		{id: "hy1", chainID: 123, latestBlock: 100, ignoreMethods: []string{"eth_call", "eth_getTransactionByBlockNumberAndIndex"}},
		{id: "hy2", chainID: 123, latestBlock: 100, ignoreMethods: []string{"eth_call", "eth_getTransactionByBlockNumberAndIndex"}},
	})
	for _, u := range lackUps {
		voteHead(t, lacking, u, 100)
	}
	for _, i := range []int{0, 3, 4} {
		voteHead(t, lacking, lackUps[i], 0x65)
	}
	heldReq := func(body string) *common.NormalizedRequest {
		req := common.NewNormalizedRequest([]byte(body))
		req.SetNetwork(lacking)
		require.Equal(t, int64(100), lacking.requestHead(ctx, req).Latest, "2 of its 3 servers hold 100")
		require.True(t, lacking.EvmPinned("", 0x65), "the view pins the block: the read is held")
		return req
	}
	resp, err = lacking.Forward(ctx, heldReq(`{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionByBlockNumberAndIndex","params":["0x65","0x99"]}`))
	require.NoError(t, err)
	jrr, err = resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Equal(t, "null", jrr.GetResultString(), "no transaction at that index")
	assert.Equal(t, int64(2), indexCalls.Load(), "the miss and its one retry: a null index lookup sweeps no further")

	_, err = lacking.Forward(ctx, heldReq(`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0xcA11bde05977b3631167028862bE2a173976CA11","data":"0x42cbb15c"},"0x65"]}`))
	require.Error(t, err, "no upstream holds the block")
	for id, n := range lackCalls {
		assert.LessOrEqual(t, n.Load(), int64(2), "%s: its miss, and at most one retry on its hold wait", id)
	}

	// A held call sweeps only the upstreams whose gas cap fits it: gc4
	// holds 0x65 by its counter but caps eth_call gas below the call's, and
	// lowered to its cap the call would run out of gas, an answer never
	// retried. When gc1, gc2 and gc3 all lack the block, the leg's answer
	// is their missing data, never gc4's out-of-gas result. When gc3 holds
	// the block, the sweep reaches gc3 and succeeds while still skipping gc4.
	var shortCalls atomic.Int64
	var gc3Ready atomic.Bool
	answers := map[string]string{
		"gc1": `"error":{"code":-32000,"message":"header not found"}`,
		"gc2": `"error":{"code":-32000,"message":"header not found"}`,
		"gc3": `"error":{"code":-32000,"message":"header not found"}`,
		"gc4": `"result":"0xdead"`,
	}
	for id, answer := range answers {
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					if r.URL.Host != id+".localhost" || !strings.Contains(body, "eth_call") || !strings.Contains(body, `"0x65"`) {
						return false
					}
					if id == "gc4" {
						shortCalls.Add(1)
					}
					return true
				}).
				Reply(200).
				Map(func(res *http.Response) *http.Response {
					a := answer
					if id == "gc3" && gc3Ready.Load() {
						a = `"result":"0x2b"`
					}
					body := `{"jsonrpc":"2.0","id":1,` + a + `}`
					res.Body = io.NopCloser(strings.NewReader(body))
					res.ContentLength = int64(len(body))
					return res
				})
		})
	}
	gassed, gasUps := setupServedTipNetwork(t, ctx, []servedTipFixture{
		{id: "gc1", chainID: 123, latestBlock: 100},
		{id: "gc2", chainID: 123, latestBlock: 100},
		{id: "gc3", chainID: 123, latestBlock: 100},
		{id: "gc4", chainID: 123, latestBlock: 100},
		{id: "gx1", chainID: 123, latestBlock: 100, ignoreMethods: []string{"eth_call"}},
		{id: "gx2", chainID: 123, latestBlock: 100, ignoreMethods: []string{"eth_call"}},
	})
	gasUps[3].Config().Evm.CallGasCap = 50_000_000
	for _, u := range gasUps {
		voteHead(t, gassed, u, 100)
	}
	for _, i := range []int{0, 3, 4, 5} {
		voteHead(t, gassed, gasUps[i], 0x65)
	}
	callReq = common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0xcA11bde05977b3631167028862bE2a173976CA11","data":"0x42cbb15c","gas":"0x5f5e100"},"0x65"]}`))
	callReq.SetNetwork(gassed)
	require.Equal(t, int64(100), gassed.requestHead(ctx, callReq).Latest, "2 of its 4 servers hold 0x65")
	require.True(t, gassed.EvmPinned("", 0x65), "the view pins the block: the call is held")
	_, err = gassed.Forward(ctx, callReq)
	require.Error(t, err, "the servers that give the gas lack the block")
	assert.True(t, common.HasErrorCode(err, common.ErrCodeEndpointMissingData), "their missing data: %v", err)
	assert.Zero(t, shortCalls.Load(), "gc4, short of the gas, never asked")

	// Once gc3 holds 0x65, the sweep reaches gc3 and serves its answer
	// instead of disabling the sweep because gc4 is gas-short.
	gc3Ready.Store(true)
	callReq = common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0xcA11bde05977b3631167028862bE2a173976CA11","data":"0x42cbb15c","gas":"0x5f5e100"},"0x65"]}`))
	callReq.SetNetwork(gassed)
	resp, err = gassed.Forward(ctx, callReq)
	require.NoError(t, err, "sweep reaches fit holder gc3 despite gas-short gc4")
	jrr, err = resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Equal(t, `"0x2b"`, string(jrr.GetResultBytes()))
	assert.Zero(t, shortCalls.Load(), "gc4 still never asked")
}

// A band read whose retry lands on a vendor that holds the read until the
// block exists gets one more pick: the cut attempt gave no answer, so it
// leaves the leg's retry (spec §6.4 band). Three upstreams report 100:
// cb1 lacks 101, cb2 holds the read 2 s, cb3's node has it. In any order
// the leg reaches cb3 and serves the block, each upstream asked at most
// once, and no 2 s hold is waited out.
func TestForward_BandBlock_CutLeavesRetry(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	calls := map[string]*atomic.Int64{"cb1": {}, "cb2": {}, "cb3": {}}
	for id, result := range map[string]string{"cb1": "null", "cb2": "null", "cb3": futureBlockSentinel} {
		delay := time.Duration(0)
		if id == "cb2" {
			delay = 2 * time.Second
		}
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					if r.URL.Host != id+".localhost" {
						return false
					}
					body := util.SafeReadBody(r)
					if !strings.Contains(body, "eth_getBlockByNumber") || !strings.Contains(body, `"0x65"`) {
						return false
					}
					calls[id].Add(1)
					return true
				}).
				Reply(200).
				Delay(delay).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":` + result + `}`))
		})
	}
	tip, _ := setupServedTipNetwork(t, ctx, []servedTipFixture{
		{id: "cb1", chainID: 123, latestBlock: 100},
		{id: "cb2", chainID: 123, latestBlock: 100},
		{id: "cb3", chainID: 123, latestBlock: 100},
	})
	tip.cfg.Evm.ShortCircuitFutureBlocks = util.BoolPtr(true)
	sampleBlockTime(t, tip)
	require.Equal(t, int64(100), servedHead(tip, ctx).Ceiling)

	start := time.Now()
	resp := forwardGetBlockByNumber(t, ctx, tip, "0x65")
	took := time.Since(start)
	jrr, err := resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Contains(t, jrr.GetResultString(), "0x270f", "cb3 holds the block: not null")
	assert.Less(t, took, time.Second, "cb2's hold ends at its bound")
	for id, n := range calls {
		assert.LessOrEqual(t, n.Load(), int64(1), "%s asked at most once", id)
	}
	assert.Equal(t, int64(1), calls["cb2"].Load(), "the holding vendor asked: the cut path ran")
}

// A band sweep under a use-upstream selector sweeps only the upstreams the
// selector routes to: once both have missed, it waits for the one that
// shows the block, never failing on an upstream the request may not use
// (spec §6.4 band sweep).
func TestForward_BandBlock_SweepKeepsToTheSelector(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	calls := map[string]*atomic.Int64{"fa1": {}, "fa2": {}, "nb1": {}}
	// fa2 lacks 101 when first asked; 300 ms after it answered null, well
	// after the sweep took its miss, its poll reaches 101 and it holds it.
	var fa2Holds atomic.Bool
	var reach sync.Once
	held := polledHead(t, "a", 101)
	var tip *Network
	var reachTimer *time.Timer
	t.Cleanup(func() {
		if reachTimer != nil {
			reachTimer.Stop()
		}
	})
	for id := range calls {
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					if r.URL.Host != id+".localhost" {
						return false
					}
					body := util.SafeReadBody(r)
					if !strings.Contains(body, "eth_getBlockTransactionCountByNumber") || !strings.Contains(body, `"0x65"`) {
						return false
					}
					calls[id].Add(1)
					return true
				}).
				Reply(200).
				Map(func(res *http.Response) *http.Response {
					result := "null"
					switch {
					case id == "nb1" || id == "fa2" && fa2Holds.Load():
						result = `"0x7"`
					case id == "fa2":
						reach.Do(func() {
							reachTimer = time.AfterFunc(300*time.Millisecond, func() {
								fa2Holds.Store(true)
								tip.intake.Observe(evm.Observation{Upstream: "fa2", Header: held, Kind: evm.HeaderPolled, SentAt: time.Now(), RecvAt: time.Now()})
							})
						})
					}
					body := `{"jsonrpc":"2.0","id":1,"result":` + result + `}`
					res.Body = io.NopCloser(strings.NewReader(body))
					res.ContentLength = int64(len(body))
					return res
				})
		})
	}
	// fa1 reports 101 but lacks it: 101 is in the band (Latest 100).
	tip, _ = setupServedTipNetwork(t, ctx, []servedTipFixture{
		{id: "fa1", chainID: 123, latestBlock: 101},
		{id: "fa2", chainID: 123, latestBlock: 100},
		{id: "nb1", chainID: 123, latestBlock: 100},
	})
	sampleBlockTime(t, tip)

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockTransactionCountByNumber","params":["0x65"]}`))
	req.SetDirectives(&common.RequestDirectives{UseUpstream: "fa*"})
	resp, err := tip.Forward(ctx, req)
	require.NoError(t, err)
	jrr, err := resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Equal(t, `"0x7"`, string(jrr.GetResultBytes()), "fa2 shows the block: the sweep waits for it")
	assert.Zero(t, calls["nb1"].Load(), "nb1 is outside the selector")

	// bandHolders also keeps to the selector: when nb1 (outside fa*)
	// reports 102 and holds it while fa1 and fa2 answer null, bandHolders
	// skips nb1 so the leg returns truthful null instead of failing on
	// nb1's rejected reservation.
	var blockCalls atomic.Int64
	for _, id := range []string{"fa1", "fa2", "nb1"} {
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					if r.URL.Host != id+".localhost" || !strings.Contains(body, "eth_getBlockByNumber") || !strings.Contains(body, `"0x66"`) {
						return false
					}
					if id == "nb1" {
						blockCalls.Add(1)
					}
					return true
				}).
				Reply(200).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":null}`))
		})
	}
	nb1Ups := tip.upstreamsRegistry.GetNetworkUpstreams(ctx, tip.networkId)
	for _, u := range nb1Ups {
		if u.Id() == "nb1" || u.Id() == "fa1" {
			u.EvmStatePoller().SuggestLatestBlock(102, time.Now())
		}
	}
	require.Eventually(t, func() bool {
		return tip.headFor(tipScope{sel: "fa*"}).Ceiling >= 102
	}, time.Second, 10*time.Millisecond)
	blkReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["0x66",false]}`))
	blkReq.SetDirectives(&common.RequestDirectives{UseUpstream: "fa*"})
	blkResp, err := tip.Forward(ctx, blkReq)
	require.NoError(t, err, "bandHolders ignores non-matching nb1 and returns truthful null")
	blkJrr, err := blkResp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Equal(t, "null", blkJrr.GetResultString())
	assert.Zero(t, blockCalls.Load(), "nb1 outside selector never asked")
}

// A future block dispatched (shortCircuitFutureBlocks off) takes one
// retryable miss too (spec §6.4): the first null is never final, and the
// answer after it goes to the client as the upstream gave it. A block in
// the head region, Latest − reorgWindow < N ≤ Latest, every node answers
// null breaks the head promise: served_missing, never retried_missing.
// No other read at or below Latest is counted (§17): logs answered with an
// empty array, a transaction index past a block's count answered null, a
// block below the head region answered null. Once the block time is known,
// a log range at most W / bt + 1 above the ceiling waits for it, at most
// W, as the lane's read ahead (near future): it is served once the nodes
// reach it, and a range still above the ceiling after W is refused,
// counted future_after_wait. A numbered block read there never waits
// (§6.4 band sweep): it answers what the nodes answer, null before they
// hold it. A read joins an identical read in flight only on its own side
// of its Latest (§7): a read whose Head reached the block while a read
// above its own Latest was out gets the block, never that read's null as
// missing data.
func TestForward_FutureBlock_FirstNullIsAMiss(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// The nodes' head: their latest answer, and the blocks they hold.
	var head atomic.Int64
	head.Store(100)
	held := func(blockHex, result string) string {
		var n int64
		fmt.Sscanf(blockHex, "0x%x", &n)
		if head.Load() < n {
			return "null"
		}
		return result
	}
	ids := []string{"fm1", "fm2", "fm3"}
	var first, second, nearCalls atomic.Int64
	mockGetBlockByNumberAt("0x69", "null", &first, "fm1")
	mockGetBlockByNumberAt("0x69", futureBlockSentinel, &second, "fm2", "fm3")
	var belowCalls, noLogsCalls atomic.Int64
	mockGetBlockByNumberAt("0x60", "null", &belowCalls, ids...)
	for _, id := range ids {
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					if r.URL.Host != id+".localhost" || !strings.Contains(body, `"eth_getLogs"`) || !strings.Contains(body, `"0x61"`) {
						return false
					}
					noLogsCalls.Add(1)
					return true
				}).
				Reply(200).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":[]}`))
		})
	}
	for _, id := range ids {
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					return r.URL.Host == id+".localhost" && strings.Contains(body, "eth_getBlockByNumber") && strings.Contains(body, `"latest"`)
				}).
				Reply(200).
				Map(func(res *http.Response) *http.Response {
					body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":{"number":"0x%x","timestamp":"0x6702a8f0"}}`, head.Load())
					res.Body = io.NopCloser(strings.NewReader(body))
					res.ContentLength = int64(len(body))
					return res
				})
		})
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					if r.URL.Host != id+".localhost" || !strings.Contains(body, "eth_getBlockByNumber") || !strings.Contains(body, `"0x66"`) {
						return false
					}
					nearCalls.Add(1)
					return true
				}).
				Reply(200).
				Map(func(res *http.Response) *http.Response {
					body := `{"jsonrpc":"2.0","id":1,"result":` + held("0x66", futureBlockSentinel) + `}`
					res.Body = io.NopCloser(strings.NewReader(body))
					res.ContentLength = int64(len(body))
					return res
				})
		})
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					return r.URL.Host == id+".localhost" && strings.Contains(util.SafeReadBody(r), `"eth_getLogs"`)
				}).
				Reply(200).
				Map(func(res *http.Response) *http.Response {
					body := `{"jsonrpc":"2.0","id":1,"result":` + held("0x67", `[{"blockNumber":"0x67","blockHash":"0x00000000000000000000000000000000000000000000000000000000000000c7","logIndex":"0x0"}]`) + `}`
					res.Body = io.NopCloser(strings.NewReader(body))
					res.ContentLength = int64(len(body))
					return res
				})
		})
	}
	// The 0x65 reads below.
	var aheadCalls atomic.Int64
	var nodesHold atomic.Bool
	retryOut, release := make(chan struct{}), make(chan struct{})
	for _, id := range ids {
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					return r.URL.Host == id+".localhost" && strings.Contains(body, "eth_getBlockByNumber") && strings.Contains(body, `"0x65"`)
				}).
				Reply(200).
				Map(func(res *http.Response) *http.Response {
					result := "null"
					if nodesHold.Load() {
						result = futureBlockSentinel
					}
					if aheadCalls.Add(1) == 2 {
						close(retryOut)
						<-release
					}
					body := `{"jsonrpc":"2.0","id":1,"result":` + result + `}`
					res.Body = io.NopCloser(strings.NewReader(body))
					res.ContentLength = int64(len(body))
					return res
				})
		})
	}

	network, ups := setupServedTipNetwork(t, ctx, []servedTipFixture{
		{id: "fm1", chainID: 123, latestBlock: 100},
		{id: "fm2", chainID: 123, latestBlock: 100},
		{id: "fm3", chainID: 123, latestBlock: 100},
	})

	resp := forwardGetBlockByNumber(t, ctx, network, "0x69")
	jrr, err := resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Contains(t, jrr.GetResultString(), "0x270f", "the answer after the future block's one miss")
	assert.Positive(t, first.Load(), "the first upstream answered null")
	assert.Equal(t, int64(1), second.Load(), "one retry")

	refusals := func(rule string) float64 {
		return promUtil.ToFloat64(telemetry.MetricHeadRefusalTotal.WithLabelValues("test", network.Label(), rule))
	}
	servedMissing, retriedMissing := refusals("served_missing"), refusals("retried_missing")
	resp, err = network.Forward(ctx, common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["0x60",false]}`)))
	require.NoError(t, err)
	jrr, err = resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Equal(t, "null", jrr.GetResultString(), "a block 4 below Latest no node holds")
	assert.GreaterOrEqual(t, belowCalls.Load(), int64(len(ids)), "every node asked")
	assert.Equal(t, servedMissing+1, refusals("served_missing"), "the head promise broke")
	assert.Equal(t, retriedMissing, refusals("retried_missing"), "no band read")

	resp, err = network.Forward(ctx, common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x61","toBlock":"0x61"}]}`)))
	require.NoError(t, err, "no logs at or below Latest")
	jrr, err = resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Equal(t, "[]", jrr.GetResultString())
	assert.Positive(t, noLogsCalls.Load())
	assert.Equal(t, servedMissing+1, refusals("served_missing"), "an empty array is an answer")

	var byIndexCalls atomic.Int64
	mockMethodAnswer("eth_getTransactionByBlockNumberAndIndex", "null", &byIndexCalls, ids...)
	resp, err = network.Forward(ctx, common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionByBlockNumberAndIndex","params":["0x64","0x5"]}`)))
	require.NoError(t, err)
	jrr, err = resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Equal(t, "null", jrr.GetResultString(), "no transaction at an index past Latest's count")
	assert.Positive(t, byIndexCalls.Load())
	assert.Equal(t, servedMissing+1, refusals("served_missing"), "an index past Latest's count can be null")

	deep := fmt.Sprintf("0x%x", 100-int64(network.chainTracker.ReorgWindow())-5)
	var deepCalls atomic.Int64
	mockGetBlockByNumberAt(deep, "null", &deepCalls, ids...)
	resp, err = network.Forward(ctx, common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["`+deep+`",false]}`)))
	require.NoError(t, err)
	jrr, err = resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Equal(t, "null", jrr.GetResultString(), "a block below the head region no node holds")
	assert.Positive(t, deepCalls.Load())
	assert.Equal(t, servedMissing+1, refusals("served_missing"), "below the head region is availability, not the promise")

	// The leader reads 0x65 above Latest 100: a node answers null, and the
	// leg's retry is out when the nodes and the view reach 0x65. A read
	// sent then has Latest 0x65 and gets the block; the leader's retry
	// still answers null, as a node whose block readers trail its head,
	// and so do any attempts the leader sends after it (P23-slow: block
	// not found 2ms after the Head moved, the leader's null judged as
	// missing data).
	leader := forwardAsync(ctx, network, blockReq("0x65", ""))
	<-retryOut
	head.Store(0x65)
	for _, u := range ups {
		voteHead(t, network, u, 0x65)
	}
	require.Equal(t, int64(0x65), servedHead(network, ctx).Latest)
	nodesHold.Store(true)
	got := settleFollower(forwardAsync(ctx, network, blockReq("0x65", "")), &nodesHold, release)
	require.NoError(t, got.err, "a block its Latest names: never missing data the nodes hold")
	jrr, err = got.resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Contains(t, jrr.GetResultString(), "0x270f", "the block, which the nodes hold")
	got = <-leader
	require.NoError(t, got.err)
	jrr, err = got.resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Equal(t, "null", jrr.GetResultString(), "the leader's answer above its Latest, as the nodes gave it")

	// bt 1s: W 3s, so the near future is 4 blocks above the ceiling: W of
	// chain, and the block the chain may have made since the report.
	sampleBlockTime(t, network)
	afterWait := func() float64 {
		return promUtil.ToFloat64(telemetry.MetricHeadRefusalTotal.WithLabelValues("test", network.Label(), "future_after_wait"))
	}
	refused := afterWait()
	reach := func(n int64, after time.Duration) {
		time.AfterFunc(after, func() { head.Store(n) })
	}

	start := time.Now()
	resp = forwardGetBlockByNumber(t, ctx, network, "0x66")
	jrr, err = resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Equal(t, "null", jrr.GetResultString(), "a block 2 above the ceiling, as the nodes answer it")
	assert.Less(t, time.Since(start), time.Second, "no wait for the chain")
	assert.Positive(t, nearCalls.Load())

	logs := func(toHex string) (*common.NormalizedResponse, error) {
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"` + toHex + `","toBlock":"` + toHex + `"}]}`))
		return network.Forward(ctx, req)
	}
	reach(0x67, 300*time.Millisecond)
	start = time.Now()
	resp, err = logs("0x67")
	require.NoError(t, err, "a log range 1 above the ceiling, served once the nodes reach it")
	jrr, err = resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Contains(t, jrr.GetResultString(), `"0x67"`)
	assert.Less(t, time.Since(start), 3*time.Second, "within W")
	assert.Equal(t, refused, afterWait(), "no near-future request refused yet")

	start = time.Now()
	_, err = logs("0x6a")
	require.Error(t, err, "a range 3 above a ceiling that stays")
	assert.True(t, common.HasErrorCode(err, common.ErrCodeUpstreamBlockUnavailable), "got %v", err)
	assert.GreaterOrEqual(t, time.Since(start), 2500*time.Millisecond, "refused once W ended")
	assert.Equal(t, refused+1, afterWait(), "counted future_after_wait")

	// A report taken just now can still trail the chain by a block: the
	// nodes made 0x68 right after it. 0x6b is 4 above the ceiling, yet
	// only 3 blocks, W of chain, above the nodes' head (§19 P12): a log
	// range would wait; a numbered block read answers at once what the
	// nodes answer, null before they hold it.
	var farCalls atomic.Int64
	for _, id := range ids {
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					if r.URL.Host != id+".localhost" || !strings.Contains(body, "eth_getBlockByNumber") || !strings.Contains(body, `"0x6b"`) {
						return false
					}
					farCalls.Add(1)
					return true
				}).
				Reply(200).
				Map(func(res *http.Response) *http.Response {
					body := `{"jsonrpc":"2.0","id":1,"result":` + held("0x6b", futureBlockSentinel) + `}`
					res.Body = io.NopCloser(strings.NewReader(body))
					res.ContentLength = int64(len(body))
					return res
				})
		})
	}
	head.Store(0x68)
	for _, u := range ups {
		u.EvmStatePoller().SuggestLatestBlock(0x67, time.Now())
	}
	// Faster than the 1s block time sampled: the wait's Asks, one per bt,
	// see 0x6b at the latest at 2s.
	reach(0x69, 300*time.Millisecond)
	reach(0x6a, 600*time.Millisecond)
	reach(0x6b, 900*time.Millisecond)
	start = time.Now()
	resp = forwardGetBlockByNumber(t, ctx, network, "0x6b")
	jrr, err = resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Equal(t, "null", jrr.GetResultString(), "a block W of chain above the nodes, null before they hold it")
	assert.Less(t, time.Since(start), 850*time.Millisecond, "no wait for the chain")
	assert.Equal(t, refused+1, afterWait(), "not refused")
	time.Sleep(time.Second)

	// On a 100ms chain, W 2s, a block that never comes waits all of W as
	// the lane's read ahead (spec §6.4 near future, §6.8 shared early
	// fetch): no Ask of its own, and the clock fetches one voter at a
	// time, about once a bt, each fetch new evidence; Asking each voter
	// every bt cost 3 voters 3 fetches a bt.
	now := time.Now().Unix()
	for i := int64(0); i <= 1000; i++ {
		network.metricsTracker.SampleConfirmedHeaderTime(network.networkId, network.Label(), 5000+i, now+1000+i/10)
	}
	require.InDelta(t, float64(100*time.Millisecond), float64(network.EvmBlockTime()), float64(5*time.Millisecond))
	voter := map[*evm.EvmStatePoller]string{}
	for _, u := range ups {
		voter[u.EvmStatePoller().(*evm.EvmStatePoller)] = u.Id()
	}
	var refusalAsks, clockFetches atomic.Int64
	hook := func(e *evm.EvmStatePoller, m evm.AskMet) {
		if _, ok := voter[e]; !ok {
			return
		}
		switch {
		case m.Reason == common.AskRefusal:
			refusalAsks.Add(1)
		case m.Reason == common.AskClock && m.Outcome == common.AskFetched:
			clockFetches.Add(1)
		}
	}
	evm.AskHook.Store(&hook)
	t.Cleanup(func() { evm.AskHook.Store(nil) })
	start = time.Now()
	_, err = logs("0x70")
	evm.AskHook.Store(nil)
	waited := time.Since(start)
	require.Error(t, err, "a range 5 above a ceiling that stays")
	assert.GreaterOrEqual(t, waited, 1900*time.Millisecond, "refused once W ended")
	assert.Equal(t, refused+2, afterWait(), "counted future_after_wait")
	assert.Zero(t, refusalAsks.Load(), "the wait Asks no voter")
	assert.Positive(t, clockFetches.Load(), "the read ahead fetched the head")
	assert.LessOrEqual(t, clockFetches.Load(), int64(waited/(100*time.Millisecond))+2, "about one head fetch a bt, not one per voter")
}

// A read of a block the lane's view pins, above the read's own Latest (a
// selector with no lane caps Latest at its upstreams' heads, §6.5), is
// held (§6.4): its null is missing data, so it never joins a read of the
// block sent before the pin, whose null is the nodes' answer (§7), and a
// node's null for it is never its answer.
func TestForward_FutureBlock_PinnedAboveLatestJoinsNoBandRead(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ids := []string{"fm1", "fm2", "fm3"}
	heads := map[string]*atomic.Int64{}
	for _, id := range ids {
		head := &atomic.Int64{}
		head.Store(100)
		heads[id] = head
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					return r.URL.Host == id+".localhost" && strings.Contains(body, "eth_getBlockByNumber") && strings.Contains(body, `"latest"`)
				}).
				Reply(200).
				Map(func(res *http.Response) *http.Response {
					body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":{"number":"0x%x","timestamp":"0x6702a8f0"}}`, head.Load())
					res.Body = io.NopCloser(strings.NewReader(body))
					res.ContentLength = int64(len(body))
					return res
				})
		})
	}
	var nodesHold atomic.Bool
	leaderOut, release := heldBlockMock("0x65", &nodesHold, ids...)
	var lackHold atomic.Bool
	lackOut, lackRelease := heldBlockMock("0x66", &lackHold, ids...)

	// The network's defaults: eth_getBlockByNumber marks an empty answer
	// as an error, so a null attempt stays the request's last answer.
	network, ups := setupServedTipNetworkEvery(t, ctx, []servedTipFixture{
		{id: "fm1", chainID: 123, latestBlock: 100},
		{id: "fm2", chainID: 123, latestBlock: 100},
		{id: "fm3", chainID: 123, latestBlock: 100},
	}, &common.EvmServedTipConfig{Quorum: common.ServedTipQuorumMajority}, headRefreshInterval, func(c *common.NetworkConfig) {
		require.NoError(t, c.SetDefaults(nil, nil))
	})

	// Use-Upstream fm1 forms no lane: its Latest is fm1's head, 100, while
	// fm2 and fm3 make the network-wide view pin 0x65.
	leader := forwardAsync(ctx, network, blockReq("0x65", "fm1"))
	<-leaderOut
	// A read that took its Head and its pin before the pin shares the
	// leader's side, and its null, whatever the view pins while it waits.
	early := blockReq("0x65", "fm1")
	key, err := network.multiplexKey(ctx, early)
	require.NoError(t, err)
	require.Contains(t, key, "|unannounced")
	for _, u := range ups[1:] {
		heads[u.Id()].Store(0x65)
		voteHead(t, network, u, 0x65)
	}
	earlyGot := forwardAsync(ctx, network, early)
	req := blockReq("0x65", "fm1")
	require.Equal(t, int64(100), network.requestHead(ctx, req).Latest, "fm1's head")
	require.True(t, network.EvmPinned("fm1", 0x65), "the view pins the block")
	nodesHold.Store(true)
	got := settleFollower(forwardAsync(ctx, network, req), &nodesHold, release)
	require.NoError(t, got.err, "a block the view pins: never the null of a read sent before the pin")
	jrr, err := got.resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Contains(t, jrr.GetResultString(), "0x270f", "the block, which fm1 holds")
	for name, ch := range map[string]<-chan blockAnswer{"leader": leader, "early read": earlyGot} {
		got = <-ch
		require.NoError(t, got.err, name)
		jrr, err = got.resp.JsonRpcResponse(ctx)
		require.NoError(t, err)
		assert.Equal(t, "null", jrr.GetResultString(), "the %s's answer above its Latest, as fm1 gave it", name)
	}

	// fm1 lacks 0x66 past W, which the view pins above fm1's Latest: its
	// null is missing data, never an answer that the block does not exist,
	// for a read and the read that joins it alike, whose retry-empty
	// directive marks each null attempt.
	for _, u := range ups[1:] {
		heads[u.Id()].Store(0x66)
		voteHead(t, network, u, 0x66)
	}
	lackReq := func() *common.NormalizedRequest {
		req := blockReq("0x66", "fm1")
		req.Directives().RetryEmpty = true
		return req
	}
	req = lackReq()
	require.Less(t, network.requestHead(ctx, req).Latest, int64(0x66), "fm1's head")
	require.True(t, network.EvmPinned("fm1", 0x66), "the view pins the block")
	leader = forwardAsync(ctx, network, req)
	<-lackOut
	follower := settleFollower(forwardAsync(ctx, network, lackReq()), &lackHold, lackRelease)
	for name, got := range map[string]blockAnswer{"leader": <-leader, "follower": follower} {
		require.Error(t, got.err, "%s: a pinned block's null is missing data", name)
		assert.True(t, common.HasErrorCode(got.err, common.ErrCodeEndpointMissingData), "%s: got %v", name, got.err)
	}
}

// A read at cold start (no Latest yet) of a block at or below the
// ceiling is served as any announced block (EvmHead.Announces): it never
// joins a read sent while the ceiling was below the block, whose null is
// the nodes' answer (§7).
func TestForward_FutureBlock_ColdStartReadJoinsNoBandRead(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// No mock answers latest: no poll votes a hash, so the view has no
	// head, and Latest stays 0 while counters move the ceiling.
	ids := []string{"cs1", "cs2", "cs3"}
	var nodesHold atomic.Bool
	leaderOut, release := heldBlockMock("0x65", &nodesHold, ids...)
	network, ups := setupServedTipNetwork(t, ctx, []servedTipFixture{
		{id: "cs1", chainID: 123},
		{id: "cs2", chainID: 123},
		{id: "cs3", chainID: 123},
	})
	for _, u := range ups {
		u.EvmStatePoller().SuggestLatestBlock(100, time.Now())
	}
	h := servedHead(network, ctx)
	require.Zero(t, h.Latest, "no view yet")
	require.Equal(t, int64(100), h.Ceiling)

	leader := forwardAsync(ctx, network, blockReq("0x65", ""))
	<-leaderOut
	// A read that took its Head below the block shares the leader's side,
	// and its null as the nodes' answer.
	early := blockReq("0x65", "")
	require.Equal(t, int64(100), network.requestHead(ctx, early).Ceiling)
	earlyGot := forwardAsync(ctx, network, early)
	for _, u := range ups {
		u.EvmStatePoller().SuggestLatestBlock(0x65, time.Now())
	}
	h = servedHead(network, ctx)
	require.Zero(t, h.Latest, "no view yet")
	require.Equal(t, int64(0x65), h.Ceiling)
	nodesHold.Store(true)
	got := settleFollower(forwardAsync(ctx, network, blockReq("0x65", "")), &nodesHold, release)
	require.NoError(t, got.err, "a block the ceiling reached: never the null of a read sent below it")
	jrr, err := got.resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Contains(t, jrr.GetResultString(), "0x270f", "the block, which the nodes hold")
	for name, ch := range map[string]<-chan blockAnswer{"leader": leader, "early read": earlyGot} {
		got = <-ch
		require.NoError(t, got.err, name)
		jrr, err = got.resp.JsonRpcResponse(ctx)
		require.NoError(t, err)
		assert.Equal(t, "null", jrr.GetResultString(), "the %s's answer above the ceiling, as the nodes gave it", name)
	}
}

// heldBlockMock makes ids answer an eth_getBlockByNumber of blockHex with
// null, or the block while nodesHold. The first such read waits for
// release, out closed as it starts: the leader a follower may join.
func heldBlockMock(blockHex string, nodesHold *atomic.Bool, ids ...string) (out, release chan struct{}) {
	out, release = make(chan struct{}), make(chan struct{})
	var calls atomic.Int64
	for _, id := range ids {
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					return r.URL.Host == id+".localhost" && strings.Contains(body, "eth_getBlockByNumber") && strings.Contains(body, `"`+blockHex+`"`)
				}).
				Reply(200).
				Map(func(res *http.Response) *http.Response {
					result := "null"
					if nodesHold.Load() {
						result = futureBlockSentinel
					}
					if calls.Add(1) == 1 {
						close(out)
						<-release
					}
					body := `{"jsonrpc":"2.0","id":1,"result":` + result + `}`
					res.Body = io.NopCloser(strings.NewReader(body))
					res.ContentLength = int64(len(body))
					return res
				})
		})
	}
	return out, release
}

type blockAnswer struct {
	resp *common.NormalizedResponse
	err  error
}

// blockReq is an eth_getBlockByNumber of blockHex, for upstreams sel
// ("" for all).
func blockReq(blockHex, sel string) *common.NormalizedRequest {
	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["` + blockHex + `",false]}`))
	if sel != "" {
		req.SetDirectives(&common.RequestDirectives{UseUpstream: sel})
	}
	return req
}

// forwardAsync forwards req as a client read does, its answer on the
// returned channel.
func forwardAsync(ctx context.Context, network *Network, req *common.NormalizedRequest) <-chan blockAnswer {
	out := make(chan blockAnswer, 1)
	go func() {
		resp, err := network.Forward(ctx, req)
		resp, err = evm.HandleNetworkPostForward(ctx, network, req, resp, err)
		out <- blockAnswer{resp, err}
	}()
	return out
}

// settleFollower is follower's answer. Once it came, or after 3s, when a
// follower that joined the held leader waits on it, the nodes stop
// holding the block (nodesHold) and the leader's held attempt answers
// (release).
func settleFollower(follower <-chan blockAnswer, nodesHold *atomic.Bool, release chan struct{}) blockAnswer {
	var got blockAnswer
	received := false
	select {
	case got = <-follower:
		received = true
	case <-time.After(3 * time.Second):
	}
	nodesHold.Store(false)
	close(release)
	if !received {
		got = <-follower
	}
	return got
}

// mockMethodAnswer makes every listed upstream answer method with result,
// counting each dispatch.
func mockMethodAnswer(method, result string, dispatched *atomic.Int64, ids ...string) {
	for _, id := range ids {
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					if r.URL.Host != id+".localhost" {
						return false
					}
					if !strings.Contains(util.SafeReadBody(r), `"`+method+`"`) {
						return false
					}
					dispatched.Add(1)
					return true
				}).
				Reply(200).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":` + result + `}`))
		})
	}
}

// A by-hash answer that names a block above Latest is sent as it came, at
// once, and never cached (spec §6.4 by-hash answer, §7 family 5): its hash
// may be provisional, a flashblocks preconfirmation's. Two instances share
// a cache, and instance 1, one block ahead, cached a receipt of its
// Latest: instance 2, a block behind, serves it from the cache at once.
// eth_getLogs by blockHash is of the family. On instance 3 an upstream
// answers a preconfirmed receipt whose hash the sealed block does not
// keep: it goes out as returned, uncached, and once the view pins the
// sealed hash at that number the receipt read again is still the
// upstream's. Each answer is the block clock's hint: on instance 3 it has
// the view take the block; on instance 5 only the shared cache holds the
// receipt, and the clock fetches a voter's head within a round trip; on
// instance 6 that fetch goes to the cache's own voter.
func TestForward_ByHash_AboveLatestServedAsReturned(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cacheCfg := &common.CacheConfig{
		Connectors: []*common.ConnectorConfig{{
			Id:     "mem",
			Driver: common.DriverMemory,
			Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
		}},
		Policies: []*common.CachePolicyConfig{{
			Network:   "*",
			Method:    "*",
			Finality:  common.DataFinalityStateUnfinalized,
			TTL:       common.FixedDuration(time.Hour),
			Connector: "mem",
		}},
	}
	require.NoError(t, cacheCfg.SetDefaults())
	cache, err := evm.NewEvmJsonRpcCache(ctx, &log.Logger, cacheCfg)
	require.NoError(t, err)

	ahead, aheadUps := setupServedTipNetwork(t, ctx, []servedTipFixture{
		{id: "hc1", chainID: 123, latestBlock: 101},
		{id: "hc2", chainID: 123, latestBlock: 101},
	})
	behind, behindUps := setupServedTipNetwork(t, ctx, []servedTipFixture{
		{id: "hd1", chainID: 123, latestBlock: 100},
		{id: "hd2", chainID: 123, latestBlock: 100},
	})
	// The voters give Head.Finalized: the receipt's block is above it, so
	// finality is known and the unfinalized policy caches it.
	for _, u := range append(aheadUps, behindUps...) {
		setServedTipFinalized(t, u, 90)
	}
	require.Eventually(t, func() bool {
		return servedHead(ahead, ctx).Finalized == 90 && servedHead(behind, ctx).Finalized == 90
	}, 2*time.Second, 10*time.Millisecond, "both instances' Head.Finalized is their voters'")
	ahead.cacheDal = cache.WithProjectId("test")
	behind.cacheDal = cache.WithProjectId("test")
	require.Equal(t, int64(101), servedHead(ahead, ctx).Latest)
	require.Equal(t, int64(100), servedHead(behind, ctx).Latest)

	// receiptIn is the receipt of transaction a1 in block 101 hash.
	receiptIn := func(hash string) string {
		return `{"blockNumber":"0x65","blockHash":"` + hash + `","transactionHash":"0x00000000000000000000000000000000000000000000000000000000000000a1","status":"0x1"}`
	}
	receipt := receiptIn("0x00000000000000000000000000000000000000000000000000000000000000b1")
	var aheadCalls, behindCalls atomic.Int64
	mockMethodAnswer("eth_getTransactionReceipt", receipt, &aheadCalls, "hc1", "hc2")
	mockMethodAnswer("eth_getTransactionReceipt", receipt, &behindCalls, "hd1", "hd2")
	const receiptReq = `{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionReceipt","params":["0x00000000000000000000000000000000000000000000000000000000000000a1"]}`

	req := common.NewNormalizedRequest([]byte(receiptReq))
	resp, err := ahead.Forward(ctx, req)
	require.NoError(t, err)
	jrr, err := resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	require.Contains(t, jrr.GetResultString(), `"0x65"`, "instance 1's Latest includes the block")
	require.Eventually(t, func() bool {
		probe := common.NewNormalizedRequest([]byte(receiptReq))
		probe.SetNetwork(behind)
		got, err := cache.WithProjectId("test").Get(ctx, probe)
		return err == nil && got != nil && got.ResultPresence(ctx) == common.ResultPresent
	}, 2*time.Second, 20*time.Millisecond, "instance 1 cached the receipt")

	start := time.Now()
	req = common.NewNormalizedRequest([]byte(receiptReq))
	resp, err = behind.Forward(ctx, req)
	require.NoError(t, err)
	jrr, err = resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Contains(t, jrr.GetResultString(), `"0x65"`, "the cached receipt above instance 2's Latest, as cached")
	assert.Less(t, time.Since(start), 100*time.Millisecond, "at once: no wait for the view")
	assert.Zero(t, behindCalls.Load(), "served from the cache")

	var logsCalls atomic.Int64
	mockMethodAnswer("eth_getLogs", `[{"blockNumber":"0x65","blockHash":"0x00000000000000000000000000000000000000000000000000000000000000b1","logIndex":"0x0"}]`, &logsCalls, "hd1", "hd2")
	const logsReq = `{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"blockHash":"0x00000000000000000000000000000000000000000000000000000000000000b1"}]}`
	start = time.Now()
	resp, err = behind.Forward(ctx, common.NewNormalizedRequest([]byte(logsReq)))
	require.NoError(t, err)
	jrr, err = resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Contains(t, jrr.GetResultString(), `"0x65"`, "logs by hash above Latest, as returned")
	assert.Less(t, time.Since(start), 100*time.Millisecond, "at once: no wait for the view")
	assert.Positive(t, logsCalls.Load(), "dispatched to an upstream")
	time.Sleep(100 * time.Millisecond)
	probe := common.NewNormalizedRequest([]byte(logsReq))
	probe.SetNetwork(behind)
	got, err := cache.WithProjectId("test").Get(ctx, probe)
	assert.True(t, err != nil || got == nil || got.ResultPresence(ctx) != common.ResultPresent, "logs above Latest are not cached")

	// Instance 3: its voters reported 100 with a cadence of an hour; an
	// upstream answers a preconfirmed receipt of block 101 under a hash
	// (b1) the sealed block, tipHash("a", 101), does not keep.
	var head atomic.Int64
	head.Store(100)
	for _, id := range []string{"hf1", "hf2"} {
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					return r.URL.Host == id+".localhost" && strings.Contains(body, "eth_getBlockByNumber") && strings.Contains(body, `"latest"`)
				}).
				Reply(200).
				Map(func(res *http.Response) *http.Response {
					body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":%s}`, tipHead("a", uint64(head.Load())))
					res.Body = io.NopCloser(strings.NewReader(body))
					res.ContentLength = int64(len(body))
					return res
				})
		})
	}
	fresh, freshUps := setupServedTipNetwork(t, ctx, []servedTipFixture{
		{id: "hf1", chainID: 123, latestBlock: 100, debounce: time.Hour},
		{id: "hf2", chainID: 123, latestBlock: 100, debounce: time.Hour},
	})
	fresh.sources.start(ctx)
	for _, u := range freshUps {
		setServedTipFinalized(t, u, 90)
	}
	require.Eventually(t, func() bool { return servedHead(fresh, ctx).Finalized == 90 }, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, int64(100), servedHead(fresh, ctx).Latest)
	fresh.cacheDal = cache.WithProjectId("test")
	const preconfReq = `{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionReceipt","params":["0x00000000000000000000000000000000000000000000000000000000000000a3"]}`
	preconf := `{"blockNumber":"0x65","blockHash":"0x00000000000000000000000000000000000000000000000000000000000000b1","transactionHash":"0x00000000000000000000000000000000000000000000000000000000000000a3","status":"0x1"}`
	var freshCalls atomic.Int64
	mockMethodAnswer("eth_getTransactionReceipt", preconf, &freshCalls, "hf1", "hf2")
	head.Store(101)
	start = time.Now()
	resp, err = fresh.Forward(ctx, common.NewNormalizedRequest([]byte(preconfReq)))
	require.NoError(t, err)
	jrr, err = resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Contains(t, jrr.GetResultString(), `"0x00000000000000000000000000000000000000000000000000000000000000b1"`, "the preconfirmed receipt, as returned")
	assert.Less(t, time.Since(start), 100*time.Millisecond, "within a round trip: no wait for the view")
	require.Eventually(t, func() bool { return servedHead(fresh, ctx).Latest == 101 }, 2*time.Second, 10*time.Millisecond, "the answer's hint has the clock fetch a voter's head")
	c, pinned := fresh.chainTracker.View().PinAt(101)
	require.True(t, pinned)
	require.NotEqual(t, "b1", fmt.Sprintf("%x", c.Hash[31:]), "the view pins the sealed hash at 101")
	probe = common.NewNormalizedRequest([]byte(preconfReq))
	probe.SetNetwork(fresh)
	got, err = cache.WithProjectId("test").Get(ctx, probe)
	assert.True(t, err != nil || got == nil || got.ResultPresence(ctx) != common.ResultPresent, "a receipt above Latest is not cached")
	resp, err = fresh.Forward(ctx, common.NewNormalizedRequest([]byte(preconfReq)))
	require.NoError(t, err)
	jrr, err = resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Contains(t, jrr.GetResultString(), `"0x65"`, "never null once the view pins another hash there")
	assert.Equal(t, int64(2), freshCalls.Load(), "each read asked an upstream: nothing was cached")

	// Instance 5: its voters reported 100 at boot, poll once an hour and
	// hold 101 by the time the request comes; only the cache holds the
	// receipt of transaction a5 in block 101.
	var proofHead atomic.Int64
	proofHead.Store(100)
	var armed atomic.Bool
	var firstFetch atomic.Int64
	for _, id := range []string{"hp1", "hp2"} {
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					return r.URL.Host == id+".localhost" && strings.Contains(body, "eth_getBlockByNumber") && strings.Contains(body, `"latest"`)
				}).
				Reply(200).
				Map(func(res *http.Response) *http.Response {
					if armed.Load() {
						firstFetch.CompareAndSwap(0, time.Now().UnixNano())
					}
					body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":%s}`, tipHead("a", uint64(proofHead.Load())))
					res.Body = io.NopCloser(strings.NewReader(body))
					res.ContentLength = int64(len(body))
					return res
				})
		})
	}
	proof, proofUps := setupServedTipNetwork(t, ctx, []servedTipFixture{
		{id: "hp1", chainID: 123, latestBlock: 100, debounce: time.Hour, statePollerInterval: time.Hour},
		{id: "hp2", chainID: 123, latestBlock: 100, debounce: time.Hour, statePollerInterval: time.Hour},
	})
	proof.sources.start(ctx)
	for _, u := range proofUps {
		setServedTipFinalized(t, u, 90)
	}
	require.Eventually(t, func() bool { return servedHead(proof, ctx).Finalized == 90 }, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, int64(100), servedHead(proof, ctx).Latest)
	proof.cacheDal = cache.WithProjectId("test")
	const proofReq = `{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionReceipt","params":["0x00000000000000000000000000000000000000000000000000000000000000a5"]}`
	cached := `{"blockNumber":"0x65","blockHash":"` + tipHash("a", 101) + `","transactionHash":"0x00000000000000000000000000000000000000000000000000000000000000a5","status":"0x1"}`
	creq := common.NewNormalizedRequest([]byte(proofReq))
	creq.SetNetwork(proof)
	cresp := common.NewNormalizedResponse().WithRequest(creq).WithJsonRpcResponse(common.MustNewJsonRpcResponseFromBytes([]byte("1"), []byte(cached), nil))
	require.NoError(t, cache.WithProjectId("test").Set(ctx, creq, cresp))
	require.Eventually(t, func() bool {
		probe := common.NewNormalizedRequest([]byte(proofReq))
		probe.SetNetwork(proof)
		got, err := cache.WithProjectId("test").Get(ctx, probe)
		return err == nil && got != nil && got.ResultPresence(ctx) == common.ResultPresent
	}, 2*time.Second, 20*time.Millisecond, "the cache holds the receipt")
	var proofCalls atomic.Int64
	mockMethodAnswer("eth_getTransactionReceipt", cached, &proofCalls, "hp1", "hp2")
	proofHead.Store(101)
	armed.Store(true)
	start = time.Now()
	resp, err = proof.Forward(ctx, common.NewNormalizedRequest([]byte(proofReq)))
	took := time.Since(start)
	require.NoError(t, err)
	jrr, err = resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Contains(t, jrr.GetResultString(), `"0x65"`, "the cache's receipt, as cached")
	assert.Zero(t, proofCalls.Load(), "served from the cache")
	assert.Less(t, took, 100*time.Millisecond, "at once: no wait for the view")
	require.Eventually(t, func() bool { return firstFetch.Load() > 0 }, time.Second, 5*time.Millisecond, "the answer's hint had a voter's head fetched")
	assert.Less(t, time.Unix(0, firstFetch.Load()).Sub(start), 100*time.Millisecond, "the voter's head is fetched within a round trip of the answer")

	// Instance 6: as instance 5, but the receipt comes from a cache whose
	// head-aware connector reads a BDS server that voter hq9 also names, the
	// cache's own upstream, which holds the block; hq2, before it in id and
	// selection order and so the clock's fastest at equal scores, lacks it.
	// The proof's probe goes to hq9.
	bdsChain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 11, History: 20, First: 90, Halted: true})
	t.Cleanup(bdsChain.Close)
	bds, bdsAddr := startCacheHeadBds(t, bdsChain, false)
	bds.set(100, 0)
	bdsHost := strings.TrimPrefix(bdsAddr, "grpc://")
	// hq9's JSON-RPC calls go to the mocks: loopback hosts otherwise reach
	// the network (util.ResetGock), here the BDS's gRPC listener.
	gock.NetworkingFilter(func(r *http.Request) bool { return r.URL.Host != bdsHost })
	headCfg := cacheHeadCache("bds-proof", bdsAddr, 2*time.Second, false)
	headCfg.Connectors = append(headCfg.Connectors, cacheCfg.Connectors...)
	headCfg.Policies = append(headCfg.Policies, cacheCfg.Policies...)
	require.NoError(t, headCfg.SetDefaults())
	headCache, err := evm.NewEvmJsonRpcCache(ctx, &log.Logger, headCfg)
	require.NoError(t, err)
	var ownHead atomic.Int64
	ownHead.Store(100)
	var ownArmed atomic.Bool
	var ownFetches, otherFetches atomic.Int64
	var firstProbed atomic.Value
	for _, m := range []struct {
		host  string
		head  func() int64
		count *atomic.Int64
	}{{bdsHost, ownHead.Load, &ownFetches}, {"hq2.localhost", func() int64 { return 100 }, &otherFetches}} {
		gockWhole("http://"+m.host, func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					return r.URL.Host == m.host && strings.Contains(body, "eth_getBlockByNumber") && strings.Contains(body, `"latest"`)
				}).
				Reply(200).
				Map(func(res *http.Response) *http.Response {
					if ownArmed.Load() {
						m.count.Add(1)
						firstProbed.CompareAndSwap(nil, m.host)
					}
					body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":%s}`, tipHead("a", uint64(m.head())))
					res.Body = io.NopCloser(strings.NewReader(body))
					res.ContentLength = int64(len(body))
					return res
				})
		})
	}
	own, ownUps := setupServedTipNetwork(t, ctx, []servedTipFixture{
		{id: "hq2", chainID: 123, latestBlock: 100, debounce: time.Hour, statePollerInterval: time.Hour},
		{id: "hq9", chainID: 123, latestBlock: 100, debounce: time.Hour, statePollerInterval: time.Hour, endpoint: "http://" + bdsHost},
	})
	own.sources.start(ctx)
	for _, u := range ownUps {
		setServedTipFinalized(t, u, 90)
	}
	require.Eventually(t, func() bool { return servedHead(own, ctx).Finalized == 90 }, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, int64(100), servedHead(own, ctx).Latest)
	own.cacheDal = headCache.WithProjectId("test")
	own.cacheHead = headCache.CacheHead(own.networkId, own.EvmBlockTime)
	require.NotNil(t, own.cacheHead, "the BDS connector's realtime policy makes the cache head")
	require.Eventually(t, func() bool { return own.cacheHead.Server() == bdsHost }, 5*time.Second, 20*time.Millisecond, "the connector reads the BDS server")
	require.Equal(t, "hq9", own.cacheVoter(""), "hq9 names the cache's server")
	const ownReq = `{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionReceipt","params":["0x00000000000000000000000000000000000000000000000000000000000000a6"]}`
	ownReceipt := `{"blockNumber":"0x65","blockHash":"` + tipHash("a", 101) + `","transactionHash":"0x00000000000000000000000000000000000000000000000000000000000000a6","status":"0x1"}`
	oreq := common.NewNormalizedRequest([]byte(ownReq))
	oreq.SetNetwork(own)
	require.NoError(t, headCache.WithProjectId("test").Set(ctx, oreq, common.NewNormalizedResponse().WithRequest(oreq).WithJsonRpcResponse(common.MustNewJsonRpcResponseFromBytes([]byte("1"), []byte(ownReceipt), nil))))
	require.Eventually(t, func() bool {
		probe := common.NewNormalizedRequest([]byte(ownReq))
		probe.SetNetwork(own)
		got, err := headCache.WithProjectId("test").Get(ctx, probe)
		return err == nil && got != nil && got.ResultPresence(ctx) == common.ResultPresent
	}, 2*time.Second, 20*time.Millisecond, "the cache holds the receipt")
	var ownCalls atomic.Int64
	mockMethodAnswer("eth_getTransactionReceipt", ownReceipt, &ownCalls, "hq2")
	ownHead.Store(101)
	ownArmed.Store(true)
	resp, err = own.Forward(ctx, common.NewNormalizedRequest([]byte(ownReq)))
	require.NoError(t, err)
	jrr, err = resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Contains(t, jrr.GetResultString(), `"0x65"`, "the cache's receipt, as cached")
	assert.Zero(t, ownCalls.Load(), "served from the cache")
	require.Eventually(t, func() bool { return ownFetches.Load() > 0 }, time.Second, 5*time.Millisecond, "the answer's hint probed the cache's own voter")
	assert.Equal(t, bdsHost, firstProbed.Load(), "the proof's probe went to the cache's own voter, not the one lacking the block")

	// Instance 7: as instance 5, with integrity on, and the client asks
	// block 101 by hash. The integrity hook hands the answer to the tracker
	// before the proof: an answer is no vote, so it moves no clock sight,
	// and the proof has that voter's block by number fetched at once.
	var byHashHead atomic.Int64
	byHashHead.Store(100)
	var heldFetch atomic.Int64
	for _, id := range []string{"hr1", "hr2"} {
		for _, ref := range []string{`"latest"`, `"0x65"`} {
			gockWhole("http://"+id+".localhost", func(req *gock.Request) {
				req.Post("").
					Persist().
					Filter(func(r *http.Request) bool {
						body := util.SafeReadBody(r)
						return r.URL.Host == id+".localhost" && strings.Contains(body, "eth_getBlockByNumber") && strings.Contains(body, ref)
					}).
					Reply(200).
					Map(func(res *http.Response) *http.Response {
						n := uint64(byHashHead.Load())
						if ref == `"0x65"` {
							heldFetch.Add(1)
							n = 101
						}
						body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":%s}`, tipHead("a", n))
						res.Body = io.NopCloser(strings.NewReader(body))
						res.ContentLength = int64(len(body))
						return res
					})
			})
		}
	}
	byHash, byHashUps := setupServedTipNetworkEvery(t, ctx, []servedTipFixture{
		{id: "hr1", chainID: 123, latestBlock: 100, debounce: time.Hour, statePollerInterval: time.Hour},
		{id: "hr2", chainID: 123, latestBlock: 100, debounce: time.Hour, statePollerInterval: time.Hour},
	}, &common.EvmServedTipConfig{Quorum: common.ServedTipQuorumMajority}, headRefreshInterval, func(nw *common.NetworkConfig) {
		nw.Integrity = &common.IntegrityConfig{IntegritySettings: common.IntegritySettings{
			Checks: map[string]*common.IntegrityCheckConfig{"blockByHashIdentity": {Enabled: util.BoolPtr(true)}},
		}}
	})
	byHash.sources.start(ctx)
	for _, u := range byHashUps {
		setServedTipFinalized(t, u, 90)
	}
	require.Eventually(t, func() bool { return servedHead(byHash, ctx).Finalized == 90 }, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, int64(100), servedHead(byHash, ctx).Latest)
	var blockCalls atomic.Int64
	mockMethodAnswer("eth_getBlockByHash", string(tipHead("a", 101)), &blockCalls, "hr1", "hr2")
	byHashHead.Store(101)
	start = time.Now()
	resp, err = byHash.Forward(ctx, common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByHash","params":["`+tipHash("a", 101)+`",false]}`)))
	require.NoError(t, err)
	jrr, err = resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	require.Contains(t, jrr.GetResultString(), `"0x65"`, "block 101, as returned")
	require.Positive(t, blockCalls.Load(), "an upstream answered it")
	require.Eventually(t, func() bool { return servedHead(byHash, ctx).Latest == 101 }, 2*time.Second, 5*time.Millisecond,
		"the proof's held fetch moves Latest: the client's answer took no clock sight")
	assert.Less(t, time.Since(start), 200*time.Millisecond, "Latest reaches 101 within a round trip of the answer")
	assert.Positive(t, heldFetch.Load(), "block 101 by number from the voter that answered")
}

// A single-block read within 2 blocks above the lane's ceiling (spec §6.4: a
// node can hold such a block before a poll-only instance's report shows it)
// enters HeadBand and dispatches at once instead of stalling in EvmAwaitCeiling,
// while still sweeping and waiting for a holder via bandNext on a miss (never
// short-circuiting to null like eth_getBlockByNumber). Range queries
// (eth_getLogs) even 1 block above the ceiling and single-block reads more than
// 2 blocks above the ceiling still wait in EvmAwaitCeiling before dispatch.
func TestForward_NearCeilingSingleBlockRead_DispatchesWithoutWaiting(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 1) Happy path + empty block + boundary + range query on a poll-only network
	// whose latest reports stay at 100 while upstreams already hold 101 and 102.
	ids := []string{"nc1", "nc2"}
	var latestHead atomic.Int64
	latestHead.Store(100)
	var receipts101Calls, call101Calls, empty102Calls, logs101Calls atomic.Int64
	var receipts103Calls, receipts103EarlyCalls atomic.Int64
	const receipt101 = `[{"blockNumber":"0x65","transactionHash":"0x0000000000000000000000000000000000000000000000000000000000000065","status":"0x1","logs":[]}]`
	const receipt103 = `[{"blockNumber":"0x67","transactionHash":"0x0000000000000000000000000000000000000000000000000000000000000067","status":"0x1","logs":[]}]`

	for _, id := range ids {
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					return r.URL.Host == id+".localhost" && strings.Contains(body, "eth_getBlockByNumber") && strings.Contains(body, `"latest"`)
				}).
				Reply(200).
				Map(func(res *http.Response) *http.Response {
					body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":{"number":"0x%x","timestamp":"0x6702a8f0"}}`, latestHead.Load())
					res.Body = io.NopCloser(strings.NewReader(body))
					res.ContentLength = int64(len(body))
					return res
				})
		})
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					if r.URL.Host != id+".localhost" || !strings.Contains(body, `"eth_getBlockReceipts"`) || !strings.Contains(body, `"0x65"`) {
						return false
					}
					receipts101Calls.Add(1)
					return true
				}).
				Reply(200).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":` + receipt101 + `}`))
		})
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					if r.URL.Host != id+".localhost" || !strings.Contains(body, `"eth_call"`) || !strings.Contains(body, `"0x65"`) {
						return false
					}
					call101Calls.Add(1)
					return true
				}).
				Reply(200).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x2a"}`))
		})
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					if r.URL.Host != id+".localhost" || !strings.Contains(body, `"eth_getBlockReceipts"`) || !strings.Contains(body, `"0x66"`) {
						return false
					}
					empty102Calls.Add(1)
					return true
				}).
				Reply(200).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":[]}`))
		})
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					if r.URL.Host != id+".localhost" || !strings.Contains(body, `"eth_getBlockReceipts"`) || !strings.Contains(body, `"0x67"`) {
						return false
					}
					if latestHead.Load() < 0x67 {
						receipts103EarlyCalls.Add(1)
					}
					receipts103Calls.Add(1)
					return true
				}).
				Reply(200).
				Map(func(res *http.Response) *http.Response {
					result := "null"
					if latestHead.Load() >= 0x67 {
						result = receipt103
					}
					body := `{"jsonrpc":"2.0","id":1,"result":` + result + `}`
					res.Body = io.NopCloser(strings.NewReader(body))
					res.ContentLength = int64(len(body))
					return res
				})
		})
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					if r.URL.Host != id+".localhost" || !strings.Contains(body, `"eth_getLogs"`) {
						return false
					}
					logs101Calls.Add(1)
					return true
				}).
				Reply(200).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":[]}`))
		})
	}

	network, _ := setupServedTipNetwork(t, ctx, []servedTipFixture{
		{id: "nc1", chainID: 123, latestBlock: 100},
		{id: "nc2", chainID: 123, latestBlock: 100},
	})
	sampleBlockTime(t, network) // bt 1s, W 3s
	require.Equal(t, int64(100), servedHead(network, ctx).Ceiling)

	// eth_getBlockReceipts(101) at Ceiling+1 dispatches immediately without waiting for the ceiling.
	start := time.Now()
	resp, err := network.Forward(ctx, common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockReceipts","params":["0x65"]}`)))
	require.NoError(t, err)
	assert.Less(t, time.Since(start), 500*time.Millisecond, "eth_getBlockReceipts at Ceiling+1 must not block in EvmAwaitCeiling")
	jrr, err := resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Contains(t, jrr.GetResultString(), `"0x65"`)
	assert.Equal(t, int64(1), receipts101Calls.Load())

	// eth_call at Ceiling+1 also dispatches immediately without waiting for the ceiling.
	start = time.Now()
	resp, err = network.Forward(ctx, common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0xcA11bde05977b3631167028862bE2a173976CA11","data":"0x42cbb15c"},"0x65"]}`)))
	require.NoError(t, err)
	assert.Less(t, time.Since(start), 500*time.Millisecond, "eth_call at Ceiling+1 must not block in EvmAwaitCeiling")
	jrr, err = resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Equal(t, `"0x2a"`, string(jrr.GetResultBytes()))
	assert.Equal(t, int64(1), call101Calls.Load())

	// Empty block receipts ([]) at Ceiling+2 dispatches at once without waiting
	// in EvmAwaitCeiling or awaitBandHolder; without a verified empty-block
	// header in ChainTracker, ResultEmptySet sweeps peers to confirm [] before
	// returning.
	start = time.Now()
	resp, err = network.Forward(ctx, common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockReceipts","params":["0x66"]}`)))
	require.NoError(t, err)
	assert.Less(t, time.Since(start), 500*time.Millisecond, "empty block eth_getBlockReceipts at Ceiling+2 dispatches at once")
	jrr, err = resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Equal(t, "[]", jrr.GetResultString())
	assert.Equal(t, int64(len(ids)), empty102Calls.Load())

	// Range query (eth_getLogs) even at Ceiling+1 still waits W in EvmAwaitCeiling and refuses future_after_wait without dispatching.
	afterWait := func() float64 {
		return promUtil.ToFloat64(telemetry.MetricHeadRefusalTotal.WithLabelValues("test", network.Label(), "future_after_wait"))
	}
	beforeRefused := afterWait()
	start = time.Now()
	_, err = network.Forward(ctx, common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x65","toBlock":"0x65"}]}`)))
	require.Error(t, err, "eth_getLogs at Ceiling+1 must wait and refuse when ceiling stays at 100")
	assert.True(t, common.HasErrorCode(err, common.ErrCodeUpstreamBlockUnavailable), "got %v", err)
	assert.GreaterOrEqual(t, time.Since(start), 2500*time.Millisecond, "range query waits full W")
	assert.Zero(t, logs101Calls.Load(), "range query above ceiling never dispatches to lagging nodes")
	assert.Equal(t, beforeRefused+1, afterWait(), "counted future_after_wait")

	// Single-block read at Ceiling+3 (> 2 above ceiling) still waits in EvmAwaitCeiling until the ceiling reaches it.
	var reach103Timer *time.Timer
	t.Cleanup(func() {
		if reach103Timer != nil {
			reach103Timer.Stop()
		}
	})
	reach103Timer = time.AfterFunc(300*time.Millisecond, func() {
		latestHead.Store(0x67)
		network.intake.Observe(evm.Observation{Upstream: "nc1", Header: polledHead(t, "a", 0x67), Kind: evm.HeaderPolled, SentAt: time.Now(), RecvAt: time.Now()})
	})
	start = time.Now()
	resp, err = network.Forward(ctx, common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockReceipts","params":["0x67"]}`)))
	require.NoError(t, err)
	assert.GreaterOrEqual(t, time.Since(start), 250*time.Millisecond, "Ceiling+3 waited for ceiling instead of dispatching early")
	jrr, err = resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Contains(t, jrr.GetResultString(), `"0x67"`)
	assert.Zero(t, receipts103EarlyCalls.Load(), "Ceiling+3 never dispatched before ceiling reached 0x67")
	assert.Equal(t, int64(1), receipts103Calls.Load())

	// 2) Unhappy paths on a 3-upstream network at Ceiling=100:
	//    (a) eth_getBlockReceipts at Ceiling+2 when no upstream holds it at t=0:
	//        must NOT spray all 3 upstreams on the miss — asks 1 upstream, waits in
	//        awaitBandHolder until nc4 shows 0x66, then asks nc4 (2 calls total, 0 to nc5).
	//    (b) eth_getBlockReceipts at Ceiling+1 on a halted chain where no upstream ever
	//        reaches 0x65 within W: asks only 1 upstream total (never fans out to nc4/nc5).
	var nc4Holds atomic.Bool
	var triggerOnce sync.Once
	var bandNet *Network
	var holdTimer *time.Timer
	t.Cleanup(func() {
		if holdTimer != nil {
			holdTimer.Stop()
		}
	})
	const receipt102 = `[{"blockNumber":"0x66","transactionHash":"0x0000000000000000000000000000000000000000000000000000000000000066","status":"0x1","logs":[]}]`
	held102 := polledHead(t, "a", 0x66)
	bandIds := []string{"nc3", "nc4", "nc5"}
	miss102Calls := map[string]*atomic.Int64{"nc3": {}, "nc4": {}, "nc5": {}}
	var halted101Calls atomic.Int64
	for _, id := range bandIds {
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					if r.URL.Host != id+".localhost" || !strings.Contains(body, `"eth_getBlockReceipts"`) || !strings.Contains(body, `"0x66"`) {
						return false
					}
					miss102Calls[id].Add(1)
					return true
				}).
				Reply(200).
				Map(func(res *http.Response) *http.Response {
					result := "null"
					if id == "nc4" && nc4Holds.Load() {
						result = receipt102
					} else {
						triggerOnce.Do(func() {
							holdTimer = time.AfterFunc(250*time.Millisecond, func() {
								nc4Holds.Store(true)
								bandNet.intake.Observe(evm.Observation{Upstream: "nc4", Header: held102, Kind: evm.HeaderPolled, SentAt: time.Now(), RecvAt: time.Now()})
							})
						})
					}
					body := `{"jsonrpc":"2.0","id":1,"result":` + result + `}`
					res.Body = io.NopCloser(strings.NewReader(body))
					res.ContentLength = int64(len(body))
					return res
				})
		})
		gockWhole("http://"+id+".localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					if r.URL.Host != id+".localhost" || !strings.Contains(body, `"eth_getBlockReceipts"`) || !strings.Contains(body, `"0x65"`) {
						return false
					}
					halted101Calls.Add(1)
					return true
				}).
				Reply(200).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":null}`))
		})
	}
	bandNet, _ = setupServedTipNetwork(t, ctx, []servedTipFixture{
		{id: "nc3", chainID: 123, latestBlock: 100},
		{id: "nc4", chainID: 123, latestBlock: 100},
		{id: "nc5", chainID: 123, latestBlock: 100},
	})
	sampleBlockTime(t, bandNet)
	require.Equal(t, int64(100), servedHead(bandNet, ctx).Ceiling)

	// (b) First, while all 3 upstreams stay at 100, a halted-chain read at Ceiling+1 (0x65)
	// sends only 1 upstream call (no blind K-upstream fan-out) and waits W before returning null.
	start = time.Now()
	resp, err = bandNet.Forward(ctx, common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockReceipts","params":["0x65"]}`)))
	require.NoError(t, err)
	jrr, err = resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Equal(t, "null", jrr.GetResultString())
	assert.GreaterOrEqual(t, time.Since(start), 2500*time.Millisecond, "waited W for a holder")
	assert.Equal(t, int64(1), halted101Calls.Load(), "above-ceiling miss must not fan out across all 3 upstreams")

	// (a) Next, eth_getBlockReceipts at Ceiling+2 (0x66): 1 initial miss, waits in awaitBandHolder
	// without spraying untried upstreams, then 1 call to nc4 once nc4's evidence reaches 0x66.
	resp, err = bandNet.Forward(ctx, common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockReceipts","params":["0x66"]}`)))
	require.NoError(t, err)
	jrr, err = resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Contains(t, jrr.GetResultString(), `"0x66"`, "band wait finds nc4 once it holds 0x66")
	total102 := miss102Calls["nc3"].Load() + miss102Calls["nc4"].Load() + miss102Calls["nc5"].Load()
	assert.Equal(t, int64(2), total102, "1 initial miss + 1 call to proven holder nc4 (no blind sweep across all 3 upstreams)")
	assert.GreaterOrEqual(t, miss102Calls["nc4"].Load(), int64(1), "nc4 called once it reached 0x66")
}

// sampleBlockTime gives network its first block time sample: before it,
// every report counts as older than 1 bt, so no block is future (spec §6.4).
func sampleBlockTime(t *testing.T, network *Network) {
	t.Helper()
	for i := int64(0); i < 3; i++ {
		network.metricsTracker.SampleConfirmedHeaderTime(network.networkId, network.Label(), 1000+i, time.Now().Unix()+100+i)
	}
	require.Positive(t, network.EvmBlockTime())
}
