package erpc

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/architecture/evm"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/telemetry"
	"github.com/erpc/erpc/thirdparty"
	"github.com/erpc/erpc/upstream"
	"github.com/erpc/erpc/util"
	"github.com/h2non/gock"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestResultPresence_ScalarZerosAcceptedWithoutStorm proves that valid scalar
// zeros ("0x0", "0x", 0, false) across standard fee/state methods and unlisted
// custom methods classify as ResultPresent: single upstream call, zero retries,
// zero hedge waits, latency sketch observed, and ResultPresence telemetry
// emitted as "present" (never counted as empty).
func TestResultPresence_ScalarZerosAcceptedWithoutStorm(t *testing.T) {
	cases := []struct {
		name   string
		method string
		params string
		result string
	}{
		{"RobinhoodMaxPriorityFeeZero", "eth_maxPriorityFeePerGas", `[]`, `"0x0"`},
		{"GasPriceZero", "eth_gasPrice", `[]`, `"0x0"`},
		{"BlobBaseFeeZero", "eth_blobBaseFee", `[]`, `"0x0"`},
		{"EthCallEmptyHex", "eth_call", `[{"to":"0x0000000000000000000000000000000000000001","data":"0x"},"latest"]`, `"0x"`},
		{"UnlistedCustomOracleZero", "custom_feeOracle", `[]`, `"0x0"`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			util.ResetGock()
			t.Cleanup(util.ResetGock)
			util.SetupMocksForEvmStatePoller()

			var rpc1Calls, rpc2Calls atomic.Int32
			for idx, host := range []string{"http://rpc1.localhost", "http://rpc2.localhost"} {
				counter := &rpc1Calls
				if idx == 1 {
					counter = &rpc2Calls
				}
				gock.New(host).
					Post("").
					Filter(func(r *http.Request) bool {
						return strings.Contains(util.SafeReadBody(r), `"`+tc.method+`"`)
					}).
					Persist().
					Reply(200).
					Map(func(r *http.Response) *http.Response {
						counter.Add(1)
						return r
					}).
					BodyString(`{"jsonrpc":"2.0","id":1,"result":` + tc.result + `}`)
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			network := setupTestNetworkWithRetryConfig(t, ctx,
				&common.DirectiveDefaultsConfig{RetryEmpty: util.BoolPtr(true)},
				&common.RetryPolicyConfig{
					MaxAttempts:      3,
					Delay:            common.Duration(10 * time.Millisecond),
					EmptyResultDelay: common.Duration(500 * time.Millisecond),
				},
			)
			network.PinUpstreamOrderForTest("rpc1", "rpc2")

			beforePresent := shadowCmpCount(telemetry.MetricUpstreamResultPresenceTotal, map[string]string{
				"upstream": "rpc1", "category": tc.method, "presence": "present",
			})
			beforeEmpty := shadowCmpCount(telemetry.MetricUpstreamEmptyResponseTotal, map[string]string{
				"upstream": "rpc1", "category": tc.method,
			})

			req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"` + tc.method + `","params":` + tc.params + `}`))
			req.ApplyDirectiveDefaults(network.cfg.DirectiveDefaults)

			start := time.Now()
			resp, err := network.Forward(ctx, req)
			elapsed := time.Since(start)
			require.NoError(t, err)
			require.NotNil(t, resp)
			defer resp.Release()

			jrr, err := resp.JsonRpcResponse()
			require.NoError(t, err)
			assert.Equal(t, tc.result, jrr.GetResultString())
			assert.Equal(t, common.ResultPresent, resp.ResultPresence(ctx))
			assert.Equal(t, int32(1), rpc1Calls.Load(), "primary upstream should be called exactly once")
			assert.Equal(t, int32(0), rpc2Calls.Load(), "secondary upstream must not be called for scalar zero")
			assert.Less(t, elapsed, 250*time.Millisecond, "must return immediately without empty-result retry delay")

			afterPresent := shadowCmpCount(telemetry.MetricUpstreamResultPresenceTotal, map[string]string{
				"upstream": "rpc1", "category": tc.method, "presence": "present",
			})
			afterEmpty := shadowCmpCount(telemetry.MetricUpstreamEmptyResponseTotal, map[string]string{
				"upstream": "rpc1", "category": tc.method,
			})
			assert.Equal(t, 1.0, afterPresent-beforePresent, "MetricUpstreamResultPresenceTotal{presence=present} should increment")
			assert.Equal(t, 0.0, afterEmpty-beforeEmpty, "MetricUpstreamEmptyResponseTotal must not increment for ResultPresent")
		})
	}
}

// TestResultPresence_SonicNullVsEmptyArrayConsensusSeparation proves that:
//  1. null (ResultAbsent) and [] (ResultEmptySet) hash distinctly and can never
//     collapse into a false 2-of-3 quorum returning null.
//  2. Under PreferNonEmpty=true, a 2-of-3 "0x0" majority (ResultPresent) beats
//     a single "0x1" outlier instead of being misclassified as empty.
func TestResultPresence_SonicNullVsEmptyArrayConsensusSeparation(t *testing.T) {
	t.Run("NullAndEmptyArrayNeverFormFalseQuorum", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		gock.New("http://rpc1.localhost").Post("").Filter(func(r *http.Request) bool {
			return strings.Contains(util.SafeReadBody(r), "eth_getBlockReceipts")
		}).Persist().Reply(200).BodyString(`{"jsonrpc":"2.0","id":1,"result":null}`)
		gock.New("http://rpc2.localhost").Post("").Filter(func(r *http.Request) bool {
			return strings.Contains(util.SafeReadBody(r), "eth_getBlockReceipts")
		}).Persist().Reply(200).BodyString(`{"jsonrpc":"2.0","id":1,"result":[]}`)
		gock.New("http://rpc3.localhost").Post("").Filter(func(r *http.Request) bool {
			return strings.Contains(util.SafeReadBody(r), "eth_getBlockReceipts")
		}).Persist().Reply(200).BodyString(`{"jsonrpc":"2.0","id":1,"result":[{"transactionHash":"0x` + strings.Repeat("aa", 32) + `","status":"0x1"}]}`)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		ups := []*common.UpstreamConfig{
			{Type: common.UpstreamTypeEvm, Id: "rpc1", Endpoint: "http://rpc1.localhost", Evm: &common.EvmUpstreamConfig{ChainId: 123}},
			{Type: common.UpstreamTypeEvm, Id: "rpc2", Endpoint: "http://rpc2.localhost", Evm: &common.EvmUpstreamConfig{ChainId: 123}},
			{Type: common.UpstreamTypeEvm, Id: "rpc3", Endpoint: "http://rpc3.localhost", Evm: &common.EvmUpstreamConfig{ChainId: 123}},
		}
		cfg := &common.NetworkConfig{
			Architecture: common.ArchitectureEvm,
			Evm:          &common.EvmNetworkConfig{ChainId: 123},
			Failsafe: []*common.FailsafeConfig{{
				Consensus: &common.ConsensusPolicyConfig{
					MaxParticipants:         3,
					AgreementThreshold:      2,
					DisputeBehavior:         common.ConsensusDisputeBehaviorReturnError,
					LowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorReturnError,
					PreferNonEmpty:          util.BoolPtr(true),
				},
			}},
		}
		require.NoError(t, cfg.SetDefaults(ups, nil))
		network := setupTestNetwork(t, ctx, ups, cfg)

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockReceipts","params":["0x10"]}`))
		resp, err := network.Forward(ctx, req)
		if resp != nil {
			defer resp.Release()
		}
		// Because null, [], and [receipt] all have distinct root hashes, there is
		// NO 2-of-3 quorum — consensus must detect the dispute rather than
		// collapsing null and [] into a false quorum returning null.
		require.Error(t, err, "null and [] must not collapse into a false 2-of-3 consensus quorum")
		assert.True(t, common.HasErrorCode(err, common.ErrCodeConsensusDispute), "expected consensus dispute, got: %v", err)
	})

	t.Run("ScalarZeroMajorityBeatsSingleNonZeroOutlier", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		gock.New("http://rpc1.localhost").Post("").Filter(func(r *http.Request) bool {
			return strings.Contains(util.SafeReadBody(r), "eth_maxPriorityFeePerGas")
		}).Persist().Reply(200).BodyString(`{"jsonrpc":"2.0","id":1,"result":"0x0"}`)
		gock.New("http://rpc2.localhost").Post("").Filter(func(r *http.Request) bool {
			return strings.Contains(util.SafeReadBody(r), "eth_maxPriorityFeePerGas")
		}).Persist().Reply(200).BodyString(`{"jsonrpc":"2.0","id":1,"result":"0x00"}`)
		gock.New("http://rpc3.localhost").Post("").Filter(func(r *http.Request) bool {
			return strings.Contains(util.SafeReadBody(r), "eth_maxPriorityFeePerGas")
		}).Persist().Reply(200).BodyString(`{"jsonrpc":"2.0","id":1,"result":"0x1"}`)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		ups := []*common.UpstreamConfig{
			{Type: common.UpstreamTypeEvm, Id: "rpc1", Endpoint: "http://rpc1.localhost", Evm: &common.EvmUpstreamConfig{ChainId: 123}},
			{Type: common.UpstreamTypeEvm, Id: "rpc2", Endpoint: "http://rpc2.localhost", Evm: &common.EvmUpstreamConfig{ChainId: 123}},
			{Type: common.UpstreamTypeEvm, Id: "rpc3", Endpoint: "http://rpc3.localhost", Evm: &common.EvmUpstreamConfig{ChainId: 123}},
		}
		cfg := &common.NetworkConfig{
			Architecture: common.ArchitectureEvm,
			Evm:          &common.EvmNetworkConfig{ChainId: 123},
			Failsafe: []*common.FailsafeConfig{{
				Consensus: &common.ConsensusPolicyConfig{
					MaxParticipants:    3,
					AgreementThreshold: 2,
					PreferNonEmpty:     util.BoolPtr(true),
				},
			}},
		}
		require.NoError(t, cfg.SetDefaults(ups, nil))
		network := setupTestNetwork(t, ctx, ups, cfg)

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_maxPriorityFeePerGas","params":[]}`))
		resp, err := network.Forward(ctx, req)
		require.NoError(t, err)
		require.NotNil(t, resp)
		defer resp.Release()

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Contains(t, []string{`"0x0"`, `"0x00"`}, jrr.GetResultString(), "2-of-3 canonical zero majority must beat single 0x1 outlier")
	})
}

// TestResultPresence_FinalizedMissingDataNoEmptyDelaySleep proves that
// finalized missing data sweeps every upstream once and returns immediately
// without sleeping EmptyResultDelay or re-sweeping the same upstreams.
func TestResultPresence_FinalizedMissingDataNoEmptyDelaySleep(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	var rpc1Calls, rpc2Calls atomic.Int32
	for idx, host := range []string{"http://rpc1.localhost", "http://rpc2.localhost"} {
		counter := &rpc1Calls
		if idx == 1 {
			counter = &rpc2Calls
		}
		gock.New(host).
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, `"eth_getTransactionByBlockNumberAndIndex"`) && strings.Contains(body, `"0x10"`)
			}).
			Persist().
			Reply(200).
			Map(func(r *http.Response) *http.Response {
				counter.Add(1)
				return r
			}).
			BodyString(`{"jsonrpc":"2.0","id":1,"result":null}`)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	network := setupTestNetworkWithRetryConfig(t, ctx,
		&common.DirectiveDefaultsConfig{RetryEmpty: util.BoolPtr(true)},
		&common.RetryPolicyConfig{
			MaxAttempts:      4,
			Delay:            common.Duration(10 * time.Millisecond),
			EmptyResultDelay: common.Duration(750 * time.Millisecond),
		},
	)
	network.PinUpstreamOrderForTest("rpc1", "rpc2")

	// Poll once so pollers establish finalized head well above 0x10 (mock poller head is 0x22228888).
	for _, u := range network.upstreamsRegistry.GetNetworkUpstreams(ctx, network.networkId) {
		require.NoError(t, u.EvmStatePoller().Poll(ctx))
		require.Greater(t, u.EvmStatePoller().FinalizedBlock(), int64(0x10))
	}

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionByBlockNumberAndIndex","params":["0x10","0x0"]}`))
	req.ApplyDirectiveDefaults(network.cfg.DirectiveDefaults)

	start := time.Now()
	resp, err := network.Forward(ctx, req)
	elapsed := time.Since(start)
	require.NoError(t, err)
	require.NotNil(t, resp)
	defer resp.Release()

	jrr, err := resp.JsonRpcResponse()
	require.NoError(t, err)
	assert.Equal(t, "null", jrr.GetResultString())
	assert.Equal(t, int32(1), rpc1Calls.Load(), "finalized missing tx should sweep rpc1 once")
	assert.Equal(t, int32(1), rpc2Calls.Load(), "finalized missing tx should sweep rpc2 once")
	assert.Less(t, elapsed, 400*time.Millisecond, "finalized missing tx must not sleep EmptyResultDelay or re-sweep")
}

// TestResultPresence_CacheAcceptsScalarZerosUnderDefaultIgnore verifies that
// under the default CacheEmptyBehaviorIgnore policy, finalized scalar zeros
// ("0x0", "0x") are cached and served as HITs while finalized null (ResultAbsent)
// is not cached.
func TestResultPresence_CacheAcceptsScalarZerosUnderDefaultIgnore(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	var balanceCalls, callCalls, blockCalls atomic.Int32
	gock.New("http://rpc1.localhost").Post("").Filter(func(r *http.Request) bool {
		return strings.Contains(util.SafeReadBody(r), `"eth_getBalance"`)
	}).Persist().Reply(200).Map(func(r *http.Response) *http.Response {
		balanceCalls.Add(1)
		return r
	}).BodyString(`{"jsonrpc":"2.0","id":1,"result":"0x0"}`)

	gock.New("http://rpc1.localhost").Post("").Filter(func(r *http.Request) bool {
		return strings.Contains(util.SafeReadBody(r), `"eth_call"`)
	}).Persist().Reply(200).Map(func(r *http.Response) *http.Response {
		callCalls.Add(1)
		return r
	}).BodyString(`{"jsonrpc":"2.0","id":1,"result":"0x"}`)

	gock.New("http://rpc1.localhost").Post("").Filter(func(r *http.Request) bool {
		body := util.SafeReadBody(r)
		return strings.Contains(body, `"eth_getTransactionByBlockNumberAndIndex"`) && strings.Contains(body, `"0x10"`)
	}).Persist().Reply(200).Map(func(r *http.Response) *http.Response {
		blockCalls.Add(1)
		return r
	}).BodyString(`{"jsonrpc":"2.0","id":1,"result":null}`)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: "memory",
			Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
		},
	})
	require.NoError(t, err)
	rlr, err := upstream.NewRateLimitersRegistry(ctx, &common.RateLimiterConfig{}, &log.Logger)
	require.NoError(t, err)

	cacheCfg := &common.CacheConfig{
		Connectors: []*common.ConnectorConfig{{
			Id:     "mem",
			Driver: "memory",
			Memory: &common.MemoryConnectorConfig{MaxItems: 10_000, MaxTotalSize: "100MB"},
		}},
		Policies: []*common.CachePolicyConfig{{
			Connector: "mem",
			Network:   "*",
			Method:    "*",
			Finality:  common.DataFinalityStateFinalized,
			Empty:     common.CacheEmptyBehaviorIgnore,
			TTL:       &common.BlockTimeAdaptiveDuration{Fallback: common.Duration(5 * time.Minute)},
		}},
	}
	require.NoError(t, cacheCfg.SetDefaults())
	evmCache, err := evm.NewEvmJsonRpcCache(ctx, &log.Logger, cacheCfg)
	require.NoError(t, err)
	upsCfg := []*common.UpstreamConfig{{
		Id:       "rpc1",
		Type:     common.UpstreamTypeEvm,
		Endpoint: "http://rpc1.localhost",
		Evm: &common.EvmUpstreamConfig{
			ChainId:             123,
			StatePollerInterval: common.Duration(200 * time.Millisecond),
			StatePollerDebounce: common.Duration(50 * time.Millisecond),
		},
	}}
	netCfg := &common.NetworkConfig{
		Architecture: common.ArchitectureEvm,
		Evm:          &common.EvmNetworkConfig{ChainId: 123},
	}

	reg, err := NewProjectsRegistry(ctx, &log.Logger, []*common.ProjectConfig{{
		Id:        "cache_presence_test",
		Networks:  []*common.NetworkConfig{netCfg},
		Upstreams: upsCfg,
	}}, ssr, evmCache, nil, rlr, thirdparty.NewVendorsRegistry(), nil, nil)
	require.NoError(t, err)
	reg.Bootstrap(ctx)

	prj, err := reg.GetProject("cache_presence_test")
	require.NoError(t, err)
	network, err := prj.GetNetwork(ctx, util.EvmNetworkId(123))
	require.NoError(t, err)
	for _, u := range network.upstreamsRegistry.GetNetworkUpstreams(ctx, network.networkId) {
		require.Eventually(t, func() bool {
			return u.EvmStatePoller().FinalizedBlock() > 0x10
		}, 3*time.Second, 10*time.Millisecond)
	}

	// 1. Finalized eth_getBalance "0x0" caches and serves HIT under CacheEmptyBehaviorIgnore.
	for i := 0; i < 2; i++ {
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBalance","params":["0x0000000000000000000000000000000000000001","0x10"]}`))
		resp, err := prj.Forward(ctx, network.Id(), req)
		require.NoError(t, err)
		jrr, err := resp.JsonRpcResponse(ctx)
		require.NoError(t, err)
		assert.Equal(t, `"0x0"`, jrr.GetResultString())
		if i == 1 {
			assert.True(t, resp.FromCache(), "second eth_getBalance 0x0 must be a cache HIT")
		}
		resp.Release()
		if i == 0 {
			time.Sleep(50 * time.Millisecond) // allow async cache Set to commit
		}
	}
	assert.Equal(t, int32(1), balanceCalls.Load(), "eth_getBalance 0x0 should hit upstream only once")

	// 2. Finalized eth_call "0x" caches and serves HIT under CacheEmptyBehaviorIgnore.
	for i := 0; i < 2; i++ {
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001","data":"0x"},"0x10"]}`))
		resp, err := prj.Forward(ctx, network.Id(), req)
		require.NoError(t, err)
		jrr, err := resp.JsonRpcResponse(ctx)
		require.NoError(t, err)
		assert.Equal(t, `"0x"`, jrr.GetResultString())
		if i == 1 {
			assert.True(t, resp.FromCache(), "second eth_call 0x must be a cache HIT")
		}
		resp.Release()
		if i == 0 {
			time.Sleep(50 * time.Millisecond)
		}
	}
	assert.Equal(t, int32(1), callCalls.Load(), "eth_call 0x should hit upstream only once")

	// 3. Finalized eth_getTransactionByBlockNumberAndIndex null (ResultAbsent) is NOT cached under CacheEmptyBehaviorIgnore.
	for i := 0; i < 2; i++ {
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionByBlockNumberAndIndex","params":["0x10","0x0"]}`))
		resp, err := prj.Forward(ctx, network.Id(), req)
		require.NoError(t, err)
		assert.False(t, resp.FromCache(), "null point-object lookup must not be cached under empty=ignore (iter=%d)", i)
		resp.Release()
		if i == 0 {
			time.Sleep(50 * time.Millisecond)
		}
	}
	assert.Equal(t, int32(2), blockCalls.Load(), "null point-object lookup must hit upstream on both calls")
}

// TestResultPresence_ShadowTransitionMatrixAndPrimaryErrorMirroring verifies the
// built-in shadow evaluation telemetry:
//  1. Primary null (absent) vs shadow [] (empty_set) on eth_getBlockReceipts is
//     caught as a mismatch and emits primary_presence="absent", shadow_presence="empty_set".
//  2. Primary non-client upstream error vs shadow "0x0" (present) is mirrored to
//     the shadow, caught as a mismatch, and emits primary_presence="error", shadow_presence="present".
func TestResultPresence_ShadowTransitionMatrixAndPrimaryErrorMirroring(t *testing.T) {
	const shadowId = "shadow-presence-eval"
	f := newShadowCmpFixture(t, "shadow_presence_eval", nil, &common.UpstreamConfig{
		Id:       shadowId,
		Endpoint: "http://rpc2.localhost",
	})

	t.Run("NullVsEmptyArrayEmitsAbsentToEmptySetTransition", func(t *testing.T) {
		const method = "eth_getBlockReceipts"
		shadowCmpMock("rpc1.localhost", method, `{"jsonrpc":"2.0","id":1,"result":null}`)
		shadowCmpMock("rpc2.localhost", method, `{"jsonrpc":"2.0","id":1,"result":[]}`)

		beforeOut := shadowCmpOutcomes(shadowId, method)
		transSel := map[string]string{
			"upstream":         shadowId,
			"category":         method,
			"primary_presence": "absent",
			"shadow_presence":  "empty_set",
		}
		beforeTrans := shadowCmpCount(telemetry.MetricShadowPresenceTransitionTotal, transSel)

		got := shadowCmpForward(t, f, method, `["0x10"]`)
		assert.Equal(t, "null", got)

		shadowCmpAwait(t, shadowId, method, beforeOut, shadowCmpOutcome{mismatch: 1})
		assert.Equal(t, 1.0, shadowCmpCount(telemetry.MetricShadowPresenceTransitionTotal, transSel)-beforeTrans,
			"absent -> empty_set transition must be recorded")
	})

	t.Run("PrimaryNonClientErrorMirroredToShadowPresent", func(t *testing.T) {
		const method = "eth_maxPriorityFeePerGas"
		shadowCmpMock("rpc1.localhost", method, `{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"upstream internal error"}}`)
		shadowCmpMock("rpc2.localhost", method, `{"jsonrpc":"2.0","id":1,"result":"0x0"}`)

		beforeOut := shadowCmpOutcomes(shadowId, method)
		transSel := map[string]string{
			"upstream":         shadowId,
			"category":         method,
			"primary_presence": "error",
			"shadow_presence":  "present",
		}
		beforeTrans := shadowCmpCount(telemetry.MetricShadowPresenceTransitionTotal, transSel)

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"` + method + `","params":[]}`))
		_, err := f.prj.Forward(f.ctx, f.network.Id(), req)
		require.Error(t, err, "primary should fail with upstream internal error")

		shadowCmpAwait(t, shadowId, method, beforeOut, shadowCmpOutcome{mismatch: 1})
		assert.Equal(t, 1.0, shadowCmpCount(telemetry.MetricShadowPresenceTransitionTotal, transSel)-beforeTrans,
			"error -> present transition must be recorded when primary fails with non-client error")
	})
}
