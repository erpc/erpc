package erpc

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/util"
	"github.com/h2non/gock"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/require"
)

// This test validates that split-on-error happens end-to-end at project-level (post-forward)
// and returns a merged response when the upstream responds with a 413-like large-range error.
func TestHttp_EvmGetLogs_SplitOnError_MergedResponse(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	gock.EnableNetworking()
	gock.NetworkingFilter(func(req *http.Request) bool {
		// Allow localhost connections for the test HTTP server; mock only upstream
		return strings.Split(req.URL.Host, ":")[0] == "localhost"
	})
	util.SetupMocksForEvmStatePoller()
	defer util.AssertNoPendingMocks(t, 0)

	// 1) Initial upstream call returns request-too-large (range) error
	gock.New("http://rpc1.localhost").
		Post("/").
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "eth_getLogs") }).
		Times(1).
		Reply(200).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      1,
			"error": map[string]interface{}{
				"code":    int(common.JsonRpcErrorCallException),
				"message": "Request exceeds the range",
			},
		})

	// 2) After split-on-error, sub-requests should be issued; respond to two ranges
	gock.New("http://rpc1.localhost").
		Post("/").
		Filter(func(r *http.Request) bool {
			b := util.SafeReadBody(r)
			return strings.Contains(b, "eth_getLogs") && strings.Contains(b, "\"fromBlock\":\"0x18100\"") && strings.Contains(b, "\"toBlock\":\"0x181ff\"")
		}).
		Times(1).
		Reply(200).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      2,
			"result": []map[string]interface{}{
				{"blockNumber": "0x18101", "logIndex": "0x2"},
			},
		})
	gock.New("http://rpc1.localhost").
		Post("/").
		Filter(func(r *http.Request) bool {
			b := util.SafeReadBody(r)
			return strings.Contains(b, "eth_getLogs") && strings.Contains(b, "\"fromBlock\":\"0x18200\"") && strings.Contains(b, "\"toBlock\":\"0x182ff\"")
		}).
		Times(1).
		Reply(200).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      3,
			"result": []map[string]interface{}{
				{"blockNumber": "0x18202", "logIndex": "0x3"},
			},
		})

	// --- Real server setup (mirrors http_server_test.go style) ---
	logger := log.Logger
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := &common.Config{
		Server: &common.ServerConfig{ListenV4: util.BoolPtr(true)},
		Projects: []*common.ProjectConfig{
			{
				Id: "test_project",
				Networks: []*common.NetworkConfig{
					{
						Architecture: common.ArchitectureEvm,
						Evm:          &common.EvmNetworkConfig{ChainId: 123, GetLogsSplitOnError: util.BoolPtr(true)},
					},
				},
				Upstreams: []*common.UpstreamConfig{
					{
						Type:     common.UpstreamTypeEvm,
						Endpoint: "http://rpc1.localhost",
						Evm:      &common.EvmUpstreamConfig{ChainId: 123},
					},
				},
			},
		},
		RateLimiters: &common.RateLimiterConfig{},
	}

	ssr, err := data.NewSharedStateRegistry(ctx, &logger, &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{Driver: "memory", Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"}},
	})
	require.NoError(t, err)

	erpcInstance, err := NewERPC(ctx, &logger, ssr, nil, nil, cfg)
	stopERPCAtEnd(t, erpcInstance, ctx)
	require.NoError(t, err)
	erpcInstance.Bootstrap(ctx)
	require.NoError(t, err)

	httpServer, err := NewHttpServer(ctx, &logger, cfg.Server, cfg.HealthCheck, cfg.Admin, erpcInstance)
	require.NoError(t, err)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	go func() {
		_ = httpServer.serverV4.Serve(listener)
	}()
	defer httpServer.serverV4.Shutdown(ctx)
	// Wait a bit for server
	time.Sleep(100 * time.Millisecond)

	baseURL := fmt.Sprintf("http://localhost:%d", port)
	send := func(body string, headers map[string]string) (int, string) {
		req, err := http.NewRequest("POST", baseURL+"/test_project/evm/123", strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		client := &http.Client{Timeout: 5 * time.Second}
		resp, err := client.Do(req)
		if err != nil {
			return 0, err.Error()
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	payload := `{"jsonrpc":"2.0","method":"eth_getLogs","params":[{"fromBlock":"0x18100","toBlock":"0x182ff","topics":["0x0000000000000000000000000000000000000000000000000000000000001234"]}],"id":1}`
	status, body := 0, ""
	status, body = send(payload, nil)
	if status != 200 {
		t.Fatalf("unexpected status: %d body=%s", status, body)
	}
	if !strings.Contains(body, "\"result\":") {
		t.Fatalf("expected merged result, got: %s", body)
	}
	if !(strings.Contains(body, "\"0x18101\"") && strings.Contains(body, "\"0x18202\"")) {
		t.Fatalf("expected logs from both sub-requests, got: %s", body)
	}
}

// Proactive range splitting is per upstream: rpc1 (threshold 2) gets its own
// pieces, and rpc2 (no threshold) gets the whole range. When one of rpc1's
// pieces fails, the retry gives rpc2 the whole range, not rpc1's pieces.
// Those two requests skip consensus by directive. Under consensus the range
// splits once, at the smallest threshold, and every participant answers each
// piece exactly once: none re-splits it or gets the whole range.
func TestHttp_EvmGetLogs_ProactiveRangeSplit_MergedResponse(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	gock.EnableNetworking()
	gock.NetworkingFilter(func(req *http.Request) bool {
		// Allow localhost connections for the test HTTP server; mock only upstream
		return strings.Split(req.URL.Host, ":")[0] == "localhost"
	})
	util.SetupMocksForEvmStatePoller()
	// The persisted failure mocks stay pending.
	defer util.AssertNoPendingMocks(t, 2)

	// 0x100..0x104: rpc2 fails the whole range; rpc1 serves its pieces
	// [0x100-0x101], [0x102-0x103], [0x104-0x104].
	gock.New("http://rpc2.localhost").
		Post("/").
		Persist().
		Filter(func(r *http.Request) bool {
			b := util.SafeReadBody(r)
			return strings.Contains(b, "eth_getLogs") && strings.Contains(b, "\"fromBlock\":\"0x10")
		}).
		Reply(500).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      7,
			"error":   map[string]interface{}{"code": -32603, "message": "internal error"},
		})
	gock.New("http://rpc1.localhost").
		Post("/").
		Filter(func(r *http.Request) bool {
			b := util.SafeReadBody(r)
			return strings.Contains(b, "eth_getLogs") && strings.Contains(b, "\"fromBlock\":\"0x100\"") && strings.Contains(b, "\"toBlock\":\"0x101\"")
		}).
		Times(1).
		Reply(200).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      2,
			"result": []map[string]interface{}{
				{"blockNumber": "0x100", "logIndex": "0x1"},
			},
		})

	gock.New("http://rpc1.localhost").
		Post("/").
		Filter(func(r *http.Request) bool {
			b := util.SafeReadBody(r)
			return strings.Contains(b, "eth_getLogs") && strings.Contains(b, "\"fromBlock\":\"0x102\"") && strings.Contains(b, "\"toBlock\":\"0x103\"")
		}).
		Times(1).
		Reply(200).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      3,
			"result": []map[string]interface{}{
				{"blockNumber": "0x103", "logIndex": "0x2"},
			},
		})

	gock.New("http://rpc1.localhost").
		Post("/").
		Filter(func(r *http.Request) bool {
			b := util.SafeReadBody(r)
			return strings.Contains(b, "eth_getLogs") && strings.Contains(b, "\"fromBlock\":\"0x104\"") && strings.Contains(b, "\"toBlock\":\"0x104\"")
		}).
		Times(1).
		Reply(200).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      4,
			"result": []map[string]interface{}{
				{"blockNumber": "0x104", "logIndex": "0x3"},
			},
		})

	// 0x200..0x204: every rpc1 piece fails; rpc2 takes the whole range in one
	// call.
	gock.New("http://rpc1.localhost").
		Post("/").
		Persist().
		Filter(func(r *http.Request) bool {
			b := util.SafeReadBody(r)
			return strings.Contains(b, "eth_getLogs") && strings.Contains(b, "\"fromBlock\":\"0x20")
		}).
		Reply(500).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      5,
			"error":   map[string]interface{}{"code": -32603, "message": "internal error"},
		})
	gock.New("http://rpc2.localhost").
		Post("/").
		Filter(func(r *http.Request) bool {
			b := util.SafeReadBody(r)
			return strings.Contains(b, "eth_getLogs") && strings.Contains(b, "\"fromBlock\":\"0x200\"") && strings.Contains(b, "\"toBlock\":\"0x204\"")
		}).
		Times(1).
		Reply(200).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      6,
			"result": []map[string]interface{}{
				{"blockNumber": "0x200", "logIndex": "0x1"},
				{"blockNumber": "0x202", "logIndex": "0x2"},
			},
		})

	// 0x300..0x304 under consensus: rpc1 (threshold 2) and rpc2 (no
	// threshold) each answer the same three pieces, once.
	for _, host := range []string{"rpc1", "rpc2"} {
		for _, piece := range [][2]string{{"0x300", "0x301"}, {"0x302", "0x303"}, {"0x304", "0x304"}} {
			gock.New("http://" + host + ".localhost").
				Post("/").
				Filter(func(r *http.Request) bool {
					b := util.SafeReadBody(r)
					return strings.Contains(b, "eth_getLogs") && strings.Contains(b, "\"fromBlock\":\""+piece[0]+"\"") && strings.Contains(b, "\"toBlock\":\""+piece[1]+"\"")
				}).
				Times(1).
				Reply(200).
				JSON(map[string]interface{}{
					"jsonrpc": "2.0",
					"id":      8,
					"result":  []map[string]interface{}{{"blockNumber": piece[0], "logIndex": "0x1"}},
				})
		}
	}

	// --- Real server setup ---
	logger := log.Logger
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := &common.Config{
		Server: &common.ServerConfig{ListenV4: util.BoolPtr(true)},
		Projects: []*common.ProjectConfig{
			{
				Id: "test_project",
				Networks: []*common.NetworkConfig{
					{
						Architecture: common.ArchitectureEvm,
						Evm:          &common.EvmNetworkConfig{ChainId: 123, GetLogsSplitOnError: util.BoolPtr(true), GetLogsSplitConcurrency: 8},
						// Frozen, so the first request reaches rpc1 first.
						SelectionPolicy: &common.SelectionPolicyConfig{EvalInterval: 0},
						// The first two requests skip consensus by directive.
						Failsafe: []*common.FailsafeConfig{{
							MatchMethod: "eth_getLogs",
							Retry:       &common.RetryPolicyConfig{MaxAttempts: 3},
							Consensus: &common.ConsensusPolicyConfig{
								MaxParticipants:    2,
								AgreementThreshold: 2,
							},
						}},
					},
				},
				Upstreams: []*common.UpstreamConfig{
					{
						Id:       "rpc1",
						Type:     common.UpstreamTypeEvm,
						Endpoint: "http://rpc1.localhost",
						Evm:      &common.EvmUpstreamConfig{ChainId: 123, GetLogsAutoSplittingRangeThreshold: 2},
					},
					{
						Id:       "rpc2",
						Type:     common.UpstreamTypeEvm,
						Endpoint: "http://rpc2.localhost",
						Evm:      &common.EvmUpstreamConfig{ChainId: 123},
					},
				},
			},
		},
		RateLimiters: &common.RateLimiterConfig{},
	}

	ssr, err := data.NewSharedStateRegistry(ctx, &logger, &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{Driver: "memory", Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"}},
	})
	require.NoError(t, err)

	erpcInstance, err := NewERPC(ctx, &logger, ssr, nil, nil, cfg)
	stopERPCAtEnd(t, erpcInstance, ctx)
	require.NoError(t, err)
	erpcInstance.Bootstrap(ctx)
	require.NoError(t, err)
	prj, err := erpcInstance.GetProject("test_project")
	require.NoError(t, err)
	ntw, err := prj.GetNetwork(ctx, util.EvmNetworkId(123))
	require.NoError(t, err)
	ntw.PinUpstreamOrderForTest("rpc1", "rpc2")

	httpServer, err := NewHttpServer(ctx, &logger, cfg.Server, cfg.HealthCheck, cfg.Admin, erpcInstance)
	require.NoError(t, err)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	go func() { _ = httpServer.serverV4.Serve(listener) }()
	defer httpServer.serverV4.Shutdown(ctx)
	time.Sleep(100 * time.Millisecond)

	baseURL := fmt.Sprintf("http://localhost:%d", port)
	send := func(body string, headers map[string]string) (int, string) {
		req, err := http.NewRequest("POST", baseURL+"/test_project/evm/123", strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		client := &http.Client{Timeout: 5 * time.Second}
		resp, err := client.Do(req)
		if err != nil {
			return 0, err.Error()
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	// Sent first, while the pinned order puts rpc1 first: its pieces fail, so
	// this exercises the retry of the whole range on rpc2.
	skipConsensus := map[string]string{"X-ERPC-Skip-Consensus": "true"}
	status, body := send(`{"jsonrpc":"2.0","method":"eth_getLogs","params":[{"fromBlock":"0x200","toBlock":"0x204"}],"id":2}`, skipConsensus)
	require.Equal(t, 200, status, body)
	var out map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(body), &out))
	arr, _ := out["result"].([]interface{})
	require.Equal(t, 2, len(arr), body)

	status, body = send(`{"jsonrpc":"2.0","method":"eth_getLogs","params":[{"fromBlock":"0x100","toBlock":"0x104"}],"id":1}`, skipConsensus)
	require.Equal(t, 200, status, body)
	var out2 map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(body), &out2))
	arr, _ = out2["result"].([]interface{})
	require.Equal(t, 3, len(arr), body)

	status, body = send(`{"jsonrpc":"2.0","method":"eth_getLogs","params":[{"fromBlock":"0x300","toBlock":"0x304"}],"id":3}`, nil)
	require.Equal(t, 200, status, body)
	var out3 map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(body), &out3))
	arr, _ = out3["result"].([]interface{})
	require.Equal(t, 3, len(arr), body)
}

// The network's getLogsMaxAllowedRange is enforced before the cache read: an
// over-cap eth_getLogs is refused even when the cache holds an answer for it, so
// a request the network will refuse never costs a cache connector (on edge, one
// wide Prism scan) first. A within-cap request is still served from the cache.
func TestHttp_EvmGetLogs_MaxRange_EnforcedBeforeCache(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	gock.EnableNetworking()
	gock.NetworkingFilter(func(req *http.Request) bool {
		return strings.Split(req.URL.Host, ":")[0] == "localhost"
	})
	util.SetupMocksForEvmStatePoller()
	// No eth_getLogs mock: neither request may reach the upstream.
	defer util.AssertNoPendingMocks(t, 0)

	cfg := &common.Config{
		Server: &common.ServerConfig{MaxTimeout: common.Duration(10 * time.Second).Ptr()},
		Database: &common.DatabaseConfig{
			EvmJsonRpcCache: &common.CacheConfig{
				Connectors: []*common.ConnectorConfig{
					{
						Id:     "mem",
						Driver: common.DriverMemory,
						Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
					},
				},
				Policies: []*common.CachePolicyConfig{
					{
						Network:   "*",
						Method:    "eth_getLogs",
						Finality:  common.DataFinalityStateFinalized,
						Connector: "mem",
						TTL:       common.FixedDuration(5 * time.Minute),
					},
				},
			},
		},
		Projects: []*common.ProjectConfig{
			{
				Id: "test_project",
				Networks: []*common.NetworkConfig{
					{
						Architecture: common.ArchitectureEvm,
						Evm:          &common.EvmNetworkConfig{ChainId: 123, GetLogsMaxAllowedRange: 10},
					},
				},
				Upstreams: []*common.UpstreamConfig{
					{
						Id:       "rpc1",
						Type:     common.UpstreamTypeEvm,
						Endpoint: "http://rpc1.localhost",
						Evm:      &common.EvmUpstreamConfig{ChainId: 123},
					},
				},
			},
		},
		RateLimiters: &common.RateLimiterConfig{},
	}

	send, _, _, shutdown, erpcInstance := createServerTestFixtures(cfg, t)
	defer shutdown()

	prj, err := erpcInstance.GetProject("test_project")
	require.NoError(t, err)
	ntw, err := prj.GetNetwork(context.Background(), util.EvmNetworkId(123))
	require.NoError(t, err)

	// Both ranges sit far below the finalized tip (0x11117777), so their cache
	// entries are finalized and served by the policy above.
	const overCap = `{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x100","toBlock":"0x1ff"}]}`
	const withinCap = `{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x100","toBlock":"0x104"}]}`
	// 0x0 is genesis, not an unresolved tag. 0x0–0x1ff is 512 blocks and must
	// be refused before the cache read, same as any other over-cap range.
	const genesisOverCap = `{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x0","toBlock":"0x1ff"}]}`
	seed := func(body, blockNumber string) {
		req := common.NewNormalizedRequest([]byte(body))
		req.SetNetwork(ntw)
		jrr, err := common.NewJsonRpcResponse(1, []map[string]interface{}{{"blockNumber": blockNumber, "logIndex": "0x0"}}, nil)
		require.NoError(t, err)
		resp := common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(jrr).WithFinality(common.DataFinalityStateFinalized)
		require.NoError(t, ntw.cacheDal.Set(context.Background(), req, resp))
		// The memory connector writes asynchronously; wait until it reads back.
		require.Eventually(t, func() bool {
			probe := common.NewNormalizedRequest([]byte(body))
			probe.SetNetwork(ntw)
			got, err := ntw.cacheDal.Get(context.Background(), probe)
			return err == nil && got != nil && !got.IsObjectNull()
		}, 2*time.Second, 20*time.Millisecond, "seeded cache entry must be readable back")
	}
	seed(overCap, "0x150")
	seed(withinCap, "0x102")
	seed(genesisOverCap, "0x10")

	// Unhappy path: 256 blocks against a cap of 10 is refused, though cached.
	// JSON-RPC application errors stay HTTP 200 with the error in the body.
	status, _, body := send(overCap, nil, nil)
	require.Equal(t, http.StatusOK, status, "body: %s", body)
	require.Contains(t, body, "ErrGetLogsExceededMaxAllowedRange")
	require.Contains(t, body, `"code":-32012`)
	require.NotContains(t, body, "0x150", "an over-cap request must not be answered from the cache")

	// Genesis-anchored over-cap range: block 0 must not skip the pre-cache check.
	status, _, body = send(genesisOverCap, nil, nil)
	require.Equal(t, http.StatusOK, status, "body: %s", body)
	require.Contains(t, body, "ErrGetLogsExceededMaxAllowedRange")
	require.Contains(t, body, `"code":-32012`)
	require.NotContains(t, body, `"blockNumber":"0x10"`, "a genesis over-cap request must not be answered from the cache")

	// Happy path: a 5-block request is still served from the cache.
	status, _, body = send(withinCap, nil, nil)
	require.Equal(t, http.StatusOK, status, "body: %s", body)
	require.Contains(t, body, "0x102")
}

// On-error split by addresses for single-block range; ensure merged output contains both halves
func TestHttp_EvmGetLogs_SplitOnError_ByAddresses_MergedResponse(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	gock.EnableNetworking()
	gock.NetworkingFilter(func(req *http.Request) bool {
		return strings.Split(req.URL.Host, ":")[0] == "localhost"
	})
	util.SetupMocksForEvmStatePoller()
	defer util.AssertNoPendingMocks(t, 0)

	// 1) Initial upstream call returns large-range style JSON-RPC error to trigger split-on-error
	gock.New("http://rpc1.localhost").
		Post("/").
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "eth_getLogs") }).
		Times(1).
		Reply(200).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      1,
			"error": map[string]interface{}{
				"code":    int(common.JsonRpcErrorEvmLargeRange),
				"message": "Request exceeds the limit",
			},
		})

	// 2) Sub-requests after split by addresses [0xA],[0xB]
	gock.New("http://rpc1.localhost").
		Post("/").
		Filter(func(r *http.Request) bool {
			b := util.SafeReadBody(r)
			return strings.Contains(b, "eth_getLogs") && strings.Contains(b, "\"fromBlock\":\"0x1\"") && strings.Contains(b, "\"toBlock\":\"0x1\"") && strings.Contains(b, "\"address\":[\"0x000000000000000000000000000000000000000a\"]")
		}).
		Times(1).
		Reply(200).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      2,
			"result": []map[string]interface{}{
				{"blockNumber": "0x1", "logIndex": "0x1", "address": "0x000000000000000000000000000000000000000a"},
			},
		})

	gock.New("http://rpc1.localhost").
		Post("/").
		Filter(func(r *http.Request) bool {
			b := util.SafeReadBody(r)
			return strings.Contains(b, "eth_getLogs") && strings.Contains(b, "\"fromBlock\":\"0x1\"") && strings.Contains(b, "\"toBlock\":\"0x1\"") && strings.Contains(b, "\"address\":[\"0x000000000000000000000000000000000000000b\"]")
		}).
		Times(1).
		Reply(200).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      3,
			"result": []map[string]interface{}{
				{"blockNumber": "0x1", "logIndex": "0x2", "address": "0x000000000000000000000000000000000000000b"},
			},
		})

	// --- Real server setup ---
	logger := log.Logger
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := &common.Config{
		Server: &common.ServerConfig{ListenV4: util.BoolPtr(true)},
		Projects: []*common.ProjectConfig{
			{
				Id:        "test_project",
				Networks:  []*common.NetworkConfig{{Architecture: common.ArchitectureEvm, Evm: &common.EvmNetworkConfig{ChainId: 123, GetLogsSplitOnError: util.BoolPtr(true)}}},
				Upstreams: []*common.UpstreamConfig{{Type: common.UpstreamTypeEvm, Endpoint: "http://rpc1.localhost", Evm: &common.EvmUpstreamConfig{ChainId: 123}}},
			},
		},
		RateLimiters: &common.RateLimiterConfig{},
	}

	ssr, err := data.NewSharedStateRegistry(ctx, &logger, &common.SharedStateConfig{Connector: &common.ConnectorConfig{Driver: "memory", Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"}}})
	require.NoError(t, err)
	erpcInstance, err := NewERPC(ctx, &logger, ssr, nil, nil, cfg)
	stopERPCAtEnd(t, erpcInstance, ctx)
	require.NoError(t, err)
	erpcInstance.Bootstrap(ctx)
	require.NoError(t, err)
	httpServer, err := NewHttpServer(ctx, &logger, cfg.Server, cfg.HealthCheck, cfg.Admin, erpcInstance)
	require.NoError(t, err)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	go func() { _ = httpServer.serverV4.Serve(listener) }()
	defer httpServer.serverV4.Shutdown(ctx)
	time.Sleep(100 * time.Millisecond)
	baseURL := fmt.Sprintf("http://localhost:%d", port)

	payload := `{"jsonrpc":"2.0","method":"eth_getLogs","params":[{"fromBlock":"0x1","toBlock":"0x1","address":["0x000000000000000000000000000000000000000a","0x000000000000000000000000000000000000000b"]}],"id":1}`
	req, err := http.NewRequest("POST", baseURL+"/test_project/evm/123", strings.NewReader(payload))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	require.Equal(t, 200, resp.StatusCode, string(b))
	var out map[string]interface{}
	require.NoError(t, json.Unmarshal(b, &out))
	arr, _ := out["result"].([]interface{})
	require.Equal(t, 2, len(arr))
}

// On-error split by topics[0] OR-list for single-block range
func TestHttp_EvmGetLogs_SplitOnError_ByTopic0ORList_MergedResponse(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	gock.EnableNetworking()
	gock.NetworkingFilter(func(req *http.Request) bool { return strings.Split(req.URL.Host, ":")[0] == "localhost" })
	util.SetupMocksForEvmStatePoller()
	defer util.AssertNoPendingMocks(t, 0)

	// Initial error to trigger split-on-error
	gock.New("http://rpc1.localhost").
		Post("/").
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "eth_getLogs") }).
		Times(1).
		Reply(200).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      1,
			"error": map[string]interface{}{
				"code":    int(common.JsonRpcErrorEvmLargeRange),
				"message": "too large",
			},
		})

	// Subrequest for topic0 = 0xT1
	gock.New("http://rpc1.localhost").
		Post("/").
		Filter(func(r *http.Request) bool {
			b := util.SafeReadBody(r)
			return strings.Contains(b, "eth_getLogs") && strings.Contains(b, "\"topics\":[[\"0x0000000000000000000000000000000000000000000000000000000000000001\"]]")
		}).
		Times(1).
		Reply(200).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      2,
			"result":  []map[string]interface{}{{"blockNumber": "0x2", "logIndex": "0x1", "topics": []string{"0x0000000000000000000000000000000000000000000000000000000000000001"}}},
		})

	// Subrequest for topic0 = 0xT2
	gock.New("http://rpc1.localhost").
		Post("/").
		Filter(func(r *http.Request) bool {
			b := util.SafeReadBody(r)
			return strings.Contains(b, "eth_getLogs") && strings.Contains(b, "\"topics\":[[\"0x0000000000000000000000000000000000000000000000000000000000000002\"]]")
		}).
		Times(1).
		Reply(200).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      3,
			"result":  []map[string]interface{}{{"blockNumber": "0x2", "logIndex": "0x2", "topics": []string{"0x0000000000000000000000000000000000000000000000000000000000000002"}}},
		})

	// Server
	logger := log.Logger
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := &common.Config{
		Server: &common.ServerConfig{ListenV4: util.BoolPtr(true)},
		Projects: []*common.ProjectConfig{{
			Id:        "test_project",
			Networks:  []*common.NetworkConfig{{Architecture: common.ArchitectureEvm, Evm: &common.EvmNetworkConfig{ChainId: 123, GetLogsSplitOnError: util.BoolPtr(true)}}},
			Upstreams: []*common.UpstreamConfig{{Type: common.UpstreamTypeEvm, Endpoint: "http://rpc1.localhost", Evm: &common.EvmUpstreamConfig{ChainId: 123}}},
		}},
	}
	ssr, err := data.NewSharedStateRegistry(ctx, &logger, &common.SharedStateConfig{Connector: &common.ConnectorConfig{Driver: "memory", Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"}}})
	require.NoError(t, err)
	erpcInstance, err := NewERPC(ctx, &logger, ssr, nil, nil, cfg)
	stopERPCAtEnd(t, erpcInstance, ctx)
	require.NoError(t, err)
	erpcInstance.Bootstrap(ctx)
	require.NoError(t, err)
	httpServer, err := NewHttpServer(ctx, &logger, cfg.Server, cfg.HealthCheck, cfg.Admin, erpcInstance)
	require.NoError(t, err)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	go func() { _ = httpServer.serverV4.Serve(listener) }()
	defer httpServer.serverV4.Shutdown(ctx)
	time.Sleep(100 * time.Millisecond)

	payload := `{"jsonrpc":"2.0","method":"eth_getLogs","params":[{"fromBlock":"0x2","toBlock":"0x2","topics":[["0x0000000000000000000000000000000000000000000000000000000000000001","0x0000000000000000000000000000000000000000000000000000000000000002"]]}],"id":1}`
	req, err := http.NewRequest("POST", fmt.Sprintf("http://localhost:%d/test_project/evm/123", port), strings.NewReader(payload))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	require.Equal(t, 200, resp.StatusCode, string(b))
	var out map[string]interface{}
	require.NoError(t, json.Unmarshal(b, &out))
	arr, _ := out["result"].([]interface{})
	require.Equal(t, 2, len(arr))
}

// On-error split where one sub-request returns an empty array and the other returns logs.
// Merged response should include only non-empty results.
func TestHttp_EvmGetLogs_SplitOnError_EmptyAndNonEmptyMergedSkipsEmpty(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	gock.EnableNetworking()
	gock.NetworkingFilter(func(req *http.Request) bool { return strings.Split(req.URL.Host, ":")[0] == "localhost" })
	util.SetupMocksForEvmStatePoller()
	defer util.AssertNoPendingMocks(t, 0)

	// Initial large-range error
	gock.New("http://rpc1.localhost").
		Post("/").
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "eth_getLogs") }).
		Times(1).
		Reply(200).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      1,
			"error":   map[string]interface{}{"code": int(common.JsonRpcErrorEvmLargeRange), "message": "too large"},
		})

	// Subrequest 1: empty []
	gock.New("http://rpc1.localhost").
		Post("/").
		Filter(func(r *http.Request) bool {
			b := util.SafeReadBody(r)
			return strings.Contains(b, "eth_getLogs") && strings.Contains(b, "\"fromBlock\":\"0x10\"") && strings.Contains(b, "\"toBlock\":\"0x10\"")
		}).
		Times(1).
		Reply(200).
		JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 2, "result": []interface{}{}})

	// Subrequest 2: non-empty
	gock.New("http://rpc1.localhost").
		Post("/").
		Filter(func(r *http.Request) bool {
			b := util.SafeReadBody(r)
			return strings.Contains(b, "eth_getLogs") && strings.Contains(b, "\"fromBlock\":\"0x11\"") && strings.Contains(b, "\"toBlock\":\"0x11\"")
		}).
		Times(1).
		Reply(200).
		JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 3, "result": []map[string]interface{}{{"blockNumber": "0x11", "logIndex": "0x1"}}})

	// Server
	logger := log.Logger
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := &common.Config{
		Server: &common.ServerConfig{ListenV4: util.BoolPtr(true)},
		Projects: []*common.ProjectConfig{{
			Id:        "test_project",
			Networks:  []*common.NetworkConfig{{Architecture: common.ArchitectureEvm, Evm: &common.EvmNetworkConfig{ChainId: 123, GetLogsSplitOnError: util.BoolPtr(true)}}},
			Upstreams: []*common.UpstreamConfig{{Type: common.UpstreamTypeEvm, Endpoint: "http://rpc1.localhost", Evm: &common.EvmUpstreamConfig{ChainId: 123}}},
		}},
	}
	ssr, err := data.NewSharedStateRegistry(ctx, &logger, &common.SharedStateConfig{Connector: &common.ConnectorConfig{Driver: "memory", Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"}}})
	require.NoError(t, err)
	erpcInstance, err := NewERPC(ctx, &logger, ssr, nil, nil, cfg)
	stopERPCAtEnd(t, erpcInstance, ctx)
	require.NoError(t, err)
	erpcInstance.Bootstrap(ctx)
	require.NoError(t, err)
	httpServer, err := NewHttpServer(ctx, &logger, cfg.Server, cfg.HealthCheck, cfg.Admin, erpcInstance)
	require.NoError(t, err)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	go func() { _ = httpServer.serverV4.Serve(listener) }()
	defer httpServer.serverV4.Shutdown(ctx)
	time.Sleep(100 * time.Millisecond)

	payload := `{"jsonrpc":"2.0","method":"eth_getLogs","params":[{"fromBlock":"0x10","toBlock":"0x11"}],"id":1}`
	req, err := http.NewRequest("POST", fmt.Sprintf("http://localhost:%d/test_project/evm/123", port), strings.NewReader(payload))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	require.Equal(t, 200, resp.StatusCode, string(b))
	var out map[string]interface{}
	require.NoError(t, json.Unmarshal(b, &out))
	arr, _ := out["result"].([]interface{})
	require.Equal(t, 1, len(arr))
}

// Reproduces concurrent identical requests over HTTP to exercise multiplexer and response lifecycle.
// Ensures no client ever receives a parse error like "no body available to parse JsonRpcResponse".
func TestHttp_ConcurrentIdenticalRequests_NoEmptyBodyParse(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	gock.EnableNetworking()
	gock.NetworkingFilter(func(req *http.Request) bool { return strings.Split(req.URL.Host, ":")[0] == "localhost" })
	util.SetupMocksForEvmStatePoller()
	// 1 user mock kept Persist(), so expect 1 pending besides poller mocks
	defer util.AssertNoPendingMocks(t, 1)

	// Upstream mock for eth_getBalance (persist to allow many rounds)
	gock.New("http://rpc1.localhost").
		Post("/").
		Persist().
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "eth_getBalance") }).
		Reply(200).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      0,
			"result":  "0xabcdef",
		})

	// --- Server setup ---
	logger := log.Logger
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := &common.Config{
		Server: &common.ServerConfig{ListenV4: util.BoolPtr(true)},
		Projects: []*common.ProjectConfig{{
			Id:        "test_project",
			Networks:  []*common.NetworkConfig{{Architecture: common.ArchitectureEvm, Evm: &common.EvmNetworkConfig{ChainId: 123}}},
			Upstreams: []*common.UpstreamConfig{{Type: common.UpstreamTypeEvm, Endpoint: "http://rpc1.localhost", Evm: &common.EvmUpstreamConfig{ChainId: 123}}},
		}},
		RateLimiters: &common.RateLimiterConfig{},
	}

	ssr, err := data.NewSharedStateRegistry(ctx, &logger, &common.SharedStateConfig{Connector: &common.ConnectorConfig{Driver: "memory", Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"}}})
	require.NoError(t, err)
	erpcInstance, err := NewERPC(ctx, &logger, ssr, nil, nil, cfg)
	stopERPCAtEnd(t, erpcInstance, ctx)
	require.NoError(t, err)
	erpcInstance.Bootstrap(ctx)
	require.NoError(t, err)
	httpServer, err := NewHttpServer(ctx, &logger, cfg.Server, cfg.HealthCheck, cfg.Admin, erpcInstance)
	require.NoError(t, err)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	go func() { _ = httpServer.serverV4.Serve(listener) }()
	defer httpServer.serverV4.Shutdown(ctx)
	time.Sleep(100 * time.Millisecond)

	baseURL := fmt.Sprintf("http://localhost:%d", port)
	mkReq := func(id int) *http.Request {
		body := fmt.Sprintf(`{"jsonrpc":"2.0","method":"eth_getBalance","params":["0x123","latest"],"id":%d}`, id)
		req, e := http.NewRequest("POST", baseURL+"/test_project/evm/123", strings.NewReader(body))
		require.NoError(t, e)
		req.Header.Set("Content-Type", "application/json")
		return req
	}

	rounds := 50
	client := &http.Client{Timeout: 5 * time.Second}
	for i := 0; i < rounds; i++ {
		var wg sync.WaitGroup
		wg.Add(2)

		// First request
		go func(iter int) {
			defer wg.Done()
			resp, e := client.Do(mkReq(100000 + iter*2))
			require.NoError(t, e)
			defer resp.Body.Close()
			b, _ := io.ReadAll(resp.Body)
			require.Equal(t, 200, resp.StatusCode, string(b))
			// must not contain parse error
			require.NotContains(t, string(b), "no body available to parse JsonRpcResponse")
		}(i)

		// Second, identical request (different id → multiplex eligible)
		go func(iter int) {
			defer wg.Done()
			resp, e := client.Do(mkReq(100001 + iter*2))
			require.NoError(t, e)
			defer resp.Body.Close()
			b, _ := io.ReadAll(resp.Body)
			require.Equal(t, 200, resp.StatusCode, string(b))
			require.NotContains(t, string(b), "no body available to parse JsonRpcResponse")
		}(i)

		wg.Wait()
	}
}

func TestHttp_EvmGetLogs_MaxRangeByBudget(t *testing.T) {
	runServer := func(t *testing.T, cfg *common.Config) (string, func()) {
		t.Helper()
		logger := log.Logger
		ctx, cancel := context.WithCancel(context.Background())

		ssr, err := data.NewSharedStateRegistry(ctx, &logger, &common.SharedStateConfig{
			Connector: &common.ConnectorConfig{
				Driver: "memory",
				Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
			},
		})
		require.NoError(t, err)
		erpcInstance, err := NewERPC(ctx, &logger, ssr, nil, nil, cfg)
		require.NoError(t, err)
		stopERPCAtEnd(t, erpcInstance, ctx)
		erpcInstance.Bootstrap(ctx)

		httpServer, err := NewHttpServer(ctx, &logger, cfg.Server, cfg.HealthCheck, cfg.Admin, erpcInstance)
		require.NoError(t, err)

		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		port := listener.Addr().(*net.TCPAddr).Port
		go func() { _ = httpServer.serverV4.Serve(listener) }()
		time.Sleep(100 * time.Millisecond)

		return fmt.Sprintf("http://localhost:%d", port), func() {
			_ = httpServer.serverV4.Shutdown(ctx)
			cancel()
		}
	}

	sendLogs := func(t *testing.T, url string, headers map[string]string, fromHex, toHex string) (int, string) {
		t.Helper()
		body := fmt.Sprintf(`{"jsonrpc":"2.0","method":"eth_getLogs","params":[{"fromBlock":"%s","toBlock":"%s"}],"id":1}`, fromHex, toHex)
		req, err := http.NewRequest("POST", url, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, string(b)
	}

	t.Run("trusted budget header enforces per-network cap without auth", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		gock.EnableNetworking()
		gock.NetworkingFilter(func(req *http.Request) bool {
			return strings.Split(req.URL.Host, ":")[0] == "localhost"
		})
		util.SetupMocksForEvmStatePoller()

		gock.New("http://rpc1.localhost").
			Post("/").
			Persist().
			Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "eth_getLogs") }).
			Reply(200).
			JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": []interface{}{}})

		cfg := &common.Config{
			Server: &common.ServerConfig{ListenV4: util.BoolPtr(true)},
			RateLimiters: &common.RateLimiterConfig{
				Store: &common.RateLimitStoreConfig{Driver: "memory"},
				Budgets: []*common.RateLimitBudgetConfig{
					{
						Id: "public-tier",
						GetLogsMaxAllowedRangeByNetwork: map[string]int64{
							"evm:123": 2000,
						},
					},
				},
			},
			Projects: []*common.ProjectConfig{{
				Id:                "test_project",
				TrustUserIdHeader: true,
				Networks: []*common.NetworkConfig{{
					Architecture: common.ArchitectureEvm,
					Evm: &common.EvmNetworkConfig{
						ChainId:                123,
						GetLogsMaxAllowedRange: 20000,
					},
				}},
				Upstreams: []*common.UpstreamConfig{{
					Type:     common.UpstreamTypeEvm,
					Endpoint: "http://rpc1.localhost",
					Evm:      &common.EvmUpstreamConfig{ChainId: 123},
				}},
			}},
		}
		require.NoError(t, cfg.SetDefaults(nil))
		require.NoError(t, cfg.Validate())

		baseURL, cleanup := runServer(t, cfg)
		defer cleanup()

		// 1) public-tier over 2000 blocks (5000 blocks: 0x1..0x1388) -> rejected before upstream
		status, body := sendLogs(t, baseURL+"/test_project/evm/123", map[string]string{
			common.HeaderUserId:          "public_caller",
			common.HeaderRateLimitBudget: "public-tier",
		}, "0x1", "0x1388")
		require.Equal(t, http.StatusOK, status, body)
		require.Contains(t, body, "ErrGetLogsExceededMaxAllowedRange")
		require.Contains(t, body, `"maxAllowedRange":2000`)

		// 2) public-tier within 2000 blocks (1000 blocks: 0x1..0x3e8) -> allowed
		status, body = sendLogs(t, baseURL+"/test_project/evm/123", map[string]string{
			common.HeaderUserId:          "public_caller",
			common.HeaderRateLimitBudget: "public-tier",
		}, "0x1", "0x3e8")
		require.Equal(t, http.StatusOK, status, body)
		require.Contains(t, body, `"result":[]`)

		// 3) External paying budget not listed in eRPC -> falls back cleanly to 20k network default
		status, body = sendLogs(t, baseURL+"/test_project/evm/123", map[string]string{
			common.HeaderUserId:          "paid_caller",
			common.HeaderRateLimitBudget: "paid-tier-external",
		}, "0x1", "0x2710") // 10000 blocks
		require.Equal(t, http.StatusOK, status, body)
		require.Contains(t, body, `"result":[]`)
	})

	t.Run("auth strategy budget enforces per-network cap and ignores spoofed header", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		gock.EnableNetworking()
		gock.NetworkingFilter(func(req *http.Request) bool {
			return strings.Split(req.URL.Host, ":")[0] == "localhost"
		})
		util.SetupMocksForEvmStatePoller()

		gock.New("http://rpc1.localhost").
			Post("/").
			Persist().
			Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "eth_getLogs") }).
			Reply(200).
			JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": []interface{}{}})

		cfg := &common.Config{
			Server: &common.ServerConfig{ListenV4: util.BoolPtr(true)},
			RateLimiters: &common.RateLimiterConfig{
				Store: &common.RateLimitStoreConfig{Driver: "memory"},
				Budgets: []*common.RateLimitBudgetConfig{
					{
						Id: "restricted-auth-budget",
						Rules: []*common.RateLimitRuleConfig{{
							Method:   "*",
							MaxCount: 1000,
							Period:   common.RateLimitPeriodMinute,
						}},
						GetLogsMaxAllowedRangeByNetwork: map[string]int64{
							"evm:123": 1000,
						},
					},
					{
						Id: "vip-auth-budget",
						Rules: []*common.RateLimitRuleConfig{{
							Method:   "*",
							MaxCount: 1000,
							Period:   common.RateLimitPeriodMinute,
						}},
						GetLogsMaxAllowedRange: 30000,
					},
				},
			},
			Projects: []*common.ProjectConfig{{
				Id:                "test_project",
				TrustUserIdHeader: true,
				Auth: &common.AuthConfig{
					Strategies: []*common.AuthStrategyConfig{
						{
							Type: common.AuthTypeSecret,
							Secret: &common.SecretStrategyConfig{
								Id:              "public-secret",
								Value:           "tok-public",
								RateLimitBudget: "restricted-auth-budget",
							},
						},
						{
							Type: common.AuthTypeSecret,
							Secret: &common.SecretStrategyConfig{
								Id:              "vip-secret",
								Value:           "tok-vip",
								RateLimitBudget: "vip-auth-budget",
							},
						},
					},
				},
				Networks: []*common.NetworkConfig{{
					Architecture: common.ArchitectureEvm,
					Evm: &common.EvmNetworkConfig{
						ChainId:                123,
						GetLogsMaxAllowedRange: 20000,
					},
				}},
				Upstreams: []*common.UpstreamConfig{{
					Type:     common.UpstreamTypeEvm,
					Endpoint: "http://rpc1.localhost",
					Evm:      &common.EvmUpstreamConfig{ChainId: 123},
				}},
			}},
		}
		require.NoError(t, cfg.SetDefaults(nil))
		require.NoError(t, cfg.Validate())

		baseURL, cleanup := runServer(t, cfg)
		defer cleanup()

		// Spoofed X-ERPC-Rate-Limit-Budget: vip-auth-budget cannot override authenticated user's budget
		status, body := sendLogs(t, baseURL+"/test_project/evm/123", map[string]string{
			"X-ERPC-Secret-Token":        "tok-public",
			common.HeaderRateLimitBudget: "vip-auth-budget",
		}, "0x1", "0x7d0") // 2000 blocks > 1000
		require.Equal(t, http.StatusOK, status, body)
		require.Contains(t, body, "ErrGetLogsExceededMaxAllowedRange")
		require.Contains(t, body, `"maxAllowedRange":1000`)

		// Authenticated VIP user gets 30000 cap (25000 blocks: 0x1..0x61a8 succeeds)
		status, body = sendLogs(t, baseURL+"/test_project/evm/123", map[string]string{
			"X-ERPC-Secret-Token": "tok-vip",
		}, "0x1", "0x61a8")
		require.Equal(t, http.StatusOK, status, body)
		require.Contains(t, body, `"result":[]`)
	})
}
