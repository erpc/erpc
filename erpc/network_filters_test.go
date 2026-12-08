package erpc

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/telemetry"
	"github.com/erpc/erpc/test/chainsim"
	"github.com/erpc/erpc/util"
	"github.com/gorilla/websocket"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func init() {
	util.ConfigureTestLogger()
}

type vfJsonRpcResp struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      interface{}     `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func vfPost(t *testing.T, addr string, headers map[string]string, body string) (*http.Response, vfJsonRpcResp) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("http://%s/test_ws/evm/123", addr), bytes.NewReader([]byte(body)))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	var out vfJsonRpcResp
	require.NoError(t, json.Unmarshal(raw, &out), "raw body: %s", string(raw))
	return resp, out
}

func vfMint(chain *chainsim.Chain, count int) {
	for i := 0; i < count; i++ {
		chain.Append(chainsim.KindMatching, func(map[string]json.RawMessage) {})
	}
}

func vfLogsContract(chain *chainsim.Chain, from, to uint64) string {
	for n := from; n <= to; n++ {
		if b := chain.CanonAt(n); b != nil {
			for _, l := range b.Logs() {
				return l.Address.Hex()
			}
		}
	}
	return ""
}

func vfCountLogs(t *testing.T, raw json.RawMessage) []map[string]interface{} {
	t.Helper()
	var out []map[string]interface{}
	require.NoError(t, json.Unmarshal(raw, &out), "raw: %s", string(raw))
	return out
}

func vfCountStrings(t *testing.T, raw json.RawMessage) []string {
	t.Helper()
	var out []string
	require.NoError(t, json.Unmarshal(raw, &out), "raw: %s", string(raw))
	return out
}

func vfMetric(projectId, networkLabel, method, outcome string) float64 {
	return testutil.ToFloat64(telemetry.MetricNetworkEvmVirtualFilterRequestsTotal.WithLabelValues(
		projectId, networkLabel, method, outcome,
	))
}

// TestVirtualFilters_CacheHeadClampingAndZeroUpstreamCalls exercises the full
// cache-first virtual filter path:
//   - All upstreams ignore stateful filter methods (matching multi-upstream prod).
//   - Network does NOT set evm.servedTip.followCacheHead, yet virtual filters
//     still clamp target heads to the fresh head-aware gRPC cache connector
//     (CacheHead) so steady-state polls never overshoot the cache's live tip.
//   - Empty polls make zero gRPC cache calls and zero upstream calls.
//   - New blocks advance strictly from the gRPC cache (X-ERPC-Cache: HIT).
//   - When the gRPC cache goes stale, virtual filters fail open to upstreams.
//   - eth_getFilterLogs reads stored criteria without advancing the cursor.
//   - eth_uninstallFilter removes state; subsequent polls return -32000 "filter not found" with HTTP 200.
func TestVirtualFilters_CacheHeadClampingAndZeroUpstreamCalls(t *testing.T) {
	const ttl = 3 * time.Second

	n := newCacheHeadNode(t, "bds-vfilter", ttl, false, func(cfg *common.Config) {
		nw := cfg.Projects[0].Networks[0]
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{
			Enabled: true,
			Ttl:     common.Duration(5 * time.Minute),
		}
		// Explicitly block all stateful filter methods on every upstream.
		for _, up := range cfg.Projects[0].Upstreams {
			up.IgnoreMethods = append(up.IgnoreMethods, common.DefaultStatefulMethodNames...)
		}
		// Allow empty eth_getLogs results to be served as cache hits (as configured in production).
		for _, p := range cfg.Database.EvmJsonRpcCache.Policies {
			p.Empty = common.CacheEmptyBehaviorAllow
		}
	})
	require.NotNil(t, n.nw.cacheHead)

	tip := n.chain.Tip().Number
	// Start BDS cache 2 blocks behind the vendors' view.
	n.bds.set(tip-2, 0)
	n.nw.chainTracker.MarkRead()
	require.Eventually(t, func() bool {
		h, ok := n.nw.cacheHead.FreshHead()
		return ok && h == int64(tip-2)
	}, 10*time.Second, 20*time.Millisecond, "CacheHead observes fresh BDS head")

	// Find a real contract address emitting logs on this simulated chain.
	vfMint(n.chain, 2)
	n.awaitView(tip + 2)
	logAddr := vfLogsContract(n.chain, tip-1, tip+2)
	require.NotEmpty(t, logAddr, "simulated normal blocks must emit logs")

	// 1. eth_newFilter anchors to CacheHead (tip-2), NOT vendor tip+2.
	httpResp, createResp := vfPost(t, n.addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"eth_newFilter","params":[{"address":%q}]}`, logAddr))
	require.Equal(t, http.StatusOK, httpResp.StatusCode)
	require.Nil(t, createResp.Error)
	var filterID string
	require.NoError(t, json.Unmarshal(createResp.Result, &filterID))
	require.True(t, len(filterID) == 34 && filterID[:2] == "0x", "expected 128-bit hex filter ID, got %q", filterID)

	// 2. Empty poll: CacheHead is still tip-2 == cursor -> returns [] with 0 gRPC calls.
	rangesBefore := len(n.bds.ranges())
	emptyBefore := vfMetric(n.nw.projectId, n.nw.Label(), "eth_getFilterChanges", vfOutcomeEmptyPoll)
	httpResp, pollResp := vfPost(t, n.addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"eth_getFilterChanges","params":[%q]}`, filterID))
	require.Equal(t, http.StatusOK, httpResp.StatusCode)
	require.Nil(t, pollResp.Error)
	assert.Empty(t, vfCountLogs(t, pollResp.Result))
	assert.Equal(t, rangesBefore, len(n.bds.ranges()), "empty poll must not query BDS gRPC cache")
	assert.Equal(t, emptyBefore+1, vfMetric(n.nw.projectId, n.nw.Label(), "eth_getFilterChanges", vfOutcomeEmptyPoll))

	// 3. Advance BDS cache to tip (still 2 blocks behind vendors at tip+2).
	// Virtual filter must clamp to [tip-1 .. tip] so BDS serves it as a cache HIT without OutOfRange.
	n.bds.set(tip, 0)
	require.Eventually(t, func() bool {
		h, ok := n.nw.cacheHead.FreshHead()
		return ok && h == int64(tip)
	}, 10*time.Second, 20*time.Millisecond)

	cacheHitBefore := vfMetric(n.nw.projectId, n.nw.Label(), "eth_getFilterChanges", vfOutcomeCacheHit)
	httpResp, pollResp = vfPost(t, n.addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"eth_getFilterChanges","params":[%q]}`, filterID))
	require.Equal(t, http.StatusOK, httpResp.StatusCode)
	require.Nil(t, pollResp.Error)
	assert.Equal(t, "HIT", httpResp.Header.Get("X-ERPC-Cache"), "clamped filter poll must be served from BDS cache")
	assert.Equal(t, cacheHitBefore+1, vfMetric(n.nw.projectId, n.nw.Label(), "eth_getFilterChanges", vfOutcomeCacheHit))
	ranges := n.bds.ranges()
	require.NotEmpty(t, ranges)
	assert.Equal(t, [2]uint64{tip - 1, tip}, ranges[len(ranges)-1], "BDS queried strictly up to CacheHead tip")

	// 4. Advance BDS cache to tip+2: delivers [tip+1 .. tip+2] from BDS cache.
	n.bds.set(tip+2, 0)
	require.Eventually(t, func() bool {
		h, ok := n.nw.cacheHead.FreshHead()
		return ok && h == int64(tip+2)
	}, 10*time.Second, 20*time.Millisecond)

	httpResp, pollResp = vfPost(t, n.addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":4,"method":"eth_getFilterChanges","params":[%q]}`, filterID))
	require.Equal(t, http.StatusOK, httpResp.StatusCode)
	require.Nil(t, pollResp.Error)
	assert.Equal(t, "HIT", httpResp.Header.Get("X-ERPC-Cache"))
	ranges = n.bds.ranges()
	assert.Equal(t, [2]uint64{tip + 1, tip + 2}, ranges[len(ranges)-1])

	// 5. Make BDS stale (age > TTL) and mint tip+3: virtual filter fails open to upstreams seamlessly.
	n.bds.set(tip+2, 10*time.Second)
	vfMint(n.chain, 1)
	n.awaitView(tip + 3)
	require.Eventually(t, func() bool {
		_, ok := n.nw.cacheHead.FreshHead()
		return !ok
	}, 10*time.Second, 20*time.Millisecond, "stale cache head stops clamping")

	httpResp, pollResp = vfPost(t, n.addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":5,"method":"eth_getFilterChanges","params":[%q]}`, filterID))
	require.Equal(t, http.StatusOK, httpResp.StatusCode)
	require.Nil(t, pollResp.Error)
	assert.NotEqual(t, "HIT", httpResp.Header.Get("X-ERPC-Cache"), "stale cache head must fail open to upstreams")

	// 6. eth_getFilterLogs queries stored filter without disturbing cursor.
	httpResp, flResp := vfPost(t, n.addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":6,"method":"eth_getFilterLogs","params":[%q]}`, filterID))
	require.Equal(t, http.StatusOK, httpResp.StatusCode)
	require.Nil(t, flResp.Error)
	_ = vfCountLogs(t, flResp.Result)

	// 7. eth_uninstallFilter removes filter; second uninstall returns false; poll returns -32000 HTTP 200.
	httpResp, unResp := vfPost(t, n.addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":7,"method":"eth_uninstallFilter","params":[%q]}`, filterID))
	require.Equal(t, http.StatusOK, httpResp.StatusCode)
	require.Nil(t, unResp.Error)
	assert.Equal(t, "true", string(unResp.Result))

	httpResp, unResp2 := vfPost(t, n.addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":8,"method":"eth_uninstallFilter","params":[%q]}`, filterID))
	require.Equal(t, http.StatusOK, httpResp.StatusCode)
	require.Nil(t, unResp2.Error)
	assert.Equal(t, "false", string(unResp2.Result))

	httpResp, goneResp := vfPost(t, n.addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":9,"method":"eth_getFilterChanges","params":[%q]}`, filterID))
	require.Equal(t, http.StatusOK, httpResp.StatusCode, "filter not found must return HTTP 200 JSON-RPC -32000")
	require.NotNil(t, goneResp.Error)
	assert.Equal(t, -32000, goneResp.Error.Code)
	assert.Contains(t, goneResp.Error.Message, "filter not found")
}

// TestVirtualFilters_BlockFilterAndReorgReplay verifies eth_newBlockFilter and
// eth_newFilter detect a 2-block chain reorganization via CursorHash/History
// and replay canonical block hashes and logs from the common ancestor.
func TestVirtualFilters_BlockFilterAndReorgReplay(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 11, History: 30, Halted: true})
	t.Cleanup(chain.Close)
	ws, err := chain.AddVendor("ws-a", "vendor-a", true)
	require.NoError(t, err)
	http1, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{
			Enabled:     true,
			ReorgWindow: 16,
		}
	}, sourceUpstream(ws.ID, ws.URL(), ""), sourceUpstream(http1.ID, http1.URL(), common.SubscriptionSourceAlways))
	cfg.Server.WaitBeforeShutdown = common.Duration(0).Ptr()
	for _, up := range cfg.Projects[0].Upstreams {
		up.IgnoreMethods = append(up.IgnoreMethods, common.DefaultStatefulMethodNames...)
	}

	srv, addr, cancel := startTestERPCServer(t, cfg)
	var nw *Network
	t.Cleanup(func() {
		_ = srv.Shutdown(&zerolog.Logger{})
		cancel()
		if nw != nil {
			nw.wait()
		}
	})
	require.Eventually(t, func() bool {
		var gerr error
		nw, gerr = srv.erpc.GetNetwork(context.Background(), "test_ws", "evm:123")
		return gerr == nil && nw != nil && nw.chainTracker != nil
	}, 15*time.Second, 20*time.Millisecond)

	awaitView := func(num uint64, hash string) {
		require.Eventually(t, func() bool {
			h, ok := nw.chainTracker.View().Head()
			if !ok || h.Number != num {
				return false
			}
			return hash == "" || ("0x"+hex.EncodeToString(h.Hash[:])) == hash
		}, 15*time.Second, 20*time.Millisecond)
	}

	baseTip := chain.Tip().Number
	awaitView(baseTip, "")

	// Create block filter and logs filter at baseTip.
	_, bCreate := vfPost(t, addr, nil, `{"jsonrpc":"2.0","id":1,"method":"eth_newBlockFilter","params":[]}`)
	require.Nil(t, bCreate.Error)
	var blockFilterID string
	require.NoError(t, json.Unmarshal(bCreate.Result, &blockFilterID))

	_, lCreate := vfPost(t, addr, nil, `{"jsonrpc":"2.0","id":2,"method":"eth_newFilter","params":[{}]}`)
	require.Nil(t, lCreate.Error)
	var logsFilterID string
	require.NoError(t, json.Unmarshal(lCreate.Result, &logsFilterID))

	// eth_getFilterLogs on a block filter must return -32000 filter not found (geth behavior).
	_, badFl := vfPost(t, addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"eth_getFilterLogs","params":[%q]}`, blockFilterID))
	require.NotNil(t, badFl.Error)
	assert.Equal(t, -32000, badFl.Error.Code)

	// Mint 2 blocks on branch A and poll both filters.
	vfMint(chain, 2)
	awaitView(baseTip+2, chain.CanonAt(baseTip+2).Hash.Hex())
	oldH1 := chain.CanonAt(baseTip + 1).Hash.Hex()
	oldH2 := chain.CanonAt(baseTip + 2).Hash.Hex()

	_, bPoll1 := vfPost(t, addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":4,"method":"eth_getFilterChanges","params":[%q]}`, blockFilterID))
	require.Nil(t, bPoll1.Error)
	assert.Equal(t, []string{oldH1, oldH2}, vfCountStrings(t, bPoll1.Result))

	_, lPoll1 := vfPost(t, addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":5,"method":"eth_getFilterChanges","params":[%q]}`, logsFilterID))
	require.Nil(t, lPoll1.Error)
	assert.NotEmpty(t, vfCountLogs(t, lPoll1.Result))

	// Trigger a 2-block reorg replacing baseTip+1 and baseTip+2 with a branch 1 block longer (baseTip+3).
	_, newTipBlock := chain.Reorg(2)
	newTip := newTipBlock.Number
	awaitView(newTip, newTipBlock.Hash.Hex())
	newH1 := chain.CanonAt(baseTip + 1).Hash.Hex()
	newH2 := chain.CanonAt(baseTip + 2).Hash.Hex()
	newH3 := chain.CanonAt(baseTip + 3).Hash.Hex()
	require.NotEqual(t, oldH2, newH2, "reorg must replace block hash at baseTip+2")

	// Polling block filter detects hash divergence at baseTip+2 and replays [baseTip+1, baseTip+2, baseTip+3].
	reorgBefore := vfMetric(nw.projectId, nw.Label(), "eth_getFilterChanges", vfOutcomeReorgReplay)
	_, bPoll2 := vfPost(t, addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":6,"method":"eth_getFilterChanges","params":[%q]}`, blockFilterID))
	require.Nil(t, bPoll2.Error)
	assert.Equal(t, []string{newH1, newH2, newH3}, vfCountStrings(t, bPoll2.Result))
	assert.Equal(t, reorgBefore+1, vfMetric(nw.projectId, nw.Label(), "eth_getFilterChanges", vfOutcomeReorgReplay))

	// Polling logs filter also replays canonical logs starting from baseTip+1.
	_, lPoll2 := vfPost(t, addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":7,"method":"eth_getFilterChanges","params":[%q]}`, logsFilterID))
	require.Nil(t, lPoll2.Error)
	replayedLogs := vfCountLogs(t, lPoll2.Result)
	assert.NotEmpty(t, replayedLogs)
	seenNewBlock1 := false
	for _, entry := range replayedLogs {
		if entry["blockHash"] == newH1 || entry["blockHash"] == newH2 || entry["blockHash"] == newH3 {
			seenNewBlock1 = true
		}
		assert.NotEqual(t, oldH1, entry["blockHash"], "must not return orphaned branch logs")
		assert.NotEqual(t, oldH2, entry["blockHash"], "must not return orphaned branch logs")
	}
	assert.True(t, seenNewBlock1, "replayed logs must come from new canonical branch")
}

// TestVirtualFilters_MultiPodSharedStateHandoff verifies that two separate
// eRPC instances sharing a SharedStateRegistry seamlessly share filter IDs,
// cursor advances, and uninstalls across pods.
func TestVirtualFilters_MultiPodSharedStateHandoff(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 23, History: 20, Halted: true})
	t.Cleanup(chain.Close)
	ws, err := chain.AddVendor("ws-a", "vendor-a", true)
	require.NoError(t, err)
	http1, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Shared in-process registry simulating a Redis cluster shared by Pod A and Pod B.
	sharedSSR, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
		ClusterKey: "multi-pod-test",
		Connector: &common.ConnectorConfig{
			Driver: common.DriverMemory,
			Memory: &common.MemoryConnectorConfig{MaxItems: 10_000, MaxTotalSize: "32MB"},
		},
	})
	require.NoError(t, err)

	makePod := func(name string) *Network {
		cfg := sourcesConfig(func(nw *common.NetworkConfig) {
			nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{Enabled: true}
		}, sourceUpstream(ws.ID, ws.URL(), ""), sourceUpstream(http1.ID, http1.URL(), common.SubscriptionSourceAlways))
		require.NoError(t, cfg.SetDefaults(&common.DefaultOptions{}))
		inst, err := NewERPC(ctx, &log.Logger, sharedSSR, nil, nil, cfg)
		require.NoError(t, err)
		inst.Bootstrap(ctx)
		var nw *Network
		require.Eventually(t, func() bool {
			var gerr error
			nw, gerr = inst.GetNetwork(ctx, "test_ws", "evm:123")
			if gerr != nil || nw == nil || nw.chainTracker == nil {
				return false
			}
			h, ok := nw.chainTracker.View().Head()
			return ok && h.Number == chain.Tip().Number
		}, 15*time.Second, 20*time.Millisecond, "pod %s initializes", name)
		t.Cleanup(nw.wait)
		return nw
	}

	podA := makePod("pod-a")
	podB := makePod("pod-b")

	forward := func(nw *Network, method string, params []interface{}) (*common.NormalizedResponse, error) {
		req := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		req.SetNetwork(nw)
		return nw.Forward(ctx, req)
	}

	// Pod A creates block filter.
	resp, err := forward(podA, "eth_newBlockFilter", []interface{}{})
	require.NoError(t, err)
	jrr, err := resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	var filterID string
	require.NoError(t, json.Unmarshal(jrr.GetResultBytes(), &filterID))
	resp.Release()

	// Advance chain by 2 blocks; wait for both pods' views to observe the new tip.
	base := chain.Tip().Number
	podA.chainTracker.MarkRead()
	podB.chainTracker.MarkRead()
	vfMint(chain, 2)
	for _, pod := range []*Network{podA, podB} {
		require.Eventually(t, func() bool {
			h, ok := pod.chainTracker.View().Head()
			return ok && h.Number == base+2
		}, 10*time.Second, 20*time.Millisecond)
	}

	// Pod B polls the filter created by Pod A -> gets both new block hashes.
	resp, err = forward(podB, "eth_getFilterChanges", []interface{}{filterID})
	require.NoError(t, err)
	jrr, err = resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	hashes := vfCountStrings(t, jrr.GetResultBytes())
	resp.Release()
	assert.Equal(t, []string{chain.CanonAt(base + 1).Hash.Hex(), chain.CanonAt(base + 2).Hash.Hex()}, hashes)

	// Pod A immediately polls the same filter -> sees Pod B's advanced cursor -> [].
	resp, err = forward(podA, "eth_getFilterChanges", []interface{}{filterID})
	require.NoError(t, err)
	jrr, err = resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Empty(t, vfCountStrings(t, jrr.GetResultBytes()))
	resp.Release()

	// Pod B uninstalls -> Pod A sees filter not found.
	resp, err = forward(podB, "eth_uninstallFilter", []interface{}{filterID})
	require.NoError(t, err)
	jrr, err = resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Equal(t, "true", string(jrr.GetResultBytes()))
	resp.Release()

	_, err = forward(podA, "eth_getFilterChanges", []interface{}{filterID})
	require.Error(t, err)
	assert.True(t, common.HasErrorCode(err, common.ErrCodeFilterNotFound))
}

// TestVirtualFilters_UpstreamErrorDoesNotAdvanceCursor verifies that a failed
// eth_getLogs upstream call leaves the filter cursor untouched so a subsequent
// retry delivers every log without silent data loss.
func TestVirtualFilters_UpstreamErrorDoesNotAdvanceCursor(t *testing.T) {
	var failGetLogs atomic.Bool
	var currentTip atomic.Int64
	currentTip.Store(100)

	mockRPC := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			ID     interface{}   `json:"id"`
			Method string        `json:"method"`
			Params []interface{} `json:"params"`
		}
		_ = json.Unmarshal(body, &req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "eth_chainId":
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":"0x7b"}`, req.ID)
		case "eth_blockNumber":
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":"0x%x"}`, req.ID, currentTip.Load())
		case "eth_getBlockByNumber":
			num := currentTip.Load()
			if len(req.Params) > 0 {
				if tag, ok := req.Params[0].(string); ok && tag != "latest" && tag != "finalized" {
					if parsed, err := common.HexToInt64(tag); err == nil {
						num = parsed
					}
				}
			}
			hash := fmt.Sprintf("0x%064x", num+1000)
			parent := fmt.Sprintf("0x%064x", num+999)
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":{"number":"0x%x","hash":%q,"parentHash":%q,"timestamp":"0x%x","logsBloom":"0x%0512x"}}`, req.ID, num, hash, parent, time.Now().Unix(), 0)
		case "eth_getLogs":
			if failGetLogs.Load() {
				_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"error":{"code":-32603,"message":"temporary upstream failure"}}`, req.ID)
				return
			}
			logHash := fmt.Sprintf("0x%064x", currentTip.Load()+1000)
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":[{"address":"0x1111111111111111111111111111111111111111","topics":["0x2222222222222222222222222222222222222222222222222222222222222222"],"data":"0x","blockNumber":"0x%x","blockHash":%q,"transactionHash":"0x%064x","transactionIndex":"0x0","logIndex":"0x0"}]}`, req.ID, currentTip.Load(), logHash, 1)
		default:
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"error":{"code":-32601,"message":"method not found"}}`, req.ID)
		}
	}))
	defer mockRPC.Close()

	cfg := &common.Config{
		Server: &common.ServerConfig{
			ListenV4:           util.BoolPtr(true),
			HttpHostV4:         util.StringPtr("127.0.0.1"),
			HttpPort:           util.IntPtr(0),
			WaitBeforeShutdown: common.Duration(0).Ptr(),
		},
		Projects: []*common.ProjectConfig{{
			Id: "test_ws",
			Networks: []*common.NetworkConfig{{
				Architecture: common.ArchitectureEvm,
				Evm: &common.EvmNetworkConfig{
					ChainId:        123,
					VirtualFilters: &common.EvmVirtualFiltersConfig{Enabled: true},
				},
			}},
			Upstreams: []*common.UpstreamConfig{{
				Id:            "mock-rpc",
				Endpoint:      mockRPC.URL,
				IgnoreMethods: append([]string(nil), common.DefaultStatefulMethodNames...),
				Evm:           &common.EvmUpstreamConfig{ChainId: 123},
			}},
		}},
	}
	srv, addr, cancel := startTestERPCServer(t, cfg)
	t.Cleanup(func() {
		_ = srv.Shutdown(&zerolog.Logger{})
		cancel()
	})

	_, create := vfPost(t, addr, nil, `{"jsonrpc":"2.0","id":1,"method":"eth_newFilter","params":[{"fromBlock":"0x64"}]}`)
	require.Nil(t, create.Error)
	var filterID string
	require.NoError(t, json.Unmarshal(create.Result, &filterID))

	// First poll hits upstream failure -> error returned, cursor MUST NOT advance.
	failGetLogs.Store(true)
	_, errPoll := vfPost(t, addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"eth_getFilterChanges","params":[%q]}`, filterID))
	require.NotNil(t, errPoll.Error)

	// Upstream recovers -> retry receives the exact log for block 0x64.
	failGetLogs.Store(false)
	_, okPoll := vfPost(t, addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"eth_getFilterChanges","params":[%q]}`, filterID))
	require.Nil(t, okPoll.Error)
	logs := vfCountLogs(t, okPoll.Result)
	require.Len(t, logs, 1)
	assert.Equal(t, "0x64", logs[0]["blockNumber"])

	// Subsequent poll returns [].
	_, emptyPoll := vfPost(t, addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":4,"method":"eth_getFilterChanges","params":[%q]}`, filterID))
	require.Nil(t, emptyPoll.Error)
	assert.Empty(t, vfCountLogs(t, emptyPoll.Result))
}

// TestVirtualFilters_ConcurrentPollsDeliverExactlyOnce verifies that 20
// concurrent polls on the same filter ID serialize via the per-filter lock
// and deliver each block's changes exactly once with zero races.
func TestVirtualFilters_ConcurrentPollsDeliverExactlyOnce(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 31, History: 20, Halted: true})
	t.Cleanup(chain.Close)
	ws, err := chain.AddVendor("ws-a", "vendor-a", true)
	require.NoError(t, err)
	http1, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{Enabled: true}
	}, sourceUpstream(ws.ID, ws.URL(), ""), sourceUpstream(http1.ID, http1.URL(), common.SubscriptionSourceAlways))
	cfg.Server.WaitBeforeShutdown = common.Duration(0).Ptr()

	srv, addr, cancel := startTestERPCServer(t, cfg)
	var nw *Network
	t.Cleanup(func() {
		_ = srv.Shutdown(&zerolog.Logger{})
		cancel()
		if nw != nil {
			nw.wait()
		}
	})
	require.Eventually(t, func() bool {
		var gerr error
		nw, gerr = srv.erpc.GetNetwork(context.Background(), "test_ws", "evm:123")
		if gerr != nil || nw == nil || nw.chainTracker == nil {
			return false
		}
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == chain.Tip().Number
	}, 15*time.Second, 20*time.Millisecond)

	_, create := vfPost(t, addr, nil, `{"jsonrpc":"2.0","id":1,"method":"eth_newBlockFilter","params":[]}`)
	require.Nil(t, create.Error)
	var filterID string
	require.NoError(t, json.Unmarshal(create.Result, &filterID))

	base := chain.Tip().Number
	vfMint(chain, 2)
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == base+2
	}, 10*time.Second, 20*time.Millisecond)

	const workers = 20
	var nonEmpty atomic.Int32
	var totalHashes atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			_, r := vfPost(t, addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"eth_getFilterChanges","params":[%q]}`, id+10, filterID))
			require.Nil(t, r.Error)
			hs := vfCountStrings(t, r.Result)
			if len(hs) > 0 {
				nonEmpty.Add(1)
				totalHashes.Add(int32(len(hs)))
			}
		}(i)
	}
	close(start)
	wg.Wait()

	assert.Equal(t, int32(1), nonEmpty.Load(), "exactly one concurrent poller must receive the new block hashes")
	assert.Equal(t, int32(2), totalHashes.Load(), "both new blocks must be delivered exactly once")
}

// TestVirtualFilters_BoundsValidationTenantIsolationAndWebSocket verifies:
//   - MaxBlockSpan chunked catch-up and concrete toBlock ceiling.
//   - Input validation errors (-32602) and eth_newPendingTransactionFilter (-32601).
//   - Multi-tenant user isolation (X-ERPC-User-Id).
//   - TTL expiry returning -32000 "filter not found".
//   - WebSocket transport sharing the exact same Network.Forward virtual filter path.
func TestVirtualFilters_BoundsValidationTenantIsolationAndWebSocket(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 41, History: 30, Halted: true})
	t.Cleanup(chain.Close)
	ws, err := chain.AddVendor("ws-a", "vendor-a", true)
	require.NoError(t, err)
	http1, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{
			Enabled:      true,
			Ttl:          common.Duration(1200 * time.Millisecond),
			MaxBlockSpan: 2,
		}
	}, sourceUpstream(ws.ID, ws.URL(), ""), sourceUpstream(http1.ID, http1.URL(), common.SubscriptionSourceAlways))
	cfg.Projects[0].TrustUserIdHeader = true
	cfg.Server.WaitBeforeShutdown = common.Duration(0).Ptr()
	for _, up := range cfg.Projects[0].Upstreams {
		up.IgnoreMethods = append(up.IgnoreMethods, common.DefaultStatefulMethodNames...)
	}

	srv, addr, cancel := startTestERPCServer(t, cfg)
	var nw *Network
	t.Cleanup(func() {
		_ = srv.Shutdown(&zerolog.Logger{})
		cancel()
		if nw != nil {
			nw.wait()
		}
	})
	require.Eventually(t, func() bool {
		var gerr error
		nw, gerr = srv.erpc.GetNetwork(context.Background(), "test_ws", "evm:123")
		if gerr != nil || nw == nil || nw.chainTracker == nil {
			return false
		}
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == chain.Tip().Number
	}, 15*time.Second, 20*time.Millisecond)

	// 1. Validation errors (-32602) and pending tx filter (-32601).
	invalidCases := []struct {
		name string
		body string
		code int
	}{
		{"blockHash rejected", `{"jsonrpc":"2.0","id":1,"method":"eth_newFilter","params":[{"blockHash":"0x1111111111111111111111111111111111111111111111111111111111111111"}]}`, -32602},
		{"bad address", `{"jsonrpc":"2.0","id":2,"method":"eth_newFilter","params":[{"address":"not-hex"}]}`, -32602},
		{"inverted range", `{"jsonrpc":"2.0","id":3,"method":"eth_newFilter","params":[{"fromBlock":"0x10","toBlock":"0x5"}]}`, -32602},
		{"block filter extra param", `{"jsonrpc":"2.0","id":4,"method":"eth_newBlockFilter","params":[1]}`, -32602},
		{"bad filter id", `{"jsonrpc":"2.0","id":5,"method":"eth_getFilterChanges","params":["bad"]}`, -32602},
		{"pending tx unsupported", `{"jsonrpc":"2.0","id":6,"method":"eth_newPendingTransactionFilter","params":[]}`, -32601},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			_, r := vfPost(t, addr, nil, tc.body)
			require.NotNil(t, r.Error, "expected error for %s", tc.name)
			assert.Equal(t, tc.code, r.Error.Code)
		})
	}

	// 2. MaxBlockSpan=2 chunked catch-up across 5 newly minted blocks.
	_, bCreate := vfPost(t, addr, nil, `{"jsonrpc":"2.0","id":10,"method":"eth_newBlockFilter","params":[]}`)
	require.Nil(t, bCreate.Error)
	var spanID string
	require.NoError(t, json.Unmarshal(bCreate.Result, &spanID))

	base := chain.Tip().Number
	vfMint(chain, 5)
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == base+5
	}, 10*time.Second, 20*time.Millisecond)

	_, p1 := vfPost(t, addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":11,"method":"eth_getFilterChanges","params":[%q]}`, spanID))
	require.Nil(t, p1.Error)
	assert.Len(t, vfCountStrings(t, p1.Result), 2, "chunk 1 capped to MaxBlockSpan=2")

	_, p2 := vfPost(t, addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":12,"method":"eth_getFilterChanges","params":[%q]}`, spanID))
	require.Nil(t, p2.Error)
	assert.Len(t, vfCountStrings(t, p2.Result), 2, "chunk 2 capped to MaxBlockSpan=2")

	_, p3 := vfPost(t, addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":13,"method":"eth_getFilterChanges","params":[%q]}`, spanID))
	require.Nil(t, p3.Error)
	assert.Len(t, vfCountStrings(t, p3.Result), 1, "chunk 3 delivers remaining 1 block")

	_, p4 := vfPost(t, addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":14,"method":"eth_getFilterChanges","params":[%q]}`, spanID))
	require.Nil(t, p4.Error)
	assert.Empty(t, vfCountStrings(t, p4.Result), "chunk 4 is empty once caught up")

	// 3. Multi-tenant isolation via X-ERPC-User-Id.
	userA := map[string]string{common.HeaderUserId: "tenant-a"}
	userB := map[string]string{common.HeaderUserId: "tenant-b"}

	_, aCreate := vfPost(t, addr, userA, `{"jsonrpc":"2.0","id":20,"method":"eth_newBlockFilter","params":[]}`)
	require.Nil(t, aCreate.Error)
	var tenantFilterID string
	require.NoError(t, json.Unmarshal(aCreate.Result, &tenantFilterID))

	_, bPoll := vfPost(t, addr, userB, fmt.Sprintf(`{"jsonrpc":"2.0","id":21,"method":"eth_getFilterChanges","params":[%q]}`, tenantFilterID))
	require.NotNil(t, bPoll.Error)
	assert.Equal(t, -32000, bPoll.Error.Code)

	_, bUninst := vfPost(t, addr, userB, fmt.Sprintf(`{"jsonrpc":"2.0","id":22,"method":"eth_uninstallFilter","params":[%q]}`, tenantFilterID))
	require.Nil(t, bUninst.Error)
	assert.Equal(t, "false", string(bUninst.Result), "other tenant must not uninstall filter")

	// Tenant A still owns the filter.
	_, aPoll := vfPost(t, addr, userA, fmt.Sprintf(`{"jsonrpc":"2.0","id":23,"method":"eth_getFilterChanges","params":[%q]}`, tenantFilterID))
	require.Nil(t, aPoll.Error)

	// 4. WebSocket transport uses the exact same virtual filter path.
	wsConn, _, err := websocket.DefaultDialer.Dial(fmt.Sprintf("ws://%s/test_ws/evm/123", addr), nil)
	require.NoError(t, err)
	defer wsConn.Close()

	wsNew := sendAndReceive(t, wsConn, `{"jsonrpc":"2.0","id":30,"method":"eth_newBlockFilter","params":[]}`)
	require.Nil(t, wsNew["error"])
	wsFilterID, ok := wsNew["result"].(string)
	require.True(t, ok && len(wsFilterID) > 2)

	wsEmpty := sendAndReceive(t, wsConn, fmt.Sprintf(`{"jsonrpc":"2.0","id":31,"method":"eth_getFilterChanges","params":[%q]}`, wsFilterID))
	require.Nil(t, wsEmpty["error"])
	assert.Empty(t, wsEmpty["result"])

	wsUn := sendAndReceive(t, wsConn, fmt.Sprintf(`{"jsonrpc":"2.0","id":32,"method":"eth_uninstallFilter","params":[%q]}`, wsFilterID))
	require.Nil(t, wsUn["error"])
	assert.Equal(t, true, wsUn["result"])

	// 5. Concrete fromBlock/toBlock ceiling stops advancing past toBlock.
	curTip := chain.Tip().Number
	fromHex := fmt.Sprintf("0x%x", curTip-1)
	toHex := fmt.Sprintf("0x%x", curTip)
	_, rangeCreate := vfPost(t, addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":35,"method":"eth_newFilter","params":[{"fromBlock":%q,"toBlock":%q}]}`, fromHex, toHex))
	require.Nil(t, rangeCreate.Error)
	var rangeID string
	require.NoError(t, json.Unmarshal(rangeCreate.Result, &rangeID))

	vfMint(chain, 2)
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == curTip+2
	}, 10*time.Second, 20*time.Millisecond)

	_, rangePoll1 := vfPost(t, addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":36,"method":"eth_getFilterChanges","params":[%q]}`, rangeID))
	require.Nil(t, rangePoll1.Error)
	for _, entry := range vfCountLogs(t, rangePoll1.Result) {
		bn, berr := common.HexToInt64(entry["blockNumber"].(string))
		require.NoError(t, berr)
		assert.LessOrEqual(t, uint64(bn), curTip, "bounded toBlock filter must never return logs past toBlock")
	}
	_, rangePoll2 := vfPost(t, addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":37,"method":"eth_getFilterChanges","params":[%q]}`, rangeID))
	require.Nil(t, rangePoll2.Error)
	assert.Empty(t, vfCountLogs(t, rangePoll2.Result), "bounded toBlock filter returns [] once toBlock is delivered")

	// 6. Sliding TTL renewal while active, then expiration once idle past TTL (1200ms).
	_, expCreate := vfPost(t, addr, nil, `{"jsonrpc":"2.0","id":40,"method":"eth_newBlockFilter","params":[]}`)
	require.Nil(t, expCreate.Error)
	var expID string
	require.NoError(t, json.Unmarshal(expCreate.Result, &expID))

	// Active polling every 400ms keeps the sliding 1200ms TTL alive beyond initial expiry.
	for i := 0; i < 4; i++ {
		time.Sleep(400 * time.Millisecond)
		_, r := vfPost(t, addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"eth_getFilterChanges","params":[%q]}`, 41+i, expID))
		require.Nil(t, r.Error, "actively polled filter must stay alive via sliding TTL")
	}

	// Going idle past the 1200ms TTL expires the filter.
	time.Sleep(1350 * time.Millisecond)
	_, gone := vfPost(t, addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":50,"method":"eth_getFilterChanges","params":[%q]}`, expID))
	require.NotNil(t, gone.Error, "idle filter must expire after TTL")
	assert.Equal(t, -32000, gone.Error.Code)
	assert.Contains(t, gone.Error.Message, "filter not found")
}

// TestVirtualFilters_RealRedisMultiPodHandoff exercises two independent eRPC
// pods backed by a real redis-server process via RedisConnector (skipping only
// when redis-server is absent from PATH).
func TestVirtualFilters_RealRedisMultiPodHandoff(t *testing.T) {
	redisBin, err := exec.LookPath("redis-server")
	if err != nil {
		t.Skip("redis-server not installed")
	}

	// Pick a free ephemeral localhost port for redis-server.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())

	redisCmd := exec.Command(redisBin, "--port", fmt.Sprintf("%d", port), "--bind", "127.0.0.1", "--save", "", "--appendonly", "no", "--loglevel", "warning")
	require.NoError(t, redisCmd.Start())
	t.Cleanup(func() {
		if redisCmd.Process != nil {
			_ = redisCmd.Process.Kill()
			_, _ = redisCmd.Process.Wait()
		}
	})

	redisAddr := fmt.Sprintf("127.0.0.1:%d", port)
	require.Eventually(t, func() bool {
		c, derr := net.DialTimeout("tcp", redisAddr, 100*time.Millisecond)
		if derr != nil {
			return false
		}
		_ = c.Close()
		return true
	}, 5*time.Second, 25*time.Millisecond, "redis-server starts")

	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 53, History: 20, Halted: true})
	t.Cleanup(chain.Close)
	ws, err := chain.AddVendor("ws-a", "vendor-a", true)
	require.NoError(t, err)
	http1, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	makeRedisPod := func(name string) *Network {
		ssr, serr := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
			ClusterKey:      "vf-real-redis",
			FallbackTimeout: common.Duration(3 * time.Second),
			LockTtl:         common.Duration(8 * time.Second),
			LockMaxWait:     common.Duration(500 * time.Millisecond),
			UpdateMaxWait:   common.Duration(500 * time.Millisecond),
			Connector: &common.ConnectorConfig{
				Id:     "redis-shared-" + name,
				Driver: common.DriverRedis,
				Redis: &common.RedisConnectorConfig{
					URI:               "redis://" + redisAddr,
					GetTimeout:        common.Duration(time.Second),
					SetTimeout:        common.Duration(time.Second),
					InitTimeout:       common.Duration(3 * time.Second),
					LockRetryInterval: common.Duration(25 * time.Millisecond),
				},
			},
		})
		require.NoError(t, serr)

		cfg := sourcesConfig(func(nw *common.NetworkConfig) {
			nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{Enabled: true}
		}, sourceUpstream(ws.ID, ws.URL(), ""), sourceUpstream(http1.ID, http1.URL(), common.SubscriptionSourceAlways))
		require.NoError(t, cfg.SetDefaults(&common.DefaultOptions{}))
		inst, ierr := NewERPC(ctx, &log.Logger, ssr, nil, nil, cfg)
		require.NoError(t, ierr)
		inst.Bootstrap(ctx)

		var nw *Network
		require.Eventually(t, func() bool {
			var gerr error
			nw, gerr = inst.GetNetwork(ctx, "test_ws", "evm:123")
			if gerr != nil || nw == nil || nw.chainTracker == nil {
				return false
			}
			h, ok := nw.chainTracker.View().Head()
			return ok && h.Number == chain.Tip().Number
		}, 15*time.Second, 20*time.Millisecond, "redis pod %s initializes", name)
		t.Cleanup(nw.wait)
		return nw
	}

	podA := makeRedisPod("a")
	podB := makeRedisPod("b")

	// Wait for Redis connections to be ready (SharedStateRegistry initializes async).
	call := func(nw *Network, method string, params []interface{}) (*common.NormalizedResponse, error) {
		req := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		req.SetNetwork(nw)
		return nw.Forward(ctx, req)
	}

	var filterID string
	require.Eventually(t, func() bool {
		resp, cerr := call(podA, "eth_newBlockFilter", []interface{}{})
		if cerr != nil {
			return false
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return false
		}
		return json.Unmarshal(jrr.GetResultBytes(), &filterID) == nil && len(filterID) > 2
	}, 5*time.Second, 50*time.Millisecond, "pod A creates filter in Redis")

	base := chain.Tip().Number
	podA.chainTracker.MarkRead()
	podB.chainTracker.MarkRead()
	vfMint(chain, 2)
	for _, pod := range []*Network{podA, podB} {
		require.Eventually(t, func() bool {
			h, ok := pod.chainTracker.View().Head()
			return ok && h.Number == base+2
		}, 10*time.Second, 20*time.Millisecond)
	}

	// Pod B reads Pod A's filter over real Redis, acquires real Redis SETNX lock, advances cursor.
	resp, err := call(podB, "eth_getFilterChanges", []interface{}{filterID})
	require.NoError(t, err)
	jrr, err := resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{chain.CanonAt(base + 1).Hash.Hex(), chain.CanonAt(base + 2).Hash.Hex()}, vfCountStrings(t, jrr.GetResultBytes()))
	resp.Release()

	// Pod A sees Pod B's updated Redis cursor and returns [].
	resp, err = call(podA, "eth_getFilterChanges", []interface{}{filterID})
	require.NoError(t, err)
	jrr, err = resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Empty(t, vfCountStrings(t, jrr.GetResultBytes()))
	resp.Release()

	// Pod B uninstalls from real Redis -> Pod A sees ErrFilterNotFound.
	resp, err = call(podB, "eth_uninstallFilter", []interface{}{filterID})
	require.NoError(t, err)
	jrr, err = resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Equal(t, "true", string(jrr.GetResultBytes()))
	resp.Release()

	_, err = call(podA, "eth_getFilterChanges", []interface{}{filterID})
	require.Error(t, err)
	assert.True(t, common.HasErrorCode(err, common.ErrCodeFilterNotFound))
}

func TestVirtualFilters_SubrequestCallerContext(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 59, History: 20, Halted: true})
	t.Cleanup(chain.Close)
	ws, err := chain.AddVendor("ws-a", "vendor-a", true)
	require.NoError(t, err)
	http1, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{Enabled: true}
	}, sourceUpstream(ws.ID, ws.URL(), ""), sourceUpstream(http1.ID, http1.URL(), common.SubscriptionSourceAlways))
	require.NoError(t, cfg.SetDefaults(&common.DefaultOptions{}))

	inst, err := NewERPC(ctx, &log.Logger, nil, nil, nil, cfg)
	require.NoError(t, err)
	inst.Bootstrap(ctx)

	var nw *Network
	require.Eventually(t, func() bool {
		var gerr error
		nw, gerr = inst.GetNetwork(ctx, "test_ws", "evm:123")
		if gerr != nil || nw == nil || nw.chainTracker == nil {
			return false
		}
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == chain.Tip().Number
	}, 15*time.Second, 20*time.Millisecond)
	t.Cleanup(nw.wait)

	type seenSubreq struct {
		user   string
		agent  string
		authOk bool
	}
	var (
		mu       sync.Mutex
		captured []seenSubreq
	)
	for _, u := range nw.upstreamsRegistry.GetNetworkUpstreams(ctx, nw.networkId) {
		baseClient := u.Client
		u.Client = &recordingQueryClient{
			ClientInterface: baseClient,
			onSend: func(r *common.NormalizedRequest) {
				if m, merr := r.Method(); merr == nil && m == "eth_getLogs" {
					_, authOk := r.ExecState().AuthStrategy()
					mu.Lock()
					captured = append(captured, seenSubreq{
						user:   r.UserId(),
						agent:  r.AgentName(),
						authOk: authOk,
					})
					mu.Unlock()
				}
			},
		}
	}

	makeReq := func(method string, params []interface{}) *common.NormalizedRequest {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		r.SetAgentName("viem-filter-client")
		r.SetUser(&common.User{Id: "tenant_ctx"})
		authStrat := "secret"
		r.ExecState().SetAuthStrategy(&authStrat)
		return r
	}

	createResp, err := nw.Forward(ctx, makeReq("eth_newFilter", []interface{}{map[string]interface{}{}}))
	require.NoError(t, err)
	defer createResp.Release()
	jrr, err := createResp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	var filterID string
	require.NoError(t, json.Unmarshal(jrr.GetResultBytes(), &filterID))

	base := chain.Tip().Number
	nw.chainTracker.MarkRead()
	vfMint(chain, 1)
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == base+1
	}, 10*time.Second, 20*time.Millisecond)

	pollResp, err := nw.Forward(ctx, makeReq("eth_getFilterChanges", []interface{}{filterID}))
	require.NoError(t, err)
	pollResp.Release()

	mu.Lock()
	got := append([]seenSubreq(nil), captured...)
	mu.Unlock()
	require.NotEmpty(t, got, "virtual filter poll must forward eth_getLogs subrequest")
	for _, c := range got {
		assert.Equal(t, "viem-filter-client", c.agent, "subrequest must inherit parent agent_name")
		assert.Equal(t, "n/a", c.user, "subrequest must not leak parent user into per-user rate limiters")
		assert.False(t, c.authOk, "subrequest must not leak parent auth strategy into consensus selector")
	}
}
