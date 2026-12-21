package common

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// domOracleHash is a test-only reference implementation mirroring the legacy
// Unmarshal + removeFieldsByPaths + DOM canonicalizeRootTo pipeline. It exists
// solely to verify bit-for-bit hash parity against canonicalHashJSONBytes.
func domOracleHash(t *testing.T, raw []byte, normalizeQty bool, ignoreFields []string) (string, error) {
	t.Helper()
	var obj interface{}
	if err := SonicCfg.Unmarshal(raw, &obj); err != nil {
		return "", err
	}
	if len(ignoreFields) > 0 {
		obj = oracleRemoveFieldsByPaths(obj, ignoreFields)
	}
	h := sha256.New()
	if err := oracleCanonicalizeRootTo(h, obj, normalizeQty); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func oracleCanonicalizeRootTo(w io.Writer, v interface{}, normalizeRootQuantity bool) error {
	cw := canonicalHasher{w: w}
	if !normalizeRootQuantity {
		if s, ok := v.(string); ok {
			if err := writePreservedHexWidthStringTo(&cw, s); err != nil {
				return err
			}
			return cw.flush()
		}
	}
	if err := oracleCanonicalizeValueTo(&cw, v); err != nil {
		return err
	}
	return cw.flush()
}

func oracleCanonicalizeValueTo(cw *canonicalHasher, v interface{}) error {
	switch val := v.(type) {
	case nil:
		cw.writeString("null")
		return cw.err
	case map[string]interface{}:
		wrote, err := oracleCanonicalizeObjectTo(cw, val)
		if err != nil {
			return err
		}
		if !wrote {
			cw.writeString("{}")
		}
		return cw.err
	case []interface{}:
		cw.writeByte('[')
		for i, item := range val {
			if i > 0 {
				cw.writeByte(',')
			}
			if err := oracleCanonicalizeValueTo(cw, item); err != nil {
				return err
			}
		}
		cw.writeByte(']')
		return cw.err
	case string:
		return writeCanonicalStringTo(cw, val)
	case bool:
		if val {
			cw.writeString("true")
		} else {
			cw.writeString("false")
		}
		return cw.err
	case float64:
		if val == 0 {
			cw.writeByte('0')
			return cw.err
		}
		b, err := SonicCfg.Marshal(val)
		if err != nil {
			return err
		}
		cw.writeBytes(b)
		return cw.err
	default:
		b, err := SonicCfg.Marshal(val)
		if err != nil {
			return err
		}
		cw.writeBytes(b)
		return cw.err
	}
}

func oracleHasNonEmptyObjectField(v interface{}) bool {
	if v == nil {
		return false
	}
	switch val := v.(type) {
	case string:
		return !isEmptyishString(val)
	case []interface{}:
		return len(val) > 0
	case map[string]interface{}:
		for _, child := range val {
			if oracleHasNonEmptyObjectField(child) {
				return true
			}
		}
		return false
	case float64:
		return val != 0
	case bool:
		return true
	default:
		return true
	}
}

func oracleCanonicalizeObjectTo(cw *canonicalHasher, val map[string]interface{}) (bool, error) {
	if len(val) == 0 {
		return false, nil
	}
	keys := make([]string, 0, len(val))
	for k, vv := range val {
		if oracleHasNonEmptyObjectField(vv) {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return false, nil
	}
	sort.Strings(keys)
	cw.writeByte('{')
	for i, k := range keys {
		if i > 0 {
			cw.writeByte(',')
		}
		if err := writeJSONStringTo(cw, k); err != nil {
			return false, err
		}
		cw.writeByte(':')
		if err := oracleCanonicalizeValueTo(cw, val[k]); err != nil {
			return false, err
		}
	}
	cw.writeByte('}')
	return true, cw.err
}

func oracleRemoveFieldsByPaths(obj interface{}, paths []string) interface{} {
	if obj == nil || len(paths) == 0 {
		return obj
	}
	pathTree := make(map[string]interface{})
	for _, path := range paths {
		parts := strings.Split(path, ".")
		current := pathTree
		for i, part := range parts {
			if i == len(parts)-1 {
				current[part] = true
			} else {
				if _, exists := current[part]; !exists {
					current[part] = make(map[string]interface{})
				}
				if next, ok := current[part].(map[string]interface{}); ok {
					current = next
				}
			}
		}
	}
	return oracleRemoveFieldsRecursive(obj, pathTree)
}

func oracleRemoveFieldsRecursive(obj interface{}, pathTree map[string]interface{}) interface{} {
	switch v := obj.(type) {
	case map[string]interface{}:
		result := make(map[string]interface{})
		for key, value := range v {
			if pathNode, exists := pathTree[key]; exists {
				if pathNode == true {
					continue
				} else if nestedTree, ok := pathNode.(map[string]interface{}); ok {
					result[key] = oracleRemoveFieldsRecursive(value, nestedTree)
				}
			} else if wildcardTree, exists := pathTree["*"]; exists {
				if nestedTree, ok := wildcardTree.(map[string]interface{}); ok {
					result[key] = oracleRemoveFieldsRecursive(value, nestedTree)
				}
			} else {
				result[key] = value
			}
		}
		return result
	case []interface{}:
		if wildcardTree, exists := pathTree["*"]; exists {
			if nestedTree, ok := wildcardTree.(map[string]interface{}); ok {
				result := make([]interface{}, len(v))
				for i, item := range v {
					result[i] = oracleRemoveFieldsRecursive(item, nestedTree)
				}
				return result
			}
		}
		return v
	default:
		return obj
	}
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

func makePrestateTracerObjectBytes(numKeys int) []byte {
	var b strings.Builder
	b.WriteByte('{')
	for i := 0; i < numKeys; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		if i%3 == 0 {
			fmt.Fprintf(&b, `"0x%040x":{"balance":"0x0000","nonce":0,"storage":{"0x01":"0x00000000"}}`, i)
		} else {
			fmt.Fprintf(&b, `"0x%040x":{"balance":"0x00%x","nonce":%d,"storage":{"0x01":"0x000%x"}}`, i, i+1, i, i+7)
		}
	}
	b.WriteByte('}')
	return []byte(b.String())
}

func TestCanonicalHashJSONBytes_ExactParityWithDOMOracle(t *testing.T) {
	t.Parallel()

	svmSmall := string(makeBenchSvmBlockBytes(8 * 1024))
	prestateObj := string(makePrestateTracerObjectBytes(1000))

	// Wide (>32-field) nested objects exercising objectHasSurvivingNonEmpty's map branch.
	var wideCleared, wideSurviving strings.Builder
	wideCleared.WriteString(`{"nested":{`)
	wideSurviving.WriteString(`{"nested":{`)
	for i := 0; i < 40; i++ {
		if i > 0 {
			wideCleared.WriteByte(',')
			wideSurviving.WriteByte(',')
		}
		fmt.Fprintf(&wideCleared, `"k%02d":"0x%x","k%02d":null`, i, i+1, i)
		if i == 39 {
			fmt.Fprintf(&wideSurviving, `"k%02d":"0x%x"`, i, i+1)
		} else {
			fmt.Fprintf(&wideSurviving, `"k%02d":"0x%x","k%02d":0`, i, i+1, i)
		}
	}
	wideCleared.WriteString(`},"keep":1}`)
	wideSurviving.WriteString(`},"keep":1}`)

	cases := []struct {
		name   string
		raw    string
		ignore []string
	}{
		{name: "evm_block", raw: ethGetBlockByNumberResponse},
		{name: "evm_logs", raw: ethGetLogsResponse},
		{name: "evm_logs_ignored", raw: ethGetLogsResponse, ignore: []string{"*.blockNumber", "*.transactionIndex"}},
		{name: "evm_trace", raw: debugTraceBlockByNumberResponse},
		{name: "prestate_1000_keys", raw: prestateObj},
		{name: "prestate_1000_keys_ignored", raw: prestateObj, ignore: []string{"*.nonce"}},
		{name: "svm_block", raw: svmSmall},
		{name: "svm_block_ignored_top", raw: svmSmall, ignore: []string{"blockTime", "rewards"}},
		{name: "svm_block_ignored_nested_wildcard", raw: svmSmall, ignore: []string{"transactions.*.meta.logMessages", "transactions.*.meta.loadedAddresses"}},
		{name: "root_null", raw: `null`},
		{name: "root_true", raw: `true`},
		{name: "root_false", raw: `false`},
		{name: "root_zero", raw: `0`},
		{name: "root_neg_zero", raw: `-0`},
		{name: "root_neg_float_zero", raw: `-0.0`},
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
		{name: "duplicate_keys_wide_over_32_all_cleared", raw: wideCleared.String()},
		{name: "duplicate_keys_wide_over_32_surviving", raw: wideSurviving.String()},
		{name: "duplicate_keys_escaped_overwrites_unescaped", raw: `{"outer":{"a":"0x1","\u0061":null},"keep":1}`},
		{name: "duplicate_keys_unescaped_overwrites_escaped", raw: `{"outer":{"\u0061":"0x1","a":null},"keep":1}`},
		{name: "escaped_key_matches_ignore_field", raw: `{"\u0062lockTime":123456,"keep":"0x1"}`, ignore: []string{"blockTime"}},
		{name: "empty_key_ignored", raw: `{"":"drop","keep":"0x1"}`, ignore: []string{""}},
		{name: "explicit_key_precedence_over_wildcard", raw: `{"meta":{"logs":{"meta":"0x1","keep":"0x2"},"receipt":"0xaaa"},"other":{"receipt":"0xbbb","keep":"0x3"}}`, ignore: []string{"meta.logs.meta", "*.receipt"}},
		{name: "wildcard_leaf_object", raw: `{"a":"0x1","b":"0x2"}`, ignore: []string{"*"}},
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

func TestCanonicalHashJSONBytes_ControlByteParityWithSonic(t *testing.T) {
	t.Parallel()

	// Control bytes (< 0x20) must follow SonicCfg.Unmarshal tolerance identically:
	// accepted when SonicCfg accepts them (native Sonic ValidateString: false),
	// rejected when SonicCfg rejects them (e.g. encoding/json fallback).
	cases := []struct {
		name   string
		raw    string
		ignore []string
	}{
		{name: "raw_tab_in_value", raw: "{\"msg\":\"hello\tworld\"}"},
		{name: "raw_newline_in_value", raw: "{\"msg\":\"line1\nline2\"}"},
		{name: "raw_tab_in_key", raw: "{\"k\t1\":\"v\"}"},
		{name: "raw_tab_in_ignored_value", raw: "{\"drop\":\"a\tb\",\"keep\":1}", ignore: []string{"drop"}},
		{name: "raw_0x01_in_value", raw: "\"a\x01b\""},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			want, wantErr := domOracleHash(t, []byte(tc.raw), false, tc.ignore)
			got, gotErr := canonicalHashJSONBytes([]byte(tc.raw), false, tc.ignore)
			if wantErr != nil {
				assert.Error(t, gotErr, "scanner must reject when SonicCfg rejects (%s)", tc.name)
			} else {
				require.NoError(t, gotErr, "scanner must accept when SonicCfg accepts (%s)", tc.name)
				assert.Equal(t, want, got, "hash mismatch for %s", tc.name)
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

	t.Run("many_overlapping_wildcards_linear_compile", func(t *testing.T) {
		paths := make([]string, 0, 18)
		for i := 0; i < 18; i++ {
			prefix := strings.Repeat("*.", i)
			paths = append(paths, prefix+"a.b")
		}
		start := time.Now()
		tree := compileIgnoreTree(paths)
		elapsed := time.Since(start)
		require.NotNil(t, tree)
		assert.Less(t, elapsed, 50*time.Millisecond, "compileIgnoreTree must stay linear in path count")
	})
}

func TestCanonicalHashJSONBytes_LinearTimeDeepNesting(t *testing.T) {
	t.Parallel()

	// 1,000 nested objects wrapping a 1 MiB string: a naive non-memoized scanner
	// rescans ~1 GiB (quadratic in depth * size). With spanMeta memoization,
	// this completes strictly in O(N) time.
	t.Run("nested_objects", func(t *testing.T) {
		t.Parallel()
		const depth = 1000
		payload := strings.Repeat(`{"a":`, depth) + `"` + strings.Repeat("x", 1<<20) + `"` + strings.Repeat(`}`, depth)

		start := time.Now()
		got, err := canonicalHashJSONBytes([]byte(payload), false, nil)
		elapsed := time.Since(start)
		require.NoError(t, err)
		assert.NotEmpty(t, got)
		assert.Less(t, elapsed, 2*time.Second, "deeply nested large payload must hash in O(N), took %v", elapsed)

		want, err := domOracleHash(t, []byte(payload), false, nil)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})

	// Alternating array/object nesting ([{"a": x 1000 wrapping 1 MiB) exercises
	// spanMeta memoization across scanModeObjField array scans.
	t.Run("alternating_array_object", func(t *testing.T) {
		t.Parallel()
		const levels = 1000
		payload := strings.Repeat(`[{"a":`, levels) + `"` + strings.Repeat("x", 1<<20) + `"` + strings.Repeat(`}]`, levels)

		start := time.Now()
		got, err := canonicalHashJSONBytes([]byte(payload), false, nil)
		elapsed := time.Since(start)
		require.NoError(t, err)
		assert.NotEmpty(t, got)
		assert.Less(t, elapsed, 2*time.Second, "alternating array/object nesting must hash in O(N), took %v", elapsed)

		want, err := domOracleHash(t, []byte(payload), false, nil)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})

	// Deep pure nested arrays ({"x": [[[[[[[[ [1], [1], ... ]]]]]]]]}) must not
	// bloat spanMeta with array-element spans that emitArray never queries.
	t.Run("deep_nested_pure_arrays_bounded_span_meta", func(t *testing.T) {
		t.Parallel()
		const count = 50000
		var b strings.Builder
		b.WriteString(`{"x":` + strings.Repeat(`[`, 9))
		for i := 0; i < count; i++ {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(`[1]`)
		}
		b.WriteString(strings.Repeat(`]`, 9) + `}`)
		raw := []byte(b.String())

		s := borrowCanonicalScanner(raw, io.Discard)
		defer returnCanonicalScanner(s)
		_, err := s.emitValue(0, nil, 0)
		require.NoError(t, err)
		require.NoError(t, s.cw.flush())
		assert.LessOrEqual(t, len(s.spanMeta), 2, "array-element spans must not inflate spanMeta")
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
		{name: "invalid_inside_ignored_field", raw: `{"a": bad, "b": 1}`, ignore: []string{"a"}},
		{name: "too_deep_arrays", raw: strings.Repeat("[", maxCanonicalJSONDepth+1) + strings.Repeat("]", maxCanonicalJSONDepth+1)},
		{name: "too_deep_objects", raw: strings.Repeat(`{"a":`, maxCanonicalJSONDepth) + `{}` + strings.Repeat(`}`, maxCanonicalJSONDepth)},
	}

	for _, tc := range badInputs {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := canonicalHashJSONBytes([]byte(tc.raw), false, tc.ignore)
			assert.Error(t, err, "expected error for %s", tc.name)
		})
	}

	// Exact depth maxCanonicalJSONDepth must be accepted for both arrays and objects.
	okDeepArr := strings.Repeat("[", maxCanonicalJSONDepth) + strings.Repeat("]", maxCanonicalJSONDepth)
	_, err := canonicalHashJSONBytes([]byte(okDeepArr), false, nil)
	assert.NoError(t, err, "array depth == maxCanonicalJSONDepth should succeed")

	okDeepObj := strings.Repeat(`{"a":`, maxCanonicalJSONDepth-1) + `{}` + strings.Repeat(`}`, maxCanonicalJSONDepth-1)
	_, err = canonicalHashJSONBytes([]byte(okDeepObj), false, nil)
	assert.NoError(t, err, "object depth == maxCanonicalJSONDepth should succeed")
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
