package integrity

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"math/big"
	"strconv"

	gethcommon "github.com/ethereum/go-ethereum/common"
	gethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/trie"
)

// Cryptographic-commitment checks recompute a hash from the response's own
// fields and compare it to the value the response claims. They are
// Deterministic (finality-independent): a header that does not hash to its own
// claimed hash is corrupt no matter how recent the block is.
//
// These recomputations depend on the exact field set and encoding of a chain.
// To stay correct across the EVM ecosystem they run conservatively: only when
// the response is fully understood (every field is one the reference encoder
// knows). A chain that adds custom header fields is skipped, never false-flagged.

// knownBlockFields is the set of JSON keys a standard eth_getBlock* response
// carries: every field the reference header encoder knows (derived from it, so
// it tracks the encoder's version automatically) plus the RPC-added meta fields
// that are not part of the hash. A response with any other key describes a
// header the encoder does not fully understand, so the recompute is skipped
// rather than risk a false mismatch.
var knownBlockFields = deriveKnownBlockFields()

func deriveKnownBlockFields() map[string]struct{} {
	set := map[string]struct{}{
		// RPC-added fields that are not part of the header struct / hash
		"hash": {}, "size": {}, "totalDifficulty": {}, "transactions": {},
		"uncles": {}, "withdrawals": {},
	}
	// Every key the reference encoder emits is a field it knows how to hash.
	raw, err := (&gethtypes.Header{Number: big.NewInt(0), Difficulty: big.NewInt(0)}).MarshalJSON()
	if err == nil {
		var m map[string]json.RawMessage
		if json.Unmarshal(raw, &m) == nil {
			for k := range m {
				set[k] = struct{}{}
			}
		}
	}
	return set
}

// ethereumBlockHash is the standard Ethereum header format (HeaderFormat):
// keccak(RLP(header)) of a block's top-level keys (gethHeaderHash). A
// timestamp counts in any form ParseTimestamp reads, so a node that sends
// it as an integer is still judged.
func ethereumBlockHash(_ int64, fields map[string]json.RawMessage) (hash string, ok bool) {
	if ts := fields["timestamp"]; len(ts) > 0 && !bytes.HasPrefix(ts, []byte(`"0x`)) {
		v, ok := JSONTimestamp(ts)
		if !ok {
			return "", false
		}
		fields = maps.Clone(fields)
		fields["timestamp"] = json.RawMessage(`"0x` + strconv.FormatInt(v, 16) + `"`)
	}
	return gethHeaderHash(fields)
}

// BindChainId gives blockHashRecompute the chain id that chain-bound header
// formats hash with; without it they encode nothing and the check skips.
// Applied after the operator's overrides, which replace a check's params.
func BindChainId(cs CheckSet, chainId int64) {
	cfg, ok := cs["blockHashRecompute"]
	if !ok || chainId == 0 {
		return
	}
	params := maps.Clone(cfg.Params)
	if params == nil {
		params = make(map[string]string, 1)
	}
	params["chainId"] = strconv.FormatInt(chainId, 10)
	cfg.Params = params
	cs["blockHashRecompute"] = cfg
}

func init() {
	// blockHashRecompute — keccak(RLP(header)) must equal the reported hash.
	register(&Check{
		ID: "blockHashRecompute", Family: FamilyCommitment, Class: Deterministic,
		Methods: []string{MethodGetBlockByNumber, MethodGetBlockByHash, MethodGetHeaderByNumber, MethodGetHeaderByHash},
		Run: func(ctx context.Context, d *Decoded, cfg CheckConfig) *Violation {
			h := d.Header()
			if h == nil || h.Hash == "" {
				return Skipped
			}
			chainId, _ := strconv.ParseInt(cfg.param("chainId", "0"), 10, 64)
			format, encodable := VerifyBlockHash(chainId, d.raw)
			switch {
			case format != "":
				return nil
			case !encodable:
				return Skipped
			}
			return failf("block hash %s matches no header format that encodes the block", h.Hash)
		},
	})

	// transactionsRootRecompute — the Merkle-Patricia root of the block's full
	// transactions must equal the header's transactionsRoot. Stronger than the
	// structural transactionsRootConsistency (which only checks empty/non-empty):
	// it catches tampered or substituted transaction bodies. Conservative — if
	// the response carries transaction hashes only, or any transaction the
	// reference decoder can't fully model (proven by its hash recomputing), the
	// whole recompute is skipped rather than risk a false mismatch.
	register(&Check{
		ID: "transactionsRootRecompute", Family: FamilyCommitment, Class: Deterministic,
		Methods: []string{MethodGetBlockByNumber, MethodGetBlockByHash},
		Run: func(ctx context.Context, d *Decoded, cfg CheckConfig) *Violation {
			h := d.Header()
			if h == nil || h.TransactionsRoot == "" {
				return Skipped
			}
			var block struct {
				Transactions []json.RawMessage `json:"transactions"`
			}
			if err := json.Unmarshal(d.raw, &block); err != nil || len(block.Transactions) == 0 {
				return Skipped
			}

			txs := make(gethtypes.Transactions, 0, len(block.Transactions))
			for _, rawTx := range block.Transactions {
				if len(rawTx) == 0 || rawTx[0] == '"' {
					return Skipped // hashes-only response → cannot recompute
				}
				var tx gethtypes.Transaction
				if tx.UnmarshalJSON(rawTx) != nil {
					return Skipped
				}
				var meta struct {
					Hash string `json:"hash"`
				}
				if json.Unmarshal(rawTx, &meta) != nil || meta.Hash == "" || !eqHex(tx.Hash().Hex(), meta.Hash) {
					return Skipped // tx not fully modeled → a correct root can't be computed
				}
				txs = append(txs, &tx)
			}

			if got := gethtypes.DeriveSha(txs, trie.NewStackTrie(nil)).Hex(); !eqHex(got, h.TransactionsRoot) {
				return failf("transactionsRoot %s does not match recomputed %s", h.TransactionsRoot, got)
			}
			return nil
		},
	})

	// receiptsRootRecompute — the Merkle-Patricia root of a block's receipts must
	// equal the header's receiptsRoot. Cross-method: the receipts come from the
	// response, the committed root is force-fetched from the header (by block
	// hash, so it is the same immutable block — hence Deterministic). Conservative
	// via a receipt field-allowlist: a receipt carrying any field the reference
	// decoder doesn't know (e.g. an L2 with custom receipt fields) skips the whole
	// recompute rather than false-flag.
	register(&Check{
		ID: "receiptsRootRecompute", Family: FamilyCommitment, Class: Deterministic,
		Methods: []string{MethodGetBlockReceipts},
		Run: func(ctx context.Context, d *Decoded, cfg CheckConfig) *Violation {
			resolver := resolverFrom(ctx)
			if resolver == nil {
				return Skipped
			}
			var rawReceipts []json.RawMessage
			if err := json.Unmarshal(d.raw, &rawReceipts); err != nil || len(rawReceipts) == 0 {
				return Skipped
			}
			ref := d.BlockRef()
			if ref == "" {
				return Skipped
			}
			header, ok := resolver.CanonicalHeader(ctx, ref)
			if !ok || header == nil || header.ReceiptsRoot == "" {
				return Skipped
			}

			typed := make(gethtypes.Receipts, 0, len(rawReceipts))
			for _, rr := range rawReceipts {
				var fields map[string]json.RawMessage
				if json.Unmarshal(rr, &fields) != nil {
					return Skipped
				}
				for k := range fields {
					if _, ok := knownReceiptFields[k]; !ok {
						return Skipped // custom receipt field → not fully modeled
					}
				}
				var rcpt gethtypes.Receipt
				if rcpt.UnmarshalJSON(rr) != nil {
					return Skipped
				}
				typed = append(typed, &rcpt)
			}

			if got := gethtypes.DeriveSha(typed, trie.NewStackTrie(nil)).Hex(); !eqHex(got, header.ReceiptsRoot) {
				return failf("receiptsRoot %s does not match recomputed %s", header.ReceiptsRoot, got)
			}
			return nil
		},
	})
}

// knownReceiptFields is the set of JSON keys a standard receipt carries:
// everything the reference receipt encoder knows (derived from it) plus the
// RPC-added meta fields. A receipt with any other key is not fully modeled here.
var knownReceiptFields = deriveKnownReceiptFields()

func deriveKnownReceiptFields() map[string]struct{} {
	set := map[string]struct{}{
		// RPC-added fields not present on the consensus receipt struct
		"from": {}, "to": {},
	}
	// A fully-populated receipt so MarshalJSON emits every field (an empty one
	// omits the zero-valued ones like blockHash/transactionHash).
	sample := &gethtypes.Receipt{
		Type:              gethtypes.DynamicFeeTxType,
		Status:            gethtypes.ReceiptStatusSuccessful,
		CumulativeGasUsed: 1,
		TxHash:            gethcommon.Hash{0x1},
		ContractAddress:   gethcommon.Address{0x1},
		GasUsed:           1,
		EffectiveGasPrice: big.NewInt(1),
		BlobGasUsed:       1,
		BlobGasPrice:      big.NewInt(1),
		BlockHash:         gethcommon.Hash{0x1},
		BlockNumber:       big.NewInt(1),
		TransactionIndex:  1,
	}
	if raw, err := sample.MarshalJSON(); err == nil {
		var m map[string]json.RawMessage
		if json.Unmarshal(raw, &m) == nil {
			for k := range m {
				set[k] = struct{}{}
			}
		}
	}
	return set
}
