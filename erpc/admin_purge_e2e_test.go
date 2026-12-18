package erpc

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/util"
	"github.com/h2non/gock"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/require"
)

func init() {
	util.ConfigureTestLogger()
}

func TestAdminPurgeCache_DryRunAndSuffixIsolation(t *testing.T) {
	util.ResetGock()
	defer util.ResetGock()
	util.SetupMocksForEvmStatePoller()

	mr := miniredis.RunT(t)
	const adminSecret = "purge-secret"

	cfg := &common.Config{
		Server: &common.ServerConfig{ListenV4: util.BoolPtr(true)},
		Admin: &common.AdminConfig{Auth: &common.AuthConfig{Strategies: []*common.AuthStrategyConfig{
			{Type: common.AuthTypeSecret, Secret: &common.SecretStrategyConfig{Value: adminSecret}},
		}}},
		Database: &common.DatabaseConfig{
			EvmJsonRpcCache: &common.CacheConfig{
				Connectors: []*common.ConnectorConfig{{
					Id: "redis-cache", Driver: common.DriverRedis,
					Redis: &common.RedisConnectorConfig{
						Addr: mr.Addr(), ConnPoolSize: 5,
						InitTimeout: common.Duration(2 * time.Second),
						GetTimeout:  common.Duration(2 * time.Second),
						SetTimeout:  common.Duration(2 * time.Second),
					},
				}},
				Policies: []*common.CachePolicyConfig{{
					Network: "*", Method: "*", Finality: common.DataFinalityStateFinalized,
					Connector: "redis-cache", TTL: common.FixedDuration(5 * time.Minute),
				}},
			},
		},
		Projects: []*common.ProjectConfig{{
			Id: "test_project",
			Networks: []*common.NetworkConfig{
				{Architecture: common.ArchitectureEvm, Evm: &common.EvmNetworkConfig{ChainId: 123}},
			},
			Upstreams: []*common.UpstreamConfig{
				{Id: "rpc1", Type: common.UpstreamTypeEvm, Endpoint: "http://rpc1.localhost", Evm: &common.EvmUpstreamConfig{ChainId: 123}},
			},
		}},
		RateLimiters: &common.RateLimiterConfig{},
	}

	_, _, baseURL, shutdown, _ := createServerTestFixtures(cfg, t)
	defer shutdown()

	// Seed Redis directly so purge does not depend on request caching paths.
	logger := log.Logger
	seedCtx := context.Background()
	rcfg := cfg.Database.EvmJsonRpcCache.Connectors[0].Redis
	conn, err := data.NewRedisConnector(seedCtx, &logger, "seed", rcfg)
	require.NoError(t, err)

	rk := "eth_blockNumber:abcdef0123456789"
	require.Eventually(t, func() bool {
		return conn.Set(data.WithReverseIndex(seedCtx, "evm:123", ""), "evm:123:100", rk, []byte("main"), nil) == nil
	}, 5*time.Second, 50*time.Millisecond)
	require.NoError(t, conn.Set(data.WithReverseIndex(seedCtx, "evm:123", "systx"), "evm:123:systx:100", rk, []byte("systx"), nil))

	post := func(method, params string) map[string]any {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, baseURL+"/admin", strings.NewReader(
			fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":[%s]}`, method, params)))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-erpc-secret-token", adminSecret)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		var out map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		return out
	}

	t.Run("star without WIPE rejected", func(t *testing.T) {
		out := post("erpc_purgeCache", `{"projectId":"test_project","networkId":"*"}`)
		require.Contains(t, out, "error")
		msg, _ := json.Marshal(out["error"])
		require.Contains(t, string(msg), "WIPE")
		require.True(t, mr.Exists("evm:123:100:"+rk), "rejected wipe must not delete")
	})

	t.Run("dryRun counts and deletes nothing", func(t *testing.T) {
		out := post("erpc_purgeCache", `{"projectId":"test_project","networkId":"evm:123","dryRun":true}`)
		require.NotContains(t, out, "error", "%v", out)
		res := out["result"].(map[string]any)
		require.Equal(t, true, res["dryRun"])
		require.Equal(t, float64(0), res["totalDeleted"])
		conns := res["connectors"].([]any)
		require.NotEmpty(t, conns)
		matched := conns[0].(map[string]any)["matched"].(float64)
		require.GreaterOrEqual(t, matched, float64(2))
		require.True(t, mr.Exists("evm:123:100:"+rk))
		require.True(t, mr.Exists("evm:123:systx:100:"+rk))
	})

	t.Run("unsuffixed purge keeps systx sibling", func(t *testing.T) {
		out := post("erpc_purgeCache", `{"projectId":"test_project","networkId":"evm:123"}`)
		require.NotContains(t, out, "error", "%v", out)
		res := out["result"].(map[string]any)
		require.GreaterOrEqual(t, res["totalDeleted"].(float64), float64(2))
		require.False(t, mr.Exists("evm:123:100:"+rk))
		require.True(t, mr.Exists("evm:123:systx:100:"+rk), "suffixed sibling must survive unsuffixed purge")
		scope := res["scope"].(map[string]any)
		require.Equal(t, "evm:123", scope["networkId"])
	})
}

func TestAdminPurgeCache_Validation(t *testing.T) {
	f := newAdminApiFixture(t, adminSecretConfig())
	cases := []struct {
		name, params, msg string
	}{
		{"missing params", `[]`, "params is required"},
		{"missing networkId", `[{"projectId":"test_project"}]`, "projectId and networkId are required"},
		{"star without confirm", `[{"projectId":"test_project","networkId":"*"}]`, "WIPE"},
		{"method glob rejected", `[{"projectId":"test_project","networkId":"evm:123","method":"*"}]`, "glob metacharacters"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, out := f.call(t, adminApiSecret, "erpc_purgeCache", tc.params)
			require.Equal(t, http.StatusBadRequest, status)
			msg, _ := json.Marshal(out["error"])
			require.Contains(t, string(msg), tc.msg)
		})
	}
}

func TestAdminPurgeCache_MemoryConnectorAdminGatingAndRviGating(t *testing.T) {
	util.ResetGock()
	defer util.ResetGock()
	util.SetupMocksForEvmStatePoller()

	const adminSecret = "mem-purge-secret"
	txHash := "0x123456789abcdef123456789abcdef123456789abcdef123456789abcdef1234"

	// Verify SetDefaults gates RetainKeysForPurge by admin erpc_purgeCache access.
	t.Run("admin disabled or denying purge leaves RetainKeysForPurge false", func(t *testing.T) {
		noAdmin := &common.Config{
			Database: &common.DatabaseConfig{
				EvmJsonRpcCache: &common.CacheConfig{
					Connectors: []*common.ConnectorConfig{{Id: "mem", Driver: common.DriverMemory, Memory: &common.MemoryConnectorConfig{MaxItems: 1000, MaxTotalSize: "10MB"}}},
				},
			},
		}
		require.NoError(t, noAdmin.SetDefaults(nil))
		require.False(t, noAdmin.Database.EvmJsonRpcCache.Connectors[0].Memory.RetainKeysForPurge)

		deniedAdmin := &common.Config{
			Admin: &common.AdminConfig{
				Auth:        &common.AuthConfig{Strategies: []*common.AuthStrategyConfig{{Type: common.AuthTypeSecret, Secret: &common.SecretStrategyConfig{Value: adminSecret}}}},
				DenyMethods: []string{"erpc_purgeCache"},
			},
			Database: &common.DatabaseConfig{
				EvmJsonRpcCache: &common.CacheConfig{
					Connectors: []*common.ConnectorConfig{{Id: "mem", Driver: common.DriverMemory, Memory: &common.MemoryConnectorConfig{MaxItems: 1000, MaxTotalSize: "10MB"}}},
				},
			},
		}
		require.NoError(t, deniedAdmin.SetDefaults(nil))
		require.False(t, deniedAdmin.Database.EvmJsonRpcCache.Connectors[0].Memory.RetainKeysForPurge)
	})

	// End-to-end HTTP test with admin enabled + MemoryConnector:
	// - concrete-block eth_call writes only its main entry (no dead rvi# entry)
	// - wildcard eth_getTransactionByHash writes main + rvi# and hits via reverse index
	// - erpc_purgeCache scans live entries via Ristretto IterValues and purges them
	gock.New("http://rpc1.localhost").
		Post("").
		Filter(func(r *http.Request) bool {
			return strings.Contains(util.SafeReadBody(r), "eth_call")
		}).
		Times(2).
		Reply(200).
		JSON(map[string]any{"jsonrpc": "2.0", "id": 1, "result": "0x000000000000000000000000000000000000000000000000000000000000002a"})

	gock.New("http://rpc1.localhost").
		Post("").
		Filter(func(r *http.Request) bool {
			return strings.Contains(util.SafeReadBody(r), "eth_getTransactionByHash")
		}).
		Times(2).
		Reply(200).
		JSON(map[string]any{
			"jsonrpc": "2.0",
			"id":      2,
			"result": map[string]any{
				"hash":        txHash,
				"blockNumber": "0x5",
				"from":        "0xabcdef1234567890abcdef1234567890abcdef12",
				"to":          "0x1234567890abcdef1234567890abcdef12345678",
				"value":       "0x1",
				"input":       "0x",
			},
		})

	cfg := &common.Config{
		Server: &common.ServerConfig{ListenV4: util.BoolPtr(true)},
		Admin: &common.AdminConfig{Auth: &common.AuthConfig{Strategies: []*common.AuthStrategyConfig{
			{Type: common.AuthTypeSecret, Secret: &common.SecretStrategyConfig{Value: adminSecret}},
		}}},
		Database: &common.DatabaseConfig{
			EvmJsonRpcCache: &common.CacheConfig{
				Connectors: []*common.ConnectorConfig{{
					Id: "mem-cache", Driver: common.DriverMemory,
					Memory: &common.MemoryConnectorConfig{MaxItems: 1000, MaxTotalSize: "10MB"},
				}},
				Policies: []*common.CachePolicyConfig{{
					Network: "*", Method: "*", Finality: common.DataFinalityStateFinalized,
					Connector: "mem-cache", TTL: common.FixedDuration(5 * time.Minute),
				}},
			},
		},
		Projects: []*common.ProjectConfig{{
			Id: "test_project",
			Networks: []*common.NetworkConfig{
				{Architecture: common.ArchitectureEvm, Evm: &common.EvmNetworkConfig{ChainId: 123}},
			},
			Upstreams: []*common.UpstreamConfig{
				{Id: "rpc1", Type: common.UpstreamTypeEvm, Endpoint: "http://rpc1.localhost", Evm: &common.EvmUpstreamConfig{ChainId: 123}},
			},
		}},
		RateLimiters: &common.RateLimiterConfig{},
	}

	sendRpc, _, baseURL, shutdown, _ := createServerTestFixtures(cfg, t)
	defer shutdown()
	require.True(t, cfg.Database.EvmJsonRpcCache.Connectors[0].Memory.RetainKeysForPurge)

	ethCallBody := `{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001","data":"0x1234"},"0x5"]}`
	txBody := fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"eth_getTransactionByHash","params":[%q]}`, txHash)

	// Concrete-block eth_call writes main entry only (no dead rvi# companion).
	status, _, resp1 := sendRpc(ethCallBody, nil, nil)
	require.Equal(t, http.StatusOK, status, resp1)
	require.Contains(t, resp1, "0x000000000000000000000000000000000000000000000000000000000000002a")

	status, _, resp2 := sendRpc(txBody, nil, nil)
	require.Equal(t, http.StatusOK, status, resp2)
	require.Contains(t, resp2, txHash)

	// Allow Ristretto async admission to commit before verifying cache hits and purge counts.
	postAdmin := func(params string) map[string]any {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, baseURL+"/admin", strings.NewReader(
			fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"erpc_purgeCache","params":[%s]}`, params)))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-erpc-secret-token", adminSecret)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		var out map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		return out
	}

	// Concrete-block eth_call must produce exactly 1 entry (main only, no dead rvi# companion).
	require.Eventually(t, func() bool {
		out := postAdmin(`{"projectId":"test_project","networkId":"evm:123","method":"eth_call","dryRun":true}`)
		res, ok := out["result"].(map[string]any)
		if !ok {
			return false
		}
		conns := res["connectors"].([]any)
		return len(conns) == 1 && conns[0].(map[string]any)["matched"].(float64) == 1
	}, 3*time.Second, 25*time.Millisecond, "eth_call should store main key only without dead rvi# entry")

	// Repeat calls must hit the memory cache without consuming the second gock reply.
	require.Eventually(t, func() bool {
		out := postAdmin(`{"projectId":"test_project","networkId":"evm:123","method":"eth_getTransactionByHash","dryRun":true}`)
		res, ok := out["result"].(map[string]any)
		if !ok {
			return false
		}
		conns := res["connectors"].([]any)
		return len(conns) == 1 && conns[0].(map[string]any)["matched"].(float64) >= 1
	}, 3*time.Second, 25*time.Millisecond, "eth_getTransactionByHash should be cached in memory connector")

	status, hdrs1, _ := sendRpc(ethCallBody, nil, nil)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "HIT", hdrs1["X-Erpc-Cache"])
	status, hdrs2, _ := sendRpc(txBody, nil, nil)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "HIT", hdrs2["X-Erpc-Cache"])

	// Purge evm:123 on the memory connector; both cached methods must be deleted.
	purged := postAdmin(`{"projectId":"test_project","networkId":"evm:123"}`)
	require.NotContains(t, purged, "error", "%v", purged)
	require.GreaterOrEqual(t, purged["result"].(map[string]any)["totalDeleted"].(float64), float64(2))

	// After purge, both calls miss cache and hit upstream (consuming the 2nd gock reply each).
	status, hdrs1After, _ := sendRpc(ethCallBody, nil, nil)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "MISS", hdrs1After["X-Erpc-Cache"])
	status, hdrs2After, _ := sendRpc(txBody, nil, nil)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "MISS", hdrs2After["X-Erpc-Cache"])
}
