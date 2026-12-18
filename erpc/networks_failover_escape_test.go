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

// headBoundedAvailability sets a moving upper lag margin (latest - 1) so
// failover-escape tests can trigger retryable and non-retryable availability
// skips deterministically.
func headBoundedAvailability() *common.EvmBlockAvailabilityConfig {
	return &common.EvmBlockAvailabilityConfig{
		Upper: &common.EvmAvailabilityBoundConfig{LatestBlockMinus: i64(1)},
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
	networkConfig.Failover = &common.FailoverConfig{OnDefaultsExhausted: util.BoolPtr(opts.enableFailover)}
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

		// Primaries at 1000 (cap 999) skip block 1002; fallbacks at 1003 (cap 1002) serve it.
		network, _, _ := setupFailoverFixture(t, ctx, failoverFixtureOpts{
			primaryLatest:  "0x3e8", // 1000
			fallbackLatest: "0x3eb", // 1003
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
			primaryLatest:  "0x3eb", // 1003
			fallbackLatest: "0x3eb", // 1003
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
			fallbackLatest: "0x3eb", // 1003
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

		// Every upstream reports 1003 (cap 1002), but the primaries return null for it.
		network, _, _ := setupFailoverFixture(t, ctx, failoverFixtureOpts{
			primaryLatest:  "0x3eb", // 1003
			fallbackLatest: "0x3eb", // 1003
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
			primaryLatest:  "0x3e9",
			fallbackLatest: "0x3e9",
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

		// Primaries at 1000 (cap 999) skip block 1002; fallbacks at 1003 (cap 1002)
		// could serve it, but a pin that excludes them must keep the request off them.
		network, _, _ := setupFailoverFixture(t, ctx, failoverFixtureOpts{
			primaryLatest:  "0x3e8", // 1000
			fallbackLatest: "0x3eb", // 1003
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
			primaryLatest:  "0x3eb", // 1003
			fallbackLatest: "0x3eb", // 1003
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
			primaryLatest:  "0x3e9",
			fallbackLatest: "0x3e9",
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

func TestNetwork_CapableUpstreamsAndThrottleDemotion(t *testing.T) {
	t.Run("CapabilitySubsetLane_RespectsPolicyAndKeepsStickyPrimary", func(t *testing.T) {
		t.Cleanup(util.ResetGock)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var primary1Calls, primary2TraceCalls, fb1TraceCalls, fb2TraceCalls atomic.Int32
		network, upsList, mt := setupFailoverFixture(t, ctx, failoverFixtureOpts{
			primaryLatest:  "0x3e9",
			fallbackLatest: "0x3e9",
			enableFailover: true,
			configure: func(cfgs []*common.UpstreamConfig) {
				// primary-1 ignores trace_block; primary-2, fallback-1, fallback-2 serve it.
				cfgs[0].IgnoreMethods = []string{"trace_block"}
			},
			network: func(cfg *common.NetworkConfig) {
				// Network-wide policy picks only the fastest primary (primary-1),
				// leaving zero trace_block-capable upstreams in the main order.
				cfg.SelectionPolicy = &common.SelectionPolicyConfig{
					EvalInterval: 0,
					EvalFunc: `(upstreams, ctx) => {
						const uncordoned = upstreams.removeCordoned();
						return uncordoned
							.excludeIf(any(blockNumberLagAbove(16), blockSecondsLagAbove(30)), { probe: false })
							.whenEmpty(() => uncordoned)
							.preferTag('!tier:fallback', { minHealthy: 1, fallback: 'tier:fallback' })
							.sortByScore(PREFER_FASTEST)
							.stickyPrimary({ hysteresis: 0.30, minSwitchInterval: '30s' })
							.take(1);
					}`,
				}
			},
			mocks: func() {
				gock.New("http://rpc1.localhost").Post("").Persist().
					Filter(func(r *http.Request) bool {
						if r.URL.Host != "rpc1.localhost" || !strings.Contains(util.SafeReadBody(r), "eth_call") {
							return false
						}
						primary1Calls.Add(1)
						return true
					}).
					Reply(200).
					JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1111"}`))

				gock.New("http://rpc2.localhost").Post("").Persist().
					Filter(func(r *http.Request) bool {
						if r.URL.Host != "rpc2.localhost" || !strings.Contains(util.SafeReadBody(r), "trace_block") {
							return false
						}
						primary2TraceCalls.Add(1)
						return true
					}).
					Reply(200).
					JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":[{"type":"call","from":"primary-2"}]}`))

				gock.New("http://rpc3.localhost").Post("").Persist().
					Filter(func(r *http.Request) bool {
						if r.URL.Host != "rpc3.localhost" || !strings.Contains(util.SafeReadBody(r), "trace_block") {
							return false
						}
						fb1TraceCalls.Add(1)
						return true
					}).
					Reply(200).
					JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":[{"type":"call","from":"fallback-1"}]}`))

				gock.New("http://rpc4.localhost").Post("").Persist().
					Filter(func(r *http.Request) bool {
						if r.URL.Host != "rpc4.localhost" || !strings.Contains(util.SafeReadBody(r), "trace_block") {
							return false
						}
						fb2TraceCalls.Add(1)
						return true
					}).
					Reply(200).
					JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":[{"type":"call","from":"fallback-2"}]}`))
			},
		})

		upsByID := map[string]*upstream.Upstream{}
		for _, u := range upsList {
			upsByID[u.Id()] = u
		}
		// Seed primary-1 fastest so wildcard .take(1) picks only primary-1;
		// cordon fallback-2 so removeCordoned keeps it out.
		for range 50 {
			mt.RecordUpstreamRequest(upsByID["primary-1"], "*", common.DataFinalityStateUnknown)
			mt.RecordUpstreamDuration(upsByID["primary-1"], "*", 5*time.Millisecond, true, "none", common.DataFinalityStateUnknown, "test")
			mt.RecordUpstreamRequest(upsByID["primary-2"], "*", common.DataFinalityStateUnknown)
			mt.RecordUpstreamDuration(upsByID["primary-2"], "*", 500*time.Millisecond, true, "none", common.DataFinalityStateUnknown, "test")
		}
		mt.Cordon(upsByID["fallback-2"], "*", "maintenance")
		policy.AdvanceEvalNowForTest(network.policyEngine, network.networkId, "*", 60*time.Second)
		policy.TickForTest(network.policyEngine, network.networkId, "*")

		// trace_block has 0 capable upstreams in the wildcard order ([primary-1]),
		// so selectionOrder evaluates the capability-subset lane on [primary-2, fallback-1, fallback-2]:
		// removeCordoned drops fallback-2, preferTag('!tier:fallback') picks primary-2.
		traceReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"trace_block","params":["0x1"]}`))
		traceReq.SetNetwork(network)
		resp, err := network.Forward(ctx, traceReq)
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, "primary-2", resp.UpstreamId())
		resp.Release()
		assert.Equal(t, int32(1), primary2TraceCalls.Load())
		assert.Equal(t, int32(0), fb1TraceCalls.Load(), "preferTag('!tier:fallback') must keep fallback-1 unused")
		assert.Equal(t, int32(0), fb2TraceCalls.Load(), "removeCordoned must keep cordoned fallback-2 unused")

		// Network-wide sticky primary remains primary-1 for eth_call.
		policy.TickForTest(network.policyEngine, network.networkId, "*")
		callReq := ethCallRequest(2, "0x3e8")
		callReq.SetNetwork(network)
		callResp, err := network.Forward(ctx, callReq)
		require.NoError(t, err)
		require.NotNil(t, callResp)
		assert.Equal(t, "primary-1", callResp.UpstreamId())
		callResp.Release()
		assert.Equal(t, int32(1), primary1Calls.Load())
	})

	t.Run("StatefulMethod_NotRescuedAndNotEscaped", func(t *testing.T) {
		t.Cleanup(util.ResetGock)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var primary2FilterCalls, fb1FilterCalls atomic.Int32
		network, upsList, mt := setupFailoverFixture(t, ctx, failoverFixtureOpts{
			primaryLatest:  "0x3e8",
			fallbackLatest: "0x3e8",
			enableFailover: true,
			configure: func(cfgs []*common.UpstreamConfig) {
				// primary-1 ignores eth_newFilter (supports polling only);
				// primary-2 and fallback-1 serve eth_newFilter.
				cfgs[0].IgnoreMethods = []string{"eth_newFilter"}
			},
			network: func(cfg *common.NetworkConfig) {
				require.NoError(t, cfg.SetDefaults(nil, nil))
				cfg.SelectionPolicy = &common.SelectionPolicyConfig{
					EvalInterval: 0,
					EvalFunc:     `(upstreams, _ctx) => upstreams.byId('primary-1')`,
				}
			},
			mocks: func() {
				gock.New("http://rpc2.localhost").Post("").Persist().
					Filter(func(r *http.Request) bool {
						if r.URL.Host != "rpc2.localhost" || !strings.Contains(util.SafeReadBody(r), "eth_newFilter") {
							return false
						}
						primary2FilterCalls.Add(1)
						return true
					}).
					Reply(200).
					JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":"0xfilter2"}`))

				gock.New("http://rpc3.localhost").Post("").Persist().
					Filter(func(r *http.Request) bool {
						if r.URL.Host != "rpc3.localhost" || !strings.Contains(util.SafeReadBody(r), "eth_newFilter") {
							return false
						}
						fb1FilterCalls.Add(1)
						return true
					}).
					Reply(200).
					JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":"0xfilterfb"}`))
			},
		})
		_ = upsList
		_ = mt
		policy.TickForTest(network.policyEngine, network.networkId, "*")

		// 1. Pre-dispatch capability-subset lane must NOT substitute primary-2
		// for stateful eth_newFilter when the policy selected primary-1.
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_newFilter","params":[{}]}`))
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		if resp != nil {
			resp.Release()
		}
		require.Error(t, err)
		assert.Equal(t, int32(0), primary2FilterCalls.Load(), "stateful method must not be rescued onto excluded primary-2")
		assert.Equal(t, int32(0), fb1FilterCalls.Load(), "stateful method must not escape to fallback-1")

		// 2. When the single targeted upstream serves eth_newFilter and returns
		// HTTP 429, failover.onDefaultsExhausted must NOT escape to fallback-1.
		gock.New("http://rpc2.localhost").Post("").Times(1).
			Filter(func(r *http.Request) bool {
				return r.URL.Host == "rpc2.localhost" && strings.Contains(util.SafeReadBody(r), "eth_newBlockFilter")
			}).
			Reply(429).
			JSON([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":429,"message":"rate limit"}}`))
		gock.New("http://rpc3.localhost").Post("").Persist().
			Filter(func(r *http.Request) bool {
				if r.URL.Host != "rpc3.localhost" || !strings.Contains(util.SafeReadBody(r), "eth_newBlockFilter") {
					return false
				}
				fb1FilterCalls.Add(1)
				return true
			}).
			Reply(200).
			JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":"0xfilterfb"}`))

		policy.OverrideOrderForTest(network.policyEngine, network.networkId, "primary-2")
		req2 := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":2,"method":"eth_newBlockFilter","params":[]}`))
		req2.SetNetwork(network)
		resp2, err2 := network.Forward(ctx, req2)
		if resp2 != nil {
			resp2.Release()
		}
		require.Error(t, err2)
		assert.Equal(t, int32(0), fb1FilterCalls.Load(), "stateful eth_newBlockFilter must not escape to fallback-1 on 429")
	})

	t.Run("DefaultPolicy_ThrottleDemotionRetries429", func(t *testing.T) {
		t.Cleanup(util.ResetGock)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var primary1Calls, primary2Calls atomic.Int32
		network, upsList, mt := setupFailoverFixture(t, ctx, failoverFixtureOpts{
			primaryLatest:  "0x3e9",
			fallbackLatest: "0x3e9",
			enableFailover: false,
			mocks: func() {
				// First call to primary-1 succeeds; second returns 429.
				gock.New("http://rpc1.localhost").Post("").Times(1).
					Filter(func(r *http.Request) bool {
						if r.URL.Host != "rpc1.localhost" || !strings.Contains(util.SafeReadBody(r), "eth_call") {
							return false
						}
						primary1Calls.Add(1)
						return true
					}).
					Reply(200).
					JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1111"}`))
				gock.New("http://rpc1.localhost").Post("").Persist().
					Filter(func(r *http.Request) bool {
						if r.URL.Host != "rpc1.localhost" || !strings.Contains(util.SafeReadBody(r), "eth_call") {
							return false
						}
						primary1Calls.Add(1)
						return true
					}).
					Reply(429).
					JSON([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":429,"message":"rate limited"}}`))

				gock.New("http://rpc2.localhost").Post("").Persist().
					Filter(func(r *http.Request) bool {
						if r.URL.Host != "rpc2.localhost" || !strings.Contains(util.SafeReadBody(r), "eth_call") {
							return false
						}
						primary2Calls.Add(1)
						return true
					}).
					Reply(200).
					JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x2222"}`))
			},
		})

		upsByID := map[string]*upstream.Upstream{}
		for _, u := range upsList {
			upsByID[u.Id()] = u
		}
		// Seed primary-1 healthy, primary-2 heavily throttled (>40% even with
		// state-poller traffic) and synced.
		for range 50 {
			mt.RecordUpstreamRequest(upsByID["primary-1"], "*", common.DataFinalityStateUnknown)
			mt.RecordUpstreamDuration(upsByID["primary-1"], "*", 10*time.Millisecond, true, "none", common.DataFinalityStateUnknown, "test")
		}
		for range 60 {
			mt.RecordUpstreamRequest(upsByID["primary-2"], "*", common.DataFinalityStateUnknown)
			mt.RecordUpstreamRemoteRateLimited(ctx, upsByID["primary-2"], "*", nil)
		}
		policy.TickForTest(network.policyEngine, network.networkId, "*")

		// 1. Healthy primary-1 serves normal traffic; demoted primary-2 gets 0 hits.
		req1 := ethCallRequest(1, "0x3e8")
		req1.SetNetwork(network)
		resp1, err := network.Forward(ctx, req1)
		require.NoError(t, err)
		require.NotNil(t, resp1)
		assert.Equal(t, "primary-1", resp1.UpstreamId())
		resp1.Release()
		assert.Equal(t, int32(1), primary1Calls.Load())
		assert.Equal(t, int32(0), primary2Calls.Load())

		// 2. When primary-1 returns HTTP 429, Forward retries on demoted primary-2
		// in the same loop and succeeds.
		req2 := ethCallRequest(2, "0x3e8")
		req2.SetNetwork(network)
		resp2, err := network.Forward(ctx, req2)
		require.NoError(t, err)
		require.NotNil(t, resp2)
		assert.Equal(t, "primary-2", resp2.UpstreamId())
		resp2.Release()
		assert.Equal(t, int32(1), primary2Calls.Load())
	})

	t.Run("DefaultOnFailoverEscape_UsesPrepareCandidatesGasCap", func(t *testing.T) {
		t.Cleanup(util.ResetGock)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var fb1Calls, fb2Calls atomic.Int32
		network, _, _ := setupFailoverFixture(t, ctx, failoverFixtureOpts{
			primaryLatest:  "0x3e9",
			fallbackLatest: "0x3e9",
			configure: func(cfgs []*common.UpstreamConfig) {
				// fallback-1 (first in registry) has 50M gas cap; fallback-2 has 600M.
				// Turn off shadow probes on fallbacks so only client escape calls are counted.
				cfgs[2].Evm.CallGasCap = 50_000_000
				cfgs[2].Routing = &common.UpstreamRoutingConfig{Probe: common.ProbeModeOff}
				cfgs[3].Evm.CallGasCap = 600_000_000
				cfgs[3].Routing = &common.UpstreamRoutingConfig{Probe: common.ProbeModeOff}
			},
			network: func(cfg *common.NetworkConfig) {
				// Omit Failover entirely to verify onDefaultsExhausted defaults to true.
				cfg.Failover = nil
			},
			mocks: func() {
				for _, host := range []string{"rpc1.localhost", "rpc2.localhost"} {
					host := host
					gock.New("http://" + host).Post("").Persist().
						Filter(func(r *http.Request) bool {
							return r.URL.Host == host && strings.Contains(util.SafeReadBody(r), "eth_call")
						}).
						Reply(429).
						JSON([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":429,"message":"rate limited"}}`))
				}
				gock.New("http://rpc3.localhost").Post("").Persist().
					Filter(func(r *http.Request) bool {
						if r.URL.Host != "rpc3.localhost" || !strings.Contains(util.SafeReadBody(r), "eth_call") {
							return false
						}
						fb1Calls.Add(1)
						return true
					}).
					Reply(200).
					JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x3333"}`))
				gock.New("http://rpc4.localhost").Post("").Persist().
					Filter(func(r *http.Request) bool {
						if r.URL.Host != "rpc4.localhost" || !strings.Contains(util.SafeReadBody(r), "eth_call") {
							return false
						}
						fb2Calls.Add(1)
						return true
					}).
					Reply(200).
					JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x4444"}`))
			},
		})
		policy.TickForTest(network.policyEngine, network.networkId, "*")

		// 100M gas eth_call exceeds fallback-1's 50M cap; prepareCandidates must
		// put fallback-2 (600M cap) ahead of fallback-1 on the default-on escape.
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001","gas":"0x5f5e100"},"0x3e8"]}`))
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, "fallback-2", resp.UpstreamId())
		resp.Release()
		assert.Equal(t, int32(0), fb1Calls.Load(), "gas-short fallback-1 must be ordered after fallback-2")
		assert.Equal(t, int32(1), fb2Calls.Load())
	})
}
