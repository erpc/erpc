package svm

import (
	"bytes"
	"context"
	"encoding/json"
	"math/rand"
	"sort"
	"testing"

	"github.com/erpc/erpc/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPubkeyBase58_RoundTripAndOrdering(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewSource(42))

	edges := [][32]byte{
		{}, // all-zero pubkey
	}
	var one, maxMinusOne, maxKey [32]byte
	one[31] = 1
	for i := range maxKey {
		maxKey[i] = 0xff
		maxMinusOne[i] = 0xff
	}
	maxMinusOne[31] = 0xfe
	edges = append(edges, one, maxMinusOne, maxKey)

	for i := 0; i < 200; i++ {
		var k [32]byte
		_, _ = rng.Read(k[:])
		edges = append(edges, k)
	}

	for _, k := range edges {
		s := encodePubkey(k)
		got, ok := decodePubkey(s)
		require.True(t, ok, "decodePubkey failed for %q", s)
		require.Equal(t, k, got)

		if prev, hasPrev := predPubkey(k); hasPrev {
			assert.Equal(t, -1, bytes.Compare(prev[:], k[:]))
			succOfPrev, ok := succPubkey(prev)
			require.True(t, ok)
			assert.Equal(t, k, succOfPrev)
		}
		if succ, hasSucc := succPubkey(k); hasSucc {
			assert.Equal(t, 1, bytes.Compare(succ[:], k[:]))
			predOfSucc, ok := predPubkey(succ)
			require.True(t, ok)
			assert.Equal(t, k, predOfSucc)
		}
	}
}

func TestV2ScanCursor_PropertyCrossDialectEquivalenceAndLimitOneTermination(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	handler := &SvmArchitectureHandler{}
	ups := common.NewFakeUpstream("svm-scan-test")
	rng := rand.New(rand.NewSource(99))

	serveDialectPage := func(ledger [][32]byte, afterKey bool, sentCursor string, sentLimit int, withContext, useValueField, includeCount bool) []byte {
		start := 0
		if sentCursor != "" {
			ck, ok := decodePubkey(sentCursor)
			require.True(t, ok)
			start = sort.Search(len(ledger), func(i int) bool {
				c := bytes.Compare(ledger[i][:], ck[:])
				return c > 0 || (c == 0 && !afterKey)
			})
		}
		end := len(ledger)
		if sentLimit > 0 && start+sentLimit < end {
			end = start + sentLimit
		}
		accs := make([]map[string]interface{}, 0, end-start)
		for _, k := range ledger[start:end] {
			accs = append(accs, map[string]interface{}{
				"pubkey":  encodePubkey(k),
				"account": map[string]interface{}{"lamports": 1},
			})
		}
		var next interface{}
		if afterKey {
			if len(accs) > 0 && end < len(ledger) {
				next = encodePubkey(ledger[end-1])
			}
		} else {
			if len(accs) > 0 && (sentLimit <= 0 || len(accs) == sentLimit) {
				if succ, ok := succPubkey(ledger[end-1]); ok {
					next = encodePubkey(succ)
				}
			}
		}
		field := "accounts"
		if useValueField {
			field = "value"
		}
		page := map[string]interface{}{
			field:           accs,
			"paginationKey": next,
		}
		if includeCount {
			page["count"] = len(accs)
		}
		var top interface{} = page
		if withContext {
			top = map[string]interface{}{
				"context": map[string]interface{}{"slot": 500},
				"value":   page,
			}
		}
		raw, err := json.Marshal(top)
		require.NoError(t, err)
		return raw
	}

	for trial := 0; trial < 80; trial++ {
		n := rng.Intn(10)
		seen := map[[32]byte]bool{}
		var ledger [][32]byte
		for len(ledger) < n {
			var k [32]byte
			_, _ = rng.Read(k[:])
			if trial%5 == 0 && len(ledger) == 0 {
				k = [32]byte{}
			}
			if !seen[k] {
				seen[k] = true
				ledger = append(ledger, k)
			}
			if rng.Intn(2) == 0 && len(ledger) < n {
				if sk, ok := succPubkey(k); ok && !seen[sk] {
					seen[sk] = true
					ledger = append(ledger, sk)
				}
			}
		}
		sort.Slice(ledger, func(i, j int) bool {
			return bytes.Compare(ledger[i][:], ledger[j][:]) < 0
		})
		expected := make([]string, len(ledger))
		for i, k := range ledger {
			expected[i] = encodePubkey(k)
		}

		pageLimit := 1 + (trial % 4)
		method := "getProgramAccountsV2"
		cfgIdx := 1
		if trial%2 == 1 {
			method = "getTokenAccountsByOwnerV2"
			cfgIdx = 2
		}

		got := []string{}
		var cursor string
		terminated := false
		for step := 0; step < len(ledger)+4; step++ {
			withContext := (trial+step)%2 == 0
			useValueField := !withContext && method == "getTokenAccountsByOwnerV2"
			includeCount := step%2 == 0

			buildReq := func() *common.NormalizedRequest {
				cfg := map[string]interface{}{"limit": pageLimit}
				if withContext {
					cfg["withContext"] = true
				}
				if cursor != "" {
					cfg["paginationKey"] = cursor
				}
				var params []interface{}
				if cfgIdx == 2 {
					params = []interface{}{"11111111111111111111111111111111", map[string]interface{}{"programId": "TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA"}, cfg}
				} else {
					params = []interface{}{"11111111111111111111111111111111", cfg}
				}
				raw, err := json.Marshal(map[string]interface{}{"jsonrpc": "2.0", "id": step + 1, "method": method, "params": params})
				require.NoError(t, err)
				return common.NewNormalizedRequest(raw)
			}

			var normPages [2]struct {
				accounts []string
				count    *int
				next     *string
			}
			for dIdx, afterKey := range []bool{true, false} {
				nrq := buildReq()
				_, _, err := handler.HandleProjectPreForward(ctx, nil, nrq)
				require.NoError(t, err)
				jrq, _ := nrq.JsonRpcRequest(ctx)
				sentCfg := jrq.Params[cfgIdx].(map[string]interface{})
				sentCur, _ := sentCfg["paginationKey"].(string)
				sentLim, _ := scanConfigLimit(sentCfg["limit"])

				rawBody := serveDialectPage(ledger, afterKey, sentCur, int(sentLim), withContext, useValueField, includeCount)
				jrr := common.MustNewJsonRpcResponseFromBytes([]byte(`1`), rawBody, nil)
				nresp := common.NewNormalizedResponse().WithRequest(nrq).WithJsonRpcResponse(jrr)
				nresp, err = handler.HandleUpstreamPostForward(ctx, nil, ups, nrq, nresp, nil, false)
				require.NoError(t, err)

				outJrr, err := nresp.JsonRpcResponse(ctx)
				require.NoError(t, err)
				rawOut := outJrr.GetResultBytes()
				if withContext {
					var env struct {
						Value json.RawMessage `json:"value"`
					}
					require.NoError(t, json.Unmarshal(rawOut, &env))
					rawOut = env.Value
				}
				var parsed struct {
					Accounts      []struct{ Pubkey string } `json:"accounts"`
					Value         []struct{ Pubkey string } `json:"value"`
					Count         *int                      `json:"count"`
					PaginationKey *string                   `json:"paginationKey"`
				}
				require.NoError(t, json.Unmarshal(rawOut, &parsed))
				items := append(parsed.Accounts, parsed.Value...)
				for _, it := range items {
					normPages[dIdx].accounts = append(normPages[dIdx].accounts, it.Pubkey)
				}
				normPages[dIdx].count = parsed.Count
				normPages[dIdx].next = parsed.PaginationKey
				if parsed.Count != nil {
					assert.Equal(t, len(normPages[dIdx].accounts), *parsed.Count)
				}
				assert.LessOrEqual(t, len(normPages[dIdx].accounts), pageLimit)
			}

			assert.Equal(t, normPages[0].accounts, normPages[1].accounts, "trial %d step %d: dialect page mismatch", trial, step)

			chosen := normPages[step%2]
			got = append(got, chosen.accounts...)
			if chosen.next == nil {
				terminated = true
				break
			}
			cursor = *chosen.next
		}

		require.True(t, terminated, "trial %d (limit=%d, len=%d) failed to terminate", trial, pageLimit, len(ledger))
		assert.Equal(t, expected, got, "trial %d (limit=%d)", trial, pageLimit)
	}
}

func TestV2ScanCursor_MaxLimitCeilingAndDirectForwardSafety(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	handler := &SvmArchitectureHandler{}
	ups := common.NewFakeUpstream("svm-scan-ceiling")

	var k1, k2, k3 [32]byte
	k1[31] = 10
	k2[31] = 11
	k3[31] = 12
	p1, p2, p3 := encodePubkey(k1), encodePubkey(k2), encodePubkey(k3)

	t.Run("limit 10000 is never widened past provider ceiling and targets 9999", func(t *testing.T) {
		raw, err := json.Marshal(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "getProgramAccountsV2",
			"params":  []interface{}{"11111111111111111111111111111111", map[string]interface{}{"limit": 10000, "paginationKey": p2}},
		})
		require.NoError(t, err)
		nrq := common.NewNormalizedRequest(raw)
		_, _, err = handler.HandleProjectPreForward(ctx, nil, nrq)
		require.NoError(t, err)

		jrq, err := nrq.JsonRpcRequest(ctx)
		require.NoError(t, err)
		cfg := jrq.Params[1].(map[string]interface{})
		assert.Equal(t, p1, cfg["paginationKey"])
		sentLimit, ok := scanConfigLimit(cfg["limit"])
		require.True(t, ok)
		assert.Equal(t, int64(10000), sentLimit, "must never rewrite limit 10000 to 10001")
		assert.Equal(t, int64(9999), nrq.SvmScanPageLimit(), "target page size at ceiling is limit-1 for cross-dialect agreement")
	})

	t.Run("limit 9999 widens safely to 10000 and targets 9999", func(t *testing.T) {
		raw, err := json.Marshal(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      2,
			"method":  "getProgramAccountsV2",
			"params":  []interface{}{"11111111111111111111111111111111", map[string]interface{}{"limit": 9999, "paginationKey": p2}},
		})
		require.NoError(t, err)
		nrq := common.NewNormalizedRequest(raw)
		_, _, err = handler.HandleProjectPreForward(ctx, nil, nrq)
		require.NoError(t, err)

		jrq, err := nrq.JsonRpcRequest(ctx)
		require.NoError(t, err)
		cfg := jrq.Params[1].(map[string]interface{})
		sentLimit, ok := scanConfigLimit(cfg["limit"])
		require.True(t, ok)
		assert.Equal(t, int64(10000), sentLimit)
		assert.Equal(t, int64(9999), nrq.SvmScanPageLimit())
	})

	t.Run("direct upstream post-forward without project pre-forward does not truncate", func(t *testing.T) {
		raw, err := json.Marshal(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      3,
			"method":  "getProgramAccountsV2",
			"params":  []interface{}{"11111111111111111111111111111111", map[string]interface{}{"limit": 2, "paginationKey": p1}},
		})
		require.NoError(t, err)
		nrq := common.NewNormalizedRequest(raw)
		assert.Equal(t, int64(0), nrq.SvmScanPageLimit())

		respBody, err := json.Marshal(map[string]interface{}{
			"accounts":      []map[string]interface{}{{"pubkey": p2}, {"pubkey": p3}},
			"count":         2,
			"paginationKey": p3,
		})
		require.NoError(t, err)
		jrr := common.MustNewJsonRpcResponseFromBytes([]byte(`3`), respBody, nil)
		nresp := common.NewNormalizedResponse().WithRequest(nrq).WithJsonRpcResponse(jrr)
		out, err := handler.HandleUpstreamPostForward(ctx, nil, ups, nrq, nresp, nil, false)
		require.NoError(t, err)

		outJrr, err := out.JsonRpcResponse(ctx)
		require.NoError(t, err)
		var parsed struct {
			Accounts []struct{ Pubkey string } `json:"accounts"`
			Count    int                       `json:"count"`
		}
		require.NoError(t, json.Unmarshal(outJrr.GetResultBytes(), &parsed))
		assert.Len(t, parsed.Accounts, 2, "must not drop an account when SvmScanPageLimit was never set")
		assert.Equal(t, 2, parsed.Count)
	})

	t.Run("empty stripped page clears paginationKey when provider echoes sent or succ(sent)", func(t *testing.T) {
		for _, echoed := range []string{p1, p2} {
			respBody, err := json.Marshal(map[string]interface{}{
				"accounts":      []map[string]interface{}{{"pubkey": p1}},
				"count":         1,
				"paginationKey": echoed,
			})
			require.NoError(t, err)
			out := normalizeScanResult(respBody, p1, 1)
			require.NotNil(t, out)
			var parsed struct {
				Accounts      []struct{ Pubkey string } `json:"accounts"`
				Count         int                       `json:"count"`
				PaginationKey *string                   `json:"paginationKey"`
			}
			require.NoError(t, json.Unmarshal(out, &parsed))
			assert.Empty(t, parsed.Accounts)
			assert.Equal(t, 0, parsed.Count)
			assert.Nil(t, parsed.PaginationKey, "echoed cursor %q must be cleared to null", echoed)
		}
	})

	t.Run("trim branch skips truncation if last kept pubkey fails base58 decode", func(t *testing.T) {
		respBody, err := json.Marshal(map[string]interface{}{
			"accounts":      []map[string]interface{}{{"pubkey": "not-a-valid-base58-key"}, {"pubkey": p3}},
			"count":         2,
			"paginationKey": p3,
		})
		require.NoError(t, err)
		out := normalizeScanResult(respBody, p1, 1)
		require.NotNil(t, out)
		var parsed struct {
			Accounts []struct{ Pubkey string } `json:"accounts"`
			Count    int                       `json:"count"`
		}
		require.NoError(t, json.Unmarshal(out, &parsed))
		assert.Len(t, parsed.Accounts, 2, "must not truncate without a valid pubkey to advance paginationKey")
		assert.Equal(t, 2, parsed.Count)
	})
}
