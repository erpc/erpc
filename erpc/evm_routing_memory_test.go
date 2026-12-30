package erpc

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	bdsevm "github.com/blockchain-data-standards/manifesto/evm"
	"github.com/erpc/erpc/architecture/evm"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/health"
	"github.com/erpc/erpc/thirdparty"
	"github.com/erpc/erpc/upstream"
	"github.com/erpc/erpc/util"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func newEvmRoutingTestNetwork(
	t *testing.T,
	ctx context.Context,
	upCfgs []*common.UpstreamConfig,
	failsafe []*common.FailsafeConfig,
) *Network {
	t.Helper()
	rlr, err := upstream.NewRateLimitersRegistry(ctx, &common.RateLimiterConfig{}, &log.Logger)
	require.NoError(t, err)
	mt := health.NewTracker(&log.Logger, "prjA", 2*time.Second)
	vr := thirdparty.NewVendorsRegistry()
	pr, err := thirdparty.NewProvidersRegistry(&log.Logger, vr, nil, nil)
	require.NoError(t, err)

	sharedStateCfg := &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: common.DriverMemory,
			Memory: &common.MemoryConnectorConfig{
				MaxItems:     100_000,
				MaxTotalSize: "64MB",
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

	upr := upstream.NewUpstreamsRegistry(ctx, &log.Logger, "prjA", upCfgs, ssr, rlr, vr, pr, nil, mt, nil)
	upr.Bootstrap(ctx)

	ntwCfg := &common.NetworkConfig{
		Architecture: common.ArchitectureEvm,
		Evm: &common.EvmNetworkConfig{
			ChainId: 8453,
		},
		Failsafe: failsafe,
	}
	network, err := NewNetwork(ctx, &log.Logger, "prjA", ntwCfg, rlr, upr, mt, nil)
	require.NoError(t, err)
	stopAtEnd(t, network)
	require.NoError(t, upr.PrepareUpstreamsForNetwork(ctx, util.EvmNetworkId(8453)))
	require.NoError(t, network.Bootstrap(ctx))
	network.PinUpstreamOrderForTest()
	return network
}

func startFakeEvmServer(t *testing.T, handler func(method string, params []json.RawMessage) (any, *jsonRpcErr)) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	return startFakeEvmServerWithHeads(t, "0x500", "0x400", handler)
}

func startFakeEvmServerWithHeads(t *testing.T, latestHex, finalizedHex string, handler func(method string, params []json.RawMessage) (any, *jsonRpcErr)) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any               `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "eth_chainId":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": "0x2105"})
			return
		case "eth_syncing":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": false})
			return
		case "eth_blockNumber":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": latestHex})
			return
		case "eth_getBlockByNumber":
			if len(req.Params) > 0 {
				var tag string
				if json.Unmarshal(req.Params[0], &tag) == nil && (tag == "latest" || tag == "finalized") {
					num := latestHex
					if tag == "finalized" {
						num = finalizedHex
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"jsonrpc": "2.0", "id": req.ID,
						"result": map[string]any{"number": num, "hash": "0x" + strings.Repeat("aa", 32)},
					})
					return
				}
			}
		}
		calls.Add(1)
		res, rpcErr := handler(req.Method, req.Params)
		if rpcErr != nil {
			if rpcErr.HTTPStatus != 0 {
				w.WriteHeader(rpcErr.HTTPStatus)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": rpcErr})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res})
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

type jsonRpcErr struct {
	HTTPStatus int    `json:"-"`
	Code       int    `json:"code"`
	Message    string `json:"message"`
	Data       any    `json:"data,omitempty"`
}

func TestEvmRoutingMemory_BlockHashAvailabilityAndRecentPreserved(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	oldHash := "0x" + strings.Repeat("11", 32)
	recentHash := "0x" + strings.Repeat("22", 32)
	unseenHash := "0x" + strings.Repeat("33", 32)

	origMissingTTL := missingBlockHashTTL
	missingBlockHashTTL = 30 * time.Millisecond
	t.Cleanup(func() { missingBlockHashTTL = origMissingTTL })

	readerSrv, readerCalls := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
		switch method {
		case "eth_getBlockByNumber":
			return map[string]any{"number": "0x44c", "hash": recentHash}, nil
		case "eth_call":
			if strings.Contains(string(params[1]), unseenHash) {
				return nil, &jsonRpcErr{Code: -32000, Message: "requested data is not available on this reader: unknown_hash"}
			}
			return "0x0000000000000000000000000000000000000000000000000000000000000001", nil
		}
		return nil, &jsonRpcErr{Code: -32000, Message: "missing"}
	})
	archiveSrv, archiveCalls := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
		switch method {
		case "eth_getBlockByNumber":
			return map[string]any{"number": "0x64", "hash": oldHash}, nil
		case "eth_call":
			return "0x0000000000000000000000000000000000000000000000000000000000000002", nil
		}
		return nil, &jsonRpcErr{Code: -32000, Message: "missing"}
	})

	upCfgs := []*common.UpstreamConfig{
		{
			Id:       "a-reader",
			Type:     common.UpstreamTypeEvm,
			Endpoint: readerSrv.URL,
			Evm: &common.EvmUpstreamConfig{
				ChainId:             8453,
				StatePollerInterval: common.Duration(time.Hour),
				BlockAvailability: &common.EvmBlockAvailabilityConfig{
					Lower: &common.EvmAvailabilityBoundConfig{ExactBlock: i64(1000)},
				},
			},
		},
		{
			Id:       "b-archive",
			Type:     common.UpstreamTypeEvm,
			Endpoint: archiveSrv.URL,
			Evm: &common.EvmUpstreamConfig{
				ChainId:             8453,
				StatePollerInterval: common.Duration(time.Hour),
			},
		},
	}

	network := newEvmRoutingTestNetwork(t, ctx, upCfgs, nil)

	// 1. Learn oldHash -> 100 (0x64) passively from eth_getBlockByNumber served by b-archive.
	blkOldReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["0x64",false]}`))
	blkOldReq.SetNetwork(network)
	resp, err := network.Forward(ctx, blkOldReq)
	require.NoError(t, err)
	resp.Release()
	assert.Equal(t, int64(100), network.resolveBlockHashNumber(oldHash))
	assert.Equal(t, int64(100), network.resolveBlockHashNumber(strings.ToUpper(oldHash)))

	// 2. Learn recentHash -> 1100 (0x44c) passively from eth_getBlockByNumber served by a-reader.
	blkRecentReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":2,"method":"eth_getBlockByNumber","params":["0x44c",false]}`))
	blkRecentReq.SetNetwork(network)
	resp, err = network.Forward(ctx, blkRecentReq)
	require.NoError(t, err)
	resp.Release()
	assert.Equal(t, int64(1100), network.resolveBlockHashNumber(recentHash))

	// 3. eth_call with EIP-1898 {"blockHash": oldHash} must skip bounded a-reader with 0 calls.
	rBefore, aBefore := readerCalls.Load(), archiveCalls.Load()
	oldCall := common.NewNormalizedRequest([]byte(fmt.Sprintf(
		`{"jsonrpc":"2.0","id":3,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001"},{"blockHash":"%s"}]}`,
		oldHash)))
	oldCall.SetNetwork(network)
	assert.Equal(t, []string{"b-archive"}, network.eligibleUpstreamIDsForBoundary(ctx, "eth_call", oldCall))
	resp, err = network.Forward(ctx, oldCall)
	require.NoError(t, err)
	assert.Equal(t, "b-archive", resp.UpstreamId())
	resp.Release()
	assert.Equal(t, rBefore, readerCalls.Load(), "old blockHash below lower bound must not hit a-reader")
	assert.Equal(t, aBefore+1, archiveCalls.Load())

	// 4. eth_call with EIP-1898 {"blockHash": recentHash} must still route to a-reader.
	rBefore, aBefore = readerCalls.Load(), archiveCalls.Load()
	recentCall := common.NewNormalizedRequest([]byte(fmt.Sprintf(
		`{"jsonrpc":"2.0","id":4,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001"},{"blockHash":"%s"}]}`,
		recentHash)))
	recentCall.SetNetwork(network)
	assert.Nil(t, network.eligibleUpstreamIDsForBoundary(ctx, "eth_call", recentCall), "both upstreams eligible -> wildcard lane")
	resp, err = network.Forward(ctx, recentCall)
	require.NoError(t, err)
	assert.Equal(t, "a-reader", resp.UpstreamId())
	resp.Release()
	assert.Equal(t, rBefore+1, readerCalls.Load(), "recent blockHash within lower bound stays on a-reader")
	assert.Equal(t, aBefore, archiveCalls.Load())

	// 5. Cold-pod unseen blockHash: first call bounces once off bounded a-reader and succeeds on b-archive;
	// second call skips a-reader until missingBlockHashTTL expires.
	rBefore, aBefore = readerCalls.Load(), archiveCalls.Load()
	unseenCall1 := common.NewNormalizedRequest([]byte(fmt.Sprintf(
		`{"jsonrpc":"2.0","id":5,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001"},{"blockHash":"%s"}]}`,
		unseenHash)))
	unseenCall1.SetNetwork(network)
	resp, err = network.Forward(ctx, unseenCall1)
	require.NoError(t, err)
	assert.Equal(t, "b-archive", resp.UpstreamId())
	resp.Release()
	assert.Equal(t, rBefore+1, readerCalls.Load())
	assert.Equal(t, aBefore+1, archiveCalls.Load())

	unseenCall2 := common.NewNormalizedRequest([]byte(fmt.Sprintf(
		`{"jsonrpc":"2.0","id":6,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001"},{"blockHash":"%s"}]}`,
		unseenHash)))
	unseenCall2.SetNetwork(network)
	resp, err = network.Forward(ctx, unseenCall2)
	require.NoError(t, err)
	assert.Equal(t, "b-archive", resp.UpstreamId())
	resp.Release()
	assert.Equal(t, rBefore+1, readerCalls.Load(), "repeated unseen blockHash must skip bounded a-reader during TTL")
	assert.Equal(t, aBefore+2, archiveCalls.Load())

	time.Sleep(missingBlockHashTTL + 10*time.Millisecond)
	unseenCall3 := common.NewNormalizedRequest([]byte(fmt.Sprintf(
		`{"jsonrpc":"2.0","id":7,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001"},{"blockHash":"%s"}]}`,
		unseenHash)))
	unseenCall3.SetNetwork(network)
	resp, err = network.Forward(ctx, unseenCall3)
	require.NoError(t, err)
	resp.Release()
	assert.Equal(t, rBefore+2, readerCalls.Load(), "expired missing-hash memory retries a-reader")
}

func TestEvmRoutingMemory_PendingTagBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	origOff := pendingTagOffFor
	pendingTagOffFor = 40 * time.Millisecond
	t.Cleanup(func() { pendingTagOffFor = origOff })

	var readerPendingSupported atomic.Bool
	readerSrv, readerCalls := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
		if method == "eth_getTransactionCount" && len(params) >= 2 && strings.Contains(string(params[1]), `"pending"`) {
			if !readerPendingSupported.Load() {
				return nil, &jsonRpcErr{Code: -32000, Message: "requested data is not available on this reader: a pending nonce needs a transaction pool"}
			}
			return "0x9", nil
		}
		return "0x7", nil
	})
	fullSrv, fullCalls := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
		if method == "eth_getTransactionCount" && len(params) >= 2 && strings.Contains(string(params[1]), `"pending"`) {
			return "0x9", nil
		}
		return "0x7", nil
	})

	upCfgs := []*common.UpstreamConfig{
		{
			Id:       "a-reader",
			Type:     common.UpstreamTypeEvm,
			Endpoint: readerSrv.URL,
			Evm: &common.EvmUpstreamConfig{
				ChainId:             8453,
				StatePollerInterval: common.Duration(time.Hour),
			},
		},
		{
			Id:       "b-fullnode",
			Type:     common.UpstreamTypeEvm,
			Endpoint: fullSrv.URL,
			Evm: &common.EvmUpstreamConfig{
				ChainId:             8453,
				StatePollerInterval: common.Duration(time.Hour),
			},
		},
	}

	network := newEvmRoutingTestNetwork(t, ctx, upCfgs, nil)

	sendTxCount := func(tag string, useUpstream string) (*common.NormalizedResponse, error) {
		req := common.NewNormalizedRequest([]byte(fmt.Sprintf(
			`{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionCount","params":["0x0000000000000000000000000000000000000001","%s"]}`,
			tag)))
		if useUpstream != "" {
			req.SetDirectives(&common.RequestDirectives{UseUpstream: useUpstream})
		}
		req.SetNetwork(network)
		return network.Forward(ctx, req)
	}

	// First pendingMissingThreshold requests bounce off a-reader and succeed on b-fullnode, latching backoff.
	for i := 0; i < pendingMissingThreshold; i++ {
		resp, err := sendTxCount("pending", "")
		require.NoError(t, err)
		assert.Equal(t, "b-fullnode", resp.UpstreamId())
		resp.Release()
	}
	assert.Equal(t, int64(pendingMissingThreshold), readerCalls.Load())
	assert.Equal(t, int64(pendingMissingThreshold), fullCalls.Load())

	// Subsequent pending requests skip a-reader completely.
	for i := 0; i < 4; i++ {
		resp, err := sendTxCount("pending", "")
		require.NoError(t, err)
		assert.Equal(t, "b-fullnode", resp.UpstreamId())
		resp.Release()
	}
	assert.Equal(t, int64(pendingMissingThreshold), readerCalls.Load(), "backed-off a-reader receives 0 pending requests")
	assert.Equal(t, int64(pendingMissingThreshold+4), fullCalls.Load())

	// Latest requests on the same method still route to a-reader normally.
	resp, err := sendTxCount("latest", "")
	require.NoError(t, err)
	assert.Equal(t, "a-reader", resp.UpstreamId())
	resp.Release()
	assert.Equal(t, int64(pendingMissingThreshold+1), readerCalls.Load(), "latest tag stays on a-reader")

	// Explicit UseUpstream pin still reaches a-reader even while backed off.
	resp, err = sendTxCount("pending", "a-reader")
	require.Error(t, err)
	if resp != nil {
		resp.Release()
	}
	assert.Equal(t, int64(pendingMissingThreshold+2), readerCalls.Load(), "explicit UseUpstream pin is never dropped")

	// After expiry, if a-reader starts serving pending, backoff clears and a-reader keeps serving it.
	time.Sleep(pendingTagOffFor + 10*time.Millisecond)
	readerPendingSupported.Store(true)
	resp, err = sendTxCount("pending", "")
	require.NoError(t, err)
	assert.Equal(t, "a-reader", resp.UpstreamId())
	resp.Release()
	assert.False(t, network.pendingTagOff.isOff("a-reader", "eth_getTransactionCount", time.Now()))
}

func TestEvmRoutingMemory_BlockHashIndexUnit(t *testing.T) {
	var idx blockHashIndex
	h := "0x" + strings.Repeat("ab", 32)
	assert.Equal(t, int64(0), idx.lookup("not-a-hash"))
	assert.Equal(t, int64(0), idx.lookup(h))

	idx.record(h, 42)
	assert.Equal(t, int64(42), idx.lookup(h))
	assert.Equal(t, int64(42), idx.lookup("0X"+strings.Repeat("AB", 32)))

	// Fail-open when all upstreams are backed off for pending.
	n := &Network{cfg: &common.NetworkConfig{Architecture: common.ArchitectureEvm}}
	u1 := common.NewFakeUpstream("u1")
	u2 := common.NewFakeUpstream("u2")
	now := time.Now()
	for i := 0; i < pendingMissingThreshold; i++ {
		n.pendingTagOff.noteMissing("u1", "eth_getTransactionCount", now)
		n.pendingTagOff.noteMissing("u2", "eth_getTransactionCount", now)
	}
	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionCount","params":["0x1","pending"]}`))
	ups := []common.Upstream{u1, u2}
	assert.Equal(t, ups, n.filterPendingSupported(context.Background(), req, "eth_getTransactionCount", ups),
		"must fail open when every candidate upstream is backed off")

	// Passive learning from eth_getTransactionReceipt and eth_getBlockReceipts responses (including cache hits).
	txHash := "0x" + strings.Repeat("cc", 32)
	receiptReq := common.NewNormalizedRequest([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionReceipt","params":["%s"]}`, txHash)))
	receiptReq.SetNetwork(n)
	rcptHash := "0x" + strings.Repeat("dd", 32)
	receiptResp := common.NewNormalizedResponse().WithRequest(receiptReq).WithJsonRpcResponse(
		common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(fmt.Sprintf(`{"blockNumber":"0x12c","blockHash":"%s"}`, rcptHash)), nil),
	)
	n.noteBlockHash(context.Background(), receiptReq, receiptResp)
	assert.Equal(t, int64(300), n.resolveBlockHashNumber(rcptHash))

	blkRcptsReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":2,"method":"eth_getBlockReceipts","params":["0x190"]}`))
	blkRcptsReq.SetNetwork(n)
	blkRcptsHash := "0x" + strings.Repeat("ee", 32)
	blkRcptsResp := common.NewNormalizedResponse().WithRequest(blkRcptsReq).WithJsonRpcResponse(
		common.MustNewJsonRpcResponseFromBytes([]byte(`2`), []byte(fmt.Sprintf(`[{"blockNumber":"0x190","blockHash":"%s"}]`, blkRcptsHash)), nil),
	)
	n.noteBlockHash(context.Background(), blkRcptsReq, blkRcptsResp)
	assert.Equal(t, int64(400), n.resolveBlockHashNumber(blkRcptsHash))
}

func TestEvmRoutingMemory_PendingTagBackoff_Consensus(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	origOff := pendingTagOffFor
	pendingTagOffFor = time.Minute
	t.Cleanup(func() { pendingTagOffFor = origOff })

	readerSrv, readerCalls := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
		if method == "eth_getTransactionCount" && len(params) >= 2 && strings.Contains(string(params[1]), `"pending"`) {
			return nil, &jsonRpcErr{Code: -32000, Message: "requested data is not available on this reader: a pending nonce needs a transaction pool"}
		}
		return "0x7", nil
	})
	full1Srv, full1Calls := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
		time.Sleep(15 * time.Millisecond)
		return "0x9", nil
	})
	full2Srv, full2Calls := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
		time.Sleep(15 * time.Millisecond)
		return "0x9", nil
	})

	upCfgs := []*common.UpstreamConfig{
		{
			Id: "a-reader", Type: common.UpstreamTypeEvm, Endpoint: readerSrv.URL,
			Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
		},
		{
			Id: "b-full1", Type: common.UpstreamTypeEvm, Endpoint: full1Srv.URL,
			Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
		},
		{
			Id: "c-full2", Type: common.UpstreamTypeEvm, Endpoint: full2Srv.URL,
			Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
		},
	}
	failsafe := []*common.FailsafeConfig{{
		MatchMethod: "eth_getTransactionCount",
		Consensus: &common.ConsensusPolicyConfig{
			MaxParticipants:         2,
			AgreementThreshold:      1,
			DisputeBehavior:         common.ConsensusDisputeBehaviorAcceptMostCommonValidResult,
			LowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult,
			PreferHighestValueFor:   map[string][]string{"eth_getTransactionCount": {"result"}},
		},
	}}

	network := newEvmRoutingTestNetwork(t, ctx, upCfgs, failsafe)

	send := func(tag string) {
		req := common.NewNormalizedRequest([]byte(fmt.Sprintf(
			`{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionCount","params":["0x0000000000000000000000000000000000000001","%s"]}`, tag)))
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		require.NoError(t, err)
		resp.Release()
	}

	// Latch backoff under consensus(1, 2).
	for i := 0; i < pendingMissingThreshold; i++ {
		send("pending")
	}
	require.Equal(t, int64(pendingMissingThreshold), readerCalls.Load())
	assert.True(t, network.pendingTagOff.isOff("a-reader", "eth_getTransactionCount", time.Now()))

	// After latching, pending skips a-reader and fills both consensus slots with b-full1 + c-full2.
	rBefore := readerCalls.Load()
	f1Before, f2Before := full1Calls.Load(), full2Calls.Load()
	for i := 0; i < 3; i++ {
		send("pending")
	}
	assert.Equal(t, rBefore, readerCalls.Load(), "consensus pending requests must skip backed-off reader")
	assert.Greater(t, full1Calls.Load(), f1Before)
	assert.Greater(t, full2Calls.Load(), f2Before, "consensus fills the freed slot with the next mempool-capable upstream")

	// Latest still uses a-reader.
	send("latest")
	assert.Greater(t, readerCalls.Load(), rBefore, "latest tag stays on reader under consensus")
}

func TestEvmRoutingMemory_PendingStreakWindowAndNonWinnerReset(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 1. Streak decays after pendingStreakWindow so sporadic misses never latch.
	origWin := pendingStreakWindow
	pendingStreakWindow = 25 * time.Millisecond
	t.Cleanup(func() { pendingStreakWindow = origWin })

	var pb pendingTagBackoff
	t0 := time.Now()
	assert.False(t, pb.noteMissing("u1", "eth_getTransactionCount", t0))
	assert.False(t, pb.noteMissing("u1", "eth_getTransactionCount", t0.Add(5*time.Millisecond)))
	// Gap exceeds pendingStreakWindow: resets streak to 1 instead of latching at 3.
	assert.False(t, pb.noteMissing("u1", "eth_getTransactionCount", t0.Add(40*time.Millisecond)))
	assert.False(t, pb.isOff("u1", "eth_getTransactionCount", t0.Add(40*time.Millisecond)))

	// 2. Under consensus, a non-winner participant answering pending resets its streak.
	pendingStreakWindow = time.Minute
	var flakeyMiss atomic.Bool
	flakeyMiss.Store(true)
	fastWinnerSrv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
		return "0x9", nil
	})
	slowCapableSrv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
		if flakeyMiss.Load() {
			return nil, &jsonRpcErr{Code: -32000, Message: "requested data is not available"}
		}
		time.Sleep(15 * time.Millisecond)
		return "0x9", nil
	})

	upCfgs := []*common.UpstreamConfig{
		{
			Id: "a-fast", Type: common.UpstreamTypeEvm, Endpoint: fastWinnerSrv.URL,
			Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
		},
		{
			Id: "b-capable", Type: common.UpstreamTypeEvm, Endpoint: slowCapableSrv.URL,
			Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
		},
	}
	failsafe := []*common.FailsafeConfig{{
		MatchMethod: "eth_getTransactionCount",
		Consensus: &common.ConsensusPolicyConfig{
			MaxParticipants:         2,
			AgreementThreshold:      1,
			DisputeBehavior:         common.ConsensusDisputeBehaviorAcceptMostCommonValidResult,
			LowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult,
			PreferHighestValueFor:   map[string][]string{"eth_getTransactionCount": {"result"}},
		},
	}}
	network := newEvmRoutingTestNetwork(t, ctx, upCfgs, failsafe)
	sendPending := func() {
		req := common.NewNormalizedRequest([]byte(
			`{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionCount","params":["0x0000000000000000000000000000000000000001","pending"]}`))
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		require.NoError(t, err)
		resp.Release()
	}

	// 2 misses on b-capable (below threshold 3)
	sendPending()
	sendPending()
	// 1 agreement as non-winner (slower than a-fast) resets b-capable's streak
	flakeyMiss.Store(false)
	sendPending()
	time.Sleep(40 * time.Millisecond) // allow consensus analyzer slot for b-capable to finish
	// 1 more miss must not latch
	flakeyMiss.Store(true)
	sendPending()
	assert.False(t, network.pendingTagOff.isOff("b-capable", "eth_getTransactionCount", time.Now()),
		"a non-winning consensus success must reset the pending streak")
}

func TestEvmRoutingMemory_PendingZeroValueNotCountedAsMiss(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Upstream A answers valid "0x0" (new account whose first tx hasn't reached A's mempool yet),
	// while Upstream B answers "0x1" and wins under preferHighestValueFor.
	// Valid zero-valued answers must never latch pending backoff.
	zeroSrv, zeroCalls := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
		return "0x0", nil
	})
	oneSrv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
		return "0x1", nil
	})

	upCfgs := []*common.UpstreamConfig{
		{
			Id: "a-zero", Type: common.UpstreamTypeEvm, Endpoint: zeroSrv.URL,
			Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
		},
		{
			Id: "b-one", Type: common.UpstreamTypeEvm, Endpoint: oneSrv.URL,
			Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
		},
	}
	failsafe := []*common.FailsafeConfig{{
		MatchMethod: "eth_getTransactionCount",
		Consensus: &common.ConsensusPolicyConfig{
			MaxParticipants:         2,
			AgreementThreshold:      1,
			DisputeBehavior:         common.ConsensusDisputeBehaviorAcceptMostCommonValidResult,
			LowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult,
			PreferHighestValueFor:   map[string][]string{"eth_getTransactionCount": {"result"}},
		},
	}}
	network := newEvmRoutingTestNetwork(t, ctx, upCfgs, failsafe)

	for i := 0; i < pendingMissingThreshold+2; i++ {
		req := common.NewNormalizedRequest([]byte(
			`{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionCount","params":["0x0000000000000000000000000000000000000001","pending"]}`))
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		require.NoError(t, err)
		resp.Release()
	}
	assert.False(t, network.pendingTagOff.isOff("a-zero", "eth_getTransactionCount", time.Now()),
		"valid \"0x0\" pending answers must never trigger pending backoff")
	assert.GreaterOrEqual(t, zeroCalls.Load(), int64(pendingMissingThreshold+2),
		"a-zero must keep receiving pending requests")
}

type stubBlockCacheDAL struct {
	hitResp func(req *common.NormalizedRequest) *common.NormalizedResponse
}

func (s *stubBlockCacheDAL) Set(ctx context.Context, req *common.NormalizedRequest, resp *common.NormalizedResponse) error {
	return nil
}
func (s *stubBlockCacheDAL) Get(ctx context.Context, req *common.NormalizedRequest) (*common.NormalizedResponse, error) {
	return s.hitResp(req), nil
}
func (s *stubBlockCacheDAL) IsObjectNull() bool { return false }

func TestEvmRoutingMemory_CacheHitAndMethodPinIsolation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	oldHash := "0x" + strings.Repeat("55", 32)
	unseenHash := "0x" + strings.Repeat("66", 32)

	readerSrv, readerCalls := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
		if method == "eth_getCode" || method == "eth_call" {
			return nil, &jsonRpcErr{Code: -32000, Message: "requested data is not available on this reader"}
		}
		return "0x1", nil
	})
	archiveSrv, archiveCalls := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
		return "0x1234", nil
	})

	upCfgs := []*common.UpstreamConfig{
		{
			Id: "a-reader", Type: common.UpstreamTypeEvm, Endpoint: readerSrv.URL,
			Evm: &common.EvmUpstreamConfig{
				ChainId:             8453,
				StatePollerInterval: common.Duration(time.Hour),
				BlockAvailability: &common.EvmBlockAvailabilityConfig{
					Lower: &common.EvmAvailabilityBoundConfig{ExactBlock: i64(1000)},
				},
			},
		},
		{
			Id: "b-archive", Type: common.UpstreamTypeEvm, Endpoint: archiveSrv.URL,
			Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
		},
	}
	network := newEvmRoutingTestNetwork(t, ctx, upCfgs, nil)
	network.cacheDal = &stubBlockCacheDAL{
		hitResp: func(req *common.NormalizedRequest) *common.NormalizedResponse {
			m, _ := req.Method()
			if m != "eth_getBlockByHash" {
				return nil
			}
			return common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(
				common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(fmt.Sprintf(`{"number":"0x64","hash":"%s"}`, oldHash)), nil),
			)
		},
	}

	// Cache hit on eth_getBlockByHash populates blockHashes with zero upstream calls.
	rBefore, aBefore := readerCalls.Load(), archiveCalls.Load()
	blkReq := common.NewNormalizedRequest([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByHash","params":["%s",false]}`, oldHash)))
	blkReq.SetNetwork(network)
	resp, err := network.Forward(ctx, blkReq)
	require.NoError(t, err)
	resp.Release()
	assert.Equal(t, rBefore, readerCalls.Load())
	assert.Equal(t, aBefore, archiveCalls.Load())
	assert.Equal(t, int64(100), network.resolveBlockHashNumber(oldHash), "cache hit must populate blockHash index")

	// Subsequent eth_call with oldHash skips bounded reader.
	callReq := common.NewNormalizedRequest([]byte(fmt.Sprintf(
		`{"jsonrpc":"2.0","id":2,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001"},{"blockHash":"%s"}]}`, oldHash)))
	callReq.SetNetwork(network)
	resp, err = network.Forward(ctx, callReq)
	require.NoError(t, err)
	assert.Equal(t, "b-archive", resp.UpstreamId())
	resp.Release()
	assert.Equal(t, rBefore, readerCalls.Load(), "old blockHash learned from cache hit must skip bounded reader")

	// Missing-hash memory is scoped per method and bypassed for explicit UseUpstream pin.
	codeReq := common.NewNormalizedRequest([]byte(fmt.Sprintf(
		`{"jsonrpc":"2.0","id":3,"method":"eth_getCode","params":["0x0000000000000000000000000000000000000001",{"blockHash":"%s"}]}`, unseenHash)))
	codeReq.SetNetwork(network)
	resp, err = network.Forward(ctx, codeReq)
	require.NoError(t, err)
	resp.Release()
	assert.True(t, network.blockHashes.isMissing("a-reader", "eth_getCode", unseenHash, time.Now()))
	assert.False(t, network.blockHashes.isMissing("a-reader", "eth_call", unseenHash, time.Now()), "missing-hash cache must be method-scoped")

	// Explicit UseUpstream pin bypasses learned missing-hash skip.
	rBefore = readerCalls.Load()
	pinnedCode := common.NewNormalizedRequest([]byte(fmt.Sprintf(
		`{"jsonrpc":"2.0","id":4,"method":"eth_getCode","params":["0x0000000000000000000000000000000000000001",{"blockHash":"%s"}]}`, unseenHash)))
	pinnedCode.SetDirectives(&common.RequestDirectives{UseUpstream: "a-reader"})
	pinnedCode.SetNetwork(network)
	resp, err = network.Forward(ctx, pinnedCode)
	require.Error(t, err)
	if resp != nil {
		resp.Release()
	}
	assert.Equal(t, rBefore+1, readerCalls.Load(), "explicit UseUpstream pin must bypass learned missing-hash skip")
}

func TestGetLogsRangeMemory_TTLExpiry(t *testing.T) {
	t.Parallel()
	var mem getLogsRangeMemory
	base := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	applied, updated := mem.noteLimit("up-1", 1000, base)
	assert.True(t, updated)
	assert.Equal(t, int64(1000), applied)
	assert.Equal(t, int64(1000), mem.learned("up-1", base.Add(getLogsRangeLimitTTL-time.Second)))

	// Wider cap while tighter cap is active must NOT extend the tighter cap's TTL.
	applied, updated = mem.noteLimit("up-1", 2000, base.Add(getLogsRangeLimitTTL-time.Minute))
	assert.False(t, updated)
	assert.Equal(t, int64(1000), applied)
	assert.Equal(t, int64(0), mem.learned("up-1", base.Add(getLogsRangeLimitTTL)),
		"looser observations must not keep an obsolete tighter cap alive past its original TTL")

	// Re-seed and tighten cap, then verify expiry.
	applied, updated = mem.noteLimit("up-1", 1000, base.Add(2*getLogsRangeLimitTTL))
	assert.True(t, updated)
	applied, updated = mem.noteLimit("up-1", 500, base.Add(2*getLogsRangeLimitTTL+time.Minute))
	assert.True(t, updated)
	assert.Equal(t, int64(500), applied)
	assert.Equal(t, int64(500), mem.learned("up-1", base.Add(2*getLogsRangeLimitTTL+time.Minute+getLogsRangeLimitTTL-time.Second)))

	// At and after expiry, learned cap clears deterministically.
	assert.Equal(t, int64(0), mem.learned("up-1", base.Add(2*getLogsRangeLimitTTL+time.Minute+getLogsRangeLimitTTL)))
}

func TestEvmRoutingMemory_GetLogsLearnedMaxRange(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Use a generous TTL so race-enabled CI runs cannot expire mid-forward;
	// expiry itself is verified deterministically in TestGetLogsRangeMemory_TTLExpiry.
	origTTL := getLogsRangeLimitTTL
	getLogsRangeLimitTTL = 30 * time.Second
	t.Cleanup(func() { getLogsRangeLimitTTL = origTTL })

	var oversizedHits atomic.Int64
	var acceptedChunks atomic.Int64

	// Upstream enforces a 400-block max range below its static 5000 threshold.
	// Fake server head is 0x500 (1280).
	srv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
		if method != "eth_getLogs" || len(params) < 1 {
			return []any{}, nil
		}
		var filter map[string]any
		if err := json.Unmarshal(params[0], &filter); err != nil {
			return nil, &jsonRpcErr{Code: -32602, Message: "invalid params"}
		}
		fb, _ := strconv.ParseInt(filter["fromBlock"].(string), 0, 64)
		tb, _ := strconv.ParseInt(filter["toBlock"].(string), 0, 64)
		if tb-fb+1 > 400 {
			oversizedHits.Add(1)
			return nil, &jsonRpcErr{Code: -32602, Message: "query block range exceeds server limit, narrow your filter: 400"}
		}
		acceptedChunks.Add(1)
		return []any{}, nil
	})

	upCfgs := []*common.UpstreamConfig{
		{
			Id:       "a-strict-logs",
			Type:     common.UpstreamTypeEvm,
			Endpoint: srv.URL,
			Evm: &common.EvmUpstreamConfig{
				ChainId:             8453,
				StatePollerInterval: common.Duration(time.Hour),
				// Intentionally larger than upstream's actual 400-block cap.
				GetLogsAutoSplittingRangeThreshold: 5000,
			},
		},
	}

	network := newEvmRoutingTestNetwork(t, ctx, upCfgs, nil)
	splitOnErr := true
	network.cfg.Evm.GetLogsSplitOnError = &splitOnErr

	forwardWithPostHook := func(req *common.NormalizedRequest) (*common.NormalizedResponse, error) {
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		return evm.HandleNetworkPostForward(ctx, network, req, resp, err)
	}

	// First 800-block request (1..800) hits the upstream once (oversized), learns cap=400,
	// and succeeds via split-on-error (2 chunks of 400).
	req1 := common.NewNormalizedRequest([]byte(
		`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x1","toBlock":"0x320"}]}`))
	resp1, err := forwardWithPostHook(req1)
	require.NoError(t, err)
	resp1.Release()
	assert.Equal(t, int64(1), oversizedHits.Load(), "first request probes once before learning cap")
	assert.Equal(t, int64(400), network.LearnedGetLogsMaxRange("a-strict-logs"))

	// Second 1200-block request (1..1200, within 0x500 head) must pre-split directly into
	// 3 chunks of 400 with ZERO wasted oversized probes.
	oversizedBefore := oversizedHits.Load()
	chunksBefore := acceptedChunks.Load()
	req2 := common.NewNormalizedRequest([]byte(
		`{"jsonrpc":"2.0","id":2,"method":"eth_getLogs","params":[{"fromBlock":"0x1","toBlock":"0x4b0"}]}`))
	resp2, err := forwardWithPostHook(req2)
	require.NoError(t, err)
	resp2.Release()
	assert.Equal(t, oversizedBefore, oversizedHits.Load(), "learned cap must prevent repeated oversized probes")
	assert.Equal(t, chunksBefore+3, acceptedChunks.Load(), "1200-block range must pre-split into 3x400 chunks")
}

// Upstreams with proactive splitting disabled (getLogsAutoSplittingRangeThreshold <= 0)
// must stay reactive-only even after returning a deterministic block-range rejection.
func TestEvmRoutingMemory_GetLogsLearnedMaxRange_RespectsDisabledThreshold(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var oversizedHits atomic.Int64
	srv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
		if method != "eth_getLogs" || len(params) < 1 {
			return []any{}, nil
		}
		var filter map[string]any
		_ = json.Unmarshal(params[0], &filter)
		fb, _ := strconv.ParseInt(filter["fromBlock"].(string), 0, 64)
		tb, _ := strconv.ParseInt(filter["toBlock"].(string), 0, 64)
		if tb-fb+1 > 400 {
			oversizedHits.Add(1)
			return nil, &jsonRpcErr{Code: -32602, Message: "block range exceeds 400"}
		}
		return []any{}, nil
	})

	upCfgs := []*common.UpstreamConfig{
		{
			Id:       "a-no-proactive",
			Type:     common.UpstreamTypeEvm,
			Endpoint: srv.URL,
			Evm: &common.EvmUpstreamConfig{
				ChainId:                            8453,
				StatePollerInterval:                common.Duration(time.Hour),
				GetLogsAutoSplittingRangeThreshold: 0, // explicitly disabled
			},
		},
	}

	network := newEvmRoutingTestNetwork(t, ctx, upCfgs, nil)
	splitOnErr := false
	network.cfg.Evm.GetLogsSplitOnError = &splitOnErr

	for i := 1; i <= 2; i++ {
		req := common.NewNormalizedRequest([]byte(fmt.Sprintf(
			`{"jsonrpc":"2.0","id":%d,"method":"eth_getLogs","params":[{"fromBlock":"0x1","toBlock":"0x320"}]}`, i)))
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		require.Error(t, err)
		if resp != nil {
			resp.Release()
		}
	}
	assert.Equal(t, int64(0), network.LearnedGetLogsMaxRange("a-no-proactive"),
		"disabled proactive threshold must not record learned caps")
	assert.Equal(t, int64(2), oversizedHits.Load(),
		"disabled upstream must keep forwarding whole ranges without proactive splitting")
}

// A range spanning finalized..unfinalized on a network requiring consensus for
// unfinalized eth_getLogs must NOT be split by a learned cap (which would strip
// consensus from pieces below the finalized boundary).
func TestEvmRoutingMemory_GetLogsLearnedMaxRange_PreservesMixedFinalityConsensus(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Fake server latest = 0x500 (1280), finalized = 0x400 (1024).
	var up1Votes, up2Votes atomic.Int64
	makeHandler := func(counter *atomic.Int64) func(string, []json.RawMessage) (any, *jsonRpcErr) {
		return func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_getLogs" {
				counter.Add(1)
			}
			return []any{}, nil
		}
	}
	srv1, _ := startFakeEvmServer(t, makeHandler(&up1Votes))
	srv2, _ := startFakeEvmServer(t, makeHandler(&up2Votes))

	upCfgs := []*common.UpstreamConfig{
		{
			Id: "a-cons-1", Type: common.UpstreamTypeEvm, Endpoint: srv1.URL,
			Evm: &common.EvmUpstreamConfig{
				ChainId: 8453, StatePollerInterval: common.Duration(time.Hour),
				GetLogsAutoSplittingRangeThreshold: 5000,
			},
		},
		{
			Id: "b-cons-2", Type: common.UpstreamTypeEvm, Endpoint: srv2.URL,
			Evm: &common.EvmUpstreamConfig{
				ChainId: 8453, StatePollerInterval: common.Duration(time.Hour),
				GetLogsAutoSplittingRangeThreshold: 5000,
			},
		},
	}
	failsafe := []*common.FailsafeConfig{{
		MatchMethod:   "eth_getLogs",
		MatchFinality: []common.DataFinalityState{common.DataFinalityStateUnfinalized},
		Consensus: &common.ConsensusPolicyConfig{
			MaxParticipants:         2,
			AgreementThreshold:      2,
			DisputeBehavior:         common.ConsensusDisputeBehaviorReturnError,
			LowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorReturnError,
		},
	}}

	network := newEvmRoutingTestNetwork(t, ctx, upCfgs, failsafe)
	// Seed a tight learned cap (200) on a-cons-1 while static threshold is 5000.
	network.NoteGetLogsRangeLimit("a-cons-1", 200)

	// Request spans finalized (0x320 = 800 <= 1024) into unfinalized (0x4b0 = 1200 > 1024):
	// range width is 401 (> learned 200, <= static 5000). Consensus must run whole on both peers.
	req := common.NewNormalizedRequest([]byte(
		`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x320","toBlock":"0x4b0"}]}`))
	req.SetNetwork(network)
	resp, err := network.Forward(ctx, req)
	require.NoError(t, err)
	resp.Release()

	assert.Equal(t, int64(1), up1Votes.Load(), "consensus participant 1 must vote once on the full mixed-finality range")
	assert.Equal(t, int64(1), up2Votes.Load(), "consensus participant 2 must vote once on the full mixed-finality range")

	// Inverse case: consensus required ONLY on finalized eth_getLogs (not unfinalized).
	// An unfinalized mixed-finality parent (0x320..0x4b0) must NOT use a learned split
	// that would route a single-upstream-pinned finalized child into the 2-of-2 finalized quorum.
	t.Run("finalized-only consensus does not fail mixed-finality parent via pinned split", func(t *testing.T) {
		ctx2, cancel2 := context.WithCancel(context.Background())
		defer cancel2()

		var f1Calls, f2Calls atomic.Int64
		fSrv1, _ := startFakeEvmServer(t, makeHandler(&f1Calls))
		fSrv2, _ := startFakeEvmServer(t, makeHandler(&f2Calls))

		fUpCfgs := []*common.UpstreamConfig{
			{
				Id: "a-fin-1", Type: common.UpstreamTypeEvm, Endpoint: fSrv1.URL,
				Evm: &common.EvmUpstreamConfig{
					ChainId: 8453, StatePollerInterval: common.Duration(time.Hour),
					GetLogsAutoSplittingRangeThreshold: 5000,
				},
			},
			{
				Id: "b-fin-2", Type: common.UpstreamTypeEvm, Endpoint: fSrv2.URL,
				Evm: &common.EvmUpstreamConfig{
					ChainId: 8453, StatePollerInterval: common.Duration(time.Hour),
					GetLogsAutoSplittingRangeThreshold: 5000,
				},
			},
		}
		finFailsafe := []*common.FailsafeConfig{{
			MatchMethod:   "eth_getLogs",
			MatchFinality: []common.DataFinalityState{common.DataFinalityStateFinalized},
			Consensus: &common.ConsensusPolicyConfig{
				MaxParticipants:         2,
				AgreementThreshold:      2,
				DisputeBehavior:         common.ConsensusDisputeBehaviorReturnError,
				LowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorReturnError,
			},
		}}

		finNet := newEvmRoutingTestNetwork(t, ctx2, fUpCfgs, finFailsafe)
		finNet.NoteGetLogsRangeLimit("a-fin-1", 200)

		req2 := common.NewNormalizedRequest([]byte(
			`{"jsonrpc":"2.0","id":2,"method":"eth_getLogs","params":[{"fromBlock":"0x320","toBlock":"0x4b0"}]}`))
		req2.SetNetwork(finNet)
		resp2, err := finNet.Forward(ctx2, req2)
		require.NoError(t, err, "mixed-finality unfinalized parent must not split into a single-upstream finalized quorum failure")
		resp2.Release()
		assert.Equal(t, int64(1), f1Calls.Load(), "unsplit parent goes whole to upstream 1")
		assert.Equal(t, int64(0), f2Calls.Load())
	})

	// Differing provider finalized heights (provider a at 1200, provider b at 1000)
	// on a finalized-only 2-of-2 quorum: range 1050..1150 is unfinalized at the
	// network head (1000) yet finalized on provider a's own head (1200). Learned
	// caps must neither split this request into single-upstream pinned finalized
	// children nor learn new caps from consensus-configured networks.
	t.Run("finalized-only consensus with differing provider heads skips learned split and learning", func(t *testing.T) {
		ctx3, cancel3 := context.WithCancel(context.Background())
		defer cancel3()

		var aCalls, bCalls atomic.Int64
		var rejectTooWide atomic.Bool
		makeRangeHandler := func(counter *atomic.Int64) func(string, []json.RawMessage) (any, *jsonRpcErr) {
			return func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
				if method == "eth_getLogs" {
					counter.Add(1)
					if rejectTooWide.Load() {
						return nil, &jsonRpcErr{Code: -32602, Message: "query block range exceeds server limit, narrow your filter: 50"}
					}
				}
				return []any{}, nil
			}
		}

		// Provider a has finalized=1200 (0x4b0), provider b has finalized=1000 (0x3e8);
		// both have latest=1400 (0x578). With a 2-upstream network, served finalized is 1000.
		aSrv, _ := startFakeEvmServerWithHeads(t, "0x578", "0x4b0", makeRangeHandler(&aCalls))
		bSrv, _ := startFakeEvmServerWithHeads(t, "0x578", "0x3e8", makeRangeHandler(&bCalls))

		dUpCfgs := []*common.UpstreamConfig{
			{
				Id: "a-ahead-fin", Type: common.UpstreamTypeEvm, Endpoint: aSrv.URL,
				Evm: &common.EvmUpstreamConfig{
					ChainId: 8453, StatePollerInterval: common.Duration(time.Hour),
					GetLogsAutoSplittingRangeThreshold: 5000,
				},
			},
			{
				Id: "b-behind-fin", Type: common.UpstreamTypeEvm, Endpoint: bSrv.URL,
				Evm: &common.EvmUpstreamConfig{
					ChainId: 8453, StatePollerInterval: common.Duration(time.Hour),
					GetLogsAutoSplittingRangeThreshold: 5000,
				},
			},
		}
		dFailsafe := []*common.FailsafeConfig{{
			MatchMethod:   "eth_getLogs",
			MatchFinality: []common.DataFinalityState{common.DataFinalityStateFinalized},
			Consensus: &common.ConsensusPolicyConfig{
				MaxParticipants:         2,
				AgreementThreshold:      2,
				DisputeBehavior:         common.ConsensusDisputeBehaviorReturnError,
				LowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorReturnError,
			},
		}}

		dNet := newEvmRoutingTestNetwork(t, ctx3, dUpCfgs, dFailsafe)
		// Seed a tight learned cap (50) on a-ahead-fin (the first-picked upstream whose
		// own finalized head 1200 is above the request range 1050..1150).
		dNet.NoteGetLogsRangeLimit("a-ahead-fin", 50)

		// 1050 (0x41a) .. 1150 (0x47e), width 101 (> learned 50, <= static 5000).
		req3 := common.NewNormalizedRequest([]byte(
			`{"jsonrpc":"2.0","id":3,"method":"eth_getLogs","params":[{"fromBlock":"0x41a","toBlock":"0x47e"}]}`))
		req3.SetNetwork(dNet)
		resp3, err := dNet.Forward(ctx3, req3)
		require.NoError(t, err, "differing provider finalized heads must not fail via single-upstream pinned split")
		resp3.Release()
		assert.Equal(t, int64(1), aCalls.Load(), "unsplit parent goes whole to a-ahead-fin")
		assert.Equal(t, int64(0), bCalls.Load())

		// Consensus range-limit rejection on a consensus-configured network must NOT record a learned cap.
		rejectTooWide.Store(true)
		req4 := common.NewNormalizedRequest([]byte(
			`{"jsonrpc":"2.0","id":4,"method":"eth_getLogs","params":[{"fromBlock":"0x1","toBlock":"0x12c"}]}`))
		req4.SetNetwork(dNet)
		resp4, err := dNet.Forward(ctx3, req4)
		require.Error(t, err)
		if resp4 != nil {
			resp4.Release()
		}
		assert.Equal(t, int64(0), dNet.LearnedGetLogsMaxRange("b-behind-fin"),
			"consensus-configured networks must not record learned caps from range-limit rejections")
	})
}

type fakeBdsBlockServer struct {
	bdsevm.UnimplementedRPCQueryServiceServer
	chainID        uint64
	supportSafe    atomic.Bool
	safeCalls      atomic.Int64
	pendingCalls   atomic.Int64
	latestCalls    atomic.Int64
	numericCalls   atomic.Int64
	finalizedCalls atomic.Int64
}

func (s *fakeBdsBlockServer) ChainId(context.Context, *bdsevm.ChainIdRequest) (*bdsevm.ChainIdResponse, error) {
	return &bdsevm.ChainIdResponse{ChainId: s.chainID}, nil
}

func (s *fakeBdsBlockServer) GetBlockByNumber(_ context.Context, req *bdsevm.GetBlockByNumberRequest) (*bdsevm.GetBlockResponse, error) {
	tag := req.GetBlockNumber()
	switch tag {
	case "safe":
		s.safeCalls.Add(1)
		if !s.supportSafe.Load() {
			return nil, status.Error(codes.Unimplemented, "block tag 'safe' not supported")
		}
		return &bdsevm.GetBlockResponse{Block: &bdsevm.BlockHeader{Number: 100, Hash: make([]byte, 32)}}, nil
	case "pending":
		s.pendingCalls.Add(1)
		return nil, status.Error(codes.Unimplemented, "block tag 'pending' not supported")
	case "finalized":
		s.finalizedCalls.Add(1)
		return nil, status.Error(codes.Unimplemented, "block tag 'finalized' not supported")
	case "latest":
		s.latestCalls.Add(1)
		return &bdsevm.GetBlockResponse{Block: &bdsevm.BlockHeader{Number: 120, Hash: make([]byte, 32)}}, nil
	default:
		s.numericCalls.Add(1)
		return &bdsevm.GetBlockResponse{Block: &bdsevm.BlockHeader{Number: 16, Hash: make([]byte, 32)}}, nil
	}
}

func TestEvmRoutingMemory_UnsupportedBlockTagBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	origOff := unsupportedTagOffFor
	unsupportedTagOffFor = 50 * time.Millisecond
	t.Cleanup(func() { unsupportedTagOffFor = origOff })

	// Start a gRPC BDS upstream configured with allowMethods: ["eth_getBlockByNumber"]
	// that supports numeric blocks and "latest" but returns UNIMPLEMENTED on "safe"/"pending"/"finalized".
	bdsSrv := &fakeBdsBlockServer{chainID: 8453}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	grpcSrv := grpc.NewServer()
	bdsevm.RegisterRPCQueryServiceServer(grpcSrv, bdsSrv)
	go func() { _ = grpcSrv.Serve(lis) }()
	t.Cleanup(grpcSrv.Stop)

	var fallbackSafeCalls, fallbackPendingCalls atomic.Int64
	var fallbackRejectPending atomic.Bool
	fallbackSrv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
		if method == "eth_getBlockByNumber" && len(params) >= 1 {
			p0 := strings.Trim(string(params[0]), `"`)
			switch p0 {
			case "safe":
				fallbackSafeCalls.Add(1)
				return map[string]any{"number": "0x64", "hash": "0x" + strings.Repeat("aa", 32)}, nil
			case "pending":
				fallbackPendingCalls.Add(1)
				if fallbackRejectPending.Load() {
					return nil, &jsonRpcErr{Code: -32601, Message: "block tag 'pending' not supported"}
				}
				return map[string]any{"number": "0x79", "hash": "0x" + strings.Repeat("bb", 32)}, nil
			}
			return map[string]any{"number": "0x78", "hash": "0x" + strings.Repeat("cc", 32)}, nil
		}
		return "0x1", nil
	})

	upCfgs := []*common.UpstreamConfig{
		{
			Id:            "a-bds",
			Type:          common.UpstreamTypeEvm,
			Endpoint:      "grpc://" + lis.Addr().String(),
			IgnoreMethods: []string{"*"},
			AllowMethods:  []string{"eth_getBlockByNumber"},
			Evm: &common.EvmUpstreamConfig{
				ChainId:             8453,
				StatePollerInterval: common.Duration(time.Hour),
			},
		},
		{
			Id:       "b-fallback",
			Type:     common.UpstreamTypeEvm,
			Endpoint: fallbackSrv.URL,
			Evm: &common.EvmUpstreamConfig{
				ChainId:             8453,
				StatePollerInterval: common.Duration(time.Hour),
			},
		},
	}

	network := newEvmRoutingTestNetwork(t, ctx, upCfgs, nil)

	sendBlock := func(tag, useUpstream string) (*common.NormalizedResponse, error) {
		req := common.NewNormalizedRequest([]byte(fmt.Sprintf(
			`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["%s",false]}`, tag)))
		if useUpstream != "" {
			req.SetDirectives(&common.RequestDirectives{UseUpstream: useUpstream})
		}
		req.SetNetwork(network)
		return network.Forward(ctx, req)
	}

	// 1. First "safe" request hits a-bds once (UNIMPLEMENTED), fails over to b-fallback,
	// and synchronously latches per-(upstream, method, tag) backoff.
	resp, err := sendBlock("safe", "")
	require.NoError(t, err)
	assert.Equal(t, "b-fallback", resp.UpstreamId())
	resp.Release()
	assert.Equal(t, int64(1), bdsSrv.safeCalls.Load())
	assert.Equal(t, int64(1), fallbackSafeCalls.Load())

	// 2. Subsequent "safe" requests skip a-bds completely (0 additional BDS calls)
	// despite allowMethods listing eth_getBlockByNumber and autoIgnoreUnsupportedMethods off.
	for i := 0; i < 5; i++ {
		resp, err = sendBlock("safe", "")
		require.NoError(t, err)
		assert.Equal(t, "b-fallback", resp.UpstreamId())
		resp.Release()
	}
	assert.Equal(t, int64(1), bdsSrv.safeCalls.Load(), "backed-off BDS upstream must receive 0 repeat safe calls")
	assert.Equal(t, int64(6), fallbackSafeCalls.Load())

	// 3. Concrete numeric block reads still route to a-bds normally.
	numBefore := bdsSrv.numericCalls.Load()
	resp, err = sendBlock("0x10", "")
	require.NoError(t, err)
	assert.Equal(t, "a-bds", resp.UpstreamId())
	resp.Release()
	assert.Equal(t, numBefore+1, bdsSrv.numericCalls.Load(), "numeric eth_getBlockByNumber must stay on a-bds")

	// 4. Explicit UseUpstream pin still reaches a-bds even while backed off.
	resp, err = sendBlock("safe", "a-bds")
	require.Error(t, err)
	if resp != nil {
		resp.Release()
	}
	assert.Equal(t, int64(2), bdsSrv.safeCalls.Load(), "explicit UseUpstream pin is never dropped")

	// 5. Fail-open when EVERY upstream returns ErrEndpointUnsupported for a tag.
	fallbackRejectPending.Store(true)
	resp, err = sendBlock("pending", "")
	require.Error(t, err)
	assert.True(t, common.HasErrorCode(err, common.ErrCodeEndpointUnsupported), "got %v", err)
	if resp != nil {
		resp.Release()
	}
	// Second call when both upstreams are backed off must still fail open and surface
	// ErrEndpointUnsupported rather than ErrNoUpstreamsFound.
	resp, err = sendBlock("pending", "")
	require.Error(t, err)
	assert.True(t, common.HasErrorCode(err, common.ErrCodeEndpointUnsupported), "got %v", err)
	if resp != nil {
		resp.Release()
	}

	// 6. After TTL expiry, if a-bds adds support for "safe", the re-probe succeeds and clears backoff.
	time.Sleep(unsupportedTagOffFor + 15*time.Millisecond)
	bdsSrv.supportSafe.Store(true)
	resp, err = sendBlock("safe", "")
	require.NoError(t, err)
	assert.Equal(t, "a-bds", resp.UpstreamId())
	resp.Release()
	assert.False(t, network.unsupportedTagOff.isOff("a-bds", "eth_getBlockByNumber", "safe", time.Now()))
}

func TestEvmRoutingMemory_TaggedUnsupportedDoesNotIgnoreWholeMethod(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	origOff := unsupportedTagOffFor
	unsupportedTagOffFor = time.Minute
	t.Cleanup(func() { unsupportedTagOffFor = origOff })

	var u1SafeCalls, u1NumCalls atomic.Int64
	u1Srv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
		if method == "eth_getBlockByNumber" && len(params) >= 1 {
			p0 := strings.Trim(string(params[0]), `"`)
			if p0 == "safe" {
				u1SafeCalls.Add(1)
				return nil, &jsonRpcErr{Code: -32601, Message: "block tag 'safe' not supported"}
			}
			u1NumCalls.Add(1)
			return map[string]any{"number": p0, "hash": "0x" + strings.Repeat("11", 32)}, nil
		}
		return "0x1", nil
	})
	u2Srv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
		if method == "eth_getBlockByNumber" {
			return map[string]any{"number": "0x64", "hash": "0x" + strings.Repeat("22", 32)}, nil
		}
		return "0x1", nil
	})

	upCfgs := []*common.UpstreamConfig{
		{
			Id:                           "a-http",
			Type:                         common.UpstreamTypeEvm,
			Endpoint:                     u1Srv.URL,
			AutoIgnoreUnsupportedMethods: util.BoolPtr(true),
			Evm:                          &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
		},
		{
			Id:       "b-http",
			Type:     common.UpstreamTypeEvm,
			Endpoint: u2Srv.URL,
			Evm:      &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
		},
	}

	network := newEvmRoutingTestNetwork(t, ctx, upCfgs, nil)

	// "safe" rejection backs off ("a-http", "eth_getBlockByNumber", "safe") without
	// calling IgnoreMethod("eth_getBlockByNumber").
	safeReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["safe",false]}`))
	safeReq.SetNetwork(network)
	resp, err := network.Forward(ctx, safeReq)
	require.NoError(t, err)
	assert.Equal(t, "b-http", resp.UpstreamId())
	resp.Release()
	assert.Equal(t, int64(1), u1SafeCalls.Load())

	// Second "safe" skips a-http.
	safeReq2 := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":2,"method":"eth_getBlockByNumber","params":["safe",false]}`))
	safeReq2.SetNetwork(network)
	resp2, err := network.Forward(ctx, safeReq2)
	require.NoError(t, err)
	assert.Equal(t, "b-http", resp2.UpstreamId())
	resp2.Release()
	assert.Equal(t, int64(1), u1SafeCalls.Load())

	// Concrete numeric block still routes to a-http (whole method was NOT auto-ignored).
	time.Sleep(20 * time.Millisecond)
	numBefore := u1NumCalls.Load()
	numReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":3,"method":"eth_getBlockByNumber","params":["0x10",false]}`))
	numReq.SetNetwork(network)
	resp3, err := network.Forward(ctx, numReq)
	require.NoError(t, err)
	assert.Equal(t, "a-http", resp3.UpstreamId())
	resp3.Release()
	assert.Equal(t, numBefore+1, u1NumCalls.Load(), "numeric reads must stay on a-http after tagged refusal")
}
