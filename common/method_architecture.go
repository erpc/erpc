package common

import "strings"

// canonicalSvmMethods holds the standard Solana JSON-RPC HTTP methods
// (https://solana.com/docs/rpc/http) that never exist on EVM networks.
var canonicalSvmMethods = map[string]struct{}{
	"getAccountInfo":                    {},
	"getBalance":                        {},
	"getBlock":                          {},
	"getBlockCommitment":                {},
	"getBlockHeight":                    {},
	"getBlockProduction":                {},
	"getBlockTime":                      {},
	"getBlocks":                         {},
	"getBlocksWithLimit":                {},
	"getClusterNodes":                   {},
	"getConfirmedBlock":                 {},
	"getConfirmedBlocks":                {},
	"getConfirmedBlocksWithLimit":       {},
	"getConfirmedSignaturesForAddress2": {},
	"getConfirmedTransaction":           {},
	"getEpochInfo":                      {},
	"getEpochSchedule":                  {},
	"getFeeForMessage":                  {},
	"getFirstAvailableBlock":            {},
	"getGenesisHash":                    {},
	"getHealth":                         {},
	"getHighestSnapshotSlot":            {},
	"getIdentity":                       {},
	"getInflationGovernor":              {},
	"getInflationRate":                  {},
	"getInflationReward":                {},
	"getLargestAccounts":                {},
	"getLeaderSchedule":                 {},
	"getLatestBlockhash":                {},
	"getMaxRetransmitSlot":              {},
	"getMaxShredInsertSlot":             {},
	"getMinimumBalanceForRentExemption": {},
	"getMultipleAccounts":               {},
	"getProgramAccounts":                {},
	"getRecentBlockhash":                {},
	"getRecentPerformanceSamples":       {},
	"getRecentPrioritizationFees":       {},
	"getSignatureStatuses":              {},
	"getSignaturesForAddress":           {},
	"getSlot":                           {},
	"getSlotLeader":                     {},
	"getSlotLeaders":                    {},
	"getStakeActivation":                {},
	"getStakeMinimumDelegation":         {},
	"getSupply":                         {},
	"getTokenAccountBalance":            {},
	"getTokenAccountsByDelegate":        {},
	"getTokenAccountsByOwner":           {},
	"getTokenLargestAccounts":           {},
	"getTokenSupply":                    {},
	"getTransaction":                    {},
	"getTransactionCount":               {},
	"getVersion":                        {},
	"getVoteAccounts":                   {},
	"isBlockhashValid":                  {},
	"minimumLedgerSlot":                 {},
	"requestAirdrop":                    {},
	"sendTransaction":                   {},
	"simulateTransaction":               {},
}

// IsCanonicalSvmMethod reports whether method is a standard Solana JSON-RPC
// method name that does not belong on an EVM network.
func IsCanonicalSvmMethod(method string) bool {
	_, ok := canonicalSvmMethods[method]
	return ok
}

// IsEvmNamespaceMethod reports whether method uses an unambiguous EVM JSON-RPC
// namespace prefix that does not belong on an SVM network.
func IsEvmNamespaceMethod(method string) bool {
	lm := strings.ToLower(method)
	return strings.HasPrefix(lm, "eth_") ||
		strings.HasPrefix(lm, "net_") ||
		strings.HasPrefix(lm, "web3_") ||
		strings.HasPrefix(lm, "debug_") ||
		strings.HasPrefix(lm, "trace_")
}

// IsMethodNotAvailableMessage reports whether msg explicitly states that
// reqMethod itself is unavailable, unsupported, disabled, or nonexistent
// (e.g. "<method> is not available on the <NETWORK> network").
//
// Matching the requested method at the start of the message distinguishes
// unsupported-method replies (even when the method name itself contains
// "Block", "Header", "Transaction", or "State", such as getLatestBlockhash or
// eth_getHeaderByNumber) from genuine missing-data replies such as
// "requested data is not available on this node" or "fromBlock ... is not available".
func IsMethodNotAvailableMessage(reqMethod, msg string) bool {
	reqMethod = strings.TrimSpace(reqMethod)
	msg = strings.TrimSpace(msg)
	if reqMethod == "" || msg == "" {
		return false
	}
	lm := strings.ToLower(reqMethod)
	ls := strings.ToLower(msg)

	var rest string
	switch {
	case strings.HasPrefix(ls, lm+" "):
		rest = ls[len(lm)+1:]
	case strings.HasPrefix(ls, `"`+lm+`" `):
		rest = ls[len(lm)+3:]
	case strings.HasPrefix(ls, `'`+lm+`' `):
		rest = ls[len(lm)+3:]
	case strings.HasPrefix(ls, "`"+lm+"` "):
		rest = ls[len(lm)+3:]
	default:
		return false
	}
	rest = strings.TrimSpace(rest)
	return strings.HasPrefix(rest, "is not available") ||
		strings.HasPrefix(rest, "is not supported") ||
		strings.HasPrefix(rest, "is disabled") ||
		strings.HasPrefix(rest, "does not exist")
}
