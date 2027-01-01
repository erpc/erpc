package erpc

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/thirdparty"
	"github.com/erpc/erpc/upstream"
	"github.com/erpc/erpc/util"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupLvrAndHeldReceiptsNetwork(
	t *testing.T,
	ctx context.Context,
	projectID string,
	timeout time.Duration,
	upstreamEndpoints []string,
) *Network {
	t.Helper()
	rlr, err := upstream.NewRateLimitersRegistry(ctx, &common.RateLimiterConfig{}, &log.Logger)
	require.NoError(t, err)
	ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: "memory",
			Memory: &common.MemoryConnectorConfig{MaxItems: 100000, MaxTotalSize: "10MB"},
		},
	})
	require.NoError(t, err)

	upsCfgs := make([]*common.UpstreamConfig, 0, len(upstreamEndpoints))
	ids := make([]string, 0, len(upstreamEndpoints))
	for i, ep := range upstreamEndpoints {
		id := "rpc" + string(rune('1'+i))
		ids = append(ids, id)
		upsCfgs = append(upsCfgs, &common.UpstreamConfig{
			Id:       id,
			Type:     common.UpstreamTypeEvm,
			Endpoint: ep,
			Evm: &common.EvmUpstreamConfig{
				ChainId:             123,
				StatePollerInterval: common.Duration(200 * time.Millisecond),
				StatePollerDebounce: common.Duration(50 * time.Millisecond),
			},
		})
	}

	failsafe := []*common.FailsafeConfig{{
		MatchMethod: "*",
		Timeout:     &common.TimeoutPolicyConfig{Duration: common.NewStaticDuration(timeout)},
		Retry: &common.RetryPolicyConfig{
			MaxAttempts: 3,
			Delay:       common.Duration(10 * time.Millisecond),
			EmptyResultAccept: []string{},
		},
	}}

	reg, err := NewProjectsRegistry(ctx, &log.Logger, []*common.ProjectConfig{{
		Id: projectID,
		Networks: []*common.NetworkConfig{{
			Architecture: common.ArchitectureEvm,
			Evm:          &common.EvmNetworkConfig{ChainId: 123},
			Failsafe:     failsafe,
		}},
		Upstreams: upsCfgs,
	}}, ssr, nil, nil, rlr, thirdparty.NewVendorsRegistry(), nil, nil)
	require.NoError(t, err)
	reg.Bootstrap(ctx)

	prj, err := reg.GetProject(projectID)
	require.NoError(t, err)
	nw, err := prj.GetNetwork(ctx, util.EvmNetworkId(123))
	require.NoError(t, err)
	nw.PinUpstreamOrderForTest(ids...)
	return nw
}

func newSimpleEvmMockServer(t *testing.T, handler func(method string, id interface{}, r *http.Request) (interface{}, bool)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ID     interface{} `json:"id"`
			Method string      `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		switch body.Method {
		case "eth_chainId":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"jsonrpc": "2.0", "id": body.ID, "result": "0x7b"})
			return
		case "eth_blockNumber":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"jsonrpc": "2.0", "id": body.ID, "result": "0x64"})
			return
		case "eth_getBlockByNumber":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      body.ID,
				"result": map[string]interface{}{
					"number":    "0x64",
					"hash":      "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
					"timestamp": "0x67000000",
				},
			})
			return
		}
		if res, ok := handler(body.Method, body.ID, r); ok {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"jsonrpc": "2.0", "id": body.ID, "result": res})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"jsonrpc": "2.0", "id": body.ID, "result": nil})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestNetwork_MidFailoverTimeoutSuppressesNullLVRAndPropagatesToMultiplexer
// verifies that when upstream 1 answers null (ResultAbsent) for a block-by-hash
// lookup and failover to upstream 2 times out before completing, Network.Forward
// returns the timeout error instead of resurrecting upstream 1's unaccepted
// null as HTTP 200, and propagates the same error to multiplexer followers.
func TestNetwork_MidFailoverTimeoutSuppressesNullLVRAndPropagatesToMultiplexer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	enteredSlow := make(chan struct{}, 2)
	u1 := newSimpleEvmMockServer(t, func(method string, id interface{}, r *http.Request) (interface{}, bool) {
		if method == "eth_getBlockByHash" {
			return nil, true
		}
		return nil, false
	})
	u2 := newSimpleEvmMockServer(t, func(method string, id interface{}, r *http.Request) (interface{}, bool) {
		if method == "eth_getBlockByHash" {
			select {
			case enteredSlow <- struct{}{}:
			default:
			}
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
			return nil, true
		}
		return nil, false
	})

	nw := setupLvrAndHeldReceiptsNetwork(t, ctx, "lvr_timeout_mlx", 250*time.Millisecond, []string{u1.URL, u2.URL})
	for _, u := range nw.upstreamsRegistry.GetNetworkUpstreams(ctx, nw.networkId) {
		require.Eventually(t, func() bool {
			return u.EvmStatePoller().LatestBlock() >= 100
		}, 3*time.Second, 10*time.Millisecond)
	}

	const payload = `{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByHash","params":["0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",false]}`

	var wg sync.WaitGroup
	errs := make([]error, 2)
	resps := make([]*common.NormalizedResponse, 2)

	wg.Add(2)
	go func() {
		defer wg.Done()
		req := common.NewNormalizedRequest([]byte(payload))
		resps[0], errs[0] = nw.Forward(ctx, req)
	}()
	go func() {
		defer wg.Done()
		<-enteredSlow
		req := common.NewNormalizedRequest([]byte(payload))
		resps[1], errs[1] = nw.Forward(ctx, req)
	}()
	wg.Wait()

	for i := range errs {
		assert.Nil(t, resps[i], "caller %d must not receive resurrected null LVR on timeout", i)
		require.Error(t, errs[i], "caller %d must receive timeout error", i)
	}
}

// TestNetwork_MidFailoverCancelSuppressesNullLVR verifies that caller
// cancellation during failover after an unaccepted null LVR returns the
// cancellation error instead of HTTP 200 null.
func TestNetwork_MidFailoverCancelSuppressesNullLVR(t *testing.T) {
	baseCtx, baseCancel := context.WithCancel(context.Background())
	t.Cleanup(baseCancel)

	enteredSlow := make(chan struct{}, 1)
	u1 := newSimpleEvmMockServer(t, func(method string, id interface{}, r *http.Request) (interface{}, bool) {
		if method == "eth_getBlockByHash" {
			return nil, true
		}
		return nil, false
	})
	u2 := newSimpleEvmMockServer(t, func(method string, id interface{}, r *http.Request) (interface{}, bool) {
		if method == "eth_getBlockByHash" {
			select {
			case enteredSlow <- struct{}{}:
			default:
			}
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
			return nil, true
		}
		return nil, false
	})

	nw := setupLvrAndHeldReceiptsNetwork(t, baseCtx, "lvr_cancel", 3*time.Second, []string{u1.URL, u2.URL})
	for _, u := range nw.upstreamsRegistry.GetNetworkUpstreams(baseCtx, nw.networkId) {
		require.Eventually(t, func() bool {
			return u.EvmStatePoller().LatestBlock() >= 100
		}, 3*time.Second, 10*time.Millisecond)
	}

	reqCtx, reqCancel := context.WithCancel(baseCtx)
	go func() {
		<-enteredSlow
		reqCancel()
	}()

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByHash","params":["0xcccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",false]}`))
	resp, err := nw.Forward(reqCtx, req)
	assert.Nil(t, resp, "canceled failover must not return resurrected null LVR")
	require.Error(t, err)
}

// TestNetwork_GenuineExhaustionPreservesNullLVR verifies that when all
// upstreams are genuinely exhausted without cancellation or timeout (such as a
// pending transaction returning null everywhere), the LVR null fallback is
// still returned cleanly.
func TestNetwork_GenuineExhaustionPreservesNullLVR(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	u1 := newSimpleEvmMockServer(t, func(method string, id interface{}, r *http.Request) (interface{}, bool) {
		if method == "eth_getTransactionReceipt" {
			return nil, true
		}
		return nil, false
	})
	u2 := newSimpleEvmMockServer(t, func(method string, id interface{}, r *http.Request) (interface{}, bool) {
		if method == "eth_getTransactionReceipt" {
			return nil, true
		}
		return nil, false
	})

	nw := setupLvrAndHeldReceiptsNetwork(t, ctx, "lvr_exhausted_ok", 3*time.Second, []string{u1.URL, u2.URL})
	for _, u := range nw.upstreamsRegistry.GetNetworkUpstreams(ctx, nw.networkId) {
		require.Eventually(t, func() bool {
			return u.EvmStatePoller().LatestBlock() >= 100
		}, 3*time.Second, 10*time.Millisecond)
	}

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionReceipt","params":["0xdddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"]}`))
	resp, err := nw.Forward(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, resp)
	defer resp.Release()
	assert.Equal(t, common.ResultAbsent, resp.ResultPresence())
}

// TestNetwork_HeldBlockReceiptsNullSweepsToThirdHolder verifies that on a held
// block above Firm, null (ResultAbsent) answers to eth_getBlockReceipts from
// the first two upstreams convert to ErrEndpointMissingData and sweep the third
// holder via bandNext instead of stopping at MissFinal and serving null.
func TestNetwork_HeldBlockReceiptsNullSweepsToThirdHolder(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	var hits1, hits2, hits3 atomic.Int32
	u1 := newSimpleEvmMockServer(t, func(method string, id interface{}, r *http.Request) (interface{}, bool) {
		if method == "eth_getBlockReceipts" {
			hits1.Add(1)
			return nil, true
		}
		return nil, false
	})
	u2 := newSimpleEvmMockServer(t, func(method string, id interface{}, r *http.Request) (interface{}, bool) {
		if method == "eth_getBlockReceipts" {
			hits2.Add(1)
			return nil, true
		}
		return nil, false
	})
	u3 := newSimpleEvmMockServer(t, func(method string, id interface{}, r *http.Request) (interface{}, bool) {
		if method == "eth_getBlockReceipts" {
			hits3.Add(1)
			return []map[string]interface{}{{"transactionHash": "0x1234", "blockNumber": "0x64"}}, true
		}
		return nil, false
	})

	nw := setupLvrAndHeldReceiptsNetwork(t, ctx, "held_receipts_sweep", 3*time.Second, []string{u1.URL, u2.URL, u3.URL})
	for _, u := range nw.upstreamsRegistry.GetNetworkUpstreams(ctx, nw.networkId) {
		require.Eventually(t, func() bool {
			return u.EvmStatePoller().LatestBlock() >= 100
		}, 3*time.Second, 10*time.Millisecond)
	}
	// Announce block 100 as above Firm (Firm=90, Latest=100) and mark it Held
	// on the request's head refusal so the held-block sweep path exercises.
	nw.servedTipAll.head.Store(&common.EvmHead{Latest: 100, Firm: 90, Finalized: 90})

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockReceipts","params":["0x64"]}`))
	req.TakeHeadRefusal(&common.HeadRefusal{
		Rule:  common.HeadThin,
		Block: 100,
		Held:  true,
	})
	resp, err := nw.Forward(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, resp)
	defer resp.Release()

	assert.GreaterOrEqual(t, hits1.Load(), int32(1), "rpc1 tried")
	assert.GreaterOrEqual(t, hits2.Load(), int32(1), "rpc2 tried")
	assert.GreaterOrEqual(t, hits3.Load(), int32(1), "rpc3 must be swept via bandNext instead of stopping at MissFinal")
	assert.Equal(t, common.ResultPresent, resp.ResultPresence())
	jrr, jerr := resp.JsonRpcResponse(ctx)
	require.NoError(t, jerr)
	assert.Contains(t, string(jrr.GetResultBytes()), `"0x1234"`)
}
