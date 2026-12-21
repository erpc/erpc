package erpc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bdsevm "github.com/blockchain-data-standards/manifesto/evm"
	"github.com/bytedance/sonic"
	"github.com/erpc/erpc/architecture/evm"
	"github.com/erpc/erpc/auth"
	"github.com/erpc/erpc/clients"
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
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// The query shim end to end: JSON-RPC eth_query* requests through
// Network.Forward, answered from eth_getBlockByNumber, eth_getBlockReceipts,
// eth_getLogs and debug_traceBlockByNumber sub-requests that go to a mocked
// JSON-RPC upstream through the network. Native QueryService upstreams and the
// gRPC transport are in query_executor_test.go.

const (
	qtAddrA   = "0x00000000000000000000000000000000000000aa"
	qtAddrB   = "0x00000000000000000000000000000000000000bb"
	qtAddrC   = "0x00000000000000000000000000000000000000cc"
	qtMiner   = "0x0000000000000000000000000000000000000111"
	qtToken   = "0x0000000000000000000000000000000000000777"
	qtTopic   = "0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef"
	qtSig     = "0x1111111111111111111111111111111111111111111111111111111111111111"
	qtFirstNo = 0x64
	qtLastNo  = 0x69
	// qtReorgNo is on another fork: its parentHash is not the hash of the
	// block before it, so a page must not cross from 0x67 into it.
	qtReorgNo = 0x68
)

func qtHash(n uint64) string      { return fmt.Sprintf("0x%064x", n) }
func qtTxHash(n, i uint64) string { return fmt.Sprintf("0x%062x%02x", n, i+0xa0) }

// qtBlock is block n of the mocked chain: two transactions, index 0 from A to
// B calling selector 0xa9059cbb, index 1 from C creating a contract.
func qtBlock(n uint64) map[string]interface{} {
	txs := []interface{}{
		map[string]interface{}{
			"hash": qtTxHash(n, 0), "nonce": "0x1", "from": qtAddrA, "to": qtAddrB, "value": "0x10",
			"input": "0xa9059cbb0000", "gas": "0x5208", "gasPrice": "0x1", "type": "0x0", "chainId": "0x7b",
			"v": "0x11a", "r": qtSig, "s": qtSig, "transactionIndex": "0x0",
			"blockNumber": fmt.Sprintf("0x%x", n), "blockHash": qtHash(n),
		},
		map[string]interface{}{
			"hash": qtTxHash(n, 1), "nonce": "0x2", "from": qtAddrC, "to": nil, "value": "0x0",
			"input": "0x60", "gas": "0x9000", "gasPrice": "0x1", "type": "0x0", "chainId": "0x7b",
			"v": "0x11a", "r": qtSig, "s": qtSig, "transactionIndex": "0x1",
			"blockNumber": fmt.Sprintf("0x%x", n), "blockHash": qtHash(n),
		},
	}
	return map[string]interface{}{
		"number": fmt.Sprintf("0x%x", n), "hash": qtHash(n), "parentHash": qtParentHash(n),
		"timestamp": fmt.Sprintf("0x%x", 1000+n), "gasLimit": "0x1000000", "gasUsed": "0x10000",
		"miner": qtMiner, "logsBloom": "0x00", "transactionsRoot": qtHash(1), "stateRoot": qtHash(2),
		"receiptsRoot": qtHash(3), "sha3Uncles": qtHash(4), "extraData": "0x", "size": "0x100",
		"nonce": "0x0000000000000000", "mixHash": qtHash(5), "baseFeePerGas": "0x1", "difficulty": "0x0",
		"totalDifficulty": "0x0", "transactions": txs,
	}
}

func qtParentHash(n uint64) string {
	if n == qtReorgNo {
		return qtHash(0xdead)
	}
	return qtHash(n - 1)
}

func qtReceipts(n uint64) []interface{} {
	out := make([]interface{}, 2)
	for i := range uint64(2) {
		status := "0x1"
		var contract interface{}
		if i == 1 {
			contract = qtAddrB
			if n == 0x65 {
				status = "0x0"
			}
		}
		out[i] = map[string]interface{}{
			"transactionHash": qtTxHash(n, i), "transactionIndex": fmt.Sprintf("0x%x", i),
			"blockNumber": fmt.Sprintf("0x%x", n), "blockHash": qtHash(n), "from": qtAddrA,
			"status": status, "gasUsed": "0x5208", "cumulativeGasUsed": fmt.Sprintf("0x%x", 0x5208*(i+1)),
			"effectiveGasPrice": "0x1", "logsBloom": "0x00", "logs": []interface{}{}, "contractAddress": contract,
			"type": "0x0",
		}
	}
	return out
}

// qtCallTrace is the callTracer result of a transaction: a successful CALL
// with one failed child and one child below the failed one.
func qtCallTrace(n, i uint64) map[string]interface{} {
	return map[string]interface{}{
		"txHash": qtTxHash(n, i),
		"result": map[string]interface{}{
			"type": "CALL", "from": qtAddrA, "to": qtAddrB, "value": "0x10", "gas": "0x9000", "gasUsed": "0x5000",
			"input": "0xa9059cbb0000", "output": "0x",
			"calls": []interface{}{
				map[string]interface{}{
					"type": "CALL", "from": qtAddrB, "to": qtAddrC, "value": "0x1", "gas": "0x100", "gasUsed": "0x100",
					"input": "0x", "error": "execution reverted",
					"calls": []interface{}{
						map[string]interface{}{"type": "CALL", "from": qtAddrC, "to": qtAddrA, "value": "0x1", "gas": "0x10", "gasUsed": "0x10", "input": "0x"},
					},
				},
				map[string]interface{}{"type": "STATICCALL", "from": qtAddrB, "to": qtToken, "value": "0x0", "gas": "0x100", "gasUsed": "0x10", "input": "0x70a08231", "output": "0x01"},
			},
		},
	}
}

func qtReply(result interface{}) map[string]interface{} {
	return map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": result}
}

// mockQueryChain serves the mocked chain from http://rpc1.localhost.
func mockQueryChain(blockDelay time.Duration) {
	for n := uint64(qtFirstNo - 1); n <= qtLastNo; n++ {
		ref := fmt.Sprintf(`"0x%x"`, n)
		gock.New("http://rpc1.localhost").Post("").Persist().
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_getBlockByNumber") && strings.Contains(body, ref)
			}).
			Reply(200).Delay(blockDelay).JSON(qtReply(qtBlock(n)))
		gock.New("http://rpc1.localhost").Post("").Persist().
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_getBlockReceipts") && strings.Contains(body, ref)
			}).
			Reply(200).JSON(qtReply(qtReceipts(n)))
		gock.New("http://rpc1.localhost").Post("").Persist().
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "debug_traceBlockByNumber") && strings.Contains(body, ref)
			}).
			Reply(200).JSON(qtReply([]interface{}{qtCallTrace(n, 0), qtCallTrace(n, 1)}))
	}
	gock.New("http://rpc1.localhost").Post("").Persist().
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "trace_block") }).
		Reply(200).JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "error": map[string]interface{}{"code": -32601, "message": "the method trace_block does not exist/is not available"}})
	gock.New("http://rpc1.localhost").Post("").Persist().
		Filter(func(r *http.Request) bool {
			body := util.SafeReadBody(r)
			return strings.Contains(body, "eth_getLogs") && !strings.Contains(body, `"0x69"`)
		}).
		Reply(200).JSON(qtReply([]interface{}{
		map[string]interface{}{
			"address": qtToken, "topics": []interface{}{qtTopic}, "data": "0x01", "blockNumber": "0x64",
			"blockHash": qtHash(0x64), "transactionHash": qtTxHash(0x64, 0), "transactionIndex": "0x0", "logIndex": "0x0",
		},
		map[string]interface{}{
			"address": qtToken, "topics": []interface{}{qtTopic}, "data": "0x02", "blockNumber": "0x64",
			"blockHash": qtHash(0x64), "transactionHash": qtTxHash(0x64, 0), "transactionIndex": "0x0", "logIndex": "0x1",
		},
		map[string]interface{}{
			"address": qtToken, "topics": []interface{}{qtTopic}, "data": "0x03", "blockNumber": "0x66",
			"blockHash": qtHash(0x66), "transactionHash": qtTxHash(0x66, 1), "transactionIndex": "0x1", "logIndex": "0x0",
		},
	}))
	// The logs of a range that ends at 0x69: one log of block 0x69 that
	// carries the hash of another fork.
	gock.New("http://rpc1.localhost").Post("").Persist().
		Filter(func(r *http.Request) bool {
			body := util.SafeReadBody(r)
			return strings.Contains(body, "eth_getLogs") && strings.Contains(body, `"0x69"`)
		}).
		Reply(200).JSON(qtReply([]interface{}{
		map[string]interface{}{
			"address": qtToken, "topics": []interface{}{qtTopic}, "data": "0x04", "blockNumber": "0x69",
			"blockHash": qtHash(0xbeef), "transactionHash": qtTxHash(0x69, 0), "transactionIndex": "0x0", "logIndex": "0x0",
		},
	}))
}

// setupQueryTestNetwork builds a network of the upstreams ids (default rpc1),
// each at http://<id>.localhost, all enabling queryShim and ignoring
// ignoreMethods, selected in the order given.
func setupQueryTestNetwork(t *testing.T, ctx context.Context, queryShim *common.EvmQueryShimConfig, ignoreMethods []string, ids ...string) *Network {
	t.Helper()
	// The network lives as long as t, not the caller's ctx (stopAtEnd).
	ctx, cancel := context.WithCancel(ctx)

	clr := clients.NewClientRegistry(&log.Logger, "prjA", nil, evm.NewJsonRpcErrorExtractor())
	rlr, err := upstream.NewRateLimitersRegistry(ctx, &common.RateLimiterConfig{Budgets: []*common.RateLimitBudgetConfig{}}, &log.Logger)
	require.NoError(t, err)
	mt := health.NewTracker(&log.Logger, "prjA", 2*time.Second)

	if len(ids) == 0 {
		ids = []string{"rpc1"}
	}
	ups := make([]*common.UpstreamConfig, len(ids))
	for i, id := range ids {
		ups[i] = &common.UpstreamConfig{
			Id:            id,
			Type:          common.UpstreamTypeEvm,
			Endpoint:      "http://" + id + ".localhost",
			IgnoreMethods: ignoreMethods,
			Evm:           &common.EvmUpstreamConfig{ChainId: 123, QueryShim: queryShim},
		}
	}

	vr := thirdparty.NewVendorsRegistry()
	pr, err := thirdparty.NewProvidersRegistry(&log.Logger, vr, []*common.ProviderConfig{}, nil)
	require.NoError(t, err)
	ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: "memory",
			Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
		},
	})
	require.NoError(t, err)

	upr := upstream.NewUpstreamsRegistry(ctx, &log.Logger, "prjA", ups, ssr, rlr, vr, pr, nil, mt, nil)
	upr.Bootstrap(ctx)
	time.Sleep(100 * time.Millisecond)
	require.NoError(t, upr.PrepareUpstreamsForNetwork(ctx, util.EvmNetworkId(123)))

	for _, cfg := range ups {
		pup, err := upr.NewUpstream(cfg)
		require.NoError(t, err)
		require.NoError(t, pup.Bootstrap(ctx))
		cl, err := clr.GetOrCreateClient(ctx, pup)
		require.NoError(t, err)
		pup.Client = cl
	}

	ntw, err := NewNetwork(ctx, &log.Logger, "prjA", &common.NetworkConfig{
		Architecture: common.ArchitectureEvm,
		Evm:          &common.EvmNetworkConfig{ChainId: 123},
		Failsafe:     []*common.FailsafeConfig{{Retry: &common.RetryPolicyConfig{MaxAttempts: 1}}},
	}, rlr, upr, mt, nil)
	stopAtEnd(t, ntw)
	t.Cleanup(cancel)
	require.NoError(t, err)
	ntw.Bootstrap(ctx)
	time.Sleep(100 * time.Millisecond)
	upr.OverrideOrderForTest(util.EvmNetworkId(123), ids...)
	// The mocked chain's head: the range checks need a known latest block.
	for _, u := range upr.GetNetworkUpstreams(ctx, util.EvmNetworkId(123)) {
		u.EvmStatePoller().SuggestLatestBlock(qtLastNo, time.Now())
		u.EvmStatePoller().SuggestFinalizedBlock(qtLastNo, time.Now())
	}
	return ntw
}

// queryJson sends a JSON-RPC eth_query* request through the network and
// returns its result, or the JSON-RPC error code the HTTP server renders.
func queryJson(t *testing.T, ctx context.Context, ntw *Network, method string, params string) (map[string]interface{}, int) {
	t.Helper()
	req := common.NewNormalizedRequest([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`, method, params)))
	resp, err := ntw.Forward(ctx, req)
	if err != nil {
		var jre *common.ErrJsonRpcExceptionInternal
		require.ErrorAs(t, common.TranslateToJsonRpcException(err), &jre, "error must render as a JSON-RPC error: %v", err)
		return nil, int(jre.NormalizedCode())
	}
	jrr, err := resp.JsonRpcResponse()
	require.NoError(t, err)
	var result map[string]interface{}
	require.NoError(t, sonic.Unmarshal(jrr.GetResultBytes(), &result))
	return result, 0
}

// queryGrpc serves ntw on a real eRPC gRPC server (project prjA) and returns
// a QueryService client of it, with the metadata the server requires.
func queryGrpc(t *testing.T, ctx context.Context, ntw *Network) (bdsevm.QueryServiceClient, context.Context) {
	t.Helper()
	conn, mdCtx := grpcConn(t, ctx, ntw)
	return bdsevm.NewQueryServiceClient(conn), mdCtx
}

// grpcConn serves ntw on a real eRPC gRPC server (project prjA) and returns
// a client connection to it, with the metadata the server requires.
func grpcConn(t *testing.T, ctx context.Context, ntw *Network) (*grpc.ClientConn, context.Context) {
	t.Helper()
	networks := &NetworksRegistry{}
	networks.preparedNetworks.Store(ntw.Id(), ntw)
	erpcInstance := &ERPC{projectsRegistry: &ProjectsRegistry{preparedProjects: map[string]*PreparedProject{
		"prjA": {Config: &common.ProjectConfig{Id: "prjA"}, networksRegistry: networks},
	}}}
	addr, stop := serveGrpc(t, ctx, erpcInstance)
	t.Cleanup(stop)
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	md := metadata.New(map[string]string{"x-erpc-project": "prjA", "x-erpc-chain-id": "123"})
	return conn, metadata.NewOutgoingContext(ctx, md)
}

// serveGrpc serves e on a real eRPC gRPC server until stop.
func serveGrpc(t *testing.T, ctx context.Context, e *ERPC) (addr string, stop func()) {
	t.Helper()
	gs, err := NewGrpcServer(ctx, &log.Logger, &common.ServerConfig{
		GrpcMaxRecvMsgSize: util.IntPtr(1 << 20),
		GrpcMaxSendMsgSize: util.IntPtr(1 << 20),
		GrpcReflection:     util.BoolPtr(false),
	}, e)
	require.NoError(t, err)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = gs.server.Serve(lis) }()
	return lis.Addr().String(), gs.server.Stop
}

// grpcPages reads every page of a server stream, and the status code it
// ended with (codes.OK after the last page).
func grpcPages[T any](t *testing.T, stream grpc.ServerStreamingClient[T], err error) ([]*T, codes.Code) {
	t.Helper()
	require.NoError(t, err)
	var pages []*T
	for {
		page, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return pages, codes.OK
		}
		if err != nil {
			return pages, status.Code(err)
		}
		pages = append(pages, page)
	}
}

func qtData(result map[string]interface{}, key string) []map[string]interface{} {
	rows := result["data"].(map[string]interface{})[key].([]interface{})
	out := make([]map[string]interface{}, len(rows))
	for i, r := range rows {
		out[i] = r.(map[string]interface{})
	}
	return out
}

func qtField(rows []map[string]interface{}, key string) []interface{} {
	out := make([]interface{}, len(rows))
	for i, r := range rows {
		out[i] = r[key]
	}
	return out
}

func TestNetworkQuery_Shim(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()
	mockQueryChain(0)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ntw := setupQueryTestNetwork(t, ctx, &common.EvmQueryShimConfig{Enabled: util.BoolPtr(true)}, nil)

	t.Run("blocks page ends at target with real block references", func(t *testing.T) {
		result, code := queryJson(t, ctx, ntw, "eth_queryBlocks",
			`[{"fromBlock":"0x64","toBlock":"0x66","target":"0x2","fields":{"blocks":["number","miner"]},"filter":{"miner":[]}}]`)
		require.Zero(t, code)
		blocks := qtData(result, "blocks")
		assert.Equal(t, []interface{}{"0x64", "0x65"}, qtField(blocks, "number"))
		assert.Equal(t, map[string]interface{}{"number": "0x65", "miner": qtMiner}, blocks[1], "only selected fields")
		assert.Equal(t, map[string]interface{}{"number": "0x64", "hash": qtHash(0x64), "parentHash": qtHash(0x63)}, result["fromBlock"])
		assert.Equal(t, map[string]interface{}{"number": "0x66", "hash": qtHash(0x66), "parentHash": qtHash(0x65)}, result["toBlock"])
		assert.Equal(t, map[string]interface{}{"number": "0x65", "hash": qtHash(0x65), "parentHash": qtHash(0x64)}, result["cursorBlock"])

		// The next page resumes after cursorBlock and runs to toBlock.
		result, code = queryJson(t, ctx, ntw, "eth_queryBlocks",
			`[{"fromBlock":"0x66","toBlock":"0x66","target":"0x2","fields":{"blocks":["number"]}}]`)
		require.Zero(t, code)
		assert.Equal(t, []interface{}{"0x66"}, qtField(qtData(result, "blocks"), "number"))
		assert.Equal(t, "0x66", result["cursorBlock"].(map[string]interface{})["number"])
	})

	t.Run("transactions desc with receipt fields, selector filter and blocks relation", func(t *testing.T) {
		result, code := queryJson(t, ctx, ntw, "eth_queryTransactions",
			`[{"fromBlock":"0x66","toBlock":"0x64","order":"desc","filter":{"from":["`+qtAddrA+`","`+qtAddrC+`"]},
			  "fields":{"transactions":["blockNumber","transactionIndex","status","contractAddress"],"blocks":["number","timestamp"]}}]`)
		require.Zero(t, code)
		txs := qtData(result, "transactions")
		assert.Equal(t, []interface{}{"0x66", "0x66", "0x65", "0x65", "0x64", "0x64"}, qtField(txs, "blockNumber"))
		assert.Equal(t, []interface{}{"0x1", "0x0", "0x1", "0x0", "0x1", "0x0"}, qtField(txs, "transactionIndex"), "desc reverses within a block")
		assert.Equal(t, []interface{}{"0x1", "0x1", "0x0", "0x1", "0x1", "0x1"}, qtField(txs, "status"))
		assert.Equal(t, []interface{}{qtAddrB, nil, qtAddrB, nil, qtAddrB, nil}, qtField(txs, "contractAddress"))
		assert.Equal(t, []interface{}{"0x66", "0x65", "0x64"}, qtField(qtData(result, "blocks"), "number"))
		assert.Equal(t, "0x64", result["cursorBlock"].(map[string]interface{})["number"])

		result, code = queryJson(t, ctx, ntw, "eth_queryTransactions",
			`[{"fromBlock":"0x64","toBlock":"0x64","filter":{"selector":"0xa9059cbb"},"fields":{"transactions":["hash"]}}]`)
		require.Zero(t, code)
		assert.Equal(t, []interface{}{qtTxHash(0x64, 0)}, qtField(qtData(result, "transactions"), "hash"))
	})

	t.Run("logs with the transactions relation joined once", func(t *testing.T) {
		result, code := queryJson(t, ctx, ntw, "eth_queryLogs",
			`[{"fromBlock":"0x64","toBlock":"0x66","target":"0x1","filter":{"address":"`+qtToken+`","topics":[["`+qtTopic+`"]]},
			  "fields":{"logs":["blockNumber","logIndex","data","transactionHash"],"transactions":["hash","status"]}}]`)
		require.Zero(t, code)
		logs := qtData(result, "logs")
		assert.Equal(t, []interface{}{"0x01", "0x02"}, qtField(logs, "data"), "the page holds the whole first block")
		assert.Equal(t, []interface{}{qtTxHash(0x64, 0)}, qtField(qtData(result, "transactions"), "hash"))
		assert.Equal(t, "0x64", result["cursorBlock"].(map[string]interface{})["number"])
	})

	t.Run("traces fall back to debug_traceBlockByNumber and omit reverted frames", func(t *testing.T) {
		result, code := queryJson(t, ctx, ntw, "eth_queryTraces",
			`[{"fromBlock":"0x64","toBlock":"0x64","fields":{"traces":["transactionIndex","traceAddress","reverted","type"]}}]`)
		require.Zero(t, code)
		traces := qtData(result, "traces")
		require.Len(t, traces, 4)
		assert.Equal(t, []interface{}{[]interface{}{}, []interface{}{float64(1)}, []interface{}{}, []interface{}{float64(1)}}, qtField(traces, "traceAddress"))
		assert.Equal(t, []interface{}{false, false, false, false}, qtField(traces, "reverted"))

		result, code = queryJson(t, ctx, ntw, "eth_queryTraces",
			`[{"fromBlock":"0x64","toBlock":"0x64","order":"desc","filter":{"includeReverted":true},"fields":{"traces":["transactionIndex","traceAddress","reverted","error"]}}]`)
		require.Zero(t, code)
		traces = qtData(result, "traces")
		require.Len(t, traces, 8)
		assert.Equal(t, []interface{}{float64(1)}, traces[0]["traceAddress"], "desc reverses frames too")
		assert.Equal(t, []interface{}{float64(0), float64(0)}, traces[1]["traceAddress"])
		assert.Equal(t, true, traces[1]["reverted"], "a frame below a failed call is reverted")
		assert.Nil(t, traces[1]["error"])
		assert.Equal(t, "execution reverted", traces[2]["error"])
	})

	t.Run("transfers skip zero-value frames", func(t *testing.T) {
		result, code := queryJson(t, ctx, ntw, "eth_queryTransfers",
			`[{"fromBlock":"0x65","toBlock":"0x65","fields":{"transfers":["from","to","value","type"],"blocks":["number"]}}]`)
		require.Zero(t, code)
		transfers := qtData(result, "transfers")
		require.Len(t, transfers, 2)
		assert.Equal(t, []interface{}{"0x10", "0x10"}, qtField(transfers, "value"))
		assert.Equal(t, []interface{}{"0x65"}, qtField(qtData(result, "blocks"), "number"))
	})

	t.Run("errors carry the MIP-16 codes", func(t *testing.T) {
		sampleBlockTime(t, ntw)
		for _, tc := range []struct {
			name, method, params string
			code                 int
		}{
			{"inverted asc range", "eth_queryBlocks", `[{"fromBlock":"0x66","toBlock":"0x64"}]`, -32602},
			{"inverted desc range", "eth_queryLogs", `[{"fromBlock":"0x64","toBlock":"0x66","order":"desc"}]`, -32602},
			{"params not an array", "eth_queryLogs", `{"fromBlock":"0x64"}`, -32602},
			{"unknown request key", "eth_queryTraces", `[{"fromBlock":"0x64","limit":"0x1"}]`, -32602},
			{"block above the chain head", "eth_queryTransactions", `[{"fromBlock":"0x64","toBlock":"0xffffffff"}]`, -32001},
		} {
			_, code := queryJson(t, ctx, ntw, tc.method, tc.params)
			assert.Equal(t, tc.code, code, tc.name)
		}
	})

	t.Run("a page never crosses a reorg", func(t *testing.T) {
		// 0x68's parentHash is not 0x67's hash: the page ends at 0x67 and the
		// next page starts on the other fork.
		result, code := queryJson(t, ctx, ntw, "eth_queryBlocks", `[{"fromBlock":"0x65","toBlock":"0x69","fields":{"blocks":["number"]}}]`)
		require.Zero(t, code)
		assert.Equal(t, []interface{}{"0x65", "0x66", "0x67"}, qtField(qtData(result, "blocks"), "number"))
		assert.Equal(t, map[string]interface{}{"number": "0x67", "hash": qtHash(0x67), "parentHash": qtHash(0x66)}, result["cursorBlock"])
		assert.Equal(t, "0x69", result["toBlock"].(map[string]interface{})["number"])

		// In desc order the same break ends the page at 0x68.
		result, code = queryJson(t, ctx, ntw, "eth_queryBlocks", `[{"fromBlock":"0x69","toBlock":"0x65","order":"desc","fields":{"blocks":["number"]}}]`)
		require.Zero(t, code)
		assert.Equal(t, []interface{}{"0x69", "0x68"}, qtField(qtData(result, "blocks"), "number"))

		// A log whose blockHash is not its block's header hash: the page ends
		// before that block.
		result, code = queryJson(t, ctx, ntw, "eth_queryLogs", `[{"fromBlock":"0x68","toBlock":"0x69","fields":{"logs":["blockNumber","data"]}}]`)
		require.Zero(t, code)
		assert.Empty(t, qtData(result, "logs"))
		assert.Equal(t, "0x68", result["cursorBlock"].(map[string]interface{})["number"])

		// A page whose first block is not consistent has no block-aligned
		// page: a transient failure, erpc's retryable server error, never
		// the MIP-16 budget code -32005.
		_, code = queryJson(t, ctx, ntw, "eth_queryLogs", `[{"fromBlock":"0x69","toBlock":"0x69"}]`)
		assert.Equal(t, -32603, code)
	})

	t.Run("a shim upstream that does not serve a sub-request the query needs", func(t *testing.T) {
		// Every upstream ignores eth_getBlockReceipts: a query that selects
		// receipt fields is not served (-32004) before any scan, and one
		// that does not still is.
		noReceipts := setupQueryTestNetwork(t, ctx, &common.EvmQueryShimConfig{Enabled: util.BoolPtr(true)}, []string{"eth_getBlockReceipts"})
		_, code := queryJson(t, ctx, noReceipts, "eth_queryTransactions", `[{"fromBlock":"0x64","toBlock":"0x64","fields":{"transactions":["hash","status"]}}]`)
		assert.Equal(t, -32004, code)
		_, code = queryJson(t, ctx, noReceipts, "eth_queryLogs", `[{"fromBlock":"0x64","toBlock":"0x64","fields":{"logs":["data"],"transactions":["status"]}}]`)
		assert.Equal(t, -32004, code, "a joined relation's receipt fields need receipts too")
		result, code := queryJson(t, ctx, noReceipts, "eth_queryTransactions", `[{"fromBlock":"0x64","toBlock":"0x64","fields":{"transactions":["hash"]}}]`)
		require.Zero(t, code)
		assert.Len(t, qtData(result, "transactions"), 2)
	})

	// rpc3 serves 0x66 but answers null for its receipts (it lags); rpc4,
	// asked next, fails. The failure is the answer, not "not available".
	gock.New("http://rpc3.localhost").Post("").Persist().
		Filter(func(r *http.Request) bool {
			body := util.SafeReadBody(r)
			return strings.Contains(body, "eth_getBlockByNumber") && strings.Contains(body, `"0x66"`)
		}).
		Reply(200).JSON(qtReply(qtBlock(0x66)))
	gock.New("http://rpc3.localhost").Post("").Persist().
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "eth_getBlockReceipts") }).
		Reply(200).JSON(qtReply(nil))
	gock.New("http://rpc4.localhost").Post("").Persist().
		Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "eth_getBlockReceipts") }).
		Reply(200).JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "error": map[string]interface{}{"code": -32000, "message": "receipts backend down"}})
	failing := setupQueryTestNetwork(t, ctx, &common.EvmQueryShimConfig{Enabled: util.BoolPtr(true)}, nil, "rpc3", "rpc4")

	t.Run("a lagging upstream's null does not hide the other upstream's error", func(t *testing.T) {
		_, code := queryJson(t, ctx, failing, "eth_queryTransactions", `[{"fromBlock":"0x66","toBlock":"0x66","fields":{"transactions":["hash","status"]}}]`)
		assert.NotZero(t, code)
		assert.NotContains(t, []int{-32001, -32005}, code, "rpc4's failure, not a missing block or the budget")
	})

	// rpc5 rate-limits every block read, as public Monad nodes did on
	// 2026-11-17: HTTP 429 with a plain-text body.
	gock.New("http://rpc5.localhost").Post("").Persist().
		Filter(func(r *http.Request) bool {
			body := util.SafeReadBody(r)
			return strings.Contains(body, "eth_getBlockByNumber") && strings.Contains(body, `"0x66"`)
		}).
		Reply(429).BodyString("Rate limit exceeded\n")
	limited := setupQueryTestNetwork(t, ctx, &common.EvmQueryShimConfig{Enabled: util.BoolPtr(true)}, nil, "rpc5")

	t.Run("a rate-limited shim upstream is transient, never the budget", func(t *testing.T) {
		_, code := queryJson(t, ctx, limited, "eth_queryBlocks", `[{"fromBlock":"0x66","toBlock":"0x66"}]`)
		assert.Equal(t, -32603, code, "a retry reads the block; -32005 would stop the client paging")
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_queryBlocks","params":[{"fromBlock":"0x66","toBlock":"0x66"}]}`))
		_, err := limited.Forward(ctx, req)
		assert.Equal(t, http.StatusTooManyRequests, determineResponseStatusCode(err), "HTTP 429 still tells the client to wait and retry")

		client, gctx := queryGrpc(t, ctx, limited)
		stream, err := client.QueryBlocks(gctx, &bdsevm.QueryBlocksRequest{FromBlock: util.StringPtr("0x66"), ToBlock: util.StringPtr("0x66")})
		_, grpcCode := grpcPages(t, stream, err)
		assert.Equal(t, codes.Unavailable, grpcCode, "RESOURCE_EXHAUSTED is the gRPC budget code")
	})

	t.Run("gRPC streams projected shim pages and maps every failure to a status", func(t *testing.T) {
		client, gctx := queryGrpc(t, ctx, ntw)
		target := uint32(2)
		stream, err := client.QueryTransactions(gctx, &bdsevm.QueryTransactionsRequest{
			FromBlock: util.StringPtr("0x64"), ToBlock: util.StringPtr("0x65"), Target: &target,
			TransactionFields: &bdsevm.TransactionFieldSelection{Hash: true, Gas: true, Status: true, BlockNumber: true, BlockTimestamp: true},
			// Transactions point into the header the blocks relation holds:
			// clearing the header's unselected number and timestamp must not
			// clear the transactions' blockNumber and blockTimestamp.
			BlockFields: &bdsevm.BlockFieldSelection{Hash: true},
		})
		pages, code := grpcPages(t, stream, err)
		require.Equal(t, codes.OK, code)
		require.Len(t, pages, 2, "one page per block at target 2")
		for i, page := range pages {
			n := uint64(0x64 + i)
			require.Len(t, page.Transactions, 2)
			tx := page.Transactions[0]
			assert.Equal(t, n, page.CursorBlock.GetNumber())
			assert.NotEmpty(t, tx.Hash, "selected")
			assert.Equal(t, uint64(0x5208), tx.GasLimit, `"gas" selects gasLimit`)
			require.NotNil(t, tx.Status, "selected receipt field")
			assert.Equal(t, uint32(1), *tx.Status)
			require.NotNil(t, tx.BlockNumber, "selected")
			assert.Equal(t, n, *tx.BlockNumber)
			require.NotNil(t, tx.BlockTimestamp, "selected")
			assert.Equal(t, 1000+n, *tx.BlockTimestamp)
			assert.Empty(t, tx.From, "unselected")
			assert.Empty(t, tx.Input, "unselected")
			assert.Empty(t, tx.Value, "unselected")
			assert.Nil(t, tx.GasUsed, "unselected receipt field")
			require.Len(t, page.Blocks, 1)
			assert.Equal(t, qtHash(n), bdsevm.BytesToHex(page.Blocks[0].Hash), "selected")
			assert.Zero(t, page.Blocks[0].Number, "unselected")
			assert.Zero(t, page.Blocks[0].Timestamp, "unselected")
			assert.Equal(t, n, page.CursorBlock.GetNumber(), "block references are never projected")
		}

		// The JSON transport renders the same request from the same blocks
		// with every selected field intact.
		result, jsonCode := queryJson(t, ctx, ntw, "eth_queryTransactions",
			`[{"fromBlock":"0x64","toBlock":"0x64","fields":{"transactions":["blockNumber","blockTimestamp"],"blocks":["hash"]}}]`)
		require.Zero(t, jsonCode)
		assert.Equal(t, []interface{}{"0x64", "0x64"}, qtField(qtData(result, "transactions"), "blockNumber"))
		assert.Equal(t, []interface{}{"0x44c", "0x44c"}, qtField(qtData(result, "transactions"), "blockTimestamp"))

		order := bdsevm.SortOrder_DESC
		stream, err = client.QueryTransactions(gctx, &bdsevm.QueryTransactionsRequest{FromBlock: util.StringPtr("0x64"), ToBlock: util.StringPtr("0x65"), Order: &order})
		_, code = grpcPages(t, stream, err)
		assert.Equal(t, codes.InvalidArgument, code, "inverted desc range")
		stream, err = client.QueryTransactions(gctx, &bdsevm.QueryTransactionsRequest{FromBlock: util.StringPtr("0x64"), ToBlock: util.StringPtr("0xffffffff")})
		_, code = grpcPages(t, stream, err)
		assert.Equal(t, codes.OutOfRange, code, "block above the chain head")
		logs, err := client.QueryLogs(gctx, &bdsevm.QueryLogsRequest{FromBlock: util.StringPtr("0x69"), ToBlock: util.StringPtr("0x69")})
		_, code = grpcPages(t, logs, err)
		assert.Equal(t, codes.Unavailable, code, "fromBlock inconsistent: retry later")

		// A sub-request failure with no MIP-16 meaning gets erpc's status.
		failingClient, fctx := queryGrpc(t, ctx, failing)
		stream, err = failingClient.QueryTransactions(fctx, &bdsevm.QueryTransactionsRequest{
			FromBlock: util.StringPtr("0x66"), ToBlock: util.StringPtr("0x66"),
			TransactionFields: &bdsevm.TransactionFieldSelection{Hash: true, Status: true},
		})
		_, code = grpcPages(t, stream, err)
		assert.Equal(t, codes.Unavailable, code)
	})

	t.Run("a lagging upstream's null never hides an available block", func(t *testing.T) {
		// rpc2 is selected first and lags: it answers null for 0x66, which
		// rpc1 has. The page asks the other upstream and completes.
		var lagged atomic.Int32
		for n := uint64(qtFirstNo - 1); n <= 0x66; n++ {
			ref := fmt.Sprintf(`"0x%x"`, n)
			var block interface{} = qtBlock(n)
			if n == 0x66 {
				block = nil
			}
			gock.New("http://rpc2.localhost").Post("").Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					if !strings.Contains(body, "eth_getBlockByNumber") || !strings.Contains(body, ref) {
						return false
					}
					if block == nil {
						lagged.Add(1)
					}
					return true
				}).
				Reply(200).JSON(qtReply(block))
		}
		lagging := setupQueryTestNetwork(t, ctx, &common.EvmQueryShimConfig{Enabled: util.BoolPtr(true)}, nil, "rpc2", "rpc1")

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_queryBlocks","params":[{"fromBlock":"0x64","toBlock":"0x66","fields":{"blocks":["number","hash"]}}]}`))
		resp, err := lagging.Forward(ctx, req)
		require.NoError(t, err)
		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		var result map[string]interface{}
		require.NoError(t, sonic.Unmarshal(jrr.GetResultBytes(), &result))
		assert.Equal(t, []interface{}{"0x64", "0x65", "0x66"}, qtField(qtData(result, "blocks"), "number"))
		assert.Equal(t, map[string]interface{}{"number": "0x66", "hash": qtHash(0x66), "parentHash": qtHash(0x65)}, result["cursorBlock"])
		assert.Positive(t, lagged.Load(), "rpc2 must have been asked for 0x66 and answered null")

		// The call bills one unit per sub-request (0x64, 0x65 and 0x66; the
		// network swept 0x66's empty answer to rpc1 inside one sub-request)
		// and carries the credits of every attempt they made. Its own
		// attempt log stays empty: the sub-requests keep theirs.
		h := (&HttpServer{serverCfg: &common.ServerConfig{CostHeaders: util.BoolPtr(true)}}).costHeaders(ctx, []interface{}{resp})
		assert.Equal(t, "1", h.Get("X-ERPC-Calls"))
		assert.Equal(t, "eth_queryBlocks", h.Get("X-ERPC-Methods"))
		assert.Equal(t, "3", h.Get("X-ERPC-Billable"))
		assert.Equal(t, "unknown-rpc1.localhost:eth_getBlockByNumber=1;unknown-rpc2.localhost:eth_getBlockByNumber=3", h.Get("X-ERPC-Credits"))
		assert.Equal(t, "4", h.Get("X-ERPC-Credits-Total"))
		assert.Empty(t, req.ExecState().UpstreamAttemptLog())
	})

	t.Run("a bound at latest is the lane's read of latest on both transports", func(t *testing.T) {
		// An absent toBlock means latest (spec §7 family 4), and a read of
		// latest is the block clock's demand (§6.8), whatever the range then
		// resolves to; a numbered range is none.
		shim := &common.EvmQueryShimConfig{Enabled: util.BoolPtr(true)}
		for _, transport := range []string{"json", "grpc"} {
			nw := setupQueryTestNetwork(t, ctx, shim, nil)
			tr := nw.laneTracker("")
			require.NotNil(t, tr)
			_, code := queryJson(t, ctx, nw, "eth_queryBlocks", `[{"fromBlock":"0x64","toBlock":"0x64","fields":{"blocks":["number"]}}]`)
			require.Zero(t, code)
			require.False(t, tr.ClockRuns(), "%s: a numbered range reads no latest", transport)
			if transport == "json" {
				queryJson(t, ctx, nw, "eth_queryBlocks", `[{"fromBlock":"0x64","fields":{"blocks":["number"]}}]`)
			} else {
				client, gctx := queryGrpc(t, ctx, nw)
				// gRPC hands newPlan the request unchecked: a bad bound or
				// target is answered before any read of latest.
				zero := uint32(0)
				for _, bad := range []*bdsevm.QueryBlocksRequest{
					{FromBlock: util.StringPtr("not-hex")},
					{FromBlock: util.StringPtr("0x64"), Target: &zero},
				} {
					stream, err := client.QueryBlocks(gctx, bad)
					_, code := grpcPages(t, stream, err)
					require.Equal(t, codes.InvalidArgument, code, "%v", bad)
				}
				require.False(t, tr.ClockRuns(), "grpc: invalid params read no latest")
				stream, err := client.QueryBlocks(gctx, &bdsevm.QueryBlocksRequest{FromBlock: util.StringPtr("0x64")})
				grpcPages(t, stream, err)
			}
			assert.True(t, tr.ClockRuns(), "%s: an absent toBlock reads latest", transport)
		}
	})
	t.Run("shim subrequests preserve parent agent_name without user or auth strategy", func(t *testing.T) {
		nw := setupQueryTestNetwork(t, ctx, &common.EvmQueryShimConfig{Enabled: util.BoolPtr(true)}, nil)
		ups := nw.upstreamsRegistry.GetNetworkUpstreams(ctx, nw.networkId)
		require.Len(t, ups, 1)

		type seenSubreq struct {
			user   string
			agent  string
			authOk bool
		}
		var (
			mu       sync.Mutex
			captured []seenSubreq
		)
		baseClient := ups[0].Client
		ups[0].Client = &recordingQueryClient{
			ClientInterface: baseClient,
			onSend: func(r *common.NormalizedRequest) {
				if m, err := r.Method(); err == nil && m == "eth_getBlockByNumber" {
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

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_queryBlocks","params":[{"fromBlock":"0x64","toBlock":"0x64","fields":{"blocks":["number"]}}]}`))
		req.SetAgentName("compose-bundler-hub")
		req.SetUser(&common.User{Id: "project_shim_ctx"})
		authStrat := "secret"
		req.ExecState().SetAuthStrategy(&authStrat)

		resp, err := nw.Forward(ctx, req)
		require.NoError(t, err)
		require.NotNil(t, resp)

		mu.Lock()
		got := append([]seenSubreq(nil), captured...)
		mu.Unlock()
		require.NotEmpty(t, got, "shim must forward eth_getBlockByNumber subrequest")
		for _, c := range got {
			assert.Equal(t, "compose-bundler-hub", c.agent, "shim subrequest must inherit parent agent_name")
			assert.Equal(t, "n/a", c.user, "shim subrequest must not inherit parent user into perUser rate-limit buckets")
			assert.False(t, c.authOk, "shim subrequest must not inherit parent auth strategy into consensus selector")
		}
	})
}

type recordingQueryClient struct {
	clients.ClientInterface
	onSend func(*common.NormalizedRequest)
}

func (c *recordingQueryClient) SendRequest(ctx context.Context, req *common.NormalizedRequest) (*common.NormalizedResponse, error) {
	if c.onSend != nil {
		c.onSend(req)
	}
	return c.ClientInterface.SendRequest(ctx, req)
}

func TestNetworkQuery_ShimLimits(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()
	mockQueryChain(time.Second)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	t.Run("no upstream serves the method", func(t *testing.T) {
		ntw := setupQueryTestNetwork(t, ctx, &common.EvmQueryShimConfig{Enabled: util.BoolPtr(true), AllowedMethods: []string{"eth_queryLogs"}}, nil)
		_, code := queryJson(t, ctx, ntw, "eth_queryBlocks", `[{"fromBlock":"0x64","toBlock":"0x64"}]`)
		assert.Equal(t, -32004, code)
	})

	t.Run("budget ends before fromBlock completes", func(t *testing.T) {
		ntw := setupQueryTestNetwork(t, ctx, &common.EvmQueryShimConfig{Enabled: util.BoolPtr(true), MaxPageDuration: common.Duration(200 * time.Millisecond)}, nil)
		_, code := queryJson(t, ctx, ntw, "eth_queryBlocks", `[{"fromBlock":"0x64","toBlock":"0x66"}]`)
		assert.Equal(t, -32005, code)
	})
}

func TestNetworkQuery_OwnRateLimitRules(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()
	mockQueryChain(0)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	newExhaustedRegistry := func(t *testing.T, budgetID string) *upstream.RateLimitersRegistry {
		t.Helper()
		rlr, err := upstream.NewRateLimitersRegistry(ctx, &common.RateLimiterConfig{
			Store: &common.RateLimitStoreConfig{Driver: "memory"},
			Budgets: []*common.RateLimitBudgetConfig{{
				Id:    budgetID,
				Rules: []*common.RateLimitRuleConfig{{Method: "*", MaxCount: 1, Period: common.RateLimitPeriodYear}},
			}},
		}, &log.Logger)
		require.NoError(t, err)
		b, err := rlr.GetBudget(budgetID)
		require.NoError(t, err)
		for _, m := range []string{"eth_queryBlocks", "eth_blockNumber"} {
			dummy := common.NewNormalizedRequest([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":0,"method":%q,"params":[]}`, m)))
			ok, err := b.TryAcquirePermit(ctx, "prjA", dummy, m, "", "", "", "test")
			require.NoError(t, err)
			require.True(t, ok)
		}
		return rlr
	}

	jsonRpcCode := func(t *testing.T, err error) int {
		t.Helper()
		require.Error(t, err)
		var jre *common.ErrJsonRpcExceptionInternal
		require.ErrorAs(t, common.TranslateToJsonRpcException(err), &jre, "error must render as a JSON-RPC error: %v", err)
		return int(jre.NormalizedCode())
	}

	serveProjectGrpc := func(t *testing.T, proj *PreparedProject, extraMD map[string]string) (bdsevm.QueryServiceClient, context.Context) {
		t.Helper()
		e := &ERPC{projectsRegistry: &ProjectsRegistry{preparedProjects: map[string]*PreparedProject{"prjA": proj}}}
		addr, stop := serveGrpc(t, ctx, e)
		t.Cleanup(stop)
		conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		pairs := map[string]string{"x-erpc-project": "prjA", "x-erpc-chain-id": "123"}
		for k, v := range extraMD {
			pairs[k] = v
		}
		return bdsevm.NewQueryServiceClient(conn), metadata.NewOutgoingContext(ctx, metadata.New(pairs))
	}

	t.Run("network rate limit returns -32603 with HTTP 429 on JSON-RPC and UNAVAILABLE on gRPC", func(t *testing.T) {
		rlr := newExhaustedRegistry(t, "net-budget")
		ntw := setupQueryTestNetwork(t, ctx, &common.EvmQueryShimConfig{Enabled: util.BoolPtr(true)}, nil)
		ntw.cfg.RateLimitBudget = "net-budget"
		ntw.rateLimitersRegistry = rlr

		qReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_queryBlocks","params":[{"fromBlock":"0x64","toBlock":"0x64"}]}`))
		_, err := ntw.Forward(ctx, qReq)
		assert.Equal(t, -32603, jsonRpcCode(t, err))
		assert.Equal(t, http.StatusTooManyRequests, determineResponseStatusCode(err))

		stdReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":2,"method":"eth_blockNumber","params":[]}`))
		_, err = ntw.Forward(ctx, stdReq)
		assert.Equal(t, -32005, jsonRpcCode(t, err))
		assert.Equal(t, http.StatusTooManyRequests, determineResponseStatusCode(err))

		networks := &NetworksRegistry{}
		networks.preparedNetworks.Store(ntw.Id(), ntw)
		proj := &PreparedProject{Config: &common.ProjectConfig{Id: "prjA"}, Logger: &log.Logger, networksRegistry: networks}
		client, gctx := serveProjectGrpc(t, proj, nil)
		stream, err := client.QueryBlocks(gctx, &bdsevm.QueryBlocksRequest{FromBlock: util.StringPtr("0x64"), ToBlock: util.StringPtr("0x64")})
		_, grpcCode := grpcPages(t, stream, err)
		assert.Equal(t, codes.Unavailable, grpcCode)
	})

	t.Run("project rate limit returns -32603 with HTTP 429 on JSON-RPC and UNAVAILABLE on gRPC", func(t *testing.T) {
		rlr := newExhaustedRegistry(t, "proj-budget")
		ntw := setupQueryTestNetwork(t, ctx, &common.EvmQueryShimConfig{Enabled: util.BoolPtr(true)}, nil)
		networks := &NetworksRegistry{}
		networks.preparedNetworks.Store(ntw.Id(), ntw)
		proj := &PreparedProject{
			Config:               &common.ProjectConfig{Id: "prjA", RateLimitBudget: "proj-budget"},
			Logger:               &log.Logger,
			networksRegistry:     networks,
			rateLimitersRegistry: rlr,
		}

		qReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_queryBlocks","params":[{"fromBlock":"0x64","toBlock":"0x64"}]}`))
		_, err := proj.Forward(ctx, ntw.Id(), qReq)
		assert.Equal(t, -32603, jsonRpcCode(t, err))
		assert.Equal(t, http.StatusTooManyRequests, determineResponseStatusCode(err))

		stdReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":2,"method":"eth_blockNumber","params":[]}`))
		_, err = proj.Forward(ctx, ntw.Id(), stdReq)
		assert.Equal(t, -32005, jsonRpcCode(t, err))
		assert.Equal(t, http.StatusTooManyRequests, determineResponseStatusCode(err))

		client, gctx := serveProjectGrpc(t, proj, nil)
		stream, err := client.QueryBlocks(gctx, &bdsevm.QueryBlocksRequest{FromBlock: util.StringPtr("0x64"), ToBlock: util.StringPtr("0x64")})
		_, grpcCode := grpcPages(t, stream, err)
		assert.Equal(t, codes.Unavailable, grpcCode)
	})

	t.Run("auth rate limit returns -32603 with HTTP 429 on HTTP JSON-RPC and UNAVAILABLE on gRPC", func(t *testing.T) {
		rlr := newExhaustedRegistry(t, "auth-budget")
		authReg, err := auth.NewAuthRegistry(ctx, &log.Logger, "prjA", &common.AuthConfig{
			Strategies: []*common.AuthStrategyConfig{{
				Type:            common.AuthTypeSecret,
				RateLimitBudget: "auth-budget",
				Secret:          &common.SecretStrategyConfig{Id: "s1", Value: "tok"},
			}},
		}, rlr)
		require.NoError(t, err)

		ntw := setupQueryTestNetwork(t, ctx, &common.EvmQueryShimConfig{Enabled: util.BoolPtr(true)}, nil)
		networks := &NetworksRegistry{}
		networks.preparedNetworks.Store(ntw.Id(), ntw)
		proj := &PreparedProject{
			Config:               &common.ProjectConfig{Id: "prjA"},
			Logger:               &log.Logger,
			networksRegistry:     networks,
			consumerAuthRegistry: authReg,
		}
		e := &ERPC{projectsRegistry: &ProjectsRegistry{preparedProjects: map[string]*PreparedProject{"prjA": proj}}}
		srvCfg := &common.ServerConfig{}
		require.NoError(t, srvCfg.SetDefaults())
		httpSrv, err := NewHttpServer(ctx, &log.Logger, srvCfg, nil, nil, e)
		require.NoError(t, err)
		handler := httpSrv.createRequestHandler()

		sendHTTP := func(body string) (int, int) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/prjA/evm/123", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-ERPC-Secret-Token", "tok")
			handler.ServeHTTP(rec, req)
			var parsed struct {
				Error struct {
					Code int `json:"code"`
				} `json:"error"`
			}
			require.NoError(t, sonic.Unmarshal(rec.Body.Bytes(), &parsed), "body: %s", rec.Body.String())
			return rec.Code, parsed.Error.Code
		}

		statusCode, rpcCode := sendHTTP(`{"jsonrpc":"2.0","id":1,"method":"eth_queryBlocks","params":[{"fromBlock":"0x64","toBlock":"0x64"}]}`)
		assert.Equal(t, http.StatusTooManyRequests, statusCode)
		assert.Equal(t, -32603, rpcCode)

		statusCode, rpcCode = sendHTTP(`{"jsonrpc":"2.0","id":2,"method":"eth_blockNumber","params":[]}`)
		assert.Equal(t, http.StatusTooManyRequests, statusCode)
		assert.Equal(t, -32005, rpcCode)

		client, gctx := serveProjectGrpc(t, proj, map[string]string{"x-erpc-secret-token": "tok"})
		stream, err := client.QueryBlocks(gctx, &bdsevm.QueryBlocksRequest{FromBlock: util.StringPtr("0x64"), ToBlock: util.StringPtr("0x64")})
		_, grpcCode := grpcPages(t, stream, err)
		assert.Equal(t, codes.Unavailable, grpcCode)
	})
}
