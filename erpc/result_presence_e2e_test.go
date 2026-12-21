package erpc

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/architecture/evm"
	"github.com/erpc/erpc/architecture/svm"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/health"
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

// TestResultPresence_TraceBlockNotProvenEmptyByHeader verifies that a pinned
// zero-tx, zero-gas header accepts [] for eth_getBlockReceipts and
// debug_traceBlockByNumber, but does NOT accept [] for trace_block (which can
// still emit miner/ommer reward traces on proof-of-work blocks).
func TestResultPresence_TraceBlockNotProvenEmptyByHeader(t *testing.T) {
	ctx := context.Background()
	common.RegisterVerifiedEmptyBlockFn(func(*common.NormalizedRequest) bool { return true })
	t.Cleanup(func() { common.RegisterVerifiedEmptyBlockFn(evm.HasVerifiedEmptyBlock) })

	exec := &networkExecutor{}

	for _, tc := range []struct {
		method string
		accept bool
	}{
		{"eth_getBlockReceipts", true},
		{"debug_traceBlockByNumber", true},
		{"trace_block", false},
	} {
		t.Run(tc.method, func(t *testing.T) {
			req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"` + tc.method + `","params":["0x10"]}`))
			resp := common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(
				common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`[]`), nil))
			assert.Equal(t, tc.accept, exec.acceptsResult(ctx, tc.method, resp))
		})
	}
}

// TestResultPresence_LogsProbeSkipsNullToFindLogs verifies that when the logs
// gate probes holders after an initial [] response, a holder returning JSON
// null (ResultAbsent) is NOT treated as agreement with []; the gate keeps
// probing and returns non-empty logs from the next eligible holder.
func TestResultPresence_LogsProbeSkipsNullToFindLogs(t *testing.T) {
	ctx := context.Background()
	lg := log.Logger
	const block = int64(500)

	u1 := common.NewFakeUpstream("u1", common.WithEvmStatePoller(common.NewFakeEvmStatePoller(block, block-10)))
	u2 := common.NewFakeUpstream("u2", common.WithEvmStatePoller(common.NewFakeEvmStatePoller(block, block-10)))
	u3 := common.NewFakeUpstream("u3", common.WithEvmStatePoller(common.NewFakeEvmStatePoller(block, block-10)))

	nw := &Network{
		networkId:      "evm:123",
		projectId:      "test-logs-probe",
		logger:         &lg,
		cfg:            &common.NetworkConfig{Architecture: common.ArchitectureEvm, Evm: &common.EvmNetworkConfig{ChainId: 123}},
		metricsTracker: health.NewTracker(&lg, "test-logs-probe", time.Minute),
	}

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x1f4","toBlock":"0x1f4"}]}`))
	req.SetUpstreams([]common.Upstream{u1, u2, u3})

	var probed []string
	got, err := nw.logsProbe(ctx, req, u1, block, func(_ context.Context, v common.Upstream) (*common.NormalizedResponse, error) {
		probed = append(probed, v.Id())
		switch v.Id() {
		case "u2":
			return common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(
				common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`null`), nil)), nil
		case "u3":
			return common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(
				common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`[{"address":"0x01"}]`), nil)), nil
		default:
			t.Fatalf("unexpected probe upstream %s", v.Id())
			return nil, nil
		}
	})
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, []string{"u2", "u3"}, probed, "null from u2 must continue probing to u3")
	assert.Equal(t, common.ResultPresent, got.ResultPresence(ctx))
}

// TestResultPresence_ShadowSkipsRateLimitDenial verifies that a request denied
// by a network-level rate-limit budget dispatches ZERO shadow calls.
func TestResultPresence_ShadowSkipsRateLimitDenial(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: "memory",
			Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
		},
	})
	require.NoError(t, err)

	rlCfg := &common.RateLimiterConfig{
		Budgets: []*common.RateLimitBudgetConfig{
			{
				Id: "tight-net-budget",
				Rules: []*common.RateLimitRuleConfig{
					{
						Method:   "eth_gasPrice",
						MaxCount: 1,
						Period:   common.RateLimitPeriodMinute,
					},
				},
			},
		},
	}
	require.NoError(t, rlCfg.SetDefaults())
	rlr, err := upstream.NewRateLimitersRegistry(ctx, rlCfg, &log.Logger)
	require.NoError(t, err)

	var shadowHits atomic.Int32
	gock.New("http://rpc1.localhost").
		Post("/").
		Persist().
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "eth_gasPrice") }).
		Reply(200).
		JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": "0x1"})
	gock.New("http://rpc2.localhost").
		Post("/").
		Persist().
		Filter(func(r *http.Request) bool {
			if strings.Contains(util.SafeReadBody(r), "eth_gasPrice") {
				shadowHits.Add(1)
				return true
			}
			return false
		}).
		Reply(200).
		JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": "0x1"})

	reg, err := NewProjectsRegistry(ctx, &log.Logger, []*common.ProjectConfig{{
		Id: "shadow_rl_guard",
		Networks: []*common.NetworkConfig{{
			Architecture:    common.ArchitectureEvm,
			Evm:             &common.EvmNetworkConfig{ChainId: 123},
			RateLimitBudget: "tight-net-budget",
		}},
		Upstreams: []*common.UpstreamConfig{
			{
				Id:       "rpc1",
				Type:     common.UpstreamTypeEvm,
				Endpoint: "http://rpc1.localhost",
				Evm:      &common.EvmUpstreamConfig{ChainId: 123},
			},
			{
				Id:       "shadow1",
				Type:     common.UpstreamTypeEvm,
				Endpoint: "http://rpc2.localhost",
				Evm:      &common.EvmUpstreamConfig{ChainId: 123},
				Shadow:   &common.ShadowUpstreamConfig{Enabled: true},
			},
		},
	}}, ssr, nil, nil, rlr, thirdparty.NewVendorsRegistry(), nil, nil)
	require.NoError(t, err)
	reg.Bootstrap(ctx)

	prj, err := reg.GetProject("shadow_rl_guard")
	require.NoError(t, err)

	// 1st request acquires the network permit and triggers 1 shadow call.
	req1 := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_gasPrice","params":[]}`))
	resp1, err := prj.Forward(ctx, util.EvmNetworkId(123), req1)
	require.NoError(t, err)
	resp1.Release()
	require.Eventually(t, func() bool { return shadowHits.Load() == 1 }, 2*time.Second, 10*time.Millisecond)

	// 2nd request is denied by the network rate limiter -> MUST trigger 0 shadow calls.
	req2 := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":2,"method":"eth_gasPrice","params":[]}`))
	_, err = prj.Forward(ctx, util.EvmNetworkId(123), req2)
	require.Error(t, err)
	require.True(t, common.HasErrorCode(err, common.ErrCodeNetworkRateLimitRuleExceeded), "expected network rate limit error, got: %v", err)

	time.Sleep(150 * time.Millisecond)
	assert.Equal(t, int32(1), shadowHits.Load(), "rate-limit denied request must not dispatch shadow calls")
}

// fakeSvmRootedNetwork stubs common.SvmNetwork with a configurable majority
// rooted slot so networkExecutor retry/delay decisions can be tested directly.
type fakeSvmRootedNetwork struct {
	common.Network
	rootedSlot int64
}

var _ common.SvmNetwork = (*fakeSvmRootedNetwork)(nil)

func (f *fakeSvmRootedNetwork) Id() string        { return "svm:mainnet-beta" }
func (f *fakeSvmRootedNetwork) Label() string     { return "svm:mainnet-beta" }
func (f *fakeSvmRootedNetwork) ProjectId() string { return "test-prj" }
func (f *fakeSvmRootedNetwork) Architecture() common.NetworkArchitecture {
	return common.ArchitectureSvm
}
func (f *fakeSvmRootedNetwork) Config() *common.NetworkConfig {
	return &common.NetworkConfig{Architecture: common.ArchitectureSvm}
}
func (f *fakeSvmRootedNetwork) GetFinality(ctx context.Context, req *common.NormalizedRequest, resp *common.NormalizedResponse) common.DataFinalityState {
	return svm.GetFinality(ctx, f, req, resp)
}
func (f *fakeSvmRootedNetwork) SvmHighestFinalizedSlot(context.Context) int64    { return f.rootedSlot }
func (f *fakeSvmRootedNetwork) SvmRefreshFinalized(context.Context, int64)       {}
func (f *fakeSvmRootedNetwork) SvmHighestFinalizedSlotMax(context.Context) int64 { return f.rootedSlot }
func (f *fakeSvmRootedNetwork) SvmHighestLatestSlot(context.Context) int64       { return f.rootedSlot + 32 }
func (f *fakeSvmRootedNetwork) SvmHighestLatestSlotMax(context.Context) int64 {
	return f.rootedSlot + 32
}
func (f *fakeSvmRootedNetwork) SvmHighestIndexedSlot(context.Context) int64           { return f.rootedSlot + 32 }
func (f *fakeSvmRootedNetwork) SvmFinalizedIndexingLag(context.Context) (int64, bool) { return 0, true }
func (f *fakeSvmRootedNetwork) SvmEnforceBlockAvailability() bool                     { return true }

// TestResultPresence_SvmFinalizedCommitmentUnrootedStillRetries verifies that
// Solana getBlock(slot, {commitment: "finalized"}) keeps retrying transient
// -32004 with block-time catch-up delay when slot > majority FinalizedSlot,
// and short-circuits once slot <= majority FinalizedSlot.
func TestResultPresence_SvmFinalizedCommitmentUnrootedStillRetries(t *testing.T) {
	ctx := context.Background()
	net := &fakeSvmRootedNetwork{rootedSlot: 1000}
	exec := &networkExecutor{
		cfg: &common.FailsafeConfig{
			Retry: &common.RetryPolicyConfig{
				MaxAttempts:            3,
				EmptyResultMaxAttempts: 2,
				EmptyResultDelay:       common.Duration(400 * time.Millisecond),
			},
		},
		dynamicBlockUnavailableDelay: func() time.Duration { return 400 * time.Millisecond },
	}

	var errMap sync.Map
	errMap.Store(
		common.NewFakeUpstream("sol-1"),
		common.NewErrEndpointMissingData(
			common.NewErrJsonRpcExceptionInternal(-32004, common.JsonRpcErrorNumber(-32004), "Block not available for slot", nil, nil),
			nil,
		),
	)

	// Unrooted slot 1005 (> rooted 1000) with commitment=finalized -> MUST keep retrying with catch-up delay.
	unrootedReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"getBlock","params":[1005,{"commitment":"finalized"}]}`))
	unrootedReq.SetNetwork(net)
	transientUnrooted := common.NewErrUpstreamsExhausted(
		unrootedReq, &errMap, "prj", "svm:mainnet", "getBlock", 10*time.Millisecond, 1, 0, 0, 0,
	)
	require.Equal(t, common.DataFinalityStateFinalized, unrootedReq.Finality(ctx), "svm.GetFinality marks finalized-commitment getBlock as finalized for caching")
	assert.Equal(t, "missing_data", exec.shouldRetryWithReason(ctx, unrootedReq, nil, transientUnrooted, 0),
		"unrooted Solana slot at finalized commitment must retry transient -32004")
	assert.Equal(t, 400*time.Millisecond, exec.computeDelay(ctx, unrootedReq, nil, transientUnrooted, 0),
		"unrooted Solana slot must keep block-time catch-up delay")

	// Already-rooted slot 900 (<= rooted 1000) with commitment=finalized -> skips delayed re-sweep.
	rootedReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":2,"method":"getBlock","params":[900,{"commitment":"finalized"}]}`))
	rootedReq.SetNetwork(net)
	transientRooted := common.NewErrUpstreamsExhausted(
		rootedReq, &errMap, "prj", "svm:mainnet", "getBlock", 10*time.Millisecond, 1, 0, 0, 0,
	)
	assert.Equal(t, "", exec.shouldRetryWithReason(ctx, rootedReq, nil, transientRooted, 0),
		"proven-rooted Solana slot must not sleep-retry after sweeping all upstreams")

	// getBlockTime is statically finalized for caching once available, but an
	// unrooted near-tip slot (> rooted 1000) must still catch up on retry.
	unrootedTimeReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":3,"method":"getBlockTime","params":[1005]}`))
	unrootedTimeReq.SetNetwork(net)
	transientUnrootedTime := common.NewErrUpstreamsExhausted(
		unrootedTimeReq, &errMap, "prj", "svm:mainnet", "getBlockTime", 10*time.Millisecond, 1, 0, 0, 0,
	)
	require.Equal(t, common.DataFinalityStateFinalized, unrootedTimeReq.Finality(ctx))
	assert.Equal(t, "missing_data", exec.shouldRetryWithReason(ctx, unrootedTimeReq, nil, transientUnrootedTime, 0),
		"unrooted Solana getBlockTime slot must still retry transient missing data")
	assert.Equal(t, 400*time.Millisecond, exec.computeDelay(ctx, unrootedTimeReq, nil, transientUnrootedTime, 0),
		"unrooted Solana getBlockTime slot must keep block-time catch-up delay")

	rootedTimeReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":4,"method":"getBlockTime","params":[900]}`))
	rootedTimeReq.SetNetwork(net)
	transientRootedTime := common.NewErrUpstreamsExhausted(
		rootedTimeReq, &errMap, "prj", "svm:mainnet", "getBlockTime", 10*time.Millisecond, 1, 0, 0, 0,
	)
	assert.Equal(t, "", exec.shouldRetryWithReason(ctx, rootedTimeReq, nil, transientRootedTime, 0),
		"proven-rooted Solana getBlockTime slot must not sleep-retry after sweeping all upstreams")

	// Even on an already-rooted slot (900 <= 1000), Agave's explicit
	// indexing-in-progress verdict (-32014 BlockStatusNotAvailableYet) MUST keep
	// retrying with catch-up delay until history finishes flushing.
	var indexingErrMap sync.Map
	indexingErrMap.Store(
		common.NewFakeUpstream("sol-1"),
		common.NewErrEndpointMissingData(
			common.NewErrJsonRpcExceptionInternal(-32014, common.JsonRpcErrorMissingData, "Block status not available yet", nil, nil),
			nil,
		),
	)
	indexingRooted := common.NewErrUpstreamsExhausted(
		rootedReq, &indexingErrMap, "prj", "svm:mainnet", "getBlock", 10*time.Millisecond, 1, 0, 0, 0,
	)
	assert.Equal(t, "missing_data", exec.shouldRetryWithReason(ctx, rootedReq, nil, indexingRooted, 0),
		"rooted Solana slot returning -32014 BlockStatusNotAvailableYet must keep retrying")
	assert.Equal(t, 400*time.Millisecond, exec.computeDelay(ctx, rootedReq, nil, indexingRooted, 0),
		"rooted Solana slot returning -32014 BlockStatusNotAvailableYet must keep catch-up delay")
}

// TestResultPresence_HeldRangeNullSweepsToLogs verifies that on an above-Firm
// range query where the first holder has head evidence through toBlock and
// returns JSON null (ResultAbsent), rangeHeld does NOT accept the null: the
// sweep continues to the next holder and returns its actual logs.
func TestResultPresence_HeldRangeNullSweepsToLogs(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	const (
		firmBlock   = int64(0x11118000)
		targetBlock = int64(0x11118880) // Firm < targetBlock < Latest so refusal.AboveFirm() && rangeHeld(rpc1) == true
		latestBlock = int64(0x11118888) // matches SetupMocksForEvmStatePoller latest
	)

	var rpc1Calls, rpc2Calls atomic.Int32
	gock.New("http://rpc1.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "eth_getLogs") }).
		Reply(200).
		Map(func(r *http.Response) *http.Response {
			rpc1Calls.Add(1)
			return r
		}).
		JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": nil})

	gock.New("http://rpc2.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "eth_getLogs") }).
		Reply(200).
		Map(func(r *http.Response) *http.Response {
			rpc2Calls.Add(1)
			return r
		}).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      1,
			"result": []map[string]interface{}{
				{"address": "0x0000000000000000000000000000000000000001", "blockNumber": "0x11118880", "data": "0x01"},
			},
		})

	ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: "memory",
			Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
		},
	})
	require.NoError(t, err)
	rlr, err := upstream.NewRateLimitersRegistry(ctx, &common.RateLimiterConfig{}, &log.Logger)
	require.NoError(t, err)

	reg, err := NewProjectsRegistry(ctx, &log.Logger, []*common.ProjectConfig{{
		Id: "held_range_null",
		Networks: []*common.NetworkConfig{{
			Architecture: common.ArchitectureEvm,
			Evm:          &common.EvmNetworkConfig{ChainId: 123},
		}},
		Upstreams: []*common.UpstreamConfig{
			{
				Id:       "rpc1",
				Type:     common.UpstreamTypeEvm,
				Endpoint: "http://rpc1.localhost",
				Evm: &common.EvmUpstreamConfig{
					ChainId:             123,
					StatePollerInterval: common.Duration(200 * time.Millisecond),
					StatePollerDebounce: common.Duration(50 * time.Millisecond),
				},
			},
			{
				Id:       "rpc2",
				Type:     common.UpstreamTypeEvm,
				Endpoint: "http://rpc2.localhost",
				Evm: &common.EvmUpstreamConfig{
					ChainId:             123,
					StatePollerInterval: common.Duration(200 * time.Millisecond),
					StatePollerDebounce: common.Duration(50 * time.Millisecond),
				},
			},
		},
	}}, ssr, nil, nil, rlr, thirdparty.NewVendorsRegistry(), nil, nil)
	require.NoError(t, err)
	reg.Bootstrap(ctx)

	prj, err := reg.GetProject("held_range_null")
	require.NoError(t, err)
	nw, err := prj.GetNetwork(ctx, util.EvmNetworkId(123))
	require.NoError(t, err)
	nw.PinUpstreamOrderForTest("rpc1", "rpc2")

	// Wait until both upstreams' state pollers have observed latestBlock so both
	// are holders of targetBlock, then set Firm below targetBlock so the range
	// query enters the above-Firm refusal path with rangeHeld == true for rpc1.
	for _, u := range nw.upstreamsRegistry.GetNetworkUpstreams(ctx, nw.networkId) {
		require.Eventually(t, func() bool {
			return u.EvmStatePoller().LatestBlock() >= latestBlock
		}, 3*time.Second, 10*time.Millisecond)
	}
	nw.servedTipAll.head.Store(&common.EvmHead{Latest: latestBlock, Firm: firmBlock, Finalized: firmBlock})

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x11118880","toBlock":"0x11118880"}]}`))
	_ = targetBlock
	resp, err := nw.Forward(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, resp)
	defer resp.Release()

	assert.Equal(t, common.ResultPresent, resp.ResultPresence(ctx), "held range null from first holder must sweep to second holder with logs")
	jrr, jerr := resp.JsonRpcResponse(ctx)
	require.NoError(t, jerr)
	assert.Contains(t, string(jrr.GetResultBytes()), "0x0000000000000000000000000000000000000001")
	assert.Equal(t, int32(1), rpc1Calls.Load(), "first holder must be tried first and return null")
	assert.Equal(t, int32(1), rpc2Calls.Load(), "second holder must be queried after first holder returned null")
}

// TestResultPresence_ShadowSkipsAllSkippedPrimaryPool verifies that when every
// primary upstream is skipped pre-dispatch (e.g. blockAvailability bounds or
// local upstream rate limits — zero SendRequest transport attempts), primary
// errors do NOT dispatch billable shadow calls.
func TestResultPresence_ShadowSkipsAllSkippedPrimaryPool(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: "memory",
			Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
		},
	})
	require.NoError(t, err)
	rlr, err := upstream.NewRateLimitersRegistry(ctx, &common.RateLimiterConfig{}, &log.Logger)
	require.NoError(t, err)

	var primaryHits, shadowHits atomic.Int32
	gock.New("http://rpc1.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			if strings.Contains(util.SafeReadBody(r), "eth_getBlockByNumber") && strings.Contains(util.SafeReadBody(r), `"0x10"`) {
				primaryHits.Add(1)
				return true
			}
			return false
		}).
		Reply(200).
		JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": nil})
	gock.New("http://rpc2.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			if strings.Contains(util.SafeReadBody(r), "eth_getBlockByNumber") && strings.Contains(util.SafeReadBody(r), `"0x10"`) {
				shadowHits.Add(1)
				return true
			}
			return false
		}).
		Reply(200).
		JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": map[string]interface{}{"number": "0x10"}})

	lowerBound := int64(1000)
	reg, err := NewProjectsRegistry(ctx, &log.Logger, []*common.ProjectConfig{{
		Id: "shadow_all_skipped",
		Networks: []*common.NetworkConfig{{
			Architecture: common.ArchitectureEvm,
			Evm:          &common.EvmNetworkConfig{ChainId: 123},
		}},
		Upstreams: []*common.UpstreamConfig{
			{
				Id:       "rpc1",
				Type:     common.UpstreamTypeEvm,
				Endpoint: "http://rpc1.localhost",
				Evm: &common.EvmUpstreamConfig{
					ChainId: 123,
					BlockAvailability: &common.EvmBlockAvailabilityConfig{
						Lower: &common.EvmAvailabilityBoundConfig{ExactBlock: &lowerBound},
					},
				},
			},
			{
				Id:       "shadow1",
				Type:     common.UpstreamTypeEvm,
				Endpoint: "http://rpc2.localhost",
				Evm:      &common.EvmUpstreamConfig{ChainId: 123},
				Shadow:   &common.ShadowUpstreamConfig{Enabled: true},
			},
		},
	}}, ssr, nil, nil, rlr, thirdparty.NewVendorsRegistry(), nil, nil)
	require.NoError(t, err)
	reg.Bootstrap(ctx)

	prj, err := reg.GetProject("shadow_all_skipped")
	require.NoError(t, err)

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["0x10",false]}`))
	_, err = prj.Forward(ctx, util.EvmNetworkId(123), req)
	require.Error(t, err)
	assert.Equal(t, int32(0), primaryHits.Load(), "primary upstream must be skipped pre-dispatch by lower blockAvailability bound")

	time.Sleep(150 * time.Millisecond)
	assert.Equal(t, int32(0), shadowHits.Load(), "all-skipped primary pool must dispatch zero shadow calls")

	// Also verify directly that pre-dispatch skipped / breaker-open attempts in
	// ExecState never admit error mirroring, while a real transport failure does.
	skippedReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":2,"method":"eth_gasPrice","params":[]}`))
	skippedReq.ExecState().RecordUpstreamAttempt(common.UpstreamAttempt{UpstreamId: "rpc1", Outcome: common.UpstreamOutcomeSkipped})
	skippedReq.ExecState().RecordUpstreamAttempt(common.UpstreamAttempt{UpstreamId: "rpc2", Outcome: common.UpstreamOutcomeBreakerOpen})
	assert.False(t, shouldMirrorPrimaryError(skippedReq, common.NewErrEndpointServerSideException(nil, nil, 500)),
		"skipped and breaker-open attempts alone must not admit error mirroring")
	skippedReq.ExecState().RecordUpstreamAttempt(common.UpstreamAttempt{UpstreamId: "rpc3", Outcome: common.UpstreamOutcomeServerError})
	assert.True(t, shouldMirrorPrimaryError(skippedReq, common.NewErrEndpointServerSideException(nil, nil, 500)),
		"a real transport attempt failure must admit error mirroring")
}

// TestResultPresence_ShadowBothNullRangeQueryIdentical verifies that when both
// primary and shadow return JSON null for a range query (eth_getLogs), shadow
// applies the same client-boundary null->[] compatibility rewrite so both sides
// compare as identical empty_set -> empty_set with zero mismatch.
func TestResultPresence_ShadowBothNullRangeQueryIdentical(t *testing.T) {
	const shadowId = "shadow-both-null-logs"
	f := newShadowCmpFixture(t, "shadow_both_null_logs", nil, &common.UpstreamConfig{
		Id:       shadowId,
		Endpoint: "http://rpc2.localhost",
	})

	const method = "eth_getLogs"
	shadowCmpMock("rpc1.localhost", method, `{"jsonrpc":"2.0","id":1,"result":null}`)
	shadowCmpMock("rpc2.localhost", method, `{"jsonrpc":"2.0","id":1,"result":null}`)

	beforeOut := shadowCmpOutcomes(shadowId, method)
	transSame := map[string]string{
		"upstream":         shadowId,
		"category":         method,
		"primary_presence": "empty_set",
		"shadow_presence":  "empty_set",
	}
	transDrift := map[string]string{
		"upstream":         shadowId,
		"category":         method,
		"primary_presence": "empty_set",
		"shadow_presence":  "absent",
	}
	beforeSame := shadowCmpCount(telemetry.MetricShadowPresenceTransitionTotal, transSame)
	beforeDrift := shadowCmpCount(telemetry.MetricShadowPresenceTransitionTotal, transDrift)

	got := shadowCmpForward(t, f, method, `[{"fromBlock":"0x10","toBlock":"0x10"}]`)
	assert.Equal(t, "[]", got, "primary eth_getLogs null must be rewritten to [] at the client boundary")

	shadowCmpAwait(t, shadowId, method, beforeOut, shadowCmpOutcome{identical: 1})
	assert.Equal(t, 1.0, shadowCmpCount(telemetry.MetricShadowPresenceTransitionTotal, transSame)-beforeSame,
		"both-null eth_getLogs must record empty_set -> empty_set")
	assert.Equal(t, 0.0, shadowCmpCount(telemetry.MetricShadowPresenceTransitionTotal, transDrift)-beforeDrift,
		"both-null eth_getLogs must not record a spurious empty_set -> absent transition")
}

// TestResultPresence_DebugGetRawReceiptsEmptyArraySweepsToArchive verifies that
// debug_getRawReceipts: [] classifies as ResultEmptySet (unproven block
// collection), so an empty first upstream sweeps to a second archive upstream
// returning actual raw receipts.
func TestResultPresence_DebugGetRawReceiptsEmptyArraySweepsToArchive(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	var rpc1Calls, rpc2Calls atomic.Int32
	gock.New("http://rpc1.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "debug_getRawReceipts") }).
		Reply(200).
		Map(func(r *http.Response) *http.Response { rpc1Calls.Add(1); return r }).
		JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": []interface{}{}})
	gock.New("http://rpc2.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "debug_getRawReceipts") }).
		Reply(200).
		Map(func(r *http.Response) *http.Response { rpc2Calls.Add(1); return r }).
		JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": []string{"0x02f870"}})

	ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: "memory",
			Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
		},
	})
	require.NoError(t, err)
	rlr, err := upstream.NewRateLimitersRegistry(ctx, &common.RateLimiterConfig{}, &log.Logger)
	require.NoError(t, err)

	reg, err := NewProjectsRegistry(ctx, &log.Logger, []*common.ProjectConfig{{
		Id: "raw_receipts_sweep",
		Networks: []*common.NetworkConfig{{
			Architecture: common.ArchitectureEvm,
			Evm:          &common.EvmNetworkConfig{ChainId: 123},
		}},
		Upstreams: []*common.UpstreamConfig{
			{Id: "rpc1", Type: common.UpstreamTypeEvm, Endpoint: "http://rpc1.localhost", Evm: &common.EvmUpstreamConfig{ChainId: 123}},
			{Id: "rpc2", Type: common.UpstreamTypeEvm, Endpoint: "http://rpc2.localhost", Evm: &common.EvmUpstreamConfig{ChainId: 123}},
		},
	}}, ssr, nil, nil, rlr, thirdparty.NewVendorsRegistry(), nil, nil)
	require.NoError(t, err)
	reg.Bootstrap(ctx)

	prj, err := reg.GetProject("raw_receipts_sweep")
	require.NoError(t, err)
	nw, err := prj.GetNetwork(ctx, util.EvmNetworkId(123))
	require.NoError(t, err)
	nw.PinUpstreamOrderForTest("rpc1", "rpc2")

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"debug_getRawReceipts","params":["0x10"]}`))
	resp, err := nw.Forward(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, resp)
	defer resp.Release()

	assert.Equal(t, int32(1), rpc1Calls.Load(), "rpc1 must be tried first and return []")
	assert.Equal(t, int32(1), rpc2Calls.Load(), "rpc2 must be queried after rpc1 returned unproven []")
	assert.Equal(t, common.ResultPresent, resp.ResultPresence(ctx))
	jrr, jerr := resp.JsonRpcResponse(ctx)
	require.NoError(t, jerr)
	assert.Contains(t, string(jrr.GetResultBytes()), "0x02f870")
}

// TestResultPresence_RetryRetentionKeepsRankedFallbackAlive verifies that when
// retry round 1 produces [] (ResultEmptySet) and round 2 produces null
// (ResultAbsent), runRetry keeps the higher-ranked [] response alive and
// un-released (matching LastValidResponse) even if the request times out during
// the retry delay.
func TestResultPresence_RetryRetentionKeepsRankedFallbackAlive(t *testing.T) {
	exec := &networkExecutor{
		cfg: &common.FailsafeConfig{
			Retry: &common.RetryPolicyConfig{
				MaxAttempts:            3,
				EmptyResultMaxAttempts: 3,
				EmptyResultDelay:       common.Duration(120 * time.Millisecond),
			},
		},
	}

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockReceipts","params":["0x10"]}`))
	req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Millisecond)
	defer cancel()

	var attempt atomic.Int32
	resp, err := exec.runRetry(ctx, req, func(rctx context.Context, _ int) (*common.NormalizedResponse, error) {
		n := attempt.Add(1)
		if n == 1 {
			r1 := common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(
				common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`[]`), nil))
			req.SetLastValidResponse(rctx, r1)
			return r1, nil
		}
		r2 := common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(
			common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`null`), nil))
		req.SetLastValidResponse(rctx, r2)
		return r2, nil
	}, &common.SlotPace{}, nil)

	require.Error(t, err, "context deadline should expire during round 2 delay")
	require.NotNil(t, resp, "runRetry must return the retained ranked fallback")
	assert.False(t, resp.IsObjectNull(context.Background()), "retained [] fallback must NOT have been released by round 2 null")
	assert.Same(t, resp, req.LastValidResponse(), "runRetry and LastValidResponse must agree on the ranked fallback")
	assert.Equal(t, common.ResultEmptySet, resp.ResultPresence(context.Background()))
	resp.Release()
}

// TestResultPresence_ShadowSkipsSingleDispatchWriteTimeout verifies that a
// single-dispatch Solana write method (requestAirdrop) is never replayed to
// shadow upstreams even when the primary request times out after dispatch.
func TestResultPresence_ShadowSkipsSingleDispatchWriteTimeout(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForSvmStatePoller("sol1.localhost", 1000, 990)
	util.SetupMocksForSvmStatePoller("sol2.localhost", 1000, 990)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	var primaryHits, shadowHits atomic.Int32
	gock.New("http://sol1.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			if r.URL.Host == "sol1.localhost" && strings.Contains(util.SafeReadBody(r), "requestAirdrop") {
				primaryHits.Add(1)
				return true
			}
			return false
		}).
		Reply(200).
		Delay(300 * time.Millisecond).
		JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": "sig1"})

	gock.New("http://sol2.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			if r.URL.Host == "sol2.localhost" && strings.Contains(util.SafeReadBody(r), "requestAirdrop") {
				shadowHits.Add(1)
				return true
			}
			return false
		}).
		Reply(200).
		JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": "sig2"})

	ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: "memory",
			Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
		},
	})
	require.NoError(t, err)
	rlr, err := upstream.NewRateLimitersRegistry(ctx, &common.RateLimiterConfig{}, &log.Logger)
	require.NoError(t, err)

	reg, err := NewProjectsRegistry(ctx, &log.Logger, []*common.ProjectConfig{{
		Id: "shadow_svm_write_guard",
		Networks: []*common.NetworkConfig{{
			Architecture: common.ArchitectureSvm,
			Svm:          &common.SvmNetworkConfig{Cluster: "mainnet-beta"},
			Failsafe: []*common.FailsafeConfig{{
				MatchMethod: "*",
				Timeout:     &common.TimeoutPolicyConfig{Duration: common.NewStaticDuration(80 * time.Millisecond)},
			}},
		}},
		Upstreams: []*common.UpstreamConfig{
			{Id: "sol1", Type: common.UpstreamTypeSvm, Endpoint: "http://sol1.localhost", Svm: &common.SvmUpstreamConfig{Cluster: "mainnet-beta"}},
			{Id: "sol-shadow", Type: common.UpstreamTypeSvm, Endpoint: "http://sol2.localhost", Svm: &common.SvmUpstreamConfig{Cluster: "mainnet-beta"}, Shadow: &common.ShadowUpstreamConfig{Enabled: true}},
		},
	}}, ssr, nil, nil, rlr, thirdparty.NewVendorsRegistry(), nil, nil)
	require.NoError(t, err)
	reg.Bootstrap(ctx)

	prj, err := reg.GetProject("shadow_svm_write_guard")
	require.NoError(t, err)

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"requestAirdrop","params":["11111111111111111111111111111111",1000]}`))
	_, err = prj.Forward(ctx, "svm:mainnet-beta", req)
	require.Error(t, err)
	assert.GreaterOrEqual(t, primaryHits.Load(), int32(1), "primary must have dispatched requestAirdrop before timing out")

	time.Sleep(150 * time.Millisecond)
	assert.Equal(t, int32(0), shadowHits.Load(), "single-dispatch write requestAirdrop must NEVER be mirrored to shadow")
}

// TestResultPresence_AboveFirmBlockCollectionEmptySweepsToData verifies that
// on a block above Firm, an unproven block-collection empty array ("[]") for
// trace_block (never empty-block provable) or eth_getBlockReceipts (without a
// verified empty header) is NOT short-circuited by the refusal rule: the
// network sweeps to the next holder and returns its actual traces/receipts.
func TestResultPresence_AboveFirmBlockCollectionEmptySweepsToData(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	const (
		firmBlock   = int64(0x11118000)
		latestBlock = int64(0x11118888)
	)

	var traceRpc1, traceRpc2, recRpc1, recRpc2 atomic.Int32
	gock.New("http://rpc1.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "trace_block") }).
		Reply(200).
		Map(func(r *http.Response) *http.Response { traceRpc1.Add(1); return r }).
		JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": []interface{}{}})
	gock.New("http://rpc2.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "trace_block") }).
		Reply(200).
		Map(func(r *http.Response) *http.Response { traceRpc2.Add(1); return r }).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      1,
			"result":  []map[string]interface{}{{"type": "reward", "blockNumber": 0x11118880}},
		})

	gock.New("http://rpc1.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "eth_getBlockReceipts") }).
		Reply(200).
		Map(func(r *http.Response) *http.Response { recRpc1.Add(1); return r }).
		JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 2, "result": []interface{}{}})
	gock.New("http://rpc2.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "eth_getBlockReceipts") }).
		Reply(200).
		Map(func(r *http.Response) *http.Response { recRpc2.Add(1); return r }).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      2,
			"result":  []map[string]interface{}{{"transactionHash": "0xaaa"}},
		})

	ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: "memory",
			Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
		},
	})
	require.NoError(t, err)
	rlr, err := upstream.NewRateLimitersRegistry(ctx, &common.RateLimiterConfig{}, &log.Logger)
	require.NoError(t, err)

	reg, err := NewProjectsRegistry(ctx, &log.Logger, []*common.ProjectConfig{{
		Id: "above_firm_block_collection",
		Networks: []*common.NetworkConfig{{
			Architecture: common.ArchitectureEvm,
			Evm:          &common.EvmNetworkConfig{ChainId: 123},
		}},
		Upstreams: []*common.UpstreamConfig{
			{
				Id:       "rpc1",
				Type:     common.UpstreamTypeEvm,
				Endpoint: "http://rpc1.localhost",
				Evm: &common.EvmUpstreamConfig{
					ChainId:             123,
					StatePollerInterval: common.Duration(200 * time.Millisecond),
					StatePollerDebounce: common.Duration(50 * time.Millisecond),
				},
			},
			{
				Id:       "rpc2",
				Type:     common.UpstreamTypeEvm,
				Endpoint: "http://rpc2.localhost",
				Evm: &common.EvmUpstreamConfig{
					ChainId:             123,
					StatePollerInterval: common.Duration(200 * time.Millisecond),
					StatePollerDebounce: common.Duration(50 * time.Millisecond),
				},
			},
		},
	}}, ssr, nil, nil, rlr, thirdparty.NewVendorsRegistry(), nil, nil)
	require.NoError(t, err)
	reg.Bootstrap(ctx)

	prj, err := reg.GetProject("above_firm_block_collection")
	require.NoError(t, err)
	nw, err := prj.GetNetwork(ctx, util.EvmNetworkId(123))
	require.NoError(t, err)
	nw.PinUpstreamOrderForTest("rpc1", "rpc2")

	for _, u := range nw.upstreamsRegistry.GetNetworkUpstreams(ctx, nw.networkId) {
		require.Eventually(t, func() bool {
			return u.EvmStatePoller().LatestBlock() >= latestBlock
		}, 3*time.Second, 10*time.Millisecond)
	}
	nw.servedTipAll.head.Store(&common.EvmHead{Latest: latestBlock, Firm: firmBlock, Finalized: firmBlock})

	// 1. trace_block above Firm: [] from rpc1 must sweep to rpc2's traces.
	traceReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"trace_block","params":["0x11118880"]}`))
	traceResp, err := nw.Forward(ctx, traceReq)
	require.NoError(t, err)
	require.NotNil(t, traceResp)
	defer traceResp.Release()

	assert.Equal(t, int32(1), traceRpc1.Load(), "rpc1 must be tried first for above-Firm trace_block")
	assert.Equal(t, int32(1), traceRpc2.Load(), "rpc2 must be queried after rpc1 returned unproven [] for above-Firm trace_block")
	assert.Equal(t, common.ResultPresent, traceResp.ResultPresence(ctx))
	traceJrr, jerr := traceResp.JsonRpcResponse(ctx)
	require.NoError(t, jerr)
	assert.Contains(t, string(traceJrr.GetResultBytes()), `"reward"`)

	// 2. Unproven eth_getBlockReceipts above Firm: [] from rpc1 must sweep to rpc2's receipts.
	recReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":2,"method":"eth_getBlockReceipts","params":["0x11118880"]}`))
	recResp, err := nw.Forward(ctx, recReq)
	require.NoError(t, err)
	require.NotNil(t, recResp)
	defer recResp.Release()

	assert.Equal(t, int32(1), recRpc1.Load(), "rpc1 must be tried first for above-Firm eth_getBlockReceipts")
	assert.Equal(t, int32(1), recRpc2.Load(), "rpc2 must be queried after rpc1 returned unproven [] for above-Firm eth_getBlockReceipts")
	assert.Equal(t, common.ResultPresent, recResp.ResultPresence(ctx))
	recJrr, jerr := recResp.JsonRpcResponse(ctx)
	require.NoError(t, jerr)
	assert.Contains(t, string(recJrr.GetResultBytes()), `"0xaaa"`)
}

// TestResultPresence_ShadowSkipsEvmNonRetryableWriteTimeout verifies that EVM
// non-retryable write methods (such as eth_sendTransaction) are never replayed
// to shadow upstreams even when the primary request times out after dispatch.
func TestResultPresence_ShadowSkipsEvmNonRetryableWriteTimeout(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	var primaryHits, shadowHits atomic.Int32
	gock.New("http://rpc1.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			if r.URL.Host == "rpc1.localhost" && strings.Contains(util.SafeReadBody(r), "eth_sendTransaction") {
				primaryHits.Add(1)
				return true
			}
			return false
		}).
		Reply(200).
		Delay(300 * time.Millisecond).
		JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": "0xtx1"})

	gock.New("http://rpc2.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			if r.URL.Host == "rpc2.localhost" && strings.Contains(util.SafeReadBody(r), "eth_sendTransaction") {
				shadowHits.Add(1)
				return true
			}
			return false
		}).
		Reply(200).
		JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": "0xtx2"})

	ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: "memory",
			Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
		},
	})
	require.NoError(t, err)
	rlr, err := upstream.NewRateLimitersRegistry(ctx, &common.RateLimiterConfig{}, &log.Logger)
	require.NoError(t, err)

	reg, err := NewProjectsRegistry(ctx, &log.Logger, []*common.ProjectConfig{{
		Id: "shadow_evm_write_guard",
		Networks: []*common.NetworkConfig{{
			Architecture: common.ArchitectureEvm,
			Evm:          &common.EvmNetworkConfig{ChainId: 123},
			Failsafe: []*common.FailsafeConfig{{
				MatchMethod: "*",
				Timeout:     &common.TimeoutPolicyConfig{Duration: common.NewStaticDuration(80 * time.Millisecond)},
			}},
		}},
		Upstreams: []*common.UpstreamConfig{
			{Id: "rpc1", Type: common.UpstreamTypeEvm, Endpoint: "http://rpc1.localhost", Evm: &common.EvmUpstreamConfig{ChainId: 123}},
			{Id: "rpc-shadow", Type: common.UpstreamTypeEvm, Endpoint: "http://rpc2.localhost", Evm: &common.EvmUpstreamConfig{ChainId: 123}, Shadow: &common.ShadowUpstreamConfig{Enabled: true}},
		},
	}}, ssr, nil, nil, rlr, thirdparty.NewVendorsRegistry(), nil, nil)
	require.NoError(t, err)
	reg.Bootstrap(ctx)

	prj, err := reg.GetProject("shadow_evm_write_guard")
	require.NoError(t, err)

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendTransaction","params":[{"from":"0x0000000000000000000000000000000000000001","to":"0x0000000000000000000000000000000000000002","value":"0x1"}]}`))
	_, err = prj.Forward(ctx, util.EvmNetworkId(123), req)
	require.Error(t, err)
	assert.GreaterOrEqual(t, primaryHits.Load(), int32(1), "primary must have dispatched eth_sendTransaction before timing out")

	time.Sleep(150 * time.Millisecond)
	assert.Equal(t, int32(0), shadowHits.Load(), "non-retryable EVM write eth_sendTransaction must NEVER be mirrored to shadow")
}

// TestResultPresence_SvmGetBlocksEmptySweepsToCaughtUpPeer verifies that
// Solana getBlocks and getBlocksWithLimit returning [] from a lagging node
// (rooted behind the requested range) do NOT auto-accept: the network sweeps
// to a caught-up peer and returns its actual slot list.
func TestResultPresence_SvmGetBlocksEmptySweepsToCaughtUpPeer(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForSvmStatePoller("sol1.localhost", 1000, 1000)
	util.SetupMocksForSvmStatePoller("sol2.localhost", 1010, 1010)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	var gbSol1, gbSol2, gblSol1, gblSol2 atomic.Int32
	gock.New("http://sol1.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), `"method":"getBlocks"`) }).
		Reply(200).
		Map(func(r *http.Response) *http.Response { gbSol1.Add(1); return r }).
		JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": []interface{}{}})
	gock.New("http://sol2.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), `"method":"getBlocks"`) }).
		Reply(200).
		Map(func(r *http.Response) *http.Response { gbSol2.Add(1); return r }).
		JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": []int{1005, 1006}})

	gock.New("http://sol1.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			body := util.SafeReadBody(r)
			return strings.Contains(body, `"method":"getBlocksWithLimit"`) && strings.Contains(body, "1005")
		}).
		Reply(200).
		Map(func(r *http.Response) *http.Response { gblSol1.Add(1); return r }).
		JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 2, "result": []interface{}{}})
	gock.New("http://sol2.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			body := util.SafeReadBody(r)
			return strings.Contains(body, `"method":"getBlocksWithLimit"`) && strings.Contains(body, "1005")
		}).
		Reply(200).
		Map(func(r *http.Response) *http.Response { gblSol2.Add(1); return r }).
		JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 2, "result": []int{1005, 1006}})

	ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: "memory",
			Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
		},
	})
	require.NoError(t, err)
	rlr, err := upstream.NewRateLimitersRegistry(ctx, &common.RateLimiterConfig{}, &log.Logger)
	require.NoError(t, err)

	reg, err := NewProjectsRegistry(ctx, &log.Logger, []*common.ProjectConfig{{
		Id: "svm_getblocks_sweep",
		Networks: []*common.NetworkConfig{{
			Architecture: common.ArchitectureSvm,
			Svm:          &common.SvmNetworkConfig{Cluster: "mainnet-beta"},
		}},
		Upstreams: []*common.UpstreamConfig{
			{Id: "sol1", Type: common.UpstreamTypeSvm, Endpoint: "http://sol1.localhost", Svm: &common.SvmUpstreamConfig{Cluster: "mainnet-beta"}},
			{Id: "sol2", Type: common.UpstreamTypeSvm, Endpoint: "http://sol2.localhost", Svm: &common.SvmUpstreamConfig{Cluster: "mainnet-beta"}},
		},
	}}, ssr, nil, nil, rlr, thirdparty.NewVendorsRegistry(), nil, nil)
	require.NoError(t, err)
	reg.Bootstrap(ctx)

	prj, err := reg.GetProject("svm_getblocks_sweep")
	require.NoError(t, err)
	nw, err := prj.GetNetwork(ctx, "svm:mainnet-beta")
	require.NoError(t, err)
	nw.PinUpstreamOrderForTest("sol1", "sol2")

	// 1. getBlocks
	gbReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"getBlocks","params":[1005,1008,{"commitment":"finalized"}]}`))
	gbResp, err := nw.Forward(ctx, gbReq)
	require.NoError(t, err)
	require.NotNil(t, gbResp)
	defer gbResp.Release()

	assert.Equal(t, int32(1), gbSol1.Load(), "lagging sol1 must be tried first")
	assert.Equal(t, int32(1), gbSol2.Load(), "caught-up sol2 must be queried after sol1 returned []")
	assert.Equal(t, common.ResultPresent, gbResp.ResultPresence(ctx))
	gbJrr, jerr := gbResp.JsonRpcResponse(ctx)
	require.NoError(t, jerr)
	assert.Equal(t, `[1005,1006]`, string(gbJrr.GetResultBytes()))

	// 2. getBlocksWithLimit
	gblReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":2,"method":"getBlocksWithLimit","params":[1005,4,{"commitment":"finalized"}]}`))
	gblResp, err := nw.Forward(ctx, gblReq)
	require.NoError(t, err)
	require.NotNil(t, gblResp)
	defer gblResp.Release()

	assert.Equal(t, int32(1), gblSol1.Load(), "lagging sol1 must be tried first for getBlocksWithLimit")
	assert.Equal(t, int32(1), gblSol2.Load(), "caught-up sol2 must be queried after sol1 returned [] for getBlocksWithLimit")
	assert.Equal(t, common.ResultPresent, gblResp.ResultPresence(ctx))
	gblJrr, jerr := gblResp.JsonRpcResponse(ctx)
	require.NoError(t, jerr)
	assert.Equal(t, `[1005,1006]`, string(gblJrr.GetResultBytes()))
}

type fakeEvmFinalityNetwork struct {
	common.Network
	finality common.DataFinalityState
}

func (f *fakeEvmFinalityNetwork) Architecture() common.NetworkArchitecture {
	return common.ArchitectureEvm
}

func (f *fakeEvmFinalityNetwork) Config() *common.NetworkConfig {
	return &common.NetworkConfig{Architecture: common.ArchitectureEvm}
}

func (f *fakeEvmFinalityNetwork) Id() string        { return "evm:123" }
func (f *fakeEvmFinalityNetwork) ProjectId() string { return "test-prj" }
func (f *fakeEvmFinalityNetwork) Label() string     { return "evm:123" }

func (f *fakeEvmFinalityNetwork) GetFinality(context.Context, *common.NormalizedRequest, *common.NormalizedResponse) common.DataFinalityState {
	return f.finality
}

// TestResultPresence_FinalizedMixedMissingDataAnd503Retries verifies that when
// ErrUpstreamsExhausted contains one missing-data verdict alongside a retryable
// peer error (503), the missing-data verdict NEVER suppresses retrying the 503
// peer (even on a finalized request), and computeDelay uses normal retry backoff
// rather than a block-time catch-up sleep. Conversely, missing-data mixed only
// with unsupported/skipped peers on a finalized request does not retry.
func TestResultPresence_FinalizedMixedMissingDataAnd503Retries(t *testing.T) {
	exec := &networkExecutor{
		cfg: &common.NetworkFailsafeConfig{
			Retry: &common.RetryPolicyConfig{
				MaxAttempts:            3,
				EmptyResultMaxAttempts: 3,
				EmptyResultDelay:       common.Duration(500 * time.Millisecond),
			},
		},
		dynamicBlockUnavailableDelay: func() time.Duration { return 500 * time.Millisecond },
	}
	ctx := context.Background()

	finalizedReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["0x10",false]}`))
	finalizedReq.SetNetwork(&fakeEvmFinalityNetwork{finality: common.DataFinalityStateFinalized})
	require.Equal(t, common.DataFinalityStateFinalized, finalizedReq.Finality(ctx))

	unfinalizedReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":2,"method":"eth_getBlockByNumber","params":["0x10000000",false]}`))
	unfinalizedReq.SetNetwork(&fakeEvmFinalityNetwork{finality: common.DataFinalityStateUnfinalized})
	require.Equal(t, common.DataFinalityStateUnfinalized, unfinalizedReq.Finality(ctx))

	missingErr := common.NewErrEndpointMissingData(errors.New("block not found"), nil)
	server503Err := common.NewErrEndpointServerSideException(
		common.NewErrJsonRpcExceptionInternal(0, common.JsonRpcErrorServerSideException, "upstream 503", nil, nil),
		nil, 503,
	)
	unsupportedErr := common.NewErrEndpointUnsupported(errors.New("method unsupported"))
	prunedSkipErr := common.NewErrUpstreamRequestSkipped(common.NewErrUpstreamBlockUnavailable("pruned", 16, 1000, 990), "pruned")

	mixed503 := common.NewErrUpstreamsExhaustedWithCause(errors.Join(missingErr, server503Err))
	assert.Equal(t, "retryable_error", exec.shouldRetryWithReason(ctx, finalizedReq, nil, mixed503, 0),
		"finalized ErrUpstreamsExhausted with missing-data + 503 must retry the 503 peer")
	assert.Equal(t, time.Duration(0), exec.computeDelay(ctx, finalizedReq, nil, mixed503, 0),
		"finalized mixed missing-data + 503 must use retry backoff, not catch-up sleep")
	assert.Equal(t, "retryable_error", exec.shouldRetryWithReason(ctx, unfinalizedReq, nil, mixed503, 0),
		"unfinalized ErrUpstreamsExhausted with missing-data + 503 must retry as retryable_error")
	assert.Equal(t, time.Duration(0), exec.computeDelay(ctx, unfinalizedReq, nil, mixed503, 0),
		"unfinalized mixed missing-data + 503 must use retry backoff, not block-time catch-up sleep")

	mixedUnsupported := common.NewErrUpstreamsExhaustedWithCause(errors.Join(missingErr, unsupportedErr))
	assert.Equal(t, "", exec.shouldRetryWithReason(ctx, finalizedReq, nil, mixedUnsupported, 0),
		"finalized missing-data + unsupported must not sleep-retry")

	mixedPruned := common.NewErrUpstreamsExhaustedWithCause(errors.Join(missingErr, prunedSkipErr))
	assert.Equal(t, "", exec.shouldRetryWithReason(ctx, finalizedReq, nil, mixedPruned, 0),
		"finalized missing-data + pruned skip must not sleep-retry")
}

// TestResultPresence_FinalizedNullAnd503RetriesToBlock verifies end-to-end
// through Network.Forward that on a finalized numbered eth_getBlockByNumber
// below Firm, one provider answering JSON-RPC null alongside a second provider
// returning HTTP 503 does NOT short-circuit after sweep 1: retry policy sees
// the retryable 503 and retries until the 503 peer recovers with the block,
// while still falling back to the preserved null if every retry still fails.
func TestResultPresence_FinalizedNullAnd503RetriesToBlock(t *testing.T) {
	t.Run("RecoversOnRetry", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)

		var rpc1Calls, rpc2Calls atomic.Int32
		gock.New("http://rpc1.localhost").
			Post("").
			Persist().
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_getBlockByNumber") && strings.Contains(body, `"0x10"`)
			}).
			Reply(200).
			Map(func(r *http.Response) *http.Response { rpc1Calls.Add(1); return r }).
			JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": nil})

		gock.New("http://rpc2.localhost").
			Post("").
			Times(1).
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_getBlockByNumber") && strings.Contains(body, `"0x10"`)
			}).
			Reply(503).
			Map(func(r *http.Response) *http.Response { rpc2Calls.Add(1); return r }).
			BodyString("service temporarily unavailable")

		gock.New("http://rpc2.localhost").
			Post("").
			Persist().
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_getBlockByNumber") && strings.Contains(body, `"0x10"`)
			}).
			Reply(200).
			Map(func(r *http.Response) *http.Response { rpc2Calls.Add(1); return r }).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result": map[string]interface{}{
					"number": "0x10",
					"hash":   "0x1111111111111111111111111111111111111111111111111111111111111111",
				},
			})

		ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
			Connector: &common.ConnectorConfig{
				Driver: "memory",
				Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
			},
		})
		require.NoError(t, err)
		rlr, err := upstream.NewRateLimitersRegistry(ctx, &common.RateLimiterConfig{}, &log.Logger)
		require.NoError(t, err)

		reg, err := NewProjectsRegistry(ctx, &log.Logger, []*common.ProjectConfig{{
			Id: "finalized_null_503_recover",
			Networks: []*common.NetworkConfig{{
				Architecture: common.ArchitectureEvm,
				Evm:          &common.EvmNetworkConfig{ChainId: 123},
				Failsafe: []*common.FailsafeConfig{{
					MatchMethod: "*",
					Retry: &common.RetryPolicyConfig{
						MaxAttempts:      3,
						Delay:            common.Duration(10 * time.Millisecond),
						EmptyResultDelay: common.Duration(5 * time.Second),
					},
				}},
			}},
			Upstreams: []*common.UpstreamConfig{
				{
					Id:       "rpc1",
					Type:     common.UpstreamTypeEvm,
					Endpoint: "http://rpc1.localhost",
					Evm: &common.EvmUpstreamConfig{
						ChainId:             123,
						StatePollerInterval: common.Duration(200 * time.Millisecond),
						StatePollerDebounce: common.Duration(50 * time.Millisecond),
					},
				},
				{
					Id:       "rpc2",
					Type:     common.UpstreamTypeEvm,
					Endpoint: "http://rpc2.localhost",
					Evm: &common.EvmUpstreamConfig{
						ChainId:             123,
						StatePollerInterval: common.Duration(200 * time.Millisecond),
						StatePollerDebounce: common.Duration(50 * time.Millisecond),
					},
				},
			},
		}}, ssr, nil, nil, rlr, thirdparty.NewVendorsRegistry(), nil, nil)
		require.NoError(t, err)
		reg.Bootstrap(ctx)

		prj, err := reg.GetProject("finalized_null_503_recover")
		require.NoError(t, err)
		nw, err := prj.GetNetwork(ctx, util.EvmNetworkId(123))
		require.NoError(t, err)
		nw.PinUpstreamOrderForTest("rpc1", "rpc2")

		for _, u := range nw.upstreamsRegistry.GetNetworkUpstreams(ctx, nw.networkId) {
			require.Eventually(t, func() bool {
				return u.EvmStatePoller().FinalizedBlock() > 0x10
			}, 3*time.Second, 10*time.Millisecond)
		}

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["0x10",false]}`))
		start := time.Now()
		resp, err := nw.Forward(ctx, req)
		elapsed := time.Since(start)
		require.NoError(t, err)
		require.NotNil(t, resp)
		defer resp.Release()

		assert.Equal(t, common.ResultPresent, resp.ResultPresence(ctx), "retry must recover the block from rpc2 instead of stopping on rpc1 null")
		jrr, jerr := resp.JsonRpcResponse(ctx)
		require.NoError(t, jerr)
		assert.Contains(t, string(jrr.GetResultBytes()), `"0x10"`)
		assert.GreaterOrEqual(t, rpc2Calls.Load(), int32(2), "rpc2 must be retried after its transient 503")
		assert.Less(t, elapsed, 2*time.Second, "retry must use short error backoff, not EmptyResultDelay")
	})

	t.Run("FallsBackToNullWhen503Persists", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)

		var rpc2Calls atomic.Int32
		gock.New("http://rpc1.localhost").
			Post("").
			Persist().
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_getBlockByNumber") && strings.Contains(body, `"0x10"`)
			}).
			Reply(200).
			JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": nil})

		gock.New("http://rpc2.localhost").
			Post("").
			Persist().
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_getBlockByNumber") && strings.Contains(body, `"0x10"`)
			}).
			Reply(503).
			Map(func(r *http.Response) *http.Response { rpc2Calls.Add(1); return r }).
			BodyString("still down")

		ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
			Connector: &common.ConnectorConfig{
				Driver: "memory",
				Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
			},
		})
		require.NoError(t, err)
		rlr, err := upstream.NewRateLimitersRegistry(ctx, &common.RateLimiterConfig{}, &log.Logger)
		require.NoError(t, err)

		reg, err := NewProjectsRegistry(ctx, &log.Logger, []*common.ProjectConfig{{
			Id: "finalized_null_503_fallback",
			Networks: []*common.NetworkConfig{{
				Architecture: common.ArchitectureEvm,
				Evm:          &common.EvmNetworkConfig{ChainId: 123},
				Failsafe: []*common.FailsafeConfig{{
					MatchMethod: "*",
					Retry: &common.RetryPolicyConfig{
						MaxAttempts: 2,
						Delay:       common.Duration(10 * time.Millisecond),
					},
				}},
			}},
			Upstreams: []*common.UpstreamConfig{
				{
					Id:       "rpc1",
					Type:     common.UpstreamTypeEvm,
					Endpoint: "http://rpc1.localhost",
					Evm: &common.EvmUpstreamConfig{
						ChainId:             123,
						StatePollerInterval: common.Duration(200 * time.Millisecond),
						StatePollerDebounce: common.Duration(50 * time.Millisecond),
					},
				},
				{
					Id:       "rpc2",
					Type:     common.UpstreamTypeEvm,
					Endpoint: "http://rpc2.localhost",
					Evm: &common.EvmUpstreamConfig{
						ChainId:             123,
						StatePollerInterval: common.Duration(200 * time.Millisecond),
						StatePollerDebounce: common.Duration(50 * time.Millisecond),
					},
				},
			},
		}}, ssr, nil, nil, rlr, thirdparty.NewVendorsRegistry(), nil, nil)
		require.NoError(t, err)
		reg.Bootstrap(ctx)

		prj, err := reg.GetProject("finalized_null_503_fallback")
		require.NoError(t, err)
		nw, err := prj.GetNetwork(ctx, util.EvmNetworkId(123))
		require.NoError(t, err)
		nw.PinUpstreamOrderForTest("rpc1", "rpc2")

		for _, u := range nw.upstreamsRegistry.GetNetworkUpstreams(ctx, nw.networkId) {
			require.Eventually(t, func() bool {
				return u.EvmStatePoller().FinalizedBlock() > 0x10
			}, 3*time.Second, 10*time.Millisecond)
		}

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["0x10",false]}`))
		resp, err := nw.Forward(ctx, req)
		require.NoError(t, err, "when 503 persists across retries, client must fall back to preserved null response")
		require.NotNil(t, resp)
		defer resp.Release()

		assert.GreaterOrEqual(t, rpc2Calls.Load(), int32(2), "rpc2 must have been retried before falling back")
		assert.Equal(t, common.ResultAbsent, resp.ResultPresence(ctx))
	})
}

// TestResultPresence_SweepPreservesPresenceRankBothOrders verifies that within
// a single finalized sweep on eth_getBlockReceipts, returning [] then null OR
// returning null then [] BOTH preserve the higher-ranked [] (ResultEmptySet)
// rather than downgrading to null (ResultAbsent).
func TestResultPresence_SweepPreservesPresenceRankBothOrders(t *testing.T) {
	cases := []struct {
		name string
		rpc1 interface{}
		rpc2 interface{}
	}{
		{"EmptyArrayThenNull", []interface{}{}, nil},
		{"NullThenEmptyArray", nil, []interface{}{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			util.ResetGock()
			t.Cleanup(util.ResetGock)
			util.SetupMocksForEvmStatePoller()

			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)

			var rpc1Calls, rpc2Calls atomic.Int32
			gock.New("http://rpc1.localhost").
				Post("").
				Persist().
				Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "eth_getBlockReceipts") }).
				Reply(200).
				Map(func(r *http.Response) *http.Response { rpc1Calls.Add(1); return r }).
				JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": tc.rpc1})
			gock.New("http://rpc2.localhost").
				Post("").
				Persist().
				Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "eth_getBlockReceipts") }).
				Reply(200).
				Map(func(r *http.Response) *http.Response { rpc2Calls.Add(1); return r }).
				JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": tc.rpc2})

			ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
				Connector: &common.ConnectorConfig{
					Driver: "memory",
					Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
				},
			})
			require.NoError(t, err)
			rlr, err := upstream.NewRateLimitersRegistry(ctx, &common.RateLimiterConfig{}, &log.Logger)
			require.NoError(t, err)

			reg, err := NewProjectsRegistry(ctx, &log.Logger, []*common.ProjectConfig{{
				Id: "sweep_rank_" + tc.name,
				Networks: []*common.NetworkConfig{{
					Architecture: common.ArchitectureEvm,
					Evm:          &common.EvmNetworkConfig{ChainId: 123},
					Failsafe: []*common.FailsafeConfig{{
						MatchMethod: "*",
						Retry: &common.RetryPolicyConfig{
							MaxAttempts:            3,
							EmptyResultMaxAttempts: 3,
						},
					}},
				}},
				Upstreams: []*common.UpstreamConfig{
					{
						Id:       "rpc1",
						Type:     common.UpstreamTypeEvm,
						Endpoint: "http://rpc1.localhost",
						Evm: &common.EvmUpstreamConfig{
							ChainId:             123,
							StatePollerInterval: common.Duration(200 * time.Millisecond),
							StatePollerDebounce: common.Duration(50 * time.Millisecond),
						},
					},
					{
						Id:       "rpc2",
						Type:     common.UpstreamTypeEvm,
						Endpoint: "http://rpc2.localhost",
						Evm: &common.EvmUpstreamConfig{
							ChainId:             123,
							StatePollerInterval: common.Duration(200 * time.Millisecond),
							StatePollerDebounce: common.Duration(50 * time.Millisecond),
						},
					},
				},
			}}, ssr, nil, nil, rlr, thirdparty.NewVendorsRegistry(), nil, nil)
			require.NoError(t, err)
			reg.Bootstrap(ctx)

			prj, err := reg.GetProject("sweep_rank_" + tc.name)
			require.NoError(t, err)
			nw, err := prj.GetNetwork(ctx, util.EvmNetworkId(123))
			require.NoError(t, err)
			nw.PinUpstreamOrderForTest("rpc1", "rpc2")

			for _, u := range nw.upstreamsRegistry.GetNetworkUpstreams(ctx, nw.networkId) {
				require.Eventually(t, func() bool {
					return u.EvmStatePoller().FinalizedBlock() > 0x10
				}, 3*time.Second, 10*time.Millisecond)
			}

			req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockReceipts","params":["0x10"]}`))
			resp, err := nw.Forward(ctx, req)
			require.NoError(t, err)
			require.NotNil(t, resp)
			defer resp.Release()

			assert.Equal(t, int32(1), rpc1Calls.Load())
			assert.Equal(t, int32(1), rpc2Calls.Load())
			assert.Equal(t, common.ResultEmptySet, resp.ResultPresence(ctx), "sweep must preserve higher-ranked [] over null regardless of order")
			jrr, jerr := resp.JsonRpcResponse(ctx)
			require.NoError(t, jerr)
			assert.Equal(t, "[]", string(jrr.GetResultBytes()))
		})
	}
}

// TestResultPresence_ShadowClassifiesIntegrityFallbackResponse verifies that
// when a recordOnly integrity check rejects primary under autoCorrectWhenPossible,
// exhausts upstreams, and serves the stashed fallback response via
// TakeIntegrityFallbackResponse, shadow comparison classifies the primary as
// the served client-visible response ("present") rather than "error".
func TestResultPresence_ShadowClassifiesIntegrityFallbackResponse(t *testing.T) {
	const shadowId = "shadow-integ-fb"
	f := newShadowCmpFixture(t, "shadow_integ_fb", func(_ *common.UpstreamConfig, network *common.NetworkConfig) {
		network.Integrity = &common.IntegrityConfig{
			IntegritySettings: common.IntegritySettings{
				Level:                   "intrinsic",
				AutoCorrectWhenPossible: util.BoolPtr(true),
				Checks: map[string]*common.IntegrityCheckConfig{
					"getLogsFilterSanity": {
						Enabled:   util.BoolPtr(true),
						OnFailure: "recordOnly",
					},
				},
			},
		}
	}, &common.UpstreamConfig{
		Id:       shadowId,
		Endpoint: "http://rpc2.localhost",
	})

	const method = "eth_getLogs"
	// Request asks for address 0x...1; both primary and shadow return a log
	// whose address is 0x...2 (violates getLogsFilterSanity). Under recordOnly +
	// autoCorrectWhenPossible with a single primary upstream, primary exhausts
	// and serves the stashed log response via TakeIntegrityFallbackResponse.
	badLogResp := `{"jsonrpc":"2.0","id":1,"result":[{"address":"0x0000000000000000000000000000000000000002","blockNumber":"0x10","topics":[],"data":"0x"}]}`
	shadowCmpMock("rpc1.localhost", method, badLogResp)
	shadowCmpMock("rpc2.localhost", method, badLogResp)

	beforeOut := shadowCmpOutcomes(shadowId, method)
	transPresent := map[string]string{
		"upstream":         shadowId,
		"category":         method,
		"primary_presence": "present",
		"shadow_presence":  "present",
	}
	transError := map[string]string{
		"upstream":         shadowId,
		"category":         method,
		"primary_presence": "error",
		"shadow_presence":  "present",
	}
	beforePresent := shadowCmpCount(telemetry.MetricShadowPresenceTransitionTotal, transPresent)
	beforeError := shadowCmpCount(telemetry.MetricShadowPresenceTransitionTotal, transError)

	got := shadowCmpForward(t, f, method, `[{"fromBlock":"0x10","toBlock":"0x10","address":"0x0000000000000000000000000000000000000001"}]`)
	assert.Contains(t, got, "0x0000000000000000000000000000000000000002", "recordOnly fallback must serve the stashed response")

	shadowCmpAwait(t, shadowId, method, beforeOut, shadowCmpOutcome{identical: 1})
	assert.Equal(t, 1.0, shadowCmpCount(telemetry.MetricShadowPresenceTransitionTotal, transPresent)-beforePresent,
		"served integrity fallback response must report primary_presence=present -> shadow_presence=present")
	assert.Equal(t, 0.0, shadowCmpCount(telemetry.MetricShadowPresenceTransitionTotal, transError)-beforeError,
		"served integrity fallback response must NOT report primary_presence=error")
}

// TestResultPresence_SvmGetSignaturesForAddressEmptySweepsUnknownCursor verifies
// that getSignaturesForAddress returning [] from a provider that does not hold
// the `before` cursor does NOT short-circuit when peers have equal or unknown
// ledger floors: the sweep continues to the next peer and returns its page.
func TestResultPresence_SvmGetSignaturesForAddressEmptySweepsUnknownCursor(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForSvmStatePollerWithFirstAvailable("sol1.localhost", 1000, 1000, 1000, 100)
	util.SetupMocksForSvmStatePollerWithFirstAvailable("sol2.localhost", 1000, 1000, 1000, 100)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	var sol1Calls, sol2Calls atomic.Int32
	gock.New("http://sol1.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "getSignaturesForAddress") }).
		Reply(200).
		Map(func(r *http.Response) *http.Response { sol1Calls.Add(1); return r }).
		JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": []interface{}{}})
	gock.New("http://sol2.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "getSignaturesForAddress") }).
		Reply(200).
		Map(func(r *http.Response) *http.Response { sol2Calls.Add(1); return r }).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      1,
			"result":  []map[string]interface{}{{"signature": "sigA", "slot": 950}},
		})

	ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: "memory",
			Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
		},
	})
	require.NoError(t, err)
	rlr, err := upstream.NewRateLimitersRegistry(ctx, &common.RateLimiterConfig{}, &log.Logger)
	require.NoError(t, err)

	reg, err := NewProjectsRegistry(ctx, &log.Logger, []*common.ProjectConfig{{
		Id: "svm_sigs_unknown_cursor",
		Networks: []*common.NetworkConfig{{
			Architecture: common.ArchitectureSvm,
			Svm:          &common.SvmNetworkConfig{Cluster: "mainnet-beta"},
		}},
		Upstreams: []*common.UpstreamConfig{
			{Id: "sol1", Type: common.UpstreamTypeSvm, Endpoint: "http://sol1.localhost", Svm: &common.SvmUpstreamConfig{Cluster: "mainnet-beta"}},
			{Id: "sol2", Type: common.UpstreamTypeSvm, Endpoint: "http://sol2.localhost", Svm: &common.SvmUpstreamConfig{Cluster: "mainnet-beta"}},
		},
	}}, ssr, nil, nil, rlr, thirdparty.NewVendorsRegistry(), nil, nil)
	require.NoError(t, err)
	reg.Bootstrap(ctx)

	prj, err := reg.GetProject("svm_sigs_unknown_cursor")
	require.NoError(t, err)
	nw, err := prj.GetNetwork(ctx, "svm:mainnet-beta")
	require.NoError(t, err)
	nw.PinUpstreamOrderForTest("sol1", "sol2")

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"getSignaturesForAddress","params":["addr",{"before":"cursor1","limit":5}]}`))
	resp, err := nw.Forward(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, resp)
	defer resp.Release()

	assert.Equal(t, int32(1), sol1Calls.Load(), "sol1 must be tried first and return []")
	assert.Equal(t, int32(1), sol2Calls.Load(), "sol2 must be queried when sol1 returns [] with equal ledger floor")
	assert.Equal(t, common.ResultPresent, resp.ResultPresence(ctx))
	jrr, jerr := resp.JsonRpcResponse(ctx)
	require.NoError(t, jerr)
	assert.Contains(t, string(jrr.GetResultBytes()), "sigA")
}

// TestResultPresence_TerminalRetryExhaustionKeepsHigherRankedEmptyArray verifies
// that on ordinary retry exhaustion (no error or timeout), when round 1 returns
// [] (ResultEmptySet) and the final round returns null (ResultAbsent), runRetry
// returns the higher-ranked [] response rather than downgrading to null.
func TestResultPresence_TerminalRetryExhaustionKeepsHigherRankedEmptyArray(t *testing.T) {
	exec := &networkExecutor{
		cfg: &common.FailsafeConfig{
			Retry: &common.RetryPolicyConfig{
				MaxAttempts:            2,
				EmptyResultMaxAttempts: 2,
				EmptyResultDelay:       common.Duration(5 * time.Millisecond),
			},
		},
	}

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockReceipts","params":["0x10"]}`))
	req.SetNetwork(&fakeEvmFinalityNetwork{finality: common.DataFinalityStateUnfinalized})
	req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})

	var attempt atomic.Int32
	resp, err := exec.runRetry(context.Background(), req, func(rctx context.Context, _ int) (*common.NormalizedResponse, error) {
		n := attempt.Add(1)
		if n == 1 {
			r1 := common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(
				common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`[]`), nil))
			req.SetLastValidResponse(rctx, r1)
			return r1, nil
		}
		r2 := common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(
			common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`null`), nil))
		req.SetLastValidResponse(rctx, r2)
		return r2, nil
	}, &common.SlotPace{}, nil)

	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, int32(2), attempt.Load(), "both retry rounds must run")
	assert.False(t, resp.IsObjectNull(context.Background()), "kept [] response must remain un-released")
	assert.Equal(t, common.ResultEmptySet, resp.ResultPresence(context.Background()),
		"terminal retry exhaustion must preserve higher-ranked [] over final-round null")
	resp.Release()
}

// TestResultPresence_ShadowErrorMirroringPreservesPrimaryPinBlockTag verifies
// that when a primary latest-state read (eth_call) pinned via PinLatestTag
// fails with a non-client error, shadow error mirroring preserves the primary
// block height pin instead of sending an unpinned "latest" tag — AND when the
// primary left "latest" unpinned on the wire (translateLatestTag: false), a
// PinBlockTag shadow skips the error sample rather than guessing network head.
func TestResultPresence_ShadowErrorMirroringPreservesPrimaryPinBlockTag(t *testing.T) {
	t.Run("PreservesExplicitWirePin", func(t *testing.T) {
		const head = "0x11118888"
		const shadowId = "shadow-err-pin"
		f := newShadowCmpFixture(t, "shadow_err_pin", func(primary *common.UpstreamConfig, network *common.NetworkConfig) {
			primary.Evm.PinLatestTag = util.BoolPtr(true)
		}, &common.UpstreamConfig{
			Id:       shadowId,
			Endpoint: "http://rpc2.localhost",
			Shadow:   &common.ShadowUpstreamConfig{PinBlockTag: true},
		})
		for _, u := range f.prj.upstreamsRegistry.GetNetworkUpstreams(f.ctx, util.EvmNetworkId(123)) {
			shadowCmpWaitHead(t, u, 0x11118888)
			voteHead(t, f.network, u, 0x11118888)
		}

		var primaryBody atomic.Value
		gock.New("http://rpc1.localhost").
			Post("").
			Persist().
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				if strings.Contains(body, `"method":"eth_call"`) {
					primaryBody.Store(body)
					return true
				}
				return false
			}).
			Reply(500).
			BodyString("primary backend failure")
		shadowHits := shadowCmpMock("rpc2.localhost", "eth_call", `{"jsonrpc":"2.0","id":1,"result":"0x5"}`)

		before := shadowCmpOutcomes(shadowId, "eth_call")
		transErrToPresent := map[string]string{
			"upstream":         shadowId,
			"category":         "eth_call",
			"primary_presence": "error",
			"shadow_presence":  "present",
		}
		beforeTrans := shadowCmpCount(telemetry.MetricShadowPresenceTransitionTotal, transErrToPresent)

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001","data":"0x97ce1c51"},"latest"]}`))
		_, err := f.prj.Forward(f.ctx, util.EvmNetworkId(123), req)
		require.Error(t, err)

		shadowCmpAwait(t, shadowId, "eth_call", before, shadowCmpOutcome{mismatch: 1})
		pBody, _ := primaryBody.Load().(string)
		require.NotEmpty(t, pBody)
		assert.Equal(t, head, shadowCmpBlockTag(t, pBody), "primary must have been pinned to head")
		assert.Equal(t, head, shadowCmpBlockTag(t, shadowHits.last()), "shadow error mirror must preserve primary's pinned height instead of sending latest")
		assert.Equal(t, 1.0, shadowCmpCount(telemetry.MetricShadowPresenceTransitionTotal, transErrToPresent)-beforeTrans)
	})

	t.Run("SkipsUnpinnedErrorWhenTranslateLatestTagFalse", func(t *testing.T) {
		const shadowId = "shadow-err-unpinned"
		f := newShadowCmpFixture(t, "shadow_err_unpinned", func(primary *common.UpstreamConfig, network *common.NetworkConfig) {
			primary.Evm.PinLatestTag = util.BoolPtr(true)
			network.Methods = &common.MethodsConfig{
				PreserveDefaultMethods: true,
				Definitions: map[string]*common.CacheMethodConfig{
					"eth_call": {ReqRefs: [][]interface{}{{1}}, RespRefs: [][]interface{}{}, TranslateLatestTag: util.BoolPtr(false)},
				},
			}
		}, &common.UpstreamConfig{
			Id:       shadowId,
			Endpoint: "http://rpc2.localhost",
			Shadow:   &common.ShadowUpstreamConfig{PinBlockTag: true},
		})
		for _, u := range f.prj.upstreamsRegistry.GetNetworkUpstreams(f.ctx, util.EvmNetworkId(123)) {
			shadowCmpWaitHead(t, u, 0x11118888)
			voteHead(t, f.network, u, 0x11118888)
		}

		var primaryBody atomic.Value
		gock.New("http://rpc1.localhost").
			Post("").
			Persist().
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				if strings.Contains(body, `"method":"eth_call"`) {
					primaryBody.Store(body)
					return true
				}
				return false
			}).
			Reply(500).
			BodyString("primary backend failure")
		shadowHits := shadowCmpMock("rpc2.localhost", "eth_call", `{"jsonrpc":"2.0","id":1,"result":"0x5"}`)

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001","data":"0x97ce1c51"},"latest"]}`))
		_, err := f.prj.Forward(f.ctx, util.EvmNetworkId(123), req)
		require.Error(t, err)

		pBody, _ := primaryBody.Load().(string)
		require.NotEmpty(t, pBody)
		assert.Equal(t, "latest", shadowCmpBlockTag(t, pBody), "primary must have sent unpinned latest when translateLatestTag is false")
		time.Sleep(150 * time.Millisecond)
		assert.Equal(t, 0, shadowHits.count(), "pin-required shadow must skip unpinned primary error rather than inferring network head")
	})
}

// TestResultPresence_SvmRootedNullAnd32014RecoversOnRetry verifies that on a
// proven-rooted Solana getBlock where one peer returns JSON-RPC null and
// another returns -32014 (BlockStatusNotAvailableYet), the sweep exposes the
// in-progress indexing verdict to retry policy and recovers the block on the
// next attempt.
func TestResultPresence_SvmRootedNullAnd32014RecoversOnRetry(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForSvmStatePoller("sol1.localhost", 1000, 1000)
	util.SetupMocksForSvmStatePoller("sol2.localhost", 1000, 1000)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	var sol1Calls, sol2Calls atomic.Int32
	gock.New("http://sol1.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), `"method":"getBlock"`) }).
		Reply(200).
		Map(func(r *http.Response) *http.Response { sol1Calls.Add(1); return r }).
		JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": nil})

	gock.New("http://sol2.localhost").
		Post("").
		Times(1).
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), `"method":"getBlock"`) }).
		Reply(200).
		Map(func(r *http.Response) *http.Response { sol2Calls.Add(1); return r }).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      1,
			"error":   map[string]interface{}{"code": -32014, "message": "Block status not available yet"},
		})

	gock.New("http://sol2.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), `"method":"getBlock"`) }).
		Reply(200).
		Map(func(r *http.Response) *http.Response { sol2Calls.Add(1); return r }).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      1,
			"result":  map[string]interface{}{"blockhash": "hash900", "parentSlot": 899},
		})

	ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: "memory",
			Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
		},
	})
	require.NoError(t, err)
	rlr, err := upstream.NewRateLimitersRegistry(ctx, &common.RateLimiterConfig{}, &log.Logger)
	require.NoError(t, err)

	reg, err := NewProjectsRegistry(ctx, &log.Logger, []*common.ProjectConfig{{
		Id: "svm_rooted_null_32014",
		Networks: []*common.NetworkConfig{{
			Architecture: common.ArchitectureSvm,
			Svm:          &common.SvmNetworkConfig{Cluster: "mainnet-beta"},
			Failsafe: []*common.FailsafeConfig{{
				MatchMethod: "*",
				Retry: &common.RetryPolicyConfig{
					MaxAttempts:            3,
					EmptyResultMaxAttempts: 3,
					EmptyResultDelay:       common.Duration(10 * time.Millisecond),
				},
			}},
		}},
		Upstreams: []*common.UpstreamConfig{
			{Id: "sol1", Type: common.UpstreamTypeSvm, Endpoint: "http://sol1.localhost", Svm: &common.SvmUpstreamConfig{Cluster: "mainnet-beta"}},
			{Id: "sol2", Type: common.UpstreamTypeSvm, Endpoint: "http://sol2.localhost", Svm: &common.SvmUpstreamConfig{Cluster: "mainnet-beta"}},
		},
	}}, ssr, nil, nil, rlr, thirdparty.NewVendorsRegistry(), nil, nil)
	require.NoError(t, err)
	reg.Bootstrap(ctx)

	prj, err := reg.GetProject("svm_rooted_null_32014")
	require.NoError(t, err)
	nw, err := prj.GetNetwork(ctx, "svm:mainnet-beta")
	require.NoError(t, err)
	nw.PinUpstreamOrderForTest("sol1", "sol2")

	for _, u := range nw.upstreamsRegistry.GetNetworkUpstreams(ctx, nw.networkId) {
		require.Eventually(t, func() bool {
			return u.SvmStatePoller().FinalizedSlot() >= 1000
		}, 3*time.Second, 10*time.Millisecond)
	}

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"getBlock","params":[900,{"commitment":"finalized"}]}`))
	resp, err := nw.Forward(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, resp)
	defer resp.Release()

	assert.GreaterOrEqual(t, sol1Calls.Load(), int32(1))
	assert.GreaterOrEqual(t, sol2Calls.Load(), int32(2), "sol2 must be retried after -32014 even though sol1 returned null")
	assert.Equal(t, common.ResultPresent, resp.ResultPresence(ctx))
	jrr, jerr := resp.JsonRpcResponse(ctx)
	require.NoError(t, jerr)
	assert.Contains(t, string(jrr.GetResultBytes()), "hash900")
}

// TestResultPresence_ArbtraceReplayBlockTransactionsEmptySweepsToData verifies
// that arbtrace_replayBlockTransactions classifies as a block collection, so an
// unproven empty [] from rpc1 sweeps to rpc2 and returns its replay data.
func TestResultPresence_ArbtraceReplayBlockTransactionsEmptySweepsToData(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	var rpc1Calls, rpc2Calls atomic.Int32
	gock.New("http://rpc1.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			return strings.Contains(util.SafeReadBody(r), "arbtrace_replayBlockTransactions")
		}).
		Reply(200).
		Map(func(r *http.Response) *http.Response { rpc1Calls.Add(1); return r }).
		JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": []interface{}{}})
	gock.New("http://rpc2.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			return strings.Contains(util.SafeReadBody(r), "arbtrace_replayBlockTransactions")
		}).
		Reply(200).
		Map(func(r *http.Response) *http.Response { rpc2Calls.Add(1); return r }).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      1,
			"result":  []map[string]interface{}{{"transactionHash": "0xarb1", "output": "0x"}},
		})

	ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: "memory",
			Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
		},
	})
	require.NoError(t, err)
	rlr, err := upstream.NewRateLimitersRegistry(ctx, &common.RateLimiterConfig{}, &log.Logger)
	require.NoError(t, err)

	reg, err := NewProjectsRegistry(ctx, &log.Logger, []*common.ProjectConfig{{
		Id: "arbtrace_replay_sweep",
		Networks: []*common.NetworkConfig{{
			Architecture: common.ArchitectureEvm,
			Evm:          &common.EvmNetworkConfig{ChainId: 123},
		}},
		Upstreams: []*common.UpstreamConfig{
			{Id: "rpc1", Type: common.UpstreamTypeEvm, Endpoint: "http://rpc1.localhost", Evm: &common.EvmUpstreamConfig{ChainId: 123}},
			{Id: "rpc2", Type: common.UpstreamTypeEvm, Endpoint: "http://rpc2.localhost", Evm: &common.EvmUpstreamConfig{ChainId: 123}},
		},
	}}, ssr, nil, nil, rlr, thirdparty.NewVendorsRegistry(), nil, nil)
	require.NoError(t, err)
	reg.Bootstrap(ctx)

	prj, err := reg.GetProject("arbtrace_replay_sweep")
	require.NoError(t, err)
	nw, err := prj.GetNetwork(ctx, util.EvmNetworkId(123))
	require.NoError(t, err)
	nw.PinUpstreamOrderForTest("rpc1", "rpc2")

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"arbtrace_replayBlockTransactions","params":["0x10",["trace"]]}`))
	resp, err := nw.Forward(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, resp)
	defer resp.Release()

	assert.Equal(t, int32(1), rpc1Calls.Load(), "rpc1 must be tried first and return []")
	assert.Equal(t, int32(1), rpc2Calls.Load(), "rpc2 must be queried after rpc1 returned unproven []")
	assert.Equal(t, common.ResultPresent, resp.ResultPresence(ctx))
	jrr, jerr := resp.JsonRpcResponse(ctx)
	require.NoError(t, jerr)
	assert.Contains(t, string(jrr.GetResultBytes()), "0xarb1")
}

// TestResultPresence_CacheEmptyOnlyRejectsPreExistingScalarZero verifies that
// BOTH EvmJsonRpcCache.Get and SvmJsonRpcCache.Get enforce Empty=Only on reads,
// rejecting legacy scalar-zero entries ("0x0" / 0) that may already exist in
// durable storage from before ResultPresence.
func TestResultPresence_CacheEmptyOnlyRejectsPreExistingScalarZero(t *testing.T) {
	ctx := context.Background()

	t.Run("EvmEmptyOnlyRejectsScalarZero", func(t *testing.T) {
		conn, err := data.NewMemoryConnector(ctx, &log.Logger, "mem-evm-only", &common.MemoryConnectorConfig{
			MaxItems: 1000, MaxTotalSize: "10MB",
		})
		require.NoError(t, err)
		allowCfg := &common.CachePolicyConfig{Connector: "mem-evm-only", Network: "*", Method: "*", Finality: common.DataFinalityStateFinalized, Empty: common.CacheEmptyBehaviorAllow}
		require.NoError(t, allowCfg.SetDefaults())
		onlyCfg := &common.CachePolicyConfig{Connector: "mem-evm-only", Network: "*", Method: "*", Finality: common.DataFinalityStateFinalized, Empty: common.CacheEmptyBehaviorOnly}
		require.NoError(t, onlyCfg.SetDefaults())
		allowPolicy, err := data.NewCachePolicy(allowCfg, conn)
		require.NoError(t, err)
		onlyPolicy, err := data.NewCachePolicy(onlyCfg, conn)
		require.NoError(t, err)

		evmCache, err := evm.NewEvmJsonRpcCache(ctx, &log.Logger, &common.CacheConfig{})
		require.NoError(t, err)
		evmCache.SetPolicies([]*data.CachePolicy{allowPolicy})

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBalance","params":["0x0000000000000000000000000000000000000001","0x10"]}`))
		req.SetNetwork(&fakeEvmFinalityNetwork{finality: common.DataFinalityStateFinalized})
		resp := common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(
			common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`"0x0"`), nil),
		)
		require.NoError(t, evmCache.Set(ctx, req, resp))

		// Ristretto queues writes asynchronously; wait for visibility under Allow
		// before switching to Empty=Only so the Only guard is always exercised.
		require.Eventually(t, func() bool {
			hitAllow, gerr := evmCache.Get(ctx, req)
			if gerr != nil || hitAllow == nil {
				return false
			}
			hitAllow.Release()
			return true
		}, 2*time.Second, 5*time.Millisecond, "seeded EVM scalar zero must become visible under Allow")

		evmCache.SetPolicies([]*data.CachePolicy{onlyPolicy})
		hitOnly, err := evmCache.Get(ctx, req)
		require.NoError(t, err)
		assert.Nil(t, hitOnly, "empty: only must reject a pre-existing scalar zero \"0x0\" on read")
	})

	t.Run("SvmEmptyOnlyRejectsScalarZero", func(t *testing.T) {
		conn, err := data.NewMemoryConnector(ctx, &log.Logger, "mem-svm-only", &common.MemoryConnectorConfig{
			MaxItems: 1000, MaxTotalSize: "10MB",
		})
		require.NoError(t, err)
		allowCfg := &common.CachePolicyConfig{Connector: "mem-svm-only", Network: "*", Method: "*", Finality: common.DataFinalityStateFinalized, Empty: common.CacheEmptyBehaviorAllow}
		require.NoError(t, allowCfg.SetDefaults())
		onlyCfg := &common.CachePolicyConfig{Connector: "mem-svm-only", Network: "*", Method: "*", Finality: common.DataFinalityStateFinalized, Empty: common.CacheEmptyBehaviorOnly}
		require.NoError(t, onlyCfg.SetDefaults())
		allowPolicy, err := data.NewCachePolicy(allowCfg, conn)
		require.NoError(t, err)
		onlyPolicy, err := data.NewCachePolicy(onlyCfg, conn)
		require.NoError(t, err)

		svmCache, err := svm.NewSvmJsonRpcCache(ctx, &log.Logger, &common.CacheConfig{})
		require.NoError(t, err)
		svmCache.SetPolicies([]*data.CachePolicy{allowPolicy})

		net := &fakeSvmRootedNetwork{rootedSlot: 1000}
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"getBlockTime","params":[900]}`))
		req.SetNetwork(net)
		resp := common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(
			common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`0`), nil),
		)
		require.NoError(t, svmCache.Set(ctx, req, resp))

		require.Eventually(t, func() bool {
			hitAllow, gerr := svmCache.Get(ctx, req)
			if gerr != nil || hitAllow == nil {
				return false
			}
			hitAllow.Release()
			return true
		}, 2*time.Second, 5*time.Millisecond, "seeded SVM scalar zero must become visible under Allow")

		svmCache.SetPolicies([]*data.CachePolicy{onlyPolicy})
		hitOnly, err := svmCache.Get(ctx, req)
		require.NoError(t, err)
		assert.Nil(t, hitOnly, "SVM empty: only must reject a pre-existing scalar zero 0 on read")
	})
}

// TestResultPresence_RangeNullNormalizationDoesNotBlockOnSlowCacheWrite verifies
// that PreparedProject.Forward normalizing a final eth_getLogs JSON null to []
// does NOT wait synchronously on a slow background cache-set goroutine holding
// the original response via pendingOps.
func TestResultPresence_RangeNullNormalizationDoesNotBlockOnSlowCacheWrite(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	gock.New("http://rpc1.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "eth_getLogs") }).
		Reply(200).
		JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": nil})

	cacheCfg := &common.CacheConfig{
		Connectors: []*common.ConnectorConfig{{
			Id:     "slow-mock",
			Driver: "mock",
			Mock: &common.MockConnectorConfig{
				MemoryConnectorConfig: common.MemoryConnectorConfig{
					MaxItems: 10_000, MaxTotalSize: "10MB",
				},
				SetDelay: 2 * time.Second,
			},
		}},
		Policies: []*common.CachePolicyConfig{{
			Network:   "*",
			Method:    "*",
			Finality:  common.DataFinalityStateFinalized,
			Empty:     common.CacheEmptyBehaviorAllow,
			TTL:       common.FixedDuration(5 * time.Minute),
			Connector: "slow-mock",
		}},
	}
	require.NoError(t, cacheCfg.SetDefaults())

	ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: "memory",
			Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
		},
	})
	require.NoError(t, err)
	rlr, err := upstream.NewRateLimitersRegistry(ctx, &common.RateLimiterConfig{}, &log.Logger)
	require.NoError(t, err)

	reg, err := NewProjectsRegistry(ctx, &log.Logger, []*common.ProjectConfig{{
		Id: "range_null_async_cache",
		Networks: []*common.NetworkConfig{{
			Architecture: common.ArchitectureEvm,
			Evm:          &common.EvmNetworkConfig{ChainId: 123},
		}},
		Upstreams: []*common.UpstreamConfig{{
			Id:       "rpc1",
			Type:     common.UpstreamTypeEvm,
			Endpoint: "http://rpc1.localhost",
			Evm: &common.EvmUpstreamConfig{
				ChainId:             123,
				StatePollerInterval: common.Duration(200 * time.Millisecond),
				StatePollerDebounce: common.Duration(50 * time.Millisecond),
			},
		}},
	}}, ssr, nil, nil, rlr, thirdparty.NewVendorsRegistry(), nil, nil)
	require.NoError(t, err)
	reg.Bootstrap(ctx)

	prj, err := reg.GetProject("range_null_async_cache")
	require.NoError(t, err)
	nw, err := prj.GetNetwork(ctx, util.EvmNetworkId(123))
	require.NoError(t, err)

	slowCache, err := evm.NewEvmJsonRpcCache(ctx, &log.Logger, cacheCfg)
	require.NoError(t, err)
	nw.cacheDal = slowCache.WithProjectId("range_null_async_cache")

	for _, u := range nw.upstreamsRegistry.GetNetworkUpstreams(ctx, nw.networkId) {
		require.Eventually(t, func() bool {
			return u.EvmStatePoller().FinalizedBlock() > 0x10
		}, 3*time.Second, 10*time.Millisecond)
	}

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x10","toBlock":"0x10"}]}`))
	start := time.Now()
	resp, err := prj.Forward(ctx, util.EvmNetworkId(123), req)
	elapsed := time.Since(start)
	require.NoError(t, err)
	require.NotNil(t, resp)
	defer resp.Release()

	assert.Less(t, elapsed, 800*time.Millisecond, "null -> [] range normalization must not block on slow 2s background cache write")
	jrr, jerr := resp.JsonRpcResponse(ctx)
	require.NoError(t, jerr)
	assert.Equal(t, "[]", string(jrr.GetResultBytes()))
}

// TestResultPresence_ShadowPrimaryInfraErrorVsRevertNotMismatch verifies that
// when the primary fails with a non-revert infrastructure error (e.g. HTTP 503)
// and the shadow returns an execution revert, shadow telemetry records the
// error -> error presence transition WITHOUT counting a result-vs-revert mismatch.
func TestResultPresence_ShadowPrimaryInfraErrorVsRevertNotMismatch(t *testing.T) {
	const shadowId = "shadow-infra-vs-revert"
	f := newShadowCmpFixture(t, "shadow_infra_vs_revert", nil, &common.UpstreamConfig{
		Id:       shadowId,
		Endpoint: "http://rpc2.localhost",
	})

	gock.New("http://rpc1.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), `"method":"eth_call"`) }).
		Reply(503).
		BodyString("primary unavailable")
	gock.New("http://rpc2.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), `"method":"eth_call"`) }).
		Reply(200).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      1,
			"error":   map[string]interface{}{"code": 3, "message": "execution reverted"},
		})

	beforeOut := shadowCmpOutcomes(shadowId, "eth_call")
	transErrErr := map[string]string{
		"upstream":         shadowId,
		"category":         "eth_call",
		"primary_presence": "error",
		"shadow_presence":  "error",
	}
	beforeTrans := shadowCmpCount(telemetry.MetricShadowPresenceTransitionTotal, transErrErr)

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001","data":"0x"},"0x10"]}`))
	_, err := f.prj.Forward(f.ctx, util.EvmNetworkId(123), req)
	require.Error(t, err)

	require.Eventually(t, func() bool {
		return shadowCmpCount(telemetry.MetricShadowPresenceTransitionTotal, transErrErr)-beforeTrans >= 1.0
	}, 2*time.Second, 10*time.Millisecond, "primary 503 vs shadow revert must record error -> error transition")

	afterOut := shadowCmpOutcomes(shadowId, "eth_call")
	assert.Equal(t, beforeOut.mismatch, afterOut.mismatch, "primary 503 vs shadow revert must NOT increment result-vs-revert mismatch counter")
	assert.Equal(t, beforeOut.identical, afterOut.identical, "primary 503 vs shadow revert must NOT increment identical counter")
}

// TestResultPresence_CatchUpDelaySurvivesRankedRelease verifies that when round 1
// retains [] (ResultEmptySet) and round 2 returns null (ResultAbsent, which is
// outranked and released by pickHigherRankedResponse), runRetry computes
// EmptyResultDelay BEFORE releasing round 2's null instead of falling back to
// 0ms ordinary retry backoff.
func TestResultPresence_CatchUpDelaySurvivesRankedRelease(t *testing.T) {
	exec := &networkExecutor{
		cfg: &common.FailsafeConfig{
			Retry: &common.RetryPolicyConfig{
				MaxAttempts:            3,
				EmptyResultMaxAttempts: 3,
				Delay:                  0,
				EmptyResultDelay:       common.Duration(70 * time.Millisecond),
			},
		},
	}

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockReceipts","params":["0x10"]}`))
	req.SetNetwork(&fakeEvmFinalityNetwork{finality: common.DataFinalityStateUnfinalized})
	req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})

	var attempt atomic.Int32
	var t2, t3 time.Time
	resp, err := exec.runRetry(context.Background(), req, func(rctx context.Context, _ int) (*common.NormalizedResponse, error) {
		n := attempt.Add(1)
		switch n {
		case 1:
			r1 := common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(
				common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`[]`), nil))
			req.SetLastValidResponse(rctx, r1)
			return r1, nil
		case 2:
			t2 = time.Now()
			r2 := common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(
				common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`null`), nil))
			req.SetLastValidResponse(rctx, r2)
			return r2, nil
		default:
			t3 = time.Now()
			r3 := common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(
				common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`[{"transactionHash":"0xok"}]`), nil))
			req.SetLastValidResponse(rctx, r3)
			return r3, nil
		}
	}, &common.SlotPace{}, nil)

	require.NoError(t, err)
	require.NotNil(t, resp)
	defer resp.Release()
	assert.Equal(t, int32(3), attempt.Load())
	assert.Equal(t, common.ResultPresent, resp.ResultPresence(context.Background()))
	assert.GreaterOrEqual(t, t3.Sub(t2), 50*time.Millisecond,
		"round 2 (null outranked by round 1 []) must still wait EmptyResultDelay before round 3")
}

// TestResultPresence_HedgeDoesNotCancelBroadcastOnMalformedAck verifies that
// runHedge does not accept a malformed eth_sendRawTransaction reply ("0x0") as
// a hedge winner and cancel a sibling leg that delivers the real 32-byte tx hash.
func TestResultPresence_HedgeDoesNotCancelBroadcastOnMalformedAck(t *testing.T) {
	exec := &networkExecutor{
		cfg: &common.FailsafeConfig{
			Hedge: &common.HedgePolicyConfig{
				MaxCount: 1,
				Delay:    common.NewStaticDuration(15 * time.Millisecond),
			},
		},
	}

	validHash := `"0xabcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"`
	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["0xdead"]}`))

	var call atomic.Int32
	resp, err := exec.runHedge(context.Background(), req, func(hctx context.Context, r *common.NormalizedRequest) (*common.NormalizedResponse, error) {
		n := call.Add(1)
		if n == 1 {
			// Leg 1 returns malformed "0x0" quickly (before leg 2 finishes).
			return common.NewNormalizedResponse().WithRequest(r).WithJsonRpcResponse(
				common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`"0x0"`), nil),
			), nil
		}
		select {
		case <-time.After(35 * time.Millisecond):
			return common.NewNormalizedResponse().WithRequest(r).WithJsonRpcResponse(
				common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(validHash), nil),
			), nil
		case <-hctx.Done():
			return nil, hctx.Err()
		}
	}, true, &common.SlotPace{}, 0, false)

	require.NoError(t, err)
	require.NotNil(t, resp)
	defer resp.Release()
	jrr, jerr := resp.JsonRpcResponse(context.Background())
	require.NoError(t, jerr)
	assert.Equal(t, validHash, string(jrr.GetResultBytes()),
		"malformed \"0x0\" broadcast ack must NOT cancel sibling hedge leg delivering valid tx hash")
}

// TestResultPresence_StaticRangeErrorPreservedThroughProjectForward verifies
// that a configured staticResponses JSON-RPC error envelope for eth_getLogs,
// trace_filter, or arbtrace_filter is preserved intact through
// PreparedProject.Forward instead of being rewritten to `[]` by
// NormalizeRangeAbsentResponse.
func TestResultPresence_StaticRangeErrorPreservedThroughProjectForward(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rangeParams := []interface{}{map[string]interface{}{"fromBlock": "0x1", "toBlock": "0x2"}}

	ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: "memory",
			Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
		},
	})
	require.NoError(t, err)
	rlr, err := upstream.NewRateLimitersRegistry(ctx, &common.RateLimiterConfig{}, &log.Logger)
	require.NoError(t, err)

	rate := 1.0
	gock.New("http://rpc2.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			b := util.SafeReadBody(r)
			return strings.Contains(b, "eth_getLogs") || strings.Contains(b, "trace_filter") || strings.Contains(b, "arbtrace_filter")
		}).
		Reply(200).
		JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": []interface{}{map[string]interface{}{"logIndex": "0x0"}}})

	reg, err := NewProjectsRegistry(ctx, &log.Logger, []*common.ProjectConfig{{
		Id: "static_range_error",
		Networks: []*common.NetworkConfig{{
			Architecture: common.ArchitectureEvm,
			Evm:          &common.EvmNetworkConfig{ChainId: 123},
			StaticResponses: []*common.StaticResponseConfig{
				{
					Method: "eth_getLogs",
					Params: rangeParams,
					Response: &common.StaticResponseBodyConfig{
						Error: &common.StaticResponseErrorConfig{
							Code:    -32000,
							Message: "eth_getLogs disabled by static rule",
						},
					},
				},
				{
					Method: "trace_filter",
					Params: rangeParams,
					Response: &common.StaticResponseBodyConfig{
						Error: &common.StaticResponseErrorConfig{
							Code:    -32000,
							Message: "trace_filter disabled by static rule",
						},
					},
				},
				{
					Method: "arbtrace_filter",
					Params: rangeParams,
					Response: &common.StaticResponseBodyConfig{
						Error: &common.StaticResponseErrorConfig{
							Code:    -32000,
							Message: "arbtrace_filter disabled by static rule",
						},
					},
				},
			},
		}},
		Upstreams: []*common.UpstreamConfig{
			{
				Id:       "rpc1",
				Type:     common.UpstreamTypeEvm,
				Endpoint: "http://rpc1.localhost",
				Evm:      &common.EvmUpstreamConfig{ChainId: 123},
			},
			{
				Id:       "shadow-static-range",
				Type:     common.UpstreamTypeEvm,
				Endpoint: "http://rpc2.localhost",
				Evm: &common.EvmUpstreamConfig{
					ChainId:             123,
					StatePollerInterval: common.Duration(200 * time.Millisecond),
					StatePollerDebounce: common.Duration(50 * time.Millisecond),
				},
				Shadow: &common.ShadowUpstreamConfig{Enabled: true, SampleRate: &rate},
			},
		},
	}}, ssr, nil, nil, rlr, thirdparty.NewVendorsRegistry(), nil, nil)
	require.NoError(t, err)
	reg.Bootstrap(ctx)

	prj, err := reg.GetProject("static_range_error")
	require.NoError(t, err)
	nw, err := prj.GetNetwork(ctx, util.EvmNetworkId(123))
	require.NoError(t, err)
	for _, su := range nw.ShadowUpstreams() {
		require.Eventually(t, func() bool {
			return su.EvmStatePoller().LatestBlock() >= 2
		}, 3*time.Second, 10*time.Millisecond)
	}

	for _, tc := range []struct {
		method  string
		body    string
		wantMsg string
	}{
		{
			method:  "eth_getLogs",
			body:    `{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x1","toBlock":"0x2"}]}`,
			wantMsg: "eth_getLogs disabled by static rule",
		},
		{
			method:  "trace_filter",
			body:    `{"jsonrpc":"2.0","id":2,"method":"trace_filter","params":[{"fromBlock":"0x1","toBlock":"0x2"}]}`,
			wantMsg: "trace_filter disabled by static rule",
		},
		{
			method:  "arbtrace_filter",
			body:    `{"jsonrpc":"2.0","id":3,"method":"arbtrace_filter","params":[{"fromBlock":"0x1","toBlock":"0x2"}]}`,
			wantMsg: "arbtrace_filter disabled by static rule",
		},
	} {
		t.Run(tc.method, func(t *testing.T) {
			beforeErrToPresent := shadowCmpCount(telemetry.MetricShadowPresenceTransitionTotal, map[string]string{
				"upstream": "shadow-static-range", "category": tc.method,
				"primary_presence": "error", "shadow_presence": "present",
			})
			beforeAbsentToPresent := shadowCmpCount(telemetry.MetricShadowPresenceTransitionTotal, map[string]string{
				"upstream": "shadow-static-range", "category": tc.method,
				"primary_presence": "absent", "shadow_presence": "present",
			})

			req := common.NewNormalizedRequest([]byte(tc.body))
			resp, fwdErr := prj.Forward(ctx, nw.Id(), req)
			require.NoError(t, fwdErr)
			require.NotNil(t, resp)
			defer resp.Release()

			jrr, jerr := resp.JsonRpcResponse(ctx)
			require.NoError(t, jerr)
			require.NotNil(t, jrr.Error, "static JSON-RPC error envelope for %s must not be rewritten to []", tc.method)
			assert.Equal(t, -32000, jrr.Error.Code)
			assert.Equal(t, tc.wantMsg, jrr.Error.Message)

			require.Eventually(t, func() bool {
				return shadowCmpCount(telemetry.MetricShadowPresenceTransitionTotal, map[string]string{
					"upstream": "shadow-static-range", "category": tc.method,
					"primary_presence": "error", "shadow_presence": "present",
				}) >= beforeErrToPresent+1
			}, 2*time.Second, 10*time.Millisecond, "static JSON-RPC error envelope must emit primary_presence=error transition")
			assert.Equal(t, beforeAbsentToPresent, shadowCmpCount(telemetry.MetricShadowPresenceTransitionTotal, map[string]string{
				"upstream": "shadow-static-range", "category": tc.method,
				"primary_presence": "absent", "shadow_presence": "present",
			}), "static JSON-RPC error envelope must NOT be classified as absent in shadow transition telemetry")
		})
	}
}

// TestResultPresence_NonConsensusBroadcastSweepSkipsMalformedAck verifies that
// on a network with NO consensus and NO hedging, a malformed eth_sendRawTransaction
// acknowledgment (e.g. "0x0") neither stops the sweep nor gets saved as a
// successful fallback: the sweep continues to a peer that returns a valid hash,
// or fails cleanly when no peer returns a valid acknowledgment.
func TestResultPresence_NonConsensusBroadcastSweepSkipsMalformedAck(t *testing.T) {
	validHash := "0xabcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"

	t.Run("MalformedFirstValidSecond", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var u1Calls, u2Calls atomic.Int32
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "eth_sendRawTransaction") }).
			Reply(200).
			Map(func(r *http.Response) *http.Response { u1Calls.Add(1); return r }).
			JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": "0x0"})

		gock.New("http://rpc2.localhost").
			Post("").
			Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "eth_sendRawTransaction") }).
			Reply(200).
			Map(func(r *http.Response) *http.Response { u2Calls.Add(1); return r }).
			JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": validHash})

		nw := setupTestNetworkWithRetryConfig(t, ctx, nil, nil)
		nw.PinUpstreamOrderForTest("rpc1", "rpc2")

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["0xdead"]}`))
		resp, err := nw.Forward(ctx, req)
		require.NoError(t, err)
		require.NotNil(t, resp)
		defer resp.Release()

		jrr, jerr := resp.JsonRpcResponse(ctx)
		require.NoError(t, jerr)
		assert.Equal(t, `"`+validHash+`"`, string(jrr.GetResultBytes()),
			"sweep must reject malformed \"0x0\" and return the valid 32-byte tx hash from rpc2")
		assert.Equal(t, int32(1), u1Calls.Load())
		assert.Equal(t, int32(1), u2Calls.Load())
	})

	t.Run("MalformedFirstPeerErrorSecondDoesNotFallbackToMalformed", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "eth_sendRawTransaction") }).
			Reply(200).
			JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": "0x0"})

		gock.New("http://rpc2.localhost").
			Post("").
			Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "eth_sendRawTransaction") }).
			Reply(503).
			BodyString("service unavailable")

		nw := setupTestNetworkWithRetryConfig(t, ctx, nil, nil)
		nw.PinUpstreamOrderForTest("rpc1", "rpc2")

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["0xdead"]}`))
		resp, err := nw.Forward(ctx, req)
		require.Error(t, err, "malformed \"0x0\" broadcast ack must NOT be returned as a fallback success when rpc2 fails")
		assert.Nil(t, resp)
	})
}

// TestResultPresence_SkipConsensusFinalizedEmptyDoesNotRetry verifies that a
// finalized read carrying X-ERPC-Skip-Consensus: true uses the non-consensus
// retry/sweep fast path: a finalized empty sweep returns after a single sweep
// without sleeping for a second empty-result retry, while a mixed null+503
// sweep still recovers via the retryable peer error.
func TestResultPresence_SkipConsensusFinalizedEmptyDoesNotRetry(t *testing.T) {
	t.Run("FinalizedEmptySingleSweepWithSkipConsensus", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var u1Calls, u2Calls atomic.Int32
		gock.New("http://rpc1.localhost").
			Post("").
			Persist().
			Filter(func(r *http.Request) bool {
				return strings.Contains(util.SafeReadBody(r), "eth_getBlockByNumber") && strings.Contains(util.SafeReadBody(r), "0x10")
			}).
			Reply(200).
			Map(func(r *http.Response) *http.Response { u1Calls.Add(1); return r }).
			JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": nil})

		gock.New("http://rpc2.localhost").
			Post("").
			Persist().
			Filter(func(r *http.Request) bool {
				return strings.Contains(util.SafeReadBody(r), "eth_getBlockByNumber") && strings.Contains(util.SafeReadBody(r), "0x10")
			}).
			Reply(200).
			Map(func(r *http.Response) *http.Response { u2Calls.Add(1); return r }).
			JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": nil})

		ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
			Connector: &common.ConnectorConfig{
				Driver: "memory",
				Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
			},
		})
		require.NoError(t, err)
		rlr, err := upstream.NewRateLimitersRegistry(ctx, &common.RateLimiterConfig{}, &log.Logger)
		require.NoError(t, err)
		reg, err := NewProjectsRegistry(ctx, &log.Logger, []*common.ProjectConfig{{
			Id: "skip_consensus_finalized_empty",
			Networks: []*common.NetworkConfig{{
				Architecture: common.ArchitectureEvm,
				Evm:          &common.EvmNetworkConfig{ChainId: 123},
				DirectiveDefaults: &common.DirectiveDefaultsConfig{
					RetryEmpty: util.BoolPtr(true),
				},
				Failsafe: []*common.FailsafeConfig{{
					Consensus: &common.ConsensusPolicyConfig{
						MaxParticipants:    2,
						AgreementThreshold: 2,
					},
					Retry: &common.RetryPolicyConfig{
						MaxAttempts:      3,
						Delay:            common.Duration(10 * time.Millisecond),
						EmptyResultDelay: common.Duration(500 * time.Millisecond),
					},
				}},
			}},
			Upstreams: []*common.UpstreamConfig{
				{
					Id: "rpc1", Type: common.UpstreamTypeEvm, Endpoint: "http://rpc1.localhost",
					Evm: &common.EvmUpstreamConfig{
						ChainId:             123,
						StatePollerInterval: common.Duration(200 * time.Millisecond),
						StatePollerDebounce: common.Duration(50 * time.Millisecond),
					},
				},
				{
					Id: "rpc2", Type: common.UpstreamTypeEvm, Endpoint: "http://rpc2.localhost",
					Evm: &common.EvmUpstreamConfig{
						ChainId:             123,
						StatePollerInterval: common.Duration(200 * time.Millisecond),
						StatePollerDebounce: common.Duration(50 * time.Millisecond),
					},
				},
			},
		}}, ssr, nil, nil, rlr, thirdparty.NewVendorsRegistry(), nil, nil)
		require.NoError(t, err)
		reg.Bootstrap(ctx)
		prj, err := reg.GetProject("skip_consensus_finalized_empty")
		require.NoError(t, err)
		nw, err := prj.GetNetwork(ctx, util.EvmNetworkId(123))
		require.NoError(t, err)
		nw.PinUpstreamOrderForTest("rpc1", "rpc2")

		for _, u := range nw.upstreamsRegistry.GetNetworkUpstreams(ctx, nw.networkId) {
			require.Eventually(t, func() bool {
				return u.EvmStatePoller().FinalizedBlock() > 0x10
			}, 3*time.Second, 10*time.Millisecond)
		}

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["0x10",false]}`))
		req.SetDirectives(&common.RequestDirectives{RetryEmpty: true, SkipConsensus: true})

		start := time.Now()
		resp, err := nw.Forward(ctx, req)
		elapsed := time.Since(start)
		require.NoError(t, err)
		require.NotNil(t, resp)
		defer resp.Release()

		assert.Equal(t, int32(1), u1Calls.Load(), "finalized skip-consensus empty read must not run a second sweep on rpc1")
		assert.Equal(t, int32(1), u2Calls.Load(), "finalized skip-consensus empty read must not run a second sweep on rpc2")
		assert.Less(t, elapsed, 400*time.Millisecond, "must not sleep EmptyResultDelay for finalized skip-consensus empty sweep")
	})
}

// TestResultPresence_PointObjectScalarPlaceholderSweepsToValidObject verifies
// that a scalar placeholder such as "0x" returned for a strict object-returning
// lookup (eth_getTransactionByBlockNumberAndIndex) classifies as ResultAbsent
// and continues sweeping until another upstream returns the transaction object.
func TestResultPresence_PointObjectScalarPlaceholderSweepsToValidObject(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var u1Calls, u2Calls atomic.Int32
	gock.New("http://rpc1.localhost").
		Post("").
		Filter(func(r *http.Request) bool {
			return strings.Contains(util.SafeReadBody(r), "eth_getTransactionByBlockNumberAndIndex")
		}).
		Reply(200).
		Map(func(r *http.Response) *http.Response { u1Calls.Add(1); return r }).
		JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": "0x"})

	gock.New("http://rpc2.localhost").
		Post("").
		Filter(func(r *http.Request) bool {
			return strings.Contains(util.SafeReadBody(r), "eth_getTransactionByBlockNumberAndIndex")
		}).
		Reply(200).
		Map(func(r *http.Response) *http.Response { u2Calls.Add(1); return r }).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      1,
			"result":  map[string]interface{}{"hash": "0xabcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890", "blockNumber": "0x10"},
		})

	nw := setupTestNetworkWithRetryConfig(t, ctx, &common.DirectiveDefaultsConfig{RetryEmpty: util.BoolPtr(true)}, nil)
	nw.PinUpstreamOrderForTest("rpc1", "rpc2")

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionByBlockNumberAndIndex","params":["0x10","0x0"]}`))
	resp, err := nw.Forward(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, resp)
	defer resp.Release()

	assert.Equal(t, int32(1), u1Calls.Load())
	assert.Equal(t, int32(1), u2Calls.Load())
	assert.Equal(t, common.ResultPresent, resp.ResultPresence(ctx))
	jrr, jerr := resp.JsonRpcResponse(ctx)
	require.NoError(t, jerr)
	hash, perr := jrr.PeekStringByPath(ctx, "hash")
	require.NoError(t, perr)
	assert.Equal(t, "0xabcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890", hash)
}

// TestResultPresence_SharedConnectorMixedEmptyPolicies verifies that when one
// shared cache connector has BOTH an `empty: only` policy (first) and an
// `empty: ignore` policy (second), reads evaluate all eligible matching policies
// for that connector so both present and absent cached entries hit cleanly.
func TestResultPresence_SharedConnectorMixedEmptyPolicies(t *testing.T) {
	t.Run("EvmSharedConnectorOnlyThenIgnore", func(t *testing.T) {
		ctx := context.Background()
		cfg := &common.CacheConfig{
			Connectors: []*common.ConnectorConfig{{
				Id:     "shared-mem",
				Driver: "memory",
				Memory: &common.MemoryConnectorConfig{MaxItems: 10_000, MaxTotalSize: "10MB"},
			}},
			Policies: []*common.CachePolicyConfig{
				{
					Network:   "*",
					Method:    "*",
					Finality:  common.DataFinalityStateFinalized,
					Empty:     common.CacheEmptyBehaviorOnly,
					TTL:       common.FixedDuration(5 * time.Minute),
					Connector: "shared-mem",
				},
				{
					Network:   "*",
					Method:    "*",
					Finality:  common.DataFinalityStateFinalized,
					Empty:     common.CacheEmptyBehaviorIgnore,
					TTL:       common.FixedDuration(5 * time.Minute),
					Connector: "shared-mem",
				},
			},
		}
		require.NoError(t, cfg.SetDefaults())
		cache, err := evm.NewEvmJsonRpcCache(ctx, &log.Logger, cfg)
		require.NoError(t, err)

		// 1. Write a present block response (admitted by policy 2: empty=ignore).
		evmNet := &fakeEvmFinalityNetwork{finality: common.DataFinalityStateFinalized}
		reqPresent := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["0x10",false]}`))
		reqPresent.SetNetwork(evmNet)
		respPresent := common.NewNormalizedResponse().WithRequest(reqPresent).WithJsonRpcResponse(
			common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`{"number":"0x10","hash":"0x1111111111111111111111111111111111111111111111111111111111111111"}`), nil),
		)
		require.NoError(t, cache.Set(ctx, reqPresent, respPresent))

		// 2. Write an absent null response (admitted by policy 1: empty=only).
		reqAbsent := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":2,"method":"eth_getBlockByNumber","params":["0x11",false]}`))
		reqAbsent.SetNetwork(evmNet)
		respAbsent := common.NewNormalizedResponse().WithRequest(reqAbsent).WithJsonRpcResponse(
			common.MustNewJsonRpcResponseFromBytes([]byte(`2`), []byte(`null`), nil),
		)
		require.NoError(t, cache.Set(ctx, reqAbsent, respAbsent))

		// Both must hit cleanly despite policy 1 being empty=only and policy 2 being empty=ignore.
		require.Eventually(t, func() bool {
			got, gerr := cache.Get(ctx, reqPresent)
			return gerr == nil && got != nil && got.ResultPresence(ctx) == common.ResultPresent
		}, 2*time.Second, 10*time.Millisecond, "present entry written by policy 2 (empty: ignore) must hit when policy 1 (empty: only) precedes it on the same connector")

		require.Eventually(t, func() bool {
			got, gerr := cache.Get(ctx, reqAbsent)
			return gerr == nil && got != nil && got.ResultPresence(ctx) == common.ResultAbsent
		}, 2*time.Second, 10*time.Millisecond, "absent entry written by policy 1 (empty: only) must hit on the shared connector")
	})

	t.Run("SvmSharedConnectorOnlyThenIgnore", func(t *testing.T) {
		ctx := context.Background()
		cfg := &common.CacheConfig{
			Connectors: []*common.ConnectorConfig{{
				Id:     "shared-svm-mem",
				Driver: "memory",
				Memory: &common.MemoryConnectorConfig{MaxItems: 10_000, MaxTotalSize: "10MB"},
			}},
			Policies: []*common.CachePolicyConfig{
				{
					Network:   "*",
					Method:    "*",
					Finality:  common.DataFinalityStateFinalized,
					Empty:     common.CacheEmptyBehaviorOnly,
					TTL:       common.FixedDuration(5 * time.Minute),
					Connector: "shared-svm-mem",
				},
				{
					Network:   "*",
					Method:    "*",
					Finality:  common.DataFinalityStateFinalized,
					Empty:     common.CacheEmptyBehaviorIgnore,
					TTL:       common.FixedDuration(5 * time.Minute),
					Connector: "shared-svm-mem",
				},
			},
		}
		require.NoError(t, cfg.SetDefaults())
		cache, err := svm.NewSvmJsonRpcCache(ctx, &log.Logger, cfg)
		require.NoError(t, err)

		svmNet := &fakeSvmRootedNetwork{rootedSlot: 1000}
		reqPresent := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"getBlockTime","params":[100]}`))
		reqPresent.SetNetwork(svmNet)
		respPresent := common.NewNormalizedResponse().WithRequest(reqPresent).WithJsonRpcResponse(
			common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`1700000100`), nil),
		)
		require.NoError(t, cache.Set(ctx, reqPresent, respPresent))

		reqAbsent := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":2,"method":"getBlockTime","params":[101]}`))
		reqAbsent.SetNetwork(svmNet)
		respAbsent := common.NewNormalizedResponse().WithRequest(reqAbsent).WithJsonRpcResponse(
			common.MustNewJsonRpcResponseFromBytes([]byte(`2`), []byte(`null`), nil),
		)
		require.NoError(t, cache.Set(ctx, reqAbsent, respAbsent))

		require.Eventually(t, func() bool {
			got, gerr := cache.Get(ctx, reqPresent)
			return gerr == nil && got != nil && got.ResultPresence(ctx) == common.ResultPresent
		}, 2*time.Second, 10*time.Millisecond, "SVM present entry must hit when empty:only precedes empty:ignore on shared connector")

		require.Eventually(t, func() bool {
			got, gerr := cache.Get(ctx, reqAbsent)
			return gerr == nil && got != nil && got.ResultPresence(ctx) == common.ResultAbsent
		}, 2*time.Second, 10*time.Millisecond, "SVM absent entry must hit on shared connector")
	})
}

// TestResultPresence_ShadowSkipsStatefulFilterMethodsOnPrimaryError verifies
// that connection-scoped stateful filter methods (eth_uninstallFilter,
// eth_getFilterChanges) configured as stateful in network method defaults are
// never selected for shadow replay, even after a dispatched primary error.
func TestResultPresence_ShadowSkipsStatefulFilterMethodsOnPrimaryError(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var shadowCalls atomic.Int32
	gock.New("http://rpc1.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			b := util.SafeReadBody(r)
			return strings.Contains(b, "eth_uninstallFilter") || strings.Contains(b, "eth_getFilterChanges")
		}).
		Reply(503).
		BodyString("primary backend timeout")

	gock.New("http://rpc2.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			b := util.SafeReadBody(r)
			return strings.Contains(b, "eth_uninstallFilter") || strings.Contains(b, "eth_getFilterChanges")
		}).
		Reply(200).
		Map(func(r *http.Response) *http.Response { shadowCalls.Add(1); return r }).
		JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": true})

	ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: "memory",
			Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
		},
	})
	require.NoError(t, err)
	rlr, err := upstream.NewRateLimitersRegistry(ctx, &common.RateLimiterConfig{}, &log.Logger)
	require.NoError(t, err)

	rate := 1.0
	reg, err := NewProjectsRegistry(ctx, &log.Logger, []*common.ProjectConfig{{
		Id: "shadow_stateful_guard",
		Networks: []*common.NetworkConfig{{
			Architecture: common.ArchitectureEvm,
			Evm:          &common.EvmNetworkConfig{ChainId: 123},
		}},
		Upstreams: []*common.UpstreamConfig{
			{
				Id:       "primary1",
				Type:     common.UpstreamTypeEvm,
				Endpoint: "http://rpc1.localhost",
				Evm:      &common.EvmUpstreamConfig{ChainId: 123},
			},
			{
				Id:       "shadow1",
				Type:     common.UpstreamTypeEvm,
				Endpoint: "http://rpc2.localhost",
				Evm:      &common.EvmUpstreamConfig{ChainId: 123},
				Shadow:   &common.ShadowUpstreamConfig{Enabled: true, SampleRate: &rate},
			},
		},
	}}, ssr, nil, nil, rlr, thirdparty.NewVendorsRegistry(), nil, nil)
	require.NoError(t, err)
	reg.Bootstrap(ctx)

	prj, err := reg.GetProject("shadow_stateful_guard")
	require.NoError(t, err)
	nw, err := prj.GetNetwork(ctx, util.EvmNetworkId(123))
	require.NoError(t, err)

	for _, tc := range []struct {
		method string
		body   string
	}{
		{"eth_uninstallFilter", `{"jsonrpc":"2.0","id":1,"method":"eth_uninstallFilter","params":["0x1"]}`},
		{"eth_getFilterChanges", `{"jsonrpc":"2.0","id":2,"method":"eth_getFilterChanges","params":["0x1"]}`},
	} {
		t.Run(tc.method, func(t *testing.T) {
			assert.Empty(t, prj.shadowTargets(nw, nil, tc.method, nw.ShadowUpstreams()),
				"%s is stateful and must never be targeted for shadow mirroring", tc.method)

			req := common.NewNormalizedRequest([]byte(tc.body))
			_, fwdErr := prj.Forward(ctx, nw.Id(), req)
			require.Error(t, fwdErr)
			time.Sleep(50 * time.Millisecond)
			assert.Equal(t, int32(0), shadowCalls.Load(),
				"stateful method %s must not be mirrored to shadow upstream on primary error", tc.method)
		})
	}
}

// TestResultPresence_SvmBroadcastSweepsOnMalformedAck verifies that Solana
// sendTransaction matches EVM eth_sendRawTransaction: a malformed broadcast
// acknowledgment (short base58) is rejected as ErrEndpointContentValidation
// and sweeps to a healthy peer returning a protocol-valid 64-byte signature.
func TestResultPresence_SvmBroadcastSweepsOnMalformedAck(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForSvmStatePoller("sol1.localhost", 1000, 990)
	util.SetupMocksForSvmStatePoller("sol2.localhost", 1000, 990)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const shortBase58 = "5VERv8NMvzbJMEkV8xnrLkEaWRtSz9CosKDYjCJj"
	const validSig = "5VERv8NMvzbJMEkV8xnrLkEaWRtSz9CosKDYjCJjBRnbJLgp8uirBgmQpjKhoR4tjF3ZpRzrFmBV6UjKdiSZkQUW"

	var sol1Calls, sol2Calls atomic.Int32
	gock.New("http://sol1.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "sendTransaction") }).
		Reply(200).
		Map(func(r *http.Response) *http.Response { sol1Calls.Add(1); return r }).
		JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": shortBase58})

	gock.New("http://sol2.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "sendTransaction") }).
		Reply(200).
		Map(func(r *http.Response) *http.Response { sol2Calls.Add(1); return r }).
		JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": validSig})

	ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: "memory",
			Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
		},
	})
	require.NoError(t, err)
	rlr, err := upstream.NewRateLimitersRegistry(ctx, &common.RateLimiterConfig{}, &log.Logger)
	require.NoError(t, err)

	reg, err := NewProjectsRegistry(ctx, &log.Logger, []*common.ProjectConfig{{
		Id: "svm_sweep_malformed",
		Networks: []*common.NetworkConfig{{
			Architecture: common.ArchitectureSvm,
			Svm:          &common.SvmNetworkConfig{Cluster: "mainnet-beta"},
			Failsafe: []*common.FailsafeConfig{{
				Retry: &common.RetryPolicyConfig{MaxAttempts: 3, Delay: common.Duration(5 * time.Millisecond)},
			}},
		}},
		Upstreams: []*common.UpstreamConfig{
			{Id: "sol1", Type: common.UpstreamTypeSvm, Endpoint: "http://sol1.localhost", Svm: &common.SvmUpstreamConfig{Cluster: "mainnet-beta"}},
			{Id: "sol2", Type: common.UpstreamTypeSvm, Endpoint: "http://sol2.localhost", Svm: &common.SvmUpstreamConfig{Cluster: "mainnet-beta"}},
		},
	}}, ssr, nil, nil, rlr, thirdparty.NewVendorsRegistry(), nil, nil)
	require.NoError(t, err)
	reg.Bootstrap(ctx)

	prj, err := reg.GetProject("svm_sweep_malformed")
	require.NoError(t, err)
	nw, err := prj.GetNetwork(ctx, "svm:mainnet-beta")
	require.NoError(t, err)
	nw.PinUpstreamOrderForTest("sol1", "sol2")

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"sendTransaction","params":["base64tx"]}`))
	resp, fwdErr := nw.Forward(ctx, req)
	require.NoError(t, fwdErr, "malformed Solana broadcast ack must sweep to healthy peer")
	require.NotNil(t, resp)
	jrr, jerr := resp.JsonRpcResponse()
	require.NoError(t, jerr)
	assert.Equal(t, `"`+validSig+`"`, string(jrr.GetResultBytes()))
	assert.Equal(t, int32(1), sol1Calls.Load(), "first Solana upstream must be tried once")
	assert.Equal(t, int32(1), sol2Calls.Load(), "healthy second Solana upstream must serve the broadcast")
}

// TestResultPresence_UnsplitRangeScalarPlaceholderSweepsAndNeverCaches verifies
// that an unsplit eth_getLogs (or trace_filter) scalar placeholder such as "0x"
// classifies as ResultAbsent, sweeps to a healthy peer returning the array, and
// cannot be stored or served under an `empty: ignore` cache policy.
func TestResultPresence_UnsplitRangeScalarPlaceholderSweepsAndNeverCaches(t *testing.T) {
	t.Run("SweepsPastScalarPlaceholderToValidArray", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var u1Calls, u2Calls atomic.Int32
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "eth_getLogs") }).
			Reply(200).
			Map(func(r *http.Response) *http.Response { u1Calls.Add(1); return r }).
			JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": "0x"})

		gock.New("http://rpc2.localhost").
			Post("").
			Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "eth_getLogs") }).
			Reply(200).
			Map(func(r *http.Response) *http.Response { u2Calls.Add(1); return r }).
			JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": []interface{}{map[string]interface{}{"logIndex": "0x0"}}})

		nw := setupTestNetworkWithRetryConfig(t, ctx, &common.DirectiveDefaultsConfig{RetryEmpty: util.BoolPtr(true)}, nil)
		nw.PinUpstreamOrderForTest("rpc1", "rpc2")

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x10","toBlock":"0x10"}]}`))
		resp, err := nw.Forward(ctx, req)
		require.NoError(t, err)
		require.NotNil(t, resp)
		defer resp.Release()

		assert.Equal(t, int32(1), u1Calls.Load())
		assert.Equal(t, int32(1), u2Calls.Load())
		jrr, jerr := resp.JsonRpcResponse(ctx)
		require.NoError(t, jerr)
		assert.True(t, jrr.HasNonEmptyArrayResult(), "sweep must skip scalar \"0x\" and return rpc2's log array")
	})

	t.Run("ScalarPlaceholderNeverCachedUnderEmptyIgnore", func(t *testing.T) {
		ctx := context.Background()
		cfg := &common.CacheConfig{
			Connectors: []*common.ConnectorConfig{{
				Id:     "mem-ignore-range",
				Driver: "memory",
				Memory: &common.MemoryConnectorConfig{MaxItems: 1000, MaxTotalSize: "10MB"},
			}},
			Policies: []*common.CachePolicyConfig{{
				Network:   "*",
				Method:    "*",
				Finality:  common.DataFinalityStateFinalized,
				Empty:     common.CacheEmptyBehaviorIgnore,
				TTL:       common.FixedDuration(5 * time.Minute),
				Connector: "mem-ignore-range",
			}},
		}
		require.NoError(t, cfg.SetDefaults())
		cache, err := evm.NewEvmJsonRpcCache(ctx, &log.Logger, cfg)
		require.NoError(t, err)

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x10","toBlock":"0x10"}]}`))
		req.SetNetwork(&fakeEvmFinalityNetwork{finality: common.DataFinalityStateFinalized})
		badResp := common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(
			common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`"0x"`), nil),
		)
		require.NoError(t, cache.Set(ctx, req, badResp))
		time.Sleep(50 * time.Millisecond)

		got, gerr := cache.Get(ctx, req)
		require.NoError(t, gerr)
		assert.Nil(t, got, "scalar \"0x\" for eth_getLogs must never be cached or served under empty: ignore")
	})
}

// TestResultPresence_LogsProbeReaskNullDoesNotResurrectFallback verifies that
// when no other holder corroborates an initial [] and logsProbe re-asks the
// original upstream which returns JSON null (stored in LastValidResponse by
// Upstream.Forward), logsProbe clears the rejected null from LastValidResponse
// so the terminal non-consensus fallback cannot resurrect it into [].
func TestResultPresence_LogsProbeReaskNullDoesNotResurrectFallback(t *testing.T) {
	ctx := context.Background()
	lg := log.Logger
	const block = int64(500)

	u1 := common.NewFakeUpstream("u1", common.WithEvmStatePoller(common.NewFakeEvmStatePoller(block, block-10)))
	nw := &Network{
		networkId:      "evm:123",
		projectId:      "test-logs-reask-lvr",
		logger:         &lg,
		cfg:            &common.NetworkConfig{Architecture: common.ArchitectureEvm, Evm: &common.EvmNetworkConfig{ChainId: 123}},
		metricsTracker: health.NewTracker(&lg, "test-logs-reask-lvr", time.Minute),
	}

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x1f4","toBlock":"0x1f4"}]}`))
	req.SetUpstreams([]common.Upstream{u1})

	var reaskCount atomic.Int32
	got, err := nw.logsProbe(ctx, req, u1, block, func(pctx context.Context, v common.Upstream) (*common.NormalizedResponse, error) {
		reaskCount.Add(1)
		resp := common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(
			common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`null`), nil),
		)
		resp.SetUpstream(v)
		// Simulate Upstream.Forward populating LastValidResponse before logsProbe inspects it.
		req.SetLastValidResponse(pctx, resp)
		return resp, nil
	})
	require.Error(t, err)
	assert.True(t, common.HasErrorCode(err, common.ErrCodeUpstreamBlockUnavailable), "expected ErrUpstreamBlockUnavailable, got %v", err)
	assert.Nil(t, got)
	assert.Equal(t, int32(1), reaskCount.Load(), "should re-ask u1 once when no other holder exists")
	assert.Nil(t, req.LastValidResponse(), "rejected null re-ask must be cleared from LastValidResponse so terminal fallback cannot resurrect it")
}

// TestResultPresence_ShadowSkipsSvmSendTransactionOnTimeout verifies that
// Solana sendTransaction / sendRawTransaction are NEVER mirrored to shadow
// upstreams even when a dispatched primary request hits a network timeout.
func TestResultPresence_ShadowSkipsSvmSendTransactionOnTimeout(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForSvmStatePoller("sol1.localhost", 1000, 990)
	util.SetupMocksForSvmStatePoller("sol2.localhost", 1000, 990)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var primaryHits, shadowHits atomic.Int32
	gock.New("http://sol1.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			if r.URL.Host == "sol1.localhost" && strings.Contains(util.SafeReadBody(r), "sendTransaction") {
				primaryHits.Add(1)
				return true
			}
			return false
		}).
		Reply(200).
		Delay(300 * time.Millisecond).
		JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": "5VERv8NMvzbJMEkV8xnrLkEaWRtSz9CosKDYjCJjBRnbJLgp8uirBgmQpjKhoR4tjF3ZpRzrFmBV6UjKdiSZkQUW"})

	gock.New("http://sol2.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			if r.URL.Host == "sol2.localhost" && strings.Contains(util.SafeReadBody(r), "sendTransaction") {
				shadowHits.Add(1)
				return true
			}
			return false
		}).
		Reply(200).
		JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": "5VERv8NMvzbJMEkV8xnrLkEaWRtSz9CosKDYjCJjBRnbJLgp8uirBgmQpjKhoR4tjF3ZpRzrFmBV6UjKdiSZkQUW"})

	ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: "memory",
			Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
		},
	})
	require.NoError(t, err)
	rlr, err := upstream.NewRateLimitersRegistry(ctx, &common.RateLimiterConfig{}, &log.Logger)
	require.NoError(t, err)

	rate := 1.0
	reg, err := NewProjectsRegistry(ctx, &log.Logger, []*common.ProjectConfig{{
		Id: "shadow_svm_sendtx_guard",
		Networks: []*common.NetworkConfig{{
			Architecture: common.ArchitectureSvm,
			Svm:          &common.SvmNetworkConfig{Cluster: "mainnet-beta"},
			Failsafe: []*common.FailsafeConfig{{
				MatchMethod: "*",
				Timeout:     &common.TimeoutPolicyConfig{Duration: common.NewStaticDuration(80 * time.Millisecond)},
			}},
		}},
		Upstreams: []*common.UpstreamConfig{
			{Id: "sol1", Type: common.UpstreamTypeSvm, Endpoint: "http://sol1.localhost", Svm: &common.SvmUpstreamConfig{Cluster: "mainnet-beta"}},
			{Id: "sol-shadow", Type: common.UpstreamTypeSvm, Endpoint: "http://sol2.localhost", Svm: &common.SvmUpstreamConfig{Cluster: "mainnet-beta"}, Shadow: &common.ShadowUpstreamConfig{Enabled: true, SampleRate: &rate}},
		},
	}}, ssr, nil, nil, rlr, thirdparty.NewVendorsRegistry(), nil, nil)
	require.NoError(t, err)
	reg.Bootstrap(ctx)

	prj, err := reg.GetProject("shadow_svm_sendtx_guard")
	require.NoError(t, err)

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"sendTransaction","params":["base64tx"]}`))
	_, err = prj.Forward(ctx, "svm:mainnet-beta", req)
	require.Error(t, err)
	assert.GreaterOrEqual(t, primaryHits.Load(), int32(1), "primary must have dispatched sendTransaction before timing out")

	time.Sleep(150 * time.Millisecond)
	assert.Equal(t, int32(0), shadowHits.Load(), "Solana sendTransaction must NEVER be mirrored to shadow after post-dispatch timeout")
}

// TestResultPresence_LogsGateCorroboratesFinalNullBlockHashFilter verifies that
// a non-consensus eth_getLogs request by blockHash targeting a recent block
// whose providers both return JSON null on the initial sweep still runs
// logsGate + logsProbe before returning or rewriting null to []: the re-ask
// after the freshness window recovers the indexed logs, and if the re-ask also
// returns null the earlier peer null is cleared from LastValidResponse so no
// fallback resurrects it into [].
func TestResultPresence_LogsGateCorroboratesFinalNullBlockHashFilter(t *testing.T) {
	const blockHash = "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	nonZeroBloom := "0x" + strings.Repeat("ff", 256)
	recentHdrRaw := []byte(`{` +
		`"number":"0x11118889",` +
		`"hash":"` + blockHash + `",` +
		`"parentHash":"0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",` +
		`"transactionsRoot":"0x1111111111111111111111111111111111111111111111111111111111111111",` +
		`"gasUsed":"0x5208",` +
		`"logsBloom":"` + nonZeroBloom + `",` +
		`"timestamp":"0x6702a8f2"` +
		`}`)

	runCase := func(t *testing.T, reaskResult interface{}) (*common.NormalizedRequest, *common.NormalizedResponse, error, int32, int32) {
		t.Helper()
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var rpc1Calls, rpc2Calls atomic.Int32
		// Call 1 to rpc1 returns JSON null; call 2 (logsProbe re-ask) returns reaskResult.
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "eth_getLogs") }).
			Reply(200).
			Map(func(r *http.Response) *http.Response { rpc1Calls.Add(1); return r }).
			JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": nil})

		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "eth_getLogs") }).
			Reply(200).
			Map(func(r *http.Response) *http.Response { rpc1Calls.Add(1); return r }).
			JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": reaskResult})

		// rpc2 returns JSON null on the initial sweep.
		gock.New("http://rpc2.localhost").
			Post("").
			Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "eth_getLogs") }).
			Reply(200).
			Map(func(r *http.Response) *http.Response { rpc2Calls.Add(1); return r }).
			JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": nil})

		ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
			Connector: &common.ConnectorConfig{
				Driver: "memory",
				Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
			},
		})
		require.NoError(t, err)
		rlr, err := upstream.NewRateLimitersRegistry(ctx, &common.RateLimiterConfig{}, &log.Logger)
		require.NoError(t, err)

		reg, err := NewProjectsRegistry(ctx, &log.Logger, []*common.ProjectConfig{{
			Id: "logs_gate_final_null_hash",
			Networks: []*common.NetworkConfig{{
				Architecture: common.ArchitectureEvm,
				Evm:          &common.EvmNetworkConfig{ChainId: 123},
				Integrity: &common.IntegrityConfig{
					IntegritySettings: common.IntegritySettings{
						Checks: map[string]*common.IntegrityCheckConfig{
							"getLogsEmptyGate": {Enabled: util.BoolPtr(true)},
						},
					},
				},
			}},
			Upstreams: []*common.UpstreamConfig{
				{Id: "rpc1", Type: common.UpstreamTypeEvm, Endpoint: "http://rpc1.localhost", Evm: &common.EvmUpstreamConfig{ChainId: 123}},
				{Id: "rpc2", Type: common.UpstreamTypeEvm, Endpoint: "http://rpc2.localhost", Evm: &common.EvmUpstreamConfig{ChainId: 123}},
			},
		}}, ssr, nil, nil, rlr, thirdparty.NewVendorsRegistry(), nil, nil)
		require.NoError(t, err)
		reg.Bootstrap(ctx)

		prj, err := reg.GetProject("logs_gate_final_null_hash")
		require.NoError(t, err)
		nw, err := prj.GetNetwork(ctx, util.EvmNetworkId(123))
		require.NoError(t, err)
		nw.PinUpstreamOrderForTest("rpc1", "rpc2")

		// Seed sub-second block time so FreshnessWindow uses its 2s floor rather than 36s cold default.
		nw.metricsTracker.SampleConfirmedHeaderTime(nw.Id(), nw.Label(), 0x11118885, 0x6702a8f0)
		nw.metricsTracker.SampleConfirmedHeaderTime(nw.Id(), nw.Label(), 0x11118887, 0x6702a8f1)
		nw.metricsTracker.SampleConfirmedHeaderTime(nw.Id(), nw.Label(), 0x11118889, 0x6702a8f2)

		// Pin the recent non-empty header via intake so logsGate knows matching logs may exist at blockHash.
		sh, perr := evm.ParseSourceHeader(recentHdrRaw)
		require.NoError(t, perr)
		ct := nw.laneTracker("")
		require.NotNil(t, ct)
		require.Eventually(t, func() bool {
			nw.intake.Observe(evm.Observation{Upstream: "rpc1", Header: sh, Kind: evm.HeaderPolled, SentAt: time.Now(), RecvAt: time.Now()})
			evm.SyncTrackersForTest(ctx, nw)
			_, held := ct.HeaderByHash(blockHash)
			return held
		}, 2*time.Second, 10*time.Millisecond, "chain tracker must hold the observed recent block header")

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"blockHash":"` + blockHash + `"}]}`))
		resp, fwdErr := nw.Forward(ctx, req)
		return req, resp, fwdErr, rpc1Calls.Load(), rpc2Calls.Load()
	}

	t.Run("ReaskRecoversIndexedLogs", func(t *testing.T) {
		_, resp, fwdErr, rpc1Calls, rpc2Calls := runCase(t, []interface{}{map[string]interface{}{"logIndex": "0x0", "blockHash": blockHash}})
		require.NoError(t, fwdErr)
		require.NotNil(t, resp)
		defer resp.Release()

		assert.Equal(t, int32(2), rpc1Calls, "logsGate must re-ask rpc1 after initial nulls on a recent block-hash filter")
		assert.Equal(t, int32(1), rpc2Calls)
		assert.Equal(t, common.ResultPresent, resp.ResultPresence(context.Background()))
		jrr, jerr := resp.JsonRpcResponse(context.Background())
		require.NoError(t, jerr)
		assert.True(t, jrr.HasNonEmptyArrayResult(), "re-asked logs must be returned instead of rewriting initial null to []")
	})

	t.Run("ReaskNullClearsPeerNullFromLastValidResponse", func(t *testing.T) {
		req, resp, fwdErr, rpc1Calls, rpc2Calls := runCase(t, nil)
		require.Error(t, fwdErr)
		assert.True(t, common.HasErrorCode(fwdErr, common.ErrCodeUpstreamBlockUnavailable), "expected ErrUpstreamBlockUnavailable when re-ask also returns null, got %v", fwdErr)
		assert.Nil(t, resp)
		assert.Equal(t, int32(2), rpc1Calls)
		assert.Equal(t, int32(1), rpc2Calls)
		assert.Nil(t, req.LastValidResponse(), "peer null in LastValidResponse must be cleared so fallback cannot resurrect it into []")
	})
}

// TestResultPresence_ShadowStaticInternalErrorVsRevertNotIdentical verifies
// that a configured staticResponses JSON-RPC internal error (-32603) paired
// with a shadow execution revert (code 3) emits error -> error in presence
// telemetry WITHOUT counting as an identical verdict or result-vs-revert mismatch.
func TestResultPresence_ShadowStaticInternalErrorVsRevertNotIdentical(t *testing.T) {
	const shadowId = "shadow-static-internal-vs-revert"
	const method = "eth_call"

	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	gock.New("http://rpc2.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), method) }).
		Reply(200).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      1,
			"error":   map[string]interface{}{"code": 3, "message": "execution reverted", "data": "0x"},
		})

	ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: "memory",
			Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
		},
	})
	require.NoError(t, err)
	rlr, err := upstream.NewRateLimitersRegistry(ctx, &common.RateLimiterConfig{}, &log.Logger)
	require.NoError(t, err)

	rate := 1.0
	callParams := []interface{}{map[string]interface{}{"to": "0x0000000000000000000000000000000000000001", "data": "0x"}, "0x1"}
	reg, err := NewProjectsRegistry(ctx, &log.Logger, []*common.ProjectConfig{{
		Id: "shadow_static_internal_vs_revert",
		Networks: []*common.NetworkConfig{{
			Architecture: common.ArchitectureEvm,
			Evm:          &common.EvmNetworkConfig{ChainId: 123},
			StaticResponses: []*common.StaticResponseConfig{{
				Method: method,
				Params: callParams,
				Response: &common.StaticResponseBodyConfig{
					Error: &common.StaticResponseErrorConfig{
						Code:    -32603,
						Message: "internal error",
					},
				},
			}},
		}},
		Upstreams: []*common.UpstreamConfig{
			{Id: "rpc1", Type: common.UpstreamTypeEvm, Endpoint: "http://rpc1.localhost", Evm: &common.EvmUpstreamConfig{ChainId: 123}},
			{
				Id:       shadowId,
				Type:     common.UpstreamTypeEvm,
				Endpoint: "http://rpc2.localhost",
				Evm: &common.EvmUpstreamConfig{
					ChainId:             123,
					StatePollerInterval: common.Duration(200 * time.Millisecond),
					StatePollerDebounce: common.Duration(50 * time.Millisecond),
				},
				Shadow: &common.ShadowUpstreamConfig{Enabled: true, SampleRate: &rate},
			},
		},
	}}, ssr, nil, nil, rlr, thirdparty.NewVendorsRegistry(), nil, nil)
	require.NoError(t, err)
	reg.Bootstrap(ctx)

	prj, err := reg.GetProject("shadow_static_internal_vs_revert")
	require.NoError(t, err)
	nw, err := prj.GetNetwork(ctx, util.EvmNetworkId(123))
	require.NoError(t, err)
	for _, su := range nw.ShadowUpstreams() {
		require.Eventually(t, func() bool {
			return su.EvmStatePoller().LatestBlock() >= 1
		}, 3*time.Second, 10*time.Millisecond)
	}

	beforeErrErr := shadowCmpCount(telemetry.MetricShadowPresenceTransitionTotal, map[string]string{
		"upstream": shadowId, "category": method, "primary_presence": "error", "shadow_presence": "error",
	})
	beforeIdentical := shadowCmpCount(telemetry.MetricShadowResponseIdenticalTotal, map[string]string{
		"upstream": shadowId, "category": method,
	})
	beforeMismatch := shadowCmpCount(telemetry.MetricShadowResponseMismatchTotal, map[string]string{
		"upstream": shadowId, "category": method,
	})

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001","data":"0x"},"0x1"]}`))
	resp, fwdErr := prj.Forward(ctx, nw.Id(), req)
	require.NoError(t, fwdErr)
	require.NotNil(t, resp)
	defer resp.Release()

	require.Eventually(t, func() bool {
		return shadowCmpCount(telemetry.MetricShadowPresenceTransitionTotal, map[string]string{
			"upstream": shadowId, "category": method, "primary_presence": "error", "shadow_presence": "error",
		}) >= beforeErrErr+1
	}, 2*time.Second, 10*time.Millisecond, "static -32603 vs shadow revert must record error -> error presence transition")
	assert.Equal(t, beforeIdentical, shadowCmpCount(telemetry.MetricShadowResponseIdenticalTotal, map[string]string{
		"upstream": shadowId, "category": method,
	}), "static -32603 internal error must NOT count as identical to a shadow execution revert")
	assert.Equal(t, beforeMismatch, shadowCmpCount(telemetry.MetricShadowResponseMismatchTotal, map[string]string{
		"upstream": shadowId, "category": method,
	}), "error-vs-revert must NOT count as a result-vs-revert mismatch")
}

// TestResultPresence_TraceLookupScalarPlaceholderSweepsToArchive verifies that
// scalar placeholders ("0x", "0x0") on standard transaction-trace methods
// (trace_transaction, trace_get) classify as ResultAbsent and sweep to an
// archive peer returning the valid trace array/object.
func TestResultPresence_TraceLookupScalarPlaceholderSweepsToArchive(t *testing.T) {
	cases := []struct {
		name        string
		method      string
		params      string
		placeholder string
		validResult interface{}
	}{
		{
			name:        "trace_transaction",
			method:      "trace_transaction",
			params:      `["0x1111111111111111111111111111111111111111111111111111111111111111"]`,
			placeholder: "0x",
			validResult: []interface{}{map[string]interface{}{"type": "call", "action": map[string]interface{}{"callType": "call"}}},
		},
		{
			name:        "trace_get",
			method:      "trace_get",
			params:      `["0x1111111111111111111111111111111111111111111111111111111111111111",["0x0"]]`,
			placeholder: "0x0",
			validResult: map[string]interface{}{"type": "call", "action": map[string]interface{}{"callType": "call"}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			util.ResetGock()
			t.Cleanup(util.ResetGock)
			util.SetupMocksForEvmStatePoller()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var u1Calls, u2Calls atomic.Int32
			gock.New("http://rpc1.localhost").
				Post("").
				Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), tc.method) }).
				Reply(200).
				Map(func(r *http.Response) *http.Response { u1Calls.Add(1); return r }).
				JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": tc.placeholder})

			gock.New("http://rpc2.localhost").
				Post("").
				Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), tc.method) }).
				Reply(200).
				Map(func(r *http.Response) *http.Response { u2Calls.Add(1); return r }).
				JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": tc.validResult})

			nw := setupTestNetworkWithRetryConfig(t, ctx, &common.DirectiveDefaultsConfig{RetryEmpty: util.BoolPtr(true)}, nil)
			nw.PinUpstreamOrderForTest("rpc1", "rpc2")

			req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"` + tc.method + `","params":` + tc.params + `}`))
			resp, err := nw.Forward(ctx, req)
			require.NoError(t, err)
			require.NotNil(t, resp)
			defer resp.Release()

			assert.Equal(t, int32(1), u1Calls.Load(), "first peer must be queried")
			assert.Equal(t, int32(1), u2Calls.Load(), "sweep must continue past scalar placeholder to archive peer")
			assert.Equal(t, common.ResultPresent, resp.ResultPresence(ctx))
			assert.Equal(t, "rpc2", resp.UpstreamId())
		})
	}
}

// TestResultPresence_ShadowDistinctExecutionVerdictsNotIdentical verifies that
// distinct execution exceptions (insufficient funds -32003 vs execution revert
// 3, or reverts carrying different revert data) emit error -> error in
// presence telemetry WITHOUT incrementing shadow_response_identical_total.
func TestResultPresence_ShadowDistinctExecutionVerdictsNotIdentical(t *testing.T) {
	cases := []struct {
		name      string
		shadowId  string
		primary   map[string]interface{}
		shadow    map[string]interface{}
		wantIdent float64
	}{
		{
			name:     "InsufficientFundsVsRevertNotIdentical",
			shadowId: "shadow-exec-insuff-vs-revert",
			primary:  map[string]interface{}{"code": -32000, "message": "insufficient funds for gas * price + value"},
			shadow:   map[string]interface{}{"code": 3, "message": "execution reverted", "data": "0x"},
		},
		{
			name:     "DifferentRevertDataNotIdentical",
			shadowId: "shadow-exec-diff-revert-data",
			primary:  map[string]interface{}{"code": 3, "message": "execution reverted", "data": "0x08c379a0"},
			shadow:   map[string]interface{}{"code": 3, "message": "execution reverted", "data": "0x4e487b71"},
		},
		{
			name:      "MatchingRevertDataIsIdentical",
			shadowId:  "shadow-exec-same-revert-data",
			primary:   map[string]interface{}{"code": 3, "message": "execution reverted", "data": "0x08c379a0"},
			shadow:    map[string]interface{}{"code": 3, "message": "execution reverted", "data": "0X08C379A0"},
			wantIdent: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const method = "eth_call"
			util.ResetGock()
			t.Cleanup(util.ResetGock)
			util.SetupMocksForEvmStatePoller()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			gock.New("http://rpc1.localhost").
				Post("").
				Persist().
				Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), method) }).
				Reply(200).
				JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "error": tc.primary})

			gock.New("http://rpc2.localhost").
				Post("").
				Persist().
				Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), method) }).
				Reply(200).
				JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "error": tc.shadow})

			ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
				Connector: &common.ConnectorConfig{
					Driver: "memory",
					Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
				},
			})
			require.NoError(t, err)
			rlr, err := upstream.NewRateLimitersRegistry(ctx, &common.RateLimiterConfig{}, &log.Logger)
			require.NoError(t, err)

			rate := 1.0
			reg, err := NewProjectsRegistry(ctx, &log.Logger, []*common.ProjectConfig{{
				Id: "prj_" + tc.shadowId,
				Networks: []*common.NetworkConfig{{
					Architecture: common.ArchitectureEvm,
					Evm:          &common.EvmNetworkConfig{ChainId: 123},
				}},
				Upstreams: []*common.UpstreamConfig{
					{Id: "rpc1", Type: common.UpstreamTypeEvm, Endpoint: "http://rpc1.localhost", Evm: &common.EvmUpstreamConfig{ChainId: 123}},
					{
						Id:       tc.shadowId,
						Type:     common.UpstreamTypeEvm,
						Endpoint: "http://rpc2.localhost",
						Evm: &common.EvmUpstreamConfig{
							ChainId:             123,
							StatePollerInterval: common.Duration(200 * time.Millisecond),
							StatePollerDebounce: common.Duration(50 * time.Millisecond),
						},
						Shadow: &common.ShadowUpstreamConfig{Enabled: true, SampleRate: &rate},
					},
				},
			}}, ssr, nil, nil, rlr, thirdparty.NewVendorsRegistry(), nil, nil)
			require.NoError(t, err)
			reg.Bootstrap(ctx)

			prj, err := reg.GetProject("prj_" + tc.shadowId)
			require.NoError(t, err)
			nw, err := prj.GetNetwork(ctx, util.EvmNetworkId(123))
			require.NoError(t, err)
			for _, su := range nw.ShadowUpstreams() {
				require.Eventually(t, func() bool {
					return su.EvmStatePoller().LatestBlock() >= 1
				}, 3*time.Second, 10*time.Millisecond)
			}

			beforeErrErr := shadowCmpCount(telemetry.MetricShadowPresenceTransitionTotal, map[string]string{
				"upstream": tc.shadowId, "category": method, "primary_presence": "error", "shadow_presence": "error",
			})
			beforeIdent := shadowCmpCount(telemetry.MetricShadowResponseIdenticalTotal, map[string]string{
				"upstream": tc.shadowId, "category": method,
			})
			beforeMismatch := shadowCmpCount(telemetry.MetricShadowResponseMismatchTotal, map[string]string{
				"upstream": tc.shadowId, "category": method,
			})

			req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001","data":"0x"},"0x1"]}`))
			_, fwdErr := prj.Forward(ctx, nw.Id(), req)
			require.Error(t, fwdErr)

			require.Eventually(t, func() bool {
				return shadowCmpCount(telemetry.MetricShadowPresenceTransitionTotal, map[string]string{
					"upstream": tc.shadowId, "category": method, "primary_presence": "error", "shadow_presence": "error",
				}) >= beforeErrErr+1
			}, 2*time.Second, 10*time.Millisecond)
			assert.Equal(t, beforeIdent+tc.wantIdent, shadowCmpCount(telemetry.MetricShadowResponseIdenticalTotal, map[string]string{
				"upstream": tc.shadowId, "category": method,
			}))
			assert.Equal(t, beforeMismatch, shadowCmpCount(telemetry.MetricShadowResponseMismatchTotal, map[string]string{
				"upstream": tc.shadowId, "category": method,
			}))
		})
	}
}

// TestResultPresence_ShadowTransitionUsesPrimaryFinalityWhenShadowLags verifies
// that shadow presence transitions always use the primary/request finality
// basis for both shadow successes and shadow errors even when the shadow node's
// finalized height lags behind primary.
func TestResultPresence_ShadowTransitionUsesPrimaryFinalityWhenShadowLags(t *testing.T) {
	const shadowId = "shadow-finality-lag"
	const method = "eth_getBalance"

	util.ResetGock()
	t.Cleanup(util.ResetGock)

	// Primary rpc1: latest=0x100, finalized=0x80 (so block 0x50 is finalized on primary).
	gock.New("http://rpc1.localhost").Post("").Persist().
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "eth_chainId") }).
		Reply(200).JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": "0x7b"})
	gock.New("http://rpc1.localhost").Post("").Persist().
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "eth_syncing") }).
		Reply(200).JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": false})
	gock.New("http://rpc1.localhost").Post("").Persist().
		Filter(func(r *http.Request) bool {
			b := util.SafeReadBody(r)
			return strings.Contains(b, "eth_getBlockByNumber") && strings.Contains(b, "latest")
		}).
		Reply(200).JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": map[string]interface{}{"number": "0x100", "timestamp": "0x6702a8f0"}})
	gock.New("http://rpc1.localhost").Post("").Persist().
		Filter(func(r *http.Request) bool {
			b := util.SafeReadBody(r)
			return strings.Contains(b, "eth_getBlockByNumber") && strings.Contains(b, "finalized")
		}).
		Reply(200).JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": map[string]interface{}{"number": "0x80", "timestamp": "0x6702a8e0"}})

	// Shadow rpc2: latest=0x100, finalized=0x10 (lags behind block 0x50 -> unfinalized on shadow).
	gock.New("http://rpc2.localhost").Post("").Persist().
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "eth_chainId") }).
		Reply(200).JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": "0x7b"})
	gock.New("http://rpc2.localhost").Post("").Persist().
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "eth_syncing") }).
		Reply(200).JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": false})
	gock.New("http://rpc2.localhost").Post("").Persist().
		Filter(func(r *http.Request) bool {
			b := util.SafeReadBody(r)
			return strings.Contains(b, "eth_getBlockByNumber") && strings.Contains(b, "latest")
		}).
		Reply(200).JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": map[string]interface{}{"number": "0x100", "timestamp": "0x6702a8f0"}})
	gock.New("http://rpc2.localhost").Post("").Persist().
		Filter(func(r *http.Request) bool {
			b := util.SafeReadBody(r)
			return strings.Contains(b, "eth_getBlockByNumber") && strings.Contains(b, "finalized")
		}).
		Reply(200).JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": map[string]interface{}{"number": "0x10", "timestamp": "0x6702a800"}})

	gock.New("http://rpc1.localhost").Post("").Persist().
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), method) }).
		Reply(200).JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": "0x10"})

	// Shadow call 1 succeeds; shadow call 2 fails with 503.
	gock.New("http://rpc2.localhost").Post("").
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), method) }).
		Reply(200).JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": "0x10"})
	gock.New("http://rpc2.localhost").Post("").
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), method) }).
		Reply(503).BodyString("service unavailable")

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

	rate := 1.0
	reg, err := NewProjectsRegistry(ctx, &log.Logger, []*common.ProjectConfig{{
		Id: "prj_shadow_finality_basis",
		Networks: []*common.NetworkConfig{{
			Architecture: common.ArchitectureEvm,
			Evm:          &common.EvmNetworkConfig{ChainId: 123},
		}},
		Upstreams: []*common.UpstreamConfig{
			{
				Id:       "rpc1",
				Type:     common.UpstreamTypeEvm,
				Endpoint: "http://rpc1.localhost",
				Evm: &common.EvmUpstreamConfig{
					ChainId:             123,
					StatePollerInterval: common.Duration(100 * time.Millisecond),
					StatePollerDebounce: common.Duration(25 * time.Millisecond),
				},
			},
			{
				Id:       shadowId,
				Type:     common.UpstreamTypeEvm,
				Endpoint: "http://rpc2.localhost",
				Evm: &common.EvmUpstreamConfig{
					ChainId:             123,
					StatePollerInterval: common.Duration(100 * time.Millisecond),
					StatePollerDebounce: common.Duration(25 * time.Millisecond),
				},
				Shadow: &common.ShadowUpstreamConfig{Enabled: true, SampleRate: &rate},
			},
		},
	}}, ssr, nil, nil, rlr, thirdparty.NewVendorsRegistry(), nil, nil)
	require.NoError(t, err)
	reg.Bootstrap(ctx)

	prj, err := reg.GetProject("prj_shadow_finality_basis")
	require.NoError(t, err)
	nw, err := prj.GetNetwork(ctx, util.EvmNetworkId(123))
	require.NoError(t, err)

	// Wait until primary has finalized >= 0x80 and shadow has finalized == 0x10.
	require.Eventually(t, func() bool {
		var pFin, sFin int64
		for _, u := range nw.AllUpstreams() {
			if u.Id() == "rpc1" && u.EvmStatePoller() != nil {
				pFin = u.EvmStatePoller().FinalizedBlock()
			}
		}
		for _, su := range nw.ShadowUpstreams() {
			if su.Id() == shadowId && su.EvmStatePoller() != nil {
				sFin = su.EvmStatePoller().FinalizedBlock()
			}
		}
		return pFin >= 0x80 && sFin == 0x10
	}, 3*time.Second, 10*time.Millisecond)

	finPresBefore := shadowCmpCount(telemetry.MetricShadowPresenceTransitionTotal, map[string]string{
		"upstream": shadowId, "category": method, "finality": "finalized", "primary_presence": "present", "shadow_presence": "present",
	})
	finErrBefore := shadowCmpCount(telemetry.MetricShadowPresenceTransitionTotal, map[string]string{
		"upstream": shadowId, "category": method, "finality": "finalized", "primary_presence": "present", "shadow_presence": "error",
	})
	unfinPresBefore := shadowCmpCount(telemetry.MetricShadowPresenceTransitionTotal, map[string]string{
		"upstream": shadowId, "category": method, "finality": "unfinalized", "primary_presence": "present", "shadow_presence": "present",
	})

	// Request 1: shadow succeeds -> must record under finalized (primary basis), NOT unfinalized.
	req1 := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBalance","params":["0x0000000000000000000000000000000000000001","0x50"]}`))
	resp1, err := prj.Forward(ctx, nw.Id(), req1)
	require.NoError(t, err)
	resp1.Release()

	require.Eventually(t, func() bool {
		return shadowCmpCount(telemetry.MetricShadowPresenceTransitionTotal, map[string]string{
			"upstream": shadowId, "category": method, "finality": "finalized", "primary_presence": "present", "shadow_presence": "present",
		}) >= finPresBefore+1
	}, 2*time.Second, 10*time.Millisecond, "shadow success behind primary finalized head must still use primary finalized label")
	assert.Equal(t, unfinPresBefore, shadowCmpCount(telemetry.MetricShadowPresenceTransitionTotal, map[string]string{
		"upstream": shadowId, "category": method, "finality": "unfinalized", "primary_presence": "present", "shadow_presence": "present",
	}), "shadow success must NOT switch presence transition finality to shadow's lagging unfinalized label")

	// Request 2: shadow errors -> also records under finalized (consistent basis).
	req2 := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":2,"method":"eth_getBalance","params":["0x0000000000000000000000000000000000000001","0x50"]}`))
	resp2, err := prj.Forward(ctx, nw.Id(), req2)
	require.NoError(t, err)
	resp2.Release()

	require.Eventually(t, func() bool {
		return shadowCmpCount(telemetry.MetricShadowPresenceTransitionTotal, map[string]string{
			"upstream": shadowId, "category": method, "finality": "finalized", "primary_presence": "present", "shadow_presence": "error",
		}) >= finErrBefore+1
	}, 2*time.Second, 10*time.Millisecond, "shadow error must record under the same primary finalized label")
}

// TestResultPresence_AboveFirmHeldNonEmptyStillRetriesEmpty verifies that
// keeping the above-Firm non-miss [] shortcut scoped to unpinned blocks inside
// Network.Forward preserves both:
//  1. Retry/hedge safety under retryEmpty: true when a Held or unverified
//     above-Firm block returns [] for eth_getBlockReceipts (acceptsResult stays
//     header-proof-only, so shouldRetryWithReason still returns "empty_result").
//  2. No blind acceptance of [] for a Held above-Firm block whose pinned header
//     has transactions.
func TestResultPresence_AboveFirmHeldNonEmptyStillRetriesEmpty(t *testing.T) {
	ctx := context.Background()
	exec := &networkExecutor{
		cfg: &common.FailsafeConfig{
			Retry: &common.RetryPolicyConfig{
				MaxAttempts:            3,
				EmptyResultMaxAttempts: 2,
				EmptyResultDelay:       common.Duration(10 * time.Millisecond),
			},
		},
	}

	for _, tc := range []struct {
		name string
		rule common.HeadRule
		held bool
	}{
		{name: "AboveFirmHeldBlock", rule: common.HeadThin, held: true},
		{name: "AboveFirmUnpinnedBandBlock", rule: common.HeadBand, held: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockReceipts","params":["0x66"]}`))
			req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})
			req.SetNetwork(&fakeEvmFinalityNetwork{finality: common.DataFinalityStateUnfinalized})
			req.TakeHeadRefusal(&common.HeadRefusal{Rule: tc.rule, Block: 0x66, Ceiling: 0x64, Held: tc.held})

			emptyResp := common.NewNormalizedResponse().
				WithRequest(req).
				WithJsonRpcResponse(common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`[]`), nil))
			defer emptyResp.Release()

			assert.False(t, exec.acceptsResult(ctx, "eth_getBlockReceipts", emptyResp),
				"acceptsResult must require verified empty header even above Firm")
			assert.Equal(t, "empty_result", exec.shouldRetryWithReason(ctx, req, emptyResp, nil, 0),
				"retryEmpty: true must still retry unproven [] for above-Firm eth_getBlockReceipts")
		})
	}
}
