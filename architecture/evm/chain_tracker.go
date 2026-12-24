package evm

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bytedance/sonic"
	"github.com/erpc/erpc/architecture/evm/integrity"
	"github.com/erpc/erpc/architecture/evm/logfilter"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/health"
	"github.com/erpc/erpc/indexer"
	"github.com/erpc/erpc/telemetry"
	"github.com/erpc/erpc/util"
	"github.com/rs/zerolog"
)

// maxOrphansPerHeight bounds the held headers at one height that are not
// pinned (spec §8); the oldest goes first.
const maxOrphansPerHeight = 4

// reconfirmCooldown bounds how often one block number's pin is re-confirmed
// against a fresh canonical fetch: within the cooldown the current pin is
// trusted as-is, so a fork-flapping tip does not re-fetch per request.
const reconfirmCooldown = time.Second

// mailboxHeaderCap bounds the headers waiting in a tracker's mailbox.
var mailboxHeaderCap = 1024

// trackerPanicsToReset is how many messages of one kind may panic, with
// none of that kind handled cleanly between them, before the tracker resets
// to empty (handleBatch).
const trackerPanicsToReset = 3

// TrackerMessageHook, when set, runs on a tracker's goroutine before each
// message is applied, with the message's header when it carries one and
// whether it is a source vote; a panic in it is the message's panic. Tests
// use it to stall or panic a tracker; production never sets it.
var TrackerMessageHook atomic.Pointer[func(t *ChainTracker, upstreamId string, header *indexer.Cursor, sourceVote bool)]

// ChainTracker is fork choice for one (network, group) on one goroutine, and
// the only writer of its chain feed: headers by hash, pins, receipts. Votes
// move the pins (spec §6); answers are only held.
type ChainTracker struct {
	ctx     context.Context
	network common.Network
	// selector is the use-upstream selector of a group tracker, "" for the
	// network-wide one; group is its lane label and groupKey its lane key.
	selector string
	group    string
	groupKey string
	window   int
	// backfill is the chain time the network-wide tracker holds above its
	// floor of window blocks (spec §8); 0 for group trackers.
	backfill time.Duration
	// laneHead reads the lane's published Head; nil when the network has none.
	laneHead func() common.EvmHead

	mb    mailbox
	state atomic.Pointer[feedState]
	trees atomic.Pointer[treeState]
	// txHeadAt is when the head last moved to a block with transactions,
	// in unix nanoseconds; 0 before one.
	txHeadAt atomic.Int64

	// held and receipts are read by any goroutine; only the tracker's
	// goroutine writes them. hashCache retains bounded immutable header
	// summaries across eviction, out-of-window drops, and async mailbox handoff.
	held            sync.Map // lowercase hash -> *chainHeader
	hashCache       *headerHashCache
	receipts        sync.Map // lowercase block hash -> *heldReceipts
	txIndex         sync.Map // lowercase tx hash -> lowercase block hash
	indexTxReceipts atomic.Bool
	receiptHub      atomic.Pointer[ReceiptMeshHub]
	// anchors are the finalized narrow anchors, read by any goroutine.
	// Integrity records them on the request path under anchorMu, never
	// through the mailbox, so a burst of them never grows it (spec §3);
	// anchorNumbers and anchorVotes are what anchorMu guards.
	anchors       sync.Map // int64 -> *anchorEntry
	anchorMu      sync.Mutex
	anchorNumbers []int64
	anchorVotes   map[int64][]anchorVote // the hashes vendors answered per anchor

	// revertedFinal holds the spans of blocks at or below Finalized a
	// followed majority branch reverted (moveOf), final or not, newest
	// last, at most maxRevertedFinal; any goroutine reads it.
	revertedFinal atomic.Pointer[[]heightSpan]
	// unlinkedPins are the pins a re-anchor left below the new tree, with
	// the finality they had on the path they were pinned on; only the
	// tracker's goroutine reads or writes them (moveOf, apply).
	unlinkedPins []unlinkedPin

	wantMu      sync.Mutex
	wants       map[uint64]indexer.ReadOpts
	wantID      uint64
	wantVersion atomic.Uint64 // moves on each MayMatch Want and release
	// deepFill counts open Resumable taps and Reads that wait on fill:
	// while any is, fill runs down to the window base, else it stops
	// reorgWindow blocks below the head.
	deepFill atomic.Int32
	// fillReads counts, by cursor hash, the Reads that wait on fill: fill
	// of a tree holding one runs past its reorgWindow cap (fillRoots).
	fillMu    sync.Mutex
	fillReads map[[32]byte]int

	reconfirmMu   sync.Mutex
	reconfirmedAt map[int64]time.Time

	// fetch runs every fetch of this tracker; one per network.
	fetch *fetchScheduler

	// taps counts the taps open on this tracker (Want), the follow tap
	// included.
	taps atomic.Int32

	// receiptsFailing is when every receipts and logs fetch since the last
	// success started failing, in unix nanoseconds; 0 after a success.
	receiptsFailing atomic.Int64
	// receiptsReadAt is when a client check last read receipts through
	// this tracker (receiptsByHash), in unix nanoseconds: the demand
	// that prefetches receipts at pin time for W after it (spec §11).
	receiptsReadAt atomic.Int64

	// Owned by the tracker's goroutine.
	// receiptsDown is when receipts sweeps, which ask every upstream, began
	// failing in a row; zero after a receipts answer is held. A block
	// leaves reorgWindow, and its job, sooner than LogsFallbackAfter on a
	// fast chain, so the fallback reads this clock as well as the job's.
	receiptsDown time.Time
	nodes        map[[32]byte]*node
	waiting      map[[32]byte][]*node // held roots by the parent hash they lack
	heights      map[uint64][]*node   // held headers per height, oldest first
	exts         map[*node]*extension // every held root: its walk or fill
	// nulls are the null rounds upstreams answered, for as long as the
	// window holds the heights around them (pruneNulls); gaps are the votes
	// whose held parent sits below the heights a probe asks (probeGap), by
	// the vote's hash; notGaps are the votes a probe found no gap of null
	// rounds under, by hash, with their number.
	nulls   nullRounds
	gaps    map[[32]byte][]trackerMsg
	notGaps map[[32]byte]uint64
	votes   map[string]*node // source upstream id -> its vote
	// finals is each upstream's newest finalized evidence (finalThrough).
	finals map[string]finalEvidence
	// rewindDue holds the voters without a fresh hash vote on the new pins
	// at the last move to a lower head: each is owed one rewind once a
	// fresh vote of its reaches the pins (spec §14).
	rewindDue map[string]bool
	pending   map[string]*node // source upstream id -> a vote its walk holds back
	// voteAt and pendingAt are the evidence times of votes and pending
	// votes: a poll's send time, a push's receive time (spec §6.4).
	voteAt         map[string]time.Time
	pendingAt      map[string]time.Time
	pendingHeld    map[string]bool
	headVoted      bool
	headReportedAt atomic.Int64
	settle         *settleState // §6 rule 5; nil until the first round
	pins           []*node      // root..head, parentHash-linked
	pendingMove    *move        // committed move awaiting publish/signalMove
	maxHeld        *chainHeader
	wakeAt         time.Time
	wake           *time.Timer
	// clock is the lane's block clock (spec §6.8): it fetches the next
	// block's head when no push brings it.
	clock headClock
	// credit is the clock's sights and hold waits as last published for
	// routing on other goroutines (HoldsLikely).
	credit atomic.Pointer[holdCredit]
	// arrivals is each source voter's highest number the network-wide
	// tracker took from it (observeDelays); tracker goroutine only.
	arrivals map[string]arrivalSeen
	// offShown is the clock offset last set on its gauge (exportOff).
	offShown float64
	// latestReadAt is when a request last read the lane's latest
	// (LatestRead), in unix nanoseconds: within W of it the clock runs.
	// lastFireAt is when the clock last sent a head or ahead fetch, in unix
	// nanoseconds, so LatestRead honors headClockMinInterval without creating
	// a premature idle edge.
	// edge, while set, is closed once the clock's first fetch after an
	// idle W answered.
	latestReadAt atomic.Int64
	lastFireAt   atomic.Int64
	edge         atomic.Pointer[chan struct{}]
	// readAhead is the highest block a read waits for above the view
	// (ReadAhead), so many reads of one block send the clock one message;
	// readAheadAt when such a read last came, unix nanoseconds, 0 once the
	// mark ended (readAheadStale).
	readAhead   atomic.Uint64
	readAheadAt atomic.Int64
	// reached is, for a group tracker, when its view's Head first reached
	// each of its recent numbers, ascending, at most window steps: a lane
	// tap's block is deliverable from then (ReachedAt). reachedMu guards it.
	reachedMu sync.Mutex
	reached   []clockSight
	// voters is the lane's voter set as the network's intake last read it,
	// before the batch being handled.
	voters HashVoters
	// vendors is voters.Vendors, published for readers on other
	// goroutines: fetch answer checks, suspension, logs subscribes.
	vendors atomic.Pointer[Vendors]
	// offPins is, per voter whose vote left the pinned branch, when the
	// tracker first polled it for its head; demoted are those still off W
	// after that first poll, sorted, as last handed to the network (spec
	// §6.3 minority fork). Network-wide only.
	offPins map[string]time.Time
	// refreshedAt is, per voter whose vote is off the pins, the fork point
	// its refresh ran for (spec §6.3); every tracker keeps it.
	refreshedAt map[string]string
	// retryAt is, per settle round key, when a round over it may run again
	// after one that did not decide.
	retryAt map[string]time.Time
	// settleTaken is, per upstream, the At of the last settle answer taken
	// from it: its next settle Ask passes it as after (spec §6.8), so a
	// retry never takes the round before's answer.
	settleTaken map[string]time.Time
	demoted     []string
	forkAt      time.Time
	// forked is, per voter whose vote is off the pins, the highest number
	// it shares with the pins: its newest pinned ancestor's, or, for a
	// branch whose parent is not held, the height below its root. Last
	// handed to the network: it holds no pinned block above it, so routing
	// never sends it a read of one first (spec §6.1). Network-wide only.
	forked map[string]int64
	// sampled is the view Head last fed to the block time.
	sampled *chainHeader

	receiptsOrder []receiptsEntry
	jobs          map[[32]byte]*receiptsJob // receipts fetches by block hash
	// needs caches feedNeeds per block while the registry (needsVersion)
	// and the bloom skip (needsTrusted) stay; needsWants is that registry.
	needs        map[[32]byte]bool
	needsWants   []func([]byte) bool
	needsVersion uint64
	needsTrusted bool
	// receiptsDirty: the pins, a job or held receipts changed since the
	// receipts were last planned.
	receiptsDirty bool
	// prefetchAbove is the head while no client check demands receipts:
	// demand prefetches only the pins above it, pinned since it began.
	prefetchAbove uint64
	// probe is armed while receipts fail: the outage's head-block fetches.
	probe *time.Timer
	// panics counts, per panicSlot, the panics since a message of that slot
	// was last handled cleanly (handleBatch).
	panics [panicSlots]int
	stack  []*node // walkTree's scratch
	// spine is the head pin's ancestors, followed from update to update
	// (countVotes); spineTop and forkScratch are pick's scratch.
	spine       spine
	spineTop    []*node
	forkScratch []int
	// forks are the held headers with two children or more: a null round
	// lets those children sit at different heights, so no height shows
	// the fork.
	forks map[*node]struct{}
	// odd are the held headers whose timestamp is 0 or older than their
	// parent's (markOdd).
	odd map[*node]struct{}
	// pinRun is the array published pins share (pinHeaders).
	pinRun pinRun
	// badLink is the pin of the bad parentHash link published last
	// (published); nil while the pins are linked.
	badLink *chainHeader
	// treesDirty: a header was held or dropped, or a walk or fill ended,
	// since trees was last published.
	treesDirty bool
	// served: history serves the tracker (spec §6.5 rule 1), read once per
	// batch (readServed).
	served bool
	// headerVerified stands in for the network's headerVerified on a
	// tracker no registry holds (headersVerified).
	headerVerified atomic.Bool
}

type receiptsEntry struct {
	key      string
	number   int64 // -1 when the receipts name none
	txHashes []string
}

type node struct {
	h        *chainHeader
	parent   *node
	children []*node
}

func (n *node) blockNumber() uint64        { return n.h.number }
func (h *chainHeader) blockNumber() uint64 { return h.number }

// numbered is a held header or its node, by block number.
type numbered interface{ blockNumber() uint64 }

// position is the one conversion of a block number to its place in run,
// headers in ascending order whose numbers skip only null rounds (spec
// §6.5): the index of the first at or above n, and whether it is n. A run
// without null rounds, the usual one, answers in O(1); one with, by
// binary search.
func position[T numbered](run []T, n uint64) (int, bool) {
	if len(run) == 0 || n <= run[0].blockNumber() {
		return 0, len(run) > 0 && run[0].blockNumber() == n
	}
	if n > run[len(run)-1].blockNumber() {
		return len(run), false
	}
	if d := n - run[0].blockNumber(); d < uint64(len(run)) && run[d].blockNumber() == n {
		return int(d), true
	}
	return slices.BinarySearchFunc(run, n, func(e T, n uint64) int { return cmp.Compare(e.blockNumber(), n) })
}

// nullRounds are the heights an upstream answered are null rounds, with no
// block (spec §6.5 rule 1), ascending. A slice once published is never
// written: the tracker replaces it on each change.
type nullRounds []uint64

func (nr nullRounds) has(n uint64) bool {
	_, ok := slices.BinarySearch(nr, n)
	return ok
}

// below is the height under n that is no known null round: the number of
// n's parent when every height between them is one.
func (nr nullRounds) below(n uint64) uint64 {
	for n--; n > 0 && nr.has(n); n-- {
	}
	return n
}

// links reports whether p may be h's parent by number: one below it, or
// lower with every height strictly between a null round. p's own height
// never matters: a null round one fork's node answered does not stop the
// block another branch holds there. Without that evidence a header naming
// a held parent under a number further up stays out (§19 U12).
func (nr nullRounds) links(p, h *chainHeader) bool {
	if p.number >= h.number {
		return false
	}
	lo, _ := slices.BinarySearch(nr, p.number+1)
	hi, _ := slices.BinarySearch(nr, h.number)
	return uint64(hi-lo) == h.number-p.number-1
}

// with is nr with n.
func (nr nullRounds) with(n uint64) nullRounds {
	i, ok := slices.BinarySearch(nr, n)
	if ok {
		return nr
	}
	return slices.Insert(slices.Clip(nr), i, n)
}

// from is nr without the heights below lo.
func (nr nullRounds) from(lo uint64) nullRounds {
	i, _ := slices.BinarySearch(nr, lo)
	return nr[i:]
}

// feedState is what the tracker publishes after each change, as one
// pointer: the pins and the lane's view on them, {Head, Firm} (spec §6.5).
// HTTP reads and every tap read one state, so they never see two views.
// Readers never take a lock the tracker waits on.
type feedState struct {
	base uint64 // number of pins[0]
	pins []*chainHeader
	// view is the index in pins of the view's Head; -1 none.
	view int
	// firm is the view's Firm: the highest block at or below Head that q
	// voters hold; 0 while unknown.
	firm    uint64
	changed chan struct{}  // closed once a newer state is published
	logs    indexer.Cursor // the logs head (spec §1)
	// nulls are the tracker's null rounds when it published the state.
	nulls nullRounds
	// backing is the pins' count of votes, for ReconfirmPin, tap start
	// and the gRPC stall rule.
	backing *pinBacking
}

func (s *feedState) head() *chainHeader {
	if len(s.pins) == 0 {
		return nil
	}
	return s.pins[len(s.pins)-1]
}

// viewHead is the view's Head (spec §6.5), nil while no pin is.
func (s *feedState) viewHead() *chainHeader {
	if s.view < 0 || s.view >= len(s.pins) {
		return nil
	}
	return s.pins[s.view]
}

// parentOf is the cursor of the pin at index i's parent: the pin below it,
// or under the lowest pin the height below it that is no known null
// round, so a cursor names the parent's real number.
func (s *feedState) parentOf(i int) indexer.Cursor {
	if i > 0 {
		return s.pins[i-1].cursor()
	}
	return indexer.Cursor{Number: s.nulls.below(s.pins[0].number), Hash: s.pins[0].parentHash}
}

func (s *feedState) pinAt(n uint64) *chainHeader {
	if i, ok := position(s.pins, n); ok {
		return s.pins[i]
	}
	return nil
}

// pinByHash returns the pinned header whose full 32-byte hash equals want, or nil.
func (s *feedState) pinByHash(want [32]byte) *chainHeader {
	for i := len(s.pins) - 1; i >= 0; i-- {
		if s.pins[i].hash == want {
			return s.pins[i]
		}
	}
	return nil
}

// pinned is c's header while c is pinned.
func (s *feedState) pinned(c indexer.Cursor) *chainHeader {
	if h := s.pinAt(c.Number); h != nil && h.hash == c.Hash {
		return h
	}
	return nil
}

// treeState is what a Read whose cursor is outside the pins waits on: the
// roots whose walk or fill ended for good without joining another tree,
// and the root of the pins' tree, computed over state. The tracker
// publishes it after each message that held or dropped a header, ended an
// extension or moved the pins.
type treeState struct {
	state   *feedState
	ended   map[[32]byte]struct{}
	pinRoot *chainHeader  // nil while nothing is pinned
	changed chan struct{} // closed once a newer state is published
}

// pinsMayJoin reports whether the pins' fill still runs above root's
// height, so it may yet join root's tree.
func (tr *treeState) pinsMayJoin(root *chainHeader) bool {
	if tr.pinRoot == nil {
		return false
	}
	_, ended := tr.ended[tr.pinRoot.hash]
	return !ended && tr.pinRoot.number > root.number
}

type voteKind uint8

const (
	voteNone   voteKind = iota // a client or integrity answer
	voteSource                 // a source header that passed intake
)

type msgKind uint8

const (
	msgHeader  msgKind = iota // a source vote or a client answer
	msgFetched                // a tracker fetch's answer; never shed
	msgReceipts
	msgTick
	msgSync
	msgCall   // a tracker-owned fetch ended: fn runs on the tracker
	msgSettle // ReconfirmPin asks for a settle; settled gets its outcome
	msgFinal  // a voter's finalized evidence
	msgKinds
)

type trackerMsg struct {
	kind     msgKind
	upstream string
	vote     voteKind
	raw      json.RawMessage
	hdr      *chainHeader // set when the sender already parsed raw
	at       time.Time    // a source vote's evidence time
	via      HeaderKind   // how a source vote came: a poll's, a push's, the cache's
	recv     time.Time    // when a source header reached this instance, before the mailbox
	held     *heldReceipts
	done     chan struct{}
	fn       func()
	settled  chan settleOutcome
	number   int64 // the height a msgSettle re-checks
	final    finalEvidence
}

// finalEvidence is one upstream's finalized evidence on this instance,
// never shared (spec §6.5): the header its finalized poll answered, or,
// for an upstream without a finalized tag, its derived finalized number,
// which names no hash.
type finalEvidence struct {
	number  uint64
	hash    [32]byte
	derived bool
}

type anchor struct {
	number int64
	hash   string
	vendor string
}

// anchorVote is one hash vendors answered for an anchor's number.
type anchorVote struct {
	hash    string
	vendors []string
}

// anchorEntry is what HashAt serves for a finalized number below the
// window: the hash the most vendors answered, the first on a tie; agreed
// while 2 or more vendors answered it and no other hash as many.
type anchorEntry struct {
	hash   string
	agreed bool
}

// mailbox never blocks a sender. It sheds only client answers and source
// headers: when they fill it, answers drop first, then each source keeps
// only its newest header. Fetch results and receipts never drop; at most
// one tick waits.
type mailbox struct {
	mu    sync.Mutex
	queue []trackerMsg
	shed  int // sheddable messages queued
	tick  bool
	wake  chan struct{}
}

func sheddable(msg trackerMsg) bool {
	return msg.kind == msgHeader
}

func (m *mailbox) put(msg trackerMsg) {
	m.mu.Lock()
	switch {
	case msg.kind == msgTick:
		if m.tick {
			m.mu.Unlock()
			return
		}
		m.tick = true
	case sheddable(msg):
		if m.shed >= mailboxHeaderCap {
			m.shedLocked()
		}
		if m.shed >= mailboxHeaderCap && msg.vote == voteNone {
			m.mu.Unlock()
			return
		}
		m.shed++
	}
	m.queue = append(m.queue, msg)
	m.mu.Unlock()
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// shedLocked drops queued client answers, then, while still full, every
// source header a newer one of the same source supersedes.
func (m *mailbox) shedLocked() {
	kept := m.queue[:0]
	for _, msg := range m.queue {
		if sheddable(msg) && msg.vote == voteNone {
			m.shed--
			continue
		}
		kept = append(kept, msg)
	}
	m.queue = kept
	if m.shed < mailboxHeaderCap {
		return
	}
	newest := make(map[string]bool)
	superseded := make([]bool, len(m.queue))
	for i := len(m.queue) - 1; i >= 0; i-- {
		if msg := m.queue[i]; sheddable(msg) {
			superseded[i] = newest[msg.upstream]
			newest[msg.upstream] = true
		}
	}
	kept = m.queue[:0]
	for i, msg := range m.queue {
		if superseded[i] {
			m.shed--
			continue
		}
		kept = append(kept, msg)
	}
	m.queue = kept
}

func (m *mailbox) take() []trackerMsg {
	m.mu.Lock()
	defer m.mu.Unlock()
	q := m.queue
	m.queue, m.shed, m.tick = nil, 0, false
	return q
}

func newChainTracker(ctx context.Context, n common.Network, window int, backfill time.Duration, selector, groupKey, group string, laneHead func() common.EvmHead, fetch *fetchScheduler) *ChainTracker {
	var hc *headerHashCache
	if fetch != nil {
		hc = &fetch.hashCache
	} else {
		hc = &headerHashCache{}
	}
	t := &ChainTracker{
		ctx:           ctx,
		network:       n,
		selector:      selector,
		group:         group,
		groupKey:      groupKey,
		window:        window,
		backfill:      backfill,
		fetch:         fetch,
		hashCache:     hc,
		mb:            mailbox{wake: make(chan struct{}, 1)},
		wants:         make(map[uint64]indexer.ReadOpts),
		reconfirmedAt: make(map[int64]time.Time),
	}
	t.laneHead = laneHead
	t.clear()
	s := &feedState{view: -1, changed: make(chan struct{}), backing: &pinBacking{}}
	t.state.Store(s)
	t.trees.Store(&treeState{state: s, changed: make(chan struct{})})
	fetch.bg.Go(func() { t.run(ctx) })
	return t
}

// Wait waits, once the network's ctx ended, until no goroutine of the
// network's trackers and their fetches runs.
func (t *ChainTracker) Wait() {
	t.fetch.bg.Wait()
}

// clear empties the tracker's own state.
func (t *ChainTracker) clear() {
	t.nodes = make(map[[32]byte]*node)
	t.waiting = make(map[[32]byte][]*node)
	t.notGaps = make(map[[32]byte]uint64)
	t.heights, t.forks = make(map[uint64][]*node), make(map[*node]struct{})
	t.odd = make(map[*node]struct{})
	t.spine.cut(t.spine.len() - 1)
	t.pinRun, t.badLink = pinRun{}, nil
	t.exts = make(map[*node]*extension)
	t.nulls, t.gaps = nil, make(map[[32]byte][]trackerMsg)
	t.votes = make(map[string]*node)
	t.finals = make(map[string]finalEvidence)
	t.rewindDue = nil
	t.pending = make(map[string]*node)
	t.voteAt = make(map[string]time.Time)
	t.pendingAt = make(map[string]time.Time)
	t.pendingHeld = make(map[string]bool)
	t.headVoted = false
	t.arrivals = make(map[string]arrivalSeen)
	t.clock.reset()
	t.lastFireAt.Store(0)
	t.readAhead.Store(0)
	t.readAheadAt.Store(0)
	t.settle = nil
	t.pins, t.pendingMove, t.maxHeld = nil, nil, nil
	t.offPins = make(map[string]time.Time)
	t.refreshedAt = make(map[string]string)
	t.retryAt = make(map[string]time.Time)
	t.settleTaken = make(map[string]time.Time)
	t.treesDirty = true
	for _, j := range t.jobs {
		t.endJob(j, nil)
	}
	t.jobs = make(map[[32]byte]*receiptsJob)
	t.needs = make(map[[32]byte]bool)
	t.receiptsDirty = true
}

// Observe is the tracker's only input of headers. vote is true for a source
// header that passed intake; client and integrity answers never vote. An
// answer is a block: a hash the tracker holds is skipped (the first held
// wins), and only its header is held, never its body, in bytes of its own.
func (t *ChainTracker) Observe(upstreamId string, raw json.RawMessage, vote bool) {
	if vote {
		t.mb.put(trackerMsg{kind: msgHeader, upstream: upstreamId, vote: voteSource, raw: raw, at: time.Now()})
		return
	}
	if hash, err := sonic.GetFromString(util.B2Str(raw), "hash"); err == nil {
		if s, err := hash.String(); err == nil {
			if _, held := t.HeldNumber(s); held {
				return
			}
		}
	}
	header, err := headerOf(raw)
	if err != nil {
		return
	}
	if h, err := parseChainHeader(header); err == nil {
		t.observeAnswer(upstreamId, h)
	}
}

// VotersChanged makes the tracker read its voters again: the policy's
// eligible set, a bench or a hash vote moved.
func (t *ChainTracker) VotersChanged() {
	t.mb.put(trackerMsg{kind: msgTick})
}

// observeAnswer queues a client or integrity answer, unless it lies
// outside the window of the published head, where the tracker would drop
// it: a backfill of old blocks never grows the mailbox (spec §3).
func (t *ChainTracker) observeAnswer(upstreamId string, h *chainHeader) {
	if head := t.state.Load().head(); head != nil && !t.within(head, h) {
		t.cacheHeader(h)
		return
	}
	t.mb.put(trackerMsg{kind: msgHeader, upstream: upstreamId, vote: voteNone, hdr: h})
}

// observeSource is Observe for a source header intake already parsed,
// with its evidence time and how it came. The network-wide tracker also
// takes its receipt time, for its arrival delays (observeDelays).
func (t *ChainTracker) observeSource(upstreamId string, h *chainHeader, at time.Time, via HeaderKind) {
	msg := trackerMsg{kind: msgHeader, upstream: upstreamId, vote: voteSource, hdr: h, at: at, via: via}
	if t.selector == "" {
		msg.recv = time.Now()
	}
	t.mb.put(msg)
}

// observeFinal takes upstreamId's finalized evidence (finalThrough).
func (t *ChainTracker) observeFinal(upstreamId string, ev finalEvidence) {
	t.mb.put(trackerMsg{kind: msgFinal, upstream: upstreamId, final: ev})
}

func (t *ChainTracker) observeFetched(upstreamId string, h *chainHeader) {
	t.mb.put(trackerMsg{kind: msgFetched, upstream: upstreamId, vote: voteNone, hdr: h})
}

// Sync waits until the tracker handled every message sent before it, or
// ctx ends.
func (t *ChainTracker) Sync(ctx context.Context) {
	done := make(chan struct{})
	t.mb.put(trackerMsg{kind: msgSync, done: done})
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (t *ChainTracker) run(ctx context.Context) {
	defer func() {
		if t.wake != nil {
			t.wake.Stop()
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.mb.wake:
		}
		t.handleBatch(t.mb.take())
	}
}

// handleBatch applies one batch the mailbox gave (spec §3): it reads the
// voters once, applies every message but the client answers in order, then
// the answers, so a burst of answers delays a vote by at most one batch;
// then it moves walks, fill, settles and asks on once, and only then ends
// the syncs. The messages and each step of update recover on their own: a
// panicking message is dropped, and a panic in it, or in a step of update,
// counts in the panicSlot of each message of the batch it touched. 3
// panics in one panicSlot, with no message of that slot handled cleanly
// between them, reset the tracker to empty: other kinds come between any
// two of one kind, so a state that breaks only source votes, or only fetch
// answers, still resets, while one vendor's bad header among clean ones
// never does.
func (t *ChainTracker) handleBatch(batch []trackerMsg) {
	defer func() {
		for _, msg := range batch {
			if msg.done != nil {
				close(msg.done)
			}
		}
	}()
	updates := slices.ContainsFunc(batch, func(msg trackerMsg) bool { return msg.kind != msgSync })
	var batchStart time.Time
	if updates {
		batchStart = time.Now()
		t.readVoters()
		t.readServed()
	}
	var failed []int
	for _, answers := range []bool{false, true} {
		for i, msg := range batch {
			if isAnswer(msg) != answers {
				continue
			}
			if !t.guard("message", func() { t.receive(msg) }, func() { t.dropped(msg) }) {
				failed = append(failed, i)
			}
		}
	}
	updated := !updates || t.update(batchStart)
	for i, msg := range batch {
		slot := panicSlot(msg)
		if !slices.Contains(failed, i) && (updated || msg.kind == msgSync) {
			t.panics[slot] = 0
			continue
		}
		t.panics[slot]++
		if t.panics[slot] >= trackerPanicsToReset {
			t.panics = [panicSlots]int{}
			t.reset()
			telemetry.CounterHandle(telemetry.MetricChainTrackerResetTotal, t.projectId(), t.networkLabel()).Inc()
			t.transition(zerolog.ErrorLevel, "reset").Int("panics", trackerPanicsToReset).Int("slot", slot).
				Msg("chain tracker reset to empty after panics in a row")
		}
	}
}

// isAnswer: msg is a client or integrity answer, which a batch applies
// after every other message.
func isAnswer(msg trackerMsg) bool {
	return msg.kind == msgHeader && msg.vote == voteNone
}

// dropped is what a message that panicked leaves: a source header counts
// as malformed for its sender, and a settle request is answered.
func (t *ChainTracker) dropped(msg trackerMsg) {
	if msg.kind == msgHeader && msg.vote == voteSource {
		telemetry.CounterHandle(telemetry.MetricChainTrackerSourceHeadsTotal,
			t.projectId(), t.networkLabel(), msg.upstream, "malformed").Inc()
	}
	if msg.settled != nil {
		report(msg.settled, settleUnanswered)
	}
}

// panicSlots is one run per message kind, plus source votes apart from
// the client answers that share their kind.
const panicSlots = int(msgKinds) + 1

// panicSlot is the run a message's panics count in.
func panicSlot(msg trackerMsg) int {
	if msg.kind == msgHeader && msg.vote == voteSource {
		return int(msgKinds)
	}
	return int(msg.kind)
}

func (t *ChainTracker) receive(msg trackerMsg) {
	if hook := TrackerMessageHook.Load(); hook != nil {
		var cur *indexer.Cursor
		if msg.hdr != nil {
			c := msg.hdr.cursor()
			cur = &c
		} else if msg.raw != nil {
			if c, err := ParseHeader(msg.raw); err == nil {
				cur = &c
			}
		}
		(*hook)(t, msg.upstream, cur, msg.kind == msgHeader && msg.vote == voteSource)
	}
	switch msg.kind {
	case msgHeader, msgFetched:
		t.handleHeader(msg)
	case msgReceipts:
		t.holdReceipts(msg.held, msg.upstream)
	case msgCall:
		msg.fn()
	case msgSettle:
		t.requestSettle(msg.settled, msg.number)
	case msgFinal:
		if cur, ok := t.finals[msg.upstream]; !ok || msg.final.number >= cur.number {
			t.finals[msg.upstream] = msg.final
		}
	case msgTick, msgSync:
	}
}

// guard runs one step and reports whether it ended without a panic. A
// panic is counted and logged, onPanic runs, and a settle that ended in
// the step still answers its waiters.
func (t *ChainTracker) guard(step string, fn func(), onPanic func()) (ok bool) {
	defer func() {
		rec := recover()
		if rec == nil {
			return
		}
		telemetry.MetricUnexpectedPanicTotal.WithLabelValues(
			"chain-tracker",
			fmt.Sprintf("project:%s network:%s group:%s", t.projectId(), t.networkLabel(), t.group),
			common.ErrorFingerprint(rec),
		).Inc()
		t.network.Logger().Error().Interface("panic", rec).Str("stack", string(debug.Stack())).
			Str("network", t.networkLabel()).Str("group", t.group).Str("step", step).Msg("chain tracker step panicked")
		if onPanic != nil {
			onPanic()
		}
		if s := t.settle; s != nil && !s.inflight {
			s.notify(settleUnanswered)
		}
	}()
	fn()
	return true
}

// update runs after every batch: walks that nothing waits on end, votes
// whose walks ended move (rule 3), a settle whose answers are in ends
// (rule 5), the pins follow the votes (rule 4), a vote off the pins is
// refreshed before its voter is polled (§6.3), roots extend (rules 1, 2),
// the view is published, the block clock fires or schedules its next
// fetch (§6.8), the next deadline is armed and the trees are published
// for Reads outside the pins.
func (t *ChainTracker) update(batchStart time.Time) bool {
	ok := t.guard("choose", func() {
		t.moveVotes()
		if s := t.settle; s != nil && s.inflight && (s.out == 0 && !t.anyWalking(s.answers) || !time.Now().Before(s.ends)) {
			t.endSettle(s)
		} else {
			t.choose()
		}
		t.rewindLate()
	}, nil)
	ok = t.guard("forks", t.trackForks, nil) && ok
	ok = t.guard("fill", t.extendRoots, nil) && ok
	ok = t.guard("send", t.gateSend, nil) && ok
	ok = t.guard("clock", t.runClock, nil) && ok
	ok = t.guard("trees", t.publishTrees, nil) && ok
	ok = t.guard("receipts", t.planReceipts, nil) && ok
	return t.guard("wake", func() { t.rearm(batchStart) }, nil) && ok
}

// publishTrees publishes the roots whose extension ended for good, once a
// header was held or dropped, an extension ended or the pins moved. A
// capped tree has not ended: a Read in it lifts the cap (spec §10.1). A
// tracker that cannot fetch extends no root. A tracker that no history
// serves has ended none: the tap a Read belongs to starts its fill, and
// the Read may come before the tracker heard of the tap.
func (t *ChainTracker) publishTrees() {
	pub := t.state.Load()
	if !t.treesDirty && t.trees.Load().state == pub {
		return
	}
	t.treesDirty = false
	pinRoot := t.pinRoot()
	s := &treeState{state: pub, ended: make(map[[32]byte]struct{}), changed: make(chan struct{})}
	if pinRoot != nil {
		s.pinRoot = pinRoot.h
	}
	for r, e := range t.exts {
		if e.atBase || !t.canFetch() {
			s.ended[r.h.hash] = struct{}{}
		}
	}
	close(t.trees.Swap(s).changed)
}

func (t *ChainTracker) handleHeader(msg trackerMsg) {
	h := msg.hdr
	if h == nil {
		var err error
		if h, err = parseChainHeader(msg.raw); err != nil {
			return
		}
	}
	// A source header from a non-voter (syncing, benched, outside the
	// lane) is no vote (spec §6.2, #202): holding it would walk or fill
	// the heights only it has, by number, from it.
	if msg.vote == voteSource && !t.counts(msg.upstream) && !slices.Contains(t.voters.Voters, msg.upstream) {
		return
	}
	// A block hash commits to its number, so a header naming a held hash,
	// or a held parent, under another number does not hash to what it
	// names: the held header stands. Held, it would take the real block's
	// place, and the chain would no longer link through it (a node that
	// reports its tip's header under a number far ahead, §19 U12). Only
	// null rounds between them let a parent sit lower; a vote's sender is
	// asked the heights not known to be (probeGap).
	if p := t.nodes[h.parentHash]; p != nil && !t.nulls.links(p.h, h) {
		if msg.vote == voteSource {
			msg.hdr = h
			t.probeGap(msg, p.h)
		}
		return
	}
	nd := t.nodes[h.hash]
	if nd != nil && nd.h.number != h.number {
		return
	}
	// A header verifies when any held copy of its hash does; record the exact
	// copy whose hash recomputed so verified field checks (such as saysEmpty)
	// read that authentic copy rather than an earlier unverified copy's fields.
	// Also upgrade a verified copy that arrived without transactions (e.g. from
	// eth_subscribe("newHeads")) once a locally fetched verified copy carrying
	// RawTransactions arrives for the same block hash.
	if nd != nil && nd.h != h && !bytes.Equal(nd.h.raw, h.raw) {
		cur := nd.h.verifiedCopy.Load()
		needsVerify := !nd.h.verified.Load()
		needsTxs := cur != nil && cur.parsed != nil && len(cur.parsed.RawTransactions) == 0 &&
			h.parsed != nil && len(h.parsed.RawTransactions) > 0
		if needsVerify || needsTxs {
			if h.verify(t.chainID()); h.verified.Load() {
				nd.h.verifiedCopy.Store(h)
				nd.h.verified.Store(true)
				t.headersVerified().Store(true)
			}
		}
	}
	if nd == nil {
		// Rule 1: every vote is held. Answers are held only inside the
		// window, and never walk. Cache an out-of-window answer summary so
		// repeated blockHash lookups do not re-fetch eth_getBlockByHash.
		if msg.vote == voteNone && !t.inWindow(h) {
			t.cacheHeader(h)
			return
		}
		nd = t.hold(h)
	}
	// The block clock's phase: the first local sight of each new number,
	// by a vote on any channel. A pushing voter that reports often (within
	// a block) and newly reaches a number another channel brought first
	// lags by the gap; a fetch lags as headClock.answered says. A held
	// block says only that its voter holds it, not that it lacked the
	// next. A client's or integrity's answer is no sight: it moved the top
	// while the view stood, so the proof of that block (Proven) was spent
	// and Latest waited for the ladder.
	now := time.Now()
	from := msg.at
	if from.IsZero() {
		from = now
	}
	if msg.vote == voteSource {
		switch {
		case msg.via == HeaderHeld:
		case !msg.via.pushed():
			t.clock.answered(msg.upstream, h.number, msg.at)
		default:
			if prev := t.votes[msg.upstream]; t.alive(prev) && prev.h.number < h.number && now.Sub(t.voteAt[msg.upstream]) <= t.BlockTime() {
				if seen := t.clock.sightOf(h.number); h.number <= t.clock.top() && !seen.IsZero() {
					t.clock.bound(msg.upstream, now.Sub(seen), true)
				}
			}
		}
		if h.number > t.clock.top() {
			t.clock.bound(msg.upstream, 0, true)
		}
	}
	if t.selector == "" && h.timestamp > 0 {
		t.observeDelays(msg, h)
	}
	if msg.vote != voteSource {
		if len(t.pins) == 0 {
			t.evict()
		}
		return
	}
	t.clock.saw(h.number, now, from, msg.via, t.sampledBlockTime(), h.timestamp)
	t.exportOff()
	// Rule 1: a vote whose tree does not reach the pins walks down to them
	// when the tracker walks. Without history, a vote off the pins' tree
	// that does not walk is a root at once, and it replaces the older
	// trees. Votes earlier in the batch move first, as an update after each
	// message would move them, so another voter's vote that left an old
	// tree no longer keeps it.
	t.walkFrom(nd, msg.upstream)
	if !t.served && t.counts(msg.upstream) && t.rootOf(nd) != t.pinRoot() && !t.walking(nd) {
		t.moveVotes()
		t.replaceOlder(nd, msg.upstream)
	}
	// Rule 3: the vote moves once its walk ends; until then the previous
	// one stays.
	t.pending[msg.upstream], t.pendingAt[msg.upstream] = nd, msg.at
	t.pendingHeld[msg.upstream] = msg.via == HeaderHeld
}

// moveVotes ends the walks nothing waits on and moves the votes whose walks
// ended (rule 3).
func (t *ChainTracker) moveVotes() {
	t.endWalks()
	t.promote()
}

// promote moves each pending vote whose walk ended. An ancestor of the
// current vote does not move it back.
func (t *ChainTracker) promote() {
	for u, nd := range t.pending {
		if !t.alive(nd) {
			delete(t.pending, u)
			delete(t.pendingAt, u)
			delete(t.pendingHeld, u)
			continue
		}
		if t.walking(nd) {
			continue
		}
		at := t.pendingAt[u]
		held := t.pendingHeld[u]
		delete(t.pending, u)
		delete(t.pendingAt, u)
		delete(t.pendingHeld, u)
		if !held {
			t.headVoted = true
		}
		switch cur := t.votes[u]; {
		case cur == nd:
			t.voteAt[u] = maxTime(t.voteAt[u], at)
		case cur == nil || !t.alive(cur) || !isAncestor(nd, cur):
			t.votes[u], t.voteAt[u] = nd, at
		}
	}
}

// alive reports whether n is still held.
func (t *ChainTracker) alive(n *node) bool {
	return n != nil && t.nodes[n.h.hash] == n
}

// head is the highest pin, nil while nothing is pinned.
func (t *ChainTracker) head() *chainHeader {
	if len(t.pins) == 0 {
		return nil
	}
	return t.pins[len(t.pins)-1].h
}

// holds is the window (spec §8) below ref: at least reorgWindow blocks,
// and for the network-wide tracker every header whose timestamp is within
// maxBackfill of ref's. A header without a timestamp gets the floor only.
func (t *ChainTracker) holds(ref, h *chainHeader) bool {
	return h.number+uint64(t.window) >= ref.number || t.backfills(ref, h)
}

// backfills reports whether h's timestamp lies within maxBackfill at or
// below ref's, on the network-wide tracker.
func (t *ChainTracker) backfills(ref, h *chainHeader) bool {
	return t.backfill > 0 && h.timestamp > 0 && ref.timestamp >= h.timestamp &&
		time.Duration(ref.timestamp-h.timestamp)*time.Second <= t.backfill
}

// inWindow reports whether an answer lies inside the window below the head
// and at most reorgWindow blocks above it. Without pins every header is.
func (t *ChainTracker) inWindow(h *chainHeader) bool {
	head := t.head()
	return head == nil || t.within(head, h)
}

// within reports whether h lies inside the window below head and at most
// reorgWindow blocks above it.
func (t *ChainTracker) within(head, h *chainHeader) bool {
	return t.holds(head, h) && h.number <= head.number+uint64(t.window)
}

// farAhead is rule 1's exception: a vote more than maxBackfill after the
// head by header time (reorgWindow blocks for a group tracker, or headers
// without time) becomes a root at once.
func (t *ChainTracker) farAhead(h *chainHeader) bool {
	head := t.head()
	if head == nil {
		return false
	}
	if t.backfill > 0 && h.timestamp > 0 && head.timestamp > 0 {
		return h.timestamp > head.timestamp && time.Duration(h.timestamp-head.timestamp)*time.Second > t.backfill
	}
	return h.number > head.number+uint64(t.window)
}

// HashVoters is what the network's intake says of one lane's voters (spec
// §6.2, §6.5), read once per batch of tracker messages.
type HashVoters struct {
	// Voters are the lane's voters in selection order; settles and the
	// block clock go to them.
	Voters []string
	// Others are the lane's eligible upstreams that are no voters, in
	// selection order: a tie's settle Asks them after the voters.
	Others []string
	// Hash are the hash voters: voters whose hash age is at most W. Need
	// is q.Of(len(Hash)).
	Hash []string
	Need int
	// Holders is the q-th highest block the lane's number voters hold by
	// their shared counters or this instance's answers from them (spec
	// §6.5 Firm); 0 while unknown.
	Holders int64
	// Guarantee is the lowest majority holder number of the lane's
	// guarantee subsets (servedTip.guaranteedFor, guaranteedMethods), which
	// the view's Head never passes; 0 while none constrains it.
	Guarantee int64
	// Capping are the guarantee subsets' number voters at or below
	// Guarantee: only their newer heads raise it, so the block clock
	// fetches one of them each block the cap holds the Head back.
	Capping []string
	// Vendors is the network's vendor table (meetsEvidence); nil when
	// intake published none.
	Vendors *Vendors
	// Next is when the soonest hash voter's hash age passes W; zero while
	// none will without a new vote.
	Next time.Time
	// all: no intake reads the voters, so every vote counts and one backs
	// a pin.
	all bool
}

// readVoters reads the lane's voters from the network's intake; a network
// without intake counts every vote. A panic in the read keeps the last set.
// A change of the network-wide hash voters tells the network, whose
// reconciler rechecks the topics (spec §5.2).
func (t *ChainTracker) readVoters() {
	n, ok := t.network.(interface {
		EvmHashVoters(selector string, w time.Duration) HashVoters
	})
	if !ok {
		// Without intake the vendors are unknown: no vote alone is evidence
		// enough for PinFresh, which then needs a settle.
		t.voters = HashVoters{Need: 1, all: true}
		return
	}
	old := t.voters.Hash
	t.callNetwork("voters", func() { t.voters = n.EvmHashVoters(t.selector, t.W()) })
	if t.voters.Vendors != nil {
		t.vendors.Store(t.voters.Vendors)
	}
	if t.selector != "" || slices.Equal(old, t.voters.Hash) {
		return
	}
	t.transition(zerolog.InfoLevel, "hash_voters").Strs("from", old).Strs("to", t.voters.Hash).Int("need", t.voters.Need).
		Msg("chain tracker hash voters changed")
	if c, ok := t.network.(interface{ EvmHashVotersChanged() }); ok {
		t.callNetwork("hash-voters-changed", c.EvmHashVotersChanged)
	}
}

// counts reports whether upstreamId's vote counts in this tracker: it is a
// hash voter of the lane.
func (t *ChainTracker) counts(upstreamId string) bool {
	return t.voters.all || slices.Contains(t.voters.Hash, upstreamId)
}

// vendorTable is the network's vendor table as the tracker last read it;
// any goroutine may read it.
func (t *ChainTracker) vendorTable() *Vendors {
	if v := t.vendors.Load(); v != nil {
		return v
	}
	return noVendors
}

// trackForks is spec §6.3's minority fork. A vote off the pins first
// refreshes the votes behind the pins (refreshed): a vote from before a
// reorg is no evidence of a fork, as a healthy upstream answers on the new
// branch. Only if the pins still hold after those answers does the
// network-wide tracker poll the off voter, at once and again each W while
// its vote stays off: a fork Ask at once at the block time, then at W,
// whose pace keeps it to one fetch per W. A voter still off W after the
// first poll loses its number vote and goes last in routing, until its
// vote is on the branch again. The network reads the demoted set; forkAt
// is the next poll or demotion. Routing reads, at once, each off voter's
// newest pinned ancestor (forked): within W a by-number read of a pinned
// block above it went to the forked node first and served its branch.
func (t *ChainTracker) trackForks() {
	now, w := time.Now(), t.W()
	for u := range t.offPins {
		if _, ok := t.votes[u]; !ok {
			delete(t.offPins, u)
		}
	}
	for u := range t.refreshedAt {
		if _, ok := t.votes[u]; !ok {
			delete(t.refreshedAt, u)
		}
	}
	var demoted, first, again []string
	forked := map[string]int64{}
	t.forkAt = time.Time{}
	soonest := func(at time.Time) {
		if !at.IsZero() && (t.forkAt.IsZero() || at.Before(t.forkAt)) {
			t.forkAt = at
		}
	}
	for u, nd := range t.votes {
		if !t.alive(nd) || !t.conflicts(nd) {
			delete(t.offPins, u)
			delete(t.refreshedAt, u)
			continue
		}
		if b := t.branchOf(nd); b.parent != nil {
			forked[u] = int64(b.parent.h.number)
		} else {
			forked[u] = int64(b.h.number) - 1
		}
		since, ok := t.offPins[u]
		if !ok {
			if !t.refreshed(u, nd) || t.selector != "" {
				continue
			}
			since = now
			t.offPins[u] = since
			first = append(first, u)
		} else {
			again = append(again, u)
		}
		if at := since.Add(w); now.After(at) {
			demoted = append(demoted, u)
		} else {
			soonest(at)
		}
	}
	if t.selector != "" {
		return
	}
	if !maps.Equal(forked, t.forked) {
		t.forked = forked
		if n, ok := t.network.(interface{ EvmVotesForked(at map[string]int64) }); ok {
			t.callNetwork("votes-forked", func() { n.EvmVotesForked(forked) })
		}
	}
	if p, ok := t.network.(interface {
		EvmPollForks(ids []string, pace time.Duration) time.Time
	}); ok {
		for _, polls := range []struct {
			ids  []string
			pace time.Duration
		}{{first, t.BlockTime()}, {again, w}} {
			if len(polls.ids) > 0 {
				t.callNetwork("fork-poll", func() { soonest(p.EvmPollForks(polls.ids, polls.pace)) })
			}
		}
	}
	slices.Sort(demoted)
	if slices.Equal(demoted, t.demoted) {
		return
	}
	t.demoted = demoted
	votes := zerolog.Arr()
	for _, u := range demoted {
		if nd := t.votes[u]; nd != nil {
			votes.Dict(zerolog.Dict().Str("upstream", u).Uint64("block", nd.h.number).Str("hash", nd.h.hashHex))
		}
	}
	ev := t.transition(zerolog.InfoLevel, "fork_demotion").Strs("upstreams", demoted).Array("votes", votes)
	if h := t.head(); h != nil {
		ev = ev.Uint64("head", h.number).Str("headHash", h.hashHex)
	}
	ev.Msg("minority-fork demotion changed: demoted voters lose their number vote and go last in routing")
	if n, ok := t.network.(interface{ EvmForkDemoted(ids []string) }); ok {
		t.callNetwork("fork-demoted", func() { n.EvmForkDemoted(demoted) })
	}
}

// hold adds h to the held trees: under its parent when held, and over every
// held root that names it as parent. A header whose parent is not held is a
// root, and fill extends it (rule 2). A walk of a root h joins goes on from
// the root of h's tree, so a client answer inside a walked branch never
// ends the walk before it reaches the pins (rule 1).
func (t *ChainTracker) hold(h *chainHeader) *node {
	proof, reason := t.headerProof(h)
	if t.selector == "" {
		telemetry.CounterHandle(telemetry.MetricChainTrackerHeaderProofTotal, t.projectId(), t.networkLabel(), proof, reason).Inc()
	}
	nd := &node{h: h}
	if p := t.nodes[h.parentHash]; p != nil && t.nulls.links(p.h, h) {
		nd.parent = p
		p.children = append(p.children, nd)
		if len(p.children) == 2 {
			t.forks[p] = struct{}{}
		}
	} else {
		t.waiting[h.parentHash] = append(t.waiting[h.parentHash], nd)
		t.exts[nd] = &extension{atBase: h.number == 0}
	}
	t.nodes[h.hash] = nd
	t.held.Store(h.hashHex, h)
	t.treesDirty = true
	t.heights[h.number] = append(t.heights[h.number], nd)
	t.markOdd(nd)
	if t.maxHeld == nil || h.number > t.maxHeld.number {
		t.maxHeld = h
	}
	t.join(nd)
	t.capOrphans(h.number, nd)
	return nd
}

// join hangs every held root that names nd as parent, and links to it,
// under nd. A walk of a root that joins goes on from the root of nd's
// tree.
func (t *ChainTracker) join(nd *node) {
	h := nd.h
	var kept []*node
	var walk *extension
	for _, c := range t.waiting[h.hash] {
		if !t.nulls.links(h, c.h) {
			kept = append(kept, c)
			continue
		}
		c.parent = nd
		nd.children = append(nd.children, c)
		if len(nd.children) == 2 {
			t.forks[nd] = struct{}{}
		}
		t.markOdd(c)
		if e := t.exts[c]; e != nil && e.walk > 0 && !e.atBase && (walk == nil || e.walk > walk.walk) {
			walk = e
		}
		delete(t.exts, c)
		t.treesDirty = true
	}
	if len(kept) > 0 {
		t.waiting[h.hash] = kept
	} else {
		delete(t.waiting, h.hash)
	}
	if walk != nil {
		r := t.rootOf(nd)
		if e := t.exts[r]; e != nil && !e.atBase && !e.capped && r != t.pinRoot() {
			e.sender, e.walked = walk.sender, true
			// The walk's credit is in blocks: those from r up to the root
			// that joined, null rounds not counted.
			blocks := 1
			for x := nd; x != r && x != nil; x = x.parent {
				blocks++
			}
			e.walk = max(e.walk, walk.walk-blocks)
			if e.ahead == nil {
				e.ahead = walk.ahead
			}
		}
	}
}

// markOdd records n in odd when its timestamp is 0 or older than its
// parent's: only such a header breaks a chain's time order, which
// eviction's walk relies on (evict).
func (t *ChainTracker) markOdd(n *node) {
	if n.h.timestamp == 0 || n.parent != nil && n.h.timestamp < n.parent.h.timestamp {
		t.odd[n] = struct{}{}
	}
}

// capOrphans keeps at most maxOrphansPerHeight unpinned headers at a
// height, dropping the oldest childless one that no counted vote, nor a
// vote its walk or the batch's update holds back, points to: every vote is
// held (spec §6 rule 1), and answers applied after the votes of their
// batch never push one out. keep, just held, stays. An orphan with held
// children stays, so a drop never cuts a tree inside the window.
func (t *ChainTracker) capOrphans(number uint64, keep *node) {
	orphans := 0
	for _, n := range t.heights[number] {
		if !t.pinned(n) {
			orphans++
		}
	}
	if orphans <= maxOrphansPerHeight {
		return
	}
	counted := t.baseVotes()
	for _, n := range slices.Clone(t.heights[number]) {
		if orphans <= maxOrphansPerHeight {
			return
		}
		if n != keep && len(n.children) == 0 && !t.pinned(n) && !slices.ContainsFunc(counted, func(v voter) bool { return v.n == n }) && !t.pendingVote(n) {
			t.drop(n, true)
			orphans--
		}
	}
}

// pendingVote reports whether n is a vote not yet moved (promote).
func (t *ChainTracker) pendingVote(n *node) bool {
	for _, p := range t.pending {
		if p == n {
			return true
		}
	}
	return false
}

// drop releases a held header. Only eviction drops a header with children;
// they become roots. base: n left the window below the head, so fill does
// not fetch it again. Else only the reorgWindow cap of a tree without the
// pins dropped it: the children's tree stays capped, and fill fetches n
// again once that tree holds the pins or a Read waits on fill in it (spec
// §10.1: a cursor held in the other tree waits while fill links it).
func (t *ChainTracker) drop(n *node, base bool) {
	// Retain the immutable header summary in hashCache before removing from
	// t.held so concurrent readers never observe a transient miss on eviction
	// or replaceOlder.
	t.cacheHeader(n.h)
	delete(t.nodes, n.h.hash)
	delete(t.needs, n.h.hash)
	t.held.Delete(n.h.hashHex)
	t.treesDirty = true
	if i, ok := t.spine.at(n); ok {
		// The pins may be a slice of the spine (pick): a pin dropped
		// before the pins move keeps them, so they leave the spine first.
		if t.pinned(n) && t.spine.holds(t.pins) {
			t.pins = slices.Clone(t.pins)
		}
		t.spine.cut(i)
	}
	delete(t.odd, n)
	t.heights[n.h.number] = slices.DeleteFunc(t.heights[n.h.number], func(o *node) bool { return o == n })
	if len(t.heights[n.h.number]) == 0 {
		delete(t.heights, n.h.number)
	}
	delete(t.forks, n)
	if p := n.parent; p != nil {
		p.children = slices.DeleteFunc(p.children, func(o *node) bool { return o == n })
		if len(p.children) < 2 {
			delete(t.forks, p)
		}
	} else {
		t.unwait(n)
		delete(t.exts, n)
	}
	for _, c := range n.children {
		c.parent = nil
		t.waiting[c.h.parentHash] = append(t.waiting[c.h.parentHash], c)
		t.exts[c] = &extension{atBase: base, capped: !base}
	}
	n.children = nil
	for u, v := range t.votes {
		if v == n {
			delete(t.votes, u)
			delete(t.voteAt, u)
		}
	}
}

func (t *ChainTracker) unwait(n *node) {
	ns := slices.DeleteFunc(t.waiting[n.h.parentHash], func(o *node) bool { return o == n })
	if len(ns) == 0 {
		delete(t.waiting, n.h.parentHash)
	} else {
		t.waiting[n.h.parentHash] = ns
	}
}

// isAncestor reports whether a is an ancestor of b: a parent is one block
// lower, so the walk stops at a's height.
func isAncestor(a, b *node) bool {
	for n := b.parent; n != nil && n.h.number >= a.h.number; n = n.parent {
		if n == a {
			return true
		}
	}
	return false
}

// rootOf is the root of n's tree. A walk that meets the spine goes on from
// the spine's root, so it costs n's distance to the spine and the parents
// fill linked below the spine since it was followed.
func (t *ChainTracker) rootOf(n *node) *node {
	sp := t.spine.nodes()
	for n.parent != nil {
		if i, ok := spineIndex(sp, n); ok && i > 0 {
			n = sp[0]
			continue
		}
		n = n.parent
	}
	return n
}

func (t *ChainTracker) pinned(n *node) bool {
	return t.pinNode(n.h.number) == n
}

// voter is one counted vote: who cast it and for which held header.
type voter struct {
	who string
	n   *node
}

// baseVotes are the votes of the hash voters (counts).
func (t *ChainTracker) baseVotes() []voter {
	out := make([]voter, 0, len(t.votes))
	for u, v := range t.votes {
		if t.counts(u) {
			out = append(out, voter{u, v})
		}
	}
	return out
}

// votesArr logs votes: who, which block, and the root of its tree, so a
// settle or re-anchor line shows what chose it.
func (t *ChainTracker) votesArr(vs []voter) *zerolog.Array {
	arr := zerolog.Arr()
	for _, v := range vs {
		r := t.rootOf(v.n)
		arr.Dict(zerolog.Dict().Str("upstream", v.who).Uint64("block", v.n.h.number).Str("hash", v.n.h.hashHex).
			Uint64("root", r.h.number).Str("rootHash", r.h.hashHex))
	}
	return arr
}

// roundKey is what a settle round weighs (spec §6.5 Settle rounds): the
// pin it disputes and the conflicting branches, each named by its first
// block off the pins, so new heads on either side keep it. pinned is nil
// for a tie with no pinned side; branch is empty for a client's re-check of
// the pin at a height.
type roundKey struct {
	name   string
	pinned *node
	branch []*node
}

func keyOf(pinned *node, branch []*node) roundKey {
	parts := make([]string, len(branch))
	for i, n := range branch {
		parts[i] = n.h.hashHex
	}
	slices.Sort(parts)
	name := "|" + strings.Join(parts, ";")
	if pinned != nil {
		name = pinned.h.hashHex + name
	}
	return roundKey{name: name, pinned: pinned, branch: branch}
}

// disputed: the round weighs a branch against the pins, which stay while
// it is out.
func (k roundKey) disputed() bool { return len(k.branch) > 0 }

// stands reports whether k still names the pins and branches it was taken
// on: its pin is pinned and its branches are held.
func (t *ChainTracker) stands(k roundKey) bool {
	if k.pinned != nil && !t.pinned(k.pinned) {
		return false
	}
	for _, b := range k.branch {
		if !t.alive(b) {
			return false
		}
	}
	return true
}

// pinNode is the pin at height n, nil when none is.
func (t *ChainTracker) pinNode(n uint64) *node {
	if i, ok := position(t.pins, n); ok {
		return t.pins[i]
	}
	return nil
}

// branchOf is the first block of nd's branch off the pins: its oldest
// ancestor that is not pinned.
func (t *ChainTracker) branchOf(nd *node) *node {
	for nd.parent != nil && !t.pinned(nd.parent) {
		nd = nd.parent
	}
	return nd
}

// rival is the pin that b, a branch's first block off the pins, disputes:
// the pin above b's parent, where the two part, though a null round
// leaves no pin at b's height or puts b above the head (spec §19 C20);
// for a tree that does not link, the pin at b's height. nil when none.
func (t *ChainTracker) rival(b *node) *node {
	if b.parent == nil {
		return t.pinNode(b.h.number)
	}
	if i, ok := position(t.pins, b.parent.h.number); ok && i+1 < len(t.pins) {
		return t.pins[i+1]
	}
	return nil
}

// disputeOf is the round key of a vote nd off the pins: the pin its
// branch disputes (rival) against that branch.
func (t *ChainTracker) disputeOf(nd *node) roundKey {
	b := t.branchOf(nd)
	return keyOf(t.rival(b), []*node{b})
}

// tieKey is the round key of a rule 4 tie: its pinned block, if any,
// against the others.
func (t *ChainTracker) tieKey(tie []*node) roundKey {
	var pinned *node
	var branch []*node
	for _, n := range tie {
		if t.pinned(n) {
			pinned = n
		} else {
			branch = append(branch, n)
		}
	}
	return keyOf(pinned, branch)
}

// rekey is k once its round moved the pins: a client's re-check names the
// pin now at its height; a dispute, the block of k now pinned against the
// rest.
func (t *ChainTracker) rekey(k roundKey) roundKey {
	switch {
	case k.disputed() && k.pinned != nil:
		return t.tieKey(append([]*node{k.pinned}, k.branch...))
	case k.disputed():
		return t.tieKey(k.branch)
	case k.pinned != nil:
		return keyOf(t.pinNode(k.pinned.h.number), nil)
	}
	return k
}

// decide is rule 4 over the counted votes, plus the answers of the last
// settle round once it ended, while its key stands and they count
// (backs). While a disputed round is out the pins stay; over a tree
// without the pins they still extend, as that tree could only take them by
// a re-anchor (pick). tie is a tie rule 4 still meets.
func (t *ChainTracker) decide() (path, tie []*node) {
	base := t.baseVotes()
	extendOnly := false
	if s := t.settle; s != nil && t.stands(s.key) {
		switch {
		case s.inflight && s.key.disputed() && !t.offTree(s.key):
			return nil, nil
		case s.inflight && s.key.disputed():
			extendOnly = true
		case !s.inflight && t.backs(s, base):
			base = append(base, t.settleAnswers(s, base)...)
		}
	}
	if len(base) > 0 {
		path, tie = t.pick(base)
	}
	if extendOnly && (len(t.pins) == 0 || !slices.Contains(path, t.pins[len(t.pins)-1])) {
		return nil, nil
	}
	return path, tie
}

// offTree reports whether every branch k weighs is in a tree without the
// pins.
func (t *ChainTracker) offTree(k roundKey) bool {
	pinRoot := t.pinRoot()
	for _, b := range k.branch {
		if t.rootOf(b) == pinRoot {
			return false
		}
	}
	return true
}

// meets reports whether the counted votes base alone still meet k's
// decision: a non-voter's answer adds one vote for this decision only
// (spec §6.5 rule 5). That is k's tie, a vote off the pins on k's branch,
// or, for a client's re-check, a path through its pin, or no vote at all.
func (t *ChainTracker) meets(k roundKey, base []voter) bool {
	if !k.disputed() {
		if len(base) == 0 || k.pinned == nil {
			return true
		}
		path, _ := t.pick(base)
		return slices.Contains(path, k.pinned)
	}
	if len(base) == 0 {
		return false
	}
	if _, tie := t.pick(base); len(tie) > 0 && t.tieKey(tie).name == k.name {
		return true
	}
	for _, v := range base {
		if t.conflicts(v.n) && t.disputeOf(v.n).name == k.name {
			return true
		}
	}
	return false
}

// settleAnswers are the answers of s that count over the counted votes
// base: held, walked, and from a target without a vote in base. A voter's
// answer that became its vote counts as that vote, once.
func (t *ChainTracker) settleAnswers(s *settleState, base []voter) []voter {
	var out []voter
	for who, a := range s.answers {
		if t.alive(a) && !t.walking(a) && !slices.ContainsFunc(base, func(v voter) bool { return v.who == who }) {
			out = append(out, voter{who, a})
		}
	}
	return out
}

// backs reports whether the answers of ended round s count over the
// counted votes base: base alone still meets its decision, or the answers
// of more than half the lane's voters lie on one path. Those answers are
// fresh evidence of a voter majority, which no minority fork has: after a
// rewind on every upstream each vote on the new branch stands below the
// old branch's counters for longer than W, so no vote counts until the
// rollback write, which only a pins move makes (spec §14, §19 C5).
func (t *ChainTracker) backs(s *settleState, base []voter) bool {
	return t.meets(s.key, base) || t.voterMajority(s)
}

func (t *ChainTracker) voterMajority(s *settleState) bool {
	if t.voters.all {
		return false
	}
	var vs []voter
	for _, id := range t.voters.Voters {
		if a := s.answers[id]; a != nil && t.alive(a) && !t.walking(a) {
			vs = append(vs, voter{id, a})
		}
	}
	if len(vs)*2 <= len(t.voters.Voters) {
		return false
	}
	path, _ := t.pick(vs)
	on := 0
	for _, v := range vs {
		if slices.Contains(path, v.n) {
			on++
		}
	}
	return on*2 > len(t.voters.Voters)
}

// decidedAnswers are the answers of the decided round while its key
// stands and they count (backs); none
// otherwise.
func (t *ChainTracker) decidedAnswers(base []voter) []voter {
	s := t.settle
	if s == nil || s.inflight || !s.decided || !t.stands(s.key) || !t.backs(s, base) {
		return nil
	}
	return t.settleAnswers(s, base)
}

// choose moves the pins to rule 4's path; a tie on a tracker that walks
// starts a settle round when one may start. A tracker that does not walk
// takes rule 4's tie-break: its roots never link, so a tie there is the
// usual state of a chain faster than its polls, not a fork (spec §6.5
// rule 5).
func (t *ChainTracker) choose() {
	path, tie := t.decide()
	if path == nil {
		return
	}
	if len(tie) > 0 && t.extends() && t.startTie(t.tieKey(tie)) {
		return
	}
	t.apply(path)
}

// pick is rule 4: the tree with the most votes, then from its root the
// child whose subtree holds the most votes. Ties keep the pins. tie is the
// first tie met: the tied roots, or the tied children at the fork point.
func (t *ChainTracker) pick(counted []voter) (path []*node, tie []*node) {
	counts := t.countVotes(counted)
	pinRoot := t.pinRoot()
	better := func(r, cur *node) bool {
		switch {
		case cur == nil:
			return true
		case counts.of(r) != counts.of(cur):
			return counts.of(r) > counts.of(cur)
		case cur == pinRoot:
			return false
		case r == pinRoot:
			return true
		case r.h.number != cur.h.number:
			return r.h.number > cur.h.number
		default:
			return bytes.Compare(r.h.hash[:], cur.h.hash[:]) > 0
		}
	}
	var root *node
	for r := range counts.roots {
		if better(r, root) {
			root = r
		}
	}
	// Another tree takes the pins, a re-anchor, only on the votes of more
	// than half the lane's voters: a poll-only voter's hash age passes W
	// between its polls while a voter off the pins is polled each W (§6.3),
	// so the fresh votes alone may be a minority fork's (§19 C14). Two
	// disjoint trees never both pass half: no tie with the pins' tree.
	guard := t.served && !t.voters.all && pinRoot != nil
	if guard && counts.of(root)*2 <= len(t.voters.Voters) {
		root = pinRoot
	}
	for r := range counts.roots {
		if counts.of(r) == counts.of(root) && (!guard || r == root || r != pinRoot && root != pinRoot) {
			tie = append(tie, r)
		}
	}
	if len(tie) < 2 {
		tie = nil
	}

	// Up to the lowest fork at or above it, a spine header holds one
	// child, the next spine header, which the descent follows while a vote
	// reaches it or it is pinned: such a run is taken at once, so the
	// descent costs the forks it meets, not the depth held.
	spine := counts.spine
	run := len(spine) - 1
	forks := t.forkScratch[:0]
	if len(spine) > 0 {
		reached := -1
		for _, i := range counts.reach {
			reached = max(reached, i)
		}
		if pinned, _ := position(spine, t.pins[0].h.number); reached+1 < pinned {
			run = reached
		}
		for p := range t.forks {
			if i, ok := spineIndex(spine, p); ok {
				forks = append(forks, i)
			}
		}
		slices.Sort(forks)
	}
	t.forkScratch = forks
	// A path from the spine's root that stays on it is its first n nodes, a
	// slice of it: the descent copies the path only where it leaves the
	// spine, on a new head or a reorg, never in fill.
	n, onSpine := 1, len(spine) > 0 && root == spine[0]
	if !onSpine {
		path = []*node{root}
	}
	for cur := root; ; {
		if i, ok := spineIndex(spine, cur); ok && i < run {
			j := run
			if k, _ := slices.BinarySearch(forks, i); k < len(forks) {
				j = min(j, forks[k])
			}
			if j > i {
				if onSpine {
					n += j - i
				} else {
					path = append(path, spine[i+1:j+1]...)
				}
				cur = spine[j]
				continue
			}
		}
		most := 0
		for _, c := range cur.children {
			most = max(most, counts.of(c))
		}
		var next *node
		ties := 0
		for _, c := range cur.children {
			if most > 0 && counts.of(c) == most {
				ties++
				if ties == 1 || t.pinned(c) {
					next = c
				}
			}
		}
		if ties > 1 && tie == nil {
			for _, c := range cur.children {
				if counts.of(c) == most {
					tie = append(tie, c)
				}
			}
		}
		if most == 0 || ties > 1 && !t.pinned(next) {
			// No voted child, or a tie: follow the pinned child, if any.
			next = nil
			for _, c := range cur.children {
				if t.pinned(c) {
					next = c
				}
			}
			if most > 0 && next != nil && counts.of(next) != most {
				next = nil
			}
		}
		if next == nil {
			break
		}
		switch {
		case !onSpine:
			path = append(path, next)
		case n < len(spine) && spine[n] == next:
			n++
		default:
			path = append(slices.Clip(spine[:n]), next)
			onSpine = false
		}
		cur = next
	}
	if onSpine {
		path = slices.Clip(spine[:n])
	}
	return path, tie
}

// voteCounts is how many counted votes each node's subtree holds. A vote
// is walked only up to the spine, the head pin and its ancestors: a spine
// node's count is the votes that reach the spine at or above it, so the
// count costs what the votes sit off the spine, not the window's depth.
type voteCounts struct {
	spine []*node // root first
	reach []int   // per vote that reaches the spine, the index it reaches
	off   map[*node]int
	roots map[*node]struct{} // the roots of the trees holding a vote
}

func (c *voteCounts) of(n *node) int {
	i, ok := spineIndex(c.spine, n)
	if !ok {
		return c.off[n]
	}
	k := 0
	for _, r := range c.reach {
		if r >= i {
			k++
		}
	}
	return k
}

// spineIndex is n's index in ns, headers root first.
func spineIndex(ns []*node, n *node) (int, bool) {
	i, ok := position(ns, n.h.number)
	return i, ok && ns[i] == n
}

// spine is the head pin's ancestors, root first, kept across updates in
// buf[lo:hi]. It changes at its ends only: the head moves, fill links a
// parent below its root, eviction drops its lowest headers (cut). So
// following it costs what changed, not the depth held below the head.
// The pins are a slice of buf while pick finds them on it: buf is written
// only above the head pin and below lo, never under the pins.
type spine struct {
	buf    []*node
	lo, hi int
}

func (s *spine) nodes() []*node { return s.buf[s.lo:s.hi] }

func (s *spine) len() int { return s.hi - s.lo }

func (s *spine) at(n *node) (int, bool) { return spineIndex(s.nodes(), n) }

// cut drops the spine's nodes at index i and below: dropping one makes
// the node above it a root. Their slots are cleared, so the spine keeps
// no dropped header alive.
func (s *spine) cut(i int) {
	clear(s.buf[s.lo : s.lo+i+1])
	s.lo += i + 1
	if s.lo == s.hi {
		s.lo, s.hi = 0, 0
	}
}

// holds reports whether pins is a slice of the spine's array.
func (s *spine) holds(pins []*node) bool {
	i, ok := s.at(pins[0])
	return ok && &s.buf[s.lo+i] == &pins[0]
}

// push adds n, a child of the spine's top, above it.
func (s *spine) push(n *node) {
	if s.hi == len(s.buf) {
		s.grow()
	}
	s.buf[s.hi] = n
	s.hi++
}

// follow makes the spine head's ancestors: head and its ancestors down to
// the first one on the spine replace what lies above that one, and the
// parents fill linked below the spine's root are added under it. top is
// scratch, returned for reuse.
func (s *spine) follow(head *node, top []*node) []*node {
	top = top[:0]
	i := -1
	for a := head; a != nil; a = a.parent {
		if j, ok := s.at(a); ok {
			i = j
			break
		}
		top = append(top, a)
	}
	if i < 0 {
		s.cut(s.len() - 1)
	} else {
		clear(s.buf[s.lo+i+1 : s.hi])
		s.hi = s.lo + i + 1
	}
	for k := len(top) - 1; k >= 0; k-- {
		s.push(top[k])
	}
	clear(top)
	for s.len() > 0 && s.buf[s.lo].parent != nil {
		if s.lo == 0 {
			s.grow()
		}
		s.lo--
		s.buf[s.lo] = s.buf[s.lo+1].parent
	}
	return top
}

// grow doubles buf with the spine in its middle, room at both ends.
func (s *spine) grow() {
	n := s.len()
	buf := make([]*node, 2*n+64)
	lo := (len(buf) - n) / 2
	copy(buf[lo:], s.nodes())
	s.buf, s.lo, s.hi = buf, lo, lo+n
}

// countVotes counts counted for pick. Every ancestor of a spine node is on
// the spine, so a vote's walk passes every off-spine node it counts in
// before it reaches the spine.
func (t *ChainTracker) countVotes(counted []voter) *voteCounts {
	c := &voteCounts{off: make(map[*node]int), roots: make(map[*node]struct{})}
	var head *node
	if len(t.pins) > 0 {
		head = t.pins[len(t.pins)-1]
	}
	t.spineTop = t.spine.follow(head, t.spineTop)
	c.spine = t.spine.nodes()
	for _, v := range counted {
		for a := v.n; a != nil; a = a.parent {
			if i, ok := spineIndex(c.spine, a); ok {
				c.reach = append(c.reach, i)
				break
			}
			c.off[a]++
			if a.parent == nil {
				c.roots[a] = struct{}{}
			}
		}
	}
	if len(c.reach) > 0 {
		c.roots[c.spine[0]] = struct{}{}
	}
	return c
}

// apply makes path the pins (movePins) and publishes their view.
func (t *ChainTracker) apply(path []*node) {
	if t.movePins(path) {
		t.publish()
	}
}

// movePins makes path the pins (spec §6.5): the pins inside the window
// and the move's outcome are computed first, then committed (with the
// pending move kept on the tracker until publish signals it), and the
// headers that left the window go. The view is counted after (publish), on
// the pins it shows and without what they evicted: a vote, a settle's
// answer or a branch the move drops backs and disputes nothing there.
// false when the published pins already are path.
func (t *ChainTracker) movePins(path []*node) bool {
	head := path[len(path)-1].h
	i := 0
	for i < len(path)-1 && !t.holds(head, path[i].h) {
		i++
	}
	path = path[i:]
	pub := t.state.Load()
	if pub.shows(path) {
		return false
	}
	mv := t.moveOf(pub.pins, path)
	t.pins, t.pendingMove, t.treesDirty, t.receiptsDirty = path, &mv, true, true
	t.unlinkedPins = mv.unlinked
	if mv.rewinds {
		t.rewindDue = mv.rewindDue
	}
	if mv.revertedFinal != nil {
		t.revertedFinal.Store(mv.revertedFinal)
	}
	t.evict()
	return true
}

// move is the outcome of moving the pins from old to the path headed by
// head (moveOf), computed before the move commits.
type move struct {
	old        []*chainHeader
	head, base *chainHeader
	reanchor   bool // to another tree of held headers, counted
	reverted   int  // the old pins a reorg reverted
	// rewinds: the move owes the rollback write (rewindVoters): rewind
	// lowers these counters now, rewindDue are the voters owed it later.
	rewinds   bool
	rewind    map[string]int64
	rewindDue map[string]bool
	unlinked  []unlinkedPin
	// revertedFinal is revertedFinal with the reverted pins at or below
	// Finalized; nil while none reverted.
	revertedFinal *[]heightSpan
	// alarm spans the reverted final pins (final_hash_changed); oldLo is
	// its lowest old pin, newLo the pin that replaced it.
	alarm        heightSpan
	oldLo, newLo *chainHeader
	fin          int64
}

// moveOf computes a re-anchor, or the depth of a reorg, from old to path.
// Every reverted pin at or below Finalized is kept in revertedFinal, so no
// permanent cache entry serves the old branch: a permanent write needs only
// the serving upstream's finalized number. A reverted final pin
// (finalThrough) is also an alarm (final_hash_changed); any other revert is
// a reorg (spec §6.5). A re-anchor's old pins below the new tree are
// decided once fill links that tree down to them (unlinkedPins), or dropped
// once they leave the window; they keep the finality they had on the old
// path, which held the finalized evidence. Headers compare by hash: fill
// can fetch an evicted block again as a new header. A tracker that no
// history serves moves to a new root without a re-anchor, and nothing
// links its old pins (spec §6.5 rule 1). It changes no state.
func (t *ChainTracker) moveOf(old []*chainHeader, path []*node) move {
	head := path[len(path)-1].h
	mv := move{old: old, head: head, base: path[0].h, unlinked: t.unlinkedPins}
	if len(old) == 0 {
		return mv
	}
	base := path[0].h.number
	pathAt := func(n uint64) *chainHeader {
		if i, ok := position(path, n); ok {
			return path[i].h
		}
		return nil
	}
	fork := -1
	for i := len(old) - 1; i >= 0; i-- {
		if p := pathAt(old[i].number); p != nil && p.hash == old[i].hash {
			fork = i
			break
		}
	}
	switch reverted := len(old) - 1 - fork; {
	case fork < 0 && !t.served:
	case fork < 0:
		mv.reanchor = true
	case reverted > 0:
		mv.reverted = reverted
	}
	if t.selector == "" && head.number < old[len(old)-1].number {
		mv.rewinds = true
		mv.rewind, mv.rewindDue = t.rewindVoters(pathAt)
	}
	fin := t.finalizedHead()
	mv.fin = fin
	finalOld := t.finalThrough(old, fin)
	var reverted heightSpan
	replaced := func(h *chainHeader, final bool) {
		p := pathAt(h.number)
		if fin <= 0 || p == nil || p.hash == h.hash || int64(h.number) > fin {
			return
		}
		reverted = reverted.with(int64(h.number))
		if final {
			if mv.alarm.hi == 0 || int64(h.number) < mv.alarm.lo {
				mv.oldLo, mv.newLo = h, p
			}
			mv.alarm = mv.alarm.with(int64(h.number))
		}
	}
	// At and below the fork point old and path are one parentHash chain.
	for _, h := range old[fork+1:] {
		replaced(h, h.number <= finalOld)
	}
	for _, u := range t.unlinkedPins {
		replaced(u.h, u.final)
	}
	mv.unlinked = nil
	if t.served {
		for _, u := range t.unlinkedPins {
			if u.h.number < base && t.holds(head, u.h) {
				mv.unlinked = append(mv.unlinked, u)
			}
		}
		if fork < 0 {
			for _, h := range old {
				if h.number < base && t.holds(head, h) {
					mv.unlinked = append(mv.unlinked, unlinkedPin{h: h, final: h.number <= finalOld})
				}
			}
		}
	}
	if reverted.hi > 0 {
		spans := t.revertedFinalWith(reverted)
		mv.revertedFinal = &spans
	}
	return mv
}

// signalMove counts and logs a committed move, sets the head gauge and
// writes the rollback (spec §14); every call into the network recovers on
// its own.
func (t *ChainTracker) signalMove(mv move) {
	telemetry.MetricChainTrackerHead.WithLabelValues(t.projectId(), t.networkLabel(), t.group).Set(float64(mv.head.number))
	if mv.reanchor {
		// Spec §15 labels re-anchors by network only: the network-wide
		// tracker's count.
		if t.selector == "" {
			telemetry.CounterHandle(telemetry.MetricChainTrackerReanchorTotal, t.projectId(), t.networkLabel()).Inc()
		}
		was := mv.old[len(mv.old)-1]
		t.transition(zerolog.WarnLevel, "reanchor").Uint64("oldHead", was.number).Str("oldHeadHash", was.hashHex).
			Uint64("head", mv.head.number).Str("headHash", mv.head.hashHex).Uint64("base", mv.base.number).Str("baseHash", mv.base.hashHex).
			Array("votes", t.votesArr(t.baseVotes())).
			Msg("chain tracker pins moved to another tree of held headers")
	}
	if mv.reverted > 0 {
		telemetry.MetricChainTrackerReorgDepth.WithLabelValues(t.projectId(), t.networkLabel(), t.group).
			Observe(float64(mv.reverted))
	}
	if mv.rewinds {
		t.rewindHeads(mv.rewind)
		if r, ok := t.network.(interface{ EvmHeadRewound(head int64) }); ok {
			t.callNetwork("rewound", func() { r.EvmHeadRewound(int64(mv.head.number)) })
		}
	}
	if mv.alarm.hi > 0 {
		var ev *zerolog.Event
		if t.selector == "" {
			ev = common.ViolateInvariant(t.network.Logger(), t.projectId(), t.networkLabel(), common.InvariantFinalHashChanged).Str("group", t.group)
		} else {
			ev = t.transition(zerolog.ErrorLevel, "invariant_violation").
				Str("invariant", string(common.InvariantFinalHashChanged))
		}
		ev.Int64("revertedFrom", mv.alarm.lo).Str("oldHash", hexHash(mv.oldLo.hash)).Str("newHash", hexHash(mv.newLo.hash)).
			Int64("finalized", mv.fin).Uint64("head", mv.head.number).Str("headHash", hexHash(mv.head.hash)).
			Msg("chain tracker followed a majority branch that reverts a finalized block")
	}
}

// unlinkedPin is a pin a re-anchor left below the new tree; final is
// whether it was final (finalThrough) on the path it was pinned on.
type unlinkedPin struct {
	h     *chainHeader
	final bool
}

// finalThrough is the number of the highest final pin of hs, pins oldest
// first, 0 while none is (spec §6.5): at most fin,
// and covered by a voter's finalized evidence on this instance. A header
// its finalized poll answered covers the pins at and below it while hs
// holds that header; a derived finalized number covers the pins at and
// below it.
func (t *ChainTracker) finalThrough(hs []*chainHeader, fin int64) (through uint64) {
	if fin <= 0 {
		return 0
	}
	holds := func(ev finalEvidence) bool {
		i, ok := position(hs, ev.number)
		return ok && hs[i].hash == ev.hash
	}
	for u, ev := range t.finals {
		if !t.voters.all && !slices.Contains(t.voters.Voters, u) {
			continue
		}
		if ev.derived || holds(ev) {
			through = max(through, ev.number)
		}
	}
	return min(through, uint64(fin))
}

// rewindVoters is the rollback write (spec §14), on a move to a branch
// whose head is below the old pinned head, a reorg or a re-anchor down; a
// re-anchor up is a catch-up and owes none. Each voter whose own fresh
// hash vote is on the new pins has its latest counter lowered to that
// vote's height where the counter is above it (votes), so Latest follows
// the rewound chain on every instance. Every other voter is owed the
// rewind once a fresh vote of its reaches the pins (due, rewindLate),
// whether or not it held a vote at the switch: a polled voter's next
// poll is its first evidence of the new branch, and its own poll never
// lowers its counter (§19 C16). A vote from before a gap is no evidence.
func (t *ChainTracker) rewindVoters(pathAt func(uint64) *chainHeader) (votes map[string]int64, due map[string]bool) {
	votes, due = make(map[string]int64, len(t.votes)), make(map[string]bool)
	for u, nd := range t.votes {
		if p := pathAt(nd.h.number); p != nil && p.hash == nd.h.hash && t.votedFresh(u) {
			votes[u] = int64(nd.h.number)
		} else {
			due[u] = true
		}
	}
	owe := func(u string) {
		if _, written := votes[u]; !written {
			due[u] = true
		}
	}
	for u := range t.pending {
		owe(u)
	}
	for _, u := range t.voters.Voters {
		owe(u)
	}
	return votes, due
}

// rewindLate writes the rewind owed to a voter once its fresh hash vote
// reached the pins after the switch, once per voter per switch.
func (t *ChainTracker) rewindLate() {
	if len(t.rewindDue) == 0 {
		return
	}
	votes := make(map[string]int64)
	for u := range t.rewindDue {
		if nd := t.votes[u]; nd != nil && t.alive(nd) && t.pinned(nd) && t.votedFresh(u) {
			votes[u] = int64(nd.h.number)
			delete(t.rewindDue, u)
		}
	}
	t.rewindHeads(votes)
}

// votedFresh reports whether u's hash vote arrived at most W ago. Not
// hash age: after a rewind on every upstream each vote on the new branch
// stands below the old branch's headers for longer than W, so no voter is
// a hash voter until the counters fall, and only this write lowers them.
func (t *ChainTracker) votedFresh(u string) bool {
	return time.Since(t.voteAt[u]) <= t.W()
}

func (t *ChainTracker) rewindHeads(votes map[string]int64) {
	if r, ok := t.network.(interface{ EvmRewindHeads(map[string]int64) }); ok && len(votes) > 0 {
		t.callNetwork("rewind", func() { r.EvmRewindHeads(votes) })
	}
}

// maxRevertedFinal bounds revertedFinal: a majority revert of finalized
// blocks is a rare chain event.
const maxRevertedFinal = 16

// heightSpan is the block numbers lo through hi; hi 0 is empty.
type heightSpan struct{ lo, hi int64 }

// with is s widened to hold n.
func (s heightSpan) with(n int64) heightSpan {
	if s.hi == 0 {
		return heightSpan{lo: n, hi: n}
	}
	return heightSpan{lo: min(s.lo, n), hi: max(s.hi, n)}
}

// revertedFinalWith is revertedFinal with s, merged with every span it
// overlaps or touches, the oldest span leaving at the bound. A deep revert
// is followed one height at a time, each a span of its own: unmerged, its
// first heights would leave the bound while their permanent entries still
// hold the old branch. Only the tracker's goroutine stores revertedFinal.
func (t *ChainTracker) revertedFinalWith(s heightSpan) []heightSpan {
	var spans []heightSpan
	if p := t.revertedFinal.Load(); p != nil {
		spans = *p
	}
	next := make([]heightSpan, 0, len(spans)+1)
	for _, o := range spans {
		if o.lo <= s.hi+1 && s.lo <= o.hi+1 {
			s = heightSpan{lo: min(s.lo, o.lo), hi: max(s.hi, o.hi)}
			continue
		}
		next = append(next, o)
	}
	if len(next) >= maxRevertedFinal {
		next = next[len(next)-maxRevertedFinal+1:]
	}
	return append(next, s)
}

// RevertedFinal reports whether a followed majority branch reverted block
// n while it was at or below Finalized on this instance, final or not: a
// permanent cache entry for n may hold the old branch.
func (t *ChainTracker) RevertedFinal(n int64) bool {
	if t == nil {
		return false
	}
	p := t.revertedFinal.Load()
	if p == nil {
		return false
	}
	for _, s := range *p {
		if n >= s.lo && n <= s.hi {
			return true
		}
	}
	return false
}

// evict drops every held header outside its tree's window (keeps), every
// tree above the head that holds no vote or awaited answer, unless its
// top's timestamp is within the window (§9): the branch a re-anchor down
// left, which a tap whose cursor it holds must read to its end (§10.1),
// and the receipts of blocks more than reorgWindow below the head. The
// floor of reorgWindow blocks stays through a chain halt.
func (t *ChainTracker) evict() {
	ref := t.windowRef()
	if ref == nil {
		return
	}
	head, pinRoot := t.head(), t.pinRoot()
	var voted map[*node]bool
	var out []*node
	floor := ref.number - min(ref.number, uint64(t.window))
	hasDeepFork, maxDeepFork := false, uint64(0)
	for p := range t.forks {
		if p.h.number < floor && (!hasDeepFork || p.h.number > maxDeepFork) {
			hasDeepFork, maxDeepFork = true, p.h.number
		}
	}
	var oddHeights []uint64
	for n := range t.odd {
		oddHeights = append(oddHeights, n.h.number)
	}
	slices.Sort(oddHeights)
	// In the pins' tree a header within reorgWindow of ref keeps every
	// header above it. A pin maxBackfill keeps does too while no fork at or
	// above it branches below reorgWindow and no odd header up to ref lies
	// above it: then every pin above it is no older than it and no newer
	// than ref, so within maxBackfill of ref. The walk stops there, so it
	// costs what leaves the window.
	above := func(hs []uint64, n, to uint64) bool {
		k, _ := slices.BinarySearch(hs, n+1)
		return k < len(hs) && hs[k] <= to
	}
	keepsAbove := func(n *node) bool {
		if n.h.number >= floor {
			return true
		}
		return t.pinned(n) && t.backfills(ref, n.h) &&
			(!hasDeepFork || maxDeepFork < n.h.number) && !above(oddHeights, n.h.number, ref.number)
	}
	for r := range t.exts {
		var top *chainHeader
		if r != pinRoot {
			top = t.treeTop(r)
		}
		unvotedAbove := false
		if head != nil && r != pinRoot && r.h.number > head.number && !t.backfills(head, top) {
			if voted == nil {
				voted = t.rootsHolding(true)
			}
			unvotedAbove = !voted[r]
		}
		t.walkTreeWhile(r, func(n *node) bool {
			if unvotedAbove || !t.keeps(top, n.h, r == pinRoot) {
				out = append(out, n)
			}
			return r != pinRoot || !keepsAbove(n)
		})
	}
	for _, n := range out {
		if t.alive(n) {
			t.drop(n, !t.holds(ref, n.h))
		}
	}
	t.evictReceipts()
	t.pruneNulls()
}

func (t *ChainTracker) newFeedState(pins []*node) *feedState {
	s := &feedState{pins: t.pinHeaders(pins), changed: make(chan struct{}), nulls: t.nulls}
	if len(s.pins) > 0 {
		s.base = s.pins[0].number
	}
	return s
}

// pinRun is the array the published pins' headers share: buf[lo:hi] holds
// every slot a state was given, never written again, and buf[off:off+n]
// the pins given last.
type pinRun struct {
	buf            []*chainHeader
	lo, hi, off, n int
}

// pinHeaders is the headers of pins for a state. Pins that hold the last
// pins given at one height share their array, its slots written only
// where pins extend them below or above into slots no state was given:
// fill and a new head write the headers they add, not the pins.
func (t *ChainTracker) pinHeaders(pins []*node) []*chainHeader {
	if len(pins) == 0 {
		return []*chainHeader{}
	}
	r := &t.pinRun
	if r.n > 0 {
		last := r.buf[r.off : r.off+r.n]
		// One shared header makes every height below it, down to the
		// lower base, one chain in both.
		m := min(pins[len(pins)-1].h.number, last[r.n-1].number)
		i, inPins := position(pins, m)
		j, inLast := position(last, m)
		start := r.off + j - i
		end := start + len(pins)
		if inPins && inLast && pins[i].h == last[j] &&
			(start >= r.off || start >= 0 && r.off == r.lo) &&
			(end <= r.off+r.n || end <= len(r.buf) && r.off+r.n == r.hi) {
			for i := start; i < r.off; i++ {
				r.buf[i] = pins[i-start].h
			}
			for i := r.off + r.n; i < end; i++ {
				r.buf[i] = pins[i-start].h
			}
			r.lo, r.hi, r.off, r.n = min(r.lo, start), max(r.hi, end), start, len(pins)
			return r.buf[start:end:end]
		}
	}
	buf := make([]*chainHeader, 2*len(pins)+64)
	off := (len(buf) - len(pins)) / 2
	for i, n := range pins {
		buf[off+i] = n.h
	}
	*r = pinRun{buf: buf, lo: off, hi: off + len(pins), off: off, n: len(pins)}
	return buf[off : off+len(pins) : off+len(pins)]
}

// stamp marks each pin that first stands at or below s's view Head or logs
// head with the time it got there (Block.Ready). Stamped pins are one run
// that grows at both ends: new heads above it, fill below it, and a revert
// unstamps what it removes (unstamp). A hole, a pin whose receipts the
// feed needs and does not hold, gets no logs stamp, even where the logs
// head passed it below the window; the run stamps the pins above it, and
// the Read that returns the hole stamps it (spec §10.2). Only the
// network-wide tracker stamps: trackers share parsed headers, and taps
// read only that one.
func (t *ChainTracker) stamp(s *feedState) {
	if t.selector != "" || s.view < 0 {
		return
	}
	now := time.Now().UnixNano()
	stampRun(s.pins[:s.view+1], now, func(*chainHeader) bool { return false }, func(h *chainHeader) *atomic.Int64 { return &h.confirmedAt })
	if l := s.pinAt(s.logs.Number); l != nil && l.hash == s.logs.Hash {
		hole := func(h *chainHeader) bool { return t.feedNeeds(h) && t.heldReceiptsOf(h.hash) == nil }
		i, _ := position(s.pins, l.number)
		stampRun(s.pins[:i+1], now, hole, func(h *chainHeader) *atomic.Int64 { return &h.logsAt })
	}
}

// stampRun stamps the pins of ps above the highest stamped one and below
// the lowest, passing over the pins skip names. A Read may stamp a pin at
// the same time (chainHeader.ready); the first stamp stays.
func stampRun(ps []*chainHeader, now int64, skip func(*chainHeader) bool, at func(*chainHeader) *atomic.Int64) {
	i := len(ps) - 1
	for ; i >= 0 && at(ps[i]).Load() == 0; i-- {
		if !skip(ps[i]) {
			at(ps[i]).CompareAndSwap(0, now)
		}
	}
	for j := 0; j < i && at(ps[j]).Load() == 0; j++ {
		if !skip(ps[j]) {
			at(ps[j]).CompareAndSwap(0, now)
		}
	}
}

// unstamp clears the stamps of the old pins s no longer holds at their
// number, so a block a reorg removes and brings back is stamped afresh.
func (t *ChainTracker) unstamp(old []*chainHeader, s *feedState) {
	if t.selector != "" {
		return
	}
	for i := len(old) - 1; i >= 0; i-- {
		p := old[i]
		if p.number < s.base || s.pinAt(p.number) == p {
			return
		}
		p.confirmedAt.Store(0)
		p.logsAt.Store(0)
	}
}

// publish publishes the view of the pins, counted on them as they are now
// (spec §6.5), with the pins they replaced unstamped, then signals the
// committed move (pendingMove) if any.
func (t *ChainTracker) publish() {
	pub := t.state.Load()
	s := t.newFeedState(t.pins)
	t.setView(s)
	s.logs = t.logsHeadOf(s)
	t.unstamp(pub.pins, s)
	t.stamp(s)
	if head := t.head(); head != nil && pub.head() != head && !t.fetch.bloom.empty(head) {
		t.txHeadAt.Store(time.Now().UnixNano())
	}
	old := t.state.Swap(s)
	close(old.changed)
	t.published(old, s, true)
	if mv := t.pendingMove; mv != nil {
		t.pendingMove = nil
		t.signalMove(*mv)
	}
}

// shows reports whether s publishes path as its pins.
func (s *feedState) shows(path []*node) bool {
	if len(s.pins) != len(path) {
		return false
	}
	return len(path) == 0 || s.pins[0] == path[0].h && s.head() == path[len(path)-1].h
}

// published records the signals of a state swap from old to s (spec §15.3,
// §17) and feeds the block time. pinsMoved: s holds new pins, checked for
// parentHash linkage. A pin old held at its number was checked when old
// was published, so only the new pins at the top and at the bottom are
// checked against the pin below them, and the bad link last found while s
// still holds it: each move counts while the pins stay unlinked.
func (t *ChainTracker) published(old, s *feedState, pinsMoved bool) {
	if pinsMoved {
		fresh := func(i int) bool { return old.pinAt(s.pins[i].number) != s.pins[i] }
		unlinked := func(i int) bool { return s.pins[i].parentHash != s.pins[i-1].hash }
		bad := 0
		i := len(s.pins) - 1
		for ; i > 0 && fresh(i) && bad == 0; i-- {
			if unlinked(i) {
				bad = i
			}
		}
		for j := 0; j < i && fresh(j) && bad == 0; j++ {
			if unlinked(j + 1) {
				bad = j + 1
			}
		}
		if p := t.badLink; bad == 0 && p != nil {
			if i, ok := position(s.pins, p.number); ok && i > 0 && s.pins[i] == p && unlinked(i) {
				bad = i
			}
		}
		t.badLink = nil
		if bad > 0 {
			below, p := s.pins[bad-1], s.pins[bad]
			t.badLink = p
			common.ViolateInvariant(t.network.Logger(), t.projectId(), t.networkLabel(), common.InvariantPinsUnlinked).
				Str("group", t.group).Uint64("block", p.number).Str("blockHash", hexHash(p.hash)).
				Str("parentHash", hexHash(p.parentHash)).Uint64("below", below.number).Str("belowHash", hexHash(below.hash)).
				Msg("chain tracker published pins that are not one parentHash chain")
		}
	}
	h, prev := s.viewHead(), old.viewHead()
	// Only a pins move or a guarantee lowers the view (spec §6.5 Head rule
	// 5): a Head that fell while its pin stands and within the guarantee is
	// a bug of the view.
	if h != nil && prev != nil && h.number < prev.number && s.pinAt(prev.number) == prev && (s.backing.guarantee <= 0 || prev.number <= uint64(s.backing.guarantee)) {
		common.ViolateInvariant(t.network.Logger(), t.projectId(), t.networkLabel(), common.InvariantLatestRegressed).
			Str("group", t.group).Uint64("head", h.number).Uint64("previous", prev.number).Str("previousHash", hexHash(prev.hash)).
			Msg("chain tracker view fell below a Head that is still pinned")
	}
	if h != nil {
		telemetry.GaugeHandle(telemetry.MetricHeadFirmLagBlocks, t.projectId(), t.networkLabel(), t.laneLabel()).Set(float64(h.number - min(s.firm, h.number)))
	}
	if h != nil && h != prev {
		if seen := t.clock.sightOf(h.number); !seen.IsZero() && (prev == nil || h.number > prev.number) {
			telemetry.ObserverHandle(telemetry.MetricHeadViewLagSeconds, t.projectId(), t.networkLabel(), t.laneLabel()).Observe(time.Since(seen).Seconds())
		}
	}
	t.sampleView(s)
	if t.selector != "" {
		if h != nil && (prev == nil || h.number > prev.number) {
			t.reachedMu.Lock()
			// A Head that fell and rises again reaches those numbers anew.
			for len(t.reached) > 0 && t.reached[len(t.reached)-1].number >= h.number {
				t.reached = t.reached[:len(t.reached)-1]
			}
			t.reached = append(t.reached, clockSight{number: h.number, at: time.Now()})
			if over := len(t.reached) - t.window; over > 0 {
				t.reached = slices.Delete(t.reached, 0, over)
			}
			t.reachedMu.Unlock()
		}
		return
	}
	t.setConfirmLag(s)
	if h != nil && h != prev {
		telemetry.GaugeHandle(telemetry.MetricNetworkSubscriptionLastHeadTimestamp, t.projectId(), t.networkLabel()).SetToCurrentTime()
		// The state probes run on each change of the network-wide Head
		// (spec §6.11 Probe).
		if p := stateProberFor(t.network); p != nil {
			p.latestChanged()
		}
	}
}

// setConfirmLag exports the network-wide tracker's confirm lag: 0 while
// its network has no poll demand (spec §6.8 no alert from quiet), when no
// poll moves the pins. It runs on the tracker only.
func (t *ChainTracker) setConfirmLag(s *feedState) {
	lag := 0
	n, ok := t.network.(interface{ PollDemandActive() bool })
	if len(s.pins) > 0 && (!ok || n.PollDemandActive()) {
		lag = len(s.pins) - 1 - s.view
	}
	telemetry.GaugeHandle(telemetry.MetricChainTrackerConfirmLagBlocks, t.projectId(), t.networkLabel()).Set(float64(lag))
}

// Quieted sets the confirm lag again once the network lost its poll
// demand: on the tracker, so it lands after any write that read demand.
func (t *ChainTracker) Quieted() {
	t.mb.put(trackerMsg{kind: msgCall, fn: func() { t.setConfirmLag(t.state.Load()) }})
}

// laneLabel is the tracker's lane as metrics label it: "all" for the
// network-wide tracker.
func (t *ChainTracker) laneLabel() string {
	if t.group == "" {
		return "all"
	}
	return t.group
}

// arrivalSeen is a source voter's highest number the network-wide tracker
// took from it, the send of its latest fetch at that number (at, zero when
// only pushes brought it), which bounds when the voter lacked the next
// block, and the averages of both arrival bounds (ok once sampled).
type arrivalSeen struct {
	top           uint64
	at            time.Time
	hit, miss     time.Duration
	hitOk, missOk bool
}

// arrivalEMA folds sample d into average avg at the weight of one block in
// 8, as the clock's round trips (sampleRTT); the first sample is the
// average.
func arrivalEMA(avg time.Duration, ok bool, d time.Duration) time.Duration {
	if !ok {
		return d
	}
	return avg + (d-avg)/8
}

// observeDelays records, for a source header on the network-wide tracker
// only (lanes see the same headers), how long after its timestamp it
// reached this instance (msg.recv, before the mailbox; whole-second
// timestamps read up to 1 s high on chains faster than 1 s):
//   - erpc_head_sight_delay_seconds, once per number above the top sight,
//     by the channel that brought it;
//   - erpc_head_arrival_delay_seconds, each source voter's average over the
//     numbers it rises to: hit, its first answer that held h (an upper
//     bound for a fetch); miss, the send of its last fetch below h (a lower
//     bound). Its first answer bounds nothing. A gauge, not a histogram:
//     one series per voter and bound.
func (t *ChainTracker) observeDelays(msg trackerMsg, h *chainHeader) {
	if msg.vote != voteSource || msg.via == HeaderHeld || msg.recv.IsZero() {
		return
	}
	ts := time.Unix(int64(h.timestamp), 0)
	recv := max(msg.recv.Sub(ts), 0)
	project, network := t.projectId(), t.networkLabel()
	if top := t.clock.top(); top > 0 && h.number > top {
		telemetry.ObserverHandle(telemetry.MetricHeadSightDelaySeconds, project, network, msg.via.label()).Observe(recv.Seconds())
	}
	a, ok := t.arrivals[msg.upstream]
	if ok && h.number < a.top {
		return
	}
	next := a
	if !msg.via.pushed() {
		next.at = msg.at
	} else if !ok || h.number > a.top {
		next.at = time.Time{}
	}
	if ok && h.number > a.top {
		next.hit, next.hitOk = arrivalEMA(a.hit, a.hitOk, recv), true
		telemetry.GaugeHandle(telemetry.MetricHeadArrivalDelaySeconds, project, network, msg.upstream, "hit").Set(next.hit.Seconds())
		if a.at.After(ts) {
			next.miss, next.missOk = arrivalEMA(a.miss, a.missOk, a.at.Sub(ts)), true
			telemetry.GaugeHandle(telemetry.MetricHeadArrivalDelaySeconds, project, network, msg.upstream, "miss").Set(next.miss.Seconds())
		}
	}
	next.top = h.number
	t.arrivals[msg.upstream] = next
}

// exportOff sets erpc_head_clock_offset_blocks to the clock's offset when
// it moved: where the ladder's last rung aims, in block times after the
// predicted sight (headClock.off); on a slot chain, where its probe aims
// after the slot's timestamp (headClock.aim).
func (t *ChainTracker) exportOff() {
	off := t.clock.off
	if t.clock.arrival {
		off = float64(t.clock.aim) / float64(t.sampledBlockTime())
	}
	if off != t.offShown {
		t.offShown = off
		telemetry.GaugeHandle(telemetry.MetricHeadClockOffsetBlocks, t.projectId(), t.networkLabel(), t.laneLabel()).Set(off)
	}
}

// sampleView hands each new view Head of the network-wide tracker to the
// network: its block time (spec §6.7) takes only headers the view reached,
// so a lagging or bogus source header never is a sample, and the lag
// reference never stands below it (§6.6).
func (t *ChainTracker) sampleView(s *feedState) {
	h := s.viewHead()
	if t.selector != "" || h == nil || h == t.sampled || h.timestamp == 0 {
		return
	}
	t.sampled = h
	if n, ok := t.network.(interface{ EvmViewHeadMoved(number, timestamp int64) }); ok {
		t.callNetwork("view-head", func() { n.EvmViewHeadMoved(int64(h.number), int64(h.timestamp)) })
	}
}

// pinBacking is the pins' count of votes (spec §6.5): for each counted
// vote and decided settle answer, the index of the highest pin it backs
// and its vendor, a vote backing every pin on its branch at or below it;
// how many pins, from the lowest, no counted vote disputes; and the lane's
// number facts the view reads with them.
type pinBacking struct {
	// pins are the headers of the pins it counts, its indexes theirs.
	pins  []*chainHeader
	backs []pinBack // by index, ascending
	// need is q.Of(hash voters); voters is how many hash voters there are;
	// vendors is how many vendors the network's upstreams name.
	need, voters, vendors int
	// holders and guarantee are the lane's (HashVoters): the q-th highest
	// holder number, and the cap of the guarantee subsets, 0 none.
	holders, guarantee int64
	// undisputed is how many pins, from the lowest, no counted vote
	// disputes (backingOf), walking ones included; a pin above them has a
	// hash voter on another branch the pinned one does not outweigh, or
	// may yet be reorged away.
	undisputed int
	// served is the highest pin index Head may reach by its votes: one
	// counted vote at or above a pin whose header hashes to its hash, else
	// need votes (a hash no recompute proves is one upstream's word,
	// §19 U8 with integrity off); -1 none.
	served int
}

// pinBack is one counted vote: the highest pin it backs and its vendor.
type pinBack struct {
	i      int
	vendor string
}

// atLeast is the index of the first back at or above pin index i.
func (b *pinBacking) atLeast(i int) int {
	first, _ := slices.BinarySearchFunc(b.backs, i, func(p pinBack, i int) int { return p.i - i })
	return first
}

// head is the view's Head before rule 5 (spec §6.5): the index of the
// highest pin one counted vote backs, hash-proven, else need votes back,
// undisputed and at most the guarantee; -1 while no pin is.
func (b *pinBacking) head() int {
	if len(b.backs) == 0 || b.served < 0 {
		return -1
	}
	i := min(b.served, b.undisputed-1)
	if b.guarantee > 0 {
		g, at := position(b.pins, uint64(b.guarantee))
		if !at {
			g--
		}
		if g < 0 {
			return -1
		}
		i = min(i, g)
	}
	return i
}

// base is the number of the lowest pin, 0 while none is.
func (b *pinBacking) base() uint64 {
	if len(b.pins) == 0 {
		return 0
	}
	return b.pins[0].number
}

// firm is the view's Firm for a Head at index head: the highest block at
// or below it that q voters hold, by need counted votes at or above it or
// by the lane's holder numbers; 0 while neither knows one.
func (b *pinBacking) firm(head int) uint64 {
	if head < 0 {
		return 0
	}
	top := b.pins[head].number
	var firm uint64
	if need := max(b.need, 1); len(b.backs) >= need {
		firm = b.pins[b.backs[len(b.backs)-need].i].number
	}
	if b.holders > 0 {
		firm = max(firm, uint64(b.holders))
	}
	return min(firm, top)
}

// confirms reports whether the pin at n is PinFresh (spec §6.5): backed by
// q counted votes and the evidence quorum of vendors, and undisputed.
func (b *pinBacking) confirms(n uint64) bool {
	i, ok := position(b.pins, n)
	if !ok || i >= b.undisputed {
		return false
	}
	backs := b.backs[b.atLeast(i):]
	if len(backs) < max(b.need, 1) {
		return false
	}
	var vendors []string
	for _, p := range backs {
		if !slices.Contains(vendors, p.vendor) {
			vendors = append(vendors, p.vendor)
		}
	}
	return meetsEvidence(len(vendors), b.vendors)
}

// same reports whether b and o count the same votes, hash voters and lane
// numbers over the same pins.
func (b *pinBacking) same(o *pinBacking) bool {
	return o != nil && b.base() == o.base() && b.need == o.need && b.voters == o.voters && b.vendors == o.vendors &&
		b.holders == o.holders && b.guarantee == o.guarantee && b.undisputed == o.undisputed && b.served == o.served && slices.Equal(b.backs, o.backs)
}

// backingOf counts the votes backing each pin, pins their headers. A
// decided settle's answer on the pinned branch backs the whole branch the
// settle chose, so a split the settle decided flows at once. A vote off
// the pins disputes the pins above its fork point only while the pinned
// branch there has fewer than need counted votes, or no more than the
// votes off it at or below that point: the fork choice weighed those
// votes, and a lone minority vote never holds back the block a majority
// backs (rule 2); a branch it may yet win stays disputed (rule 1).
func (t *ChainTracker) backingOf(pins []*chainHeader) *pinBacking {
	vt := t.vendorTable()
	b := &pinBacking{pins: pins, need: t.voters.Need, voters: len(t.voters.Hash), vendors: vt.Distinct, holders: t.voters.Holders, guarantee: t.voters.Guarantee}
	if t.voters.all {
		b.voters = 1
	}
	path := t.pins
	if len(path) == 0 {
		return b
	}
	head := len(path) - 1
	b.undisputed = len(path)
	// pinUnder is the index of the highest pin n descends from; -1 none.
	pinUnder := func(n *node) int {
		for a := n; a != nil && a.h.number >= path[0].h.number; a = a.parent {
			if i, ok := position(path, a.h.number); ok && path[i] == a {
				return i
			}
		}
		return -1
	}
	// backs adds the highest pin n backs, at most upTo; a decided answer
	// that holds the pinned branch backs it up to the head it decided.
	backs := func(v voter, answer bool, upTo int) {
		i := pinUnder(v.n)
		if i < 0 {
			return
		}
		if answer && (path[i] == v.n || i == head) {
			i = head
		}
		if i = min(i, upTo); i < 0 {
			return
		}
		b.backs = append(b.backs, pinBack{i, vt.Of[v.who]})
	}
	votes := t.baseVotes()
	var forks []int
	pinRoot := t.pinRoot()
	for _, v := range votes {
		backs(v, false, head)
		// A vote in a tree without the pins disputes nothing: that tree
		// takes the pins only by a re-anchor on more than half the voters
		// (pick), whose move taps replay as a reorg.
		if t.conflicts(v.n) && t.rootOf(v.n) == pinRoot {
			forks = append(forks, pinUnder(v.n))
		}
	}
	if answers := t.decidedAnswers(votes); len(answers) > 0 {
		decided := pinUnder(t.settle.head)
		for _, a := range answers {
			backs(a, true, decided)
		}
	}
	slices.SortFunc(b.backs, func(x, y pinBack) int { return x.i - y.i })
	b.served = -1
	if n := len(b.backs); n > 0 {
		floor := -1
		if need := max(b.need, 1); n >= need {
			floor = b.backs[n-need].i
		}
		b.served = floor
		for i := b.backs[n-1].i; i > floor; i-- {
			if t.servesAlone(path[i].h) {
				b.served = i
				break
			}
		}
	}
	slices.Sort(forks)
	for j, f := range forks {
		if held := len(b.backs) - b.atLeast(f+1); held < max(b.need, 1) || held <= j+1 {
			b.undisputed = min(b.undisputed, f+1)
			break
		}
	}
	for u, nd := range t.pending {
		if t.alive(nd) && t.walking(nd) && t.counts(u) {
			b.undisputed = min(b.undisputed, pinUnder(nd)+1)
		}
	}
	return b
}

// setView computes s's view on the pins, s.pins their headers (spec
// §6.5): Head is the highest pin one counted hash vote backs, undisputed
// and within every guarantee, or the previous Head while that one is
// still pinned, higher and within the guarantee, so only a pins move or a
// guarantee lowers it; Firm is the highest block at or below Head that q
// voters hold.
func (t *ChainTracker) setView(s *feedState) {
	b := t.backingOf(s.pins)
	s.backing, s.view = b, b.head()
	prev := t.state.Load()
	if ph := prev.viewHead(); ph != nil && (b.guarantee <= 0 || ph.number <= uint64(b.guarantee)) {
		if i, ok := position(s.pins, ph.number); ok && s.pins[i] == ph {
			s.view = max(s.view, i)
		}
	}
	s.firm = b.firm(s.view)
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// oldestEvidenceFirst orders voters ids by their evidence time on the
// latest axis (common.EvidenceAt), oldest first, stably: report is a
// voter's newest report here, the Ask half the network's.
func (t *ChainTracker) oldestEvidenceFirst(ids []string, report func(string) time.Time) {
	var asked map[string]time.Time
	if n, ok := t.network.(interface {
		EvmLatestAskAt(ids []string) map[string]time.Time
	}); ok {
		t.callNetwork("ask-times", func() { asked = n.EvmLatestAskAt(ids) })
	}
	at := make(map[string]time.Time, len(ids))
	for _, u := range ids {
		at[u] = common.EvidenceAt(report(u), asked[u])
	}
	slices.SortStableFunc(ids, func(x, y string) int { return at[x].Compare(at[y]) })
}

// finalizedHead is the lane's Head.Finalized, 0 while unknown or when the
// network has no Head.
func (t *ChainTracker) finalizedHead() (fin int64) {
	if t.laneHead == nil {
		return 0
	}
	t.callNetwork("finalized", func() { fin = t.laneHead().Finalized })
	return fin
}

// ceilingLeft reports whether a cursor at number n names a height
// upstreams reported and no longer do (spec §10.1, §19 C16): at or below
// the highest network-wide ceiling this instance saw, and that ceiling has
// stood below n for W since its last fall; since a fall it only rose, so
// it stayed below n. A cursor above every height seen waits (§19 D3).
// Until then, wait is when to look again, 0 while no fall can end it. The
// network-wide Head is published, so this takes no lock the tracker holds.
func (t *ChainTracker) ceilingLeft(n uint64) (left bool, wait time.Duration) {
	nw, ok := t.network.(common.EvmNetwork)
	if !ok {
		return false, 0
	}
	var h common.EvmHead
	t.callNetwork("network-ceiling", func() { h = nw.EvmLaneHead("", "") })
	if h.Ceiling <= 0 || n <= uint64(h.Ceiling) || n > uint64(h.CeilingPeak) || h.CeilingFellAt.IsZero() {
		return false, 0
	}
	if wait = time.Until(h.CeilingFellAt.Add(t.W())); wait > 0 {
		return false, wait
	}
	return true, 0
}

// callNetwork runs a call into the network's head code from the tracker's
// goroutine. A panic there is counted and dropped, so it never fails the
// message being handled: a bug outside the tracker would otherwise reset it
// every 3 messages.
func (t *ChainTracker) callNetwork(what string, fn func()) {
	defer func() {
		if rec := recover(); rec != nil {
			telemetry.MetricUnexpectedPanicTotal.WithLabelValues("chain-tracker-"+what,
				fmt.Sprintf("project:%s network:%s", t.projectId(), t.networkLabel()), common.ErrorFingerprint(rec)).Inc()
			t.network.Logger().Error().Interface("panic", rec).Str("stack", string(debug.Stack())).
				Str("network", t.networkLabel()).Msg("chain tracker call into the network panicked")
		}
	}()
	fn()
}

// gateSend republishes the pins' view when it, the pins PinFresh covers or
// the hash voters moved while the pins stayed: a vote moved up the pinned
// branch or started a walk off it, a hash vote aged past W, or a holder
// number moved Firm. A change taps cannot see (Firm, the counts behind
// PinFresh) keeps the state's changed channel, so no tap wakes for it; the
// Head moving, or the last hash voter leaving or the first arriving (tap
// start and the gRPC stall rule read it), wakes them. Pins a move
// committed but did not publish (its publish panicked) publish in full.
func (t *ChainTracker) gateSend() {
	pub := t.state.Load()
	if len(t.pins) > 0 && !pub.shows(t.pins) {
		t.publish()
		return
	}
	if mv := t.pendingMove; mv != nil {
		t.pendingMove = nil
		t.signalMove(*mv)
	}
	if len(pub.pins) == 0 {
		return
	}
	s := &feedState{base: pub.base, pins: pub.pins, changed: pub.changed, nulls: t.nulls}
	t.setView(s)
	if s.view == pub.view && s.firm == pub.firm && s.backing.same(pub.backing) {
		return
	}
	if s.view == pub.view && (s.backing.voters > 0) == (pub.backing.voters > 0) {
		s.logs = pub.logs
		t.state.Store(s)
		if h := s.viewHead(); h != nil {
			telemetry.GaugeHandle(telemetry.MetricHeadFirmLagBlocks, t.projectId(), t.networkLabel(), t.laneLabel()).Set(float64(h.number - min(s.firm, h.number)))
		}
		return
	}
	s.changed = make(chan struct{})
	s.logs = t.logsHeadOf(s)
	t.stamp(s)
	old := t.state.Swap(s)
	close(old.changed)
	t.published(old, s, false)
}

// reset empties the tracker; a pending settle reports undecided.
func (t *ChainTracker) reset() {
	if s := t.settle; s != nil {
		s.notify(settleUnanswered)
	}
	t.clear()
	t.held.Range(func(k, _ any) bool { t.held.Delete(k); return true })
	t.receipts.Range(func(k, _ any) bool { t.receipts.Delete(k); return true })
	t.receiptsOrder = nil
	t.anchorMu.Lock()
	t.anchors.Range(func(k, _ any) bool { t.anchors.Delete(k); return true })
	t.anchorNumbers, t.anchorVotes = nil, nil
	t.anchorMu.Unlock()
	t.publish()
	t.publishTrees()
}

// recordAnchors keeps the newest reorgWindow finalized anchors, each with
// the hashes vendors answered for it; HashAt serves them only below the
// window. Any goroutine may call it.
func (t *ChainTracker) recordAnchors(as []anchor) {
	t.anchorMu.Lock()
	defer t.anchorMu.Unlock()
	if t.anchorVotes == nil {
		t.anchorVotes = make(map[int64][]anchorVote)
	}
	for _, a := range as {
		votes, ok := t.anchorVotes[a.number]
		if !ok {
			t.anchorNumbers = append(t.anchorNumbers, a.number)
		}
		i := slices.IndexFunc(votes, func(v anchorVote) bool { return v.hash == a.hash })
		if i < 0 {
			votes = append(votes, anchorVote{hash: a.hash})
			i = len(votes) - 1
		}
		if !slices.Contains(votes[i].vendors, a.vendor) {
			votes[i].vendors = append(votes[i].vendors, a.vendor)
		}
		t.anchorVotes[a.number] = votes
		t.anchors.Store(a.number, anchorOf(votes, t.vendorTable().Distinct))
	}
	for len(t.anchorNumbers) > t.window {
		t.anchors.Delete(t.anchorNumbers[0])
		delete(t.anchorVotes, t.anchorNumbers[0])
		t.anchorNumbers = t.anchorNumbers[1:]
	}
}

// anchorOf is the hash most vendors answered for one finalized number:
// agreed once its vendors meet the evidence quorum and outnumber any other
// hash's.
func anchorOf(votes []anchorVote, networkVendors int) *anchorEntry {
	best, second := 0, 0
	for i, v := range votes {
		switch n := len(v.vendors); {
		case n > len(votes[best].vendors):
			best, second = i, len(votes[best].vendors)
		case i != best && n > second:
			second = n
		}
	}
	n := len(votes[best].vendors)
	return &anchorEntry{hash: votes[best].hash, agreed: meetsEvidence(n, networkVendors) && n > second}
}

// receiptsCap bounds held receipts when their blocks name no number: every
// height of the floor, each with its orphans.
func (t *ChainTracker) receiptsCap() int {
	return (t.window + 1) * (1 + maxOrphansPerHeight)
}

// --- indexer.ChainFeed ---

// Head is a new tap's start: the view's Head while a hash voter exists,
// else its next change; fill moving the pins' base is not one. After a wait
// the tap starts after the pins' head as it waited, the newest block it
// could have known, so a Head that moves several blocks up still sends
// every block pinned since; with no pin then, or one a reorg replaced, the
// new Head is the tap's first block.
func (t *ChainTracker) Head(ctx context.Context) (indexer.Cursor, error) {
	return t.HeadAsOf()(ctx)
}

// HeadAsOf is Head fixed as of the call: the view's Head then, or the wait
// for its next change from then. A ws subscribe takes it before the client
// has the subscription id, so its tap sends every block the view reaches
// after that, however late its loop runs (spec §10.2). It keeps no state
// past the call but the headers it starts from.
func (t *ChainTracker) HeadAsOf() func(context.Context) (indexer.Cursor, error) {
	s := t.state.Load()
	prev := s.viewHead()
	if prev != nil && s.backing.voters > 0 {
		c := prev.cursor()
		return func(context.Context) (indexer.Cursor, error) { return c, nil }
	}
	known, changed := s.head(), s.changed
	return func(ctx context.Context) (indexer.Cursor, error) { return t.nextHead(ctx, prev, known, changed) }
}

// nextHead waits for the view's Head to move off prev, from the state
// whose changed channel is changed and whose pins' head was known.
func (t *ChainTracker) nextHead(ctx context.Context, prev, known *chainHeader, changed <-chan struct{}) (indexer.Cursor, error) {
	for {
		select {
		case <-ctx.Done():
			return indexer.Cursor{}, ctx.Err()
		case <-changed:
		}
		s := t.state.Load()
		changed = s.changed
		h := s.viewHead()
		if h == nil || h == prev {
			continue
		}
		switch {
		case known != nil && known.number < h.number && s.pinned(known.cursor()) != nil:
			return known.cursor(), nil
		case h.number == 0:
			return h.cursor(), nil
		}
		return s.parentOf(s.view), nil
	}
}

// HashVoting reports whether the tracker's lane has a hash voter now (spec
// §6.1); a network without intake always has.
func (t *ChainTracker) HashVoting() bool {
	return t.state.Load().backing.voters > 0
}

// Read returns the next non-empty batch from c (spec §9.1), by the first
// case that matches:
//   - c pinned, or the parent of the lowest pin: the pins above it;
//   - c held, or fetched, under another number: out of range;
//   - c below the window: out of range;
//   - c held in the pins' tree: c's branch reverted down to the fork
//     point, the pins above the fork point applied;
//   - c held in another tree: a wait while fill may link it; out of range
//     once that tree's fill ended and the pins' fill ended or passed
//     below it;
//   - c not held, above the head: a wait for the head; out of range once
//     c names a height upstreams reported and no longer do (ceilingLeft);
//   - c not held, below the lowest pin while fill has not reached the
//     window base: c fetched by hash once; older than the window below the
//     head by header time, or null from every upstream, out of range at
//     once, else as the case below;
//   - c not held, inside the window: a wait for fill down to c.Number,
//     then c fetched by hash: found, it is held and filled as above, or
//     out of range when the window no longer holds it; null from every
//     upstream, out of range; any other failure, fetched again after the
//     key's backoff.
//
// While Read waits on fill, fill runs below reorgWindow, and past the cap
// of the tree that holds c (wantFill).
//
// Read waits only on the state the tracker publishes, and the tracker
// never waits on a Read.
//
// With o.MayMatch, every block the tap needs carries its receipts: Applied
// ends before the first block whose receipts are not held yet, and Read
// waits for them, fetched by hash, as it does for the receipts of Reverted
// blocks. A new head alone does not restart that wait.
func (t *ChainTracker) Read(ctx context.Context, c indexer.Cursor, o indexer.ReadOpts) (indexer.Batch, error) {
	fetched, probed := false, false
	var retryAt time.Time
	rr := &readReceipts{o: o, got: make(map[[32]byte]*heldReceipts)}
	var job *receiptsJob
	var stalled *chainHeader // a block whose job ended without receipts
	var unfill func()        // set while the Read holds fill below reorgWindow
	defer func() {
		t.leaveJob(job)
		if unfill != nil {
			unfill()
		}
	}()
	for {
		s, tr := t.state.Load(), t.trees.Load()
		rr.missing = nil
		b, step, err := t.readAt(s, tr, c, rr)
		if err != nil || len(b.Applied) > 0 || len(b.Reverted) > 0 {
			return b, err
		}
		fills := step == readWaitFill || step == readBelowBase
		switch {
		case fills && unfill == nil:
			unfill = t.wantFill(c.Hash)
		case !fills && unfill != nil:
			unfill()
			unfill = nil
		}
		if step == readBelowBase && !probed {
			probed = true
			if err := t.probeBelow(ctx, c, s.head()); err != nil {
				return indexer.Batch{}, err
			}
			continue
		}
		var retry <-chan time.Time
		var receipts <-chan struct{}
		var ceiling <-chan time.Time
		if step == readWaitHead {
			left, wait := t.ceilingLeft(c.Number)
			if left {
				return indexer.Batch{}, indexer.OutOfRangeError{Reason: indexer.OutOfRangeCursorUnknown}
			}
			if wait > 0 {
				ceiling = time.After(wait)
			}
		}
		if m := rr.missing; m != nil && m != stalled {
			if job == nil || job.h != m {
				t.leaveJob(job)
				if job = t.joinJob(ctx, m); job == nil {
					return indexer.Batch{}, ctx.Err()
				}
			}
			receipts = job.done
		}
		if step == readFetch {
			if wait := time.Until(retryAt); wait > 0 {
				retry = time.After(wait)
			} else if !fetched {
				if retryAt, err = t.fetchCursor(ctx, c); err != nil {
					return indexer.Batch{}, err
				}
				fetched = retryAt.IsZero()
				continue
			}
		}
		trees := tr.changed
		if step == readWaitPins {
			trees = nil
		}
		select {
		case <-ctx.Done():
			return indexer.Batch{}, ctx.Err()
		case <-s.changed:
			stalled = nil
		case <-trees:
		case <-retry:
		case <-ceiling:
		case <-receipts:
			if job.res != nil {
				rr.got[job.h.hash] = job.res
			} else {
				stalled = job.h
			}
			job = nil
			continue
		}
		fetched = false
	}
}

// readReceipts is what one Read asks of receipts: the tap's ReadOpts, the
// receipts fetched for it that the feed does not hold, and the first block
// whose receipts it lacks.
type readReceipts struct {
	o       indexer.ReadOpts
	got     map[[32]byte]*heldReceipts
	missing *chainHeader
}

// lacks reports whether the tap needs h's receipts and has none; with
// them, blk carries them.
func (rr *readReceipts) lacks(t *ChainTracker, h *chainHeader, blk *indexer.Block) bool {
	if !t.tapNeeds(rr.o, h) {
		return false
	}
	r := rr.got[h.hash]
	if r == nil {
		r = t.heldReceiptsOf(h.hash)
	}
	if r == nil {
		return true
	}
	blk.Receipts = r.raw
	return false
}

// readStep is what a Read without a batch does next.
type readStep uint8

const (
	readWaitPins  readStep = iota // until the pins change
	readWaitTrees                 // until the pins or the held trees change
	readWaitHead                  // as readWaitTrees, c not held, above the head
	readWaitFill                  // as readWaitTrees, while fill may place c
	readBelowBase                 // as readWaitFill, c not held, below the lowest pin
	readFetch                     // fetch c by hash
)

// readAt is one pass of Read's cases over one published state.
func (t *ChainTracker) readAt(s *feedState, tr *treeState, c indexer.Cursor, rr *readReceipts) (indexer.Batch, readStep, error) {
	head := s.head()
	if head == nil {
		return indexer.Batch{}, readWaitPins, nil
	}
	if i, ok := position(s.pins, c.Number); ok && s.pins[i].hash == c.Hash {
		return t.applied(s, i+1, rr), readWaitPins, nil
	}
	if c.Number < s.base && s.pins[0].parentHash == c.Hash {
		return t.applied(s, 0, rr), readWaitPins, nil
	}
	held := t.heldHeader(c.Hash)
	if held != nil && held.number != c.Number {
		return indexer.Batch{}, readWaitPins, indexer.OutOfRangeError{Reason: indexer.OutOfRangeCursorUnknown}
	}
	if tr.state != s {
		// The trees of these pins are not published yet.
		return indexer.Batch{}, readWaitTrees, nil
	}
	if c.Number < s.base && t.baseFinal(s, tr) {
		return indexer.Batch{}, readWaitPins, indexer.OutOfRangeError{Reason: indexer.OutOfRangeBelowWindow}
	}
	if held != nil {
		return t.revert(s, tr, held, rr)
	}
	if c.Number > head.number {
		return indexer.Batch{}, readWaitHead, nil
	}
	if c.Number < s.base {
		return indexer.Batch{}, readBelowBase, nil
	}
	return indexer.Batch{}, readFetch, nil
}

// applied is the pins from index from to the view's Head, at most
// reorgWindow of them, ending before the first block whose receipts the tap
// needs and lacks; empty while from is above the Head. A block is
// deliverable to a logs tap no sooner than the blocks before it whose
// receipts the tap needs: a hole the tap waited on carries its Read's
// stamp to every block after it, here up to reorgWindow back and through
// the batch, while a tap that needs no hole measures from the stamps
// alone.
func (t *ChainTracker) applied(s *feedState, from int, rr *readReceipts) indexer.Batch {
	if s.viewHead() == nil || from > s.view {
		return indexer.Batch{}
	}
	logs := rr.o.MayMatch != nil
	var prev time.Time
	for i := from - 1; logs && i >= max(0, from-t.window); i-- {
		c := s.pins[i]
		if at := c.logsAt.Load(); at != 0 && time.Unix(0, at).After(prev) && t.tapNeeds(rr.o, c) {
			prev = time.Unix(0, at)
		}
	}
	last := min(s.view, from+t.window-1)
	b := indexer.Batch{Applied: make([]indexer.Block, 0, last-from+1)}
	for _, p := range s.pins[from : last+1] {
		blk := p.block()
		if rr.lacks(t, p, &blk) {
			if len(b.Applied) == 0 {
				rr.missing = p
			}
			break
		}
		// Only a tap that read p's receipts stamps when they became
		// deliverable, so another tap waiting on them is not measured from
		// this one's pass.
		if !logs {
			blk.Ready = p.ready(false)
		} else if t.tapNeeds(rr.o, p) {
			blk.Ready = p.ready(true)
		} else {
			blk.Ready = p.logsReady()
		}
		if blk.Ready.Before(prev) {
			blk.Ready = prev
		}
		prev = blk.Ready
		b.Applied = append(b.Applied, blk)
	}
	if len(b.Applied) == 0 {
		return indexer.Batch{}
	}
	end := b.Applied[len(b.Applied)-1]
	b.Next = indexer.Cursor{Number: end.Number, Hash: end.Hash}
	return b
}

// revert places a held cursor h. Down its parents it meets a pin, or the
// parent of the lowest pin, the fork point: h's branch reverts down to it
// and the confirmed pins above it apply. A branch that only extends the
// head, or a fork point at or above the confirmed head, waits instead. Or
// it meets its tree's root: unlinked, which sends nothing, so it waits on
// no receipts of the branch (spec §10.1).
func (t *ChainTracker) revert(s *feedState, tr *treeState, h *chainHeader, rr *readReceipts) (indexer.Batch, readStep, error) {
	var branch []*chainHeader
	var from int
	for x := h; ; {
		branch = append(branch, x)
		if x.parentHash == s.pins[0].parentHash {
			from = 0
			break
		}
		if x.number == 0 {
			return t.unlinked(tr, x)
		}
		parent := t.heldHeader(x.parentHash)
		if parent == nil {
			if p := s.pinAt(s.nulls.below(x.number)); p != nil && p.hash == x.parentHash {
				parent = p
			}
		}
		if parent == nil || !s.nulls.links(parent, x) {
			return t.unlinked(tr, x)
		}
		if i, ok := position(s.pins, parent.number); ok && s.pins[i].hash == parent.hash {
			from = i + 1
			break
		}
		x = parent
	}
	reverted := make([]indexer.Block, 0, len(branch))
	for _, x := range branch {
		blk := x.block()
		if rr.lacks(t, x, &blk) {
			rr.missing = x
			return indexer.Batch{}, readWaitPins, nil
		}
		reverted = append(reverted, blk)
	}
	b := t.applied(s, from, rr)
	if len(b.Applied) == 0 {
		return indexer.Batch{}, readWaitPins, nil
	}
	b.Reverted = reverted
	return b, readWaitPins, nil
}

// unlinked is a held cursor whose tree, rooted at root, does not hold the
// pins: it waits while either tree's fill may still join them, and is out
// of range once root's fill ended and the pins' fill ended or passed below
// root (spec §9.1). A root that is the pins' root joined them in an update
// whose pins move onto it in the next, so it waits on the pins.
func (t *ChainTracker) unlinked(tr *treeState, root *chainHeader) (indexer.Batch, readStep, error) {
	if tr.pinRoot != nil && tr.pinRoot.hash == root.hash {
		return indexer.Batch{}, readWaitPins, nil
	}
	if _, ended := tr.ended[root.hash]; ended && !tr.pinsMayJoin(root) {
		return indexer.Batch{}, readWaitPins, indexer.OutOfRangeError{Reason: indexer.OutOfRangeForkLeftWindow}
	}
	return indexer.Batch{}, readWaitFill, nil
}

// baseFinal reports whether the lowest pin is the window's base for good:
// block 0, or its tree's fill ended there.
func (t *ChainTracker) baseFinal(s *feedState, tr *treeState) bool {
	_, ended := tr.ended[s.pins[0].hash]
	return s.base == 0 || ended
}

// heldHeader is the held header with hash h, nil when none is.
func (t *ChainTracker) heldHeader(h [32]byte) *chainHeader {
	v, ok := t.held.Load(hexHash(h))
	if !ok {
		return nil
	}
	return v.(*chainHeader)
}

// fetchCursor fetches a Read's cursor by hash in class 3; the scheduler
// hands a found header to the tracker, and fetchCursor returns once the
// tracker handled it. The fetch is the Read's own: queued, it drops when
// its last Read leaves. Only a null answer is out of range; on any other
// failure it returns when the Read may fetch again: the end of the key's
// backoff.
func (t *ChainTracker) fetchCursor(ctx context.Context, c indexer.Cursor) (retryAt time.Time, err error) {
	unknown := indexer.OutOfRangeError{Reason: indexer.OutOfRangeCursorUnknown}
	if !t.canFetch() {
		return time.Time{}, unknown
	}
	spec := t.headerSpec(classFill, "eth_getBlockByHash", hexHash(c.Hash), "", false)
	res := t.fetch.submit(t, spec).wait(ctx)
	switch {
	case ctx.Err() != nil:
		return time.Time{}, ctx.Err()
	case errors.Is(res.err, errFetchNotFound):
		return time.Time{}, unknown
	case errors.Is(res.err, errSchedulerClosed):
		return time.Time{}, res.err
	case res.err != nil:
		if end := t.fetch.backoffEnd(spec); end.After(time.Now()) {
			return end, nil
		}
		return time.Now(), nil
	}
	if res.val.(*chainHeader).number != c.Number {
		return time.Time{}, unknown
	}
	t.Sync(ctx)
	if ctx.Err() != nil {
		return time.Time{}, ctx.Err()
	}
	// The tracker holds no answer outside the window, so a cursor it did
	// not hold at or below the head is gone for good.
	if t.heldHeader(c.Hash) == nil {
		if head := t.state.Load().head(); head == nil || c.Number <= head.number {
			return time.Time{}, indexer.OutOfRangeError{Reason: indexer.OutOfRangeBelowWindow}
		}
	}
	return time.Time{}, nil
}

// probeBelow fetches c by hash for a Read whose cursor is below the lowest
// pin while fill has not reached the window base, which can take minutes
// at one fetch per header. Older than the window below head by header
// time, or null from every upstream, c is out of range now; any other
// outcome leaves the Read waiting for fill. No tracker gets the answer, so
// fill alone places a cursor inside the window, as before.
func (t *ChainTracker) probeBelow(ctx context.Context, c indexer.Cursor, head *chainHeader) error {
	if !t.canFetch() {
		return nil
	}
	res := t.fetch.submit(nil, t.headerSpec(classFill, "eth_getBlockByHash", hexHash(c.Hash), "", false)).wait(ctx)
	h, _ := res.val.(*chainHeader)
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.Is(res.err, errSchedulerClosed):
		return res.err
	case errors.Is(res.err, errFetchNotFound), h != nil && h.number != c.Number:
		return indexer.OutOfRangeError{Reason: indexer.OutOfRangeCursorUnknown}
	case h != nil && !t.holds(head, h):
		return indexer.OutOfRangeError{Reason: indexer.OutOfRangeBelowWindow}
	}
	return nil
}

// Want registers a tap's o until release: history serves the tracker while
// any tap is open (spec §6.5 rule 1); the tracker fetches, at pin time, the
// receipts of each block o.MayMatch wants (spec §10), and fills the whole
// window while o is Resumable.
func (t *ChainTracker) Want(o indexer.ReadOpts) (release func()) {
	t.taps.Add(1)
	var id uint64
	if o.MayMatch != nil {
		t.wantMu.Lock()
		t.wantID++
		id = t.wantID
		t.wants[id] = o
		t.wantMu.Unlock()
		t.wantVersion.Add(1)
	}
	if o.Resumable {
		t.deepFill.Add(1)
	}
	t.mb.put(trackerMsg{kind: msgTick})
	var once sync.Once
	return func() {
		once.Do(func() {
			if o.MayMatch != nil {
				t.wantMu.Lock()
				delete(t.wants, id)
				t.wantMu.Unlock()
				t.wantVersion.Add(1)
			}
			if o.Resumable {
				t.deepFill.Add(-1)
			}
			t.taps.Add(-1)
			t.mb.put(trackerMsg{kind: msgTick})
		})
	}
}

// wantFill holds fill below reorgWindow, and past the cap of the tree that
// holds c, until release: for a Read that waits on fill (spec §9.1).
func (t *ChainTracker) wantFill(c [32]byte) (release func()) {
	t.deepFill.Add(1)
	t.fillMu.Lock()
	if t.fillReads == nil {
		t.fillReads = make(map[[32]byte]int)
	}
	t.fillReads[c]++
	t.fillMu.Unlock()
	t.mb.put(trackerMsg{kind: msgTick})
	return func() {
		t.fillMu.Lock()
		if t.fillReads[c]--; t.fillReads[c] == 0 {
			delete(t.fillReads, c)
		}
		t.fillMu.Unlock()
		t.deepFill.Add(-1)
		t.mb.put(trackerMsg{kind: msgTick})
	}
}

// View is one published state of the tracker, as HTTP reads and taps
// read it (spec §6.5): the lane's view, {Head, Firm}, over its pins, and
// the channel closed once a newer state is published. Every read of one
// View answers from that one state.
type View struct {
	s *feedState
}

// View loads the tracker's published state once.
func (t *ChainTracker) View() View { return View{s: t.state.Load()} }

// Head is the view's Head; ok false while no pin is.
func (v View) Head() (head indexer.Cursor, ok bool) {
	if h := v.s.viewHead(); h != nil {
		return h.cursor(), true
	}
	return indexer.Cursor{}, false
}

// Firm is the view's Firm, 0 while unknown; at most Head.
func (v View) Firm() uint64 { return v.s.firm }

// Capped is the guarantee cap when it lies below the pins while votes back
// a pin: the view has no Head then, so taps hold, and HTTP serves that
// number alone (spec §6.5); ok false otherwise.
func (v View) Capped() (n uint64, ok bool) {
	b := v.s.backing
	if b == nil || b.guarantee <= 0 || uint64(b.guarantee) >= b.base() || b.served < 0 {
		return 0, false
	}
	return uint64(b.guarantee), true
}

// Pinned reports whether c is pinned in the view's pins.
func (v View) Pinned(c indexer.Cursor) bool { return v.s.pinned(c) != nil }

// Block is the highest height at or below n that is no null round the
// view knows of: the number a tag resolves to (spec §6.5 View).
func (v View) Block(n uint64) uint64 {
	if v.s.nulls.has(n) {
		return v.s.nulls.below(n)
	}
	return n
}

// PinAt is the view's pin at height n; ok false while none is.
func (v View) PinAt(n uint64) (indexer.Cursor, bool) {
	if h := v.s.pinAt(n); h != nil {
		return h.cursor(), true
	}
	return indexer.Cursor{}, false
}

// Changed is closed once the tracker publishes a newer state than v.
func (v View) Changed() <-chan struct{} { return v.s.changed }

// ReachedAt is when the view's Head of a group tracker first reached n:
// a lane tap's block is deliverable from then (spec §10.2); zero when that
// was before the steps kept, or has not happened.
func (t *ChainTracker) ReachedAt(n uint64) time.Time {
	t.reachedMu.Lock()
	defer t.reachedMu.Unlock()
	i, _ := slices.BinarySearchFunc(t.reached, n, func(s clockSight, n uint64) int {
		switch {
		case s.number < n:
			return -1
		case s.number > n:
			return 1
		}
		return 0
	})
	if i == len(t.reached) || i == 0 && t.reached[0].number > n {
		return time.Time{}
	}
	return t.reached[i].at
}

// Tip returns the head now, without waiting.
func (t *ChainTracker) Tip() (indexer.Cursor, bool) {
	if h := t.state.Load().head(); h != nil {
		return h.cursor(), true
	}
	return indexer.Cursor{}, false
}

// Pinned reports whether c is pinned now. A tap checks each block just
// before it sends it, so a block a reorg reverted after the tap's Read is
// never sent.
func (t *ChainTracker) Pinned(c indexer.Cursor) bool { return t.state.Load().pinned(c) != nil }

// Changed is closed once the tracker publishes a newer state: the pins,
// the view's Head or its hash voters may have moved.
func (t *ChainTracker) Changed() <-chan struct{} { return t.state.Load().changed }

// TxHeadAt is when the head last moved to a block with transactions; zero
// before one. Pending-transaction sources stay silent only while it is old.
func (t *ChainTracker) TxHeadAt() time.Time {
	if at := t.txHeadAt.Load(); at != 0 {
		return time.Unix(0, at)
	}
	return time.Time{}
}

// ReorgWindow is the tracker's window in blocks.
func (t *ChainTracker) ReorgWindow() int { return t.window }

// BlockTime is the network's block time (GetNetworkBlockTime, which the
// poller's debounce reads too); health.ColdBlockTime until the first
// sample, 2 timestamp changes after the first observed header (spec §6.7).
func (t *ChainTracker) BlockTime() time.Duration {
	if bt := t.sampledBlockTime(); bt > 0 {
		return bt
	}
	return health.ColdBlockTime
}

// sampledBlockTime is the network's block time, 0 before its first sample.
func (t *ChainTracker) sampledBlockTime() time.Duration {
	if n, ok := t.network.(interface{ EvmBlockTime() time.Duration }); ok {
		return n.EvmBlockTime()
	}
	return 0
}

// W is the freshness window (health.FreshnessWindow, spec §1). Hash
// voters, the cold window, the reconciler timer, the suspension window and
// every re-arm read it.
func (t *ChainTracker) W() time.Duration {
	return health.FreshnessWindow(t.BlockTime())
}

// --- integrity.History, ChainSegment, ReceiptCache, PinReconfirmer ---

// HashAt is the pin at a number, or a finalized anchor below the window:
// inside the window the pins win.
func (t *ChainTracker) HashAt(number int64) (string, bool) {
	if t == nil || number < 0 {
		return "", false
	}
	s := t.state.Load()
	if p := s.pinAt(uint64(number)); p != nil {
		return p.hashHex, true
	}
	if e := t.anchorBelow(s, number); e != nil {
		return e.hash, true
	}
	return "", false
}

// anchorBelow is the finalized anchor at number when s pins nothing there:
// below the pins, or with no pins; nil otherwise.
func (t *ChainTracker) anchorBelow(s *feedState, number int64) *anchorEntry {
	if len(s.pins) > 0 && uint64(number) >= s.base {
		return nil
	}
	if e, ok := t.anchors.Load(number); ok {
		return e.(*anchorEntry)
	}
	return nil
}

// confirmation is how ReconfirmPin reports an anchor: PinFresh only while
// the by-number answers of vendors meeting the evidence quorum agree on it.
func (e *anchorEntry) confirmation() integrity.PinConfirmation {
	if e.agreed {
		return integrity.PinFresh
	}
	return integrity.PinRateLimited
}

// FollowedRange is the pins: one parentHash-linked chain from a root to the
// head.
func (t *ChainTracker) FollowedRange() (from, to int64, ok bool) {
	s := t.state.Load()
	if len(s.pins) == 0 {
		return 0, 0, false
	}
	return int64(s.base), int64(s.head().number), true
}

// HeaderAt is the pinned header at a height. Held data only: a consecutive
// check never triggers a fetch, and a miss means the check skips.
func (t *ChainTracker) HeaderAt(number int64) (*integrity.Header, bool) {
	if number < 0 {
		return nil, false
	}
	if p := t.state.Load().pinAt(uint64(number)); p != nil {
		return p.parsed, true
	}
	return nil, false
}

// LogsVerdict is the logs gate's verdict on a range (LogsMayExist).
type LogsVerdict uint8

const (
	LogsUnheld LogsVerdict = iota // the range is below the pins, or none is held, or no header has the hash: none judges it
	LogsNone                      // every pinned block of the range proves no log matches
	LogsMaybe                     // a block of the range may hold a matching log
	LogsOld                       // its block reached the view head w or more ago: not judged
)

// LogsMayExist is the logs gate (spec §6.4 logs gate) for an empty
// eth_getLogs answer of f over [from, to]: LogsOld when the pin at to
// reached the view head w or more ago (settled); else LogsMaybe when the
// range reaches above the pins (no header shows that block yet) or a
// pinned header there does not prove that none of its logs match
// (provesNoLogs); LogsNone when every pinned block of the range proves
// it. Held data only: it fetches nothing and locks nothing; a verdict
// bloom trust decides makes a trust check due, off the caller's path.
func (t *ChainTracker) LogsMayExist(f *logfilter.LogsFilter, from, to int64, w time.Duration) LogsVerdict {
	s := t.state.Load()
	if len(s.pins) == 0 || to < int64(s.base) {
		return LogsUnheld
	}
	if to > int64(s.head().number) {
		return LogsMaybe
	}
	// A null round at to holds no block: the pin below it ends the range.
	hi, at := position(s.pins, uint64(to))
	if !at {
		hi--
	}
	if settled(s.pins[hi], w) {
		return LogsOld
	}
	lo, _ := position(s.pins, uint64(max(from, 0)))
	lo = min(lo, hi+1)
	for _, p := range slices.Backward(s.pins[lo : hi+1]) {
		if !t.provesNoLogs(p, f.MayMatch) {
			return LogsMaybe
		}
	}
	return LogsNone
}

// lookupHashCache returns the cached immutable header summary for normalized
// 66-char lowercase key, or nil if absent.
func (t *ChainTracker) lookupHashCache(key string) *chainHeader {
	if t == nil || t.hashCache == nil {
		return nil
	}
	return t.hashCache.lookup(key)
}

// cacheHeader verifies ch against the network's chain ID (populating the
// header-format cache) and stores a lightweight, unpinned immutable summary in
// t.hashCache. Headers whose hash fails recomputation on a verified chain are
// never cached. Already-cached verified hashes return immediately without
// re-verifying or allocating.
func (t *ChainTracker) cacheHeader(ch *chainHeader) {
	if t == nil || t.hashCache == nil || ch == nil || ch.hashHex == "" {
		return
	}
	if t.hashCache.touchVerified(ch.hashHex) {
		return
	}
	ch.verify(t.chainID())
	if ch.verified.Load() {
		t.headersVerified().Store(true)
	} else if ch.encodable && t.headersVerified().Load() {
		return
	}
	t.hashCache.store(ch.cacheSummary())
}

// LogsMayExistAt is LogsMayExist for upstream's empty eth_getLogs answer
// of f by block hash: the header's number, with LogsOld when it reached
// the view head w or more ago (or is historically settled), LogsNone when its
// bloom proves no log matches, else LogsMaybe. A held or cached header is
// judged in memory. Any other looks up the header once by hash via a
// network-wide cheap-first sweep (with upstream appended as fallback if not
// already in selection order) and caches the immutable summary immediately; if
// the shared sweep misses without trying upstream (e.g. backoff or concurrent
// no-fallback headerByHash), it falls back once to upstream directly. A lookup
// that finds none (a load balancer's block readers can trail the tag its log
// reads follow) gives LogsMaybe at the block after the head: a hash no tracker
// holds yet is most likely the newest block. LogsUnheld only with no pin at all.
func (t *ChainTracker) LogsMayExistAt(ctx context.Context, f *logfilter.LogsFilter, hash, upstream string, w time.Duration) (int64, LogsVerdict) {
	key, ok := hashKey(hash)
	if !ok {
		return 0, LogsUnheld
	}
	var ch *chainHeader
	if h, ok := t.held.Load(key); ok {
		ch = h.(*chainHeader)
		if t.headerLogsOld(ch, t.state.Load(), w) {
			return int64(ch.number), LogsOld
		}
	} else if cached := t.lookupHashCache(key); cached != nil {
		ch = cached
		if t.headerLogsOld(ch, t.state.Load(), w) {
			return int64(ch.number), LogsOld
		}
	} else {
		spec := t.headerSpec(classHead, "eth_getBlockByHash", key, "", true)
		spec.kind = "logs_hash"
		spec.fallbackUpstream = upstream
		res := t.fetch.fetch(ctx, t, spec)
		ch, _ = res.val.(*chainHeader)
		// If the shared sweep failed or hit backoff without including upstream
		// (e.g. joined a concurrent headerByHash or hit network-wide backoff),
		// fall back once to an upstream-scoped fetch so it never collides with
		// network-wide backoff or misses an orphan held only by upstream.
		if ch == nil && upstream != "" && ctx.Err() == nil && res.fallback != upstream {
			fbSpec := t.headerSpec(classHead, "eth_getBlockByHash", key, upstream, true)
			fbSpec.kind = "logs_hash"
			res = t.fetch.fetch(ctx, t, fbSpec)
			ch, _ = res.val.(*chainHeader)
		}
		s := t.state.Load()
		number := int64(-1)
		if ch != nil {
			number = int64(ch.number)
			t.cacheHeader(ch)
		}
		t.emitAuxFetch("logs_hash", "eth_getBlockByHash", number, res)
		if ch == nil {
			if len(s.pins) == 0 {
				return 0, LogsUnheld
			}
			return int64(s.head().number) + 1, LogsMaybe
		}
		if t.headerLogsOld(ch, s, w) {
			return int64(ch.number), LogsOld
		}
	}
	if t.provesNoLogs(ch, f.MayMatch) {
		return int64(ch.number), LogsNone
	}
	return int64(ch.number), LogsMaybe
}

// headerLogsOld reports whether block ch is settled for the logs gate: either
// its own pin stamp aged past w, or its height/timestamp is historically
// settled relative to finalizedHead and the current pins.
func (t *ChainTracker) headerLogsOld(ch *chainHeader, s *feedState, w time.Duration) bool {
	if settled(ch, w) {
		return true
	}
	return t.numberLogsOld(ch.number, ch.timestamp, s, w)
}

// numberLogsOld reports whether a block at number (and optional header
// timestamp, 0 if unknown) is historically settled for the logs gate.
func (t *ChainTracker) numberLogsOld(number, timestamp uint64, s *feedState, w time.Duration) bool {
	if fin := t.finalizedHead(); fin > 0 && int64(number) <= fin {
		return true
	}
	if len(s.pins) == 0 || number > s.head().number {
		return false
	}
	i, at := position(s.pins, number)
	if at {
		return settled(s.pins[i], w)
	}
	if number < s.base {
		head := s.head()
		if settled(s.pins[0], w) {
			return true
		}
		bt := t.BlockTime()
		if t.window > 0 {
			minBlocks := uint64(t.window)
			if w > 0 {
				if wBlocks := uint64(w/max(bt, time.Millisecond)) + 1; wBlocks > minBlocks {
					minBlocks = wBlocks
				}
			}
			if head.number-number > minBlocks {
				return true
			}
		}
		if timestamp > 0 && head.timestamp > timestamp {
			var needSec uint64
			if need := w + bt; need > 0 {
				needSec = uint64((need + time.Second - 1) / time.Second)
			}
			if head.timestamp-timestamp >= needSec {
				return true
			}
		}
		return false
	}
	return settled(s.pins[i], w)
}

// settled reports whether h, as a pin, reached the view head w or more
// ago (its confirmed stamp): a log index that trails its own head lags it
// by less than W. A header with no stamp (unpinned, or not yet stamped)
// counts as new.
func settled(h *chainHeader, w time.Duration) bool {
	at := h.confirmedAt.Load()
	return at != 0 && time.Now().UnixNano()-at >= int64(w)
}

// HeaderByHash is a held header by hash, pinned or not. It never fetches.
func (t *ChainTracker) HeaderByHash(hash string) (*integrity.Header, bool) {
	key, ok := hashKey(hash)
	if !ok {
		return nil, false
	}
	if h, ok := t.held.Load(key); ok {
		return h.(*chainHeader).parsed, true
	}
	return nil, false
}

// CachedReceipts is a held-data read of a block's receipts by hash. Logs
// held from the eth_getLogs fallback are not receipts integrity can check.
func (t *ChainTracker) CachedReceipts(blockHash string) ([]integrity.Receipt, bool) {
	var hash [32]byte
	if !decodeHex32(blockHash, &hash) {
		return nil, false
	}
	r := t.heldReceiptsOf(hash)
	if r == nil || r.fromLogs {
		return nil, false
	}
	return r.integrityView(), true
}

// heldHistory is what a check on eRPC's own data reads (a tracker fetch, a
// source header): the tracker's held headers and receipts, and never its
// pins, since that data is what moves them. It fetches nothing (spec §7).
type heldHistory struct{ t *ChainTracker }

func (h heldHistory) HashAt(int64) (string, bool) { return "", false }
func (h heldHistory) FollowedRange() (int64, int64, bool) {
	return h.t.FollowedRange()
}
func (h heldHistory) HeaderAt(number int64) (*integrity.Header, bool) { return h.t.HeaderAt(number) }
func (h heldHistory) HeaderByHash(hash string) (*integrity.Header, bool) {
	return h.t.HeaderByHash(hash)
}
func (h heldHistory) CachedReceipts(blockHash string) ([]integrity.Receipt, bool) {
	return h.t.CachedReceipts(blockHash)
}

var (
	_ integrity.ChainSegment = heldHistory{}
	_ integrity.ReceiptCache = heldHistory{}
)

// ReconfirmPin reports the pin at number once it is current: at once while
// it is PinFresh (spec §6.5): confirmed, backed by the evidence quorum of
// vendors, and no counted vote, walking or not, lies off its branch, so
// neither a pin resting on one vendor nor one a reorg may yet replace
// licenses a hard reject. Otherwise the tracker settles first (§6 rule 5)
// and the pin it leaves is returned: PinFresh when it is fresh now, or the
// round decided and no walking vote lies off the pin's branch, so never
// for a hash the tracker did not pin.
//
// Within reconfirmCooldown, and whenever the round did not decide (its
// answers tie, no target answered, the pins moved under it, or it waits on
// an Ask's backoff), it returns the current pin as PinRateLimited, which
// carries no new evidence, so the engine degrades the verdict instead of
// rejecting on a pin it could not re-check. A deferred re-check, one that
// waits on a backoff or whose ctx ended with answers pending, starts no
// cooldown and is never PinUnverifiable. A finalized anchor below the pins
// never settles: it is PinFresh only while 2 or more vendors agree on it.
// Only a number with neither pin nor anchor is PinUnverifiable.
func (t *ChainTracker) ReconfirmPin(ctx context.Context, number int64) (string, integrity.PinConfirmation) {
	if number < 0 {
		return "", integrity.PinUnverifiable
	}
	n := uint64(number)
	s := t.state.Load()
	p := s.pinAt(n)
	if p != nil && s.backing.confirms(n) {
		return p.hashHex, integrity.PinFresh
	}
	if p == nil {
		if e := t.anchorBelow(s, number); e != nil {
			return e.hash, e.confirmation()
		}
	}
	t.reconfirmMu.Lock()
	at, recent := t.reconfirmedAt[number]
	t.reconfirmMu.Unlock()
	if recent && p != nil && time.Since(at) < reconfirmCooldown {
		return p.hashHex, integrity.PinRateLimited
	}
	outcome := t.settleNow(ctx, number)
	if outcome != settleDeferred {
		t.reconfirmMu.Lock()
		t.reconfirmedAt[number] = time.Now()
		for k := range t.reconfirmedAt {
			if k < number-int64(t.window) {
				delete(t.reconfirmedAt, k)
			}
		}
		t.reconfirmMu.Unlock()
	}
	s = t.state.Load()
	if p = s.pinAt(n); p == nil {
		if e := t.anchorBelow(s, number); e != nil {
			return e.hash, e.confirmation()
		}
		if outcome == settleDeferred {
			return "", integrity.PinRateLimited
		}
		return "", integrity.PinUnverifiable
	}
	if i, _ := position(s.pins, n); s.backing.confirms(n) || outcome == settleDecided && i < s.backing.undisputed {
		return p.hashHex, integrity.PinFresh
	}
	return p.hashHex, integrity.PinRateLimited
}

// settleNow asks the tracker for a settle round over the pin at number and
// waits for its outcome; a ctx that ends first defers it.
func (t *ChainTracker) settleNow(ctx context.Context, number int64) settleOutcome {
	settled := make(chan settleOutcome, 1)
	t.mb.put(trackerMsg{kind: msgSettle, settled: settled, number: number})
	select {
	case o := <-settled:
		return o
	case <-ctx.Done():
		return settleDeferred
	}
}

// headerByHash returns the held or cached header for a hash, fetching it on a miss.
func (t *ChainTracker) headerByHash(ctx context.Context, hash string) (*integrity.Header, bool) {
	key, ok := hashKey(hash)
	if !ok {
		return nil, false
	}
	if h, ok := t.HeaderByHash(key); ok {
		return h, true
	}
	if ch := t.lookupHashCache(key); ch != nil && ch.parsed != nil {
		return ch.parsed, true
	}
	h, err := t.fetchHeader(ctx, classHead, "eth_getBlockByHash", key)
	if err != nil {
		return nil, false
	}
	return h.parsed, true
}

// headerByNumber returns the pinned header at a number, fetching the block
// by number on a miss.
func (t *ChainTracker) headerByNumber(ctx context.Context, number int64, blockRef string) (*integrity.Header, bool) {
	if h, ok := t.HeaderAt(number); ok {
		return h, true
	}
	h, err := t.fetchHeader(ctx, t.fetchClassAt(number, classHead), "eth_getBlockByNumber", blockRef)
	if err != nil {
		return nil, false
	}
	return h.parsed, true
}

// receiptsByHash returns a block's receipts for a client check, fetching
// them on a miss; reads within the tracker's reorg window are the demand
// that prefetches receipts at pin time. Historical reads outside the
// window (classFill) cannot benefit from tip prefetching and do not arm
// it. number is the block's number when the caller knows it, else -1.
func (t *ChainTracker) receiptsByHash(ctx context.Context, blockHash string, number int64) ([]integrity.Receipt, bool) {
	if r, ok := t.CachedReceipts(blockHash); ok {
		t.receiptsReadAt.Store(time.Now().UnixNano())
		return r, true
	}
	if t.demandsTipReceipts(blockHash, number) {
		t.receiptsReadAt.Store(time.Now().UnixNano())
	}
	return t.resolveReceipts(ctx, blockHash, number)
}

// demandsTipReceipts reports whether a receipts lookup targets a block
// within the tracker's reorg window, where pin-time prefetching can serve
// subsequent client checks. Unknown hashes not held by the tracker
// (number < 0 with no held header) and heights older than head - window
// resolve as classFill and do not arm tip prefetching.
func (t *ChainTracker) demandsTipReceipts(blockHash string, number int64) bool {
	var hash [32]byte
	if decodeHex32(blockHash, &hash) {
		if h := t.heldHeader(hash); h != nil {
			number = int64(h.number)
		}
	}
	if number < 0 {
		return false
	}
	return t.fetchClassAt(number, classTipReceipts) == classTipReceipts
}

// fetchClassAt is near for a height within the window below the head, or
// with no head or height known; fill for anything older.
func (t *ChainTracker) fetchClassAt(number int64, near fetchClass) fetchClass {
	if head := t.state.Load().head(); head != nil && number >= 0 && uint64(number)+uint64(t.window) < head.number {
		return classFill
	}
	return near
}

// finalityLabel classifies a fetched block against the group's finalized
// height.
func (t *ChainTracker) finalityLabel(number int64) string {
	if number < 0 {
		return "unknown"
	}
	fin := t.finalizedHead()
	if fin <= 0 {
		return "unknown"
	}
	if number <= fin {
		return "finalized"
	}
	return "unfinalized"
}

// auxKindHeader labels an integrity check's header fetch.
const auxKindHeader = "canonical_header"

// headerSpec is one header fetch, group-scoped. client: on a client request
// path, so it never waits out the key's backoff.
func (t *ChainTracker) headerSpec(class fetchClass, method, blockRef, upstream string, client bool) fetchSpec {
	return fetchSpec{
		class:    class,
		kind:     "header",
		selector: t.selector,
		upstream: upstream,
		method:   method,
		params:   `["` + blockRef + `",false]`,
		byHash:   method == "eth_getBlockByHash",
		client:   client,
		decode: func(result []byte, _ common.Upstream) (any, error) {
			if r := bytes.TrimSpace(result); len(r) == 0 || bytes.Equal(r, []byte("null")) {
				return nil, errFetchNotFound
			}
			h, err := parseChainHeader(result)
			if err != nil {
				return nil, fmt.Errorf("%w: %w", errFetchUndecoded, err)
			}
			// A by-hash fetch must return that hash, a by-number fetch that
			// number; a node answering with another block would otherwise be
			// held under the wrong key.
			if !headerMatchesRef(h, method, blockRef) {
				return nil, errFetchUndecoded
			}
			return h, nil
		},
	}
}

// fetchHeader fetches a header for an integrity check through the
// scheduler; the scheduler hands the answer to the tracker without a vote.
func (t *ChainTracker) fetchHeader(ctx context.Context, class fetchClass, method, blockRef string) (*chainHeader, error) {
	if t.network == nil {
		return nil, errNoTrackerSweep
	}
	res := t.fetch.fetch(ctx, t, t.headerSpec(class, method, blockRef, "", true))
	if errors.Is(res.err, errFetchBackoff) {
		return nil, res.err
	}
	h, _ := res.val.(*chainHeader)
	num := int64(-1)
	if h != nil {
		num = int64(h.number)
		t.cacheHeader(h)
	}
	t.emitAux(auxKindHeader, method, t.finalityLabel(num), h != nil)
	if h == nil {
		if res.err == nil {
			return nil, errFetchUndecoded
		}
		return nil, res.err
	}
	return h, nil
}

// headerMatchesRef reports whether a fetched header is the block the request
// anchored on: same hash by hash, same number by number. Tracker header
// fetches name no tag.
func headerMatchesRef(h *chainHeader, method, blockRef string) bool {
	switch method {
	case "eth_getBlockByHash":
		key, ok := hashKey(blockRef)
		return ok && key == h.hashHex
	case "eth_getBlockByNumber":
		want, err := common.HexToInt64(blockRef)
		return err == nil && int64(h.number) == want
	}
	return false
}

// fetched hands a tracker fetch's answer to the mailbox, where it is never
// shed.
func (t *ChainTracker) fetched(res fetchResult) {
	switch v := res.val.(type) {
	case *chainHeader:
		t.observeFetched(res.upstream, v)
	case *heldReceipts:
		t.mb.put(trackerMsg{kind: msgReceipts, held: v, upstream: res.upstream})
	}
}

// resolveReceipts fetches a block's receipts by hash through the
// scheduler, group-scoped, with the answer and bloom checks of the feed's
// own fetches; the scheduler hands them to the tracker. Only a block known
// to lie within reorgWindow of the head is tip receipts; any other is fill.
// When that fetch fails, or its key backs off after a failed one, a held
// block's receipts are fetched again from another vendor (its job): the
// check waits for them, as a sweep waited for its next upstream, while an
// upstream that has not failed the block remains, for at most one fetch's
// time. Once every upstream failed it, the check is unverifiable and
// passes at once (spec §11, #1014).
func (t *ChainTracker) resolveReceipts(ctx context.Context, blockHash string, number int64) ([]integrity.Receipt, bool) {
	if t.network == nil {
		return nil, false
	}
	var hash [32]byte
	if !decodeHex32(blockHash, &hash) {
		return nil, false
	}
	h := t.heldHeader(hash)
	if h != nil {
		number = int64(h.number)
	}
	class := classFill
	if number >= 0 {
		class = t.fetchClassAt(number, classTipReceipts)
	}
	spec := t.receiptsSpec(class, hash, h, false)
	spec.client = true
	res := t.fetch.fetch(ctx, t, spec)
	r, ok := res.val.(*heldReceipts)
	var ex *common.ErrUpstreamsExhausted
	switch {
	case ok:
	case errors.As(res.err, &ex):
		// The sweep asked every upstream, and each failed the block.
	case h != nil && ctx.Err() == nil:
		r = t.refetchedReceipts(ctx, h)
		ok = r != nil && !r.fromLogs
	case errors.Is(res.err, errFetchBackoff):
		return nil, false
	}
	num := int64(-1)
	if ok {
		num = r.number
	}
	t.emitAux("canonical_receipts", "eth_getBlockReceipts", t.finalityLabel(num), ok)
	if !ok {
		return nil, false
	}
	return r.integrityView(), true
}

// refetchedReceipts waits, for at most fetchTimeout, on held block h's
// receipts job and returns the receipts it held; nil when it held none, or
// once every upstream failed the block.
func (t *ChainTracker) refetchedReceipts(ctx context.Context, h *chainHeader) *heldReceipts {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	j := t.joinJob(ctx, h)
	if j == nil {
		return nil
	}
	defer t.leaveJob(j)
	select {
	case <-j.done:
		return j.res
	case <-j.exhausted:
		return nil
	case <-ctx.Done():
		return nil
	}
}

// emitAux records an auxiliary fetch, labeled with the group, the method and
// the target block's finality.
func (t *ChainTracker) emitAux(kind, method, finality string, ok bool) {
	outcome := "error"
	if ok {
		outcome = "ok"
	}
	telemetry.MetricIntegrityAuxRequest.WithLabelValues(
		t.network.ProjectId(), "", t.network.Label(), "", t.group, kind, method, finality, outcome,
	).Inc()
}

// CountAux records an auxiliary request a caller outside the tracker sent
// for block number of t's lane (the logs gate's probe legs), as emitAux.
// Nil-safe.
func (t *ChainTracker) CountAux(kind, method string, number int64, ok bool) {
	if t == nil || t.network == nil {
		return
	}
	t.emitAux(kind, method, t.finalityLabel(number), ok)
}

// emitAuxFetch records res, a fetch of block number for an auxiliary
// kind, as emitAux, when it reached an upstream: a cache answer or a
// backed-off key sent none.
func (t *ChainTracker) emitAuxFetch(kind, method string, number int64, res fetchResult) {
	if errors.Is(res.err, errFetchBackoff) || res.err == nil && res.upstream == "" {
		return
	}
	t.emitAux(kind, method, t.finalityLabel(number), res.err == nil)
}

// projectId / networkLabel are nil-safe metric label helpers.
func (t *ChainTracker) projectId() string {
	if t.network == nil {
		return ""
	}
	return t.network.ProjectId()
}

func (t *ChainTracker) networkLabel() string {
	if t.network == nil {
		return ""
	}
	return t.network.Label()
}

// transition is the log line of one state transition of the tracker,
// rate limited per network and kind (spec §17).
func (t *ChainTracker) transition(level zerolog.Level, kind string) *zerolog.Event {
	return common.TransitionLog(t.network.Logger(), level, t.networkLabel(), kind).Str("group", t.group)
}

// observeBlockView hands a validated block response to the tracker as an
// answer: held, never voted (Observe).
func observeBlockView(ctx context.Context, t *ChainTracker, u common.Upstream, rs *common.NormalizedResponse) {
	if t == nil || rs == nil {
		return
	}
	jrr, err := rs.JsonRpcResponse(ctx)
	if err != nil || jrr == nil {
		return
	}
	upstreamId := ""
	if u != nil {
		upstreamId = u.Id()
	}
	t.Observe(upstreamId, jrr.GetResultBytes(), false)
}

func isBlockMethod(methodLower string) bool {
	return methodLower == "eth_getblockbynumber" || methodLower == "eth_getblockbyhash"
}

// isAnchoredNarrowMethod reports methods whose response carries a single
// block's {number, hash} (receipts/tx).
func isAnchoredNarrowMethod(methodLower string) bool {
	switch methodLower {
	case "eth_gettransactionreceipt", "eth_getblockreceipts", "eth_gettransactionbyhash":
		return true
	}
	return false
}

type blockAnchorLite struct {
	BlockNumber string `json:"blockNumber"`
	BlockHash   string `json:"blockHash"`
}

// observeNarrowView feeds finalized anchors from a narrow response
// (receipts/tx), judged against the lane's Head.Finalized (spec §6.5).
func observeNarrowView(ctx context.Context, t *ChainTracker, u common.Upstream, rs *common.NormalizedResponse) {
	if t == nil || rs == nil {
		return
	}
	if _, ok := u.(common.EvmUpstream); !ok {
		return
	}
	jrr, err := rs.JsonRpcResponse(ctx)
	if err != nil || jrr == nil {
		return
	}
	t.observeNarrowAnchors(t.finalizedHead(), VendorKey(u), jrr.GetResultBytes())
}

// observeNarrowAnchors records number→hash anchors from vendor's narrow
// response, only for finalized blocks: a single narrow response must not
// redefine a block at a jittery tip, but a finalized answer is settled.
func (t *ChainTracker) observeNarrowAnchors(fin int64, vendor string, result []byte) {
	if t == nil || fin <= 0 || len(result) == 0 {
		return
	}
	var as []anchor
	add := func(numHex, hash string) {
		key, ok := hashKey(hash)
		if !ok || numHex == "" {
			return
		}
		if n, err := common.HexToInt64(numHex); err == nil && n >= 0 && n <= fin {
			as = append(as, anchor{number: n, hash: key, vendor: vendor})
		}
	}
	var arr []blockAnchorLite
	if common.SonicCfg.Unmarshal(result, &arr) == nil && len(arr) > 0 {
		for i := range arr {
			add(arr[i].BlockNumber, arr[i].BlockHash)
		}
	} else {
		var one blockAnchorLite
		if common.SonicCfg.Unmarshal(result, &one) == nil {
			add(one.BlockNumber, one.BlockHash)
		}
	}
	if len(as) > 0 {
		t.recordAnchors(as)
	}
}

func init() {
	common.RegisterVerifiedEmptyBlockFn(HasVerifiedEmptyBlock)
}

// HasVerifiedEmptyBlock reports whether the pinned header at the request's
// block proves it has no transactions and used no gas, so its receipts and
// traces are empty: its transactionsRoot is the empty-trie root and its
// gasUsed is 0 (saysEmpty), fields its hash commits to when it recomputes.
// On a chain where no header format has reproduced any block hash
// (!headersVerified, e.g. Flow EVM), setting
// integrity.trustUnverifiedEmptyBlockHeaders: true on the network waives the
// hash recomputation and trusts those pinned fields alone; once any header on
// the network verifies, neither a hash mismatch nor an unencodable copy is
// trusted. A chain whose profile turns transactionsRootRecompute off may leave
// system transactions out of the root, so it proves nothing there. It never
// fetches: a block no pin holds is proven only once ProveEmptyBlock read its
// header for req.
func HasVerifiedEmptyBlock(req *common.NormalizedRequest) bool {
	t, ref, ok := emptyBlockTarget(req)
	if !ok {
		return false
	}
	if req.ExecState().EmptyBlockProven() {
		return true
	}
	h := t.pinnedAt(ref)
	if h == nil {
		return false
	}
	if proof, _ := t.headerProof(h); proof == "verified" {
		vh := h.verifiedCopy.Load()
		return vh != nil && vh.saysEmpty()
	}
	return h.saysEmpty() && !t.headersVerified().Load() && trustUnverifiedEmptyBlockHeaders(req.Network())
}

// ProveEmptyBlock reads the header of req's block, once per request, when an
// upstream answered req with an empty block collection and no pin holds the
// block: one header read then settles what asking every other upstream would.
// The header proves the block empty as a pinned one does (HasVerifiedEmptyBlock),
// by a hash that recomputes. It reads nothing on a network where no header
// verified yet, whose headers prove nothing, nor by number above the finalized
// height, where the block may still change. The read skips the scheduler's
// slots, which are the trackers' own: each client request makes at most one.
func ProveEmptyBlock(ctx context.Context, req *common.NormalizedRequest) {
	t, ref, ok := emptyBlockTarget(req)
	if !ok || t.fetch.sweep == nil || !t.headersVerified().Load() || t.pinnedAt(ref) != nil {
		return
	}
	method, blockRef := "eth_getBlockByHash", ref.hashHex
	if !ref.byHash {
		if ref.number > t.finalizedHead() {
			return
		}
		method, blockRef = "eth_getBlockByNumber", fmt.Sprintf("0x%x", ref.number)
	}
	req.ExecState().ProveEmptyBlockOnce(func() bool {
		h, err := t.readHeader(ctx, method, blockRef)
		t.emitAux(auxKindHeader, method, "finalized", err == nil)
		if err != nil {
			return false
		}
		h.verify(t.chainID())
		return h.verified.Load() && h.saysEmpty()
	})
}

// readHeader reads one header by a sweep of its own, outside the scheduler.
func (t *ChainTracker) readHeader(ctx context.Context, method, blockRef string) (*chainHeader, error) {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	spec := t.headerSpec(classFill, method, blockRef, "", true)
	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"` + spec.method + `","params":` + spec.params + `}`))
	req.SetAgentName(common.AgentNameChainTracker)
	req.SetDirectives(spec.directives())
	var h *chainHeader
	resp, err := t.fetch.sweep(ctx, req, "", func(resp *common.NormalizedResponse) error {
		jrr, err := resp.JsonRpcResponse(ctx)
		if err != nil {
			return err
		}
		if jrr == nil || jrr.Error != nil {
			return errFetchUndecoded
		}
		v, err := spec.decode(bytes.Clone(jrr.GetResultBytes()), nil)
		if err != nil {
			return err
		}
		h, _ = v.(*chainHeader)
		return nil
	})
	if resp != nil {
		resp.Release()
	}
	if err == nil && h == nil {
		err = errFetchUndecoded
	}
	return h, err
}

// blockTarget is the concrete block a request names, by hash or by number.
type blockTarget struct {
	byHash  bool
	hash    [32]byte
	hashHex string
	number  int64
}

// pinnedAt is the header pinned at ref, nil when none is.
func (t *ChainTracker) pinnedAt(ref blockTarget) *chainHeader {
	if ref.byHash {
		return t.state.Load().pinByHash(ref.hash)
	}
	return t.state.Load().pinAt(uint64(ref.number))
}

// emptyBlockTarget is the concrete block req names and the tracker of its
// upstream group; false for a tag, and where headers prove no block empty.
func emptyBlockTarget(req *common.NormalizedRequest) (t *ChainTracker, target blockTarget, ok bool) {
	if req == nil || req.Network() == nil {
		return nil, target, false
	}
	ctx := context.Background()
	jrq, err := req.JsonRpcRequest(ctx)
	if err != nil || jrq == nil {
		return nil, target, false
	}
	jrq.RLockWithTrace(ctx)
	method := jrq.Method
	var ref string
	if len(jrq.Params) > 0 {
		ref, _ = jrq.Params[0].(string)
	}
	jrq.RUnlock()
	if original, ok := req.EvmBlockRef().(string); ok && original != "" && original != "*" && (original[0] < '0' || original[0] > '9') {
		return nil, target, false
	}
	digits, ok := trimHexPrefix(ref)
	if !ok || len(ref) < 3 {
		return nil, target, false
	}
	byHashOnly := strings.EqualFold(method, "debug_traceBlockByHash")
	if len(digits) == 64 {
		if !decodeHex32(ref, &target.hash) {
			return nil, target, false
		}
		target.byHash, target.hashHex = true, hexHash(target.hash)
	} else {
		if byHashOnly {
			// A by-hash request must supply a full 32-byte block hash; never
			// reinterpret a short hex quantity as a block height.
			return nil, target, false
		}
		target.number, err = common.HexToInt64(ref)
		if err != nil || target.number < 0 {
			return nil, target, false
		}
	}
	n := req.Network()
	groupKey := ""
	if dirs := req.Directives(); dirs != nil && dirs.UseUpstream != "" {
		if gn, ok := n.(interface {
			EvmUpstreamGroupForSelector(context.Context, string) (string, string)
		}); ok {
			groupKey, _ = gn.EvmUpstreamGroupForSelector(ctx, dirs.UseUpstream)
		}
	}
	t = lookupChainTracker(n, groupKey)
	if t == nil || t.fetch.bloom.prof().emptyOff {
		return nil, target, false
	}
	return t, target, true
}

// --- registry: one tracker per (network, group) ---

type networkTrackers struct {
	ctx      context.Context
	window   int
	backfill time.Duration
	fetch    *fetchScheduler
	// suspend is the network's suspension of integrity checks (spec §6.9).
	suspend *checkSuspensions
	// checks is the network's compiled header checks.
	checks atomic.Pointer[headerChecks]
	// requested is set once at the network's first client request
	// (ClientRequested), under mu; it is read without mu on the request
	// path.
	requested atomic.Bool
	// headerVerified: a header of the network verified under a
	// registered header format (headerProof); sticky for the process.
	headerVerified atomic.Bool
	mu             sync.Mutex
	groups         map[string]*ChainTracker // group key ("" network-wide) -> tracker
}

var chainTrackers sync.Map // common.Network -> *networkTrackers

// StartChainTrackers starts the network-wide tracker of n and registers n
// for group trackers; all of them stop, and n leaves the registry, when ctx
// ends.
func StartChainTrackers(ctx context.Context, n common.Network) *ChainTracker {
	ct := common.EvmChainTrackerConfig{}
	if cfg := n.Config(); cfg != nil && cfg.Evm != nil && cfg.Evm.ChainTracker != nil {
		ct = *cfg.Evm.ChainTracker
	}
	ct.SetDefaults()
	nt := &networkTrackers{ctx: ctx, window: ct.ReorgWindow, backfill: ct.MaxBackfill.Duration(), fetch: newFetchScheduler(ctx, n), groups: make(map[string]*ChainTracker)}
	nt.suspend = newCheckSuspensions(n)
	if v, loaded := chainTrackers.LoadOrStore(n, nt); loaded {
		nt = v.(*networkTrackers)
	} else {
		context.AfterFunc(ctx, func() { chainTrackers.CompareAndDelete(n, nt) })
		common.ExportInvariants(n.ProjectId(), n.Label())
	}
	t := nt.get(n, "", "", "")
	nt.suspend.tracker.CompareAndSwap(nil, t)
	return t
}

func registeredTrackers(n common.Network) *networkTrackers {
	if v, ok := chainTrackers.Load(n); ok {
		return v.(*networkTrackers)
	}
	return nil
}

func lookupChainTracker(n common.Network, groupKey string) *ChainTracker {
	nt := registeredTrackers(n)
	if nt == nil {
		return nil
	}
	nt.mu.Lock()
	defer nt.mu.Unlock()
	return nt.groups[groupKey]
}

// trackers are the network's trackers, network-wide and per group.
func (nt *networkTrackers) trackers() []*ChainTracker {
	nt.mu.Lock()
	defer nt.mu.Unlock()
	out := make([]*ChainTracker, 0, len(nt.groups))
	for _, t := range nt.groups {
		out = append(out, t)
	}
	return out
}

func (nt *networkTrackers) get(n common.Network, groupKey, selector, lane string) *ChainTracker {
	nt.mu.Lock()
	if t := nt.groups[groupKey]; t != nil {
		nt.mu.Unlock()
		return t
	}
	// Only the network-wide tracker holds maxBackfill of chain time; group
	// trackers hold reorgWindow blocks.
	backfill := time.Duration(0)
	if selector == "" {
		backfill = nt.backfill
	}
	var head func() common.EvmHead
	if ln, ok := n.(common.EvmNetwork); ok {
		head = func() common.EvmHead { return ln.EvmLaneHead(groupKey, selector) }
	}
	t := newChainTracker(nt.ctx, n, nt.window, backfill, selector, groupKey, lane, head, nt.fetch)
	nt.groups[groupKey] = t
	if nt.requested.Load() {
		startFollow(nt, n, t)
	}
	wide := nt.groups[""]
	nt.mu.Unlock()
	if wide != nil && wide != t {
		seedLane(nt.ctx, wide, t)
	}
	return t
}

// seedLane gives lane tracker t, made on its lane's first read, the
// network-wide tracker wide's pins within t's window and its voters'
// current votes, and waits at most W for t to take them: the read that
// made t serves its Head at once (rule 4), from votes linked as wide links
// them, not after the voters' next votes. The pins are held as history,
// never as sights of the block clock; t drops the votes of upstreams
// outside its lane.
func seedLane(ctx context.Context, wide, t *ChainTracker) {
	ctx, cancel := context.WithTimeout(ctx, wide.W())
	defer cancel()
	seeded := make(chan struct{})
	wide.mb.put(trackerMsg{kind: msgCall, fn: func() {
		defer close(seeded)
		pins := wide.pins[max(0, len(wide.pins)-t.window):]
		held := make([]*chainHeader, len(pins))
		for i, nd := range pins {
			held[i] = nd.h
		}
		t.mb.put(trackerMsg{kind: msgCall, fn: func() {
			for _, h := range held {
				if t.nodes[h.hash] == nil {
					t.hold(h)
				}
			}
		}})
		for id, nd := range wide.votes {
			if wide.alive(nd) {
				t.observeSource(id, nd.h, wide.voteAt[id], HeaderPolled)
			}
		}
	}})
	select {
	case <-seeded:
		t.Sync(ctx)
	case <-ctx.Done():
	}
}

// ClientRequested starts n's state probes, when integrity turns
// stateProbe on, and an integrity follow tap per tracker, when it turns
// follow on, at the network's first client request, as main started its
// follower and prober, and keeps them on (spec §6.11 Probe, §13): an idle
// network sends no follow Asks and no probes, and its trackers serve no
// history for its integrity checks (readServed), so they walk nothing.
// Every client request calls it; after the first it reads one atomic.
func ClientRequested(n common.Network) {
	nt := registeredTrackers(n)
	if nt == nil || nt.requested.Load() {
		return
	}
	nt.mu.Lock()
	defer nt.mu.Unlock()
	if nt.requested.Load() {
		return
	}
	nt.requested.Store(true)
	if cfg := n.Config(); cfg != nil && cfg.Integrity != nil && cfg.Integrity.StateProbe.IsEnabled() {
		// The context and proof probes ride on the follow tap: its pinned
		// headers are the anchor for judging an upstream's state claims.
		var pinned *common.IntegrityStateProbeConfig
		if cfg.Integrity.Follow.IsEnabled() {
			pinned = cfg.Integrity.StateProbe
		}
		if wide := nt.groups[""]; wide != nil {
			startStateProber(nt.ctx, n, wide, pinned)
		}
	}
	for _, t := range nt.groups {
		startFollow(nt, n, t)
		// The tracker reads that history serves it now, before the first
		// checked answer reaches it.
		t.mb.put(trackerMsg{kind: msgTick})
	}
}

// startFollow opens t's integrity follow tap when n's config turns it on.
func startFollow(nt *networkTrackers, n common.Network, t *ChainTracker) {
	if cfg := n.Config(); cfg != nil && cfg.Integrity != nil && cfg.Integrity.Follow.IsEnabled() {
		nt.fetch.bg.Go(func() { t.follow(nt.ctx) })
	}
}

// SyncTrackersForTest waits until every tracker of n handled every message
// sent to it before the call.
func SyncTrackersForTest(ctx context.Context, n common.Network) {
	nt := registeredTrackers(n)
	if nt == nil {
		return
	}
	nt.mu.Lock()
	ts := make([]*ChainTracker, 0, len(nt.groups))
	for _, t := range nt.groups {
		ts = append(ts, t)
	}
	nt.mu.Unlock()
	for _, t := range ts {
		t.Sync(ctx)
	}
}

// ChainTrackerOf returns the tracker of n's node group for a use-upstream
// selector, the same grouping as latest-block tracking
// (EvmUpstreamGroupForSelector). A selector that carves out no real
// sub-group, or whose group came past the network's lanes (spec §13),
// yields the network-wide tracker. nil while n has no trackers.
func ChainTrackerOf(ctx context.Context, n common.Network, selector string) *ChainTracker {
	if n == nil {
		return nil
	}
	nt := registeredTrackers(n)
	if nt == nil {
		return nil
	}
	var groupKey, lane string
	if selector != "" {
		if gn, ok := n.(interface {
			EvmUpstreamGroupForSelector(context.Context, string) (string, string)
		}); ok {
			if k, l := gn.EvmUpstreamGroupForSelector(ctx, selector); k != "" {
				groupKey, lane = k, l
			}
		}
	}
	if groupKey == "" {
		selector = ""
	}
	return nt.get(n, groupKey, selector, lane)
}

// GroupTracker returns the tracker of n's lane keyed groupKey, made from
// selector and labeled lane on first use; nil while n has no trackers.
func GroupTracker(n common.Network, groupKey, selector, lane string) *ChainTracker {
	nt := registeredTrackers(n)
	if nt == nil {
		return nil
	}
	return nt.get(n, groupKey, selector, lane)
}

// ObserveSourceHeader hands an accepted source header to the network-wide
// tracker and to every group tracker whose selector matches u, as u's vote
// that came via. Each tracker drops it unless u is one of its lane's
// voters. An upstream without a finalized tag brings its derived finalized
// number along, as its finalized evidence (spec §6.5).
func ObserveSourceHeader(n common.Network, u common.Upstream, sh SourceHeader, at time.Time, via HeaderKind) {
	id := u.Id()
	derived, ok := derivedFinalized(u)
	lanesOf(n, u, func(t *ChainTracker) {
		t.observeSource(id, sh.h, at, via)
		if ok {
			t.observeFinal(id, finalEvidence{number: derived, derived: true})
		}
	})
}

// ObserveFinalizedHeader hands the header u's finalized poll answered on
// this instance to the trackers of u's lanes, as u's finalized evidence
// (spec §6.5); it is never shared.
func ObserveFinalizedHeader(n common.Network, u common.Upstream, sh SourceHeader) {
	ev := finalEvidence{number: sh.h.number, hash: sh.h.hash}
	lanesOf(n, u, func(t *ChainTracker) { t.observeFinal(u.Id(), ev) })
}

// lanesOf calls fn for the network-wide tracker of n and for every group
// tracker whose selector matches u.
func lanesOf(n common.Network, u common.Upstream, fn func(*ChainTracker)) {
	nt := registeredTrackers(n)
	if nt == nil {
		return
	}
	nt.mu.Lock()
	defer nt.mu.Unlock()
	for _, t := range nt.groups {
		if t.selector == "" {
			fn(t)
			continue
		}
		if m, _ := common.UpstreamMatchesSelector(t.selector, u); m {
			fn(t)
		}
	}
}

// derivedFinalized is u's derived finalized number while u has no finalized
// tag (spec §6.4); ok false otherwise.
func derivedFinalized(u common.Upstream) (number uint64, ok bool) {
	eu, isEvm := u.(interface{ EvmStatePoller() common.EvmStatePoller })
	if !isEvm {
		return 0, false
	}
	p, isPoller := eu.EvmStatePoller().(interface{ DerivedFinalized() (int64, bool) })
	if !isPoller {
		return 0, false
	}
	fin, derived := p.DerivedFinalized()
	return uint64(max(fin, 0)), derived && fin > 0
}

// VotersChanged makes every tracker of n read its voters again.
func VotersChanged(n common.Network) { tickTrackers(n) }

// HoldersMoved makes the trackers of u's lanes read their voters again:
// u's head counter moved, by any path on any instance, which moves Firm
// (spec §6.5). It never blocks.
func HoldersMoved(n common.Network, u common.Upstream) {
	lanesOf(n, u, (*ChainTracker).VotersChanged)
}

// DemandChanged makes every tracker of n check whether its block clock
// runs (spec §6.8): a tap needing newHeads opened or closed. It never
// blocks.
func DemandChanged(n common.Network) { tickTrackers(n) }

// HeldNumber is the number of the header with hash that t holds; false
// when it holds none, or t is nil. It never fetches and takes no lock.
func (t *ChainTracker) HeldNumber(hash string) (int64, bool) {
	if t == nil {
		return 0, false
	}
	key, ok := hashKey(hash)
	if !ok {
		return 0, false
	}
	if h, ok := t.held.Load(key); ok {
		return int64(h.(*chainHeader).number), true
	}
	return 0, false
}

// KnownNumber is the number of the header with hash that t holds in its active
// window or retains in its bounded immutable header-summary cache; false when
// unknown or t is nil. It never fetches.
func (t *ChainTracker) KnownNumber(hash string) (int64, bool) {
	if t == nil {
		return 0, false
	}
	key, ok := hashKey(hash)
	if !ok {
		return 0, false
	}
	if h, ok := t.held.Load(key); ok {
		return int64(h.(*chainHeader).number), true
	}
	if h := t.lookupHashCache(key); h != nil {
		return int64(h.number), true
	}
	return 0, false
}

// ParentCursor is the cursor of b's parent under its real number: the held
// parent's, else the height below b that is no null round t knows of. It
// never fetches and takes no lock.
func (t *ChainTracker) ParentCursor(b indexer.Block) indexer.Cursor {
	if p := t.heldHeader(b.ParentHash); p != nil {
		return p.cursor()
	}
	return indexer.Cursor{Number: t.state.Load().nulls.below(b.Number), Hash: b.ParentHash}
}

func tickTrackers(n common.Network) {
	nt := registeredTrackers(n)
	if nt == nil {
		return
	}
	nt.mu.Lock()
	defer nt.mu.Unlock()
	for _, t := range nt.groups {
		t.VotersChanged()
	}
}

var (
	_ indexer.ChainFeed        = (*ChainTracker)(nil)
	_ integrity.History        = (*ChainTracker)(nil)
	_ integrity.ChainSegment   = (*ChainTracker)(nil)
	_ integrity.ReceiptCache   = (*ChainTracker)(nil)
	_ integrity.PinReconfirmer = (*ChainTracker)(nil)
)
