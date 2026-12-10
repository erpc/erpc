package evm

import (
	"context"
	"testing"

	"github.com/erpc/erpc/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUpstreamPostForward_NoSyntheticMissingDataOnEmptyOrZero(t *testing.T) {
	network := &testNetwork{
		cfg: &common.NetworkConfig{
			Architecture: common.ArchitectureEvm,
			Evm:          &common.EvmNetworkConfig{ChainId: 1},
		},
	}

	cases := []struct {
		method string
		result string
		want   common.ResultPresence
	}{
		{"eth_getBlockByNumber", "null", common.ResultAbsent},
		{"eth_getTransactionByHash", "null", common.ResultAbsent},
		{"eth_getTransactionReceipt", "null", common.ResultAbsent},
		{"debug_traceTransaction", "null", common.ResultAbsent},
		{"trace_transaction", "null", common.ResultAbsent},
		{"eth_getBlockReceipts", "[]", common.ResultEmptySet},
		{"eth_getLogs", "[]", common.ResultEmptySet},
		{"eth_getLogs", "null", common.ResultAbsent},
		{"trace_filter", "null", common.ResultAbsent},
		{"eth_maxPriorityFeePerGas", `"0x0"`, common.ResultPresent},
		{"eth_getBalance", `"0x0"`, common.ResultPresent},
		{"eth_call", `"0x"`, common.ResultPresent},
	}

	for _, tc := range cases {
		t.Run(tc.method+"_"+tc.result, func(t *testing.T) {
			req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"` + tc.method + `","params":["0x1"]}`))
			req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})
			jrr, err := common.NewJsonRpcResponseFromBytes([]byte(`"1"`), []byte(tc.result), nil)
			require.NoError(t, err)
			resp := common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(jrr)

			outResp, err := HandleUpstreamPostForward(context.Background(), network, nil, req, resp, nil, false)
			assert.NoError(t, err, "upstream post-forward must not synthesize ErrEndpointMissingData")
			assert.Equal(t, resp, outResp, "response pointer must remain unchanged (no premature null->[] rewrite)")
			assert.Equal(t, tc.want, outResp.ResultPresence())
		})
	}
}

func TestNetworkPostForward_RangeQueriesNormalizeFinalNullToEmptyArray(t *testing.T) {
	network := &testNetwork{
		cfg: &common.NetworkConfig{
			Architecture: common.ArchitectureEvm,
			Evm:          &common.EvmNetworkConfig{ChainId: 1},
		},
	}

	for _, method := range []string{"eth_getLogs", "trace_filter", "arbtrace_filter"} {
		t.Run(method+"_null_normalized_at_network_boundary", func(t *testing.T) {
			req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"` + method + `","params":[{"fromBlock":"0x1","toBlock":"0x2"}]}`))
			jrr, err := common.NewJsonRpcResponseFromBytes([]byte(`1`), []byte("null"), nil)
			require.NoError(t, err)
			resp := common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(jrr)

			out, err := HandleNetworkPostForward(context.Background(), network, req, resp, nil)
			require.NoError(t, err)
			require.NotNil(t, out)
			outJrr, err := out.JsonRpcResponse()
			require.NoError(t, err)
			assert.Equal(t, "[]", outJrr.GetResultString())
			assert.Equal(t, common.ResultEmptySet, out.ResultPresence())
		})

		t.Run(method+"_empty_array_zero_copy", func(t *testing.T) {
			req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"` + method + `","params":[{"fromBlock":"0x1","toBlock":"0x2"}]}`))
			jrr, err := common.NewJsonRpcResponseFromBytes([]byte(`1`), []byte("[]"), nil)
			require.NoError(t, err)
			resp := common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(jrr)

			out, err := HandleNetworkPostForward(context.Background(), network, req, resp, nil)
			require.NoError(t, err)
			assert.Same(t, resp, out, "already-empty array should pass through without cloning")
		})
	}
}
