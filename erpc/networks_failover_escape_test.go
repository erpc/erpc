package erpc

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/health"
	"github.com/erpc/erpc/internal/policy"
	policystdlib "github.com/erpc/erpc/internal/policy/stdlib"
	"github.com/erpc/erpc/telemetry"
	"github.com/erpc/erpc/thirdparty"
	"github.com/erpc/erpc/upstream"
	"github.com/erpc/erpc/util"
	"github.com/h2non/gock"
	promUtil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mockJsonRpcUpstream wires the state-poller mocks for one upstream at a
// fixed block height.
func mockJsonRpcUpstream(host string, chainIdHex, latestHex, finalizedHex string) {
	gock.New("http://" + host).
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			return strings.Contains(util.SafeReadBody(r), "eth_chainId")
		}).
		Reply(200).
		JSON([]byte(fmt.Sprintf(`{"result":"%s"}`, chainIdHex)))

	gock.New("http://" + host).
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			b := util.SafeReadBody(r)
			return strings.Contains(b, "eth_getBlockByNumber") && strings.Contains(b, `"latest"`)
		}).
		Reply(200).
		JSON([]byte(fmt.Sprintf(`{"result":{"number":"%s","timestamp":"0x6702a8f0"}}`, latestHex)))

	gock.New("http://" + host).
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			b := util.SafeReadBody(r)
			return strings.Contains(b, "eth_getBlockByNumber") && strings.Contains(b, `"finalized"`)
		}).
		Reply(200).
		JSON([]byte(fmt.Sprintf(`{"result":{"number":"%s","timestamp":"0x6702a8e0"}}`, finalizedHex)))

	gock.New("http://" + host).
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			return strings.Contains(util.SafeReadBody(r), "eth_syncing")
		}).
		Reply(200).
		JSON([]byte(`{"result":false}`))
}

// mockEthCallReturning wires an eth_call mock whose result identifies the
// upstream that served it.
func mockEthCallReturning(host string, resultHex string) {
	gock.New("http://" + host).
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			return strings.Contains(util.SafeReadBody(r), "eth_call")
		}).
		Reply(200).
		JSON([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":"%s"}`, resultHex)))
}

// headBoundedAvailability makes an upstream serve only blocks up to its
// polled head; the availability gate has no such implicit bound.
func headBoundedAvailability() *common.EvmBlockAvailabilityConfig {
	return &common.EvmBlockAvailabilityConfig{
		Upper: &common.EvmAvailabilityBoundConfig{LatestBlockMinus: i64(0)},
	}
}

// failoverUpstreamConfigs builds 2 primaries and 2 fallback-tier upstreams on
// rpc1..rpc4.localhost.
func failoverUpstreamConfigs() []*common.UpstreamConfig {
	var cfgs []*common.UpstreamConfig
	for i, id := range []string{"primary-1", "primary-2", "fallback-1", "fallback-2"} {
		cfg := &common.UpstreamConfig{
			Type:     common.UpstreamTypeEvm,
			Id:       id,
			Endpoint: fmt.Sprintf("http://rpc%d.localhost", i+1),
			Evm: &common.EvmUpstreamConfig{
				ChainId:             999,
				StatePollerInterval: common.Duration(100 * time.Millisecond),
				StatePollerDebounce: common.Duration(20 * time.Millisecond),
				BlockAvailability:   headBoundedAvailability(),
			},
		}
		if strings.HasPrefix(id, "fallback") {
			cfg.Tags = []string{common.TagTierFallback}
		}
		cfgs = append(cfgs, cfg)
	}
	return cfgs
}

// buildFailoverNetwork wires a Network with the default selection policy
// (fallback tier cordoned while a primary is healthy) on a frozen ticker;
// callers drive ticks via policy.TickForTest.
func buildFailoverNetwork(
	t *testing.T, ctx context.Context,
	upstreamConfigs []*common.UpstreamConfig,
	opts failoverFixtureOpts,
) (*Network, *upstream.UpstreamsRegistry, *health.Tracker) {
	t.Helper()

	rlr, err := upstream.NewRateLimitersRegistry(context.Background(), &common.RateLimiterConfig{}, &log.Logger)
	require.NoError(t, err)
	// 5s metrics window so accumulated request/failure samples don't get
	// reset mid-test.
	mt := health.NewTracker(&log.Logger, "main", 5*time.Second)
	vr := thirdparty.NewVendorsRegistry()
	pr, err := thirdparty.NewProvidersRegistry(&log.Logger, vr, nil, nil)
	require.NoError(t, err)

	sharedStateCfg := &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: common.DriverMemory,
			Memory: &common.MemoryConnectorConfig{
				MaxItems:     100_000,
				MaxTotalSize: "1GB",
			},
		},
		LockMaxWait:     common.Duration(200 * time.Millisecond),
		UpdateMaxWait:   common.Duration(200 * time.Millisecond),
		FallbackTimeout: common.Duration(3 * time.Second),
		LockTtl:         common.Duration(4 * time.Second),
	}
	require.NoError(t, sharedStateCfg.SetDefaults("test"))
	ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, sharedStateCfg)
	require.NoError(t, err)

	upr := upstream.NewUpstreamsRegistry(
		ctx, &log.Logger, "main", upstreamConfigs,
		ssr, rlr, vr, pr, nil, mt, nil,
	)

	networkConfig := &common.NetworkConfig{
		Architecture: common.ArchitectureEvm,
		Evm: &common.EvmNetworkConfig{
			ChainId:                  999,
			EnforceBlockAvailability: util.BoolPtr(true),
		},
		// Default selection policy, frozen ticker; tests drive ticks.
		SelectionPolicy: &common.SelectionPolicyConfig{
			EvalInterval: 0,
		},
	}
	if opts.enableFailover {
		networkConfig.Failover = &common.FailoverConfig{OnDefaultsExhausted: util.BoolPtr(true)}
	}
	networkConfig.Failsafe = opts.failsafe
	if opts.network != nil {
		opts.network(networkConfig)
	}

	var policyEngine *policy.Engine
	if !opts.noPolicy {
		policyEngine = policy.NewEngine(ctx, &log.Logger, "main", mt, policystdlib.Install, nil)
	}

	network, err := NewNetwork(ctx, &log.Logger, "main", networkConfig, rlr, upr, mt, policyEngine)
	stopAtEnd(t, network)
	require.NoError(t, err)

	upr.Bootstrap(ctx)
	time.Sleep(200 * time.Millisecond)
	require.NoError(t, upr.GetInitializer().WaitForTasks(ctx))
	require.NoError(t, upr.PrepareUpstreamsForNetwork(ctx, util.EvmNetworkId(999)))
	require.NoError(t, network.Bootstrap(ctx))

	upsList := upr.GetNetworkUpstreams(ctx, util.EvmNetworkId(999))
	require.Len(t, upsList, 4)
	for _, ups := range upsList {
		require.NoError(t, ups.Bootstrap(ctx))
	}

	// Let the pollers run a couple of cycles.
	time.Sleep(500 * time.Millisecond)

	return network, upr, mt
}

// failoverFixtureOpts configures the failoverUpstreamConfigs layout.
type failoverFixtureOpts struct {
	primaryLatest  string
	fallbackLatest string
	enableFailover bool
	failsafe       []*common.FailsafeConfig
	// noPolicy leaves the network without a policy engine, so every
	// upstream (fallbacks included) is in the routed list.
	noPolicy bool
	// mocks registers test-specific mocks ahead of the standard ones, before
	// any poller starts.
	mocks func()
	// configure adjusts the upstream configs before the network is built.
	configure func(cfgs []*common.UpstreamConfig)
	// network adjusts the network config before the network is built.
	network func(cfg *common.NetworkConfig)
}

func setupFailoverFixture(
	t *testing.T, ctx context.Context, opts failoverFixtureOpts,
) (*Network, []*upstream.Upstream, *health.Tracker) {
	t.Helper()
	util.ResetGock()

	const chainIdHex = "0x3e7" // 999
	const finalizedHex = "0x3e0"

	if opts.mocks != nil {
		opts.mocks()
	}
	mockJsonRpcUpstream("rpc1.localhost", chainIdHex, opts.primaryLatest, finalizedHex)
	mockJsonRpcUpstream("rpc2.localhost", chainIdHex, opts.primaryLatest, finalizedHex)
	mockJsonRpcUpstream("rpc3.localhost", chainIdHex, opts.fallbackLatest, finalizedHex)
	mockJsonRpcUpstream("rpc4.localhost", chainIdHex, opts.fallbackLatest, finalizedHex)

	mockEthCallReturning("rpc1.localhost", "0x1111")
	mockEthCallReturning("rpc2.localhost", "0x2222")
	mockEthCallReturning("rpc3.localhost", "0x3333")
	mockEthCallReturning("rpc4.localhost", "0x4444")

	cfgs := failoverUpstreamConfigs()
	if opts.configure != nil {
		opts.configure(cfgs)
	}
	network, upr, mt := buildFailoverNetwork(t, ctx, cfgs, opts)

	upsList := upr.GetNetworkUpstreams(ctx, util.EvmNetworkId(999))
	require.Len(t, upsList, 4)

	// With healthy primaries the default policy cordons the fallbacks, so
	// only the per-request escape brings them in.
	if network.policyEngine != nil {
		policy.ResetSlotStateForTest(network.policyEngine, network.networkId, "*")
		policy.TickForTest(network.policyEngine, network.networkId, "*")
	}
	require.NoError(t, upr.RefreshUpstreamNetworkMethodScores())
	time.Sleep(50 * time.Millisecond)

	return network, upsList, mt
}

// ethCallRequest constructs an eth_call request targeting a specific block.
func ethCallRequest(id int, blockHex string) *common.NormalizedRequest {
	return common.NewNormalizedRequest([]byte(fmt.Sprintf(
		`{"jsonrpc":"2.0","id":%d,"method":"eth_call","params":[{"to":"0xdead","data":"0x"},"%s"]}`,
		id, blockHex,
	)))
}

// Once the primaries are exhausted with retryable errors, the same request
// escalates to the fallback tier.
func TestFailover_EscapeHatch(t *testing.T) {
	t.Run("EscapesToFallbackOnFirstFailingRequest", func(t *testing.T) {
		t.Cleanup(util.ResetGock)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// Primaries at 1000 skip block 1002; the fallbacks at 1002 serve it.
		network, _, _ := setupFailoverFixture(t, ctx, failoverFixtureOpts{
			primaryLatest:  "0x3e8", // 1000
			fallbackLatest: "0x3ea", // 1002
			enableFailover: true,
		})

		counter := telemetry.MetricNetworkFallbackEscapeTotal.WithLabelValues("main", "evm:999", "eth_call")
		before := promUtil.ToFloat64(counter)

		req := ethCallRequest(1, "0x3ea")
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		require.NoError(t, err, "client request must succeed on first try via escape hatch")
		require.NotNil(t, resp)
		defer resp.Release()

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		result := strings.Trim(jrr.GetResultString(), `"`)
		assert.Contains(t, []string{"0x3333", "0x4444"}, result,
			"escape hatch must route to a fallback; got %q", result)

		after := promUtil.ToFloat64(counter)
		assert.Equal(t, before+1, after,
			"MetricNetworkFallbackEscapeTotal must increment by exactly 1 for the escape firing")
	})

	t.Run("NoEscapeWhenPrimariesHealthy", func(t *testing.T) {
		t.Cleanup(util.ResetGock)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network, _, _ := setupFailoverFixture(t, ctx, failoverFixtureOpts{
			primaryLatest:  "0x3ea", // 1002
			fallbackLatest: "0x3ea", // 1002
			enableFailover: true,
		})

		counter := telemetry.MetricNetworkFallbackEscapeTotal.WithLabelValues("main", "evm:999", "eth_call")
		before := promUtil.ToFloat64(counter)

		for i := 0; i < 30; i++ {
			req := ethCallRequest(i, "0x3ea")
			req.SetNetwork(network)
			resp, err := network.Forward(ctx, req)
			require.NoError(t, err, "healthy primary request must succeed (iter %d)", i)
			require.NotNil(t, resp)

			jrr, _ := resp.JsonRpcResponse()
			result := strings.Trim(jrr.GetResultString(), `"`)
			assert.Contains(t, []string{"0x1111", "0x2222"}, result,
				"healthy request must be served by a primary (0x1111/0x2222), got %q (iter %d)", result, i)
			resp.Release()
		}

		after := promUtil.ToFloat64(counter)
		assert.Equal(t, before, after,
			"escape hatch must NOT fire when primaries are healthy; counter must be unchanged")
	})

	t.Run("NoEscapeWhenFailoverDisabled", func(t *testing.T) {
		t.Cleanup(util.ResetGock)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// The default selection policy may still route to the fallback tier
		// on its own; only the escape counter is asserted.
		network, _, _ := setupFailoverFixture(t, ctx, failoverFixtureOpts{
			primaryLatest:  "0x3e8", // 1000
			fallbackLatest: "0x3ea", // 1002
			enableFailover: false,   // <-- disabled
		})

		counter := telemetry.MetricNetworkFallbackEscapeTotal.WithLabelValues("main", "evm:999", "eth_call")
		before := promUtil.ToFloat64(counter)
		req := ethCallRequest(1, "0x3ea")
		req.SetNetwork(network)
		resp, _ := network.Forward(ctx, req)
		if resp != nil {
			resp.Release()
		}

		after := promUtil.ToFloat64(counter)
		assert.Equal(t, before, after,
			"with failover disabled the per-request escape hatch must NOT fire; counter must be unchanged")
	})

	t.Run("OnlyEscalatesOncePerRequest", func(t *testing.T) {
		t.Cleanup(util.ResetGock)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// Every upstream skips block 1002 (retryable); the escape fires once
		// and does not re-escalate after the fallbacks also skip.
		network, _, _ := setupFailoverFixture(t, ctx, failoverFixtureOpts{
			primaryLatest:  "0x3e8", // 1000
			fallbackLatest: "0x3e8", // also 1000
			enableFailover: true,
		})

		counter := telemetry.MetricNetworkFallbackEscapeTotal.WithLabelValues("main", "evm:999", "eth_call")
		before := promUtil.ToFloat64(counter)

		req := ethCallRequest(1, "0x3ea")
		req.SetNetwork(network)
		resp, _ := network.Forward(ctx, req)
		if resp != nil {
			resp.Release()
		}

		after := promUtil.ToFloat64(counter)
		assert.Equal(t, before+1, after,
			"escape must fire EXACTLY once per request (no re-escalation loop); got %v→%v",
			before, after)
	})

	t.Run("EscapesOnNonRetryableGateSkip", func(t *testing.T) {
		t.Cleanup(util.ResetGock)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// Block 9000 is beyond MaxRetryableBlockDistance of the primaries at
		// 1000, so their skips are non-retryable; the escape must still fire.
		network, _, _ := setupFailoverFixture(t, ctx, failoverFixtureOpts{
			primaryLatest:  "0x3e8",  // 1000
			fallbackLatest: "0x2710", // 10000
			enableFailover: true,
		})

		counter := telemetry.MetricNetworkFallbackEscapeTotal.WithLabelValues("main", "evm:999", "eth_call")
		before := promUtil.ToFloat64(counter)

		req := ethCallRequest(1, "0x2328") // 9000
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		require.NoError(t, err,
			"request must succeed via fallback even when primary gate-skip is non-retryable "+
				"(distance > MaxRetryableBlockDistance)")
		require.NotNil(t, resp)
		defer resp.Release()

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		result := strings.Trim(jrr.GetResultString(), `"`)
		assert.Contains(t, []string{"0x3333", "0x4444"}, result,
			"non-retryable-gate-skip escape must route to a fallback; got %q", result)

		// The selection policy may already exclude primaries this far behind,
		// leaving the escape nothing to do.
		after := promUtil.ToFloat64(counter)
		assert.LessOrEqual(t, after-before, float64(1),
			"escape hatch must fire at most once for the non-retryable gate-skip case")
	})

	t.Run("EscapesOnEmptyishGetBlockByNumber", func(t *testing.T) {
		t.Cleanup(util.ResetGock)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// Every upstream reports 1002, but the primaries return null for it.
		network, _, _ := setupFailoverFixture(t, ctx, failoverFixtureOpts{
			primaryLatest:  "0x3ea", // 1002
			fallbackLatest: "0x3ea", // 1002
			enableFailover: true,
			mocks: func() {
				nullBlock := `{"jsonrpc":"2.0","id":1,"result":null}`
				okBlock := `{"jsonrpc":"2.0","id":1,"result":{"number":"0x3ea","hash":"0xabc","parentHash":"0xdef","timestamp":"0x6702a8f0"}}`
				for _, host := range []string{"rpc1.localhost", "rpc2.localhost"} {
					gock.New("http://" + host).
						Post("").
						Persist().
						Filter(func(r *http.Request) bool {
							b := util.SafeReadBody(r)
							return strings.Contains(b, "eth_getBlockByNumber") && strings.Contains(b, `"0x3ea"`)
						}).
						Reply(200).
						JSON([]byte(nullBlock))
				}
				for _, host := range []string{"rpc3.localhost", "rpc4.localhost"} {
					gock.New("http://" + host).
						Post("").
						Persist().
						Filter(func(r *http.Request) bool {
							b := util.SafeReadBody(r)
							return strings.Contains(b, "eth_getBlockByNumber") && strings.Contains(b, `"0x3ea"`)
						}).
						Reply(200).
						JSON([]byte(okBlock))
				}
			},
		})

		counter := telemetry.MetricNetworkFallbackEscapeTotal.WithLabelValues("main", "evm:999", "eth_getBlockByNumber")
		before := promUtil.ToFloat64(counter)

		req := common.NewNormalizedRequest([]byte(
			`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["0x3ea",false]}`,
		))
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		require.NoError(t, err, "null from primaries must escalate to fallbacks on the same request")
		require.NotNil(t, resp)
		defer resp.Release()

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		require.Equal(t, common.ResultPresent, resp.ResultPresence(), "fallback must return a non-null block header")
		num, err := jrr.PeekStringByPath(ctx, "number")
		require.NoError(t, err)
		assert.Equal(t, "0x3ea", num)

		assert.Contains(t, []string{"fallback-1", "fallback-2"}, resp.UpstreamId(),
			"emptyish primary miss must be served by a fallback")

		after := promUtil.ToFloat64(counter)
		assert.Equal(t, before+1, after,
			"escape hatch must fire for emptyish eth_getBlockByNumber primary misses")
	})

	t.Run("NoEscapeOnErrorNonRetryableTowardNetwork", func(t *testing.T) {
		t.Cleanup(util.ResetGock)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// Every provider returns the same verdict for this error, so sweeping
		// the fallbacks cannot help.
		network, _, _ := setupFailoverFixture(t, ctx, failoverFixtureOpts{
			primaryLatest:  "0x3e8",
			fallbackLatest: "0x3e8",
			enableFailover: true,
			mocks: func() {
				mockEthCallError("rpc1.localhost", -32000, "sender is over rate limit")
				mockEthCallError("rpc2.localhost", -32000, "sender is over rate limit")
			},
		})

		counter := telemetry.MetricNetworkFallbackEscapeTotal.WithLabelValues("main", "evm:999", "eth_call")
		before := promUtil.ToFloat64(counter)
		req := ethCallRequest(1, "0x3e8")
		req.SetNetwork(network)
		resp, _ := network.Forward(ctx, req)
		if resp != nil {
			resp.Release()
		}
		assert.Equal(t, before, promUtil.ToFloat64(counter))
	})

	t.Run("NoEscapeOnNullReceipt", func(t *testing.T) {
		t.Cleanup(util.ResetGock)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// A pending tx's receipt is null on every upstream; that is an
		// answer, not an outage.
		network, _, _ := setupFailoverFixture(t, ctx, failoverFixtureOpts{
			primaryLatest:  "0x3e8",
			fallbackLatest: "0x3e8",
			enableFailover: true,
			mocks: func() {
				for _, host := range []string{"rpc1.localhost", "rpc2.localhost", "rpc3.localhost", "rpc4.localhost"} {
					gock.New("http://" + host).
						Post("").
						Persist().
						Filter(func(r *http.Request) bool {
							return strings.Contains(util.SafeReadBody(r), "eth_getTransactionReceipt")
						}).
						Reply(200).
						JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":null}`))
				}
			},
		})

		counter := telemetry.MetricNetworkFallbackEscapeTotal.WithLabelValues("main", "evm:999", "eth_getTransactionReceipt")
		before := promUtil.ToFloat64(counter)
		for i := 0; i < 5; i++ {
			req := common.NewNormalizedRequest([]byte(fmt.Sprintf(
				`{"jsonrpc":"2.0","id":%d,"method":"eth_getTransactionReceipt","params":["0x%064x"]}`, i, i+1,
			)))
			req.SetNetwork(network)
			resp, _ := network.Forward(ctx, req)
			if resp != nil {
				resp.Release()
			}
		}
		assert.Equal(t, before, promUtil.ToFloat64(counter))
	})

	t.Run("UseUpstreamPinLimitsTheEscape", func(t *testing.T) {
		t.Cleanup(util.ResetGock)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// Primaries at 1000 skip block 1002; the fallbacks at 1002 could serve
		// it, but a pin that excludes them must keep the request off them.
		network, _, _ := setupFailoverFixture(t, ctx, failoverFixtureOpts{
			primaryLatest:  "0x3e8", // 1000
			fallbackLatest: "0x3ea", // 1002
			enableFailover: true,
		})

		counter := telemetry.MetricNetworkFallbackEscapeTotal.WithLabelValues("main", "evm:999", "eth_call")
		before := promUtil.ToFloat64(counter)

		req := ethCallRequest(1, "0x3ea")
		req.SetNetwork(network)
		req.SetDirectives(&common.RequestDirectives{UseUpstream: "primary-1"})
		resp, err := network.Forward(ctx, req)
		if resp != nil {
			assert.NotContains(t, []string{"fallback-1", "fallback-2"}, resp.UpstreamId(),
				"a request pinned to primary-1 must not be served by a fallback")
			resp.Release()
		}
		assert.Error(t, err, "the pinned upstream cannot serve the block, so the request fails")
		assert.Equal(t, before, promUtil.ToFloat64(counter), "a pin that excludes the fallbacks must not escape")

		// A pin that still admits the fallbacks keeps the escape.
		req = ethCallRequest(2, "0x3ea")
		req.SetNetwork(network)
		req.SetDirectives(&common.RequestDirectives{UseUpstream: "!primary-2"})
		resp, err = network.Forward(ctx, req)
		require.NoError(t, err)
		require.NotNil(t, resp)
		defer resp.Release()
		assert.Contains(t, []string{"fallback-1", "fallback-2"}, resp.UpstreamId())
		assert.Equal(t, before+1, promUtil.ToFloat64(counter))
	})

	t.Run("KeepsTheRoutedEmptyAnswerWhenFallbacksFail", func(t *testing.T) {
		t.Cleanup(util.ResetGock)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// The primaries answer null for block 1002 and the fallbacks fail
		// retryably, with no retry left: the client must still get the null.
		network, _, _ := setupFailoverFixture(t, ctx, failoverFixtureOpts{
			primaryLatest:  "0x3ea", // 1002
			fallbackLatest: "0x3ea", // 1002
			enableFailover: true,
			failsafe: []*common.FailsafeConfig{{
				MatchMethod: "*",
				Retry:       &common.RetryPolicyConfig{MaxAttempts: 1},
			}},
			mocks: func() {
				isBlock := func(r *http.Request) bool {
					b := util.SafeReadBody(r)
					return strings.Contains(b, "eth_getBlockByNumber") && strings.Contains(b, `"0x3ea"`)
				}
				for _, host := range []string{"rpc1.localhost", "rpc2.localhost"} {
					gock.New("http://" + host).Post("").Persist().Filter(isBlock).
						Reply(200).JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":null}`))
				}
				for _, host := range []string{"rpc3.localhost", "rpc4.localhost"} {
					gock.New("http://" + host).Post("").Persist().Filter(isBlock).
						Reply(503).JSON([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"unavailable"}}`))
				}
			},
		})

		counter := telemetry.MetricNetworkFallbackEscapeTotal.WithLabelValues("main", "evm:999", "eth_getBlockByNumber")
		before := promUtil.ToFloat64(counter)

		req := common.NewNormalizedRequest([]byte(
			`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["0x3ea",false]}`,
		))
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		require.NoError(t, err, "failed fallbacks must not replace the primaries' answer with an error")
		require.NotNil(t, resp)
		defer resp.Release()

		_, err = resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Equal(t, common.ResultAbsent, resp.ResultPresence())
		assert.Contains(t, []string{"primary-1", "primary-2"}, resp.UpstreamId())
		assert.Equal(t, before+1, promUtil.ToFloat64(counter), "the escape must still have been tried")
	})

	t.Run("DoesNotResweepFallbacksAlreadyTried", func(t *testing.T) {
		t.Cleanup(util.ResetGock)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// Without a policy engine the fallbacks are already in the routed
		// list, so the sweep has tried them before the escape is considered.
		var fallbackHits atomic.Int64
		network, _, _ := setupFailoverFixture(t, ctx, failoverFixtureOpts{
			primaryLatest:  "0x3e8",
			fallbackLatest: "0x3e8",
			enableFailover: true,
			noPolicy:       true,
			mocks: func() {
				for _, host := range []string{"rpc1.localhost", "rpc2.localhost", "rpc3.localhost", "rpc4.localhost"} {
					host := host
					fallback := host == "rpc3.localhost" || host == "rpc4.localhost"
					gock.New("http://" + host).
						Post("").
						Persist().
						Filter(func(r *http.Request) bool {
							// Filters run before host matching.
							if r.URL.Host != host || !strings.Contains(util.SafeReadBody(r), "eth_call") {
								return false
							}
							if fallback {
								fallbackHits.Add(1)
							}
							return true
						}).
						Reply(200).
						JSON([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"internal error"}}`))
				}
			},
		})

		counter := telemetry.MetricNetworkFallbackEscapeTotal.WithLabelValues("main", "evm:999", "eth_call")
		before := promUtil.ToFloat64(counter)
		req := ethCallRequest(1, "0x3e8")
		req.SetNetwork(network)
		resp, _ := network.Forward(ctx, req)
		if resp != nil {
			resp.Release()
		}
		assert.Equal(t, int64(2), fallbackHits.Load(), "each fallback is tried once")
		assert.Equal(t, before, promUtil.ToFloat64(counter), "nothing is left to escape to")
	})

	t.Run("ConcurrentHedgesEscalateAtMostOnce", func(t *testing.T) {
		t.Cleanup(util.ResetGock)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network, _, _ := setupFailoverFixture(t, ctx, failoverFixtureOpts{
			primaryLatest:  "0x3e8",
			fallbackLatest: "0x3e8",
			enableFailover: true,
			failsafe: []*common.FailsafeConfig{{
				MatchMethod: "*",
				Hedge:       &common.HedgePolicyConfig{Delay: common.NewStaticDuration(10 * time.Millisecond), MaxCount: 2},
				Retry:       &common.RetryPolicyConfig{MaxAttempts: 2},
			}},
			mocks: func() {
				for _, host := range []string{"rpc1.localhost", "rpc2.localhost"} {
					gock.New("http://" + host).
						Post("").
						Persist().
						Filter(func(r *http.Request) bool {
							return strings.Contains(util.SafeReadBody(r), "eth_call")
						}).
						Reply(200).
						Delay(30 * time.Millisecond).
						JSON([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"internal error"}}`))
				}
			},
		})

		counter := telemetry.MetricNetworkFallbackEscapeTotal.WithLabelValues("main", "evm:999", "eth_call")
		before := promUtil.ToFloat64(counter)
		const requests = 10
		var wg sync.WaitGroup
		for i := 0; i < requests; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				req := ethCallRequest(100+i, "0x3e8")
				req.SetNetwork(network)
				resp, _ := network.Forward(ctx, req)
				if resp != nil {
					resp.Release()
				}
			}(i)
		}
		wg.Wait()
		assert.LessOrEqual(t, promUtil.ToFloat64(counter)-before, float64(requests))
	})
}

// mockEthCallError wires an eth_call mock that returns a JSON-RPC error.
func mockEthCallError(host string, code int, message string) {
	gock.New("http://" + host).
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			return strings.Contains(util.SafeReadBody(r), "eth_call")
		}).
		Reply(200).
		JSON([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"error":{"code":%d,"message":"%s"}}`, code, message)))
}

// A consensus slot whose upstream is skipped by block availability reports
// ErrUpstreamsExhausted, which consensus counts as "no attempt", rather than
// the raw skip error.
func TestNetwork_ConsensusSlotSkippedByBlockAvailability(t *testing.T) {
	t.Cleanup(util.ResetGock)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	network, _, _ := setupFailoverFixture(t, ctx, failoverFixtureOpts{
		primaryLatest:  "0x3e8", // 1000
		fallbackLatest: "0x3e8",
		failsafe: []*common.FailsafeConfig{{
			MatchMethod: "*",
			Consensus:   &common.ConsensusPolicyConfig{MaxParticipants: 2, AgreementThreshold: 2},
		}},
	})

	req := ethCallRequest(1, "0x3ea") // 1002: beyond every primary's served range
	req.SetNetwork(network)
	resp, err := network.Forward(ctx, req)
	if resp != nil {
		resp.Release()
	}
	assert.True(t, common.HasErrorCode(err, common.ErrCodeUpstreamsExhausted), "got %v", err)
}

// End-to-end coverage for policy-ranked reserve rescue in selectionOrder,
// default_policy.js throttle demotion, and shared prepareCandidates on
// failover.onDefaultsExhausted.
func TestNetwork_CapableUpstreamsThePolicyLeftOut(t *testing.T) {
	ignoreEthCall := func(ids ...string) func([]*common.UpstreamConfig) {
		return func(cfgs []*common.UpstreamConfig) {
			for _, cfg := range cfgs {
				for _, id := range ids {
					if cfg.Id == id {
						cfg.IgnoreMethods = []string{"eth_call"}
					}
				}
			}
		}
	}
	upstreamById := func(ups []*upstream.Upstream, id string) *upstream.Upstream {
		for _, u := range ups {
			if u.Id() == id {
				return u
			}
		}
		return nil
	}
	servedAt := func(t *testing.T, network *Network, ctx context.Context, blockParam string) string {
		t.Helper()
		req := ethCallRequest(1, blockParam)
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		require.NoError(t, err)
		require.NotNil(t, resp)
		defer resp.Release()
		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		return strings.Trim(jrr.GetResultString(), `"`)
	}

	// Exclude fallback-tier upstreams without probeExcluded shadow-mirroring so
	// request-count assertions measure routing alone.
	excludeFallbacksOnly := func(cfg *common.NetworkConfig) {
		cfg.SelectionPolicy = &common.SelectionPolicyConfig{
			EvalInterval: 0,
			EvalFunc:     `(ups, _ctx) => ups.filter(u => !u.id.startsWith('fallback-'))`,
		}
	}

	t.Run("selectionOrder rescues in policy score order and skips cordoned upstreams", func(t *testing.T) {
		t.Cleanup(util.ResetGock)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var fb1Hits, fb2Hits atomic.Int32
		network, upsList, mt := setupFailoverFixture(t, ctx, failoverFixtureOpts{
			primaryLatest:  "0x3e8",
			fallbackLatest: "0x3e8",
			configure:      ignoreEthCall("primary-1", "primary-2"),
			network:        excludeFallbacksOnly,
			mocks: func() {
				gock.New("http://rpc3.localhost").
					Post("").
					Persist().
					Filter(func(r *http.Request) bool {
						if r.URL.Host == "rpc3.localhost" && strings.Contains(util.SafeReadBody(r), "eth_call") {
							fb1Hits.Add(1)
							return true
						}
						return false
					}).
					Reply(200).
					JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x3333"}`))
				gock.New("http://rpc4.localhost").
					Post("").
					Persist().
					Filter(func(r *http.Request) bool {
						if r.URL.Host == "rpc4.localhost" && strings.Contains(util.SafeReadBody(r), "eth_call") {
							fb2Hits.Add(1)
							return true
						}
						return false
					}).
					Reply(200).
					JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x4444"}`))
			},
		})

		fb1 := upstreamById(upsList, "fallback-1")
		fb2 := upstreamById(upsList, "fallback-2")
		require.NotNil(t, fb1)
		require.NotNil(t, fb2)

		// fallback-1 is earlier in registry order, but much slower than fallback-2;
		// policy-ranked reserve must pick fallback-2 first.
		for i := 0; i < 30; i++ {
			mt.RecordUpstreamRequest(fb1, "*", common.DataFinalityStateUnknown)
			mt.RecordUpstreamDuration(fb1, "*", 500*time.Millisecond, true, "none", common.DataFinalityStateUnknown, "n/a")
			mt.RecordUpstreamRequest(fb2, "*", common.DataFinalityStateUnknown)
			mt.RecordUpstreamDuration(fb2, "*", 10*time.Millisecond, true, "none", common.DataFinalityStateUnknown, "n/a")
		}
		policy.TickForTest(network.policyEngine, network.networkId, "*")

		counter := telemetry.MetricSelectionCapableFallbackTotal.WithLabelValues("main", "evm:999", "eth_call")
		before := promUtil.ToFloat64(counter)

		assert.Equal(t, "0x4444", servedAt(t, network, ctx, "0x3e8"),
			"reserve rescue must route to higher-scored fallback-2 ahead of slower registry-first fallback-1")
		assert.EqualValues(t, 0, fb1Hits.Load(), "slower fallback-1 must not be tried before faster fallback-2")
		assert.EqualValues(t, 1, fb2Hits.Load())
		assert.Equal(t, before+1, promUtil.ToFloat64(counter))

		// Cordoning fallback-2 removes it from reserve rescue, falling through to fallback-1.
		mt.CordonClass(fb2, "eth_call", "operator maintenance", common.CordonClassOperator)
		assert.Equal(t, "0x3333", servedAt(t, network, ctx, "0x3e8"),
			"cordoned fallback-2 must be skipped in reserve rescue")
		assert.EqualValues(t, 1, fb1Hits.Load())
		assert.EqualValues(t, 1, fb2Hits.Load())
		assert.Equal(t, before+2, promUtil.ToFloat64(counter))

		// Cordoning both capable reserve upstreams leaves nothing to rescue.
		mt.CordonClass(fb1, "eth_call", "operator maintenance", common.CordonClassOperator)
		req := ethCallRequest(3, "0x3e8")
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		if resp != nil {
			resp.Release()
		}
		require.Error(t, err, "when every capable reserve upstream is cordoned, request must fail")
		assert.EqualValues(t, 1, fb1Hits.Load())
		assert.EqualValues(t, 1, fb2Hits.Load())
		assert.Equal(t, before+2, promUtil.ToFloat64(counter))
	})

	t.Run("lag-excluded reserve blocked on realtime latest and admitted on finalized reads", func(t *testing.T) {
		t.Cleanup(util.ResetGock)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var laggingCalls atomic.Int32
		// Primaries at 1040 (0x410), fallbacks lagging by 32 blocks at 1008 (0x3f0);
		// finalized is 992 (0x3e0). default_policy.js excludes fallbacks for lag (>16 blocks).
		network, _, _ := setupFailoverFixture(t, ctx, failoverFixtureOpts{
			primaryLatest:  "0x410", // 1040
			fallbackLatest: "0x3f0", // 1008 (32 blocks behind tip; > finalized 992)
			configure:      ignoreEthCall("primary-1", "primary-2"),
			mocks: func() {
				for _, host := range []string{"rpc3.localhost", "rpc4.localhost"} {
					h := host
					gock.New("http://" + h).
						Post("").
						Persist().
						Filter(func(r *http.Request) bool {
							if r.URL.Host == h && strings.Contains(util.SafeReadBody(r), "eth_call") {
								laggingCalls.Add(1)
								return true
							}
							return false
						}).
						Reply(200).
						JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x3333"}`))
				}
			},
		})

		// Precondition: both fallbacks are in reserve with LagExcluded=true.
		reserve := network.policyEngine.ReserveInLane(network.networkId, "*", "*", nil)
		require.Len(t, reserve, 2)
		for _, e := range reserve {
			require.True(t, e.LagExcluded, "precondition: %s must be LagExcluded", e.Upstream.Id())
		}

		counter := telemetry.MetricSelectionCapableFallbackTotal.WithLabelValues("main", "evm:999", "eth_call")
		before := promUtil.ToFloat64(counter)

		// 1. Realtime ("latest") read must NOT rescue onto LagExcluded upstreams.
		realtimeReq := ethCallRequest(1, "latest")
		realtimeReq.SetNetwork(network)
		resp, err := network.Forward(ctx, realtimeReq)
		if resp != nil {
			resp.Release()
		}
		require.Error(t, err, "realtime latest read must not rescue onto lag-excluded upstreams")
		assert.EqualValues(t, 0, laggingCalls.Load(), "lag-excluded reserve must receive zero realtime calls")
		assert.Equal(t, before, promUtil.ToFloat64(counter))

		// 2. Unfinalized numbered read (0x408 = 1032 > finalized 992) must NOT rescue either.
		unfinReq := ethCallRequest(2, "0x408")
		unfinReq.SetNetwork(network)
		resp, err = network.Forward(ctx, unfinReq)
		if resp != nil {
			resp.Release()
		}
		require.Error(t, err, "unfinalized read must not rescue onto lag-excluded upstreams")
		assert.EqualValues(t, 0, laggingCalls.Load(), "lag-excluded reserve must receive zero unfinalized calls")
		assert.Equal(t, before, promUtil.ToFloat64(counter))

		// 3. Finalized historical read (0x3d0 = 976 <= finalized 992) IS admitted and succeeds.
		assert.Equal(t, "0x3333", servedAt(t, network, ctx, "0x3d0"),
			"finalized historical read must be rescued by lag-excluded reserve upstream")
		assert.EqualValues(t, 1, laggingCalls.Load())
		assert.Equal(t, before+1, promUtil.ToFloat64(counter))
	})

	t.Run("stateful creation does not rescue to excluded node under asymmetric method filters", func(t *testing.T) {
		t.Cleanup(util.ResetGock)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var primary1PollCalls, fallback1CreateCalls, fallback1PollCalls atomic.Int32
		network, _, _ := setupFailoverFixture(t, ctx, failoverFixtureOpts{
			primaryLatest:  "0x3e8",
			fallbackLatest: "0x3e8",
			configure: func(cfgs []*common.UpstreamConfig) {
				for _, cfg := range cfgs {
					switch cfg.Id {
					case "primary-1":
						// Serves polling (eth_getFilterChanges) but ignores creation (eth_newFilter).
						cfg.IgnoreMethods = []string{"eth_newFilter"}
					case "primary-2":
						cfg.IgnoreMethods = []string{"eth_newFilter", "eth_getFilterChanges"}
					case "fallback-2":
						cfg.IgnoreMethods = []string{"eth_newFilter", "eth_getFilterChanges"}
					}
				}
			},
			network: func(cfg *common.NetworkConfig) {
				excludeFallbacksOnly(cfg)
				cfg.Methods = &common.MethodsConfig{}
				require.NoError(t, cfg.Methods.SetDefaults())
			},
			mocks: func() {
				gock.New("http://rpc1.localhost").
					Post("").
					Persist().
					Filter(func(r *http.Request) bool {
						if r.URL.Host == "rpc1.localhost" && strings.Contains(util.SafeReadBody(r), "eth_getFilterChanges") {
							primary1PollCalls.Add(1)
							return true
						}
						return false
					}).
					Reply(200).
					JSON([]byte(`{"jsonrpc":"2.0","id":2,"result":[]}`))
				gock.New("http://rpc3.localhost").
					Post("").
					Persist().
					Filter(func(r *http.Request) bool {
						body := util.SafeReadBody(r)
						if r.URL.Host == "rpc3.localhost" && strings.Contains(body, "eth_newFilter") {
							fallback1CreateCalls.Add(1)
							return true
						}
						return false
					}).
					Reply(200).
					JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":"0xfilterB"}`))
				gock.New("http://rpc3.localhost").
					Post("").
					Persist().
					Filter(func(r *http.Request) bool {
						body := util.SafeReadBody(r)
						if r.URL.Host == "rpc3.localhost" && strings.Contains(body, "eth_getFilterChanges") {
							fallback1PollCalls.Add(1)
							return true
						}
						return false
					}).
					Reply(200).
					JSON([]byte(`{"jsonrpc":"2.0","id":2,"result":[]}`))
			},
		})
		counter := telemetry.MetricSelectionCapableFallbackTotal.WithLabelValues("main", "evm:999", "eth_newFilter")
		before := promUtil.ToFloat64(counter)

		createReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_newFilter","params":[{}]}`))
		createReq.SetNetwork(network)
		resp, err := network.Forward(ctx, createReq)
		if resp != nil {
			resp.Release()
		}
		require.Error(t, err, "stateful filter creation must fail rather than rescuing to excluded fallback-1")
		assert.True(t, common.HasErrorCode(err, common.ErrCodeNotImplemented), "got %v", err)
		assert.EqualValues(t, 0, fallback1CreateCalls.Load(), "excluded fallback-1 must not receive eth_newFilter")
		assert.Equal(t, before, promUtil.ToFloat64(counter))

		// Subsequent polling still targets primary-1 (the policy-selected node).
		pollReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":2,"method":"eth_getFilterChanges","params":["0x1"]}`))
		pollReq.SetNetwork(network)
		pollResp, pollErr := network.Forward(ctx, pollReq)
		require.NoError(t, pollErr)
		require.NotNil(t, pollResp)
		pollResp.Release()
		assert.EqualValues(t, 1, primary1PollCalls.Load())
		assert.EqualValues(t, 0, fallback1PollCalls.Load())
	})

	t.Run("default policy demotes throttled synced peer to absorb 429 while lagging peer stays excluded", func(t *testing.T) {
		t.Cleanup(util.ResetGock)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var primary1Hits, primary2Hits, laggingHits, fallbackHits atomic.Int32
		// 3 non-fallback primaries (primary-1, primary-2, fallback-1 with tag cleared)
		// + 1 tier:fallback (fallback-2). primary-1 returns 429 on eth_call; primary-2
		// is 50% throttled but synced; fallback-1 is lagging by 32 blocks; fallback-2
		// is tier:fallback and must not receive traffic when failover is disabled.
		network, upsList, mt := setupFailoverFixture(t, ctx, failoverFixtureOpts{
			primaryLatest:  "0x410", // 1040
			fallbackLatest: "0x410", // overridden per host below for rpc3
			enableFailover: false,
			configure: func(cfgs []*common.UpstreamConfig) {
				for _, cfg := range cfgs {
					switch cfg.Id {
					case "fallback-1":
						cfg.Tags = nil // non-fallback primary that will lag
					case "fallback-2":
						// Disable background shadow-probing so fallbackHits measures
						// real client routing rather than probeExcluded mirrors.
						cfg.Routing = &common.UpstreamRoutingConfig{Probe: common.ProbeModeOff}
					}
				}
			},
			mocks: func() {
				// Override rpc3.localhost latest head to lag 32 blocks behind tip (1008 vs 1040).
				gock.New("http://rpc3.localhost").
					Post("").
					Persist().
					Filter(func(r *http.Request) bool {
						b := util.SafeReadBody(r)
						return r.URL.Host == "rpc3.localhost" && strings.Contains(b, "eth_getBlockByNumber") && strings.Contains(b, `"latest"`)
					}).
					Reply(200).
					JSON([]byte(`{"result":{"number":"0x3f0","timestamp":"0x6702a8f0"}}`))
				gock.New("http://rpc1.localhost").
					Post("").
					Persist().
					Filter(func(r *http.Request) bool {
						if r.URL.Host == "rpc1.localhost" && strings.Contains(util.SafeReadBody(r), "eth_call") {
							primary1Hits.Add(1)
							return true
						}
						return false
					}).
					Reply(429).
					JSON([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32005,"message":"rate limit exceeded"}}`))
				gock.New("http://rpc2.localhost").
					Post("").
					Persist().
					Filter(func(r *http.Request) bool {
						if r.URL.Host == "rpc2.localhost" && strings.Contains(util.SafeReadBody(r), "eth_call") {
							primary2Hits.Add(1)
							return true
						}
						return false
					}).
					Reply(200).
					JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x2222"}`))
				gock.New("http://rpc3.localhost").
					Post("").
					Persist().
					Filter(func(r *http.Request) bool {
						if r.URL.Host == "rpc3.localhost" && strings.Contains(util.SafeReadBody(r), "eth_call") {
							laggingHits.Add(1)
							return true
						}
						return false
					}).
					Reply(200).
					JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":"0xdead"}`))
				gock.New("http://rpc4.localhost").
					Post("").
					Persist().
					Filter(func(r *http.Request) bool {
						if r.URL.Host == "rpc4.localhost" && strings.Contains(util.SafeReadBody(r), "eth_call") {
							fallbackHits.Add(1)
							return true
						}
						return false
					}).
					Reply(200).
					JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x4444"}`))
			},
		})

		p1 := upstreamById(upsList, "primary-1")
		p2 := upstreamById(upsList, "primary-2")
		require.NotNil(t, p1)
		require.NotNil(t, p2)

		// Seed primary-1 clean and primary-2 at 50% throttle rate (above 0.4 threshold).
		for i := 0; i < 60; i++ {
			mt.RecordUpstreamRequest(p1, "*", common.DataFinalityStateUnknown)
			mt.RecordUpstreamDuration(p1, "*", 10*time.Millisecond, true, "none", common.DataFinalityStateUnknown, "n/a")
		}
		for i := 0; i < 30; i++ {
			mt.RecordUpstreamRequest(p2, "*", common.DataFinalityStateUnknown)
			mt.RecordUpstreamDuration(p2, "*", 10*time.Millisecond, true, "none", common.DataFinalityStateUnknown, "n/a")
		}
		for i := 0; i < 30; i++ {
			mt.RecordUpstreamRequest(p2, "*", common.DataFinalityStateUnknown)
			mt.RecordUpstreamRemoteRateLimited(ctx, p2, "*", nil)
		}

		policy.TickForTest(network.policyEngine, network.networkId, "*")

		ordered := network.policyEngine.GetOrdered(network.networkId, "*", "*")
		require.Len(t, ordered, 2, "only synced primaries belong in routed order")
		assert.Equal(t, "primary-1", ordered[0].Id(), "unthrottled primary-1 must rank first")
		assert.Equal(t, "primary-2", ordered[1].Id(), "throttled synced primary-2 must be demoted to tail")

		capableBefore := promUtil.ToFloat64(telemetry.MetricSelectionCapableFallbackTotal.WithLabelValues("main", "evm:999", "eth_call"))
		escapeBefore := promUtil.ToFloat64(telemetry.MetricNetworkFallbackEscapeTotal.WithLabelValues("main", "evm:999", "eth_call"))

		assert.Equal(t, "0x2222", servedAt(t, network, ctx, "0x410"),
			"primary-2 at tail of default policy order must absorb 429 from primary-1 inside normal Forward")
		assert.EqualValues(t, 1, primary1Hits.Load())
		assert.EqualValues(t, 1, primary2Hits.Load())
		assert.EqualValues(t, 0, laggingHits.Load(), "lagging peer must stay excluded")
		assert.EqualValues(t, 0, fallbackHits.Load(), "tier:fallback must not receive traffic when failover is disabled")
		assert.Equal(t, capableBefore, promUtil.ToFloat64(telemetry.MetricSelectionCapableFallbackTotal.WithLabelValues("main", "evm:999", "eth_call")))
		assert.Equal(t, escapeBefore, promUtil.ToFloat64(telemetry.MetricNetworkFallbackEscapeTotal.WithLabelValues("main", "evm:999", "eth_call")))
	})

	t.Run("failover escape runs shared prepareCandidates gasShortLast on EVM", func(t *testing.T) {
		t.Cleanup(util.ResetGock)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		const callTo = "0x000000000000000000000000000000000000dead"
		var lowCapCalls atomic.Int32
		network, upsList, _ := setupFailoverFixture(t, ctx, failoverFixtureOpts{
			primaryLatest:  "0x3e8",
			fallbackLatest: "0x3e8",
			enableFailover: true,
			configure:      ignoreEthCall("primary-2"),
			network:        excludeFallbacksOnly,
			mocks: func() {
				// Gas-cap probes for fallback-1 (50M cap) and fallback-2 (600M cap).
				for host, gasCap := range map[string]int64{"rpc3.localhost": 50_000_000, "rpc4.localhost": 600_000_000} {
					h := host
					for gas, left := range map[string]int64{`"gas":"0x989680"`: 10_000_000 - 2, `"gas":"0x10000000000"`: gasCap - 2} {
						g := gas
						l := left
						gock.New("http://" + h).
							Post("").
							Persist().
							Filter(func(r *http.Request) bool {
								body := util.SafeReadBody(r)
								return r.URL.Host == h && strings.Contains(body, `"eth_call"`) && !strings.Contains(body, callTo) && strings.Contains(body, g)
							}).
							Reply(200).
							JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": fmt.Sprintf("0x%064x", l)})
					}
				}
				// Routed primary-1 fails retryably on the client eth_call.
				gock.New("http://rpc1.localhost").
					Post("").
					Persist().
					Filter(func(r *http.Request) bool {
						body := util.SafeReadBody(r)
						return r.URL.Host == "rpc1.localhost" && strings.Contains(body, `"eth_call"`) && strings.Contains(body, callTo)
					}).
					Reply(503).
					JSON([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"unavailable"}}`))
				// fallback-1 (first in registry, 50M cap) would return a terminal out-of-gas revert.
				gock.New("http://rpc3.localhost").
					Post("").
					Persist().
					Filter(func(r *http.Request) bool {
						body := util.SafeReadBody(r)
						if r.URL.Host == "rpc3.localhost" && strings.Contains(body, `"eth_call"`) && strings.Contains(body, callTo) {
							lowCapCalls.Add(1)
							return true
						}
						return false
					}).
					Reply(200).
					JSON([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":3,"message":"execution reverted: out of gas"}}`))
				// fallback-2 (second in registry, 600M cap) succeeds.
				gock.New("http://rpc4.localhost").
					Post("").
					Persist().
					Filter(func(r *http.Request) bool {
						body := util.SafeReadBody(r)
						return r.URL.Host == "rpc4.localhost" && strings.Contains(body, `"eth_call"`) && strings.Contains(body, callTo)
					}).
					Reply(200).
					JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x4444"}`))
			},
		})

		fb1 := upstreamById(upsList, "fallback-1")
		fb2 := upstreamById(upsList, "fallback-2")
		require.NotNil(t, fb1)
		require.NotNil(t, fb2)
		require.Eventually(t, func() bool {
			c1, m1 := fb1.EvmStatePoller().CallGasCap()
			c2, m2 := fb2.EvmStatePoller().CallGasCap()
			return c1 == 50_000_000 && !m1 && c2 == 600_000_000 && !m2
		}, 5*time.Second, 20*time.Millisecond)

		escapeCounter := telemetry.MetricNetworkFallbackEscapeTotal.WithLabelValues("main", "evm:999", "eth_call")
		before := promUtil.ToFloat64(escapeCounter)

		// Request 100M gas (0x5f5e100): exceeds fallback-1's 50M cap, fits fallback-2's 600M cap.
		req := common.NewNormalizedRequest([]byte(fmt.Sprintf(
			`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"%s","data":"0x","gas":"0x5f5e100"},"0x3e8"]}`,
			callTo,
		)))
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		require.NoError(t, err)
		require.NotNil(t, resp)
		defer resp.Release()
		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Equal(t, "0x4444", strings.Trim(jrr.GetResultString(), `"`))
		assert.EqualValues(t, 0, lowCapCalls.Load(), "prepareCandidates gasShortLast must try the 600M fallback before the 50M fallback")
		assert.Equal(t, before+1, promUtil.ToFloat64(escapeCounter))
	})

	t.Run("failover escape runs shared prepareCandidates OrderByHistoryDepth on SVM", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// sol-routed (floor 900) is routed and returns 503.
		// sol-shallow (tier:fallback, floor 800) precedes sol-archival (tier:fallback,
		// floor 10) in registry order; prepareCandidates OrderByHistoryDepth must try
		// sol-archival first on failover.onDefaultsExhausted.
		util.SetupMocksForSvmStatePollerWithFirstAvailable("sol-routed.localhost", 1000, 1000, 1000, 900)
		util.SetupMocksForSvmStatePollerWithFirstAvailable("sol-shallow.localhost", 1000, 1000, 1000, 800)
		util.SetupMocksForSvmStatePollerWithFirstAvailable("sol-archival.localhost", 1000, 1000, 1000, 10)

		var shallowCalls atomic.Int32
		gock.New("http://sol-routed.localhost").
			Post("").
			Persist().
			Filter(func(r *http.Request) bool {
				return r.URL.Host == "sol-routed.localhost" && strings.Contains(util.SafeReadBody(r), "getSignaturesForAddress")
			}).
			Reply(503).
			BodyString("Service Unavailable")
		gock.New("http://sol-shallow.localhost").
			Post("").
			Persist().
			Filter(func(r *http.Request) bool {
				if r.URL.Host == "sol-shallow.localhost" && strings.Contains(util.SafeReadBody(r), "getSignaturesForAddress") {
					shallowCalls.Add(1)
					return true
				}
				return false
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  []map[string]interface{}{{"signature": "sigShallow", "slot": 850}},
			})
		gock.New("http://sol-archival.localhost").
			Post("").
			Persist().
			Filter(func(r *http.Request) bool {
				return r.URL.Host == "sol-archival.localhost" && strings.Contains(util.SafeReadBody(r), "getSignaturesForAddress")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  []map[string]interface{}{{"signature": "sigArchival", "slot": 50}},
			})

		ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
			Connector: &common.ConnectorConfig{
				Driver: common.DriverMemory,
				Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
			},
		})
		require.NoError(t, err)
		rlr, err := upstream.NewRateLimitersRegistry(ctx, &common.RateLimiterConfig{}, &log.Logger)
		require.NoError(t, err)

		slotAvail := &common.SvmBlockAvailabilityConfig{
			Lower: &common.SvmAvailabilityBoundConfig{FirstAvailableSlotPlus: i64(0)},
		}
		reg, err := NewProjectsRegistry(ctx, &log.Logger, []*common.ProjectConfig{{
			Id: "svm_failover_escape_depth",
			Networks: []*common.NetworkConfig{{
				Architecture: common.ArchitectureSvm,
				Svm:          &common.SvmNetworkConfig{Cluster: "mainnet-beta"},
				Failover:     &common.FailoverConfig{OnDefaultsExhausted: util.BoolPtr(true)},
				SelectionPolicy: &common.SelectionPolicyConfig{
					EvalInterval: 0,
					EvalFunc:     `(ups, _ctx) => ups.filter(u => u.id === 'sol-routed')`,
				},
			}},
			Upstreams: []*common.UpstreamConfig{
				{Id: "sol-routed", Type: common.UpstreamTypeSvm, Endpoint: "http://sol-routed.localhost", Svm: &common.SvmUpstreamConfig{Cluster: "mainnet-beta", BlockAvailability: slotAvail}},
				{Id: "sol-shallow", Type: common.UpstreamTypeSvm, Endpoint: "http://sol-shallow.localhost", Tags: []string{common.TagTierFallback}, Svm: &common.SvmUpstreamConfig{Cluster: "mainnet-beta", BlockAvailability: slotAvail}},
				{Id: "sol-archival", Type: common.UpstreamTypeSvm, Endpoint: "http://sol-archival.localhost", Tags: []string{common.TagTierFallback}, Svm: &common.SvmUpstreamConfig{Cluster: "mainnet-beta", BlockAvailability: slotAvail}},
			},
		}}, ssr, nil, nil, rlr, thirdparty.NewVendorsRegistry(), nil, nil)
		require.NoError(t, err)
		reg.Bootstrap(ctx)

		prj, err := reg.GetProject("svm_failover_escape_depth")
		require.NoError(t, err)
		nw, err := prj.GetNetwork(ctx, "svm:mainnet-beta")
		require.NoError(t, err)

		// Wait until both fallback upstreams' ledger floors are measured.
		require.Eventually(t, func() bool {
			var shallowFloor, archivalFloor int64
			var shallowOK, archivalOK bool
			for _, u := range nw.upstreamsRegistry.GetNetworkUpstreams(ctx, nw.networkId) {
				sp := u.SvmStatePoller()
				if sp == nil {
					continue
				}
				switch u.Id() {
				case "sol-shallow":
					shallowFloor, shallowOK = sp.FirstAvailableSlot()
				case "sol-archival":
					archivalFloor, archivalOK = sp.FirstAvailableSlot()
				}
			}
			return shallowOK && archivalOK && shallowFloor == 800 && archivalFloor == 10
		}, 5*time.Second, 20*time.Millisecond)

		escapeCounter := telemetry.MetricNetworkFallbackEscapeTotal.WithLabelValues("svm_failover_escape_depth", "svm:mainnet-beta", "getSignaturesForAddress")
		before := promUtil.ToFloat64(escapeCounter)

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"getSignaturesForAddress","params":["addr",{"limit":5}]}`))
		req.SetNetwork(nw)
		resp, err := nw.Forward(ctx, req)
		require.NoError(t, err)
		require.NotNil(t, resp)
		defer resp.Release()
		jrr, err := resp.JsonRpcResponse(ctx)
		require.NoError(t, err)
		assert.Contains(t, string(jrr.GetResultBytes()), "sigArchival")
		assert.EqualValues(t, 0, shallowCalls.Load(), "prepareCandidates OrderByHistoryDepth must try archival fallback before shallow fallback")
		assert.Equal(t, before+1, promUtil.ToFloat64(escapeCounter))
	})

	t.Run("capableFallback false disables reserve rescue while nil enables it automatically", func(t *testing.T) {
		t.Run("disabled returns method ignored without touching reserve", func(t *testing.T) {
			t.Cleanup(util.ResetGock)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var fallbackHits atomic.Int32
			network, _, _ := setupFailoverFixture(t, ctx, failoverFixtureOpts{
				primaryLatest:  "0x3e8",
				fallbackLatest: "0x3e8",
				enableFailover: false,
				configure: func(cfgs []*common.UpstreamConfig) {
					ignoreEthCall("primary-1", "primary-2")(cfgs)
					for _, cfg := range cfgs {
						if cfg.Id == "fallback-1" || cfg.Id == "fallback-2" {
							cfg.Routing = &common.UpstreamRoutingConfig{Probe: common.ProbeModeOff}
						}
					}
				},
				network: func(cfg *common.NetworkConfig) {
					cfg.SelectionPolicy = &common.SelectionPolicyConfig{
						EvalInterval:    0,
						CapableFallback: util.BoolPtr(false),
					}
				},
				mocks: func() {
					for _, host := range []string{"rpc3.localhost", "rpc4.localhost"} {
						h := host
						gock.New("http://" + h).
							Post("").
							Persist().
							Filter(func(r *http.Request) bool {
								if r.URL.Host == h && strings.Contains(util.SafeReadBody(r), "eth_call") {
									fallbackHits.Add(1)
									return true
								}
								return false
							}).
							Reply(200).
							JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x3333"}`))
					}
				},
			})

			counter := telemetry.MetricSelectionCapableFallbackTotal.WithLabelValues("main", "evm:999", "eth_call")
			before := promUtil.ToFloat64(counter)

			req := ethCallRequest(1, "0x3e8")
			req.SetNetwork(network)
			resp, err := network.Forward(ctx, req)
			if resp != nil {
				resp.Release()
			}
			require.Error(t, err, "capableFallback=false must not rescue onto excluded fallback upstreams")
			assert.True(t, common.HasErrorCode(err, common.ErrCodeUpstreamMethodIgnored), "got %v", err)
			assert.EqualValues(t, 0, fallbackHits.Load(), "reserve upstreams must receive zero calls when capableFallback=false")
			assert.Equal(t, before, promUtil.ToFloat64(counter))
		})

		t.Run("omitted capableFallback rescues automatically with nil SelectionPolicy or custom evalFunc and failover disabled", func(t *testing.T) {
			for _, tc := range []struct {
				name    string
				network func(cfg *common.NetworkConfig)
			}{
				{
					name: "nil SelectionPolicy uses default policy with capableFallback enabled",
					network: func(cfg *common.NetworkConfig) {
						cfg.SelectionPolicy = nil
						cfg.Failover = &common.FailoverConfig{OnDefaultsExhausted: util.BoolPtr(false)}
					},
				},
				{
					name: "custom evalFunc with omitted capableFallback and failover disabled",
					network: func(cfg *common.NetworkConfig) {
						cfg.SelectionPolicy = &common.SelectionPolicyConfig{
							EvalInterval: 0,
							EvalFunc:     `(ups, _ctx) => ups.preferTag('!tier:fallback', { minHealthy: 1, fallback: 'tier:fallback' })`,
						}
						cfg.Failover = &common.FailoverConfig{OnDefaultsExhausted: util.BoolPtr(false)}
					},
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					t.Cleanup(util.ResetGock)
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()

					network, _, _ := setupFailoverFixture(t, ctx, failoverFixtureOpts{
						primaryLatest:  "0x3e8",
						fallbackLatest: "0x3e8",
						enableFailover: false,
						configure:      ignoreEthCall("primary-1", "primary-2"),
						network:        tc.network,
					})

					counter := telemetry.MetricSelectionCapableFallbackTotal.WithLabelValues("main", "evm:999", "eth_call")
					before := promUtil.ToFloat64(counter)

					got := servedAt(t, network, ctx, "0x3e8")
					assert.Contains(t, []string{"0x3333", "0x4444"}, got)
					assert.Equal(t, before+1, promUtil.ToFloat64(counter))
				})
			}
		})

		t.Run("explicit static excludeTag is never bypassed by capableFallback", func(t *testing.T) {
			t.Cleanup(util.ResetGock)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var fallbackHits atomic.Int32
			network, _, _ := setupFailoverFixture(t, ctx, failoverFixtureOpts{
				primaryLatest:  "0x3e8",
				fallbackLatest: "0x3e8",
				enableFailover: false,
				configure:      ignoreEthCall("primary-1", "primary-2"),
				network: func(cfg *common.NetworkConfig) {
					cfg.SelectionPolicy = &common.SelectionPolicyConfig{
						EvalInterval: 0,
						EvalFunc:     `(ups, _ctx) => ups.excludeTag('tier:fallback')`,
					}
				},
				mocks: func() {
					for _, host := range []string{"rpc3.localhost", "rpc4.localhost"} {
						h := host
						gock.New("http://" + h).
							Post("").
							Persist().
							Filter(func(r *http.Request) bool {
								if r.URL.Host == h && strings.Contains(util.SafeReadBody(r), "eth_call") {
									fallbackHits.Add(1)
									return true
								}
								return false
							}).
							Reply(200).
							JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x3333"}`))
					}
				},
			})

			req := ethCallRequest(1, "0x3e8")
			req.SetNetwork(network)
			resp, err := network.Forward(ctx, req)
			if resp != nil {
				resp.Release()
			}
			require.Error(t, err, "explicit excludeTag must never be bypassed by capableFallback")
			assert.True(t, common.HasErrorCode(err, common.ErrCodeUpstreamMethodIgnored), "got %v", err)
			assert.EqualValues(t, 0, fallbackHits.Load())
		})
	})
}
