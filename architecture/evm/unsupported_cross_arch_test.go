package evm

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/erpc/erpc/common"
)

func TestExtractJsonRpcError_MethodNotAvailablePrecedesMissingData(t *testing.T) {
	t.Parallel()

	unsupportedCases := []struct {
		name   string
		method string
		code   int
		msg    string
	}{
		{
			name:   "getLatestBlockhash -32601 with Block substring in method name",
			method: "getLatestBlockhash",
			code:   -32601,
			msg:    "getLatestBlockhash is not available on the ETH_MAINNET network. For more information, see our docs.",
		},
		{
			name:   "getBlockHeight -32600 with Block substring in method name",
			method: "getBlockHeight",
			code:   -32600,
			msg:    "getBlockHeight is not available on the ARB_MAINNET network.",
		},
		{
			name:   "eth_getHeaderByNumber -32600 with Header substring in method name",
			method: "eth_getHeaderByNumber",
			code:   -32600,
			msg:    "eth_getHeaderByNumber is not available on the OPT_MAINNET network.",
		},
		{
			name:   "eth_getBlockReceipts -32600 with Block substring in method name",
			method: "eth_getBlockReceipts",
			code:   -32600,
			msg:    "eth_getBlockReceipts is not available on the METIS_MAINNET network.",
		},
		{
			name:   "eth_getTransactionBySenderAndNonce -32600 with Transaction substring in method name",
			method: "eth_getTransactionBySenderAndNonce",
			code:   -32600,
			msg:    "eth_getTransactionBySenderAndNonce is not available on this network.",
		},
		{
			name:   "getHealth -32600 without block substring",
			method: "getHealth",
			code:   -32600,
			msg:    "getHealth is not available on the BASE_MAINNET network.",
		},
		{
			name:   "trace_block -32600 without method word",
			method: "trace_block",
			code:   -32600,
			msg:    "trace_block is not available on the ETH_MAINNET network.",
		},
		{
			name:   "explicit -32601 with Block in prose",
			method: "eth_getBlockReceipts",
			code:   -32601,
			msg:    "block receipts endpoint not available",
		},
	}

	for _, tc := range unsupportedCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"` + tc.method + `","params":[],"id":1}`))
			nr := common.NewNormalizedResponse().WithRequest(req)
			r := &http.Response{StatusCode: 200, Header: http.Header{}}
			jr := common.MustNewJsonRpcResponse(1, nil, common.NewErrJsonRpcExceptionExternal(tc.code, tc.msg, ""))

			err := ExtractJsonRpcError(r, nr, jr, nil)
			if !common.HasErrorCode(err, common.ErrCodeEndpointUnsupported) {
				t.Fatalf("expected ErrEndpointUnsupported, got %T: %v", err, err)
			}
			if common.HasErrorCode(err, common.ErrCodeEndpointMissingData) {
				t.Fatalf("must not misclassify unsupported method as ErrEndpointMissingData: %v", err)
			}
		})
	}

	t.Run("genuine missing-data is-not-available messages stay ErrEndpointMissingData", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			method string
			code   int
			msg    string
		}{
			{"eth_call", -32000, "requested block state is not available on this node"},
			{"eth_getLogs", -32000, "fromBlock 12345 is not available on this node"},
			{"eth_getBlockByNumber", -32014, "Block status not available"},
			{"eth_getTransactionReceipt", -32011, "Transaction history is not available from this node"},
		} {
			req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"` + tc.method + `","params":[],"id":1}`))
			nr := common.NewNormalizedResponse().WithRequest(req)
			r := &http.Response{StatusCode: 200, Header: http.Header{}}
			jr := common.MustNewJsonRpcResponse(1, nil, common.NewErrJsonRpcExceptionExternal(tc.code, tc.msg, ""))

			err := ExtractJsonRpcError(r, nr, jr, nil)
			if !common.HasErrorCode(err, common.ErrCodeEndpointMissingData) {
				t.Fatalf("msg=%q: expected ErrEndpointMissingData, got %T: %v", tc.msg, err, err)
			}
		}
	})

	t.Run("bare not found without -32601 preserves retryable client-side classification", func(t *testing.T) {
		t.Parallel()
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"eth_getBlockByNumber","params":["latest",false],"id":1}`))
		nr := common.NewNormalizedResponse().WithRequest(req)
		r := &http.Response{StatusCode: 200, Header: http.Header{}}
		jr := common.MustNewJsonRpcResponse(1, nil, common.NewErrJsonRpcExceptionExternal(-32000, "not found", ""))

		err := ExtractJsonRpcError(r, nr, jr, nil)
		if !common.HasErrorCode(err, common.ErrCodeEndpointClientSideException) {
			t.Fatalf("expected ErrEndpointClientSideException, got %T: %v", err, err)
		}
		if !common.IsRetryableTowardNetwork(err) {
			t.Fatalf("expected retryable toward network, got %v", err)
		}
	})
}

func TestHandleProjectPreForward_RejectsCrossArchSvmMethodsOnEvm(t *testing.T) {
	t.Parallel()

	for _, method := range []string{"getLatestBlockhash", "getBlockHeight", "getHealth", "getVersion", "getSlot"} {
		method := method
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"` + method + `","params":[],"id":1}`))
			handled, resp, err := HandleProjectPreForward(context.Background(), nil, req)
			if !handled || resp != nil {
				t.Fatalf("expected handled=true resp=nil, got handled=%v resp=%v", handled, resp)
			}
			if !common.HasErrorCode(err, common.ErrCodeEndpointUnsupported) {
				t.Fatalf("expected ErrEndpointUnsupported, got %T: %v", err, err)
			}
			var jre *common.ErrJsonRpcExceptionInternal
			if !errors.As(err, &jre) || jre.NormalizedCode() != common.JsonRpcErrorUnsupportedException {
				t.Fatalf("expected JSON-RPC -32601, got %#v", jre)
			}
		})
	}

	t.Run("EVM methods pass through pre-forward hook", func(t *testing.T) {
		t.Parallel()
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"eth_blockNumber","params":[],"id":1}`))
		handled, resp, err := HandleProjectPreForward(context.Background(), nil, req)
		if handled || resp != nil || err != nil {
			t.Fatalf("expected pass-through, got handled=%v resp=%v err=%v", handled, resp, err)
		}
	})
}
