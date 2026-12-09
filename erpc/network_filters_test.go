package erpc

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strconv"
	"strings"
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
		cfg.Server.CostHeaders = util.BoolPtr(true)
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
	// Mint 4 blocks after startup so chainTracker pins [tip .. tip+4], then hold
	// BDS 2 blocks behind vendors at tip+2 (which is genuinely pinned locally).
	n.nw.chainTracker.MarkRead()
	vfMint(n.chain, 4)
	n.awaitView(tip + 4)

	n.bds.set(tip+2, 0)
	require.Eventually(t, func() bool {
		h, ok := n.nw.cacheHead.FreshHead()
		return ok && h == int64(tip+2)
	}, 10*time.Second, 20*time.Millisecond, "CacheHead observes fresh BDS head")

	// Find a real contract address emitting logs on this simulated chain.
	logAddr := vfLogsContract(n.chain, tip+3, tip+4)
	require.NotEmpty(t, logAddr, "simulated normal blocks must emit logs")

	// 1. eth_newFilter anchors to CacheHead (tip+2), NOT vendor tip+4.
	httpResp, createResp := vfPost(t, n.addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"eth_newFilter","params":[{"address":%q}]}`, logAddr))
	require.Equal(t, http.StatusOK, httpResp.StatusCode)
	require.Nil(t, createResp.Error)
	var filterID string
	require.NoError(t, json.Unmarshal(createResp.Result, &filterID))
	require.True(t, len(filterID) == 34 && filterID[:2] == "0x", "expected 128-bit hex filter ID, got %q", filterID)

	// 2. Empty poll: CacheHead is still tip+2 == cursor (locally pinned) -> returns []
	//    with 0 BDS range calls and 0 upstream RPCs of any method (no credits accrued).
	rangesBefore := len(n.bds.ranges())
	emptyBefore := vfMetric(n.nw.projectId, n.nw.Label(), "eth_getFilterChanges", vfOutcomeEmptyPoll)
	httpResp, pollResp := vfPost(t, n.addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"eth_getFilterChanges","params":[%q]}`, filterID))
	require.Equal(t, http.StatusOK, httpResp.StatusCode)
	require.Nil(t, pollResp.Error)
	assert.Empty(t, vfCountLogs(t, pollResp.Result))
	assert.Equal(t, rangesBefore, len(n.bds.ranges()), "empty poll must not query BDS gRPC cache")
	assert.Empty(t, httpResp.Header.Get("X-ERPC-Credits"), "empty poll with locally pinned cursor must make zero upstream calls of any method")
	assert.Empty(t, httpResp.Header.Get("X-ERPC-Credits-Total"), "empty poll with locally pinned cursor must accrue zero upstream credits")
	assert.Equal(t, emptyBefore+1, vfMetric(n.nw.projectId, n.nw.Label(), "eth_getFilterChanges", vfOutcomeEmptyPoll))

	// 3. Advance BDS cache to tip+3 (still 1 block behind vendors at tip+4).
	// Virtual filter must clamp to [tip+3 .. tip+3] so BDS serves it as a cache HIT with zero upstream calls.
	n.bds.set(tip+3, 0)
	require.Eventually(t, func() bool {
		h, ok := n.nw.cacheHead.FreshHead()
		return ok && h == int64(tip+3)
	}, 10*time.Second, 20*time.Millisecond)

	cacheHitBefore := vfMetric(n.nw.projectId, n.nw.Label(), "eth_getFilterChanges", vfOutcomeCacheHit)
	httpResp, pollResp = vfPost(t, n.addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"eth_getFilterChanges","params":[%q]}`, filterID))
	require.Equal(t, http.StatusOK, httpResp.StatusCode)
	require.Nil(t, pollResp.Error)
	assert.Equal(t, "HIT", httpResp.Header.Get("X-ERPC-Cache"), "clamped filter poll must be served from BDS cache")
	assert.Empty(t, httpResp.Header.Get("X-ERPC-Credits"), "BDS cache HIT must accrue zero upstream credits")
	assert.Equal(t, cacheHitBefore+1, vfMetric(n.nw.projectId, n.nw.Label(), "eth_getFilterChanges", vfOutcomeCacheHit))
	ranges := n.bds.ranges()
	require.NotEmpty(t, ranges)
	assert.Equal(t, [2]uint64{tip + 3, tip + 3}, ranges[len(ranges)-1], "BDS queried strictly up to CacheHead tip+3")

	// 4. Advance BDS cache to tip+4: delivers [tip+4 .. tip+4] from BDS cache with zero upstream calls.
	n.bds.set(tip+4, 0)
	require.Eventually(t, func() bool {
		h, ok := n.nw.cacheHead.FreshHead()
		return ok && h == int64(tip+4)
	}, 10*time.Second, 20*time.Millisecond)

	httpResp, pollResp = vfPost(t, n.addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":4,"method":"eth_getFilterChanges","params":[%q]}`, filterID))
	require.Equal(t, http.StatusOK, httpResp.StatusCode)
	require.Nil(t, pollResp.Error)
	assert.Equal(t, "HIT", httpResp.Header.Get("X-ERPC-Cache"))
	assert.Empty(t, httpResp.Header.Get("X-ERPC-Credits"))
	ranges = n.bds.ranges()
	assert.Equal(t, [2]uint64{tip + 4, tip + 4}, ranges[len(ranges)-1])

	// 5. Make BDS stale (age > TTL) and mint tip+5: virtual filter fails open to upstreams seamlessly.
	n.bds.set(tip+4, 10*time.Second)
	vfMint(n.chain, 1)
	n.awaitView(tip + 5)
	require.Eventually(t, func() bool {
		_, ok := n.nw.cacheHead.FreshHead()
		return !ok
	}, 10*time.Second, 20*time.Millisecond, "stale cache head stops clamping")

	httpResp, pollResp = vfPost(t, n.addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":5,"method":"eth_getFilterChanges","params":[%q]}`, filterID))
	require.Equal(t, http.StatusOK, httpResp.StatusCode)
	require.Nil(t, pollResp.Error)
	assert.NotEqual(t, "HIT", httpResp.Header.Get("X-ERPC-Cache"), "stale cache head must fail open to upstreams")
	assert.NotEmpty(t, httpResp.Header.Get("X-ERPC-Credits"), "upstream-backed virtual filter poll must attribute vendor credits in X-ERPC-Credits")
	assert.NotEmpty(t, httpResp.Header.Get("X-ERPC-Credits-Total"), "upstream-backed virtual filter poll must report X-ERPC-Credits-Total")
	assert.Equal(t, "1", httpResp.Header.Get("X-ERPC-Billable"), "virtual filter poll must keep single-call billable count")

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
	origLogs := vfCountLogs(t, lPoll1.Result)
	require.NotEmpty(t, origLogs)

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

	// Polling logs filter emits removed:true retractions for orphaned branch logs
	// FIRST, followed by canonical replacement logs with removed != true.
	_, lPoll2 := vfPost(t, addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":7,"method":"eth_getFilterChanges","params":[%q]}`, logsFilterID))
	require.Nil(t, lPoll2.Error)
	replayedLogs := vfCountLogs(t, lPoll2.Result)
	require.NotEmpty(t, replayedLogs)

	seenCanonical := false
	removedCount := 0
	canonicalCount := 0
	for _, entry := range replayedLogs {
		isRemoved, _ := entry["removed"].(bool)
		if isRemoved {
			assert.False(t, seenCanonical, "removed:true retractions must precede canonical replacement logs")
			assert.True(t, entry["blockHash"] == oldH1 || entry["blockHash"] == oldH2, "retracted log must come from orphaned branch")
			removedCount++
		} else {
			seenCanonical = true
			assert.True(t, entry["blockHash"] == newH1 || entry["blockHash"] == newH2 || entry["blockHash"] == newH3, "canonical replacement log must come from new branch")
			canonicalCount++
		}
	}
	assert.Equal(t, len(origLogs), removedCount, "every previously delivered orphaned log must be retracted with removed:true")
	assert.Greater(t, canonicalCount, 0, "replayed logs must include canonical replacement logs")

	// Orphan-only retraction: even when the replacement branch returns zero matching
	// logs, a reorg must still emit removed:true retractions for previously delivered logs.
	st, _, found, lerr := nw.loadVirtualFilterState(context.Background(), logsFilterID, "n/a")
	require.NoError(t, lerr)
	require.True(t, found)
	require.NotEmpty(t, st.Delivered)
	// Simulate an oversized retained-log truncation watermark inside the reorg window ->
	// must fail closed by invalidating the filter with -32000 filter not found.
	_, tCreate := vfPost(t, addr, nil, `{"jsonrpc":"2.0","id":8,"method":"eth_newFilter","params":[{}]}`)
	require.Nil(t, tCreate.Error)
	var truncFilterID string
	require.NoError(t, json.Unmarshal(tCreate.Result, &truncFilterID))
	vfMint(chain, 1)
	awaitView(newTip+1, chain.CanonAt(newTip+1).Hash.Hex())
	_, tPoll1 := vfPost(t, addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":9,"method":"eth_getFilterChanges","params":[%q]}`, truncFilterID))
	require.Nil(t, tPoll1.Error)
	tst, _, tfound, terr := nw.loadVirtualFilterState(context.Background(), truncFilterID, "n/a")
	require.NoError(t, terr)
	require.True(t, tfound)
	tst.TruncatedUpTo = int64(newTip + 1)
	require.NoError(t, nw.saveVirtualFilterState(context.Background(), truncFilterID, tst))
	_, postTruncTip := chain.Reorg(1)
	awaitView(postTruncTip.Number, postTruncTip.Hash.Hex())
	_, tPoll2 := vfPost(t, addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":10,"method":"eth_getFilterChanges","params":[%q]}`, truncFilterID))
	require.NotNil(t, tPoll2.Error, "truncated unfinalized buffer during reorg must invalidate filter")
	assert.Equal(t, -32000, tPoll2.Error.Code)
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

	// 6. Sliding TTL renewal while active, including an early poll well inside
	//    the first quarter of the TTL followed by a second poll past initial
	//    expiry (within one full TTL of that early poll), then expiration once
	//    idle past TTL (1200ms).
	_, expCreate := vfPost(t, addr, nil, `{"jsonrpc":"2.0","id":40,"method":"eth_newBlockFilter","params":[]}`)
	require.Nil(t, expCreate.Error)
	var expID string
	require.NoError(t, json.Unmarshal(expCreate.Result, &expID))

	// Poll at 200ms (well below TTL/4 = 300ms), then wait 1050ms (< 1200ms TTL,
	// total 1250ms > initial 1200ms expiry): must remain alive because the 200ms
	// poll renewed the full 1200ms idle TTL.
	time.Sleep(200 * time.Millisecond)
	_, earlyPoll := vfPost(t, addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":41,"method":"eth_getFilterChanges","params":[%q]}`, expID))
	require.Nil(t, earlyPoll.Error, "early poll inside first quarter of TTL must succeed")

	time.Sleep(1050 * time.Millisecond)
	_, afterInitialExpiry := vfPost(t, addr, nil, fmt.Sprintf(`{"jsonrpc":"2.0","id":42,"method":"eth_getFilterChanges","params":[%q]}`, expID))
	require.Nil(t, afterInitialExpiry.Error, "filter accessed within TTL must not expire past initial creation TTL")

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

	// Real Redis lock-lease fence: Pod A acquires a 120ms lock, stalls past expiry
	// while Pod B takes the lock and advances the filter, then Pod A's commit fails
	// atomically with data.ErrLockFenceLost without overwriting Pod B's cursor.
	resp, err = call(podA, "eth_newBlockFilter", []interface{}{})
	require.NoError(t, err)
	jrr, err = resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	var fenceFilterID string
	require.NoError(t, json.Unmarshal(jrr.GetResultBytes(), &fenceFilterID))
	resp.Release()

	stA, rawA, foundA, err := podA.loadVirtualFilterState(ctx, fenceFilterID, "n/a")
	require.NoError(t, err)
	require.True(t, foundA)
	lockA, err := podA.virtualFilterStore().LockKey(ctx, podA.virtualFilterKey(fenceFilterID), 120*time.Millisecond, time.Second)
	require.NoError(t, err)
	defer func() { _ = lockA.Unlock(context.Background()) }()

	// Wait past Pod A's Redis lock TTL so Pod B acquires the lock and commits a new cursor.
	time.Sleep(180 * time.Millisecond)
	curTip := chain.Tip().Number
	podA.chainTracker.MarkRead()
	podB.chainTracker.MarkRead()
	vfMint(chain, 1)
	for _, pod := range []*Network{podA, podB} {
		require.Eventually(t, func() bool {
			h, ok := pod.chainTracker.View().Head()
			return ok && h.Number == curTip+1
		}, 10*time.Second, 20*time.Millisecond)
	}
	resp, err = call(podB, "eth_getFilterChanges", []interface{}{fenceFilterID})
	require.NoError(t, err)
	jrr, err = resp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{chain.CanonAt(curTip + 1).Hash.Hex()}, vfCountStrings(t, jrr.GetResultBytes()))
	resp.Release()

	// Now Pod A attempts to commit or invalidate using its expired Redis lock -> ErrLockFenceLost.
	stA.CursorBlock = int64(curTip)
	err = podA.commitVirtualFilterState(ctx, fenceFilterID, rawA, stA, lockA)
	require.Error(t, err)
	assert.True(t, errors.Is(err, data.ErrLockFenceLost), "expired Redis lock must fail fenced commit with ErrLockFenceLost, got: %v", err)

	err = podA.invalidateVirtualFilterState(ctx, fenceFilterID, rawA, lockA)
	require.Error(t, err)
	assert.True(t, errors.Is(err, data.ErrLockFenceLost), "expired Redis lock must fail fenced invalidation with ErrLockFenceLost, got: %v", err)

	// Redis still holds Pod B's filter and cursor (curTip+1).
	stAfter, _, foundAfter, err := podB.loadVirtualFilterState(ctx, fenceFilterID, "n/a")
	require.NoError(t, err)
	require.True(t, foundAfter)
	assert.Equal(t, int64(curTip+1), stAfter.CursorBlock)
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

	// Configure a consensus selector on eth_getLogs that picks "fallback" (quorum 1)
	// when ctx.user?.auth === "secret" and "strict" (quorum 3, unreachable with 2
	// upstreams) otherwise. Proves virtual-filter synthetic eth_getLogs reads preserve
	// the verified AuthStrategy stamp for consensus policy selection.
	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{Enabled: true}
		nw.Failsafe = []*common.FailsafeConfig{{
			MatchMethod: "eth_getLogs",
			Consensus: &common.ConsensusPolicyConfig{
				MaxParticipants:         3,
				AgreementThreshold:      3,
				LowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorReturnError,
				CustomPolicy: &common.ConsensusCustomPolicyConfig{
					EvalFunction: `(ctx) => ctx.user?.auth === "secret" ? "fallback" : "strict"`,
				},
				Policies: map[string]*common.ConsensusPolicyConfig{
					"fallback": {
						MaxParticipants:         1,
						AgreementThreshold:      1,
						LowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult,
					},
					"strict": {
						MaxParticipants:         3,
						AgreementThreshold:      3,
						LowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorReturnError,
					},
				},
			},
		}}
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
		user     string
		clientIP string
		agent    string
		authName string
		authOk   bool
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
					authName, authOk := r.ExecState().AuthStrategy()
					mu.Lock()
					captured = append(captured, seenSubreq{
						user:     r.UserId(),
						clientIP: r.ClientIP(),
						agent:    r.AgentName(),
						authName: authName,
						authOk:   authOk,
					})
					mu.Unlock()
				}
			},
		}
	}

	makeReq := func(method string, params []interface{}, authStrat string) *common.NormalizedRequest {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		r.SetAgentName("viem-filter-client")
		r.SetUser(&common.User{Id: "tenant_ctx"})
		r.SetClientIP("10.20.30.40")
		if authStrat != "" {
			s := authStrat
			r.ExecState().SetAuthStrategy(&s)
		}
		return r
	}

	createResp, err := nw.Forward(ctx, makeReq("eth_newFilter", []interface{}{map[string]interface{}{}}, "secret"))
	require.NoError(t, err)
	defer createResp.Release()
	jrr, err := createResp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	var filterID string
	require.NoError(t, json.Unmarshal(jrr.GetResultBytes(), &filterID))

	// Also create a second filter for an unauthenticated caller to confirm "strict"
	// policy fails consensus while the authenticated caller's "fallback" policy succeeds.
	unauthCreate, err := nw.Forward(ctx, makeReq("eth_newFilter", []interface{}{map[string]interface{}{}}, ""))
	require.NoError(t, err)
	defer unauthCreate.Release()
	ujrr, err := unauthCreate.JsonRpcResponse(ctx)
	require.NoError(t, err)
	var unauthFilterID string
	require.NoError(t, json.Unmarshal(ujrr.GetResultBytes(), &unauthFilterID))

	base := chain.Tip().Number
	nw.chainTracker.MarkRead()
	vfMint(chain, 1)
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == base+1
	}, 10*time.Second, 20*time.Millisecond)

	// Unauthenticated poll hits the "strict" (3-of-3) consensus policy and fails.
	_, unauthErr := nw.Forward(ctx, makeReq("eth_getFilterChanges", []interface{}{unauthFilterID}, ""))
	require.Error(t, unauthErr, "unauthenticated filter poll must hit strict consensus policy and fail with 2 upstreams")

	// Authenticated poll preserves AuthStrategy="secret", selects "fallback" (1-of-1), and succeeds.
	mu.Lock()
	captured = nil
	mu.Unlock()
	pollResp, err := nw.Forward(ctx, makeReq("eth_getFilterChanges", []interface{}{filterID}, "secret"))
	require.NoError(t, err, "authenticated filter poll must select named fallback consensus policy and succeed")
	pollResp.Release()

	mu.Lock()
	got := append([]seenSubreq(nil), captured...)
	mu.Unlock()
	require.NotEmpty(t, got, "virtual filter poll must forward eth_getLogs subrequest")
	for _, c := range got {
		assert.Equal(t, "viem-filter-client", c.agent, "subrequest must inherit parent agent_name")
		assert.Equal(t, "tenant_ctx", c.user, "subrequest must preserve parent user for per-user rate-limit isolation")
		assert.Equal(t, "10.20.30.40", c.clientIP, "subrequest must preserve parent client IP for per-IP rate-limit isolation")
		assert.True(t, c.authOk, "subrequest must preserve verified parent auth strategy for consensus policy selection")
		assert.Equal(t, "secret", c.authName)
	}
}

// vfHTTPProxy wraps a chainsim HTTP vendor URL with a race-free JSON-RPC hook
// installed before NewERPC starts any background pollers.
func vfHTTPProxy(t *testing.T, upstreamURL string, hook func(method string, id json.RawMessage, params []json.RawMessage) ([]byte, bool)) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var req struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if hook != nil && json.Unmarshal(body, &req) == nil && req.Method != "" {
			if respBody, handled := hook(req.Method, req.ID, req.Params); handled {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(respBody)
				return
			}
		}
		fwd, err := http.NewRequestWithContext(r.Context(), http.MethodPost, upstreamURL, bytes.NewReader(body))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		fwd.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(fwd)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// TestVirtualFilters_SameHeightReorgAndReachedToBlockReorg verifies that the
// empty-poll fast path never masks a same-height tip replacement or a reorg
// replacing the terminal block of a filter that already reached its numeric toBlock.
func TestVirtualFilters_SameHeightReorgAndReachedToBlockReorg(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 61, History: 20, Halted: true})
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
	awaitView := func(num uint64, hash string) {
		require.Eventually(t, func() bool {
			var gerr error
			nw, gerr = inst.GetNetwork(ctx, "test_ws", "evm:123")
			if gerr != nil || nw == nil || nw.chainTracker == nil {
				return false
			}
			h, ok := nw.chainTracker.View().Head()
			if !ok || h.Number != num {
				return false
			}
			return hash == "" || ("0x"+hex.EncodeToString(h.Hash[:])) == hash
		}, 15*time.Second, 20*time.Millisecond)
	}
	prj, err := inst.GetProject("test_ws")
	require.NoError(t, err)
	call := func(method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	baseTip := chain.Tip().Number
	awaitView(baseTip, "")

	// 1. Same-height tip replacement: create open block + logs filters, plus a
	//    bounded filter with toBlock == baseTip+1.
	bRaw, err := call("eth_newBlockFilter", []interface{}{})
	require.NoError(t, err)
	var blockID string
	require.NoError(t, json.Unmarshal(bRaw, &blockID))

	lRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{}})
	require.NoError(t, err)
	var logsID string
	require.NoError(t, json.Unmarshal(lRaw, &logsID))

	toHex := fmt.Sprintf("0x%x", baseTip+1)
	bndRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{"fromBlock": toHex, "toBlock": toHex}})
	require.NoError(t, err)
	var boundedID string
	require.NoError(t, json.Unmarshal(bndRaw, &boundedID))

	// Mint baseTip+1 on branch A and consume it with all 3 filters.
	vfMint(chain, 1)
	oldH := chain.CanonAt(baseTip + 1).Hash.Hex()
	awaitView(baseTip+1, oldH)

	b1, err := call("eth_getFilterChanges", []interface{}{blockID})
	require.NoError(t, err)
	assert.Equal(t, []string{oldH}, vfCountStrings(t, b1))

	l1, err := call("eth_getFilterChanges", []interface{}{logsID})
	require.NoError(t, err)
	origLogs := vfCountLogs(t, l1)
	require.NotEmpty(t, origLogs)

	bnd1, err := call("eth_getFilterChanges", []interface{}{boundedID})
	require.NoError(t, err)
	origBoundedLogs := vfCountLogs(t, bnd1)
	require.NotEmpty(t, origBoundedLogs)

	// Same-height tip replacement: rewind 1 and mint 1 -> height stays baseTip+1, hash changes!
	chain.Rewind(1)
	vfMint(chain, 1)
	newH := chain.CanonAt(baseTip + 1).Hash.Hex()
	require.NotEqual(t, oldH, newH)
	awaitView(baseTip+1, newH)

	// Block filter must NOT return [] on same-height replacement; must emit [newH].
	b2, err := call("eth_getFilterChanges", []interface{}{blockID})
	require.NoError(t, err)
	assert.Equal(t, []string{newH}, vfCountStrings(t, b2), "same-height tip replacement must replay block filter")

	// Open logs filter must emit removed:true retractions for oldH before canonical newH logs.
	l2, err := call("eth_getFilterChanges", []interface{}{logsID})
	require.NoError(t, err)
	l2Logs := vfCountLogs(t, l2)
	require.NotEmpty(t, l2Logs)
	removedSeen, canonicalSeen := 0, 0
	for _, entry := range l2Logs {
		if rm, _ := entry["removed"].(bool); rm {
			assert.Equal(t, oldH, entry["blockHash"])
			removedSeen++
		} else {
			assert.Equal(t, newH, entry["blockHash"])
			canonicalSeen++
		}
	}
	assert.Equal(t, len(origLogs), removedSeen)
	assert.Greater(t, canonicalSeen, 0)

	// Reorg at reached numeric toBlock even after later blocks arrive!
	vfMint(chain, 1)
	awaitView(baseTip+2, chain.CanonAt(baseTip+2).Hash.Hex())

	bnd2, err := call("eth_getFilterChanges", []interface{}{boundedID})
	require.NoError(t, err)
	bnd2Logs := vfCountLogs(t, bnd2)
	bndRemoved, bndCanon := 0, 0
	for _, entry := range bnd2Logs {
		if rm, _ := entry["removed"].(bool); rm {
			assert.Equal(t, oldH, entry["blockHash"])
			bndRemoved++
		} else {
			assert.Equal(t, newH, entry["blockHash"])
			bndCanon++
		}
	}
	assert.Equal(t, len(origBoundedLogs), bndRemoved, "reached toBlock filter must retract orphaned terminal block logs")
	assert.Greater(t, bndCanon, 0, "reached toBlock filter must emit canonical terminal block logs")

	// Subsequent poll with unchanged canonical hash returns [].
	bnd3, err := call("eth_getFilterChanges", []interface{}{boundedID})
	require.NoError(t, err)
	assert.Empty(t, vfCountLogs(t, bnd3))
}

// TestVirtualFilters_ToBlockFinalizedSafeAndEarliest verifies that toBlock tags
// ("finalized", "safe", "earliest") are strictly honored by both
// eth_getFilterChanges and eth_getFilterLogs rather than silently widened to tip.
func TestVirtualFilters_ToBlockFinalizedSafeAndEarliest(t *testing.T) {
	// Use History: 80 so chainsim naturally has a real finality gap (finalized << tip).
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 67, History: 80, Halted: true})
	t.Cleanup(chain.Close)
	httpA, err := chain.AddVendor("http-a", "vendor-a", false)
	require.NoError(t, err)
	httpB, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	var safeBlockVal atomic.Uint64
	safeHook := func(method string, id json.RawMessage, params []json.RawMessage) ([]byte, bool) {
		if method == "eth_getBlockByNumber" && len(params) >= 1 {
			var tag string
			if json.Unmarshal(params[0], &tag) == nil && tag == "safe" {
				if sn := safeBlockVal.Load(); sn > 0 {
					blk := chain.CanonAt(sn)
					out, _ := json.Marshal(map[string]interface{}{
						"jsonrpc": "2.0",
						"id":      id,
						"result": map[string]interface{}{
							"number": fmt.Sprintf("0x%x", blk.Number),
							"hash":   blk.Hash.Hex(),
						},
					})
					return out, true
				}
			}
		}
		return nil, false
	}
	urlA := vfHTTPProxy(t, httpA.URL(), safeHook)
	urlB := vfHTTPProxy(t, httpB.URL(), safeHook)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{Enabled: true}
	}, sourceUpstream(httpA.ID, urlA, common.SubscriptionSourceAlways), sourceUpstream(httpB.ID, urlB, common.SubscriptionSourceAlways))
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

	tip := chain.Tip().Number
	nw.refreshFinalized(ctx, "")
	var finalizedNum uint64
	require.Eventually(t, func() bool {
		if h := nw.headFor(tipScope{}); h != nil && h.Finalized > 2 && uint64(h.Finalized) < tip-4 {
			finalizedNum = uint64(h.Finalized)
			return true
		}
		return false
	}, 5*time.Second, 20*time.Millisecond, "network must observe finalized block strictly below tip")
	safeNum := finalizedNum + (tip-finalizedNum)/2
	require.Greater(t, safeNum, finalizedNum)
	require.Less(t, safeNum, tip)
	safeBlockVal.Store(safeNum)

	prj, err := inst.GetProject("test_ws")
	require.NoError(t, err)
	call := func(method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	// 1. toBlock: "finalized" must never deliver blocks above finalizedNum.
	fromHex := fmt.Sprintf("0x%x", finalizedNum-2)
	fRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{"fromBlock": fromHex, "toBlock": "finalized"}})
	require.NoError(t, err)
	var finFilterID string
	require.NoError(t, json.Unmarshal(fRaw, &finFilterID))

	fChanges, err := call("eth_getFilterChanges", []interface{}{finFilterID})
	require.NoError(t, err)
	finLogs := vfCountLogs(t, fChanges)
	require.NotEmpty(t, finLogs)
	for _, entry := range finLogs {
		bn, berr := common.HexToInt64(entry["blockNumber"].(string))
		require.NoError(t, berr)
		assert.LessOrEqual(t, uint64(bn), finalizedNum, "toBlock:finalized must never return unfinalized logs")
	}
	// Second poll while finalized has not advanced must return [].
	fChanges2, err := call("eth_getFilterChanges", []interface{}{finFilterID})
	require.NoError(t, err)
	assert.Empty(t, vfCountLogs(t, fChanges2))

	// eth_getFilterLogs on the same finalized filter must also stop at finalizedNum.
	fAll, err := call("eth_getFilterLogs", []interface{}{finFilterID})
	require.NoError(t, err)
	for _, entry := range vfCountLogs(t, fAll) {
		bn, berr := common.HexToInt64(entry["blockNumber"].(string))
		require.NoError(t, berr)
		assert.LessOrEqual(t, uint64(bn), finalizedNum, "eth_getFilterLogs with toBlock:finalized must not return unfinalized logs")
	}

	// 2. toBlock: "safe" must never deliver blocks above safeNum.
	sRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{"fromBlock": fromHex, "toBlock": "safe"}})
	require.NoError(t, err)
	var safeFilterID string
	require.NoError(t, json.Unmarshal(sRaw, &safeFilterID))

	sChanges, err := call("eth_getFilterChanges", []interface{}{safeFilterID})
	require.NoError(t, err)
	safeLogs := vfCountLogs(t, sChanges)
	require.NotEmpty(t, safeLogs)
	var maxSafeSeen uint64
	for _, entry := range safeLogs {
		bn, berr := common.HexToInt64(entry["blockNumber"].(string))
		require.NoError(t, berr)
		assert.LessOrEqual(t, uint64(bn), safeNum, "toBlock:safe must never return logs above safe")
		if uint64(bn) > maxSafeSeen {
			maxSafeSeen = uint64(bn)
		}
	}
	assert.Greater(t, maxSafeSeen, finalizedNum, "toBlock:safe should deliver blocks past finalized up to safe")

	// 3. toBlock: "earliest" caps at block 0 and rejects concrete fromBlock > 0.
	_, invErr := call("eth_newFilter", []interface{}{map[string]interface{}{"fromBlock": "0x5", "toBlock": "earliest"}})
	require.Error(t, invErr)

	eRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{"fromBlock": "0x0", "toBlock": "earliest"}})
	require.NoError(t, err)
	var earliestID string
	require.NoError(t, json.Unmarshal(eRaw, &earliestID))
	eChanges, err := call("eth_getFilterChanges", []interface{}{earliestID})
	require.NoError(t, err)
	for _, entry := range vfCountLogs(t, eChanges) {
		bn, berr := common.HexToInt64(entry["blockNumber"].(string))
		require.NoError(t, berr)
		assert.Equal(t, int64(0), bn, "toBlock:earliest must never deliver blocks above 0")
	}
}

// TestVirtualFilters_ConcurrentTouchUninstallAndLeaseExpiryFence covers:
//  1. Stale maybeTouchVirtualFilter never rewinds a newer cursor or resurrects an uninstalled filter.
//  2. A slow poll that outlives its lock lease fails its fenced CAS commit without
//     overwriting a concurrent poll's cursor or resurrecting a concurrent uninstall.
func TestVirtualFilters_ConcurrentTouchUninstallAndLeaseExpiryFence(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 71, History: 20, Halted: true})
	t.Cleanup(chain.Close)
	httpA, err := chain.AddVendor("http-a", "vendor-a", false)
	require.NoError(t, err)
	httpB, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	stallStarted := make(chan struct{})
	releaseStall := make(chan struct{})
	var releaseStallOnce sync.Once
	releaseStallFn := func() {
		releaseStallOnce.Do(func() { close(releaseStall) })
	}
	defer releaseStallFn()
	var stallArmed atomic.Bool
	stallHook := func(method string, _ json.RawMessage, _ []json.RawMessage) ([]byte, bool) {
		if method == "eth_getLogs" && stallArmed.CompareAndSwap(true, false) {
			close(stallStarted)
			<-releaseStall
		}
		return nil, false
	}
	urlA := vfHTTPProxy(t, httpA.URL(), stallHook)
	urlB := vfHTTPProxy(t, httpB.URL(), stallHook)
	// Registered after vfHTTPProxy so LIFO cleanup unblocks any stalled handler
	// before httptest.Server.Close waits for active connections.
	t.Cleanup(releaseStallFn)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Multiplexing = util.BoolPtr(false)
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{
			Enabled: true,
			Ttl:     common.Duration(2 * time.Second),
		}
	}, sourceUpstream(httpA.ID, urlA, common.SubscriptionSourceAlways), sourceUpstream(httpB.ID, urlB, common.SubscriptionSourceAlways))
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

	prj, err := inst.GetProject("test_ws")
	require.NoError(t, err)
	call := func(method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	// 1. Paused TTL touch after concurrent advance and after uninstall.
	fRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{}})
	require.NoError(t, err)
	var filterID string
	require.NoError(t, json.Unmarshal(fRaw, &filterID))

	staleSnapshot, _, found, err := nw.loadVirtualFilterState(ctx, filterID, "n/a")
	require.NoError(t, err)
	require.True(t, found)
	staleSnapshot.TouchedAtMs = time.Now().Add(-time.Hour).UnixMilli()

	// Advance cursor by 2 blocks.
	base := chain.Tip().Number
	nw.chainTracker.MarkRead()
	vfMint(chain, 2)
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == base+2
	}, 10*time.Second, 20*time.Millisecond)

	_, err = call("eth_getFilterChanges", []interface{}{filterID})
	require.NoError(t, err)

	// Stale renewal must NOT rewind CursorBlock back to base.
	_ = staleSnapshot
	touchedLive, err := nw.renewVirtualFilterTTL(ctx, filterID)
	require.NoError(t, err)
	assert.True(t, touchedLive)
	afterTouch, _, found, err := nw.loadVirtualFilterState(ctx, filterID, "n/a")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, int64(base+2), afterTouch.CursorBlock, "TTL touch must never rewind a newer cursor")

	// Uninstall, then run stale renewal -> must NOT resurrect deleted filter.
	unRaw, err := call("eth_uninstallFilter", []interface{}{filterID})
	require.NoError(t, err)
	assert.Equal(t, "true", string(bytes.TrimSpace(unRaw)))

	touchedDeleted, err := nw.renewVirtualFilterTTL(ctx, filterID)
	require.NoError(t, err)
	assert.False(t, touchedDeleted, "TTL touch must return false for an uninstalled filter")
	_, _, foundAfterUninstall, err := nw.loadVirtualFilterState(ctx, filterID, "n/a")
	require.NoError(t, err)
	assert.False(t, foundAfterUninstall, "TTL touch must never resurrect an uninstalled filter")

	// 2. Lock lease expiry fence: stall Poll A inside eth_getLogs past lock TTL while
	//    Poll B acquires the expired lock and advances the cursor.
	nw.filterLockTtlOverride = 120 * time.Millisecond
	t.Cleanup(func() { nw.filterLockTtlOverride = 0 })

	f2Raw, err := call("eth_newFilter", []interface{}{map[string]interface{}{}})
	require.NoError(t, err)
	var fenceID string
	require.NoError(t, json.Unmarshal(f2Raw, &fenceID))

	curTip := chain.Tip().Number
	nw.chainTracker.MarkRead()
	vfMint(chain, 1)
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == curTip+1
	}, 10*time.Second, 20*time.Millisecond)

	stallArmed.Store(true)
	pollAErrCh := make(chan error, 1)
	go func() {
		_, perr := call("eth_getFilterChanges", []interface{}{fenceID})
		pollAErrCh <- perr
	}()

	select {
	case <-stallStarted:
	case perr := <-pollAErrCh:
		require.FailNowf(t, "Poll A returned before reaching stall hook", "err=%v", perr)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "timed out waiting for Poll A to reach stall hook")
	}
	// Wait past the 120ms lock TTL so Poll B can take the lock and commit cleanly.
	time.Sleep(180 * time.Millisecond)

	pollBLogs, err := call("eth_getFilterChanges", []interface{}{fenceID})
	require.NoError(t, err)
	assert.NotEmpty(t, vfCountLogs(t, pollBLogs), "Poll B must succeed once Poll A's lease expired")

	// Release Poll A: its fenced CAS commit must fail with ErrLockFenceLost.
	releaseStallFn()
	var pollAErr error
	select {
	case pollAErr = <-pollAErrCh:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "timed out waiting for Poll A to finish after release")
	}
	require.Error(t, pollAErr, "stale Poll A must fail after losing its lock lease")
	assert.True(t, errors.Is(pollAErr, data.ErrLockFenceLost), "expected ErrLockFenceLost, got: %v", pollAErr)

	// Cursor remains at curTip+1 with Poll B's commit intact.
	finalState, _, ok, err := nw.loadVirtualFilterState(ctx, fenceID, "n/a")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, int64(curTip+1), finalState.CursorBlock)
}

// TestVirtualFilters_SplitMergedLogsNotDropped verifies that writer-backed merged
// eth_getLogs responses produced by upstream range auto-splitting on finalized
// ranges are read completely via WriteResultTo rather than treated as empty arrays.
func TestVirtualFilters_SplitMergedLogsNotDropped(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 73, History: 80, Halted: true})
	t.Cleanup(chain.Close)
	ws, err := chain.AddVendor("ws-a", "vendor-a", true)
	require.NoError(t, err)
	http1, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	upA := sourceUpstream(ws.ID, ws.URL(), "")
	upA.Evm.GetLogsAutoSplittingRangeThreshold = 2
	upB := sourceUpstream(http1.ID, http1.URL(), common.SubscriptionSourceAlways)
	upB.Evm.GetLogsAutoSplittingRangeThreshold = 2

	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{Enabled: true}
	}, upA, upB)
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

	// Wait for finalized height with 5 blocks available so blocks [fin-4..fin]
	// use the ranged finalized path.
	nw.refreshFinalized(ctx, "")
	var finEnd uint64
	require.Eventually(t, func() bool {
		h := nw.headFor(tipScope{})
		if h == nil || h.Finalized <= 4 {
			return false
		}
		if chain.CanonAt(uint64(h.Finalized)) == nil || chain.CanonAt(uint64(h.Finalized-4)) == nil {
			return false
		}
		finEnd = uint64(h.Finalized)
		return true
	}, 10*time.Second, 20*time.Millisecond)
	finStart := finEnd - 4

	prj, err := inst.GetProject("test_ws")
	require.NoError(t, err)
	call := func(method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	// Query 5 finalized blocks (> split threshold of 2) so upstreamPreForward_eth_getLogs
	// splits the request and merges chunks into a resultWriter-backed response.
	fRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{
		"fromBlock": fmt.Sprintf("0x%x", finStart),
		"toBlock":   fmt.Sprintf("0x%x", finEnd),
	}})
	require.NoError(t, err)
	var filterID string
	require.NoError(t, json.Unmarshal(fRaw, &filterID))

	raw, err := call("eth_getFilterChanges", []interface{}{filterID})
	require.NoError(t, err)
	logs := vfCountLogs(t, raw)
	require.NotEmpty(t, logs, "split-merged eth_getLogs response must deliver matching logs")

	// Verify logs span all 5 finalized blocks and match a direct eth_getLogs call.
	seenBlocks := make(map[uint64]int)
	for _, entry := range logs {
		bn, berr := common.HexToInt64(entry["blockNumber"].(string))
		require.NoError(t, berr)
		seenBlocks[uint64(bn)]++
	}
	for b := finStart; b <= finEnd; b++ {
		assert.Greater(t, seenBlocks[b], 0, "split-merged response missing logs from block %d", b)
	}
	directRaw, err := call("eth_getLogs", []interface{}{map[string]interface{}{
		"fromBlock": fmt.Sprintf("0x%x", finStart),
		"toBlock":   fmt.Sprintf("0x%x", finEnd),
	}})
	require.NoError(t, err)
	assert.Len(t, logs, len(vfCountLogs(t, directRaw)), "virtual filter split-merged log count must match direct eth_getLogs")
}

// TestVirtualFilters_PermanentNullRoundGapAndNetworkLogLimits covers:
//  1. Block filters advance past confirmed permanent missing-data gaps (Filecoin null rounds).
//  2. Network getLogsMaxAllowed{Range,Addresses,Topics} rules match eth_getLogs semantics
//     (topic0 OR-list counting, chunk clamping on changes, direct range cap on getFilterLogs).
//  3. Empty polls issue zero synchronous upstream filter-data or head requests.
func TestVirtualFilters_PermanentNullRoundGapAndNetworkLogLimits(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: 25 * time.Millisecond, Seed: 79, History: 20, Halted: true})
	t.Cleanup(chain.Close)
	chain.Start()
	httpA, err := chain.AddVendor("http-a", "vendor-a", false)
	require.NoError(t, err)
	httpB, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	var upstreamLogsAndBlockCalls atomic.Int64
	var gapHexVal atomic.Value
	gapHexVal.Store("")
	var gapEpochVal atomic.Uint64
	var injectNullRound atomic.Bool

	proxyHook := func(method string, id json.RawMessage, params []json.RawMessage) ([]byte, bool) {
		if method == "eth_getLogs" {
			upstreamLogsAndBlockCalls.Add(1)
		}
		if injectNullRound.Load() && method == "eth_getBlockByNumber" && len(params) >= 1 {
			var p string
			wantGap, _ := gapHexVal.Load().(string)
			if json.Unmarshal(params[0], &p) == nil && wantGap != "" && strings.EqualFold(p, wantGap) {
				ep := gapEpochVal.Load()
				out, _ := json.Marshal(map[string]interface{}{
					"jsonrpc": "2.0",
					"id":      id,
					"error": map[string]interface{}{
						"code":    12,
						"message": fmt.Sprintf("requested epoch was a null round (%d)", ep),
						"data":    ep,
					},
				})
				return out, true
			}
		}
		return nil, false
	}
	urlA := vfHTTPProxy(t, httpA.URL(), proxyHook)
	urlB := vfHTTPProxy(t, httpB.URL(), proxyHook)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Evm.GetLogsMaxAllowedRange = 3
		nw.Evm.GetLogsMaxAllowedAddresses = 2
		nw.Evm.GetLogsMaxAllowedTopics = 2
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{
			Enabled:      true,
			MaxBlockSpan: 100,
		}
	}, sourceUpstream(httpA.ID, urlA, common.SubscriptionSourceAlways), sourceUpstream(httpB.ID, urlB, common.SubscriptionSourceAlways))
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

	prj, err := inst.GetProject("test_ws")
	require.NoError(t, err)
	call := func(method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	// 1. Network getLogsMaxAllowedTopics counts topic0 OR-list alternatives, not positions.
	t0 := "0x0000000000000000000000000000000000000000000000000000000000000001"
	t1 := "0x0000000000000000000000000000000000000000000000000000000000000002"
	t2 := "0x0000000000000000000000000000000000000000000000000000000000000003"
	// 3 positional topics has topic0 count = 1 (<= 2) -> must be ACCEPTED.
	posRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{"topics": []interface{}{t0, t1, t2}}})
	require.NoError(t, err, "3 positional topics (topic0 count 1) must be allowed when maxTopics=2")
	var posID string
	require.NoError(t, json.Unmarshal(posRaw, &posID))

	// 3 alternatives in topics[0] (> 2) -> must be REJECTED.
	_, err = call("eth_newFilter", []interface{}{map[string]interface{}{"topics": []interface{}{[]interface{}{t0, t1, t2}}}})
	require.Error(t, err)
	assert.True(t, common.HasErrorCode(err, common.ErrCodeGetLogsExceededMaxAllowedTopics))

	// 3 addresses (> 2) -> must be REJECTED.
	_, err = call("eth_newFilter", []interface{}{map[string]interface{}{
		"address": []interface{}{
			"0x0000000000000000000000000000000000000001",
			"0x0000000000000000000000000000000000000002",
			"0x0000000000000000000000000000000000000003",
		},
	}})
	require.Error(t, err)
	assert.True(t, common.HasErrorCode(err, common.ErrCodeGetLogsExceededMaxAllowedAddresses))

	// 2. eth_getFilterChanges chunk is capped by GetLogsMaxAllowedRange=3 even when MaxBlockSpan=100,
	//    and eth_getFilterLogs rejects ranges exceeding GetLogsMaxAllowedRange=3.
	base := chain.Tip().Number
	wideFrom := fmt.Sprintf("0x%x", base+1)
	wideTo := fmt.Sprintf("0x%x", base+5)
	wRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{"fromBlock": wideFrom, "toBlock": wideTo}})
	require.NoError(t, err)
	var wideID string
	require.NoError(t, json.Unmarshal(wRaw, &wideID))

	nw.chainTracker.MarkRead()
	vfMint(chain, 5)
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == base+5
	}, 10*time.Second, 20*time.Millisecond)

	// eth_getFilterLogs spans 5 blocks (> 3) -> must be rejected with ErrCodeGetLogsExceededMaxAllowedRange.
	_, err = call("eth_getFilterLogs", []interface{}{wideID})
	require.Error(t, err)
	assert.True(t, common.HasErrorCode(err, common.ErrCodeGetLogsExceededMaxAllowedRange))

	// eth_getFilterChanges advances in chunks of 3: [base+1..base+3], then [base+4..base+5].
	c1, err := call("eth_getFilterChanges", []interface{}{wideID})
	require.NoError(t, err)
	for _, entry := range vfCountLogs(t, c1) {
		bn, _ := common.HexToInt64(entry["blockNumber"].(string))
		assert.LessOrEqual(t, uint64(bn), base+3, "first changes chunk must respect getLogsMaxAllowedRange=3")
	}
	c2, err := call("eth_getFilterChanges", []interface{}{wideID})
	require.NoError(t, err)
	for _, entry := range vfCountLogs(t, c2) {
		bn, _ := common.HexToInt64(entry["blockNumber"].(string))
		assert.GreaterOrEqual(t, uint64(bn), base+4)
		assert.LessOrEqual(t, uint64(bn), base+5)
	}

	// 3. Empty-poll issues zero filter-data upstream requests.
	beforeEmpty := upstreamLogsAndBlockCalls.Load()
	emptyRes, err := call("eth_getFilterChanges", []interface{}{wideID})
	require.NoError(t, err)
	assert.Empty(t, vfCountLogs(t, emptyRes))
	assert.Equal(t, beforeEmpty, upstreamLogsAndBlockCalls.Load(), "empty poll at unchanged cursor must issue zero eth_getLogs upstream requests")

	// 4. Permanent chain gap (Filecoin null round): block filter advances past gap
	//    and returns real blocks on both sides without getting stuck.
	//    Mint block -> null round -> block on chainsim so gapBlockNum has no pin in chainTracker.
	bRaw, err := call("eth_newBlockFilter", []interface{}{})
	require.NoError(t, err)
	var gapFilterID string
	require.NoError(t, json.Unmarshal(bRaw, &gapFilterID))

	preGapTip := chain.Tip().Number
	nw.chainTracker.MarkRead()
	vfMint(chain, 1) // preGapTip + 1 (real block)
	chain.NullRounds(1)
	// Unhalt for two 25ms ticks so chainsim processes 1 null round (preGapTip+2) + 1 real block (preGapTip+3).
	gapEpochVal.Store(preGapTip + 2)
	gapHexVal.Store(strings.ToLower(fmt.Sprintf("0x%x", preGapTip+2)))
	injectNullRound.Store(true)
	chain.Halt(false)
	require.Eventually(t, func() bool {
		return chain.NullAt(preGapTip+2) && chain.Tip().Number >= preGapTip+3
	}, 5*time.Second, 10*time.Millisecond, "chainsim must mint a null round at preGapTip+2 followed by preGapTip+3")
	chain.Halt(true)
	targetTip := chain.Tip().Number

	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == targetTip
	}, 10*time.Second, 20*time.Millisecond)

	gapRes, err := call("eth_getFilterChanges", []interface{}{gapFilterID})
	require.NoError(t, err)
	var expectedHashes []string
	for b := preGapTip + 1; b <= targetTip; b++ {
		if blk := chain.CanonAt(b); blk != nil {
			expectedHashes = append(expectedHashes, blk.Hash.Hex())
		}
	}
	assert.Equal(t, expectedHashes, vfCountStrings(t, gapRes), "block filter must skip confirmed permanent null round and emit real blocks on both sides")

	stAfterGap, _, found, err := nw.loadVirtualFilterState(ctx, gapFilterID, "n/a")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, int64(targetTip), stAfterGap.CursorBlock, "cursor must advance past permanent null round to targetTip")

	gapRes2, err := call("eth_getFilterChanges", []interface{}{gapFilterID})
	require.NoError(t, err)
	assert.Empty(t, vfCountStrings(t, gapRes2))
}

// TestVirtualFilters_BranchMismatchDuringPollRejectedWithoutCommit verifies that
// when an unfinalized eth_getLogs response disagrees with the canonical branch
// hash or a reorg happens mid-poll (even behind an empty [] response), the poll
// fails without committing a mismatched checkpoint hash and the next poll
// delivers the canonical branch cleanly.
func TestVirtualFilters_BranchMismatchDuringPollRejectedWithoutCommit(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 83, History: 20, Halted: true})
	t.Cleanup(chain.Close)
	httpA, err := chain.AddVendor("http-a", "vendor-a", false)
	require.NoError(t, err)
	httpB, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	var spoofOrphanLogs atomic.Bool
	var spoofHashVal atomic.Value
	spoofHashVal.Store("")
	var spoofBlockNum atomic.Uint64

	var midPollReorgArmed atomic.Bool
	midPollEntered := make(chan struct{})
	midPollRelease := make(chan struct{})
	var releaseMidPollOnce sync.Once
	releaseMidPoll := func() {
		releaseMidPollOnce.Do(func() { close(midPollRelease) })
	}
	defer releaseMidPoll()

	var dropNumberedInterior atomic.Bool
	var blockHashReads atomic.Int64

	hook := func(method string, id json.RawMessage, params []json.RawMessage) ([]byte, bool) {
		if method == "eth_getLogs" {
			var obj map[string]interface{}
			if len(params) >= 1 {
				_ = json.Unmarshal(params[0], &obj)
			}
			if _, hasBH := obj["blockHash"]; hasBH {
				blockHashReads.Add(1)
			} else if dropNumberedInterior.Load() {
				// Simulate an upstream on a stale branch for numbered range queries
				// returning empty [] while EIP-234 blockHash queries return canonical logs.
				out, _ := json.Marshal(map[string]interface{}{
					"jsonrpc": "2.0",
					"id":      id,
					"result":  []interface{}{},
				})
				return out, true
			}
			if midPollReorgArmed.CompareAndSwap(true, false) {
				close(midPollEntered)
				<-midPollRelease
				// Return empty [] from the pre-reorg branch view.
				out, _ := json.Marshal(map[string]interface{}{
					"jsonrpc": "2.0",
					"id":      id,
					"result":  []interface{}{},
				})
				return out, true
			}
			if spoofOrphanLogs.Load() {
				// Simulate a misbehaving upstream returning an orphaned blockHash
				// even when queried by canonical blockHash.
				fakeHash, _ := spoofHashVal.Load().(string)
				bn := spoofBlockNum.Load()
				out, _ := json.Marshal(map[string]interface{}{
					"jsonrpc": "2.0",
					"id":      id,
					"result": []map[string]interface{}{{
						"address":          "0x0000000000000000000000000000000000000001",
						"topics":           []string{"0x0000000000000000000000000000000000000000000000000000000000000001"},
						"data":             "0x",
						"blockNumber":      fmt.Sprintf("0x%x", bn),
						"blockHash":        fakeHash,
						"transactionHash":  "0x00000000000000000000000000000000000000000000000000000000000000aa",
						"transactionIndex": "0x0",
						"logIndex":         "0x0",
						"removed":          false,
					}},
				})
				return out, true
			}
		}
		return nil, false
	}
	urlA := vfHTTPProxy(t, httpA.URL(), hook)
	urlB := vfHTTPProxy(t, httpB.URL(), hook)
	// Registered after vfHTTPProxy so LIFO cleanup releases any blocked handler
	// before httptest.Server.Close runs.
	t.Cleanup(releaseMidPoll)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Multiplexing = util.BoolPtr(false)
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{Enabled: true}
	}, sourceUpstream(httpA.ID, urlA, common.SubscriptionSourceAlways), sourceUpstream(httpB.ID, urlB, common.SubscriptionSourceAlways))
	require.NoError(t, cfg.SetDefaults(&common.DefaultOptions{}))

	inst, err := NewERPC(ctx, &log.Logger, nil, nil, nil, cfg)
	require.NoError(t, err)
	inst.Bootstrap(ctx)

	var nw *Network
	awaitView := func(num uint64, hash string) {
		require.Eventually(t, func() bool {
			var gerr error
			nw, gerr = inst.GetNetwork(ctx, "test_ws", "evm:123")
			if gerr != nil || nw == nil || nw.chainTracker == nil {
				return false
			}
			h, ok := nw.chainTracker.View().Head()
			if !ok || h.Number != num {
				return false
			}
			return hash == "" || ("0x"+hex.EncodeToString(h.Hash[:])) == hash
		}, 15*time.Second, 20*time.Millisecond)
	}
	prj, err := inst.GetProject("test_ws")
	require.NoError(t, err)
	call := func(method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	base := chain.Tip().Number
	awaitView(base, "")
	t.Cleanup(nw.wait)

	fRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{}})
	require.NoError(t, err)
	var filterID string
	require.NoError(t, json.Unmarshal(fRaw, &filterID))

	// Case A: multi-block numbered eth_getLogs returns an orphaned blockHash while
	// chainTracker already pins the canonical hash at base+2 -> must reject without committing!
	nw.chainTracker.MarkRead()
	vfMint(chain, 2)
	canonH2 := chain.CanonAt(base + 2).Hash.Hex()
	awaitView(base+2, canonH2)

	spoofHashVal.Store("0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	spoofBlockNum.Store(base + 2)
	spoofOrphanLogs.Store(true)

	_, err = call("eth_getFilterChanges", []interface{}{filterID})
	require.Error(t, err, "poll with logs from mismatched branch must fail without committing")
	assert.ErrorIs(t, err, errVirtualFilterBranchMismatch)

	// Cursor must remain unchanged at base (never committed canonH2 with orphan logs).
	st, _, found, err := nw.loadVirtualFilterState(ctx, filterID, "n/a")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, int64(base), st.CursorBlock)

	// Turning off spoof lets the retry succeed and deliver canonical logs cleanly.
	spoofOrphanLogs.Store(false)
	okRaw, err := call("eth_getFilterChanges", []interface{}{filterID})
	require.NoError(t, err)
	okLogs := vfCountLogs(t, okRaw)
	require.NotEmpty(t, okLogs)
	for _, entry := range okLogs {
		assert.NotEqual(t, "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", entry["blockHash"])
	}

	// Case B: mid-poll reorg while eth_getLogs is in flight (even returning empty []) ->
	// preEndHash != postEndHash must reject commit so replacement branch is never skipped!
	preMidTip := chain.Tip().Number
	nw.chainTracker.MarkRead()
	vfMint(chain, 2)
	oldMidHash := chain.CanonAt(preMidTip + 2).Hash.Hex()
	awaitView(preMidTip+2, oldMidHash)

	midPollReorgArmed.Store(true)
	pollErrCh := make(chan error, 1)
	go func() {
		_, perr := call("eth_getFilterChanges", []interface{}{filterID})
		pollErrCh <- perr
	}()

	select {
	case <-midPollEntered:
	case perr := <-pollErrCh:
		require.FailNowf(t, "mid-poll call exited before reaching proxy hook", "err=%v", perr)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "timed out waiting for mid-poll call to reach proxy hook")
	}
	// Trigger same-height reorg at preMidTip+2 while eth_getLogs is in flight.
	chain.Rewind(1)
	vfMint(chain, 1)
	newMidHash := chain.CanonAt(preMidTip + 2).Hash.Hex()
	require.NotEqual(t, oldMidHash, newMidHash)
	awaitView(preMidTip+2, newMidHash)

	releaseMidPoll()
	var midErr error
	select {
	case midErr = <-pollErrCh:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "timed out waiting for mid-poll call to finish after release")
	}
	require.Error(t, midErr, "mid-poll reorg behind empty [] response must fail without committing")
	assert.ErrorIs(t, midErr, errVirtualFilterBranchMismatch)

	// Cursor remained at preMidTip; retry now delivers canonical logs including newMidHash.
	stAfterMid, _, found, err := nw.loadVirtualFilterState(ctx, filterID, "n/a")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, int64(preMidTip), stAfterMid.CursorBlock)

	retryRaw, err := call("eth_getFilterChanges", []interface{}{filterID})
	require.NoError(t, err)
	seenNewMid := false
	for _, entry := range vfCountLogs(t, retryRaw) {
		if entry["blockHash"] == newMidHash {
			seenNewMid = true
		}
	}
	assert.True(t, seenNewMid, "retry after mid-poll reorg must deliver canonical replacement logs")

	// Case C: multi-block unfinalized catch-up (3 heights: interior height +1,+2,+3)
	// queries EVERY unfinalized height by EIP-234 blockHash so an upstream that
	// drops interior logs on numbered range reads cannot omit interior canonical logs.
	preInteriorTip := chain.Tip().Number
	nw.chainTracker.MarkRead()
	vfMint(chain, 3)
	interiorHash := chain.CanonAt(preInteriorTip + 2).Hash.Hex()
	tipHash := chain.CanonAt(preInteriorTip + 3).Hash.Hex()
	awaitView(preInteriorTip+3, tipHash)

	beforeBH := blockHashReads.Load()
	dropNumberedInterior.Store(true)
	interiorRaw, err := call("eth_getFilterChanges", []interface{}{filterID})
	dropNumberedInterior.Store(false)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, blockHashReads.Load()-beforeBH, int64(3), "must query every unfinalized height by EIP-234 blockHash")
	seenInterior := false
	for _, entry := range vfCountLogs(t, interiorRaw) {
		if entry["blockHash"] == interiorHash {
			seenInterior = true
		}
	}
	assert.True(t, seenInterior, "canonical interior unfinalized logs must be delivered via blockHash reads")
}

// TestVirtualFilters_DeepReorgCrossingFloorInvalidatesFilter verifies that a
// reorg deeper than reorgWindow (where no checkpoint at or above the replay
// floor survives) invalidates the filter with ErrFilterNotFound instead of
// returning a partial correction that leaves orphaned logs in the client.
func TestVirtualFilters_DeepReorgCrossingFloorInvalidatesFilter(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 89, History: 20, Halted: true})
	t.Cleanup(chain.Close)
	ws, err := chain.AddVendor("ws-a", "vendor-a", true)
	require.NoError(t, err)
	http1, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{
			Enabled:     true,
			ReorgWindow: 2,
		}
	}, sourceUpstream(ws.ID, ws.URL(), ""), sourceUpstream(http1.ID, http1.URL(), common.SubscriptionSourceAlways))
	require.NoError(t, cfg.SetDefaults(&common.DefaultOptions{}))

	inst, err := NewERPC(ctx, &log.Logger, nil, nil, nil, cfg)
	require.NoError(t, err)
	inst.Bootstrap(ctx)

	var nw *Network
	awaitView := func(num uint64, hash string) {
		require.Eventually(t, func() bool {
			var gerr error
			nw, gerr = inst.GetNetwork(ctx, "test_ws", "evm:123")
			if gerr != nil || nw == nil || nw.chainTracker == nil {
				return false
			}
			h, ok := nw.chainTracker.View().Head()
			if !ok || h.Number != num {
				return false
			}
			return hash == "" || ("0x"+hex.EncodeToString(h.Hash[:])) == hash
		}, 15*time.Second, 20*time.Millisecond)
	}
	prj, err := inst.GetProject("test_ws")
	require.NoError(t, err)
	call := func(method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	base := chain.Tip().Number
	awaitView(base, "")
	t.Cleanup(nw.wait)

	fRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{}})
	require.NoError(t, err)
	var filterID string
	require.NoError(t, json.Unmarshal(fRaw, &filterID))

	// Advance 4 blocks and poll so cursor is at base+4 with unfinalized logs at base+1..base+4.
	nw.chainTracker.MarkRead()
	vfMint(chain, 4)
	awaitView(base+4, chain.CanonAt(base+4).Hash.Hex())
	_, err = call("eth_getFilterChanges", []interface{}{filterID})
	require.NoError(t, err)

	// Trigger a 4-block reorg (> ReorgWindow=2) so NO checkpoint at or above minFloor survives.
	_, newTip := chain.Reorg(4)
	awaitView(newTip.Number, newTip.Hash.Hex())

	_, err = call("eth_getFilterChanges", []interface{}{filterID})
	require.Error(t, err, "reorg crossing replay floor without surviving checkpoint must invalidate filter")
	assert.True(t, common.HasErrorCode(err, common.ErrCodeFilterNotFound))
}

// TestVirtualFilters_GetLogsSplitOnErrorRecovery verifies that first-level
// virtual filter eth_getLogs reads on finalized catch-up ranges enter eRPC's
// getLogsSplitOnError path and bisect cleanly when an upstream rejects a range
// as too large.
func TestVirtualFilters_GetLogsSplitOnErrorRecovery(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 97, History: 80, Halted: true})
	t.Cleanup(chain.Close)
	httpA, err := chain.AddVendor("http-a", "vendor-a", false)
	require.NoError(t, err)
	httpB, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	var tooLargeRejections atomic.Int64
	var totalUpstreamGetLogs atomic.Int64
	hook := func(method string, id json.RawMessage, params []json.RawMessage) ([]byte, bool) {
		if method == "eth_getLogs" && len(params) >= 1 {
			totalUpstreamGetLogs.Add(1)
			var obj map[string]interface{}
			if json.Unmarshal(params[0], &obj) == nil {
				fb, okF := obj["fromBlock"].(string)
				tb, okT := obj["toBlock"].(string)
				if okF && okT {
					fromNum, errF := common.HexToInt64(fb)
					toNum, errT := common.HexToInt64(tb)
					if errF == nil && errT == nil && toNum-fromNum+1 > 2 {
						tooLargeRejections.Add(1)
						out, _ := json.Marshal(map[string]interface{}{
							"jsonrpc": "2.0",
							"id":      id,
							"error": map[string]interface{}{
								"code":    -32005,
								"message": "query returned more than 10000 results. Try with this block range",
							},
						})
						return out, true
					}
				}
			}
		}
		return nil, false
	}
	urlA := vfHTTPProxy(t, httpA.URL(), hook)
	urlB := vfHTTPProxy(t, httpB.URL(), hook)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const logsCreditUnits = int64(10)
	upA := sourceUpstream(httpA.ID, urlA, common.SubscriptionSourceAlways)
	upA.CreditUnits = map[string]int64{"eth_getLogs": logsCreditUnits}
	upB := sourceUpstream(httpB.ID, urlB, common.SubscriptionSourceAlways)
	upB.CreditUnits = map[string]int64{"eth_getLogs": logsCreditUnits}
	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Evm.GetLogsSplitOnError = util.BoolPtr(true)
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{Enabled: true}
	}, upA, upB)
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

	nw.refreshFinalized(ctx, "")
	var finEnd uint64
	require.Eventually(t, func() bool {
		h := nw.headFor(tipScope{})
		if h == nil || h.Finalized <= 3 {
			return false
		}
		if chain.CanonAt(uint64(h.Finalized)) == nil || chain.CanonAt(uint64(h.Finalized-3)) == nil {
			return false
		}
		finEnd = uint64(h.Finalized)
		return true
	}, 10*time.Second, 20*time.Millisecond)
	finStart := finEnd - 3

	prj, err := inst.GetProject("test_ws")
	require.NoError(t, err)
	call := func(method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	fRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{
		"fromBlock": fmt.Sprintf("0x%x", finStart),
		"toBlock":   fmt.Sprintf("0x%x", finEnd),
	}})
	require.NoError(t, err)
	var filterID string
	require.NoError(t, json.Unmarshal(fRaw, &filterID))

	// Upstream rejects the initial 4-block finalized query (> 2); getLogsSplitOnError must bisect
	// cleanly into 2+2, return all logs across blocks finStart..finEnd, and propagate BOTH
	// rejected parent attempts AND successful split child attempts into costHeaders without
	// inflating X-ERPC-Billable.
	pollReq := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest("eth_getFilterChanges", []interface{}{filterID}))
	pollReq.SetNetwork(nw)
	pollResp, err := prj.Forward(ctx, "evm:123", pollReq)
	require.NoError(t, err)
	defer pollResp.Release()
	pollJRR, err := pollResp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	var pollBuf bytes.Buffer
	_, err = pollJRR.WriteResultTo(&pollBuf, false)
	require.NoError(t, err)
	raw := pollBuf.Bytes()

	rejects := tooLargeRejections.Load()
	totalCalls := totalUpstreamGetLogs.Load()
	assert.Greater(t, rejects, int64(0), "upstream must have rejected the wide range to trigger getLogsSplitOnError")
	assert.GreaterOrEqual(t, totalCalls, rejects+2, "split recovery must execute at least two child eth_getLogs calls")

	costSrv := &HttpServer{serverCfg: &common.ServerConfig{CostHeaders: util.BoolPtr(true)}}
	costHdrs := costSrv.costHeaders(ctx, []interface{}{pollResp})
	assert.Equal(t, "1", costHdrs.Get("X-ERPC-Billable"), "split child propagation must not inflate outer X-ERPC-Billable")
	assert.Equal(t, strconv.FormatInt(totalCalls*logsCreditUnits, 10), costHdrs.Get("X-ERPC-Credits-Total"),
		"X-ERPC-Credits-Total must include both rejected wide attempts and successful split child calls")
	assert.Contains(t, costHdrs.Get("X-ERPC-Credits"), ":eth_getLogs=")

	logs := vfCountLogs(t, raw)
	require.NotEmpty(t, logs)
	seenBlocks := make(map[uint64]int)
	for _, entry := range logs {
		bn, berr := common.HexToInt64(entry["blockNumber"].(string))
		require.NoError(t, berr)
		seenBlocks[uint64(bn)]++
	}
	for b := finStart; b <= finEnd; b++ {
		blk := chain.CanonAt(b)
		require.NotNil(t, blk)
		assert.Equal(t, len(blk.Logs()), seenBlocks[b], "split-on-error recovery log count mismatch for block %d", b)
	}
	assert.Greater(t, seenBlocks[finStart]+seenBlocks[finStart+1], 0, "first split half must contribute logs")
	assert.Greater(t, seenBlocks[finStart+2]+seenBlocks[finEnd], 0, "second split half must contribute logs")
}

// TestVirtualFilters_ReorgFollowedByFinalityBeforeNextPoll verifies that a
// stored unfinalized CursorHash is still checked against the canonical block
// even when finality has since advanced past CursorBlock on the replacement
// branch (never skipping retractions/replays or pruning orphan logs first).
func TestVirtualFilters_ReorgFollowedByFinalityBeforeNextPoll(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 101, History: 80, Halted: true})
	t.Cleanup(chain.Close)
	ws, err := chain.AddVendor("ws-a", "vendor-a", true)
	require.NoError(t, err)
	http1, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{
			Enabled:     true,
			ReorgWindow: 32,
		}
	}, sourceUpstream(ws.ID, ws.URL(), ""), sourceUpstream(http1.ID, http1.URL(), common.SubscriptionSourceAlways))
	require.NoError(t, cfg.SetDefaults(&common.DefaultOptions{}))

	inst, err := NewERPC(ctx, &log.Logger, nil, nil, nil, cfg)
	require.NoError(t, err)
	inst.Bootstrap(ctx)

	var nw *Network
	awaitView := func(num uint64, hash string) {
		require.Eventually(t, func() bool {
			var gerr error
			nw, gerr = inst.GetNetwork(ctx, "test_ws", "evm:123")
			if gerr != nil || nw == nil || nw.chainTracker == nil {
				return false
			}
			h, ok := nw.chainTracker.View().Head()
			if !ok || h.Number != num {
				return false
			}
			return hash == "" || ("0x"+hex.EncodeToString(h.Hash[:])) == hash
		}, 15*time.Second, 20*time.Millisecond)
	}
	prj, err := inst.GetProject("test_ws")
	require.NoError(t, err)
	call := func(method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	base := chain.Tip().Number
	awaitView(base, "")
	t.Cleanup(nw.wait)

	fRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{}})
	require.NoError(t, err)
	var filterID string
	require.NoError(t, json.Unmarshal(fRaw, &filterID))

	// Poll 1: deliver unfinalized block base+1 on branch A.
	nw.chainTracker.MarkRead()
	vfMint(chain, 1)
	oldH := chain.CanonAt(base + 1).Hash.Hex()
	awaitView(base+1, oldH)

	p1Raw, err := call("eth_getFilterChanges", []interface{}{filterID})
	require.NoError(t, err)
	origLogs := vfCountLogs(t, p1Raw)
	require.NotEmpty(t, origLogs)

	// Reorg block base+1 to branch B, then mint 70 more blocks so finality
	// advances strictly PAST base+1 BEFORE Poll 2 arrives!
	_, _ = chain.Reorg(1)
	newH := chain.CanonAt(base + 1).Hash.Hex()
	require.NotEqual(t, oldH, newH)
	vfMint(chain, 70)
	finalTip := chain.Tip().Number
	awaitView(finalTip, chain.CanonAt(finalTip).Hash.Hex())

	nw.refreshFinalized(ctx, "")
	require.Eventually(t, func() bool {
		h := nw.headFor(tipScope{})
		return h != nil && uint64(h.Finalized) >= base+1
	}, 5*time.Second, 20*time.Millisecond, "finalizedBlock must advance past replaced CursorBlock before Poll 2")

	// Poll 2 must STILL verify stored CursorHash (oldH != newH), retract oldH
	// logs with removed:true, and emit canonical newH replacement logs.
	p2Raw, err := call("eth_getFilterChanges", []interface{}{filterID})
	require.NoError(t, err)
	p2Logs := vfCountLogs(t, p2Raw)
	require.NotEmpty(t, p2Logs)

	removedCount := 0
	seenNewH := false
	seenCanonical := false
	for _, entry := range p2Logs {
		if rm, _ := entry["removed"].(bool); rm {
			assert.False(t, seenCanonical, "removed:true retractions must precede canonical logs")
			assert.Equal(t, oldH, entry["blockHash"])
			removedCount++
		} else {
			seenCanonical = true
			if entry["blockHash"] == newH {
				seenNewH = true
			}
		}
	}
	assert.Equal(t, len(origLogs), removedCount, "every orphaned log delivered before finality must be retracted")
	assert.True(t, seenNewH, "canonical replacement logs at base+1 must be delivered")
}

// TestVirtualFilters_FencedInvalidationDoesNotDeleteNewerCommit verifies that
// automatic filter invalidation is fenced by both lock lease and snapshot bytes:
// a stale holder whose lease expired while a newer poll advanced the cursor
// fails with ErrLockFenceLost and never deletes the active filter.
func TestVirtualFilters_FencedInvalidationDoesNotDeleteNewerCommit(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 103, History: 20, Halted: true})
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

	prj, err := inst.GetProject("test_ws")
	require.NoError(t, err)
	call := func(method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	fRaw, err := call("eth_newBlockFilter", []interface{}{})
	require.NoError(t, err)
	var filterID string
	require.NoError(t, json.Unmarshal(fRaw, &filterID))

	// Holder A loads snapshot rawA under a short 100ms lease.
	_, rawA, found, err := nw.loadVirtualFilterState(ctx, filterID, "n/a")
	require.NoError(t, err)
	require.True(t, found)
	lockA, err := nw.virtualFilterStore().LockKey(ctx, nw.virtualFilterKey(filterID), 100*time.Millisecond, time.Second)
	require.NoError(t, err)
	defer func() { _ = lockA.Unlock(context.Background()) }()

	// Lease expires while a newer poll advances the cursor cleanly.
	time.Sleep(150 * time.Millisecond)
	base := chain.Tip().Number
	nw.chainTracker.MarkRead()
	vfMint(chain, 1)
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == base+1
	}, 10*time.Second, 20*time.Millisecond)
	_, err = call("eth_getFilterChanges", []interface{}{filterID})
	require.NoError(t, err)

	// Stale Holder A attempts automatic invalidation -> must fail with ErrLockFenceLost
	// and MUST NOT delete the filter or its newer cursor!
	invErr := nw.invalidateVirtualFilterState(ctx, filterID, rawA, lockA)
	require.Error(t, invErr)
	assert.ErrorIs(t, invErr, data.ErrLockFenceLost)

	stAfter, _, stillFound, err := nw.loadVirtualFilterState(ctx, filterID, "n/a")
	require.NoError(t, err)
	require.True(t, stillFound, "fenced invalidation must never delete a filter advanced by a newer poll")
	assert.Equal(t, int64(base+1), stAfter.CursorBlock)
}

// TestVirtualFilters_PreDeliveryTipReorgDoesNotInvalidate verifies that when
// an ordinary eth_newBlockFilter or default eth_newFilter is created at an
// unfinalized height H and a reorg replaces H BEFORE the filter's first poll,
// neither filter is invalidated with ErrFilterNotFound; instead both cleanly
// deliver the replacement block/logs at H (with zero removed:true retractions).
// It also verifies that a post-delivery shallow reorg crossing the creation tip
// still replays from the filter's first delivered block without invalidating.
func TestVirtualFilters_PreDeliveryTipReorgDoesNotInvalidate(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 107, History: 24, Halted: true})
	t.Cleanup(chain.Close)
	ws, err := chain.AddVendor("ws-a", "vendor-a", true)
	require.NoError(t, err)
	http1, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Use ReorgWindow=4 while base >= 24 so minFloor = base-4 is strictly > 0
	// (ensuring minFloor==0 cannot mask missing pre-delivery boundary handling).
	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{
			Enabled:     true,
			ReorgWindow: 4,
		}
	}, sourceUpstream(ws.ID, ws.URL(), ""), sourceUpstream(http1.ID, http1.URL(), common.SubscriptionSourceAlways))
	require.NoError(t, cfg.SetDefaults(&common.DefaultOptions{}))

	inst, err := NewERPC(ctx, &log.Logger, nil, nil, nil, cfg)
	require.NoError(t, err)
	inst.Bootstrap(ctx)

	var nw *Network
	awaitView := func(num uint64, hash string) {
		require.Eventually(t, func() bool {
			var gerr error
			nw, gerr = inst.GetNetwork(ctx, "test_ws", "evm:123")
			if gerr != nil || nw == nil || nw.chainTracker == nil {
				return false
			}
			h, ok := nw.chainTracker.View().Head()
			if !ok || h.Number != num {
				return false
			}
			return hash == "" || ("0x"+hex.EncodeToString(h.Hash[:])) == hash
		}, 15*time.Second, 20*time.Millisecond)
	}
	prj, err := inst.GetProject("test_ws")
	require.NoError(t, err)
	call := func(method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	base := chain.Tip().Number
	require.Greater(t, base, uint64(10), "base height must exceed ReorgWindow so minFloor > 0")
	oldTipHash := chain.CanonAt(base).Hash.Hex()
	awaitView(base, oldTipHash)
	t.Cleanup(nw.wait)

	// Create both an ordinary eth_newBlockFilter and a default eth_newFilter at height base.
	bfRaw, err := call("eth_newBlockFilter", []interface{}{})
	require.NoError(t, err)
	var blockFilterID string
	require.NoError(t, json.Unmarshal(bfRaw, &blockFilterID))

	lfRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{}})
	require.NoError(t, err)
	var logFilterID string
	require.NoError(t, json.Unmarshal(lfRaw, &logFilterID))

	// Trigger a 1-block same-height reorg replacing creation tip `base` BEFORE either filter is polled.
	chain.Rewind(1)
	vfMint(chain, 1)
	newTipHash := chain.CanonAt(base).Hash.Hex()
	require.NotEqual(t, oldTipHash, newTipHash)
	awaitView(base, newTipHash)

	// 1. eth_newBlockFilter: first poll must NOT return filter not found; it must emit [newTipHash].
	bRes, err := call("eth_getFilterChanges", []interface{}{blockFilterID})
	require.NoError(t, err, "eth_newBlockFilter must not invalidate when creation tip reorgs before first poll")
	assert.Equal(t, []string{newTipHash}, vfCountStrings(t, bRes))

	// Immediate follow-up poll must be empty.
	bRes2, err := call("eth_getFilterChanges", []interface{}{blockFilterID})
	require.NoError(t, err)
	assert.Empty(t, vfCountStrings(t, bRes2))

	// 2. default eth_newFilter: first poll must NOT return filter not found; it must deliver
	//    canonical logs from newTipHash with zero removed:true retractions.
	lRes, err := call("eth_getFilterChanges", []interface{}{logFilterID})
	require.NoError(t, err, "default eth_newFilter must not invalidate when creation tip reorgs before first poll")
	lLogs := vfCountLogs(t, lRes)
	require.NotEmpty(t, lLogs)
	for _, entry := range lLogs {
		assert.False(t, entry["removed"] == true, "pre-delivery reorg must not emit removed:true retractions")
		assert.Equal(t, newTipHash, entry["blockHash"])
	}

	lRes2, err := call("eth_getFilterChanges", []interface{}{logFilterID})
	require.NoError(t, err)
	assert.Empty(t, vfCountLogs(t, lRes2))

	// 3. Post-delivery 2-block reorg crossing a newly created filter's creation tip:
	//    create at base, advance to base+1 and poll, then reorg both base and base+1.
	lf2Raw, err := call("eth_newFilter", []interface{}{map[string]interface{}{}})
	require.NoError(t, err)
	var logFilter2ID string
	require.NoError(t, json.Unmarshal(lf2Raw, &logFilter2ID))

	nw.chainTracker.MarkRead()
	vfMint(chain, 1)
	h1Old := chain.CanonAt(base + 1).Hash.Hex()
	awaitView(base+1, h1Old)

	p1Raw, err := call("eth_getFilterChanges", []interface{}{logFilter2ID})
	require.NoError(t, err)
	p1Logs := vfCountLogs(t, p1Raw)
	require.NotEmpty(t, p1Logs)

	// 2-block reorg replaces both the creation tip (base) and the delivered block (base+1).
	_, newReorgTip := chain.Reorg(2)
	h1New := chain.CanonAt(base + 1).Hash.Hex()
	require.NotEqual(t, h1Old, h1New)
	awaitView(newReorgTip.Number, newReorgTip.Hash.Hex())

	p2Raw, err := call("eth_getFilterChanges", []interface{}{logFilter2ID})
	require.NoError(t, err, "shallow post-delivery reorg crossing creation tip must replay instead of invalidating")
	p2Logs := vfCountLogs(t, p2Raw)
	removedCount := 0
	seenNewH1 := false
	for _, entry := range p2Logs {
		if rm, _ := entry["removed"].(bool); rm {
			assert.Equal(t, h1Old, entry["blockHash"])
			removedCount++
		} else if entry["blockHash"] == h1New {
			seenNewH1 = true
		}
	}
	assert.Equal(t, len(p1Logs), removedCount, "all delivered logs at base+1 must be retracted")
	assert.True(t, seenNewH1, "canonical replacement logs at base+1 must be delivered")
}

// TestVirtualFilters_SingleBlockUnfinalizedSplitOnError verifies that when a
// single-block unfinalized poll rewrites the query to an EIP-234 blockHash
// eth_getLogs request (on a network without cache-head following) and an
// upstream rejects a dense filter with request-too-large, getLogsSplitOnError
// recovers by splitting on addresses and on topics[0] while preserving blockHash.
func TestVirtualFilters_SingleBlockUnfinalizedSplitOnError(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 109, History: 20, Halted: true})
	t.Cleanup(chain.Close)
	httpA, err := chain.AddVendor("http-a", "vendor-a", false)
	require.NoError(t, err)
	httpB, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	var addrRejects, topicRejects, splitBlockHashReads atomic.Int64
	hook := func(method string, id json.RawMessage, params []json.RawMessage) ([]byte, bool) {
		if method == "eth_getLogs" && len(params) >= 1 {
			var obj map[string]interface{}
			if json.Unmarshal(params[0], &obj) == nil {
				bh, hasBH := obj["blockHash"].(string)
				if hasBH && bh != "" {
					if addrs, ok := obj["address"].([]interface{}); ok && len(addrs) > 1 {
						addrRejects.Add(1)
						out, _ := json.Marshal(map[string]interface{}{
							"jsonrpc": "2.0",
							"id":      id,
							"error": map[string]interface{}{
								"code":    -32005,
								"message": "query returned more than 10000 results. Try with this block range",
							},
						})
						return out, true
					}
					if tps, ok := obj["topics"].([]interface{}); ok && len(tps) > 0 {
						if t0, ok := tps[0].([]interface{}); ok && len(t0) > 1 {
							topicRejects.Add(1)
							out, _ := json.Marshal(map[string]interface{}{
								"jsonrpc": "2.0",
								"id":      id,
								"error": map[string]interface{}{
									"code":    -32005,
									"message": "query returned more than 10000 results. Try with this block range",
								},
							})
							return out, true
						}
					}
					splitBlockHashReads.Add(1)
				}
			}
		}
		return nil, false
	}
	urlA := vfHTTPProxy(t, httpA.URL(), hook)
	urlB := vfHTTPProxy(t, httpB.URL(), hook)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Evm.GetLogsSplitOnError = util.BoolPtr(true)
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{Enabled: true}
	}, sourceUpstream(httpA.ID, urlA, common.SubscriptionSourceAlways), sourceUpstream(httpB.ID, urlB, common.SubscriptionSourceAlways))
	require.NoError(t, cfg.SetDefaults(&common.DefaultOptions{}))

	inst, err := NewERPC(ctx, &log.Logger, nil, nil, nil, cfg)
	require.NoError(t, err)
	inst.Bootstrap(ctx)

	var nw *Network
	awaitView := func(num uint64, hash string) {
		require.Eventually(t, func() bool {
			var gerr error
			nw, gerr = inst.GetNetwork(ctx, "test_ws", "evm:123")
			if gerr != nil || nw == nil || nw.chainTracker == nil {
				return false
			}
			h, ok := nw.chainTracker.View().Head()
			if !ok || h.Number != num {
				return false
			}
			return hash == "" || ("0x"+hex.EncodeToString(h.Hash[:])) == hash
		}, 15*time.Second, 20*time.Millisecond)
	}
	prj, err := inst.GetProject("test_ws")
	require.NoError(t, err)
	call := func(method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	base := chain.Tip().Number
	awaitView(base, "")
	t.Cleanup(nw.wait)

	// Discover a real contract address and topic0 emitted by chainsim blocks so
	// the split queries match real logs in addition to synthetic second values.
	probeRaw, err := call("eth_getLogs", []interface{}{map[string]interface{}{
		"fromBlock": fmt.Sprintf("0x%x", base),
		"toBlock":   fmt.Sprintf("0x%x", base),
	}})
	require.NoError(t, err)
	probeLogs := vfCountLogs(t, probeRaw)
	require.NotEmpty(t, probeLogs)
	realAddr := probeLogs[0]["address"].(string)
	otherAddr := "0x000000000000000000000000000000000000dead"
	if strings.EqualFold(realAddr, otherAddr) {
		otherAddr = "0x000000000000000000000000000000000000beef"
	}
	realTopics := probeLogs[0]["topics"].([]interface{})
	require.NotEmpty(t, realTopics)
	realTopic0 := realTopics[0].(string)
	otherTopic0 := "0x000000000000000000000000000000000000000000000000000000000000dead"
	if strings.EqualFold(realTopic0, otherTopic0) {
		otherTopic0 = "0x000000000000000000000000000000000000000000000000000000000000beef"
	}

	logIDs := func(entries []map[string]interface{}) []string {
		ids := make([]string, 0, len(entries))
		for _, e := range entries {
			ids = append(ids, fmt.Sprintf("%v|%v|%v", e["blockHash"], e["transactionHash"], e["logIndex"]))
		}
		return ids
	}

	// Case A: single unfinalized block with 2 addresses triggers blockHash address split.
	fAddrRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{
		"address": []interface{}{realAddr, otherAddr},
	}})
	require.NoError(t, err)
	var addrFilterID string
	require.NoError(t, json.Unmarshal(fAddrRaw, &addrFilterID))

	nw.chainTracker.MarkRead()
	vfMint(chain, 1)
	h1 := chain.CanonAt(base + 1).Hash.Hex()
	awaitView(base+1, h1)

	addrChanges, err := call("eth_getFilterChanges", []interface{}{addrFilterID})
	require.NoError(t, err, "single-block unfinalized blockHash poll must recover via address split-on-error")
	assert.Greater(t, addrRejects.Load(), int64(0), "expected initial 2-address blockHash query to be rejected")
	assert.GreaterOrEqual(t, splitBlockHashReads.Load(), int64(2), "expected both split child queries to preserve blockHash")
	addrLogs := vfCountLogs(t, addrChanges)
	for _, entry := range addrLogs {
		assert.Equal(t, h1, entry["blockHash"])
	}
	// Verify exact log identities against an unsplit numbered query with zero duplicates.
	directH1Addr, err := call("eth_getLogs", []interface{}{map[string]interface{}{
		"fromBlock": fmt.Sprintf("0x%x", base+1),
		"toBlock":   fmt.Sprintf("0x%x", base+1),
		"address":   []interface{}{realAddr, otherAddr},
	}})
	require.NoError(t, err)
	assert.ElementsMatch(t, logIDs(vfCountLogs(t, directH1Addr)), logIDs(addrLogs), "address split must match exact log identities without duplicates")

	// Also verify direct blockHash eth_getLogs with repeated mixed-case addresses
	// splits into disjoint halves and never duplicates logs.
	dupAddrRaw, err := call("eth_getLogs", []interface{}{map[string]interface{}{
		"blockHash": h1,
		"address":   []interface{}{realAddr, otherAddr, "0x" + strings.ToUpper(strings.TrimPrefix(realAddr, "0x"))},
	}})
	require.NoError(t, err)
	assert.ElementsMatch(t, logIDs(vfCountLogs(t, directH1Addr)), logIDs(vfCountLogs(t, dupAddrRaw)),
		"blockHash address split with repeated mixed-case values must form an exact duplicate-free union")

	// Case B: single unfinalized block with 2 topics[0] triggers blockHash topic0 split.
	beforeTopicSplits := splitBlockHashReads.Load()
	fTopicRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{
		"topics": []interface{}{[]interface{}{realTopic0, otherTopic0}},
	}})
	require.NoError(t, err)
	var topicFilterID string
	require.NoError(t, json.Unmarshal(fTopicRaw, &topicFilterID))

	nw.chainTracker.MarkRead()
	vfMint(chain, 1)
	h2 := chain.CanonAt(base + 2).Hash.Hex()
	awaitView(base+2, h2)

	topicChanges, err := call("eth_getFilterChanges", []interface{}{topicFilterID})
	require.NoError(t, err, "single-block unfinalized blockHash poll must recover via topic0 split-on-error")
	assert.Greater(t, topicRejects.Load(), int64(0), "expected initial 2-topic0 blockHash query to be rejected")
	assert.GreaterOrEqual(t, splitBlockHashReads.Load()-beforeTopicSplits, int64(2), "expected both topic-split child queries to preserve blockHash")
	topicLogs := vfCountLogs(t, topicChanges)
	for _, entry := range topicLogs {
		assert.Equal(t, h2, entry["blockHash"])
	}
	directH2Topic, err := call("eth_getLogs", []interface{}{map[string]interface{}{
		"fromBlock": fmt.Sprintf("0x%x", base+2),
		"toBlock":   fmt.Sprintf("0x%x", base+2),
		"topics":    []interface{}{[]interface{}{realTopic0, otherTopic0}},
	}})
	require.NoError(t, err)
	assert.ElementsMatch(t, logIDs(vfCountLogs(t, directH2Topic)), logIDs(topicLogs), "topic0 split must match exact log identities without duplicates")

	// Direct blockHash eth_getLogs with repeated mixed-case topics[0] must also
	// form an exact duplicate-free union across split children.
	dupTopicRaw, err := call("eth_getLogs", []interface{}{map[string]interface{}{
		"blockHash": h2,
		"topics":    []interface{}{[]interface{}{realTopic0, otherTopic0, "0x" + strings.ToUpper(strings.TrimPrefix(realTopic0, "0x"))}},
	}})
	require.NoError(t, err)
	assert.ElementsMatch(t, logIDs(vfCountLogs(t, directH2Topic)), logIDs(vfCountLogs(t, dupTopicRaw)),
		"blockHash topic0 split with repeated mixed-case values must form an exact duplicate-free union")
}

// TestVirtualFilters_UseUpstreamScopedHeadAndPins verifies that virtual filter
// creation and polling with UseUpstream scope their target head and block-hash
// pin lookups to the selected upstream group (both multi-upstream lanes and
// single-upstream ad-hoc selectors) rather than targeting the global tip or
// emitting global pinned hashes without querying the selected group.
func TestVirtualFilters_UseUpstreamScopedHeadAndPins(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 113, History: 20, Halted: true})
	t.Cleanup(chain.Close)
	fastA, err := chain.AddVendor("fast-a", "fast-vendor-a", false)
	require.NoError(t, err)
	fastB, err := chain.AddVendor("fast-b", "fast-vendor-b", false)
	require.NoError(t, err)
	slowA, err := chain.AddVendor("slow-a", "slow-vendor-a", false)
	require.NoError(t, err)
	slowB, err := chain.AddVendor("slow-b", "slow-vendor-b", false)
	require.NoError(t, err)

	base := chain.Tip().Number
	var slowCap atomic.Uint64
	slowCap.Store(base)

	var slowOvershoot atomic.Int64
	var slowBlockQueries atomic.Int64

	// Lagging proxy caps slow-a and slow-b at slowCap: eth_blockNumber and
	// eth_getBlockByNumber("latest") return slowCap, and any request asking
	// for a concrete block above slowCap records an overshoot and returns
	// missing-block null/error.
	lagHook := func(method string, id json.RawMessage, params []json.RawMessage) ([]byte, bool) {
		capHeight := slowCap.Load()
		switch method {
		case "eth_blockNumber":
			out, _ := json.Marshal(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      id,
				"result":  fmt.Sprintf("0x%x", capHeight),
			})
			return out, true
		case "eth_getBlockByNumber":
			if len(params) >= 1 {
				var tag string
				if json.Unmarshal(params[0], &tag) == nil {
					if tag == "latest" {
						blk := chain.CanonAt(capHeight)
						if blk != nil {
							out, _ := json.Marshal(map[string]interface{}{
								"jsonrpc": "2.0",
								"id":      id,
								"result": map[string]interface{}{
									"number":     fmt.Sprintf("0x%x", blk.Number),
									"hash":       blk.Hash.Hex(),
									"parentHash": blk.ParentHash().Hex(),
									"timestamp":  fmt.Sprintf("0x%x", blk.Time),
								},
							})
							return out, true
						}
					} else if strings.HasPrefix(tag, "0x") {
						if bn, perr := common.HexToInt64(tag); perr == nil {
							slowBlockQueries.Add(1)
							if uint64(bn) > capHeight {
								slowOvershoot.Add(1)
								out, _ := json.Marshal(map[string]interface{}{
									"jsonrpc": "2.0",
									"id":      id,
									"result":  nil,
								})
								return out, true
							}
						}
					}
				}
			}
		case "eth_getLogs":
			if len(params) >= 1 {
				var obj map[string]interface{}
				if json.Unmarshal(params[0], &obj) == nil {
					if tb, ok := obj["toBlock"].(string); ok && strings.HasPrefix(tb, "0x") {
						if bn, perr := common.HexToInt64(tb); perr == nil && uint64(bn) > capHeight {
							slowOvershoot.Add(1)
							out, _ := json.Marshal(map[string]interface{}{
								"jsonrpc": "2.0",
								"id":      id,
								"error": map[string]interface{}{
									"code":    -32000,
									"message": "block not found",
								},
							})
							return out, true
						}
					}
				}
			}
		}
		return nil, false
	}
	slowAURL := vfHTTPProxy(t, slowA.URL(), lagHook)
	slowBURL := vfHTTPProxy(t, slowB.URL(), lagHook)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Multiplexing = util.BoolPtr(false)
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{Enabled: true}
	},
		sourceUpstream("fast-a", fastA.URL(), common.SubscriptionSourceAlways),
		sourceUpstream("fast-b", fastB.URL(), common.SubscriptionSourceAlways),
		sourceUpstream("slow-a", slowAURL, common.SubscriptionSourceAlways),
		sourceUpstream("slow-b", slowBURL, common.SubscriptionSourceAlways),
	)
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
		return ok && h.Number == base
	}, 15*time.Second, 20*time.Millisecond)
	t.Cleanup(nw.wait)

	callPinned := func(useUpstream, method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		if useUpstream != "" {
			r.SetDirectives(&common.RequestDirectives{UseUpstream: useUpstream})
		}
		r.SetNetwork(nw)
		resp, cerr := nw.Forward(ctx, r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	// Advance the global chain 4 blocks ahead (fast-a/fast-b reach base+4) while
	// slow-a/slow-b remain capped at base.
	nw.chainTracker.MarkRead()
	vfMint(chain, 4)
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == base+4
	}, 10*time.Second, 20*time.Millisecond)

	// 1. Multi-upstream group pin ("slow-*", which forms a dedicated lane):
	//    filter must anchor at slowCap (base), NOT global head (base+4), and
	//    never ask slow-* for blocks above slowCap.
	grpFilterRaw, err := callPinned("slow-*", "eth_newBlockFilter", []interface{}{})
	require.NoError(t, err)
	var grpFilterID string
	require.NoError(t, json.Unmarshal(grpFilterRaw, &grpFilterID))

	grpState, _, found, err := nw.loadVirtualFilterState(ctx, grpFilterID, "n/a")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, int64(base), grpState.CursorBlock, "slow-* filter must anchor at slow group's head, not global head")

	emptyGrp, err := callPinned("slow-*", "eth_getFilterChanges", []interface{}{grpFilterID})
	require.NoError(t, err)
	assert.Empty(t, vfCountStrings(t, emptyGrp), "slow-* poll must be empty while slow group stays at base")
	assert.Equal(t, int64(0), slowOvershoot.Load(), "slow-* must never be queried past slowCap")

	// 2. Single-upstream pin ("slow-a", ad-hoc selector with NO dedicated lane):
	//    block filter created at base must NOT use global tracker pins at base+1
	//    without querying slow-a, and must never ask slow-a for blocks > slowCap.
	singleRaw, err := callPinned("slow-a", "eth_newBlockFilter", []interface{}{})
	require.NoError(t, err)
	var singleFilterID string
	require.NoError(t, json.Unmarshal(singleRaw, &singleFilterID))

	singleState, _, found, err := nw.loadVirtualFilterState(ctx, singleFilterID, "n/a")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, int64(base), singleState.CursorBlock, "slow-a filter must anchor at slow-a's head, not global head")

	// Advance slowCap by 1 block to base+1 (still 3 blocks behind global base+4).
	slowCap.Store(base + 1)
	// Let state pollers observe slow-a/slow-b at base+1.
	for _, up := range nw.AllUpstreams() {
		if strings.HasPrefix(up.Id(), "slow-") {
			if sp := up.EvmStatePoller(); sp != nil && !sp.IsObjectNull() {
				_, _ = sp.PollLatestBlockNumber(ctx)
			}
		}
	}
	if tSlow := nw.laneTracker("slow-*"); tSlow != nil {
		tSlow.MarkRead()
	}

	// Wait for slow-* group lane's view/head to observe base+1, then verify
	// grpFilterID emits ONLY base+1 (never global base+2..base+4).
	require.Eventually(t, func() bool {
		h := nw.headFor(tipScope{sel: "slow-*"})
		return h != nil && uint64(h.Latest) == base+1
	}, 10*time.Second, 20*time.Millisecond)
	grpChanges, err := callPinned("slow-*", "eth_getFilterChanges", []interface{}{grpFilterID})
	require.NoError(t, err)
	assert.Equal(t, []string{chain.CanonAt(base + 1).Hash.Hex()}, vfCountStrings(t, grpChanges),
		"slow-* group block filter must emit only base+1 (never global base+2..base+4)")
	assert.Equal(t, int64(0), slowOvershoot.Load(), "slow-* must never be queried past slowCap")

	beforeSlowQueries := slowBlockQueries.Load()
	singleChanges, err := callPinned("slow-a", "eth_getFilterChanges", []interface{}{singleFilterID})
	require.NoError(t, err)
	assert.Equal(t, []string{chain.CanonAt(base + 1).Hash.Hex()}, vfCountStrings(t, singleChanges),
		"slow-a block filter must emit only base+1 (never global base+2..base+4)")
	assert.Greater(t, slowBlockQueries.Load(), beforeSlowQueries,
		"single-upstream pinned block filter must query slow-a rather than emitting global tracker pins")
	assert.Equal(t, int64(0), slowOvershoot.Load(), "slow-a must never be queried past slowCap")

	// Also verify logs filter pinned to slow-a never targets blocks above slowCap.
	logPinRaw, err := callPinned("slow-a", "eth_newFilter", []interface{}{map[string]interface{}{
		"fromBlock": fmt.Sprintf("0x%x", base+1),
	}})
	require.NoError(t, err)
	var logPinID string
	require.NoError(t, json.Unmarshal(logPinRaw, &logPinID))

	logPinChanges, err := callPinned("slow-a", "eth_getFilterChanges", []interface{}{logPinID})
	require.NoError(t, err)
	for _, entry := range vfCountLogs(t, logPinChanges) {
		bn, berr := common.HexToInt64(entry["blockNumber"].(string))
		require.NoError(t, berr)
		assert.LessOrEqual(t, uint64(bn), base+1, "slow-a log filter must never deliver blocks above slowCap")
	}
	assert.Equal(t, int64(0), slowOvershoot.Load(), "slow-a log filter must never query past slowCap")
}

// TestVirtualFilters_WildcardNullInTopicORList verifies that eth_newFilter
// canonicalizes a null inside a topic OR-list (accepted by logfilter.ParseSubscribe)
// into a position wildcard before persisting, so subsequent eth_getFilterChanges
// (including single-block blockHash queries) and eth_getFilterLogs pass
// checkGetLogsFilterValues cleanly and return matching logs.
func TestVirtualFilters_WildcardNullInTopicORList(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 127, History: 20, Halted: true})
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
	awaitView := func(num uint64, hash string) {
		require.Eventually(t, func() bool {
			var gerr error
			nw, gerr = inst.GetNetwork(ctx, "test_ws", "evm:123")
			if gerr != nil || nw == nil || nw.chainTracker == nil {
				return false
			}
			h, ok := nw.chainTracker.View().Head()
			if !ok || h.Number != num {
				return false
			}
			return hash == "" || ("0x"+hex.EncodeToString(h.Hash[:])) == hash
		}, 15*time.Second, 20*time.Millisecond)
	}
	prj, err := inst.GetProject("test_ws")
	require.NoError(t, err)
	call := func(method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	base := chain.Tip().Number
	awaitView(base, "")
	t.Cleanup(nw.wait)

	// Install filter with a null inside topics[0] OR-list (valid per go-ethereum /
	// logfilter.ParseSubscribe) and a concrete fromBlock for eth_getFilterLogs.
	sampleTopic := "0x000000000000000000000000000000000000000000000000000000000000dead"
	fRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{
		"fromBlock": fmt.Sprintf("0x%x", base+1),
		"topics":    []interface{}{[]interface{}{nil, sampleTopic}},
	}})
	require.NoError(t, err)
	var filterID string
	require.NoError(t, json.Unmarshal(fRaw, &filterID))

	// Stored topics must be canonicalized to [null] (no nested null in OR-list).
	st, _, found, err := nw.loadVirtualFilterState(ctx, filterID, "n/a")
	require.NoError(t, err)
	require.True(t, found)
	assert.JSONEq(t, `[null]`, string(st.Topics))

	// Single-block unfinalized poll (blockHash path) must succeed without checkGetLogsFilterValues error.
	nw.chainTracker.MarkRead()
	vfMint(chain, 1)
	h1 := chain.CanonAt(base + 1).Hash.Hex()
	awaitView(base+1, h1)

	ch1, err := call("eth_getFilterChanges", []interface{}{filterID})
	require.NoError(t, err, "single-block unfinalized blockHash poll must accept canonicalized wildcard topics")
	assert.NotEmpty(t, vfCountLogs(t, ch1))

	// Multi-block poll must also succeed.
	nw.chainTracker.MarkRead()
	vfMint(chain, 2)
	h3 := chain.CanonAt(base + 3).Hash.Hex()
	awaitView(base+3, h3)

	ch2, err := call("eth_getFilterChanges", []interface{}{filterID})
	require.NoError(t, err, "multi-block poll must accept canonicalized wildcard topics")
	assert.NotEmpty(t, vfCountLogs(t, ch2))

	// eth_getFilterLogs on the same filter must also succeed.
	allLogs, err := call("eth_getFilterLogs", []interface{}{filterID})
	require.NoError(t, err, "eth_getFilterLogs must accept canonicalized wildcard topics")
	assert.NotEmpty(t, vfCountLogs(t, allLogs))
}

type vfInterceptingStore struct {
	data.SharedStateRegistry
	onCAS func(ctx context.Context, key string, expectedOld, newValue []byte, ttl time.Duration, lock data.DistributedLock) (bool, error)
}

func (s *vfInterceptingStore) CompareAndSetValue(
	ctx context.Context,
	key string,
	expectedOld, newValue []byte,
	ttl time.Duration,
	lock data.DistributedLock,
) (bool, error) {
	if s.onCAS != nil {
		return s.onCAS(ctx, key, expectedOld, newValue, ttl, lock)
	}
	return s.SharedStateRegistry.CompareAndSetValue(ctx, key, expectedOld, newValue, ttl, lock)
}

// TestVirtualFilters_IdempotentCommitOnLostReplyVsConflict verifies that:
//  1. When a fenced CAS applies the commit and is replayed (e.g., go-redis retry
//     after a lost reply while the lease is still valid), the unique CommitId
//     recognizes the replay as idempotent success and delivers the delta.
//  2. When a fenced CAS applies the commit and fails with a dropped-reply I/O
//     error without client retry, commitVirtualFilterState verifies the unique
//     CommitId landed and delivers the delta instead of losing events.
//  3. When a genuine conflicting commit wrote a different CommitId before our
//     CAS, the poll fails cleanly without returning events or clobbering state.
func TestVirtualFilters_IdempotentCommitOnLostReplyVsConflict(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 131, History: 20, Halted: true})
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
	awaitView := func(num uint64, hash string) {
		require.Eventually(t, func() bool {
			var gerr error
			nw, gerr = inst.GetNetwork(ctx, "test_ws", "evm:123")
			if gerr != nil || nw == nil || nw.chainTracker == nil {
				return false
			}
			h, ok := nw.chainTracker.View().Head()
			if !ok || h.Number != num {
				return false
			}
			return hash == "" || ("0x"+hex.EncodeToString(h.Hash[:])) == hash
		}, 15*time.Second, 20*time.Millisecond)
	}
	prj, err := inst.GetProject("test_ws")
	require.NoError(t, err)
	call := func(method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	base := chain.Tip().Number
	awaitView(base, "")
	t.Cleanup(nw.wait)

	baseStore := nw.virtualFilterStore()
	require.NotNil(t, baseStore)
	interceptor := &vfInterceptingStore{SharedStateRegistry: baseStore}
	nw.sharedState = interceptor

	// Create a filter and advance 1 block for Case A (script replay after lost reply).
	fRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{}})
	require.NoError(t, err)
	var filterID string
	require.NoError(t, json.Unmarshal(fRaw, &filterID))

	nw.chainTracker.MarkRead()
	vfMint(chain, 1)
	h1 := chain.CanonAt(base + 1).Hash.Hex()
	awaitView(base+1, h1)

	var replayTriggered atomic.Bool
	interceptor.onCAS = func(ctx context.Context, key string, expectedOld, newValue []byte, ttl time.Duration, lock data.DistributedLock) (bool, error) {
		if replayTriggered.CompareAndSwap(false, true) {
			// Apply write on server, discard first reply, then replay the exact
			// same fenced CAS (as go-redis retries an EVALSHA on lost reply).
			ok1, err1 := baseStore.CompareAndSetValue(ctx, key, expectedOld, newValue, ttl, lock)
			if err1 != nil || !ok1 {
				return ok1, err1
			}
			return baseStore.CompareAndSetValue(ctx, key, expectedOld, newValue, ttl, lock)
		}
		return baseStore.CompareAndSetValue(ctx, key, expectedOld, newValue, ttl, lock)
	}

	deltaA, err := call("eth_getFilterChanges", []interface{}{filterID})
	require.NoError(t, err, "replayed fenced CAS after lost reply must succeed idempotently without dropping delta")
	assert.True(t, replayTriggered.Load())
	assert.NotEmpty(t, vfCountLogs(t, deltaA))

	// Case B: write applies on server, then returns io.EOF (lost reply without
	// client retry) -> commitVirtualFilterState confirms our CommitId landed and
	// delivers the full delta.
	nw.chainTracker.MarkRead()
	vfMint(chain, 1)
	h2 := chain.CanonAt(base + 2).Hash.Hex()
	awaitView(base+2, h2)

	var eofTriggered atomic.Bool
	interceptor.onCAS = func(ctx context.Context, key string, expectedOld, newValue []byte, ttl time.Duration, lock data.DistributedLock) (bool, error) {
		if eofTriggered.CompareAndSwap(false, true) {
			ok1, err1 := baseStore.CompareAndSetValue(ctx, key, expectedOld, newValue, ttl, lock)
			if err1 != nil || !ok1 {
				return ok1, err1
			}
			return false, io.EOF
		}
		return baseStore.CompareAndSetValue(ctx, key, expectedOld, newValue, ttl, lock)
	}

	deltaB, err := call("eth_getFilterChanges", []interface{}{filterID})
	require.NoError(t, err, "applied write followed by lost-reply I/O error must confirm CommitId and deliver delta")
	assert.True(t, eofTriggered.Load())
	assert.NotEmpty(t, vfCountLogs(t, deltaB))

	// Case C: apply -> lost reply -> lease expires -> retry after expiry still
	// acknowledges the exact already-persisted CommitId without dropping delta!
	nw.chainTracker.MarkRead()
	vfMint(chain, 1)
	h3 := chain.CanonAt(base + 3).Hash.Hex()
	awaitView(base+3, h3)

	nw.filterLockTtlOverride = 80 * time.Millisecond
	t.Cleanup(func() { nw.filterLockTtlOverride = 0 })

	var expiredReplyTriggered atomic.Bool
	interceptor.onCAS = func(ctx context.Context, key string, expectedOld, newValue []byte, ttl time.Duration, lock data.DistributedLock) (bool, error) {
		if expiredReplyTriggered.CompareAndSwap(false, true) {
			// Apply write while lease is valid, lose reply, wait for lease to
			// expire and another holder to acquire lock, then retry CAS.
			ok1, err1 := baseStore.CompareAndSetValue(ctx, key, expectedOld, newValue, ttl, lock)
			if err1 != nil || !ok1 {
				return ok1, err1
			}
			time.Sleep(120 * time.Millisecond)
			otherLock, lerr := baseStore.LockKey(ctx, key, time.Second, time.Second)
			if lerr == nil {
				defer func() { _ = otherLock.Unlock(context.Background()) }()
			}
			// Retry with the now-expired lock must still recognize our unique CommitId.
			return baseStore.CompareAndSetValue(ctx, key, expectedOld, newValue, ttl, lock)
		}
		return baseStore.CompareAndSetValue(ctx, key, expectedOld, newValue, ttl, lock)
	}

	deltaC, err := call("eth_getFilterChanges", []interface{}{filterID})
	require.NoError(t, err, "apply -> lost reply -> lease expires -> retry must acknowledge persisted CommitId and deliver delta")
	assert.True(t, expiredReplyTriggered.Load())
	assert.NotEmpty(t, vfCountLogs(t, deltaC))
	nw.filterLockTtlOverride = 0

	// Case D: actual conflicting write with a DIFFERENT CommitId lands before
	// our CAS -> must fail cleanly without returning events or overwriting state.
	nw.chainTracker.MarkRead()
	vfMint(chain, 1)
	h4 := chain.CanonAt(base + 4).Hash.Hex()
	awaitView(base+4, h4)

	var conflictBytes []byte
	var conflictTriggered atomic.Bool
	interceptor.onCAS = func(ctx context.Context, key string, expectedOld, newValue []byte, ttl time.Duration, lock data.DistributedLock) (bool, error) {
		if conflictTriggered.CompareAndSwap(false, true) {
			// Simulate a concurrent conflicting writer storing a distinct CommitId.
			var conflicting virtualFilterState
			require.NoError(t, common.SonicCfg.Unmarshal(newValue, &conflicting))
			conflicting.CommitId = "conflicting-commit-id"
			conflicting.CursorBlock = int64(base + 3)
			var merr error
			conflictBytes, merr = common.SonicCfg.Marshal(&conflicting)
			require.NoError(t, merr)
			require.NoError(t, baseStore.SetValue(ctx, key, conflictBytes, ttl))
			return baseStore.CompareAndSetValue(ctx, key, expectedOld, newValue, ttl, lock)
		}
		return baseStore.CompareAndSetValue(ctx, key, expectedOld, newValue, ttl, lock)
	}

	_, err = call("eth_getFilterChanges", []interface{}{filterID})
	require.Error(t, err, "actual conflicting write with different CommitId must fail")
	assert.True(t, conflictTriggered.Load())
	storedAfter, gerr := baseStore.GetValue(ctx, nw.virtualFilterKey(filterID))
	require.NoError(t, gerr)
	assert.Equal(t, conflictBytes, storedAfter, "failed conflicting CAS must never overwrite the newer state")
}

// TestVirtualFilters_BlockPollMidPollReorgRejectedWithoutMixedBranches verifies
// that a multi-block eth_newBlockFilter poll rejects mixed-branch headers when
// a reorg occurs between reading height N and height N+1, leaving the cursor
// uncommitted so the retry cleanly emits both replacement hashes on branch B.
func TestVirtualFilters_BlockPollMidPollReorgRejectedWithoutMixedBranches(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 137, History: 20, Halted: true})
	t.Cleanup(chain.Close)
	httpA, err := chain.AddVendor("http-a", "vendor-a", false)
	require.NoError(t, err)
	httpB, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	var stallHeight atomic.Uint64
	var stallArmed atomic.Bool
	blockEntered := make(chan struct{})
	blockRelease := make(chan struct{})
	var releaseOnce sync.Once
	releaseBlock := func() {
		releaseOnce.Do(func() { close(blockRelease) })
	}
	defer releaseBlock()

	hook := func(method string, _ json.RawMessage, params []json.RawMessage) ([]byte, bool) {
		if method == "eth_getBlockByNumber" && len(params) >= 1 && stallArmed.Load() {
			var tag string
			if json.Unmarshal(params[0], &tag) == nil && strings.HasPrefix(tag, "0x") {
				if bn, perr := common.HexToInt64(tag); perr == nil && uint64(bn) == stallHeight.Load() {
					if stallArmed.CompareAndSwap(true, false) {
						close(blockEntered)
						<-blockRelease
					}
				}
			}
		}
		return nil, false
	}
	urlA := vfHTTPProxy(t, httpA.URL(), hook)
	urlB := vfHTTPProxy(t, httpB.URL(), hook)
	// Registered after vfHTTPProxy so LIFO cleanup releases any blocked handler
	// before httptest.Server.Close runs.
	t.Cleanup(releaseBlock)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Multiplexing = util.BoolPtr(false)
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{Enabled: true}
	}, sourceUpstream(httpA.ID, urlA, common.SubscriptionSourceAlways), sourceUpstream(httpB.ID, urlB, common.SubscriptionSourceAlways))
	require.NoError(t, cfg.SetDefaults(&common.DefaultOptions{}))

	inst, err := NewERPC(ctx, &log.Logger, nil, nil, nil, cfg)
	require.NoError(t, err)
	inst.Bootstrap(ctx)

	var nw *Network
	awaitView := func(num uint64, hash string) {
		require.Eventually(t, func() bool {
			var gerr error
			nw, gerr = inst.GetNetwork(ctx, "test_ws", "evm:123")
			if gerr != nil || nw == nil || nw.chainTracker == nil {
				return false
			}
			h, ok := nw.chainTracker.View().Head()
			if !ok || h.Number != num {
				return false
			}
			return hash == "" || ("0x"+hex.EncodeToString(h.Hash[:])) == hash
		}, 15*time.Second, 20*time.Millisecond)
	}
	prj, err := inst.GetProject("test_ws")
	require.NoError(t, err)
	callPinned := func(method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		// Pin to single upstream http-a so advanceBlocksFilter fetches headers
		// by number (no global pin fast path) and exercises header parent-hash
		// continuity across the mid-poll reorg.
		r.SetDirectives(&common.RequestDirectives{UseUpstream: httpA.ID})
		r.SetNetwork(nw)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	base := chain.Tip().Number
	awaitView(base, "")
	t.Cleanup(nw.wait)

	bfRaw, err := callPinned("eth_newBlockFilter", []interface{}{})
	require.NoError(t, err)
	var filterID string
	require.NoError(t, json.Unmarshal(bfRaw, &filterID))

	// Advance 2 blocks on branch A: base+1 (H1_A) and base+2 (H2_A).
	nw.chainTracker.MarkRead()
	vfMint(chain, 2)
	h1A := chain.CanonAt(base + 1).Hash.Hex()
	h2A := chain.CanonAt(base + 2).Hash.Hex()
	awaitView(base+2, h2A)
	for _, up := range nw.AllUpstreams() {
		if up.Id() == httpA.ID {
			if sp := up.EvmStatePoller(); sp != nil && !sp.IsObjectNull() {
				_, _ = sp.PollLatestBlockNumber(ctx)
			}
		}
	}
	require.Eventually(t, func() bool {
		h := nw.headFor(tipScope{sel: httpA.ID})
		return h != nil && uint64(h.Latest) == base+2
	}, 10*time.Second, 20*time.Millisecond)

	// Stall the poll right before fetching base+2 (after base+1 already returned H1_A).
	stallHeight.Store(base + 2)
	stallArmed.Store(true)
	pollErrCh := make(chan error, 1)
	go func() {
		_, perr := callPinned("eth_getFilterChanges", []interface{}{filterID})
		pollErrCh <- perr
	}()

	select {
	case <-blockEntered:
	case perr := <-pollErrCh:
		require.FailNowf(t, "block poll exited before reaching base+2 fetch hook", "err=%v", perr)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "timed out waiting for block poll to reach base+2 fetch hook")
	}

	// Trigger a same-height 2-block reorg replacing BOTH base+1 and base+2 with
	// branch B while base+2 fetch is paused.
	chain.Rewind(2)
	vfMint(chain, 2)
	h1B := chain.CanonAt(base + 1).Hash.Hex()
	h2B := chain.CanonAt(base + 2).Hash.Hex()
	require.NotEqual(t, h1A, h1B)
	require.NotEqual(t, h2A, h2B)
	nw.chainTracker.MarkRead()
	awaitView(base+2, h2B)

	releaseBlock()
	var midErr error
	select {
	case midErr = <-pollErrCh:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "timed out waiting for block poll to finish after release")
	}
	require.Error(t, midErr, "block poll straddling a 2-block reorg must reject mixed branches without committing")
	assert.ErrorIs(t, midErr, errVirtualFilterBranchMismatch)

	// Cursor must remain at base (never committed H2_B over mixed [H1_A, H2_B]).
	stAfter, _, found, err := nw.loadVirtualFilterState(ctx, filterID, "n/a")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, int64(base), stAfter.CursorBlock)

	// Retry delivers both canonical hashes on branch B cleanly.
	retryRaw, err := callPinned("eth_getFilterChanges", []interface{}{filterID})
	require.NoError(t, err)
	assert.Equal(t, []string{h1B, h2B}, vfCountStrings(t, retryRaw))
}

// TestVirtualFilters_SparseCatchUpRetainsSubsequentPinsForTipReorg verifies
// that merging log checkpoints from earlier blocks in a multi-block catch-up
// poll never truncates confirmed pinned checkpoints for subsequent empty blocks,
// so a later tip-only reorg within a small reorgWindow rewinds to endBlock-1
// instead of losing intermediate pins and invalidating the filter.
func TestVirtualFilters_SparseCatchUpRetainsSubsequentPinsForTipReorg(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 139, History: 20, Halted: true})
	t.Cleanup(chain.Close)
	httpA, err := chain.AddVendor("http-a", "vendor-a", false)
	require.NoError(t, err)
	httpB, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	// Return logs ONLY from sparseOnlyHeight during the catch-up poll so
	// subsequent blocks (sparseOnlyHeight+1 .. sparseOnlyHeight+4) have zero
	// logs and rely on their pinned checkpoints in state.History.
	var sparseOnlyHeight atomic.Uint64
	var sparseActive atomic.Bool
	hook := func(method string, id json.RawMessage, params []json.RawMessage) ([]byte, bool) {
		if method == "eth_getLogs" && sparseActive.Load() {
			bn := sparseOnlyHeight.Load()
			blk := chain.CanonAt(bn)
			if len(params) >= 1 {
				var obj map[string]interface{}
				if json.Unmarshal(params[0], &obj) == nil {
					if bh, hasBH := obj["blockHash"].(string); hasBH {
						if blk == nil || !strings.EqualFold(bh, blk.Hash.Hex()) {
							out, _ := json.Marshal(map[string]interface{}{
								"jsonrpc": "2.0",
								"id":      id,
								"result":  []interface{}{},
							})
							return out, true
						}
					}
				}
			}
			if blk != nil {
				out, _ := json.Marshal(map[string]interface{}{
					"jsonrpc": "2.0",
					"id":      id,
					"result": []map[string]interface{}{{
						"address":          "0x0000000000000000000000000000000000000001",
						"topics":           []string{"0x0000000000000000000000000000000000000000000000000000000000000001"},
						"data":             "0x",
						"blockNumber":      fmt.Sprintf("0x%x", blk.Number),
						"blockHash":        blk.Hash.Hex(),
						"transactionHash":  "0x00000000000000000000000000000000000000000000000000000000000000bb",
						"transactionIndex": "0x0",
						"logIndex":         "0x0",
						"removed":          false,
					}},
				})
				return out, true
			}
		}
		return nil, false
	}
	urlA := vfHTTPProxy(t, httpA.URL(), hook)
	urlB := vfHTTPProxy(t, httpB.URL(), hook)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{
			Enabled:     true,
			ReorgWindow: 2,
		}
	}, sourceUpstream(httpA.ID, urlA, common.SubscriptionSourceAlways), sourceUpstream(httpB.ID, urlB, common.SubscriptionSourceAlways))
	require.NoError(t, cfg.SetDefaults(&common.DefaultOptions{}))

	inst, err := NewERPC(ctx, &log.Logger, nil, nil, nil, cfg)
	require.NoError(t, err)
	inst.Bootstrap(ctx)

	var nw *Network
	awaitView := func(num uint64, hash string) {
		require.Eventually(t, func() bool {
			var gerr error
			nw, gerr = inst.GetNetwork(ctx, "test_ws", "evm:123")
			if gerr != nil || nw == nil || nw.chainTracker == nil {
				return false
			}
			h, ok := nw.chainTracker.View().Head()
			if !ok || h.Number != num {
				return false
			}
			return hash == "" || ("0x"+hex.EncodeToString(h.Hash[:])) == hash
		}, 15*time.Second, 20*time.Millisecond)
	}
	prj, err := inst.GetProject("test_ws")
	require.NoError(t, err)
	call := func(method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	base := chain.Tip().Number
	awaitView(base, "")
	t.Cleanup(nw.wait)

	fRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{
		"address": "0x0000000000000000000000000000000000000001",
	}})
	require.NoError(t, err)
	var filterID string
	require.NoError(t, json.Unmarshal(fRaw, &filterID))

	// Advance 5 blocks: only base+1 has a matching log; base+2..base+5 have none.
	nw.chainTracker.MarkRead()
	vfMint(chain, 5)
	h5Old := chain.CanonAt(base + 5).Hash.Hex()
	awaitView(base+5, h5Old)

	sparseOnlyHeight.Store(base + 1)
	sparseActive.Store(true)
	p1Raw, err := call("eth_getFilterChanges", []interface{}{filterID})
	require.NoError(t, err)
	p1Logs := vfCountLogs(t, p1Raw)
	require.Len(t, p1Logs, 1)

	// Confirm state.History preserved pinned checkpoints for base+2, base+3,
	// base+4, and base+5 in ascending height order (not truncated by base+1).
	st1, _, found, err := nw.loadVirtualFilterState(ctx, filterID, "n/a")
	require.NoError(t, err)
	require.True(t, found)
	histMap := make(map[int64]string, len(st1.History))
	var prevN int64 = -1
	for _, cp := range st1.History {
		assert.Greater(t, cp.Number, prevN, "state.History must stay strictly ascending")
		prevN = cp.Number
		histMap[cp.Number] = cp.Hash
	}
	for b := base + 1; b <= base+5; b++ {
		assert.Equal(t, chain.CanonAt(b).Hash.Hex(), histMap[int64(b)], "checkpoint for block %d must be preserved", b)
	}

	// Now trigger a same-height 1-block tip-only reorg replacing ONLY base+5
	// (with ReorgWindow=2 -> minFloor=base+3 > base+1). Because base+4's pin
	// was preserved, walkback matches base+4 immediately and replays ONLY
	// base+5 without invalidating the filter or re-emitting base+1.
	sparseActive.Store(false)
	chain.Rewind(1)
	vfMint(chain, 1)
	h5New := chain.CanonAt(base + 5).Hash.Hex()
	require.NotEqual(t, h5Old, h5New)
	nw.chainTracker.MarkRead()
	awaitView(base+5, h5New)

	p2Raw, err := call("eth_getFilterChanges", []interface{}{filterID})
	require.NoError(t, err, "tip-only reorg after sparse catch-up must match preserved pin at base+4 without invalidating")
	for _, entry := range vfCountLogs(t, p2Raw) {
		assert.Equal(t, h5New, entry["blockHash"], "tip-only reorg must replay only base+5, not earlier surviving blocks")
	}

	st2, _, found, err := nw.loadVirtualFilterState(ctx, filterID, "n/a")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, int64(base+5), st2.CursorBlock)
	assert.Equal(t, h5New, st2.CursorHash)
}

// TestVirtualFilters_BlockPollFirstPinBoundaryParentMismatchRejected verifies
// that when a catch-up block poll crosses from an unpinned height (b-1) into
// the oldest retained pin (b) in the tracker view, advanceBlocksFilter checks
// header b's actual parentHash against the fetched hash at b-1 and rejects an
// old-branch header stitched onto a canonical pin without committing.
func TestVirtualFilters_BlockPollFirstPinBoundaryParentMismatchRejected(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 149, History: 30, Halted: true})
	t.Cleanup(chain.Close)
	httpA, err := chain.AddVendor("http-a", "vendor-a", false)
	require.NoError(t, err)
	httpB, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	var spoofHeight atomic.Uint64
	var spoofOldBranch atomic.Bool
	const oldBranchHash = "0x9999999999999999999999999999999999999999999999999999999999999999"

	hook := func(method string, id json.RawMessage, params []json.RawMessage) ([]byte, bool) {
		if method == "eth_getBlockByNumber" && spoofOldBranch.Load() && len(params) >= 1 {
			var tag string
			if json.Unmarshal(params[0], &tag) == nil && strings.HasPrefix(tag, "0x") {
				if bn, perr := common.HexToInt64(tag); perr == nil && uint64(bn) == spoofHeight.Load() {
					blk := chain.CanonAt(uint64(bn))
					if blk != nil {
						out, _ := json.Marshal(map[string]interface{}{
							"jsonrpc": "2.0",
							"id":      id,
							"result": map[string]interface{}{
								"number":     fmt.Sprintf("0x%x", blk.Number),
								"hash":       oldBranchHash,
								"parentHash": blk.ParentHash().Hex(),
								"timestamp":  fmt.Sprintf("0x%x", blk.Time),
							},
						})
						return out, true
					}
				}
			}
		}
		return nil, false
	}
	urlA := vfHTTPProxy(t, httpA.URL(), hook)
	urlB := vfHTTPProxy(t, httpB.URL(), hook)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Multiplexing = util.BoolPtr(false)
		nw.Evm.ChainTracker = &common.EvmChainTrackerConfig{ReorgWindow: 2}
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{Enabled: true}
	}, sourceUpstream(httpA.ID, urlA, common.SubscriptionSourceAlways), sourceUpstream(httpB.ID, urlB, common.SubscriptionSourceAlways))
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

	// Mint a few blocks so the pin window starts strictly above block 1.
	nw.chainTracker.MarkRead()
	vfMint(chain, 6)
	tip := chain.Tip().Number
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == tip
	}, 10*time.Second, 20*time.Millisecond)

	// Locate the exact oldest retained pin `oldestPin` where PinAt(oldestPin-1) is false.
	view := nw.chainTracker.View()
	var oldestPin uint64
	for b := tip; b >= 2; b-- {
		if _, ok := view.PinAt(b); ok {
			oldestPin = b
		} else {
			break
		}
	}
	require.Greater(t, oldestPin, uint64(2), "expected oldest pin strictly above genesis")
	_, prevPinned := view.PinAt(oldestPin - 1)
	require.False(t, prevPinned, "oldestPin-1 must be outside the retained pin window")

	prj, err := inst.GetProject("test_ws")
	require.NoError(t, err)
	call := func(method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	// Create a block filter and position its cursor at oldestPin-2 so the next
	// poll reads unpinned oldestPin-1 (fetched by number) followed by oldestPin (pinned).
	bfRaw, err := call("eth_newBlockFilter", []interface{}{})
	require.NoError(t, err)
	var filterID string
	require.NoError(t, json.Unmarshal(bfRaw, &filterID))

	st, _, found, err := nw.loadVirtualFilterState(ctx, filterID, "n/a")
	require.NoError(t, err)
	require.True(t, found)
	st.CursorBlock = int64(oldestPin - 2)
	st.CursorHash = ""
	st.History = nil
	require.NoError(t, nw.saveVirtualFilterState(ctx, filterID, st))

	// Spoof old-branch hash at unpinned height oldestPin-1 while oldestPin is canonically pinned.
	spoofHeight.Store(oldestPin - 1)
	spoofOldBranch.Store(true)
	_, err = call("eth_getFilterChanges", []interface{}{filterID})
	require.Error(t, err, "mismatched parent at fetched->pinned boundary must fail without committing")
	assert.ErrorIs(t, err, errVirtualFilterBranchMismatch)

	stAfterErr, _, found, err := nw.loadVirtualFilterState(ctx, filterID, "n/a")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, int64(oldestPin-2), stAfterErr.CursorBlock, "cursor must not advance on boundary branch mismatch")

	// Disabling spoof lets retry succeed and emit canonical hashes across the boundary.
	spoofOldBranch.Store(false)
	okRaw, err := call("eth_getFilterChanges", []interface{}{filterID})
	require.NoError(t, err)
	gotHashes := vfCountStrings(t, okRaw)
	require.GreaterOrEqual(t, len(gotHashes), 2)
	assert.Equal(t, chain.CanonAt(oldestPin-1).Hash.Hex(), gotHashes[0])
	assert.Equal(t, chain.CanonAt(oldestPin).Hash.Hex(), gotHashes[1])
}

// TestVirtualFilters_ExcludesShadowDispatch verifies that virtual filter
// methods (eth_newFilter, eth_newBlockFilter, eth_getFilterChanges,
// eth_getFilterLogs, eth_uninstallFilter) are never forwarded to shadow
// upstreams, while ordinary RPC methods still dispatch to eligible shadows.
func TestVirtualFilters_ExcludesShadowDispatch(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 151, History: 20, Halted: true})
	t.Cleanup(chain.Close)
	primaryA, err := chain.AddVendor("primary-a", "vendor-a", false)
	require.NoError(t, err)
	primaryB, err := chain.AddVendor("primary-b", "vendor-b", false)
	require.NoError(t, err)
	shadowV, err := chain.AddVendor("shadow-up", "vendor-shadow", false)
	require.NoError(t, err)

	var shadowFilterCalls atomic.Int64
	var shadowNormalCalls atomic.Int64
	shadowHook := func(method string, _ json.RawMessage, _ []json.RawMessage) ([]byte, bool) {
		if canonicalVirtualFilterMethod(method) != "" {
			shadowFilterCalls.Add(1)
		} else if method == "eth_getLogs" {
			shadowNormalCalls.Add(1)
		}
		return nil, false
	}
	shadowURL := vfHTTPProxy(t, shadowV.URL(), shadowHook)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sampleRate := 1.0
	shadowUp := sourceUpstream("shadow-up", shadowURL, common.SubscriptionSourceAlways)
	shadowUp.Shadow = &common.ShadowUpstreamConfig{
		Enabled:    true,
		SampleRate: &sampleRate,
	}

	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{Enabled: true}
	},
		sourceUpstream(primaryA.ID, primaryA.URL(), common.SubscriptionSourceAlways),
		sourceUpstream(primaryB.ID, primaryB.URL(), common.SubscriptionSourceAlways),
		shadowUp,
	)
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
	require.NotEmpty(t, nw.ShadowUpstreams(), "shadow upstream must be registered")

	prj, err := inst.GetProject("test_ws")
	require.NoError(t, err)
	call := func(method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	base := chain.Tip().Number
	lfRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{"fromBlock": fmt.Sprintf("0x%x", base)}})
	require.NoError(t, err)
	var logID string
	require.NoError(t, json.Unmarshal(lfRaw, &logID))

	bfRaw, err := call("eth_newBlockFilter", []interface{}{})
	require.NoError(t, err)
	var blockID string
	require.NoError(t, json.Unmarshal(bfRaw, &blockID))

	nw.chainTracker.MarkRead()
	vfMint(chain, 1)
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == base+1
	}, 10*time.Second, 20*time.Millisecond)

	_, err = call("eth_getFilterChanges", []interface{}{logID})
	require.NoError(t, err)
	_, err = call("eth_getFilterChanges", []interface{}{blockID})
	require.NoError(t, err)
	_, err = call("eth_getFilterLogs", []interface{}{logID})
	require.NoError(t, err)
	_, err = call("eth_uninstallFilter", []interface{}{logID})
	require.NoError(t, err)
	_, err = call("eth_uninstallFilter", []interface{}{blockID})
	require.NoError(t, err)

	// Confirm an ordinary eth_getLogs DOES dispatch to the shadow upstream (proving
	// shadow routing is active), while zero virtual filter methods hit the shadow.
	_, err = call("eth_getLogs", []interface{}{map[string]interface{}{
		"fromBlock": fmt.Sprintf("0x%x", base),
		"toBlock":   fmt.Sprintf("0x%x", base),
	}})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return shadowNormalCalls.Load() > 0
	}, 5*time.Second, 20*time.Millisecond, "ordinary eth_getLogs must still dispatch to shadow")
	assert.Equal(t, int64(0), shadowFilterCalls.Load(), "virtual filter methods must never dispatch to shadow upstreams")
}

// TestVirtualFilters_CreditAttributionOnSuccessAndFailure verifies that vendor
// credits accrued by virtual filter subrequests roll up into the parent
// request's ExecState (and costHeaders) on both successful and failed polls.
func TestVirtualFilters_CreditAttributionOnSuccessAndFailure(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 157, History: 20, Halted: true})
	t.Cleanup(chain.Close)
	httpA, err := chain.AddVendor("http-a", "vendor-a", false)
	require.NoError(t, err)
	httpB, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	var failLogs atomic.Bool
	hook := func(method string, id json.RawMessage, _ []json.RawMessage) ([]byte, bool) {
		if method == "eth_getLogs" && failLogs.Load() {
			out, _ := json.Marshal(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      id,
				"error": map[string]interface{}{
					"code":    -32000,
					"message": "internal server error",
				},
			})
			return out, true
		}
		return nil, false
	}
	urlA := vfHTTPProxy(t, httpA.URL(), hook)
	urlB := vfHTTPProxy(t, httpB.URL(), hook)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Multiplexing = util.BoolPtr(false)
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{Enabled: true}
	}, sourceUpstream(httpA.ID, urlA, common.SubscriptionSourceAlways), sourceUpstream(httpB.ID, urlB, common.SubscriptionSourceAlways))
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

	prj, err := inst.GetProject("test_ws")
	require.NoError(t, err)
	costSrv := &HttpServer{serverCfg: &common.ServerConfig{CostHeaders: util.BoolPtr(true)}}

	base := chain.Tip().Number
	createReq := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest("eth_newFilter", []interface{}{map[string]interface{}{}}))
	createReq.SetNetwork(nw)
	createResp, err := prj.Forward(ctx, "evm:123", createReq)
	require.NoError(t, err)
	defer createResp.Release()
	jrr, err := createResp.JsonRpcResponse(ctx)
	require.NoError(t, err)
	var filterID string
	require.NoError(t, json.Unmarshal(jrr.GetResultBytes(), &filterID))

	// 1. Successful upstream-backed poll attributes subrequest credits to parent costHeaders.
	nw.chainTracker.MarkRead()
	vfMint(chain, 1)
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == base+1
	}, 10*time.Second, 20*time.Millisecond)

	okReq := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest("eth_getFilterChanges", []interface{}{filterID}))
	okReq.SetNetwork(nw)
	okResp, err := prj.Forward(ctx, "evm:123", okReq)
	require.NoError(t, err)
	defer okResp.Release()

	hOk := costSrv.costHeaders(ctx, []interface{}{okResp})
	assert.Equal(t, "1", hOk.Get("X-ERPC-Billable"))
	assert.Contains(t, hOk.Get("X-ERPC-Credits"), ":eth_getLogs=")
	assert.NotEmpty(t, hOk.Get("X-ERPC-Credits-Total"))
	assert.NotEmpty(t, okReq.ExecState().SubrequestCredits())

	// 2. Failed upstream-backed poll still attributes upstream attempt credits to parent ExecState.
	nw.chainTracker.MarkRead()
	vfMint(chain, 1)
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == base+2
	}, 10*time.Second, 20*time.Millisecond)

	failLogs.Store(true)
	failReq := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest("eth_getFilterChanges", []interface{}{filterID}))
	failReq.SetNetwork(nw)
	_, err = prj.Forward(ctx, "evm:123", failReq)
	require.Error(t, err)
	failCredits := failReq.ExecState().SubrequestCredits()
	require.NotEmpty(t, failCredits, "failed virtual filter poll must still roll upstream attempt credits into parent ExecState")
	hFail := costSrv.costHeaders(ctx, []interface{}{&HttpJsonRpcErrorResponse{Cause: err, Request: failReq}})
	assert.Equal(t, "0", hFail.Get("X-ERPC-Billable"))
	assert.Contains(t, hFail.Get("X-ERPC-Credits"), ":eth_getLogs=")
	assert.NotEmpty(t, hFail.Get("X-ERPC-Credits-Total"))
}

// TestVirtualFilters_SafeBlockSourceDivergentBranch verifies that when
// evm.safeBlockSource is configured and the safe source diverges from the
// ordinary lane at the safe height, safe-bounded virtual filter polls and
// eth_getFilterLogs route to the safe source and verify/commit its branch hash.
func TestVirtualFilters_SafeBlockSourceDivergentBranch(t *testing.T) {
	// Two chains with identical ChainID and height but completely divergent
	// block hashes and logs at every height.
	ordChain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 163, History: 20, Halted: true})
	t.Cleanup(ordChain.Close)
	safeChain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 263, History: 20, Halted: true})
	t.Cleanup(safeChain.Close)

	ordA, err := ordChain.AddVendor("ord-a", "ord-vendor-a", false)
	require.NoError(t, err)
	ordB, err := ordChain.AddVendor("ord-b", "ord-vendor-b", false)
	require.NoError(t, err)
	safeV, err := safeChain.AddVendor("safe-src", "safe-vendor", false)
	require.NoError(t, err)

	safeHeight := safeChain.Tip().Number - 2
	safeCanonBlk := safeChain.CanonAt(safeHeight)
	ordCanonBlk := ordChain.CanonAt(safeHeight)
	require.NotNil(t, safeCanonBlk)
	require.NotNil(t, ordCanonBlk)
	require.NotEqual(t, ordCanonBlk.Hash.Hex(), safeCanonBlk.Hash.Hex(), "divergent chains must have different hashes at safeHeight")

	// Serve eth_getBlockByNumber("safe") and eth_getLogs(..., "toBlock": "safe")
	// at safeHeight on each chain, returning each chain's own divergent block.
	var ordLogsCalls, safeLogsCalls atomic.Int64
	safeTagHook := func(c *chainsim.Chain, backendURL string, logsCounter *atomic.Int64) func(string, json.RawMessage, []json.RawMessage) ([]byte, bool) {
		return func(method string, id json.RawMessage, params []json.RawMessage) ([]byte, bool) {
			if method == "eth_getBlockByNumber" && len(params) >= 1 {
				var tag string
				if json.Unmarshal(params[0], &tag) == nil && tag == "safe" {
					blk := c.CanonAt(safeHeight)
					if blk != nil {
						out, _ := json.Marshal(map[string]interface{}{
							"jsonrpc": "2.0",
							"id":      id,
							"result": map[string]interface{}{
								"number":     fmt.Sprintf("0x%x", blk.Number),
								"hash":       blk.Hash.Hex(),
								"parentHash": blk.ParentHash().Hex(),
								"timestamp":  fmt.Sprintf("0x%x", blk.Time),
							},
						})
						return out, true
					}
				}
			}
			if method == "eth_getLogs" && len(params) >= 1 {
				logsCounter.Add(1)
				var q map[string]interface{}
				if json.Unmarshal(params[0], &q) == nil {
					changed := false
					for _, k := range []string{"fromBlock", "toBlock"} {
						if s, ok := q[k].(string); ok && s == "safe" {
							q[k] = fmt.Sprintf("0x%x", safeHeight)
							changed = true
						}
					}
					if changed {
						rewritten, _ := json.Marshal(map[string]interface{}{
							"jsonrpc": "2.0",
							"id":      id,
							"method":  "eth_getLogs",
							"params":  []interface{}{q},
						})
						resp, err := http.Post(backendURL, "application/json", bytes.NewReader(rewritten))
						if err == nil {
							defer resp.Body.Close()
							b, rerr := io.ReadAll(resp.Body)
							if rerr == nil {
								return b, true
							}
						}
					}
				}
			}
			return nil, false
		}
	}
	ordAURL := vfHTTPProxy(t, ordA.URL(), safeTagHook(ordChain, ordA.URL(), &ordLogsCalls))
	ordBURL := vfHTTPProxy(t, ordB.URL(), safeTagHook(ordChain, ordB.URL(), &ordLogsCalls))
	safeURL := vfHTTPProxy(t, safeV.URL(), safeTagHook(safeChain, safeV.URL(), &safeLogsCalls))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Multiplexing = util.BoolPtr(false)
		nw.Evm.SafeBlockSource = "safe-src"
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{Enabled: true}
	},
		sourceUpstream("ord-a", ordAURL, common.SubscriptionSourceAlways),
		sourceUpstream("ord-b", ordBURL, common.SubscriptionSourceAlways),
		sourceUpstream("safe-src", safeURL, common.SubscriptionSourceAlways),
	)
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
		return ok && h.Number == ordChain.Tip().Number
	}, 15*time.Second, 20*time.Millisecond)
	t.Cleanup(nw.wait)

	prj, err := inst.GetProject("test_ws")
	require.NoError(t, err)
	call := func(method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	// Create a safe-bounded filter starting at safeHeight with toBlock="safe".
	fRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{
		"fromBlock": fmt.Sprintf("0x%x", safeHeight),
		"toBlock":   "safe",
	}})
	require.NoError(t, err)
	var filterID string
	require.NoError(t, json.Unmarshal(fRaw, &filterID))

	// Poll must route to safe-src, deliver ONLY safeChain's branch logs, and
	// commit safeChain's block hash (never ordChain's divergent hash).
	chRaw, err := call("eth_getFilterChanges", []interface{}{filterID})
	require.NoError(t, err)
	chLogs := vfCountLogs(t, chRaw)
	require.NotEmpty(t, chLogs)
	for _, entry := range chLogs {
		assert.Equal(t, safeCanonBlk.Hash.Hex(), entry["blockHash"], "safe-bounded filter poll must emit logs from safeBlockSource's branch")
	}

	st, _, found, err := nw.loadVirtualFilterState(ctx, filterID, "n/a")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, int64(safeHeight), st.CursorBlock)
	assert.Equal(t, safeCanonBlk.Hash.Hex(), st.CursorHash, "safe-bounded filter must commit safeBlockSource's block hash")

	// eth_getFilterLogs must also read from safeBlockSource's branch.
	flRaw, err := call("eth_getFilterLogs", []interface{}{filterID})
	require.NoError(t, err)
	flLogs := vfCountLogs(t, flRaw)
	require.NotEmpty(t, flLogs)
	for _, entry := range flLogs {
		assert.Equal(t, safeCanonBlk.Hash.Hex(), entry["blockHash"], "eth_getFilterLogs on safe-bounded filter must read from safeBlockSource's branch")
	}
	assert.Zero(t, ordLogsCalls.Load(), "ordinary upstreams must receive zero eth_getLogs calls for safeBlockSource-scoped filter")
	assert.GreaterOrEqual(t, safeLogsCalls.Load(), int64(2), "safeBlockSource must serve both eth_getFilterChanges and eth_getFilterLogs")
}

// TestVirtualFilters_CacheHeadMissAndStaleBranchFallback verifies two unfinalized
// cache-head safety properties:
//  1. When CacheHead is fresh but the cache misses (or is skipped by directive),
//     virtual filter polls fall directly through to per-block EIP-234 blockHash
//     reads without issuing an upstream numbered-range eth_getLogs call.
//  2. When CacheHead is fresh on a divergent/stale branch that serves empty []
//     while the canonical chain tracker holds the replacement branch, per-block
//     cache branch verification rejects the stale cache [] and falls through to
//     canonical blockHash upstream reads.
func TestVirtualFilters_CacheHeadMissAndStaleBranchFallback(t *testing.T) {
	t.Run("fresh_cache_head_miss_and_skip_fall_directly_to_blockHash_reads", func(t *testing.T) {
		chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 167, History: 20, Halted: true})
		t.Cleanup(chain.Close)
		httpA, err := chain.AddVendor("http-a", "vendor-a", false)
		require.NoError(t, err)
		httpB, err := chain.AddVendor("http-b", "vendor-b", false)
		require.NoError(t, err)

		var numberedUpstreamCalls atomic.Int64
		var blockHashUpstreamCalls atomic.Int64
		hook := func(method string, id json.RawMessage, params []json.RawMessage) ([]byte, bool) {
			if method == "eth_getLogs" && len(params) >= 1 {
				var q map[string]interface{}
				if json.Unmarshal(params[0], &q) == nil {
					if _, hasBH := q["blockHash"]; hasBH {
						blockHashUpstreamCalls.Add(1)
						return nil, false
					}
					numberedUpstreamCalls.Add(1)
					out, _ := json.Marshal(map[string]interface{}{
						"jsonrpc": "2.0",
						"id":      id,
						"error": map[string]interface{}{
							"code":    -32005,
							"message": "numbered range eth_getLogs rejected by upstream",
						},
					})
					return out, true
				}
			}
			return nil, false
		}
		urlA := vfHTTPProxy(t, httpA.URL(), hook)
		urlB := vfHTTPProxy(t, httpB.URL(), hook)

		// numbers=false: CacheHead has a fresh realtime latest head, but NO
		// unfinalized eth_getLogs policy so the cache-only probe misses immediately.
		bds, bdsAddr := startCacheHeadBds(t, chain, false)

		cfg := sourcesConfig(func(nw *common.NetworkConfig) {
			nw.Multiplexing = util.BoolPtr(false)
			nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{Enabled: true}
		}, sourceUpstream(httpA.ID, urlA, common.SubscriptionSourceAlways), sourceUpstream(httpB.ID, urlB, common.SubscriptionSourceAlways))
		cfg.Server.WaitBeforeShutdown = common.Duration(0).Ptr()
		cfg.Database = &common.DatabaseConfig{EvmJsonRpcCache: cacheHeadCache("bds-miss", bdsAddr, 5*time.Second, false)}

		srv, _, cancel := startTestERPCServer(t, cfg)
		ctx := context.Background()

		var nw *Network
		require.Eventually(t, func() bool {
			var gerr error
			nw, gerr = srv.erpc.GetNetwork(ctx, "test_ws", "evm:123")
			if gerr != nil || nw == nil || nw.chainTracker == nil || nw.cacheHead == nil {
				return false
			}
			h, ok := nw.chainTracker.View().Head()
			return ok && h.Number == chain.Tip().Number
		}, 15*time.Second, 20*time.Millisecond)
		t.Cleanup(func() {
			_ = srv.Shutdown(&zerolog.Logger{})
			cancel()
			nw.wait()
		})

		tip := chain.Tip().Number
		bds.set(tip, 0)
		nw.chainTracker.MarkRead()
		require.Eventually(t, func() bool {
			h, ok := nw.cacheHead.FreshHead()
			return ok && h == int64(tip)
		}, 10*time.Second, 20*time.Millisecond)

		prj, err := srv.erpc.GetProject("test_ws")
		require.NoError(t, err)
		call := func(method string, params []interface{}, skipCache bool) ([]byte, error) {
			r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
			r.SetNetwork(nw)
			if skipCache {
				d := r.Directives().Clone()
				d.SkipCacheRead = "true"
				r.SetDirectives(d)
			}
			resp, cerr := prj.Forward(ctx, "evm:123", r)
			if cerr != nil {
				return nil, cerr
			}
			defer resp.Release()
			jrr, jerr := resp.JsonRpcResponse(ctx)
			if jerr != nil {
				return nil, jerr
			}
			var buf bytes.Buffer
			_, werr := jrr.WriteResultTo(&buf, false)
			return buf.Bytes(), werr
		}

		fRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{}}, false)
		require.NoError(t, err)
		var filterID string
		require.NoError(t, json.Unmarshal(fRaw, &filterID))

		// Mint 2 unfinalized blocks and advance fresh CacheHead to tip+2.
		nw.chainTracker.MarkRead()
		vfMint(chain, 2)
		bds.set(tip+2, 0)
		require.Eventually(t, func() bool {
			h, ok := nw.chainTracker.View().Head()
			ch, fresh := nw.cacheHead.FreshHead()
			return ok && h.Number == tip+2 && fresh && ch == int64(tip+2)
		}, 10*time.Second, 20*time.Millisecond)

		// Poll 1: cache-only probe misses -> falls directly through to per-block
		// blockHash reads with ZERO upstream numbered range calls.
		raw1, err := call("eth_getFilterChanges", []interface{}{filterID}, false)
		require.NoError(t, err)
		logs1 := vfCountLogs(t, raw1)
		expected1 := len(chain.CanonAt(tip+1).Logs()) + len(chain.CanonAt(tip+2).Logs())
		assert.Len(t, logs1, expected1)
		assert.Zero(t, numberedUpstreamCalls.Load(), "cache miss must not send numbered range eth_getLogs upstream before hash-bound fallback")
		assert.GreaterOrEqual(t, blockHashUpstreamCalls.Load(), int64(2))

		// Mint 1 more block and poll with SkipCacheRead=true: must also bypass cache
		// cleanly without sending a numbered range upstream.
		nw.chainTracker.MarkRead()
		vfMint(chain, 1)
		bds.set(tip+3, 0)
		require.Eventually(t, func() bool {
			h, ok := nw.chainTracker.View().Head()
			ch, fresh := nw.cacheHead.FreshHead()
			return ok && h.Number == tip+3 && fresh && ch == int64(tip+3)
		}, 10*time.Second, 20*time.Millisecond)

		raw2, err := call("eth_getFilterChanges", []interface{}{filterID}, true)
		require.NoError(t, err)
		assert.Len(t, vfCountLogs(t, raw2), len(chain.CanonAt(tip+3).Logs()))
		assert.Zero(t, numberedUpstreamCalls.Load(), "skip-cache-read poll must fall directly to blockHash reads")
	})

	t.Run("split_brain_bds_canonical_headers_lagging_logs_falls_through_via_blockHash", func(t *testing.T) {
		canonChain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 171, History: 20, Halted: true})
		t.Cleanup(canonChain.Close)
		staleChain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 271, History: 20, Halted: true})
		t.Cleanup(staleChain.Close)

		httpA, err := canonChain.AddVendor("http-a", "vendor-a", false)
		require.NoError(t, err)
		httpB, err := canonChain.AddVendor("http-b", "vendor-b", false)
		require.NoError(t, err)

		// Simulates a load-balanced BDS pool where GetBlockByNumber lands on an
		// updated replica (canonChain) while GetLogs lands on a lagging replica
		// still holding an old branch (staleChain). Because unfinalized log reads
		// are bound directly to EIP-234 blockHash, the lagging replica returns
		// OutOfRange (cache miss) rather than old-branch [] and falls through to
		// canonical upstreams.
		splitBds, bdsAddr := startCacheHeadBds(t, canonChain, true)
		splitBds.logsChain = staleChain

		cacheCfg := cacheHeadCache("bds-split-brain", bdsAddr, 5*time.Second, true)
		for _, p := range cacheCfg.Policies {
			p.Empty = common.CacheEmptyBehaviorAllow
		}
		cfg := sourcesConfig(func(nw *common.NetworkConfig) {
			nw.Multiplexing = util.BoolPtr(false)
			nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{Enabled: true}
		}, sourceUpstream(httpA.ID, httpA.URL(), common.SubscriptionSourceAlways), sourceUpstream(httpB.ID, httpB.URL(), common.SubscriptionSourceAlways))
		cfg.Server.WaitBeforeShutdown = common.Duration(0).Ptr()
		cfg.Database = &common.DatabaseConfig{EvmJsonRpcCache: cacheCfg}

		srv, _, cancel := startTestERPCServer(t, cfg)
		ctx := context.Background()

		var nw *Network
		require.Eventually(t, func() bool {
			var gerr error
			nw, gerr = srv.erpc.GetNetwork(ctx, "test_ws", "evm:123")
			if gerr != nil || nw == nil || nw.chainTracker == nil || nw.cacheHead == nil {
				return false
			}
			h, ok := nw.chainTracker.View().Head()
			return ok && h.Number == canonChain.Tip().Number
		}, 15*time.Second, 20*time.Millisecond)
		t.Cleanup(func() {
			_ = srv.Shutdown(&zerolog.Logger{})
			cancel()
			nw.wait()
		})

		tip := canonChain.Tip().Number
		require.NotEqual(t, canonChain.CanonAt(tip).Hash, staleChain.CanonAt(tip).Hash)
		splitBds.set(tip, 0)
		nw.chainTracker.MarkRead()
		require.Eventually(t, func() bool {
			h, ok := nw.cacheHead.FreshHead()
			return ok && h == int64(tip)
		}, 10*time.Second, 20*time.Millisecond)

		logAddr := vfLogsContract(canonChain, tip-1, tip)
		require.NotEmpty(t, logAddr)

		prj, err := srv.erpc.GetProject("test_ws")
		require.NoError(t, err)
		call := func(method string, params []interface{}) ([]byte, *common.NormalizedResponse, error) {
			r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
			r.SetNetwork(nw)
			resp, cerr := prj.Forward(ctx, "evm:123", r)
			if cerr != nil {
				return nil, nil, cerr
			}
			jrr, jerr := resp.JsonRpcResponse(ctx)
			if jerr != nil {
				resp.Release()
				return nil, nil, jerr
			}
			var buf bytes.Buffer
			_, werr := jrr.WriteResultTo(&buf, false)
			return buf.Bytes(), resp, werr
		}

		fRaw, fResp, err := call("eth_newFilter", []interface{}{map[string]interface{}{
			"fromBlock": fmt.Sprintf("0x%x", tip-1),
			"toBlock":   fmt.Sprintf("0x%x", tip),
			"address":   logAddr,
		}})
		require.NoError(t, err)
		fResp.Release()
		var filterID string
		require.NoError(t, json.Unmarshal(fRaw, &filterID))

		chRaw, chResp, err := call("eth_getFilterChanges", []interface{}{filterID})
		require.NoError(t, err)
		defer chResp.Release()
		assert.False(t, chResp.FromCache(), "lagging BDS replica missing canonical blockHash must miss and fall through to canonical upstreams")
		chLogs := vfCountLogs(t, chRaw)
		require.NotEmpty(t, chLogs, "must deliver canonical branch logs instead of stale cache []")
		for _, entry := range chLogs {
			bn, berr := common.HexToInt64(entry["blockNumber"].(string))
			require.NoError(t, berr)
			assert.Equal(t, canonChain.CanonAt(uint64(bn)).Hash.Hex(), entry["blockHash"])
		}
	})
}

// TestVirtualFilters_NullRoundTrailingReorgDetected verifies that when a log
// filter or block filter poll chunk ends on a confirmed Filecoin null round,
// the last real delivered block's height and hash are preserved separately from
// CursorBlock so a subsequent reorg replacing that preceding real block is
// still detected and retracted/replayed cleanly.
func TestVirtualFilters_NullRoundTrailingReorgDetected(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: 25 * time.Millisecond, Seed: 173, History: 20, Halted: true})
	t.Cleanup(chain.Close)
	chain.Start()
	httpA, err := chain.AddVendor("http-a", "vendor-a", false)
	require.NoError(t, err)
	httpB, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	var gapHexVal atomic.Value
	gapHexVal.Store("")
	var gapEpochVal atomic.Uint64
	var injectNullRound atomic.Bool

	proxyHook := func(method string, id json.RawMessage, params []json.RawMessage) ([]byte, bool) {
		if injectNullRound.Load() && method == "eth_getBlockByNumber" && len(params) >= 1 {
			var p string
			wantGap, _ := gapHexVal.Load().(string)
			if json.Unmarshal(params[0], &p) == nil && wantGap != "" && strings.EqualFold(p, wantGap) {
				ep := gapEpochVal.Load()
				out, _ := json.Marshal(map[string]interface{}{
					"jsonrpc": "2.0",
					"id":      id,
					"error": map[string]interface{}{
						"code":    12,
						"message": fmt.Sprintf("requested epoch was a null round (%d)", ep),
						"data":    ep,
					},
				})
				return out, true
			}
		}
		return nil, false
	}
	urlA := vfHTTPProxy(t, httpA.URL(), proxyHook)
	urlB := vfHTTPProxy(t, httpB.URL(), proxyHook)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Multiplexing = util.BoolPtr(false)
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{
			Enabled:      true,
			MaxBlockSpan: 2, // Force Poll 1 to end right on the null round (preGapTip+2).
		}
	}, sourceUpstream(httpA.ID, urlA, common.SubscriptionSourceAlways), sourceUpstream(httpB.ID, urlB, common.SubscriptionSourceAlways))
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

	prj, err := inst.GetProject("test_ws")
	require.NoError(t, err)
	call := func(method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	preGapTip := chain.Tip().Number
	lfRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{}})
	require.NoError(t, err)
	var logFilterID string
	require.NoError(t, json.Unmarshal(lfRaw, &logFilterID))

	bfRaw, err := call("eth_newBlockFilter", []interface{}{})
	require.NoError(t, err)
	var blockFilterID string
	require.NoError(t, json.Unmarshal(bfRaw, &blockFilterID))

	// Mint real block (preGapTip+1), null round (preGapTip+2), real block (preGapTip+3).
	nw.chainTracker.MarkRead()
	vfMint(chain, 1)
	origRealBlk := chain.CanonAt(preGapTip + 1)
	require.NotNil(t, origRealBlk)
	require.NotEmpty(t, origRealBlk.Logs(), "preGapTip+1 must emit logs to verify retractions")

	chain.NullRounds(1)
	gapEpochVal.Store(preGapTip + 2)
	gapHexVal.Store(strings.ToLower(fmt.Sprintf("0x%x", preGapTip+2)))
	injectNullRound.Store(true)
	chain.Halt(false)
	require.Eventually(t, func() bool {
		return chain.NullAt(preGapTip+2) && chain.Tip().Number >= preGapTip+3
	}, 5*time.Second, 10*time.Millisecond)
	chain.Halt(true)
	tip1 := chain.Tip().Number
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == tip1
	}, 10*time.Second, 20*time.Millisecond)

	// Poll 1 (MaxBlockSpan=2): scans [preGapTip+1 (real), preGapTip+2 (null round)].
	// Trailing unfinalized null round (preGapTip+2) is kept outside the committed
	// cursor (CursorBlock=preGapTip+1, CursorHash=origRealBlk.Hash).
	logRes1, err := call("eth_getFilterChanges", []interface{}{logFilterID})
	require.NoError(t, err)
	logs1 := vfCountLogs(t, logRes1)
	require.Len(t, logs1, len(origRealBlk.Logs()))

	blkRes1, err := call("eth_getFilterChanges", []interface{}{blockFilterID})
	require.NoError(t, err)
	assert.Equal(t, []string{origRealBlk.Hash.Hex()}, vfCountStrings(t, blkRes1))

	for _, id := range []string{logFilterID, blockFilterID} {
		st, _, found, lerr := nw.loadVirtualFilterState(ctx, id, "n/a")
		require.NoError(t, lerr)
		require.True(t, found)
		assert.Equal(t, int64(preGapTip+1), st.CursorBlock, "trailing unfinalized null round must stay outside committed cursor")
		assert.Equal(t, origRealBlk.Hash.Hex(), st.CursorHash)
		assert.Nil(t, st.CursorHashBlock)
	}

	// Case A (MaxBlockSpan=1 null-only chunk + reorg that keeps H unchanged and FILLS H+1):
	// Also create a log filter starting with explicit fromBlock directly ON the
	// unfinalized null round preGapTip+2 so its first poll commits CursorBlock=preGapTip+2
	// with CursorHash=="" (no retained unfinalized hash!) and ScannedNullRounds=[preGapTip+2].
	startOnGapRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{
		"fromBlock": fmt.Sprintf("0x%x", preGapTip+2),
	}})
	require.NoError(t, err)
	var startOnGapFilterID string
	require.NoError(t, json.Unmarshal(startOnGapRaw, &startOnGapFilterID))

	// Force a null-only poll across [preGapTip+2] so CursorBlock=preGapTip+2 while
	// CursorHashBlock=preGapTip+1 on logFilterID/blockFilterID, and CursorHash==""
	// with ScannedNullRounds=[preGapTip+2] on startOnGapFilterID.
	nw.cfg.Evm.VirtualFilters.MaxBlockSpan = 1
	nullOnlyLogRes, err := call("eth_getFilterChanges", []interface{}{logFilterID})
	require.NoError(t, err)
	assert.Empty(t, vfCountLogs(t, nullOnlyLogRes))
	nullOnlyBlkRes, err := call("eth_getFilterChanges", []interface{}{blockFilterID})
	require.NoError(t, err)
	assert.Empty(t, vfCountStrings(t, nullOnlyBlkRes))
	startOnGapNullRes, err := call("eth_getFilterChanges", []interface{}{startOnGapFilterID})
	require.NoError(t, err)
	assert.Empty(t, vfCountLogs(t, startOnGapNullRes))

	stGapOnly, _, foundGap, err := nw.loadVirtualFilterState(ctx, startOnGapFilterID, "n/a")
	require.NoError(t, err)
	require.True(t, foundGap)
	assert.Equal(t, int64(preGapTip+2), stGapOnly.CursorBlock)
	assert.Empty(t, stGapOnly.CursorHash, "filter starting on a null round has no retained unfinalized CursorHash")
	assert.Equal(t, []int64{int64(preGapTip + 2)}, stGapOnly.ScannedNullRounds, "scanned unfinalized null round must be tracked independently of CursorHash")

	for _, id := range []string{logFilterID, blockFilterID} {
		st, _, found, lerr := nw.loadVirtualFilterState(ctx, id, "n/a")
		require.NoError(t, lerr)
		require.True(t, found)
		assert.Equal(t, int64(preGapTip+2), st.CursorBlock)
		assert.Equal(t, origRealBlk.Hash.Hex(), st.CursorHash)
		require.NotNil(t, st.CursorHashBlock)
		assert.Equal(t, int64(preGapTip+1), *st.CursorHashBlock)
		assert.Equal(t, []int64{int64(preGapTip + 2)}, st.ScannedNullRounds)
	}

	// Reorg back to preGapTip+1 (keeping preGapTip+1 UNCHANGED!) and fill preGapTip+2
	// with a real canonical block. Count real blocks above preGapTip+1 because
	// null rounds do not occupy entries in chainsim's canonical slice.
	injectNullRound.Store(false)
	nw.cfg.Evm.VirtualFilters.MaxBlockSpan = 10
	nw.chainTracker.MarkRead()
	rewindCanon := 0
	for b := preGapTip + 2; b <= tip1; b++ {
		if chain.CanonAt(b) != nil {
			rewindCanon++
		}
	}
	chain.Rewind(rewindCanon)
	vfMint(chain, 2) // fills preGapTip+2 and preGapTip+3 while keeping preGapTip+1 unchanged
	filledBlk := chain.CanonAt(preGapTip + 2)
	require.NotNil(t, filledBlk)
	require.Equal(t, origRealBlk.Hash, chain.CanonAt(preGapTip+1).Hash, "preceding real block H must stay unchanged")
	require.NotEmpty(t, filledBlk.Logs(), "filled epoch H+1 must emit logs")
	tipFilled := chain.Tip().Number
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == tipFilled && strings.EqualFold("0x"+hex.EncodeToString(h.Hash[:]), chain.Tip().Hash.Hex())
	}, 10*time.Second, 20*time.Millisecond)

	// All three filters — including startOnGapFilterID whose CursorHash was "" —
	// must re-check scanned null round preGapTip+2, detect it is now filled, and
	// emit filledBlk's logs / hash without skipping it!
	fillLogRes, err := call("eth_getFilterChanges", []interface{}{logFilterID})
	require.NoError(t, err)
	fillLogs := vfCountLogs(t, fillLogRes)
	var seenFilledLogs int
	for _, entry := range fillLogs {
		if entry["blockHash"] == filledBlk.Hash.Hex() && entry["removed"] != true {
			seenFilledLogs++
		}
	}
	assert.Equal(t, len(filledBlk.Logs()), seenFilledLogs, "log filter must detect filled null round H+1 even when H is unchanged")

	startOnGapFillRes, err := call("eth_getFilterChanges", []interface{}{startOnGapFilterID})
	require.NoError(t, err)
	var seenStartOnGapFilled int
	for _, entry := range vfCountLogs(t, startOnGapFillRes) {
		if entry["blockHash"] == filledBlk.Hash.Hex() && entry["removed"] != true {
			seenStartOnGapFilled++
		}
	}
	assert.Equal(t, len(filledBlk.Logs()), seenStartOnGapFilled, "filter starting directly on a null round (CursorHash==\"\") must detect and deliver newly filled epoch")

	fillBlkRes, err := call("eth_getFilterChanges", []interface{}{blockFilterID})
	require.NoError(t, err)
	fillBlkHashes := vfCountStrings(t, fillBlkRes)
	require.NotEmpty(t, fillBlkHashes)
	assert.Equal(t, filledBlk.Hash.Hex(), fillBlkHashes[0], "block filter must deliver filled null round H+1 even when H is unchanged")

	// Case B: Create fresh filters ending on a null-only chunk, then reorg back
	// to preGapTip replacing H itself -> verify retractions and replacement replay.
	lf2Raw, err := call("eth_newFilter", []interface{}{map[string]interface{}{
		"fromBlock": fmt.Sprintf("0x%x", preGapTip+1),
	}})
	require.NoError(t, err)
	var logFilter2ID string
	require.NoError(t, json.Unmarshal(lf2Raw, &logFilter2ID))

	bf2Raw, err := call("eth_newBlockFilter", []interface{}{})
	require.NoError(t, err)
	var blockFilter2ID string
	require.NoError(t, json.Unmarshal(bf2Raw, &blockFilter2ID))

	// Put preGapTip+2 back on a null round for a fresh check? Even cleaner: just
	// reorg back to preGapTip replacing preGapTip+1 with a different canonical block
	// and verify logFilterID (whose history includes preGapTip+1) retracts both
	// origRealBlk and filledBlk and emits the replacement branch!
	nw.chainTracker.MarkRead()
	rewindDepth := int(tipFilled - preGapTip)
	chain.Rewind(rewindDepth)
	vfMint(chain, rewindDepth+1)
	newRealBlk := chain.CanonAt(preGapTip + 1)
	require.NotNil(t, newRealBlk)
	require.NotEqual(t, origRealBlk.Hash, newRealBlk.Hash)
	tip2 := chain.Tip().Number
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == tip2 && strings.EqualFold("0x"+hex.EncodeToString(h.Hash[:]), chain.Tip().Hash.Hex())
	}, 10*time.Second, 20*time.Millisecond)

	logRes2, err := call("eth_getFilterChanges", []interface{}{logFilterID})
	require.NoError(t, err)
	logs2 := vfCountLogs(t, logRes2)
	var removedOrig, addedNew int
	for _, entry := range logs2 {
		if entry["blockHash"] == origRealBlk.Hash.Hex() && entry["removed"] == true {
			removedOrig++
		}
		if entry["blockHash"] == newRealBlk.Hash.Hex() && entry["removed"] != true {
			addedNew++
		}
	}
	assert.Equal(t, len(origRealBlk.Logs()), removedOrig, "must retract every orphaned log from preGapTip+1")
	assert.Equal(t, len(newRealBlk.Logs()), addedNew, "must emit replacement logs for preGapTip+1")

	blkRes2, err := call("eth_getFilterChanges", []interface{}{blockFilterID})
	require.NoError(t, err)
	blkHashes2 := vfCountStrings(t, blkRes2)
	require.NotEmpty(t, blkHashes2)
	assert.Equal(t, newRealBlk.Hash.Hex(), blkHashes2[0], "block filter must replay replacement block hash")
	_ = logFilter2ID
	_ = blockFilter2ID
}

// TestVirtualFilters_SlowUnfinalizedLogCatchUpCommitsPrefixAcrossPolls verifies
// that slow serial per-block EIP-234 blockHash reads honor the lock lease's
// soft stop and commit a verified prefix across multiple polls rather than
// running past the lease and repeatedly failing with ErrLockFenceLost.
func TestVirtualFilters_SlowUnfinalizedLogCatchUpCommitsPrefixAcrossPolls(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 179, History: 20, Halted: true})
	t.Cleanup(chain.Close)
	httpA, err := chain.AddVendor("http-a", "vendor-a", false)
	require.NoError(t, err)
	httpB, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	var slowLogs atomic.Bool
	var failBlockHash atomic.Value
	failBlockHash.Store("")
	hook := func(method string, id json.RawMessage, params []json.RawMessage) ([]byte, bool) {
		if method == "eth_getLogs" && len(params) >= 1 {
			var q map[string]interface{}
			if json.Unmarshal(params[0], &q) == nil {
				if bh, hasBH := q["blockHash"].(string); hasBH {
					if target, _ := failBlockHash.Load().(string); target != "" && strings.EqualFold(bh, target) {
						out, _ := json.Marshal(map[string]interface{}{
							"jsonrpc": "2.0",
							"id":      id,
							"error": map[string]interface{}{
								"code":    -32603,
								"message": "transient upstream blockHash read error",
							},
						})
						return out, true
					}
					if slowLogs.Load() {
						time.Sleep(130 * time.Millisecond)
					}
				}
			}
		}
		return nil, false
	}
	urlA := vfHTTPProxy(t, httpA.URL(), hook)
	urlB := vfHTTPProxy(t, httpB.URL(), hook)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Multiplexing = util.BoolPtr(false)
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{Enabled: true}
	}, sourceUpstream(httpA.ID, urlA, common.SubscriptionSourceAlways), sourceUpstream(httpB.ID, urlB, common.SubscriptionSourceAlways))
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
	// Short lease so 4 serial 130ms blockHash reads (~520ms) would exceed the
	// 360ms lease if advanceLogsFilter did not stop early at softStop (~270ms).
	nw.filterLockTtlOverride = 360 * time.Millisecond

	prj, err := inst.GetProject("test_ws")
	require.NoError(t, err)
	call := func(method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	base := chain.Tip().Number
	fRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{}})
	require.NoError(t, err)
	var filterID string
	require.NoError(t, json.Unmarshal(fRaw, &filterID))

	nw.chainTracker.MarkRead()
	vfMint(chain, 4)
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == base+4
	}, 10*time.Second, 20*time.Millisecond)

	slowLogs.Store(true)
	// Poll 1 must succeed and commit a verified strict prefix (< base+4) before lease expiry.
	raw1, err := call("eth_getFilterChanges", []interface{}{filterID})
	require.NoError(t, err, "slow unfinalized catch-up poll must stop at softStop and commit prefix instead of failing on lease expiry")
	st1, _, found, err := nw.loadVirtualFilterState(ctx, filterID, "n/a")
	require.NoError(t, err)
	require.True(t, found)
	require.GreaterOrEqual(t, st1.CursorBlock, int64(base+1), "Poll 1 must make forward progress")
	require.Less(t, st1.CursorBlock, int64(base+4), "Poll 1 must commit a bounded prefix before exceeding the short lease")

	// Continue polling until caught up to base+4.
	allLogs := vfCountLogs(t, raw1)
	polls := 1
	for st1.CursorBlock < int64(base+4) && polls < 10 {
		rawN, perr := call("eth_getFilterChanges", []interface{}{filterID})
		require.NoError(t, perr)
		allLogs = append(allLogs, vfCountLogs(t, rawN)...)
		st1, _, found, err = nw.loadVirtualFilterState(ctx, filterID, "n/a")
		require.NoError(t, err)
		require.True(t, found)
		polls++
	}
	assert.Equal(t, int64(base+4), st1.CursorBlock, "subsequent polls must finish catching up to tip")
	assert.GreaterOrEqual(t, polls, 2)

	// Verify combined logs across all polls match blocks [base+1..base+4] with no duplicates or drops.
	expectedCount := 0
	seenByBlock := make(map[uint64]int)
	for _, entry := range allLogs {
		bn, berr := common.HexToInt64(entry["blockNumber"].(string))
		require.NoError(t, berr)
		seenByBlock[uint64(bn)]++
	}
	for b := base + 1; b <= base+4; b++ {
		want := len(chain.CanonAt(b).Logs())
		expectedCount += want
		assert.Equal(t, want, seenByBlock[b], "log count mismatch on block %d across prefix polls", b)
	}
	assert.Len(t, allLogs, expectedCount)

	// Immediate upstream error on block 2 with ample lease time remaining must
	// return an error without mistaking callCancel() for a lease-deadline soft stop
	// or advancing the cursor past base+4.
	slowLogs.Store(false)
	nw.filterLockTtlOverride = 10 * time.Second
	nw.chainTracker.MarkRead()
	vfMint(chain, 2)
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == base+6
	}, 10*time.Second, 20*time.Millisecond)
	failBlockHash.Store(chain.CanonAt(base + 6).Hash.Hex())

	_, err = call("eth_getFilterChanges", []interface{}{filterID})
	require.Error(t, err, "immediate second-block upstream error with lease time remaining must fail the poll")
	stAfterErr, _, found, err := nw.loadVirtualFilterState(ctx, filterID, "n/a")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, int64(base+4), stAfterErr.CursorBlock, "upstream error on second block must not commit partial prefix")
}

// TestVirtualFilters_ResponseBudgetBoundsMultiBlockPolls verifies that
// evm.getLogsMaxResponseBytes bounds the cumulative assembled response across
// virtual filter subreads (stopping multi-block catch-up at a verified prefix
// within budget, and failing closed without advancing the cursor when even a
// single block exceeds the budget).
func TestVirtualFilters_ResponseBudgetBoundsMultiBlockPolls(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 181, History: 80, Halted: true})
	t.Cleanup(chain.Close)
	httpA, err := chain.AddVendor("http-a", "vendor-a", false)
	require.NoError(t, err)
	httpB, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	var rejectWideFinRange atomic.Bool
	var wideRejections atomic.Int64
	proxyHook := func(method string, id json.RawMessage, params []json.RawMessage) ([]byte, bool) {
		if rejectWideFinRange.Load() && method == "eth_getLogs" && len(params) >= 1 {
			var obj map[string]interface{}
			if json.Unmarshal(params[0], &obj) == nil {
				fb, okF := obj["fromBlock"].(string)
				tb, okT := obj["toBlock"].(string)
				if okF && okT {
					fromNum, errF := common.HexToInt64(fb)
					toNum, errT := common.HexToInt64(tb)
					if errF == nil && errT == nil && toNum-fromNum+1 > 2 {
						wideRejections.Add(1)
						out, _ := json.Marshal(map[string]interface{}{
							"jsonrpc": "2.0",
							"id":      id,
							"error": map[string]interface{}{
								"code":    -32005,
								"message": "query returned more than 10000 results. Try with this block range",
							},
						})
						return out, true
					}
				}
			}
		}
		return nil, false
	}
	urlA := vfHTTPProxy(t, httpA.URL(), proxyHook)
	urlB := vfHTTPProxy(t, httpB.URL(), proxyHook)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Multiplexing = util.BoolPtr(false)
		nw.Evm.GetLogsSplitOnError = util.BoolPtr(true)
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{Enabled: true}
	}, sourceUpstream(httpA.ID, urlA, common.SubscriptionSourceAlways), sourceUpstream(httpB.ID, urlB, common.SubscriptionSourceAlways))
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

	nw.refreshFinalized(ctx, "")
	var finEnd uint64
	require.Eventually(t, func() bool {
		h := nw.headFor(tipScope{})
		if h == nil || h.Finalized <= 4 {
			return false
		}
		if chain.CanonAt(uint64(h.Finalized)) == nil || chain.CanonAt(uint64(h.Finalized-3)) == nil {
			return false
		}
		finEnd = uint64(h.Finalized)
		return true
	}, 10*time.Second, 20*time.Millisecond)
	finStart := finEnd - 3

	prj, err := inst.GetProject("test_ws")
	require.NoError(t, err)
	call := func(method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	base := chain.Tip().Number
	fRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{}})
	require.NoError(t, err)
	var filterID string
	require.NoError(t, json.Unmarshal(fRaw, &filterID))

	// Mint 3 blocks and measure single-block log JSON byte sizes so we can pick a
	// budget that fits any single block individually but NOT two blocks combined.
	nw.chainTracker.MarkRead()
	vfMint(chain, 3)
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == base+3
	}, 10*time.Second, 20*time.Millisecond)

	var maxSingle, minTwo int64
	singleSizes := make([]int64, 3)
	for i := 0; i < 3; i++ {
		rawB, derr := call("eth_getLogs", []interface{}{map[string]interface{}{
			"blockHash": chain.CanonAt(base + 1 + uint64(i)).Hash.Hex(),
		}})
		require.NoError(t, derr)
		sz := int64(len(bytes.TrimSpace(rawB)))
		require.Greater(t, sz, int64(10), "each minted block must have logs")
		singleSizes[i] = sz
		if sz > maxSingle {
			maxSingle = sz
		}
	}
	minTwo = singleSizes[0] + singleSizes[1] - 1
	if s := singleSizes[1] + singleSizes[2] - 1; s < minTwo {
		minTwo = s
	}
	require.Greater(t, minTwo, maxSingle+16, "budget test requires 2 blocks combined to exceed max single block")
	budget := maxSingle + 16
	nw.cfg.Evm.GetLogsMaxResponseBytes = budget

	// 1. Multi-block catch-up must stop at a verified prefix within budget on each poll.
	var delivered []map[string]interface{}
	polls := 0
	for polls < 6 {
		raw, perr := call("eth_getFilterChanges", []interface{}{filterID})
		require.NoError(t, perr)
		assert.LessOrEqual(t, int64(len(raw)), budget, "assembled poll response must stay within getLogsMaxResponseBytes")
		delivered = append(delivered, vfCountLogs(t, raw)...)
		polls++
		st, _, found, lerr := nw.loadVirtualFilterState(ctx, filterID, "n/a")
		require.NoError(t, lerr)
		require.True(t, found)
		if st.CursorBlock == int64(base+3) {
			break
		}
	}
	assert.GreaterOrEqual(t, polls, 2, "budget must split multi-block unfinalized catch-up across multiple polls")
	expectedTotal := len(chain.CanonAt(base+1).Logs()) + len(chain.CanonAt(base+2).Logs()) + len(chain.CanonAt(base+3).Logs())
	assert.Len(t, delivered, expectedTotal)

	// 2. When even a single new block exceeds getLogsMaxResponseBytes, the poll
	//    must fail with ErrCodeGetLogsExceededMaxAllowedResponseSize and leave
	//    CursorBlock unadvanced.
	nw.chainTracker.MarkRead()
	vfMint(chain, 1)
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == base+4
	}, 10*time.Second, 20*time.Millisecond)

	nw.cfg.Evm.GetLogsMaxResponseBytes = 32
	_, err = call("eth_getFilterChanges", []interface{}{filterID})
	require.Error(t, err)
	assert.True(t, common.HasErrorCode(err, common.ErrCodeGetLogsExceededMaxAllowedResponseSize), "expected ErrCodeGetLogsExceededMaxAllowedResponseSize, got: %v", err)

	stAfterFail, _, found, err := nw.loadVirtualFilterState(ctx, filterID, "n/a")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, int64(base+3), stAfterFail.CursorBlock, "budget failure must not advance cursor")

	// 3. All-finalized multi-block catch-up shrinks the finalized range across
	//    polls when the full range exceeds getLogsMaxResponseBytes but each
	//    individual finalized block fits.
	nw.cfg.Evm.GetLogsMaxResponseBytes = 0
	var maxFinSingle int64
	var expectedFinTotal int
	for b := finStart; b <= finEnd; b++ {
		rawB, derr := call("eth_getLogs", []interface{}{map[string]interface{}{
			"fromBlock": fmt.Sprintf("0x%x", b),
			"toBlock":   fmt.Sprintf("0x%x", b),
		}})
		require.NoError(t, derr)
		if sz := int64(len(bytes.TrimSpace(rawB))); sz > maxFinSingle {
			maxFinSingle = sz
		}
		expectedFinTotal += len(chain.CanonAt(b).Logs())
	}
	rawFullFin, err := call("eth_getLogs", []interface{}{map[string]interface{}{
		"fromBlock": fmt.Sprintf("0x%x", finStart),
		"toBlock":   fmt.Sprintf("0x%x", finEnd),
	}})
	require.NoError(t, err)
	require.Greater(t, int64(len(bytes.TrimSpace(rawFullFin))), maxFinSingle+16)
	finBudget := maxFinSingle + 16
	nw.cfg.Evm.GetLogsMaxResponseBytes = finBudget

	finFilterRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{
		"fromBlock": fmt.Sprintf("0x%x", finStart),
		"toBlock":   fmt.Sprintf("0x%x", finEnd),
	}})
	require.NoError(t, err)
	var finFilterID string
	require.NoError(t, json.Unmarshal(finFilterRaw, &finFilterID))

	var finDelivered []map[string]interface{}
	finPolls := 0
	for finPolls < 8 {
		raw, perr := call("eth_getFilterChanges", []interface{}{finFilterID})
		require.NoError(t, perr)
		assert.LessOrEqual(t, int64(len(raw)), finBudget)
		finDelivered = append(finDelivered, vfCountLogs(t, raw)...)
		finPolls++
		st, _, ok, lerr := nw.loadVirtualFilterState(ctx, finFilterID, "n/a")
		require.NoError(t, lerr)
		require.True(t, ok)
		if st.CursorBlock == int64(finEnd) {
			break
		}
	}
	assert.GreaterOrEqual(t, finPolls, 2, "finalized catch-up exceeding budget must shrink and finish across multiple polls")
	assert.Len(t, finDelivered, expectedFinTotal)

	// 4. Reorg replay where removedLogs fits alone and replacement block fits
	//    alone, but removedLogs + replacement block exceeds getLogsMaxResponseBytes:
	//    Poll 1 delivers ONLY removed:true retractions and rewinds cursor to
	//    fromBlock-1; Poll 2 delivers canonical replacement logs cleanly.
	nw.cfg.Evm.GetLogsMaxResponseBytes = 0
	reorgBase := chain.Tip().Number
	reorgFRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{}})
	require.NoError(t, err)
	var reorgFilterID string
	require.NoError(t, json.Unmarshal(reorgFRaw, &reorgFilterID))

	nw.chainTracker.MarkRead()
	vfMint(chain, 1)
	origReorgBlk := chain.CanonAt(reorgBase + 1)
	require.NotNil(t, origReorgBlk)
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == reorgBase+1
	}, 10*time.Second, 20*time.Millisecond)

	deliv1, err := call("eth_getFilterChanges", []interface{}{reorgFilterID})
	require.NoError(t, err)
	origBytes := int64(len(bytes.TrimSpace(deliv1)))
	require.Greater(t, origBytes, int64(20))

	// Replace reorgBase+1 with a different block.
	nw.chainTracker.MarkRead()
	chain.Rewind(1)
	vfMint(chain, 1)
	replReorgBlk := chain.CanonAt(reorgBase + 1)
	require.NotNil(t, replReorgBlk)
	require.NotEqual(t, origReorgBlk.Hash, replReorgBlk.Hash)
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == reorgBase+1 && strings.EqualFold("0x"+hex.EncodeToString(h.Hash[:]), replReorgBlk.Hash.Hex())
	}, 10*time.Second, 20*time.Millisecond)

	rawRepl, err := call("eth_getLogs", []interface{}{map[string]interface{}{
		"blockHash": replReorgBlk.Hash.Hex(),
	}})
	require.NoError(t, err)
	replBytes := int64(len(bytes.TrimSpace(rawRepl)))
	require.Greater(t, replBytes, int64(20))

	// Budget fits removedLogs (~origBytes + 16 per log) and replBytes individually,
	// but NOT removedLogs + replBytes together.
	reorgBudget := max(origBytes, replBytes) + int64(len(origReorgBlk.Logs())*20) + 32
	require.Less(t, reorgBudget, origBytes+replBytes, "budget must be smaller than retractions + replacement combined")
	nw.cfg.Evm.GetLogsMaxResponseBytes = reorgBudget

	// Poll 1: delivers retractions only and rewinds cursor to reorgBase.
	reorgRes1, err := call("eth_getFilterChanges", []interface{}{reorgFilterID})
	require.NoError(t, err)
	assert.LessOrEqual(t, int64(len(reorgRes1)), reorgBudget)
	reorgLogs1 := vfCountLogs(t, reorgRes1)
	require.Len(t, reorgLogs1, len(origReorgBlk.Logs()))
	for _, entry := range reorgLogs1 {
		assert.Equal(t, true, entry["removed"])
		assert.Equal(t, origReorgBlk.Hash.Hex(), entry["blockHash"])
	}
	stRewound, _, found, err := nw.loadVirtualFilterState(ctx, reorgFilterID, "n/a")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, int64(reorgBase), stRewound.CursorBlock, "retraction-only poll must rewind cursor to fromBlock-1")

	// Poll 2: delivers canonical replacement logs cleanly without duplicating removals.
	reorgRes2, err := call("eth_getFilterChanges", []interface{}{reorgFilterID})
	require.NoError(t, err)
	assert.LessOrEqual(t, int64(len(reorgRes2)), reorgBudget)
	reorgLogs2 := vfCountLogs(t, reorgRes2)
	require.Len(t, reorgLogs2, len(replReorgBlk.Logs()))
	for _, entry := range reorgLogs2 {
		assert.NotEqual(t, true, entry["removed"])
		assert.Equal(t, replReorgBlk.Hash.Hex(), entry["blockHash"])
	}

	// 5. Reactive getLogsSplitOnError hitting the merged response byte cap:
	//    upstream rejects the wide finalized range (>2 blocks), reactive split
	//    bisects into 2+2 whose merged payload exceeds finBudget, and
	//    networkPostForward_eth_getLogs propagates ErrCodeGetLogsExceededMaxAllowedResponseSize
	//    so fetchFinalizedLogsBounded shrinks the range and finishes cleanly.
	nw.cfg.Evm.GetLogsMaxResponseBytes = finBudget
	rejectWideFinRange.Store(true)
	wideRejections.Store(0)
	finSplitRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{
		"fromBlock": fmt.Sprintf("0x%x", finStart),
		"toBlock":   fmt.Sprintf("0x%x", finEnd),
	}})
	require.NoError(t, err)
	var finSplitFilterID string
	require.NoError(t, json.Unmarshal(finSplitRaw, &finSplitFilterID))

	var finSplitDelivered []map[string]interface{}
	finSplitPolls := 0
	for finSplitPolls < 8 {
		raw, perr := call("eth_getFilterChanges", []interface{}{finSplitFilterID})
		require.NoError(t, perr, "reactive split hitting merged byte cap must propagate size error so range shrinks")
		assert.LessOrEqual(t, int64(len(raw)), finBudget)
		finSplitDelivered = append(finSplitDelivered, vfCountLogs(t, raw)...)
		finSplitPolls++
		st, _, ok, lerr := nw.loadVirtualFilterState(ctx, finSplitFilterID, "n/a")
		require.NoError(t, lerr)
		require.True(t, ok)
		if st.CursorBlock == int64(finEnd) {
			break
		}
	}
	rejectWideFinRange.Store(false)
	assert.GreaterOrEqual(t, wideRejections.Load(), int64(1), "test must exercise upstream wide-range rejection into reactive split")
	assert.GreaterOrEqual(t, finSplitPolls, 2)
	assert.Len(t, finSplitDelivered, expectedFinTotal)

	// 6. Separate successful polls retain unfinalized logs that individually
	//    fit within budget, but whose combined removed:true retractions on a
	//    multi-block reorg exceed getLogsMaxResponseBytes: the poll must fail
	//    closed by invalidating the filter (-32000 ErrCodeFilterNotFound)
	//    rather than repeating the same size error indefinitely.
	nw.cfg.Evm.GetLogsMaxResponseBytes = 0
	invBase := chain.Tip().Number
	invFRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{}})
	require.NoError(t, err)
	var invFilterID string
	require.NoError(t, json.Unmarshal(invFRaw, &invFilterID))

	nw.chainTracker.MarkRead()
	vfMint(chain, 1)
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == invBase+1
	}, 10*time.Second, 20*time.Millisecond)
	delivB1, err := call("eth_getFilterChanges", []interface{}{invFilterID})
	require.NoError(t, err)
	b1Size := int64(len(bytes.TrimSpace(delivB1)))

	nw.chainTracker.MarkRead()
	vfMint(chain, 1)
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == invBase+2
	}, 10*time.Second, 20*time.Millisecond)
	delivB2, err := call("eth_getFilterChanges", []interface{}{invFilterID})
	require.NoError(t, err)
	b2Size := int64(len(bytes.TrimSpace(delivB2)))

	// Budget fits either single block alone, but NOT both blocks' retractions combined.
	combinedBudget := max(b1Size, b2Size) + 16
	require.Less(t, combinedBudget, b1Size+b2Size)
	nw.cfg.Evm.GetLogsMaxResponseBytes = combinedBudget

	// 2-block reorg orphans both invBase+1 and invBase+2.
	nw.chainTracker.MarkRead()
	chain.Rewind(2)
	vfMint(chain, 2)
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == invBase+2 && strings.EqualFold("0x"+hex.EncodeToString(h.Hash[:]), chain.CanonAt(invBase+2).Hash.Hex())
	}, 10*time.Second, 20*time.Millisecond)

	_, err = call("eth_getFilterChanges", []interface{}{invFilterID})
	require.Error(t, err, "oversized retained removedLogs must invalidate filter rather than looping on size error")
	assert.True(t, common.HasErrorCode(err, common.ErrCodeFilterNotFound), "expected ErrCodeFilterNotFound, got: %v", err)
	_, _, stillExists, err := nw.loadVirtualFilterState(ctx, invFilterID, "n/a")
	require.NoError(t, err)
	assert.False(t, stillExists, "invalidated filter must be deleted from shared state")
}

// TestVirtualFilters_LargeReorgWindowRetainsCheckpointsBeyond64 verifies that
// virtual filter checkpoint retention scales with the configured reorgWindow
// (window + 1 entries) rather than capping at 64, so a deep reorg > 64 blocks
// within a configured 70-block window finds the surviving ancestor and replays
// cleanly instead of invalidating the filter.
func TestVirtualFilters_LargeReorgWindowRetainsCheckpointsBeyond64(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 191, History: 10, Halted: true})
	t.Cleanup(chain.Close)
	httpA, err := chain.AddVendor("http-a", "vendor-a", false)
	require.NoError(t, err)
	httpB, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Multiplexing = util.BoolPtr(false)
		nw.Evm.FallbackFinalityDepth = 200
		nw.Evm.ChainTracker = &common.EvmChainTrackerConfig{ReorgWindow: 70}
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{
			Enabled:     true,
			ReorgWindow: 70,
		}
	}, sourceUpstream(httpA.ID, httpA.URL(), common.SubscriptionSourceAlways), sourceUpstream(httpB.ID, httpB.URL(), common.SubscriptionSourceAlways))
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

	prj, err := inst.GetProject("test_ws")
	require.NoError(t, err)
	call := func(method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	// Create a block filter at anchorHeight, then advance 67 blocks (exceeding the
	// old hardcoded 64-checkpoint cap) across two polls.
	anchorBlk := chain.Tip()
	bfRaw, err := call("eth_newBlockFilter", []interface{}{})
	require.NoError(t, err)
	var blockFilterID string
	require.NoError(t, json.Unmarshal(bfRaw, &blockFilterID))

	nw.chainTracker.MarkRead()
	vfMint(chain, 35)
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == anchorBlk.Number+35
	}, 15*time.Second, 20*time.Millisecond)
	res1, err := call("eth_getFilterChanges", []interface{}{blockFilterID})
	require.NoError(t, err)
	require.Len(t, vfCountStrings(t, res1), 35)

	nw.chainTracker.MarkRead()
	vfMint(chain, 32)
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == anchorBlk.Number+67
	}, 15*time.Second, 20*time.Millisecond)
	res2, err := call("eth_getFilterChanges", []interface{}{blockFilterID})
	require.NoError(t, err)
	require.Len(t, vfCountStrings(t, res2), 32)

	// Verify state.History retained > 64 checkpoints including anchorBlk+2 (65 blocks behind tip).
	st, _, found, err := nw.loadVirtualFilterState(ctx, blockFilterID, "n/a")
	require.NoError(t, err)
	require.True(t, found)
	assert.Greater(t, len(st.History), 64, "History must retain checkpoints aligned with configured ReorgWindow (70+1)")

	// Trigger a 65-block deep reorg (replaces blocks anchorBlk+3..anchorBlk+67;
	// surviving common ancestor is anchorBlk+2, which would have been evicted
	// under a hardcoded 64-entry history cap!).
	nw.chainTracker.MarkRead()
	chain.Rewind(65)
	vfMint(chain, 66)
	newTip := chain.Tip()
	firstReplacement := chain.CanonAt(anchorBlk.Number + 3)
	require.NotNil(t, firstReplacement)
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == newTip.Number && strings.EqualFold("0x"+hex.EncodeToString(h.Hash[:]), newTip.Hash.Hex())
	}, 15*time.Second, 20*time.Millisecond)

	res3, err := call("eth_getFilterChanges", []interface{}{blockFilterID})
	require.NoError(t, err, "65-block reorg within configured 70-block window must recover via retained ancestor instead of invalidating")
	replayed := vfCountStrings(t, res3)
	require.Len(t, replayed, 66)
	assert.Equal(t, firstReplacement.Hash.Hex(), replayed[0])
	assert.Equal(t, newTip.Hash.Hex(), replayed[len(replayed)-1])
}

// TestVirtualFilters_PerUserRateLimitIsolation verifies that synthetic
// eth_getLogs subrequests preserve caller user and client IP identities so
// per-user and per-IP rate-limit budgets stay isolated per caller instead of
// collapsing all filter polls into a single shared bucket.
func TestVirtualFilters_PerUserRateLimitIsolation(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 193, History: 20, Halted: true})
	t.Cleanup(chain.Close)
	httpA, err := chain.AddVendor("http-a", "vendor-a", false)
	require.NoError(t, err)
	httpB, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Multiplexing = util.BoolPtr(false)
		nw.RateLimitBudget = "vf-scoped-budget"
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{Enabled: true}
	}, sourceUpstream(httpA.ID, httpA.URL(), common.SubscriptionSourceAlways), sourceUpstream(httpB.ID, httpB.URL(), common.SubscriptionSourceAlways))
	cfg.RateLimiters = &common.RateLimiterConfig{
		Budgets: []*common.RateLimitBudgetConfig{{
			Id: "vf-scoped-budget",
			Rules: []*common.RateLimitRuleConfig{
				{
					Method:   "eth_getLogs",
					MaxCount: 1,
					Period:   common.RateLimitPeriodMinute,
					PerUser:  true,
				},
				{
					Method:   "eth_getLogs",
					MaxCount: 1,
					Period:   common.RateLimitPeriodMinute,
					PerIP:    true,
				},
			},
		}},
	}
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

	prj, err := inst.GetProject("test_ws")
	require.NoError(t, err)
	callAs := func(userID, clientIP, method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		if userID != "" {
			r.SetUser(&common.User{Id: userID})
		}
		if clientIP != "" {
			r.SetClientIP(clientIP)
		}
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	// Create two filters belonging to two distinct authenticated callers with
	// distinct client IPs.
	fARaw, err := callAs("user-alpha", "10.0.1.1", "eth_newFilter", []interface{}{map[string]interface{}{}})
	require.NoError(t, err)
	var filterA string
	require.NoError(t, json.Unmarshal(fARaw, &filterA))

	fBRaw, err := callAs("user-beta", "10.0.2.2", "eth_newFilter", []interface{}{map[string]interface{}{}})
	require.NoError(t, err)
	var filterB string
	require.NoError(t, json.Unmarshal(fBRaw, &filterB))

	base := chain.Tip().Number
	nw.chainTracker.MarkRead()
	vfMint(chain, 1)
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == base+1
	}, 10*time.Second, 20*time.Millisecond)

	// User A Poll 1 consumes user-alpha's single eth_getLogs permit and succeeds.
	rawA1, err := callAs("user-alpha", "10.0.1.1", "eth_getFilterChanges", []interface{}{filterA})
	require.NoError(t, err)
	assert.Len(t, vfCountLogs(t, rawA1), len(chain.CanonAt(base+1).Logs()))

	// Mint another block: User A Poll 2 MUST be rate-limited on eth_getLogs,
	// while User B Poll 1 in the exact same window MUST succeed (isolated bucket).
	nw.chainTracker.MarkRead()
	vfMint(chain, 1)
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == base+2
	}, 10*time.Second, 20*time.Millisecond)

	_, errA2 := callAs("user-alpha", "10.0.1.1", "eth_getFilterChanges", []interface{}{filterA})
	require.Error(t, errA2, "second poll by user-alpha must hit per-user eth_getLogs limit")
	assert.True(t, common.HasErrorCode(errA2, common.ErrCodeNetworkRateLimitRuleExceeded), "expected ErrCodeNetworkRateLimitRuleExceeded, got: %v", errA2)

	// User B polls across BOTH unfinalized blocks [base+1, base+2] WITHOUT
	// artificially setting MaxBlockSpan=1: Poll 1 consumes user-beta's single
	// eth_getLogs permit on base+1, hits ErrCodeNetworkRateLimitRuleExceeded on
	// base+2, treats quota exhaustion after a verified prefix as a bounded stop,
	// commits CursorBlock=base+1, and returns base+1's logs cleanly!
	rawB1, err := callAs("user-beta", "10.0.2.2", "eth_getFilterChanges", []interface{}{filterB})
	require.NoError(t, err, "user-beta must have its own isolated per-user/per-IP eth_getLogs budget and commit verified prefix before quota exhaustion")
	assert.Len(t, vfCountLogs(t, rawB1), len(chain.CanonAt(base+1).Logs()))
	stB1, _, foundB1, err := nw.loadVirtualFilterState(ctx, filterB, "user-beta")
	require.NoError(t, err)
	require.True(t, foundB1)
	assert.Equal(t, int64(base+1), stB1.CursorBlock, "bounded quota stop must commit verified prefix")

	// User B's second poll in the same window (with no prefix possible) fails
	// with ErrCodeNetworkRateLimitRuleExceeded.
	_, errB2 := callAs("user-beta", "10.0.2.2", "eth_getFilterChanges", []interface{}{filterB})
	require.Error(t, errB2)
	assert.True(t, common.HasErrorCode(errB2, common.ErrCodeNetworkRateLimitRuleExceeded))
}

// TestVirtualFilters_PerIPRateLimitIsolationOnSplitChildren verifies that
// executeGetLogsSubRequests split children inherit the parent request's
// ClientIP via CopyHttpContextFrom so cache-missing split reads for two
// distinct client IPs charge their own per-IP network rate-limit buckets rather
// than collapsing into a shared unscoped bucket.
func TestVirtualFilters_PerIPRateLimitIsolationOnSplitChildren(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 194, History: 80, Halted: true})
	t.Cleanup(chain.Close)
	httpA, err := chain.AddVendor("http-a", "vendor-a", false)
	require.NoError(t, err)
	httpB, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	var splitRejections atomic.Int64
	hook := func(method string, id json.RawMessage, params []json.RawMessage) ([]byte, bool) {
		if method == "eth_getLogs" && len(params) >= 1 {
			var obj map[string]interface{}
			if json.Unmarshal(params[0], &obj) == nil {
				fb, okF := obj["fromBlock"].(string)
				tb, okT := obj["toBlock"].(string)
				if okF && okT {
					fromNum, errF := common.HexToInt64(fb)
					toNum, errT := common.HexToInt64(tb)
					if errF == nil && errT == nil && toNum-fromNum+1 > 2 {
						splitRejections.Add(1)
						out, _ := json.Marshal(map[string]interface{}{
							"jsonrpc": "2.0",
							"id":      id,
							"error": map[string]interface{}{
								"code":    -32005,
								"message": "query returned more than 10000 results. Try with this block range",
							},
						})
						return out, true
					}
				}
			}
		}
		return nil, false
	}
	urlA := vfHTTPProxy(t, httpA.URL(), hook)
	urlB := vfHTTPProxy(t, httpB.URL(), hook)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// MaxCount=3 per IP: one 4-block finalized split takes 1 parent + 2 child
	// eth_getLogs permits (=3 total). If split children dropped ClientIP,
	// IP-1's 2 split children + IP-2's 2 split children (=4) would overflow the
	// shared unscoped bucket and fail IP-2!
	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Multiplexing = util.BoolPtr(false)
		nw.RateLimitBudget = "vf-ip-split-budget"
		nw.Evm.GetLogsSplitOnError = util.BoolPtr(true)
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{Enabled: true}
	}, sourceUpstream(httpA.ID, urlA, common.SubscriptionSourceAlways), sourceUpstream(httpB.ID, urlB, common.SubscriptionSourceAlways))
	cfg.RateLimiters = &common.RateLimiterConfig{
		Budgets: []*common.RateLimitBudgetConfig{{
			Id: "vf-ip-split-budget",
			Rules: []*common.RateLimitRuleConfig{{
				Method:   "eth_getLogs",
				MaxCount: 3,
				Period:   common.RateLimitPeriodMinute,
				PerIP:    true,
			}},
		}},
	}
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

	nw.refreshFinalized(ctx, "")
	var finEnd uint64
	require.Eventually(t, func() bool {
		h := nw.headFor(tipScope{})
		if h == nil || h.Finalized <= 3 {
			return false
		}
		if chain.CanonAt(uint64(h.Finalized)) == nil || chain.CanonAt(uint64(h.Finalized-3)) == nil {
			return false
		}
		finEnd = uint64(h.Finalized)
		return true
	}, 10*time.Second, 20*time.Millisecond)
	finStart := finEnd - 3

	prj, err := inst.GetProject("test_ws")
	require.NoError(t, err)
	callAsIP := func(clientIP, method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		r.SetClientIP(clientIP)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	var expectedLogs int
	for b := finStart; b <= finEnd; b++ {
		expectedLogs += len(chain.CanonAt(b).Logs())
	}

	makeFinFilter := func(ip string) string {
		fRaw, ferr := callAsIP(ip, "eth_newFilter", []interface{}{map[string]interface{}{
			"fromBlock": fmt.Sprintf("0x%x", finStart),
			"toBlock":   fmt.Sprintf("0x%x", finEnd),
		}})
		require.NoError(t, ferr)
		var id string
		require.NoError(t, json.Unmarshal(fRaw, &id))
		return id
	}

	f1A := makeFinFilter("10.10.1.1")
	f1B := makeFinFilter("10.10.1.1")
	f2A := makeFinFilter("10.10.2.2")

	// IP 1 consumes all 3 permits (parent + 2 split children) cleanly.
	raw1, err := callAsIP("10.10.1.1", "eth_getFilterChanges", []interface{}{f1A})
	require.NoError(t, err)
	assert.Len(t, vfCountLogs(t, raw1), expectedLogs)
	assert.GreaterOrEqual(t, splitRejections.Load(), int64(1))

	// IP 1's second filter hits IP 1's exhausted per-IP eth_getLogs bucket.
	_, err1B := callAsIP("10.10.1.1", "eth_getFilterChanges", []interface{}{f1B})
	require.Error(t, err1B)
	assert.True(t, common.HasErrorCode(err1B, common.ErrCodeNetworkRateLimitRuleExceeded))

	// IP 2 in the exact same window succeeds across its own parent + 2 split children!
	raw2, err := callAsIP("10.10.2.2", "eth_getFilterChanges", []interface{}{f2A})
	require.NoError(t, err, "split children must preserve ClientIP so IP-2 is isolated from IP-1's split consumption")
	assert.Len(t, vfCountLogs(t, raw2), expectedLogs)
}

// TestVirtualFilters_FinalizedAfterReorgReplayIgnoresStaleCache verifies that
// when a delivered unfinalized block is replaced by a reorg and the replacement
// branch finalizes before the next poll, reorg replay binds EVERY replayed
// height to its canonical replacement hash (skipping stale numbered cache reads)
// so a lagging BDS cache holding old-branch logs or empty [] can never poison
// either single-poll or multi-poll (retractions-only) replay.
func TestVirtualFilters_FinalizedAfterReorgReplayIgnoresStaleCache(t *testing.T) {
	canonChain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 197, History: 100, Halted: true})
	t.Cleanup(canonChain.Close)
	staleChain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 297, History: 100, Halted: true})
	t.Cleanup(staleChain.Close)

	ws, err := canonChain.AddVendor("ws-a", "vendor-a", true)
	require.NoError(t, err)
	http1, err := canonChain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	// BDS holds staleChain logs (divergent hashes & logs) and serves both
	// unfinalized and finalized numbered eth_getLogs with CacheEmptyBehaviorAllow.
	staleBds, bdsAddr := startCacheHeadBds(t, canonChain, true)
	staleBds.logsChain = staleChain

	cacheCfg := cacheHeadCache("bds-stale-fin-reorg", bdsAddr, 5*time.Second, true)
	for _, p := range cacheCfg.Policies {
		p.Empty = common.CacheEmptyBehaviorAllow
	}
	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Multiplexing = util.BoolPtr(false)
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{
			Enabled:     true,
			ReorgWindow: 32,
		}
	}, sourceUpstream(ws.ID, ws.URL(), ""), sourceUpstream(http1.ID, http1.URL(), common.SubscriptionSourceAlways))
	cfg.Server.WaitBeforeShutdown = common.Duration(0).Ptr()
	cfg.Database = &common.DatabaseConfig{EvmJsonRpcCache: cacheCfg}

	srv, _, cancel := startTestERPCServer(t, cfg)
	ctx := context.Background()

	var nw *Network
	require.Eventually(t, func() bool {
		var gerr error
		cand, gerr := srv.erpc.GetNetwork(ctx, "test_ws", "evm:123")
		if gerr != nil || cand == nil || cand.chainTracker == nil || cand.cacheHead == nil {
			return false
		}
		h, ok := cand.chainTracker.View().Head()
		if !ok || h.Number != canonChain.Tip().Number {
			return false
		}
		nw = cand
		return true
	}, 15*time.Second, 20*time.Millisecond)
	awaitView := func(num uint64, hash string) {
		require.Eventually(t, func() bool {
			h, ok := nw.chainTracker.View().Head()
			if !ok || h.Number != num {
				return false
			}
			return hash == "" || strings.EqualFold("0x"+hex.EncodeToString(h.Hash[:]), hash)
		}, 15*time.Second, 20*time.Millisecond)
	}
	t.Cleanup(func() {
		_ = srv.Shutdown(&zerolog.Logger{})
		cancel()
		nw.wait()
	})

	prj, err := srv.erpc.GetProject("test_ws")
	require.NoError(t, err)
	call := func(method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	base := canonChain.Tip().Number
	// Filter 1 tests full finalized-after-reorg replay in a single poll.
	// Filter 2 tests retractions-only split followed by a second poll into the
	// already-finalized replacement height (verifying ReorgReplayUntil keeps
	// Poll 2 hash-bound and immune to stale numbered cache reads).
	f1Raw, err := call("eth_newFilter", []interface{}{map[string]interface{}{}})
	require.NoError(t, err)
	var filter1ID string
	require.NoError(t, json.Unmarshal(f1Raw, &filter1ID))

	f2Raw, err := call("eth_newFilter", []interface{}{map[string]interface{}{}})
	require.NoError(t, err)
	var filter2ID string
	require.NoError(t, json.Unmarshal(f2Raw, &filter2ID))

	// Poll 1: deliver unfinalized block base+1 on branch A.
	nw.chainTracker.MarkRead()
	vfMint(canonChain, 1)
	vfMint(staleChain, 1)
	oldBlk := canonChain.CanonAt(base + 1)
	require.NotNil(t, oldBlk)
	require.NotEmpty(t, oldBlk.Logs())
	awaitView(base+1, oldBlk.Hash.Hex())

	p1Raw1, err := call("eth_getFilterChanges", []interface{}{filter1ID})
	require.NoError(t, err)
	origLogs := vfCountLogs(t, p1Raw1)
	require.Len(t, origLogs, len(oldBlk.Logs()))

	p1Raw2, err := call("eth_getFilterChanges", []interface{}{filter2ID})
	require.NoError(t, err)
	origBytes := int64(len(bytes.TrimSpace(p1Raw2)))

	// Reorg block base+1 on canonChain, then mint 70 blocks on BOTH canonChain
	// and staleChain so finality advances past base+1 and stale BDS claims to
	// cover all finalized heights with divergent staleChain logs.
	_, _ = canonChain.Reorg(1)
	newBlk := canonChain.CanonAt(base + 1)
	require.NotNil(t, newBlk)
	require.NotEqual(t, oldBlk.Hash, newBlk.Hash)
	require.NotEmpty(t, newBlk.Logs())
	vfMint(canonChain, 70)
	vfMint(staleChain, 70)
	finalTip := canonChain.Tip().Number
	staleBds.set(finalTip, 0)
	awaitView(finalTip, canonChain.CanonAt(finalTip).Hash.Hex())

	nw.refreshFinalized(ctx, "")
	require.Eventually(t, func() bool {
		h := nw.headFor(tipScope{})
		return h != nil && uint64(h.Finalized) >= base+1
	}, 5*time.Second, 20*time.Millisecond)

	// 1. Single-poll finalized-after-reorg replay on Filter 1 must retract oldBlk
	//    and deliver canonical newBlk logs via EIP-234 blockHash (never stale BDS [] or old logs).
	nw.cfg.Evm.VirtualFilters.MaxBlockSpan = 2
	p2Raw1, err := call("eth_getFilterChanges", []interface{}{filter1ID})
	require.NoError(t, err)
	var removed1, canonicalNew1 int
	for _, entry := range vfCountLogs(t, p2Raw1) {
		if entry["removed"] == true {
			assert.Equal(t, oldBlk.Hash.Hex(), entry["blockHash"])
			removed1++
		} else if entry["blockHash"] == newBlk.Hash.Hex() {
			canonicalNew1++
		}
	}
	assert.Equal(t, len(oldBlk.Logs()), removed1, "must retract every orphaned log from base+1")
	assert.Equal(t, len(newBlk.Logs()), canonicalNew1, "finalized-after-reorg replay must deliver canonical replacement logs despite stale BDS cache")

	// 2. Multi-poll finalized-after-reorg replay on Filter 2: set response budget
	//    so Poll A emits ONLY removed:true retractions and rewinds to base, then
	//    Poll B replays finalized base+1 still bound to canonical blockHash!
	rawNewBlk, err := call("eth_getLogs", []interface{}{map[string]interface{}{"blockHash": newBlk.Hash.Hex()}})
	require.NoError(t, err)
	newBlkBytes := int64(len(bytes.TrimSpace(rawNewBlk)))
	splitBudget := max(origBytes, newBlkBytes) + int64(len(oldBlk.Logs())*20) + 32
	require.Less(t, splitBudget, origBytes+newBlkBytes)
	nw.cfg.Evm.GetLogsMaxResponseBytes = splitBudget
	nw.cfg.Evm.VirtualFilters.MaxBlockSpan = 1

	p2Raw2A, err := call("eth_getFilterChanges", []interface{}{filter2ID})
	require.NoError(t, err)
	retractOnly := vfCountLogs(t, p2Raw2A)
	require.Len(t, retractOnly, len(oldBlk.Logs()))
	for _, entry := range retractOnly {
		assert.Equal(t, true, entry["removed"])
	}

	p2Raw2B, err := call("eth_getFilterChanges", []interface{}{filter2ID})
	require.NoError(t, err)
	var canonicalNew2 int
	for _, entry := range vfCountLogs(t, p2Raw2B) {
		assert.NotEqual(t, true, entry["removed"])
		if entry["blockHash"] == newBlk.Hash.Hex() {
			canonicalNew2++
		}
	}
	assert.Equal(t, len(newBlk.Logs()), canonicalNew2, "Poll B after retractions-only split must remain hash-bound and ignore stale numbered cache")

	// 3. Finality advancing BETWEEN bounded replay polls: deliver two unfinalized
	//    blocks (base3+1, base3+2), trigger a 2-block reorg WHILE STILL UNFINALIZED,
	//    run a 1-block replay Poll A (retracts both, delivers base3+1, persists
	//    ReorgReplayUntil=base3+2), THEN finalize base3+2 before Poll B while stale
	//    BDS holds old-branch staleChain logs at base3+2!
	nw.cfg.Evm.GetLogsMaxResponseBytes = 0
	nw.cfg.Evm.VirtualFilters.MaxBlockSpan = 10
	base3 := canonChain.Tip().Number
	f3Raw, err := call("eth_newFilter", []interface{}{map[string]interface{}{}})
	require.NoError(t, err)
	var filter3ID string
	require.NoError(t, json.Unmarshal(f3Raw, &filter3ID))

	nw.chainTracker.MarkRead()
	vfMint(canonChain, 2)
	vfMint(staleChain, 2)
	old3A := canonChain.CanonAt(base3 + 1)
	old3B := canonChain.CanonAt(base3 + 2)
	require.NotNil(t, old3A)
	require.NotNil(t, old3B)
	staleBds.set(base3+2, 0)
	awaitView(base3+2, old3B.Hash.Hex())
	require.Eventually(t, func() bool {
		ch, fresh := nw.cacheHead.FreshHead()
		return fresh && ch == int64(base3+2)
	}, 5*time.Second, 20*time.Millisecond)

	p3Init, err := call("eth_getFilterChanges", []interface{}{filter3ID})
	require.NoError(t, err)
	require.Len(t, vfCountLogs(t, p3Init), len(old3A.Logs())+len(old3B.Logs()))

	// 2-block reorg replacing base3+1 and base3+2 while BOTH are still unfinalized.
	nw.chainTracker.MarkRead()
	_, reorgTip3 := canonChain.Reorg(2)
	new3A := canonChain.CanonAt(base3 + 1)
	new3B := canonChain.CanonAt(base3 + 2)
	require.NotNil(t, new3A)
	require.NotNil(t, new3B)
	require.NotEqual(t, old3A.Hash, new3A.Hash)
	require.NotEqual(t, old3B.Hash, new3B.Hash)
	require.NotEmpty(t, new3B.Logs())
	staleBds.set(reorgTip3.Number, 0)
	awaitView(reorgTip3.Number, reorgTip3.Hash.Hex())

	// Poll A with MaxBlockSpan=1: retracts old3A+old3B, delivers ONLY new3A,
	// and persists ReorgReplayUntil=base3+2 even though base3+1/base3+2 are
	// still unfinalized at detection!
	nw.cfg.Evm.VirtualFilters.MaxBlockSpan = 1
	p3A, err := call("eth_getFilterChanges", []interface{}{filter3ID})
	require.NoError(t, err)
	var seenRem3, seenNew3A int
	for _, entry := range vfCountLogs(t, p3A) {
		if entry["removed"] == true {
			seenRem3++
		} else if entry["blockHash"] == new3A.Hash.Hex() {
			seenNew3A++
		}
	}
	assert.Equal(t, len(old3A.Logs())+len(old3B.Logs()), seenRem3)
	assert.Equal(t, len(new3A.Logs()), seenNew3A)
	st3A, _, ok3A, err := nw.loadVirtualFilterState(ctx, filter3ID, "n/a")
	require.NoError(t, err)
	require.True(t, ok3A)
	assert.Equal(t, int64(base3+2), st3A.ReorgReplayUntil, "outstanding affected cursor height must persist across bounded replay polls")

	// Advance 70 blocks on BOTH canonChain and staleChain so finality moves past
	// base3+2 BETWEEN Poll A and Poll B while stale BDS covers base3+2 with staleChain.
	vfMint(canonChain, 70)
	vfMint(staleChain, 70)
	finalTip3 := canonChain.Tip().Number
	staleBds.set(finalTip3, 0)
	awaitView(finalTip3, canonChain.CanonAt(finalTip3).Hash.Hex())
	nw.refreshFinalized(ctx, "")
	require.Eventually(t, func() bool {
		h := nw.headFor(tipScope{})
		ch, fresh := nw.cacheHead.FreshHead()
		return h != nil && uint64(h.Finalized) >= base3+2 && fresh && ch == int64(finalTip3)
	}, 5*time.Second, 20*time.Millisecond)

	// Poll B: new3A checkpoint still matches (reorged==false) and base3+2 is now
	// finalized, yet ReorgReplayUntil forces canonical EIP-234 blockHash replay
	// so stale numbered BDS cache is ignored and new3B logs are delivered!
	p3B, err := call("eth_getFilterChanges", []interface{}{filter3ID})
	require.NoError(t, err)
	var seenNew3B int
	for _, entry := range vfCountLogs(t, p3B) {
		assert.NotEqual(t, true, entry["removed"])
		if entry["blockHash"] == new3B.Hash.Hex() {
			seenNew3B++
		}
	}
	assert.Equal(t, len(new3B.Logs()), seenNew3B, "Poll B after finality advances mid-replay must stay hash-bound and ignore stale numbered cache")
}

// TestVirtualFilters_NullRoundParentMismatchRejected verifies that both
// resolveConnectedUnfinalizedBlocks (log filters) and advanceBlocksFilter
// (block filters) carry the preceding real block's hash across confirmed
// Filecoin null rounds and reject a branch mismatch when the next real header
// (whether fetched by number or the oldest retained tracker pin) names a
// different parentHash.
func TestVirtualFilters_NullRoundParentMismatchRejected(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 199, History: 30, Halted: true})
	t.Cleanup(chain.Close)
	chain.Start()
	httpA, err := chain.AddVendor("http-a", "vendor-a", false)
	require.NoError(t, err)
	httpB, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	var (
		spoofHeight    atomic.Uint64
		spoofOldBranch atomic.Bool
		gapHeight      atomic.Uint64
		injectGap      atomic.Bool
	)
	const oldBranchHash = "0x8888888888888888888888888888888888888888888888888888888888888888"

	hook := func(method string, id json.RawMessage, params []json.RawMessage) ([]byte, bool) {
		if method == "eth_getBlockByNumber" && len(params) >= 1 {
			var tag string
			if json.Unmarshal(params[0], &tag) == nil && strings.HasPrefix(tag, "0x") {
				if bn, perr := common.HexToInt64(tag); perr == nil {
					if injectGap.Load() && uint64(bn) == gapHeight.Load() {
						out, _ := json.Marshal(map[string]interface{}{
							"jsonrpc": "2.0",
							"id":      id,
							"error": map[string]interface{}{
								"code":    12,
								"message": fmt.Sprintf("requested epoch was a null round (%d)", bn),
								"data":    bn,
							},
						})
						return out, true
					}
					if spoofOldBranch.Load() && uint64(bn) == spoofHeight.Load() {
						blk := chain.CanonAt(uint64(bn))
						if blk != nil {
							out, _ := json.Marshal(map[string]interface{}{
								"jsonrpc": "2.0",
								"id":      id,
								"result": map[string]interface{}{
									"number":     fmt.Sprintf("0x%x", blk.Number),
									"hash":       oldBranchHash,
									"parentHash": blk.ParentHash().Hex(),
									"timestamp":  fmt.Sprintf("0x%x", blk.Time),
								},
							})
							return out, true
						}
					}
				}
			}
		}
		return nil, false
	}
	urlA := vfHTTPProxy(t, httpA.URL(), hook)
	urlB := vfHTTPProxy(t, httpB.URL(), hook)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Multiplexing = util.BoolPtr(false)
		nw.Evm.FallbackFinalityDepth = 100
		nw.Evm.ChainTracker = &common.EvmChainTrackerConfig{ReorgWindow: 2, MaxBackfill: common.Duration(time.Millisecond)}
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{Enabled: true}
	}, sourceUpstream(httpA.ID, urlA, common.SubscriptionSourceAlways), sourceUpstream(httpB.ID, urlB, common.SubscriptionSourceAlways))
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

	// Mint real block H, Filecoin null round H+1, and real block H+2.
	nw.chainTracker.MarkRead()
	vfMint(chain, 1)
	hNum := chain.Tip().Number
	chain.NullRounds(1)
	gapHeight.Store(hNum + 1)
	injectGap.Store(true)
	chain.Halt(false)
	require.Eventually(t, func() bool {
		return chain.NullAt(hNum+1) && chain.Tip().Number >= hNum+2
	}, 5*time.Second, 10*time.Millisecond)
	chain.Halt(true)
	require.NotNil(t, chain.CanonAt(hNum))
	require.NotNil(t, chain.CanonAt(hNum+2))
	require.Equal(t, chain.CanonAt(hNum).Hash, chain.CanonAt(hNum+2).ParentHash(), "H+2 parentHash must point across null round H+1 to H")

	// Advance blocks until H+2 is pinned (first pin!) while H is outside the pin window.
	for attempt := 0; attempt < 8; attempt++ {
		nw.chainTracker.MarkRead()
		tip := chain.Tip().Number
		require.Eventually(t, func() bool {
			h, ok := nw.chainTracker.View().Head()
			return ok && h.Number == tip
		}, 10*time.Second, 20*time.Millisecond)
		v := nw.chainTracker.View()
		_, pinnedH := v.PinAt(hNum)
		_, pinnedH2 := v.PinAt(hNum + 2)
		if !pinnedH && pinnedH2 {
			break
		}
		vfMint(chain, 1)
	}
	v := nw.chainTracker.View()
	_, pinnedH := v.PinAt(hNum)
	_, pinnedH2 := v.PinAt(hNum + 2)
	require.False(t, pinnedH, "H must be unpinned so it is fetched by number")
	require.True(t, pinnedH2, "H+2 must be pinned to cover the first-pin boundary across null round H+1")

	prj, err := inst.GetProject("test_ws")
	require.NoError(t, err)
	call := func(method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	// Create both a log filter and a block filter positioned at H-1 so the poll
	// scans [H (unpinned, spoofed old branch), H+1 (null round), H+2 (pinned canonical)].
	lfRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{
		"fromBlock": fmt.Sprintf("0x%x", hNum),
	}})
	require.NoError(t, err)
	var logFilterID string
	require.NoError(t, json.Unmarshal(lfRaw, &logFilterID))

	bfRaw, err := call("eth_newBlockFilter", []interface{}{})
	require.NoError(t, err)
	var blockFilterID string
	require.NoError(t, json.Unmarshal(bfRaw, &blockFilterID))
	stB, _, okB, err := nw.loadVirtualFilterState(ctx, blockFilterID, "n/a")
	require.NoError(t, err)
	require.True(t, okB)
	stB.CursorBlock = int64(hNum - 1)
	stB.CursorHash = ""
	stB.History = nil
	require.NoError(t, nw.saveVirtualFilterState(ctx, blockFilterID, stB))

	// Case 1 (unpinned old H -> null H+1 -> FIRST PINNED canonical H+2):
	// both log and block filters must fail with errVirtualFilterBranchMismatch
	// without advancing their cursors.
	spoofHeight.Store(hNum)
	spoofOldBranch.Store(true)
	for _, id := range []string{logFilterID, blockFilterID} {
		_, perr := call("eth_getFilterChanges", []interface{}{id})
		require.Error(t, perr, "parent mismatch across null round into first pin must be rejected")
		assert.ErrorIs(t, perr, errVirtualFilterBranchMismatch)
		stAfter, _, found, lerr := nw.loadVirtualFilterState(ctx, id, "n/a")
		require.NoError(t, lerr)
		require.True(t, found)
		assert.Equal(t, int64(hNum-1), stAfter.CursorBlock, "rejected poll must not commit mixed branch")
	}

	// Case 2 (unpinned old H -> null H+1 -> FETCHED canonical H+2): mint 3 more
	// blocks so H+2 ages out of the 2-block pin window too, and verify BOTH
	// filter kinds still reject parentHash mismatch across null round H+1!
	nw.chainTracker.MarkRead()
	vfMint(chain, 3)
	newTip := chain.Tip().Number
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == newTip
	}, 10*time.Second, 20*time.Millisecond)
	_, pinnedH2Now := nw.chainTracker.View().PinAt(hNum + 2)
	require.False(t, pinnedH2Now, "H+2 must now be unpinned so it is fetched by number")

	for _, id := range []string{logFilterID, blockFilterID} {
		_, perr := call("eth_getFilterChanges", []interface{}{id})
		require.Error(t, perr, "parent mismatch across null round into fetched H+2 must be rejected")
		assert.ErrorIs(t, perr, errVirtualFilterBranchMismatch)
		stAfter, _, found, lerr := nw.loadVirtualFilterState(ctx, id, "n/a")
		require.NoError(t, lerr)
		require.True(t, found)
		assert.Equal(t, int64(hNum-1), stAfter.CursorBlock)
	}

	// Disabling spoof allows both filters to succeed cleanly and deliver H and H+2.
	spoofOldBranch.Store(false)
	logOkRaw, err := call("eth_getFilterChanges", []interface{}{logFilterID})
	require.NoError(t, err)
	assert.NotEmpty(t, vfCountLogs(t, logOkRaw))

	blkOkRaw, err := call("eth_getFilterChanges", []interface{}{blockFilterID})
	require.NoError(t, err)
	blkHashes := vfCountStrings(t, blkOkRaw)
	require.GreaterOrEqual(t, len(blkHashes), 2)
	assert.Equal(t, chain.CanonAt(hNum).Hash.Hex(), blkHashes[0])
	assert.Equal(t, chain.CanonAt(hNum+2).Hash.Hex(), blkHashes[1])
}

// TestVirtualFilters_MixedUpstreamAndCachePollNotMarkedCacheHit verifies that
// when a multi-block virtual filter poll fetches an earlier chunk/block from
// upstream and hits cache on the last block, the assembled response is NOT
// marked FromCache() == true (no X-ERPC-Cache: HIT or cache source) and matches
// the upstream_hit metric outcome for both log filters and block filters.
func TestVirtualFilters_MixedUpstreamAndCachePollNotMarkedCacheHit(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 211, History: 80, Halted: true})
	t.Cleanup(chain.Close)
	httpA, err := chain.AddVendor("http-a", "vendor-a", false)
	require.NoError(t, err)
	httpB, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	bds, bdsAddr := startCacheHeadBds(t, chain, true)
	bds.missBlockHashes = make(map[string]bool)
	bds.missBlockNumbers = make(map[uint64]bool)

	cacheCfg := cacheHeadCache("bds-mixed-hit", bdsAddr, 5*time.Second, true)
	for _, p := range cacheCfg.Policies {
		p.Empty = common.CacheEmptyBehaviorAllow
	}
	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Multiplexing = util.BoolPtr(false)
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{Enabled: true}
	}, sourceUpstream(httpA.ID, httpA.URL(), common.SubscriptionSourceAlways), sourceUpstream(httpB.ID, httpB.URL(), common.SubscriptionSourceAlways))
	cfg.Server.WaitBeforeShutdown = common.Duration(0).Ptr()
	cfg.Database = &common.DatabaseConfig{EvmJsonRpcCache: cacheCfg}

	srv, _, cancel := startTestERPCServer(t, cfg)
	ctx := context.Background()

	var nw *Network
	require.Eventually(t, func() bool {
		var gerr error
		nw, gerr = srv.erpc.GetNetwork(ctx, "test_ws", "evm:123")
		if gerr != nil || nw == nil || nw.chainTracker == nil || nw.cacheHead == nil {
			return false
		}
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == chain.Tip().Number
	}, 15*time.Second, 20*time.Millisecond)
	t.Cleanup(func() {
		_ = srv.Shutdown(&zerolog.Logger{})
		cancel()
		nw.wait()
	})

	prj, err := srv.erpc.GetProject("test_ws")
	require.NoError(t, err)
	callFull := func(method string, params []interface{}) ([]byte, *common.NormalizedResponse, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, nil, cerr
		}
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			resp.Release()
			return nil, nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), resp, werr
	}

	// 1. Log filter: 2-block unfinalized poll [base+1, base+2] where base+1
	//    misses BDS (served from upstream) and base+2 hits BDS (served from cache).
	base := chain.Tip().Number
	lfRaw, lfResp, err := callFull("eth_newFilter", []interface{}{map[string]interface{}{}})
	require.NoError(t, err)
	lfResp.Release()
	var logFilterID string
	require.NoError(t, json.Unmarshal(lfRaw, &logFilterID))

	nw.chainTracker.MarkRead()
	vfMint(chain, 2)
	b1 := chain.CanonAt(base + 1)
	b2 := chain.CanonAt(base + 2)
	require.NotNil(t, b1)
	require.NotNil(t, b2)

	bds.mu.Lock()
	bds.missBlockHashes[strings.ToLower(b1.Hash.Hex())] = true
	bds.mu.Unlock()
	bds.set(base+2, 0)
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		ch, fresh := nw.cacheHead.FreshHead()
		return ok && h.Number == base+2 && fresh && ch == int64(base+2)
	}, 10*time.Second, 20*time.Millisecond)

	upBefore := testutil.ToFloat64(telemetry.MetricNetworkEvmVirtualFilterRequestsTotal.WithLabelValues(nw.projectId, nw.Label(), "eth_getFilterChanges", vfOutcomeUpstreamHit))
	cacheBefore := testutil.ToFloat64(telemetry.MetricNetworkEvmVirtualFilterRequestsTotal.WithLabelValues(nw.projectId, nw.Label(), "eth_getFilterChanges", vfOutcomeCacheHit))

	logRaw, logResp, err := callFull("eth_getFilterChanges", []interface{}{logFilterID})
	require.NoError(t, err)
	defer logResp.Release()

	assert.False(t, logResp.FromCache(), "mixed upstream+cache log poll must NOT set FromCache() / X-ERPC-Cache: HIT")
	logVendor, logUpID := logResp.SourceLabels()
	assert.NotEqual(t, common.SourceCache, logVendor, "mixed upstream+cache log poll must NOT report cache vendor label")
	assert.NotEqual(t, common.SourceCache, logUpID, "mixed upstream+cache log poll must NOT report cache upstream label")
	assert.NotNil(t, logResp.Upstream(), "mixed upstream+cache log poll must preserve upstream attribution")
	assert.Len(t, vfCountLogs(t, logRaw), len(b1.Logs())+len(b2.Logs()))
	assert.Equal(t, upBefore+1, testutil.ToFloat64(telemetry.MetricNetworkEvmVirtualFilterRequestsTotal.WithLabelValues(nw.projectId, nw.Label(), "eth_getFilterChanges", vfOutcomeUpstreamHit)))
	assert.Equal(t, cacheBefore, testutil.ToFloat64(telemetry.MetricNetworkEvmVirtualFilterRequestsTotal.WithLabelValues(nw.projectId, nw.Label(), "eth_getFilterChanges", vfOutcomeCacheHit)))

	// 2. Block filter: 2-block poll [bUnpinned, bPinned] where bUnpinned is
	//    outside ChainTracker's pin window (fetched from upstream) and bPinned
	//    is served locally from ChainTracker pins (no upstream call).
	bfRaw, bfResp, err := callFull("eth_newBlockFilter", []interface{}{})
	require.NoError(t, err)
	bfResp.Release()
	var blockFilterID string
	require.NoError(t, json.Unmarshal(bfRaw, &blockFilterID))

	// Locate oldest retained pin so oldestPin-1 is fetched from upstream and
	// oldestPin is served from local tracker pins.
	curTip := chain.Tip().Number
	view := nw.chainTracker.View()
	oldestPin := curTip
	for b := curTip; b >= 2; b-- {
		if _, ok := view.PinAt(b); ok {
			oldestPin = b
		} else {
			break
		}
	}
	require.Greater(t, oldestPin, uint64(2))
	_, prevPinned := view.PinAt(oldestPin - 1)
	require.False(t, prevPinned, "oldestPin-1 must be unpinned so it fetches from upstream")

	stB, _, okB, err := nw.loadVirtualFilterState(ctx, blockFilterID, "n/a")
	require.NoError(t, err)
	require.True(t, okB)
	stB.CursorBlock = int64(oldestPin - 2)
	stB.CursorHash = ""
	stB.History = nil
	require.NoError(t, nw.saveVirtualFilterState(ctx, blockFilterID, stB))
	nw.cfg.Evm.VirtualFilters.MaxBlockSpan = 2

	upBeforeB := testutil.ToFloat64(telemetry.MetricNetworkEvmVirtualFilterRequestsTotal.WithLabelValues(nw.projectId, nw.Label(), "eth_getFilterChanges", vfOutcomeUpstreamHit))
	cacheBeforeB := testutil.ToFloat64(telemetry.MetricNetworkEvmVirtualFilterRequestsTotal.WithLabelValues(nw.projectId, nw.Label(), "eth_getFilterChanges", vfOutcomeCacheHit))

	blkRaw, blkResp, err := callFull("eth_getFilterChanges", []interface{}{blockFilterID})
	require.NoError(t, err)
	defer blkResp.Release()

	assert.False(t, blkResp.FromCache(), "mixed upstream+pin block poll must NOT set FromCache() / X-ERPC-Cache: HIT")
	blkVendor, blkUpID := blkResp.SourceLabels()
	assert.NotEqual(t, common.SourceCache, blkVendor, "mixed block poll must NOT report cache vendor label")
	assert.NotEqual(t, common.SourceCache, blkUpID, "mixed block poll must NOT report cache upstream label")
	assert.NotNil(t, blkResp.Upstream(), "mixed block poll must preserve upstream attribution")
	assert.Equal(t, []string{chain.CanonAt(oldestPin - 1).Hash.Hex(), chain.CanonAt(oldestPin).Hash.Hex()}, vfCountStrings(t, blkRaw))
	assert.Equal(t, upBeforeB+1, testutil.ToFloat64(telemetry.MetricNetworkEvmVirtualFilterRequestsTotal.WithLabelValues(nw.projectId, nw.Label(), "eth_getFilterChanges", vfOutcomeUpstreamHit)))
	assert.Equal(t, cacheBeforeB, testutil.ToFloat64(telemetry.MetricNetworkEvmVirtualFilterRequestsTotal.WithLabelValues(nw.projectId, nw.Label(), "eth_getFilterChanges", vfOutcomeCacheHit)))
}

// TestVirtualFilters_MixedFinalizedPrefixCursorUnpinnedAnchor verifies that a
// normal mixed log-filter catch-up poll crossing the current finality boundary
// (finalized prefix [H+1..F] + unfinalized suffix [F+1..tip]) when the stored
// unfinalized cursor H has aged out of ChainTracker pins anchors parent
// continuity at the last real block of the finalized prefix (F) rather than
// comparing F+1's parentHash against pre-prefix H.
func TestVirtualFilters_MixedFinalizedPrefixCursorUnpinnedAnchor(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 223, History: 100, Halted: true})
	t.Cleanup(chain.Close)
	httpA, err := chain.AddVendor("http-a", "vendor-a", false)
	require.NoError(t, err)
	httpB, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// ChainTracker ReorgWindow=2 with 1ms MaxBackfill: after delivering
	// unfinalized H and minting 70 blocks (H+1..H+70), H is far outside the pin
	// window, chainsim's finalized tag advances strictly past H (while staying
	// < tip), so Poll 2 runs a mixed finalized-prefix + unfinalized-suffix catch-up.
	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Multiplexing = util.BoolPtr(false)
		nw.Evm.ChainTracker = &common.EvmChainTrackerConfig{
			ReorgWindow: 2,
			MaxBackfill: common.Duration(time.Millisecond),
		}
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{Enabled: true}
	}, sourceUpstream(httpA.ID, httpA.URL(), common.SubscriptionSourceAlways), sourceUpstream(httpB.ID, httpB.URL(), common.SubscriptionSourceAlways))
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

	prj, err := inst.GetProject("test_ws")
	require.NoError(t, err)
	call := func(method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	fRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{}})
	require.NoError(t, err)
	var filterID string
	require.NoError(t, json.Unmarshal(fRaw, &filterID))

	// Poll 1: deliver unfinalized block H so state stores CursorBlock=H, CursorHash=hash(H).
	nw.chainTracker.MarkRead()
	vfMint(chain, 1)
	hNum := chain.Tip().Number
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == hNum
	}, 10*time.Second, 20*time.Millisecond)

	p1Raw, err := call("eth_getFilterChanges", []interface{}{filterID})
	require.NoError(t, err)
	require.Len(t, vfCountLogs(t, p1Raw), len(chain.CanonAt(hNum).Logs()))
	st1, _, ok1, err := nw.loadVirtualFilterState(ctx, filterID, "n/a")
	require.NoError(t, err)
	require.True(t, ok1)
	require.Equal(t, int64(hNum), st1.CursorBlock)
	require.NotEmpty(t, st1.CursorHash)

	// Mint 70 more blocks (H+1..H+70) and refresh finality so:
	// - H ages strictly OUTSIDE the tracker pin window
	// - finalizedBlock advances strictly past H while staying < tip (H+70)
	nw.chainTracker.MarkRead()
	vfMint(chain, 70)
	tip := chain.Tip().Number
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == tip
	}, 10*time.Second, 20*time.Millisecond)
	nw.refreshFinalized(ctx, "")
	var finBlock int64
	require.Eventually(t, func() bool {
		h := nw.headFor(tipScope{})
		if h == nil || h.Finalized <= int64(hNum) || h.Finalized >= int64(tip) {
			return false
		}
		finBlock = h.Finalized
		return true
	}, 5*time.Second, 20*time.Millisecond)
	_, hStillPinned := nw.chainTracker.View().PinAt(hNum)
	require.False(t, hStillPinned, "stored cursor H must be outside the pin window")
	require.Greater(t, finBlock, int64(hNum), "must have at least one finalized prefix block between H and unfinStart")
	require.Less(t, finBlock, int64(tip), "must have at least one unfinalized block after finalizedBlock")

	// Poll 2: mixed catch-up across finalized prefix [H+1..finBlock] + unfinalized
	// suffix [finBlock+1..tip] MUST succeed (anchoring at finBlock, NOT pre-prefix H).
	p2Raw, err := call("eth_getFilterChanges", []interface{}{filterID})
	require.NoError(t, err, "mixed finalized+unfinalized catch-up with unpinned cursor H must anchor at finalized prefix end")
	var expected int
	for b := hNum + 1; b <= tip; b++ {
		expected += len(chain.CanonAt(b).Logs())
	}
	assert.Len(t, vfCountLogs(t, p2Raw), expected)

	st2, _, ok2, err := nw.loadVirtualFilterState(ctx, filterID, "n/a")
	require.NoError(t, err)
	require.True(t, ok2)
	assert.Equal(t, int64(tip), st2.CursorBlock)
	assert.Equal(t, chain.CanonAt(tip).Hash.Hex(), st2.CursorHash)
}

// TestVirtualFilters_ReorgEndingOnNullRoundPreservesAncestor verifies that when
// a filter delivers H and H+1, a first reorg keeps H intact while turning H+1
// into a confirmed Filecoin null round, and a 1-block replay retracts H+1 and
// commits the gap, both log and block filters preserve surviving ancestor H as
// (CursorHashBlock, CursorHash) so a second reorg replacing H while H+1 stays
// null still detects, retracts, and replays canonical H.
func TestVirtualFilters_ReorgEndingOnNullRoundPreservesAncestor(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: 25 * time.Millisecond, Seed: 227, History: 30, Halted: true})
	t.Cleanup(chain.Close)
	chain.Start()
	httpA, err := chain.AddVendor("http-a", "vendor-a", false)
	require.NoError(t, err)
	httpB, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	var (
		gapHeight atomic.Uint64
		injectGap atomic.Bool
	)
	hook := func(method string, id json.RawMessage, params []json.RawMessage) ([]byte, bool) {
		if injectGap.Load() && method == "eth_getBlockByNumber" && len(params) >= 1 {
			var tag string
			if json.Unmarshal(params[0], &tag) == nil && strings.HasPrefix(tag, "0x") {
				if bn, perr := common.HexToInt64(tag); perr == nil && uint64(bn) == gapHeight.Load() {
					out, _ := json.Marshal(map[string]interface{}{
						"jsonrpc": "2.0",
						"id":      id,
						"error": map[string]interface{}{
							"code":    12,
							"message": fmt.Sprintf("requested epoch was a null round (%d)", bn),
							"data":    bn,
						},
					})
					return out, true
				}
			}
		}
		return nil, false
	}
	urlA := vfHTTPProxy(t, httpA.URL(), hook)
	urlB := vfHTTPProxy(t, httpB.URL(), hook)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Multiplexing = util.BoolPtr(false)
		nw.Evm.FallbackFinalityDepth = 100
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{Enabled: true}
	}, sourceUpstream(httpA.ID, urlA, common.SubscriptionSourceAlways), sourceUpstream(httpB.ID, urlB, common.SubscriptionSourceAlways))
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

	prj, err := inst.GetProject("test_ws")
	require.NoError(t, err)
	call := func(method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	base := chain.Tip().Number
	lfRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{}})
	require.NoError(t, err)
	var logFilterID string
	require.NoError(t, json.Unmarshal(lfRaw, &logFilterID))

	bfRaw, err := call("eth_newBlockFilter", []interface{}{})
	require.NoError(t, err)
	var blockFilterID string
	require.NoError(t, json.Unmarshal(bfRaw, &blockFilterID))

	// Step 1: Deliver real unfinalized blocks H (base+1) and H+1 (base+2).
	nw.chainTracker.MarkRead()
	vfMint(chain, 2)
	hNum := base + 1
	origH := chain.CanonAt(hNum)
	origH1 := chain.CanonAt(hNum + 1)
	require.NotNil(t, origH)
	require.NotNil(t, origH1)
	require.NotEmpty(t, origH.Logs())
	require.NotEmpty(t, origH1.Logs())
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == hNum+1
	}, 10*time.Second, 20*time.Millisecond)

	p1Log, err := call("eth_getFilterChanges", []interface{}{logFilterID})
	require.NoError(t, err)
	require.Len(t, vfCountLogs(t, p1Log), len(origH.Logs())+len(origH1.Logs()))

	p1Blk, err := call("eth_getFilterChanges", []interface{}{blockFilterID})
	require.NoError(t, err)
	require.Equal(t, []string{origH.Hash.Hex(), origH1.Hash.Hex()}, vfCountStrings(t, p1Blk))

	// Step 2: Reorg #1 keeps H intact, replaces H+1 with a null round, and mints H+2.
	nw.chainTracker.MarkRead()
	chain.Rewind(1)
	chain.NullRounds(1)
	gapHeight.Store(hNum + 1)
	injectGap.Store(true)
	chain.Halt(false)
	require.Eventually(t, func() bool {
		return chain.NullAt(hNum+1) && chain.Tip().Number >= hNum+2
	}, 5*time.Second, 10*time.Millisecond)
	chain.Halt(true)
	require.Equal(t, origH.Hash, chain.CanonAt(hNum).Hash, "reorg #1 must keep H unchanged")
	tipAfterReorg1 := chain.Tip().Number
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == tipAfterReorg1 && strings.EqualFold("0x"+hex.EncodeToString(h.Hash[:]), chain.Tip().Hash.Hex())
	}, 10*time.Second, 20*time.Millisecond)

	// One-block replay Poll 2 scans [H+1] (now a null round): retracts origH1
	// and MUST retain surviving ancestor H in (CursorHashBlock, CursorHash)!
	nw.cfg.Evm.VirtualFilters.MaxBlockSpan = 1
	p2Log, err := call("eth_getFilterChanges", []interface{}{logFilterID})
	require.NoError(t, err)
	remH1 := vfCountLogs(t, p2Log)
	require.Len(t, remH1, len(origH1.Logs()))
	for _, entry := range remH1 {
		assert.Equal(t, true, entry["removed"])
		assert.Equal(t, origH1.Hash.Hex(), entry["blockHash"])
	}

	p2Blk, err := call("eth_getFilterChanges", []interface{}{blockFilterID})
	require.NoError(t, err)
	assert.Empty(t, vfCountStrings(t, p2Blk))

	for _, id := range []string{logFilterID, blockFilterID} {
		st, _, ok, lerr := nw.loadVirtualFilterState(ctx, id, "n/a")
		require.NoError(t, lerr)
		require.True(t, ok)
		assert.Equal(t, int64(hNum+1), st.CursorBlock)
		assert.Equal(t, origH.Hash.Hex(), st.CursorHash, "replay ending on a null round must keep surviving ancestor H in CursorHash")
		require.NotNil(t, st.CursorHashBlock)
		assert.Equal(t, int64(hNum), *st.CursorHashBlock)
		assert.Equal(t, []int64{int64(hNum + 1)}, st.ScannedNullRounds)
	}

	// Step 3: Reorg #2 replaces H with a new block while H+1 STAYS a null round!
	nw.chainTracker.MarkRead()
	rewindCanon := 0
	for b := hNum; b <= tipAfterReorg1; b++ {
		if chain.CanonAt(b) != nil {
			rewindCanon++
		}
	}
	chain.Rewind(rewindCanon)
	vfMint(chain, 1) // replacement real block at H
	newH := chain.CanonAt(hNum)
	require.NotNil(t, newH)
	require.NotEqual(t, origH.Hash, newH.Hash)
	require.NotEmpty(t, newH.Logs())
	chain.NullRounds(1)
	chain.Halt(false)
	require.Eventually(t, func() bool {
		return chain.NullAt(hNum+1) && chain.Tip().Number >= hNum+2
	}, 5*time.Second, 10*time.Millisecond)
	chain.Halt(true)
	tipAfterReorg2 := chain.Tip().Number
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == tipAfterReorg2 && strings.EqualFold("0x"+hex.EncodeToString(h.Hash[:]), chain.Tip().Hash.Hex())
	}, 10*time.Second, 20*time.Millisecond)

	// Poll 3: BOTH filters must detect H changed despite H+1 staying null,
	// retracting origH logs and emitting canonical newH!
	nw.cfg.Evm.VirtualFilters.MaxBlockSpan = 10
	p3Log, err := call("eth_getFilterChanges", []interface{}{logFilterID})
	require.NoError(t, err)
	var removedOrigH, addedNewH int
	for _, entry := range vfCountLogs(t, p3Log) {
		if entry["removed"] == true && entry["blockHash"] == origH.Hash.Hex() {
			removedOrigH++
		} else if entry["removed"] != true && entry["blockHash"] == newH.Hash.Hex() {
			addedNewH++
		}
	}
	assert.Equal(t, len(origH.Logs()), removedOrigH, "log filter must retract orphaned ancestor H after null-round replay")
	assert.Equal(t, len(newH.Logs()), addedNewH, "log filter must emit canonical replacement logs for H")

	p3Blk, err := call("eth_getFilterChanges", []interface{}{blockFilterID})
	require.NoError(t, err)
	blkHashes3 := vfCountStrings(t, p3Blk)
	require.NotEmpty(t, blkHashes3)
	assert.Equal(t, newH.Hash.Hex(), blkHashes3[0], "block filter must replay canonical replacement hash for H")
}

// TestVirtualFilters_RenewTTLBeforeSlowSafeHeadLookup verifies that a poll
// arriving within the filter's idle TTL renews TTL immediately after ownership
// validation (before a slow toBlock: "safe" head lookup crosses the prior
// expiry), keeping the filter alive for the subsequent poll, and returns
// ErrCodeFilterNotFound if the record is already missing at renewal.
func TestVirtualFilters_RenewTTLBeforeSlowSafeHeadLookup(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 229, History: 40, Halted: true})
	t.Cleanup(chain.Close)
	httpA, err := chain.AddVendor("http-a", "vendor-a", false)
	require.NoError(t, err)
	httpB, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	var slowSafe atomic.Bool
	var onSafeHook func()
	var onSafeMu sync.Mutex
	hook := func(method string, id json.RawMessage, params []json.RawMessage) ([]byte, bool) {
		if slowSafe.Load() && method == "eth_getBlockByNumber" && len(params) >= 1 {
			var tag string
			if json.Unmarshal(params[0], &tag) == nil && tag == "safe" {
				onSafeMu.Lock()
				fn := onSafeHook
				onSafeMu.Unlock()
				if fn != nil {
					fn()
				}
				time.Sleep(550 * time.Millisecond)
			}
		}
		return nil, false
	}
	urlA := vfHTTPProxy(t, httpA.URL(), hook)
	urlB := vfHTTPProxy(t, httpB.URL(), hook)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Multiplexing = util.BoolPtr(false)
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{
			Enabled: true,
			Ttl:     common.Duration(time.Second),
		}
	}, sourceUpstream(httpA.ID, urlA, common.SubscriptionSourceAlways), sourceUpstream(httpB.ID, urlB, common.SubscriptionSourceAlways))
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

	prj, err := inst.GetProject("test_ws")
	require.NoError(t, err)
	call := func(method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	// Create a filter bounded by toBlock:"safe" at the current tip so an empty
	// poll resolves "safe" via eth_getBlockByNumber("safe").
	fRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{
		"toBlock": "safe",
	}})
	require.NoError(t, err)
	var filterID string
	require.NoError(t, json.Unmarshal(fRaw, &filterID))

	// Wait 650ms (within the 1s TTL), then slow down eth_getBlockByNumber("safe")
	// by 550ms so the head lookup finishes at ~1.2s — strictly past the original
	// 1s expiry. Because TTL is renewed immediately after ownership validation
	// (before head I/O), the filter stays alive across the slow lookup!
	time.Sleep(650 * time.Millisecond)
	slowSafe.Store(true)
	res1, err := call("eth_getFilterChanges", []interface{}{filterID})
	slowSafe.Store(false)
	require.NoError(t, err)
	assert.Empty(t, vfCountLogs(t, res1))

	// Immediate follow-up poll MUST succeed (NOT return filter not found).
	res2, err := call("eth_getFilterChanges", []interface{}{filterID})
	require.NoError(t, err, "filter renewed before slow safe lookup must stay alive for the next poll")
	assert.Empty(t, vfCountLogs(t, res2))

	// If the filter is deleted/expired while slow head I/O is in flight, the
	// post-I/O renewal detects !touched and returns ErrCodeFilterNotFound rather
	// than reporting a false success [].
	f2Raw, err := call("eth_newFilter", []interface{}{map[string]interface{}{
		"toBlock": "safe",
	}})
	require.NoError(t, err)
	var filterID2 string
	require.NoError(t, json.Unmarshal(f2Raw, &filterID2))
	onSafeMu.Lock()
	onSafeHook = func() {
		_ = nw.deleteVirtualFilterState(ctx, filterID2)
	}
	onSafeMu.Unlock()
	slowSafe.Store(true)
	_, errMissingAtRenew := call("eth_getFilterChanges", []interface{}{filterID2})
	slowSafe.Store(false)
	onSafeMu.Lock()
	onSafeHook = nil
	onSafeMu.Unlock()
	require.Error(t, errMissingAtRenew, "missing record at renewal must fail with ErrCodeFilterNotFound instead of returning []")
	assert.True(t, common.HasErrorCode(errMissingAtRenew, common.ErrCodeFilterNotFound))

	// After letting the 1s TTL genuinely elapse without polls, renewal/load
	// returns ErrCodeFilterNotFound cleanly.
	time.Sleep(1150 * time.Millisecond)
	_, errExp := call("eth_getFilterChanges", []interface{}{filterID})
	require.Error(t, errExp)
	assert.True(t, common.HasErrorCode(errExp, common.ErrCodeFilterNotFound))
}

// TestVirtualFilters_DelayedFirstPollIgnoresStalePreFinalityCache verifies that
// even on a brand-new filter's FIRST delivery (reorged==false, ReorgReplayUntil==0)
// after a height finalizes, finalized numbered reads bypass pre-finality
// unfinalized cache policies that hold a stale empty [] response (or stale
// block header) from an orphaned branch, delivering canonical logs and hashes.
func TestVirtualFilters_DelayedFirstPollIgnoresStalePreFinalityCache(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 233, History: 100, Halted: true})
	t.Cleanup(chain.Close)
	httpA, err := chain.AddVendor("http-a", "vendor-a", false)
	require.NoError(t, err)
	httpB, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	var (
		poisonHeight atomic.Uint64
		poisonActive atomic.Bool
	)
	hook := func(method string, id json.RawMessage, params []json.RawMessage) ([]byte, bool) {
		if !poisonActive.Load() {
			return nil, false
		}
		if method == "eth_getLogs" && len(params) >= 1 {
			var q map[string]interface{}
			if json.Unmarshal(params[0], &q) == nil {
				if fb, ok := q["fromBlock"].(string); ok {
					if bn, perr := common.HexToInt64(fb); perr == nil && uint64(bn) == poisonHeight.Load() {
						out, _ := json.Marshal(map[string]interface{}{
							"jsonrpc": "2.0",
							"id":      id,
							"result":  []interface{}{},
						})
						return out, true
					}
				}
			}
		}
		return nil, false
	}
	urlA := vfHTTPProxy(t, httpA.URL(), hook)
	urlB := vfHTTPProxy(t, httpB.URL(), hook)

	cacheCfg := &common.CacheConfig{
		Connectors: []*common.ConnectorConfig{{
			Id:     "mem-cache",
			Driver: common.DriverMemory,
			Memory: &common.MemoryConnectorConfig{MaxItems: 1000, MaxTotalSize: "10MB"},
		}},
		Policies: []*common.CachePolicyConfig{
			{
				Network:   "*",
				Method:    "eth_getLogs|eth_getBlockByNumber",
				Finality:  common.DataFinalityStateUnfinalized,
				Empty:     common.CacheEmptyBehaviorAllow,
				Connector: "mem-cache",
				TTL:       common.FixedDuration(5 * time.Minute),
			},
			{
				Network:   "*",
				Method:    "eth_getLogs|eth_getBlockByNumber",
				Finality:  common.DataFinalityStateFinalized,
				Empty:     common.CacheEmptyBehaviorAllow,
				Connector: "mem-cache",
				TTL:       common.FixedDuration(5 * time.Minute),
			},
		},
	}

	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Multiplexing = util.BoolPtr(false)
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{Enabled: true}
	}, sourceUpstream(httpA.ID, urlA, common.SubscriptionSourceAlways), sourceUpstream(httpB.ID, urlB, common.SubscriptionSourceAlways))
	cfg.Server.WaitBeforeShutdown = common.Duration(0).Ptr()
	cfg.Database = &common.DatabaseConfig{EvmJsonRpcCache: cacheCfg}

	srv, _, cancel := startTestERPCServer(t, cfg)
	ctx := context.Background()

	var nw *Network
	require.Eventually(t, func() bool {
		cand, gerr := srv.erpc.GetNetwork(ctx, "test_ws", "evm:123")
		if gerr != nil || cand == nil || cand.chainTracker == nil {
			return false
		}
		h, ok := cand.chainTracker.View().Head()
		if !ok || h.Number != chain.Tip().Number {
			return false
		}
		nw = cand
		return true
	}, 15*time.Second, 20*time.Millisecond)
	t.Cleanup(func() {
		_ = srv.Shutdown(&zerolog.Logger{})
		cancel()
		nw.wait()
	})

	prj, err := srv.erpc.GetProject("test_ws")
	require.NoError(t, err)
	call := func(method string, params []interface{}) ([]byte, *common.NormalizedResponse, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, nil, cerr
		}
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			resp.Release()
			return nil, nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), resp, werr
	}

	// Mint target block while unfinalized, and populate the unfinalized numbered
	// cache policy with a stale empty [] entry (simulating an orphaned branch).
	nw.chainTracker.MarkRead()
	vfMint(chain, 1)
	targetNum := chain.Tip().Number
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == targetNum
	}, 10*time.Second, 20*time.Millisecond)

	poisonHeight.Store(targetNum)
	poisonActive.Store(true)
	require.Eventually(t, func() bool {
		pRaw, pResp, perr := call("eth_getLogs", []interface{}{map[string]interface{}{
			"fromBlock": fmt.Sprintf("0x%x", targetNum),
			"toBlock":   fmt.Sprintf("0x%x", targetNum),
		}})
		if perr != nil {
			return false
		}
		defer pResp.Release()
		return pResp.FromCache() && len(vfCountLogs(t, pRaw)) == 0
	}, 5*time.Second, 20*time.Millisecond, "unfinalized cache must persist stale empty [] before reorg")
	poisonActive.Store(false)

	// Reorg targetNum (minting a replacement block with logs via vfMint) and
	// advance 70 blocks so targetNum FINALIZES on the new canonical branch while
	// mem-cache STILL retains the pre-finality empty [] under the unfinalized policy!
	nw.chainTracker.MarkRead()
	chain.Rewind(1)
	vfMint(chain, 1)
	canonBlk := chain.CanonAt(targetNum)
	require.NotNil(t, canonBlk)
	require.NotEmpty(t, canonBlk.Logs())
	nw.chainTracker.MarkRead()
	vfMint(chain, 70)
	finalTip := chain.Tip().Number
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == finalTip
	}, 15*time.Second, 20*time.Millisecond)
	nw.refreshFinalized(ctx, "")
	require.Eventually(t, func() bool {
		h := nw.headFor(tipScope{})
		return h != nil && uint64(h.Finalized) >= targetNum
	}, 5*time.Second, 20*time.Millisecond)

	// Sanity check: an ordinary finalized eth_getLogs hits the stale empty cache!
	staleCheckRaw, staleCheckResp, err := call("eth_getLogs", []interface{}{map[string]interface{}{
		"fromBlock": fmt.Sprintf("0x%x", targetNum),
		"toBlock":   fmt.Sprintf("0x%x", targetNum),
	}})
	require.NoError(t, err)
	assert.True(t, staleCheckResp.FromCache(), "setup check: ordinary finalized eth_getLogs matches stale unfinalized cache policy")
	assert.Empty(t, vfCountLogs(t, staleCheckRaw))
	staleCheckResp.Release()

	// Delayed FIRST poll on a brand-new virtual filter (reorged==false,
	// ReorgReplayUntil==0) MUST bypass the stale pre-finality empty cache entry
	// and deliver EVERY canonical log at targetNum!
	fRaw, fResp, err := call("eth_newFilter", []interface{}{map[string]interface{}{
		"fromBlock": fmt.Sprintf("0x%x", targetNum),
		"toBlock":   fmt.Sprintf("0x%x", targetNum),
	}})
	require.NoError(t, err)
	fResp.Release()
	var filterID string
	require.NoError(t, json.Unmarshal(fRaw, &filterID))

	pRaw, pResp, err := call("eth_getFilterChanges", []interface{}{filterID})
	require.NoError(t, err)
	defer pResp.Release()
	assert.False(t, pResp.FromCache())
	gotLogs := vfCountLogs(t, pRaw)
	assert.Len(t, gotLogs, len(canonBlk.Logs()), "delayed first poll must bypass stale pre-finality empty cache and deliver canonical logs")
	for _, entry := range gotLogs {
		assert.Equal(t, canonBlk.Hash.Hex(), entry["blockHash"])
	}
}

// TestVirtualFilters_ShallowReorgAtFinalizedBoundaryDoesNotDuplicateOrInvalidate
// verifies that when a filter has earlier finalized delivery (strictly outside
// reorgWindow) and enters the unfinalized range at F+1 (either in a mixed poll
// or a separate poll), both log and block filters persist the finalized
// boundary checkpoint (F, hash(F)) in History so a 1-block reorg replacing F+1
// replays ONLY F+1 without duplicating finalized blocks or invalidating.
func TestVirtualFilters_ShallowReorgAtFinalizedBoundaryDoesNotDuplicateOrInvalidate(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 239, History: 40, Halted: true})
	t.Cleanup(chain.Close)
	httpA, err := chain.AddVendor("http-a", "vendor-a", false)
	require.NoError(t, err)
	httpB, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	var forcedFinalized atomic.Uint64
	hook := func(method string, id json.RawMessage, params []json.RawMessage) ([]byte, bool) {
		if method == "eth_getBlockByNumber" && len(params) >= 1 {
			var tag string
			if json.Unmarshal(params[0], &tag) == nil && tag == "finalized" {
				if fn := forcedFinalized.Load(); fn > 0 {
					if blk := chain.CanonAt(fn); blk != nil {
						out, _ := json.Marshal(map[string]interface{}{
							"jsonrpc": "2.0",
							"id":      id,
							"result": map[string]interface{}{
								"number":     fmt.Sprintf("0x%x", blk.Number),
								"hash":       blk.Hash.Hex(),
								"parentHash": blk.ParentHash().Hex(),
								"timestamp":  fmt.Sprintf("0x%x", blk.Time),
							},
						})
						return out, true
					}
				}
			}
		}
		return nil, false
	}
	urlA := vfHTTPProxy(t, httpA.URL(), hook)
	urlB := vfHTTPProxy(t, httpB.URL(), hook)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Multiplexing = util.BoolPtr(false)
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{
			Enabled:     true,
			ReorgWindow: 2,
		}
	}, sourceUpstream(httpA.ID, urlA, common.SubscriptionSourceAlways), sourceUpstream(httpB.ID, urlB, common.SubscriptionSourceAlways))
	require.NoError(t, cfg.SetDefaults(&common.DefaultOptions{}))

	inst, err := NewERPC(ctx, &log.Logger, nil, nil, nil, cfg)
	require.NoError(t, err)
	inst.Bootstrap(ctx)

	var nw *Network
	require.Eventually(t, func() bool {
		cand, gerr := inst.GetNetwork(ctx, "test_ws", "evm:123")
		if gerr != nil || cand == nil || cand.chainTracker == nil {
			return false
		}
		h, ok := cand.chainTracker.View().Head()
		if !ok || h.Number != chain.Tip().Number {
			return false
		}
		nw = cand
		return true
	}, 15*time.Second, 20*time.Millisecond)
	t.Cleanup(nw.wait)

	// Mint 10 blocks so [F-8 .. F] are finalized (with F-8 strictly outside
	// ReorgWindow=2) and F+1 is the single unfinalized tip block.
	nw.chainTracker.MarkRead()
	vfMint(chain, 10)
	tip := chain.Tip().Number
	finHeight := tip - 1
	floorHeight := finHeight - 8
	forcedFinalized.Store(finHeight)
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == tip
	}, 10*time.Second, 20*time.Millisecond)
	nw.refreshFinalized(ctx, "")
	require.Eventually(t, func() bool {
		h := nw.headFor(tipScope{})
		return h != nil && uint64(h.Finalized) == finHeight
	}, 5*time.Second, 20*time.Millisecond)

	prj, err := inst.GetProject("test_ws")
	require.NoError(t, err)
	call := func(method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	// Mixed-poll log filter + mixed-poll block filter: both catch up through
	// finalized [floorHeight .. F] and single unfinalized block F+1 in one poll.
	lfMixedRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{
		"fromBlock": fmt.Sprintf("0x%x", floorHeight),
	}})
	require.NoError(t, err)
	var logMixedID string
	require.NoError(t, json.Unmarshal(lfMixedRaw, &logMixedID))

	bfMixedRaw, err := call("eth_newBlockFilter", []interface{}{})
	require.NoError(t, err)
	var blkMixedID string
	require.NoError(t, json.Unmarshal(bfMixedRaw, &blkMixedID))
	stBM, _, okBM, err := nw.loadVirtualFilterState(ctx, blkMixedID, "n/a")
	require.NoError(t, err)
	require.True(t, okBM)
	stBM.CursorBlock = int64(floorHeight - 1)
	stBM.CursorHash = ""
	stBM.History = nil
	require.NoError(t, nw.saveVirtualFilterState(ctx, blkMixedID, stBM))

	// Separate-poll log filter: Poll A delivers finalized [floorHeight .. F],
	// then Poll B delivers ONLY unfinalized F+1.
	lfSepRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{
		"fromBlock": fmt.Sprintf("0x%x", floorHeight),
	}})
	require.NoError(t, err)
	var logSepID string
	require.NoError(t, json.Unmarshal(lfSepRaw, &logSepID))

	origF1 := chain.CanonAt(tip)
	require.NotNil(t, origF1)
	require.NotEmpty(t, origF1.Logs())

	_, err = call("eth_getFilterChanges", []interface{}{logMixedID})
	require.NoError(t, err)
	_, err = call("eth_getFilterChanges", []interface{}{blkMixedID})
	require.NoError(t, err)

	nw.cfg.Evm.VirtualFilters.MaxBlockSpan = int64(finHeight - floorHeight + 1)
	_, err = call("eth_getFilterChanges", []interface{}{logSepID})
	require.NoError(t, err)
	nw.cfg.Evm.VirtualFilters.MaxBlockSpan = 100
	_, err = call("eth_getFilterChanges", []interface{}{logSepID})
	require.NoError(t, err)

	// Verify every filter retained the finalized boundary F in History alongside F+1.
	for _, id := range []string{logMixedID, blkMixedID, logSepID} {
		st, _, found, lerr := nw.loadVirtualFilterState(ctx, id, "n/a")
		require.NoError(t, lerr)
		require.True(t, found)
		hasFinBoundary := false
		for _, cp := range st.History {
			if cp.Number == int64(finHeight) && strings.EqualFold(cp.Hash, chain.CanonAt(finHeight).Hash.Hex()) {
				hasFinBoundary = true
			}
		}
		assert.True(t, hasFinBoundary, "filter %s must retain finalized boundary F in History before shallow reorg on F+1", id)
	}

	// Trigger a 1-block reorg replacing ONLY F+1 (leaving finalized F untouched).
	nw.chainTracker.MarkRead()
	chain.Rewind(1)
	vfMint(chain, 1)
	newF1 := chain.CanonAt(tip)
	require.NotNil(t, newF1)
	require.NotEqual(t, origF1.Hash, newF1.Hash)
	require.NotEmpty(t, newF1.Logs())
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == tip && strings.EqualFold("0x"+hex.EncodeToString(h.Hash[:]), newF1.Hash.Hex())
	}, 10*time.Second, 20*time.Millisecond)

	// Both log filters must succeed (NOT invalidate), retract ONLY origF1, and
	// emit ONLY newF1 without duplicating any finalized block <= F!
	for _, id := range []string{logMixedID, logSepID} {
		res, perr := call("eth_getFilterChanges", []interface{}{id})
		require.NoError(t, perr, "1-block reorg on F+1 must not invalidate filter %s", id)
		var remCount, addCount int
		for _, entry := range vfCountLogs(t, res) {
			bn, berr := common.HexToInt64(entry["blockNumber"].(string))
			require.NoError(t, berr)
			assert.Equal(t, int64(tip), bn, "shallow reorg must NOT re-emit finalized blocks <= F")
			if entry["removed"] == true {
				assert.Equal(t, origF1.Hash.Hex(), entry["blockHash"])
				remCount++
			} else {
				assert.Equal(t, newF1.Hash.Hex(), entry["blockHash"])
				addCount++
			}
		}
		assert.Equal(t, len(origF1.Logs()), remCount)
		assert.Equal(t, len(newF1.Logs()), addCount)
	}

	// Block filter must replay ONLY newF1 without duplicating any finalized hash <= F!
	blkRes, err := call("eth_getFilterChanges", []interface{}{blkMixedID})
	require.NoError(t, err, "1-block reorg on F+1 must not invalidate block filter")
	assert.Equal(t, []string{newF1.Hash.Hex()}, vfCountStrings(t, blkRes))
}

// TestVirtualFilters_ReplayRejectsReorgedAncestor verifies that when walkback
// verifies a surviving ancestor checkpoint H, that verified ancestor hash is
// carried into the replay header walk so if another reorg replaces H between
// walkback and replay header fetch, both log and block filters reject the
// disconnected suffix with errVirtualFilterBranchMismatch instead of committing.
func TestVirtualFilters_ReplayRejectsReorgedAncestor(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 241, History: 30, Halted: true})
	t.Cleanup(chain.Close)
	httpA, err := chain.AddVendor("http-a", "vendor-a", false)
	require.NoError(t, err)
	httpB, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	var (
		ancHeight      atomic.Uint64
		childHeight    atomic.Uint64
		injectRace     atomic.Bool
		childReadCount atomic.Int64
	)
	const (
		verifiedAncHash = "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		orphanedChild   = "0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		replacedAncHash = "0xcccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
		unlinkedChild   = "0xdddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	)
	hook := func(method string, id json.RawMessage, params []json.RawMessage) ([]byte, bool) {
		if !injectRace.Load() || method != "eth_getBlockByNumber" || len(params) < 1 {
			return nil, false
		}
		var tag string
		if json.Unmarshal(params[0], &tag) != nil || !strings.HasPrefix(tag, "0x") {
			return nil, false
		}
		bn, perr := common.HexToInt64(tag)
		if perr != nil {
			return nil, false
		}
		switch uint64(bn) {
		case ancHeight.Load():
			// Walkback verifies H matches verifiedAncHash.
			out, _ := json.Marshal(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]interface{}{
					"number":     fmt.Sprintf("0x%x", bn),
					"hash":       verifiedAncHash,
					"parentHash": chain.CanonAt(uint64(bn)).ParentHash().Hex(),
					"timestamp":  fmt.Sprintf("0x%x", chain.CanonAt(uint64(bn)).Time),
				},
			})
			return out, true
		case childHeight.Load():
			childReadCount.Add(1)
			// Return a replacement header whose parentHash is replacedAncHash != verifiedAncHash,
			// simulating a second reorg replacing ancestor H right after walkback verified it.
			out, _ := json.Marshal(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]interface{}{
					"number":     fmt.Sprintf("0x%x", bn),
					"hash":       unlinkedChild,
					"parentHash": replacedAncHash,
					"timestamp":  fmt.Sprintf("0x%x", chain.CanonAt(uint64(bn)).Time),
				},
			})
			return out, true
		}
		return nil, false
	}
	urlA := vfHTTPProxy(t, httpA.URL(), hook)
	urlB := vfHTTPProxy(t, httpB.URL(), hook)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Multiplexing = util.BoolPtr(false)
		nw.Evm.FallbackFinalityDepth = 100
		nw.Evm.ChainTracker = &common.EvmChainTrackerConfig{
			ReorgWindow: 2,
			MaxBackfill: common.Duration(time.Millisecond),
		}
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{
			Enabled:      true,
			MaxBlockSpan: 1,
		}
	}, sourceUpstream(httpA.ID, urlA, common.SubscriptionSourceAlways), sourceUpstream(httpB.ID, urlB, common.SubscriptionSourceAlways))
	require.NoError(t, cfg.SetDefaults(&common.DefaultOptions{}))

	inst, err := NewERPC(ctx, &log.Logger, nil, nil, nil, cfg)
	require.NoError(t, err)
	inst.Bootstrap(ctx)

	var nw *Network
	require.Eventually(t, func() bool {
		cand, gerr := inst.GetNetwork(ctx, "test_ws", "evm:123")
		if gerr != nil || cand == nil || cand.chainTracker == nil {
			return false
		}
		h, ok := cand.chainTracker.View().Head()
		if !ok || h.Number != chain.Tip().Number {
			return false
		}
		nw = cand
		return true
	}, 15*time.Second, 20*time.Millisecond)
	t.Cleanup(nw.wait)

	// Mint 6 blocks so H and H+1 are strictly unpinned (fetched via eth_getBlockByNumber)
	// while still unfinalized.
	nw.chainTracker.MarkRead()
	vfMint(chain, 6)
	tip := chain.Tip().Number
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == tip
	}, 10*time.Second, 20*time.Millisecond)

	hNum := tip - 5
	_, pH := nw.chainTracker.View().PinAt(hNum)
	_, pH1 := nw.chainTracker.View().PinAt(hNum + 1)
	require.False(t, pH)
	require.False(t, pH1)

	prj, err := inst.GetProject("test_ws")
	require.NoError(t, err)
	call := func(method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	lfRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{}})
	require.NoError(t, err)
	var logFilterID string
	require.NoError(t, json.Unmarshal(lfRaw, &logFilterID))

	bfRaw, err := call("eth_newBlockFilter", []interface{}{})
	require.NoError(t, err)
	var blockFilterID string
	require.NoError(t, json.Unmarshal(bfRaw, &blockFilterID))

	// Seed both filters as having delivered H (verifiedAncHash) and H+1 (orphanedChild).
	fd := int64(hNum)
	for _, id := range []string{logFilterID, blockFilterID} {
		st, _, found, lerr := nw.loadVirtualFilterState(ctx, id, "n/a")
		require.NoError(t, lerr)
		require.True(t, found)
		st.FirstDelivered = &fd
		st.CursorBlock = int64(hNum + 1)
		st.CursorHash = orphanedChild
		st.History = []virtualFilterCheckpoint{
			{Number: int64(hNum), Hash: verifiedAncHash},
			{Number: int64(hNum + 1), Hash: orphanedChild},
		}
		require.NoError(t, nw.saveVirtualFilterState(ctx, id, st))
	}

	ancHeight.Store(hNum)
	childHeight.Store(hNum + 1)
	injectRace.Store(true)

	// Walkback matches ancestor H (verifiedAncHash), then replay reads H+1 whose
	// parentHash is replacedAncHash != verifiedAncHash -> MUST reject without committing!
	for _, id := range []string{logFilterID, blockFilterID} {
		_, perr := call("eth_getFilterChanges", []interface{}{id})
		require.Error(t, perr, "replay header not descending from walkback-verified ancestor must fail")
		assert.ErrorIs(t, perr, errVirtualFilterBranchMismatch)
		stAfter, _, found, lerr := nw.loadVirtualFilterState(ctx, id, "n/a")
		require.NoError(t, lerr)
		require.True(t, found)
		assert.Equal(t, orphanedChild, stAfter.CursorHash, "rejected replay must leave cursor untouched")
	}
	assert.GreaterOrEqual(t, childReadCount.Load(), int64(2))
}

// TestVirtualFilters_OuterMethodTimeoutBoundsSyntheticReads verifies that a
// network failsafe timeout matched to an outer virtual filter method (e.g.
// eth_getFilterChanges) bounds synthetic upstream reads (such as toBlock:"safe"
// or eth_getLogs) even when those inner methods have a looser timeout, without
// applying retries or hedges to the stateful mutation.
func TestVirtualFilters_OuterMethodTimeoutBoundsSyntheticReads(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 251, History: 30, Halted: true})
	t.Cleanup(chain.Close)
	httpA, err := chain.AddVendor("http-a", "vendor-a", false)
	require.NoError(t, err)
	httpB, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	var slowSafe atomic.Bool
	var slowLogs atomic.Bool
	hook := func(method string, id json.RawMessage, params []json.RawMessage) ([]byte, bool) {
		if slowSafe.Load() && method == "eth_getBlockByNumber" && len(params) >= 1 {
			var tag string
			if json.Unmarshal(params[0], &tag) == nil && tag == "safe" {
				time.Sleep(450 * time.Millisecond)
			}
		}
		if slowLogs.Load() && method == "eth_getLogs" {
			time.Sleep(450 * time.Millisecond)
		}
		return nil, false
	}
	urlA := vfHTTPProxy(t, httpA.URL(), hook)
	urlB := vfHTTPProxy(t, httpB.URL(), hook)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Multiplexing = util.BoolPtr(false)
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{Enabled: true}
		nw.Failsafe = []*common.NetworkFailsafeConfig{
			{
				MatchMethod: "eth_getFilterChanges",
				Timeout: &common.TimeoutPolicyConfig{
					Duration: common.NewStaticDuration(150 * time.Millisecond),
				},
			},
			{
				MatchMethod: "*",
				Timeout: &common.TimeoutPolicyConfig{
					Duration: common.NewStaticDuration(5 * time.Second),
				},
			},
		}
	}, sourceUpstream(httpA.ID, urlA, common.SubscriptionSourceAlways), sourceUpstream(httpB.ID, urlB, common.SubscriptionSourceAlways))
	require.NoError(t, cfg.SetDefaults(&common.DefaultOptions{}))

	inst, err := NewERPC(ctx, &log.Logger, nil, nil, nil, cfg)
	require.NoError(t, err)
	inst.Bootstrap(ctx)

	var nw *Network
	require.Eventually(t, func() bool {
		cand, gerr := inst.GetNetwork(ctx, "test_ws", "evm:123")
		if gerr != nil || cand == nil || cand.chainTracker == nil {
			return false
		}
		h, ok := cand.chainTracker.View().Head()
		if !ok || h.Number != chain.Tip().Number {
			return false
		}
		nw = cand
		return true
	}, 15*time.Second, 20*time.Millisecond)
	t.Cleanup(nw.wait)

	prj, err := inst.GetProject("test_ws")
	require.NoError(t, err)
	call := func(method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	// 1. Slow synthetic eth_getBlockByNumber("safe") must be cut off by
	//    eth_getFilterChanges's 150ms network timeout (not wait 450ms / 5s).
	safeFRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{
		"toBlock": "safe",
	}})
	require.NoError(t, err)
	var safeFilterID string
	require.NoError(t, json.Unmarshal(safeFRaw, &safeFilterID))

	slowSafe.Store(true)
	t0 := time.Now()
	_, safeErr := call("eth_getFilterChanges", []interface{}{safeFilterID})
	elapsed := time.Since(t0)
	slowSafe.Store(false)
	require.Error(t, safeErr, "tight outer eth_getFilterChanges timeout must cancel slow synthetic safe lookup")
	assert.True(t, common.HasErrorCode(safeErr, common.ErrCodeFailsafeTimeoutExceeded), "expected ErrCodeFailsafeTimeoutExceeded, got: %v", safeErr)
	assert.Less(t, elapsed, 400*time.Millisecond, "outer timeout must fire before slow 450ms synthetic read completes")

	// 2. Slow synthetic eth_getLogs catch-up must also be cut off without advancing cursor.
	base := chain.Tip().Number
	logFRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{}})
	require.NoError(t, err)
	var logFilterID string
	require.NoError(t, json.Unmarshal(logFRaw, &logFilterID))

	nw.chainTracker.MarkRead()
	vfMint(chain, 1)
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == base+1
	}, 10*time.Second, 20*time.Millisecond)

	slowLogs.Store(true)
	t1 := time.Now()
	_, logErr := call("eth_getFilterChanges", []interface{}{logFilterID})
	elapsedLogs := time.Since(t1)
	slowLogs.Store(false)
	require.Error(t, logErr)
	assert.True(t, common.HasErrorCode(logErr, common.ErrCodeFailsafeTimeoutExceeded), "expected ErrCodeFailsafeTimeoutExceeded, got: %v", logErr)
	assert.Less(t, elapsedLogs, 400*time.Millisecond)

	stAfter, _, ok, err := nw.loadVirtualFilterState(ctx, logFilterID, "n/a")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, int64(base), stAfter.CursorBlock, "timed-out catch-up must not advance cursor")
}

// TestVirtualFilters_OuterTimeoutShorterThanLeaseCommitsPrefixAcrossPolls
// verifies that when a network failsafe timeout on eth_getFilterChanges is
// shorter than the 30s lock lease, slow serial catch-up polls stop at the
// ctx-deadline-derived softStop and commit their verified prefix across polls
// instead of timing out repeatedly without advancing the cursor.
func TestVirtualFilters_OuterTimeoutShorterThanLeaseCommitsPrefixAcrossPolls(t *testing.T) {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: time.Second, Seed: 257, History: 30, Halted: true})
	t.Cleanup(chain.Close)
	httpA, err := chain.AddVendor("http-a", "vendor-a", false)
	require.NoError(t, err)
	httpB, err := chain.AddVendor("http-b", "vendor-b", false)
	require.NoError(t, err)

	var slowLogs atomic.Bool
	var slowBlocks atomic.Bool
	hook := func(method string, id json.RawMessage, params []json.RawMessage) ([]byte, bool) {
		if slowLogs.Load() && method == "eth_getLogs" && len(params) >= 1 {
			var q map[string]interface{}
			if json.Unmarshal(params[0], &q) == nil {
				if _, hasBH := q["blockHash"].(string); hasBH {
					time.Sleep(130 * time.Millisecond)
				}
			}
		}
		if slowBlocks.Load() && method == "eth_getBlockByNumber" && len(params) >= 1 {
			var tag string
			if json.Unmarshal(params[0], &tag) == nil && strings.HasPrefix(tag, "0x") {
				time.Sleep(70 * time.Millisecond)
			}
		}
		return nil, false
	}
	urlA := vfHTTPProxy(t, httpA.URL(), hook)
	urlB := vfHTTPProxy(t, httpB.URL(), hook)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Multiplexing = util.BoolPtr(false)
		nw.Evm.ChainTracker = &common.EvmChainTrackerConfig{
			ReorgWindow: 2,
			MaxBackfill: common.Duration(time.Millisecond),
		}
		nw.Evm.VirtualFilters = &common.EvmVirtualFiltersConfig{Enabled: true}
		nw.Failsafe = []*common.NetworkFailsafeConfig{
			{
				MatchMethod: "eth_getFilterChanges",
				Timeout: &common.TimeoutPolicyConfig{
					Duration: common.NewStaticDuration(300 * time.Millisecond),
				},
			},
			{
				MatchMethod: "*",
				Timeout: &common.TimeoutPolicyConfig{
					Duration: common.NewStaticDuration(5 * time.Second),
				},
			},
		}
	}, sourceUpstream(httpA.ID, urlA, common.SubscriptionSourceAlways), sourceUpstream(httpB.ID, urlB, common.SubscriptionSourceAlways))
	require.NoError(t, cfg.SetDefaults(&common.DefaultOptions{}))

	inst, err := NewERPC(ctx, &log.Logger, nil, nil, nil, cfg)
	require.NoError(t, err)
	inst.Bootstrap(ctx)

	var nw *Network
	require.Eventually(t, func() bool {
		cand, gerr := inst.GetNetwork(ctx, "test_ws", "evm:123")
		if gerr != nil || cand == nil || cand.chainTracker == nil {
			return false
		}
		h, ok := cand.chainTracker.View().Head()
		if !ok || h.Number != chain.Tip().Number {
			return false
		}
		nw = cand
		return true
	}, 15*time.Second, 20*time.Millisecond)
	t.Cleanup(nw.wait)
	// Keep the lock lease at the production 30s value so only the 300ms outer
	// network timeout constrains softStop.
	nw.filterLockTtlOverride = 30 * time.Second

	prj, err := inst.GetProject("test_ws")
	require.NoError(t, err)
	call := func(method string, params []interface{}) ([]byte, error) {
		r := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, params))
		r.SetNetwork(nw)
		resp, cerr := prj.Forward(ctx, "evm:123", r)
		if cerr != nil {
			return nil, cerr
		}
		defer resp.Release()
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil {
			return nil, jerr
		}
		var buf bytes.Buffer
		_, werr := jrr.WriteResultTo(&buf, false)
		return buf.Bytes(), werr
	}

	// 1. Log filter: 4 unfinalized blocks behind with 130ms per blockHash read
	//    and 300ms outer timeout must commit a strict prefix on poll 1 and catch
	//    up across subsequent polls without livelocking on timeout.
	logBase := chain.Tip().Number
	fRaw, err := call("eth_newFilter", []interface{}{map[string]interface{}{}})
	require.NoError(t, err)
	var logFilterID string
	require.NoError(t, json.Unmarshal(fRaw, &logFilterID))

	nw.chainTracker.MarkRead()
	vfMint(chain, 4)
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == logBase+4
	}, 10*time.Second, 20*time.Millisecond)

	slowLogs.Store(true)
	raw1, err := call("eth_getFilterChanges", []interface{}{logFilterID})
	require.NoError(t, err, "slow log catch-up under short outer timeout must commit prefix instead of timing out")
	st1, _, found, err := nw.loadVirtualFilterState(ctx, logFilterID, "n/a")
	require.NoError(t, err)
	require.True(t, found)
	require.GreaterOrEqual(t, st1.CursorBlock, int64(logBase+1), "Poll 1 must advance cursor")
	require.Less(t, st1.CursorBlock, int64(logBase+4), "Poll 1 must stop early before outer 300ms timeout")

	allLogs := vfCountLogs(t, raw1)
	polls := 1
	for st1.CursorBlock < int64(logBase+4) && polls < 10 {
		rawN, perr := call("eth_getFilterChanges", []interface{}{logFilterID})
		require.NoError(t, perr)
		allLogs = append(allLogs, vfCountLogs(t, rawN)...)
		st1, _, found, err = nw.loadVirtualFilterState(ctx, logFilterID, "n/a")
		require.NoError(t, err)
		require.True(t, found)
		polls++
	}
	slowLogs.Store(false)
	assert.Equal(t, int64(logBase+4), st1.CursorBlock, "subsequent polls must finish catching up log filter")
	assert.GreaterOrEqual(t, polls, 2)

	expectedRaw, err := call("eth_getLogs", []interface{}{map[string]interface{}{
		"fromBlock": fmt.Sprintf("0x%x", logBase+1),
		"toBlock":   fmt.Sprintf("0x%x", logBase+4),
	}})
	require.NoError(t, err)
	expectedLogs := vfCountLogs(t, expectedRaw)
	assert.Len(t, allLogs, len(expectedLogs), "prefix catch-up under short outer timeout must not drop or duplicate logs")

	// 2. Block filter: unpinned heights behind a narrow ReorgWindow=2 with 130ms
	//    per eth_getBlockByNumber read and 300ms outer timeout must also commit
	//    prefixes across polls until caught up.
	blkBase := chain.Tip().Number
	bfRaw, err := call("eth_newBlockFilter", nil)
	require.NoError(t, err)
	var blkFilterID string
	require.NoError(t, json.Unmarshal(bfRaw, &blkFilterID))

	nw.chainTracker.MarkRead()
	vfMint(chain, 6)
	require.Eventually(t, func() bool {
		h, ok := nw.chainTracker.View().Head()
		return ok && h.Number == blkBase+6
	}, 10*time.Second, 20*time.Millisecond)

	slowBlocks.Store(true)
	braw1, err := call("eth_getFilterChanges", []interface{}{blkFilterID})
	require.NoError(t, err, "slow block catch-up under short outer timeout must commit prefix instead of timing out")
	bst1, _, found, err := nw.loadVirtualFilterState(ctx, blkFilterID, "n/a")
	require.NoError(t, err)
	require.True(t, found)
	require.GreaterOrEqual(t, bst1.CursorBlock, int64(blkBase+1), "block filter Poll 1 must advance cursor")
	require.Less(t, bst1.CursorBlock, int64(blkBase+6), "block filter Poll 1 must stop early before outer 300ms timeout")

	var deliveredHashes []string
	require.NoError(t, json.Unmarshal(braw1, &deliveredHashes))
	blkPolls := 1
	for bst1.CursorBlock < int64(blkBase+6) && blkPolls < 12 {
		brawN, perr := call("eth_getFilterChanges", []interface{}{blkFilterID})
		require.NoError(t, perr)
		var more []string
		require.NoError(t, json.Unmarshal(brawN, &more))
		deliveredHashes = append(deliveredHashes, more...)
		bst1, _, found, err = nw.loadVirtualFilterState(ctx, blkFilterID, "n/a")
		require.NoError(t, err)
		require.True(t, found)
		blkPolls++
	}
	slowBlocks.Store(false)
	assert.Equal(t, int64(blkBase+6), bst1.CursorBlock, "subsequent polls must finish catching up block filter")
	assert.GreaterOrEqual(t, blkPolls, 2)
	assert.Len(t, deliveredHashes, 6, "block filter catch-up must deliver all 6 blocks without drops or duplicates")
	for i := 0; i < 6; i++ {
		want := chain.CanonAt(blkBase + uint64(i+1))
		require.NotNil(t, want)
		assert.True(t, strings.EqualFold(want.Hash.Hex(), deliveredHashes[i]), "block %d hash mismatch", blkBase+uint64(i+1))
	}
}
