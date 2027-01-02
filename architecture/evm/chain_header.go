package evm

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	bdsevm "github.com/blockchain-data-standards/manifesto/evm"
	"github.com/bytedance/sonic"
	"github.com/erpc/erpc/architecture/evm/integrity"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/indexer"
	"github.com/erpc/erpc/util"
)

// chainHeader is one held header: its fixed fields, its bytes as first held,
// and the integrity view of it.
type chainHeader struct {
	number     uint64
	hash       [32]byte
	parentHash [32]byte
	timestamp  uint64 // 0 when the header carries none
	hashHex    string // lowercase, 0x-prefixed
	raw        json.RawMessage
	parsed     *integrity.Header
	bloom      []byte // logsBloom; nil when the header carries none
	// emptyTxs: transactionsRoot is the empty-trie root, so the block has
	// no transactions and no receipts.
	emptyTxs bool

	// verified: a registered header format reproduces the hash, from this
	// copy or another held copy of it; verifiedCopy points to the exact
	// copy whose hash recomputed so verified field checks (e.g. saysEmpty)
	// never trust an earlier unverified copy's fields; encodable: the chain's
	// format encodes this copy (integrity.VerifyBlockHash). Set once by verify.
	verifyOnce   sync.Once
	verified     atomic.Bool
	verifiedCopy atomic.Pointer[chainHeader]
	encodable    bool

	// intakePassed: this header passed intake's header checks, so a source
	// that sends the same hash is not validated again.
	intakePassed atomic.Bool

	// confirmedAt and logsAt are when the header, as a pin, first stood at
	// or below the confirmed head and the logs head (Block.Ready), in unix
	// nanoseconds; 0 until then, and again once a revert removes the pin.
	// The tracker writes them before it publishes the state that holds
	// them there; a Read that returns the block first sets logsAt (ready).
	confirmedAt, logsAt atomic.Int64

	// encodings holds each transport's encoding of the header (a
	// *HeaderEncoding key), so it is dropped with the header.
	encodings sync.Map
}

var errMalformedHeader = errors.New("malformed block header")

// parseChainHeader is intake check 0: number, hash and parentHash must parse
// into fixed types; timestamp, logsBloom, transactionsRoot and gasUsed that
// do not parse count as absent.
func parseChainHeader(raw json.RawMessage) (*chainHeader, error) {
	h, ts, err := decodeChainHeader(raw)
	if err != nil {
		return nil, err
	}
	return checkChainHeader(raw, h, ts)
}

// headerJSON decodes the optional header fields raw, so one in an encoding
// integrity.Header does not take (a JSON integer timestamp, a numeric
// transactionsRoot) cannot fail the whole header.
type headerJSON struct {
	integrity.Header
	Timestamp        json.RawMessage `json:"timestamp"`
	LogsBloom        json.RawMessage `json:"logsBloom"`
	TransactionsRoot json.RawMessage `json:"transactionsRoot"`
	GasUsed          json.RawMessage `json:"gasUsed"`
}

// decodeChainHeader decodes raw once for intake check 0. The optional
// fields that parse are set on h in the form integrity reads (timestamp as
// hex); the others stay empty, as when absent. ts is the timestamp, 0 when
// absent.
func decodeChainHeader(raw json.RawMessage) (h *integrity.Header, ts uint64, err error) {
	var j headerJSON
	if err := common.SonicCfg.Unmarshal(raw, &j); err != nil {
		return nil, 0, fmt.Errorf("%w: %v", errMalformedHeader, err)
	}
	h = &j.Header
	if t, ok := integrity.JSONTimestamp(j.Timestamp); ok {
		ts = uint64(t)
		h.Timestamp = "0x" + strconv.FormatInt(t, 16)
	}
	if s, ok := jsonString(j.LogsBloom); ok && isHexBytes(s, 256) {
		h.LogsBloom = s
	}
	if s, ok := jsonString(j.TransactionsRoot); ok && isHexBytes(s, 32) {
		h.TransactionsRoot = s
	}
	if s, ok := jsonString(j.GasUsed); ok {
		if gas, err := common.HexToInt64(s); err == nil && gas >= 0 {
			h.GasUsed = s
		}
	}
	return h, ts, nil
}

// jsonString is raw's value when it is a JSON string without escapes; no
// hex field needs one.
func jsonString(raw json.RawMessage) (string, bool) {
	n := len(raw)
	if n < 2 || raw[0] != '"' || raw[n-1] != '"' || bytes.IndexByte(raw[1:n-1], '\\') >= 0 {
		return "", false
	}
	return string(raw[1 : n-1]), true
}

// checkChainHeader is intake check 0 over raw already decoded into h with
// timestamp ts (decodeChainHeader).
func checkChainHeader(raw json.RawMessage, h *integrity.Header, ts uint64) (*chainHeader, error) {
	n, err := common.HexToInt64(h.Number)
	if err != nil || n < 0 {
		return nil, fmt.Errorf("%w: number %q", errMalformedHeader, h.Number)
	}
	ch := &chainHeader{number: uint64(n), timestamp: ts, raw: raw, parsed: h}
	if !decodeHex32(h.Hash, &ch.hash) {
		return nil, fmt.Errorf("%w: hash %q", errMalformedHeader, h.Hash)
	}
	if !decodeHex32(h.ParentHash, &ch.parentHash) {
		return nil, fmt.Errorf("%w: parentHash %q", errMalformedHeader, h.ParentHash)
	}
	if h.LogsBloom != "" {
		ch.bloom, _ = hex.DecodeString(h.LogsBloom[2:])
	}
	ch.emptyTxs = strings.EqualFold(h.TransactionsRoot, integrity.EmptyTrieRoot)
	ch.hashHex = hexHash(ch.hash)
	return ch, nil
}

// saysEmpty reports whether this copy's fields say the block has no
// transactions: the empty-trie transactionsRoot and gasUsed 0.
func (h *chainHeader) saysEmpty() bool {
	if !h.emptyTxs {
		return false
	}
	gas, err := common.HexToInt64(h.parsed.GasUsed)
	return err == nil && gas == 0
}

// ParseHeader is intake check 0 for a source header; it returns the header's
// number and hash.
func ParseHeader(raw json.RawMessage) (indexer.Cursor, error) {
	h, err := parseChainHeader(raw)
	if err != nil {
		return indexer.Cursor{}, err
	}
	return h.cursor(), nil
}

// SourceHeader is a source header past intake check 0, parsed once for the
// later checks and every tracker it votes in.
type SourceHeader struct{ h *chainHeader }

// ParseSourceHeader is intake check 0 for a source header.
func ParseSourceHeader(raw json.RawMessage) (SourceHeader, error) {
	h, err := parseChainHeader(raw)
	if err != nil {
		return SourceHeader{}, err
	}
	return SourceHeader{h}, nil
}

func (s SourceHeader) Cursor() indexer.Cursor { return s.h.cursor() }

// Parent is the header's parentHash.
func (s SourceHeader) Parent() [32]byte { return s.h.parentHash }

// Timestamp is the header's timestamp in seconds, 0 when it carries none.
func (s SourceHeader) Timestamp() int64 { return int64(s.h.timestamp) }

// Raw is the header as its source sent it.
func (s SourceHeader) Raw() json.RawMessage { return s.h.raw }

func (h *chainHeader) cursor() indexer.Cursor {
	return indexer.Cursor{Number: h.number, Hash: h.hash}
}

func (h *chainHeader) block() indexer.Block {
	return indexer.Block{Number: h.number, Hash: h.hash, ParentHash: h.parentHash, Header: h.raw}
}

// ready is when h became deliverable to a Read: when it reached the logs
// head for a Read with receipts, else the confirmed head. A Read can
// return a block before the tracker stamps it: its receipts held before
// the logs head moves, or a pin a revert unstamped after the Read loaded
// its state; then it is deliverable now, and a logs Read stamps that so
// every logs tap measures from it.
func (h *chainHeader) ready(logs bool) time.Time {
	if !logs {
		if at := h.confirmedAt.Load(); at != 0 {
			return time.Unix(0, at)
		}
		return time.Now()
	}
	at := h.logsAt.Load()
	if at == 0 {
		at = time.Now().UnixNano()
		if !h.logsAt.CompareAndSwap(0, at) {
			if l := h.logsAt.Load(); l != 0 {
				at = l
			}
		}
	}
	return time.Unix(0, at)
}

// logsReady is ready(true) for a logs Read that needs none of h's
// receipts: the logs-head stamp, or now while there is none, never set by
// that Read, since a tap that needs the receipts may still wait on them.
func (h *chainHeader) logsReady() time.Time {
	if at := h.logsAt.Load(); at != 0 {
		return time.Unix(0, at)
	}
	return time.Now()
}

// defaultHeaderHashCacheGenCap is the default per-generation cap for the
// two-generation bounded immutable header-summary cache. Two generations hold
// up to 4096 header summaries before rotating the older half.
const defaultHeaderHashCacheGenCap = 2048

// headerHashCache is a bounded two-generation cache of immutable *chainHeader
// summaries keyed by lowercase 0x-prefixed 66-char block hash. A 32-byte block
// hash cryptographically commits to number, timestamp, logsBloom, and roots.
// Safe for concurrent use; zero value ready.
type headerHashCache struct {
	mu     sync.RWMutex
	genCap int
	cur    map[string]*chainHeader
	prev   map[string]*chainHeader
}

func (c *headerHashCache) capPerGen() int {
	if c.genCap > 0 {
		return c.genCap
	}
	return defaultHeaderHashCacheGenCap
}

func (c *headerHashCache) lookup(key string) *chainHeader {
	if c == nil || key == "" {
		return nil
	}
	c.mu.RLock()
	h := c.cur[key]
	if h == nil {
		h = c.prev[key]
	}
	c.mu.RUnlock()
	return h
}

// touchVerified reports whether key is already cached as a verified header,
// promoting a prev-generation hit into cur with zero re-verification or summary
// allocation.
func (c *headerHashCache) touchVerified(key string) bool {
	if c == nil || key == "" {
		return false
	}
	c.mu.RLock()
	if h := c.cur[key]; h != nil && h.verified.Load() {
		c.mu.RUnlock()
		return true
	}
	hPrev := c.prev[key]
	c.mu.RUnlock()
	if hPrev == nil || !hPrev.verified.Load() {
		return false
	}
	c.store(hPrev)
	return true
}

func (c *headerHashCache) store(h *chainHeader) {
	if c == nil || h == nil || h.hashHex == "" {
		return
	}
	key := h.hashHex
	verified := h.verified.Load()
	c.mu.RLock()
	if existing := c.cur[key]; existing != nil && (existing.verified.Load() || !verified) {
		c.mu.RUnlock()
		return
	}
	c.mu.RUnlock()

	c.mu.Lock()
	if existing := c.cur[key]; existing != nil && (existing.verified.Load() || !verified) {
		c.mu.Unlock()
		return
	}
	capPerGen := c.capPerGen()
	if c.cur == nil {
		c.cur = make(map[string]*chainHeader, min(capPerGen, 256))
	} else if len(c.cur) >= capPerGen {
		c.prev = c.cur
		c.cur = make(map[string]*chainHeader, min(capPerGen, 256))
	}
	c.cur[key] = h
	c.mu.Unlock()
}

// cacheSummary returns a lightweight, immutable header summary safe for
// long-lived retention in headerHashCache: body bytes (raw, RawTransactions)
// and pin timestamps (confirmedAt, logsAt) are never retained or stamped.
// Callers must run h.verify(chainID) before cacheSummary so verification status
// is finalized.
func (h *chainHeader) cacheSummary() *chainHeader {
	src := h
	if vh := h.verifiedCopy.Load(); vh != nil {
		src = vh
	}
	var parsed *integrity.Header
	if src.parsed != nil {
		cp := *src.parsed
		cp.RawTransactions = nil
		parsed = &cp
	}
	var bloom []byte
	if len(src.bloom) > 0 {
		bloom = bytes.Clone(src.bloom)
	}
	s := &chainHeader{
		number:     src.number,
		hash:       src.hash,
		parentHash: src.parentHash,
		timestamp:  src.timestamp,
		hashHex:    src.hashHex,
		parsed:     parsed,
		bloom:      bloom,
		emptyTxs:   src.emptyTxs,
		encodable:  src.encodable,
	}
	// Mark verifyOnce completed so hashRecomputes() never attempts to re-verify
	// against stripped raw bytes.
	s.verifyOnce.Do(func() {})
	if src.verified.Load() {
		s.verifiedCopy.Store(s)
		s.verified.Store(true)
	}
	return s
}

// verify decides once whether a registered header format reproduces the
// header's hash (integrity.VerifyBlockHash) for chain chainID.
func (h *chainHeader) verify(chainID int64) {
	h.verifyOnce.Do(func() {
		format, encodable := integrity.VerifyBlockHash(chainID, h.raw)
		h.encodable = encodable
		if format != "" {
			h.verifiedCopy.Store(h)
			h.verified.Store(true)
		}
	})
}

// hashRecomputes reports whether a registered header format reproduces
// the header's hash, so its fields (logsBloom, roots) are the block's.
// The tracker verifies a header with its chain id when it holds it.
func (h *chainHeader) hashRecomputes() bool {
	h.verify(0)
	return h.verified.Load()
}

// headerProof is what h's hash proves (spec §6.5): verified when a
// registered format reproduces it; mismatch when, after a header of the
// network verified, the network's format encodes h to another hash;
// unverified otherwise: no header verified yet, or the network's format
// cannot encode h (a source that drops or adds keys). reason says why it
// is not verified: unencodable or hash_differs.
func (t *ChainTracker) headerProof(h *chainHeader) (proof, reason string) {
	if h.verify(t.chainID()); h.verified.Load() {
		t.headersVerified().Store(true)
		return "verified", ""
	}
	if !h.encodable {
		return "unverified", "unencodable"
	}
	if t.headersVerified().Load() {
		return "mismatch", "hash_differs"
	}
	return "unverified", "hash_differs"
}

// servesAlone reports whether one holder serves h (spec §6.5): any proof
// but a mismatch; a mismatch needs q holders.
func (t *ChainTracker) servesAlone(h *chainHeader) bool {
	p, _ := t.headerProof(h)
	return p != "mismatch"
}

// headersVerified is whether a header of the tracker's network verified,
// shared by its trackers.
func (t *ChainTracker) headersVerified() *atomic.Bool {
	if t.network != nil {
		if nt := registeredTrackers(t.network); nt != nil {
			return &nt.headerVerified
		}
	}
	return &t.headerVerified
}

// chainID is the network's configured chain id, 0 when it has none.
func (t *ChainTracker) chainID() int64 {
	if t.network == nil {
		return 0
	}
	if cfg := t.network.Config(); cfg != nil && cfg.Evm != nil {
		return cfg.Evm.ChainId
	}
	return 0
}

func trimHexPrefix(s string) (string, bool) {
	if len(s) < 2 || s[0] != '0' || (s[1] != 'x' && s[1] != 'X') {
		return "", false
	}
	return s[2:], true
}

func decodeHex32(s string, dst *[32]byte) bool {
	digits, ok := trimHexPrefix(s)
	if !ok || len(digits) != 64 {
		return false
	}
	_, err := hex.Decode(dst[:], []byte(digits))
	return err == nil
}

func isHexBytes(s string, n int) bool {
	digits, ok := trimHexPrefix(s)
	if !ok || len(digits) != 2*n {
		return false
	}
	for i := range len(digits) {
		c := digits[i]
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F') {
			return false
		}
	}
	return true
}

// hashKey normalizes a hex hash for lookups: hashes compare as bytes, so
// 0xAB… and 0xab… are one block.
func hashKey(s string) (string, bool) {
	var h [32]byte
	if !decodeHex32(s, &h) {
		return "", false
	}
	return hexHash(h), true
}

// hexHash is the lowercase 0x-prefixed form held headers are keyed by.
func hexHash(h [32]byte) string {
	var buf [66]byte
	buf[0], buf[1] = '0', 'x'
	hex.Encode(buf[2:], h[:])
	return string(buf[:])
}

// blockBody is a block's fields outside its header: no header encoding or
// hash recompute reads them.
var blockBody = []string{"transactions", "uncles", "withdrawals"}

var newHeadsDropped = append(slices.Clone(blockBody), "size")

var rpcHeaderDropped = append(slices.Clone(blockBody), "size", "totalDifficulty", "transactionCount")

// rpcHeaderEncodingKey caches the rendered eth_getHeaderByNumber /
// eth_getHeaderByHash JSON payload per held chainHeader.
var rpcHeaderEncodingKey = NewHeaderEncoding("rpc_header", RPCHeaderPayload)

// NewHeadsPayload is the eth_subscribe newHeads payload of a block: its JSON
// without transactions, uncles, withdrawals and size, other fields in order.
func NewHeadsPayload(block json.RawMessage) (json.RawMessage, error) {
	return withoutFields(block, newHeadsDropped)
}

// RPCHeaderPayload is the eth_getHeaderByNumber / eth_getHeaderByHash JSON
// payload of a block: its JSON without block body and RPC block metadata
// fields (transactions, uncles, withdrawals, size, totalDifficulty,
// transactionCount), other fields in order.
func RPCHeaderPayload(block json.RawMessage) (json.RawMessage, error) {
	return withoutFields(block, rpcHeaderDropped)
}

// isCompleteForRPC reports whether h carries the core consensus header roots
// expected in a full JSON-RPC header response, preventing synthetic or partial
// headers from answering eth_getHeaderBy* reads.
func (h *chainHeader) isCompleteForRPC() bool {
	return h != nil && len(h.raw) > 0 && h.parsed != nil &&
		h.parsed.StateRoot != "" &&
		h.parsed.ReceiptsRoot != "" &&
		h.parsed.TransactionsRoot != ""
}

// rpcHeaderJSON returns the cached eth_getHeaderBy* JSON payload for h.
func (h *chainHeader) rpcHeaderJSON() (json.RawMessage, error) {
	if !h.isCompleteForRPC() {
		return nil, nil
	}
	x, ok := h.encodings.Load(rpcHeaderEncodingKey)
	if !ok {
		x, _ = h.encodings.LoadOrStore(rpcHeaderEncodingKey, &headerEncoded[json.RawMessage]{})
	}
	enc := x.(*headerEncoded[json.RawMessage])
	enc.once.Do(func() {
		enc.v, enc.err = RPCHeaderPayload(h.raw)
	})
	return enc.v, enc.err
}

// headerOf is a block's JSON without its body (blockBody), other fields in
// order, in bytes of its own.
func headerOf(block json.RawMessage) (json.RawMessage, error) {
	return withoutFields(block, blockBody)
}

// withoutFields is block's JSON without keys, in new bytes: the searcher
// reads block in place, and the edited object always encodes into a new
// buffer.
func withoutFields(block json.RawMessage, keys []string) (json.RawMessage, error) {
	root, err := sonic.GetFromString(util.B2Str(block))
	if err != nil {
		return nil, err
	}
	for _, key := range keys {
		if _, err := root.Unset(key); err != nil {
			return nil, err
		}
	}
	return root.MarshalJSON()
}

// StreamBlockHeader is the gRPC StreamBlocks header of a block: its proto
// header, with every header key the node sent (otherFields).
func StreamBlockHeader(block json.RawMessage) (*bdsevm.BlockHeader, error) {
	pb, err := bdsevm.ParseJsonRpcBlock(block, common.SonicCfg.Unmarshal)
	if err != nil {
		return nil, err
	}
	return pb.Header, nil
}
