package erpc

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/architecture/evm/logfilter"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/mesh/transport"
	"github.com/erpc/erpc/mesh/transport/direct"
	"github.com/erpc/erpc/telemetry"
	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	gethtypes "github.com/ethereum/go-ethereum/core/types"
	gethtrie "github.com/ethereum/go-ethereum/trie"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func buildTestVerifiedEvmBlock(
	t *testing.T,
	number uint64,
	parentHash gethcommon.Hash,
	txHash gethcommon.Hash,
	addr gethcommon.Address,
	topic0 gethcommon.Hash,
	withTx bool,
) (hdrJSON json.RawMessage, blockHashHex string, receiptsJSON json.RawMessage) {
	t.Helper()

	var rcpts gethtypes.Receipts
	var bloom gethtypes.Bloom
	receiptsRoot := gethtypes.EmptyReceiptsHash
	gasUsed := uint64(0)

	if withTx {
		rcpt := &gethtypes.Receipt{
			Type:              gethtypes.DynamicFeeTxType,
			Status:            gethtypes.ReceiptStatusSuccessful,
			CumulativeGasUsed: 21000,
			Logs: []*gethtypes.Log{{
				Address: addr,
				Topics:  []gethcommon.Hash{topic0},
				Data:    []byte{0x01},
			}},
		}
		rcpt.Bloom = gethtypes.CreateBloom(rcpt)
		bloom = rcpt.Bloom
		rcpts = gethtypes.Receipts{rcpt}
		receiptsRoot = gethtypes.DeriveSha(rcpts, gethtrie.NewStackTrie(nil))
		gasUsed = 21000
	}

	txRoot := gethtypes.EmptyTxsHash
	if withTx {
		txRoot = gethcommon.HexToHash("0x1111111111111111111111111111111111111111111111111111111111111111")
	}

	hdr := &gethtypes.Header{
		ParentHash:  parentHash,
		UncleHash:   gethtypes.EmptyUncleHash,
		Root:        gethtypes.EmptyRootHash,
		TxHash:      txRoot,
		ReceiptHash: receiptsRoot,
		Bloom:       bloom,
		Difficulty:  big.NewInt(0),
		Number:      new(big.Int).SetUint64(number),
		GasLimit:    30_000_000,
		GasUsed:     gasUsed,
		Time:        1_700_000_000 + number,
		Extra:       []byte{},
		BaseFee:     big.NewInt(1_000_000_000),
	}
	bHash := hdr.Hash()
	blockHashHex = strings.ToLower(bHash.Hex())

	var err error
	hdrMap := map[string]any{
		"number":           hexutil.EncodeUint64(number),
		"hash":             blockHashHex,
		"parentHash":       strings.ToLower(hdr.ParentHash.Hex()),
		"sha3Uncles":       strings.ToLower(hdr.UncleHash.Hex()),
		"miner":            strings.ToLower(hdr.Coinbase.Hex()),
		"stateRoot":        strings.ToLower(hdr.Root.Hex()),
		"transactionsRoot": strings.ToLower(hdr.TxHash.Hex()),
		"receiptsRoot":     strings.ToLower(hdr.ReceiptHash.Hex()),
		"logsBloom":        hexutil.Encode(hdr.Bloom[:]),
		"difficulty":       hexutil.EncodeBig(hdr.Difficulty),
		"gasLimit":         hexutil.EncodeUint64(hdr.GasLimit),
		"gasUsed":          hexutil.EncodeUint64(hdr.GasUsed),
		"timestamp":        hexutil.EncodeUint64(hdr.Time),
		"extraData":        hexutil.Encode(hdr.Extra),
		"mixHash":          strings.ToLower(hdr.MixDigest.Hex()),
		"nonce":            hexutil.Encode(hdr.Nonce[:]),
		"baseFeePerGas":    hexutil.EncodeBig(hdr.BaseFee),
	}
	if withTx {
		hdrMap["transactions"] = []string{strings.ToLower(txHash.Hex())}
	} else {
		hdrMap["transactions"] = []string{}
	}
	hdrJSON, err = json.Marshal(hdrMap)
	require.NoError(t, err)

	if !withTx {
		return hdrJSON, blockHashHex, json.RawMessage("[]")
	}
	receiptsJSON, err = json.Marshal([]map[string]any{{
		"type":              hexutil.EncodeUint64(uint64(rcpts[0].Type)),
		"status":            hexutil.EncodeUint64(rcpts[0].Status),
		"cumulativeGasUsed": hexutil.EncodeUint64(rcpts[0].CumulativeGasUsed),
		"gasUsed":           hexutil.EncodeUint64(21000),
		"blockHash":         blockHashHex,
		"blockNumber":       hexutil.EncodeUint64(number),
		"transactionHash":   strings.ToLower(txHash.Hex()),
		"transactionIndex":  "0x0",
		"logsBloom":         hexutil.Encode(rcpts[0].Bloom[:]),
		"logs": []map[string]any{{
			"address":          strings.ToLower(addr.Hex()),
			"topics":           []string{strings.ToLower(topic0.Hex())},
			"data":             "0x01",
			"blockHash":        blockHashHex,
			"blockNumber":      hexutil.EncodeUint64(number),
			"transactionHash":  strings.ToLower(txHash.Hex()),
			"transactionIndex": "0x0",
			"logIndex":         "0x0",
			"removed":          false,
		}},
	}})
	require.NoError(t, err)
	return hdrJSON, blockHashHex, receiptsJSON
}

func TestNetworkForward_TrackerHeldAnswersAndZeroUpstreamPeerHit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lg := zerolog.Nop()

	parent99 := gethcommon.HexToHash(fmt.Sprintf("0xaa%062x", 99))
	tx1 := gethcommon.HexToHash(fmt.Sprintf("0x11%062x", 1))
	addr1 := gethcommon.HexToAddress("0x000000000000000000000000000000000000abcd")
	topic0 := gethcommon.HexToHash(fmt.Sprintf("0x22%062x", 7))

	hdr100, h100, receipts100 := buildTestVerifiedEvmBlock(t, 100, parent99, tx1, addr1, topic0, true)
	hdr101, h101, _ := buildTestVerifiedEvmBlock(t, 101, gethcommon.HexToHash(h100), gethcommon.Hash{}, gethcommon.Address{}, gethcommon.Hash{}, false)

	var upstreamReceiptCalls atomic.Int32
	var upstreamLogCalls atomic.Int32
	var upstreamTxReceiptCalls atomic.Int32

	upsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
			Params []any  `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "eth_chainId":
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":"0x1"}`)
		case "eth_blockNumber":
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":"0x65"}`)
		case "eth_syncing":
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":false}`)
		case "eth_getBlockByNumber":
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":%s}`, string(hdr101))
		case "eth_getBlockReceipts":
			upstreamReceiptCalls.Add(1)
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":%s}`, string(receipts100))
		case "eth_getTransactionReceipt":
			upstreamTxReceiptCalls.Add(1)
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"blockHash":"%s","blockNumber":"0x64","transactionHash":"%s","logs":[]}}`, h100, strings.ToLower(tx1.Hex()))
		case "eth_getLogs":
			upstreamLogCalls.Add(1)
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":[]}`)
		default:
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":null}`)
		}
	}))
	defer upsSrv.Close()

	makeCfg := func(instanceID string) *common.Config {
		enabled := true
		cfg := &common.Config{
			ClusterKey: "test-mesh",
			Mesh: &common.MeshConfig{
				Enabled:    &enabled,
				InstanceId: instanceID,
				Region:     "us-east-1",
				Listen:     "127.0.0.1:0",
				Discovery:  &common.MeshDiscoveryConfig{Driver: "static"},
				Transport: &common.MeshTransportConfig{
					Driver: "direct",
					Direct: &common.MeshDirectTransportConfig{
						RequestTimeout: common.Duration(250 * time.Millisecond),
					},
				},
			},
			Projects: []*common.ProjectConfig{
				{
					Id: "main",
					Networks: []*common.NetworkConfig{
						{
							Architecture: common.ArchitectureEvm,
							Evm:          &common.EvmNetworkConfig{ChainId: 1},
						},
					},
					Upstreams: []*common.UpstreamConfig{
						{
							Id:       "rpc1",
							Endpoint: upsSrv.URL,
							Evm:      &common.EvmUpstreamConfig{ChainId: 1},
						},
					},
				},
			},
		}
		require.NoError(t, cfg.SetDefaults(nil))
		return cfg
	}

	// Boot Pod A, then boot Pod B pointing at Pod A's bound direct HTTP/2 address (zero Redis).
	eA, err := NewERPC(ctx, &lg, nil, nil, nil, makeCfg("pod-a"))
	require.NoError(t, err)
	trA := eA.PeerMesh().Transport().(*direct.DirectTransport)

	cancelB, cancelBFn := context.WithCancel(ctx)
	defer cancelBFn()
	cfgB := makeCfg("pod-b-wired")
	cfgB.Mesh.Discovery.Static = &common.MeshStaticDiscovery{
		Peers: []*common.MeshStaticPeer{
			{ID: trA.Self().ID, Addr: trA.Self().Addr, Region: "us-east-1"},
		},
	}
	eB2, err := NewERPC(cancelB, &lg, nil, nil, nil, cfgB)
	require.NoError(t, err)
	eB2.projectsRegistry.receiptHub.SetPullBudget(250 * time.Millisecond)
	require.Eventually(t, func() bool {
		return len(eB2.PeerMesh().Peers(transport.ScopeRegion)) == 1
	}, time.Second, 5*time.Millisecond)

	eA.Bootstrap(ctx)
	eB2.Bootstrap(cancelB)

	var nwA, nwB *Network
	require.Eventually(t, func() bool {
		var errA, errB error
		nwA, errA = eA.GetNetwork(ctx, "main", "evm:1")
		nwB, errB = eB2.GetNetwork(cancelB, "main", "evm:1")
		return errA == nil && nwA != nil && nwA.chainTracker != nil && errB == nil && nwB != nil && nwB.chainTracker != nil
	}, 3*time.Second, 20*time.Millisecond)

	// Observe hash-verified headers 100 and 101 on both trackers (block 101 has zero bloom).
	nwA.chainTracker.Observe("rpc1", hdr100, true)
	nwA.chainTracker.Observe("rpc1", hdr101, true)
	nwA.chainTracker.Sync(ctx)
	nwB.chainTracker.Observe("rpc1", hdr100, true)
	nwB.chainTracker.Observe("rpc1", hdr101, true)
	nwB.chainTracker.Sync(ctx)

	// Seed full receipts for block 100 ONLY on Pod A. First prove that before Pod A
	// advertises block 100 via chain/receipts/avail, Pod B skips blind peer store_get
	// RPCs and falls through to upstream cleanly. Then deliver the real HTTP/2 avail
	// hint to Pod B and prove Pod B pulls from Pod A and answers with 0 upstream calls!
	var storeGetCalls atomic.Int32
	trA.RegisterStore("chain/receipts", func(_ context.Context, key string) ([]byte, bool, error) {
		storeGetCalls.Add(1)
		if strings.HasSuffix(key, "/"+h100) {
			return receipts100, true, nil
		}
		return nil, false, nil
	}, nil)

	reqLogs100Blind := common.NewNormalizedRequest([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":9,"method":"eth_getLogs","params":[{"blockHash":"%s","address":"%s","topics":["%s"]}]}`, h100, strings.ToLower(addr1.Hex()), strings.ToLower(topic0.Hex()))))
	respBlind, err := nwB.Forward(cancelB, reqLogs100Blind)
	require.NoError(t, err)
	require.NotNil(t, respBlind)
	require.Equal(t, int32(0), storeGetCalls.Load(), "unadvertised block must not trigger blind peer store_get RPC")
	require.Equal(t, int32(1), upstreamLogCalls.Load(), "unadvertised block falls through to upstream cleanly")

	// Deliver Pod A's availability hint over Pod B's real HTTP/2 /mesh/v1/push handler.
	trB := eB2.PeerMesh().Transport().(*direct.DirectTransport)
	deliverAvailHint := func(blockHashHex string) {
		availKey := "main/evm:1/" + strings.ToLower(blockHashHex)
		availPayload, merr := json.Marshal(map[string]string{"k": availKey, "p": trA.Self().ID})
		require.NoError(t, merr)
		availMsg, merr := json.Marshal(transport.Message{
			ID:      "avail-" + blockHashHex,
			Topic:   "chain/receipts/avail",
			Key:     availKey,
			Sender:  trA.Self().ID,
			Region:  "us-east-1",
			Payload: availPayload,
		})
		require.NoError(t, merr)
		pushResp, perr := http.Post("http://"+trB.Self().Addr+"/mesh/v1/push", "application/json", strings.NewReader(string(availMsg)))
		require.NoError(t, perr)
		require.Equal(t, http.StatusNoContent, pushResp.StatusCode)
		_ = pushResp.Body.Close()
		bh := gethcommon.HexToHash(blockHashHex)
		require.Eventually(t, func() bool {
			return eB2.projectsRegistry.receiptHub.HasAvail("main", "evm:1", bh)
		}, time.Second, 5*time.Millisecond)
	}
	deliverAvailHint(h100)
	upstreamLogCalls.Store(0)

	// 1. End-to-end network peer hit: Pod B has NO local receipts for block 100, pulls from Pod A
	// over HTTP/2, cryptographically verifies receiptsRoot + RawTransactions against Pod B's held header,
	// and serves authenticated eth_getLogs from <tracker> with 0 upstream calls!
	beforePeerLogs := testutil.ToFloat64(telemetry.CounterHandle(
		telemetry.MetricTrackerHeldAnswerTotal, nwB.projectId, nwB.Label(), "eth_getlogs", "peer",
	))
	reqLogs100 := common.NewNormalizedRequest([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":10,"method":"eth_getLogs","params":[{"blockHash":"%s","address":"%s","topics":["%s"]}]}`, h100, strings.ToLower(addr1.Hex()), strings.ToLower(topic0.Hex()))))
	respLogs100, err := nwB.Forward(cancelB, reqLogs100)
	require.NoError(t, err)
	require.NotNil(t, respLogs100)
	_, logSrc100 := respLogs100.SourceLabels()
	require.Equal(t, common.SourceTracker, logSrc100, "Pod B must serve block 100 authenticated logs from peer mesh <tracker>")
	require.Equal(t, int32(0), upstreamLogCalls.Load(), "end-to-end peer hit must make 0 upstream calls")
	require.Equal(t, beforePeerLogs+1, testutil.ToFloat64(telemetry.CounterHandle(
		telemetry.MetricTrackerHeldAnswerTotal, nwB.projectId, nwB.Label(), "eth_getlogs", "peer",
	)))
	jrr100, err := respLogs100.JsonRpcResponse(cancelB)
	require.NoError(t, err)
	require.Contains(t, string(jrr100.GetResultBytes()), strings.ToLower(tx1.Hex()))
	require.Contains(t, string(jrr100.GetResultBytes()), strings.ToLower(topic0.Hex()))
	require.Contains(t, string(jrr100.GetResultBytes()), `"blockTimestamp":"`+hexutil.EncodeUint64(1_700_000_100)+`"`, "peer-reconstructed logs must preserve verified header blockTimestamp")

	// Verbatim eth_getBlockReceipts on Pod B (without locally fetched receipts) falls through to upstream
	// rather than serving unauthenticated RPC-only receipt fields from a peer.
	beforeRcptUps := upstreamReceiptCalls.Load()
	reqRcpts100 := common.NewNormalizedRequest([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":11,"method":"eth_getBlockReceipts","params":[{"blockHash":"%s","requireCanonical":true}]}`, h100)))
	respRcpts100, err := nwB.Forward(cancelB, reqRcpts100)
	require.NoError(t, err)
	require.NotNil(t, respRcpts100)
	_, rcptSrc := respRcpts100.SourceLabels()
	require.NotEqual(t, common.SourceTracker, rcptSrc)
	require.Greater(t, upstreamReceiptCalls.Load(), beforeRcptUps)

	// Malformed object-form block selectors (short blockHash like "0x64" or dual blockHash+blockNumber)
	// must fall through rather than hitting held block number 100 or picking one selector silently.
	beforeBadSel := upstreamReceiptCalls.Load()
	for _, badBody := range []string{
		`{"jsonrpc":"2.0","id":12,"method":"eth_getBlockReceipts","params":[{"blockHash":"0x64"}]}`,
		fmt.Sprintf(`{"jsonrpc":"2.0","id":13,"method":"eth_getBlockReceipts","params":[{"blockHash":"%s","blockNumber":"0x65"}]}`, h101),
	} {
		reqBad := common.NewNormalizedRequest([]byte(badBody))
		respBad, berr := nwB.Forward(cancelB, reqBad)
		require.NoError(t, berr)
		_, badSrc := respBad.SourceLabels()
		require.NotEqual(t, common.SourceTracker, badSrc, "malformed block receipts selector must fall through")
	}
	require.Equal(t, beforeBadSel+2, upstreamReceiptCalls.Load())

	// 2. On Pod B, eth_getLogs for block 101 (zero bloom) is answered directly from <tracker> with 0 upstream calls!
	reqLogs101 := common.NewNormalizedRequest([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"blockHash":"%s","address":"%s"}]}`, h101, strings.ToLower(addr1.Hex()))))
	respLogs, err := nwB.Forward(cancelB, reqLogs101)
	require.NoError(t, err)
	require.NotNil(t, respLogs)
	_, srcLbl := respLogs.SourceLabels()
	require.Equal(t, common.SourceTracker, srcLbl)
	require.Equal(t, int32(0), upstreamLogCalls.Load(), "zero-bloom eth_getLogs must not hit upstream")

	// 2b. Malformed eth_getLogs filters (invalid-width address, empty address, invalid topic,
	// unknown filter key, extra positional param, contradictory blockHash+fromBlock) MUST never
	// be answered from <tracker> on held zero-bloom or held-receipt blocks; they must preserve
	// normal RPC validation errors (ErrInvalidRequest) or fall through to upstream.
	badLogRequests := []struct {
		name         string
		body         string
		expectInvReq bool
	}{
		{"contradictory blockHash and range", fmt.Sprintf(`{"jsonrpc":"2.0","id":19,"method":"eth_getLogs","params":[{"blockHash":"%s","fromBlock":"0x65","toBlock":"0x65"}]}`, h101), false},
		{"short address on held zero-bloom block", fmt.Sprintf(`{"jsonrpc":"2.0","id":201,"method":"eth_getLogs","params":[{"blockHash":"%s","address":"0x1234"}]}`, h101), true},
		{"empty address on held zero-bloom block", fmt.Sprintf(`{"jsonrpc":"2.0","id":202,"method":"eth_getLogs","params":[{"blockHash":"%s","address":""}]}`, h101), false},
		{"short address in list on held receipt block", fmt.Sprintf(`{"jsonrpc":"2.0","id":203,"method":"eth_getLogs","params":[{"blockHash":"%s","address":["%s","0x1234"]}]}`, h100, strings.ToLower(addr1.Hex())), true},
		{"short topic on held zero-bloom block", fmt.Sprintf(`{"jsonrpc":"2.0","id":204,"method":"eth_getLogs","params":[{"blockHash":"%s","topics":["0x1234"]}]}`, h101), false},
		{"unknown filter key on held zero-bloom block", fmt.Sprintf(`{"jsonrpc":"2.0","id":205,"method":"eth_getLogs","params":[{"blockHash":"%s","unknownField":true}]}`, h101), false},
		{"extra positional param on held zero-bloom block", fmt.Sprintf(`{"jsonrpc":"2.0","id":206,"method":"eth_getLogs","params":[{"blockHash":"%s"},"extra"]}`, h101), false},
		{"short address on concrete range", `{"jsonrpc":"2.0","id":207,"method":"eth_getLogs","params":[{"fromBlock":"0x64","toBlock":"0x65","address":"0x1234"}]}`, true},
	}
	for _, tc := range badLogRequests {
		reqBad := common.NewNormalizedRequest([]byte(tc.body))
		respBad, berr := nwB.Forward(cancelB, reqBad)
		if tc.expectInvReq {
			require.Error(t, berr, "%s must preserve normal ErrInvalidRequest instead of returning []", tc.name)
			require.True(t, common.HasErrorCode(berr, common.ErrCodeInvalidRequest), "%s expected ErrInvalidRequest, got %v", tc.name, berr)
			continue
		}
		if berr != nil {
			require.True(t, common.HasErrorCode(berr, common.ErrCodeInvalidRequest), "%s unexpected non-validation error: %v", tc.name, berr)
			continue
		}
		require.NotNil(t, respBad)
		_, badSrc := respBad.SourceLabels()
		require.NotEqual(t, common.SourceTracker, badSrc, "%s must never be answered from <tracker>", tc.name)
	}

	// Malformed eth_getBlockReceipts selectors (unknown key, non-bool requireCanonical, extra param)
	// must also fall through to normal RPC handling on a held zero-bloom block.
	badReceiptRequests := []string{
		fmt.Sprintf(`{"jsonrpc":"2.0","id":208,"method":"eth_getBlockReceipts","params":[{"blockHash":"%s","requireCanonical":"yes"}]}`, h101),
		fmt.Sprintf(`{"jsonrpc":"2.0","id":209,"method":"eth_getBlockReceipts","params":[{"blockHash":"%s","bogus":1}]}`, h101),
		fmt.Sprintf(`{"jsonrpc":"2.0","id":210,"method":"eth_getBlockReceipts","params":["%s","extra"]}`, h101),
	}
	for _, body := range badReceiptRequests {
		reqBad := common.NewNormalizedRequest([]byte(body))
		respBad, berr := nwB.Forward(cancelB, reqBad)
		if berr != nil {
			require.True(t, common.HasErrorCode(berr, common.ErrCodeInvalidRequest), "unexpected error for %s: %v", body, berr)
			continue
		}
		require.NotNil(t, respBad)
		_, badSrc := respBad.SourceLabels()
		require.NotEqual(t, common.SourceTracker, badSrc, "malformed eth_getBlockReceipts request must fall through: %s", body)
	}

	// 3. Mixed-directive overlap: concurrent normal request + SkipCacheRead request for identical payload
	// must NEVER share the leader's <tracker> hit with the SkipCacheRead follower!
	beforeMixed := upstreamLogCalls.Load()
	var wg sync.WaitGroup
	var normalSrc, skipSrc string
	wg.Add(2)
	go func() {
		defer wg.Done()
		r1 := common.NewNormalizedRequest([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":20,"method":"eth_getLogs","params":[{"blockHash":"%s","address":"%s"}]}`, h101, strings.ToLower(addr1.Hex()))))
		resp1, e1 := nwB.Forward(cancelB, r1)
		if e1 == nil && resp1 != nil {
			_, normalSrc = resp1.SourceLabels()
		}
	}()
	go func() {
		defer wg.Done()
		r2 := common.NewNormalizedRequest([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":21,"method":"eth_getLogs","params":[{"blockHash":"%s","address":"%s"}]}`, h101, strings.ToLower(addr1.Hex()))))
		r2.SetDirectives(&common.RequestDirectives{SkipCacheRead: "true"})
		resp2, e2 := nwB.Forward(cancelB, r2)
		if e2 == nil && resp2 != nil {
			_, skipSrc = resp2.SourceLabels()
		}
	}()
	wg.Wait()
	require.Equal(t, common.SourceTracker, normalSrc)
	require.NotEqual(t, common.SourceTracker, skipSrc, "SkipCacheRead request must never receive a leader's tracker hit")
	require.Greater(t, upstreamLogCalls.Load(), beforeMixed)

	// 4. ObserveOnly shadow mode runs eth_getLogs probes off-path without serving from <tracker>.
	observe := true
	nwB.meshCfg.Pipelines.ChainTracker.ObserveOnly = &observe
	beforeCalls := upstreamLogCalls.Load()
	beforeShadow := testutil.ToFloat64(telemetry.CounterHandle(
		telemetry.MetricTrackerHeldAnswerTotal, nwB.projectId, nwB.Label(), "eth_getlogs", "shadow_bloom_empty",
	))
	reqShadow := common.NewNormalizedRequest([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"eth_getLogs","params":[{"blockHash":"%s","address":"%s"}]}`, h101, strings.ToLower(addr1.Hex()))))
	respShadow, err := nwB.Forward(cancelB, reqShadow)
	require.NoError(t, err)
	require.NotNil(t, respShadow)
	_, shadowLbl := respShadow.SourceLabels()
	require.NotEqual(t, common.SourceTracker, shadowLbl)
	require.Greater(t, upstreamLogCalls.Load(), beforeCalls, "observeOnly must still forward to upstream")
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(telemetry.CounterHandle(
			telemetry.MetricTrackerHeldAnswerTotal, nwB.projectId, nwB.Label(), "eth_getlogs", "shadow_bloom_empty",
		)) == beforeShadow+1
	}, 2*time.Second, 10*time.Millisecond, "observeOnly must increment shadow_bloom_empty counter off-path")

	// Also verify off-path shadow_local on block 100 (already held on Pod B from step 1).
	beforeShadowLocal := testutil.ToFloat64(telemetry.CounterHandle(
		telemetry.MetricTrackerHeldAnswerTotal, nwB.projectId, nwB.Label(), "eth_getlogs", "shadow_local",
	))
	beforeShadowLocalCalls := upstreamLogCalls.Load()
	reqShadowLocal := common.NewNormalizedRequest([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":31,"method":"eth_getLogs","params":[{"blockHash":"%s","address":"%s","topics":["%s"]}]}`, h100, strings.ToLower(addr1.Hex()), strings.ToLower(topic0.Hex()))))
	respShadowLocal, err := nwB.Forward(cancelB, reqShadowLocal)
	require.NoError(t, err)
	require.NotNil(t, respShadowLocal)
	_, shadowLocalLbl := respShadowLocal.SourceLabels()
	require.NotEqual(t, common.SourceTracker, shadowLocalLbl, "observeOnly shadow_local must never serve from <tracker>")
	require.Greater(t, upstreamLogCalls.Load(), beforeShadowLocalCalls, "observeOnly shadow_local must forward to upstream")
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(telemetry.CounterHandle(
			telemetry.MetricTrackerHeldAnswerTotal, nwB.projectId, nwB.Label(), "eth_getlogs", "shadow_local",
		)) == beforeShadowLocal+1
	}, 2*time.Second, 10*time.Millisecond, "observeOnly must increment shadow_local counter off-path")

	// 5. ObserveOnly async shadow_peer probe: block 102 is held ONLY on Pod A.
	// Pod B forwards eth_getLogs straight to upstream, does NOT cache peer
	// receipts into Pod B's ChainTracker, and asynchronously records shadow_peer.
	hdr102, h102, receipts102 := buildTestVerifiedEvmBlock(t, 102, gethcommon.HexToHash(h101), tx1, addr1, topic0, true)
	nwA.chainTracker.Observe("rpc1", hdr102, true)
	nwA.chainTracker.Sync(ctx)
	nwB.chainTracker.Observe("rpc1", hdr102, true)
	nwB.chainTracker.Sync(ctx)
	trA.RegisterStore("chain/receipts", func(_ context.Context, key string) ([]byte, bool, error) {
		if strings.HasSuffix(key, "/"+h102) {
			return receipts102, true, nil
		}
		if strings.HasSuffix(key, "/"+h100) {
			return receipts100, true, nil
		}
		return nil, false, nil
	}, nil)
	deliverAvailHint(h102)

	beforeShadowPeer := testutil.ToFloat64(telemetry.CounterHandle(
		telemetry.MetricTrackerHeldAnswerTotal, nwB.projectId, nwB.Label(), "eth_getlogs", "shadow_peer",
	))
	beforeShadowPeerCalls := upstreamLogCalls.Load()
	reqShadowPeer := common.NewNormalizedRequest([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":4,"method":"eth_getLogs","params":[{"blockHash":"%s","address":"%s","topics":["%s"]}]}`, h102, strings.ToLower(addr1.Hex()), strings.ToLower(topic0.Hex()))))
	respShadowPeer, err := nwB.Forward(cancelB, reqShadowPeer)
	require.NoError(t, err)
	require.NotNil(t, respShadowPeer)
	_, shadowPeerLbl := respShadowPeer.SourceLabels()
	require.NotEqual(t, common.SourceTracker, shadowPeerLbl, "observeOnly shadow_peer must never serve from <tracker>")
	require.Greater(t, upstreamLogCalls.Load(), beforeShadowPeerCalls, "observeOnly shadow_peer must forward to upstream")
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(telemetry.CounterHandle(
			telemetry.MetricTrackerHeldAnswerTotal, nwB.projectId, nwB.Label(), "eth_getlogs", "shadow_peer",
		)) == beforeShadowPeer+1
	}, 2*time.Second, 10*time.Millisecond, "observeOnly must record async shadow_peer telemetry")

	// Verify shadow_peer did NOT mutate Pod B's local ChainTracker receipt memory.
	f102 := logfilter.Parse([]any{map[string]any{"blockHash": h102, "address": strings.ToLower(addr1.Hex())}})
	require.NotNil(t, f102)
	_, localHitAfterShadow := nwB.chainTracker.CheckHeldLogsShadow(cancelB, f102, false)
	require.False(t, localHitAfterShadow, "observeOnly async shadow_peer probe must not mutate local ChainTracker memory")
}

func TestNetworkForward_TrackerHeldAnswersFallThroughOnSingleUpstreamSelector(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lg := zerolog.Nop()

	parent99 := gethcommon.HexToHash(fmt.Sprintf("0xaa%062x", 99))
	tx1 := gethcommon.HexToHash(fmt.Sprintf("0x11%062x", 1))
	addr1 := gethcommon.HexToAddress("0x000000000000000000000000000000000000abcd")
	topic0 := gethcommon.HexToHash(fmt.Sprintf("0x22%062x", 7))

	hdr100, h100, _ := buildTestVerifiedEvmBlock(t, 100, parent99, tx1, addr1, topic0, true)
	hdr101, h101, _ := buildTestVerifiedEvmBlock(t, 101, gethcommon.HexToHash(h100), gethcommon.Hash{}, gethcommon.Address{}, gethcommon.Hash{}, false)

	var rpc1LogCalls, rpc2LogCalls atomic.Int32
	makeUps := func(calls *atomic.Int32, logResp string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Method string `json:"method"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			switch req.Method {
			case "eth_chainId":
				_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":"0x1"}`)
			case "eth_blockNumber":
				_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":"0x65"}`)
			case "eth_syncing":
				_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":false}`)
			case "eth_getBlockByNumber":
				_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":%s}`, string(hdr101))
			case "eth_getLogs":
				calls.Add(1)
				_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":%s}`, logResp)
			default:
				_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":null}`)
			}
		}))
	}
	ups1 := makeUps(&rpc1LogCalls, `[]`)
	defer ups1.Close()
	// rpc2 has a distinct tip / log answer for block 101 that differs from the network-wide tracker.
	ups2Resp := fmt.Sprintf(`[{"address":"%s","topics":["%s"],"data":"0xbeef","blockHash":"%s","blockNumber":"0x65","transactionHash":"%s","transactionIndex":"0x0","logIndex":"0x0","removed":false}]`,
		strings.ToLower(addr1.Hex()), strings.ToLower(topic0.Hex()), h101, strings.ToLower(tx1.Hex()))
	ups2 := makeUps(&rpc2LogCalls, ups2Resp)
	defer ups2.Close()

	enabled := true
	cfg := &common.Config{
		ClusterKey: "sel-mesh",
		Mesh: &common.MeshConfig{
			Enabled:    &enabled,
			InstanceId: "sel-pod",
			Region:     "us-east-1",
			Listen:     "127.0.0.1:0",
			Discovery:  &common.MeshDiscoveryConfig{Driver: "static"},
		},
		Projects: []*common.ProjectConfig{{
			Id: "main",
			Networks: []*common.NetworkConfig{{
				Architecture: common.ArchitectureEvm,
				Evm:          &common.EvmNetworkConfig{ChainId: 1},
			}},
			Upstreams: []*common.UpstreamConfig{
				{Id: "rpc1", Endpoint: ups1.URL, Evm: &common.EvmUpstreamConfig{ChainId: 1}},
				{Id: "rpc2", Endpoint: ups2.URL, Evm: &common.EvmUpstreamConfig{ChainId: 1}},
			},
		}},
	}
	require.NoError(t, cfg.SetDefaults(nil))
	e, err := NewERPC(ctx, &lg, nil, nil, nil, cfg)
	require.NoError(t, err)
	defer e.PeerMesh().Close()
	e.Bootstrap(ctx)

	var nw *Network
	require.Eventually(t, func() bool {
		nw, err = e.GetNetwork(ctx, "main", "evm:1")
		return err == nil && nw != nil && nw.chainTracker != nil && len(nw.upstreamsRegistry.GetNetworkUpstreams(ctx, "evm:1")) == 2
	}, 3*time.Second, 20*time.Millisecond)

	// Network-wide tracker holds block 100 and zero-bloom block 101.
	nw.chainTracker.Observe("rpc1", hdr100, true)
	nw.chainTracker.Observe("rpc1", hdr101, true)
	nw.chainTracker.Sync(ctx)

	// Without a UseUpstream selector, the network-wide tracker answers zero-bloom block 101 locally.
	reqAll := common.NewNormalizedRequest([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"blockHash":"%s","address":"%s"}]}`, h101, strings.ToLower(addr1.Hex()))))
	respAll, err := nw.Forward(ctx, reqAll)
	require.NoError(t, err)
	_, srcAll := respAll.SourceLabels()
	require.Equal(t, common.SourceTracker, srcAll)
	require.Equal(t, int32(0), rpc1LogCalls.Load())
	require.Equal(t, int32(0), rpc2LogCalls.Load())

	// With a single-upstream selector ("rpc2") that forms no dedicated tracker lane,
	// Forward MUST fall through to rpc2 instead of serving the network-wide tracker's answer!
	reqSel := common.NewNormalizedRequest([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"eth_getLogs","params":[{"blockHash":"%s","address":"%s"}]}`, h101, strings.ToLower(addr1.Hex()))))
	reqSel.SetDirectives(&common.RequestDirectives{UseUpstream: "rpc2"})
	respSel, err := nw.Forward(ctx, reqSel)
	require.NoError(t, err)
	_, srcSel := respSel.SourceLabels()
	require.NotEqual(t, common.SourceTracker, srcSel, "explicit single-upstream selector with no tracker lane must fall through")
	require.Equal(t, int32(1), rpc2LogCalls.Load(), "request pinned to rpc2 must reach rpc2")
	jrrSel, err := respSel.JsonRpcResponse(ctx)
	require.NoError(t, err)
	require.Contains(t, string(jrrSel.GetResultBytes()), "0xbeef")
}

func TestNetworkForward_TrackerHeldAnswersStayOptInWhenMeshOrPipelineDisabled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lg := zerolog.Nop()

	parent99 := gethcommon.HexToHash(fmt.Sprintf("0xaa%062x", 99))
	tx1 := gethcommon.HexToHash(fmt.Sprintf("0x11%062x", 1))
	addr1 := gethcommon.HexToAddress("0x000000000000000000000000000000000000abcd")
	topic0 := gethcommon.HexToHash(fmt.Sprintf("0x22%062x", 7))
	hdr100, h100, _ := buildTestVerifiedEvmBlock(t, 100, parent99, tx1, addr1, topic0, true)
	hdr101, h101, _ := buildTestVerifiedEvmBlock(t, 101, gethcommon.HexToHash(h100), gethcommon.Hash{}, gethcommon.Address{}, gethcommon.Hash{}, false)

	runCase := func(name string, meshCfg *common.MeshConfig) {
		t.Run(name, func(t *testing.T) {
			var logCalls atomic.Int32
			upsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Method string `json:"method"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				w.Header().Set("Content-Type", "application/json")
				switch req.Method {
				case "eth_chainId":
					_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":"0x1"}`)
				case "eth_blockNumber":
					_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":"0x65"}`)
				case "eth_syncing":
					_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":false}`)
				case "eth_getBlockByNumber":
					_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":%s}`, string(hdr101))
				case "eth_getLogs":
					logCalls.Add(1)
					_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":[]}`)
				default:
					_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":null}`)
				}
			}))
			defer upsSrv.Close()

			cfg := &common.Config{
				ClusterKey: "optin-" + name,
				Mesh:       meshCfg,
				Projects: []*common.ProjectConfig{{
					Id: "main",
					Networks: []*common.NetworkConfig{{
						Architecture: common.ArchitectureEvm,
						Evm:          &common.EvmNetworkConfig{ChainId: 1},
					}},
					Upstreams: []*common.UpstreamConfig{{
						Id:       "rpc1",
						Endpoint: upsSrv.URL,
						Evm:      &common.EvmUpstreamConfig{ChainId: 1},
					}},
				}},
			}
			require.NoError(t, cfg.SetDefaults(nil))
			e, err := NewERPC(ctx, &lg, nil, nil, nil, cfg)
			require.NoError(t, err)
			if e.PeerMesh() != nil {
				defer e.PeerMesh().Close()
			}
			e.Bootstrap(ctx)

			var nw *Network
			require.Eventually(t, func() bool {
				nw, err = e.GetNetwork(ctx, "main", "evm:1")
				return err == nil && nw != nil && nw.chainTracker != nil
			}, 3*time.Second, 20*time.Millisecond)

			nw.chainTracker.Observe("rpc1", hdr100, true)
			nw.chainTracker.Observe("rpc1", hdr101, true)
			nw.chainTracker.Sync(ctx)

			req := common.NewNormalizedRequest([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"blockHash":"%s","address":"%s"}]}`, h101, strings.ToLower(addr1.Hex()))))
			resp, err := nw.Forward(ctx, req)
			require.NoError(t, err)
			_, src := resp.SourceLabels()
			require.NotEqual(t, common.SourceTracker, src, "held answers must stay opt-in when %s", name)
			require.Equal(t, int32(1), logCalls.Load(), "request must forward to upstream when %s", name)
		})
	}

	runCase("no-mesh-config", nil)
	en, off := true, false
	runCase("pipeline-disabled", &common.MeshConfig{
		Enabled:    &en,
		InstanceId: "optin-disabled-pod",
		Region:     "us-east-1",
		Listen:     "127.0.0.1:0",
		Discovery:  &common.MeshDiscoveryConfig{Driver: "static"},
		Pipelines: &common.MeshPipelinesConfig{
			ChainTracker: &common.MeshChainTrackerPipelineConfig{
				Enabled: &off,
			},
		},
	})
}
