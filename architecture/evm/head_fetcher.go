package evm

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/telemetry"
)

// fetchUnknownRTT stands in for a voter's round trip before the loop
// measured one.
const fetchUnknownRTT = 150 * time.Millisecond

// headFetcher is a lane's head loop (spec §6.8): while the lane has demand
// it ticks every period and, unless the top sight moved within the period,
// fetches latest from the next eligible voter in a fixed rotation. Every
// answer is an observation of its voter, through intake like any other.
// Only the tracker's goroutine touches it.
type headFetcher struct {
	// sights are the first local sights of the newest numbers, ascending.
	sights []headSight
	ups    map[string]*fetchVoter
	// proofAt is, per voter, the send of its last proof fetch; proved the
	// highest block a proof fetch went for (prove).
	proofAt map[string]time.Time
	proved  uint64
	// cached is whether the cache's poll brought a block since reset.
	cached bool
	// fetchedAt is the send of the newest answer that moved a voter's vote,
	// or answered a fetch of the loop (answered): a tick within P of it
	// fetches nothing, and the next goes P after it.
	fetchedAt time.Time
	// missAt is the send of the newest answer, any voter's, at the top
	// sight: the next sight's lower edge (low).
	missAt time.Time
	// nextAt is the loop's next tick; holdAt its next hold sample (holdSamples);
	// rot the rotation's next voter; halt the gap a halt backed the ticks
	// off to, 0 while blocks come; pace the demand's pace at the last tick;
	// tokens the fetch budget's tokens at tokensAt, its last spend (budget).
	nextAt   time.Time
	holdAt   time.Time
	tokensAt time.Time
	tokens   float64
	rot      int
	halt     time.Duration
	pace     time.Duration
}

// fetchBudget is how many fetches the loop sends per block time at most
// (spec §6.8 budget); fetchBurst how many at once, paid by blocks that
// took fewer: the aim's probe goes only with 3 left by its retry's time
// (aimed), and at a burst of 3 it went with too few blocks on 2 s chains,
// and the vendors' own polls rose 0.35 a block (P20-asym).
const (
	fetchBudget = 2
	fetchBurst  = 4
)

// budget is the loop's fetch tokens at t, no earlier than its last spend:
// its tokens then plus fetchBudget each block time bt, at most fetchBurst.
// Kept as tokens, not as when the budget is whole again: a block time that
// fell (a cold seed, a pause's first sample) kept the old one's debt, and
// the loop froze up to 40 s (review round 6).
func (c *headFetcher) budget(t time.Time, bt time.Duration) float64 {
	if c.tokensAt.IsZero() {
		return fetchBurst
	}
	return min(c.tokens+float64(t.Sub(c.tokensAt))*fetchBudget/float64(bt), fetchBurst)
}

// budgetWait is how long a fetch the loop starts on its own (a tick, a
// hold sample) waits for the budget at now: 0 while a token is left.
func (c *headFetcher) budgetWait(now time.Time, bt time.Duration) time.Duration {
	if b := c.budget(now, bt); b < 1 {
		return time.Duration((1 - b) * float64(bt) / fetchBudget)
	}
	return 0
}

// spend takes a token of the budget for a fetch sent at now: a tick's or
// hold sample's, and a proof's or fresh read's while one is left (those
// never wait for one).
func (c *headFetcher) spend(now time.Time, bt time.Duration) {
	c.tokens, c.tokensAt = max(c.budget(now, bt)-1, 0), now
}

// fetchAsk is one fetch the loop sent: to voter id at sent, when top was
// the top sight; kind labels erpc_head_fetch_total; hold marks a hold
// sample (holdSamples).
type fetchAsk struct {
	id   string
	sent time.Time
	top  uint64
	kind string
	hold bool
}

func (c *headFetcher) reset() {
	*c = headFetcher{ups: make(map[string]*fetchVoter), proofAt: make(map[string]time.Time)}
}

// saw records the first local sight of number at at, its evidence taken
// at from, come via. Each open fetch answer below number is decided
// (answered).
func (c *headFetcher) saw(number uint64, at, from time.Time, via HeaderKind) {
	if via == HeaderCached && !c.cached {
		// The cache sights blocks before any vendor holds them: a bound
		// taken against a vendor's own first sight reads its lag as 0. Once
		// only: cleared again each time the cache took the lead back after
		// a poll that missed a block, a vendor's bounds restarted from the
		// one taken next, a late tick's 0.97 s, its held wait for blocks
		// on (§19 P21-celo: 17 clears in 5 minutes, eth_call p90 428 ms).
		c.cached = true
		for _, v := range c.ups {
			v.bounds = nil
		}
	}
	if number <= c.top() {
		return
	}
	s := headSight{number: number, at: at, from: from, pushed: via.pushed()}
	// Only a miss since the previous sight's evidence bounds this block:
	// an older one bounded the block before, and projected as this one's
	// it put the aim up to 1.3 s early (§19 P20-asym-slow).
	var prev time.Time
	if n := len(c.sights); n > 0 {
		prev = c.sights[n-1].from
	}
	if !s.pushed && c.missAt.Before(from) && c.missAt.After(prev) {
		s.low = c.missAt
	}
	c.sights = appendSight(c.sights, s)
	if c.halt > 0 {
		// A new block ends the halt's back-off: the next tick goes now.
		c.halt, c.nextAt = 0, time.Time{}
	}
	for id, v := range c.ups {
		if v.open && v.asked < number {
			v.open = false
			if v.askedAt.After(from) {
				c.bound(id, number, v.askedAt.Sub(from), false)
			}
		}
	}
}

// rewindFetcher drops the sights above number (apply): the view's head
// after the pins moved down (a rewind, a chain restarted lower), or the
// window above it at the first pins, over a voter's head far ahead
// sighted before any (§19 U12). The blocks above it are not the chain's:
// left as sights, they stood as the highest a voter likely holds
// (LikelyHeld) and no lower block was sighted again, so the hold bounds
// stalled until the chain climbed past them.
func (t *ChainTracker) rewindFetcher(number uint64) {
	c := &t.fetcher
	c.proved = min(c.proved, number)
	if c.top() <= number {
		return
	}
	c.sights = slices.DeleteFunc(c.sights, func(s headSight) bool { return s.number > number })
}

// top is the highest number sighted, 0 before any.
func (c *headFetcher) top() uint64 {
	if len(c.sights) == 0 {
		return 0
	}
	return c.sights[len(c.sights)-1].number
}

// sight is number's first sight; false when it is not among the recent
// sights.
func (c *headFetcher) sight(number uint64) (headSight, bool) {
	i := slices.IndexFunc(c.sights, func(s headSight) bool { return s.number == number })
	if i < 0 {
		return headSight{}, false
	}
	return c.sights[i], true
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

// sampleRTT folds one round trip of id into its EMA.
func (c *headFetcher) sampleRTT(id string, rtt time.Duration) {
	v := c.voter(id)
	if v.samples == 0 {
		v.rtt = rtt
	} else {
		v.rtt += (rtt - v.rtt) / 8
	}
	v.samples++
}

// bestRTT is the lowest round trip measured of cands, fetchUnknownRTT
// before any: a removed, cordoned or backing-off voter's kept the period
// below every candidate's (review round 4).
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

// period is the loop's tick over cands: a third of a block where that
// spans 4 best round trips, so an aimed miss and its retry half a period
// on lie 2 round trips apart (aim); else max(bt/2, bestRTT), unaimed.
// Aimed on 250 ms blocks 30 ms away, more latest reads sent as the tag
// found a block below the view's and took a second call: their p90 61-62
// ms in 5 of 8 runs, main's 32-33 (§19 P20-flash).
func (c *headFetcher) period(bt time.Duration, cands []fetchCandidate) time.Duration {
	rtt := c.bestRTT(cands)
	if p := bt / 3; p >= 4*rtt {
		return p
	}
	return max(bt/2, rtt)
}

// topAt is when the top sight came, zero before any.
func (c *headFetcher) topAt() time.Time {
	if n := len(c.sights); n > 0 {
		return c.sights[n-1].at
	}
	return time.Time{}
}

// quiet is how old the top sight must be before a tick fetches: the
// period p after a fetched one; after a pushed one (a push, the cache's
// poll) until the next push is overdue, bt + max(bt/4, 2 bestRTT): pushes
// lead, the loop fills only their silence.
func (c *headFetcher) quiet(p, bt time.Duration, cands []fetchCandidate) time.Duration {
	if n := len(c.sights); n > 0 && c.sights[n-1].pushed {
		return bt + max(bt/4, 2*c.bestRTT(cands))
	}
	return p
}

// fetchDue is when the tracker must run the loop again: its next tick, its
// next hold sample (holdSamples), or the end of a fresh read's W, the soonest.
func (t *ChainTracker) fetchDue() time.Time {
	at := t.fetcher.nextAt
	soon := func(d time.Time) {
		if !d.IsZero() && (at.IsZero() || d.Before(at)) {
			at = d
		}
	}
	soon(t.fetcher.holdAt)
	if fr := t.fresh.Load(); fr != nil {
		soon(fr.by)
	}
	return at
}

// fetchCandidate is one voter the loop may fetch, its poller, its
// explicit statePollerDebounce (0: none) and its health poll's interval.
type fetchCandidate struct {
	id       string
	poller   common.EvmStatePoller
	debounce time.Duration
	interval time.Duration
}

// fetchCandidates are the lane's voters the loop may fetch now, sorted by
// id: each with a poller neither backing off nor given up on latest
// (HeadBackingOff). The voter set already leaves out an upstream cordoned
// for another chain's identity. The record of an upstream the network no
// longer has goes once no fetch of it is out: its hold waits stood as
// gauge series for good (review round 4).
func (t *ChainTracker) fetchCandidates() []fetchCandidate {
	n, ok := t.network.(interface {
		EvmAllUpstreams(context.Context) []common.Upstream
	})
	if !ok || len(t.voters.Voters) == 0 {
		return nil
	}
	var ups []common.Upstream
	t.callNetwork("fetch-upstreams", func() { ups = n.EvmAllUpstreams(t.ctx) })
	c := &t.fetcher
	for id, v := range c.ups {
		if v.out == nil && !slices.ContainsFunc(ups, func(u common.Upstream) bool { return u.Id() == id }) {
			delete(c.ups, id)
			delete(c.proofAt, id)
		}
	}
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
				cand.debounce = cfg.Evm.StatePollerDebounce.Duration()
				cand.interval = cfg.Evm.StatePollerInterval.Duration()
			}
			out = append(out, cand)
		}
	}
	slices.SortFunc(out, func(a, b fetchCandidate) int { return cmp.Compare(a.id, b.id) })
	return out
}

// eligible reports whether the loop may fetch cand now: no fetch of the
// loop's out to it, and its explicit statePollerDebounce passed since its
// last fetch of latest, any caller's (#790): a health poll's, a client
// read's or another lane's too.
func (c *headFetcher) eligible(cand fetchCandidate, now time.Time) bool {
	if v := c.ups[cand.id]; v != nil && v.out != nil {
		return false
	}
	return cand.debounce <= 0 || !now.Before(cand.poller.LatestAskAt().Add(cand.debounce))
}

// next is the rotation's next eligible voter of cands; false with none.
// Picking the voter whose health poll fell due first starved the others
// for a long interval's span where intervals differed, or were 0 (review
// round 3); the polls' own pace leaves them to the loop (LoopRuns).
func (c *headFetcher) next(cands []fetchCandidate, now time.Time) (fetchCandidate, bool) {
	for i := range cands {
		j := (c.rot + i) % len(cands)
		if c.eligible(cands[j], now) {
			c.rot = j + 1
			return cands[j], true
		}
	}
	return fetchCandidate{}, false
}

// headDemand reports whether the loop runs, and the fastest pace its
// demand needs heads at (0 every block): a fresh read, a read of latest
// within 2 W, or a tap that needs newHeads (demand). With none, only the
// upstreams' health polls fetch heads.
func (t *ChainTracker) headDemand(now time.Time) (pace time.Duration, ok bool) {
	if t.fresh.Load() != nil {
		return 0, true
	}
	if at := t.latestReadAt.Load(); at > 0 && now.Sub(time.Unix(0, at)) < t.readDemand() {
		return 0, true
	}
	return t.demand()
}

// HeadDemanded reports whether the lane has demand now, so its loop runs
// (headDemand).
func (t *ChainTracker) HeadDemanded() bool {
	_, ok := t.headDemand(time.Now())
	return ok
}

// readDemand is how long a read of latest keeps the loop running: 2 W.
func (t *ChainTracker) readDemand() time.Duration { return 2 * t.W() }

// runFetcher runs after every batch (spec §6.8): it runs the fresh read
// (runFresh) and, while the lane has demand, its hold samples (holdSamples);
// then, while the tick is due, ticks:
// the next tick a period on (the pace, when paced demand alone is
// slower; on a halt, the top sight older than two periods and 2 bt, a gap
// doubled each tick, at most W). Demand that tightens, or a period that
// shrinks, brings the next tick in. While the view is held below the top
// sight (viewHeld), the tick fetches a lagging voter, whatever the top
// sight's age: only those voters' newer heads move the view. On a lane no
// push leads, with unpaced demand and no halt, the ticks go around the
// next block's likely arrival (aim, aimed) until a period past it. Else
// it fetches the next eligible voter (next) unless the top sight is too
// young (quiet) or an answer that moved a vote, or the loop's own, was
// sent within the period (fetchedAt): that answer is the tick's sample,
// and the next tick goes a period after it. A tick is the loop's only
// periodic fetch; one due with the budget spent (budgetWait) waits for
// its next token. A tick that fetches with unpaced demand and no halt
// notes to each candidate's health poll that the loop rotates over it
// (LoopRuns), for three periods: a loop that stops fetching (a halt,
// pushes, a paced follow, others' fetches as its samples) holds no poll
// back.
func (t *ChainTracker) runFetcher() {
	c := &t.fetcher
	defer t.publishCredit()
	now := time.Now()
	sent := t.runFresh(now)
	pace, demanded := t.headDemand(now)
	if !demanded {
		// A read marked between the look and the store saw the loop
		// running and sent no tick: a second look after it catches that
		// read (review round 3: the loop stayed stopped under reads).
		t.loopRuns.Store(false)
		if pace, demanded = t.headDemand(time.Now()); !demanded {
			c.nextAt, c.holdAt, c.pace = time.Time{}, time.Time{}, 0
			return
		}
	}
	t.loopRuns.Store(true)
	if pace < c.pace && !sent {
		c.nextAt, c.halt = time.Time{}, 0
	}
	c.pace = pace
	bt := t.BlockTime()
	cands := t.fetchCandidates()
	p := max(c.period(bt, cands), pace)
	t.holdSamples(cands, bt, now)
	if c.nextAt.After(now.Add(max(p, c.halt))) {
		c.nextAt = time.Time{}
	}
	if now.Before(c.nextAt) {
		return
	}
	if w := c.budgetWait(now, bt); w > 0 {
		c.nextAt = now.Add(w)
		return
	}
	n := len(c.sights)
	if n > 0 && now.Sub(c.sights[n-1].at) > 2*max(bt, p) {
		c.halt = min(max(2*c.halt, 2*p), t.W())
	} else {
		c.halt = 0
	}
	c.nextAt = now.Add(max(p, c.halt))
	if t.viewHeld() {
		if cand, ok := t.lagging(cands, now); ok {
			t.fire(cand.id, now, "tick")
			return
		}
	}
	var cand fetchCandidate
	var ok bool
	if a, aimed := c.aim(p, bt); aimed && pace == 0 && c.halt == 0 && now.Before(a.Add(p)) {
		cand, ok = c.aimed(cands, a, p, bt, now)
	} else {
		if n > 0 && now.Sub(c.sights[n-1].at) < c.quiet(p, bt, cands) {
			return
		}
		if now.Sub(c.fetchedAt) < p {
			if c.halt == 0 {
				c.nextAt = c.fetchedAt.Add(p)
			}
			return
		}
		cand, ok = c.next(cands, now)
	}
	if ok && t.fire(cand.id, now, "tick") != nil && pace == 0 && c.halt == 0 {
		for _, cand := range cands {
			if ep, ok := cand.poller.(*EvmStatePoller); ok {
				ep.LoopRuns(t.groupKey, time.Duration(len(cands))*p, now.Add(3*p))
			}
		}
	}
}

// aimSights is how many of the newest sights the aim projects: few, so a
// block time a little off moves no aim for long.
const aimSights = 4

// aim is when a tick fetches the block above the top sight, on a lane no
// push leads whose period p is a third of a block (period): a quarter
// period past the latest lower edge (low) of the newest aimSights sights,
// each projected a block time per number, at most the top sight's
// evidence a block on. A sight whose block came after its projection
// moves the aim on, by what the answer without it showed; one a late tick
// brought, or a probe skipped for the budget, has no edge and moves
// nothing: with the top sight's edge alone, those blocks went unaimed,
// and P20-asym-slow's sights came 0.2 s later and its polls fetched 0.2 a
// block more. A later sight evidenced before an edge's projection of it
// (a poll, a proof or a read found that block: no probe goes so early)
// shows that edge late: it and older ones project nothing, else one late
// block held the next 4 aims late (review round 6). Refuted at the
// projected aim instead, each block a probe found dropped every edge, as
// with the top sight's alone. False while pushes lead, with a period over
// a third of a block, with no lower edge, or while two neighbours of the
// newest aimSights sights came off their block times apart by over half a
// block: their arrivals, each within (low, evidence], cannot lie a block
// time per number apart (an irregular chain, a block time a pause left
// long). There each aim held every tick until its probe, up to 4 s on
// 7 s blocks 2-12 s apart, the whole inflated block time after a pause,
// and the plain ticks find blocks sooner (review round 8).
func (c *headFetcher) aim(p, bt time.Duration) (time.Time, bool) {
	n := len(c.sights)
	if n == 0 || 3*p > bt || c.pushLed() {
		return time.Time{}, false
	}
	for i := max(n-aimSights, 0) + 1; i < n; i++ {
		s, l := c.sights[i-1], c.sights[i]
		gap := time.Duration(l.number-s.number) * bt
		if !l.low.IsZero() && l.low.Sub(s.from) > gap+bt/2 || !s.low.IsZero() && l.from.Sub(s.low) < gap-bt/2 {
			return time.Time{}, false
		}
	}
	top := c.sights[n-1]
	edge := func(s headSight, number uint64) time.Time {
		return s.low.Add(time.Duration(number-s.number) * bt)
	}
	var low time.Time
	for i := n - 1; i >= max(n-aimSights, 0); i-- {
		s := c.sights[i]
		if s.low.IsZero() {
			continue
		}
		if slices.ContainsFunc(c.sights[i+1:], func(l headSight) bool { return l.from.Before(edge(s, l.number)) }) {
			break
		}
		if e := edge(s, top.number+1); e.After(low) {
			low = e
		}
	}
	if low.IsZero() {
		return time.Time{}, false
	}
	if a := low.Add(p / 4); a.Before(top.from.Add(bt)) {
		return a, true
	}
	return top.from.Add(bt), true
}

// aimed is the voter a tick fetches around aim a (spec §6.8 aim): none
// before the probe, a quarter period before a; at the probe, while the
// budget keeps the probe, the aim and a retry their tokens by the retry's
// time, half a period past a, the rotation's next voter, which
// corroborates the top sight and finds a block come early; from a the
// fastest, and a retry half a period after the loop's last fetch while
// the block has not come and one fits before a period past a; then the
// ticks go as anywhere, a period after it. Ticks phased off their own
// times found each block up to P late (§19 P20-asym-slow: sight delay 597
// ms, main's 326). A probe with the budget short took the token of a
// miss's retry, which then waited up to half a block (§19 P21); one only
// on a whole budget went with 0.6 of the blocks, and the voters' own
// polls added 0.35 a block (P20-asym).
func (c *headFetcher) aimed(cands []fetchCandidate, a time.Time, p, bt time.Duration, now time.Time) (fetchCandidate, bool) {
	probe, last := a.Add(-p/4), c.lastSent()
	switch {
	case now.Before(probe):
		if probe.Before(c.nextAt) {
			c.nextAt = probe
		}
		return fetchCandidate{}, false
	case now.Before(a):
		c.nextAt = a
		if last.Before(probe) && c.budget(a.Add(p/2), bt) >= 3 {
			return c.next(cands, now)
		}
		return fetchCandidate{}, false
	}
	from := now
	if !last.Before(a) && now.Sub(last) < p/2 {
		from = last
	}
	if c.nextAt = from.Add(p / 2); !c.nextAt.Before(a.Add(p)) {
		c.nextAt = from.Add(p)
	}
	if from != now {
		return fetchCandidate{}, false
	}
	return c.fastest(cands, now)
}

// lastSent is the send of the loop's newest fetch, out or answered, or of
// the newest answer that moved a vote (fetchedAt).
func (c *headFetcher) lastSent() time.Time {
	last := c.fetchedAt
	for _, v := range c.ups {
		if v.out != nil && v.out.sent.After(last) {
			last = v.out.sent
		}
	}
	return last
}

// fastest is the eligible voter of cands with the lowest round trip
// measured that does not lag (lags), the rotation's next while none is: a
// fast voter blocks behind took every aimed fetch and retry, and found no
// block (review round 5); one only not fetched since another voter found
// the top sight is no laggard, and was left out for good (review round 6).
func (c *headFetcher) fastest(cands []fetchCandidate, now time.Time) (fetchCandidate, bool) {
	best := -1
	for i, cand := range cands {
		if v := c.ups[cand.id]; v != nil && v.samples > 0 && !c.lags(v) && c.eligible(cand, now) && (best < 0 || v.rtt < c.ups[cands[best].id].rtt) {
			best = i
		}
	}
	if best < 0 {
		return c.next(cands, now)
	}
	return cands[best], true
}

// lags reports whether v's last answer (lastAt) lacked a block sighted
// before it was sent: one that failed or named no block of the lane's
// (near) shows it lacked every block sighted before, else a fast voter
// that went bad took every aimed fetch and retry (review round 7).
func (c *headFetcher) lags(v *fetchVoter) bool {
	at := v.lastAt()
	return slices.ContainsFunc(c.sights, func(s headSight) bool { return s.number > v.asked && s.from.Before(at) })
}

// pushLed reports whether pushes or the cache lead the lane: one of its
// recent sights came pushed. A top sight a proof or a poll brought first
// leaves them leading: read off the top sight alone, the lane flipped
// each such block (§19 P21-avax: proofs brought 0.16 a block).
func (c *headFetcher) pushLed() bool {
	return slices.ContainsFunc(c.sights, func(s headSight) bool { return s.pushed })
}

// holdSamples sends the lane's hold samples while pushes or the cache
// lead (pushLed): each eligible voter whose health poll falls due within
// a block is fetched at its hold time instead, the top sight's evidence
// plus its hold turn (holdTurn); one with no hold bounds yet (the cache's
// first poll cleared them, or it joined since) at the top sight's
// evidence. The fetch meets the poll's latest part
// (pollPass takes any local fetch within its interval), so it sends no
// fetch the poll would not: none where the poll fetches nothing (an
// interval of 0, a live push source's within an interval of its last
// push: pushMeets) or every block anyway (an interval within bt), none
// within an interval less a block of the voter's last fetch, so a push
// source and an unbounded voter take no sample per block (review rounds
// 5, 6). Each sample goes within the block before the poll's turn, and
// the poll's next turn is an interval after it: the voter's fetches come
// up to a block more often than its interval (review round 8; §19
// P21-avax: 1.07 a block, polls included, against 1.0 at the interval).
// Sent where the voter's hold most likely turns, its answer bounds that
// hold tightly, held or not. Polls at their own phase found blocks held
// 0.6-1 s after their sights, and the state lane's Latest waited out
// those bounds (§19 P21-avax: 2 blocks below the top sight in 14% of
// reads, main 1.5%): main's held votes. A sample due with the budget
// spent waits for its next token; one sent over a block past the top
// sight's evidence (the budget's delay) still meets the poll but bounds
// no hold: a held bound of seconds kept a vendor out of LikelyHeld for 8
// polls, and dropped, the polls it met fetched 0.2 a block more
// (P20-asym-slow). One the budget delayed within that block bounds the
// hold loosely, yet on the side LikelyHeld waits out: dropped, as one
// within an eighth of a block of its hold time alone, the state lane
// pinned eth_call to a block a vendor lacked (§19 P21-avax: 3 failed
// reads, main 0; review round 8). holdAt is the next hold time not
// reached yet, zero for none.
func (t *ChainTracker) holdSamples(cands []fetchCandidate, bt time.Duration, now time.Time) {
	c := &t.fetcher
	c.holdAt = time.Time{}
	if !c.pushLed() {
		return
	}
	from := c.sights[len(c.sights)-1].from
	for _, cand := range cands {
		v := c.ups[cand.id]
		if cand.interval <= bt || v != nil && now.Sub(v.pushedAt) < cand.interval {
			continue
		}
		at := from
		if v != nil && len(v.bounds) > 0 {
			at = from.Add(v.holdTurn(bt))
		}
		if seen := cand.poller.LatestAskAt(); !seen.Before(from) || at.Before(seen.Add(cand.interval-bt)) {
			continue
		}
		if !at.After(now) {
			if !c.eligible(cand, now) {
				continue
			}
			w := c.budgetWait(now, bt)
			if w == 0 {
				if f := t.fire(cand.id, now, "tick"); f != nil {
					f.hold = !now.After(from.Add(bt))
				}
				continue
			}
			at = now.Add(w)
		}
		if c.holdAt.IsZero() || at.Before(c.holdAt) {
			c.holdAt = at
		}
	}
}

// viewHeld reports whether the view's Head stands below the top sight
// while no vote walks: a guarantee cap, a header that serves only at q
// counted votes, a disputed pin or a jumped tree that needs more votes
// (rule 4) holds it there until other voters' newer heads come. Pushes
// bring only the top: main's catch-up, guarantee and holder fetches
// brought the rest each block.
func (t *ChainTracker) viewHeld() bool {
	top := t.fetcher.top()
	if top == 0 || t.head() == nil || t.anyWalking(t.pending) {
		return false
	}
	view := t.state.Load().viewHead()
	return view == nil || view.number < top
}

// lagging is the rotation's next voter of cands a tick fetches while the
// view is held (viewHeld): eligible, its vote below the top sight; false
// with none. Lowest vote first, each voter once per top sight, and a new
// top sight due at once fetched a push source a few ms before its own
// push each block, gave one stuck voter every turn over the capping one,
// and left a voter that answered just before it held the block until the
// next top sight (review round 4).
func (t *ChainTracker) lagging(cands []fetchCandidate, now time.Time) (fetchCandidate, bool) {
	c := &t.fetcher
	top := c.top()
	for i := range cands {
		j := (c.rot + i) % len(cands)
		if nd := t.votes[cands[j].id]; t.alive(nd) && nd.h.number >= top || !c.eligible(cands[j], now) {
			continue
		}
		c.rot = j + 1
		return cands[j], true
	}
	return fetchCandidate{}, false
}

// freshRead is an idle edge's read of latest (LatestRead): done is closed
// once it ends (endFresh); from is the view's head number as the read
// came, 0 for none. The rest is the tracker goroutine's: sentAt, when its
// fetches went (zero before); to, the highest number a fetch of the loop
// answered above from while it ran; by, W after its fetches went.
type freshRead struct {
	done   chan struct{}
	from   uint64
	sentAt time.Time
	to     uint64
	by     time.Time
}

// runFresh sends a new fresh read's fetches, latest from up to q of the
// lane's voters (Quorum: after an idle spell their hash votes aged, and q
// of the fresh ones was one), eligible, in rotation order, and ends it
// once over (freshOver); sent reports whether it sent them now.
func (t *ChainTracker) runFresh(now time.Time) (sent bool) {
	fr := t.fresh.Load()
	if fr == nil {
		return false
	}
	c := &t.fetcher
	if fr.sentAt.IsZero() {
		fr.sentAt, fr.by = now, now.Add(t.W())
		cands := t.fetchCandidates()
		asks := 0
		for range cands {
			if asks >= max(t.voters.Quorum, 1) {
				break
			}
			cand, ok := c.next(cands, now)
			if !ok {
				break
			}
			if t.fire(cand.id, now, "fresh") != nil {
				asks++
			}
		}
		if asks > 0 {
			c.nextAt, sent = now.Add(c.period(t.BlockTime(), cands)), true
		}
	}
	if t.freshOver(fr, now) {
		t.endFresh()
	}
	return sent
}

// freshOver reports whether fresh read fr is served: the view's head rose
// above fr.from and reached the highest number the loop's fetches
// answered (or rose at all when none answered above from); no fetch of
// the loop out (its own, or a tick's or proof's sent before it: with
// every voter busy it sent none, and served the view before the idle
// spell at once, review round 7) and none answered above from; none out,
// no vote still walks (a guarantee cap or a minority fork's answer kept
// the view below), and the view rose or every voter whose vote is below
// that number answered since the read's fetches went, so no tick's
// answer can still lift it: the reads waited all of W (review rounds 7,
// 8); or W passed.
func (t *ChainTracker) freshOver(fr *freshRead, now time.Time) bool {
	if !now.Before(fr.by) {
		return true
	}
	view := t.state.Load().viewHead()
	rose := view != nil && view.number > fr.from
	if rose && view.number >= fr.to {
		return true
	}
	if t.fetcher.fetching() {
		return false
	}
	if fr.to <= fr.from {
		return true
	}
	return !t.anyWalking(t.pending) && (rose || !slices.ContainsFunc(t.voters.Voters, func(id string) bool {
		if nd := t.votes[id]; t.alive(nd) && nd.h.number >= fr.to {
			return false
		}
		v := t.fetcher.ups[id]
		return v == nil || v.lastAt().Before(fr.sentAt)
	}))
}

// fetching reports whether a fetch of the loop is out.
func (c *headFetcher) fetching() bool {
	for _, v := range c.ups {
		if v.out != nil {
			return true
		}
	}
	return false
}

// proving reports whether a proof fetch of the loop is out.
func (c *headFetcher) proving() bool {
	for _, v := range c.ups {
		if v.out != nil && v.out.kind == "proof" {
			return true
		}
	}
	return false
}

// endFresh ends the fresh read: its reads take the view.
func (t *ChainTracker) endFresh() {
	if fr := t.fresh.Swap(nil); fr != nil {
		close(fr.done)
	}
}

// fire sends the loop's fetch of kind to voter id: a hash Ask that the
// voter's fetch in flight meets, or its answer sent after a floor. A
// tick's floor is the top sight and the voter's last answer (lastAt), so a
// tick joins only evidence the lane has not taken: one already taken
// cost a token for no new evidence (review round 6). A fresh read's and
// a proof's floor is now: a health poll's answer up to 0.7 bt old met a
// fresh read's fetch, which served the block before the idle spell; a
// proof's met evidence from before the proof came, which predates the
// block (P23-band: 0.75 proofs a block, all joined). Each spends a token
// of the budget (spend).
func (t *ChainTracker) fire(id string, now time.Time, kind string) *fetchAsk {
	c := &t.fetcher
	f := &fetchAsk{id: id, sent: now, top: c.top(), kind: kind}
	after := now
	if kind == "tick" {
		after = c.topAt()
		if v := c.ups[id]; v != nil && v.lastAt().After(after) {
			after = v.lastAt()
		}
	}
	if !t.askHead(id, common.HeadNeedHash, 0, after, common.AskFetcher, func(a common.HeadAnswer) { t.fetchAnswered(f, a) }) {
		return nil
	}
	c.voter(id).out = f
	c.spend(now, t.BlockTime())
	return f
}

// near reports whether number may be a block of the lane's chain at now
// (§19 U12): within the window above the pins' head plus twice the blocks
// the chain made since that head's first sight (its own timestamp with no
// sight of it left) at the block time measured (nearColdBlockTime before
// its first sample). One voter's head far ahead stood as a sight, the
// highest block a voter likely holds, and held every fresh read for W; a
// window alone took the chain's own head after an idle spell longer than
// its blocks for none, and a fresh read served the block before it
// (review round 6); the cold 1 s block time or no sight did so on 250 ms
// chains (review round 7). Counted from the top sight, the chain's head's
// own sight after an idle spell moved the count to now while the pins'
// head still stood before the spell, and its answers and every other
// voter's were no blocks of the lane's (review round 8).
func (t *ChainTracker) near(number uint64, now time.Time) bool {
	head := t.head()
	if head == nil {
		return true
	}
	var at time.Time
	if s, ok := t.fetcher.sight(head.number); ok {
		at = s.at
	} else if head.timestamp > 0 {
		at = time.Unix(int64(head.timestamp), 0)
	}
	bt := t.sampledBlockTime()
	if bt <= 0 {
		bt = nearColdBlockTime
	}
	ahead := uint64(t.window)
	if !at.IsZero() && now.After(at) {
		ahead += uint64(2 * now.Sub(at) / bt)
	}
	return number <= head.number+ahead
}

// nearColdBlockTime is the block time near counts the chain's blocks at
// before the lane measured one: the fastest chains' blocks, so a cold
// lane takes their head after an idle spell, and still no head millions
// of blocks ahead.
const nearColdBlockTime = 10 * time.Millisecond

// fetchAnswered takes the answer to fetch f on the tracker's goroutine,
// after the observation it carried: a header that may be the chain's
// (near) its round trip, its hold evidence (answered) and its fresh read's
// number (§19 U12: a fast voter's head far ahead took every aimed fetch,
// and held every read for W); the proofs' mark back to the top once the
// last proof out found nothing above, and its count by kind and outcome:
// new above f's top, same at or below it, joined when another fetch met
// it, else failed.
func (t *ChainTracker) fetchAnswered(f *fetchAsk, a common.HeadAnswer) {
	c := &t.fetcher
	if v := c.voter(f.id); a.At.After(v.tookAt) {
		v.tookAt = a.At
	}
	outcome := "failed"
	if sh, ok := a.Header.(SourceHeader); a.Err == nil && ok && sh.h != nil {
		n := sh.h.number
		if !a.At.IsZero() && t.near(n, time.Now()) {
			// Only a header times a round trip: a refusal the client
			// answered locally in µs set the period to bt/3 for good
			// (review round 3).
			if a.Outcome == common.AskFetched {
				c.sampleRTT(f.id, time.Since(a.At))
			}
			c.sampled(a.At)
			c.answered(f.id, n, a.At)
			if fr := t.fresh.Load(); fr != nil && n > max(fr.to, fr.from) {
				fr.to = n
			}
		}
		outcome = "same"
		if n > f.top {
			outcome = "new"
		}
	}
	if v := c.ups[f.id]; v != nil && v.out == f {
		v.out = nil
	}
	if f.kind == "proof" && c.proved > c.top() && !c.proving() {
		// No proof out found a block above the top: a later proof of it may
		// go. One that ended while a later proof was out reset the later's
		// mark, and each answer of its block sent another (review round 4).
		c.proved = c.top()
	}
	if a.Outcome != common.AskFetched {
		outcome = "joined"
	}
	telemetry.CounterHandle(telemetry.MetricHeadFetchTotal, t.projectId(), t.networkLabel(), t.laneLabel(), f.kind, outcome).Inc()
}

// LatestRead marks a read of the lane's latest (spec §6.8 demand): for
// 2 W after it the loop runs. The first read after 2 W without demand
// opens a fresh read (runFresh); every tag read while it runs waits for it,
// at most W or until ctx ends; with no pins yet nothing waits. A head
// number (number) never waits: it answers from the view at once, and the
// fresh read moves the view for the next read. The read is marked once
// its fresh read is published, and before the tracker hears of it:
// marked first, a read racing in between saw demand and no fresh read,
// and served the view from before the idle spell; marked after, the
// fresh read's tick found no demand and dropped the loop's next tick.
func (t *ChainTracker) LatestRead(ctx context.Context, number bool) {
	now := time.Now()
	prev := t.latestReadAt.Load()
	fr := t.fresh.Load()
	view := t.state.Load().viewHead()
	if fr == nil && (prev == 0 || now.Sub(time.Unix(0, prev)) >= t.readDemand() || !t.loopRuns.Load()) {
		if pace, ok := t.demand(); !ok || pace > 0 {
			next := &freshRead{done: make(chan struct{})}
			if view != nil {
				next.from = view.number
			}
			if t.fresh.CompareAndSwap(nil, next) {
				t.latestReadAt.Store(now.UnixNano())
				t.mb.put(trackerMsg{kind: msgTick})
			}
			fr = t.fresh.Load()
		}
	}
	t.latestReadAt.Store(now.UnixNano())
	if !t.loopRuns.Load() {
		t.mb.put(trackerMsg{kind: msgTick})
	}
	if number || fr == nil || view == nil {
		return
	}
	w := time.NewTimer(t.W())
	defer w.Stop()
	select {
	case <-fr.done:
	case <-ctx.Done():
	case <-w.C:
	}
}

// MarkRead marks a read that needs the lane's view to move, a lane tap's,
// a wait for a block above the view or a by-hash answer's above it: the
// loop runs for 2 W after it, with no fresh read.
func (t *ChainTracker) MarkRead() {
	if prev := t.latestReadAt.Swap(time.Now().UnixNano()); prev == 0 || time.Since(time.Unix(0, prev)) >= t.readDemand() || !t.loopRuns.Load() {
		t.mb.put(trackerMsg{kind: msgTick})
	}
}

// Proven takes a by-hash answer that showed block n above the view (spec
// §6.4 by-hash answer): it is the lane's demand from now on, and the
// loop's proof (prove) from voter by: the upstream that answered, or for a
// cache answer the cache's own voter or a voter whose counter holds n.
func (t *ChainTracker) Proven(n uint64, by string) {
	t.latestReadAt.Store(time.Now().UnixNano())
	t.mb.put(trackerMsg{kind: msgCall, fn: func() { t.prove(n, by) }})
}

// prove fetches a voter's latest now (proof) while n is above the top
// sight and above every block a proof out went for, and may be the
// chain's (near; §19 U12: a rogue answer far ahead stopped every proof
// until the chain reached it): by when it is eligible, else the
// rotation's next eligible voter (by is "" when no voter is known to hold
// n); at most once per period per voter. Many by-hash answers of one
// block (its receipts, its logs) prove it once: each sent its own proof
// to the next voter while by's was out, every voter a block.
func (t *ChainTracker) prove(n uint64, by string) {
	c := &t.fetcher
	now := time.Now()
	if n <= max(c.top(), c.proved) || !t.near(n, now) {
		return
	}
	cands := t.fetchCandidates()
	i := slices.IndexFunc(cands, func(cand fetchCandidate) bool { return cand.id == by })
	cand, ok := fetchCandidate{}, i >= 0 && c.eligible(cands[i], now)
	if ok {
		cand = cands[i]
	} else {
		cand, ok = c.next(cands, now)
	}
	if !ok || now.Before(c.proofAt[cand.id].Add(c.period(t.BlockTime(), cands))) {
		return
	}
	if t.fire(cand.id, now, "proof") != nil {
		c.proofAt[cand.id], c.proved = now, n
	}
}
