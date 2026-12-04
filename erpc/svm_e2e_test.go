package erpc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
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
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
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

// TestSvm_SendTransaction_NotRetriedAcrossUpstreams is the double-spend guard.
// Primary upstream returns an error for sendTransaction; the secondary must
// NOT be contacted (would result in duplicate broadcast if the first actually
// propagated).
func TestSvm_SendTransaction_NotRetriedAcrossUpstreams(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForSvmStatePoller("svm-sendtx-rpc1.localhost", 1000, 990)
	util.SetupMocksForSvmStatePoller("svm-sendtx-rpc2.localhost", 1000, 990)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Primary: sendTransaction errors out.
	gock.New("http://svm-sendtx-rpc1.localhost").
		Post("").
		Times(1).
		Filter(func(r *http.Request) bool {
			return r.URL.Host == "svm-sendtx-rpc1.localhost" &&
				strings.Contains(util.SafeReadBody(r), `"method":"sendTransaction"`)
		}).
		Reply(500).
		BodyString(`{"jsonrpc":"2.0","id":1,"error":{"code":-32005,"message":"Node behind"}}`)

	// Secondary: register a sendTransaction mock that would return a
	// different signature. If the retry guard is broken, the caller would
	// see this value; if the guard holds, this mock is never consumed.
	gock.New("http://svm-sendtx-rpc2.localhost").
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			return r.URL.Host == "svm-sendtx-rpc2.localhost" &&
				strings.Contains(util.SafeReadBody(r), `"method":"sendTransaction"`)
		}).
		Reply(200).
		BodyString(`{"jsonrpc":"2.0","id":1,"result":"DuplicateBroadcastSignature"}`)

	net := setupTestSvmNetwork(t, ctx, []*common.UpstreamConfig{
		svmUpstreamConfig("rpc1", "svm-sendtx-rpc1.localhost"),
		svmUpstreamConfig("rpc2", "svm-sendtx-rpc2.localhost"),
	})
	// Pin the order so rpc1 is always tried first. The double-spend guard assertion
	// only holds if we know the "primary" is actually the one receiving the error.
	net.PinUpstreamOrderForTest("rpc1", "rpc2")

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"sendTransaction","params":["base64tx"]}`))
	resp, err := svmProjectForward(ctx, net, req)
	// The guard must surface the primary error OR the primary's error payload,
	// never the secondary's successful response.
	if err != nil {
		assert.NotContains(t, err.Error(), "DuplicateBroadcastSignature",
			"secondary upstream was called despite double-spend guard")
	}
	if resp != nil {
		jrr, _ := resp.JsonRpcResponse()
		if jrr != nil {
			assert.NotContains(t, string(jrr.GetResultBytes()), "DuplicateBroadcastSignature",
				"secondary upstream result was returned to caller; retry guard failed")
		}
	}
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

// TestSvm_PollDemand_QuietWakeTwoPods walks the Solana poll rule (spec §6.8
// poll demand) through two pods that share state, over HTTP: no poll without
// a client, a read that ends the quiet spell answered once a woken poll's
// processed slot left a view fresh (a probe answered with no slot releases
// nothing, a slow finalized probe holds nothing), one poll per debounce
// across both pods under demand, no poll once the cooldown after the last
// client ends, and no wait on a wake while a busy peer keeps the view due.
// Redis pushes a peer's report at once; DynamoDB's watch reads it every 5 s,
// longer than W, so there a pod that skips its poll on a peer's turn reads
// the peer's slots from the store, a turn lock held past the turn's wait
// included.
func TestSvm_PollDemand_QuietWakeTwoPods(t *testing.T) {
	t.Run("redis", func(t *testing.T) {
		redis, err := miniredis.Run()
		require.NoError(t, err)
		t.Cleanup(redis.Close)
		testSvmPollDemandTwoPods(t, func() *common.ConnectorConfig { return redisStore(redis.Addr()) })
	})
	t.Run("dynamodb", func(t *testing.T) {
		endpoint := startDynamoLocal(t)
		testSvmPollDemandTwoPods(t, func() *common.ConnectorConfig { return dynamoStore(endpoint, 5*time.Second) })
	})
}

func testSvmPollDemandTwoPods(t *testing.T, store func() *common.ConnectorConfig) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	const (
		host     = "svm-demand-rpc1.localhost"
		host2    = "svm-demand-rpc2.localhost"
		tick     = svm.DefaultPollInterval
		cooldown = time.Second
		debounce = 1500 * time.Millisecond
		// A wake polls within ~3 ms; a wake left to the next tick polls
		// ~200 ms after the read, its phase set by the boot.
		atOnce = tick / 8
		// rpc1's processed slot lands this long after its probe is sent.
		slotDelay = 300 * time.Millisecond
		// The store's lock wait outlasts a turn's wait, a quarter of the
		// debounce, as at the defaults, where both are 100 ms: a turn lock
		// held past it spends the turn's whole wait.
		lockWait = debounce
	)
	// W: a read the wake holds waits at most this long (networks.go).
	w := health.FreshnessWindow(tick)

	// From phase 6 rpc2 is dead: no request to it gets an answer.
	var rpc2Dead atomic.Bool
	gock.New("http://" + host2).
		Post("").
		Persist().
		Filter(func(r *http.Request) bool { return r.URL.Host == host2 && rpc2Dead.Load() }).
		ReplyError(errors.New("connection refused"))
	// stage picks the chain the vendors show: phases 1-4 see stage 0, and
	// phase 5 moves it on across its quiet spell. rpc1's shred-insert slot,
	// processed slot and getBalance context slot are the stage's processed
	// slot; rpc2 answers getMaxShredInsertSlot and getBalance alike.
	var stage atomic.Int32
	stages := []struct{ processed, finalized int64 }{{1000, 990}, {1005, 1003}, {1015, 1010}}
	// Every poll that sends sends one getMaxShredInsertSlot, so rpc1's sends
	// are the vendor's poll count.
	var mu sync.Mutex
	var polls []time.Time
	// While slowFinalized is set, rpc1's finalized slot lands W after its
	// probe: a read the wake holds waits for the processed slot only.
	var slowFinalized atomic.Bool
	// Registered before the poller mocks, so they answer first.
	for s, c := range stages {
		staged := func(r *http.Request, h string, in ...string) bool {
			if r.URL.Host != h || stage.Load() != int32(s) {
				return false
			}
			body := util.SafeReadBody(r)
			for _, part := range in {
				if !strings.Contains(body, part) {
					return false
				}
			}
			return true
		}
		for _, h := range []string{host, host2} {
			gock.New("http://" + h).
				Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					if !staged(r, h, `"method":"getMaxShredInsertSlot"`) {
						return false
					}
					if h == host {
						mu.Lock()
						polls = append(polls, time.Now())
						mu.Unlock()
					}
					return true
				}).
				Reply(200).
				JSON([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":%d}`, c.processed)))
			gock.New("http://" + h).
				Post("").
				Persist().
				Filter(func(r *http.Request) bool { return staged(r, h, `"method":"getBalance"`) }).
				Reply(200).
				JSON([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":%d},"value":42}}`, c.processed)))
		}
		// rpc1's processed slot lands slotDelay after its probe.
		gock.New("http://" + host).
			Post("").
			Persist().
			Filter(func(r *http.Request) bool { return staged(r, host, `"method":"getSlot"`, "processed") }).
			Reply(200).
			Delay(slotDelay).
			JSON([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":%d}`, c.processed)))
		gock.New("http://" + host).
			Post("").
			Persist().
			Filter(func(r *http.Request) bool {
				return !slowFinalized.Load() && staged(r, host, `"method":"getSlot"`, "finalized")
			}).
			Reply(200).
			JSON([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":%d}`, c.finalized)))
	}
	gock.New("http://" + host).
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			body := util.SafeReadBody(r)
			return r.URL.Host == host && slowFinalized.Load() && strings.Contains(body, `"method":"getSlot"`) && strings.Contains(body, "finalized")
		}).
		Reply(200).
		Delay(w).
		JSON([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":%d}`, stages[2].finalized)))
	// rpc2 answers every slot probe at once with no slot: proof of liveness
	// but no view.
	gock.New("http://" + host2).
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			return r.URL.Host == host2 && strings.Contains(util.SafeReadBody(r), `"method":"getSlot"`)
		}).
		Reply(200).
		JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":"busy"}`))
	for _, h := range []string{host, host2} {
		util.SetupMocksForSvmStatePoller(h, 1000, 990)
	}
	pollsSince := func(from time.Time) []time.Time {
		mu.Lock()
		defer mu.Unlock()
		var out []time.Time
		for _, at := range polls {
			if !at.Before(from) {
				out = append(out, at)
			}
		}
		return out
	}

	client := &http.Client{}
	project := func() *common.ProjectConfig {
		return &common.ProjectConfig{
			Id: "test_project",
			Networks: []*common.NetworkConfig{{
				Architecture:       common.ArchitectureSvm,
				Svm:                &common.SvmNetworkConfig{Cluster: "mainnet-beta", StatePollerDebounce: common.Duration(debounce)},
				PollDemandCooldown: common.Duration(cooldown),
			}},
			Upstreams: []*common.UpstreamConfig{svmUpstreamConfig("rpc1", host), svmUpstreamConfig("rpc2", host2)},
		}
	}
	const balance = `{"jsonrpc":"2.0","id":1,"method":"getBalance","params":["11111111111111111111111111111111"]}`
	// rpc returns the pod's answer to body, or the error, for the test
	// goroutine to check: reads also run from other goroutines. ctx ends
	// the request.
	rpc := func(ctx context.Context, url, body string) string {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
		if err != nil {
			return err.Error()
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return err.Error()
		}
		defer resp.Body.Close()
		answer, err := io.ReadAll(resp.Body)
		if err != nil {
			return err.Error()
		}
		return string(answer)
	}
	getBalance := func(url string) string {
		return rpc(t.Context(), url, balance)
	}

	booted := time.Now()
	pods := []svmPod{
		startSvmPod(t, store(), lockWait, "pod-1", project()),
		startSvmPod(t, store(), lockWait, "pod-2", project()),
	}
	pod1, pod2 := pods[0].url, pods[1].url

	// 1. No client: each pod polls once at boot, then neither polls. Two
	// ticks let the boot polls land; the quiet then outlasts the slot
	// views' freshness (debounce + W), so the wake finds no view to use.
	time.Sleep(2 * tick)
	quietFrom := time.Now()
	require.GreaterOrEqual(t, len(pollsSince(booted)), 2, "each pod polls at boot")
	time.Sleep(debounce + w)
	require.Empty(t, pollsSince(quietFrom), "a pod polled with no client")

	// 2. Reads that end the quiet spell on both pods at once pay the owed
	// tick at once, and one pod takes the poll's turn
	// (SharedStateRegistry.TakeTurn): the vendor sees one poll. Each read
	// waits for rpc1's slot, not for rpc2's slotless answer, and not for W
	// (§6.8 quiet spell).
	sent := time.Now()
	answers := make([]string, 2)
	took := make([]time.Duration, 2)
	var wg sync.WaitGroup
	for i, pod := range []string{pod1, pod2} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			answers[i] = getBalance(pod)
			took[i] = time.Since(sent)
		}()
	}
	wg.Wait()
	for i, answer := range answers {
		require.Contains(t, answer, `"value":42`)
		require.GreaterOrEqual(t, took[i], slotDelay, "pod-%d's read passed the wake before a slot view was fresh", i+1)
		require.Less(t, took[i], w, "pod-%d's read waited out W", i+1)
	}
	woke := pollsSince(sent)
	require.Len(t, woke, 1, "one wake poll for both pods: %v", woke)
	require.Less(t, woke[0].Sub(sent), atOnce, "the wake polls at once, not at the next tick")

	// 3. Under demand on both pods, the vendor sees at most one poll per
	// debounce.
	for end, i := time.Now().Add(3*debounce), 0; time.Now().Before(end); i++ {
		require.Contains(t, getBalance([]string{pod1, pod2}[i%2]), `"value":42`)
		time.Sleep(100 * time.Millisecond)
	}
	busy := pollsSince(woke[0])
	require.GreaterOrEqual(t, len(busy), 3, "polls go on under demand: %v", busy)
	for i := 1; i < len(busy); i++ {
		require.GreaterOrEqual(t, busy[i].Sub(busy[i-1]), debounce-tick, "two polls within one debounce: %v", busy)
	}

	// 4. A cooldown after the last client, the next tick finds no demand
	// and neither pod polls again.
	time.Sleep(cooldown + 2*tick)
	quietFrom = time.Now()
	time.Sleep(4 * tick)
	require.Empty(t, pollsSince(quietFrom), "a pod polled a cooldown after the last client")

	// 5. The chain moves on across a short quiet spell, and a finalized
	// getBlock on one pod ends it the same way. A read at stage 1 leaves
	// rpc1's root at 1005; the read at stage 2 comes W/2 past that root's
	// due time, so the root is overdue at the wake yet younger than
	// debounce + W. The read waits for rpc1's processed slot, not for
	// rpc1's finalized probe, slow this time: the processed report alone
	// ends the wake's wait. The overdue root bounds no read: block 1012,
	// 7 slots past it and more than the guard's margin of 5, reaches rpc1.
	stage.Store(1)
	sent = time.Now()
	require.Contains(t, getBalance(pod2+"?use-upstream=rpc1"), `"value":42`)
	time.Sleep(time.Until(sent.Add(slotDelay + debounce + w/2)))
	getBlock := svmCountedMock(host, "getBlock", 0, 200,
		`{"jsonrpc":"2.0","id":1,"result":{"blockhash":"b","previousBlockhash":"a","parentSlot":1011,"transactions":[]}}`)
	stage.Store(2)
	slowFinalized.Store(true)
	sent = time.Now()
	block := rpc(t.Context(), pod2+"?use-upstream=rpc1",
		`{"jsonrpc":"2.0","id":1,"method":"getBlock","params":[1012,{"commitment":"finalized","maxSupportedTransactionVersion":0}]}`)
	tookOne := time.Since(sent)
	slowFinalized.Store(false)
	require.Contains(t, block, `"parentSlot":1011`, "the root the spell left rejected a block past it")
	require.Positive(t, getBlock.Load(), "the read must reach rpc1")
	woke = pollsSince(sent)
	require.Len(t, woke, 1, "pod-2's wake poll answers before the read: %v", woke)
	require.Less(t, woke[0].Sub(sent), atOnce, "pod-2's wake polls at once, not at the next tick")
	require.GreaterOrEqual(t, tookOne, slotDelay, "pod-2's read passed the wake before a slot view was fresh")
	require.Less(t, tookOne, w/2, "pod-2's read waited for rpc1's slow finalized probe")

	// 6. A pod whose peer stays busy wakes on the peer's slot view. The
	// peer's traffic on rpc1 skips its slot probes (the traffic gate), and
	// its poll publishes the views traffic dated, so a read just after that
	// poll finds the view due after the wake: the woken poll reuses it and
	// the read waits for no vendor fetch.
	// The busy loop ends with the test, an assertion's exit included: the
	// cleanup cancels it and waits for it before the pods stop.
	peer, stopBusy := context.WithCancel(t.Context())
	busyDone := make(chan struct{})
	t.Cleanup(func() {
		stopBusy()
		<-busyDone
	})
	go func() {
		defer close(busyDone)
		for peer.Err() == nil {
			rpc(peer, pod2+"?use-upstream=rpc1", balance)
			select {
			case <-peer.Done():
			case <-time.After(100 * time.Millisecond):
			}
		}
	}()
	time.Sleep(cooldown + 3*tick)
	from := time.Now()
	for len(pollsSince(from)) == 0 {
		require.Less(t, time.Since(from), 2*debounce, "pod-2 stopped polling under demand")
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(tick / 4)
	sent = time.Now()
	require.Contains(t, getBalance(pod1), `"value":42`)
	require.Less(t, time.Since(sent), slotDelay, "pod-1's read waited for a fetch while pod-2 kept the view due")
	require.Empty(t, pollsSince(sent), "pod-1's woken poll fetched while pod-2 kept the view due")
	stopBusy()
	<-busyDone

	// 7. rpc2 dies under demand on both pods. One pod can win every poll
	// turn, so the other never polls rpc2; both still cordon it after 2
	// dead polls, counted in the turn's record, and every read answers
	// from rpc1.
	cordoned := func(pod svmPod) bool {
		prj, err := pod.erpc.GetProject("test_project")
		require.NoError(t, err)
		for _, up := range prj.upstreamsRegistry.GetAllUpstreams() {
			if up.Id() == "rpc2" {
				reason, ok := up.CordonedReason("*")
				return ok && strings.Contains(reason, "not answering state probes")
			}
		}
		return false
	}
	require.False(t, cordoned(pods[0]) || cordoned(pods[1]), "rpc2 cordoned while alive")
	rpc2Dead.Store(true)
	died := time.Now()
	for i := 0; !(cordoned(pods[0]) && cordoned(pods[1])); i++ {
		require.Less(t, time.Since(died), 6*debounce, "pod-1 cordoned: %v, pod-2 cordoned: %v", cordoned(pods[0]), cordoned(pods[1]))
		require.Contains(t, getBalance([]string{pod1, pod2}[i%2]), `"value":42`)
		time.Sleep(100 * time.Millisecond)
	}

	// 8. A turn lock held past the turn's wait, as a peer's slow store
	// exchange holds it, costs a pod its poll turn, never the peer's
	// slots: the pod reads them with a wait of its own. Pod-1 wakes and
	// polls rpc1; with rpc1's turn lock held, pod-2's wake neither polls
	// nor waits past its turn's two store exchanges, half a debounce.
	// DynamoDB's watch is slower than W, so there only that read brings
	// pod-1's slots.
	time.Sleep(cooldown + 2*tick + debounce + w)
	sent = time.Now()
	require.Contains(t, getBalance(pod1), `"value":42`)
	require.Len(t, pollsSince(sent), 1, "pod-1's wake polls rpc1")
	release := holdTurnLock(t, store(), pods[0], "rpc1")
	sent = time.Now()
	require.Contains(t, getBalance(pod2), `"value":42`)
	tookHeld := time.Since(sent)
	require.Empty(t, pollsSince(sent), "pod-2 polled rpc1 while its turn lock was held")
	require.Less(t, tookHeld, debounce/2, "pod-2's read waited past its turn's two store exchanges")
	release()
}

// holdTurnLock takes upstream id's poll turn lock
// (SharedStateRegistry.TakeTurn) in connector's store, as a third holder
// would, until the returned func lets it go.
func holdTurnLock(t *testing.T, connector *common.ConnectorConfig, pod svmPod, id string) func() {
	t.Helper()
	prj, err := pod.erpc.GetProject("test_project")
	require.NoError(t, err)
	var key string
	for _, up := range prj.upstreamsRegistry.GetAllUpstreams() {
		if up.Id() == id {
			key = "svm-pods/svm/pollTurn/" + common.UniqueUpstreamKey(up)
		}
	}
	require.NotEmpty(t, key, "no upstream %s", id)
	ssrCfg := &common.SharedStateConfig{ClusterKey: "svm-pods", Connector: connector}
	require.NoError(t, ssrCfg.SetDefaults("svm-pods"))
	c, err := data.NewConnector(t.Context(), &log.Logger, ssrCfg.Connector)
	require.NoError(t, err)
	lock, err := c.Lock(t.Context(), key, time.Minute, time.Second)
	require.NoError(t, err)
	return func() { require.NoError(t, lock.Unlock(context.Background())) }
}

// TestSvm_RestartOnOldSharedSlots restarts a pod on the slot reports the
// previous pod left in redis (spec §14): each stored report keeps its age, so
// one older than a debounce plus W bounds no routing. While the new pod's
// boot poll is still out, a block the chain made since the stop reaches the
// upstream, as on a cold pod, and is not answered "not available" from the
// old shred-insert slot.
func TestSvm_RestartOnOldSharedSlots(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	const (
		host     = "svm-restart-rpc1.localhost"
		debounce = time.Second
		// stored is the slot the previous pod stored; the chain made slot
		// asked since.
		stored = int64(1000)
		asked  = int64(4000)
	)
	w := health.FreshnessWindow(svm.DefaultPollInterval)
	project := func() *common.ProjectConfig {
		return &common.ProjectConfig{
			Id: "test_project",
			Networks: []*common.NetworkConfig{{
				Architecture: common.ArchitectureSvm,
				Svm:          &common.SvmNetworkConfig{Cluster: "mainnet-beta", StatePollerDebounce: common.Duration(debounce)},
			}},
			Upstreams: []*common.UpstreamConfig{svmUpstreamConfig("rpc1", host)},
		}
	}
	redis, err := miniredis.Run()
	require.NoError(t, err)
	t.Cleanup(redis.Close)

	// 1. The previous pod polls the upstream at slot 1000 and stores its
	// shred-insert slot, then stops.
	util.SetupMocksForSvmStatePoller(host, stored, stored-10)
	previous := startSvmPod(t, redisStore(redis.Addr()), 0, "pod-1", project())
	require.Eventually(t, func() bool {
		for _, k := range redis.Keys() {
			if v, err := redis.Get(k); err == nil && strings.Contains(k, "svm/maxShredInsertSlot/") && strings.Contains(v, fmt.Sprintf(`"v":%d`, stored)) {
				return true
			}
		}
		return false
	}, 5*time.Second, 20*time.Millisecond, "the previous pod never stored its shred-insert slot")
	previous.stop()
	// 2. The stored reports age past a debounce plus W.
	time.Sleep(debounce + w + 500*time.Millisecond)

	// 3. The upstream's slot probes hang, so the new pod's boot poll is still
	// out when a client asks for a block made since the stop.
	util.ResetGock()
	gock.New("http://" + host).
		Post("").
		Persist().
		Filter(func(r *http.Request) bool {
			body := util.SafeReadBody(r)
			return r.URL.Host == host && (strings.Contains(body, `"method":"getSlot"`) || strings.Contains(body, "getMaxShredInsertSlot"))
		}).
		Reply(200).
		Delay(time.Minute).
		JSON([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":%d}`, asked)))
	getBlock := svmCountedMock(host, "getBlock", 0, 200,
		fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":{"blockhash":"b","previousBlockhash":"a","parentSlot":%d,"transactions":[]}}`, asked-1))
	util.SetupMocksForSvmStatePoller(host, asked, asked-10)
	pod := startSvmPod(t, redisStore(redis.Addr()), 0, "pod-2", project())
	prj, err := pod.erpc.GetProject("test_project")
	require.NoError(t, err)
	ups := prj.upstreamsRegistry.GetNetworkUpstreams(context.Background(), util.SvmNetworkId("", "mainnet-beta"))
	require.Len(t, ups, 1)
	shred := pod.state.GetCounterInt64("svm/maxShredInsertSlot/"+common.UniqueUpstreamKey(ups[0]), svm.DefaultToleratedSlotRollback)
	require.Eventually(t, func() bool { return shred.GetValue() == stored },
		5*time.Second, 20*time.Millisecond, "the new pod never loaded the stored shred-insert slot")

	resp, err := http.Post(pod.url, "application/json", strings.NewReader(fmt.Sprintf(
		`{"jsonrpc":"2.0","id":1,"method":"getBlock","params":[%d,{"maxSupportedTransactionVersion":0}]}`, asked)))
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, resp.Body.Close())
	require.NoError(t, err)
	require.Contains(t, string(body), fmt.Sprintf(`"parentSlot":%d`, asked-1))
	require.Positive(t, getBlock.Load(), "the read must reach the upstream")
}

// svmPod is one eRPC pod that shares state through a store, as in production.
type svmPod struct {
	url   string
	erpc  *ERPC
	state data.SharedStateRegistry
	// stop ends the pod as a restart does; the test's cleanup stops it too.
	stop func()
}

// redisStore is shared state in the redis at addr.
func redisStore(addr string) *common.ConnectorConfig {
	return &common.ConnectorConfig{
		Driver: common.DriverRedis,
		Redis: &common.RedisConnectorConfig{
			Addr:         addr,
			ConnPoolSize: 5,
			InitTimeout:  common.Duration(2 * time.Second),
			GetTimeout:   common.Duration(2 * time.Second),
			SetTimeout:   common.Duration(2 * time.Second),
		},
	}
}

// dynamoStore is shared state in the DynamoDB at endpoint, whose counter
// watch reads the table every watch.
func dynamoStore(endpoint string, watch time.Duration) *common.ConnectorConfig {
	return &common.ConnectorConfig{
		Driver: common.DriverDynamoDB,
		DynamoDB: &common.DynamoDBConnectorConfig{
			Endpoint:          endpoint,
			Region:            "us-west-2",
			Table:             "svm_pods",
			PartitionKeyName:  "pk",
			RangeKeyName:      "rk",
			ReverseIndexName:  "rk-pk-index",
			TTLAttributeName:  "ttl",
			InitTimeout:       common.Duration(5 * time.Second),
			GetTimeout:        common.Duration(2 * time.Second),
			SetTimeout:        common.Duration(2 * time.Second),
			StatePollInterval: common.Duration(watch),
			Auth: &common.AwsAuthConfig{
				Mode:            "secret",
				AccessKeyID:     "fakeKey",
				SecretAccessKey: "fakeSecret",
			},
		},
	}
}

// startDynamoLocal runs DynamoDB Local for the test and returns its endpoint.
// A listening port is not readiness: docker's proxy accepts before the JVM
// serves, so it waits for any HTTP answer.
func startDynamoLocal(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "amazon/dynamodb-local",
			ExposedPorts: []string{"8000/tcp"},
			WaitingFor: wait.ForHTTP("/").WithPort("8000/tcp").
				WithStatusCodeMatcher(func(int) bool { return true }).
				WithStartupTimeout(2 * time.Minute),
		},
		Started: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Terminate(ctx) })
	host, err := c.Host(ctx)
	require.NoError(t, err)
	port, err := c.MappedPort(ctx, "8000")
	require.NoError(t, err)
	return fmt.Sprintf("http://%s:%s", host, port.Port())
}

// startSvmPod boots the pod name: it serves project over HTTP and shares state
// through connector, whose lock waits lockMaxWait, or the default when 0.
func startSvmPod(t *testing.T, connector *common.ConnectorConfig, lockMaxWait time.Duration, name string, project *common.ProjectConfig) svmPod {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Setenv("INSTANCE_ID", name)
	cfg := &common.Config{
		Server:       &common.ServerConfig{ListenV4: util.BoolPtr(true)},
		Projects:     []*common.ProjectConfig{project},
		RateLimiters: &common.RateLimiterConfig{},
	}
	require.NoError(t, cfg.SetDefaults(nil))
	ssrCfg := &common.SharedStateConfig{ClusterKey: "svm-pods", Connector: connector, LockMaxWait: common.Duration(lockMaxWait)}
	require.NoError(t, ssrCfg.SetDefaults("svm-pods"))
	logger := log.Logger
	ssr, err := data.NewSharedStateRegistry(ctx, &logger, ssrCfg)
	require.NoError(t, err)
	instance, err := NewERPC(ctx, &logger, ssr, nil, nil, cfg)
	stopERPCAtEnd(t, instance, ctx)
	t.Cleanup(cancel)
	require.NoError(t, err)
	instance.Bootstrap(ctx)
	srv, err := NewHttpServer(ctx, &logger, cfg.Server, cfg.HealthCheck, cfg.Admin, instance)
	require.NoError(t, err)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = srv.serverV4.Serve(listener) }()
	t.Cleanup(func() { _ = srv.serverV4.Shutdown(context.Background()) })
	// The network binds its upstream's poller to its demand as it is
	// prepared (Network.upstreamJoined); a poller with none polls each tick.
	prj, err := instance.GetProject(project.Id)
	require.NoError(t, err)
	_, err = prj.networksRegistry.GetNetwork(ctx, util.SvmNetworkId("", "mainnet-beta"))
	require.NoError(t, err)
	return svmPod{
		url:   fmt.Sprintf("http://%s/%s/svm/mainnet-beta", listener.Addr(), project.Id),
		erpc:  instance,
		state: ssr,
		stop: func() {
			_ = srv.serverV4.Shutdown(context.Background())
			cancel()
			waitStopped(t, name, ctx, instance.wait)
		},
	}
}
