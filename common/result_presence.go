package common

import (
	"bytes"
	"strings"
)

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

type methodKind uint16

const (
	mkRangeQuery methodKind = 1 << iota
	mkStrictArray
	mkBlockCollection
	mkEmptyBlockProvable
	mkTxLookup
	mkQuantityResult
	mkStrictObject
	mkStrictNonEmptyArray
	mkBlockLookup
	mkPointObject
	mkTxBroadcast
)

// methodKinds stores all method-classification flags under canonical lowercase
// ASCII keys so lookupMethodKind can classify any camelCase/mixed-case method
// with a single stack-buffered ASCII-fold and zero heap allocations.
var methodKinds = map[string]methodKind{
	// Range queries
	"eth_getlogs":             mkRangeQuery | mkStrictArray,
	"trace_filter":            mkRangeQuery | mkStrictArray,
	"arbtrace_filter":         mkRangeQuery | mkStrictArray,
	"getprogramaccounts":      mkRangeQuery,
	"getsignaturesforaddress": mkRangeQuery | mkStrictArray,
	"getblocks":               mkRangeQuery | mkStrictArray,
	"getblockswithlimit":      mkRangeQuery | mkStrictArray,

	// Block collections (and empty-block provable subset)
	"eth_getblockreceipts":             mkBlockCollection | mkEmptyBlockProvable,
	"debug_getrawreceipts":             mkBlockCollection | mkEmptyBlockProvable,
	"debug_traceblock":                 mkBlockCollection,
	"debug_traceblockbynumber":         mkBlockCollection | mkEmptyBlockProvable,
	"debug_traceblockbyhash":           mkBlockCollection | mkEmptyBlockProvable,
	"trace_block":                      mkBlockCollection,
	"arbtrace_block":                   mkBlockCollection | mkEmptyBlockProvable,
	"trace_replayblocktransactions":    mkBlockCollection,
	"arbtrace_replayblocktransactions": mkBlockCollection,

	// Transaction lookups (strict object + point object)
	"eth_gettransactionreceipt": mkTxLookup | mkStrictObject | mkPointObject,
	"eth_gettransactionbyhash":  mkTxLookup | mkStrictObject | mkPointObject,
	"gettransaction":            mkTxLookup | mkStrictObject | mkPointObject,
	"getconfirmedtransaction":   mkTxLookup | mkStrictObject | mkPointObject,

	// Other strict-object point lookups
	"eth_gettransactionbyblockhashandindex":   mkStrictObject | mkPointObject,
	"eth_gettransactionbyblocknumberandindex": mkStrictObject | mkPointObject,
	"eth_getunclebyblockhashandindex":         mkStrictObject | mkPointObject,
	"eth_getunclebyblocknumberandindex":       mkStrictObject | mkPointObject,
	"trace_get":                               mkStrictObject | mkPointObject,
	"trace_replaytransaction":                 mkStrictObject | mkPointObject,
	"arbtrace_replaytransaction":              mkStrictObject | mkPointObject,

	// Strict non-empty trace arrays
	"trace_transaction":    mkStrictNonEmptyArray | mkPointObject,
	"arbtrace_transaction": mkStrictNonEmptyArray,

	// Single-block lookups
	"eth_getblockbynumber":  mkBlockLookup | mkPointObject,
	"eth_getblockbyhash":    mkBlockLookup | mkPointObject,
	"eth_getheaderbynumber": mkBlockLookup | mkPointObject,
	"eth_getheaderbyhash":   mkBlockLookup | mkPointObject,
	"getblock":              mkBlockLookup | mkPointObject,
	"getconfirmedblock":     mkBlockLookup | mkPointObject,

	// Other point-object lookups
	"debug_tracetransaction": mkPointObject,
	"getblocktime":           mkPointObject,

	// EVM QUANTITY scalar hex methods
	"eth_blocknumber":                      mkQuantityResult,
	"eth_chainid":                          mkQuantityResult,
	"eth_gasprice":                         mkQuantityResult,
	"eth_maxpriorityfeepergas":             mkQuantityResult,
	"eth_blobbasefee":                      mkQuantityResult,
	"eth_estimategas":                      mkQuantityResult,
	"eth_getbalance":                       mkQuantityResult,
	"eth_gettransactioncount":              mkQuantityResult,
	"eth_getblocktransactioncountbyhash":   mkQuantityResult,
	"eth_getblocktransactioncountbynumber": mkQuantityResult,
	"eth_getunclecountbyblockhash":         mkQuantityResult,
	"eth_getunclecountbyblocknumber":       mkQuantityResult,
	"eth_protocolversion":                  mkQuantityResult,
	"eth_hashrate":                         mkQuantityResult,
	"net_peercount":                        mkQuantityResult,

	// Signed transaction broadcasts
	"eth_sendrawtransaction": mkTxBroadcast,
	"sendtransaction":        mkTxBroadcast,
	"sendrawtransaction":     mkTxBroadcast,
}

func lookupMethodKind(method string) methodKind {
	n := len(method)
	if n == 0 || n > 64 {
		return 0
	}
	var buf [64]byte
	for i := 0; i < n; i++ {
		c := method[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		buf[i] = c
	}
	return methodKinds[string(buf[:n])]
}

// IsRangeQueryMethod reports whether method is a range/filter query whose
// result is an array of matching records (where "[]" is an empty set).
func IsRangeQueryMethod(method string) bool {
	return lookupMethodKind(method)&mkRangeQuery != 0
}

// IsBlockCollectionMethod reports whether method fetches a per-block list of
// receipts or traces (where "[]" is a ResultEmptySet).
func IsBlockCollectionMethod(method string) bool {
	return lookupMethodKind(method)&mkBlockCollection != 0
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
	return lookupMethodKind(method)&mkEmptyBlockProvable != 0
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
	return lookupMethodKind(method)&mkStrictArray != 0
}

// IsCollectionMethod reports whether method returns a JSON array collection
// where "[]" should be classified as ResultEmptySet rather than ResultPresent.
func IsCollectionMethod(method string) bool {
	return lookupMethodKind(method)&(mkRangeQuery|mkBlockCollection) != 0
}

// IsTxLookupMethod reports whether method looks up a transaction or its receipt
// by hash/signature (candidates for immediate parallel null-sweep when all
// routed upstreams answer null).
func IsTxLookupMethod(method string) bool {
	return lookupMethodKind(method)&mkTxLookup != 0
}

// IsQuantityResultMethod reports whether method's documented top-level hex
// string result is an EVM QUANTITY (numeric value where leading zeros are
// non-significant, e.g. "0x0" == "0x0000" and "0x1" == "0x01"). All other
// methods — including EVM DATA methods (`eth_call`, `eth_getCode`,
// `eth_getStorageAt`, raw transaction/block getters) and opaque/unknown
// methods — preserve exact hex byte width during canonical hashing.
func IsQuantityResultMethod(method string) bool {
	return lookupMethodKind(method)&mkQuantityResult != 0
}

// IsStrictObjectMethod reports whether method's documented non-null JSON-RPC
// result is strictly a non-empty JSON object (`{...}`), so any non-object
// value (including scalar placeholders like `"0x"`, `"0x0"`, `""`, `0`,
// `false`, or `[]`) indicates absence rather than a present entity.
func IsStrictObjectMethod(method string) bool {
	return lookupMethodKind(method)&mkStrictObject != 0
}

// isStrictNonEmptyArrayMethod reports whether method's documented non-null
// JSON-RPC result is strictly a non-empty JSON array (`[...]`) of traces for
// a single transaction (so `[]`, `null`, objects, or scalar placeholders like
// `"0x"` / `"0x0"` all indicate absence rather than a present trace).
func isStrictNonEmptyArrayMethod(method string) bool {
	return lookupMethodKind(method)&mkStrictNonEmptyArray != 0
}

// isBlockLookupMethod reports whether method fetches a single block object
// where scalar zero/empty placeholders (`"0x"`, `"0x0"`, `0`, `false`) indicate
// absence rather than a valid block. Customizable tracer methods such as
// `debug_traceTransaction` are deliberately excluded so valid custom-tracer
// scalar outputs (e.g. `false` or `0`) remain ResultPresent.
func isBlockLookupMethod(method string) bool {
	return lookupMethodKind(method)&mkBlockLookup != 0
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
	return lookupMethodKind(method)&mkPointObject != 0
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
	kind := lookupMethodKind(method)
	if kind&mkTxBroadcast != 0 {
		if IsValidTxBroadcastAck(method, b) {
			return ResultPresent
		}
		return ResultAbsent
	}
	if kind&mkStrictObject != 0 {
		if b[0] != '{' || b[len(b)-1] != '}' || len(trimASCIIWhitespace(b[1:len(b)-1])) == 0 {
			return ResultAbsent
		}
		return ResultPresent
	}
	if kind&mkStrictNonEmptyArray != 0 {
		if b[0] != '[' || b[len(b)-1] != ']' || len(trimASCIIWhitespace(b[1:len(b)-1])) == 0 {
			return ResultAbsent
		}
		return ResultPresent
	}
	if kind&mkStrictArray != 0 {
		if b[0] != '[' || b[len(b)-1] != ']' {
			return ResultAbsent
		}
		if len(trimASCIIWhitespace(b[1:len(b)-1])) == 0 {
			return ResultEmptySet
		}
		return ResultPresent
	}
	isCollection := kind&(mkRangeQuery|mkBlockCollection) != 0
	if (kind&mkBlockLookup != 0 || isCollection) && isScalarEmptyPlaceholder(b) {
		return ResultAbsent
	}
	if len(b) == 4 && b[0] == 'n' && b[1] == 'u' && b[2] == 'l' && b[3] == 'l' {
		return ResultAbsent
	}
	if b[0] == '[' && b[len(b)-1] == ']' && len(trimASCIIWhitespace(b[1:len(b)-1])) == 0 {
		if method == "" || isCollection {
			return ResultEmptySet
		}
		if kind&mkPointObject != 0 {
			return ResultAbsent
		}
		return ResultPresent
	}
	if b[0] == '{' && b[len(b)-1] == '}' && len(trimASCIIWhitespace(b[1:len(b)-1])) == 0 {
		if method == "" || kind&mkPointObject != 0 || isCollection {
			return ResultAbsent
		}
		return ResultPresent
	}
	if len(b) == 2 && b[0] == '"' && b[1] == '"' {
		if method == "" || kind&mkPointObject != 0 || isCollection {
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
	return lookupMethodKind(method)&mkTxBroadcast != 0
}

const base58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

// base58DecodedLenBytes returns the decoded byte length of base58 byte slice s
// and whether the decoded value has at least one non-zero byte. Returns (-1, false)
// if s is empty, exceeds 90 chars, decodes past 65 bytes, or contains a
// non-base58 character.
func base58DecodedLenBytes(s []byte) (int, bool) {
	if len(s) == 0 || len(s) > 90 {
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
	inner := trimmed[1 : len(trimmed)-1]
	// Fast zero-alloc path when the JSON string contains no escapes or embedded
	// quotes; fall back to full JSON unmarshaling only when a backslash is present.
	if bytes.IndexByte(inner, '\\') >= 0 {
		var s string
		if err := SonicCfg.Unmarshal(trimmed, &s); err != nil {
			return false
		}
		inner = []byte(s)
	} else if bytes.IndexByte(inner, '"') >= 0 {
		return false
	}
	switch {
	case strings.EqualFold(method, "eth_sendrawtransaction"):
		if len(inner) != 66 || inner[0] != '0' || (inner[1] != 'x' && inner[1] != 'X') {
			return false
		}
		nonZero := false
		for i := 2; i < len(inner); i++ {
			c := inner[i]
			switch {
			case (c >= '1' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F'):
				nonZero = true
			case c == '0':
			default:
				return false
			}
		}
		return nonZero
	case strings.EqualFold(method, "sendtransaction"), strings.EqualFold(method, "sendrawtransaction"):
		n, nonZero := base58DecodedLenBytes(inner)
		return n == 64 && nonZero
	default:
		return false
	}
}
