package integrity

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"testing"

	"github.com/erpc/erpc/common"
	gethcommon "github.com/ethereum/go-ethereum/common"
	gethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func sampleHeader() *gethtypes.Header {
	return &gethtypes.Header{
		ParentHash:  gethcommon.HexToHash("0x1111111111111111111111111111111111111111111111111111111111111111"),
		UncleHash:   gethtypes.EmptyUncleHash,
		Coinbase:    gethcommon.HexToAddress("0xabcdabcdabcdabcdabcdabcdabcdabcdabcdabcd"),
		Root:        gethcommon.HexToHash("0x2222222222222222222222222222222222222222222222222222222222222222"),
		TxHash:      gethcommon.HexToHash("0x4444444444444444444444444444444444444444444444444444444444444444"),
		ReceiptHash: gethcommon.HexToHash("0x5555555555555555555555555555555555555555555555555555555555555555"),
		Bloom:       gethtypes.Bloom{},
		Difficulty:  big.NewInt(1),
		Number:      big.NewInt(15040019),
		GasLimit:    30000000,
		GasUsed:     21000,
		Time:        1700000000,
		Extra:       []byte{},
		MixDigest:   gethcommon.Hash{},
		Nonce:       gethtypes.BlockNonce{},
	}
}

// blockJSON renders an eth_getBlockByNumber result from a header, forcing the
// "hash" field to claimed and optionally injecting/overriding fields.
func blockJSON(t *testing.T, h *gethtypes.Header, claimed string, override map[string]string) []byte {
	t.Helper()
	raw, err := h.MarshalJSON()
	require.NoError(t, err)
	var m map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &m))
	set := func(k, v string) {
		b, _ := json.Marshal(v)
		m[k] = b
	}
	set("hash", claimed)
	for k, v := range override {
		set(k, v)
	}
	out, err := json.Marshal(m)
	require.NoError(t, err)
	return out
}

func TestCheck_BlockHashRecompute(t *testing.T) {
	h := sampleHeader()
	realHash := h.Hash().Hex()
	cs := only("blockHashRecompute", nil)

	t.Run("matching hash passes", func(t *testing.T) {
		err := run(t, MethodGetBlockByNumber, blockJSON(t, h, realHash, nil), cs)
		assert.NoError(t, err)
	})

	t.Run("wrong claimed hash is rejected", func(t *testing.T) {
		err := run(t, MethodGetBlockByNumber, blockJSON(t, h, "0xdeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddead", nil), cs)
		require.Error(t, err)
	})

	t.Run("corrupted header field makes the recompute mismatch", func(t *testing.T) {
		// Claimed hash stays real, but stateRoot is altered → recompute differs.
		raw := blockJSON(t, h, realHash, map[string]string{
			"stateRoot": "0x3333333333333333333333333333333333333333333333333333333333333333",
		})
		require.Error(t, run(t, MethodGetBlockByNumber, raw, cs))
	})

	t.Run("unknown custom field → skipped, never false-flagged", func(t *testing.T) {
		// A chain with a header field the reference encoder doesn't know: even
		// with a deliberately wrong hash, the check must skip rather than reject.
		raw := blockJSON(t, h, "0xdeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddead",
			map[string]string{"l2CustomRoot": "0x6666666666666666666666666666666666666666666666666666666666666666"})
		assert.NoError(t, run(t, MethodGetBlockByNumber, raw, cs))
	})
}

func TestMonadPragueHeaderVerification(t *testing.T) {
	wRoot := gethcommon.HexToHash("0x6666666666666666666666666666666666666666666666666666666666666666")
	bRoot := gethcommon.HexToHash("0x7777777777777777777777777777777777777777777777777777777777777777")
	rHash := gethcommon.HexToHash("0x8888888888888888888888888888888888888888888888888888888888888888")
	balHash := gethcommon.HexToHash("0x9999999999999999999999999999999999999999999999999999999999999999")
	blobUsed := uint64(0)
	excessBlob := uint64(0)
	slotNum := uint64(0x1234)

	pragueHeader := sampleHeader()
	pragueHeader.BaseFee = big.NewInt(50_000_000_000)
	pragueHeader.WithdrawalsHash = &wRoot
	pragueHeader.BlobGasUsed = &blobUsed
	pragueHeader.ExcessBlobGas = &excessBlob
	pragueHeader.ParentBeaconRoot = &bRoot
	pragueHeader.RequestsHash = &rHash
	pragueHash := pragueHeader.Hash().Hex()

	makeBlock := func(claimed string, extra map[string]any) []byte {
		raw, err := pragueHeader.MarshalJSON()
		require.NoError(t, err)
		var m map[string]any
		require.NoError(t, json.Unmarshal(raw, &m))
		delete(m, "blockAccessListHash")
		delete(m, "slotNumber")
		m["hash"] = claimed
		m["size"] = "0x100"
		m["transactions"] = []any{}
		m["uncles"] = []any{}
		m["withdrawals"] = []any{}
		for k, v := range extra {
			m[k] = v
		}
		out, err := json.Marshal(m)
		require.NoError(t, err)
		return out
	}

	// 26-key Prism Prague block (21 header fields + 5 RPC meta fields)
	prism26 := makeBlock(pragueHash, nil)
	var prismKeys map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(prism26, &prismKeys))
	require.Len(t, prismKeys, 26)

	// 28-key live Monad RPC block (26 Prism keys + EIP-7928 blockAccessListHash + EIP-7843 slotNumber),
	// still hashed with the 21-field Prague RLP layout.
	monad28 := makeBlock(pragueHash, map[string]any{
		"blockAccessListHash": balHash.Hex(),
		"slotNumber":          "0x1234",
	})
	var monadKeys map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(monad28, &monadKeys))
	require.Len(t, monadKeys, 28)

	// Confirm go-ethereum itself hashes monad28 as 23-field Amsterdam (different hash).
	ethGot, ethOK := ethereumBlockHash(143, monadKeys)
	require.True(t, ethOK)
	require.NotEqual(t, pragueHash, ethGot, "test must reproduce go-ethereum 23-field Amsterdam mismatch")

	monadIdx := -1
	for i, hf := range headerFormats {
		if hf.Name == "monad" {
			monadIdx = i
			break
		}
	}
	require.NotEqual(t, -1, monadIdx, "monad header format must be registered")

	for _, chainID := range []int64{143, 10143} {
		t.Run(fmt.Sprintf("chain_%d", chainID), func(t *testing.T) {
			lastFormat.Delete(chainID)
			t.Cleanup(func() { lastFormat.Delete(chainID) })

			// 1. Prism 26-key Prague header arrives first and latches ethereum.
			format, encodable := VerifyBlockHash(chainID, prism26)
			assert.Equal(t, "ethereum", format)
			assert.True(t, encodable)

			// 2. Live Monad 28-key RPC header verifies under monad and latches monad.
			format, encodable = VerifyBlockHash(chainID, monad28)
			assert.Equal(t, "monad", format)
			assert.True(t, encodable)
			cached, ok := lastFormat.Load(chainID)
			require.True(t, ok)
			assert.Equal(t, monadIdx, cached)

			// 3. Alternating Prism 26-key and Monad 28-key headers both stay on monad with zero ping-pong.
			format, encodable = VerifyBlockHash(chainID, prism26)
			assert.Equal(t, "monad", format)
			assert.True(t, encodable)
			cached, _ = lastFormat.Load(chainID)
			assert.Equal(t, monadIdx, cached, "Prism 26-key header must verify on first try under monad without ping-pong")

			format, encodable = VerifyBlockHash(chainID, monad28)
			assert.Equal(t, "monad", format)
			assert.True(t, encodable)
			cached, _ = lastFormat.Load(chainID)
			assert.Equal(t, monadIdx, cached)

			// 4. Tampered Monad header still reports encodable=true and fails blockHashRecompute.
			tampered := makeBlock(pragueHash, map[string]any{
				"blockAccessListHash": balHash.Hex(),
				"slotNumber":          "0x1234",
				"stateRoot":           "0x3333333333333333333333333333333333333333333333333333333333333333",
			})
			format, encodable = VerifyBlockHash(chainID, tampered)
			assert.Empty(t, format)
			assert.True(t, encodable)

			cs := only("blockHashRecompute", nil)
			BindChainId(cs, chainID)
			require.NoError(t, run(t, MethodGetBlockByNumber, monad28, cs))
			require.Error(t, run(t, MethodGetBlockByNumber, tampered, cs))

			// 5. Unknown custom field still reports encodable=false and skips.
			unknownCustom := makeBlock("0xdeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddead", map[string]any{
				"blockAccessListHash": balHash.Hex(),
				"slotNumber":          "0x1234",
				"monadFutureCustom":   "0x1",
			})
			format, encodable = VerifyBlockHash(chainID, unknownCustom)
			assert.Empty(t, format)
			assert.False(t, encodable)
			res := runRes(t, MethodGetBlockByNumber, unknownCustom, cs)
			require.NoError(t, res.Err)
			assert.Equal(t, "skip", outcomeOf(res, "blockHashRecompute"))

			// 6. Pre-Prague historical Monad block (without requestsHash/blob/beacon/Amsterdam keys)
			// verifies cleanly under monad with zero ping-pong.
			prePrague := sampleHeader()
			prePrague.BaseFee = big.NewInt(50_000_000_000)
			prePrague.WithdrawalsHash = &wRoot
			prePragueHash := prePrague.Hash().Hex()
			preRaw, err := prePrague.MarshalJSON()
			require.NoError(t, err)
			var preMap map[string]any
			require.NoError(t, json.Unmarshal(preRaw, &preMap))
			delete(preMap, "blobGasUsed")
			delete(preMap, "excessBlobGas")
			delete(preMap, "parentBeaconBlockRoot")
			delete(preMap, "requestsHash")
			delete(preMap, "blockAccessListHash")
			delete(preMap, "slotNumber")
			preMap["hash"] = prePragueHash
			preMap["size"] = "0x100"
			preMap["transactions"] = []any{}
			preMap["uncles"] = []any{}
			preMap["withdrawals"] = []any{}
			preBytes, err := json.Marshal(preMap)
			require.NoError(t, err)
			format, encodable = VerifyBlockHash(chainID, preBytes)
			assert.Equal(t, "monad", format)
			assert.True(t, encodable)
			cached, _ = lastFormat.Load(chainID)
			assert.Equal(t, monadIdx, cached)

			// 7. Future Amsterdam-hashed Monad block (23-field RLP hashing blockAccessListHash
			// and slotNumber) transitions lastFormat cleanly from monad back to ethereum.
			futureAms := gethtypes.CopyHeader(pragueHeader)
			futureAms.BlockAccessListHash = &balHash
			futureAms.SlotNumber = &slotNum
			futureAmsRaw := makeBlock(futureAms.Hash().Hex(), map[string]any{
				"blockAccessListHash": balHash.Hex(),
				"slotNumber":          "0x1234",
			})
			format, encodable = VerifyBlockHash(chainID, futureAmsRaw)
			assert.Equal(t, "ethereum", format)
			assert.True(t, encodable)
			cached, _ = lastFormat.Load(chainID)
			assert.Equal(t, 0, cached, "future 23-field Amsterdam Monad block must transition lastFormat to ethereum")
		})
	}

	t.Run("non-Monad Amsterdam chain (chainID=1) is never weakened", func(t *testing.T) {
		lastFormat.Delete(int64(1))
		t.Cleanup(func() { lastFormat.Delete(int64(1)) })

		// A Prague-hashed block claiming blockAccessListHash+slotNumber must be rejected on Ethereum mainnet.
		format, encodable := VerifyBlockHash(1, monad28)
		assert.Empty(t, format)
		assert.True(t, encodable)

		// A real 23-field Amsterdam-hashed block verifies on Ethereum mainnet, and tampering slotNumber rejects it.
		amsterdam := gethtypes.CopyHeader(pragueHeader)
		amsterdam.BlockAccessListHash = &balHash
		amsterdam.SlotNumber = &slotNum
		amsterdamHash := amsterdam.Hash().Hex()
		amsterdamRaw := makeBlock(amsterdamHash, map[string]any{
			"blockAccessListHash": balHash.Hex(),
			"slotNumber":          "0x1234",
		})
		format, encodable = VerifyBlockHash(1, amsterdamRaw)
		assert.Equal(t, "ethereum", format)
		assert.True(t, encodable)

		tamperedSlot := makeBlock(amsterdamHash, map[string]any{
			"blockAccessListHash": balHash.Hex(),
			"slotNumber":          "0x9999",
		})
		format, encodable = VerifyBlockHash(1, tamperedSlot)
		assert.Empty(t, format)
		assert.True(t, encodable)
	})
}

func TestCheck_TransactionsRootRecompute(t *testing.T) {
	tx1, _ := signTx(t, 0)
	tx2, _ := signTx(t, 1)
	root := gethtypes.DeriveSha(gethtypes.Transactions{tx1, tx2}, trie.NewStackTrie(nil)).Hex()
	j1, _ := tx1.MarshalJSON()
	j2, _ := tx2.MarshalJSON()
	cs := only("transactionsRootRecompute", nil)

	block := func(rootHex, txsJSON string) []byte {
		return []byte(fmt.Sprintf(`{"transactionsRoot":"%s","transactions":[%s]}`, rootHex, txsJSON))
	}

	t.Run("matching root passes", func(t *testing.T) {
		assert.NoError(t, run(t, MethodGetBlockByNumber, block(root, string(j1)+","+string(j2)), cs))
	})

	t.Run("tampered root is rejected", func(t *testing.T) {
		bad := block("0xdeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddead", string(j1)+","+string(j2))
		require.Error(t, run(t, MethodGetBlockByNumber, bad, cs))
	})

	t.Run("a substituted/missing tx changes the root → rejected", func(t *testing.T) {
		// Claim the two-tx root but deliver only one → recompute differs.
		require.Error(t, run(t, MethodGetBlockByNumber, block(root, string(j1)), cs))
	})

	t.Run("hashes-only response is skipped", func(t *testing.T) {
		raw := block(root, fmt.Sprintf(`"%s","%s"`, tx1.Hash().Hex(), tx2.Hash().Hex()))
		assert.NoError(t, run(t, MethodGetBlockByNumber, raw, cs))
	})
}

func runReceipts(t *testing.T, result []byte, cs CheckSet, r Resolver) Result {
	t.Helper()
	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockReceipts","params":["0x10"]}`))
	jrr := common.MustNewJsonRpcResponseFromBytes([]byte("1"), result, nil)
	rs := common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(jrr)
	in := Input{Method: "eth_getBlockReceipts", Upstream: common.NewFakeUpstream("u"), Response: rs, Checks: cs, Reorg: DefaultReorgPolicy()}
	if r != nil {
		in.Resolver = r
	}
	return Validate(context.Background(), in)
}

func TestCheck_ReceiptsRootRecompute(t *testing.T) {
	bh := gethcommon.HexToHash("0xabababababababababababababababababababababababababababababababab")
	mk := func(cumGas uint64, n uint64) *gethtypes.Receipt {
		return &gethtypes.Receipt{
			Type:              gethtypes.DynamicFeeTxType,
			Status:            gethtypes.ReceiptStatusSuccessful,
			CumulativeGasUsed: cumGas,
			Logs:              []*gethtypes.Log{},
			TxHash:            gethcommon.BigToHash(big.NewInt(int64(n))),
			BlockHash:         bh,
			BlockNumber:       big.NewInt(0x10),
		}
	}
	r0, r1 := mk(21000, 1), mk(42000, 2)
	root := gethtypes.DeriveSha(gethtypes.Receipts{r0, r1}, trie.NewStackTrie(nil)).Hex()
	j0, _ := r0.MarshalJSON()
	j1, _ := r1.MarshalJSON()
	resp := []byte("[" + string(j0) + "," + string(j1) + "]")
	cs := only("receiptsRootRecompute", nil)

	t.Run("matching receipts root passes", func(t *testing.T) {
		res := runReceipts(t, resp, cs, mockResolver{header: &Header{ReceiptsRoot: root}})
		assert.NoError(t, res.Err)
	})

	t.Run("tampered/foreign receipts root is rejected", func(t *testing.T) {
		res := runReceipts(t, resp, cs, mockResolver{header: &Header{ReceiptsRoot: "0xdeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddead"}})
		require.Error(t, res.Err)
	})

	t.Run("no resolver → skip", func(t *testing.T) {
		assert.NoError(t, runReceipts(t, resp, cs, nil).Err)
	})

	t.Run("header unavailable → skip", func(t *testing.T) {
		assert.NoError(t, runReceipts(t, resp, cs, mockResolver{}).Err)
	})

	t.Run("unknown receipt field → skip, never false-flagged", func(t *testing.T) {
		var arr []map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(resp, &arr))
		arr[0]["l1Fee"], _ = json.Marshal("0x1")
		custom, _ := json.Marshal(arr)
		res := runReceipts(t, custom, cs, mockResolver{header: &Header{ReceiptsRoot: "0xdeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddeaddead"}})
		assert.NoError(t, res.Err)
	})
}

// A skip must be REPORTED as a skip. Both block-side recompute checks bail out
// on data they cannot model — a header field the reference encoder does not
// know, a hashes-only transaction list — and reporting those as "pass" claims a
// cryptographic verification that never ran. receiptsRootRecompute in this same
// file already returns Skipped on every such path; these two did not.
//
// It is not hypothetical. Every Arbitrum One block carries `l1BlockNumber`, and
// post-Nitro blocks add `sendCount`/`sendRoot` — none of them geth header
// fields — so blockHashRecompute can never verify a single block on that chain,
// on either side of the Nitro fork, while the outcome metric read 100% pass at
// ~1.7k block responses per second.
func TestRecompute_UnverifiableDataReportsSkipNotPass(t *testing.T) {
	h := sampleHeader()
	realHash := h.Hash().Hex()

	t.Run("blockHashRecompute: a real header still passes", func(t *testing.T) {
		res := runRes(t, MethodGetBlockByNumber, blockJSON(t, h, realHash, nil), only("blockHashRecompute", nil))
		require.NoError(t, res.Err)
		assert.Equal(t, "pass", outcomeOf(res, "blockHashRecompute"))
	})

	t.Run("blockHashRecompute: an Arbitrum-shaped header reports skip", func(t *testing.T) {
		raw := blockJSON(t, h, realHash, map[string]string{
			"l1BlockNumber": "0x14f2b60",
			"sendCount":     "0x26da10",
			"sendRoot":      "0x7777777777777777777777777777777777777777777777777777777777777777",
		})
		res := runRes(t, MethodGetBlockByNumber, raw, only("blockHashRecompute", nil))
		require.NoError(t, res.Err)
		assert.Equal(t, "skip", outcomeOf(res, "blockHashRecompute"),
			"nothing was verified — reporting a pass would claim a proof that never ran")
	})

	t.Run("transactionsRootRecompute: full transactions still pass", func(t *testing.T) {
		tx1, _ := signTx(t, 0)
		tx2, _ := signTx(t, 1)
		root := gethtypes.DeriveSha(gethtypes.Transactions{tx1, tx2}, trie.NewStackTrie(nil)).Hex()
		j1, _ := tx1.MarshalJSON()
		j2, _ := tx2.MarshalJSON()
		raw := []byte(fmt.Sprintf(`{"transactionsRoot":"%s","transactions":[%s,%s]}`, root, j1, j2))
		res := runRes(t, MethodGetBlockByNumber, raw, only("transactionsRootRecompute", nil))
		require.NoError(t, res.Err)
		assert.Equal(t, "pass", outcomeOf(res, "transactionsRootRecompute"))
	})

	t.Run("transactionsRootRecompute: a hashes-only list reports skip", func(t *testing.T) {
		tx1, _ := signTx(t, 0)
		raw := []byte(fmt.Sprintf(`{"transactionsRoot":"0x4444444444444444444444444444444444444444444444444444444444444444","transactions":["%s"]}`, tx1.Hash().Hex()))
		res := runRes(t, MethodGetBlockByNumber, raw, only("transactionsRootRecompute", nil))
		require.NoError(t, res.Err)
		assert.Equal(t, "skip", outcomeOf(res, "transactionsRootRecompute"))
	})
}
