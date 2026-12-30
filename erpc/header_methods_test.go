package erpc

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	bdsevm "github.com/blockchain-data-standards/manifesto/evm"
	"github.com/erpc/erpc/architecture/evm"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/telemetry"
	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type stubHeaderBdsServer struct {
	bdsevm.UnimplementedRPCQueryServiceServer
	chainID uint64
	calls   atomic.Int32
	block   *bdsevm.GetBlockResponse
}

func (s *stubHeaderBdsServer) ChainId(_ context.Context, _ *bdsevm.ChainIdRequest) (*bdsevm.ChainIdResponse, error) {
	return &bdsevm.ChainIdResponse{ChainId: s.chainID}, nil
}

func (s *stubHeaderBdsServer) GetBlockByNumber(_ context.Context, _ *bdsevm.GetBlockByNumberRequest) (*bdsevm.GetBlockResponse, error) {
	s.calls.Add(1)
	if s.block == nil {
		return &bdsevm.GetBlockResponse{}, nil
	}
	return s.block, nil
}

func (s *stubHeaderBdsServer) GetBlockByHash(_ context.Context, _ *bdsevm.GetBlockByHashRequest) (*bdsevm.GetBlockResponse, error) {
	s.calls.Add(1)
	if s.block == nil {
		return &bdsevm.GetBlockResponse{}, nil
	}
	return s.block, nil
}

func TestNetworkForward_HeaderMethodsTrackerHeldAndObserveOnly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lg := zerolog.Nop()

	parent99 := gethcommon.HexToHash(fmt.Sprintf("0xaa%062x", 99))
	tx1 := gethcommon.HexToHash(fmt.Sprintf("0x11%062x", 1))
	addr1 := gethcommon.HexToAddress("0x000000000000000000000000000000000000abcd")
	topic0 := gethcommon.HexToHash(fmt.Sprintf("0x22%062x", 7))

	hdr100, h100, _ := buildTestVerifiedEvmBlock(t, 100, parent99, tx1, addr1, topic0, true)

	var upstreamHeaderNumCalls atomic.Int32
	var upstreamHeaderHashCalls atomic.Int32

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
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":"0x64"}`)
		case "eth_syncing":
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":false}`)
		case "eth_getBlockByNumber":
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":%s}`, string(hdr100))
		case "eth_getHeaderByNumber":
			upstreamHeaderNumCalls.Add(1)
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":"0x64","hash":%q,"parentHash":%q}}`, h100, strings.ToLower(parent99.Hex()))
		case "eth_getHeaderByHash":
			upstreamHeaderHashCalls.Add(1)
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":"0x64","hash":%q,"parentHash":%q}}`, h100, strings.ToLower(parent99.Hex()))
		default:
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":null}`)
		}
	}))
	defer upsSrv.Close()

	makeNet := func(observeOnly bool) *Network {
		enabled := true
		cfg := &common.Config{
			ClusterKey: "test-header-mesh",
			Mesh: &common.MeshConfig{
				Enabled:    &enabled,
				InstanceId: fmt.Sprintf("pod-hdr-%v", observeOnly),
				Region:     "us-east-1",
				Listen:     "127.0.0.1:0",
				Discovery:  &common.MeshDiscoveryConfig{Driver: "static"},
				Transport:  &common.MeshTransportConfig{Driver: "direct"},
				Pipelines: &common.MeshPipelinesConfig{
					ChainTracker: &common.MeshChainTrackerPipelineConfig{
						ObserveOnly: &observeOnly,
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
		e, err := NewERPC(ctx, &lg, nil, nil, nil, cfg)
		require.NoError(t, err)
		e.Bootstrap(ctx)
		var nw *Network
		require.Eventually(t, func() bool {
			nw, err = e.GetNetwork(ctx, "main", "evm:1")
			return err == nil && nw != nil && nw.chainTracker != nil
		}, 3*time.Second, 20*time.Millisecond)
		nw.chainTracker.Observe("rpc1", hdr100, true)
		nw.chainTracker.Sync(ctx)
		return nw
	}

	t.Run("active mode serves eth_getHeaderByNumber and eth_getHeaderByHash from ChainTracker with zero upstream calls", func(t *testing.T) {
		nw := makeNet(false)
		upstreamHeaderNumCalls.Store(0)
		upstreamHeaderHashCalls.Store(0)

		for _, rawReq := range []string{
			`{"jsonrpc":"2.0","id":1,"method":"eth_getHeaderByNumber","params":["0x64"]}`,
			`{"jsonrpc":"2.0","id":2,"method":"eth_getHeaderByNumber","params":["latest"]}`,
			fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"eth_getHeaderByNumber","params":[{"blockHash":%q,"requireCanonical":true}]}`, h100),
			fmt.Sprintf(`{"jsonrpc":"2.0","id":4,"method":"eth_getHeaderByHash","params":[%q]}`, h100),
		} {
			req := common.NewNormalizedRequest([]byte(rawReq))
			resp, err := nw.Forward(ctx, req)
			require.NoError(t, err, rawReq)
			_, src := resp.SourceLabels()
			assert.Equal(t, common.SourceTracker, src, rawReq)
			jrr, err := resp.JsonRpcResponse(ctx)
			require.NoError(t, err)
			var obj map[string]any
			require.NoError(t, json.Unmarshal(jrr.GetResultBytes(), &obj))
			assert.Equal(t, "0x64", obj["number"])
			assert.Equal(t, h100, obj["hash"])
			assert.NotContains(t, obj, "transactions")
			assert.NotContains(t, obj, "size")
		}
		assert.Equal(t, int32(0), upstreamHeaderNumCalls.Load())
		assert.Equal(t, int32(0), upstreamHeaderHashCalls.Load())

		// SkipCacheRead bypasses ChainTracker and forwards to upstream.
		skipReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":5,"method":"eth_getHeaderByNumber","params":["0x64"]}`))
		skipReq.SetDirectives(&common.RequestDirectives{SkipCacheRead: "true"})
		resp, err := nw.Forward(ctx, skipReq)
		require.NoError(t, err)
		_, skipSrc := resp.SourceLabels()
		assert.NotEqual(t, common.SourceTracker, skipSrc)
		assert.Equal(t, int32(1), upstreamHeaderNumCalls.Load())
	})

	t.Run("observeOnly records shadow_local metric without intercepting", func(t *testing.T) {
		nw := makeNet(true)
		upstreamHeaderNumCalls.Store(0)
		before := testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricTrackerHeldAnswerTotal, "main", nw.Label(), "eth_getheaderbynumber", "shadow_local"))

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":6,"method":"eth_getHeaderByNumber","params":["0x64"]}`))
		resp, err := nw.Forward(ctx, req)
		require.NoError(t, err)
		_, obsSrc := resp.SourceLabels()
		assert.NotEqual(t, common.SourceTracker, obsSrc)
		assert.Equal(t, int32(1), upstreamHeaderNumCalls.Load())
		after := testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricTrackerHeldAnswerTotal, "main", nw.Label(), "eth_getheaderbynumber", "shadow_local"))
		assert.Equal(t, before+1, after)
	})
}

func TestNetworkForward_HeaderMethodsViaGrpcCache(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lg := zerolog.Nop()

	hashBytes := gethcommon.HexToHash("0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa").Bytes()
	parentBytes := gethcommon.HexToHash("0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb").Bytes()
	bdsSrv := &stubHeaderBdsServer{
		chainID: 1,
		block: &bdsevm.GetBlockResponse{
			Block: &bdsevm.BlockHeader{
				Number:           0x64,
				Hash:             hashBytes,
				ParentHash:       parentBytes,
				StateRoot:        gethtypesRootBytes(0x11),
				TransactionsRoot: gethtypesRootBytes(0x22),
				ReceiptsRoot:     gethtypesRootBytes(0x33),
				Size:             1024,
				Timestamp:        uint64(time.Now().Unix()),
				GasLimit:         30_000_000,
				GasUsed:          21_000,
			},
			Transactions: [][]byte{gethtypesRootBytes(0x44)},
		},
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	grpcSrv := grpc.NewServer()
	bdsevm.RegisterRPCQueryServiceServer(grpcSrv, bdsSrv)
	go func() { _ = grpcSrv.Serve(lis) }()
	defer grpcSrv.Stop()

	var upstreamHeaderCalls atomic.Int32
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
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":"0x200"}`)
		case "eth_syncing":
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":false}`)
		case "eth_getBlockByNumber":
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"number":"0x200","hash":"0xcccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc","parentHash":"0xdddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd","timestamp":"0x%x","transactions":[]}}`, time.Now().Unix())
		case "eth_getHeaderByNumber", "eth_getHeaderByHash":
			upstreamHeaderCalls.Add(1)
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":null}`)
		default:
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":null}`)
		}
	}))
	defer upsSrv.Close()

	cfg := &common.Config{
		Database: &common.DatabaseConfig{
			EvmJsonRpcCache: &common.CacheConfig{
				Connectors: []*common.ConnectorConfig{
					{
						Id:     "bds-grpc",
						Driver: "grpc",
						Grpc: &common.GrpcConnectorConfig{
							Servers: []string{"grpc://" + lis.Addr().String()},
						},
					},
				},
				Policies: []*common.CachePolicyConfig{
					{
						Connector: "bds-grpc",
						Network:   "evm:1",
						Method:    "eth_getHeaderByNumber|eth_getHeaderByHash",
						Finality:  common.DataFinalityStateFinalized,
						AppliesTo: common.CachePolicyAppliesToGet,
					},
					{
						Connector: "bds-grpc",
						Network:   "evm:1",
						Method:    "eth_getHeaderByNumber|eth_getHeaderByHash",
						Finality:  common.DataFinalityStateUnfinalized,
						AppliesTo: common.CachePolicyAppliesToGet,
					},
					{
						Connector: "bds-grpc",
						Network:   "evm:1",
						Method:    "eth_getHeaderByNumber|eth_getHeaderByHash",
						Finality:  common.DataFinalityStateUnknown,
						AppliesTo: common.CachePolicyAppliesToGet,
					},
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
	cacheDal, err := evm.NewEvmJsonRpcCache(ctx, &lg, cfg.Database.EvmJsonRpcCache)
	require.NoError(t, err)
	e, err := NewERPC(ctx, &lg, nil, cacheDal, nil, cfg)
	require.NoError(t, err)
	e.Bootstrap(ctx)

	var nw *Network
	require.Eventually(t, func() bool {
		nw, err = e.GetNetwork(ctx, "main", "evm:1")
		return err == nil && nw != nil
	}, 3*time.Second, 20*time.Millisecond)

	for _, body := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"eth_getHeaderByNumber","params":["0x64"]}`,
		`{"jsonrpc":"2.0","id":2,"method":"eth_getHeaderByHash","params":["0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"]}`,
	} {
		req := common.NewNormalizedRequest([]byte(body))
		resp, err := nw.Forward(ctx, req)
		require.NoError(t, err, body)
		assert.True(t, resp.FromCache(), "expected gRPC cache hit for %s", body)
		jrr, err := resp.JsonRpcResponse(ctx)
		require.NoError(t, err)
		var hdr map[string]any
		require.NoError(t, json.Unmarshal(jrr.GetResultBytes(), &hdr))
		assert.Equal(t, "0x64", hdr["number"])
		assert.Equal(t, "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", hdr["hash"])
		assert.NotContains(t, hdr, "transactions")
		assert.NotContains(t, hdr, "size")
	}
	assert.Equal(t, int32(0), upstreamHeaderCalls.Load())
	assert.GreaterOrEqual(t, bdsSrv.calls.Load(), int32(2))
}

func gethtypesRootBytes(b byte) []byte {
	out := make([]byte, 32)
	for i := range out {
		out[i] = b
	}
	return out
}
