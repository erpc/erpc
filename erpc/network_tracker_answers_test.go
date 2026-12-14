package erpc

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/architecture/evm/logfilter"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/mesh/transport"
	"github.com/erpc/erpc/mesh/transport/direct"
	"github.com/erpc/erpc/telemetry"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestNetworkForward_TrackerHeldAnswersAndZeroUpstreamPeerHit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lg := zerolog.Nop()

	h99 := fmt.Sprintf("0xaa%062x", 99)
	h100 := fmt.Sprintf("0xaa%062x", 100)
	h101 := fmt.Sprintf("0xaa%062x", 101)
	tx1 := fmt.Sprintf("0x11%062x", 1)
	addr1 := "0x000000000000000000000000000000000000abcd"
	topic0 := fmt.Sprintf("0x22%062x", 7)
	zeroBloom := "0x" + hex.EncodeToString(make([]byte, logfilter.BloomLen))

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
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":"0x65","hash":"%s","parentHash":"%s","timestamp":"0x65000001","logsBloom":"%s"}}`, h101, h100, zeroBloom)
		case "eth_getBlockReceipts":
			upstreamReceiptCalls.Add(1)
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":[{"blockHash":"%s","blockNumber":"0x64","transactionHash":"%s","transactionIndex":"0x0","logsBloom":"%s","logs":[{"address":"%s","topics":["%s"],"data":"0x01","blockHash":"%s","blockNumber":"0x64","transactionHash":"%s","transactionIndex":"0x0","logIndex":"0x0"}]}]}`, h100, tx1, zeroBloom, addr1, topic0, h100, tx1)
		case "eth_getTransactionReceipt":
			upstreamTxReceiptCalls.Add(1)
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"blockHash":"%s","blockNumber":"0x64","transactionHash":"%s","logs":[]}}`, h100, tx1)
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
						RequestTimeout: common.Duration(25 * time.Millisecond),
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

	// Observe headers 100 and 101 on both trackers (block 101 has zero bloom).
	hdr100 := json.RawMessage(fmt.Sprintf(`{"number":"0x64","hash":"%s","parentHash":"%s","timestamp":"0x65000000","logsBloom":"%s"}`, h100, h99, zeroBloom))
	hdr101 := json.RawMessage(fmt.Sprintf(`{"number":"0x65","hash":"%s","parentHash":"%s","timestamp":"0x65000001","logsBloom":"%s"}`, h101, h100, zeroBloom))
	nwA.chainTracker.Observe("rpc1", hdr100, true)
	nwA.chainTracker.Observe("rpc1", hdr101, true)
	nwA.chainTracker.Sync(ctx)
	nwB.chainTracker.Observe("rpc1", hdr100, true)
	nwB.chainTracker.Observe("rpc1", hdr101, true)
	nwB.chainTracker.Sync(ctx)

	// 1. On Pod B, eth_getLogs for block 101 (zero bloom) is answered directly from <tracker> with 0 upstream calls!
	reqLogs101 := common.NewNormalizedRequest([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"blockHash":"%s","address":"%s"}]}`, h101, addr1)))
	respLogs, err := nwB.Forward(cancelB, reqLogs101)
	require.NoError(t, err)
	require.NotNil(t, respLogs)
	_, srcLbl := respLogs.SourceLabels()
	require.Equal(t, common.SourceTracker, srcLbl)
	require.Equal(t, int32(0), upstreamLogCalls.Load(), "zero-bloom eth_getLogs must not hit upstream")

	// 2. SkipCacheRead bypasses <tracker> and forwards to upstream as requested!
	reqSkip := common.NewNormalizedRequest([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"eth_getLogs","params":[{"blockHash":"%s","address":"%s"}]}`, h101, addr1)))
	reqSkip.SetDirectives(&common.RequestDirectives{SkipCacheRead: "true"})
	respSkip, err := nwB.Forward(cancelB, reqSkip)
	require.NoError(t, err)
	require.NotNil(t, respSkip)
	_, skipLbl := respSkip.SourceLabels()
	require.NotEqual(t, common.SourceTracker, skipLbl)
	require.GreaterOrEqual(t, upstreamLogCalls.Load(), int32(1))
	jrrSkip, err := respSkip.JsonRpcResponse(cancelB)
	require.NoError(t, err)
	require.Nil(t, jrrSkip.Error)
	require.False(t, strings.Contains(string(jrrSkip.GetResultBytes()), "error"))

	// 3. ObserveOnly shadow mode samples shadow_* metrics without serving from <tracker>.
	observe := true
	nwB.meshCfg.Pipelines.ChainTracker.ObserveOnly = &observe
	beforeCalls := upstreamLogCalls.Load()
	beforeShadow := testutil.ToFloat64(telemetry.CounterHandle(
		telemetry.MetricTrackerHeldAnswerTotal, nwB.projectId, nwB.Label(), "eth_getlogs", "shadow_bloom_empty",
	))
	reqShadow := common.NewNormalizedRequest([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"eth_getLogs","params":[{"blockHash":"%s","address":"%s"}]}`, h101, addr1)))
	respShadow, err := nwB.Forward(cancelB, reqShadow)
	require.NoError(t, err)
	require.NotNil(t, respShadow)
	_, shadowLbl := respShadow.SourceLabels()
	require.NotEqual(t, common.SourceTracker, shadowLbl)
	require.Greater(t, upstreamLogCalls.Load(), beforeCalls, "observeOnly must still forward to upstream")
	afterShadow := testutil.ToFloat64(telemetry.CounterHandle(
		telemetry.MetricTrackerHeldAnswerTotal, nwB.projectId, nwB.Label(), "eth_getlogs", "shadow_bloom_empty",
	))
	require.Equal(t, beforeShadow+1, afterShadow, "observeOnly must increment shadow_* counter")
}
