package erpc

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/architecture/svm"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/health"
	"github.com/erpc/erpc/thirdparty"
	"github.com/erpc/erpc/upstream"
	"github.com/erpc/erpc/util"
	"github.com/h2non/gock"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// svmNet wires up a minimal Network + registry for a single SVM mainnet-beta
// project. All upstreams passed in must already carry type:svm + svm.cluster.
func setupTestSvmNetwork(t *testing.T, ctx context.Context, upstreams []*common.UpstreamConfig) *Network {
	t.Helper()
	return setupTestSvmNetworkWithConfig(t, ctx, nil, upstreams)
}

// setupTestSvmNetworkWithConfig is setupTestSvmNetwork with configure applied to
// the network config (failsafe, directive defaults), defaulted as config
// loading does.
func setupTestSvmNetworkWithConfig(t *testing.T, ctx context.Context, configure func(*common.NetworkConfig), upstreams []*common.UpstreamConfig) *Network {
	t.Helper()

	rateLimitersRegistry, _ := upstream.NewRateLimitersRegistry(context.Background(), &common.RateLimiterConfig{}, &log.Logger)
	metricsTracker := health.NewTracker(&log.Logger, "test", time.Minute)

	vr := thirdparty.NewVendorsRegistry()
	pr, err := thirdparty.NewProvidersRegistry(&log.Logger, vr, []*common.ProviderConfig{}, nil)
	require.NoError(t, err)

	sharedStateCfg := &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: common.DriverMemory,
			Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
		},
		LockMaxWait:     common.Duration(200 * time.Millisecond),
		UpdateMaxWait:   common.Duration(200 * time.Millisecond),
		FallbackTimeout: common.Duration(3 * time.Second),
		LockTtl:         common.Duration(4 * time.Second),
	}
	sharedStateCfg.SetDefaults("test")
	ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, sharedStateCfg)
	require.NoError(t, err)

	upstreamsRegistry := upstream.NewUpstreamsRegistry(
		ctx, &log.Logger, "test",
		upstreams, ssr, rateLimitersRegistry, vr, pr,
		nil, metricsTracker, nil,
	)

	networkConfig := &common.NetworkConfig{
		Architecture: common.ArchitectureSvm,
		Svm: &common.SvmNetworkConfig{
			Cluster:    "mainnet-beta",
			Commitment: "confirmed",
		},
	}
	if configure != nil {
		configure(networkConfig)
		require.NoError(t, networkConfig.SetDefaults(upstreams, nil))
	}
	network, err := NewNetwork(
		ctx, &log.Logger, "test", networkConfig,
		rateLimitersRegistry, upstreamsRegistry, metricsTracker, nil,
	)
	stopAtEnd(t, network)
	require.NoError(t, err)

	upstreamsRegistry.Bootstrap(ctx)
	time.Sleep(100 * time.Millisecond)
	require.NoError(t, upstreamsRegistry.PrepareUpstreamsForNetwork(ctx, util.SvmNetworkId("", "mainnet-beta")))
	// Allow state poller to run one tick.
	time.Sleep(150 * time.Millisecond)
	return network
}

// setupTestSvmNetworkWithConsensus is like setupTestSvmNetwork but attaches a
// 2-of-N consensus policy scoped to the given finality states (e.g. Realtime for
// getSignaturesForAddress).
func setupTestSvmNetworkWithConsensus(
	t *testing.T,
	ctx context.Context,
	upstreams []*common.UpstreamConfig,
	matchFinality []common.DataFinalityState,
) *Network {
	t.Helper()

	rateLimitersRegistry, _ := upstream.NewRateLimitersRegistry(context.Background(), &common.RateLimiterConfig{}, &log.Logger)
	metricsTracker := health.NewTracker(&log.Logger, "test", time.Minute)

	vr := thirdparty.NewVendorsRegistry()
	pr, err := thirdparty.NewProvidersRegistry(&log.Logger, vr, []*common.ProviderConfig{}, nil)
	require.NoError(t, err)

	sharedStateCfg := &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: common.DriverMemory,
			Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
		},
		LockMaxWait:     common.Duration(200 * time.Millisecond),
		UpdateMaxWait:   common.Duration(200 * time.Millisecond),
		FallbackTimeout: common.Duration(3 * time.Second),
		LockTtl:         common.Duration(4 * time.Second),
	}
	sharedStateCfg.SetDefaults("test")
	ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, sharedStateCfg)
	require.NoError(t, err)

	upstreamsRegistry := upstream.NewUpstreamsRegistry(
		ctx, &log.Logger, "test",
		upstreams, ssr, rateLimitersRegistry, vr, pr,
		nil, metricsTracker, nil,
	)

	participants := len(upstreams)
	if participants < 2 {
		participants = 2
	}
	netCfg := &common.NetworkConfig{
		Architecture: common.ArchitectureSvm,
		Svm: &common.SvmNetworkConfig{
			Cluster:    "mainnet-beta",
			Commitment: "confirmed",
		},
		Failsafe: []*common.FailsafeConfig{{
			MatchMethod:   "*",
			MatchFinality: matchFinality,
			Consensus: &common.ConsensusPolicyConfig{
				MaxParticipants:    participants,
				AgreementThreshold: 2,
			},
		}},
	}
	require.NoError(t, netCfg.SetDefaults(upstreams, nil))

	network, err := NewNetwork(
		ctx, &log.Logger, "test", netCfg,
		rateLimitersRegistry, upstreamsRegistry, metricsTracker, nil,
	)
	stopAtEnd(t, network)
	require.NoError(t, err)

	upstreamsRegistry.Bootstrap(ctx)
	time.Sleep(100 * time.Millisecond)
	require.NoError(t, upstreamsRegistry.PrepareUpstreamsForNetwork(ctx, util.SvmNetworkId("", "mainnet-beta")))
	time.Sleep(150 * time.Millisecond)
	return network
}

func svmUpstreamConfig(id, host string) *common.UpstreamConfig {
	return &common.UpstreamConfig{
		Id:       id,
		Type:     common.UpstreamTypeSvm,
		Endpoint: "http://" + host,
		Svm:      &common.SvmUpstreamConfig{Cluster: "mainnet-beta"},
	}
}

// svmProjectForward reproduces the production project-layer path
// (PreparedProject.doForward): it runs HandleProjectPreForward — which is where
// commitment injection and the getGenesisHash short-circuit live — before
// delegating to network.Forward, and then applies HandleNetworkPostForward
// (where the getSlot indexing-lag clamp and other network-level hooks live).
// Tests must use this instead of calling net.Forward directly.
func svmProjectForward(ctx context.Context, net *Network, req *common.NormalizedRequest) (*common.NormalizedResponse, error) {
	h := net.architectureHandler
	if h != nil {
		if handled, resp, err := h.HandleProjectPreForward(ctx, net, req); handled {
			return h.HandleNetworkPostForward(ctx, net, req, resp, err)
		}
	}
	resp, err := net.Forward(ctx, req)
	if h != nil {
		return h.HandleNetworkPostForward(ctx, net, req, resp, err)
	}
	return resp, err
}

// TestSvm_GetSlot_BasicProxy verifies that a getSlot request is forwarded to
// the upstream and the result is returned to the caller. This is the smoke
// test for the whole SVM pipeline (handler registration, client creation,
// architectureHandler dispatch).
func TestSvm_GetSlot_BasicProxy(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForSvmStatePoller("svm-basic-rpc1.localhost", 1000, 990)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Primary user-facing mock — getAccountInfo returning a canned account blob.
	gock.New("http://svm-basic-rpc1.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			return r.URL.Host == "svm-basic-rpc1.localhost" &&
				strings.Contains(util.SafeReadBody(r), `"method":"getAccountInfo"`)
		}).
		Reply(200).
		BodyString(`{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":1000},"value":{"lamports":42}}}`)

	net := setupTestSvmNetwork(t, ctx, []*common.UpstreamConfig{svmUpstreamConfig("rpc1", "svm-basic-rpc1.localhost")})
	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"getAccountInfo","params":["pubkey"]}`))
	resp, err := svmProjectForward(ctx, net, req)
	require.NoError(t, err)
	require.NotNil(t, resp)

	jrr, err := resp.JsonRpcResponse()
	require.NoError(t, err)
	assert.Contains(t, string(jrr.GetResultBytes()), `"lamports":42`)
}

// TestSvm_GetGenesisHash_ShortCircuitForKnownCluster confirms the
// projectPreForward hook answers getGenesisHash locally — no upstream RPC
// call is made. A pending gock mock would leak if the upstream were hit.
func TestSvm_GetGenesisHash_ShortCircuitForKnownCluster(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForSvmStatePoller("svm-genesis-rpc1.localhost", 1000, 990)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	net := setupTestSvmNetwork(t, ctx, []*common.UpstreamConfig{svmUpstreamConfig("rpc1", "svm-genesis-rpc1.localhost")})

	// The SvmArchitectureHandler.HandleProjectPreForward is only invoked from the
	// project-level doForward path. Network-level Forward bypasses it. Invoke it
	// directly to verify the short-circuit behavior.
	h, err := common.GetArchitectureHandler(common.ArchitectureSvm)
	require.NoError(t, err)

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"getGenesisHash","params":[]}`))
	handled, resp, err := h.HandleProjectPreForward(ctx, net, req)
	require.NoError(t, err)
	require.True(t, handled, "getGenesisHash should be handled locally")
	require.NotNil(t, resp)

	jrr, err := resp.JsonRpcResponse()
	require.NoError(t, err)
	expected, _ := common.KnownGenesisHash("", "mainnet-beta")
	assert.Contains(t, string(jrr.GetResultBytes()), expected)
}

// TestSvm_Failover confirms network-scope retry routes past a failing upstream.
// Primary returns HTTP 500; secondary succeeds. The caller must see the
// secondary's result.
func TestSvm_Failover(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForSvmStatePoller("svm-failover-rpc1.localhost", 1000, 990)
	util.SetupMocksForSvmStatePoller("svm-failover-rpc2.localhost", 1000, 990)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Match user-facing getSlot calls by the injected commitment level. The
	// network config in setupTestSvmNetwork uses Commitment:"confirmed", so the
	// injection hook stamps that onto every outgoing getSlot from a user request.
	// State-poller getSlot calls use "processed" and "finalized", so this filter
	// isolates just the user path.
	gock.New("http://svm-failover-rpc1.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			if r.URL.Host != "svm-failover-rpc1.localhost" {
				return false
			}
			body := util.SafeReadBody(r)
			return strings.Contains(body, `"method":"getSlot"`) &&
				strings.Contains(body, `"commitment":"confirmed"`)
		}).
		Reply(500).
		BodyString(`{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"Internal error"}}`)

	gock.New("http://svm-failover-rpc2.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			if r.URL.Host != "svm-failover-rpc2.localhost" {
				return false
			}
			body := util.SafeReadBody(r)
			return strings.Contains(body, `"method":"getSlot"`) &&
				strings.Contains(body, `"commitment":"confirmed"`)
		}).
		Reply(200).
		BodyString(`{"jsonrpc":"2.0","id":1,"result":1234}`)

	net := setupTestSvmNetwork(t, ctx, []*common.UpstreamConfig{
		svmUpstreamConfig("rpc1", "svm-failover-rpc1.localhost"),
		svmUpstreamConfig("rpc2", "svm-failover-rpc2.localhost"),
	})
	// Pin the order — without this, score-based selection may pick rpc2 first and
	// the test's "primary fails, secondary succeeds" invariant becomes untestable.
	net.PinUpstreamOrderForTest("rpc1", "rpc2")

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"getSlot","params":[]}`))
	resp, err := svmProjectForward(ctx, net, req)
	require.NoError(t, err)
	jrr, err := resp.JsonRpcResponse()
	require.NoError(t, err)
	assert.Contains(t, string(jrr.GetResultBytes()), "1234")
}

// TestSvm_SendTransaction_FailsOverOnTransientInfraError verifies that signed
// Solana transaction broadcasts fail over cleanly on transient upstream errors
// (500 / -32005 Node behind), matching EVM eth_sendRawTransaction symmetry.
// Genuinely non-idempotent requestAirdrop stays strictly single-dispatch.
func TestSvm_SendTransaction_FailsOverOnTransientInfraError(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForSvmStatePoller("svm-sendtx-rpc1.localhost", 1000, 990)
	util.SetupMocksForSvmStatePoller("svm-sendtx-rpc2.localhost", 1000, 990)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const validSig = "5VERv8NMvzbJMEkV8xnrLkEaWRtSz9CosKDYjCJjBRnbJLgp8uirBgmQpjKhoR4tjF3ZpRzrFmBV6UjKdiSZkQUW"

	// Primary: sendTransaction fails with transient -32005 Node behind.
	gock.New("http://svm-sendtx-rpc1.localhost").
		Post("").
		Times(1).
		Filter(func(r *http.Request) bool {
			return r.URL.Host == "svm-sendtx-rpc1.localhost" &&
				strings.Contains(util.SafeReadBody(r), `"method":"sendTransaction"`)
		}).
		Reply(500).
		BodyString(`{"jsonrpc":"2.0","id":1,"error":{"code":-32005,"message":"Node behind"}}`)

	// Secondary: healthy peer accepts the signed transaction.
	gock.New("http://svm-sendtx-rpc2.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			return r.URL.Host == "svm-sendtx-rpc2.localhost" &&
				strings.Contains(util.SafeReadBody(r), `"method":"sendTransaction"`)
		}).
		Reply(200).
		BodyString(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":%q}`, validSig))

	net := setupTestSvmNetwork(t, ctx, []*common.UpstreamConfig{
		svmUpstreamConfig("rpc1", "svm-sendtx-rpc1.localhost"),
		svmUpstreamConfig("rpc2", "svm-sendtx-rpc2.localhost"),
	})
	net.PinUpstreamOrderForTest("rpc1", "rpc2")

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"sendTransaction","params":["base64tx"]}`))
	resp, err := svmProjectForward(ctx, net, req)
	require.NoError(t, err, "sendTransaction must fail over on transient 500/-32005")
	require.NotNil(t, resp)
	jrr, jerr := resp.JsonRpcResponse()
	require.NoError(t, jerr)
	assert.Equal(t, fmt.Sprintf("%q", validSig), string(jrr.GetResultBytes()))
}

// TestSvm_GenesisHashMismatch_FailsBootstrap verifies that an upstream
// configured for mainnet-beta but actually returning a different genesis
// hash is rejected during bootstrap. This guards against accidental
// cross-cluster mis-configuration where an RPC endpoint points at devnet
// but is listed under mainnet-beta.
func TestSvm_GenesisHashMismatch_FailsBootstrap(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)

	// getGenesisHash returns the devnet hash even though the config says mainnet-beta.
	// KnownGenesisHash("mainnet-beta") returns the Solana mainnet genesis; we return
	// devnet's to force a mismatch. Registered BEFORE SetupMocksForSvmStatePoller
	// (which also mocks getGenesisHash, with the mainnet hash) so gock's
	// registration-order match picks this devnet override.
	devnetHash, _ := common.KnownGenesisHash("", "devnet")
	gock.New("http://svm-mismatch-rpc1.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			return r.URL.Host == "svm-mismatch-rpc1.localhost" &&
				strings.Contains(util.SafeReadBody(r), `"method":"getGenesisHash"`)
		}).
		Reply(200).
		BodyString(`{"jsonrpc":"2.0","id":1,"result":"` + devnetHash + `"}`)

	util.SetupMocksForSvmStatePoller("svm-mismatch-rpc1.localhost", 1000, 990)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Build registry directly so we can observe the bootstrap error — setupTestSvmNetwork
	// would require.NoError on PrepareUpstreamsForNetwork and fail the test prematurely.
	rateLimiters, _ := upstream.NewRateLimitersRegistry(context.Background(), &common.RateLimiterConfig{}, &log.Logger)
	mt := health.NewTracker(&log.Logger, "test", time.Minute)
	vr := thirdparty.NewVendorsRegistry()
	pr, _ := thirdparty.NewProvidersRegistry(&log.Logger, vr, []*common.ProviderConfig{}, nil)
	sharedStateCfg := &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: common.DriverMemory,
			Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
		},
		LockMaxWait: common.Duration(200 * time.Millisecond), UpdateMaxWait: common.Duration(200 * time.Millisecond),
		FallbackTimeout: common.Duration(3 * time.Second), LockTtl: common.Duration(4 * time.Second),
	}
	sharedStateCfg.SetDefaults("test")
	ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, sharedStateCfg)
	require.NoError(t, err)

	upCfg := &common.UpstreamConfig{
		Id:       "rpc1",
		Type:     common.UpstreamTypeSvm,
		Endpoint: "http://svm-mismatch-rpc1.localhost",
		Svm:      &common.SvmUpstreamConfig{Cluster: "mainnet-beta"},
	}
	reg := upstream.NewUpstreamsRegistry(
		ctx, &log.Logger, "test",
		[]*common.UpstreamConfig{upCfg}, ssr, rateLimiters, vr, pr,
		nil, mt, nil,
	)
	reg.Bootstrap(ctx)
	// Give bootstrap a moment to run detectFeatures + state poller + genesis check.
	time.Sleep(300 * time.Millisecond)

	// Short-deadline context: Prepare waits for at least one ready upstream; with
	// bootstrap failing there will never be one, so we want the wait to time out
	// quickly. The assertion is on the initializer status, not the Prepare error.
	shortCtx, shortCancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer shortCancel()
	_ = reg.PrepareUpstreamsForNetwork(shortCtx, util.SvmNetworkId("", "mainnet-beta"))

	// The upstream must not be registered for this network because its bootstrap
	// task failed with a genesis-hash mismatch.
	status := reg.GetInitializer().Status()
	found := false
	for _, task := range status.Tasks {
		if strings.Contains(task.Name, "rpc1") && task.Err != nil {
			if strings.Contains(task.Err.Error(), "genesis hash mismatch") {
				found = true
				break
			}
		}
	}
	assert.True(t, found, "expected a bootstrap task to fail with 'genesis hash mismatch', got tasks: %+v", status.Tasks)
}

// TestSvm_CacheHit_ServedFromCacheOnSecondRequest proves the cache DAL is
// reachable through Network.Forward: the first request hits the upstream and
// writes to the cache; the second identical request is served from cache
// without contacting the upstream. If retry or handler plumbing regresses and
// the cache is bypassed, the second request would re-hit the (exhausted)
// gock mock and either fail or fall through to a real HTTP request.
func TestSvm_CacheHit_ServedFromCacheOnSecondRequest(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForSvmStatePoller("svm-cache-rpc1.localhost", 1000, 990)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Upstream mock responds exactly ONCE. A second call would leave the mock
	// exhausted — gock would either 404 or pass through to the real network.
	// Either behavior would differ from a successful cache hit, so the assertion
	// is simply that both calls return the same cached payload.
	gock.New("http://svm-cache-rpc1.localhost").
		Post("").
		Times(1).
		Filter(func(r *http.Request) bool {
			return r.URL.Host == "svm-cache-rpc1.localhost" &&
				strings.Contains(util.SafeReadBody(r), `"method":"getBlock"`)
		}).
		Reply(200).
		BodyString(`{"jsonrpc":"2.0","id":1,"result":{"blockhash":"cached-block-42","parentSlot":41}}`)

	net := setupTestSvmNetwork(t, ctx, []*common.UpstreamConfig{
		svmUpstreamConfig("rpc1", "svm-cache-rpc1.localhost"),
	})

	// Build a minimal SVM cache backed by memory and attach it to the network.
	// In production networks_registry.prepareNetwork does this wiring; the test
	// helper setupTestSvmNetwork doesn't, so we plug it in directly.
	cache, err := svm.NewSvmJsonRpcCache(ctx, &log.Logger, &common.CacheConfig{
		Connectors: []*common.ConnectorConfig{
			{Id: "mem", Driver: common.DriverMemory,
				Memory: &common.MemoryConnectorConfig{MaxItems: 1000, MaxTotalSize: "1MB"}},
		},
		Policies: []*common.CachePolicyConfig{
			{Connector: "mem", Network: "svm:*", Method: "*",
				Finality: common.DataFinalityStateFinalized},
		},
	})
	require.NoError(t, err)
	net.cacheDal = cache

	// First request — upstream handles it, result lands in cache.
	body := []byte(`{"jsonrpc":"2.0","id":1,"method":"getBlock","params":[42,{"commitment":"finalized"}]}`)
	resp1, err := svmProjectForward(ctx, net, common.NewNormalizedRequest(body))
	require.NoError(t, err)
	require.NotNil(t, resp1)
	jrr1, err := resp1.JsonRpcResponse()
	require.NoError(t, err)
	assert.Contains(t, string(jrr1.GetResultBytes()), "cached-block-42")

	// Let Ristretto flush the admission buffer so the Set is visible.
	time.Sleep(50 * time.Millisecond)

	// Second request with identical body — served from cache. The gock mock was
	// Times(1), so if we re-hit the upstream we'd get a different outcome.
	resp2, err := svmProjectForward(ctx, net, common.NewNormalizedRequest(body))
	require.NoError(t, err)
	require.NotNil(t, resp2)
	jrr2, err := resp2.JsonRpcResponse()
	require.NoError(t, err)
	assert.Contains(t, string(jrr2.GetResultBytes()), "cached-block-42",
		"second identical request must be served from cache")
}

// TestSvm_ConfigLessRead_ReachesUpstreamWithConfig: some providers answer
// -32602 "missing value for required argument 1" to getBlock/getTransaction
// sent without the optional config object, so eRPC never forwards those
// config-less. With no network default it appends `{}` (agave's defaults);
// with one it appends the commitment, as before. The mock matches only the
// expected params, so a config-less forward fails the request.
func TestSvm_ConfigLessRead_ReachesUpstreamWithConfig(t *testing.T) {
	cases := []struct {
		name, commitment, method, params, wantParams string
	}{
		{"getBlock/no-default", "", "getBlock", `[42]`, `"params":[42,{}]`},
		{"getTransaction/no-default", "", "getTransaction", `["sig1"]`, `"params":["sig1",{}]`},
		{"getBlock/default", "finalized", "getBlock", `[42]`, `"params":[42,{"commitment":"finalized"}]`},
		{"getTransaction/default", "finalized", "getTransaction", `["sig1"]`, `"params":["sig1",{"commitment":"finalized"}]`},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			util.ResetGock()
			t.Cleanup(util.ResetGock)
			host := fmt.Sprintf("svm-configless-%d.localhost", i)
			util.SetupMocksForSvmStatePoller(host, 1000, 990)

			var sent string
			gock.New("http://" + host).
				Post("").
				Times(1).
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					if r.URL.Host != host || !strings.Contains(body, `"method":"`+tc.method+`"`) {
						return false
					}
					sent = body
					return strings.Contains(body, tc.wantParams)
				}).
				Reply(200).
				BodyString(`{"jsonrpc":"2.0","id":1,"result":{"answered":true}}`)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			net, _ := setupTestSvmNetworkWithCommitment(t, ctx, tc.commitment, []*common.UpstreamConfig{
				svmUpstreamConfig("rpc1", host),
			})

			body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`, tc.method, tc.params)
			resp, err := svmProjectForward(ctx, net, common.NewNormalizedRequest([]byte(body)))
			require.NoError(t, err, "upstream saw %s", sent)
			jrr, err := resp.JsonRpcResponse()
			require.NoError(t, err)
			assert.Contains(t, string(jrr.GetResultBytes()), `"answered":true`, "upstream saw %s", sent)
		})
	}
}

// TestSvm_MixedProjectWithEvm verifies that a single PreparedProject can route
// traffic for both an EVM network and an SVM network without the two paths
// contaminating each other. Regression guard for the ArchitectureHandler
// dispatch: if a later refactor accidentally routes SVM through EVM hooks (or
// the reverse), this test fails immediately because the mocks are strictly
// partitioned by Host and by method namespace.
func TestSvm_MixedProjectWithEvm(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)

	// Boot both architectures' state pollers against isolated hosts.
	util.SetupMocksForEvmStatePoller() // EVM poller uses rpc1.localhost
	util.SetupMocksForSvmStatePoller("svm-mixed-rpc1.localhost", 1000, 990)

	// EVM user-facing mock: eth_call against rpc1.localhost. The host guard is
	// critical — gock evaluates every mock's filter against every request, so
	// without the check this filter would trip on SVM requests routed to a
	// different host.
	gock.New("http://rpc1.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			if r.URL.Host != "rpc1.localhost" {
				return false
			}
			body := util.SafeReadBody(r)
			if strings.Contains(body, `"method":"getAccountInfo"`) ||
				strings.Contains(body, `"method":"getSlot"`) {
				t.Errorf("EVM upstream received SVM-shaped body: %s", body)
				return false
			}
			return strings.Contains(body, `"method":"eth_call"`)
		}).
		Reply(200).
		BodyString(`{"jsonrpc":"2.0","id":1,"result":"0xevmresult"}`)

	// SVM user-facing mock: getAccountInfo against svm-mixed-rpc1.localhost.
	gock.New("http://svm-mixed-rpc1.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			if r.URL.Host != "svm-mixed-rpc1.localhost" {
				return false
			}
			body := util.SafeReadBody(r)
			if strings.Contains(body, `"method":"eth_`) {
				t.Errorf("SVM upstream received EVM-shaped body: %s", body)
				return false
			}
			return strings.Contains(body, `"method":"getAccountInfo"`)
		}).
		Reply(200).
		BodyString(`{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":1000},"value":{"lamports":42}}}`)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rateLimiters, _ := upstream.NewRateLimitersRegistry(context.Background(), &common.RateLimiterConfig{}, &log.Logger)
	ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: common.DriverMemory,
			Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
		},
	})
	require.NoError(t, err)

	prjCfg := &common.ProjectConfig{
		Id: "mixed",
		Networks: []*common.NetworkConfig{
			{Architecture: common.ArchitectureEvm, Evm: &common.EvmNetworkConfig{ChainId: 123}},
			{
				Architecture: common.ArchitectureSvm,
				Svm:          &common.SvmNetworkConfig{Cluster: "mainnet-beta", Commitment: "confirmed"},
			},
		},
		Upstreams: []*common.UpstreamConfig{
			{
				Id: "evm-rpc", Type: common.UpstreamTypeEvm,
				Endpoint: "http://rpc1.localhost",
				Evm:      &common.EvmUpstreamConfig{ChainId: 123},
			},
			{
				Id: "svm-rpc", Type: common.UpstreamTypeSvm,
				Endpoint: "http://svm-mixed-rpc1.localhost",
				Svm:      &common.SvmUpstreamConfig{Cluster: "mainnet-beta"},
			},
		},
	}
	require.NoError(t, prjCfg.SetDefaults(nil))

	reg, err := NewProjectsRegistry(
		ctx, &log.Logger,
		[]*common.ProjectConfig{prjCfg},
		ssr, nil, nil, rateLimiters,
		thirdparty.NewVendorsRegistry(),
		nil, nil,
	)
	require.NoError(t, err)
	reg.Bootstrap(ctx)
	time.Sleep(300 * time.Millisecond)

	prj, err := reg.GetProject("mixed")
	require.NoError(t, err)

	// Fire an EVM request. Must route only to the EVM upstream.
	evmResp, err := prj.Forward(ctx, "evm:123",
		common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0x1","data":"0x"}, "latest"]}`)))
	require.NoError(t, err)
	require.NotNil(t, evmResp)
	evmJrr, err := evmResp.JsonRpcResponse()
	require.NoError(t, err)
	assert.Contains(t, string(evmJrr.GetResultBytes()), "0xevmresult")

	// Fire an SVM request. Must route only to the SVM upstream.
	svmResp, err := prj.Forward(ctx, "svm:mainnet-beta",
		common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"getAccountInfo","params":["pubkey"]}`)))
	require.NoError(t, err)
	require.NotNil(t, svmResp)
	svmJrr, err := svmResp.JsonRpcResponse()
	require.NoError(t, err)
	assert.Contains(t, string(svmJrr.GetResultBytes()), `"lamports":42`)
}

// TestSvm_Consensus_SlotLagFilterExcludesStaleUpstream is the end-to-end
// regression guard for the slot-lag filter wired into networks.go. It proves
// that when a consensus policy is active and the request resolves to Finalized
// finality, an upstream whose FinalizedSlot trails the pool by more than
// MaxFinalizedSlotLag is pruned out of the candidate pool before the consensus
// loop runs — the stale upstream's mock is never consumed.
//
// If the wiring in networks.go regresses (e.g. a refactor moves the filter
// callsite past SetUpstreams, or flips the finalized-predicate), this test
// fails because the stale upstream receives the user request and its filter
// asserts t.Errorf.
func TestSvm_Consensus_SlotLagFilterExcludesStaleUpstream(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)

	const (
		freshHostA = "svm-cons-fresh-a.localhost"
		freshHostB = "svm-cons-fresh-b.localhost"
		staleHost  = "svm-cons-stale.localhost"
	)
	// State pollers — return identical current/finalized slots for all. We
	// override the stale upstream's finalized slot in-memory AFTER bootstrap,
	// so the poller's background polling doesn't race with our assignment.
	util.SetupMocksForSvmStatePoller(freshHostA, 1000, 990)
	util.SetupMocksForSvmStatePoller(freshHostB, 1000, 990)
	util.SetupMocksForSvmStatePoller(staleHost, 1000, 990)

	// Both fresh upstreams answer getBlock identically — that's the consensus
	// payload. The stale upstream's mock asserts if contacted.
	const consensusResult = `"consensus-block-abc"`
	for _, host := range []string{freshHostA, freshHostB} {
		gock.New("http://" + host).
			Post("").
			Persist().
			Filter(func(r *http.Request) bool {
				if r.URL.Host != host {
					return false
				}
				body := util.SafeReadBody(r)
				return strings.Contains(body, `"method":"getBlock"`)
			}).
			Reply(200).
			BodyString(`{"jsonrpc":"2.0","id":1,"result":` + consensusResult + `}`)
	}
	// Stale upstream's getBlock mock. A healthy filter path never reaches this;
	// if it does, t.Errorf trips. Persist so it remains armed across retries.
	gock.New("http://" + staleHost).
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			if r.URL.Host != staleHost {
				return false
			}
			body := util.SafeReadBody(r)
			if strings.Contains(body, `"method":"getBlock"`) {
				t.Errorf("stale upstream contacted for consensus-eligible getBlock — "+
					"slot-lag filter regressed. Body: %s", body)
				return true // return a result so the caller doesn't hang on no-match
			}
			return false
		}).
		Reply(200).
		BodyString(`{"jsonrpc":"2.0","id":1,"result":"stale-should-not-appear"}`)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Build the registry by hand so we can attach a consensus policy on the
	// network and retrieve upstreams to seed their finalized-slot values.
	rateLimiters, _ := upstream.NewRateLimitersRegistry(context.Background(), &common.RateLimiterConfig{}, &log.Logger)
	mt := health.NewTracker(&log.Logger, "test", time.Minute)
	vr := thirdparty.NewVendorsRegistry()
	pr, err := thirdparty.NewProvidersRegistry(&log.Logger, vr, []*common.ProviderConfig{}, nil)
	require.NoError(t, err)

	ssCfg := &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: common.DriverMemory,
			Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
		},
		LockMaxWait: common.Duration(200 * time.Millisecond), UpdateMaxWait: common.Duration(200 * time.Millisecond),
		FallbackTimeout: common.Duration(3 * time.Second), LockTtl: common.Duration(4 * time.Second),
	}
	ssCfg.SetDefaults("test")
	ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, ssCfg)
	require.NoError(t, err)

	upCfgs := []*common.UpstreamConfig{
		svmUpstreamConfig("fresh-a", freshHostA),
		svmUpstreamConfig("fresh-b", freshHostB),
		svmUpstreamConfig("stale", staleHost),
	}
	upsReg := upstream.NewUpstreamsRegistry(
		ctx, &log.Logger, "test", upCfgs, ssr, rateLimiters, vr, pr,
		nil, mt, nil,
	)

	// Consensus policy: require 2-of-3 agreement. Scoped to Finalized finality so
	// only our target method path activates it.
	maxFinalizedSlotLag := int64(100)
	netCfg := &common.NetworkConfig{
		Architecture: common.ArchitectureSvm,
		Svm: &common.SvmNetworkConfig{
			Cluster:             "mainnet-beta",
			Commitment:          "finalized",
			MaxFinalizedSlotLag: &maxFinalizedSlotLag,
		},
		Failsafe: []*common.FailsafeConfig{{
			MatchMethod:   "*",
			MatchFinality: []common.DataFinalityState{common.DataFinalityStateFinalized},
			Consensus: &common.ConsensusPolicyConfig{
				MaxParticipants:    3,
				AgreementThreshold: 2,
			},
		}},
	}
	// SetDefaults populates the required fields (SvmNetworkConfig defaults,
	// failsafe consensus defaults); without it the consensus policy config is
	// missing required timeouts.
	require.NoError(t, netCfg.SetDefaults(upCfgs, nil))

	net, err := NewNetwork(ctx, &log.Logger, "test", netCfg, rateLimiters, upsReg, mt, nil)
	stopAtEnd(t, net)
	require.NoError(t, err)

	upsReg.Bootstrap(ctx)
	time.Sleep(100 * time.Millisecond)
	require.NoError(t, upsReg.PrepareUpstreamsForNetwork(ctx, util.SvmNetworkId("", "mainnet-beta")))
	time.Sleep(300 * time.Millisecond) // let pollers run at least one tick

	// Seed per-upstream finalized slots. The counter only moves forward
	// (CounterInt64SharedVariable uses rollback protection), so we advance the
	// fresh upstreams to a much higher slot instead of trying to pull the stale
	// one backwards.
	//
	//   fresh-a, fresh-b: 10_000   (manual advance via SuggestFinalizedSlot)
	//   stale:            ~990     (poller-published, unchanged)
	//
	// ReferenceFinalizedSlot over the pool → 10000.
	// Lag: fresh=0, stale = 10000 - 990 = 9010 → far beyond MaxFinalizedSlotLag=100.
	// The filter must exclude `stale` from the consensus pool.
	for _, u := range upsReg.GetNetworkUpstreams(ctx, util.SvmNetworkId("", "mainnet-beta")) {
		sp := u.SvmStatePoller()
		if sp == nil || sp.IsObjectNull() {
			continue
		}
		if u.Id() == "fresh-a" || u.Id() == "fresh-b" {
			sp.SuggestFinalizedSlot(10_000)
		}
	}
	// Give the shared-state counter a moment to persist the writes.
	time.Sleep(50 * time.Millisecond)

	// Fire a finalized-commitment getBlock.
	req := common.NewNormalizedRequest([]byte(
		`{"jsonrpc":"2.0","id":1,"method":"getBlock","params":[100,{"commitment":"finalized"}]}`))
	resp, err := svmProjectForward(ctx, net, req)
	require.NoError(t, err, "consensus forward must succeed when all upstreams are within slot-lag bound")
	require.NotNil(t, resp)

	jrr, err := resp.JsonRpcResponse()
	require.NoError(t, err)
	assert.Contains(t, string(jrr.GetResultBytes()), "consensus-block-abc",
		"consensus payload must match what the fresh upstreams returned")
}

// TestSvm_GetSlot_FinalizedIndexingLag_BlockFetchable is the end-to-end
// regression guard for the indexing-lag clamp on getSlot(finalized). It simulates
// the production failure mode where the provider's indexer is behind the consensus
// finalized tip (common on devnet):
//
//  1. The upstream returns the absolute consensus-layer tip (10064) for
//     getSlot(finalized) — a fresh response, not a stale cache hit.
//  2. getMaxShredInsertSlot returns 10032 — the indexer is 32 slots behind finalized.
//  3. getBlock(10064, finalized) returns -32004: block not yet indexed.
//  4. getBlock(10032, finalized) — the highest indexed slot — returns a valid block.
//
// Without the fix the hook passes 10064 through, getBlock fails, and the Solana client
// enters a -32004 retry loop. With the fix the hook clamps to min(finalizedTip,
// shredInsertSlot) = min(10064, 10032) = 10032 and getBlock succeeds.
func TestSvm_GetSlot_FinalizedIndexingLag_BlockFetchable(t *testing.T) {
	const (
		host          = "svm-indexlag-rpc1.localhost"
		finalizedSlot = int64(10064)
		safeSlot      = finalizedSlot - 32 // 10032 — indexed, accessible
	)

	util.ResetGock()
	t.Cleanup(util.ResetGock)
	// State poller: latestSlot=10100, finalizedSlot=10064, shredInsertSlot=10032.
	// shredInsertSlot (10032) < finalizedSlot (10064) simulates the devnet case where
	// the provider's indexer is behind the consensus tip. The hook must use the
	// shred insert slot as the ceiling so callers don't receive a slot that isn't
	// yet queryable via getBlock. Floor = min(10064, 10032) = 10032.
	util.SetupMocksForSvmStatePollerWithShred(host, 10100, finalizedSlot, safeSlot)

	// getBlock(safeSlot) — the slot 32 behind tip. The fix routes here.
	gock.New("http://" + host).
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			if r.URL.Host != host {
				return false
			}
			body := util.SafeReadBody(r)
			return strings.Contains(body, `"method":"getBlock"`) &&
				strings.Contains(body, `10032`)
		}).
		Reply(200).
		BodyString(`{"jsonrpc":"2.0","id":1,"result":{"blockhash":"safe-block-10032","parentSlot":10031}}`)

	// getBlock(finalizedSlot) — the raw tip. Should NEVER be called if the fix
	// works; t.Errorf here fails the test immediately if it is.
	gock.New("http://" + host).
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			if r.URL.Host != host {
				return false
			}
			body := util.SafeReadBody(r)
			if strings.Contains(body, `"method":"getBlock"`) &&
				strings.Contains(body, `10064`) {
				t.Errorf("hook leaked the raw tip 10064 to getBlock — indexing-lag clamp not applied")
				return true
			}
			return false
		}).
		Reply(200).
		BodyString(`{"jsonrpc":"2.0","id":1,"error":{"code":-32004,"message":"Block not available for slot 10064"}}`)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	net, upsReg := setupTestSvmNetworkFinalized(t, ctx, []*common.UpstreamConfig{
		svmUpstreamConfig("rpc1", host),
	})

	// Seed SvmHighestFinalizedSlot directly so the hook floor is deterministic
	// without waiting for the 400ms poller tick.
	for _, u := range upsReg.GetNetworkUpstreams(ctx, util.SvmNetworkId("", "mainnet-beta")) {
		if sp := u.SvmStatePoller(); sp != nil && !sp.IsObjectNull() {
			sp.SuggestFinalizedSlot(finalizedSlot)
		}
	}
	time.Sleep(20 * time.Millisecond) // let shared-state counter propagate

	// Step 1: getSlot(finalized). The upstream mock returns the raw tip (10064).
	// The hook must cap it to min(finalizedTip=10064, shredInsertSlot=10032) = 10032.
	slotResp, err := svmProjectForward(ctx, net, common.NewNormalizedRequest(
		[]byte(`{"jsonrpc":"2.0","id":1,"method":"getSlot","params":[{"commitment":"finalized"}]}`)))
	require.NoError(t, err)
	slotJrr, err := slotResp.JsonRpcResponse()
	require.NoError(t, err)
	slotBytes := string(slotJrr.GetResultBytes())
	assert.Contains(t, slotBytes, "10032",
		"getSlot(finalized) must return shredInsertSlot (10032), not the raw consensus tip 10064")

	// Step 2: getBlock(10032, finalized). Must succeed — block is indexed.
	blockResp, err := svmProjectForward(ctx, net, common.NewNormalizedRequest(
		[]byte(`{"jsonrpc":"2.0","id":2,"method":"getBlock","params":[10032,{"commitment":"finalized","encoding":"jsonParsed","maxSupportedTransactionVersion":0}]}`)))
	require.NoError(t, err)
	blockJrr, err := blockResp.JsonRpcResponse()
	require.NoError(t, err)
	assert.Contains(t, string(blockJrr.GetResultBytes()), "safe-block-10032",
		"getBlock on the clamped slot must succeed")
}

// mockSvmShredWatermark answers getMaxShredInsertSlot on host with shred and
// counts the calls, so a test can wait for a number of completed polls. It must
// be registered before the util.SetupMocksForSvmStatePoller* mocks, which it
// shadows for that method.
func mockSvmShredWatermark(host string, shred int64) *atomic.Int32 {
	var calls atomic.Int32
	gock.New("http://" + host).
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			if r.URL.Host != host || !strings.Contains(util.SafeReadBody(r), `"method":"getMaxShredInsertSlot"`) {
				return false
			}
			calls.Add(1)
			return true
		}).
		Reply(200).
		BodyString(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":%d}`, shred))
	return &calls
}

// mockSvmGetBlockMustNotLeak fails the test if getBlock reaches host for slot.
func mockSvmGetBlockMustNotLeak(t *testing.T, host string, slot int64) {
	gock.New("http://" + host).
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			if r.URL.Host != host {
				return false
			}
			body := util.SafeReadBody(r)
			if strings.Contains(body, `"method":"getBlock"`) && strings.Contains(body, fmt.Sprintf("%d", slot)) {
				t.Errorf("getBlock reached the upstream for slot %d, which getSlot(finalized) must not serve", slot)
				return true
			}
			return false
		}).
		Reply(200).
		BodyString(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"error":{"code":-32004,"message":"Block not available for slot %d"}}`, slot))
}

// TestSvm_GetSlot_FinalizedIndexingLag_RepeatedWatermarkKeepsClamp: a lagging
// indexer (getMaxShredInsertSlot 50 slots below finalized) whose answer repeats
// across polls, while finality moves less than finalizedIndexingLagFallback past
// it, is still a frontier: getSlot(finalized) stays at finalizedTip - 50 and
// getBlock on it succeeds, instead of dropping to the 32-slot fallback.
func TestSvm_GetSlot_FinalizedIndexingLag_RepeatedWatermarkKeepsClamp(t *testing.T) {
	const (
		host          = "svm-repeatshred-rpc1.localhost"
		finalizedSlot = int64(10064)
		shredSlot     = int64(10014) // lag 50
	)

	util.ResetGock()
	t.Cleanup(util.ResetGock)
	shredCalls := mockSvmShredWatermark(host, shredSlot)
	gock.New("http://" + host).
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			body := util.SafeReadBody(r)
			return r.URL.Host == host && strings.Contains(body, `"method":"getBlock"`) && strings.Contains(body, `10014`)
		}).
		Reply(200).
		BodyString(`{"jsonrpc":"2.0","id":1,"result":{"blockhash":"safe-block-10014","parentSlot":10013}}`)
	mockSvmGetBlockMustNotLeak(t, host, finalizedSlot)
	mockSvmGetBlockMustNotLeak(t, host, finalizedSlot-32)
	util.SetupMocksForSvmStatePollerWithShred(host, 10100, finalizedSlot, shredSlot)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	net, _ := setupTestSvmNetworkFinalized(t, ctx, []*common.UpstreamConfig{
		svmUpstreamConfig("rpc1", host),
	})

	// A third getMaxShredInsertSlot call means the second poll has finished
	// (Poll is serialised), so the watermark has repeated at least once.
	require.Eventually(t, func() bool { return shredCalls.Load() >= 3 },
		10*time.Second, 20*time.Millisecond, "state poller must poll at least twice")

	slotResp, err := svmProjectForward(ctx, net, common.NewNormalizedRequest(
		[]byte(`{"jsonrpc":"2.0","id":1,"method":"getSlot","params":[{"commitment":"finalized"}]}`)))
	require.NoError(t, err)
	slotJrr, err := slotResp.JsonRpcResponse()
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf("%d", shredSlot), string(slotJrr.GetResultBytes()),
		"a repeated lagging watermark must keep its lag, not fall back to finalizedTip - 32")

	blockResp, err := svmProjectForward(ctx, net, common.NewNormalizedRequest(
		[]byte(`{"jsonrpc":"2.0","id":2,"method":"getBlock","params":[10014,{"commitment":"finalized","encoding":"jsonParsed","maxSupportedTransactionVersion":0}]}`)))
	require.NoError(t, err)
	blockJrr, err := blockResp.JsonRpcResponse()
	require.NoError(t, err)
	assert.Contains(t, string(blockJrr.GetResultBytes()), "safe-block-10014")
}

// TestSvm_GetSlot_FinalizedFrozenShredWatermark_NotACap: an upstream whose
// getMaxShredInsertSlot answer stays put far below its finalized slot (seen on a
// Firedancer-based client) must not pin getSlot(finalized) at that value. Once
// finality has moved more than finalizedIndexingLagFallback past where the
// watermark last moved (10000 -> 10064 here), the watermark reads as unknown and
// the served slot falls back to finalizedTip - finalizedIndexingLagFallback, as
// for a provider without the method.
func TestSvm_GetSlot_FinalizedFrozenShredWatermark_NotACap(t *testing.T) {
	const (
		host          = "svm-frozenshred-rpc1.localhost"
		firstFinal    = int64(10000)
		finalizedSlot = int64(10064)
		frozenShred   = int64(5000)
	)

	util.ResetGock()
	t.Cleanup(util.ResetGock)
	// One-shot finalized answer for the first poll, registered before every
	// other mock so it is matched first; the persistent 10064 serves the rest.
	gock.New("http://" + host).
		Post("").
		Times(1).
		Filter(func(r *http.Request) bool {
			body := util.SafeReadBody(r)
			return r.URL.Host == host && strings.Contains(body, `"method":"getSlot"`) && strings.Contains(body, `finalized`)
		}).
		Reply(200).
		BodyString(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":%d}`, firstFinal))
	shredCalls := mockSvmShredWatermark(host, frozenShred)
	util.SetupMocksForSvmStatePollerWithShred(host, 10100, finalizedSlot, frozenShred)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	net, upsReg := setupTestSvmNetworkFinalized(t, ctx, []*common.UpstreamConfig{
		svmUpstreamConfig("rpc1", host),
	})

	var poller common.SvmStatePoller
	for _, u := range upsReg.GetNetworkUpstreams(ctx, util.SvmNetworkId("", "mainnet-beta")) {
		if sp := u.SvmStatePoller(); sp != nil && !sp.IsObjectNull() {
			poller = sp
		}
	}
	require.NotNil(t, poller)
	require.Eventually(t, func() bool { return shredCalls.Load() >= 3 },
		10*time.Second, 20*time.Millisecond, "state poller must poll at least twice")
	require.Equal(t, finalizedSlot, poller.FinalizedSlot())
	require.Zero(t, poller.ShredInsertSlot(), "a frozen watermark must read as unknown")

	slotResp, err := svmProjectForward(ctx, net, common.NewNormalizedRequest(
		[]byte(`{"jsonrpc":"2.0","id":1,"method":"getSlot","params":[{"commitment":"finalized"}]}`)))
	require.NoError(t, err)
	slotJrr, err := slotResp.JsonRpcResponse()
	require.NoError(t, err)
	assert.Equal(t, fmt.Sprintf("%d", finalizedSlot-32), string(slotJrr.GetResultBytes()),
		"getSlot(finalized) must fall back to finalizedTip - 32, not stay at the frozen watermark %d", frozenShred)
}

// TestSvm_GetBlock_UnpinnedCommitment_SkewedRoots_ServedByLeadingUpstream is the
// end-to-end proof for both halves of the availability-guard fix, on the
// deployment shape that carries the traffic: no svm.commitment, and a client
// that omits the field.
//
//	lag upstream:  finalized root 1000, indexed 1200
//	lead upstream: finalized root 1100, indexed 1200
//
// The majority tip is 1000 (PickServedTip on two inputs takes the lower), the
// pool max is 1100. Slot 1050 sits in the skew band:
//
//   - Bounding by the indexed frontier alone (the pre-fix behaviour for an
//     unpinned request) forwarded slot 1195 too, which every upstream answers
//     -32004 for.
//   - Bounding by the MAJORITY finalized tip would short-circuit slot 1050,
//     which the lead upstream is holding.
//
// Only min(poolMaxFinalized, indexed) serves 1050 and rejects 1195.
func TestSvm_GetBlock_UnpinnedCommitment_SkewedRoots_ServedByLeadingUpstream(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)

	const (
		lagHost  = "svm-skew-lag.localhost"
		leadHost = "svm-skew-lead.localhost"
	)
	util.SetupMocksForSvmStatePollerWithShred(lagHost, 1200, 1000, 1200)
	util.SetupMocksForSvmStatePollerWithShred(leadHost, 1200, 1100, 1200)

	// Slot 1050 — inside the skew band. Whichever upstream is selected answers.
	for _, host := range []string{lagHost, leadHost} {
		host := host
		gock.New("http://" + host).
			Post("").
			Persist().
			Filter(func(r *http.Request) bool {
				if r.URL.Host != host {
					return false
				}
				body := util.SafeReadBody(r)
				return strings.Contains(body, `"method":"getBlock"`) && strings.Contains(body, "1050")
			}).
			Reply(200).
			BodyString(`{"jsonrpc":"2.0","id":1,"result":{"blockhash":"skew-block-1050","parentSlot":1049}}`)
	}

	// Slot 1195 — above the pool's finalized roots. The guard must short-circuit
	// it without any upstream call; a hit here means the finalized bound was
	// dropped for unpinned requests.
	for _, host := range []string{lagHost, leadHost} {
		host := host
		gock.New("http://" + host).
			Post("").
			Persist().
			Filter(func(r *http.Request) bool {
				if r.URL.Host != host {
					return false
				}
				body := util.SafeReadBody(r)
				if strings.Contains(body, `"method":"getBlock"`) && strings.Contains(body, "1195") {
					t.Errorf("%s was contacted for slot 1195, above every upstream's finalized root — "+
						"the finalized bound is not applied to unpinned requests. Body: %s", host, body)
					return true
				}
				return false
			}).
			Reply(200).
			BodyString(`{"jsonrpc":"2.0","id":1,"error":{"code":-32004,"message":"Block not available for slot 1195"}}`)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	net, _ := setupTestSvmNetworkWithCommitment(t, ctx, "", []*common.UpstreamConfig{
		svmUpstreamConfig("lag", lagHost),
		svmUpstreamConfig("lead", leadHost),
	})

	// The two aggregates must differ, or the rest of the test proves nothing.
	require.Equal(t, int64(1000), net.SvmHighestFinalizedSlot(ctx),
		"majority tip must be the trailing root (what we advertise to clients)")
	require.Equal(t, int64(1100), net.SvmHighestFinalizedSlotMax(ctx),
		"pool max must be the leading root (what the guard may serve up to)")

	// In-band slot: served, not short-circuited.
	blockResp, err := svmProjectForward(ctx, net, common.NewNormalizedRequest(
		[]byte(`{"jsonrpc":"2.0","id":1,"method":"getBlock","params":[1050]}`)))
	require.NoError(t, err, "slot 1050 is rooted on the lead upstream and must be served")
	blockJrr, err := blockResp.JsonRpcResponse()
	require.NoError(t, err)
	assert.Contains(t, string(blockJrr.GetResultBytes()), "skew-block-1050")

	// Above every root: short-circuited with the missing-data class, no upstream call.
	_, err = svmProjectForward(ctx, net, common.NewNormalizedRequest(
		[]byte(`{"jsonrpc":"2.0","id":2,"method":"getBlock","params":[1195]}`)))
	require.Error(t, err, "slot 1195 is above every upstream's finalized root and must short-circuit")
	assert.True(t, common.HasErrorCode(err, common.ErrCodeEndpointMissingData),
		"expected ErrEndpointMissingData, got %T: %v", err, err)
}

// TestSvm_GetSlot_LongDebounce_AdvancesWithLiveUpstream reproduces the stale-tip
// freeze under a long statePollerDebounce (e.g. 1h) with commitment:finalized:
//   - getSlot-only traffic: live getSlot answers must advance FinalizedSlot
//     instead of being clamped back down to the boot finalized slot.
//   - mixed traffic: context.slot updates FinalizedSlot, and a stale boot
//     shredInsertSlot must not cap getSlot(finalized) once finalized moves past it.
//   - lagging indexer: when the boot poll observed shredInsertSlot < finalizedSlot,
//     live getSlot(finalized) keeps advancing while still subtracting that lag.
func TestSvm_GetSlot_LongDebounce_AdvancesWithLiveUpstream(t *testing.T) {
	setupLongDebounceHost := func(host string, bootLatest, bootFinalized, bootShred, liveFinalized int64) {
		gock.New("http://" + host).
			Post("").
			Persist().
			Filter(func(r *http.Request) bool {
				return r.URL.Host == host && strings.Contains(util.SafeReadBody(r), `"method":"getGenesisHash"`)
			}).
			Reply(200).
			BodyString(`{"jsonrpc":"2.0","id":1,"result":"` + util.SolanaMainnetBetaGenesisHash + `"}`)

		gock.New("http://" + host).
			Post("").
			Persist().
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return r.URL.Host == host && strings.Contains(body, `"method":"getSlot"`) && strings.Contains(body, `"processed"`)
			}).
			Reply(200).
			BodyString(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":%d}`, bootLatest))

		// First getSlot(finalized) is the boot poll; subsequent ones are live
		// client calls after the chain has moved on.
		gock.New("http://" + host).
			Post("").
			Times(1).
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return r.URL.Host == host && strings.Contains(body, `"method":"getSlot"`) && strings.Contains(body, `"finalized"`)
			}).
			Reply(200).
			BodyString(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":%d}`, bootFinalized))

		gock.New("http://" + host).
			Post("").
			Persist().
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return r.URL.Host == host && strings.Contains(body, `"method":"getSlot"`) && strings.Contains(body, `"finalized"`)
			}).
			Reply(200).
			BodyString(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":%d}`, liveFinalized))

		gock.New("http://" + host).
			Post("").
			Persist().
			Filter(func(r *http.Request) bool {
				return r.URL.Host == host && strings.Contains(util.SafeReadBody(r), "getMaxShredInsertSlot")
			}).
			Reply(200).
			BodyString(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":%d}`, bootShred))

		gock.New("http://" + host).
			Post("").
			Persist().
			Filter(func(r *http.Request) bool {
				return r.URL.Host == host && strings.Contains(util.SafeReadBody(r), `"method":"getBlocksWithLimit"`)
			}).
			Reply(200).
			BodyString(`{"jsonrpc":"2.0","id":1,"result":[0]}`)
	}

	t.Run("SingleUpstream_GetSlotOnly", func(t *testing.T) {
		const host = "svm-longdebounce-getslot.localhost"
		util.ResetGock()
		t.Cleanup(util.ResetGock)

		setupLongDebounceHost(host, 10_060, 10_000, 10_060, 11_500)
		gock.New("http://" + host).
			Post("").
			Persist().
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return r.URL.Host == host && strings.Contains(body, `"method":"getBlock"`) && strings.Contains(body, `11500`)
			}).
			Reply(200).
			BodyString(`{"jsonrpc":"2.0","id":2,"result":{"blockhash":"live-block-11500","parentSlot":11499}}`)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		net, _ := setupTestSvmNetworkFromConfig(t, ctx, &common.NetworkConfig{
			Architecture: common.ArchitectureSvm,
			Svm: &common.SvmNetworkConfig{
				Cluster:             "mainnet-beta",
				Commitment:          "finalized",
				StatePollerDebounce: common.Duration(time.Hour),
			},
		}, []*common.UpstreamConfig{svmUpstreamConfig("rpc1", host)})

		require.Eventually(t, func() bool {
			return net.SvmHighestFinalizedSlot(ctx) == 10_000 && net.SvmHighestIndexedSlot(ctx) == 10_060
		}, 2*time.Second, 10*time.Millisecond, "boot poll must populate initial finalized and shred slots")

		slotResp, err := svmProjectForward(ctx, net, common.NewNormalizedRequest(
			[]byte(`{"jsonrpc":"2.0","id":1,"method":"getSlot","params":[]}`)))
		require.NoError(t, err)
		jrr, err := slotResp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Equal(t, "11500", string(jrr.GetResultBytes()),
			"getSlot(finalized) must advance to live upstream slot 11500 instead of freezing at boot tip")

		blockResp, err := svmProjectForward(ctx, net, common.NewNormalizedRequest(
			[]byte(`{"jsonrpc":"2.0","id":2,"method":"getBlock","params":[11500]}`)))
		require.NoError(t, err, "getBlock on the advertised live slot must not be short-circuited")
		blockJrr, err := blockResp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Contains(t, string(blockJrr.GetResultBytes()), "live-block-11500")
	})

	t.Run("SingleUpstream_MixedContextSlotTraffic", func(t *testing.T) {
		const host = "svm-longdebounce-mixed.localhost"
		util.ResetGock()
		t.Cleanup(util.ResetGock)

		setupLongDebounceHost(host, 10_060, 10_000, 10_060, 11_500)
		gock.New("http://" + host).
			Post("").
			Persist().
			Filter(func(r *http.Request) bool {
				return r.URL.Host == host && strings.Contains(util.SafeReadBody(r), `"method":"getAccountInfo"`)
			}).
			Reply(200).
			BodyString(`{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":11500},"value":null}}`)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		net, _ := setupTestSvmNetworkFromConfig(t, ctx, &common.NetworkConfig{
			Architecture: common.ArchitectureSvm,
			Svm: &common.SvmNetworkConfig{
				Cluster:             "mainnet-beta",
				Commitment:          "finalized",
				StatePollerDebounce: common.Duration(time.Hour),
			},
		}, []*common.UpstreamConfig{svmUpstreamConfig("rpc1", host)})

		require.Eventually(t, func() bool {
			return net.SvmHighestFinalizedSlot(ctx) == 10_000 && net.SvmHighestIndexedSlot(ctx) == 10_060
		}, 2*time.Second, 10*time.Millisecond)

		// Advance finalized slot via context.slot while shredInsertSlot remains frozen at 10_060.
		_, err := svmProjectForward(ctx, net, common.NewNormalizedRequest(
			[]byte(`{"jsonrpc":"2.0","id":1,"method":"getAccountInfo","params":["11111111111111111111111111111111"]}`)))
		require.NoError(t, err)

		slotResp, err := svmProjectForward(ctx, net, common.NewNormalizedRequest(
			[]byte(`{"jsonrpc":"2.0","id":2,"method":"getSlot","params":[{"commitment":"finalized"}]}`)))
		require.NoError(t, err)
		jrr, err := slotResp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Equal(t, "11500", string(jrr.GetResultBytes()),
			"stale boot shredInsertSlot 10060 must not freeze getSlot(finalized) after finalized advances to 11500")
	})

	t.Run("SingleUpstream_LaggingIndexerStillAdvances", func(t *testing.T) {
		const host = "svm-longdebounce-lagging.localhost"
		util.ResetGock()
		t.Cleanup(util.ResetGock)

		// Boot poll shows indexer trailing finalized by 32 slots (10064 vs 10032).
		setupLongDebounceHost(host, 10_100, 10_064, 10_032, 11_500)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		net, _ := setupTestSvmNetworkFromConfig(t, ctx, &common.NetworkConfig{
			Architecture: common.ArchitectureSvm,
			Svm: &common.SvmNetworkConfig{
				Cluster:             "mainnet-beta",
				Commitment:          "finalized",
				StatePollerDebounce: common.Duration(time.Hour),
			},
		}, []*common.UpstreamConfig{svmUpstreamConfig("rpc1", host)})

		require.Eventually(t, func() bool {
			return net.SvmHighestFinalizedSlot(ctx) == 10_064 && net.SvmHighestIndexedSlot(ctx) == 10_032
		}, 2*time.Second, 10*time.Millisecond)

		slotResp, err := svmProjectForward(ctx, net, common.NewNormalizedRequest(
			[]byte(`{"jsonrpc":"2.0","id":1,"method":"getSlot","params":[{"commitment":"finalized"}]}`)))
		require.NoError(t, err)
		jrr, err := slotResp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Equal(t, "11468", string(jrr.GetResultBytes()),
			"getSlot(finalized) must advance with live slot while preserving the observed 32-slot indexing lag")
	})

	t.Run("MultiUpstream_IdleBackupsRefreshedOnDemand", func(t *testing.T) {
		const (
			busyHost  = "svm-longdebounce-busy.localhost"
			idleHost1 = "svm-longdebounce-idle1.localhost"
			idleHost2 = "svm-longdebounce-idle2.localhost"
		)
		util.ResetGock()
		t.Cleanup(util.ResetGock)

		// All three upstreams boot at finalized=10000, shred=10060 (0 indexing lag).
		// After boot, the chain advances to 11500 on all three nodes, but only
		// busyHost receives client traffic (pinned via use-upstream) while idle1
		// and idle2 sit under the 1h debounce.
		var idleRefreshes atomic.Int32
		setupCountedIdleHost := func(host string, bootFinalized, liveFinalized int64) {
			gock.New("http://" + host).
				Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					return r.URL.Host == host && strings.Contains(util.SafeReadBody(r), "getGenesisHash")
				}).
				Reply(200).
				BodyString(`{"jsonrpc":"2.0","id":1,"result":"` + util.SolanaMainnetBetaGenesisHash + `"}`)

			gock.New("http://" + host).
				Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					return r.URL.Host == host && strings.Contains(body, `"method":"getSlot"`) && strings.Contains(body, `"processed"`)
				}).
				Reply(200).
				BodyString(`{"jsonrpc":"2.0","id":1,"result":10060}`)

			gock.New("http://" + host).
				Post("").
				Times(1).
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					return r.URL.Host == host && strings.Contains(body, `"method":"getSlot"`) && strings.Contains(body, `"finalized"`)
				}).
				Reply(200).
				BodyString(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":%d}`, bootFinalized))

			gock.New("http://" + host).
				Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					if r.URL.Host == host && strings.Contains(body, `"method":"getSlot"`) && strings.Contains(body, `"finalized"`) {
						idleRefreshes.Add(1)
						return true
					}
					return false
				}).
				Reply(200).
				BodyString(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":%d}`, liveFinalized))

			gock.New("http://" + host).
				Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					return r.URL.Host == host && strings.Contains(util.SafeReadBody(r), "getMaxShredInsertSlot")
				}).
				Reply(200).
				BodyString(`{"jsonrpc":"2.0","id":1,"result":10060}`)

			gock.New("http://" + host).
				Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					return r.URL.Host == host && strings.Contains(util.SafeReadBody(r), `"method":"getBlocksWithLimit"`)
				}).
				Reply(200).
				BodyString(`{"jsonrpc":"2.0","id":1,"result":[0]}`)
		}

		setupLongDebounceHost(busyHost, 10_060, 10_000, 10_060, 11_500)
		setupCountedIdleHost(idleHost1, 10_000, 11_500)
		setupCountedIdleHost(idleHost2, 10_000, 11_500)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		net, upsReg := setupTestSvmNetworkFromConfig(t, ctx, &common.NetworkConfig{
			Architecture: common.ArchitectureSvm,
			Svm: &common.SvmNetworkConfig{
				Cluster:             "mainnet-beta",
				Commitment:          "finalized",
				StatePollerDebounce: common.Duration(time.Hour),
			},
		}, []*common.UpstreamConfig{
			svmUpstreamConfig("busy", busyHost),
			svmUpstreamConfig("idle1", idleHost1),
			svmUpstreamConfig("idle2", idleHost2),
		})

		require.Eventually(t, func() bool {
			for _, u := range upsReg.GetNetworkUpstreams(ctx, util.SvmNetworkId("", "mainnet-beta")) {
				sp := u.SvmStatePoller()
				if sp == nil || sp.IsObjectNull() || sp.FinalizedSlot() != 10_000 {
					return false
				}
			}
			return true
		}, 2*time.Second, 10*time.Millisecond, "all three upstreams must finish boot poll")

		// Narrow the refresh window so idle backups' boot observations are stale
		// when busy's live response lands at 11500.
		net.svmRefreshWindowOverride = 50 * time.Millisecond
		time.Sleep(80 * time.Millisecond)

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"getSlot","params":[{"commitment":"finalized"}]}`))
		req.SetDirectives(&common.RequestDirectives{UseUpstream: "busy"})
		slotResp, err := svmProjectForward(ctx, net, req)
		require.NoError(t, err)
		jrr, err := slotResp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Equal(t, "11500", string(jrr.GetResultBytes()),
			"on-demand finalized refresh must corroborate 11500 under strict majority")
		assert.Equal(t, int64(11_500), net.SvmHighestFinalizedSlot(ctx),
			"strict all-voter majority (SvmHighestFinalizedSlot) must advance to 11500 once a backup corroborates it")
		assert.Equal(t, int32(1), idleRefreshes.Load(),
			"only the minimum number of idle backups needed for 2/3 majority (1 of 2) should be refreshed")

		// No backward regression: once idle1 and idle2 advance to 12000, a lagging
		// busy response (11500) must still be upgraded to 12000.
		for _, u := range upsReg.GetNetworkUpstreams(ctx, util.SvmNetworkId("", "mainnet-beta")) {
			if u.Id() == "idle1" || u.Id() == "idle2" {
				u.SvmStatePoller().SuggestFinalizedSlot(12_000)
			}
		}

		req2 := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":2,"method":"getSlot","params":[{"commitment":"finalized"}]}`))
		req2.SetDirectives(&common.RequestDirectives{UseUpstream: "busy"})
		slotResp2, err := svmProjectForward(ctx, net, req2)
		require.NoError(t, err)
		jrr2, err := slotResp2.JsonRpcResponse()
		require.NoError(t, err)
		assert.Equal(t, "12000", string(jrr2.GetResultBytes()),
			"a lagging upstream must not pull getSlot(finalized) backwards below the majority 12000")
	})

	t.Run("MultiUpstream_RogueUpstreamCappedEvenUnderLongDebounce", func(t *testing.T) {
		const (
			rogueHost   = "svm-longdebounce-rogue.localhost"
			honestHost1 = "svm-longdebounce-honest1.localhost"
			honestHost2 = "svm-longdebounce-honest2.localhost"
		)
		util.ResetGock()
		t.Cleanup(util.ResetGock)

		// Under a 1h debounce, rogue claims 999999 while honest backups remain at
		// 10000. On-demand refresh wakes honest backups; they answer 10000 and
		// strict majority still caps rogue to 10000.
		setupLongDebounceHost(rogueHost, 10_060, 10_000, 10_060, 999_999)
		setupLongDebounceHost(honestHost1, 10_060, 10_000, 10_060, 10_000)
		setupLongDebounceHost(honestHost2, 10_060, 10_000, 10_060, 10_000)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		net, upsReg := setupTestSvmNetworkFromConfig(t, ctx, &common.NetworkConfig{
			Architecture: common.ArchitectureSvm,
			Svm: &common.SvmNetworkConfig{
				Cluster:             "mainnet-beta",
				Commitment:          "finalized",
				StatePollerDebounce: common.Duration(time.Hour),
			},
		}, []*common.UpstreamConfig{
			svmUpstreamConfig("rogue", rogueHost),
			svmUpstreamConfig("honest1", honestHost1),
			svmUpstreamConfig("honest2", honestHost2),
		})

		require.Eventually(t, func() bool {
			for _, u := range upsReg.GetNetworkUpstreams(ctx, util.SvmNetworkId("", "mainnet-beta")) {
				sp := u.SvmStatePoller()
				if sp == nil || sp.IsObjectNull() || sp.FinalizedSlot() != 10_000 {
					return false
				}
			}
			return true
		}, 2*time.Second, 10*time.Millisecond)

		net.svmRefreshWindowOverride = 50 * time.Millisecond
		time.Sleep(80 * time.Millisecond)

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"getSlot","params":[{"commitment":"finalized"}]}`))
		req.SetDirectives(&common.RequestDirectives{UseUpstream: "rogue"})
		slotResp, err := svmProjectForward(ctx, net, req)
		require.NoError(t, err)
		jrr, err := slotResp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Equal(t, "10000", string(jrr.GetResultBytes()),
			"even under a 1h debounce, a lone rogue upstream must be capped by the corroborated majority")
		assert.Equal(t, int64(10_000), net.SvmHighestFinalizedSlot(ctx))
	})

	t.Run("MultiUpstream_FreshPoolCapsRogueWithoutExtraPolls", func(t *testing.T) {
		const (
			rogueHost   = "svm-fresh-rogue.localhost"
			honestHost1 = "svm-fresh-honest1.localhost"
			honestHost2 = "svm-fresh-honest2.localhost"
		)
		util.ResetGock()
		t.Cleanup(util.ResetGock)

		// All three upstreams are freshly polled at 10000 (within the 2s freshness
		// window); rogue returns 999999. Honest peers are fresh so zero extra
		// refresh polls fire and strict majority caps rogue to 10000.
		var extraHonestPolls atomic.Int32
		setupFreshHonestHost := func(host string) {
			gock.New("http://" + host).
				Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					return r.URL.Host == host && strings.Contains(util.SafeReadBody(r), "getGenesisHash")
				}).
				Reply(200).
				BodyString(`{"jsonrpc":"2.0","id":1,"result":"` + util.SolanaMainnetBetaGenesisHash + `"}`)
			gock.New("http://" + host).
				Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					return r.URL.Host == host && strings.Contains(body, `"method":"getSlot"`) && strings.Contains(body, `"processed"`)
				}).
				Reply(200).
				BodyString(`{"jsonrpc":"2.0","id":1,"result":10060}`)
			gock.New("http://" + host).
				Post("").
				Times(1).
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					return r.URL.Host == host && strings.Contains(body, `"method":"getSlot"`) && strings.Contains(body, `"finalized"`)
				}).
				Reply(200).
				BodyString(`{"jsonrpc":"2.0","id":1,"result":10000}`)
			gock.New("http://" + host).
				Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					if r.URL.Host == host && strings.Contains(body, `"method":"getSlot"`) && strings.Contains(body, `"finalized"`) {
						extraHonestPolls.Add(1)
						return true
					}
					return false
				}).
				Reply(200).
				BodyString(`{"jsonrpc":"2.0","id":1,"result":10000}`)
			gock.New("http://" + host).
				Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					return r.URL.Host == host && strings.Contains(util.SafeReadBody(r), "getMaxShredInsertSlot")
				}).
				Reply(200).
				BodyString(`{"jsonrpc":"2.0","id":1,"result":10060}`)
			gock.New("http://" + host).
				Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					return r.URL.Host == host && strings.Contains(util.SafeReadBody(r), `"method":"getBlocksWithLimit"`)
				}).
				Reply(200).
				BodyString(`{"jsonrpc":"2.0","id":1,"result":[0]}`)
		}

		setupLongDebounceHost(rogueHost, 10_060, 10_000, 10_060, 999_999)
		setupFreshHonestHost(honestHost1)
		setupFreshHonestHost(honestHost2)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		net, upsReg := setupTestSvmNetworkFromConfig(t, ctx, &common.NetworkConfig{
			Architecture: common.ArchitectureSvm,
			Svm: &common.SvmNetworkConfig{
				Cluster:             "mainnet-beta",
				Commitment:          "finalized",
				StatePollerDebounce: common.Duration(time.Hour),
			},
		}, []*common.UpstreamConfig{
			svmUpstreamConfig("rogue", rogueHost),
			svmUpstreamConfig("honest1", honestHost1),
			svmUpstreamConfig("honest2", honestHost2),
		})

		require.Eventually(t, func() bool {
			for _, u := range upsReg.GetNetworkUpstreams(ctx, util.SvmNetworkId("", "mainnet-beta")) {
				sp := u.SvmStatePoller()
				if sp == nil || sp.IsObjectNull() || sp.FinalizedSlot() != 10_000 {
					return false
				}
			}
			return true
		}, 2*time.Second, 10*time.Millisecond)

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"getSlot","params":[{"commitment":"finalized"}]}`))
		req.SetDirectives(&common.RequestDirectives{UseUpstream: "rogue"})
		slotResp, err := svmProjectForward(ctx, net, req)
		require.NoError(t, err)
		jrr, err := slotResp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Equal(t, "10000", string(jrr.GetResultBytes()),
			"in a freshly polled pool, a lone rogue upstream must be capped by the majority")
		assert.Equal(t, int32(0), extraHonestPolls.Load(),
			"fresh peers within FreshnessWindow must not be re-polled on demand")
	})
}

// setupTestSvmNetworkFinalized is setupTestSvmNetwork with commitment:finalized,
// matching the production default that causes the Solana client's BlockPollingLeader to
// call getBlock(getSlot(), commitment:finalized).
// Returns the network and the upstreams registry so callers can seed slot state.
func setupTestSvmNetworkFinalized(t *testing.T, ctx context.Context, upstreams []*common.UpstreamConfig) (*Network, *upstream.UpstreamsRegistry) {
	t.Helper()
	return setupTestSvmNetworkWithCommitment(t, ctx, "finalized", upstreams)
}

// setupTestSvmNetworkWithCommitment builds the SVM network with an explicit
// svm.commitment. Pass "" for the UNPINNED deployment — nothing is injected and
// each node applies its own documented default (finalized), which is the shape
// of every SDK call that omits the field.
func setupTestSvmNetworkWithCommitment(t *testing.T, ctx context.Context, commitment string, upstreams []*common.UpstreamConfig) (*Network, *upstream.UpstreamsRegistry) {
	t.Helper()
	return setupTestSvmNetworkFromConfig(t, ctx, &common.NetworkConfig{
		Architecture: common.ArchitectureSvm,
		Svm: &common.SvmNetworkConfig{
			Cluster:    "mainnet-beta",
			Commitment: commitment,
		},
	}, upstreams)
}

// setupTestSvmNetworkFromConfig builds the SVM network from a caller-owned
// config, e.g. one carrying a production-shaped failsafe policy.
func setupTestSvmNetworkFromConfig(t *testing.T, ctx context.Context, networkConfig *common.NetworkConfig, upstreams []*common.UpstreamConfig) (*Network, *upstream.UpstreamsRegistry) {
	t.Helper()

	rateLimitersRegistry, _ := upstream.NewRateLimitersRegistry(context.Background(), &common.RateLimiterConfig{}, &log.Logger)
	metricsTracker := health.NewTracker(&log.Logger, "test", time.Minute)
	vr := thirdparty.NewVendorsRegistry()
	pr, err := thirdparty.NewProvidersRegistry(&log.Logger, vr, []*common.ProviderConfig{}, nil)
	require.NoError(t, err)

	sharedStateCfg := &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: common.DriverMemory,
			Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
		},
		LockMaxWait:     common.Duration(200 * time.Millisecond),
		UpdateMaxWait:   common.Duration(200 * time.Millisecond),
		FallbackTimeout: common.Duration(3 * time.Second),
		LockTtl:         common.Duration(4 * time.Second),
	}
	sharedStateCfg.SetDefaults("test")
	ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, sharedStateCfg)
	require.NoError(t, err)

	upstreamsRegistry := upstream.NewUpstreamsRegistry(
		ctx, &log.Logger, "test",
		upstreams, ssr, rateLimitersRegistry, vr, pr,
		nil, metricsTracker, nil,
	)
	network, err := NewNetwork(
		ctx, &log.Logger, "test", networkConfig,
		rateLimitersRegistry, upstreamsRegistry, metricsTracker, nil,
	)
	stopAtEnd(t, network)
	require.NoError(t, err)

	upstreamsRegistry.Bootstrap(ctx)
	time.Sleep(100 * time.Millisecond)
	require.NoError(t, upstreamsRegistry.PrepareUpstreamsForNetwork(ctx, util.SvmNetworkId("", "mainnet-beta")))
	time.Sleep(150 * time.Millisecond)
	return network, upstreamsRegistry
}
