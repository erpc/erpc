package evm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/erpc/erpc/architecture/evm/integrity"
	"github.com/erpc/erpc/architecture/evm/logfilter"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/indexer"
	"github.com/erpc/erpc/telemetry"
	"github.com/erpc/erpc/util"
)

// Receipts skip bounds (spec §11); variables so tests run fast.
var (
	bloomTrustRun = 8 // matching blocks with transactions in a row before the bloom skip
	bloomSeenCap  = 1024
	// bloomTrustCheck: a trust check starts at most this often per
	// network, so keeping trust fresh costs at most one block's receipts
	// per interval while the logs gate relies on it.
	bloomTrustCheck = time.Minute
)

// Receipts timings (spec §10); exported so end-to-end tests can scale them.
var (
	// LogsFallbackAfter: receipts failing this long on every upstream switch
	// a block to eth_getLogs by blockHash.
	LogsFallbackAfter = util.NewDuration(5 * time.Second)
	// ReceiptsOutageAfter: every receipts and logs fetch failing this long
	// refuses new logs subscribes until one succeeds.
	ReceiptsOutageAfter = util.NewDuration(60 * time.Second)
	// ReceiptsProbeCeiling caps the spacing of the outage's head-block
	// fetches, which otherwise run every block time.
	ReceiptsProbeCeiling = util.NewDuration(12 * time.Second)
)

var (
	errReceiptsAnswer = errors.New("receipts answer fails the answer check")
	errBloomMismatch  = errors.New("receipts bloom differs from the header's logsBloom")
	// errReceiptsCheck: a receipts answer met the answer rules, then an
	// integrity check rejected it; runIntegrity counted it against its
	// upstream.
	errReceiptsCheck = errors.New("receipts answer fails an integrity check")
)

// wrongAnswer reports whether err holds a receipts answer that failed its
// checks, rather than a fetch that got none.
func wrongAnswer(err error) bool {
	return errors.Is(err, errReceiptsAnswer) || errors.Is(err, errBloomMismatch) || errors.Is(err, errReceiptsCheck)
}

// cutShort reports whether a failed sweep ran out of time on an upstream:
// the fetch's deadline, or an attempt cut at its share of the sweep. An
// answer that takes longer than a share, as a big block's receipts can,
// never arrives by sweeping again.
func cutShort(err error) bool {
	var ex *common.ErrUpstreamsExhausted
	if !errors.As(err, &ex) {
		return common.IsTimeout(err)
	}
	return slices.ContainsFunc(ex.Errors(), common.IsTimeout)
}

type bloomVerdict uint8

const (
	bloomUnknown  bloomVerdict = iota // no held header with a logsBloom to check against
	bloomMatch                        // the OR of the answer's blooms is the header's
	bloomMismatch                     // it is not
)

// bloomGate is the network's receipts profile and its "bloom trusted for
// skipping" (spec §6.9, §11), shared by its trackers. Trust allows the
// bloom skip: set after bloomTrustRun matching blocks with transactions
// in a row, cleared by any mismatch. The bloom check's suspension is the
// network's checkSuspensions, which never touches trust. A logs gate
// verdict trust decides makes a trust check due (dueTrust): one in flight
// network-wide, at most one every bloomTrustCheck.
type bloomGate struct {
	network common.Network
	once    sync.Once
	profile bloomProfile // read from the network's config on first use

	trusted atomic.Bool
	// trustBusy: a trust check runs; trustAt: unix nanos before which
	// none starts.
	trustBusy atomic.Bool
	trustAt   atomic.Int64

	mu    sync.Mutex
	txRun int
	seen  map[[32]byte]bloomVerdict
	order [][32]byte
}

// bloomProfile is what the network's config says of the check.
type bloomProfile struct {
	checkOff bool // the chain profile disables bloomMatch: no check, no skips
	skipsOff bool // the chain profile disables blockHashRecompute: neither skip
	// emptyOff: the chain profile disables transactionsRootRecompute, so
	// the root may miss committed system transactions and their receipts.
	emptyOff bool
	// foreignRoots: the network sets validateTransactionsRoot: false, its
	// roots are not Ethereum's trie (Hedera, Kaia), so gasUsed 0, not the
	// empty-trie root, marks an empty block.
	foreignRoots bool
	// agreeLogs: integrity validates responses (CheckSet.Validates), so
	// logs from eth_getLogs by blockHash, which stand in for receipts that
	// keep failing, are held only once vendors that meet the evidence
	// quorum answered the same logs.
	agreeLogs bool
	// logIndexes: integrity checks logIndexContiguity, so logs from
	// eth_getLogs by blockHash must run 0..N-1 as receipts' do.
	logIndexes bool
}

func newBloomGate(n common.Network) *bloomGate {
	return &bloomGate{network: n, seen: make(map[[32]byte]bloomVerdict)}
}

func (g *bloomGate) prof() *bloomProfile {
	g.once.Do(func() {
		n := g.network
		if n == nil {
			return
		}
		if cfg := n.Config(); cfg != nil && cfg.Evm != nil {
			for _, id := range integrity.ChainProfileDisables(cfg.Evm.ChainId) {
				switch id {
				case "bloomMatch":
					g.profile.checkOff = true
				case "blockHashRecompute":
					g.profile.skipsOff = true
				case "transactionsRootRecompute":
					g.profile.emptyOff = true
				}
			}
			if dd := cfg.DirectiveDefaults; dd != nil && dd.DeprecatedValidateTransactionsRoot != nil {
				g.profile.foreignRoots = !*dd.DeprecatedValidateTransactionsRoot
			}
		}
		cs, _, _, _ := resolveIntegrity(n, nil)
		g.profile.agreeLogs = cs.Validates()
		g.profile.logIndexes = cs.For("logIndexContiguity").Enabled
	})
	return &g.profile
}

// checking reports whether a mismatching answer fails its fetch: the chain
// profile keeps the check and the network has not suspended it.
func (g *bloomGate) checking() bool {
	if g.prof().checkOff {
		return false
	}
	s := suspensionsOf(g.network)
	return s == nil || s.mode(bloomCheckID) == integrity.CheckEnforced
}

// trustable: h's bloom may be trusted for skipping once trust is earned:
// the chain profile keeps the check and both skips, and h's hash
// recomputes, so its bloom is the block's.
func (g *bloomGate) trustable(h *chainHeader) bool {
	p := g.prof()
	return !p.checkOff && !p.skipsOff && h.hashRecomputes()
}

// bloomSkips: a block no registered MayMatch wants need not be fetched.
func (g *bloomGate) bloomSkips(h *chainHeader) bool {
	return g.trusted.Load() && g.trustable(h)
}

// empty reports whether block h has no transactions, so no receipts (spec
// §11): its transactionsRoot is the empty-trie root, or on a network with
// foreign roots its gasUsed is 0. False when no header is held.
func (g *bloomGate) empty(h *chainHeader) bool {
	if h == nil {
		return false
	}
	if vh := h.verifiedCopy.Load(); vh != nil {
		h = vh
	}
	if g.prof().foreignRoots {
		gas, err := common.HexToInt64(h.parsed.GasUsed)
		return err == nil && gas == 0
	}
	return h.emptyTxs
}

// emptySkips: the block is empty, so its receipts are never fetched. On
// Ethereum's roots only for a header whose hash recomputes and a profile
// whose root lists every transaction; foreign roots prove nothing either
// way, so gasUsed alone decides there.
func (g *bloomGate) emptySkips(h *chainHeader) bool {
	p := g.prof()
	return !p.checkOff && g.empty(h) && (p.foreignRoots || !p.skipsOff && !p.emptyOff && h.hashRecomputes())
}

// provesNoLogs reports whether block h's header proves that none of its
// logs passes may (spec §6.4 logs gate): the block is empty (emptySkips),
// its logsBloom is all zero where the chain profile keeps the bloom
// check, or its bloom is trusted for skipping (bloomSkips) and fails may.
// byTrust reports that bloom trust decides the verdict: a trustable bloom
// that fails may, whether or not trust is earned yet.
func (g *bloomGate) provesNoLogs(h *chainHeader, may func([]byte) bool) (no, byTrust bool) {
	if g.emptySkips(h) {
		return true, false
	}
	if !g.prof().checkOff && bytes.Equal(h.bloom, zeroBloom[:]) {
		return true, false
	}
	if len(h.bloom) == 0 || !g.trustable(h) || may(h.bloom) {
		return false, false
	}
	return g.trusted.Load(), true
}

// dueTrust reports whether a trust check may start now, and claims it:
// none runs and the time the last one set passed. The caller runs it and
// ends it with endTrust.
func (g *bloomGate) dueTrust() bool {
	return time.Now().UnixNano() >= g.trustAt.Load() && g.trustBusy.CompareAndSwap(false, true)
}

// endTrust ends the trust check in flight; the next may start after.
func (g *bloomGate) endTrust(after time.Duration) {
	g.trustAt.Store(time.Now().Add(after).UnixNano())
	g.trustBusy.Store(false)
}

// judged reports whether block hash's bloom verdict is noted.
func (g *bloomGate) judged(hash [32]byte) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, ok := g.seen[hash]
	return ok
}

// zeroBloom is a logsBloom no log set a bit of.
var zeroBloom [logfilter.BloomLen]byte

// newLocked reports whether v is a new outcome for block h; a block counts
// once per outcome.
func (g *bloomGate) newLocked(h [32]byte, v bloomVerdict) bool {
	old, seen := g.seen[h]
	if seen && old == v {
		return false
	}
	if !seen {
		g.order = append(g.order, h)
		if len(g.order) > bloomSeenCap {
			delete(g.seen, g.order[0])
			g.order = g.order[1:]
		}
	}
	g.seen[h] = v
	return true
}

// noted records block h's bloom verdict for trust, once per block and
// verdict.
func (g *bloomGate) noted(h *chainHeader, v bloomVerdict) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.newLocked(h.hash, v) {
		return
	}
	switch {
	case v == bloomMismatch:
		g.txRun = 0
		g.trusted.Store(false)
	case !g.empty(h):
		if g.txRun++; g.txRun >= bloomTrustRun {
			g.trusted.Store(true)
		}
	}
}

// heldReceipts is one block's receipts as the feed holds them: verbatim,
// checked once. Their logs index comes from the fetch's one parse when a
// registered MayMatch wants the block, else from the first logs tap that
// reads them. Receipts only client checks read keep no index and no copy
// of a log (spec §10.1).
type heldReceipts struct {
	hash     [32]byte
	h        *chainHeader // the header the answer was checked against; nil when none was held
	number   int64        // -1 when unknown
	raw      json.RawMessage
	fromLogs bool // built from eth_getLogs: receipts that carry only their logs
	bloom    bloomVerdict
	// digest is what vendors must agree on for logs from eth_getLogs.
	digest logsDigest

	indexOnce sync.Once
	idx       *logsIndex // nil until built, and after a build a log of raw failed
	matches   sync.Map   // filter key -> []int32

	view     sync.Once
	receipts []integrity.Receipt

	txOnce   sync.Once
	txByHash map[string]json.RawMessage
}

// logsIndex is one block's logs, verbatim, by address and topic0.
type logsIndex struct {
	logs     []json.RawMessage
	addr     []string   // per log, lowercase
	topics   [][]string // per log, lowercase
	byAddr   map[string][]int32
	byTopic0 map[string][]int32
}

func newLogsIndex() *logsIndex {
	return &logsIndex{byAddr: make(map[string][]int32), byTopic0: make(map[string][]int32)}
}

// add indexes raw, which parsed as l.
func (x *logsIndex) add(raw json.RawMessage, l logLite) {
	p := int32(len(x.logs))
	addr := strings.ToLower(l.Address)
	topics := lowerAll(l.Topics)
	x.logs = append(x.logs, raw)
	x.addr = append(x.addr, addr)
	x.topics = append(x.topics, topics)
	x.byAddr[addr] = append(x.byAddr[addr], p)
	if len(topics) > 0 {
		x.byTopic0[topics[0]] = append(x.byTopic0[topics[0]], p)
	}
}

type receiptLite struct {
	BlockHash   string            `json:"blockHash"`
	BlockNumber string            `json:"blockNumber"`
	LogsBloom   string            `json:"logsBloom"`
	Logs        []json.RawMessage `json:"logs"`
}

type logLite struct {
	Address          string   `json:"address"`
	Topics           []string `json:"topics"`
	Data             string   `json:"data"`
	BlockHash        string   `json:"blockHash"`
	BlockNumber      string   `json:"blockNumber"`
	TransactionHash  string   `json:"transactionHash"`
	TransactionIndex string   `json:"transactionIndex"`
	LogIndex         string   `json:"logIndex"`
}

// logsDigest is one block's logs from eth_getLogs as vendors must agree on
// them with integrity on: how many, the last logIndex, and a hash over
// every log's transaction, index, address, topics and data. A vendor that
// caps or drops logs answers another digest.
type logsDigest struct {
	count int
	last  int64 // -1 with no logs
	set   [32]byte
}

// method is the method that answered r.
func (r *heldReceipts) method() string {
	if r.fromLogs {
		return "eth_getLogs"
	}
	return "eth_getBlockReceipts"
}

func newHeldReceipts(hash [32]byte, h *chainHeader, raw json.RawMessage) *heldReceipts {
	r := &heldReceipts{hash: hash, h: h, number: -1, raw: raw}
	if h != nil {
		r.number = int64(h.number)
	}
	return r
}

// parseLog is one log of an answer as the answer check reads it.
func parseLog(raw json.RawMessage) (logLite, error) {
	var l logLite
	if err := common.SonicCfg.Unmarshal(raw, &l); err != nil {
		return l, fmt.Errorf("%w: log: %v", errReceiptsAnswer, err)
	}
	return l, nil
}

// index is the logs index: the one the fetch's parse built, else built
// from raw once, for the first logs tap that reads the receipts; nil when
// a log does not parse.
func (r *heldReceipts) index() *logsIndex {
	r.indexOnce.Do(func() {
		if r.idx != nil {
			return
		}
		var rs []struct {
			Logs []json.RawMessage `json:"logs"`
		}
		if common.SonicCfg.Unmarshal(r.raw, &rs) != nil {
			return
		}
		x := newLogsIndex()
		for i := range rs {
			for _, raw := range rs[i].Logs {
				l, err := parseLog(raw)
				if err != nil {
					return
				}
				x.add(raw, l)
			}
		}
		r.idx = x
	})
	return r.idx
}

func lowerAll(ss []string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = strings.ToLower(s)
	}
	return out
}

func isNullResult(result []byte) bool {
	r := bytes.TrimSpace(result)
	return len(r) == 0 || bytes.Equal(r, []byte("null"))
}

// judgedBloom is h's logsBloom when an answer's bloom may be judged
// against it: held, on a header whose hash recomputes, so the bloom is the
// block's. Otherwise nil: a mismatch may be the header's fault.
func judgedBloom(h *chainHeader) []byte {
	if h == nil || h.bloom == nil || !h.hashRecomputes() {
		return nil
	}
	return h.bloom
}

// parseReceipts is the answer check of an eth_getBlockReceipts answer for
// block hash (spec §11): non-null, every receipt names hash, and non-empty
// unless the block is empty (bloomGate.empty). Anything else fails the
// fetch; it never reads as "no logs". With h's judgedBloom, the verdict
// compares the OR of the receipt blooms with it. With index, the logs the
// check parses are indexed as they pass.
func parseReceipts(result []byte, hash [32]byte, h *chainHeader, empty, index bool) (*heldReceipts, error) {
	if isNullResult(result) {
		return nil, fmt.Errorf("%w: null", errReceiptsAnswer)
	}
	var rs []receiptLite
	if err := common.SonicCfg.Unmarshal(result, &rs); err != nil {
		return nil, fmt.Errorf("%w: %v", errReceiptsAnswer, err)
	}
	if len(rs) == 0 && !empty {
		return nil, fmt.Errorf("%w: no receipts for a block with transactions", errReceiptsAnswer)
	}
	key := hexHash(hash)
	r := newHeldReceipts(hash, h, result)
	var bloom []byte
	if judgedBloom(h) != nil {
		bloom = make([]byte, logfilter.BloomLen)
	}
	bloomBad := false
	var x *logsIndex
	if index {
		x = newLogsIndex()
	}
	for i := range rs {
		if !strings.EqualFold(rs[i].BlockHash, key) {
			return nil, fmt.Errorf("%w: receipt %d names block %q", errReceiptsAnswer, i, rs[i].BlockHash)
		}
		if bloom != nil {
			b, err := common.HexToBytes(rs[i].LogsBloom)
			if err != nil || len(b) != logfilter.BloomLen {
				bloomBad = true
			} else {
				for k := range bloom {
					bloom[k] |= b[k]
				}
			}
		}
		for _, raw := range rs[i].Logs {
			l, err := parseLog(raw)
			if err != nil {
				return nil, err
			}
			if x != nil {
				x.add(raw, l)
			}
		}
	}
	if r.number < 0 && len(rs) > 0 {
		if n, err := common.HexToInt64(rs[0].BlockNumber); err == nil {
			r.number = n
		}
	}
	if bloom != nil {
		r.bloom = verdictOf(!bloomBad && bytes.Equal(bloom, h.bloom))
	}
	r.idx = x
	return r, nil
}

type synthReceipt struct {
	BlockHash        string            `json:"blockHash"`
	BlockNumber      string            `json:"blockNumber"`
	TransactionHash  string            `json:"transactionHash"`
	TransactionIndex string            `json:"transactionIndex"`
	Logs             []json.RawMessage `json:"logs"`
}

// parseLogs is the answer check of an eth_getLogs answer by blockHash, the
// receipts fallback: non-null, and every log names hash; with logIndexes,
// their logIndexes run 0..N-1 (logIndexContiguity). No logs reads as "no
// logs" only when the bloom check proves it (checking, with h's
// judgedBloom) or the block is empty. Its logs are grouped into receipts
// by transaction; the bloom verdict compares the bloom of the logs with h's
// judgedBloom. With index, the logs are indexed as they pass.
func parseLogs(result []byte, hash [32]byte, h *chainHeader, empty, checking, logIndexes, index bool) (*heldReceipts, error) {
	if isNullResult(result) {
		return nil, fmt.Errorf("%w: null", errReceiptsAnswer)
	}
	var raws []json.RawMessage
	if err := common.SonicCfg.Unmarshal(result, &raws); err != nil {
		return nil, fmt.Errorf("%w: %v", errReceiptsAnswer, err)
	}
	if len(raws) == 0 && !(checking && judgedBloom(h) != nil) && !empty {
		return nil, fmt.Errorf("%w: no logs, and neither the bloom nor an empty block proves none", errReceiptsAnswer)
	}
	key := hexHash(hash)
	r := newHeldReceipts(hash, h, nil)
	r.fromLogs = true
	var bloom []byte
	if judgedBloom(h) != nil {
		bloom = make([]byte, logfilter.BloomLen)
	}
	bloomBad := false
	synth := []synthReceipt{}
	indexes := make([]string, 0, len(raws))
	set := sha256.New()
	r.digest = logsDigest{count: len(raws), last: -1}
	var x *logsIndex
	if index {
		x = newLogsIndex()
	}
	for i, raw := range raws {
		l, err := parseLog(raw)
		if err != nil {
			return nil, err
		}
		if !strings.EqualFold(l.BlockHash, key) {
			return nil, fmt.Errorf("%w: log %d names block %q", errReceiptsAnswer, i, l.BlockHash)
		}
		if bloom != nil {
			for _, v := range append([]string{l.Address}, l.Topics...) {
				b, err := common.HexToBytes(v)
				if err != nil {
					bloomBad = true
					continue
				}
				logfilter.BloomAdd(bloom, b)
			}
		}
		if n := len(synth); n == 0 || synth[n-1].TransactionHash != l.TransactionHash {
			synth = append(synth, synthReceipt{BlockHash: key, BlockNumber: l.BlockNumber,
				TransactionHash: l.TransactionHash, TransactionIndex: l.TransactionIndex})
		}
		synth[len(synth)-1].Logs = append(synth[len(synth)-1].Logs, raw)
		indexes = append(indexes, l.LogIndex)
		idx, err := common.HexToInt64(l.LogIndex)
		if err != nil {
			idx = -1
		}
		r.digest.last = idx
		fmt.Fprintf(set, "%s|%d|%s|%s|", strings.ToLower(l.TransactionHash), idx, strings.ToLower(l.Address), strings.ToLower(l.Data))
		for _, tp := range l.Topics {
			set.Write([]byte(strings.ToLower(tp)))
			set.Write([]byte{','})
		}
		set.Write([]byte{'\n'})
		if x != nil {
			x.add(raw, l)
		}
	}
	if logIndexes {
		if err := integrity.LogIndexesContiguous(len(indexes), func(i int) string { return indexes[i] }); err != nil {
			return nil, fmt.Errorf("%w: %v", errReceiptsAnswer, err)
		}
	}
	set.Sum(r.digest.set[:0])
	raw, err := common.SonicCfg.Marshal(synth)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errReceiptsAnswer, err)
	}
	r.raw = raw
	if r.number < 0 && len(synth) > 0 {
		if n, err := common.HexToInt64(synth[0].BlockNumber); err == nil {
			r.number = n
		}
	}
	if bloom != nil {
		r.bloom = verdictOf(!bloomBad && bytes.Equal(bloom, h.bloom))
	}
	r.idx = x
	return r, nil
}

func verdictOf(match bool) bloomVerdict {
	if match {
		return bloomMatch
	}
	return bloomMismatch
}

// indexReceipts indexes receipts already accepted, such as a Read's batch,
// without the answer check; nil when a log does not parse.
func indexReceipts(hash [32]byte, raw json.RawMessage) *heldReceipts {
	r := newHeldReceipts(hash, nil, raw)
	if r.index() == nil {
		return nil
	}
	return r
}

// integrityView is the receipts as integrity checks read them, parsed once.
func (r *heldReceipts) integrityView() []integrity.Receipt {
	r.view.Do(func() {
		if err := common.SonicCfg.Unmarshal(r.raw, &r.receipts); err != nil {
			r.receipts = nil
		}
	})
	return r.receipts
}

// match is the logs f matches, verbatim and in order. Their positions are
// computed once per (block, filter): candidates from the address index,
// else the topic0 index, else every log, each checked with f.Matches.
func (r *heldReceipts) match(f *logfilter.LogsFilter) []json.RawMessage {
	x := r.index()
	if x == nil {
		return nil
	}
	var pos []int32
	if v, ok := r.matches.Load(f.Key()); ok {
		pos = v.([]int32)
	} else {
		pos = x.positions(f)
		r.matches.Store(f.Key(), pos)
	}
	out := make([]json.RawMessage, len(pos))
	for i, p := range pos {
		out[i] = x.logs[p]
	}
	return out
}

// matchNoMemo evaluates f against the block's address/topic0 index without
// memoizing one-off HTTP filter keys in r.matches.
func (r *heldReceipts) matchNoMemo(f *logfilter.LogsFilter) []json.RawMessage {
	x := r.index()
	if x == nil {
		return nil
	}
	pos := x.positions(f)
	out := make([]json.RawMessage, len(pos))
	for i, p := range pos {
		out[i] = x.logs[p]
	}
	return out
}

func (x *logsIndex) positions(f *logfilter.LogsFilter) []int32 {
	var cand []int32
	switch addrs, t0 := f.Addresses(), f.Topic0(); {
	case len(addrs) > 0:
		for _, a := range addrs {
			cand = append(cand, x.byAddr[a]...)
		}
	case len(t0) > 0:
		for _, tp := range t0 {
			cand = append(cand, x.byTopic0[tp]...)
		}
	default:
		cand = make([]int32, len(x.logs))
		for i := range cand {
			cand[i] = int32(i)
		}
	}
	slices.Sort(cand)
	cand = slices.Compact(cand)
	out := cand[:0]
	for _, p := range cand {
		if f.Matches(x.addr[p], x.topics[p]) {
			out = append(out, p)
		}
	}
	return slices.Clip(out)
}

// MatchedLogs are the logs of b that f matches, verbatim and in order, from
// the receipts the feed holds for b, else from b.Receipts.
func (t *ChainTracker) MatchedLogs(b indexer.Block, f *logfilter.LogsFilter) []json.RawMessage {
	r := t.heldReceiptsOf(b.Hash)
	if r == nil {
		if len(b.Receipts) == 0 {
			return nil
		}
		if r = indexReceipts(b.Hash, b.Receipts); r == nil {
			return nil
		}
	}
	return r.match(f)
}

func (t *ChainTracker) heldReceiptsOf(hash [32]byte) *heldReceipts {
	v, ok := t.receipts.Load(hexHash(hash))
	if !ok {
		return nil
	}
	return v.(*heldReceipts)
}

// receiptsSpec fetches block h's receipts by hash, or with logs its logs by
// blockHash. The decode is the answer check, then the bloom check against
// the held header: a mismatch fails the fetch while the network's check is
// on, and counts against its upstream. Any answer the decode refuses fails
// only its upstream: the sweep goes on, to another vendor first (spec
// §11). h is nil when the caller holds no header; the decode then reads the
// held one. The decode indexes the logs when the feed needs the block's
// receipts for a registered MayMatch, so a logs tap never parses them
// again (spec §10.1). A receipts answer's integrity checks run after its
// decode, so a client check waiting on it takes it at once (spec §11);
// only an answer that passes them is held.
func (t *ChainTracker) receiptsSpec(class fetchClass, hash [32]byte, h *chainHeader, logs bool) fetchSpec {
	key := hexHash(hash)
	spec := fetchSpec{
		class:       class,
		kind:        "receipts",
		selector:    t.selector,
		method:      "eth_getBlockReceipts",
		params:      `["` + key + `"]`,
		byHash:      true,
		deferChecks: !logs,
	}
	gate := t.fetch.bloom
	parse := func(result []byte, hash [32]byte, h *chainHeader, index bool) (*heldReceipts, error) {
		return parseReceipts(result, hash, h, gate.empty(h), index)
	}
	if logs {
		spec.kind, spec.method, spec.params = "logs", "eth_getLogs", `[{"blockHash":"`+key+`"}]`
		parse = func(result []byte, hash [32]byte, h *chainHeader, index bool) (*heldReceipts, error) {
			return parseLogs(result, hash, h, gate.empty(h), gate.checking(), gate.prof().logIndexes, index)
		}
	}
	spec.decode = func(result []byte, from common.Upstream) (any, error) {
		hdr := h
		if hdr == nil {
			hdr = t.heldHeader(hash)
		}
		r, err := parse(result, hash, hdr, hdr != nil && t.needsOf(hdr, t.wantsSnapshot()))
		if err == nil && r.bloom == bloomMismatch && gate.checking() {
			err = errBloomMismatch
			if from != nil {
				t.countBloomMismatch(from, spec.method, hdr)
			}
		}
		if err != nil {
			return nil, common.NewErrEndpointContentValidation(err, from)
		}
		return r, nil
	}
	return spec
}

// holdReceipts holds r, answered by upstreamId ("" from the cache), while
// its block lies within reorgWindow of the head, orphans included; older
// receipts leave at once, and at most receiptsCap whose number is unknown
// stay. Its bloom verdict counts once for trust, and for the network's
// bloom check against upstreamId's vendor. A receipts answer from an
// upstream, by a job, the outage probe or a fetch's mailbox result, ends
// the network-wide switch to eth_getLogs (receiptsDown).
func (t *ChainTracker) holdReceipts(r *heldReceipts, upstreamId string) {
	if !r.fromLogs && upstreamId != "" {
		t.receiptsDown = time.Time{}
	}
	key := hexHash(r.hash)
	var txHashes []string
	if t.indexTxReceipts.Load() && !r.fromLogs && len(r.raw) > 0 {
		txHashes = extractReceiptTxHashes(r.raw)
		for _, txH := range txHashes {
			t.txIndex.Store(txH, key)
		}
	}
	if _, seen := t.receipts.Load(key); !seen {
		t.receiptsOrder = append(t.receiptsOrder, receiptsEntry{key: key, number: r.number, txHashes: txHashes})
	} else if len(txHashes) > 0 {
		for i := range t.receiptsOrder {
			if t.receiptsOrder[i].key == key {
				t.receiptsOrder[i].txHashes = txHashes
				break
			}
		}
	}
	t.receipts.Store(key, r)
	t.evictReceipts()
	for len(t.receiptsOrder) > t.receiptsCap() {
		ev := t.receiptsOrder[0]
		t.receipts.Delete(ev.key)
		for _, txH := range ev.txHashes {
			t.txIndex.CompareAndDelete(txH, ev.key)
		}
		t.receiptsOrder = t.receiptsOrder[1:]
	}
	if r.bloom != bloomUnknown {
		t.fetch.bloom.noted(r.h, r.bloom)
		t.recordBloom(upstreamId, r.h, r.bloom == bloomMatch)
	}
	if !r.fromLogs && len(r.raw) > 0 && upstreamId != "" && r.h != nil {
		r.h.verify(t.chainID())
		if r.h.verified.Load() {
			if hub := t.receiptHub.Load(); hub != nil && t.network != nil {
				// r.raw is immutable after holdReceipts; pass directly to avoid a
				// synchronous block-sized allocation/copy on the tracker goroutine.
				raw := r.raw
				hash := r.hash
				projID := t.projectId()
				netID := t.network.Id()
				t.fetch.bg.Go(func() {
					hub.NotifyHeld(t.ctx, projID, netID, hash, raw)
				})
			}
		}
	}
	t.receiptsDirty = true
}

// evictReceipts drops the receipts of blocks more than reorgWindow below
// the head.
func (t *ChainTracker) evictReceipts() {
	ref := t.windowRef()
	if ref == nil || ref.number < uint64(t.window) {
		return
	}
	lo := int64(ref.number - uint64(t.window))
	t.receiptsOrder = slices.DeleteFunc(t.receiptsOrder, func(e receiptsEntry) bool {
		if e.number >= 0 && e.number < lo {
			t.receipts.Delete(e.key)
			for _, txH := range e.txHashes {
				t.txIndex.CompareAndDelete(txH, e.key)
			}
			return true
		}
		return false
	})
}

// receiptsJob fetches one block's receipts until they are held: at pin time
// for the feed (keep), or for the Reads that wait on it. A bloom mismatch
// moves the next attempt to an upstream of another vendor; receipts that
// keep failing switch to eth_getLogs. With integrity on, logs from
// eth_getLogs are held only once vendors that meet the evidence quorum
// answered the same logsDigest.
type receiptsJob struct {
	h       *chainHeader
	keep    bool // the feed wants this pinned block's receipts held
	readers int  // Reads waiting on it
	done    chan struct{}
	res     *heldReceipts // set before done closes; nil when the job dropped
	cancel  context.CancelFunc
	attempt uint64
	logs    bool // switched to the eth_getLogs fallback
	fresh   bool // a cached answer failed the checks: never read the cache again
	// failingSince is when the job's receipts sweeps began failing, set by
	// the first failed one while the job asks for receipts; zero again once
	// it leaves the logs stand-in, so time on logs never counts.
	failingSince time.Time
	mismatched   map[string]bool // vendors whose answer mismatched, this round
	tried        map[string]bool // upstreams asked by name, this round
	agree        []logsVote      // the logs digests vendors answered, this round
	// slow: a sweep this round was cut short on an upstream (cutShort),
	// so the next attempts name one upstream each, with the whole fetch
	// timeout.
	slow bool
	// failed holds the upstreams that failed this block on the job's
	// method, every round; exhausted closes once every upstream serving
	// it did: a check waiting on the job can no longer be verified (spec
	// §11).
	failed    map[string]bool
	exhausted chan struct{}
}

// logsVote is one logsDigest and the vendors that answered it.
type logsVote struct {
	digest  logsDigest
	vendors []string
}

func (t *ChainTracker) startJob(h *chainHeader, keep bool) *receiptsJob {
	j := &receiptsJob{h: h, keep: keep, done: make(chan struct{}), failed: make(map[string]bool), exhausted: make(chan struct{})}
	j.newRound()
	t.jobs[h.hash] = j
	t.runJob(j)
	return j
}

func (j *receiptsJob) newRound() {
	j.mismatched, j.tried, j.agree, j.slow = make(map[string]bool), make(map[string]bool), nil, false
}

// answered reports whether vendor answered logs this round.
func (j *receiptsJob) answered(vendor string) bool {
	for _, v := range j.agree {
		if slices.Contains(v.vendors, vendor) {
			return true
		}
	}
	return false
}

// runJob makes the job's next attempt: a sweep, or after a mismatch or a
// sweep cut short an upstream of a vendor not yet asked this round, alone
// so it has the fetch's whole timeout. With every vendor asked, a new
// round sweeps once the key's backoff ends; a bloom check the network
// suspended meanwhile accepts it. Logs waiting for agreement ask a vendor
// that has not answered them; with every vendor asked, a new round starts
// a block time later.
func (t *ChainTracker) runJob(j *receiptsJob) {
	if j.cancel != nil {
		j.cancel()
	}
	// A job's first attempt asks for receipts whatever the network-wide
	// clock says, so receipts that work again end the stand-in.
	after := LogsFallbackAfter.Load()
	jobDown := !j.failingSince.IsZero() && time.Since(j.failingSince) >= after
	netDown := !t.receiptsDown.IsZero() && time.Since(t.receiptsDown) >= after
	switch receipts, logs := t.usableMethods(); {
	case !j.logs && logs && (!receipts || jobDown || j.attempt > 0 && netDown):
		j.logs = true
		j.newRound()
		clear(j.failed)
	case j.logs && receipts && (!logs || t.receiptsDown.IsZero()):
		// Receipts are served again and a receipts answer ended the
		// network-wide switch, or logs no longer may stand in: receipts
		// prove the logs, so the job leaves the stand-in.
		j.logs, j.failingSince = false, time.Time{}
		j.newRound()
		clear(j.failed)
	}
	spec := t.receiptsSpec(t.fetchClassAt(int64(j.h.number), classTipReceipts), j.h.hash, j.h, j.logs)
	spec.fresh = j.fresh
	if len(j.mismatched) > 0 || j.slow {
		// A wrong answer may sit in the cache under this key.
		spec.fresh = spec.fresh || len(j.mismatched) > 0
		if spec.upstream = t.nextVendorUpstream(j, spec.method); spec.upstream == "" {
			j.newRound()
		}
	} else if len(j.agree) > 0 {
		spec.fresh = true
		if spec.upstream = t.nextAgreeUpstream(j); spec.upstream == "" {
			j.newRound()
			t.runJobLater(j)
			return
		}
	}
	ctx, cancel := context.WithCancel(t.ctx)
	j.cancel = cancel
	j.attempt++
	attempt := j.attempt
	// Before hitting external vendors on a job's first attempt, try pulling
	// verified receipts from a mesh peer (hard <=5ms cap, full local parse +
	// bloom verification). Non-owners wait briefly (up to min(blockTime/2, 400ms))
	// for the single HRW owner's instant avail hint so N instances issue 1
	// background eth_getBlockReceipts RPC instead of N.
	if attempt == 1 && !j.logs && !j.fresh {
		if hub := t.receiptHub.Load(); hub != nil && t.network != nil {
			hdr := j.h
			gate := t.fetch.bloom
			if hdr != nil {
				hdr.verify(t.chainID())
			}
			// Only stagger/pull from peers when the local header is hash-verified
			// and the chain uses standard receipt roots; otherwise fetch directly
			// from upstream without wasting stagger delay or shadow slots.
			if hdr != nil && hdr.verified.Load() && (gate == nil || !gate.prof().foreignRoots) {
				projID := t.projectId()
				netID := t.network.Id()
				wantIdx := t.needsOf(hdr, t.wantsSnapshot())
				stagger := min(t.BlockTime()/2, 400*time.Millisecond)
				if stagger < 50*time.Millisecond {
					stagger = 50 * time.Millisecond
				}
				if hub.IsObserveOnly() {
					// Observe-only shadow mode: never stagger or suppress live
					// upstream fetches; measure peer job deduplication asynchronously
					// for non-owners without mutating ChainTracker state.
					if !hub.IsReceiptOwner(ctx, projID, netID, hdr.hash) && hub.TryAcquireShadowSlot() {
						t.fetch.bg.Go(func() {
							defer hub.ReleaseShadowSlot()
							tryPull := func() bool {
								pctx, pcancel := context.WithTimeout(t.ctx, hub.BackgroundPullBudget())
								r, _, hit := hub.PullReceipts(pctx, projID, netID, hdr.hash, hdr, gate, wantIdx)
								pcancel()
								return hit && r != nil
							}
							hit := false
							if hub.HasAvail(projID, netID, hdr.hash) {
								hit = tryPull()
							}
							if !hit && t.ctx.Err() == nil {
								wctx, wcancel := context.WithTimeout(t.ctx, stagger)
								_, woke := hub.WaitForAvail(wctx, projID, netID, hdr.hash)
								wcancel()
								if woke && t.ctx.Err() == nil {
									hit = tryPull()
								}
							}
							if hit {
								telemetry.CounterHandle(telemetry.MetricMeshStoreRequestsTotal, chainReceiptsNamespace, "client", "shadow_job_hit").Inc()
							} else {
								telemetry.CounterHandle(telemetry.MetricMeshStoreRequestsTotal, chainReceiptsNamespace, "client", "shadow_job_miss").Inc()
							}
						})
					}
				} else {
					t.fetch.bg.Go(func() {
						tryPull := func() (*heldReceipts, bool) {
							pctx, pcancel := context.WithTimeout(ctx, hub.BackgroundPullBudget())
							r, _, hit := hub.PullReceipts(pctx, projID, netID, hdr.hash, hdr, gate, wantIdx)
							pcancel()
							return r, hit && r != nil
						}
						var r *heldReceipts
						hit := false
						if hub.HasAvail(projID, netID, hdr.hash) {
							r, hit = tryPull()
						}
						if !hit && !hub.IsReceiptOwner(ctx, projID, netID, hdr.hash) && ctx.Err() == nil {
							wctx, wcancel := context.WithTimeout(ctx, stagger)
							_, woke := hub.WaitForAvail(wctx, projID, netID, hdr.hash)
							wcancel()
							if woke && ctx.Err() == nil {
								r, hit = tryPull()
							}
						}
						if hit {
							t.mb.put(trackerMsg{kind: msgCall, fn: func() {
								if t.jobs[hdr.hash] == j && j.attempt == attempt {
									t.noteReceiptsFetch(true)
									t.holdReceipts(r, "")
									t.endJob(j, r)
								}
							}})
							return
						}
						if ctx.Err() != nil {
							return
						}
						w := t.fetch.submit(nil, spec)
						res := w.wait(ctx)
						t.mb.put(trackerMsg{kind: msgCall, fn: func() { t.jobResult(j, attempt, spec, res) }})
					})
					return
				}
			}
		}
	}
	w := t.fetch.submit(nil, spec)
	t.fetch.bg.Go(func() {
		res := w.wait(ctx)
		t.mb.put(trackerMsg{kind: msgCall, fn: func() { t.jobResult(j, attempt, spec, res) }})
	})
}

// nextVendorUpstream is the first upstream serving method of a vendor that
// has not mismatched on the job's block this round, and that was not asked
// yet.
func (t *ChainTracker) nextVendorUpstream(j *receiptsJob, method string) string {
	for _, u := range t.methodUpstreams(method) {
		if !j.mismatched[VendorKey(u)] && !j.tried[u.Id()] {
			return u.Id()
		}
	}
	return ""
}

// nextAgreeUpstream is the first upstream serving eth_getLogs of a vendor
// that has not answered the job's logs this round, not asked yet.
func (t *ChainTracker) nextAgreeUpstream(j *receiptsJob) string {
	for _, u := range t.methodUpstreams("eth_getLogs") {
		if !j.answered(VendorKey(u)) && !j.tried[u.Id()] {
			return u.Id()
		}
	}
	return ""
}

// runJobLater makes j's next attempt a block time from now, at most
// ReceiptsProbeCeiling, unless j moved on or ended first.
func (t *ChainTracker) runJobLater(j *receiptsJob) {
	attempt := j.attempt
	time.AfterFunc(min(t.BlockTime(), ReceiptsProbeCeiling.Load()), func() {
		if t.ctx.Err() != nil {
			return
		}
		t.mb.put(trackerMsg{kind: msgCall, fn: func() {
			if t.jobs[j.h.hash] == j && j.attempt == attempt {
				t.runJob(j)
			}
		}})
	})
}

// logsAgreed notes that upstreamId answered r, logs from eth_getLogs, and
// reports whether the vendors that answered its digest this round meet the
// evidence quorum. A cached answer names no vendor: it counts for none,
// and the cache is not read again.
func (t *ChainTracker) logsAgreed(j *receiptsJob, upstreamId string, r *heldReceipts) bool {
	if upstreamId == "" {
		j.fresh = true
		return false
	}
	j.tried[upstreamId] = true
	vt := t.vendorTable()
	vendor := vt.Of[upstreamId]
	if vendor == "" {
		return false
	}
	i := slices.IndexFunc(j.agree, func(v logsVote) bool { return v.digest == r.digest })
	if i < 0 {
		j.agree = append(j.agree, logsVote{digest: r.digest})
		i = len(j.agree) - 1
	}
	if !slices.Contains(j.agree[i].vendors, vendor) {
		j.agree[i].vendors = append(j.agree[i].vendors, vendor)
	}
	return meetsEvidence(len(j.agree[i].vendors), vt.Distinct)
}

func (t *ChainTracker) jobResult(j *receiptsJob, attempt uint64, spec fetchSpec, res fetchResult) {
	if t.jobs[j.h.hash] != j || j.attempt != attempt {
		return
	}
	switch {
	case res.err == nil:
		r := res.val.(*heldReceipts)
		t.noteReceiptsFetch(true)
		if r.fromLogs && t.fetch.bloom.prof().agreeLogs && !t.logsAgreed(j, res.upstream, r) {
			t.runJob(j)
			return
		}
		t.holdReceipts(r, res.upstream)
		t.endJob(j, r)
	case errors.Is(res.err, errSchedulerClosed) || t.ctx.Err() != nil:
		t.endJob(j, nil)
	case res.upstream == "" && wrongAnswer(res.err) && !common.HasErrorCode(res.err, common.ErrCodeUpstreamsExhausted):
		// A cached answer failed the checks: no vendor answered it, so
		// nothing counts; the next attempt skips the cache.
		j.fresh = true
		t.runJob(j)
	default:
		t.noteReceiptsFetch(false)
		if spec.upstream == "" && !j.logs {
			if j.failingSince.IsZero() {
				j.failingSince = time.Now()
			}
			if t.receiptsDown.IsZero() {
				t.receiptsDown = time.Now()
			}
		}
		// A wrong answer moves the next attempt to another vendor.
		if wrongAnswer(res.err) {
			for _, id := range []string{spec.upstream, res.upstream} {
				if v := t.vendorTable().Of[id]; v != "" {
					j.mismatched[v] = true
				}
			}
		}
		// A sweep cut short moves the next attempts to one upstream each.
		if spec.upstream == "" && cutShort(res.err) {
			j.slow = true
		}
		for _, u := range []string{spec.upstream, res.upstream} {
			if u != "" {
				j.tried[u] = true
			}
		}
		t.noteFailed(j, spec, res)
		t.runJob(j)
	}
}

// noteFailed adds to j.failed the upstreams the failed attempt rules out:
// the one asked or answering, every one of a vendor that mismatched, and
// every one when a network-wide sweep was exhausted. Once every upstream
// serving spec.method failed the block, j.exhausted closes.
func (t *ChainTracker) noteFailed(j *receiptsJob, spec fetchSpec, res fetchResult) {
	var ex *common.ErrUpstreamsExhausted
	sweptAll := spec.upstream == "" && errors.As(res.err, &ex)
	all := true
	for _, u := range t.methodUpstreams(spec.method) {
		id := u.Id()
		if sweptAll || id == spec.upstream || id == res.upstream || j.mismatched[VendorKey(u)] {
			j.failed[id] = true
		}
		all = all && j.failed[id]
	}
	if all {
		select {
		case <-j.exhausted:
		default:
			close(j.exhausted)
		}
	}
}

// noteReceiptsFetch records a receipts or logs fetch's outcome on the
// tracker's goroutine: a success ends an outage; the first failure after
// one arms the probe for when the outage begins.
func (t *ChainTracker) noteReceiptsFetch(ok bool) {
	if ok {
		t.receiptsFailing.Store(0)
		t.probeLogs = false
		if t.probe != nil {
			t.probe.Stop()
			t.probe = nil
		}
		return
	}
	if t.receiptsFailing.Load() != 0 {
		return
	}
	t.receiptsFailing.Store(time.Now().UnixNano())
	t.armProbe(ReceiptsOutageAfter.Load())
}

func (t *ChainTracker) armProbe(after time.Duration) {
	if t.probe != nil {
		t.probe.Stop()
	}
	t.probe = time.AfterFunc(after, func() {
		if t.ctx.Err() == nil {
			t.mb.put(trackerMsg{kind: msgCall, fn: t.runProbe})
		}
	})
}

// runProbe is one fetch of the head block's receipts during an outage
// (spec §10), or its logs when no upstream serves receipts. Once receipts
// have failed for LogsFallbackAfter, as a job switches, probes alternate
// between receipts and logs, receipts first: either may end the outage, and
// receipts that work again end it while logs keep failing. The next one
// follows a block time later, at most ReceiptsProbeCeiling, until one
// succeeds. With integrity on, the logs it fetched end the outage but are
// not held: one upstream's logs never meet the evidence quorum's agreement.
func (t *ChainTracker) runProbe() {
	since := t.receiptsFailing.Load()
	if since == 0 {
		return
	}
	next := min(t.BlockTime(), ReceiptsProbeCeiling.Load())
	head := t.head()
	receipts, logs := t.usableMethods()
	if head == nil || !t.canFetch() || !receipts && !logs {
		t.armProbe(next)
		return
	}
	useLogs := !receipts
	if receipts && logs && time.Since(time.Unix(0, since)) >= LogsFallbackAfter.Load() {
		useLogs, t.probeLogs = t.probeLogs, !t.probeLogs
	}
	spec := t.receiptsSpec(classTipReceipts, head.hash, head, useLogs)
	w := t.fetch.submit(nil, spec)
	t.fetch.bg.Go(func() {
		res := w.wait(t.ctx)
		t.mb.put(trackerMsg{kind: msgCall, fn: func() {
			switch {
			case res.err == nil:
				t.noteReceiptsFetch(true)
				if r := res.val.(*heldReceipts); !r.fromLogs || !t.fetch.bloom.prof().agreeLogs {
					t.holdReceipts(r, res.upstream)
				}
			case t.ctx.Err() == nil:
				t.armProbe(next)
			}
		}})
	})
}

// provesNoLogs is the logs gate's test of block h (bloomGate.provesNoLogs);
// a verdict bloom trust decides makes a trust check due (wantTrust).
func (t *ChainTracker) provesNoLogs(h *chainHeader, may func([]byte) bool) bool {
	no, byTrust := t.fetch.bloom.provesNoLogs(h, may)
	if byTrust {
		t.wantTrust()
	}
	return no
}

// wantTrust starts a trust check on the tracker's goroutine when one is
// due (bloomGate.dueTrust); the caller never waits on it.
func (t *ChainTracker) wantTrust() {
	if t.canFetch() && t.ctx.Err() == nil && t.fetch.bloom.dueTrust() {
		t.mb.put(trackerMsg{kind: msgCall, fn: t.checkTrust})
	}
}

// checkTrust is one step of a trust check (spec §11 bloom trust): the
// receipts of trustBlock through the receipts fetch path, held and noted
// for trust as any receipts. Untrusted, a match goes on to the next block
// until trust is earned; trusted, one block keeps it fresh. A mismatch or
// a failed fetch ends the check. Untrusted with no block left, as on a
// tracker that has pinned fewer than bloomTrustRun such blocks yet, the
// next demand goes on a block time later, with the next block.
func (t *ChainTracker) checkTrust() {
	g := t.fetch.bloom
	if len(t.methodUpstreams("eth_getBlockReceipts")) == 0 {
		g.endTrust(bloomTrustCheck)
		return
	}
	h := t.trustBlock()
	if h == nil {
		after := bloomTrustCheck
		if !g.trusted.Load() {
			after = t.BlockTime()
		}
		g.endTrust(after)
		return
	}
	spec := t.receiptsSpec(classTipReceipts, h.hash, h, false)
	spec.kind = "bloom_trust"
	w := t.fetch.submit(nil, spec)
	if !t.fetch.bg.Go(func() {
		res := w.wait(t.ctx)
		t.mb.put(trackerMsg{kind: msgCall, fn: func() { t.trustResult(h, res) }})
	}) {
		g.endTrust(bloomTrustCheck)
	}
}

// trustResult takes the answer of checkTrust's fetch of block h. A
// mismatch every upstream answered, so the fetch failed on it, clears
// trust too: the header's bloom is not its receipts'.
func (t *ChainTracker) trustResult(h *chainHeader, res fetchResult) {
	g := t.fetch.bloom
	t.emitAuxFetch("bloom_trust", "eth_getBlockReceipts", int64(h.number), res)
	switch {
	case res.err == nil:
		r := res.val.(*heldReceipts)
		t.holdReceipts(r, res.upstream)
		if r.bloom == bloomMatch && !g.trusted.Load() {
			t.checkTrust()
			return
		}
	case errors.Is(res.err, errBloomMismatch):
		g.noted(h, bloomMismatch)
	}
	g.endTrust(bloomTrustCheck)
}

// trustBlock is the newest pin within reorgWindow of the head with
// transactions and a trustable bloom whose verdict is not noted yet.
func (t *ChainTracker) trustBlock() *chainHeader {
	head := t.head()
	if head == nil {
		return nil
	}
	g := t.fetch.bloom
	for i := len(t.pins) - 1; i >= 0; i-- {
		h := t.pins[i].h
		if h.number+uint64(t.window) < head.number {
			break
		}
		if len(h.bloom) > 0 && !g.empty(h) && g.trustable(h) && !g.judged(h.hash) {
			return h
		}
	}
	return nil
}

// usableMethods reports whether an upstream of the group serves
// eth_getBlockReceipts, and whether eth_getLogs by blockHash may stand in:
// with integrity off when an upstream serves it, with integrity on when
// the vendors serving it can meet the evidence quorum, so their answers
// can be compared. That stand-in proves less than receipts: logs carry no
// receiptsRoot to check, only the header's bloom, their logIndexes and,
// with integrity on, the evidence quorum's agreement.
func (t *ChainTracker) usableMethods() (receipts, logs bool) {
	receipts = len(t.methodUpstreams("eth_getBlockReceipts")) > 0
	getLogs := t.methodUpstreams("eth_getLogs")
	if !t.fetch.bloom.prof().agreeLogs {
		return receipts, len(getLogs) > 0
	}
	return receipts, meetsEvidence(vendorsOf(getLogs), t.vendorTable().Distinct)
}

// ServesLogs reports whether logs subscribes may start (spec §10): an
// upstream serves a usable method, and the fetches of those methods have
// not all failed for ReceiptsOutageAfter.
func (t *ChainTracker) ServesLogs() bool {
	if receipts, logs := t.usableMethods(); !receipts && !logs {
		return false
	}
	since := t.receiptsFailing.Load()
	return since == 0 || time.Since(time.Unix(0, since)) < ReceiptsOutageAfter.Load()
}

// endJob ends j: r, when set, is the receipts its waiters read.
func (t *ChainTracker) endJob(j *receiptsJob, r *heldReceipts) {
	if j.cancel != nil {
		j.cancel()
	}
	delete(t.jobs, j.h.hash)
	j.res = r
	close(j.done)
	t.receiptsDirty = true
}

// countBloomMismatch counts u's mismatching answer against it, as
// integrity counts a bloomMatch violation, in its misbehavior score, and
// for the network's bloom check. It runs in the fetch's answer check.
func (t *ChainTracker) countBloomMismatch(u common.Upstream, method string, h *chainHeader) {
	if s := suspensionsOf(t.network); s != nil {
		s.recordBloom(h.number, t.vendorTable().Of[u.Id()], false)
	}
	telemetry.MetricIntegrityViolation.WithLabelValues(
		t.projectId(), u.VendorName(), t.networkLabel(), u.Id(), strings.ToLower(method), "bloomMatch", "reject", t.finalityLabel(int64(h.number)),
	).Inc()
	if ht := u.Tracker(); ht != nil {
		ht.RecordUpstreamMisbehavior(u, strings.ToLower(method), common.DataFinalityStateUnfinalized)
	}
}

// recordBloom notes for the network's bloom check that upstreamId's
// answer for block h matched its header's bloom, or not; a cached answer
// ("") names no vendor and counts for none.
func (t *ChainTracker) recordBloom(upstreamId string, h *chainHeader, matched bool) {
	if s := suspensionsOf(t.network); s != nil {
		s.recordBloom(h.number, t.vendorTable().Of[upstreamId], matched)
	}
}

// refetchJobs makes every job's next attempt now, from the network rather
// than the cache and past its key's backoff: the bloom check was
// suspended, so the blocks its mismatches held back are fetched again.
func (t *ChainTracker) refetchJobs() {
	for _, j := range t.jobs {
		for _, logs := range []bool{false, true} {
			t.fetch.forgive(t.receiptsSpec(classTipReceipts, j.h.hash, j.h, logs))
		}
		j.fresh = true
		j.newRound()
		t.runJob(j)
	}
}

// networkUpstreams are every upstream of the network, in its order.
func (t *ChainTracker) networkUpstreams() []common.Upstream {
	n, ok := t.network.(interface {
		EvmAllUpstreams(context.Context) []common.Upstream
	})
	if !ok {
		return nil
	}
	return n.EvmAllUpstreams(t.ctx)
}

// receiptsUpstreams are the upstreams of the tracker's group, in the
// network's order.
func (t *ChainTracker) receiptsUpstreams() []common.Upstream {
	ups := t.networkUpstreams()
	if t.selector == "" {
		return ups
	}
	out := make([]common.Upstream, 0, len(ups))
	for _, u := range ups {
		if m, _ := common.UpstreamMatchesSelector(t.selector, u); m {
			out = append(out, u)
		}
	}
	return out
}

// methodUpstreams are the group's upstreams that serve method.
func (t *ChainTracker) methodUpstreams(method string) []common.Upstream {
	ups := t.receiptsUpstreams()
	out := ups[:0:0]
	for _, u := range ups {
		if ok, _ := u.ShouldHandleMethod(method); ok {
			out = append(out, u)
		}
	}
	return out
}

// wantsSnapshot are the registered MayMatch tests.
func (t *ChainTracker) wantsSnapshot() []func([]byte) bool {
	t.wantMu.Lock()
	defer t.wantMu.Unlock()
	out := make([]func([]byte) bool, 0, len(t.wants))
	for _, o := range t.wants {
		if o.MayMatch != nil {
			out = append(out, o.MayMatch)
		}
	}
	return out
}

// feedNeeds reports whether the feed fetches block h's receipts at pin
// time: a MayMatch is registered, the block has transactions, and either a
// registered MayMatch wants it or its bloom cannot skip it yet. Decided once
// per held block while the registry and the skip stay; drop forgets it.
func (t *ChainTracker) feedNeeds(h *chainHeader) bool {
	v, ok := t.needs[h.hash]
	if !ok {
		v = t.needsOf(h, t.needsWants)
		if _, held := t.nodes[h.hash]; held {
			t.needs[h.hash] = v
		}
	}
	return v
}

func (t *ChainTracker) needsOf(h *chainHeader, wants []func([]byte) bool) bool {
	if len(wants) == 0 || t.fetch.bloom.emptySkips(h) {
		return false
	}
	if !t.fetch.bloom.bloomSkips(h) {
		return true
	}
	for _, may := range wants {
		if may(h.bloom) {
			return true
		}
	}
	return false
}

// tapNeeds reports whether a tap reading with o needs block h's receipts.
func (t *ChainTracker) tapNeeds(o indexer.ReadOpts, h *chainHeader) bool {
	if o.MayMatch == nil || t.fetch.bloom.emptySkips(h) {
		return false
	}
	return !t.fetch.bloom.bloomSkips(h) || o.MayMatch(h.bloom)
}

// prefetches reports whether the feed fetches block h's receipts at pin
// time for client checks: they demand receipts, h was pinned since the
// demand began, and the block has transactions.
func (t *ChainTracker) prefetches(h *chainHeader, demanded bool) bool {
	return demanded && h.number > t.prefetchAbove && !t.fetch.bloom.emptySkips(h)
}

// receiptsDemanded reports whether a client check read receipts through
// the tracker within the last W (spec §11).
func (t *ChainTracker) receiptsDemanded() bool {
	at := t.receiptsReadAt.Load()
	return at != 0 && time.Since(time.Unix(0, at)) < t.W()
}

// planReceipts starts a job for every pin within reorgWindow of the head
// whose receipts the feed needs or prefetches and lacks, and lets go of
// jobs for blocks that left the pins or the window. It runs when the
// pins, the registry, the skip or a job changed.
func (t *ChainTracker) planReceipts() {
	version, trusted := t.wantVersion.Load(), t.fetch.bloom.trusted.Load()
	if version != t.needsVersion || trusted != t.needsTrusted {
		t.needsVersion, t.needsTrusted = version, trusted
		t.needsWants = t.wantsSnapshot()
		clear(t.needs)
		t.receiptsDirty = true
	}
	if !t.receiptsDirty {
		return
	}
	t.receiptsDirty = false
	wanted := make(map[[32]byte]bool)
	if head := t.head(); head != nil && t.canFetch() {
		demanded := t.receiptsDemanded()
		if !demanded {
			t.prefetchAbove = head.number
		}
		for i := len(t.pins) - 1; i >= 0; i-- {
			h := t.pins[i].h
			if h.number+uint64(t.window) < head.number {
				break
			}
			if !t.feedNeeds(h) && !t.prefetches(h, demanded) {
				continue
			}
			wanted[h.hash] = true
			if t.heldReceiptsOf(h.hash) != nil {
				continue
			}
			if j := t.jobs[h.hash]; j != nil {
				j.keep = true
			} else {
				t.startJob(h, true)
			}
		}
	}
	for hash, j := range t.jobs {
		if !wanted[hash] {
			j.keep = false
			if j.readers == 0 {
				t.endJob(j, nil)
			}
		}
	}
	t.publishLogsHead()
}

// logsHeadOf is the logs head over published pins: the highest pin at or
// below the view's Head up to which every block within reorgWindow of the
// head has its receipts held or not needed.
func (t *ChainTracker) logsHeadOf(s *feedState) indexer.Cursor {
	send := s.viewHead()
	if send == nil {
		return indexer.Cursor{}
	}
	head := s.head()
	lo := 0
	if head.number > uint64(t.window) {
		lo, _ = position(s.pins, head.number-uint64(t.window))
	}
	if lo > s.view {
		return send.cursor()
	}
	logs := s.pins[max(lo-1, 0)]
	for i, p := range s.pins[lo : s.view+1] {
		if t.feedNeeds(p) && t.heldReceiptsOf(p.hash) == nil {
			if i == 0 && lo == 0 {
				return s.parentOf(0)
			}
			return logs.cursor()
		}
		logs = p
	}
	return logs.cursor()
}

// publishLogsHead republishes the pins when the logs head moved.
func (t *ChainTracker) publishLogsHead() {
	pub := t.state.Load()
	logs := t.logsHeadOf(pub)
	if logs == pub.logs {
		return
	}
	s := *pub
	s.logs, s.changed = logs, make(chan struct{})
	t.stamp(&s)
	close(t.state.Swap(&s).changed)
}

// joinJob makes a Read wait on block h's receipts: the job that fetches
// them, started for the Read when none runs. A job whose receipts are
// held already is returned done.
func (t *ChainTracker) joinJob(ctx context.Context, h *chainHeader) *receiptsJob {
	reply := make(chan *receiptsJob, 1)
	t.mb.put(trackerMsg{kind: msgCall, fn: func() { reply <- t.readerJoin(h) }})
	select {
	case j := <-reply:
		return j
	case <-ctx.Done():
		t.fetch.bg.Go(func() {
			select {
			case j := <-reply:
				t.leaveJob(j)
			case <-t.ctx.Done():
			}
		})
		return nil
	}
}

func (t *ChainTracker) readerJoin(h *chainHeader) *receiptsJob {
	if r := t.heldReceiptsOf(h.hash); r != nil || !t.canFetch() {
		j := &receiptsJob{h: h, res: r, done: make(chan struct{})}
		close(j.done)
		return j
	}
	j := t.jobs[h.hash]
	if j == nil {
		j = t.startJob(h, false)
	}
	j.readers++
	return j
}

// leaveJob ends a Read's wait on j; a job only Reads wanted drops with
// its last Read.
func (t *ChainTracker) leaveJob(j *receiptsJob) {
	if j == nil {
		return
	}
	t.mb.put(trackerMsg{kind: msgCall, fn: func() {
		if t.jobs[j.h.hash] != j {
			return
		}
		j.readers--
		if j.readers <= 0 && !j.keep {
			t.endJob(j, nil)
		}
	}})
}
