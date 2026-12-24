package erpc

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	bdsevm "github.com/blockchain-data-standards/manifesto/evm"
	"github.com/erpc/erpc/architecture/evm"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/telemetry"
	"github.com/erpc/erpc/util"
	gethcommon "github.com/ethereum/go-ethereum/common"
	gethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/h2non/gock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestEmptyResultAcceptShortCircuit verifies that the upstream loop returns
// immediately after the first emptyish result when the method is in the
// emptyResultAccept list. Before this fix, the loop tried every upstream for
// emptyish results and only checked emptyResultAccept at the failsafe-retry
// level — wasting time on slow/timing-out upstreams.
func TestEmptyResultAcceptShortCircuit(t *testing.T) {
	t.Run("TraceBlock_UnknownEmptyRotates", func(t *testing.T) {
		for _, mode := range []string{"hedge", "retry"} {
			for _, first := range []string{"[]", "[ \t\r\n ]", "[" + strings.Repeat(" ", 128) + "]", "{}", `""`, "null", "missing"} {
				t.Run(mode+"/"+first, func(t *testing.T) {
					util.ResetGock()
					t.Cleanup(util.ResetGock)
					util.SetupMocksForEvmStatePoller()
					var calls atomic.Int32
					for i, host := range []string{"http://rpc1.localhost", "http://rpc2.localhost"} {
						result := `[{"txHash":"0xabc","result":{"type":"CALL","gasUsed":"0x1"}}]`
						if i == 0 {
							result = first
						}
						gock.New(host).Post("").Filter(func(r *http.Request) bool {
							return strings.Contains(util.SafeReadBody(r), "debug_traceBlockByNumber")
						}).Persist().Reply(200).Map(func(r *http.Response) *http.Response {
							calls.Add(1)
							return r
						}).BodyString(func() string {
							if result == "missing" {
								return `{"jsonrpc":"2.0","id":1}`
							}
							return `{"jsonrpc":"2.0","id":1,"result":` + result + `}`
						}())
					}
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					var network *Network
					if mode == "hedge" {
						network = setupTestNetworkWithHedgePolicy(t, ctx, &common.HedgePolicyConfig{
							Delay: common.NewStaticDuration(250 * time.Millisecond), MaxCount: 1,
						})
					} else {
						network = setupTestNetworkWithRetryConfig(t, ctx,
							&common.DirectiveDefaultsConfig{RetryEmpty: util.BoolPtr(true)},
							&common.RetryPolicyConfig{MaxAttempts: 3, EmptyResultDelay: common.Duration(250 * time.Millisecond)},
						)
					}
					network.PinUpstreamOrderForTest("rpc1", "rpc2")
					req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"debug_traceBlockByNumber","params":["0x10",{"tracer":"callTracer"}]}`))
					req.ApplyDirectiveDefaults(network.cfg.DirectiveDefaults)
					start := time.Now()
					resp, err := network.Forward(ctx, req)
					require.NoError(t, err)
					require.NotNil(t, resp)
					defer resp.Release()
					jrr, err := resp.JsonRpcResponse()
					require.NoError(t, err)
					assert.Contains(t, jrr.GetResultString(), "0xabc")
					assert.Equal(t, int32(2), calls.Load())
					assert.Less(t, time.Since(start), 250*time.Millisecond)
					t.Logf("mode=%s first=%q calls=%d elapsed=%v", mode, first, calls.Load(), time.Since(start))
				})
			}
		}
	})
	t.Run("EthGetLogs_EmptyArray_OnlyFirstUpstreamCalled", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		var rpc1Calls, rpc2Calls atomic.Int32

		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				return strings.Contains(util.SafeReadBody(r), "eth_getLogs")
			}).
			Persist().
			Reply(200).
			Map(func(r *http.Response) *http.Response { rpc1Calls.Add(1); return r }).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  []interface{}{},
			})

		gock.New("http://rpc2.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				return strings.Contains(util.SafeReadBody(r), "eth_getLogs")
			}).
			Persist().
			Reply(200).
			Map(func(r *http.Response) *http.Response { rpc2Calls.Add(1); return r }).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  []interface{}{},
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupTestNetworkWithRetryConfig(t, ctx,
			&common.DirectiveDefaultsConfig{RetryEmpty: util.BoolPtr(true)},
			&common.RetryPolicyConfig{
				MaxAttempts:      3,
				Delay:            common.Duration(50 * time.Millisecond),
				EmptyResultDelay: common.Duration(200 * time.Millisecond),
			},
		)

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x1","toBlock":"0x100"}]}`)
		req := common.NewNormalizedRequest(requestBytes)
		req.ApplyDirectiveDefaults(network.cfg.DirectiveDefaults)

		start := time.Now()
		resp, err := network.Forward(ctx, req)
		elapsed := time.Since(start)

		require.NoError(t, err, "eth_getLogs empty should be accepted")
		require.NotNil(t, resp)

		jrr, jrrErr := resp.JsonRpcResponse()
		require.NoError(t, jrrErr)
		assert.Equal(t, "[]", jrr.GetResultString())
		assert.Equal(t, common.ResultEmptySet, resp.ResultPresence(), "result should be empty_set")

		t.Logf("rpc1=%d  rpc2=%d  elapsed=%v", rpc1Calls.Load(), rpc2Calls.Load(), elapsed)
		assert.Equal(t, int32(1), rpc1Calls.Load(), "rpc1 should be called exactly once")
		assert.Equal(t, int32(0), rpc2Calls.Load(), "rpc2 should never be called — short-circuited")
		assert.Less(t, elapsed, 500*time.Millisecond, "should return immediately without trying rpc2")
	})

	t.Run("EthCall_EmptyHex_OnlyFirstUpstreamCalled", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		var rpc1Calls, rpc2Calls atomic.Int32

		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				return strings.Contains(util.SafeReadBody(r), "eth_call")
			}).
			Persist().
			Reply(200).
			Map(func(r *http.Response) *http.Response { rpc1Calls.Add(1); return r }).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  "0x",
			})

		gock.New("http://rpc2.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				return strings.Contains(util.SafeReadBody(r), "eth_call")
			}).
			Persist().
			Reply(200).
			Map(func(r *http.Response) *http.Response { rpc2Calls.Add(1); return r }).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  "0x",
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupTestNetworkWithRetryConfig(t, ctx,
			&common.DirectiveDefaultsConfig{RetryEmpty: util.BoolPtr(true)},
			&common.RetryPolicyConfig{
				MaxAttempts:      3,
				Delay:            common.Duration(50 * time.Millisecond),
				EmptyResultDelay: common.Duration(200 * time.Millisecond),
			},
		)

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0xabc"},"latest"]}`)
		req := common.NewNormalizedRequest(requestBytes)
		req.ApplyDirectiveDefaults(network.cfg.DirectiveDefaults)

		start := time.Now()
		resp, err := network.Forward(ctx, req)
		elapsed := time.Since(start)

		require.NoError(t, err, "eth_call empty should be accepted")
		require.NotNil(t, resp)

		jrr, jrrErr := resp.JsonRpcResponse()
		require.NoError(t, jrrErr)
		assert.Equal(t, `"0x"`, jrr.GetResultString())
		assert.Equal(t, common.ResultPresent, resp.ResultPresence(), "eth_call 0x is ResultPresent")

		t.Logf("rpc1=%d  rpc2=%d  elapsed=%v", rpc1Calls.Load(), rpc2Calls.Load(), elapsed)
		assert.Equal(t, int32(1), rpc1Calls.Load(), "rpc1 should be called exactly once")
		assert.Equal(t, int32(0), rpc2Calls.Load(), "rpc2 should never be called — short-circuited")
		assert.Less(t, elapsed, 500*time.Millisecond, "should return immediately without trying rpc2")
	})

	t.Run("MethodNotInAcceptList_BothUpstreamsTried", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		var rpc1Calls, rpc2Calls atomic.Int32

		// eth_getBlockReceipts returns "[]" which is emptyish, but this
		// method is NOT in the emptyResultAccept list (nor the
		// mark-empty-as-error list) so both upstreams must be tried before
		// returning to the failsafe layer.
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				return strings.Contains(util.SafeReadBody(r), "eth_getBlockReceipts")
			}).
			Persist().
			Reply(200).
			Map(func(r *http.Response) *http.Response { rpc1Calls.Add(1); return r }).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  []interface{}{},
			})

		gock.New("http://rpc2.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				return strings.Contains(util.SafeReadBody(r), "eth_getBlockReceipts")
			}).
			Persist().
			Reply(200).
			Map(func(r *http.Response) *http.Response { rpc2Calls.Add(1); return r }).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  []interface{}{},
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupTestNetworkWithRetryConfig(t, ctx,
			&common.DirectiveDefaultsConfig{RetryEmpty: util.BoolPtr(true)},
			&common.RetryPolicyConfig{
				MaxAttempts:      2,
				Delay:            common.Duration(10 * time.Millisecond),
				EmptyResultDelay: common.Duration(10 * time.Millisecond),
			},
		)

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockReceipts","params":["0x1234"]}`)
		req := common.NewNormalizedRequest(requestBytes)
		req.ApplyDirectiveDefaults(network.cfg.DirectiveDefaults)

		resp, err := network.Forward(ctx, req)
		require.NoError(t, err, "should eventually return the emptyish result after trying all upstreams")
		require.NotNil(t, resp)

		t.Logf("rpc1=%d  rpc2=%d", rpc1Calls.Load(), rpc2Calls.Load())
		assert.GreaterOrEqual(t, rpc1Calls.Load(), int32(1), "rpc1 should be called at least once")
		assert.GreaterOrEqual(t, rpc2Calls.Load(), int32(1), "rpc2 should also be called — method not in accept list")
	})

	t.Run("NonEmptyResult_ReturnsImmediately_RegardlessOfAcceptList", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		var rpc1Calls, rpc2Calls atomic.Int32

		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				return strings.Contains(util.SafeReadBody(r), "eth_getBalance")
			}).
			Persist().
			Reply(200).
			Map(func(r *http.Response) *http.Response { rpc1Calls.Add(1); return r }).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  "0xde0b6b3a7640000",
			})

		gock.New("http://rpc2.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				return strings.Contains(util.SafeReadBody(r), "eth_getBalance")
			}).
			Persist().
			Reply(200).
			Map(func(r *http.Response) *http.Response { rpc2Calls.Add(1); return r }).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  "0xde0b6b3a7640000",
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// eth_getBalance is NOT in emptyResultAccept but the result is
		// non-emptyish so it should return after the first upstream anyway.
		network := setupTestNetworkWithRetryConfig(t, ctx,
			&common.DirectiveDefaultsConfig{RetryEmpty: util.BoolPtr(true)},
			&common.RetryPolicyConfig{
				MaxAttempts:      3,
				Delay:            common.Duration(50 * time.Millisecond),
				EmptyResultDelay: common.Duration(200 * time.Millisecond),
			},
		)

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBalance","params":["0xabc","latest"]}`)
		req := common.NewNormalizedRequest(requestBytes)
		req.ApplyDirectiveDefaults(network.cfg.DirectiveDefaults)

		start := time.Now()
		resp, err := network.Forward(ctx, req)
		elapsed := time.Since(start)

		require.NoError(t, err)
		require.NotNil(t, resp)

		jrr, jrrErr := resp.JsonRpcResponse()
		require.NoError(t, jrrErr)
		assert.Equal(t, `"0xde0b6b3a7640000"`, jrr.GetResultString())
		assert.Equal(t, common.ResultPresent, resp.ResultPresence())

		t.Logf("rpc1=%d  rpc2=%d  elapsed=%v", rpc1Calls.Load(), rpc2Calls.Load(), elapsed)
		assert.Equal(t, int32(1), rpc1Calls.Load(), "rpc1 should be called exactly once")
		assert.Equal(t, int32(0), rpc2Calls.Load(), "rpc2 should never be called — non-empty result returns immediately")
		assert.Less(t, elapsed, 500*time.Millisecond)
	})

	t.Run("DefaultAcceptList_EthGetLogs_ShortCircuitsWithoutExplicitConfig", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		var rpc1Calls, rpc2Calls atomic.Int32

		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				return strings.Contains(util.SafeReadBody(r), "eth_getLogs")
			}).
			Persist().
			Reply(200).
			Map(func(r *http.Response) *http.Response { rpc1Calls.Add(1); return r }).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  []interface{}{},
			})

		gock.New("http://rpc2.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				return strings.Contains(util.SafeReadBody(r), "eth_getLogs")
			}).
			Persist().
			Reply(200).
			Map(func(r *http.Response) *http.Response { rpc2Calls.Add(1); return r }).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  []interface{}{},
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// No EmptyResultAccept configured — the default list
		// (eth_getLogs, eth_call) should apply.
		network := setupTestNetworkWithRetryConfig(t, ctx,
			&common.DirectiveDefaultsConfig{RetryEmpty: util.BoolPtr(true)},
			&common.RetryPolicyConfig{
				MaxAttempts:      3,
				Delay:            common.Duration(50 * time.Millisecond),
				EmptyResultDelay: common.Duration(200 * time.Millisecond),
			},
		)

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x1","toBlock":"0x100"}]}`)
		req := common.NewNormalizedRequest(requestBytes)
		req.ApplyDirectiveDefaults(network.cfg.DirectiveDefaults)

		start := time.Now()
		resp, err := network.Forward(ctx, req)
		elapsed := time.Since(start)

		require.NoError(t, err)
		require.NotNil(t, resp)

		jrr, jrrErr := resp.JsonRpcResponse()
		require.NoError(t, jrrErr)
		assert.Equal(t, "[]", jrr.GetResultString())
		assert.Equal(t, common.ResultEmptySet, resp.ResultPresence())

		t.Logf("rpc1=%d  rpc2=%d  elapsed=%v", rpc1Calls.Load(), rpc2Calls.Load(), elapsed)
		assert.Equal(t, int32(1), rpc1Calls.Load(), "rpc1 should be called exactly once")
		assert.Equal(t, int32(0), rpc2Calls.Load(), "rpc2 should never be called — default accept list")
		assert.Less(t, elapsed, 500*time.Millisecond, "should return immediately")
	})

	t.Run("ExplicitAcceptList_IsAdditive_AcceptsUnverifiedBlockReceipts", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		var rpc1Calls, rpc2Calls atomic.Int32

		// eth_getBlockReceipts [] is not proven empty by default, so it sweeps;
		// adding it to retry.emptyResultAccept explicitly accepts it on the first call.
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				return strings.Contains(util.SafeReadBody(r), "eth_getBlockReceipts")
			}).
			Persist().
			Reply(200).
			Map(func(r *http.Response) *http.Response { rpc1Calls.Add(1); return r }).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  []interface{}{},
			})

		gock.New("http://rpc2.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				return strings.Contains(util.SafeReadBody(r), "eth_getBlockReceipts")
			}).
			Persist().
			Reply(200).
			Map(func(r *http.Response) *http.Response { rpc2Calls.Add(1); return r }).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  []interface{}{},
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupTestNetworkWithRetryConfig(t, ctx,
			&common.DirectiveDefaultsConfig{RetryEmpty: util.BoolPtr(true)},
			&common.RetryPolicyConfig{
				MaxAttempts:       2,
				Delay:             common.Duration(10 * time.Millisecond),
				EmptyResultDelay:  common.Duration(10 * time.Millisecond),
				EmptyResultAccept: []string{"eth_getBlockReceipts"},
			},
		)

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockReceipts","params":["0x1234"]}`)
		req := common.NewNormalizedRequest(requestBytes)
		req.ApplyDirectiveDefaults(network.cfg.DirectiveDefaults)

		resp, err := network.Forward(ctx, req)
		require.NoError(t, err)
		require.NotNil(t, resp)

		assert.Equal(t, int32(1), rpc1Calls.Load(), "rpc1 should be called once")
		assert.Equal(t, int32(0), rpc2Calls.Load(), "rpc2 should not be called — additive accept list short-circuits")
	})
}

// A chain whose header format eRPC reproduces proves an empty block by its
// hash; one whose format it cannot reproduce (Flow EVM) stays unaccepted by
// default and trusts the pinned header's transactionsRoot and gasUsed when
// integrity.trustUnverifiedEmptyBlockHeaders is true.
func TestEmptyResultAcceptFollowedEmptyBlock(t *testing.T) {
	t.Run("HashRecomputes_Default", func(t *testing.T) { followedEmptyBlock(t, true, false) })
	t.Run("HashRecomputes_TrustUnverifiedEnabled", func(t *testing.T) { followedEmptyBlock(t, true, true) })
	t.Run("FormatUnreproducible_Default", func(t *testing.T) { followedEmptyBlock(t, false, false) })
	t.Run("FormatUnreproducible_TrustUnverifiedEnabled", func(t *testing.T) { followedEmptyBlock(t, false, true) })
}

func followedEmptyBlock(t *testing.T, recomputes, trustUnverified bool) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	fillFetches := func() float64 {
		return metricSum(telemetry.MetricChainTrackerFetchTotal, map[string]string{"project": "test", "class": "fill"})
	}
	fillsAtStart := fillFetches()
	// The counters count only fetches made for a Forward under test, which
	// carry the marker in their context: tracker fetches (fill, no-source
	// asks) run on the network's context and cannot change them.
	type forwardUnderTest struct{}
	fctx := func(ctx context.Context) context.Context { return context.WithValue(ctx, forwardUnderTest{}, true) }
	marked := func(r *http.Response) bool { return r.Request.Context().Value(forwardUnderTest{}) != nil }
	// numberedBlockCalls counts block fetches by number; calls, each
	// method's calls of a Forward under test.
	var traceCalls, receiptCalls, numberedBlockCalls atomic.Int32
	calls := map[string]*atomic.Int32{"debug_traceBlockByNumber": &traceCalls, "eth_getBlockReceipts": &receiptCalls}
	var empty atomic.Bool
	var latestNum atomic.Int64
	latestNum.Store(0x3e8)
	// Headers carry no transactions array, as source headers do: only
	// transactionsRoot == EmptyTrieRoot and gasUsed == 0 prove a block empty,
	// and only in a header whose hash recomputes or, when
	// integrity.trustUnverifiedEmptyBlockHeaders is true on an opaque chain
	// (!headersVerified), on those pinned fields alone.
	// Heights:
	//   0x100: empty, finalized, below the window
	//   0x200: non-empty transactionsRoot, finalized, below the window
	//   0x3a0: empty, not finalized, below the window
	//   0x3e7, 0x3e8: empty-trie root, gasUsed=0
	//   0x3e9: missing transactionsRoot
	//   0x3ea: non-empty transactionsRoot (1 tx)
	//   0x3eb: hash mismatch where other headers verify
	//   0x3ec: unencodable header (unknown field) where other headers verify
	//   0x3ed: empty-trie root with nonzero gasUsed (must not prove empty!)
	//   0x3ee: empty-trie root with missing gasUsed (must not prove empty!)
	headers := make(map[int64]string)
	hashes := make(map[int64]gethcommon.Hash)
	var parent gethcommon.Hash
	for n := int64(0); n <= 0x3f0; n++ {
		h := &gethtypes.Header{ParentHash: parent, UncleHash: gethtypes.EmptyUncleHash, TxHash: gethtypes.EmptyTxsHash,
			ReceiptHash: gethtypes.EmptyReceiptsHash, Difficulty: big.NewInt(0), Number: big.NewInt(n), GasLimit: 30_000_000,
			Time: uint64(0x6702a8f0 + n), BaseFee: big.NewInt(7)}
		if n == 0x200 || n == 0x3ea {
			h.TxHash = gethcommon.HexToHash("0x" + strings.Repeat("ab", 32))
		}
		if n == 0x3ed {
			h.GasUsed = 21000
		}
		raw, err := h.MarshalJSON()
		require.NoError(t, err)
		var fields map[string]any
		require.NoError(t, json.Unmarshal(raw, &fields))
		if n == 0x3e9 {
			delete(fields, "transactionsRoot")
		}
		if n == 0x3ee {
			delete(fields, "gasUsed")
		}
		if !recomputes || n == 0x3eb {
			fields["extraData"] = "0x01"
		}
		if n == 0x3ec {
			fields["unknownOpaqueField"] = "0x1"
		}
		raw, err = json.Marshal(fields)
		require.NoError(t, err)
		headers[n] = string(raw)
		parent = h.Hash()
		hashes[n] = parent
	}
	refRe := regexp.MustCompile(`"params":\["(0x[0-9a-fA-F]+)"`)
	blockRef := func(body string) int64 {
		m := refRe.FindStringSubmatch(body)
		if m == nil {
			return -1
		}
		n, _ := common.HexToInt64(m[1])
		return n
	}
	headerDelay := map[string]time.Duration{"http://rpc1.localhost": 0, "http://rpc2.localhost": 5 * time.Millisecond}
	for _, host := range []string{"http://rpc1.localhost", "http://rpc2.localhost"} {
		gock.New(host).Post("").Persist().Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "eth_chainId") }).Reply(200).BodyString(`{"jsonrpc":"2.0","id":1,"result":"0x7b"}`)
		gock.New(host).Post("").Persist().Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "eth_syncing") }).Reply(200).BodyString(`{"jsonrpc":"2.0","id":1,"result":false}`)
		gock.New(host).Post("").Persist().Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "eth_getBlockByNumber") }).Reply(200).Map(func(r *http.Response) *http.Response {
			n := blockRef(util.SafeReadBody(r.Request))
			if n >= 0 && marked(r) {
				numberedBlockCalls.Add(1)
			}
			if n < 0 {
				n = latestNum.Load()
			}
			header, ok := headers[n]
			if !ok {
				header = "null"
			}
			r.Body = io.NopCloser(strings.NewReader(`{"jsonrpc":"2.0","id":1,"result":` + header + `}`))
			return r
		}).BodyString(`{}`).Delay(headerDelay[host])
		for method, full := range map[string]string{
			"debug_traceBlockByNumber": `[{"result":{"type":"CALL","gasUsed":"0x0"}}]`,
			"eth_getBlockReceipts":     `[{"transactionHash":"0x` + strings.Repeat("cd", 32) + `","status":"0x1","logs":[]}]`,
		} {
			gock.New(host).Post("").Persist().Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), method) }).Reply(200).Map(func(r *http.Response) *http.Response {
				if marked(r) {
					calls[method].Add(1)
				}
				result := full
				ref := blockRef(util.SafeReadBody(r.Request))
				if empty.Load() && ((ref != 0x3ea && ref != 0x3ed) || host == "http://rpc1.localhost") {
					result = "[]"
					if method == "debug_traceBlockByNumber" {
						result = "[" + strings.Repeat(" ", 128) + "]"
					}
				} else if ref == 0x3ed && method == "debug_traceBlockByNumber" {
					// 0x3ed commits 21000 gas in its header, so rpc2 returns a matching trace
					// while rpc1's empty array must not short-circuit.
					result = `[{"result":{"type":"CALL","gasUsed":"0x5208"}}]`
				}
				r.Body = io.NopCloser(strings.NewReader(`{"jsonrpc":"2.0","id":1,"result":` + result + `}`))
				return r
			}).BodyString(`{}`)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	integCfg := &common.IntegrityConfig{
		IntegritySettings: common.IntegritySettings{
			Checks: map[string]*common.IntegrityCheckConfig{"traceBlockGasReconciliation": {Enabled: util.BoolPtr(true)}},
			Follow: &common.IntegrityFollowConfig{Enabled: util.BoolPtr(true)},
		},
	}
	if trustUnverified {
		integCfg.TrustUnverifiedEmptyBlockHeaders = util.BoolPtr(true)
	}
	cfg := &common.NetworkConfig{Architecture: common.ArchitectureEvm, Evm: &common.EvmNetworkConfig{ChainId: 123}, Integrity: integCfg, Failsafe: []*common.FailsafeConfig{{Retry: &common.RetryPolicyConfig{MaxAttempts: 3, EmptyResultDelay: common.Duration(250 * time.Millisecond)}, Hedge: &common.HedgePolicyConfig{Delay: common.NewStaticDuration(250 * time.Millisecond), MaxCount: 1}}}}
	ups := []*common.UpstreamConfig{{Type: common.UpstreamTypeEvm, Id: "rpc1", Endpoint: "http://rpc1.localhost", Evm: &common.EvmUpstreamConfig{ChainId: 123}}, {Type: common.UpstreamTypeEvm, Id: "rpc2", Endpoint: "http://rpc2.localhost", Evm: &common.EvmUpstreamConfig{ChainId: 123}}}
	require.NoError(t, cfg.SetDefaults(ups, nil))
	n := setupTestNetwork(t, ctx, ups, cfg)
	n.PinUpstreamOrderForTest("rpc1", "rpc2")
	n.sources.start(ctx)
	evm.ClientRequested(n)
	for _, u := range n.upstreamsRegistry.GetNetworkUpstreams(ctx, n.networkId) {
		require.NoError(t, u.EvmStatePoller().Poll(ctx))
	}
	request := func(method, ref string) *common.NormalizedRequest {
		params := fmt.Sprintf(`["%s"]`, ref)
		if method == "debug_traceBlockByNumber" {
			params = fmt.Sprintf(`["%s",{"tracer":"callTracer"}]`, ref)
		}
		r := common.NewNormalizedRequest([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"%s","params":%s}`, method, params)))
		r.SetNetwork(n)
		r.SetDirectives(&common.RequestDirectives{RetryEmpty: true})
		return r
	}
	tracker := evm.ChainTrackerOf(ctx, n, "")
	window := int64(tracker.ReorgWindow())
	require.Eventually(t, func() bool {
		from, _, ok := tracker.FollowedRange()
		return ok && from == 0x3e8-window
	}, 10*time.Second, 10*time.Millisecond)
	fills := fillFetches()
	time.Sleep(500 * time.Millisecond)
	from, _, _ := tracker.FollowedRange()
	require.Equal(t, 0x3e8-window, from, "fill stops reorgWindow blocks below the head")
	require.Equal(t, fills, fillFetches(), "no fill fetch below reorgWindow")
	finalized := n.upstreamsRegistry.GetNetworkUpstreams(ctx, n.networkId)[0].EvmStatePoller().FinalizedBlock()
	require.True(t, 0x200 < finalized && finalized < 0x3a0 && 0x3a0 < from, "finalized=%x from=%x", finalized, from)
	trace := func(ref string) *common.NormalizedRequest { return request("debug_traceBlockByNumber", ref) }
	warm := trace("0x3e8")
	resp, err := n.Forward(ctx, warm)
	require.NoError(t, err)
	resp.Release()
	empty.Store(true)
	if !recomputes && !trustUnverified {
		// Without integrity.trustUnverifiedEmptyBlockHeaders, opaque headers
		// are not trusted as empty-block proof and normal retries still run.
		for method, counter := range calls {
			req := request(method, "0x3e8")
			require.False(t, evm.HasVerifiedEmptyBlock(req), "opaque header must not verify without trustUnverifiedEmptyBlockHeaders")
			before := counter.Load()
			resp, err = n.Forward(fctx(ctx), req)
			require.NoError(t, err)
			resp.Release()
			require.Greater(t, counter.Load()-before, int32(1), "default opaque %s must retry", method)
		}
		return
	}
	require.True(t, evm.HasVerifiedEmptyBlock(warm))
	require.True(t, evm.HasVerifiedEmptyBlock(request("eth_getBlockReceipts", "0x3e7")))
	// 0x3e8 and 0x3e7 are pinned with no transactions, so their empty
	// traces and receipts are the answer. No pin holds a block below the
	// window: where headers verify, one header read proves finalized 0x100
	// empty and finalized 0x200 not empty. latest is a tag and 0x3a0 is not
	// finalized, so neither is proven nor read.
	for method, counter := range calls {
		for _, ref := range []string{"0x3e8", "0x3e7", "latest", "0x100", "0x200", "0x3a0"} {
			before, beforeBlock := counter.Load(), numberedBlockCalls.Load()
			start := time.Now()
			resp, err = n.Forward(fctx(ctx), request(method, ref))
			require.NoError(t, err)
			jrr, e := resp.JsonRpcResponse()
			require.NoError(t, e)
			t.Logf("method=%s ref=%s result=%q proof=%v", method, ref, jrr.GetResultString(), evm.HasVerifiedEmptyBlock(resp.Request()))
			require.True(t, strings.HasPrefix(strings.TrimSpace(jrr.GetResultString()), "["))
			resp.Release()
			got := counter.Load() - before
			wantReads := int32(0)
			if recomputes && (ref == "0x100" || ref == "0x200") {
				wantReads = 1
			}
			require.Equal(t, wantReads, numberedBlockCalls.Load()-beforeBlock, "header reads of %s %s", method, ref)
			if recomputes && ref == "0x100" {
				require.Equal(t, int32(1), got, "%s %s", method, ref)
			} else if ref == "0x3e8" || ref == "0x3e7" {
				require.Equal(t, int32(1), got, "%s %s", method, ref)
				require.Equal(t, beforeBlock, numberedBlockCalls.Load(), "the held pin proves the block: no block fetch at all")
				require.Less(t, time.Since(start), 250*time.Millisecond)
			} else {
				require.Greater(t, got, int32(1), "%s %s", method, ref)
			}
			t.Logf("method=%s ref=%s calls=%d numberedBlockCalls=%d elapsed=%v", method, ref, got, numberedBlockCalls.Load()-beforeBlock, time.Since(start))
		}
	}
	latestNum.Store(0x3ea)
	for _, u := range n.upstreamsRegistry.GetNetworkUpstreams(ctx, n.networkId) {
		u.EvmStatePoller().SuggestLatestBlock(0x3ea, time.Now())
	}
	require.Eventually(t, func() bool {
		_, ok := evm.ChainTrackerOf(ctx, n, "").HashAt(0x3ea)
		return ok
	}, 15*time.Second, 10*time.Millisecond)
	marker := map[string]string{"debug_traceBlockByNumber": "CALL", "eth_getBlockReceipts": "transactionHash"}
	for method, counter := range calls {
		noRoot := request(method, "0x3e9")
		require.False(t, evm.HasVerifiedEmptyBlock(noRoot), "a header without transactionsRoot proves nothing")
		beforeMissing := counter.Load()
		resp, err = n.Forward(fctx(ctx), noRoot)
		require.NoError(t, err)
		resp.Release()
		require.Greater(t, counter.Load()-beforeMissing, int32(1), method)
		beforeNonempty := counter.Load()
		resp, err = n.Forward(fctx(ctx), request(method, "0x3ea"))
		require.False(t, evm.HasVerifiedEmptyBlock(request(method, "0x3ea")), "a transactionsRoot of one transaction proves the block is not empty")
		require.NoError(t, err)
		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		require.Contains(t, jrr.GetResultString(), marker[method], "rpc1's empty array is no answer for a block with a transaction")
		resp.Release()
		require.Equal(t, int32(2), counter.Load()-beforeNonempty, method)
	}
	// Advance through 0x3ed so 0x3eb (hash mismatch), 0x3ec (unencodable),
	// and 0x3ed (nonzero gasUsed) are pinned. (0x3ee, missing gasUsed, is
	// pinned after the gRPC StreamBlocks check below because StreamBlocks
	// rejects headers missing gasUsed and closes the resumable tap.)
	latestNum.Store(0x3ed)
	for _, u := range n.upstreamsRegistry.GetNetworkUpstreams(ctx, n.networkId) {
		u.EvmStatePoller().SuggestLatestBlock(0x3ed, time.Now())
	}
	require.Eventually(t, func() bool {
		_, ok := evm.ChainTrackerOf(ctx, n, "").HashAt(0x3ed)
		return ok
	}, 15*time.Second, 10*time.Millisecond)
	for _, u := range n.upstreamsRegistry.GetNetworkUpstreams(ctx, n.networkId) {
		require.NoError(t, u.EvmStatePoller().Poll(ctx))
	}
	// Nonzero gasUsed (0x3ed) never proves a block empty, even on opaque chains
	// with trustUnverifiedEmptyBlockHeaders enabled.
	for method, counter := range calls {
		badGas := request(method, "0x3ed")
		require.False(t, evm.HasVerifiedEmptyBlock(badGas), "header 0x3ed with nonzero gasUsed must not prove empty")
		before := counter.Load()
		resp, err = n.Forward(fctx(ctx), badGas)
		require.NoError(t, err)
		resp.Release()
		require.Greater(t, counter.Load()-before, int32(1), "must sweep %s 0x3ed", method)
	}
	if recomputes {
		// Once any header on the network has verified, neither a hash mismatch
		// (0x3eb) nor an unencodable header copy (0x3ec) proves a block empty,
		// even if trustUnverifiedEmptyBlockHeaders is enabled.
		for _, ref := range []string{"0x3eb", "0x3ec"} {
			for method, counter := range calls {
				untrusted := request(method, ref)
				require.False(t, evm.HasVerifiedEmptyBlock(untrusted), "verifiable network must reject %s (trustUnverified=%v)", ref, trustUnverified)
				before := counter.Load()
				resp, err = n.Forward(fctx(ctx), untrusted)
				require.NoError(t, err)
				resp.Release()
				require.Greater(t, counter.Load()-before, int32(1), "verifiable network must sweep %s %s", method, ref)
			}
		}
		if trustUnverified {
			return
		}
	}
	// Setting retry.emptyResultAccept explicitly is purely additive and never
	// disables HasVerifiedEmptyBlock proof on proven-empty blocks.
	for _, tc := range []struct {
		name string
		list []string
	}{
		{"explicitEmpty", []string{}},
		{"explicitOther", []string{"eth_call"}},
		{"explicitTrace", []string{"debug_traceBlockByNumber"}},
		{"nilDefault", nil},
	} {
		policy := &common.RetryPolicyConfig{MaxAttempts: 3, EmptyResultDelay: common.Duration(250 * time.Millisecond), EmptyResultAccept: tc.list}
		require.NoError(t, policy.SetDefaults(nil))
		for _, executor := range n.failsafeExecutors {
			if executor.cfg == nil || executor.cfg.Retry == nil {
				continue
			}
			executor.cfg.Retry = policy.Copy()
			executor.emptyResultAccept = policy.EmptyResultAccept
		}
		before := traceCalls.Load()
		resp, err = n.Forward(fctx(ctx), trace("0x3e8"))
		require.NoError(t, err)
		resp.Release()
		require.Equal(t, int32(1), traceCalls.Load()-before, "policy=%s must keep HasVerifiedEmptyBlock active", tc.name)
	}
	// The heads since moved the window's top only: one fill fetch per
	// block of reorgWindow over the whole flow.
	from, _, _ = tracker.FollowedRange()
	require.Equal(t, 0x3e8-window, from)
	require.Equal(t, float64(window), fillFetches()-fillsAtStart, "fill fetches without a resumable tap")

	// A gRPC resume 2× reorgWindow below the head, inside maxBackfill (5m
	// at one block a second): fill reaches the cursor on demand, and the
	// stream sends every block above it, oldest first. While the stream is
	// open, fill holds the whole window.
	tip, ok := tracker.Tip()
	require.True(t, ok)
	cursor := tip.Number - uint64(2*window)
	conn, mdCtx := grpcConn(t, ctx, n)
	sctx, stopStream := context.WithTimeout(mdCtx, 10*time.Second)
	defer stopStream()
	stream, err := bdsevm.NewStreamServiceClient(conn).StreamBlocks(sctx, &bdsevm.StreamBlocksRequest{FromBlock: &cursor, FromHash: hashes[int64(cursor)].Bytes()})
	require.NoError(t, err)
	// 0x3e9 has no transactionsRoot, so the stream cannot encode it.
	for want := int64(cursor) + 1; want <= 0x3e8; want++ {
		msg, err := stream.Recv()
		require.NoError(t, err, "block %d", want)
		require.Equal(t, uint64(want), msg.GetHeader().GetNumber())
		require.Equal(t, hashes[want].Bytes(), msg.GetHeader().GetHash(), "block %d", want)
	}
	require.Eventually(t, func() bool {
		from, _, ok := tracker.FollowedRange()
		return ok && from == int64(tip.Number)-300
	}, 10*time.Second, 10*time.Millisecond, "an open resumable tap fills down to maxBackfill")
	stopStream()

	// Missing gasUsed (0x3ee) also never proves a block empty, even on opaque
	// chains with trustUnverifiedEmptyBlockHeaders enabled.
	latestNum.Store(0x3ee)
	for _, u := range n.upstreamsRegistry.GetNetworkUpstreams(ctx, n.networkId) {
		u.EvmStatePoller().SuggestLatestBlock(0x3ee, time.Now())
	}
	require.Eventually(t, func() bool {
		_, ok := evm.ChainTrackerOf(ctx, n, "").HashAt(0x3ee)
		return ok
	}, 15*time.Second, 10*time.Millisecond)
	for method, counter := range calls {
		missingGas := request(method, "0x3ee")
		require.False(t, evm.HasVerifiedEmptyBlock(missingGas), "header 0x3ee with missing gasUsed must not prove empty")
		before := counter.Load()
		resp, err = n.Forward(fctx(ctx), missingGas)
		require.NoError(t, err)
		resp.Release()
		require.Greater(t, counter.Load()-before, int32(1), "must sweep %s 0x3ee", method)
	}
}
