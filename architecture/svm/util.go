package svm

import "strings"

// IsNonRetryableWriteMethod returns true for SVM write methods that are
// genuinely non-idempotent and must never be dispatched to more than one
// upstream by automatic machinery (retry, hedge, consensus, shadow, probe
// mirroring). requestAirdrop mints lamports per call, so a second dispatch
// double-mints.
//
// Signed transaction broadcasts (sendTransaction, sendRawTransaction) are
// intentionally excluded — matching architecture/evm.IsNonRetryableWriteMethod
// excluding eth_sendRawTransaction — because signed Solana transactions are
// cryptographically signature-idempotent on-chain and convert AlreadyProcessed
// re-sends into idempotent success via upstreamPostForward_sendTransaction.
// simulateTransaction is read-only and safe to retry/hedge.
//
// The EVM twin is architecture/evm.IsNonRetryableWriteMethod; call sites
// that gate on method names check both (names cannot collide — EVM
// methods are eth_*-prefixed, SVM methods are bare).
// Matching is case-insensitive so a mis-cased method name cannot slip past the
// guard on any call site.
func IsNonRetryableWriteMethod(method string) bool {
	return strings.EqualFold(method, "requestAirdrop")
}

// IsLedgerRangeMethod reports whether method is a Solana ledger-history range
// query (getBlocks, getBlocksWithLimit, getSignaturesForAddress) whose empty
// array ("[]") cannot be assumed authoritative without coverage evidence:
// Agave silently caps finalized getBlocks/getBlocksWithLimit at the node's own
// root, and older Agave nodes answer "[]" for an unknown `before` cursor on
// getSignaturesForAddress. Sweeping across peers lets a caught-up or deeper
// peer answer unless explicitly opted in via retry.emptyResultAccept.
func IsLedgerRangeMethod(method string) bool {
	return strings.EqualFold(method, "getBlocks") ||
		strings.EqualFold(method, "getBlocksWithLimit") ||
		strings.EqualFold(method, "getSignaturesForAddress")
}
