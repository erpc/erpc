package evm

import (
	"slices"
	"time"

	"github.com/erpc/erpc/telemetry"
)

// creditFit is how many recent first sights, and hold bounds per voter,
// the fetcher keeps.
const creditFit = 8

// headSight is the first local sight of a number: when it reached this
// instance (at), when its evidence was taken (from: a fetch's send, a
// push's receipt), and whether a push or the cache's poll, not a fetch,
// brought it; low, for a fetched one, the send of the newest answer at
// the sight below it, any voter's, sent before from (zero for none): its
// arrival lies within (low, from]. A voter blocks behind shows nothing of
// that arrival (review round 5).
type headSight struct {
	number uint64
	at     time.Time
	from   time.Time
	low    time.Time
	pushed bool
}

// appendSight appends s to sights, keeping the newest creditFit.
func appendSight(sights []headSight, s headSight) []headSight {
	sights = append(sights, s)
	if over := len(sights) - creditFit; over > 0 {
		sights = slices.Delete(sights, 0, over)
	}
	return sights
}

// holdBound is how long after block n's first sight a voter was seen with
// it (held, an upper bound on its lack) or without it (a lower bound).
type holdBound struct {
	n    uint64
	d    time.Duration
	held bool
}

// fetchVoter is what the fetcher learned of one voter: its round trip's
// EMA; bounds, its last creditFit bounds on how long after a block's
// first sight it held the block, which routing reads (HoldsLikely). asked
// and askedAt are its last fetch's answer and send time, open until a
// first sight above it decides whether it lagged (answered); tookAt the
// send of the loop's last answer from it, whatever it held. out is the
// fetcher's fetch of it in flight. pushedAt is when its last pushed (or
// cache-polled) head came, which meets its health poll as a fetch does.
type fetchVoter struct {
	rtt      time.Duration
	samples  int
	bounds   []holdBound
	asked    uint64
	askedAt  time.Time
	tookAt   time.Time
	open     bool
	out      *fetchAsk
	pushedAt time.Time
}

// lastAt is the send of v's last answer taken: a block's (askedAt), or
// the loop's that held none of the lane's (a failure, a header that may
// not be the chain's: near). Left at the last block's, a tick took that
// failure again for a token and no request, until the poller's cadence
// passed (review round 7).
func (v *fetchVoter) lastAt() time.Time {
	if v.tookAt.After(v.askedAt) {
		return v.tookAt
	}
	return v.askedAt
}

// current is v's hold bounds since its lag last fell by half or more:
// from its newest held bound above 0 and under half a lack before it,
// which ends that lack. A lack that spiked once else stood in every wait
// for the window's bounds. A hold at 0 is the voter's own first sight,
// which says nothing of its lag behind the others.
func (v *fetchVoter) current() []holdBound {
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

// holdAfter is the longest of v's current hold bounds, a block's held
// bounds read at its earliest only: false while none of them saw it hold
// a block. A later held answer for a block shows nothing new: ticks and
// polls that found a block held 2.8-4.2 s after its sight put the state
// lane's Latest a celo block back (§19 P21-celo: call-at-read p90 251-262
// ms against main's 169-207 ms). Lower bounds alone say only that it
// lacked blocks µs after their sights: a node stuck at 90 counted a
// likely holder of the view's 99 on one 142 µs lack.
func (v *fetchVoter) holdAfter() (time.Duration, bool) {
	cur := v.current()
	var d time.Duration
	held := false
	for _, b := range cur {
		if b.held && slices.ContainsFunc(cur, func(o holdBound) bool { return o.held && o.n == b.n && o.d < b.d }) {
			continue
		}
		d = max(d, b.d)
		held = held || b.held
	}
	return d, held
}

// heldWait is how long after a block's first sight v holds it (spec §6.4
// held): of its current bounds, the shortest held bound at or past its
// longest lack, else that lack; held is false while none of them saw it
// hold a block. Only a lack shows how far the voter trails: a held bound
// shows it held that block by then, and a later one adds nothing. The
// longest bound stood in, and a tick or poll that found a block held a
// second after its sight kept a vendor 300 ms behind out of every thin
// read for 8 bounds (§19 P21-celo: eth_call p50 103 ms against 3 ms). A
// lack past every held bound keeps the voter at that lack: dropped, it
// had no wait, and a held read went to it first, at once.
func (v *fetchVoter) heldWait() (wait time.Duration, held bool) {
	lack := v.lack()
	wait = lack
	found := false
	for _, b := range v.current() {
		if !b.held {
			continue
		}
		held = true
		if b.d >= lack && (!found || b.d < wait) {
			wait, found = b.d, true
		}
	}
	return wait, held
}

// holdTurn is where v's hold most likely turns after a block's first
// sight, for its hold sample (holdSamples): the middle of its current
// bounds, between its longest lack and the shortest held bound at or
// past it, else bt; at most an eighth of a block short of bt, so the
// sample, late by its timer, bounds a hold. At the held wait each held
// answer restated it, and a wait a spike raised never fell (review round
// 6); at the lack with no held bound past it, each sample lacked again
// and the voter never held a block (review round 7); at bt, after a lack
// of a block or more, every sample came past bt and bounded no hold, and
// the lack stood until 8 more bounds evicted it (review round 8).
func (v *fetchVoter) holdTurn(bt time.Duration) time.Duration {
	lack, hi := v.lack(), bt
	for _, b := range v.current() {
		if b.held && b.d >= lack && b.d < hi {
			hi = b.d
		}
	}
	return min((lack+hi)/2, bt-bt/8)
}

// lack is the longest lack of v's current bounds, 0 with none.
func (v *fetchVoter) lack() time.Duration {
	var lack time.Duration
	for _, b := range v.current() {
		if !b.held {
			lack = max(lack, b.d)
		}
	}
	return lack
}

// answered takes voter id's fetch sent at sent that answered number, a
// fetch of any caller's, one that brought no newer head than the voter's
// vote too: a fetch sent before it that brought a higher number shows the
// voter lagged by at least the gap. A first sight above number decides it
// now if there is one, else when it comes (saw); each answer is decided
// once, and one sent before the voter's last decided answer adds nothing:
// a slow fetch that came late moved the answer back (review round 4).
// While pushes or the cache lead, only a hold sample (holdSamples) bounds a
// hold from above: any other fetch went at its own phase, up to a block
// after the hold, and a voter's longest bound (holdAfter) stood at 2-3.7 s
// on a vendor 250-500 ms behind (§19 P21-avax). A sample that found the
// block below the one it went for bounds that block too, a block and
// more after its sight: loose, yet the only upper bound its answer gives.
// Dropped, the voter's longest bound was its lack of the newer block, and
// the state lane pinned eth_call to blocks vendors still lacked (§19
// P21-avax: 5-25 failed reads a run, main 0; review round 7).
func (c *headFetcher) answered(id string, number uint64, sent time.Time) {
	v := c.voter(id)
	if sent.Before(v.askedAt) || sent.Equal(v.askedAt) && number <= v.asked {
		return
	}
	v.asked, v.askedAt, v.open = number, sent, true
	if number == c.top() && sent.After(c.missAt) {
		c.missAt = sent
	}
	if timed := v.out != nil && v.out.hold && !sent.Before(v.out.sent); timed || !c.pushLed() {
		for _, s := range c.sights {
			if s.number == number {
				c.bound(id, number, max(sent.Sub(s.from), 0), true)
			}
		}
	}
	var above headSight
	for _, s := range c.sights {
		if s.number > number && (above.from.IsZero() || s.from.Before(above.from)) {
			above = s
		}
	}
	if above.from.IsZero() {
		return
	}
	v.open = false
	if sent.After(above.from) {
		c.bound(id, above.number, sent.Sub(above.from), false)
	}
}

// sampled takes sent, the send of an answer that moved a voter's vote or
// answered a fetch of the loop, as the loop's newest sample (fetchedAt).
func (c *headFetcher) sampled(sent time.Time) {
	if sent.After(c.fetchedAt) {
		c.fetchedAt = sent
	}
}

// bound keeps d, how long after block n's first sight voter id was seen
// with it (held) or without it, among its last creditFit hold bounds. A
// block keeps one bound of each: held, its earliest; lacked, its latest.
// Repeat answers of one block (client reads of latest, a halt's ticks)
// piled up, evicted every other bound and read as seconds of lag (review
// round 3), and repeat misses evicted every held bound, which left the
// voter no held wait (review round 4).
func (c *headFetcher) bound(id string, n uint64, d time.Duration, held bool) {
	v := c.voter(id)
	if i := slices.IndexFunc(v.bounds, func(b holdBound) bool { return b.held == held && b.n == n }); i >= 0 {
		if held {
			v.bounds[i].d = min(v.bounds[i].d, d)
		} else {
			v.bounds[i].d = max(v.bounds[i].d, d)
		}
		return
	}
	if len(v.bounds) == creditFit {
		v.bounds = append(v.bounds[:0], v.bounds[1:]...)
	}
	v.bounds = append(v.bounds, holdBound{n, d, held})
}

// holdCredit is what the fetcher published for readers on other
// goroutines: its recent first sights; after, the held wait of each voter
// seen holding a block (heldWait); wait, every voter's held wait or, not
// yet seen holding one, its longest lack; likely, the holdAfter of each
// voter seen holding a block; sure, its likely once its bounds fill the
// window. moved is closed when the next publish replaces it, so a held
// block's wait wakes on new evidence.
type holdCredit struct {
	sights                    []headSight
	after, wait, sure, likely map[string]time.Duration
	moved                     chan struct{}
}

// publishCredit publishes the fetcher's sights and its voters' hold waits
// when any moved since the last publish.
func (t *ChainTracker) publishCredit() {
	c := &t.fetcher
	if p := t.credit.Load(); p != nil && slices.Equal(p.sights, c.sights) && len(p.wait) == len(c.ups) {
		same, known, full := true, 0, 0
		for id, v := range c.ups {
			d, ok := v.heldWait()
			if ok {
				known++
			}
			sure, isSure := p.sure[id]
			if isSure {
				full++
			}
			wait, voted := p.wait[id]
			likely, wasLikely := p.likely[id]
			long, isLikely := v.holdAfter()
			if _, had := p.after[id]; !voted || had != ok || wait != d ||
				isSure != (isLikely && len(v.bounds) == creditFit) || isSure && sure != long ||
				wasLikely != isLikely || isLikely && likely != long {
				same = false
				break
			}
		}
		if same && known == len(p.after) && full == len(p.sure) {
			return
		}
	}
	p := &holdCredit{sights: slices.Clone(c.sights), after: make(map[string]time.Duration, len(c.ups)),
		wait: make(map[string]time.Duration, len(c.ups)), sure: make(map[string]time.Duration, len(c.ups)),
		likely: make(map[string]time.Duration, len(c.ups)), moved: make(chan struct{})}
	for id, v := range c.ups {
		d, ok := v.heldWait()
		p.wait[id] = d
		if ok {
			p.after[id] = d
		}
		if long, ok := v.holdAfter(); ok {
			p.likely[id] = long
			if len(v.bounds) == creditFit {
				p.sure[id] = long
			}
		}
	}
	old := t.credit.Swap(p)
	if old != nil {
		close(old.moved)
	}
	t.exportCredit(old, p)
}

// exportCredit sets erpc_head_hold_wait_seconds to p's hold waits and
// deletes the series old had that p lacks. Runs only on a publish that
// moved, so it uses the vec directly; a cached handle would outlive its
// deletion.
func (t *ChainTracker) exportCredit(old, p *holdCredit) {
	project, network, lane := t.projectId(), t.networkLabel(), t.laneLabel()
	export := func(bound string, now map[string]time.Duration, was map[string]time.Duration) {
		for id, d := range now {
			telemetry.MetricHeadHoldWaitSeconds.WithLabelValues(project, network, lane, id, bound).Set(d.Seconds())
		}
		for id := range was {
			if _, ok := now[id]; !ok {
				telemetry.MetricHeadHoldWaitSeconds.DeleteLabelValues(project, network, lane, id, bound)
			}
		}
	}
	var was holdCredit
	if old != nil {
		was = *old
	}
	export("after", p.after, was.after)
	export("wait", p.wait, was.wait)
	export("sure", p.sure, was.sure)
	export("likely", p.likely, was.likely)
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
// taken at least id's held wait (heldWait) before now. False when n is
// not among the recent sights, or id was never seen holding a block.
func (t *ChainTracker) HoldsLikely(id string, n uint64, now time.Time) bool {
	p := t.credit.Load()
	for _, s := range p.sightsOf() {
		if s.number == n {
			return p.holdsLikely(id, s, now)
		}
	}
	return false
}

// LikelyHeld is the highest recent sight voter id most likely holds at now,
// for a method-only lane's Latest (spec §6.5 state lane): its first sight
// was taken at least id's longest current hold bound (holdAfter) before
// now; 0 with none. State reads pin to it, and a voter that lacks the
// block fails them, so it waits past every bound, not the held wait:
// that wait, low from early holds, pinned celo's `eth_call(latest)` to
// a block its one vendor still lacked (§19 P21-celo: 0-2 failed per run).
func (t *ChainTracker) LikelyHeld(id string, now time.Time) uint64 {
	p := t.credit.Load()
	if p == nil {
		return 0
	}
	after, ok := p.likely[id]
	if !ok {
		return 0
	}
	for i := len(p.sights) - 1; i >= 0; i-- {
		if now.Sub(p.sights[i].from) >= after {
			return p.sights[i].number
		}
	}
	return 0
}

// sightsOf is p's sights, none before the first publish.
func (p *holdCredit) sightsOf() []headSight {
	if p == nil {
		return nil
	}
	return p.sights
}

// holdsLikely reports whether s's first sight was taken at least id's
// hold wait before now; false while id has no hold bounds.
func (p *holdCredit) holdsLikely(id string, s headSight, now time.Time) bool {
	after, ok := p.after[id]
	return ok && now.Sub(s.from) >= after
}

// HeldAt is when voter id holds block n, for a Held request's attempts
// (spec §6.4 held): n's first sight plus id's held wait; with surely, for
// a miss's retry, plus its longest current bound (holdAfter), read only
// once its bounds fill the window (holdCredit.sure): past the held wait,
// the retry went to b or c 260-350 ms after the sight while they still
// lacked the block, and the read failed (§19 P21-avax: 1-7 a run, main
// 0-3). False when n is not among the recent sights, or id has no such
// wait.
func (t *ChainTracker) HeldAt(id string, n uint64, surely bool) (time.Time, bool) {
	p := t.credit.Load()
	if p == nil {
		return time.Time{}, false
	}
	after, held := p.after[id]
	if surely {
		after, held = p.sure[id]
	}
	if !held {
		return time.Time{}, false
	}
	for _, s := range p.sights {
		if s.number == n {
			return s.from.Add(after), true
		}
	}
	return time.Time{}, false
}

// ObserveHold takes a request's answer from voter id for block n, sent at
// sent, that served it (held) or lacked it (spec §6.4 held): a hold bound
// of id, as a fetch's answer is. Free evidence: no fetch is sent for it.
// A held answer of a request that waited for id's held wait restates it,
// which keeps the wait there: the loop's fetches find a held block only a
// tick or more after its sight, so with those answers dropped, the wait
// rose with every window to the fetches' late bounds (§19 P21-celo:
// 334 ms to 888 ms over 4 minutes, eth_call p90 462 ms against main's
// 196 ms). A lack still raises it.
func (t *ChainTracker) ObserveHold(id string, n uint64, sent time.Time, held bool) {
	t.mb.put(trackerMsg{kind: msgCall, fn: func() {
		c := &t.fetcher
		if !t.isVoter(id) {
			// A lane voter's answer bounds it, fetched by the loop or not:
			// one the loop never fetched (a cache-led lane, an upstream
			// added since) took no bounds at all (review round 3).
			return
		}
		for _, s := range c.sights {
			if s.number == n {
				c.bound(id, n, max(sent.Sub(s.from), 0), held)
				return
			}
		}
	}})
}
