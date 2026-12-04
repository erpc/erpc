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

// fetchUnknownRTT stands in for a voter's round trip before the fetcher
// measured one.
const fetchUnknownRTT = 150 * time.Millisecond

// fetchRetries is how many quick retries follow a slot's first fetch
// that answered below its block.
const fetchRetries = 3

// headFetcher is a lane's head fetcher (spec §6.8): while the lane has
// demand it fetches each next block once at its expected arrival, retries
// quickly when early, lets voters whose turn is due vote, and backs
// off on a missed slot or a halt. Every answer is an observation of its
// voter, through intake like any other. Only the tracker's goroutine
// touches it.
type headFetcher struct {
	// sights are the first local sights of the newest numbers, ascending.
	sights []headSight
	ups    map[string]*fetchVoter
	// taken is, per voter, the At of the last answer the fetcher took
	// from it: the next fetch must be newer (Ask's after).
	taken map[string]time.Time
	// cachedTo is the highest number the cache's poll brought, first or
	// not: the lane is cache-fed while it reaches the top's parent
	// (cacheFed).
	cachedTo uint64
	// phases are the newest first sights that bound when their blocks
	// came (saw), oldest first, since the last missed slot or halt: the
	// newest, carried forward, is when a later block is expected
	// (carried), at the period they span (period). aim is where the probe
	// goes relative to the expected arrival, the lane's: the arrival phase
	// is the chain's, and each voter's round trip is apart.
	phases []headSight
	aim    time.Duration

	// target is the block the slot loop fetches, the top sight's next;
	// planned once its slot is laid (newSlot). slotAt is when target is
	// expected; dueAt when the loop's next fetch goes, to dueTo ("" the
	// next voter by score); zero while a fetch is out. tries counts the
	// loop's fetches in this slot, misses the slots missed in a row.
	target        uint64
	planned       bool
	slotAt, dueAt time.Time
	dueTo         string
	tries, misses int
	// out is the loop's fetch in flight; probe the slot's aimed fetch,
	// early once it answered below target; earlyAt the evidence time of
	// the slot's last fetch that answered below target, which bounds the
	// block's arrival from below (saw); aimed: the slot's first fetch is
	// a probe whose answer moves the aim; again: the loop fetch another
	// fetch met (joined), which the next fetch repeats.
	out, probe, again *fetchAsk
	aimed, early      bool
	earlyAt           time.Time
	lastAsk, lastDone time.Time
	// turns are the slot's due turns not sent yet (newSlot): a rung goes
	// at its time, before the probe; one with no time (the probe's own, a
	// laggard's) votes at target's sight, as does an unsent rung (vote).
	turns []fetchTurn
	// held are a cache-fed lane's votes not sent yet, by send time (vote).
	held []fetchTurn
	// demoted is the voter whose slot fetch answered behind another
	// channel: it yields the next slot's probe (newSlot).
	demoted string
	// proven is a trigger: a block at or above target exists, shown by
	// voter provenBy (held: by its own by-hash answer); provedFor the last
	// target a trigger fetched for, one per target.
	proven     uint64
	provenBy   string
	provenHeld bool
	provedFor  uint64
	// ahead is the highest block a read waits for (ReadAhead): a slot's
	// first fetch asks it by number; aheadAt when a read raised it, so
	// after a missed slot its fetch goes within a block of that, whatever
	// back-off a halt left.
	ahead   uint64
	aheadAt time.Time
	// edge is the fetches the idle edge sent or found out (runEdge),
	// answered ones kept: the edge asks each voter once. The first answer
	// above the view the read came to sets edgeTo, the number it brought,
	// and the edge ends once the view reaches it, or at edgeBy, W after
	// the answer (edgeOver).
	edge   []*fetchAsk
	edgeTo uint64
	edgeBy time.Time
	// nextAt is when the tracker must run the fetcher again.
	nextAt time.Time
	// seq names the fetcher's generation: an answer from before a reset
	// is dropped.
	seq uint64
}

// fetchAsk is one fetch the fetcher sent: to voter id at sent, when top
// was the top sight; kind labels erpc_head_fetch_total; number: the block
// it fetches by number (held, ahead), 0 for a head fetch.
type fetchAsk struct {
	id                  string
	sent                time.Time
	top, number         uint64
	kind                string
	hedged, done, again bool
}

// ofTarget reports whether f, sent when target was its top's next, asks
// the target: an answer below it is early. A read's block above it is
// not there yet when the target is (ahead).
func (f *fetchAsk) ofTarget() bool {
	return f.number == 0 || f.number == f.top+1
}

// slotted reports whether f is one of the slot loop's own fetches of the
// target, whose answer below it is early: rung, probe, retry, slot, proof.
func (f *fetchAsk) slotted() bool {
	return f.kind == "rung" || f.kind == "probe" || f.kind == "retry" || f.kind == "slot" || f.kind == "proof"
}

// fix reports whether f is a fetch off the loop that the loop waits on
// until it answers or its hedge time passes (fixOut): catch_up,
// guarantee, holder, edge, cold.
func (f *fetchAsk) fix() bool {
	return f.kind == "catch_up" || f.kind == "guarantee" || f.kind == "holder" || f.kind == "edge" || f.kind == "cold"
}

func (c *headFetcher) reset() {
	*c = headFetcher{seq: c.seq + 1, ups: make(map[string]*fetchVoter), taken: make(map[string]time.Time)}
}

// saw records the first local sight of number at at, its evidence taken
// at from, come via, timestamped ts, at block time bt. Each open fetch
// answer below number is decided (answered). The sight is a phase (spec
// §6.8) when it bounds its block's arrival: the first; after a fetch of
// this slot answered below it (earlyAt), less half the time between that
// answer's evidence and this one's, within which the block came; before
// the phase carried to it; or past that plus aim and half a block (a
// missed slot, a halt, a late proposal), which starts the phases over.
// The probe's own hit at its aim says only when the fetcher fetched: as
// the anchor, each slot added its aim to the last and the probes only
// grew later (P21).
func (c *headFetcher) saw(number uint64, at, from time.Time, via HeaderKind, ts uint64, bt time.Duration) {
	if via == HeaderCached {
		if number > c.top() && !c.cacheFed() {
			// The cache sights blocks before any vendor holds them: a bound
			// taken against a vendor's own first sight reads its lag as 0.
			for _, v := range c.ups {
				v.bounds = nil
			}
		}
		c.cachedTo = max(c.cachedTo, number)
	}
	if number <= c.top() {
		return
	}
	s := headSight{number: number, at: at, from: from, ts: ts, pushed: via.pushed()}
	c.sights = appendSight(c.sights, s)
	if len(c.phases) == 0 {
		c.phases = []headSight{s}
	} else if carried := c.carried(s, bt); at.After(carried.Add(max(c.aim, 0) + bt/2)) {
		c.phases = []headSight{s}
	} else if at.Before(carried) {
		c.appendPhase(s)
	} else if !c.earlyAt.IsZero() {
		if from.After(c.earlyAt) {
			s.at = at.Add(-from.Sub(c.earlyAt) / 2)
		}
		c.appendPhase(s)
	}
	for id, v := range c.ups {
		if v.open && v.asked < number {
			v.open = false
			if v.askedAt.After(from) {
				c.bound(id, v.askedAt.Sub(from), false)
			}
		}
	}
}

// appendPhase appends phase s, dropping the oldest while creditFit newer
// ones still span the periodSpan numbers period reads: where each block
// is a phase (a block time far off, the case period corrects), creditFit
// phases spanned 7 numbers and period never took over from it.
func (c *headFetcher) appendPhase(s headSight) {
	c.phases = append(c.phases, s)
	for len(c.phases) > creditFit && s.number-c.phases[1].number >= periodSpan {
		c.phases = slices.Delete(c.phases, 0, 1)
	}
}

// cacheFed reports whether the cache's poll feeds the lane: it brought
// the top block or its parent. A cache that stalls or falls a block
// behind the vendors leaves the lane to the slot loop again; one that
// trails them by less than a block keeps it.
func (c *headFetcher) cacheFed() bool {
	return c.cachedTo > 0 && c.cachedTo+1 >= c.top()
}

// rewindFetcher drops the fetcher's sights above number (apply): the
// view's head after the pins moved down (a rewind, a chain restarted
// lower), or the window above it at the first pins, over a voter's head
// far ahead sighted before any (§19 U12). The blocks above it are not the
// chain's, and left as the top, every fetch answered below the target
// until the chain climbed past them. The phases start over, and the
// marks of blocks above it go: a read's (ReadAhead), whose by-number
// fetch asked a block the chain had not, and a trigger's (prove), which
// held off the new block of its number.
func (t *ChainTracker) rewindFetcher(number uint64) {
	c := &t.fetcher
	if c.top() <= number {
		return
	}
	c.sights = slices.DeleteFunc(c.sights, func(s headSight) bool { return s.number > number })
	c.phases, c.planned, c.cachedTo = nil, false, min(c.cachedTo, number)
	if n := len(c.sights); n > 0 {
		c.phases = []headSight{c.sights[n-1]}
	}
	c.ahead, c.aheadAt = 0, time.Time{}
	c.proven, c.provenBy, c.provenHeld, c.provedFor = 0, "", false, 0
	t.readAhead.Store(0)
	t.readAheadAt.Store(0)
}

// top is the highest number sighted, 0 before any.
func (c *headFetcher) top() uint64 {
	if len(c.sights) == 0 {
		return 0
	}
	return c.sights[len(c.sights)-1].number
}

// sightOf is when number was first sighted; zero when it is not among the
// recent sights.
func (c *headFetcher) sightOf(number uint64) time.Time {
	for _, s := range c.sights {
		if s.number == number {
			return s.at
		}
	}
	return time.Time{}
}

// voter is id's record, made on first use.
func (c *headFetcher) voter(id string) *fetchVoter {
	v := c.ups[id]
	if v == nil {
		v = &fetchVoter{}
		c.ups[id] = v
	}
	return v
}

// rttOf is id's round trip EMA, fetchUnknownRTT before a sample.
func (c *headFetcher) rttOf(id string) time.Duration {
	if v := c.ups[id]; v != nil && v.samples > 0 {
		return v.rtt
	}
	return fetchUnknownRTT
}

// sampleRTT folds one round trip of id into its EMAs.
func (c *headFetcher) sampleRTT(id string, rtt time.Duration) {
	v := c.voter(id)
	if v.samples == 0 {
		v.rtt, v.dev = rtt, rtt/4
	} else {
		d := rtt - v.rtt
		v.rtt += d / 8
		v.dev += (d.Abs() - v.dev) / 4
	}
	v.samples++
}

// bestRTT is the lowest round trip measured of cands, fetchUnknownRTT
// before any.
func (c *headFetcher) bestRTT(cands []fetchCandidate) time.Duration {
	best := time.Duration(0)
	for _, cand := range cands {
		if v := c.ups[cand.id]; v != nil && v.samples > 0 && (best == 0 || v.rtt < best) {
			best = v.rtt
		}
	}
	if best == 0 {
		return fetchUnknownRTT
	}
	return best
}

// hedgeAfter is how long a fetch to id may take before the fetcher sends
// the next: its round trip's 95th percentile plus the larger of its round
// trip and bt/10.
func (c *headFetcher) hedgeAfter(id string, bt time.Duration) time.Duration {
	rtt, dev := fetchUnknownRTT, fetchUnknownRTT/4
	if v := c.ups[id]; v != nil && v.samples > 0 {
		rtt, dev = v.rtt, v.dev
	}
	return rtt + 2*dev + max(rtt, bt/10)
}

// score is id's expected first sight after a fetch: its round trip plus
// its held wait.
func (c *headFetcher) score(id string) time.Duration {
	s := c.rttOf(id)
	if v := c.ups[id]; v != nil {
		s += v.heldWait()
	}
	return s
}

// byScore is cands without a fetch in flight, fastest first.
func (c *headFetcher) byScore(cands []fetchCandidate) []fetchCandidate {
	out := slices.DeleteFunc(slices.Clone(cands), func(cand fetchCandidate) bool { return c.busy(cand.id) })
	slices.SortStableFunc(out, func(a, b fetchCandidate) int { return cmp.Compare(c.score(a.id), c.score(b.id)) })
	return out
}

// busy reports whether a fetch of id is in flight: another Ask of it
// would only join that fetch.
func (c *headFetcher) busy(id string) bool {
	v := c.ups[id]
	return v != nil && v.out != nil
}

// window is how long after a slot's expected arrival its block still
// counts as on time: the retries' span, a quarter block, at least 4 round
// trips.
func (c *headFetcher) window(cands []fetchCandidate, bt time.Duration) time.Duration {
	return min(max(bt/4, 4*c.bestRTT(cands)), bt)
}

// fast reports whether blocks come faster than 4 round trips: no slot can
// be aimed at, so the loop polls once per max(2 RTT, bt) and push sources
// lead.
func (c *headFetcher) fast(cands []fetchCandidate, bt time.Duration) bool {
	return bt < 4*c.bestRTT(cands)
}

// expected is when target is expected to reach the probe's voter
// (spec §6.8): the top block's carried sight (carried), one period (on a
// slot chain one slot), and the lane's aim.
func (c *headFetcher) expected(bt time.Duration) time.Time {
	top := c.sights[len(c.sights)-1]
	next := c.period(bt)
	if slot, ok := slotOf(bt); ok && top.ts > 0 {
		next = slot
	}
	return c.carried(top, bt).Add(next + c.aim)
}

// carried is when the newest phase (saw) says block s first reached
// this instance: on a slot chain, the phase's sight plus the time between
// both headers' timestamps, since a slot's timestamp says when it began
// (a missed slot included); else plus a period per number. The chain's
// arrival phase, where in its slot each block comes, is a mint's: it
// holds the whole run (a whole-second grid minted 0-1 s into each
// second), so the aim is only a margin there too. Aimed from the slot's
// timestamp, the aim had to learn that phase a step per early probe:
// 0.9 s in, P20-zora-lag took 1.29 head fetches per block, 0.3 s in, 1.05.
func (c *headFetcher) carried(s headSight, bt time.Duration) time.Time {
	p := c.phases[len(c.phases)-1]
	if _, ok := slotOf(bt); ok && p.ts > 0 && s.ts >= p.ts {
		return p.at.Add(time.Duration(s.ts-p.ts) * time.Second)
	}
	return p.at.Add(time.Duration(s.number-p.number) * c.period(bt))
}

// periodSpan is how many numbers the phases span before period reads the
// time per block from them.
const periodSpan = 16

// period is the time per block from the oldest phase to the newest, once
// they span periodSpan numbers (a phase's 30 ms spread on P21 then errs
// at most 2 ms a block; over 4 it erred 4 ms), else bt. The block time
// estimate reads whole-second timestamps: on P21's 0.25 s blocks it went
// 357 ms cold, 233 ms at 24 s and 250 ms only after a minute; carried at
// 233 ms, a phase was 17 ms later each block, so every few blocks a probe
// came early, until an aim of 50 ms (P21 pod-4: 44 of the first 240
// probes early, 6.3% over the run).
func (c *headFetcher) period(bt time.Duration) time.Duration {
	first, last := c.phases[0], c.phases[len(c.phases)-1]
	if n := last.number - first.number; n >= periodSpan && last.at.After(first.at) {
		return last.at.Sub(first.at) / time.Duration(n)
	}
	return bt
}

// slotOf is the slot of a chain whose block time bt is 2 s or more
// within 1% of whole seconds, ok false on another: its headers'
// timestamps say when each slot began.
func slotOf(bt time.Duration) (time.Duration, bool) {
	slot := bt.Round(time.Second)
	return slot, slot >= 2*time.Second && (bt-slot).Abs() <= slot/100
}

// wake asks the tracker to run the fetcher again by at.
func (c *headFetcher) wake(at time.Time) {
	if c.nextAt.IsZero() || at.Before(c.nextAt) {
		c.nextAt = at
	}
}

// due is when the tracker must run the fetcher again: its next fetch, the
// hedge of the one in flight, or the end of an answered idle edge.
func (c *headFetcher) due() time.Time {
	if !c.edgeBy.IsZero() && (c.nextAt.IsZero() || c.edgeBy.Before(c.nextAt)) {
		return c.edgeBy
	}
	return c.nextAt
}

// fetchCandidate is one voter the fetcher may fetch: its
// statePollerInterval (0: none), the turns its operator pays for, and an
// explicit statePollerDebounce (0: none), its retries' gap (next).
type fetchCandidate struct {
	id                 string
	poller             common.EvmStatePoller
	interval, debounce time.Duration
}

// fetchCandidates are the lane's voters the fetcher may fetch now, in
// selection order: each with a poller and not backing off. The voter set
// already leaves out an upstream cordoned for another chain's identity.
func (t *ChainTracker) fetchCandidates() []fetchCandidate {
	n, ok := t.network.(interface {
		EvmAllUpstreams(context.Context) []common.Upstream
	})
	if !ok || len(t.voters.Voters) == 0 {
		return nil
	}
	var ups []common.Upstream
	t.callNetwork("fetch-upstreams", func() { ups = n.EvmAllUpstreams(t.ctx) })
	out := make([]fetchCandidate, 0, len(t.voters.Voters))
	for _, id := range t.voters.Voters {
		i := slices.IndexFunc(ups, func(u common.Upstream) bool { return u.Id() == id })
		if i < 0 {
			continue
		}
		eu, ok := ups[i].(common.EvmUpstream)
		if !ok {
			continue
		}
		if p := eu.EvmStatePoller(); p != nil && !p.IsObjectNull() && !p.HeadBackingOff() {
			cand := fetchCandidate{id: id, poller: p}
			if cfg := ups[i].Config(); cfg != nil && cfg.Evm != nil {
				cand.interval = cfg.Evm.StatePollerInterval.Duration()
				cand.debounce = cfg.Evm.StatePollerDebounce.Duration()
			}
			out = append(out, cand)
		}
	}
	return out
}

// headDemand reports whether the fetcher runs, and the fastest pace its
// demand needs heads at (0 every block): a read of latest within 2 W, or
// a tap that needs newHeads (demand). With none, only the upstreams'
// health polls fetch heads.
func (t *ChainTracker) headDemand(now time.Time) (pace time.Duration, ok bool) {
	if at := t.latestReadAt.Load(); at > 0 && now.Sub(time.Unix(0, at)) < t.readDemand() {
		return 0, true
	}
	return t.demand()
}

// HeadDemanded reports whether the lane has demand now, so its fetcher
// runs (headDemand).
func (t *ChainTracker) HeadDemanded() bool {
	_, ok := t.headDemand(time.Now())
	return ok
}

// readDemand is how long a read of latest keeps the fetcher running: 2 W.
func (t *ChainTracker) readDemand() time.Duration { return 2 * t.W() }

// runFetcher runs after every batch (spec §6.8): it ends a served idle
// edge, runs one still waiting (runEdge), sends the fetches a stuck view
// needs (catch_up, guarantee, holder) and the cold one, and else runs the
// slot loop while the lane has demand.
func (t *ChainTracker) runFetcher() {
	c := &t.fetcher
	defer t.publishCredit()
	now, bt := time.Now(), t.BlockTime()
	// Every fetch out is hedged at its time, whatever path sent it: a fix
	// or an edge fetch sent on a quiet lane was hedged only when another
	// message came, up to the Ask's timeout.
	defer func() {
		for _, v := range c.ups {
			if f := v.out; f != nil && !f.done {
				if at := f.sent.Add(c.hedgeAfter(f.id, bt)); at.After(now) {
					c.wake(at)
				}
			}
		}
	}()
	edge := t.edge.Load()
	if edge != nil && t.edgeOver(edge, now) {
		t.endEdge()
		edge = nil
	}
	c.nextAt = time.Time{}
	pace, demanded := t.headDemand(now)
	if !demanded && edge == nil {
		c.planned, c.held, c.turns = false, nil, nil
		return
	}
	cands := t.fetchCandidates()
	t.sendTurns(&c.held, cands, now, "vote")
	if edge != nil && c.edgeTo == 0 {
		t.runEdge(cands, now, bt)
		return
	}
	if c.fixOut(now, bt) {
		return
	}
	free := c.byScore(cands)
	if t.fixUp(free, now) != nil {
		return
	}
	if len(c.sights) == 0 {
		if len(free) == 0 {
			// Every voter busy or backing off: with no fetch out, nothing
			// else runs the fetcher once a backoff ends.
			c.wake(now.Add(max(bt/4, c.bestRTT(cands))))
			return
		}
		t.fire(free[0].id, now, "cold")
		return
	}
	if target := c.top() + 1; target != c.target || !c.planned {
		t.newSlot(cands, target, now, bt, pace)
	}
	t.sendTurns(&c.turns, cands, now, "rung")
	if !t.trigger(cands, now) {
		t.loop(cands, now, bt, pace)
	}
}

// edgeOver reports whether idle edge e is served: the view reached the
// head an edge fetch brought (edgeTo), or W passed since that answer;
// with none brought, the view moved past the head the read came to, or a
// fetch answered and each other one passed its hedge time, hedged.
func (t *ChainTracker) edgeOver(e *idleEdge, now time.Time) bool {
	c := &t.fetcher
	view := t.state.Load().viewHead()
	if c.edgeTo > 0 {
		return view != nil && view.number >= c.edgeTo || !now.Before(c.edgeBy)
	}
	if view != nil && view.number > e.from {
		return true
	}
	heard := false
	for _, f := range c.edge {
		switch {
		case f.done:
			heard = true
		case !f.hedged:
			return false
		}
	}
	return heard
}

// endEdge ends the idle edge: its reads take the view.
func (t *ChainTracker) endEdge() {
	c := &t.fetcher
	if e := t.edge.Swap(nil); e != nil {
		close(e.done)
	}
	c.edge, c.edgeTo, c.edgeBy = nil, 0, time.Time{}
}

// runEdge runs the idle edge until an answer above the view it came to
// (spec §6.8). A head fetch already out and not hedged (the paced loop's,
// a fix, a vote) brings a head as soon as one the edge would send: it
// waits on those.
// With none, it sends the fixes a stuck view needs (fixUp), else fetches
// q voters' heads: after an idle 2 W the answer jumps over blocks the
// pins lack, and q answers link it in one round trip. Each fetch
// unanswered past its hedge time is hedged once, to a voter the edge has
// not asked: hedged to any free voter, each answer of the same head sent
// the next at once, one fetch per round trip while another voter hung.
func (t *ChainTracker) runEdge(cands []fetchCandidate, now time.Time, bt time.Duration) {
	c := &t.fetcher
	if len(c.edge) == 0 {
		// A hedged fetch already has a successor, and a block's by-number
		// fetch brings no head: adopted, the edge waited on a hung fetch
		// and sent none, or ended on a null with no head fetched.
		for _, v := range c.ups {
			if v.out != nil && !v.out.hedged && v.out.number == 0 {
				c.edge = append(c.edge, v.out)
			}
		}
	}
	free := slices.DeleteFunc(c.byScore(cands), func(cand fetchCandidate) bool {
		return slices.ContainsFunc(c.edge, func(f *fetchAsk) bool { return f.id == cand.id })
	})
	if len(c.edge) == 0 {
		if sent := t.fixUp(free, now); sent != nil {
			c.edge = sent
			return
		}
		for _, cand := range free[:min(len(free), max(t.voters.Need, 1))] {
			if f := t.fire(cand.id, now, "edge"); f != nil {
				c.edge = append(c.edge, f)
			}
		}
		if len(c.edge) == 0 {
			// No voter to ask: the reads take the view.
			t.endEdge()
			return
		}
		return
	}
	for _, f := range c.edge {
		if f.done || f.hedged || now.Before(f.sent.Add(c.hedgeAfter(f.id, bt))) {
			continue
		}
		f.hedged = true
		var h *fetchAsk
		for h == nil && len(free) > 0 {
			h, free = t.fire(free[0].id, now, "edge"), free[1:]
		}
		if h == nil {
			// Nothing to hedge to: edgeOver decides on the next run.
			c.wake(now)
			continue
		}
		c.edge = append(c.edge, h)
	}
}

// fixOut reports whether a fetch off the loop (fix) is out before its
// hedge time: the loop waits on it; those past it are hedged. All of a
// round count: each answer moves one vote, so a round sent again when its
// first answer came fetched voters the answers still out would move.
func (c *headFetcher) fixOut(now time.Time, bt time.Duration) bool {
	out := false
	for _, v := range c.ups {
		switch f := v.out; {
		case f == nil || f.hedged || !f.fix():
		case now.Before(f.sent.Add(c.hedgeAfter(f.id, bt))):
			out = true
		default:
			f.hedged = true
		}
	}
	return out
}

// fixUp sends the fetches a view stuck below its votes needs (spec §6.8
// catch-up, guarantee, holder), all at once: each answer moves one vote.
// sent: those it sent; nil for none.
func (t *ChainTracker) fixUp(free []fetchCandidate, now time.Time) (sent []*fetchAsk) {
	for _, fix := range []struct {
		kind string
		ids  []fetchCandidate
	}{{"catch_up", t.staleVoters(free)}, {"guarantee", t.cappingVoter(free)}, {"holder", t.holderVoters(free)}} {
		for _, cand := range fix.ids {
			if f := t.fire(cand.id, now, fix.kind); f != nil {
				sent = append(sent, f)
			}
		}
		if sent != nil {
			return sent
		}
	}
	return nil
}

// newSlot lays the slot of target, the block after the top sight (spec
// §6.8). When it follows the previous target's sight, that sight moves
// the lane's aim once when a probe went: up 32·bt/400 if it answered
// early and the block came within the slot window (a missed slot or a
// late proposal moves none), else down bt/400, a 32nd of that: about one
// probe in 33 is early, as main's clock. The step sets how far past the
// early edge the aim rides, so how often a client's read sights the block
// before the probe goes: at bt/40 the probe went first on 90% of
// P20-zora-lag's blocks against main's 80%, 0.07 fetches a block more; at
// max(2 RTT, bt/40) P20's served latest was 30 ms older than main's. The
// aim stays within the slot window: an early probe whose block came past
// it moves none, so an aim past it only waits longer (a cold block time
// raised it to 230 ms on P21, which a 16th of the aim a block brought
// back down). The slot's sight sends the turns it left unsent as votes
// (vote). Then the new
// slot's due turns are laid (spec §6.8 turns): at most ceil(Σ min(1,
// bt/I)) voters due by the expected arrival, longest waiting first. On an
// aimed slot those within bt/4 of the fastest voter's score are its
// rungs, slowest first, a gap (max(2 RTT, bt/40)) apart, the last
// sighting target at the expected arrival (expected): that one is the
// probe, sent a round trip before; the rest go earlier, so an
// early block's sight costs no fetch over the turns. The other turns vote
// at target's sight. With no rung, the fastest voter is the probe, the
// voter that answered behind last slot excepted. After a pushed sight
// the slot's fetch is a hedge a quarter block past the next push's due
// time, on a cache-fed lane two blocks after the top sight; else on a
// fast chain it goes at max(2 RTT, bt) after the top sight. Push sources
// lead on fast chains too: at max(2 RTT, bt) a fetch went at each block's
// due time, before the push of any block a moment late.
func (t *ChainTracker) newSlot(cands []fetchCandidate, target uint64, now time.Time, bt, pace time.Duration) {
	c := &t.fetcher
	top := c.sights[len(c.sights)-1]
	moved := c.planned && target != c.target
	if moved && c.probe != nil {
		step, win := bt*32/400, c.window(cands, bt)
		switch {
		case !c.early:
			c.aim = max(min(c.aim, win)-step/32, -bt/4)
		case !top.from.After(c.slotAt.Add(win)):
			c.aim = min(c.aim+step, win)
		}
	}
	if moved && pace == 0 {
		t.vote(cands, now, bt)
	}
	c.target, c.planned, c.tries, c.misses, c.dueTo, c.turns = target, true, 0, 0, "", nil
	c.out, c.probe, c.again, c.aimed, c.early, c.earlyAt = nil, nil, nil, false, false, time.Time{}
	// The probe's voter is ranked with the voters whose fetch is out: the
	// sight that lays the slot is often the fastest voter's own answer,
	// whose fetch ends just after its observation. Ranked without it, a
	// third of P23's probes went to the second fastest, and another vendor
	// held each tip within W (P23-lone: no read met a lone tip). A voter
	// still busy at the probe's time yields it to the first free one (loop).
	order := slices.Clone(cands)
	slices.SortStableFunc(order, func(a, b fetchCandidate) int { return cmp.Compare(c.score(a.id), c.score(b.id)) })
	free := c.byScore(cands)
	if len(order) == 0 {
		c.slotAt, c.dueAt = now, now
		return
	}
	// A voter that answered behind another channel last slot yields the
	// probe for one slot.
	demoted := c.demoted
	if len(order) > 1 && order[0].id == demoted {
		order = order[1:]
	}
	c.demoted = ""
	id := order[0].id
	switch {
	case c.cacheFed():
		// The cache's poll brings each block before the vendors hold it: a
		// fetch only hedges a stalled cache, a block after it is due.
		c.slotAt = top.at.Add(2 * bt)
		c.dueAt = c.slotAt
	case top.pushed:
		c.slotAt = top.at.Add(bt + max(bt/4, 2*c.rttOf(id)))
		c.dueAt = c.slotAt
	case c.fast(cands, bt):
		c.slotAt = top.at.Add(max(2*c.bestRTT(cands), bt))
		c.dueAt = c.slotAt
	default:
		c.slotAt = c.expected(bt)
		c.dueAt, c.dueTo, c.aimed = c.slotAt.Add(-c.rttOf(id)), id, true
	}
	if pace > 0 {
		// A fetch the pace holds past its aim says nothing of when the
		// block came.
		if at := c.lastAsk.Add(pace); c.dueAt.Before(at) {
			c.dueAt, c.aimed = at, false
		}
		return
	}
	by := top.at.Add(bt)
	if c.aimed {
		by = c.slotAt
	}
	var due []fetchCandidate
	for _, cand := range free {
		if dueFor(cand, by) >= 0 {
			due = append(due, cand)
		}
	}
	slices.SortStableFunc(due, func(a, b fetchCandidate) int { return cmp.Compare(dueFor(b, by), dueFor(a, by)) })
	due = due[:min(len(due), int(math.Ceil(turnsPerBlock(cands, bt)-1e-9)))]
	var rungs []fetchCandidate
	for _, cand := range due {
		if c.aimed && cand.id != demoted && c.score(cand.id) <= c.score(id)+bt/4 {
			rungs = append(rungs, cand)
		} else {
			c.turns = append(c.turns, fetchTurn{id: cand.id})
		}
	}
	if !c.aimed || len(rungs) == 0 {
		return
	}
	slices.SortStableFunc(rungs, func(a, b fetchCandidate) int { return cmp.Compare(c.score(b.id), c.score(a.id)) })
	step, k := max(2*c.bestRTT(cands), bt/40), len(rungs)
	for j, cand := range rungs[:k-1] {
		c.turns = append(c.turns, fetchTurn{cand.id, c.slotAt.Add(-time.Duration(k-1-j)*step - c.rttOf(cand.id))})
	}
	probe := rungs[k-1].id
	c.turns = append(c.turns, fetchTurn{id: probe})
	c.dueAt, c.dueTo = c.slotAt.Add(-c.rttOf(probe)), probe
}

// turnsPerBlock is Σ min(1, bt/I) over cands: how many turns their
// statePollerIntervals pay for a block (spec §6.8 turns).
func turnsPerBlock(cands []fetchCandidate, bt time.Duration) float64 {
	var turns float64
	for _, cand := range cands {
		if cand.interval > 0 {
			turns += min(1, float64(bt)/float64(cand.interval))
		}
	}
	return turns
}

// dueFor is how long cand's turn has been due at at (spec §6.8 turns):
// the window of its next health poll, one interval up to its tick, has
// no local fetch yet, so a fetch then meets that poll's latest part;
// negative while not due, and for a voter with no poll.
func dueFor(cand fetchCandidate, at time.Time) time.Duration {
	next := cand.poller.NextPollAt()
	if cand.interval <= 0 || next.IsZero() {
		return -1
	}
	opened := next.Add(-cand.interval)
	if cand.poller.LatestAskAt().After(opened) {
		return -1
	}
	return at.Sub(opened)
}

// vote sends, at a new block's first sight, the slot's turns not sent
// (newSlot), and every other voter whose turn is due and whose poll
// ticks within 2 blocks, which would fetch the block then anyway; each
// to a voter not yet holding the block and with no fetch out (that fetch
// is its turn). They are hash votes on the new block, the turns their
// polls pay for, and give Firm its q holders; with no turn due, Firm
// waits for the next one or a poll. On a cache-fed lane each vote is
// held until its voter likely holds the block.
func (t *ChainTracker) vote(cands []fetchCandidate, now time.Time, bt time.Duration) {
	c := &t.fetcher
	// A held vote the new sight came before votes now, as at its own sight.
	held, turns := c.held, c.turns
	c.held, c.turns = nil, nil
	for _, h := range held {
		if !c.busy(h.id) && slices.ContainsFunc(cands, func(cand fetchCandidate) bool { return cand.id == h.id }) {
			t.fire(h.id, now, "vote")
		}
	}
	top := c.sights[len(c.sights)-1]
	for _, cand := range cands {
		turn := slices.ContainsFunc(turns, func(r fetchTurn) bool { return r.id == cand.id })
		if n := t.votes[cand.id]; c.busy(cand.id) || t.alive(n) && n.h.number >= c.top() ||
			!turn && (dueFor(cand, now) < 0 || cand.poller.NextPollAt().After(now.Add(2*bt))) {
			continue
		}
		// On a cache-fed lane the cache sights a block before the vendors
		// hold it: a vote at the sight answers the block before, whose hold
		// bound then reads a block, so the state lane's Latest (LikelyHeld)
		// trails a block. The vote waits until its voter likely holds the
		// block (heldWait), at most a block.
		if at := top.from.Add(min(c.voter(cand.id).heldWait(), bt)); c.cacheFed() && at.After(now) {
			c.held = append(c.held, fetchTurn{cand.id, at})
			c.wake(at)
			continue
		}
		t.fire(cand.id, now, "vote")
	}
}

// fetchTurn is a voter's turn the fetcher sends at at: a rung, a held
// vote; a turn with no time votes at the slot's sight (vote).
type fetchTurn struct {
	id string
	at time.Time
}

// sendTurns sends the turns of list whose time came as fetches of kind,
// each to a voter still a candidate with no fetch out (that fetch is its
// turn), and wakes the fetcher for the next.
func (t *ChainTracker) sendTurns(list *[]fetchTurn, cands []fetchCandidate, now time.Time, kind string) {
	c := &t.fetcher
	var next time.Time
	var send []string
	*list = slices.DeleteFunc(*list, func(r fetchTurn) bool {
		switch {
		case r.at.IsZero():
			return false
		case r.at.After(now):
			if next.IsZero() || r.at.Before(next) {
				next = r.at
			}
			return false
		}
		send = append(send, r.id)
		return true
	})
	for _, id := range send {
		if !c.busy(id) && slices.ContainsFunc(cands, func(cand fetchCandidate) bool { return cand.id == id }) {
			t.fire(id, now, kind)
		}
	}
	if !next.IsZero() {
		c.wake(next)
	}
}

// trigger is "fetch now for block n" (spec §6.8): a proof that target or
// a block above it exists (a by-hash answer above Latest, the cache's
// head) sends one fetch at once, unless a loop fetch is out, which brings
// it as soon: the proven block by number from the voter whose by-hash
// answer showed it, else that voter's head, else the fastest free
// voter's. Once per target, and once more, that voter's head, after its
// fetch by number brought no block (fetchAnswered). On a cache-fed lane
// only the by-number fetch goes: the cache's poll brings the block, and
// a head fetch at the cache's proof reached a vendor before it held the
// block (P21-avax: 0.13 proof fetches per block, main's clock sent none).
func (t *ChainTracker) trigger(cands []fetchCandidate, now time.Time) bool {
	c := &t.fetcher
	n, by, held := c.proven, c.provenBy, c.provenHeld
	if n < c.target || c.provedFor == c.target {
		c.proven, c.provenBy, c.provenHeld = 0, "", false
		return false
	}
	if c.out != nil {
		return false
	}
	c.proven, c.provenBy, c.provenHeld, c.provedFor = 0, "", false, c.target
	free := c.byScore(cands)
	var f *fetchAsk
	switch i := slices.IndexFunc(free, func(cand fetchCandidate) bool { return cand.id == by }); {
	case i >= 0 && held:
		f = t.fireBlock(by, "held", n, now)
	case c.cacheFed():
	case i >= 0:
		f = t.fire(by, now, "proof")
	case len(free) > 0:
		f = t.fire(free[0].id, now, "proof")
	}
	if f == nil {
		return false
	}
	c.out, c.tries, c.lastAsk, c.dueAt = f, c.tries+1, now, time.Time{}
	return true
}

// loop sends the slot's next fetch once it is due (spec §6.8): the probe
// at the expected arrival, then, while it answers below target, up to
// fetchRetries quick retries within the slot window, 1, 2 and 4 gaps
// after the last answer, the gap max(2 RTT, window/7), each to the next
// voter by score, no sooner than that voter's explicit
// statePollerDebounce after the last answer (#790); then the next slot,
// backing off ×2 up to W. A fast chain or paced demand retries nothing:
// its next fetch is a period or a slot on. A fetch unanswered past its
// hedge time sends the next now. While a read waits for target
// (ReadAhead) the first fetch of a slot that retries asks the read's
// block by number, at its time, and after a missed slot at most a block
// after the read raised the mark when no fetch went since: sent at once,
// before the block existed, it answered null and its retries came on top
// (P23: 1.36 head fetches per block, P23-slow 4.5; main's shared early
// fetch, at the predicted sight, 0.97 and 1.03). Before a miss the slot's
// own time stands: pulled to a block after the read, a pushed or
// cache-fed lane's hedge went before the push or the cache's poll it
// hedges.
func (t *ChainTracker) loop(cands []fetchCandidate, now time.Time, bt, pace time.Duration) {
	c := &t.fetcher
	if c.out != nil {
		if at := c.out.sent.Add(c.hedgeAfter(c.out.id, bt)); now.Before(at) {
			return
		}
		c.out.hedged, c.out, c.lastDone, c.dueAt = true, nil, now, now
	}
	if c.ahead >= c.target && t.readAheadStale(now) {
		c.ahead = 0
	}
	if c.dueAt.IsZero() {
		t.next(cands, now, bt, pace)
	}
	if c.ahead >= c.target && c.misses > 0 && c.lastAsk.Before(c.aheadAt) {
		if at := c.aheadAt.Add(bt); c.dueAt.After(at) {
			c.tries, c.misses, c.dueAt = 0, 0, at
		}
	}
	if now.Before(c.dueAt) {
		c.wake(c.dueAt)
		return
	}
	kind := "retry"
	switch {
	case c.tries == 0 && c.misses == 0:
		kind = "probe"
	case c.tries == 0:
		kind = "slot"
	}
	free := c.byScore(cands)
	id := c.dueTo
	c.dueTo = ""
	if !slices.ContainsFunc(free, func(cand fetchCandidate) bool { return cand.id == id }) {
		if len(free) == 0 {
			c.wake(now.Add(max(bt/4, c.bestRTT(cands))))
			return
		}
		id = free[c.tries%len(free)].id
	}
	var f *fetchAsk
	switch r := c.again; {
	case r != nil && r.number > 0:
		f = t.fireBlock(id, r.kind, r.number, now)
	case r != nil:
		f = t.fire(id, now, r.kind)
	case c.ahead >= c.target && c.tries == 0 && c.retries(cands, bt, pace):
		// The read's own block, once a slot: a node that reached it
		// answers it at once, where fetching the blocks between took a
		// slot each; the retries read the tag, which moves an unbound
		// counter too. A slot with no retries reads the tag: by number
		// alone, it never sighted the blocks below the read's.
		f = t.fireBlock(id, "ahead", c.ahead, now)
	default:
		f = t.fire(id, now, kind)
	}
	if f == nil {
		c.wake(now.Add(bt))
		return
	}
	if r := c.again; r != nil {
		// The repeat of a joined fetch keeps its kind and its role: a
		// proof's repeat is no early probe that moves the aim.
		f.again, c.again = true, nil
		if c.probe == r {
			c.probe = f
		}
	} else if kind == "probe" && c.aimed && f.ofTarget() {
		c.probe = f
	}
	c.out, c.tries, c.lastAsk, c.dueAt = f, c.tries+1, now, time.Time{}
}

// next lays the loop's next fetch after one answered below target, or
// went unanswered past its hedge time (loop). A cache-fed lane's fetch
// only hedges a stalled cache, whose poll brings the block: it retries
// nothing (P21-avax: hedges and their retries 9% early, main's clock 3%).
// A missed slot moves the slot a step on; a slot still past then is
// missed unfetched, and the slot moves on by whole steps to the first
// after now, so a halt costs one fetch per step. Moved a step per fetch,
// a slot laid from a top sighted hours before (demand back after an idle
// 2 W) caught up at one fetch per round trip: 19 a second per voter on a
// chain halted 12 h.
func (t *ChainTracker) next(cands []fetchCandidate, now time.Time, bt, pace time.Duration) {
	c := &t.fetcher
	rtt := c.bestRTT(cands)
	if c.fast(cands, bt) {
		c.misses++
		c.dueAt = c.lastAsk.Add(max(min(max(2*rtt, bt)<<min(c.misses-1, 16), t.W()), pace))
		return
	}
	win := c.window(cands, bt)
	if c.retries(cands, bt, pace) && c.tries <= fetchRetries {
		// The retry's voter, as loop picks it: its explicit debounce is
		// its gap's floor, as main's clock's tail rungs took it.
		gap, to := max(2*rtt, win/7)<<max(c.tries-1, 0), ""
		if free := c.byScore(cands); len(free) > 0 {
			cand := free[c.tries%len(free)]
			gap, to = max(gap, cand.debounce), cand.id
		}
		if at := c.lastDone.Add(gap); !at.After(c.slotAt.Add(win)) {
			c.dueAt, c.dueTo = at, to
			return
		}
	}
	c.misses++
	c.tries = 0
	step := min(bt<<min(c.misses-1, 16), t.W())
	c.slotAt = c.slotAt.Add(step)
	if late := now.Sub(c.slotAt); late > 0 {
		c.slotAt = c.slotAt.Add((late/step + 1) * step)
	}
	c.dueAt = c.slotAt.Add(-rtt)
	for _, at := range []time.Time{c.lastAsk.Add(pace), now} {
		if at.After(c.dueAt) {
			c.dueAt = at
		}
	}
}

// retries reports whether a slot fetch that answers below target is
// retried within the slot (next): never on a fast chain, under paced
// demand, on a cache-fed lane, or after a missed slot.
func (c *headFetcher) retries(cands []fetchCandidate, bt, pace time.Duration) bool {
	return !c.fast(cands, bt) && pace == 0 && !c.cacheFed() && c.misses <= 1
}

// fire sends the fetcher's fetch of kind to voter id: a hash Ask newer
// than the last answer taken from it and than the top sight, so neither a
// fetch already read nor one sent before the top block was seen meets it.
// It is id's turn in this slot (newSlot).
func (t *ChainTracker) fire(id string, now time.Time, kind string) *fetchAsk {
	c := &t.fetcher
	f := &fetchAsk{id: id, sent: now, top: c.top(), kind: kind}
	after := c.taken[id]
	if n := len(c.sights); n > 0 && c.sights[n-1].at.After(after) {
		after = c.sights[n-1].at
	}
	seq := c.seq
	if !t.askHead(id, common.HeadNeedHash, 0, after, common.AskFetcher, func(a common.HeadAnswer) { t.fetchAnswered(seq, f, a) }) {
		return nil
	}
	c.voter(id).out = f
	c.turns = slices.DeleteFunc(c.turns, func(r fetchTurn) bool { return r.id == id })
	return f
}

// fireBlock sends the fetcher's fetch of block number from voter id by
// number, whose header is id's held header (HeaderHeld); no head fetch.
func (t *ChainTracker) fireBlock(id, kind string, number uint64, now time.Time) *fetchAsk {
	c := &t.fetcher
	f := &fetchAsk{id: id, sent: now, top: c.top(), kind: kind, number: number}
	seq := c.seq
	if !t.fetchHeld(id, number, func(a common.HeadAnswer) { t.fetchAnswered(seq, f, a) }) {
		return nil
	}
	c.voter(id).out = f
	return f
}

// fetchAnswered takes the answer to fetch f on the tracker's goroutine,
// after the observation it carried, and counts it by f's kind and outcome.
// A loop fetch another fetch met at or below f's top says nothing of
// target (joined): it goes again at once to the same voter, once.
func (t *ChainTracker) fetchAnswered(seq uint64, f *fetchAsk, a common.HeadAnswer) {
	c := &t.fetcher
	if seq != c.seq {
		t.countFetch(f, a, "dropped")
		return
	}
	f.done = true
	loop := f == c.out
	if loop {
		c.out = nil
	}
	if v := c.ups[f.id]; v != nil && v.out == f {
		v.out = nil
	}
	now := time.Now()
	if !a.At.IsZero() && f.number == 0 {
		if a.At.After(c.taken[f.id]) {
			c.taken[f.id] = a.At
		}
		if a.Outcome == common.AskFetched && a.Err == nil {
			c.sampleRTT(f.id, now.Sub(a.At))
		}
	}
	sh, ok := a.Header.(SourceHeader)
	if e := t.edge.Load(); e != nil && c.edgeTo == 0 && a.Err == nil && ok && sh.h != nil && sh.h.number > e.from && sh.h.number <= c.top() && slices.Contains(c.edge, f) {
		// The edge waits for the view to reach what a fetch of it brought:
		// a jump over blocks the pins lack reaches it only once linked.
		// Taken against the view the read came to, not the view now: the
		// fetch's header can move the view before its answer comes. A head
		// more than the window above the pins is no sight (handleHeader):
		// one voter's far head (§19 U12) held every read for W.
		c.edgeTo, c.edgeBy = sh.h.number, now.Add(t.W())
	}
	if a.Err == nil && ok && sh.h != nil && !a.At.IsZero() && f.number == 0 {
		c.answered(f.id, sh.h.number, a.At)
	}
	current := f.top == c.top()
	outcome := "failed"
	switch {
	case f.number > 0 && errors.Is(a.Err, errHeldNotFound):
		outcome = "early"
	case a.Err != nil || !ok || sh.h == nil:
	case sh.h.number > f.top:
		outcome = "new"
	case a.Outcome != common.AskFetched && loop && current && !f.again:
		c.dueAt, c.dueTo, c.again, c.tries = now, f.id, f, c.tries-1
		t.countFetch(f, a, "early")
		return
	case !current:
		outcome = "behind"
		if f.slotted() {
			c.demoted = f.id
		}
	case f.slotted():
		outcome = "early"
	default:
		outcome = "same"
	}
	if current && outcome == "early" && (loop || f.kind == "rung") && f.ofTarget() && a.At.After(c.earlyAt) {
		c.earlyAt = a.At
	}
	if loop && current {
		c.lastDone = now
		c.early = c.early || f == c.probe && outcome == "early"
	}
	if f.kind == "held" && current {
		// The prover lacks the block by number yet (its block readers
		// trail its by-hash ones, or a preconfirmed block): its head takes
		// the proof at once (trigger), as main's clock's probe does. Left
		// to the loop's retry, a gap (71 ms on 2 s blocks) later, newHeads
		// trailed P23-band's receipt answers by p90 114 ms, main's 41 ms.
		c.proven, c.provenBy, c.provenHeld, c.provedFor = c.target, f.id, false, 0
	}
	t.countFetch(f, a, outcome)
}

// countFetch counts fetch f's answer by kind and outcome; an Ask another
// fetch met is joined: it fetched nothing.
func (t *ChainTracker) countFetch(f *fetchAsk, a common.HeadAnswer, outcome string) {
	if a.Outcome != common.AskFetched {
		outcome = "joined"
	}
	telemetry.CounterHandle(telemetry.MetricHeadFetchTotal, t.projectId(), t.networkLabel(), t.laneLabel(), f.kind, outcome).Inc()
}

// staleVoters are the voters fetched now because a counted vote stands
// above the pins off their tree (spec §6.8 catch-up): rule 4 weighs that
// jumped vote against the older votes on the pins, so the pins stay until
// those voters vote again. Each is a voter whose vote is on the pins and
// whose last answer taken was sent before that vote was sighted (a vote
// more than the window above the pins, no sight: its evidence time), as
// many as the jumped tree lacks to outvote the pins' tree; fastest first.
// Read from the votes now, it holds no mark a rewind or a voter's leaving
// leaves stale: a far head's latched sight hid every lower jump's.
func (t *ChainTracker) staleVoters(cands []fetchCandidate) []fetchCandidate {
	head := t.head()
	if head == nil {
		return nil
	}
	pinRoot := t.pinRoot()
	var ahead *node
	var by string
	for u, n := range t.votes {
		if t.counts(u) && t.alive(n) && n.h.number > head.number && t.rootOf(n) != pinRoot && (ahead == nil || n.h.number > ahead.h.number) {
			ahead, by = n, u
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
	seen := t.fetcher.sightOf(ahead.h.number)
	if seen.IsZero() {
		seen = t.voteAt[by]
	}
	var out []fetchCandidate
	for _, cand := range cands {
		n := t.votes[cand.id]
		if t.alive(n) && t.rootOf(n) == pinRoot && t.fetcher.taken[cand.id].Before(seen) {
			out = append(out, cand)
		}
	}
	return out[:min(len(out), lacks)]
}

// cappingVoter is a guarantee subset's voter fetched now because the
// guarantee cap holds the Head below the pinned head (spec §6.8): only
// that voter's newer head raises the cap. Each is fetched once per new
// pinned head.
func (t *ChainTracker) cappingVoter(cands []fetchCandidate) []fetchCandidate {
	head, g := t.head(), t.voters.Guarantee
	if head == nil || g <= 0 || head.number <= uint64(g) {
		return nil
	}
	seen := t.fetcher.sightOf(head.number)
	if seen.IsZero() {
		return nil
	}
	for _, cand := range cands {
		if slices.Contains(t.voters.Capping, cand.id) && t.fetcher.taken[cand.id].Before(seen) {
			return []fetchCandidate{cand}
		}
	}
	return nil
}

// holderVoters are the voters fetched now because the highest voted pin
// lacks holders: its header serves only at q counted votes (a mismatch,
// spec §6.5). Each is a voter whose vote is on the pins below that pin and
// whose last answer taken was sent before the pin was sighted, as many as
// the pin lacks; each is fetched once per such pin.
func (t *ChainTracker) holderVoters(cands []fetchCandidate) []fetchCandidate {
	s := t.state.Load()
	b := s.backing
	if b == nil || len(b.backs) == 0 {
		return nil
	}
	top := b.backs[len(b.backs)-1].i
	lacks := max(b.need, 1) - (len(b.backs) - b.atLeast(top))
	if b.served >= top || top >= len(b.pins) || lacks <= 0 {
		return nil
	}
	pin := b.pins[top]
	seen := t.fetcher.sightOf(pin.number)
	if seen.IsZero() {
		return nil
	}
	pinRoot := t.pinRoot()
	var out []fetchCandidate
	for _, cand := range cands {
		if len(out) == lacks {
			break
		}
		n := t.votes[cand.id]
		if t.alive(n) && t.rootOf(n) == pinRoot && n.h.number < pin.number && t.fetcher.taken[cand.id].Before(seen) {
			out = append(out, cand)
		}
	}
	return out
}

// LatestRead marks a read of the lane's latest (spec §6.8 demand): for
// 2 W after it the fetcher runs. The first read after that is the idle
// edge, which fetches heads at once; every tag read of that edge waits
// for the view to reach the fetched head, at most W or until ctx ends;
// with no pins yet nothing waits. A head number (number) never waits: it
// answers from the view at once, and the edge's fetch moves the view for
// the next read.
func (t *ChainTracker) LatestRead(ctx context.Context, number bool) {
	now := time.Now()
	prev := t.latestReadAt.Swap(now.UnixNano())
	edge := t.edge.Load()
	view := t.state.Load().viewHead()
	if edge == nil && (prev == 0 || now.Sub(time.Unix(0, prev)) >= t.readDemand()) {
		if pace, ok := t.demand(); !ok || pace > 0 {
			e := &idleEdge{done: make(chan struct{})}
			if view != nil {
				e.from = view.number
			}
			if t.edge.CompareAndSwap(nil, e) {
				t.mb.put(trackerMsg{kind: msgTick})
			}
			edge = t.edge.Load()
		}
	}
	if number || edge == nil || view == nil {
		return
	}
	w := time.NewTimer(t.W())
	defer w.Stop()
	select {
	case <-edge.done:
	case <-ctx.Done():
	case <-w.C:
	}
}

// idleEdge is the idle edge's wait (LatestRead): done is closed once it
// ends (endEdge); from is the view's head number as the read came, 0 for
// none.
type idleEdge struct {
	done chan struct{}
	from uint64
}

// MarkRead marks a read that needs the lane's view to move, a lane tap's
// or a by-hash answer's above it: the fetcher runs for 2 W after it,
// without the idle edge's wait.
func (t *ChainTracker) MarkRead() {
	if prev := t.latestReadAt.Swap(time.Now().UnixNano()); prev == 0 || time.Since(time.Unix(0, prev)) >= t.readDemand() {
		t.mb.put(trackerMsg{kind: msgTick})
	}
}

// ReadAhead takes a read that waits for block n above the view (spec
// §6.4 near future, band verdict, gate skip): it is the lane's demand, and
// while n is at or above the fetcher's target, the slot's first fetch asks
// n by number, at most a block after the read (loop). The mark holds W
// after the last read of its block or above (readAheadStale): a read
// below it waits for a block the loop reaches first, and its refresh kept
// a higher read's block, gone with its read, asked by number each slot.
func (t *ChainTracker) ReadAhead(n uint64) {
	t.MarkRead()
	now := time.Now().UnixNano()
	for {
		prev, at := t.readAhead.Load(), t.readAheadAt.Load()
		switch {
		case at != 0 && n < prev:
			return
		case at != 0 && n == prev:
			t.readAheadAt.Store(now)
			return
		}
		if t.readAhead.CompareAndSwap(prev, n) {
			break
		}
	}
	t.readAheadAt.Store(now)
	t.mb.put(trackerMsg{kind: msgCall, fn: func() {
		if c := &t.fetcher; n > c.top() && n > c.ahead {
			c.ahead, c.aheadAt = n, time.Now()
		}
	}})
}

// readAheadStale reports whether the read-ahead mark ended: W passed since
// the last read that waited above the view (ReadAhead). A read waits at
// most W, so an older mark is no read's.
func (t *ChainTracker) readAheadStale(now time.Time) bool {
	at := t.readAheadAt.Load()
	if at != 0 && now.Sub(time.Unix(0, at)) < t.W() {
		return false
	}
	t.readAhead.Store(0)
	return t.readAheadAt.CompareAndSwap(at, 0)
}

// Proven takes a by-hash answer that showed block n above the view (spec
// §6.4 by-hash answer): it is the lane's demand from now on, and the
// fetcher's trigger for n (prove): voter by is the upstream that answered,
// held, or for a cache answer (held false) the cache's own voter or a
// voter whose counter holds n.
func (t *ChainTracker) Proven(n uint64, held bool, by string) {
	t.latestReadAt.Store(time.Now().UnixNano())
	t.prove(n, held, by)
}

// Sighted takes the cache's head reaching block n where no lane voter is
// the cache's own upstream (spec §6.8 cache head): the fetcher's trigger
// for n. It adds no demand.
func (t *ChainTracker) Sighted(n uint64) {
	t.prove(n, false, "")
}

// prove records that block n exists, shown by voter by (held: by its own
// by-hash answer).
func (t *ChainTracker) prove(n uint64, held bool, by string) {
	t.mb.put(trackerMsg{kind: msgCall, fn: func() {
		if c := &t.fetcher; n > c.top() && n > c.proven {
			c.proven, c.provenBy, c.provenHeld = n, by, held
		}
	}})
}
