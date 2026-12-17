package consensus

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func makeParallelBenchSvmBlock(targetBytes int) []byte {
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

func TestExecuteParticipant_PreHashesBeforeChannelSendAndSkipsWhenRoundDone(t *testing.T) {
	t.Parallel()

	logger := zerolog.Nop()
	cfg := &config{maxParticipants: 2, agreementThreshold: 2}
	e := &executor{consensusPolicy: &consensusPolicy{config: cfg, logger: &logger}}
	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"getBlock","params":[100]}`))

	t.Run("active_round_prehashes_in_participant", func(t *testing.T) {
		pace := newRoundPace(1)
		ch := make(chan *execResult, 1)
		jrr, err := common.NewJsonRpcResponseFromBytes([]byte(`1`), []byte(`{"blockhash":"abc","slot":100}`), nil)
		require.NoError(t, err)
		nr := common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(jrr)

		ctx := context.WithValue(context.Background(), common.RequestContextKey, req)
		e.executeParticipant(ctx, &logger, metricsLabels{}, func(_ context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
			return nr, nil
		}, req, 0, ch, pace)

		got := <-ch
		require.NotNil(t, got)
		assert.NotEmpty(t, got.CachedHash, "participant must pre-compute CachedHash before sending")
		assert.Equal(t, ResponseTypeNonEmpty, got.CachedResponseType)
		assert.Same(t, cfg, got.classifiedConfig)
	})

	t.Run("done_round_skips_prehash", func(t *testing.T) {
		pace := newRoundPace(1)
		pace.done.Store(true)
		ch := make(chan *execResult, 1)
		var bodyClosed atomic.Int32
		nr := validResponseWithCloser("0xfeed", &bodyClosed)

		ctx := context.WithValue(context.Background(), common.RequestContextKey, req)
		e.executeParticipant(ctx, &logger, metricsLabels{}, func(_ context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
			return nr, nil
		}, req, 0, ch, pace)

		got := <-ch
		require.NotNil(t, got)
		assert.Empty(t, got.CachedHash, "finished round must skip eager hashing on late straggler")
		assert.Nil(t, got.classifiedConfig)
		assert.Equal(t, int32(0), bodyClosed.Load(), "late straggler body must not be parsed when round already ended")
	})
}

func BenchmarkConsensus_SolanaGetBlock_8MB(b *testing.B) {
	raw := makeParallelBenchSvmBlock(8700000)
	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"getBlock","params":[310000001,{"commitment":"finalized"}]}`))
	lg := zerolog.Nop()

	for _, tc := range []struct {
		name   string
		ignore map[string][]string
	}{
		{name: "no_ignore", ignore: nil},
		{name: "ignore_top", ignore: map[string][]string{"getBlock": {"blockTime", "rewards"}}},
		{name: "ignore_nested_wildcard", ignore: map[string][]string{"getBlock": {"transactions.*.meta.logMessages", "transactions.*.meta.loadedAddresses"}}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			builder := NewConsensusPolicyBuilder().
				WithMaxParticipants(4).
				WithAgreementThreshold(2).
				WithMaxWaitOnResult(common.NewStaticDuration(5 * time.Second)).
				WithLogger(&lg)
			if tc.ignore != nil {
				builder = builder.WithIgnoreFields(tc.ignore)
			}
			pol := builder.Build()

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				ctx := context.WithValue(context.Background(), common.RequestContextKey, req)
				_, err := pol.Run(ctx, req, func(_ context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
					jrr, _ := common.NewJsonRpcResponseFromBytes([]byte("1"), raw, nil)
					return common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(jrr), nil
				})
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
