package evm

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/indexer"
	"github.com/erpc/erpc/telemetry"
	"github.com/rs/zerolog"
)

// Spec §6 bounds; variables so tests run fast.
var (
	settleAsks     = 3           // targets a settle round Asks
	followTapPause = time.Second // before a follow tap that failed restarts
)

// meetsEvidence is the evidence quorum (spec §6.10): content answered by
// answering distinct vendors is corroborated on a network whose upstreams
// name networkVendors vendors when they are 2, or 1 on a one-vendor
// network. A network whose vendors are unknown (0) needs 2.
func meetsEvidence(answering, networkVendors int) bool {
	return answering >= 2 || answering == 1 && networkVendors == 1
}

// VendorKey is the vendor the evidence quorum counts u under: its
// VendorName, or, unnamed, its own id, so unnamed nodes never pool into
// one vendor that a single bad node could speak for.
func VendorKey(u common.Upstream) string {
	if v := u.VendorName(); v != "" {
		return v
	}
	return u.Id()
}

// Vendors is the network's vendor table, which the evidence quorum reads
// (spec §6.10): the VendorKey of each upstream on the network, and how many
// distinct vendors they name. An upstream off the network has no vendor,
// so its answer counts for none. Intake publishes it; it is never
// modified once published.
type Vendors struct {
	Of       map[string]string
	Distinct int
}

// noVendors is the table before intake published one: no vendor known.
var noVendors = &Vendors{}

// vendorsOf is how many distinct vendors (VendorKey) ups name.
func vendorsOf(ups []common.Upstream) int {
	var seen []string
	for _, u := range ups {
		if v := VendorKey(u); !slices.Contains(seen, v) {
			seen = append(seen, v)
		}
	}
	return len(seen)
}

// extension walks or fills one held root downward (§6 rules 1 and 2, §8):
// by number, each answer checked against the parentHash of the block above,
// and a mismatch fetched by hash. A walk takes class 1 and at most
// reorgWindow blocks, and asks the heights below its step together
// (ahead); fill takes class 3, one fetch per root, and runs until the root
// joins another tree, reaches the window base, or names a parent one full
// by-hash sweep finds on no upstream. Below reorgWindow blocks under the
// head, fill waits for demand (fillsBelow) without ending.
type extension struct {
	sender string // the voter a walk asks by hash; "" sweeps
	walk   int    // blocks left to walk; 0 fills
	walked bool   // a walk ran from this tree already
	byHash bool   // the next height's by-number answer did not link
	busy   bool
	atBase bool // the window below the head ends here, for good
	// capped: reorgWindow below the top of a tree without the pins. Fill
	// goes on once the tree holds the pins, or while a Read waits on fill
	// in it (fillRoots).
	capped bool
	ahead  *walkAhead // the walk's by-number fetches below its step; nil fills
}

// walkAhead is a walk's by-number fetches below the height its step asks,
// carried with the walk as its root moves down: the fetch of each height
// asked, until the walk reaches it, and the lowest height asked. A step
// takes its height's fetch, done or not, so an answer is held only when
// the walk reaches it and it links as the step's own answer would; the
// fetches the walk passes or never reaches are left.
type walkAhead struct {
	out map[uint64]*fetchWaiter
	low uint64
}

// canFetch: a tracker without a network to sweep never walks or fills;
// its votes count once held.
func (t *ChainTracker) canFetch() bool {
	return t.network != nil && t.fetch != nil && t.fetch.sweep != nil
}

// readServed reads whether history serves the tracker (spec §6.5 rule 1):
// a tap is open on it, or its network has had a client request
// (ClientRequested) and runs an integrity check that reads its history,
// as main started its chain view at the first checked request. A tracker
// that history starts serving extends its roots from the head.
func (t *ChainTracker) readServed() {
	served := t.taps.Load() > 0
	if !served && t.network != nil {
		if nt := registeredTrackers(t.network); nt != nil && nt.requested.Load() {
			served = nt.headerChecksOf(t.network).readsHistory
		}
	}
	if served != t.served {
		t.served, t.treesDirty = served, true
	}
}

// extends reports whether the tracker walks and fills: it can fetch, and
// history serves it.
func (t *ChainTracker) extends() bool {
	return t.served && t.canFetch()
}

// unservedWalkCap is the maximum number of missing ancestor blocks an unserved
// HTTP-only tracker (no open subscription tap and no history-reading integrity
// check) walks backwards to link a vote onto the pins. A single-block skip on
// an active multi-vendor block clock links in one fetch so one voter can
// advance the view without waiting for a quorum re-anchor; wider gaps from
// periodic polls (5s-300s) re-anchor directly via replaceOlder on quorum with
// zero ancestor fetches.
const (
	unservedWalkCap          = 1
	unservedCacheHeadWalkCap = 8
)

// followsCacheHead reports whether the network anchors reads to a cache head
// (via evm.servedTip.followCacheHead or evm.virtualFilters.followCacheHead when
// a head-aware cache connector is configured), which requires pinning a few
// blocks behind the view head even on single-vendor or unserved lanes so
// clamped reads and empty polls resolve pins locally.
func (t *ChainTracker) followsCacheHead() bool {
	if t.network == nil {
		return false
	}
	cfg := t.network.Config()
	if cfg == nil || cfg.Evm == nil {
		return false
	}
	if cfg.Evm.ServedTip != nil && cfg.Evm.ServedTip.FollowCacheHead {
		return true
	}
	if vf := cfg.Evm.VirtualFilters; vf != nil && vf.Enabled && (vf.FollowCacheHead == nil || *vf.FollowCacheHead) {
		if ch, ok := t.network.(interface{ HasCacheHead() bool }); ok && ch.HasCacheHead() {
			return true
		}
	}
	return false
}

// walks reports whether the tracker walks a vote's tree down to the pins:
// it extends, or its lane has demand (clockDemand). A tracker no history
// serves walks at most unservedWalkCap blocks while its view is read: a vote
// that skipped one block links by one fetch, whereas wider poll gaps become a
// root at once (replaceOlder) and re-anchor on quorum. It never fills.
func (t *ChainTracker) walks() bool {
	if t.extends() {
		return true
	}
	_, demanded := t.clockDemand(time.Now())
	return demanded && t.canFetch()
}

// replaceOlder is rule 1 for a tracker that no history serves: voter u's
// counted vote nd off the pins' tree is a root at once, which no walk or
// fill will join to another tree, and it replaces the older trees: every
// tree but nd's that holds no counted vote of another voter, pending vote
// or awaited answer. The pins of a replaced tree go with it; choose moves
// them. Trees another voter's vote holds stay, and rule 4 weighs them.
func (t *ChainTracker) replaceOlder(nd *node, u string) {
	keep := map[*node]bool{t.rootOf(nd): true}
	hold := func(n *node) {
		if t.alive(n) {
			keep[t.rootOf(n)] = true
		}
	}
	for _, v := range t.baseVotes() {
		if v.who != u {
			hold(v.n)
		}
	}
	for o, n := range t.pending {
		if o != u {
			hold(n)
		}
	}
	if s := t.settle; s != nil {
		for _, a := range s.answers {
			hold(a)
		}
	}
	var old []*node
	for r := range t.exts {
		if !keep[r] {
			old = append(old, r)
		}
	}
	pinRoot := t.pinRoot()
	for _, r := range old {
		if r == pinRoot {
			t.pins = nil
		}
		var tree []*node
		t.walkTree(r, func(n *node) { tree = append(tree, n) })
		for _, n := range tree {
			if t.alive(n) {
				t.drop(n, true)
			}
		}
	}
}

// walking reports whether n's tree is still being walked; votes in it wait.
func (t *ChainTracker) walking(n *node) bool {
	e := t.exts[t.rootOf(n)]
	return e != nil && e.walk > 0 && !e.atBase
}

func (t *ChainTracker) anyWalking(ns map[string]*node) bool {
	for _, n := range ns {
		if t.alive(n) && t.walking(n) {
			return true
		}
	}
	return false
}

// pinRoot is the root of the pins' tree, nil while nothing is pinned.
func (t *ChainTracker) pinRoot() *node {
	if len(t.pins) == 0 {
		return nil
	}
	return t.rootOf(t.pins[0])
}

// walkFrom is rule 1 for a vote nd whose tree does not reach the pins: walk
// it in class 1, asking its sender by hash on a mismatch. An empty tracker's
// first vote, a vote more than maxBackfill after the head, and every vote
// of a tracker that does not walk become roots at once.
func (t *ChainTracker) walkFrom(nd *node, sender string) {
	if !t.walks() || len(t.pins) == 0 || t.farAhead(nd.h) {
		return
	}
	r := t.rootOf(nd)
	e := t.exts[r]
	if e == nil || e.atBase || e.capped || e.walked || r == t.pinRoot() {
		return
	}
	budget := t.window
	if !t.extends() {
		capBlocks := uint64(unservedWalkCap)
		if t.followsCacheHead() {
			capBlocks = min(uint64(t.window), unservedCacheHeadWalkCap)
		} else if t.vendorTable().Distinct == 1 {
			// On a single-vendor unserved lane without followCacheHead, one
			// voter already forms quorum, so replaceOlder re-anchors the pin at
			// once without ancestor fetches.
			return
		}
		// On an unserved lane, only bridge short skips above the pinned head;
		// wider poll gaps and behind-head votes re-anchor on quorum without
		// firing multi-block eth_getBlockByNumber walks.
		pinHead := t.head()
		if pinHead == nil || nd.h.number <= pinHead.number || nd.h.number-pinHead.number > capBlocks+1 {
			return
		}
		budget = int(capBlocks)
	}
	e.walk, e.walked, e.sender = budget, true, sender
}

// endWalks ends each walk whose tree came to hold the pins, so the votes
// in it apply at once, and each walk no pending vote or settle answer
// waits on any more; fill goes on from where it stopped.
func (t *ChainTracker) endWalks() {
	pinRoot := t.pinRoot()
	var awaited map[*node]bool
	for r, e := range t.exts {
		if e.walk == 0 {
			continue
		}
		if r != pinRoot && t.canFetch() {
			if awaited == nil {
				awaited = t.rootsHolding(false)
			}
			if awaited[r] {
				continue
			}
		}
		e.walk, e.sender = 0, ""
	}
}

// rootsHolding are the roots of the trees that hold a vote a walk keeps
// back or a settle's answer; with votes, also the trees of the votes.
func (t *ChainTracker) rootsHolding(votes bool) map[*node]bool {
	roots := make(map[*node]bool)
	add := func(n *node) {
		if t.alive(n) {
			roots[t.rootOf(n)] = true
		}
	}
	for _, n := range t.pending {
		add(n)
	}
	if s := t.settle; s != nil {
		for _, a := range s.answers {
			add(a)
		}
	}
	if votes {
		for _, n := range t.votes {
			add(n)
		}
	}
	return roots
}

// treeTop is the highest held header of r's tree.
func (t *ChainTracker) treeTop(r *node) *chainHeader {
	top := r.h
	t.walkTree(r, func(n *node) {
		if n.h.number > top.number {
			top = n.h
		}
	})
	return top
}

// walkTree calls fn for every node of r's tree; fn must not walk a tree.
func (t *ChainTracker) walkTree(r *node, fn func(*node)) {
	t.walkTreeWhile(r, func(n *node) bool {
		fn(n)
		return true
	})
}

// walkTreeWhile calls fn for the nodes of r's tree that no node fn
// returned false for lies below; fn must not walk a tree.
func (t *ChainTracker) walkTreeWhile(r *node, fn func(*node) bool) {
	stack := append(t.stack[:0], r)
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack[len(stack)-1] = nil // the scratch keeps no dropped header alive
		stack = stack[:len(stack)-1]
		if fn(n) {
			stack = append(stack, n.children...)
		}
	}
	t.stack = stack[:0]
}

// keeps is the window (§9) for h in a tree whose highest header is top:
// inside the window below the head (the highest held header while nothing
// is pinned). A tree without the pins keeps a header more than
// reorgWindow above the head only within reorgWindow below its own top, so
// a tree far above the head stays small; below that the window alone
// bounds it, so a branch a re-anchor left keeps its fork point for fill to
// join. top is read only for a tree without the pins.
func (t *ChainTracker) keeps(top, h *chainHeader, pinTree bool) bool {
	ref := t.windowRef()
	if ref != nil && !t.holds(ref, h) {
		return false
	}
	return pinTree || (ref != nil && h.number <= ref.number+uint64(t.window)) || t.nearTop(top, h)
}

// nearTop reports whether h lies within reorgWindow below top.
func (t *ChainTracker) nearTop(top, h *chainHeader) bool {
	return h.number+uint64(t.window) >= top.number
}

// outside ends the walk or fill e of root r when h, the next header down,
// lies outside the window: for good below the head's window, and capped
// reorgWindow below the top of a tree neither uncapped, the pins' tree or
// one a Read waits on fill in, which bounds the fetches of a tree that may
// never join.
func (t *ChainTracker) outside(e *extension, r *node, h *chainHeader, uncapped bool) bool {
	switch {
	case !t.keeps(nil, h, true):
		e.atBase = true
	case uncapped || t.nearTop(t.treeTop(r), h):
		return false
	default:
		e.capped = true
	}
	e.walk, t.treesDirty = 0, true
	return true
}

// fillRoots are the roots of the trees that hold a cursor a Read waits on
// fill for; nil while none does.
func (t *ChainTracker) fillRoots() map[*node]bool {
	t.fillMu.Lock()
	defer t.fillMu.Unlock()
	var roots map[*node]bool
	for h := range t.fillReads {
		if n := t.nodes[h]; n != nil {
			if roots == nil {
				roots = make(map[*node]bool)
			}
			roots[t.rootOf(n)] = true
		}
	}
	return roots
}

// extendRoots starts the next step of every root's walk or fill; a tracker
// no history serves only walks.
func (t *ChainTracker) extendRoots() {
	if !t.canFetch() {
		return
	}
	pinRoot, reads, fills := t.pinRoot(), t.fillRoots(), t.extends()
	for r, e := range t.exts {
		if uncapped := r == pinRoot || reads[r]; !e.busy && !e.atBase && (!e.capped || uncapped) && (fills || e.walk > 0) {
			t.extend(r, e, uncapped)
		}
	}
}

// fillsBelow reports whether fill fetches height n: within reorgWindow
// blocks below the window's reference, or deeper while a Resumable tap is
// open or a Read waits on fill. Only consumers that resume from their own
// cursor read below reorgWindow, so the rest of the window is fetched for
// them alone.
func (t *ChainTracker) fillsBelow(n uint64) bool {
	ref := t.windowRef()
	return ref == nil || n+uint64(t.window) >= ref.number || t.deepFill.Load() > 0
}

// windowRef is the header the window hangs from: the head, or the highest
// held header while nothing is pinned.
func (t *ChainTracker) windowRef() *chainHeader {
	if h := t.head(); h != nil {
		return h
	}
	return t.maxHeld
}

func (t *ChainTracker) extend(r *node, e *extension, uncapped bool) {
	// Block 0, or the chain's first block, which names the all-zero
	// parentHash: the root is final (spec §6.5 rule 2).
	if r.h.number == 0 || r.h.parentHash == ([32]byte{}) {
		e.atBase, e.walk, t.treesDirty = true, 0, true
		return
	}
	// The parent is no newer than r: when even r's time puts its height
	// outside the window, the parent is outside too. It is at the height
	// below r that is no known null round.
	below := t.nulls.below(r.h.number)
	if t.outside(e, r, &chainHeader{number: below, timestamp: r.h.timestamp}, uncapped) {
		return
	}
	class := classFill
	if e.walk > 0 {
		class = classHead
	} else if !t.fillsBelow(below) {
		return
	}
	want := r.h.parentHash
	method, ref, upstream := "eth_getBlockByNumber", fmt.Sprintf("0x%x", below), ""
	if e.byHash {
		method, ref, upstream = "eth_getBlockByHash", fmt.Sprintf("0x%x", want), e.sender
	}
	done := func(h *chainHeader, err error) {
		if t.exts[r] != e {
			return
		}
		e.busy = false
		epoch, null := NullRoundOf(err)
		switch {
		case err == nil && h.hash == want && t.nulls.links(h, r.h):
			t.extended(r, e, h)
		case err == nil && h.hash == want:
			// The parent's hash under another number: no answer joins this
			// root, so its extension ends and it stays a root.
			e.atBase, e.walk, t.treesDirty = true, 0, true
		case !e.byHash && null && epoch == below:
			// No block at that height: the next step asks the one below it,
			// and the parent links across the null rounds.
			t.nullRound(below)
		case !e.byHash && againstNumber(err):
			e.byHash = true
		case e.byHash && e.walk > 0:
			// The sender does not serve its own parent: the walk ends here,
			// its lowest header stays a root, and fill sweeps for the rest.
			e.walk, e.sender = 0, ""
		case e.byHash && errors.Is(err, errFetchNotFound):
			// Every upstream of a full sweep answered null for the parent:
			// the root is final (spec §6.5 rule 2), never asked again.
			e.atBase, t.treesDirty = true, true
		}
	}
	e.busy = true
	if e.walk == 0 {
		e.ahead.leave(0)
		e.ahead = nil
	} else if !e.byHash {
		defer t.askAhead(e, below)
		if w := e.ahead.take(below); w != nil {
			t.awaitHeader(w, done)
			return
		}
	}
	t.submitHeader(t.headerSpec(class, method, ref, upstream, false), done)
}

// take returns the fetch of height n, if asked, and leaves the fetches
// above n, which the walk passed.
func (a *walkAhead) take(n uint64) *fetchWaiter {
	if a == nil {
		return nil
	}
	w := a.out[n]
	delete(a.out, n)
	a.leave(n + 1)
	return w
}

// leave drops the fetches of height from and above; a queued one drops
// with its last waiter.
func (a *walkAhead) leave(from uint64) {
	if a == nil {
		return
	}
	for k, w := range a.out {
		if k >= from {
			w.leave()
			delete(a.out, k)
		}
	}
}

// askAhead submits, beside walk e's step at height n, by-number fetches of
// the heights below n the walk will need (spec §6.5 rule 1): down to, not
// including, the highest held header below n, at most the walk's
// remaining blocks and class 1's share of the scheduler's limit counted
// with the step. A height asked before, or known to be a null round, is
// not asked.
func (t *ChainTracker) askAhead(e *extension, n uint64) {
	if e.ahead == nil {
		e.ahead = &walkAhead{out: make(map[uint64]*fetchWaiter), low: n}
	}
	a := e.ahead
	if a.low > n {
		a.low = n
	}
	span := uint64(min(e.walk, t.fetch.classShare(classHead)))
	if span > n+1 {
		span = n + 1
	}
	for floor := n + 1 - span; a.low > floor && len(t.heights[a.low-1]) == 0; {
		if a.low--; !t.nulls.has(a.low) {
			a.out[a.low] = t.fetch.submit(nil, t.headerSpec(classHead, "eth_getBlockByNumber", fmt.Sprintf("0x%x", a.low), "", false))
		}
	}
}

// nullRound records that height n has no block: roots waiting on a held
// parent below it may link now.
func (t *ChainTracker) nullRound(n uint64) {
	if t.nulls.has(n) {
		return
	}
	t.nulls = t.nulls.with(n)
	for ph := range t.waiting {
		if p := t.nodes[ph]; p != nil {
			t.join(p)
		}
	}
}

// pruneNulls forgets the null rounds more than reorgWindow below every
// held root, where no header the window holds can link across them any
// more, and the headers judged no null-round gap below the window.
func (t *ChainTracker) pruneNulls() {
	lo := uint64(0)
	for r := range t.exts {
		if lo == 0 || r.h.number < lo {
			lo = r.h.number
		}
	}
	if len(t.nulls) > 0 && lo > uint64(t.window) {
		t.nulls = t.nulls.from(lo - uint64(t.window))
	}
	if ref := t.windowRef(); ref != nil {
		for hash, n := range t.notGaps {
			if n+uint64(t.window) < ref.number {
				delete(t.notGaps, hash)
			}
		}
	}
}

// probeGap is rule 1 for vote msg whose held parent p sits more than one
// height below it: its sender is asked the heights between not known to be
// null rounds, one at a time from the top, by number. Once every one
// answered a null round the vote is handled again and links; the first
// other answer ends the probe and drops it, as a parent under a number far
// below its child is dropped (§19 U12), and the header's later votes ask
// nothing (notGaps, kept while the window holds its height). A gap wider
// than reorgWindow is dropped at once. Votes for the same header wait on
// one probe.
func (t *ChainTracker) probeGap(msg trackerMsg, p *chainHeader) {
	h := msg.hdr
	if _, judged := t.notGaps[h.hash]; judged || h.number <= p.number || h.number-p.number > uint64(t.window) || !t.canFetch() {
		return
	}
	if waiting, ok := t.gaps[h.hash]; ok {
		t.gaps[h.hash] = append(waiting, msg)
		return
	}
	t.gaps[h.hash] = []trackerMsg{msg}
	t.probeNext(h, p, msg.upstream)
}

// probeNext asks sender the highest height between p and h not known to be
// a null round, or, with none left, hands h's waiting votes back.
func (t *ChainTracker) probeNext(h, p *chainHeader, sender string) {
	n := t.nulls.below(h.number)
	for n > p.number && t.nulls.has(n) {
		n--
	}
	if n <= p.number {
		msgs := t.gaps[h.hash]
		delete(t.gaps, h.hash)
		for _, m := range msgs {
			t.handleHeader(m)
		}
		return
	}
	t.submitHeader(t.headerSpec(classHead, "eth_getBlockByNumber", fmt.Sprintf("0x%x", n), sender, false), func(_ *chainHeader, err error) {
		if _, ok := t.gaps[h.hash]; !ok {
			return
		}
		if epoch, null := NullRoundOf(err); !null || epoch != n {
			delete(t.gaps, h.hash)
			t.notGaps[h.hash] = h.number
			return
		}
		t.nullRound(n)
		t.probeNext(h, p, sender)
	})
}

// againstNumber reports whether a by-number fetch's outcome is evidence
// against the number path, so the extension asks by hash: an answer whose
// hash is not the child's parentHash, no block, an answer that does not
// decode, or one an integrity check rejected. A capacity refusal, timeout
// or transport failure is none: the extension stays by number, and the
// key's backoff spaces its retries.
func againstNumber(err error) bool {
	if err == nil || errors.Is(err, errFetchNotFound) || errors.Is(err, errFetchUndecoded) ||
		common.HasErrorCode(err, common.ErrCodeEndpointContentValidation) {
		return true
	}
	var ex *common.ErrUpstreamsExhausted
	if errors.As(err, &ex) {
		for _, e := range ex.Errors() {
			if common.HasErrorCode(e, common.ErrCodeEndpointContentValidation) {
				return true
			}
		}
	}
	return false
}

// extended holds a root's fetched parent; the root joins under it, and the
// walk or fill moves to the parent while the parent is itself a root.
func (t *ChainTracker) extended(r *node, e *extension, h *chainHeader) {
	if t.outside(e, r, h, r == t.pinRoot() || t.fillRoots()[r]) {
		return
	}
	p := t.nodes[h.hash]
	if p == nil {
		p = t.hold(h)
	}
	if p.parent != nil {
		return
	}
	if ne := t.exts[p]; ne != nil {
		ne.sender, ne.walked, ne.ahead = e.sender, e.walked, e.ahead
		ne.walk = max(0, e.walk-1)
	}
}

// submitHeader queues a tracker-owned header fetch; the tracker waits on it
// and done runs on the tracker's goroutine with the answer.
func (t *ChainTracker) submitHeader(spec fetchSpec, done func(h *chainHeader, err error)) {
	t.awaitHeader(t.fetch.submit(nil, spec), done)
}

// awaitHeader runs done on the tracker's goroutine with w's answer.
func (t *ChainTracker) awaitHeader(w *fetchWaiter, done func(h *chainHeader, err error)) {
	t.fetch.bg.Go(func() {
		res := w.wait(t.ctx)
		h, _ := res.val.(*chainHeader)
		err := res.err
		if err == nil && h == nil {
			err = errFetchUndecoded
		}
		t.mb.put(trackerMsg{kind: msgCall, fn: func() { done(h, err) }})
	})
}

// heldOrHold returns the held node for h, holding it first when new.
func (t *ChainTracker) heldOrHold(h *chainHeader) *node {
	if nd := t.nodes[h.hash]; nd != nil {
		return nd
	}
	return t.hold(h)
}

// settleOutcome is what a settle round came to.
type settleOutcome uint8

const (
	settleUnanswered settleOutcome = iota // no target answered, or none to Ask
	settleTied                            // answers came, and rule 4 still ties
	settleDeferred                        // it waits on an Ask's backoff, or its client left first
	settleMoved                           // the pins under its key moved before it ended
	settleDecided
)

var settleOutcomeNames = [...]string{"unanswered", "tied", "deferred", "moved", "decided"}

// settleReason is why a round started (spec §17).
type settleReason uint8

const (
	settleTie     settleReason = iota // a tie in rule 4
	settleFork                        // the refresh of a vote off the pins (§6.3)
	settleRecheck                     // a client's ReconfirmPin
)

var settleReasonNames = [...]string{"tie", "fork", "recheck"}

// logSettle logs the end of round s (spec §17) under the key it started
// with: a decided round re-keys on the block it pinned, which names no
// branch and so hid what the round weighed.
func (t *ChainTracker) logSettle(s *settleState, o settleOutcome) {
	ev := t.transition(zerolog.InfoLevel, "settle").Str("reason", settleReasonNames[s.reason]).
		Str("outcome", settleOutcomeNames[o]).Int("answers", len(s.answers))
	if p := s.started.pinned; p != nil {
		ev = ev.Uint64("pinned", p.h.number).Str("pinnedHash", p.h.hashHex)
	}
	if len(s.started.branch) > 0 {
		b := s.started.branch[0].h
		ev = ev.Uint64("branch", b.number).Str("branchHash", b.hashHex)
	}
	answers := make([]voter, 0, len(s.answers))
	for who, a := range s.answers {
		answers = append(answers, voter{who, a})
	}
	ev.Array("answered", t.votesArr(answers)).Array("votes", t.votesArr(t.baseVotes())).Msg("chain tracker settle ended")
}

// settleCount counts the end of round s in erpc_chain_tracker_settle_total.
func (t *ChainTracker) settleCount(s *settleState, outcome string) {
	telemetry.CounterHandle(telemetry.MetricChainTrackerSettleTotal, t.projectId(), t.networkLabel(), settleReasonNames[s.reason], outcome).Inc()
}

// settleState is one settle round (§6 rule 5, Settle rounds): an Ask with a
// hash need of each of up to settleAsks targets for one key, for at most
// W. Each answer, once its walk ended, is its voter's hash vote, or, from
// a target without a counted vote, one more vote for this decision.
type settleState struct {
	key      roundKey
	started  roundKey // key when the round started
	reason   settleReason
	answers  map[string]*node // target id -> its answer
	out      int              // Asks still out
	inflight bool
	decided  bool
	// ends is W after the round started: walks still out then are no
	// answer.
	ends time.Time
	// asked counts the targets Asked; deferred those whose Ask was refused
	// or backed off.
	asked, deferred int
	// next is the soonest moment one of its targets' Asks may fetch again.
	next time.Time
	// head is the head the round decided: its answers back no pin above.
	head    *node
	waiters []chan settleOutcome
}

func (s *settleState) notify(o settleOutcome) {
	for _, w := range s.waiters {
		report(w, o)
	}
	s.waiters = nil
}

// report hands a settle's outcome to one waiter; it never blocks.
func report(ch chan settleOutcome, o settleOutcome) {
	select {
	case ch <- o:
	default:
	}
}

// headAsker is the network's Ask of one upstream's head (spec §6.8).
type headAsker interface {
	EvmAskHead(ctx context.Context, upstreamId string, need common.HeadNeed, pace time.Duration, after time.Time, reason common.AskReason) common.HeadAnswer
}

var errHeadAskPanicked = errors.New("head ask panicked")

// askHead Asks upstream id's head at pace, after after (common.EvmStatePoller
// Ask), off the tracker's goroutine; done runs on it with the answer. A
// panic in the Ask is a failed answer. false: the network has no Ask.
func (t *ChainTracker) askHead(id string, need common.HeadNeed, pace time.Duration, after time.Time, reason common.AskReason, done func(common.HeadAnswer)) bool {
	n, ok := t.network.(headAsker)
	if !ok || t.fetch == nil {
		return false
	}
	t.fetch.bg.Go(func() {
		a := common.HeadAnswer{Err: errHeadAskPanicked}
		t.callNetwork("head-ask", func() { a = n.EvmAskHead(t.ctx, id, need, pace, after, reason) })
		t.mb.put(trackerMsg{kind: msgCall, fn: func() { done(a) }})
	})
	return true
}

// heldFetcher is the network's fetch of one block by number from one
// upstream for the block clock (EvmStatePoller.FetchHeld, spec §6.4,
// §6.8).
type heldFetcher interface {
	EvmFetchHeld(ctx context.Context, upstreamId string, number uint64) common.HeadAnswer
}

// fetchHeld fetches block number from upstream id (heldFetcher) off the
// tracker's goroutine; done runs on it with the answer, after the vote it
// carried. A panic in the fetch is a failed answer. false: the network
// has no such fetch.
func (t *ChainTracker) fetchHeld(id string, number uint64, done func(common.HeadAnswer)) bool {
	n, ok := t.network.(heldFetcher)
	if !ok || t.fetch == nil {
		return false
	}
	return t.fetch.bg.Go(func() {
		a := common.HeadAnswer{Err: errHeadAskPanicked}
		t.callNetwork("held-fetch", func() { a = n.EvmFetchHeld(t.ctx, id, number) })
		t.mb.put(trackerMsg{kind: msgCall, fn: func() { done(a) }})
	})
}

// heldAnswer holds an Ask's header; nil for a failed Ask.
func (t *ChainTracker) heldAnswer(a common.HeadAnswer) *node {
	sh, ok := a.Header.(SourceHeader)
	if a.Err != nil || !ok {
		return nil
	}
	return t.heldOrHold(sh.h)
}

// startSettle starts round s: an Ask of each target with need, reason
// settle, after the answer the last round took from it, so a retry at the
// soonest target's Next never takes another target's previous answer.
// With every Ask refused, s ends at once and false is returned. With no
// target no round starts, nothing is logged and no retry is set: the next
// vote runs rule 4 again; a waiter hears unanswered.
func (t *ChainTracker) startSettle(s *settleState, targets []string, need common.HeadNeed, waiter chan settleOutcome) bool {
	if len(targets) == 0 {
		if waiter != nil {
			report(waiter, settleUnanswered)
		}
		return false
	}
	s.started, s.answers, s.inflight, s.ends = s.key, make(map[string]*node), true, time.Now().Add(t.W())
	if waiter != nil {
		s.waiters = append(s.waiters, waiter)
	}
	t.settle = s
	for _, id := range targets {
		s.asked++
		if t.askHead(id, need, 0, t.settleTaken[id], common.AskSettle, func(a common.HeadAnswer) { t.settleAnswered(s, id, a) }) {
			s.out++
		} else {
			s.deferred++
		}
	}
	if s.out > 0 {
		return true
	}
	t.endSettle(s)
	return false
}

// startTie starts a round over k, a tie rule 4 meets, when one may start.
func (t *ChainTracker) startTie(k roundKey) bool {
	return t.maySettle(k) && t.startSettle(&settleState{key: k, reason: settleTie}, t.tieTargets(k), common.HeadNeedHash, nil)
}

// settleAnswered takes target id's answer to round s. A failed Ask, a
// panic or backoff included, ends that target's part of the round; an
// answer after the round ended is no answer.
func (t *ChainTracker) settleAnswered(s *settleState, id string, a common.HeadAnswer) {
	if t.settle != s || !s.inflight {
		return
	}
	s.out--
	if !a.At.IsZero() {
		t.settleTaken[id] = a.At
	}
	if !a.Next.IsZero() && (s.next.IsZero() || a.Next.Before(s.next)) {
		s.next = a.Next
	}
	if a.Outcome == common.AskBackoff {
		s.deferred++
	}
	nd := t.heldAnswer(a)
	if nd == nil {
		return
	}
	s.answers[id] = nd
	if t.votes[id] == nd {
		t.voteAt[id] = maxTime(t.voteAt[id], a.At)
	}
	t.walkFrom(nd, id)
}

// endSettle decides once every answer is in and walked, or W after the
// round started: rule 4 over the votes and the walked answers. A round
// whose key no longer stands never reports decided: its answers no longer
// count, and the path came from votes alone. A round whose every Ask was
// refused or backed off is deferred. A tie, or no answer, allows the next
// round over its key after the targets' Ask backoff. The round is decided,
// and its outcome recorded, on the pins it moved, after the move evicted
// what left the window and before their view is published: its answers
// count there, so the losing vote never disputes the block it chose. The
// waiters hear the outcome last, so they read the pins it left.
func (t *ChainTracker) endSettle(s *settleState) {
	s.inflight = false
	t.markRefreshed(s.key)
	stands := t.stands(s.key)
	path, tie := t.decide()
	moved := path != nil && t.movePins(path)
	answered := 0
	for _, a := range s.answers {
		if t.alive(a) && !t.walking(a) {
			answered++
		}
	}
	o := settleDecided
	switch {
	case !stands:
		o = settleMoved
	case answered == 0 && s.asked > 0 && s.deferred == s.asked:
		o = settleDeferred
	case answered == 0:
		o = settleUnanswered
	case len(tie) > 0:
		o = settleTied
	}
	if o == settleDecided {
		// The decision is the key now: the block it pinned is its pinned
		// side, so its answers count while that stands.
		s.decided, s.key = true, t.rekey(s.key)
		if len(t.pins) > 0 {
			s.head = t.pins[len(t.pins)-1]
		}
		delete(t.retryAt, s.key.name)
		t.settleCount(s, "decided")
		t.logSettle(s, settleDecided)
	} else {
		t.undecided(s, o)
	}
	if moved {
		t.publish()
	} else if o == settleDecided {
		// The decided answers back their branch now: waiters read that.
		t.gateSend()
	}
	s.notify(o)
}

// undecided records s as ended without a decision. The next round over its
// key waits for the soonest of its targets' Ask backoffs; with none, for
// one block time.
func (t *ChainTracker) undecided(s *settleState, o settleOutcome) {
	now := time.Now()
	for k, at := range t.retryAt {
		if !at.After(now) {
			delete(t.retryAt, k)
		}
	}
	at := s.next
	if !at.After(now) {
		at = now.Add(t.BlockTime())
	}
	t.retryAt[s.key.name] = at
	t.settleCount(s, "undecided")
	t.logSettle(s, o)
}

// waits reports whether a round over k waits on its retry time.
func (t *ChainTracker) waits(k roundKey) bool {
	return time.Now().Before(t.retryAt[k.name])
}

// keepsPlace reports whether the last round still holds its place:
// undecided and before its retry, or decided while its key stands and its
// answers count (backs). A client's re-check of another key never
// displaces it.
func (t *ChainTracker) keepsPlace(s *settleState) bool {
	if s.decided {
		return t.stands(s.key) && t.backs(s, t.baseVotes())
	}
	return t.waits(s.key)
}

// maySettle: one round at a time. A round over k waits for the round in
// flight and for its own retry time; after a decided round over k it does
// not run while that key stands.
func (t *ChainTracker) maySettle(k roundKey) bool {
	switch s := t.settle; {
	case s != nil && s.inflight:
		return false
	case t.waits(k):
		return false
	case s != nil && s.decided && s.key.name == k.name:
		return !t.stands(s.key)
	default:
		return true
	}
}

// requestSettle is ReconfirmPin's settle: it joins the round in flight and
// waits for its answers, or runs one over the tie rule 4 meets, else over
// the pin at number. A decided round over that key that still stands
// reports decided at once. A round over that key before its retry, or a
// last round over another key that still holds its place, defers it.
func (t *ChainTracker) requestSettle(settled chan settleOutcome, number int64) {
	s := t.settle
	if s != nil && s.inflight {
		s.waiters = append(s.waiters, settled)
		return
	}
	k := keyOf(nil, nil)
	if number >= 0 {
		k = keyOf(t.pinNode(uint64(number)), nil)
	}
	if _, tie := t.decide(); len(tie) > 0 {
		k = t.tieKey(tie)
	}
	switch {
	case s != nil && s.decided && s.key.name == k.name && t.stands(s.key):
		report(settled, settleDecided)
	case t.waits(k), s != nil && s.key.name != k.name && t.keepsPlace(s):
		report(settled, settleDeferred)
	default:
		t.startSettle(&settleState{key: k, reason: settleRecheck}, t.tieTargets(k), common.HeadNeedHash, settled)
	}
}

// tieTargets are the targets of a round over k, a tie or a client's
// re-check (spec §6.8): the voters without a counted vote that decides k,
// then the non-voters, in selection order, up to settleAsks. A vote below
// k's blocks, or in another tree, has no say in k: only its answer can
// break the tie.
func (t *ChainTracker) tieTargets(k roundKey) []string {
	var out []string
	for _, id := range t.voters.Voters {
		if v := t.votes[id]; !(t.counts(id) && t.alive(v) && t.decides(k, v)) && len(out) < settleAsks {
			out = append(out, id)
		}
	}
	for _, id := range t.voters.Others {
		if len(out) < settleAsks {
			out = append(out, id)
		}
	}
	return out
}

// decides reports whether vote n takes part in round k: it is, or descends
// from, one of k's blocks. A key that names no block takes every vote.
func (t *ChainTracker) decides(k roundKey, n *node) bool {
	if k.pinned == nil && len(k.branch) == 0 {
		return true
	}
	in := func(b *node) bool { return b != nil && (b == n || isAncestor(b, n)) }
	return in(k.pinned) || slices.ContainsFunc(k.branch, in)
}

// refreshTargets are §6.3's refresh for voter off's vote nd off the pins:
// the voters, other than off, that are on no conflicting branch and whose
// vote is older than nd's, oldest evidence first (§6.8), up to settleAsks.
// A voter without a counted vote has the oldest vote: left out, a refresh
// heard only the backers of the pins and moved them on a majority of the
// voters that happened to be fresh (§19 C14).
func (t *ChainTracker) refreshTargets(off string) []string {
	at := t.voteAt[off]
	vote := func(u string) (time.Time, bool) {
		if v := t.votes[u]; t.counts(u) && t.alive(v) {
			return t.voteAt[u], !t.conflicts(v)
		}
		return time.Time{}, true
	}
	var out []string
	for _, u := range t.voters.Voters {
		if e, behind := vote(u); u != off && behind && e.Before(at) {
			out = append(out, u)
		}
	}
	if len(out) > settleAsks {
		t.oldestEvidenceFirst(out, func(u string) time.Time {
			e, _ := vote(u)
			return e
		})
	}
	return out[:min(len(out), settleAsks)]
}

// forkPoint names where nd's branch leaves the pins: the pinned parent of
// its first block off them; "" for a tree that does not join the pins.
func (t *ChainTracker) forkPoint(nd *node) string {
	if p := t.branchOf(nd).parent; p != nil {
		return p.h.hashHex
	}
	return ""
}

// refreshed reports whether voter u's vote nd off the pins was refreshed
// (spec §6.3) at its fork point: a round over its dispute ended there, a
// decided round over it stands, or no vote behind the pins is older.
// Otherwise it starts that round when one may start, Asking each target
// with a fork need: a fetch sent before the round, as old as the vote it
// would refresh, is no answer.
func (t *ChainTracker) refreshed(u string, nd *node) bool {
	fork := t.forkPoint(nd)
	if at, ok := t.refreshedAt[u]; ok && at == fork {
		return true
	}
	k := t.disputeOf(nd)
	if s := t.settle; s != nil && !s.inflight && s.decided && s.key.name == k.name && t.stands(s.key) {
		t.refreshedAt[u] = fork
		return true
	}
	targets := t.refreshTargets(u)
	if len(targets) == 0 {
		t.refreshedAt[u] = fork
		return true
	}
	if t.maySettle(k) {
		t.startSettle(&settleState{key: k, reason: settleFork}, targets, common.HeadNeedFork, nil)
	}
	return false
}

// markRefreshed records a round over k as the refresh of every vote off
// the pins that k disputes: a tie round over the same branch Asks the
// voters without a fresh vote too, and one round per dispute is the
// refresh (spec §6.5 rule 5). Waiting for a round of its own let the tie
// rounds over that branch starve it, so the off voter was never polled
// or demoted.
func (t *ChainTracker) markRefreshed(k roundKey) {
	if !k.disputed() {
		return
	}
	for u, v := range t.votes {
		if t.counts(u) && t.alive(v) && t.conflicts(v) && t.disputeOf(v).name == k.name {
			t.refreshedAt[u] = t.forkPoint(v)
		}
	}
}

// demand reports whether newHeads demand stands for this tracker, and the
// fastest pace it needs heads at (0 every block): an open tap of the
// network for the network-wide tracker; a tap open on a group tracker, at
// the integrity follow interval, since only its follow tap reads a group.
func (t *ChainTracker) demand() (pace time.Duration, ok bool) {
	if t.selector != "" {
		return t.followInterval(), t.taps.Load() > 0
	}
	n, isNet := t.network.(interface {
		EvmHeadsDemand() (time.Duration, bool)
	})
	if !isNet {
		return 0, false
	}
	return n.EvmHeadsDemand()
}

// followInterval is the integrity follow tap's pace (spec §3 demand).
func (t *ChainTracker) followInterval() time.Duration {
	if t.network == nil {
		return common.DefaultIntegrityFollowInterval
	}
	if cfg := t.network.Config(); cfg != nil && cfg.Integrity != nil {
		return cfg.Integrity.Follow.IntervalOrDefault()
	}
	return common.DefaultIntegrityFollowInterval
}

// conflicts reports whether a vote is off the pins (spec §6.3): neither
// pinned nor above the head on its branch, and its branch disputes a pin
// (rival). A tree that does not link, above the head or below the pins'
// first block, is no evidence of a fork: a tracker that does not walk
// holds every poll's vote that way.
func (t *ChainTracker) conflicts(nd *node) bool {
	if len(t.pins) == 0 || t.pinned(nd) || isAncestor(t.pins[len(t.pins)-1], nd) {
		return false
	}
	return t.rival(t.branchOf(nd)) != nil
}

// rearm ticks the tracker at its next deadline: the block clock's next
// fire, the end of a settle round's W or of an undecided round's backoff,
// the moment the soonest hash voter's hash age passes W, or the moment a
// vote off the pins has been off for W (minority fork). It runs after
// every batch, so a deadline that fires never hides a later one. A
// deadline that passed during this batch (batchStart <= due <= now) still
// ticks once so it is never lost until the next message; one already past
// before the batch began (a recovered panic, an idle retryAt, a frozen
// clock) is ignored so the tracker never spins.
func (t *ChainTracker) rearm(batchStart time.Time) {
	now := time.Now()
	var at time.Time
	soonest := func(due time.Time) {
		if due.IsZero() || due.Before(batchStart) {
			return
		}
		if at.IsZero() || due.Before(at) {
			at = due
		}
	}
	soonest(t.clock.due())
	if s := t.settle; s != nil {
		if s.inflight {
			soonest(s.ends)
		} else {
			soonest(t.retryAt[s.key.name])
		}
	}
	soonest(t.voters.Next)
	soonest(t.forkAt)
	if at.Equal(t.wakeAt) && (at.IsZero() || at.After(now)) {
		return
	}
	t.wakeAt = at
	switch {
	case at.IsZero():
		if t.wake != nil {
			t.wake.Stop()
		}
	case t.wake == nil:
		t.wake = time.AfterFunc(max(at.Sub(now), 0), func() { t.mb.put(trackerMsg{kind: msgTick}) })
	default:
		t.wake.Reset(max(at.Sub(now), 0))
	}
}

// follow runs the integrity follow tap (spec §13) from the network's first
// client request (ClientRequested): it holds newHeads demand at
// integrity.follow.interval's pace, so the block clock runs while clients
// are quiet, hands each new head to the state prober and sets the tap's
// lag behind the view's Head. Out of range restarts it after the head.
func (t *ChainTracker) follow(ctx context.Context) {
	tn, ok := t.network.(interface {
		EvmTaps() (*indexer.Taps, string)
	})
	if !ok {
		return
	}
	taps, key := tn.EvmTaps()
	if taps == nil {
		return
	}
	for ctx.Err() == nil {
		err := taps.RunChain(ctx, key, "integrity", "follow", t, nil, indexer.ReadOpts{Pace: t.followInterval()}, func(b indexer.Batch) (int, error) {
			if len(b.Applied) == 0 {
				return 0, nil
			}
			if p := stateProberFor(t.network); p != nil {
				p.onNewHead(int64(b.Next.Number))
			}
			if head, ok := t.View().Head(); ok {
				telemetry.MetricChainTrackerLag.WithLabelValues(t.projectId(), t.networkLabel(), t.group).
					Set(float64(head.Number - min(head.Number, b.Next.Number)))
			}
			return len(b.Applied), nil
		})
		if ctx.Err() != nil {
			continue
		}
		if errors.Is(err, indexer.ErrOutOfRange) {
			t.transition(zerolog.InfoLevel, "out_of_range").Err(err).
				Msg("integrity follow tap out of range; restarting after the head")
			continue
		}
		t.network.Logger().Warn().Err(err).Str("network", t.networkLabel()).Str("group", t.group).
			Msg("integrity follow tap ended; restarting after the head")
		select {
		case <-ctx.Done():
		case <-time.After(followTapPause):
		}
	}
}
