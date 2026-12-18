package evm

import (
	"cmp"
	"context"
	"errors"
	"math"
	"slices"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/telemetry"
)

// clockFit is how many recent blocks the block clock's phase fits. The
// fit spaces them by the block time estimate, so its error moves the
// phase by about clockFit/2 of it: few blocks keep a cold estimate (whole
// second timestamps) from moving fires by a block.
const clockFit = 8

// clockUnknownRTT stands in for a voter's round trip before the clock
// measured one.
const clockUnknownRTT = 150 * time.Millisecond

// headClock is a lane's block clock (spec §6.8): when no push brought the
// next block, it spends the voters' turns, the latest polls their
// statePollerInterval pays for, at the times the block may arrive: a
// ladder of rungs whose last sights the block at its 97th percentile,
// each rung one due voter's fetch, then tail rungs at the lane's turn
// rate until the block comes; the first sight stops the ladder, and the
// turns not sent vote at once. It runs while the lane has demand: a
// tap that needs newHeads, or a read of latest or one that needs the
// view to move (MarkRead) within 2 W. Only the tracker's goroutine
// touches it.
type headClock struct {
	// sights are the first local sights of the newest numbers, ascending,
	// at most clockFit.
	sights []clockSight
	// fit is the sights the phase reads (phasePoint), ascending, at most
	// clockFit: when blocks become available, not when one first reached
	// this instance.
	fit []clockSight
	// pushLane: a push brought a first sight since the reset, so only
	// on-time pushes and fetch answers before the predicted sight move the
	// phase. missed counts the first sights in a row no on-time push
	// brought (pushFed). pushCached: the last push was the cache's poll
	// of its own voter. cacheFed: such a poll brought a first sight since
	// the reset; the hold bounds taken before it were cleared then.
	pushLane   bool
	pushCached bool
	cacheFed   bool
	missed     int
	// off is where the ladder's last rung sights the next block relative
	// to its predicted sight, in block times, so it holds while the block
	// time estimate moves from its cold value. It moves once per block, at
	// the block's first sight (saw): up 32 steps when the first tail rung
	// brought it, down 1 when a rung did, never for a later block (a late
	// proposal, a missed slot); so it settles where 3% of the blocks need
	// a tail rung (k ≈ 1.9 at any spread) and leaves late proposals to
	// the tail.
	off    float64
	offSet bool
	// arrival: target is planned on its slot (planArrival), its probe sent
	// to sight the block aim after the slot's timestamp, at slotAt (which
	// an ahead fetch leaves alone, unlike sk). tsTop is the top sight's
	// block timestamp (0: its header carries none); grid counts the first
	// sights in a row timestamped a whole number of slots after the one
	// before, a missed slot included (arrivalSlot). aim moves once per
	// block, at its first sight within a quarter block of slotAt: up one
	// step (delta) when the probe answered below the target, down a quarter
	// step when it did not, within [0, bt/2]; so it settles where a fifth of
	// the probes are early, and those find the block a step later; a missed
	// slot or a late proposal moves nothing.
	// aimSet: aim was laid.
	arrival bool
	tsTop   uint64
	grid    int
	slotAt  time.Time
	aim     time.Duration
	aimSet  bool
	// out is the fetch off the ladder the clock waits on (catch-up,
	// guarantee, holder, idle edge, cold) until it answers or its hedge
	// time passes; nil while none is.
	out *clockFire
	// target is the number the clock fetches for: the top sight's next;
	// planned once its fires are laid (plan).
	target  uint64
	planned bool
	// rungs are target's fires not sent yet, by send time; sent the ones
	// sent and still in flight (dropped in clockAnswered); votes the due
	// voters that take no rung (laggards), which may vote at target's sight.
	// k is the ladder's rung count; sk its last rung's sight; tails the tail
	// rungs added, tailsSent those sent; tailAt the send times of target's
	// first two tail fires (byFirstTail); delta the rungs' spacing; misses
	// the fires past the tail of a lane the ladder does not run, which double
	// the delay up to W; lastDone when the last fire answered or was hedged.
	// held are the due turns a cache-fed lane's sight holds until each
	// voter likely holds the block (vote), by send time.
	rungs     []clockRung
	sent      []*clockFire
	votes     []string
	held      []clockRung
	k, tails  int
	tailsSent int
	tailAt    [2]time.Time
	sk        time.Time
	delta     time.Duration
	misses    int
	lastDone  time.Time
	// ladder: target's sight moves off; predicted is when it was due;
	// kEarly: the ladder's last rung (S_k) answered below the target;
	// early: any of its fires did, so the target's next sight brackets
	// when the block came; ladderFetched: at least one ladder fire for the
	// current target completed an actual upstream AskFetched; sharedRetryAfter:
	// earliest time addTail may fire after a ladder AskSharedFresh answer.
	ladder, kEarly, early, ladderFetched bool
	sharedRetryAfter                     time.Time
	predicted                            time.Time
	nextAt, lastFire                     time.Time
	// pace is the active head-clock pacing floor (0 every block), updated each
	// runClock and plan so addTail and fire honor it consistently.
	pace time.Duration
	// scheduled: target's last rung was not sent when a sight brought
	// target, which the next run counts as skipped_push; a held or ahead
	// fetch that took the rungs' place sent the target's fetch.
	scheduled bool
	skips     int
	ups       map[string]*clockVoter
	// taken is, per voter, the At of the last answer the clock took from
	// it: the next fetch must be newer (Ask's after).
	taken map[string]time.Time
	// edge is the fetch that answers the first read after an idle W
	// (ChainTracker.LatestRead). Its answer sets edgeTo, the number it
	// brought: the edge ends once the view reaches it, or at edgeBy, W
	// after the answer, when it never does (a fork, a walk that fails);
	// edgeDone ends it at the next run.
	edge     *clockFire
	edgeTo   uint64
	edgeBy   time.Time
	edgeDone bool
	// coldRetryAt delays the next cold clock fire (before any sight) after a
	// non-fetched answer such as AskSharedFresh or AskBackoff so an in-memory
	// peer-mesh lease check cannot tight-spin the tracker goroutine.
	coldRetryAt time.Time
	// proven is the highest block shown to exist above the top sight, by a
	// by-hash answer (Proven) or the cache's head (Sighted), at provenAt;
	// provenBy the voter it prefers for the probe, provenHeld when that
	// voter's own answer showed it; 0 once spent (proveTarget). provedFor is
	// the last target a proof's probe was planned for: one per target;
	// heldFor the last target a held fetch went for, whose proof stands
	// until that fetch brings the block.
	proven     uint64
	provenBy   string
	provenHeld bool
	provenAt   time.Time
	provedFor  uint64
	heldFor    uint64
	// ahead is the highest block a read waits for above the top sight
	// (ReadAhead); aheadFor the last target its shared early fetch went
	// for (aheadProbe): one per target; aheadAt when a read first waited
	// for target aheadOn; aheadNull that fetch while its null answer
	// leaves it one more, the target's next tail rung (addTail).
	ahead, aheadFor, aheadOn uint64
	aheadAt                  time.Time
	aheadNull                *clockFire
	// seq names the clock's generation: a reset moves it on, so an answer
	// from before the reset is dropped.
	seq uint64
}

type clockSight struct {
	number uint64
	// slot is the block time slot it came in: its number plus the slots
	// missed before it (saw), so a missed slot or a halt moves no phase.
	slot uint64
	// at is when it reached this instance; from when its evidence was
	// taken: a fetch's send time, a push's receipt.
	at, from time.Time
	// pushed: a push, not a fetch, brought it first; onTime: a push no
	// later than its predicted sight plus the push allowance (pushLate).
	pushed, onTime bool
}

// clockRung is one of the target's fires not sent yet: to voter id, ""
// for the first free voter in freshness-then-selection order at its send,
// at at, of kind (clockFire).
// turn: the voter's turn, which votes at the target's sight if not sent
// by then; again: a refire after a joined answer, once per rung.
type clockRung struct {
	id          string
	at          time.Time
	aim         time.Time     // forecast sight time S_k for probes; zero otherwise
	floor       time.Time     // pacing floor (pace > 0) preserved when rescheduling a probe replacement
	cadence     time.Duration // max(bt, pace) used consistently across plan, revalidation, and replacement
	kind        string
	turn, again bool
	meshHedged  bool // probe send time is hedged past aim (sk + meshProbeHedgeDelay) instead of aim - rtt
}

type clockFire struct {
	id    string
	sent  time.Time
	after time.Time
	// top is the clock's top sight when it was sent: an answer above it
	// is a new block.
	top uint64
	// hedged: its hedge time passed unanswered and the next fire went;
	// done: answered.
	hedged, done bool
	turn, again  bool
	// kind is why it was sent, the kind label of erpc_head_clock_total:
	// rung (a ladder rung before the last), probe (the ladder's last rung,
	// S_k, or the block's one fire), retry (a tail rung, or a fire whose
	// delay doubles), vote (a turn sent at the target's sight), catch_up,
	// guarantee, holder, edge (the idle edge's), cold (before any sight),
	// held (a by-hash proof's block fetched by number from the voter that
	// answered it, proveTarget), ahead (the shared early fetch of a block
	// reads wait for: the target by number, aheadProbe). Only a rung's,
	// probe's or retry's answer is the ladder's.
	kind string
}

// ladder reports whether f is one of the ladder's fires.
func (f *clockFire) ladder() bool {
	return f.kind == "rung" || f.kind == "probe" || f.kind == "retry"
}

// clockVoter is what the clock learned of one voter: its round trip's EMA
// and mean deviation. bounds are its last clockFit bounds on how long
// after a block's first sight it held the block (lacked: not yet at d;
// held: by d): routing counts it a holder once the longest has passed
// (HoldsLikely). A lower bound alone, or the latest bound, would count it
// a holder of a block it trails by more than a past one: a fetch samples
// the gap sparsely, and the gap moves with the first sight's timing each
// block (P20-flash: 7% of thin reads missed, each one refusal retry,
// latest p99 95 ms against 35 ms). A held block's attempts, held votes and
// rung scores read the bounds apart (heldWait). asked and askedAt are its
// last fetch's answer and send time, open until a first sight above it
// decides whether it lagged (answered). firedAt is the send of the
// clock's last fetch of it, out that fetch while unanswered.
type clockVoter struct {
	rtt, dev time.Duration
	bounds   []holdBound
	samples  int
	asked    uint64
	askedAt  time.Time
	open     bool
	firedAt  time.Time
	out      *clockFire
}

// holdBound is how long after a block's first sight a voter was seen with
// it (held, an upper bound on its lack) or without it (a lower bound).
type holdBound struct {
	d    time.Duration
	held bool
}

// current is v's hold bounds since its lag last fell by half or more:
// from its newest held bound above 0 and under half a lack before it,
// which ends that lack. A lack that spiked once (a node blocks behind for
// a while) else stood in every wait for the window's 8 bounds, 80 s for a
// voter fetched every 10 s: celo's held `eth_call`s waited W. A hold at 0
// is the voter's own first sight, which says nothing of its lag behind
// the others: as a reset it made vendors trailing by 200 ms look fastest
// (P20-flash: 59% of probes early, 1.70 head fetches per block). Held
// bounds just under an older lack are the lag's usual spread, which the
// window keeps.
func (v *clockVoter) current() []holdBound {
	start := 0
	var lack time.Duration
	for i, b := range v.bounds {
		switch {
		case !b.held:
			lack = max(lack, b.d)
		case b.d > 0 && 2*b.d < lack:
			start, lack = i, 0
		}
	}
	return v.bounds[start:]
}

// holdAfter is the longest of v's current hold bounds: false while none
// of them saw it hold a block, and the voter is no likely holder. Lower
// bounds alone say only that it lacked blocks µs after their sights: a
// node stuck at 90 counted a likely holder of the view's 99 on one 142 µs
// lack.
func (v *clockVoter) holdAfter() (time.Duration, bool) {
	var d time.Duration
	held := false
	for _, b := range v.current() {
		d = max(d, b.d)
		held = held || b.held
	}
	return d, held
}

// measured reports whether a current hold bound of v saw it hold a block:
// only then does its held wait rank it for a rung. A lack alone, which a
// held read's miss gives a voter the clock never fetched, gave it a low
// held wait ahead of a measured holder.
func (v *clockVoter) measured() bool {
	_, held := v.holdAfter()
	return held
}

// heldWait is how long after a block's first sight v most likely holds it,
// for a held block's attempts (spec §6.4 held): of its current bounds, the
// shortest held bound at or past its longest lack, else that lack, 0 with
// neither. The longest bound (holdAfter) waits on a held bound a fetch
// took a block later, the vote at the next block's sight; an attempt that
// waits so long serves a block's follow-up a block late.
func (v *clockVoter) heldWait() time.Duration {
	bounds := v.current()
	var lack time.Duration
	for _, b := range bounds {
		if !b.held {
			lack = max(lack, b.d)
		}
	}
	wait, found := lack, false
	for _, b := range bounds {
		if b.held && b.d >= lack && (!found || b.d < wait) {
			wait, found = b.d, true
		}
	}
	return wait
}

func (c *headClock) reset() {
	seq := c.seq + 1
	*c = headClock{seq: seq, ups: make(map[string]*clockVoter), taken: make(map[string]time.Time)}
}

// saw records the first local sight of number at at, its evidence taken
// at from and come via. The target's sight moves the offset once (spec
// §6.8): down a step when the ladder's last rung did not answer below it,
// up 32 when it did and the block's evidence was taken by the first tail
// rung's send (byFirstTail), and not at all when a later fetch, poll or
// push brought it: a late proposal, a missed slot or a halt says nothing
// of the arrival spread; nor when a proof's probe or held fetch took the
// ladder's place (proveTarget), which fired off its rungs. A time bound
// of half a block after the predicted sight left out most early last
// rungs on a 0.25 s chain, whose first tail answers a gap and a round
// trip after S_k:
// P20-flash, 8.5% of the blocks' probes early, 1.053 head fetches per
// block. A sight a block or more after its predicted sight comes that
// many slots later: the slots between were missed. bt is the sampled
// block time, 0 before the first sample: no slot is missed then, every
// sight is a phase point, and the fit keeps only the newest, as no block
// time spaces its points. Laid and spaced by the cold 1 s instead, a 12
// s chain's first sights came 11 slots late and a 0.25 s chain's plans
// went 2, 7, then 28 s out (#1426). Each open fetch answer below number
// is decided (answered).
func (c *headClock) saw(number uint64, at, from time.Time, via HeaderKind, bt time.Duration, ts uint64) {
	if n := len(c.sights); n > 0 && number <= c.sights[n-1].number {
		c.confirmed(number, at, from, via, bt)
		return
	}
	if n := len(c.sights); n > 0 && number == c.sights[n-1].number+1 && ts > c.tsTop && c.tsTop > 0 && bt >= 2*time.Second &&
		int64(ts-c.tsTop)%int64(bt.Round(time.Second)/time.Second) == 0 {
		c.grid++
	} else {
		c.grid = 0
	}
	c.tsTop = ts
	if number >= c.target {
		if c.scheduled {
			c.skips++
		}
		// A shared early fetch or a proof's held fetch sent before S_k
		// answered leaves S_k unrun; sent after S_k answered early, it took
		// the tail's place. A proof's probe takes the whole ladder's.
		// Likewise, a HeaderShared sight on a Head Mesh follower without a
		// real local ladder fetch (c.kEarly or c.ladderFetched) must not step
		// c.off/c.aim down, or consecutive shared blocks pin c.off at -0.5.
		if c.ladder && c.provedFor != c.target && (c.kEarly || (c.aheadFor != c.target && c.heldFor != c.target && (via != HeaderShared || c.ladderFetched))) {
			switch {
			case c.arrival && from.After(c.slotAt.Add(bt/4)):
			case c.arrival && c.kEarly:
				c.aim = min(c.aim+c.delta, bt/2)
			case c.arrival:
				c.aim = max(c.aim-c.delta/4, 0)
			case !c.kEarly:
				c.off = max(c.off-1.0/400, -0.5)
			case c.byFirstTail(from):
				c.off = min(c.off+32.0/400, 1)
			}
		}
		c.ladder = false
	}
	c.scheduled = false
	pushed := via.pushed()
	s := clockSight{number: number, slot: c.slotOf(number), at: at, from: from, pushed: pushed}
	if len(c.fit) > 0 && bt > 0 {
		if late := at.Sub(c.predictSlot(s.slot, bt)); late >= bt {
			s.slot += uint64(late / bt)
		}
	}
	s.onTime = pushed && (!c.pushLane || bt <= 0 || !at.After(c.predictSlot(s.slot, bt).Add(c.pushLate(bt))))
	if c.phasePoint(s, bt) {
		if bt <= 0 {
			c.fit = c.fit[:0]
		}
		c.fit = appendSight(c.fit, s)
	}
	c.pushLane = c.pushLane || pushed
	if pushed {
		c.pushCached = via == HeaderCached
	}
	if via == HeaderCached && !c.cacheFed {
		// The cache sights blocks before any vendor holds them: a bound
		// taken against a vendor's own first sight reads its lag as 0, and
		// a pod's first follow-ups went at once to a vendor that lacked
		// the block (P21-avax).
		c.cacheFed = true
		for _, v := range c.ups {
			v.bounds = nil
		}
	}
	if s.onTime {
		c.missed = 0
	} else {
		c.missed++
	}
	c.sights = appendSight(c.sights, s)
	for id, v := range c.ups {
		if v.open && v.asked < number {
			v.open = false
			if v.askedAt.After(from) {
				c.bound(id, v.askedAt.Sub(from), false)
			}
		}
	}
}

// confirmed takes the cache's poll bringing number, the top sight, which a
// fetch sighted first: a cache that holds each block within its push
// allowance (pushLate) still feeds the lane, so the fetch's first sight
// counts as no miss, and the poll's time is a phase point, as its own
// first sight would be. A cache trailing the vendors by 300 ms otherwise
// lost the lane to the ladder after 4 such blocks and won it back at its
// next first sight, so the lane flipped between both (P21-avax-late:
// 1.30-1.45 head fetches per block, 7-18% of clock fetches early).
func (c *headClock) confirmed(number uint64, at, from time.Time, via HeaderKind, bt time.Duration) {
	n := len(c.sights)
	top := &c.sights[n-1]
	if via != HeaderCached || number != top.number || top.pushed || top.onTime || c.missed == 0 || bt <= 0 || len(c.fit) == 0 ||
		at.After(c.predictSlot(top.slot, bt).Add(c.pushLate(bt))) {
		return
	}
	top.onTime = true
	c.missed--
	if f := len(c.fit); c.fit[f-1].number < number {
		c.fit = appendSight(c.fit, clockSight{number: number, slot: top.slot, at: at, from: from, pushed: true, onTime: true})
	}
}

// byFirstTail reports whether evidence taken at from came no later than
// the send of the target's first tail rung, or before any was sent: the
// block was out by then.
func (c *headClock) byFirstTail(from time.Time) bool {
	// The first tail's own answer counts: its fetch is sent a few µs after
	// the fire's time, so the bound is the next tail's send.
	return c.tailAt[1].IsZero() || from.Before(c.tailAt[1])
}

// hasUnhedgedFire reports whether an in-flight ladder fire has not yet
// passed its hedge deadline.
func (c *headClock) hasUnhedgedFire() bool {
	return slices.ContainsFunc(c.sent, func(f *clockFire) bool { return !f.hedged })
}

// answered takes voter id's fetch sent at sent that answered number: a
// fetch sent before it that brought a higher number shows the voter
// lagged by at least the gap, whichever answer reached this instance
// first. A first sight above number decides it now if there is one, else
// when it comes (saw); each answer is decided once, as the clock's answer
// and as its vote.
func (c *headClock) answered(id string, number uint64, sent time.Time) {
	v := c.voter(id)
	if v.asked == number && v.askedAt.Equal(sent) {
		return
	}
	v.asked, v.askedAt, v.open = number, sent, true
	for _, s := range c.sights {
		if s.number == number {
			c.bound(id, max(sent.Sub(s.from), 0), true)
		}
	}
	var from time.Time
	for _, s := range c.sights {
		if s.number > number && (from.IsZero() || s.from.Before(from)) {
			from = s.from
		}
	}
	if from.IsZero() {
		return
	}
	v.open = false
	if sent.After(from) {
		c.bound(id, sent.Sub(from), false)
	}
}

// bound keeps d, how long after a block's first sight voter id was seen
// with it (held, an upper bound) or without it (a lower bound), among its
// last clockFit hold bounds.
func (c *headClock) bound(id string, d time.Duration, held bool) {
	v := c.voter(id)
	if len(v.bounds) == clockFit {
		v.bounds = append(v.bounds[:0], v.bounds[1:]...)
	}
	v.bounds = append(v.bounds, holdBound{d, held})
}

// phasePoint reports whether sight s moves the phase. A fetch answer only
// bounds when the block became available from above: on a lane no push
// fed yet it does when it came before its predicted sight, or after a
// ladder answer below the target bounded it from below. A fire that found
// the block at once says only when the clock fired: as a phase point it
// moves the next fire a little later each block until one fetch brings
// two blocks, so a lane with one fetch a block skipped blocks. In a push
// lane, an on-time push does, and, while the lane is not push-fed, a
// fetch answer before its predicted sight: a late push says when that
// source sent it, not when the block was out. The off/early rule stays
// the only way an unbracketed fire moves later.
func (c *headClock) phasePoint(s clockSight, bt time.Duration) bool {
	switch {
	case len(c.fit) == 0 || bt <= 0:
		return true
	case s.pushed:
		return s.onTime
	case !c.pushLane:
		return c.early || s.at.Before(c.predictSlot(s.slot, bt))
	default:
		return !c.pushFed() && s.at.Before(c.predictSlot(s.slot, bt))
	}
}

// appendSight appends s to sights, keeping the newest clockFit.
func appendSight(sights []clockSight, s clockSight) []clockSight {
	sights = append(sights, s)
	if over := len(sights) - clockFit; over > 0 {
		sights = slices.Delete(sights, 0, over)
	}
	return sights
}

// top is the highest number sighted, 0 before any.
func (c *headClock) top() uint64 {
	if len(c.sights) == 0 {
		return 0
	}
	return c.sights[len(c.sights)-1].number
}

// sightOf is when number was first sighted; zero when it is not among the
// recent sights.
func (c *headClock) sightOf(number uint64) time.Time {
	i, ok := slices.BinarySearchFunc(c.sights, number, func(s clockSight, n uint64) int {
		switch {
		case s.number < n:
			return -1
		case s.number > n:
			return 1
		}
		return 0
	})
	if !ok {
		return time.Time{}
	}
	return c.sights[i].at
}

// slotOf is the slot number is due in: the top sight's slot plus the
// numbers above it.
func (c *headClock) slotOf(number uint64) uint64 {
	n := len(c.sights)
	if n == 0 {
		return number
	}
	return c.sights[n-1].slot + number - c.sights[n-1].number
}

// predict is when number's first sight is due: predictSlot of its slot.
func (c *headClock) predict(number uint64, bt time.Duration) time.Time {
	return c.predictSlot(c.slotOf(number), bt)
}

// predictSlot is when a block of slot is due: a robust fit of the phase
// points' phase, the median of each point's time less its slot's
// multiple of bt, plus slot's multiple of bt.
func (c *headClock) predictSlot(slot uint64, bt time.Duration) time.Time {
	top, phase := c.phase(bt)
	return top.at.Add(phase[len(phase)/2] + time.Duration(slot-top.slot)*bt)
}

// phase is the newest phase point and every point's offset from it, less
// the slots between at bt, ascending.
func (c *headClock) phase(bt time.Duration) (clockSight, []time.Duration) {
	top := c.fit[len(c.fit)-1]
	offsets := make([]time.Duration, len(c.fit))
	for i, s := range c.fit {
		offsets[i] = s.at.Sub(top.at) - time.Duration(s.slot-top.slot)*bt
	}
	slices.Sort(offsets)
	return top, offsets
}

// pushFed reports whether on-time pushes bring the lane's blocks: a fetch
// only hedges a late one (spec §6.8 skip) and is sent at pushLate after
// the predicted sight, not a round trip before it. After clockFit/2 first
// sights in a row that no on-time push brought (late pushes, fetches) the
// clock fetches every block, until an on-time push returns.
func (c *headClock) pushFed() bool {
	return c.pushLane && c.missed < clockFit/2
}

// pushLate is how long after its predicted sight a pushed block is late:
// the fit's largest residual over the phase points, about their 95th
// percentile, at least bt/10 and at most bt. On a lane the cache's poll
// feeds (pushCached) it is bt: that poll brings a block within an eighth
// of one of the cache holding it, before a fetch of any voter would, so
// only a missed slot or a stalled cache leaves a block a slot late, and a
// fetch sooner finds nothing the poll would not bring.
func (c *headClock) pushLate(bt time.Duration) time.Duration {
	if c.pushCached {
		return bt
	}
	_, offsets := c.phase(bt)
	return min(max(offsets[len(offsets)-1]-offsets[len(offsets)/2], bt/10), bt)
}

// due is when the tracker must look at the clock again: its next fire,
// its next held vote, the deadline that hedges the fetch in flight, or
// the end of an answered idle edge; zero while none is set.
func (c *headClock) due() time.Time {
	at := c.nextAt
	if len(c.held) > 0 && (at.IsZero() || c.held[0].at.Before(at)) {
		at = c.held[0].at
	}
	if !c.edgeBy.IsZero() && (at.IsZero() || c.edgeBy.Before(at)) {
		return c.edgeBy
	}
	return at
}

// voter is v's record, made on first use.
func (c *headClock) voter(id string) *clockVoter {
	v := c.ups[id]
	if v == nil {
		v = &clockVoter{}
		c.ups[id] = v
	}
	return v
}

// rttOf is id's round trip EMA, clockUnknownRTT before a sample.
func (c *headClock) rttOf(id string) time.Duration {
	if v := c.ups[id]; v != nil && v.samples > 0 {
		return v.rtt
	}
	return clockUnknownRTT
}

// sampleRTT folds one round trip of id into its EMAs.
func (c *headClock) sampleRTT(id string, rtt time.Duration) {
	v := c.voter(id)
	if v.samples == 0 {
		v.rtt, v.dev = rtt, rtt/4
	} else {
		d := rtt - v.rtt
		v.rtt += d / 8
		v.dev += (abs(d) - v.dev) / 4
	}
	v.samples++
}

func abs(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// hedgeAfter is how long a fetch to id may take before the clock hedges
// it: its round trip's 95th percentile plus the larger of its round trip
// and bt/10.
func (c *headClock) hedgeAfter(id string, bt time.Duration) time.Duration {
	rtt, dev := clockUnknownRTT, clockUnknownRTT/4
	if v := c.ups[id]; v != nil && v.samples > 0 {
		rtt, dev = v.rtt, v.dev
	}
	return rtt + 2*dev + max(rtt, bt/10)
}

// clockCandidate is one voter the clock may fetch: its poller and the
// cadences its config sets.
type clockCandidate struct {
	id       string
	poller   common.EvmStatePoller
	interval time.Duration // statePollerInterval, 0 none
	debounce time.Duration // an explicit statePollerDebounce, 0 none
	strict   bool          // strictStatePollerInterval: never borrow past interval
}

// candidates are the lane's voters the clock may fetch now, in selection
// order: each with a poller and not backing off. The voter set already
// leaves out an upstream cordoned for another chain's identity, whose
// heads never vote (spec §5): its fast answers would win every fire
// while the view waits.
func (t *ChainTracker) clockCandidates() []clockCandidate {
	n, ok := t.network.(interface {
		EvmAllUpstreams(context.Context) []common.Upstream
	})
	if !ok || len(t.voters.Voters) == 0 {
		return nil
	}
	var ups []common.Upstream
	t.callNetwork("clock-upstreams", func() { ups = n.EvmAllUpstreams(t.ctx) })
	out := make([]clockCandidate, 0, len(t.voters.Voters))
	for _, id := range t.voters.Voters {
		i := slices.IndexFunc(ups, func(u common.Upstream) bool { return u.Id() == id })
		if i < 0 {
			continue
		}
		eu, ok := ups[i].(common.EvmUpstream)
		if !ok {
			continue
		}
		p := eu.EvmStatePoller()
		if p == nil || p.IsObjectNull() || p.HeadBackingOff() {
			continue
		}
		cand := clockCandidate{id: id, poller: p}
		if cfg := ups[i].Config(); cfg != nil && cfg.Evm != nil {
			cand.interval = cfg.Evm.StatePollerInterval.Duration()
			cand.debounce = cfg.Evm.StatePollerDebounce.Duration()
			cand.strict = cfg.Evm.StatePollerIntervalStrict()
		}
		out = append(out, cand)
	}
	return out
}

// heldWaitOf returns id's measured held wait and whether it has hold
// bounds.
func (c *headClock) heldWaitOf(id string) (time.Duration, bool) {
	v := c.ups[id]
	if v == nil || len(v.bounds) == 0 {
		return 0, false
	}
	return v.heldWait(), true
}

// bestHeldWait is the lowest held wait among cands that held a block
// (measured), -1 with none.
func (c *headClock) bestHeldWait(cands []clockCandidate) time.Duration {
	best := time.Duration(-1)
	for _, cand := range cands {
		if v := c.ups[cand.id]; v != nil && v.measured() {
			if w := v.heldWait(); best < 0 || w < best {
				best = w
			}
		}
	}
	return best
}

// byFreshness returns subset (assumed in selection order) with
// non-trailing voters first in selection order, followed by trailing
// voters (measured held wait > best + bt/4) ordered by held wait
// ascending with ties in selection order.
func (c *headClock) byFreshness(subset []clockCandidate, best, bt time.Duration) []clockCandidate {
	out := slices.Clone(subset)
	if best < 0 || len(out) <= 1 {
		return out
	}
	cutoff := best + bt/4
	slices.SortStableFunc(out, func(a, b clockCandidate) int {
		wa, ma := c.heldWaitOf(a.id)
		wb, mb := c.heldWaitOf(b.id)
		ta := ma && wa > cutoff
		tb := mb && wb > cutoff
		switch {
		case ta != tb:
			if !ta {
				return -1
			}
			return 1
		case ta:
			return cmp.Compare(wa, wb)
		default:
			return 0
		}
	})
	return out
}

// pick returns the first free candidate in freshness-then-selection order:
// non-trailing voters preserve the configured selection policy order,
// while voters whose measured held wait trails bestHeldWait by more than
// bt/4 fall behind them (ordered by held wait ascending, ties in selection
// order). ok false with none.
func (c *headClock) pick(cands []clockCandidate, bt time.Duration) (clockCandidate, bool) {
	best := c.bestHeldWait(cands)
	cutoff := best + bt/4
	var fallback clockCandidate
	hasFallback := false
	var fallbackWait time.Duration
	for _, cand := range cands {
		if c.busy(cand.id) {
			continue
		}
		w, measured := c.heldWaitOf(cand.id)
		if best < 0 || !measured || w <= cutoff {
			return cand, true
		}
		if !hasFallback || w < fallbackWait {
			fallback, hasFallback, fallbackWait = cand, true, w
		}
	}
	return fallback, hasFallback
}

// busyForPlan reports whether voter id has a clock fetch in flight that is
// genuinely occupied at or above the current top block (for example a vote
// just launched at sight N). A fetch sent when top was N-1 that just delivered
// block N via observeSource before clockAnswered unwinds has out.top < c.top()
// and is not busy for planning target N+1.
func (c *headClock) busyForPlan(id string) bool {
	v := c.ups[id]
	return v != nil && v.out != nil && v.out.top >= c.top()
}

// pickForProbe picks the voter for a forecast probe aiming to sight a block at
// sk. Among eligible fresh voters (held wait within bt/4 of bestHeldWait), it
// preserves selection order among voters whose measured RTT can sustain the
// lane cadence (rtt < max(bt, pace)). Unmeasured voters stay eligible so they
// are probed and measured. If no fresh voter can sustain the cadence, it picks
// the lowest-RTT fresh voter (ties in selection order), and finally falls back
// to the least-trailing eligible voter.
func (c *headClock) pickForProbe(cands []clockCandidate, bt, pace time.Duration, busy func(string) bool) (clockCandidate, bool) {
	if bt <= 0 {
		return c.pick(cands, bt)
	}
	best := c.bestHeldWait(cands)
	cutoff := best + bt/4
	cadence := max(bt, pace)

	var (
		fastestFresh clockCandidate
		hasFastest   bool
		fastestRTT   time.Duration
		fallback     clockCandidate
		hasFallback  bool
		fallbackWait time.Duration
	)
	for _, cand := range cands {
		if busy(cand.id) {
			continue
		}
		w, measured := c.heldWaitOf(cand.id)
		if best >= 0 && measured && w > cutoff {
			if !hasFallback || w < fallbackWait {
				fallback, hasFallback, fallbackWait = cand, true, w
			}
			continue
		}
		v := c.ups[cand.id]
		rttMeasured := v != nil && v.samples > 0
		rtt := c.rttOf(cand.id)
		if !rttMeasured || rtt < cadence {
			return cand, true
		}
		if !hasFastest || rtt < fastestRTT {
			fastestFresh, hasFastest, fastestRTT = cand, true, rtt
		}
	}
	if hasFastest {
		return fastestFresh, true
	}
	return fallback, hasFallback
}

// overCadence reports whether voter id has a measured RTT at or above cadence.
func (c *headClock) overCadence(id string, cadence time.Duration) bool {
	if cadence <= 0 {
		return false
	}
	v := c.ups[id]
	return v != nil && v.samples > 0 && v.rtt >= cadence
}

// hasCadenceCapableFresh reports whether at least one fresh candidate in cands
// (held wait within bt/4 of best) is unmeasured or has measured RTT < cadence.
func (c *headClock) hasCadenceCapableFresh(cands []clockCandidate, best, bt, cadence time.Duration) bool {
	cutoff := best + bt/4
	for _, cand := range cands {
		if w, measured := c.heldWaitOf(cand.id); best >= 0 && measured && w > cutoff {
			continue
		}
		if !c.overCadence(cand.id, cadence) {
			return true
		}
	}
	return false
}

// probeVoterEligible reports whether a planned non-turn forecast probe voter
// still satisfies the freshness and cadence invariants at fire time.
func (c *headClock) probeVoterEligible(id string, cands []clockCandidate, bt, cadence time.Duration) bool {
	if id == "" || c.busy(id) || !slices.ContainsFunc(cands, func(cand clockCandidate) bool { return cand.id == id }) {
		return false
	}
	best := c.bestHeldWait(cands)
	if best >= 0 {
		if w, measured := c.heldWaitOf(id); measured && w > best+bt/4 {
			return false
		}
	}
	limit := max(bt, cadence)
	if c.overCadence(id, limit) {
		// Still eligible only if no free fresh voter can sustain limit.
		for _, cand := range cands {
			if cand.id == id || c.busy(cand.id) {
				continue
			}
			if w, measured := c.heldWaitOf(cand.id); best >= 0 && measured && w > best+bt/4 {
				continue
			}
			if !c.overCadence(cand.id, limit) {
				return false
			}
		}
	}
	return true
}

// planProbe selects the voter and send time for a forecast probe aiming to
// sight a block at sk, among the voters whose budget leaves a fetch at sk
// (budget). When a free voter is selected, its id is bound to the
// returned rung so fireRung keeps the send time tied to that voter (and
// recalculates the send time if it must replace the voter). When every voter is
// busy at planning time, id is left empty and the send time uses the best
// cadence-capable fresh voter's RTT so fireRung picks and reschedules cleanly.
func (c *headClock) planProbe(cands []clockCandidate, sk time.Time, bt, pace time.Duration) clockRung {
	var floor time.Time
	if pace > 0 && !c.lastFire.IsZero() {
		floor = c.lastFire.Add(pace)
	}
	cadence := max(bt, pace)
	clamp := func(at time.Time) time.Time {
		if !floor.IsZero() && at.Before(floor) {
			return floor
		}
		return at
	}
	targetAt := clamp(sk)
	pool, until, strictWait := c.budget(cands, targetAt, bt, c.busyForPlan)
	if strictWait {
		return clockRung{
			at:      clamp(until),
			floor:   floor,
			cadence: cadence,
			kind:    "probe",
		}
	}
	if cand, ok := c.pickForProbe(pool, bt, pace, c.busyForPlan); ok {
		if meshCovers(cand.poller, targetAt) {
			return clockRung{
				id:         cand.id,
				at:         clamp(sk.Add(meshProbeHedgeDelay(bt))),
				aim:        sk,
				floor:      floor,
				cadence:    cadence,
				kind:       "probe",
				meshHedged: true,
			}
		}
		return clockRung{
			id:      cand.id,
			at:      clamp(sk.Add(-c.rttOf(cand.id))),
			aim:     sk,
			floor:   floor,
			cadence: cadence,
			kind:    "probe",
		}
	}
	rttPool := pool
	if len(rttPool) == 0 {
		rttPool = cands
	}
	rtt := c.bestRTT(rttPool)
	var chosen *clockCandidate
	if order := c.byFreshness(rttPool, c.bestHeldWait(rttPool), bt); len(order) > 0 {
		chosen = &order[0]
		rtt = c.rttOf(order[0].id)
		for i := range order {
			if !c.overCadence(order[i].id, cadence) {
				chosen = &order[i]
				rtt = c.rttOf(order[i].id)
				break
			}
		}
	}
	if chosen != nil && meshCovers(chosen.poller, targetAt) {
		return clockRung{
			at:         clamp(sk.Add(meshProbeHedgeDelay(bt))),
			aim:        sk,
			floor:      floor,
			cadence:    cadence,
			kind:       "probe",
			meshHedged: true,
		}
	}
	return clockRung{
		at:      clamp(sk.Add(-rtt)),
		aim:     sk,
		floor:   floor,
		cadence: cadence,
		kind:    "probe",
	}
}

// inSelectionOrder returns subset ordered as its members appear in cands.
func inSelectionOrder(cands, subset []clockCandidate) []clockCandidate {
	if len(subset) <= 1 {
		return subset
	}
	out := make([]clockCandidate, 0, len(subset))
	for _, cand := range cands {
		if slices.ContainsFunc(subset, func(s clockCandidate) bool { return s.id == cand.id }) {
			out = append(out, cand)
		}
	}
	return out
}

// busy reports whether a clock fetch of id is in flight: another Ask of
// it would only join that fetch.
func (c *headClock) busy(id string) bool {
	v := c.ups[id]
	return v != nil && v.out != nil
}

// dueTurns are the candidates whose turn is due by at (spec §6.8): each
// is polled, its last local fetch, the clock's included, was sent its
// interval or more before at, and no regional Head Mesh leader takes the
// turn for this instance (meshCovers). At most ceil(Σ min(1, bt/I)) of them
// a block, the lane's turns per block, the longest waiting first; wait
// are the due voters past them, which wait a block, as their polls'
// extra block allows: a block where two turns of a 0.28-a-block lane
// fall costs one fetch, not two. A voter polled every 0 s pays for no
// turn.
func (c *headClock) dueTurns(cands []clockCandidate, at time.Time, bt time.Duration) (turns, wait []clockCandidate) {
	type due struct {
		cand clockCandidate
		last time.Time
	}
	var dues []due
	for _, cand := range cands {
		if last := c.lastFetch(cand); cand.interval > 0 && !last.Add(cand.interval).After(at) && !meshSkipsTurn(cand.poller, at) {
			dues = append(dues, due{cand, last})
		}
	}
	slices.SortStableFunc(dues, func(a, b due) int { return a.last.Compare(b.last) })
	n := min(len(dues), max(1, int(math.Ceil(turnsPerBlock(cands, bt)-1e-9))))
	for i, d := range dues {
		if i < n {
			turns = append(turns, d.cand)
		} else {
			wait = append(wait, d.cand)
		}
	}
	return turns, wait
}

// meshCovers reports whether a regional Head Mesh leader covers poller at at
// without emitting telemetry side effects (used for probe hedge scheduling).
func meshCovers(poller common.EvmStatePoller, at time.Time) bool {
	m, ok := poller.(interface{ HeadMeshCovers(time.Time) bool })
	return ok && m.HeadMeshCovers(at)
}

// meshSkipsTurn reports whether a regional Head Mesh leader takes poller's
// block clock turn at at (dueTurns), recording shadow_clock_skip telemetry on
// observe-only or side-by-side shadow pollers.
func meshSkipsTurn(poller common.EvmStatePoller, at time.Time) bool {
	if m, ok := poller.(interface{ HeadMeshSkipClockTurn(time.Time) bool }); ok {
		return m.HeadMeshSkipClockTurn(at)
	}
	return meshCovers(poller, at)
}

// meshLastFetch reports the trusted regional Head Mesh leader's newest head
// send time for poller (EvmStatePoller.HeadMeshLeaderAt), zero when none.
func meshLastFetch(poller common.EvmStatePoller) time.Time {
	m, ok := poller.(interface{ HeadMeshLeaderAt() time.Time })
	if !ok {
		return time.Time{}
	}
	return m.HeadMeshLeaderAt()
}

// meshProbeHedgeDelay is how long past sk a follower hedges a mesh-covered
// forecast probe: long enough for the leader's HeaderShared broadcast to land
// and cancel the probe (skipped_push), short enough to preserve fast-chain
// freshness if the leader's clock is idle or stalled.
func meshProbeHedgeDelay(bt time.Duration) time.Duration {
	return min(max(bt/4, 25*time.Millisecond), 150*time.Millisecond)
}

// turnsPerBlock is Σ min(1, bt/I) over cands: how many of their turns
// their statePollerIntervals pay for a block.
func turnsPerBlock(cands []clockCandidate, bt time.Duration) float64 {
	var turns float64
	for _, cand := range cands {
		if cand.interval > 0 {
			turns += min(1, float64(bt)/float64(cand.interval))
		}
	}
	return turns
}

// lastFetch is when cand's last local fetch was sent, the clock's
// included.
func (c *headClock) lastFetch(cand clockCandidate) time.Time {
	last := cand.poller.LatestAskAt()
	if v := c.ups[cand.id]; v != nil && v.firedAt.After(last) {
		last = v.firedAt
	}
	return last
}

// effectiveLastFetch is the newest head fetch send time covering cand:
// either cand's last local fetch or a trusted regional Head Mesh leader's
// last head send time.
func (c *headClock) effectiveLastFetch(cand clockCandidate) time.Time {
	last := c.lastFetch(cand)
	if ml := meshLastFetch(cand.poller); ml.After(last) {
		last = ml
	}
	return last
}

// strictBlocked reports whether cand's strictStatePollerInterval still
// withholds a head fetch at at (exact interval, zero bt slack).
func (c *headClock) strictBlocked(cand clockCandidate, at time.Time) bool {
	return cand.strict && cand.interval > 0 && c.effectiveLastFetch(cand).Add(cand.interval).After(at)
}

// budget narrows cands to the voters whose statePollerInterval leaves
// them a fetch at at: their last local fetch, the clock's included, went
// that interval less a block or more before at (as a turn lands up to a
// block after it is due), or they set none, and whose measured held wait,
// if any, is within a block of the lowest. A voter polled once a block or
// more often always has budget. A fetch the clock may send to any voter
// (a probe, a tail rung, the shared early fetch) goes to one of them
// while one is free and one keeps the lane's cadence (its round trip is
// under a block, overCadence). Else it waits until a clock fetch out to
// such a voter that keeps the cadence should have answered, or at the
// latest until that fetch's hedge (until): that answer is the block's
// sight, at no new fetch. Else it goes to any of cands as before. A held
// wait at most a block over the lowest and a round trip under a block
// keep the view within about 2 blocks of the first sight. With 2 blocks
// of held wait allowed, a free Arbitrum node 2.1 blocks behind took
// fetches and 11% of reads trailed main by 3 blocks or more; a 160 ms
// voter alone on a 100 ms lane, one fetch a round trip, trailed by up to
// 3.2 blocks. The interval is what the operator pays for a voter's head:
// with a fresh cutoff of bt/4 and no budget, an Arbitrum vendor polled
// every 10 s took 0.22 probes and retries a second while a free node
// polled every 100 ms trailed it by 0.3 blocks.
func (c *headClock) budget(cands []clockCandidate, at time.Time, bt time.Duration, busy func(string) bool) (pool []clockCandidate, until time.Time, strictWait bool) {
	best := c.bestHeldWait(cands)
	near := func(id string) bool {
		w, measured := c.heldWaitOf(id)
		return best < 0 || !measured || w <= best+bt
	}
	usable, keeps := false, false
	for _, cand := range cands {
		slack := bt
		if cand.strict {
			slack = 0
		}
		if cand.interval > 0 && c.effectiveLastFetch(cand).Add(cand.interval).After(at.Add(slack)) || !near(cand.id) {
			continue
		}
		pool = append(pool, cand)
		usable = usable || !busy(cand.id)
		keeps = keeps || !c.overCadence(cand.id, bt)
	}
	if usable && keeps {
		return pool, time.Time{}, false
	}
	for _, cand := range cands {
		v := c.ups[cand.id]
		if v == nil || v.out == nil || !busy(cand.id) || !near(cand.id) || c.overCadence(cand.id, bt) {
			continue
		}
		hedge := v.out.sent.Add(c.hedgeAfter(cand.id, bt))
		if !at.Before(hedge) {
			continue
		}
		due := v.out.sent.Add(c.rttOf(cand.id))
		if !due.After(at) {
			due = hedge
		}
		if until.IsZero() || due.Before(until) {
			until = due
		}
	}
	if !until.IsZero() {
		return nil, until, false
	}
	if len(cands) == 0 {
		return nil, time.Time{}, false
	}
	var nonStrict []clockCandidate
	nonStrictFree := false
	for _, cand := range cands {
		if !cand.strict {
			nonStrict = append(nonStrict, cand)
			nonStrictFree = nonStrictFree || !busy(cand.id)
		}
	}
	if nonStrictFree {
		return nonStrict, time.Time{}, false
	}
	if usable {
		return pool, time.Time{}, false
	}
	if len(nonStrict) > 0 {
		return nonStrict, time.Time{}, false
	}
	var soonest time.Time
	for _, cand := range cands {
		if !near(cand.id) || cand.interval <= 0 {
			continue
		}
		ready := c.effectiveLastFetch(cand).Add(cand.interval)
		if soonest.IsZero() || ready.Before(soonest) {
			soonest = ready
		}
	}
	if soonest.IsZero() || !soonest.After(at) {
		soonest = at.Add(max(bt, time.Millisecond))
	}
	return nil, soonest, true
}

// headClockMinInterval returns the network's configured floor on block clock
// head fetch cadence, or 0 when unset.
func (t *ChainTracker) headClockMinInterval() time.Duration {
	if t.network == nil {
		return 0
	}
	if cfg := t.network.Config(); cfg != nil && cfg.Evm != nil && cfg.Evm.HeadClockMinInterval > 0 {
		return cfg.Evm.HeadClockMinInterval.Duration()
	}
	return 0
}

// clockDemand reports whether the clock runs, and the fastest pace its
// demand needs heads at (0 every block): a read of latest within
// readDemand, or a tap that needs newHeads (demand), floored at the
// network's headClockMinInterval when set.
func (t *ChainTracker) clockDemand(now time.Time) (pace time.Duration, ok bool) {
	if at := t.latestReadAt.Load(); at > 0 && now.Sub(time.Unix(0, at)) < t.readDemand() {
		pace, ok = 0, true
	} else {
		pace, ok = t.demand()
	}
	if ok {
		if minInt := t.headClockMinInterval(); minInt > pace {
			pace = minInt
		}
	}
	return pace, ok
}

// ClockRuns reports whether the lane has demand now, so its block clock
// runs (clockDemand).
func (t *ChainTracker) ClockRuns() bool {
	_, ok := t.clockDemand(time.Now())
	return ok
}

// readDemand is how long a read of latest keeps the clock running: 2 W, or
// headClockMinInterval when larger. Reads W to 2 W apart then meet a running
// clock, not an idle edge: an edge then costs q fetches, and a view up to W
// old serves no wait; reads further apart still stop the clock on a network
// nobody reads.
func (t *ChainTracker) readDemand() time.Duration {
	return max(2*t.W(), t.headClockMinInterval())
}

// runClock runs after every batch: it counts the fires a sight made
// needless, ends a served idle edge, votes the turns a sight left unsent,
// and fires or schedules the next fetches while the lane has demand
// (spec §6.8). A fetch off the ladder (catch-up, guarantee, holder, idle
// edge, cold) holds the ladder until it answers or its hedge time passes:
// then the next fire is its hedge. An idle edge whose fetch is out or due
// fires at once and not as a rung; once answered, the clock runs as usual
// while the edge waits for the view. A target a by-hash answer proved
// takes its probe at once (proveTarget). With demand, a run that set no
// next fire looks again a block later, at most W: with every voter
// backing off it lays none, and nothing else woke the tracker until the
// next poll's vote, 30 s by default.
func (t *ChainTracker) runClock() {
	c := &t.clock
	defer t.publishCredit()
	if c.skips > 0 {
		telemetry.CounterHandle(telemetry.MetricHeadClockTotal, t.projectId(), t.networkLabel(), t.laneLabel(), "", "probe", "skipped_push").Add(float64(c.skips))
		c.skips = 0
	}
	now, bt := time.Now(), t.BlockTime()
	edge := t.edge.Load()
	if edge != nil && c.edgeTo > 0 {
		if h := t.state.Load().viewHead(); h != nil && h.number >= c.edgeTo || !now.Before(c.edgeBy) {
			c.edgeDone = true
		}
	}
	if t.headVoted {
		t.headVoted = false
		if edge == nil {
			t.headReportedAt.Store(now.UnixNano())
		}
	}
	if edge != nil && c.edgeDone {
		t.headReportedAt.Store(now.UnixNano())
		close(*edge)
		t.edge.Store(nil)
		edge, c.edge, c.edgeDone, c.edgeTo, c.edgeBy = nil, nil, false, 0, time.Time{}
	}
	waiting := edge != nil && c.edgeTo == 0
	c.nextAt = time.Time{}
	pace, demanded := t.clockDemand(now)
	if !demanded && edge == nil {
		c.scheduled, c.planned, c.ladder, c.rungs, c.votes, c.held = false, false, false, nil, nil, nil
		c.pace = 0
		return
	}
	if !demanded {
		pace = t.headClockMinInterval()
	}
	c.pace = pace
	defer func() {
		if !demanded && edge == nil {
			return
		}
		if c.out != nil && !c.out.hedged {
			if at := c.out.sent.Add(c.hedgeAfter(c.out.id, bt)); c.nextAt.IsZero() || at.Before(c.nextAt) {
				c.nextAt = at
			}
		}
		if c.nextAt.IsZero() {
			c.nextAt = now.Add(min(bt, t.W()))
		}
	}()
	var cands []clockCandidate
	if target := c.top() + 1; target != c.target {
		cands = t.clockCandidates()
		t.vote(cands, now, bt, pace)
		c.target, c.planned = target, false
	}
	cands = t.sendHeld(cands, now)
	if c.out != nil && !c.out.hedged {
		if waiting && c.edge == nil {
			c.edge = c.out
		}
		if at := c.out.sent.Add(c.hedgeAfter(c.out.id, bt)); now.Before(at) {
			c.nextAt = at
			return
		}
		c.out.hedged = true
	}
	if cands == nil {
		cands = t.clockCandidates()
	}
	free := slices.DeleteFunc(slices.Clone(cands), func(cand clockCandidate) bool { return c.busy(cand.id) })
	if stale := t.staleVoters(free, cands, bt); len(stale) > 0 {
		// All at once: each answer moves one vote, and the jumped tree takes
		// the pins only with more votes than the older one (rule 4), so one
		// after another costs a round trip each.
		if c.out = t.fire(stale[0].id, now, "catch_up"); c.out != nil {
			for _, cand := range stale[1:] {
				t.fire(cand.id, now, "catch_up")
			}
			if waiting {
				c.edge = c.out
			}
			return
		}
	}
	if cand, ok := t.cappingVoter(free); ok {
		if c.out = t.fire(cand.id, now, "guarantee"); c.out != nil {
			if waiting {
				c.edge = c.out
			}
			return
		}
	}
	holders, holderHedgeAt := t.holderVoters(free, cands, now, bt)
	if !holderHedgeAt.IsZero() {
		defer func() {
			if c.nextAt.IsZero() || holderHedgeAt.Before(c.nextAt) {
				c.nextAt = holderHedgeAt
			}
		}()
	}
	if len(holders) > 0 {
		// All at once: the pin serves once q counted votes back it.
		if c.out = t.fire(holders[0].id, now, "holder"); c.out != nil {
			for _, cand := range holders[1:] {
				t.fire(cand.id, now, "holder")
			}
			if waiting {
				c.edge = c.out
			}
			return
		}
	}
	if waiting || len(c.sights) == 0 {
		if !waiting && now.Before(c.coldRetryAt) {
			c.nextAt = c.coldRetryAt
			return
		}
		edgePool := cands
		if waiting && len(c.sights) > 0 && t.state.Load().viewHead() != nil {
			hasStrict := slices.ContainsFunc(cands, func(cand clockCandidate) bool { return cand.strict })
			if hasStrict {
				unblocked := make([]clockCandidate, 0, len(cands))
				for _, cand := range cands {
					if !c.strictBlocked(cand, now) {
						unblocked = append(unblocked, cand)
					}
				}
				if len(unblocked) > 0 {
					edgePool = unblocked
				} else if len(cands) > 0 && !t.AwaitingWakeHead() {
					// Every voter is strict and within its statePollerInterval:
					// unblock the waiting read to serve the existing view head
					// immediately and let the planned rung sleep until budget
					// refreshes.
					close(*edge)
					t.edge.Store(nil)
					edge, c.edge, c.edgeDone, c.edgeTo, c.edgeBy = nil, nil, false, 0, time.Time{}
					waiting = false
					if !demanded {
						c.scheduled, c.planned, c.ladder, c.rungs, c.votes, c.held = false, false, false, nil, nil, nil
						c.pace = 0
						return
					}
				}
			}
		}
		if waiting || len(c.sights) == 0 {
			cand, ok := c.pick(edgePool, bt)
			if !ok {
				// A hedged edge fetch is still the edge's answer: on a lane
				// whose every voter it holds busy, ending the edge here served
				// the read the view from before the idle W, a moment before the
				// fetch brought the head.
				if edge != nil && (c.edge == nil || c.edge.done) {
					c.edgeDone = true
					c.nextAt = now
				}
				return
			}
			kind := "cold"
			if waiting {
				kind = "edge"
			}
			c.out = t.fire(cand.id, now, kind)
			if waiting {
				c.edge = c.out
				for _, id := range t.edgeVoters(edgePool, cand.id, now, bt) {
					t.fire(id, now, "edge")
				}
			}
			return
		}
	}
	if !c.planned {
		t.plan(cands, now, bt, pace)
	}
	t.proveTarget(cands, now, bt)
	wake := t.aheadProbe(cands, now, bt)
	t.climb(cands, now, bt)
	if !wake.IsZero() && (c.nextAt.IsZero() || wake.Before(c.nextAt)) {
		c.nextAt = wake
	}
}

// plan lays the target's fires (spec §6.8) and tells each voter's full
// poll of the turn it planned for it (ClockTurn), so the poll leaves it
// to the clock. A push-fed lane fires once, at the push allowance after
// the predicted sight P, a cache-fed one as cachedProbe says; a lane whose
// demand sets a pace fires once, no sooner than the pace after the last
// fire, and takes no turns.
// Else the ladder: each voter whose turn is due by the last rung's sight
// S_k = P + off·bt takes one turn, a rung when it has hold bounds and its
// held wait is within bt/4 of the lowest measured held wait, else a vote
// at the target's sight, which measures it: a voter with no measured hold
// gets no credit (P20-pair: 5 of 146 trailing turns took rungs unmeasured).
// The k rungs, in selection order, sight at S_k − (k−j)·Δ, Δ the span from
// the fit's earliest residual to S_k over k, each sent its voter's round
// trip before. With no rung due, the first fresh voter in selection order
// fetches at S_k (sent its own round trip before): the block's one fetch.
func (t *ChainTracker) plan(cands []clockCandidate, now time.Time, bt, pace time.Duration) {
	c := &t.clock
	c.pace = pace
	if !c.offSet {
		c.off, c.offSet = 0.1, true
	}
	c.planned, c.ladder, c.kEarly, c.early, c.ladderFetched, c.scheduled, c.arrival = true, false, false, false, false, true, false
	c.sharedRetryAfter = time.Time{}
	c.rungs, c.sent, c.votes, c.aheadNull = nil, nil, nil, nil
	c.k, c.tails, c.tailsSent, c.tailAt, c.misses, c.lastDone = 1, 0, 0, [2]time.Time{}, 0, time.Time{}
	if slot, ok := c.arrivalSlot(bt); ok && pace == 0 && !c.pushFed() {
		// A header's timestamp sets this plan: one more than a slot off this
		// instance's clock (a skewed node, a slot long past) plans by the fit.
		if !c.aimSet {
			c.aim, c.aimSet = bt/10, true
		}
		if sk := time.Unix(int64(c.tsTop), 0).Add(slot + c.aim); abs(time.Until(sk)) <= slot {
			t.planArrival(cands, now, bt, sk)
			return
		}
	}
	p := c.predict(c.target, bt)
	sk := p.Add(time.Duration(c.off * float64(bt)))
	c.sk = sk
	_, phase := c.phase(bt)
	c.delta = max(sk.Sub(p.Add(phase[0]-phase[len(phase)/2])), 0)
	cached := c.pushFed() && c.pushCached
	if pace > 0 {
		if c.pushFed() && !cached {
			at := p.Add(c.pushLate(bt))
			var floor time.Time
			if !c.lastFire.IsZero() {
				floor = c.lastFire.Add(pace)
				if at.Before(floor) {
					at = floor
				}
			}
			c.rungs = []clockRung{{at: at, floor: floor, cadence: max(bt, pace), kind: "probe"}}
			return
		}
		c.rungs = []clockRung{c.planProbe(cands, sk, bt, pace)}
		return
	}
	if cached {
		t.cachedProbe(cands, p, sk, bt)
		return
	}
	if c.pushFed() {
		c.predicted = p
		c.rungs = []clockRung{{at: p.Add(c.pushLate(bt)), kind: "probe"}}
		return
	}
	best := c.bestHeldWait(cands)
	due, wait := c.dueTurns(cands, sk, bt)
	for _, cand := range wait {
		cand.poller.ClockTurn(sk.Add(bt))
	}
	hasCadencePeer := c.hasCadenceCapableFresh(cands, best, bt, bt)
	var turns []clockCandidate
	for _, cand := range inSelectionOrder(cands, due) {
		if v := c.ups[cand.id]; v != nil && v.measured() && v.heldWait() <= best+bt/4 && (!hasCadencePeer || !c.overCadence(cand.id, bt)) {
			turns = append(turns, cand)
		} else {
			c.votes = append(c.votes, cand.id)
			cand.poller.ClockTurn(sk)
		}
	}
	c.ladder, c.predicted = true, p
	if len(turns) == 0 {
		c.rungs = []clockRung{c.planProbe(cands, sk, bt, 0)}
		return
	}
	c.delta /= time.Duration(len(turns))
	c.layRungs(turns, sk)
}

// layRungs lays one rung per due turn aiming to sight the block at sk and
// preceding delta steps, sorted by send time so climb fires each on time.
func (c *headClock) layRungs(turns []clockCandidate, sk time.Time) {
	c.k = len(turns)
	for j, cand := range turns {
		r := clockRung{id: cand.id, at: sk.Add(-time.Duration(c.k-1-j)*c.delta - c.rttOf(cand.id)), kind: "rung", turn: true}
		if j == c.k-1 {
			r.kind = "probe"
		}
		c.rungs = append(c.rungs, r)
		cand.poller.ClockTurn(r.at)
	}
	slices.SortStableFunc(c.rungs, func(a, b clockRung) int { return a.at.Compare(b.at) })
}

// arrivalSlot is the lane's slot when its blocks come on a fixed grid
// whose timestamps say when each slot began: a block time of 2 s or more
// within 1% of whole seconds, and the last clockFit first sights each
// timestamped a whole number of slots after the one before (grid). On such a
// chain the slot's timestamp, not this instance's past sights, says when
// the next block may arrive; on a faster or irregular chain whole-second
// timestamps cannot.
func (c *headClock) arrivalSlot(bt time.Duration) (time.Duration, bool) {
	slot := bt.Round(time.Second)
	return slot, c.grid >= clockFit && slot >= 2*time.Second && abs(bt-slot) <= slot/100
}

// planArrival lays the target's fires on a slot chain (arrivalSlot), to
// sight it at sk, aim after the target's slot timestamp: the due turns as
// rungs a step (delta, max(2 RTT, bt/40)) apart, the first fresh voter in
// selection order (byFreshness) last, as the probe; with no turn due, that
// voter's one probe. The rungs go by send time: each is sent its voter's
// round trip before its sight, so a later rung to a voter further away
// may go before an earlier one, and climb, which fires from the first,
// held it until the earlier one's time.
// When every fire answers below the target, retries follow a step apart,
// at most a block's worth of turns of them, within a quarter block after
// sk (addTail), then at the lane's turn rate.
func (t *ChainTracker) planArrival(cands []clockCandidate, now time.Time, bt time.Duration, sk time.Time) {
	c := &t.clock
	c.arrival, c.ladder, c.sk, c.slotAt, c.predicted = true, true, sk, sk, sk
	c.delta = max(2*c.bestRTT(cands), bt/40)
	due, wait := c.dueTurns(cands, sk, bt)
	for _, cand := range wait {
		cand.poller.ClockTurn(sk.Add(bt))
	}
	best := c.bestHeldWait(cands)
	hasCadencePeer := c.hasCadenceCapableFresh(cands, best, bt, bt)
	var turns []clockCandidate
	for _, cand := range c.byFreshness(inSelectionOrder(cands, due), best, bt) {
		if hasCadencePeer && c.overCadence(cand.id, bt) {
			c.votes = append(c.votes, cand.id)
			cand.poller.ClockTurn(sk)
			continue
		}
		turns = append(turns, cand)
	}
	if len(turns) == 0 {
		if len(cands) > 0 {
			c.rungs = []clockRung{c.planProbe(cands, sk, bt, 0)}
		}
		return
	}
	slices.Reverse(turns)
	c.layRungs(turns, sk)
}

// cachedProbe lays a cache-fed lane's fire for the target, predicted at
// p: the cache's poll brings each block free, so the clock spends only a
// turn its voters' intervals pay for. A due turn whose held wait is within
// bt/4 of the lowest measured held wait (in selection order) is the block's
// probe, sent to sight it at S_k, sk, as a ladder's last rung; it moves the
// offset, so it walks to where 3% of probes answer early, and the vendors'
// copy comes first where the cache
// trails them (optimism: 76% of first-quarter reads got the block before,
// main 48%, while the probe waited a block past the cache's predicted
// sight). With no such turn, one fire a push allowance after p, which the
// cache's poll makes needless unless it stalls: a probe to the fastest
// voter beside the due turns' votes cost 1.30-1.45 head fetches per block
// where Prism trailed the vendors by 300 ms (§19 P21-avax-late). The due
// turns vote at the sight (vote).
func (t *ChainTracker) cachedProbe(cands []clockCandidate, p, sk time.Time, bt time.Duration) {
	c := &t.clock
	c.predicted = p
	best := c.bestHeldWait(cands)
	hasCadencePeer := c.hasCadenceCapableFresh(cands, best, bt, bt)
	due, _ := c.dueTurns(cands, sk, bt)
	for _, cand := range inSelectionOrder(cands, due) {
		if v := c.ups[cand.id]; v != nil && v.measured() && v.heldWait() <= best+bt/4 && (!hasCadencePeer || !c.overCadence(cand.id, bt)) {
			r := clockRung{id: cand.id, at: sk.Add(-c.rttOf(cand.id)), kind: "probe", turn: true}
			c.ladder, c.rungs = true, []clockRung{r}
			cand.poller.ClockTurn(r.at)
			return
		}
	}
	c.rungs = []clockRung{{at: p.Add(c.pushLate(bt)), kind: "probe"}}
}

// vote sends, at the target's first sight, the turns its ladder left
// unsent and its laggards' (spec §6.8 stop at sight): q hash votes on the
// sighted block within a round trip, each a voter's turn, which its poll
// would else fetch. Each also moves its voter's counter to the block,
// which routes reads of it to the nearest holder: with q−1 votes, P22's
// latest reads went 10 ms further. On a push-fed lane each voter whose
// turn is due votes at each first sight; on a cache-fed lane (pushCached)
// it is held until that voter likely holds the block (held vote): the
// cache's poll sights a block before the vendors hold it, and a vote
// then answers the block before, so the quorum's head trails the view by
// a block (P21-avax: eth_call(latest) 2.46 s old against 1.34 s). A held
// vote the next sight came before votes at that sight, as before.
func (t *ChainTracker) vote(cands []clockCandidate, now time.Time, bt, pace time.Duration) {
	c := &t.clock
	ids := c.votes
	for _, r := range c.rungs {
		if r.turn {
			ids = append(ids, r.id)
		}
	}
	for _, r := range c.held {
		ids = append(ids, r.id)
	}
	var due []clockCandidate
	if pace == 0 && c.pushFed() {
		due, _ = c.dueTurns(cands, now, bt)
	}
	c.rungs, c.votes, c.held = nil, nil, nil
	for _, cand := range cands {
		if slices.Contains(ids, cand.id) && !c.busy(cand.id) {
			t.fire(cand.id, now, "vote")
		}
	}
	for _, cand := range due {
		if slices.Contains(ids, cand.id) || c.busy(cand.id) {
			continue
		}
		if at, ok := c.heldVote(cand.id, now, bt); ok {
			c.held = append(c.held, clockRung{id: cand.id, at: at, kind: "vote", turn: true})
			cand.poller.ClockTurn(at)
			continue
		}
		t.fire(cand.id, now, "vote")
	}
	slices.SortStableFunc(c.held, func(a, b clockRung) int { return a.at.Compare(b.at) })
}

// heldVote is when a cache-fed lane's vote of voter id on the top sight
// goes: that sight's evidence plus id's held wait (clockVoter.heldWait),
// at most a block; ok false when that is not after now: it goes now.
func (c *headClock) heldVote(id string, now time.Time, bt time.Duration) (time.Time, bool) {
	v, n := c.ups[id], len(c.sights)
	if !c.pushCached || v == nil || n == 0 {
		return time.Time{}, false
	}
	at := c.sights[n-1].from.Add(min(v.heldWait(), bt))
	return at, at.After(now)
}

// sendHeld sends the held votes whose time came (vote), each to a voter
// still a candidate with no clock fetch in flight: that fetch is its
// turn. It returns cands, read when a vote went and cands was nil.
func (t *ChainTracker) sendHeld(cands []clockCandidate, now time.Time) []clockCandidate {
	c := &t.clock
	if len(c.held) == 0 || c.held[0].at.After(now) {
		return cands
	}
	if cands == nil {
		cands = t.clockCandidates()
	}
	for len(c.held) > 0 && !c.held[0].at.After(now) {
		id := c.held[0].id
		c.held = c.held[1:]
		if !c.busy(id) && slices.ContainsFunc(cands, func(cand clockCandidate) bool { return cand.id == id }) {
			t.fire(id, now, "vote")
		}
	}
	return cands
}

// climb sends the target's fires whose time came and hedges the late
// ones (spec §6.8): a fire unanswered after hedgeAfter sends the next one
// now, a tail rung when none is left. Once every fire answered below the
// target, tail rungs follow (addTail).
func (t *ChainTracker) climb(cands []clockCandidate, now time.Time, bt time.Duration) {
	c := &t.clock
	for _, f := range c.sent {
		if !f.hedged && !now.Before(f.sent.Add(c.hedgeAfter(f.id, bt))) {
			f.hedged, c.lastDone = true, now
			if len(c.rungs) > 0 {
				c.rungs[0].at = now
				c.rungs[0].aim = time.Time{}
				c.rungs[0].meshHedged = false
			} else {
				t.addTail(cands, now, bt, true)
			}
		}
	}
	idle := func() bool {
		return len(c.rungs) == 0 && !c.hasUnhedgedFire()
	}
	// Twice: a fire skipped now (a turn whose voter left) leaves the
	// ladder idle, and only a tail rung wakes the clock again.
	for range 2 {
		if idle() {
			t.addTail(cands, now, bt, false)
		}
		for len(c.rungs) > 0 && !c.rungs[0].at.After(now) {
			r := c.rungs[0]
			c.rungs = c.rungs[1:]
			t.fireRung(cands, r, now, bt)
		}
	}
	if len(c.rungs) > 0 {
		c.nextAt = c.rungs[0].at
	}
	for _, f := range c.sent {
		if at := f.sent.Add(c.hedgeAfter(f.id, bt)); !f.hedged && (c.nextAt.IsZero() || at.Before(c.nextAt)) {
			c.nextAt = at
		}
	}
}

// addTail adds the target's next fire after the ladder brought no block:
// a tail rung (retry) to the next voter with budget (budget) in
// freshness-then-selection order,
// at the last answer plus its explicit statePollerDebounce (#790), else plus
// max(2 RTT, min(Δ, bt/10)). While the ladder runs, tail rungs follow
// until the block comes, from the second on at the lane's turn rate from
// S_k, one every bt / max(1, Σ min(1, bt/I)): the turns its intervals pay
// for, never a back-off, so a late proposal or a missed slot's block is
// seen within a turn of its arrival; and never sooner than that after the
// last fire, so a schedule a stall left behind (a clock that stopped and
// resumed on the same target) does not catch up at the gap: 3 voters took
// 53 fetches in a 2 s wait of a 0.1 s chain. Else, after k of them, one to
// the first fresh voter in selection order at the last fire plus bt doubled
// per miss, at most W; on a lane the cache's poll feeds, that one from the
// first tail: the block comes by that poll. A hedge's goes now. After a
// null answer to the shared early fetch the next fire is that fetch once
// more (aheadNull), by number, at the gap and no sooner than the null
// voter's held wait after its fetch, to the first free voter in
// freshness-then-selection order (fireRung): a tail rung asks the tag,
// which a vendor's head readers answer below the block while its block
// readers serve it (§19 P23-slow).
func (t *ChainTracker) addTail(cands []clockCandidate, now time.Time, bt time.Duration, hedge bool) {
	c := &t.clock
	best := c.bestHeldWait(cands)
	if f := c.aheadNull; f != nil && len(cands) > 0 {
		c.aheadNull = nil
		r := clockRung{at: now, kind: "ahead", again: true}
		if !hedge {
			cand := c.byFreshness(cands, best, bt)[0]
			if i := slices.IndexFunc(cands, func(cand clockCandidate) bool { return cand.id == f.id }); i >= 0 {
				cand = cands[i]
			}
			r.at = c.lastDone.Add(c.tailGap(cands, cand, bt))
			if held := f.sent.Add(c.voter(f.id).heldWait()); held.After(r.at) {
				r.at = held
			}
		}
		c.rungs = append(c.rungs, r)
		return
	}
	r := clockRung{kind: "retry", at: now}
	// While budget waits for strict intervals to refresh, sleep until budget
	// names a time instead of overriding pool with all cands. While budget
	// waits for an in-flight non-strict fetch out (strictWait == false), the
	// tail still takes its place in freshness-then-selection order: fireRung
	// holds it until then, and no voter's poll is told of a turn the clock
	// may not send it.
	pool, until, strictWait := c.budget(cands, now, bt, c.busy)
	if strictWait {
		r.at = until
		if !hedge && c.pace > 0 && !c.lastFire.IsZero() {
			if floor := c.lastFire.Add(c.pace); r.at.Before(floor) {
				r.at = floor
			}
		}
		c.rungs = append(c.rungs, r)
		return
	}
	if len(pool) == 0 {
		pool = cands
	}
	told := until.IsZero()
	if order := c.byFreshness(pool, best, bt); !(c.pushFed() && c.pushCached) && (c.ladder || c.tails < c.k) && len(order) > 0 {
		cand := order[c.tails%len(order)]
		c.tails++
		r.id = cand.id
		if !hedge {
			r.at = c.lastDone.Add(c.tailGap(cands, cand, bt))
			switch {
			case c.arrival && c.ladder && c.tails <= max(1, int(math.Ceil(turnsPerBlock(cands, bt)-1e-9))) &&
				c.lastDone.Add(c.delta).Sub(c.slotAt) < bt/4:
				r.at = c.lastDone.Add(c.delta)
				if told {
					cand.poller.ClockTurn(r.at)
				}
			case c.ladder && c.tails > 1:
				per := time.Duration(float64(bt) / max(1, turnsPerBlock(cands, bt)))
				if paid := c.sk.Add(time.Duration(c.tails-1) * per); paid.After(r.at) && !c.arrival {
					r.at = paid
				}
				if paced := c.lastFire.Add(per); paced.After(r.at) {
					r.at = paced
				}
				if told {
					cand.poller.ClockTurn(r.at)
				}
			}
		}
	} else {
		c.misses++
		if !hedge {
			r.at = c.lastFire.Add(min(bt<<min(c.misses-1, 16), t.W()))
		}
	}
	if !hedge && c.pace > 0 && !c.lastFire.IsZero() {
		if floor := c.lastFire.Add(c.pace); r.at.Before(floor) {
			r.at = floor
		}
	}
	if !hedge && c.sharedRetryAfter.After(r.at) {
		r.at = c.sharedRetryAfter
	}
	c.rungs = append(c.rungs, r)
}

// tailGap is how long after the last answer a tail fire to cand goes:
// its explicit statePollerDebounce (#790), else max(2 RTT, min(Δ, bt/10)).
func (c *headClock) tailGap(cands []clockCandidate, cand clockCandidate, bt time.Duration) time.Duration {
	if cand.debounce > 0 {
		return cand.debounce
	}
	return max(2*c.bestRTT(cands), min(c.delta, bt/10))
}

// fireRung sends r. A turn whose voter left the candidates or has a
// clock fetch in flight is skipped: that fetch is its turn. Any other
// fire goes to a voter whose budget leaves it a fetch now (budget): its
// own while it still does, else the first free one in
// freshness-then-selection order; while budget waits for a fetch out, r
// waits too, at the time budget names. A shared early fetch goes to that
// same first free voter, and not at all once a proof of the target came:
// its held fetch or proof probe is the target's one fetch.
func (t *ChainTracker) fireRung(cands []clockCandidate, r clockRung, now time.Time, bt time.Duration) {
	c := &t.clock
	pool := cands
	if !r.turn {
		var until time.Time
		if pool, until, _ = c.budget(cands, now, bt, c.busy); !until.IsZero() {
			if !r.floor.IsZero() && until.Before(r.floor) {
				until = r.floor
			}
			r.at = until
			c.rungs = append(c.rungs, r)
			slices.SortStableFunc(c.rungs, func(a, b clockRung) int { return a.at.Compare(b.at) })
			return
		}
	}
	var f *clockFire
	if r.kind == "ahead" {
		if cand, ok := c.pick(pool, bt); ok && !c.provedTarget() {
			f = t.fireAhead(cand.id, now)
		}
	} else {
		id := r.id
		cadence := max(bt, r.cadence)
		needReplace := id == "" || c.busy(id) || !slices.ContainsFunc(pool, func(cand clockCandidate) bool { return cand.id == id })
		if !needReplace && !r.turn && !r.aim.IsZero() && !c.probeVoterEligible(id, pool, bt, cadence) {
			needReplace = true
		}
		if needReplace {
			if r.turn {
				if r.kind == "probe" {
					c.scheduled = false
				}
				c.lastDone = now
				return
			}
			var cand clockCandidate
			var ok bool
			if !r.aim.IsZero() {
				cand, ok = c.pickForProbe(pool, bt, cadence, c.busy)
			} else {
				cand, ok = c.pick(pool, bt)
			}
			if !ok {
				if r.kind == "probe" {
					c.scheduled = false
				}
				c.lastDone = now
				return
			}
			// Keep a forecast probe's send time tied to the voter that fires it:
			// if the replacement has a shorter RTT than the planned voter, wait
			// until aim - replacementRTT (respecting any pacing floor) instead of
			// firing early into an avoidable tail retry.
			if !r.aim.IsZero() {
				targetAt := r.aim
				if !r.floor.IsZero() && targetAt.Before(r.floor) {
					targetAt = r.floor
				}
				hedged := meshCovers(cand.poller, targetAt)
				var newAt time.Time
				if hedged {
					newAt = r.aim.Add(meshProbeHedgeDelay(bt))
				} else {
					newAt = r.aim.Add(-c.rttOf(cand.id))
				}
				if !r.floor.IsZero() && newAt.Before(r.floor) {
					newAt = r.floor
				}
				if newAt.After(now) {
					rescheduled := clockRung{
						id:         cand.id,
						at:         newAt,
						aim:        r.aim,
						floor:      r.floor,
						cadence:    r.cadence,
						kind:       r.kind,
						meshHedged: hedged,
					}
					c.rungs = append(c.rungs, rescheduled)
					slices.SortStableFunc(c.rungs, func(a, b clockRung) int { return a.at.Compare(b.at) })
					return
				}
			}
			id = cand.id
		}
		if r.kind == "probe" {
			c.scheduled = false
		}
		f = t.fire(id, now, r.kind)
	}
	if f == nil {
		c.lastDone = now
		return
	}
	f.turn, f.again = r.turn, r.again
	if r.kind == "retry" && !r.again {
		c.tailsSent++
	}
	switch {
	case r.kind != "retry":
	case c.tailAt[0].IsZero():
		c.tailAt[0] = now
	case c.tailAt[1].IsZero():
		c.tailAt[1] = now
	}
	c.sent = append(c.sent, f)
}

// edgeVoters are the voters an idle edge's fetch to first is sent beside:
// the next voters in freshness-then-selection order, so q voters answer at
// once. After an idle W the top sight is blocks old and the edge's answer
// jumps over blocks the pins lack: one vote on it is a root of its own
// that the older votes outweigh, so q answers link it in one round trip,
// not one after another (spec §6.8 catch-up).
func (t *ChainTracker) edgeVoters(cands []clockCandidate, first string, now time.Time, bt time.Duration) []string {
	c := &t.clock
	want := max(t.voters.Need, 1) - 1
	if want <= 0 {
		return nil
	}
	ordered := c.byFreshness(cands, c.bestHeldWait(cands), bt)
	pool := ordered
	if len(c.sights) > 0 && slices.ContainsFunc(ordered, func(cand clockCandidate) bool { return cand.strict }) {
		unblocked := make([]clockCandidate, 0, len(ordered))
		for _, cand := range ordered {
			if !c.strictBlocked(cand, now) {
				unblocked = append(unblocked, cand)
			}
		}
		if len(unblocked) > 0 || !t.AwaitingWakeHead() {
			pool = unblocked
		}
	}
	ids := make([]string, 0, want)
	for _, cand := range pool {
		if cand.id == first || c.busy(cand.id) {
			continue
		}
		ids = append(ids, cand.id)
		if len(ids) == want {
			break
		}
	}
	return ids
}

// staleVoters are the voters the clock fetches now because a counted vote
// stands above the pins off their tree (spec §6.8 catch-up): a tracker no
// history serves holds a vote that jumped blocks as a root of its own, and
// rule 4 weighs it against the older votes on the pins, so the pins stay
// until those voters vote again. Each is a voter whose vote is on the pins
// and whose last fetch the clock took was sent before that vote was
// sighted, as many as the jumped tree lacks to outvote the pins' tree if
// each answer moves a vote; each voter is fetched once per such vote.
// Non-trailing voters in selection order go first.
func (t *ChainTracker) staleVoters(cands, allCands []clockCandidate, bt time.Duration) []clockCandidate {
	head := t.head()
	if head == nil {
		return nil
	}
	pinRoot := t.pinRoot()
	var ahead *node
	for u, n := range t.votes {
		if t.counts(u) && t.alive(n) && n.h.number > head.number && t.rootOf(n) != pinRoot && (ahead == nil || n.h.number > ahead.h.number) {
			ahead = n
		}
	}
	if ahead == nil {
		return nil
	}
	aheadRoot := t.rootOf(ahead)
	onPins, onAhead := 0, 0
	for u, n := range t.votes {
		switch {
		case !t.counts(u) || !t.alive(n):
		case t.rootOf(n) == pinRoot:
			onPins++
		case t.rootOf(n) == aheadRoot:
			onAhead++
		}
	}
	// A tracker history serves re-anchors only with more than half the
	// lane's voters (rule 4).
	lacks := max(1, (onPins-onAhead)/2+1)
	if t.served {
		lacks = max(lacks, len(t.voters.Voters)/2+1-onAhead)
	}
	seen := t.clock.sightOf(ahead.h.number)
	var out []clockCandidate
	for _, cand := range cands {
		n := t.votes[cand.id]
		if t.alive(n) && t.rootOf(n) == pinRoot && t.clock.taken[cand.id].Before(seen) {
			out = append(out, cand)
		}
	}
	out = t.clock.byFreshness(out, t.clock.bestHeldWait(allCands), bt)
	return out[:min(len(out), lacks)]
}

// cappingVoter is a guarantee subset's voter the clock fetches now because
// the guarantee cap holds the Head below the pinned head (spec §6.8): a
// push brings the pins every block, but only that voter's newer head
// raises the cap. Each capping voter is fetched once per new pinned head.
func (t *ChainTracker) cappingVoter(cands []clockCandidate) (clockCandidate, bool) {
	head, g := t.head(), t.voters.Guarantee
	if head == nil || g <= 0 || head.number <= uint64(g) {
		return clockCandidate{}, false
	}
	seen := t.clock.sightOf(head.number)
	if seen.IsZero() {
		return clockCandidate{}, false
	}
	for _, cand := range cands {
		if slices.Contains(t.voters.Capping, cand.id) && t.clock.taken[cand.id].Before(seen) {
			return cand, true
		}
	}
	return clockCandidate{}, false
}

// holderVoters are the voters the clock fetches now because the highest
// voted pin lacks holders: its header serves only at q counted votes (a
// mismatch, spec §6.5), so the view's Head stays below it. A push brings
// such a pin every block and makes each probe needless, so without these
// fetches the view would stay below the pins until the next full poll.
// Each is a voter whose vote is on the pins below that pin and whose last
// answer the clock took was sent before the pin was sighted, as many as
// the pin lacks; each is fetched once per such pin.
// holderVoters returns eligible voters to fetch for an unserved mismatch pin,
// along with the soonest hedge deadline (hedgeAt) of any active in-flight
// "holder" fetch that reduced lacks so runClock wakes promptly to hedge a
// stalled secondary holder (holders[1:]).
func (t *ChainTracker) holderVoters(cands, allCands []clockCandidate, now time.Time, bt time.Duration) (targets []clockCandidate, hedgeAt time.Time) {
	s := t.state.Load()
	b := s.backing
	if b == nil || len(b.backs) == 0 {
		return nil, time.Time{}
	}
	top := b.backs[len(b.backs)-1].i
	lacks := max(b.need, 1) - (len(b.backs) - b.atLeast(top))
	if b.served >= top || top >= len(b.pins) || lacks <= 0 {
		return nil, time.Time{}
	}
	pin := b.pins[top]
	seen := t.clock.sightOf(pin.number)
	if seen.IsZero() {
		return nil, time.Time{}
	}
	for _, cand := range allCands {
		v := t.clock.ups[cand.id]
		if v == nil || v.out == nil || v.out.kind != "holder" || v.out.hedged || v.out.sent.Before(seen) {
			continue
		}
		deadline := v.out.sent.Add(t.clock.hedgeAfter(cand.id, bt))
		if !now.Before(deadline) {
			continue
		}
		lacks--
		if hedgeAt.IsZero() || deadline.Before(hedgeAt) {
			hedgeAt = deadline
		}
	}
	if lacks <= 0 {
		return nil, hedgeAt
	}
	pinRoot := t.pinRoot()
	var out []clockCandidate
	for _, cand := range cands {
		n := t.votes[cand.id]
		if t.alive(n) && t.rootOf(n) == pinRoot && n.h.number < pin.number && t.clock.taken[cand.id].Before(seen) {
			out = append(out, cand)
		}
	}
	out = t.clock.byFreshness(out, t.clock.bestHeldWait(allCands), bt)
	return out[:min(len(out), lacks)], hedgeAt
}

// bestRTT is the lowest round trip the clock measured of cands,
// clockUnknownRTT before any.
func (c *headClock) bestRTT(cands []clockCandidate) time.Duration {
	best := time.Duration(0)
	for _, cand := range cands {
		if v := c.ups[cand.id]; v != nil && v.samples > 0 && (best == 0 || v.rtt < best) {
			best = v.rtt
		}
	}
	if best == 0 {
		return clockUnknownRTT
	}
	return best
}

// fire sends the clock's fetch of kind to voter id: a hash Ask newer than
// the last answer the clock took from it and than the top sight, so
// neither a fetch the clock already read nor one sent before the top
// block was seen meets it.
func (t *ChainTracker) fire(id string, now time.Time, kind string) *clockFire {
	c := &t.clock
	after := c.taken[id]
	if n := len(c.sights); n > 0 && c.sights[n-1].at.After(after) {
		after = c.sights[n-1].at
	}
	f := &clockFire{id: id, sent: now, after: after, top: c.top(), kind: kind}
	c.lastFire = now
	seq := c.seq
	if !t.askHead(id, common.HeadNeedHash, 0, after, common.AskClock, func(a common.HeadAnswer) { t.clockAnswered(seq, f, a) }) {
		return nil
	}
	t.lastFireAt.Store(now.UnixNano())
	v := c.voter(id)
	v.firedAt, v.out = now, f
	return f
}

// clockAnswered takes the answer to fire f on the tracker's goroutine,
// after the vote it carried, and counts it by f's kind and outcome. A
// ladder fire's Ask another fetch met at or below f's top says nothing of
// the target (joined): the rung goes again at once to the same voter,
// once, whose fetch the taken answer then makes fresh. An answer below
// what a fetch sent before it brought marks its voter late (answered).
func (t *ChainTracker) clockAnswered(seq uint64, f *clockFire, a common.HeadAnswer) {
	c := &t.clock
	if seq != c.seq {
		t.countFire(f, a, "dropped")
		return
	}
	f.done = true
	c.sent = slices.DeleteFunc(c.sent, func(x *clockFire) bool { return x == f })
	if f == c.out {
		c.out = nil
	}
	if v := c.ups[f.id]; v != nil && v.out == f {
		v.out = nil
	}
	edge := f == c.edge
	now := time.Now()
	// A block fetch (held, ahead) is no head fetch: its round trip is a
	// block read's, its block says nothing of what the voter lacked, and
	// the voter's next head fetch owes it nothing.
	held := f.kind == "held" || f.kind == "ahead"
	if !held {
		takenAt := a.At
		// When a head Ask did not start a fresh local fetch (AskSharedFresh,
		// AskBackoff, AskPushed, a failed non-ladder AskInflight, or a
		// zero-timestamp failure), a.At may be zero or older than the sight
		// that triggered this fire. Advance taken to at least max(f.sent, f.after)
		// so once-per-sight triggers (catch_up, guarantee, holder) do not spin.
		// Healthy non-ladder AskInflight (a.Err == nil) and ladder AskInflight
		// keep a.At so a pre-sight in-flight returning N-1 still allows one
		// post-sight fetch (and ladder keeps its single again=true refire).
		if a.Outcome == common.AskSharedFresh || a.Outcome == common.AskBackoff || a.Outcome == common.AskPushed ||
			(a.Outcome == common.AskInflight && !f.ladder() && a.Err != nil) || a.At.IsZero() {
			if f.sent.After(takenAt) {
				takenAt = f.sent
			}
			if f.after.After(takenAt) {
				takenAt = f.after
			}
		}
		if !takenAt.IsZero() && takenAt.After(c.taken[f.id]) {
			c.taken[f.id] = takenAt
		}
		if !a.At.IsZero() && a.Outcome == common.AskFetched && a.Err == nil {
			c.sampleRTT(f.id, now.Sub(a.At))
		}
	}
	sh, ok := a.Header.(SourceHeader)
	if f.kind == "cold" && a.Outcome != common.AskFetched && (a.Err != nil || !ok || sh.h == nil) {
		c.coldRetryAt = now.Add(min(t.BlockTime(), t.W()))
	}
	if edge {
		// The edge waits for the view to reach what its fetch brought:
		// a jump over blocks the pins lack reaches it only once linked.
		if h := t.state.Load().viewHead(); a.Err == nil && ok && sh.h != nil && (h == nil || sh.h.number > h.number) {
			c.edgeTo, c.edgeBy = sh.h.number, now.Add(t.W())
		} else {
			c.edgeDone = true
		}
	}
	if a.Err == nil && ok && sh.h != nil && !a.At.IsZero() && !held {
		c.answered(f.id, sh.h.number, a.At)
	}
	current := f.top == c.top()
	if current && f.ladder() && a.Outcome == common.AskFetched {
		c.ladderFetched = true
		c.sharedRetryAfter = time.Time{}
	}
	outcome := "failed"
	switch {
	case f.kind == "ahead" && errors.Is(a.Err, errHeldNotFound):
		// The voter lacks the target yet: the target's next tail rung is
		// this fetch once more (addTail), once.
		outcome = "early"
		if current && !f.again {
			c.aheadNull = f
		}
	case a.Err != nil || !ok || sh.h == nil:
	case sh.h.number > f.top:
		outcome = "new"
	case a.Outcome == common.AskInflight && f.ladder() && current && !f.again:
		c.rungs = slices.Insert(c.rungs, 0, clockRung{id: f.id, at: now, kind: f.kind, turn: f.turn, again: true})
		t.countFire(f, a, "early")
		return
	case !current:
		// Another channel brought the block while this voter still
		// answered the one before.
		outcome = "behind"
	case f.ladder():
		outcome = "early"
		if a.Outcome == common.AskFetched {
			c.kEarly = c.kEarly || f.kind == "probe"
			c.early = true
		}
	default:
		outcome = "same"
	}
	if current && f.ladder() && a.Outcome == common.AskSharedFresh && outcome != "new" {
		bt := t.BlockTime()
		if at := now.Add(max(meshProbeHedgeDelay(bt), bt/2)); at.After(c.sharedRetryAfter) {
			c.sharedRetryAfter = at
		}
	}
	if current {
		c.lastDone = now
	}
	t.countFire(f, a, outcome)
}

// countFire counts fire f's answer by its voter, kind and outcome; an Ask
// another fetch met is joined: it fetched nothing.
func (t *ChainTracker) countFire(f *clockFire, a common.HeadAnswer, outcome string) {
	if a.Outcome != common.AskFetched {
		outcome = "joined"
	}
	telemetry.CounterHandle(telemetry.MetricHeadClockTotal, t.projectId(), t.networkLabel(), t.laneLabel(), f.id, f.kind, outcome).Inc()
}

// LatestRead marks a read of the lane's latest (spec §6.8 demand): for
// readDemand after it the block clock runs. The first read after that is
// the idle edge, which fetches heads at once; every tag read of that edge
// waits for the view to reach the fetched head, at most W or until ctx
// ends, so none serves a Head older than it; with no pins yet nothing
// waits, and tags pass through (§7). A head number (number) answers from
// the view at once, as the old image answered from its pollers, and the
// edge's fetch moves the view for the next read (§7); after a quiet spell
// it waits like a tag until a non-held head report or an idle edge has
// completed since the wake (§6.8 poll demand).
func (t *ChainTracker) LatestRead(ctx context.Context, number bool) {
	now := time.Now()
	prev := t.latestReadAt.Swap(now.UnixNano())
	edge := t.edge.Load()
	if edge == nil && (prev == 0 || now.Sub(time.Unix(0, prev)) >= t.readDemand()) {
		minInt := t.headClockMinInterval()
		lf := t.lastFireAt.Load()
		pacedFresh := minInt > 0 && t.state.Load().viewHead() != nil && !t.AwaitingWakeHead() && lf > 0 && now.Sub(time.Unix(0, lf)) < minInt
		if pacedFresh {
			t.mb.put(trackerMsg{kind: msgTick})
		} else if pace, ok := t.demand(); !ok || pace > 0 {
			ch := make(chan struct{})
			if t.edge.CompareAndSwap(nil, &ch) {
				t.mb.put(trackerMsg{kind: msgTick})
			}
			edge = t.edge.Load()
		}
	}
	if edge == nil || t.state.Load().viewHead() == nil {
		return
	}
	if number && !t.AwaitingWakeHead() {
		return
	}
	w := time.NewTimer(t.W())
	defer w.Stop()
	select {
	case <-*edge:
	case <-ctx.Done():
	case <-w.C:
	}
}

// AwaitingWakeHead reports whether the network woke from a quiet spell and
// no non-held head report or idle edge has completed since the wake (§6.8
// poll demand).
func (t *ChainTracker) AwaitingWakeHead() bool {
	woke := t.pollDemandWokeAt()
	return woke > 0 && t.headReportedAt.Load() < woke
}

func (t *ChainTracker) pollDemandWokeAt() int64 {
	if n, ok := t.network.(interface{ PollDemandWokeAt() int64 }); ok {
		return n.PollDemandWokeAt()
	}
	return 0
}

// MarkRead marks a read that needs the lane's view to move, a lane tap's
// or a by-hash answer's above it: the block clock runs for readDemand after it,
// without the idle edge's wait.
func (t *ChainTracker) MarkRead() {
	if prev := t.latestReadAt.Swap(time.Now().UnixNano()); prev == 0 || time.Since(time.Unix(0, prev)) >= t.readDemand() {
		t.mb.put(trackerMsg{kind: msgTick})
	}
}

// ReadAhead takes a read that waits for block n above the view (spec
// §6.4 near future, band verdict, gate skip): it is the lane's demand, and,
// for n above the top sight, the clock's target sends its shared early
// fetch once a read waits for it or a block above it (aheadProbe). A block
// at or below the top sight came already: the clock fetches it no more,
// and a band or thin miss of it asks the request's routed upstreams
// itself (spec §6.4 band sweep). The mark holds W after the last such
// read (readAheadStale); the first read after it ended sends its block
// whatever the mark held.
func (t *ChainTracker) ReadAhead(n uint64) {
	t.MarkRead()
	fresh := t.readAheadAt.Swap(time.Now().UnixNano()) == 0
	for {
		prev := t.readAhead.Load()
		if n <= prev && !fresh {
			return
		}
		if n <= prev || t.readAhead.CompareAndSwap(prev, n) {
			break
		}
	}
	t.mb.put(trackerMsg{kind: msgCall, fn: func() {
		if c := &t.clock; n > c.top() && n > c.ahead {
			c.ahead = n
		}
	}})
}

// Proven takes a by-hash answer that showed block n above the view (spec
// §6.4 by-hash answer), its request sent at at (zero: now): it is the
// lane's demand from now on, and the clock's proof of n (prove): voter by
// is the upstream that answered, held, or for a cache answer (held false)
// the cache's own voter or a voter whose counter holds n. No read waits
// on it: the answer went out as it came.
func (t *ChainTracker) Proven(n uint64, held bool, by string, at time.Time) {
	t.latestReadAt.Store(time.Now().UnixNano())
	t.prove(n, held, by, at)
}

// Sighted takes the cache's head reaching block n where no lane voter is
// the cache's own upstream (spec §6.8 cache sighting): the clock's proof
// of n (prove). It adds no demand: a lane nobody reads fetches nothing
// for it. Where one is, its head is that voter's poll instead (CacheHead).
func (t *ChainTracker) Sighted(n uint64) {
	t.prove(n, false, "", time.Time{})
}

// prove records that block n existed by at (zero: now), held when by
// answered it by hash, so the target's probe goes once n reaches it
// (proveTarget).
func (t *ChainTracker) prove(n uint64, held bool, by string, at time.Time) {
	if at.IsZero() {
		at = time.Now()
	}
	t.mb.put(trackerMsg{kind: msgCall, fn: func() {
		if c := &t.clock; n > c.top() && n > c.proven {
			c.proven, c.provenBy, c.provenHeld, c.provenAt = n, by, held, at
		}
	}})
}

// proveTarget plans the target's one probe once a proof shows it or a
// block above it exists (Proven, Sighted), in place of the ladder's fires
// (spec §6.8): to the prover when its turn is planned, a rung's or a
// laggard's vote (an unmeasured voter is a laggard: the cache's own voter
// lost its probe), at once; else to the rung's voter that most likely
// holds the block soonest, its held wait after the proof (heldWait), so
// the block's fetch is that turn and no turn votes after it, unless that
// is more than bt/4 away and the prover is free: then to the prover now.
// The longest hold bound (holdAfter) held the probe a bound a fetch took a
// block later, and the block's receipts waited for it (P20-pair: tip
// receipt age p90 413-424 ms against 309 ms). A laggard other than the
// prover takes no probe: laggards' probes at their hold bound came after
// the sight (P20-pair: 1.222 head fetches per block against 1.021). With
// no turn planned, to the prover now when it is a free candidate, else to
// the fastest free voter. The other turns vote at the target's sight. One
// proof probe per target: a later proof of it is spent, and a probe that
// answers early leaves the block to the ladder's tail. With a fetch of
// the target out it waits for that fetch, which brings the block as soon
// or answers below it within its round trip; a proof below the target is
// spent. A proof a voter's by-hash answer gave is then the target's probe
// at once: that voter's fetch of the proven block by number (held), no
// head fetch. By hash, a node answers a side block it saw too, and that
// orphan would have been its vote; by number it answers its canonical
// block. A preconfirmed block's number answers null there (an optimism
// flashblocks upstream): that fetch is spent, and the head probe below
// takes the proof. Where a vendor's tag trails its block readers only the
// fetch by number moves the view: by head probes alone, P23-slow's view
// trailed by-hash answers 3.2 s at p90, at 2.31 head fetches per block.
// The held fetch and a clock fetch never both go for one target unless
// the first answers below it: sent beside a probe already out, held
// fetches cost 0.077 head fetches per block over the bar (§19 P23).
func (t *ChainTracker) proveTarget(cands []clockCandidate, now time.Time, bt time.Duration) {
	c := &t.clock
	if c.proven < c.target || c.provedFor == c.target {
		c.proven, c.provenBy, c.provenHeld = 0, "", false
		return
	}
	if c.hasUnhedgedFire() {
		return
	}
	var paceFloor time.Time
	if c.pace > 0 && !c.lastFire.IsZero() {
		paceFloor = c.lastFire.Add(c.pace)
	}
	if !paceFloor.IsZero() && now.Before(paceFloor) {
		// On a paced lane, cache Sighted/Proven events must not fire ahead of
		// headClockMinInterval: consume the proof and keep the probe at or
		// after paceFloor.
		c.proven, c.provenBy, c.provenHeld, c.provedFor = 0, "", false, c.target
		if len(c.rungs) == 0 || c.rungs[0].at.Before(paceFloor) {
			c.moveRungTurns("")
			c.rungs = []clockRung{{at: paceFloor, floor: paceFloor, cadence: max(bt, c.pace), kind: "probe"}}
		}
		return
	}
	candidate := func(id string) bool {
		return id != "" && slices.ContainsFunc(cands, func(cand clockCandidate) bool { return cand.id == id })
	}
	free := func(id string) bool { return candidate(id) && !c.busy(id) }
	if c.pushFed() && c.pushCached {
		// The cache's poll brings the block, so a proof replaces nothing,
		// with a held fetch neither (§6.8): the planned turn's probe
		// keeps the time its offset corrects, and goes now only when its
		// voter proved the block, which it then holds. Sent at a turn's
		// held wait after a vendor's receipt proved the block, 16-21% of
		// probes answered early, and the offset, which a proof's probe
		// leaves, never corrected them (P21-avax-late).
		if len(c.rungs) == 1 && c.rungs[0].turn && c.rungs[0].id == c.provenBy && free(c.provenBy) {
			c.rungs[0].at, c.provedFor = now, c.target
		}
		c.proven, c.provenBy, c.provenHeld = 0, "", false
		return
	}
	// A held fetch that failed or found no block leaves the proof to the
	// head probe below: else the block waited for the tail, an explicit
	// debounce's hour away.
	if c.provenHeld && candidate(c.provenBy) && c.heldFor != c.target {
		if f := t.fireBlock(c.provenBy, "held", c.proven, now); f != nil {
			c.moveRungTurns(c.provenBy)
			c.rungs, c.sent, c.heldFor, c.scheduled = nil, append(c.sent, f), c.target, false
			return
		}
	}
	r := clockRung{at: now, floor: paceFloor, cadence: max(bt, c.pace), kind: "probe"}
	prover := free(c.provenBy)
	if prover {
		r.id = c.provenBy
		r.turn = slices.ContainsFunc(c.rungs, func(rr clockRung) bool { return rr.turn && rr.id == r.id }) || slices.Contains(c.votes, r.id)
	}
	if !r.turn {
		var best clockRung
		for _, cand := range cands {
			id := cand.id
			if !free(id) || !slices.ContainsFunc(c.rungs, func(rr clockRung) bool { return rr.turn && rr.id == id }) {
				continue
			}
			if at := c.provenAt.Add(c.voter(id).heldWait()); best.id == "" || at.Before(best.at) {
				best = clockRung{id: id, at: at, kind: "probe", turn: true}
			}
		}
		if best.id != "" && (!prover || !best.at.After(now.Add(bt/4))) {
			if best.at.Before(now) {
				best.at = now
			}
			r = best
		}
	}
	c.proven, c.provenBy, c.provenHeld, c.provedFor = 0, "", false, c.target
	c.moveRungTurns(r.id)
	c.rungs = []clockRung{r}
}

// moveRungTurns moves every planned rung turn except exceptID into c.votes
// (dropping exceptID from c.votes too), when a single fetch replaces the ladder.
func (c *headClock) moveRungTurns(exceptID string) {
	for _, rr := range c.rungs {
		if rr.turn && rr.id != exceptID {
			c.votes = append(c.votes, rr.id)
		}
	}
	c.votes = slices.DeleteFunc(c.votes, func(id string) bool { return id == exceptID })
}

// fireBlock sends the clock's block fetch of kind to voter id: block
// number by number, whose answer is id's held header (HeaderHeld); nil
// when the network has none. It is no head fetch: it reads no tag, and
// the voter's turns and head fetches stand.
func (t *ChainTracker) fireBlock(id, kind string, number uint64, now time.Time) *clockFire {
	c := &t.clock
	f := &clockFire{id: id, sent: now, top: c.top(), kind: kind}
	seq := c.seq
	if !t.fetchHeld(id, number, func(a common.HeadAnswer) { t.clockAnswered(seq, f, a) }) {
		return nil
	}
	return f
}

// fireAhead sends the target's shared early fetch to voter id: the
// target by number (fireBlock). It is the voter's fetch in flight and the
// clock's last fire, which paces the tail.
func (t *ChainTracker) fireAhead(id string, now time.Time) *clockFire {
	c := &t.clock
	f := t.fireBlock(id, "ahead", c.target, now)
	if f != nil {
		c.lastFire = now
		t.lastFireAt.Store(now.UnixNano())
		c.voter(id).out = f
	}
	return f
}

// aheadProbe sends the target's shared early fetch (spec §6.8): a read
// waits for the target or a block above it (ReadAhead), the lane is no
// push's, no fetch is out, the target's predicted sight passed, or a
// block time since a read first waited for it, each plus the fit's
// spread (aheadSpread), and no rung goes within
// bt/4: one fetch of the target by number now (fireAhead), to the free
// voter likeliest to hold it first (score: round trip plus held wait), in
// place of the target's rungs, whose turns vote at its sight, and of S_k,
// which the tail then counts from; once per target. Its header is that
// voter's held header, through intake's checks as any header, and raises
// its report to the target. A fetch of the tag answered below the target
// wherever a vendor's head readers trail its block readers, and the
// tail's fetches of the tag after it too, so reads waited for the tag to
// catch up (§19 P23-slow). It goes the fit's spread after the predicted
// sight (aheadSpread), and not at all once a proof of the target came
// (provedTarget): at the predicted sight, half of a jittery 2 s chain's
// fetches found the block not yet served and the by-hash proof's held
// fetch went after them, 0.36 fetches per block (§19 P23-slow). A null
// answer leaves the target to the ladder's tail, whose next fire is this
// fetch once more (addTail). Before that, the ladder's own fire is the
// fetch the reads wait on. Each waiting read Asking every voter below its
// block every bt cost a 0.1 s chain with 6 voters 5.0 head fetches per
// block (§19 P23). The block time bounds a fit that predicts late: a
// burst of sights at one instant (a boot, a catch-up) put the target's
// sight blocks ahead, and a read 2 blocks ahead waited W with no fetch
// sent; a read-ahead client asks for a block once another source showed
// it.
// wake: when a waiting target's fetch is due, zero with none.
func (t *ChainTracker) aheadProbe(cands []clockCandidate, now time.Time, bt time.Duration) (wake time.Time) {
	c := &t.clock
	if c.ahead >= c.target && t.readAheadStale(now) {
		c.ahead = 0
	}
	if c.ahead < c.target || c.aheadFor == c.target || c.provedTarget() || c.pushFed() || bt <= 0 || len(c.fit) == 0 {
		return time.Time{}
	}
	if c.aheadOn != c.target {
		c.aheadOn, c.aheadAt = c.target, now
	}
	spread := c.aheadSpread(bt)
	p := c.predict(c.target, bt).Add(spread)
	if late := c.aheadAt.Add(bt + spread); late.Before(p) {
		p = late
	}
	if now.Before(p) {
		return p
	}
	if c.hasUnhedgedFire() {
		return time.Time{}
	}
	if len(c.rungs) > 0 && !c.rungs[0].at.After(now.Add(bt/4)) {
		return time.Time{}
	}
	id, until := c.aheadVoter(cands, now, bt)
	if id == "" {
		return until
	}
	f := t.fireAhead(id, now)
	if f == nil {
		return time.Time{}
	}
	c.moveRungTurns(id)
	c.rungs, c.sent, c.aheadFor, c.sk, c.scheduled = nil, append(c.sent, f), c.target, now, false
	return time.Time{}
}

// readAheadStale reports whether the read-ahead mark ended: W passed since
// the last read that waited above the view (ReadAhead). A read waits at
// most W, so an older mark is no read's: with a latestBlockMinus bound a
// range check's block sits that margin above Latest, and the clock sent
// ahead fetches for it long after the read ended. The mark's block is
// dropped first, so a read racing the end sends its block again.
func (t *ChainTracker) readAheadStale(now time.Time) bool {
	at := t.readAheadAt.Load()
	if at != 0 && now.Sub(time.Unix(0, at)) < t.W() {
		return false
	}
	t.readAhead.Store(0)
	return t.readAheadAt.CompareAndSwap(at, 0)
}

// aheadVoter is the first free voter of cands whose budget leaves it a
// fetch at now (budget), in freshness-then-selection order; "" with none,
// with the time to look again while budget waits for a fetch out.
func (c *headClock) aheadVoter(cands []clockCandidate, now time.Time, bt time.Duration) (string, time.Time) {
	pool, until, _ := c.budget(cands, now, bt, c.busy)
	if cand, ok := c.pick(pool, bt); ok {
		return cand.id, time.Time{}
	}
	return "", until
}

// provedTarget reports whether a proof of the target came (Proven,
// Sighted): its held fetch or proof probe is the target's one fetch.
func (c *headClock) provedTarget() bool {
	return c.proven >= c.target || c.heldFor == c.target || c.provedFor == c.target
}

// aheadSpread is how far first sights stray from the fit's phase: the
// p90 of the phase points' distance from its median, at most bt/2.
func (c *headClock) aheadSpread(bt time.Duration) time.Duration {
	_, offsets := c.phase(bt)
	mid := offsets[len(offsets)/2]
	dev := make([]time.Duration, len(offsets))
	for i, o := range offsets {
		dev[i] = (o - mid).Abs()
	}
	slices.Sort(dev)
	return min(dev[(9*len(dev)+9)/10-1], bt/2)
}

// voterHold is the published hold summary of one upstream with at least one
// hold bound: wait is its heldWait; when held is true, after is its holdAfter,
// and sure is true once its bounds fill the clockFit window (1-7 bounds
// undercut a vendor's lag in a pod's first seconds, P21-avax).
type voterHold struct {
	wait, after time.Duration
	held, sure  bool
}

func (v *clockVoter) holdSummary() (voterHold, bool) {
	if len(v.bounds) == 0 {
		return voterHold{}, false
	}
	after, held := v.holdAfter()
	return voterHold{
		wait:  v.heldWait(),
		after: after,
		held:  held,
		sure:  held && len(v.bounds) == clockFit,
	}, true
}

// holdCredit is what the clock published for readers on other goroutines:
// its recent first sights and each bounded upstream's hold summary. moved is
// closed when the next publish replaces it, so a held block's wait wakes on
// new hold evidence.
type holdCredit struct {
	sights []clockSight
	ups    map[string]voterHold
	moved  chan struct{}
}

// publishCredit publishes the clock's sights and its upstreams' hold waits
// when any moved since the last publish.
func (t *ChainTracker) publishCredit() {
	c := &t.clock
	old := t.credit.Load()
	if old != nil && slices.Equal(old.sights, c.sights) {
		same, count := true, 0
		for id, v := range c.ups {
			h, ok := v.holdSummary()
			if !ok {
				continue
			}
			count++
			if prev, had := old.ups[id]; !had || prev != h {
				same = false
				break
			}
		}
		if same && count == len(old.ups) {
			return
		}
	}
	next := make(map[string]voterHold, len(c.ups))
	for id, v := range c.ups {
		if h, ok := v.holdSummary(); ok {
			next[id] = h
		}
	}
	p := &holdCredit{sights: slices.Clone(c.sights), ups: next, moved: make(chan struct{})}
	old = t.credit.Swap(p)
	if old != nil {
		close(old.moved)
	}
	t.exportCredit(old, p)
}

// exportCredit sets erpc_head_hold_wait_seconds to p's hold waits and
// deletes the series old had that p lacks: a voter that no longer holds
// leaves no stale after or sure. Runs only on a publish that moved, so
// it uses the vec directly; a cached handle would outlive its deletion.
func (t *ChainTracker) exportCredit(old, p *holdCredit) {
	project, network, lane := t.projectId(), t.networkLabel(), t.laneLabel()
	setOrDelete := func(id, bound string, d time.Duration, ok, had bool) {
		switch {
		case ok:
			telemetry.MetricHeadHoldWaitSeconds.WithLabelValues(project, network, lane, id, bound).Set(d.Seconds())
		case had:
			telemetry.MetricHeadHoldWaitSeconds.DeleteLabelValues(project, network, lane, id, bound)
		}
	}
	var prev map[string]voterHold
	if old != nil {
		prev = old.ups
	}
	for id, h := range p.ups {
		was, had := prev[id]
		setOrDelete(id, "wait", h.wait, true, had)
		setOrDelete(id, "after", h.after, h.held, was.held)
		setOrDelete(id, "sure", h.after, h.sure, was.sure)
	}
	for id, was := range prev {
		if _, ok := p.ups[id]; !ok {
			setOrDelete(id, "wait", 0, false, true)
			setOrDelete(id, "after", 0, false, was.held)
			setOrDelete(id, "sure", 0, false, was.sure)
		}
	}
}

// CreditMoved is closed at the next publish of hold evidence (holdCredit),
// nil before the first.
func (t *ChainTracker) CreditMoved() <-chan struct{} {
	if p := t.credit.Load(); p != nil {
		return p.moved
	}
	return nil
}

// HoldsLikely reports whether voter id most likely holds block n at now,
// for routing a thin Head's reads (spec §6.4 thin): n's first sight was
// taken at least id's hold wait (clockVoter.holdAfter) before now. False
// when n is not among the recent sights, or id has no hold bounds.
func (t *ChainTracker) HoldsLikely(id string, n uint64, now time.Time) bool {
	p := t.credit.Load()
	for _, s := range p.sightsOf() {
		if s.number == n {
			return p.holdsLikely(id, s, now)
		}
	}
	return false
}

// LikelyHeld is the highest recent sight voter id most likely holds at now
// (HoldsLikely), for a method-only lane's Latest (spec §6.5 state lane);
// 0 with none.
func (t *ChainTracker) LikelyHeld(id string, now time.Time) uint64 {
	p := t.credit.Load()
	sights := p.sightsOf()
	for i := len(sights) - 1; i >= 0; i-- {
		if p.holdsLikely(id, sights[i], now) {
			return sights[i].number
		}
	}
	return 0
}

// sightsOf is p's sights, none before the first publish.
func (p *holdCredit) sightsOf() []clockSight {
	if p == nil {
		return nil
	}
	return p.sights
}

// holdsLikely reports whether s's first sight was taken at least id's
// hold wait before now; false while id has no hold bounds.
func (p *holdCredit) holdsLikely(id string, s clockSight, now time.Time) bool {
	h := p.ups[id]
	return h.held && now.Sub(s.from) >= h.after
}

// HoldStatus classifies what the clock's hold bounds say about an upstream
// for a recent block (HoldAt).
type HoldStatus uint8

const (
	// HoldUnknown: no hold bounds yet, no full window (when surely is set),
	// or the block is not among the recent sights.
	HoldUnknown HoldStatus = iota
	// HoldKnown: the returned time is when the upstream likely (or surely)
	// holds the block.
	HoldKnown
	// HoldLacked: every current hold bound saw the upstream lack a block
	// (measured, never seen holding one yet).
	HoldLacked
)

// HoldAt estimates when upstream id holds block n, for Held and sweep
// attempts (spec §6.4): n's first sight plus id's heldWait, or with surely
// plus its holdAfter once its bounds fill the clockFit window.
func (t *ChainTracker) HoldAt(id string, n uint64, surely bool) (time.Time, HoldStatus) {
	p := t.credit.Load()
	if p == nil {
		return time.Time{}, HoldUnknown
	}
	h, bounded := p.ups[id]
	if !bounded {
		return time.Time{}, HoldUnknown
	}
	if !h.held {
		return time.Time{}, HoldLacked
	}
	wait := h.wait
	if surely {
		if !h.sure {
			return time.Time{}, HoldUnknown
		}
		wait = h.after
	}
	for _, s := range p.sights {
		if s.number == n {
			return s.from.Add(wait), HoldKnown
		}
	}
	return time.Time{}, HoldUnknown
}

// ObserveHold takes a request's answer from upstream id for block n, sent
// at sent, that served it (held) or lacked it (spec §6.4 held): a hold
// bound of id, how long after n's first sight it held n or still lacked
// it, as a clock fetch's answer is. Free evidence: no fetch is sent for
// it. Any upstream a held read tried is measured, a voter or not: dropped,
// a non-voter stayed one with no bound, which goes first on every held
// read, and missed on every block (OnlyLacked).
func (t *ChainTracker) ObserveHold(id string, n uint64, sent time.Time, held bool) {
	t.mb.put(trackerMsg{kind: msgCall, fn: func() {
		c := &t.clock
		for _, s := range c.sights {
			if s.number == n {
				c.bound(id, max(sent.Sub(s.from), 0), held)
				return
			}
		}
	}})
}
