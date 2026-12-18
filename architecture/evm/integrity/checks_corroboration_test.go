package integrity

import (
	"context"
	"testing"

	"github.com/erpc/erpc/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type mockResolver struct {
	finalized bool
	known     bool
	receipts  []Receipt
	have      bool
	fetches   *int    // optional: counts CanonicalReceipts calls (shared via pointer)
	header    *Header // optional: returned by CanonicalHeader
}

func (m mockResolver) IsFinalized(ctx context.Context, bn int64) (bool, bool) {
	return m.finalized, m.known
}
func (m mockResolver) CanonicalReceipts(ctx context.Context, ref string, _ int64) ([]Receipt, bool) {
	if m.fetches != nil {
		*m.fetches++
	}
	return m.receipts, m.have
}
func (m mockResolver) CanonicalHeader(ctx context.Context, ref string) (*Header, bool) {
	return m.header, m.header != nil
}

func validateReceipt(t *testing.T, result []byte, cs CheckSet, r Resolver) Result {
	t.Helper()
	return validateReceiptPolicy(t, result, cs, r, DefaultReorgPolicy())
}

func validateReceiptPolicy(t *testing.T, result []byte, cs CheckSet, r Resolver, policy ReorgPolicy) Result {
	t.Helper()
	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionReceipt","params":["0xaa"]}`))
	jrr := common.MustNewJsonRpcResponseFromBytes([]byte("1"), result, nil)
	rs := common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(jrr)
	return Validate(context.Background(), Input{
		Method:   "eth_getTransactionReceipt",
		Upstream: common.NewFakeUpstream("u"),
		Response: rs,
		Checks:   cs,
		Resolver: r,
		Reorg:    policy,
	})
}

func TestCheck_ReceiptVsBlock(t *testing.T) {
	cs := only("receiptVsBlock", nil)
	// Narrow receipt: tx 0xaa with one log at logIndex 0x5 in block 0xbb.
	narrow := []byte(`{"blockHash":"0xbb","blockNumber":"0x10","transactionHash":"0xaa","logs":[{"logIndex":"0x5"}]}`)
	// Canonical block says that tx's log is at logIndex 0x3 → mismatch.
	mismatch := []Receipt{{BlockHash: "0xbb", TransactionHash: "0xaa", Logs: []Log{{LogIndex: "0x3"}}}}

	t.Run("finalized mismatch → reject", func(t *testing.T) {
		res := validateReceipt(t, narrow, cs, mockResolver{finalized: true, known: true, receipts: mismatch, have: true})
		require.Error(t, res.Err)
		assert.True(t, common.HasErrorCode(res.Err, common.ErrCodeEndpointContentValidation))
	})

	t.Run("unfinalized mismatch → recorded, served", func(t *testing.T) {
		res := validateReceipt(t, narrow, cs, mockResolver{finalized: false, known: true, receipts: mismatch, have: true})
		assert.NoError(t, res.Err)
		require.Len(t, res.Recorded, 1)
		assert.Equal(t, "receiptVsBlock", res.Recorded[0].CheckID)
	})

	t.Run("unknown finality → treated as unfinalized → recorded", func(t *testing.T) {
		res := validateReceipt(t, narrow, cs, mockResolver{known: false, receipts: mismatch, have: true})
		assert.NoError(t, res.Err)
		require.Len(t, res.Recorded, 1)
	})

	t.Run("matching canonical → pass", func(t *testing.T) {
		match := []Receipt{{BlockHash: "0xbb", TransactionHash: "0xaa", Logs: []Log{{LogIndex: "0x5"}}}}
		res := validateReceipt(t, narrow, cs, mockResolver{finalized: true, known: true, receipts: match, have: true})
		assert.NoError(t, res.Err)
		assert.Empty(t, res.Recorded)
	})

	t.Run("log payload corroboration", func(t *testing.T) {
		full := []byte(`{"blockHash":"0xbb","blockNumber":"0x10","transactionHash":"0xaa","logs":[{"logIndex":"0x5","address":"0xAbCd","data":"0xDeAd","topics":["0x01","0x02"]}]}`)
		cases := []struct {
			name      string
			canonical Log
			wantErr   bool
		}{
			{"matching mixed case", Log{LogIndex: "0x5", Address: "0xabcd", Data: "0xdead", Topics: []string{"0x01", "0x02"}}, false},
			{"omitted canonical data", Log{LogIndex: "0x5", Address: "0xabcd", Topics: []string{"0x01", "0x02"}}, false},
			{"address mismatch", Log{LogIndex: "0x5", Address: "0x9999", Data: "0xdead", Topics: []string{"0x01", "0x02"}}, true},
			{"data mismatch", Log{LogIndex: "0x5", Address: "0xabcd", Data: "0xbeef", Topics: []string{"0x01", "0x02"}}, true},
			{"topic count mismatch", Log{LogIndex: "0x5", Address: "0xabcd", Data: "0xdead", Topics: []string{"0x01"}}, true},
			{"reordered topics", Log{LogIndex: "0x5", Address: "0xabcd", Data: "0xdead", Topics: []string{"0x02", "0x01"}}, true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				canon := []Receipt{{BlockHash: "0xbb", TransactionHash: "0xaa", Logs: []Log{tc.canonical}}}
				res := validateReceipt(t, full, cs, mockResolver{finalized: true, known: true, receipts: canon, have: true})
				if tc.wantErr {
					require.Error(t, res.Err)
					assert.True(t, common.HasErrorCode(res.Err, common.ErrCodeEndpointContentValidation))
				} else {
					assert.NoError(t, res.Err)
					assert.Empty(t, res.Recorded)
				}
			})
		}
	})

	t.Run("tx missing from canonical block → reject when finalized", func(t *testing.T) {
		other := []Receipt{{BlockHash: "0xbb", TransactionHash: "0xff", Logs: []Log{{LogIndex: "0x0"}}}}
		res := validateReceipt(t, narrow, cs, mockResolver{finalized: true, known: true, receipts: other, have: true})
		require.Error(t, res.Err)
	})

	t.Run("resolver cannot fetch → no-op", func(t *testing.T) {
		res := validateReceipt(t, narrow, cs, mockResolver{finalized: true, known: true, have: false})
		assert.NoError(t, res.Err)
	})

	t.Run("no resolver → no-op", func(t *testing.T) {
		res := validateReceipt(t, narrow, cs, nil)
		assert.NoError(t, res.Err)
	})

	t.Run("unfinalized:off skips the force-fetch entirely", func(t *testing.T) {
		fetches := 0
		policy := ReorgPolicy{Finalized: BehaviorError, Unfinalized: BehaviorIgnore}
		res := validateReceiptPolicy(t, narrow, cs,
			mockResolver{known: true, finalized: false, receipts: mismatch, have: true, fetches: &fetches}, policy)
		assert.NoError(t, res.Err)
		assert.Empty(t, res.Recorded)
		assert.Equal(t, 0, fetches, "an ignored reorg-sensitive check must issue no canonical fetch")
	})

	// Tip-lag false-positive guard (the real hyperevm incident): the corroboration
	// node lags the serving node, so a by-hash canonical receipts fetch for a
	// brand-new block comes back EMPTY (or partial). An empty/partial canonical is
	// "corroboration unavailable", NOT evidence the tx is absent — must not reject
	// a valid receipt. The receipt here carries its real transactionIndex.
	idxReceipt := []byte(`{"blockHash":"0xbb","blockNumber":"0x10","transactionHash":"0xaa","transactionIndex":"0x2","logs":[{"logIndex":"0x5"}]}`)

	t.Run("empty canonical (tip-lagged node) → no-op, not reject", func(t *testing.T) {
		res := validateReceipt(t, idxReceipt, cs, mockResolver{finalized: true, known: true, receipts: []Receipt{}, have: true})
		assert.NoError(t, res.Err, "an empty canonical fetch must not reject a valid receipt")
		assert.Empty(t, res.Recorded)
	})

	t.Run("partial canonical shorter than the receipt's index → no-op", func(t *testing.T) {
		// Canonical returned only 1 receipt, but the receipt claims index 0x2 → the
		// fetch is incomplete (didn't contain this tx's position yet) → skip.
		partial := []Receipt{{BlockHash: "0xbb", TransactionHash: "0xcc"}}
		res := validateReceipt(t, idxReceipt, cs, mockResolver{finalized: true, known: true, receipts: partial, have: true})
		assert.NoError(t, res.Err)
		assert.Empty(t, res.Recorded)
	})

	t.Run("complete canonical still missing the tx → genuine reject", func(t *testing.T) {
		// Canonical has 3 receipts (indexes 0..2 present) and the tx genuinely isn't
		// among them → the fetch is complete, the absence is real → reject.
		complete := []Receipt{
			{BlockHash: "0xbb", TransactionHash: "0xc0"},
			{BlockHash: "0xbb", TransactionHash: "0xc1"},
			{BlockHash: "0xbb", TransactionHash: "0xc2"},
		}
		res := validateReceipt(t, idxReceipt, cs, mockResolver{finalized: true, known: true, receipts: complete, have: true})
		require.Error(t, res.Err, "a complete canonical genuinely missing the tx must still reject")
		assert.True(t, common.HasErrorCode(res.Err, common.ErrCodeEndpointContentValidation))
	})
}

func validateReceiptHist(t *testing.T, result []byte, cs CheckSet, r Resolver, hist History) Result {
	t.Helper()
	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionReceipt","params":["0xaa"]}`))
	jrr := common.MustNewJsonRpcResponseFromBytes([]byte("1"), result, nil)
	rs := common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(jrr)
	return Validate(context.Background(), Input{
		Method:   "eth_getTransactionReceipt",
		Upstream: common.NewFakeUpstream("u"),
		Response: rs,
		Checks:   cs,
		Resolver: r,
		History:  hist,
		Reorg:    DefaultReorgPolicy(),
	})
}

// The pin-consistency guard: a receipt's block must be the one the ChainView
// committed to serving for its number. This is what stops erpc looking like a
// "mixed-up node" (block from one fork, receipt from another) — anchored to the
// committed pin, NOT a racy fresh fetch.
func TestCheck_ReceiptVsBlock_PinConsistency(t *testing.T) {
	cs := only("receiptVsBlock", nil)
	// Receipt claims block 0xbb at number 0x10; its logs corroborate cleanly.
	narrow := []byte(`{"blockHash":"0xbb","blockNumber":"0x10","transactionHash":"0xaa","logs":[{"logIndex":"0x5"}]}`)
	match := []Receipt{{BlockHash: "0xbb", TransactionHash: "0xaa", Logs: []Log{{LogIndex: "0x5"}}}}
	res := mockResolver{finalized: true, known: true, receipts: match, have: true}

	t.Run("receipt block matches the committed pin → pass", func(t *testing.T) {
		out := validateReceiptHist(t, narrow, cs, res, mockHistory{0x10: "0xbb"})
		assert.NoError(t, out.Err)
		assert.Empty(t, out.Recorded)
	})

	t.Run("receipt block differs from the committed pin → reject", func(t *testing.T) {
		// We committed a different block for number 0x10 — the receipt is from
		// another fork than what we serve, so reject (retry for a consistent one).
		out := validateReceiptHist(t, narrow, cs, res, mockHistory{0x10: "0xcafe"})
		require.Error(t, out.Err)
		assert.True(t, common.HasErrorCode(out.Err, common.ErrCodeEndpointContentValidation))
	})

	t.Run("number not yet pinned → falls through to corroboration", func(t *testing.T) {
		out := validateReceiptHist(t, narrow, cs, res, mockHistory{0x99: "0xother"})
		assert.NoError(t, out.Err)
	})
}
