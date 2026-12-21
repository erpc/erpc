package consensus

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func makeLargeBlockPayload(targetBytes int, blockTime int64, extraLog string) []byte {
	logMsgs := []string{
		"Program ComputeBudget111111111111111111111111111111 invoke [1]",
		"Program ComputeBudget111111111111111111111111111111 success",
		"Program 11111111111111111111111111111111 invoke [1]",
		"Program 11111111111111111111111111111111 success",
	}
	if extraLog != "" {
		logMsgs = append(logMsgs, extraLog)
	}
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
			"err":                  nil,
			"fee":                  5000,
			"preBalances":          []int64{1000000000, 5000000, 2039280, 1},
			"postBalances":         []int64{999995000, 5000000, 2039280, 1},
			"preTokenBalances":     []any{},
			"postTokenBalances":    []any{},
			"logMessages":          logMsgs,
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
		"blockTime":         blockTime,
		"transactions":      txs,
		"rewards":           []any{},
	}
	raw, _ := json.Marshal(block)
	return raw
}

func cloneBytes(src []byte) []byte {
	dst := make([]byte, len(src))
	copy(dst, src)
	return dst
}

func makeRawJsonRpcNormalizedResponse(req *common.NormalizedRequest, rawResult []byte) *common.NormalizedResponse {
	jr, _ := common.NewJsonRpcResponseFromBytes([]byte("1"), rawResult, nil)
	return common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(jr)
}

type testResultByteWriter struct {
	data []byte
}

func (w *testResultByteWriter) WriteTo(dst io.Writer, _ bool) (int64, error) {
	n, err := dst.Write(w.data)
	return int64(n), err
}

func (w *testResultByteWriter) IsEmptyArray() bool { return false }
func (w *testResultByteWriter) Size(_ ...context.Context) (int, error) {
	return len(w.data), nil
}

func makeWriterJsonRpcNormalizedResponse(req *common.NormalizedRequest, rawResult []byte) *common.NormalizedResponse {
	jr, _ := common.NewJsonRpcResponseFromBytes([]byte("1"), nil, nil)
	jr.SetResultWriter(&testResultByteWriter{data: rawResult})
	return common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(jr)
}

func TestConsensusAnalysis_IdenticalRawBytesHashReuse(t *testing.T) {
	t.Parallel()

	lg := zerolog.Nop()
	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"getBlock","params":[310000001]}`))
	ctx := context.WithValue(context.Background(), common.RequestContextKey, req)

	rawA := makeLargeBlockPayload(16*1024, 1764000000, "")
	rawADup := cloneBytes(rawA)
	rawBDiffBlockTime := makeLargeBlockPayload(16*1024, 1764000099, "")

	t.Run("identical large payloads share validated hash and reach consensus", func(t *testing.T) {
		cfg := &config{
			maxParticipants:    3,
			agreementThreshold: 2,
		}
		responses := []*execResult{
			{Result: makeRawJsonRpcNormalizedResponse(req, rawA), Index: 0},
			{Result: makeRawJsonRpcNormalizedResponse(req, rawADup), Index: 1},
			{Result: makeRawJsonRpcNormalizedResponse(req, rawBDiffBlockTime), Index: 2},
		}
		analysis := newConsensusAnalysis(&lg, ctx, cfg, responses)
		require.Equal(t, 3, analysis.totalParticipants)
		require.Equal(t, 3, analysis.validParticipants)
		assert.Equal(t, responses[0].CachedHash, responses[1].CachedHash)
		assert.NotEqual(t, responses[0].CachedHash, responses[2].CachedHash)
		assert.Equal(t, ResponseTypeNonEmpty, responses[0].CachedResponseType)
		assert.Equal(t, ResponseTypeNonEmpty, responses[1].CachedResponseType)
		assert.Equal(t, len(rawA), responses[0].CachedResponseSize)
		assert.Equal(t, len(rawADup), responses[1].CachedResponseSize)
	})

	t.Run("distinct large payloads still match when differing fields are ignored", func(t *testing.T) {
		cfg := &config{
			maxParticipants:    3,
			agreementThreshold: 2,
			ignoreFields:       map[string][]string{"getBlock": {"blockTime"}},
		}
		responses := []*execResult{
			{Result: makeRawJsonRpcNormalizedResponse(req, rawA), Index: 0},
			{Result: makeRawJsonRpcNormalizedResponse(req, rawBDiffBlockTime), Index: 1},
		}
		analysis := newConsensusAnalysis(&lg, ctx, cfg, responses)
		require.Equal(t, 2, analysis.validParticipants)
		assert.Equal(t, responses[0].CachedHash, responses[1].CachedHash)
	})

	t.Run("identical large payloads with ignoreFields reuse ignored-field hash", func(t *testing.T) {
		cfg := &config{
			maxParticipants:    3,
			agreementThreshold: 2,
			ignoreFields:       map[string][]string{"getBlock": {"blockTime", "rewards"}},
		}
		responses := []*execResult{
			{Result: makeRawJsonRpcNormalizedResponse(req, rawA), Index: 0},
			{Result: makeRawJsonRpcNormalizedResponse(req, cloneBytes(rawA)), Index: 1},
			{Result: makeRawJsonRpcNormalizedResponse(req, rawBDiffBlockTime), Index: 2},
		}
		analysis := newConsensusAnalysis(&lg, ctx, cfg, responses)
		require.Equal(t, 3, analysis.validParticipants)
		assert.Equal(t, responses[0].CachedHash, responses[1].CachedHash)
		assert.Equal(t, responses[0].CachedHash, responses[2].CachedHash)
	})

	t.Run("resultWriter-backed response mixed with raw-byte responses reaches consensus", func(t *testing.T) {
		cfg := &config{
			maxParticipants:    3,
			agreementThreshold: 2,
		}
		responses := []*execResult{
			{Result: makeWriterJsonRpcNormalizedResponse(req, cloneBytes(rawA)), Index: 0},
			{Result: makeRawJsonRpcNormalizedResponse(req, cloneBytes(rawA)), Index: 1},
			{Result: makeRawJsonRpcNormalizedResponse(req, cloneBytes(rawA)), Index: 2},
		}
		analysis := newConsensusAnalysis(&lg, ctx, cfg, responses)
		require.Equal(t, 3, analysis.validParticipants)
		assert.Equal(t, responses[0].CachedHash, responses[1].CachedHash)
		assert.Equal(t, responses[1].CachedHash, responses[2].CachedHash)
		assert.Equal(t, len(rawA), responses[0].CachedResponseSize)
	})

	t.Run("invalid large JSON is never cached as reusable", func(t *testing.T) {
		cfg := &config{
			maxParticipants:    2,
			agreementThreshold: 2,
		}
		badRaw := []byte(`{"broken":` + strings.Repeat("x", 8192))
		responses := []*execResult{
			{Result: makeRawJsonRpcNormalizedResponse(req, badRaw), Index: 0},
			{Result: makeRawJsonRpcNormalizedResponse(req, cloneBytes(badRaw)), Index: 1},
		}
		analysis := newConsensusAnalysis(&lg, ctx, cfg, responses)
		assert.Equal(t, 0, analysis.validParticipants)
		assert.Equal(t, ResponseTypeInfrastructureError, responses[0].CachedResponseType)
		assert.Equal(t, ResponseTypeInfrastructureError, responses[1].CachedResponseType)
	})

	t.Run("different methods with identical bytes do not cross-reuse hashes", func(t *testing.T) {
		// Root hex string >= 4 KiB: quantity method normalizes leading zeros,
		// DATA method preserves width. They must not reuse each other's hash.
		qtyReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber","params":[]}`))
		dataReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[]}`))
		paddedHex := []byte(`"0x` + strings.Repeat("0", 4200) + `1"`)
		cfg := &config{
			maxParticipants:    2,
			agreementThreshold: 2,
		}
		responses := []*execResult{
			{Result: makeRawJsonRpcNormalizedResponse(qtyReq, paddedHex), Index: 0},
			{Result: makeRawJsonRpcNormalizedResponse(dataReq, cloneBytes(paddedHex)), Index: 1},
		}
		_ = newConsensusAnalysis(&lg, context.Background(), cfg, responses)
		assert.NotEqual(t, responses[0].CachedHash, responses[1].CachedHash)
	})
}

func BenchmarkConsensusRun_SolanaGetBlock_8MB(b *testing.B) {
	logger := zerolog.Nop()
	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"getBlock","params":[310000001]}`))
	ctx := context.WithValue(context.Background(), common.RequestContextKey, req)

	baseRaw := makeLargeBlockPayload(8700000, 1764000000, "")
	identicalCopies := make([][]byte, 4)
	for i := range identicalCopies {
		identicalCopies[i] = cloneBytes(baseRaw)
	}

	distinctTopCopies := make([][]byte, 4)
	for i := range distinctTopCopies {
		distinctTopCopies[i] = makeLargeBlockPayload(8700000, 1764000000+int64(i), "")
	}

	distinctNestedCopies := make([][]byte, 4)
	for i := range distinctNestedCopies {
		distinctNestedCopies[i] = makeLargeBlockPayload(8700000, 1764000000, fmt.Sprintf("Program Log: node-%d", i))
	}

	runBench := func(b *testing.B, payloads [][]byte, ignore map[string][]string, delays []time.Duration) {
		builder := NewConsensusPolicyBuilder().
			WithMaxParticipants(4).
			WithAgreementThreshold(3).
			WithDisputeBehavior(common.ConsensusDisputeBehaviorReturnError).
			WithLogger(&logger)
		if len(ignore) > 0 {
			builder = builder.WithIgnoreFields(ignore)
		}
		pol := builder.Build()

		ups := make([]common.Upstream, 4)
		for i := range ups {
			ups[i] = common.NewFakeUpstream(fmt.Sprintf("ups-%d", i))
		}

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			var idx atomic.Int32
			resp, err := pol.Run(ctx, req, func(pctx context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
				slot := int(idx.Add(1) - 1)
				if slot < len(delays) && delays[slot] > 0 {
					select {
					case <-time.After(delays[slot]):
					case <-pctx.Done():
						return nil, pctx.Err()
					}
				}
				return makeRawJsonRpcNormalizedResponse(req, payloads[slot%len(payloads)]).SetUpstream(ups[slot%len(ups)]), nil
			})
			if err != nil || resp == nil {
				b.Fatalf("consensus failed: resp=%v err=%v", resp, err)
			}
		}
	}

	b.Run("identical_raw_no_ignore", func(b *testing.B) {
		runBench(b, identicalCopies, nil, nil)
	})

	b.Run("identical_raw_ignore_top", func(b *testing.B) {
		runBench(b, identicalCopies, map[string][]string{"getBlock": {"blockTime", "rewards"}}, nil)
	})

	b.Run("distinct_raw_ignore_top", func(b *testing.B) {
		runBench(b, distinctTopCopies, map[string][]string{"getBlock": {"blockTime", "rewards"}}, nil)
	})

	b.Run("distinct_raw_ignore_nested_wildcard", func(b *testing.B) {
		runBench(b, distinctNestedCopies, map[string][]string{"getBlock": {"transactions.*.meta.logMessages"}}, nil)
	})

	staggered := []time.Duration{
		61 * time.Millisecond,
		69 * time.Millisecond,
		101 * time.Millisecond,
		109 * time.Millisecond,
	}
	b.Run("staggered_identical_ignore_top", func(b *testing.B) {
		runBench(b, identicalCopies, map[string][]string{"getBlock": {"blockTime", "rewards"}}, staggered)
	})

	b.Run("staggered_distinct_ignore_top", func(b *testing.B) {
		runBench(b, distinctTopCopies, map[string][]string{"getBlock": {"blockTime", "rewards"}}, staggered)
	})
}
