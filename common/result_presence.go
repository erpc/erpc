package common

import "strings"

// ResultPresence classifies the semantic presence of a JSON-RPC result value
// (HTTP 200 / non-error response) given the RPC method that produced it.
//
// Replacing the old syntax-only IsBytesEmptyish heuristic (which treated
// valid scalar zeros like "0x0" and "0x" identically to null), ResultPresence
// distinguishes three fundamentally different outcomes:
//
//   - ResultPresent: a complete, authoritative answer — including valid scalar
//     zeros ("0x0", "0x00...0", "0x", 0, false, ""), non-empty objects/arrays,
//     and any unlisted/unknown method (safe by default).
//   - ResultEmptySet: an empty JSON array ("[]") returned by a collection
//     method (range queries or block-scoped receipt/trace collections).
//   - ResultAbsent: JSON null, empty result bytes, or an empty JSON object
//     ("{}") on a point-object lookup — meaning the upstream has no data for
//     the requested entity.
type ResultPresence uint8

const (
	ResultPresent ResultPresence = iota
	ResultEmptySet
	ResultAbsent
)

// ShadowPresenceError is the presence label emitted on shadow comparison
// telemetry when either the primary or shadow request returned an error
// instead of a JSON-RPC result.
const ShadowPresenceError = "error"

// String returns the stable low-cardinality telemetry label for p.
func (p ResultPresence) String() string {
	switch p {
	case ResultPresent:
		return "present"
	case ResultEmptySet:
		return "empty_set"
	case ResultAbsent:
		return "absent"
	default:
		return "unknown"
	}
}

// PresenceRank orders presences by information richness for LastValidResponse
// selection: ResultPresent > ResultEmptySet > ResultAbsent.
func (p ResultPresence) Rank() int {
	switch p {
	case ResultPresent:
		return 3
	case ResultEmptySet:
		return 2
	case ResultAbsent:
		return 1
	default:
		return 0
	}
}

// trimASCIIWhitespace returns a subslice of b with leading and trailing ASCII
// JSON whitespace (' ', '\t', '\r', '\n') removed without allocating.
func trimASCIIWhitespace(b []byte) []byte {
	start := 0
	for start < len(b) && isJSONSpace(b[start]) {
		start++
	}
	end := len(b)
	for end > start && isJSONSpace(b[end-1]) {
		end--
	}
	return b[start:end]
}

func isJSONSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n'
}

// IsNullBytes reports whether b is empty or JSON null (ignoring surrounding whitespace).
func IsNullBytes(b []byte) bool {
	b = trimASCIIWhitespace(b)
	return len(b) == 0 || (len(b) == 4 && b[0] == 'n' && b[1] == 'u' && b[2] == 'l' && b[3] == 'l')
}

// IsEmptyArrayBytes reports whether b is an empty JSON array ("[]", allowing
// whitespace inside or around the brackets).
func IsEmptyArrayBytes(b []byte) bool {
	b = trimASCIIWhitespace(b)
	if len(b) < 2 || b[0] != '[' || b[len(b)-1] != ']' {
		return false
	}
	return len(trimASCIIWhitespace(b[1:len(b)-1])) == 0
}

// IsEmptyObjectBytes reports whether b is an empty JSON object ("{}", allowing
// whitespace inside or around the braces).
func IsEmptyObjectBytes(b []byte) bool {
	b = trimASCIIWhitespace(b)
	if len(b) < 2 || b[0] != '{' || b[len(b)-1] != '}' {
		return false
	}
	return len(trimASCIIWhitespace(b[1:len(b)-1])) == 0
}

// IsRangeQueryMethod reports whether method is a range/filter query whose
// result is an array of matching records (where "[]" is an empty set).
func IsRangeQueryMethod(method string) bool {
	switch strings.ToLower(method) {
	case "eth_getlogs",
		"trace_filter",
		"arbtrace_filter",
		"getprogramaccounts",
		"getsignaturesforaddress",
		"getblocks",
		"getblockswithlimit":
		return true
	default:
		return false
	}
}

// IsBlockCollectionMethod reports whether method fetches a per-block list of
// receipts or traces (where "[]" is a ResultEmptySet).
func IsBlockCollectionMethod(method string) bool {
	switch strings.ToLower(method) {
	case "eth_getblockreceipts",
		"debug_getrawreceipts",
		"debug_traceblock",
		"debug_traceblockbynumber",
		"debug_traceblockbyhash",
		"trace_block",
		"arbtrace_block",
		"trace_replayblocktransactions",
		"arbtrace_replayblocktransactions":
		return true
	default:
		return false
	}
}

// IsEmptyBlockProvableMethod reports whether a pinned zero-transaction,
// zero-gas block header (transactionsRoot == EmptyTrieRoot && gasUsed == 0)
// is sufficient proof that method's result is genuinely "[]".
//
// Notably omitted:
//   - Parity/OpenEthereum/Reth `trace_block`: on proof-of-work blocks it appends
//     miner and ommer reward traces even with zero transactions and zero gasUsed.
//   - Erigon `trace_replayBlockTransactions` / `arbtrace_replayBlockTransactions`:
//     `stateDiff` + `includeWithdrawals` can append synthetic withdrawal entries
//     even on zero-transaction, zero-gas blocks.
func IsEmptyBlockProvableMethod(method string) bool {
	switch strings.ToLower(method) {
	case "eth_getblockreceipts",
		"debug_getrawreceipts",
		"debug_traceblockbynumber",
		"debug_traceblockbyhash",
		"arbtrace_block":
		return true
	default:
		return false
	}
}

// IsStrictArrayMethod reports whether method is an array-only range query
// (`eth_getLogs`, `trace_filter`, `arbtrace_filter`, `getSignaturesForAddress`,
// `getBlocks`, `getBlocksWithLimit`) whose non-null JSON-RPC result must be a
// JSON array (`[...]`), so any non-array value (e.g. `"0x"`, `"0x0"`, `{}`,
// `""`, `123`, `false`) indicates absence rather than a present result.
//
// Solana `getProgramAccounts` is intentionally excluded because
// `withContext: true` wraps its array inside `{"context":...,"value":[...]}`.
func IsStrictArrayMethod(method string) bool {
	if strings.EqualFold(method, "getprogramaccounts") {
		return false
	}
	return IsRangeQueryMethod(method)
}

// IsCollectionMethod reports whether method returns a JSON array collection
// where "[]" should be classified as ResultEmptySet rather than ResultPresent.
func IsCollectionMethod(method string) bool {
	return IsRangeQueryMethod(method) || IsBlockCollectionMethod(method)
}

// IsTxLookupMethod reports whether method looks up a transaction or its receipt
// by hash/signature (candidates for immediate parallel null-sweep when all
// routed upstreams answer null).
func IsTxLookupMethod(method string) bool {
	switch strings.ToLower(method) {
	case "eth_gettransactionreceipt",
		"eth_gettransactionbyhash",
		"gettransaction",
		"getconfirmedtransaction":
		return true
	default:
		return false
	}
}

// IsQuantityResultMethod reports whether method's documented top-level hex
// string result is an EVM QUANTITY (numeric value where leading zeros are
// non-significant, e.g. "0x0" == "0x0000" and "0x1" == "0x01"). All other
// methods — including EVM DATA methods (`eth_call`, `eth_getCode`,
// `eth_getStorageAt`, raw transaction/block getters) and opaque/unknown
// methods — preserve exact hex byte width during canonical hashing.
func IsQuantityResultMethod(method string) bool {
	switch strings.ToLower(method) {
	case "eth_blocknumber",
		"eth_chainid",
		"eth_gasprice",
		"eth_maxpriorityfeepergas",
		"eth_blobbasefee",
		"eth_estimategas",
		"eth_getbalance",
		"eth_gettransactioncount",
		"eth_getblocktransactioncountbyhash",
		"eth_getblocktransactioncountbynumber",
		"eth_getunclecountbyblockhash",
		"eth_getunclecountbyblocknumber",
		"eth_protocolversion",
		"eth_hashrate",
		"net_peercount":
		return true
	default:
		return false
	}
}

// IsStrictObjectMethod reports whether method's documented non-null JSON-RPC
// result is strictly a non-empty JSON object (`{...}`), so any non-object
// value (including scalar placeholders like `"0x"`, `"0x0"`, `""`, `0`,
// `false`, or `[]`) indicates absence rather than a present entity.
func IsStrictObjectMethod(method string) bool {
	switch strings.ToLower(method) {
	case "eth_gettransactionbyhash",
		"eth_gettransactionreceipt",
		"eth_gettransactionbyblockhashandindex",
		"eth_gettransactionbyblocknumberandindex",
		"eth_getunclebyblockhashandindex",
		"eth_getunclebyblocknumberandindex",
		"trace_get",
		"trace_replaytransaction",
		"arbtrace_replaytransaction",
		"gettransaction",
		"getconfirmedtransaction":
		return true
	default:
		return false
	}
}

// isStrictNonEmptyArrayMethod reports whether method's documented non-null
// JSON-RPC result is strictly a non-empty JSON array (`[...]`) of traces for
// a single transaction (so `[]`, `null`, objects, or scalar placeholders like
// `"0x"` / `"0x0"` all indicate absence rather than a present trace).
func isStrictNonEmptyArrayMethod(method string) bool {
	switch strings.ToLower(method) {
	case "trace_transaction",
		"arbtrace_transaction":
		return true
	default:
		return false
	}
}

// isBlockLookupMethod reports whether method fetches a single block object
// where scalar zero/empty placeholders (`"0x"`, `"0x0"`, `0`, `false`) indicate
// absence rather than a valid block. Customizable tracer methods such as
// `debug_traceTransaction` are deliberately excluded so valid custom-tracer
// scalar outputs (e.g. `false` or `0`) remain ResultPresent.
func isBlockLookupMethod(method string) bool {
	switch strings.ToLower(method) {
	case "eth_getblockbynumber",
		"eth_getblockbyhash",
		"getblock",
		"getconfirmedblock":
		return true
	default:
		return false
	}
}

// isScalarEmptyPlaceholder reports whether trimmed JSON bytes b are a scalar
// empty/zero placeholder (`"0x"`, `"0x0"`, `"0x00...0"`, `0`, or `false`).
// Valid for scalar-returning methods, but treated as absence on point-object
// lookups (excluding numeric point methods like getBlockTime).
func isScalarEmptyPlaceholder(b []byte) bool {
	if len(b) == 1 && b[0] == '0' {
		return true
	}
	if len(b) == 5 && b[0] == 'f' && b[1] == 'a' && b[2] == 'l' && b[3] == 's' && b[4] == 'e' {
		return true
	}
	if len(b) >= 4 && b[0] == '"' && b[len(b)-1] == '"' && b[1] == '0' && (b[2] == 'x' || b[2] == 'X') {
		for i := 3; i < len(b)-1; i++ {
			if b[i] != '0' {
				return false
			}
		}
		return true
	}
	return false
}

// IsPointObjectMethod reports whether method fetches a single entity object
// (block, transaction, receipt, trace) where null or "{}" means absence.
func IsPointObjectMethod(method string) bool {
	switch strings.ToLower(method) {
	case "eth_getblockbynumber",
		"eth_getblockbyhash",
		"eth_gettransactionbyhash",
		"eth_gettransactionreceipt",
		"eth_gettransactionbyblockhashandindex",
		"eth_gettransactionbyblocknumberandindex",
		"eth_getunclebyblockhashandindex",
		"eth_getunclebyblocknumberandindex",
		"debug_tracetransaction",
		"trace_transaction",
		"trace_replaytransaction",
		"arbtrace_replaytransaction",
		"trace_get",
		"getblock",
		"getblocktime",
		"gettransaction",
		"getconfirmedtransaction",
		"getconfirmedblock":
		return true
	default:
		return false
	}
}

// ClassifyResultBytes classifies raw JSON-RPC result bytes for method into
// ResultPresent, ResultEmptySet, or ResultAbsent without heap allocation.
//
// Rules:
//  1. Empty bytes or JSON `null` -> ResultAbsent (for every method).
//  2. Empty JSON array `[]` (whitespace-tolerant) -> ResultEmptySet when
//     method is a collection method (or method is empty/unspecified), else
//     ResultPresent.
//  3. Empty JSON object `{}` (whitespace-tolerant) or empty JSON string `""` ->
//     ResultAbsent when method is a point-object lookup, a collection method,
//     or empty/unspecified, else ResultPresent.
//  4. Everything else — including ALL scalar zeros ("0x0", "0x00...0", "0x",
//     0, false), non-empty arrays/objects, and unknown methods — ->
//     ResultPresent.
func ClassifyResultBytes(method string, raw []byte) ResultPresence {
	b := trimASCIIWhitespace(raw)
	if len(b) == 0 {
		return ResultAbsent
	}
	if IsTxBroadcastMethod(method) {
		if IsValidTxBroadcastAck(method, b) {
			return ResultPresent
		}
		return ResultAbsent
	}
	if IsStrictObjectMethod(method) {
		if b[0] != '{' || b[len(b)-1] != '}' || len(trimASCIIWhitespace(b[1:len(b)-1])) == 0 {
			return ResultAbsent
		}
		return ResultPresent
	}
	if isStrictNonEmptyArrayMethod(method) {
		if b[0] != '[' || b[len(b)-1] != ']' || len(trimASCIIWhitespace(b[1:len(b)-1])) == 0 {
			return ResultAbsent
		}
		return ResultPresent
	}
	if IsStrictArrayMethod(method) {
		if b[0] != '[' || b[len(b)-1] != ']' {
			return ResultAbsent
		}
		if len(trimASCIIWhitespace(b[1:len(b)-1])) == 0 {
			return ResultEmptySet
		}
		return ResultPresent
	}
	if (isBlockLookupMethod(method) || IsCollectionMethod(method)) && isScalarEmptyPlaceholder(b) {
		return ResultAbsent
	}
	if len(b) == 4 && b[0] == 'n' && b[1] == 'u' && b[2] == 'l' && b[3] == 'l' {
		return ResultAbsent
	}
	if b[0] == '[' && b[len(b)-1] == ']' && len(trimASCIIWhitespace(b[1:len(b)-1])) == 0 {
		if method == "" || IsCollectionMethod(method) {
			return ResultEmptySet
		}
		if IsPointObjectMethod(method) {
			return ResultAbsent
		}
		return ResultPresent
	}
	if b[0] == '{' && b[len(b)-1] == '}' && len(trimASCIIWhitespace(b[1:len(b)-1])) == 0 {
		if method == "" || IsPointObjectMethod(method) || IsCollectionMethod(method) {
			return ResultAbsent
		}
		return ResultPresent
	}
	if len(b) == 2 && b[0] == '"' && b[1] == '"' {
		if method == "" || IsPointObjectMethod(method) || IsCollectionMethod(method) {
			return ResultAbsent
		}
		return ResultPresent
	}
	return ResultPresent
}

var verifiedEmptyBlockFn func(req *NormalizedRequest) bool

// RegisterVerifiedEmptyBlockFn installs the architecture-level empty-block
// proof hook so architecture-agnostic packages (such as consensus) can query
// whether a block-collection empty array ("[]") is backed by a verified empty
// header without importing architecture/evm.
func RegisterVerifiedEmptyBlockFn(fn func(req *NormalizedRequest) bool) {
	verifiedEmptyBlockFn = fn
}

// HasVerifiedEmptyBlock reports whether req targets a concrete block whose
// pinned header proves it has no transactions and zero gas used.
func HasVerifiedEmptyBlock(req *NormalizedRequest) bool {
	if verifiedEmptyBlockFn == nil {
		return false
	}
	return verifiedEmptyBlockFn(req)
}

// IsTxBroadcastMethod reports whether method broadcasts a signed transaction
// whose protocol-valid acknowledgment is a tx hash (EVM) or 64-byte base58
// signature (SVM).
func IsTxBroadcastMethod(method string) bool {
	switch strings.ToLower(method) {
	case "eth_sendrawtransaction", "sendtransaction", "sendrawtransaction":
		return true
	default:
		return false
	}
}

const base58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

// base58DecodedLen returns the decoded byte length of base58 string s and
// whether the decoded value has at least one non-zero byte. Returns (-1, false)
// if s is empty, exceeds 90 chars, decodes past 65 bytes, or contains a
// non-base58 character.
func base58DecodedLen(s string) (int, bool) {
	if s == "" || len(s) > 90 {
		return -1, false
	}
	var b [66]byte
	size, zeros := 0, 0
	leading := true
	for i := 0; i < len(s); i++ {
		d := strings.IndexByte(base58Alphabet, s[i])
		if d < 0 {
			return -1, false
		}
		if leading && d == 0 {
			zeros++
			continue
		}
		leading = false
		carry := d
		for k := 0; k < size; k++ {
			carry += int(b[k]) * 58
			b[k] = byte(carry)
			carry >>= 8
		}
		for ; carry > 0; carry >>= 8 {
			if size >= len(b) {
				return -1, false
			}
			b[size] = byte(carry)
			size++
		}
	}
	return zeros + size, size > 0
}

// IsValidTxBroadcastAck reports whether raw JSON-RPC result bytes carry a
// protocol-valid broadcast acknowledgment for method:
//   - eth_sendRawTransaction: JSON string "0x" + 64 hex digits (non-zero 32-byte hash).
//   - SVM sendTransaction / sendRawTransaction: JSON string decoding to a non-zero
//     64-byte base58 signature.
//
// Malformed scalar/zero values such as `"0x"`, `"0x0"`, `"0x00...00"`, `""`,
// short or all-zero base58 strings, `0`, or `false` are rejected.
func IsValidTxBroadcastAck(method string, raw []byte) bool {
	trimmed := trimASCIIWhitespace(raw)
	if len(trimmed) < 2 || trimmed[0] != '"' || trimmed[len(trimmed)-1] != '"' {
		return false
	}
	var s string
	if err := SonicCfg.Unmarshal(trimmed, &s); err != nil {
		return false
	}
	switch strings.ToLower(method) {
	case "eth_sendrawtransaction":
		if len(s) != 66 || s[0] != '0' || (s[1] != 'x' && s[1] != 'X') {
			return false
		}
		nonZero := false
		for i := 2; i < len(s); i++ {
			c := s[i]
			switch {
			case (c >= '1' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F'):
				nonZero = true
			case c == '0':
			default:
				return false
			}
		}
		return nonZero
	case "sendtransaction", "sendrawtransaction":
		n, nonZero := base58DecodedLen(s)
		return n == 64 && nonZero
	default:
		return false
	}
}
