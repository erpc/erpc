package common

import "testing"

func TestIsMethodNotAvailableMessage(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		reqMethod string
		msg       string
		want      bool
	}{
		{
			name:      "provider method unavailable with Block in method name",
			reqMethod: "getLatestBlockhash",
			msg:       "getLatestBlockhash is not available on the ETH_MAINNET network. For more information, see our docs.",
			want:      true,
		},
		{
			name:      "provider method unavailable with Header in method name",
			reqMethod: "eth_getHeaderByNumber",
			msg:       "eth_getHeaderByNumber is not available on the ARB_MAINNET network.",
			want:      true,
		},
		{
			name:      "provider method unavailable with Transaction in method name",
			reqMethod: "eth_getTransactionBySenderAndNonce",
			msg:       "eth_getTransactionBySenderAndNonce is not available on this network",
			want:      true,
		},
		{
			name:      "quoted method unavailable",
			reqMethod: "trace_block",
			msg:       "`trace_block` is not available on your plan",
			want:      true,
		},
		{
			name:      "case-insensitive method prefix",
			reqMethod: "eth_chainId",
			msg:       "ETH_CHAINID is not available on the SOLANA_MAINNET network.",
			want:      true,
		},
		{
			name:      "genuine missing data requested data is not available",
			reqMethod: "eth_call",
			msg:       "requested data is not available on this node",
			want:      false,
		},
		{
			name:      "genuine missing data fromBlock is not available",
			reqMethod: "eth_getLogs",
			msg:       "fromBlock 12345 is not available on this node",
			want:      false,
		},
		{
			name:      "genuine missing data Block status not available",
			reqMethod: "eth_getBlockByNumber",
			msg:       "Block status not available",
			want:      false,
		},
		{
			name:      "feature disabled prefix is not bare method unavailable",
			reqMethod: "debug_traceBlockByNumber",
			msg:       "Method debug_traceBlockByNumber: custom tracers are disabled",
			want:      false,
		},
		{
			name:      "empty method",
			reqMethod: "",
			msg:       "eth_call is not available",
			want:      false,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := IsMethodNotAvailableMessage(tc.reqMethod, tc.msg); got != tc.want {
				t.Fatalf("IsMethodNotAvailableMessage(%q, %q) = %v, want %v", tc.reqMethod, tc.msg, got, tc.want)
			}
		})
	}
}

func TestCrossArchitectureMethodPredicates(t *testing.T) {
	t.Parallel()

	for _, m := range []string{"getLatestBlockhash", "getBlockHeight", "getHealth", "getVersion", "getSlot", "getAccountInfo", "sendTransaction"} {
		if !IsCanonicalSvmMethod(m) {
			t.Fatalf("expected %q to be canonical SVM method", m)
		}
		if IsEvmNamespaceMethod(m) {
			t.Fatalf("expected %q not to be EVM namespace method", m)
		}
	}
	for _, m := range []string{"eth_chainId", "eth_call", "eth_getBlockByNumber", "net_version", "web3_clientVersion", "debug_traceTransaction", "trace_block", "ETH_BLOCKNUMBER"} {
		if !IsEvmNamespaceMethod(m) {
			t.Fatalf("expected %q to be EVM namespace method", m)
		}
		if IsCanonicalSvmMethod(m) {
			t.Fatalf("expected %q not to be canonical SVM method", m)
		}
	}
}
