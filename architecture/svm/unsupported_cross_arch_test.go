package svm

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/erpc/erpc/common"
)

func TestExtract_MethodNotAvailable_ReturnsUnsupported(t *testing.T) {
	t.Parallel()

	extractor := NewJsonRpcErrorExtractor()
	up := &stubSvmUpstream{cfg: &common.UpstreamConfig{Type: common.UpstreamTypeSvm}}

	for _, tc := range []struct {
		name   string
		method string
		code   int
		msg    string
	}{
		{
			name:   "eth_chainId -32600 is not available on SVM",
			method: "eth_chainId",
			code:   -32600,
			msg:    "eth_chainId is not available on the SOLANA_MAINNET network. For more information, see our docs.",
		},
		{
			name:   "eth_blockNumber -32000 is not available on SVM",
			method: "eth_blockNumber",
			code:   -32000,
			msg:    "eth_blockNumber is not available on this network",
		},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"` + tc.method + `","params":[],"id":1}`))
			nr := common.NewNormalizedResponse().WithRequest(req)
			resp := &http.Response{StatusCode: 200, Header: http.Header{}}
			jr := common.MustNewJsonRpcResponse(1, nil, common.NewErrJsonRpcExceptionExternal(tc.code, tc.msg, ""))

			err := extractor.Extract(resp, nr, jr, up)
			if !common.HasErrorCode(err, common.ErrCodeEndpointUnsupported) {
				t.Fatalf("expected ErrEndpointUnsupported, got %T: %v", err, err)
			}
		})
	}
}

func TestHandleProjectPreForward_RejectsCrossArchEvmMethodsOnSvm(t *testing.T) {
	t.Parallel()

	h := &SvmArchitectureHandler{}
	for _, method := range []string{"eth_chainId", "eth_call", "net_version", "web3_clientVersion", "debug_traceTransaction", "trace_block"} {
		method := method
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"` + method + `","params":[],"id":1}`))
			handled, resp, err := h.HandleProjectPreForward(context.Background(), nil, req)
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
}

type stubSvmUpstream struct {
	common.Upstream
	cfg *common.UpstreamConfig
}

func (s *stubSvmUpstream) Config() *common.UpstreamConfig { return s.cfg }
