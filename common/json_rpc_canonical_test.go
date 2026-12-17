package common

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func domOracleHash(t *testing.T, raw []byte, normalizeQty bool, ignoreFields []string) (string, error) {
	t.Helper()
	var obj interface{}
	if err := SonicCfg.Unmarshal(raw, &obj); err != nil {
		return "", err
	}
	if len(ignoreFields) > 0 {
		obj = removeFieldsByPaths(obj, ignoreFields)
	}
	h := sha256.New()
	if err := canonicalizeRootTo(h, obj, normalizeQty); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func makeBenchSvmBlockBytes(targetBytes int) []byte {
	baseTx := map[string]any{
		"transaction": map[string]any{
			"signatures": []string{
				"5vK8Wg6JKQJk8Q4Q6ZQ6ZQ6ZQ6ZQ6ZQ6ZQ6ZQ6ZQ6ZQ6ZQ6ZQ6ZQ6ZQ6ZQ6ZQ6ZQ6ZQ6ZQ6ZQ6ZQ6ZQ6ZQ6ZQ6ZQ6ZQ6ZQ6ZQ",
			},
			"message": map[string]any{
				"accountKeys": []string{
					"7nY7H7H7H7H7H7H7H7H7H7H7H7H7H7H7H7H7H7H7H7H7",
					"8oZ8Z8Z8Z8Z8Z8Z8Z8Z8Z8Z8Z8Z8Z8Z8Z8Z8Z8Z8Z8Z8",
					"9pA9A9A9A9A9A9A9A9A9A9A9A9A9A9A9A9A9A9A9A9A9",
					"11111111111111111111111111111111",
				},
				"header": map[string]any{
					"numRequiredSignatures":       1,
					"numReadonlySignedAccounts":   0,
					"numReadonlyUnsignedAccounts": 2,
				},
				"recentBlockhash": "9pA9A9A9A9A9A9A9A9A9A9A9A9A9A9A9A9A9A9A9A9A9",
				"instructions": []any{
					map[string]any{"programIdIndex": 3, "accounts": []int{0, 1, 2}, "data": "3Bxs4h24hBtQy9rw"},
					map[string]any{"programIdIndex": 2, "accounts": []int{0, 1}, "data": "2g9x8a7b6c5d4e3f"},
				},
			},
		},
		"meta": map[string]any{
			"err":               nil,
			"fee":               5000,
			"preBalances":       []int64{1000000000, 5000000, 2039280, 1},
			"postBalances":      []int64{999995000, 5000000, 2039280, 1},
			"preTokenBalances":  []any{},
			"postTokenBalances": []any{},
			"logMessages": []string{
				"Program ComputeBudget111111111111111111111111111111 invoke [1]",
				"Program ComputeBudget111111111111111111111111111111 success",
				"Program 11111111111111111111111111111111 invoke [1]",
				"Program 11111111111111111111111111111111 success",
			},
			"rewards":              nil,
			"loadedAddresses":      map[string]any{"writable": []any{}, "readonly": []any{}},
			"computeUnitsConsumed": 2450,
		},
		"version": 0,
	}
	txRaw, _ := json.Marshal(baseTx)
	n := targetBytes / len(txRaw)
	if n < 1 {
		n = 1
	}
	txs := make([]any, n)
	for i := range txs {
		txs[i] = baseTx
	}
	block := map[string]any{
		"blockhash":         "2vJ8J8J8J8J8J8J8J8J8J8J8J8J8J8J8J8J8J8J8J8J8",
		"previousBlockhash": "1uH7H7H7H7H7H7H7H7H7H7H7H7H7H7H7H7H7H7H7H7H7",
		"parentSlot":        310000000,
		"blockHeight":       290000000,
		"blockTime":         1764000000,
		"transactions":      txs,
		"rewards":           []any{},
	}
	raw, _ := json.Marshal(block)
	return raw
}

func TestCanonicalHashJSONBytes_ExactParityWithDOMOracle(t *testing.T) {
	t.Parallel()

	svmSmall := string(makeBenchSvmBlockBytes(8 * 1024))
	cases := []struct {
		name   string
		raw    string
		ignore []string
	}{
		{name: "evm_block", raw: ethGetBlockByNumberResponse},
		{name: "evm_logs", raw: ethGetLogsResponse},
		{name: "evm_logs_ignored", raw: ethGetLogsResponse, ignore: []string{"*.blockNumber", "*.transactionIndex"}},
		{name: "evm_trace", raw: debugTraceBlockByNumberResponse},
		{name: "svm_block", raw: svmSmall},
		{name: "svm_block_ignored_top", raw: svmSmall, ignore: []string{"blockTime", "rewards"}},
		{name: "svm_block_ignored_nested_wildcard", raw: svmSmall, ignore: []string{"transactions.*.meta.logMessages", "transactions.*.meta.loadedAddresses"}},
		{name: "root_null", raw: `null`},
		{name: "root_true", raw: `true`},
		{name: "root_false", raw: `false`},
		{name: "root_zero", raw: `0`},
		{name: "root_neg_zero", raw: `-0`},
		{name: "root_float_zero", raw: `0.0`},
		{name: "root_float_int", raw: `1.0`},
		{name: "root_sci_small", raw: `1e6`},
		{name: "root_sci_large", raw: `1e21`},
		{name: "root_large_int_over_53bit", raw: `9007199254740993`},
		{name: "root_float_frac", raw: `1.2345678901234567`},
		{name: "root_empty_string", raw: `""`},
		{name: "root_hex_empty", raw: `"0x"`},
		{name: "root_hex_upper_empty", raw: `"0X"`},
		{name: "root_hex_zero", raw: `"0x0"`},
		{name: "root_hex_zeros", raw: `"0x0000"`},
		{name: "root_hex_padded", raw: `"0x001a"`},
		{name: "root_hex_upper_mixed", raw: `"0X00Ab"`},
		{name: "root_hex_nonhex_0x", raw: `"0x00zz"`},
		{name: "root_string_null", raw: `"null"`},
		{name: "root_empty_array", raw: `[]`},
		{name: "root_empty_obj", raw: `{}`},
		{name: "positional_array_empties", raw: `[null, 0, -0, 0.0, "", "0x", "0x00", [], {}, false, true]`},
		{name: "nested_empty_objects", raw: `{"a":{"b":{"c":null,"d":"0x00","e":[],"f":0,"g":0.0}},"h":"0X0","k":1}`},
		{name: "all_empty_object", raw: `{"a":null,"b":"0x0","c":0,"d":[],"e":{}}`},
		{name: "escaped_strings_and_keys", raw: `{"\u0041":"0x001","B":"a\"b\\c\n\t","caf\u00e9":"emoji\ud83d\ude80","zero":"\u0030x0","keep":"val"}`},
		{name: "duplicate_keys_last_wins_value", raw: `{"a":"0x1","b":2,"a":"0x3"}`},
		{name: "duplicate_keys_last_wins_null", raw: `{"a":"0x1","b":2,"a":null}`},
		{name: "duplicate_keys_nested_all_cleared", raw: `{"outer":{"a":"0x1","a":null},"keep":1}`},
		{name: "duplicate_keys_nested_repopulated", raw: `{"outer":{"a":null,"a":"0x1"},"keep":1}`},
		{name: "ignore_empties_parent_object", raw: `{"a":{"x":"0x1"}}`, ignore: []string{"a.x"}},
		{name: "ignore_inside_array_element", raw: `{"arr":[{"x":"0x1"},{"x":"0x2","y":"0x3"}]}`, ignore: []string{"arr.*.x"}},
		{name: "whitespace_heavy", raw: " \n\t { \r\n \"z\" : [ 1 , \"0x0002\" , { \"q\" : null } ] , \"a\" : false } \t\n "},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, qty := range []bool{false, true} {
				want, wantErr := domOracleHash(t, []byte(tc.raw), qty, tc.ignore)
				require.NoError(t, wantErr, "oracle failed for qty=%v", qty)

				got, gotErr := canonicalHashJSONBytes([]byte(tc.raw), qty, tc.ignore)
				require.NoError(t, gotErr, "byte scanner failed for qty=%v", qty)
				assert.Equal(t, want, got, "hash mismatch for %s (qty=%v)", tc.name, qty)
			}
		})
	}
}

func TestCanonicalHashJSONBytes_IgnorePathEdgeCases(t *testing.T) {
	t.Parallel()

	t.Run("prefix_path_order_independent", func(t *testing.T) {
		raw1 := []byte(`{"logs":[{"blockTimestamp":"0x1"}],"receipt":{"blockTimestamp":"0x10","status":"0x1"}}`)
		raw2 := []byte(`{"logs":[{"blockTimestamp":"0x9"}],"receipt":{"blockTimestamp":"0x10","status":"0x1"}}`)
		rawDiffReceipt := []byte(`{"logs":[{"blockTimestamp":"0x1"}],"receipt":{"blockTimestamp":"0x20","status":"0x1"}}`)

		h1a, err := canonicalHashJSONBytes(raw1, false, []string{"logs", "logs.*.blockTimestamp"})
		require.NoError(t, err)
		h1b, err := canonicalHashJSONBytes(raw1, false, []string{"logs.*.blockTimestamp", "logs"})
		require.NoError(t, err)
		h2, err := canonicalHashJSONBytes(raw2, false, []string{"logs", "logs.*.blockTimestamp"})
		require.NoError(t, err)
		hDiff, err := canonicalHashJSONBytes(rawDiffReceipt, false, []string{"logs", "logs.*.blockTimestamp"})
		require.NoError(t, err)

		assert.Equal(t, h1a, h1b, "prefix path order must not change hash")
		assert.Equal(t, h1a, h2, "ignored logs must match")
		assert.NotEqual(t, h1a, hDiff, "receipt.blockTimestamp must not be stripped")
	})

	t.Run("wildcard_alongside_explicit_key_path", func(t *testing.T) {
		raw1 := []byte(`{"meta":{"logs":{"meta":"0x1","keep":"0x2"},"receipt":"0xaaa"},"other":{"receipt":"0xbbb","keep":"0x3"}}`)
		raw2 := []byte(`{"meta":{"logs":{"meta":"0x9","keep":"0x2"},"receipt":"0xccc"},"other":{"receipt":"0xddd","keep":"0x3"}}`)

		h1, err := canonicalHashJSONBytes(raw1, false, []string{"meta.logs.meta", "*.receipt"})
		require.NoError(t, err)
		h2, err := canonicalHashJSONBytes(raw2, false, []string{"meta.logs.meta", "*.receipt"})
		require.NoError(t, err)
		assert.Equal(t, h1, h2, "both explicit path and sibling wildcard must strip")
	})
}

func TestCanonicalHashJSONBytes_InvalidJSONErrors(t *testing.T) {
	t.Parallel()

	badInputs := []struct {
		name   string
		raw    string
		ignore []string
	}{
		{name: "empty", raw: ``},
		{name: "whitespace_only", raw: `   `},
		{name: "truncated_obj", raw: `{"a": 1`},
		{name: "truncated_arr", raw: `[1, 2`},
		{name: "trailing_comma_obj", raw: `{"a": 1,}`},
		{name: "trailing_comma_arr", raw: `[1,]`},
		{name: "trailing_garbage", raw: `{"a": 1} extra`},
		{name: "leading_zero_number", raw: `01`},
		{name: "bad_escape", raw: `"\x20"`},
		{name: "unescaped_control", raw: "\"a\x01b\""},
		{name: "invalid_inside_ignored_field", raw: `{"a": bad, "b": 1}`, ignore: []string{"a"}},
		{name: "too_deep", raw: strings.Repeat("[", maxCanonicalJSONDepth+5) + strings.Repeat("]", maxCanonicalJSONDepth+5)},
	}

	for _, tc := range badInputs {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := canonicalHashJSONBytes([]byte(tc.raw), false, tc.ignore)
			assert.Error(t, err, "expected error for %s", tc.name)
		})
	}
}

func BenchmarkCanonicalHash_SolanaGetBlock_8MB(b *testing.B) {
	raw := makeBenchSvmBlockBytes(8700000)
	ignoreTop := []string{"blockTime", "rewards"}
	ignoreNested := []string{"transactions.*.meta.logMessages", "transactions.*.meta.loadedAddresses"}

	b.Run("no_ignore", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			r := &JsonRpcResponse{result: raw}
			if _, err := r.CanonicalHashForMethod("getBlock"); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("ignore_top", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			r := &JsonRpcResponse{result: raw}
			if _, err := r.CanonicalHashWithIgnoredFieldsForMethod("getBlock", ignoreTop); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("ignore_nested_wildcard", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			r := &JsonRpcResponse{result: raw}
			if _, err := r.CanonicalHashWithIgnoredFieldsForMethod("getBlock", ignoreNested); err != nil {
				b.Fatal(err)
			}
		}
	})
}
