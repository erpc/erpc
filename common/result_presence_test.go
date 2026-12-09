package common

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClassifyResultBytes_Semantics(t *testing.T) {
	cases := []struct {
		name   string
		method string
		raw    string
		want   ResultPresence
	}{
		// Scalar zeros are ALWAYS ResultPresent (fixes Robinhood 0x0 fee storm, balance/nonce/storage/code zeros).
		{"maxPriorityFeePerGas_0x0", "eth_maxPriorityFeePerGas", `"0x0"`, ResultPresent},
		{"gasPrice_0x0", "eth_gasPrice", `"0x0"`, ResultPresent},
		{"blobBaseFee_0x0", "eth_blobBaseFee", `"0x0"`, ResultPresent},
		{"getBalance_0x0", "eth_getBalance", `"0x0"`, ResultPresent},
		{"getTransactionCount_0x0", "eth_getTransactionCount", `"0x0"`, ResultPresent},
		{"getStorageAt_32byte_zero", "eth_getStorageAt", `"0x0000000000000000000000000000000000000000000000000000000000000000"`, ResultPresent},
		{"getCode_0x", "eth_getCode", `"0x"`, ResultPresent},
		{"eth_call_0x", "eth_call", `"0x"`, ResultPresent},
		{"eth_call_0x00", "eth_call", `"0x00"`, ResultPresent},
		{"getBlockTxCount_0x0", "eth_getBlockTransactionCountByNumber", `"0x0"`, ResultPresent},
		{"syncing_false", "eth_syncing", `false`, ResultPresent},
		{"svm_getFirstAvailableBlock_0", "getFirstAvailableBlock", `0`, ResultPresent},
		{"svm_getSlot_0", "getSlot", `0`, ResultPresent},
		{"svm_getAccountInfo_null_value", "getAccountInfo", `{"context":{"slot":10},"value":null}`, ResultPresent},

		// Unknown / unlisted custom methods are safe by default: scalar zeros, [], {}, "" are ResultPresent; null is ResultAbsent.
		{"unknown_method_0x0", "custom_feeOracle", `"0x0"`, ResultPresent},
		{"unknown_method_empty_array", "custom_list", `[]`, ResultPresent},
		{"unknown_method_empty_object", "custom_obj", `{}`, ResultPresent},
		{"unknown_method_empty_string", "custom_str", `""`, ResultPresent},
		{"unknown_method_null", "custom_lookup", `null`, ResultAbsent},

		// Collection methods classify [] (with optional whitespace) as ResultEmptySet,
		// and malformed/missing empty shapes (null, {}, "") as ResultAbsent.
		{"eth_getLogs_empty_array", "eth_getLogs", `[]`, ResultEmptySet},
		{"eth_getLogs_padded_array", "eth_getLogs", `  [   ]  `, ResultEmptySet},
		{"eth_getLogs_null", "eth_getLogs", `null`, ResultAbsent},
		{"eth_getLogs_scalar_0x", "eth_getLogs", `"0x"`, ResultAbsent},
		{"eth_getLogs_scalar_0x0", "eth_getLogs", `"0x0"`, ResultAbsent},
		{"eth_getLogs_nonempty", "eth_getLogs", `[{"logIndex":"0x0"}]`, ResultPresent},
		{"trace_filter_empty_array", "trace_filter", `[]`, ResultEmptySet},
		{"trace_filter_null", "trace_filter", `null`, ResultAbsent},
		{"trace_filter_scalar_0x", "trace_filter", `"0x"`, ResultAbsent},
		{"arbtrace_filter_empty_array", "arbtrace_filter", `[]`, ResultEmptySet},
		{"arbtrace_filter_scalar_0x", "arbtrace_filter", `"0x"`, ResultAbsent},
		{"eth_getBlockReceipts_empty_array", "eth_getBlockReceipts", `[]`, ResultEmptySet},
		{"eth_getBlockReceipts_null", "eth_getBlockReceipts", `null`, ResultAbsent},
		{"debug_traceBlockByNumber_padded", "debug_traceBlockByNumber", "[\n  \t ]", ResultEmptySet},
		{"debug_traceBlockByNumber_empty_obj", "debug_traceBlockByNumber", `{}`, ResultAbsent},
		{"debug_traceBlockByNumber_empty_str", "debug_traceBlockByNumber", `""`, ResultAbsent},
		{"trace_block_empty_array", "trace_block", `[]`, ResultEmptySet},
		{"trace_block_scalar_0x", "trace_block", `"0x"`, ResultAbsent},
		{"svm_getProgramAccounts_empty", "getProgramAccounts", `[]`, ResultEmptySet},
		{"svm_getProgramAccounts_with_context", "getProgramAccounts", `{"context":{"slot":10},"value":[]}`, ResultPresent},
		{"svm_getProgramAccounts_scalar_0x", "getProgramAccounts", `"0x"`, ResultAbsent},
		{"svm_getSignaturesForAddress_empty", "getSignaturesForAddress", `[]`, ResultEmptySet},

		// Point-object lookups classify null, empty bytes, {}, and "" as ResultAbsent.
		{"getBlockByNumber_null", "eth_getBlockByNumber", `null`, ResultAbsent},
		{"getBlockByNumber_whitespace_null", "eth_getBlockByNumber", `  null `, ResultAbsent},
		{"getBlockByNumber_empty_bytes", "eth_getBlockByNumber", ``, ResultAbsent},
		{"getBlockByNumber_empty_obj", "eth_getBlockByNumber", `{}`, ResultAbsent},
		{"getBlockByNumber_empty_str", "eth_getBlockByNumber", `""`, ResultAbsent},
		{"getBlockByNumber_empty_arr", "eth_getBlockByNumber", `[]`, ResultAbsent},
		{"getTransactionReceipt_empty_arr", "eth_getTransactionReceipt", `[]`, ResultAbsent},
		{"getTransactionReceipt_null", "eth_getTransactionReceipt", `null`, ResultAbsent},
		{"getTransactionByHash_null", "eth_getTransactionByHash", `null`, ResultAbsent},
		{"getTransactionByBlockNumberAndIndex_scalar_0x", "eth_getTransactionByBlockNumberAndIndex", `"0x"`, ResultAbsent},
		{"getTransactionByBlockNumberAndIndex_scalar_0x0", "eth_getTransactionByBlockNumberAndIndex", `"0x0"`, ResultAbsent},
		{"getTransactionByBlockNumberAndIndex_valid_obj", "eth_getTransactionByBlockNumberAndIndex", `{"hash":"0xabc"}`, ResultPresent},
		{"getBlockByNumber_scalar_0x", "eth_getBlockByNumber", `"0x"`, ResultAbsent},
		{"svm_getTransaction_null", "getTransaction", `null`, ResultAbsent},
		{"svm_getBlock_null", "getBlock", `null`, ResultAbsent},
		{"svm_getBlockTime_timestamp", "getBlockTime", `1700000000`, ResultPresent},
		{"svm_getBlockTime_zero", "getBlockTime", `0`, ResultPresent},

		// Customizable transaction tracers (e.g. Geth JS tracers) can return
		// legitimate scalar values such as false, 0, "0x0", or "0x".
		{"debug_traceTransaction_custom_false", "debug_traceTransaction", `false`, ResultPresent},
		{"debug_traceTransaction_custom_zero", "debug_traceTransaction", `0`, ResultPresent},
		{"debug_traceTransaction_custom_0x0", "debug_traceTransaction", `"0x0"`, ResultPresent},
		{"debug_traceTransaction_custom_0x", "debug_traceTransaction", `"0x"`, ResultPresent},
		{"debug_traceTransaction_null", "debug_traceTransaction", `null`, ResultAbsent},

		// Standard Parity/Erigon/Reth trace_transaction (array) and trace_get (object) reject scalar placeholders.
		{"trace_transaction_scalar_0x", "trace_transaction", `"0x"`, ResultAbsent},
		{"trace_transaction_scalar_0x0", "trace_transaction", `"0x0"`, ResultAbsent},
		{"trace_transaction_empty_array", "trace_transaction", `[]`, ResultAbsent},
		{"trace_transaction_valid_array", "trace_transaction", `[{"action":{"callType":"call"}}]`, ResultPresent},
		{"trace_get_scalar_0x", "trace_get", `"0x"`, ResultAbsent},
		{"trace_get_scalar_0x0", "trace_get", `"0x0"`, ResultAbsent},
		{"trace_get_empty_array", "trace_get", `[]`, ResultAbsent},
		{"trace_get_valid_object", "trace_get", `{"action":{"callType":"call"}}`, ResultPresent},

		// Transaction broadcast methods require a protocol-valid tx hash or 64-byte base58 signature.
		{"eth_sendRawTransaction_valid_hash", "eth_sendRawTransaction", `"0x33469b22e9f636356c4160a87eb19df52b7412e8eac32a4a55ffe88ea8350788"`, ResultPresent},
		{"eth_sendRawTransaction_0x0", "eth_sendRawTransaction", `"0x0"`, ResultAbsent},
		{"eth_sendRawTransaction_0x", "eth_sendRawTransaction", `"0x"`, ResultAbsent},
		{"eth_sendRawTransaction_oversized_65_hex", "eth_sendRawTransaction", `"0x033469b22e9f636356c4160a87eb19df52b7412e8eac32a4a55ffe88ea8350788"`, ResultAbsent},
		{"svm_sendTransaction_valid_sig", "sendTransaction", `"5VERv8NMvzbJMEkV8xnrLkEaWRtSz9CosKDYjCJjBRnbJLgp8uirBgmQpjKhoR4tjF3ZpRzrFmBV6UjKdiSZkQUW"`, ResultPresent},
		{"svm_sendTransaction_short_base58", "sendTransaction", `"5VERv8NMvzbJMEkV8xnrLkEaWRtSz9CosKDYjCJj"`, ResultAbsent},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ClassifyResultBytes(tc.method, []byte(tc.raw))
			assert.Equal(t, tc.want, got, "method=%s raw=%q", tc.method, tc.raw)
		})
	}
}

func TestCanonicalHash_PreservesRootIdentity(t *testing.T) {
	// Root-level distinct semantic values MUST never collide to the same hash
	// (fixes the Sonic null-vs-[] consensus collapse and shadow mismatch masking).
	distinctRoots := map[string]string{
		"null":       `null`,
		"emptyArray": `[]`,
		"emptyObj":   `{}`,
		"emptyStr":   `""`,
		"emptyHex":   `"0x"`,
		"zeroHex":    `"0x0"`,
		"zeroNum":    `0`,
		"boolFalse":  `false`,
	}

	seen := make(map[string]string, len(distinctRoots))
	for name, raw := range distinctRoots {
		jrr := MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(raw), nil)
		h, err := jrr.CanonicalHash()
		require.NoError(t, err, name)
		require.NotEmpty(t, h, name)
		if prev, dup := seen[h]; dup {
			t.Fatalf("root hash collision between %s and %s (hash=%s)", prev, name, h)
		}
		seen[h] = name
	}

	// EVM QUANTITY methods normalize leading hex zeros ("0x0" == "0x00000000",
	// "0x1" == "0x01"), while EVM DATA methods (eth_call, eth_getCode,
	// eth_getStorageAt) and opaque/methodless hashes preserve exact byte width.
	for _, qtyMethod := range []string{"eth_getBalance", "eth_maxPriorityFeePerGas", "eth_blockNumber"} {
		h0, err := MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`"0x0"`), nil).CanonicalHashForMethod(qtyMethod)
		require.NoError(t, err)
		h00, err := MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`"0x00000000"`), nil).CanonicalHashForMethod(qtyMethod)
		require.NoError(t, err)
		assert.Equal(t, h0, h00, "%s: zero hex quantities must normalize identically", qtyMethod)

		h1, err := MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`"0x1"`), nil).CanonicalHashForMethod(qtyMethod)
		require.NoError(t, err)
		h01, err := MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`"0x01"`), nil).CanonicalHashForMethod(qtyMethod)
		require.NoError(t, err)
		assert.Equal(t, h1, h01, "%s: leading-zero hex quantities must normalize identically", qtyMethod)
	}
	for _, dataMethod := range []string{"eth_call", "eth_getCode", "eth_getStorageAt", ""} {
		h00, err := MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`"0x00"`), nil).CanonicalHashForMethod(dataMethod)
		require.NoError(t, err)
		h0000, err := MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`"0x0000"`), nil).CanonicalHashForMethod(dataMethod)
		require.NoError(t, err)
		assert.NotEqual(t, h00, h0000, "method=%q: distinct zero-filled DATA widths must produce different hashes", dataMethod)

		h01, err := MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`"0x01"`), nil).CanonicalHashForMethod(dataMethod)
		require.NoError(t, err)
		h0001, err := MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`"0x0001"`), nil).CanonicalHashForMethod(dataMethod)
		require.NoError(t, err)
		assert.NotEqual(t, h01, h0001, "method=%q: leading-zero DATA widths must produce different hashes", dataMethod)

		hUpper, err := MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`"0X00Ab"`), nil).CanonicalHashForMethod(dataMethod)
		require.NoError(t, err)
		hLower, err := MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`"0x00ab"`), nil).CanonicalHashForMethod(dataMethod)
		require.NoError(t, err)
		assert.Equal(t, hUpper, hLower, "method=%q: hex case differences at equal byte width must agree", dataMethod)
	}

	// Empty object after stripping all-emptyish fields still hashes as {} (not null or []).
	hObjEmpty, err := MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`{"a":null,"b":"0x0"}`), nil).CanonicalHash()
	require.NoError(t, err)
	hObjLiteral, err := MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`{}`), nil).CanonicalHash()
	require.NoError(t, err)
	assert.Equal(t, hObjLiteral, hObjEmpty)
}

func TestSetLastValidResponse_PresenceRanking(t *testing.T) {
	ctx := context.Background()
	req := NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockReceipts","params":["0x1"]}`))

	respNull := NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(
		MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`null`), nil))
	respEmptyArr := NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(
		MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`[]`), nil))
	respData := NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(
		MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`[{"status":"0x1"}]`), nil))

	assert.True(t, req.SetLastValidResponse(ctx, respNull))
	assert.Same(t, respNull, req.LastValidResponse())

	// [] (ResultEmptySet) upgrades null (ResultAbsent).
	assert.True(t, req.SetLastValidResponse(ctx, respEmptyArr))
	assert.Same(t, respEmptyArr, req.LastValidResponse())

	// null must NOT downgrade [].
	assert.False(t, req.SetLastValidResponse(ctx, respNull))
	assert.Same(t, respEmptyArr, req.LastValidResponse())

	// Data (ResultPresent) upgrades [].
	assert.True(t, req.SetLastValidResponse(ctx, respData))
	assert.Same(t, respData, req.LastValidResponse())

	// Neither [] nor null may downgrade ResultPresent.
	assert.False(t, req.SetLastValidResponse(ctx, respEmptyArr))
	assert.False(t, req.SetLastValidResponse(ctx, respNull))
	assert.Same(t, respData, req.LastValidResponse())
}

func TestConsensusPolicyDefaults_PreferLargerResponsesFalse(t *testing.T) {
	cfg := &ConsensusPolicyConfig{}
	require.NoError(t, cfg.SetDefaults())
	require.NotNil(t, cfg.PreferNonEmpty)
	assert.True(t, *cfg.PreferNonEmpty)
	require.NotNil(t, cfg.PreferLargerResponses)
	assert.False(t, *cfg.PreferLargerResponses, "PreferLargerResponses must default to false")
}

func TestIsEmptyBlockProvableMethod_ExcludesTraceBlock(t *testing.T) {
	assert.True(t, IsBlockCollectionMethod("trace_block"), "trace_block [] still classifies as ResultEmptySet")
	assert.False(t, IsEmptyBlockProvableMethod("trace_block"), "PoW reward traces mean empty tx root + 0 gasUsed does not prove trace_block is empty")
	assert.True(t, IsBlockCollectionMethod("trace_replayBlockTransactions"), "trace_replayBlockTransactions [] still classifies as ResultEmptySet")
	assert.False(t, IsEmptyBlockProvableMethod("trace_replayBlockTransactions"), "Erigon stateDiff+includeWithdrawals can emit synthetic entries on zero-tx blocks")
	assert.False(t, IsEmptyBlockProvableMethod("arbtrace_replayBlockTransactions"))

	for _, m := range []string{
		"eth_getBlockReceipts",
		"debug_getRawReceipts",
		"debug_traceBlockByNumber",
		"debug_traceBlockByHash",
		"arbtrace_block",
	} {
		assert.True(t, IsEmptyBlockProvableMethod(m), "%s should be provable empty by zero-tx/zero-gas header", m)
	}
}

func TestJsonRpcResponse_IsNullResult(t *testing.T) {
	var nilResp *JsonRpcResponse
	assert.False(t, nilResp.IsNullResult())
	assert.True(t, MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`null`), nil).IsNullResult())
	assert.True(t, MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(" \t\nnull\r "), nil).IsNullResult())
	for _, raw := range []string{``, `{}`, `""`, `"0x"`, `[]`, `123`, `false`} {
		assert.False(t, MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(raw), nil).IsNullResult(), "raw=%q", raw)
	}
}

func TestIsValidTxBroadcastAck(t *testing.T) {
	validSvmSig := `"5VERv8NMvzbJMEkV8xnrLkEaWRtSz9CosKDYjCJjBRnbJLgp8uirBgmQpjKhoR4tjF3ZpRzrFmBV6UjKdiSZkQUW"`
	validEvmHash := `"0x33469b22e9f636356c4160a87eb19df52b7412e8eac32a4a55ffe88ea8350788"`
	zeroEvmHash := `"0x0000000000000000000000000000000000000000000000000000000000000000"`
	zeroSvmSig := `"` + "1111111111111111111111111111111111111111111111111111111111111111" + `"`
	shortBase58 := `"11111111111111111111111111111111"` // 32 bytes (pubkey, not 64-byte signature)
	nonZeroShortBase58 := `"2222222222222222222222222222222222222222222222222222222222222222"`
	tooLongBase58 := `"zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz"` // 90 chars -> 66 bytes

	assert.True(t, IsValidTxBroadcastAck("eth_sendRawTransaction", []byte(validEvmHash)))
	assert.False(t, IsValidTxBroadcastAck("eth_sendRawTransaction", []byte(zeroEvmHash)))
	assert.False(t, IsValidTxBroadcastAck("eth_sendRawTransaction", []byte(`"0x0"`)))
	assert.False(t, IsValidTxBroadcastAck("eth_sendRawTransaction", []byte(`"0x"`)))
	assert.False(t, IsValidTxBroadcastAck("eth_sendRawTransaction", []byte(`null`)))
	assert.False(t, IsValidTxBroadcastAck("eth_sendRawTransaction", []byte(validSvmSig)))

	assert.True(t, IsValidTxBroadcastAck("sendTransaction", []byte(validSvmSig)))
	assert.True(t, IsValidTxBroadcastAck("sendRawTransaction", []byte(validSvmSig)))
	assert.False(t, IsValidTxBroadcastAck("sendTransaction", []byte(zeroSvmSig)))
	assert.False(t, IsValidTxBroadcastAck("sendTransaction", []byte(shortBase58)))
	assert.False(t, IsValidTxBroadcastAck("sendTransaction", []byte(nonZeroShortBase58)))
	assert.False(t, IsValidTxBroadcastAck("sendTransaction", []byte(tooLongBase58)))
	assert.False(t, IsValidTxBroadcastAck("sendTransaction", []byte(validEvmHash)))
	assert.False(t, IsValidTxBroadcastAck("eth_call", []byte(validEvmHash)))
}

func TestClassifyResultBytes_ZeroAllocs(t *testing.T) {
	cases := []struct {
		method string
		raw    []byte
		want   ResultPresence
	}{
		{"eth_getLogs", []byte(`[]`), ResultEmptySet},
		{"eth_getBlockByNumber", []byte(`{"number":"0x1"}`), ResultPresent},
		{"eth_getBlockByNumber", []byte(`null`), ResultAbsent},
		{"eth_getBlockReceipts", []byte(`[]`), ResultEmptySet},
		{"eth_getTransactionReceipt", []byte(`{"status":"0x1"}`), ResultPresent},
		{"eth_maxPriorityFeePerGas", []byte(`"0x0"`), ResultPresent},
		{"eth_call", []byte(`"0x"`), ResultPresent},
		{"eth_sendRawTransaction", []byte(`"0x33469b22e9f636356c4160a87eb19df52b7412e8eac32a4a55ffe88ea8350788"`), ResultPresent},
		{"sendTransaction", []byte(`"5VERv8NMvzbJMEkV8xnrLkEaWRtSz9CosKDYjCJjBRnbJLgp8uirBgmQpjKhoR4tjF3ZpRzrFmBV6UjKdiSZkQUW"`), ResultPresent},
		{"trace_transaction", []byte(`[]`), ResultAbsent},
		{"getProgramAccounts", []byte(`[]`), ResultEmptySet},
	}
	for _, tc := range cases {
		t.Run(tc.method, func(t *testing.T) {
			require.Equal(t, tc.want, ClassifyResultBytes(tc.method, tc.raw))
			allocs := testing.AllocsPerRun(100, func() {
				if got := ClassifyResultBytes(tc.method, tc.raw); got != tc.want {
					t.Fatalf("unexpected presence %v", got)
				}
			})
			assert.Zero(t, allocs, "ClassifyResultBytes(%q) must not allocate", tc.method)
		})
	}
}
