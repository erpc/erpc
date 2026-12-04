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
// fetches latest from the eligible voter heard from longest ago (next). Every
// answer is an observation of its voter, through intake like any other.
// Only the tracker's goroutine touches it.
type headFetcher struct {
	// sights are the first local sights of the newest numbers, ascending.
	sights []headSight
	ups    map[string]*fetchVoter
	// taken is, per voter, the At of the last answer the loop took from
	// it: the next fetch must be newer (Ask's after).
	taken map[string]time.Time
	// lastFetch is, per voter, the send of the loop's last fetch of it,
	// which its explicit statePollerDebounce floors (eligible); proofAt
	// the send of its last proof fetch (prove).
	lastFetch, proofAt map[string]time.Time
	// cachedTo is the highest number the cache's poll brought, first or
	// not: the lane is cache-fed while it reaches the top's parent
	// (cacheFed).
	cachedTo uint64
	// fetchedAt is the send of the newest fetched answer of any voter,
	// the loop's, a health poll's or a client read's (answered): a tick
	// within P of it fetches nothing.
	fetchedAt time.Time
	// nextAt is the loop's next tick; halt the gap a halt backed the
	// ticks off to, 0 while blocks come.
	nextAt time.Time
	halt   time.Duration
}

// fetchAsk is one fetch the loop sent: to voter id at sent, when top was
// the top sight; kind labels erpc_head_fetch_total; done once answered.
type fetchAsk struct {
	id   string
	sent time.Time
	top  uint64
	kind string
	done bool
}

func (c *headFetcher) reset() {
	*c = headFetcher{ups: make(map[string]*fetchVoter), taken: make(map[string]time.Time),
		lastFetch: make(map[string]time.Time), proofAt: make(map[string]time.Time)}
}

// saw records the first local sight of number at at, its evidence taken
// at from, come via. Each open fetch answer below number is decided
// (answered).
func (c *headFetcher) saw(number uint64, at, from time.Time, via HeaderKind) {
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
	c.sights = appendSight(c.sights, headSight{number: number, at: at, from: from, pushed: via.pushed()})
	if c.halt > 0 {
		// A new block ends the halt's back-off: the next tick goes now.
		c.halt, c.nextAt = 0, time.Time{}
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

// cacheFed reports whether the cache's poll feeds the lane: it brought
// the top block or its parent.
func (c *headFetcher) cacheFed() bool {
	return c.cachedTo > 0 && c.cachedTo+1 >= c.top()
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
	if c.top() <= number {
		return
	}
	c.sights = slices.DeleteFunc(c.sights, func(s headSight) bool { return s.number > number })
	c.cachedTo = min(c.cachedTo, number)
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

// bestRTT is the lowest voter round trip measured, fetchUnknownRTT before
// any.
func (c *headFetcher) bestRTT() time.Duration {
	best := time.Duration(0)
	for _, v := range c.ups {
		if v.samples > 0 && (best == 0 || v.rtt < best) {
			best = v.rtt
		}
	}
	if best == 0 {
		return fetchUnknownRTT
	}
	return best
}

// period is the loop's tick, max(bt/3, bestRTT): two or three fetches per
// block at most, never more than one per round trip.
func (c *headFetcher) period(bt time.Duration) time.Duration {
	return max(bt/3, c.bestRTT())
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
func (c *headFetcher) quiet(p, bt time.Duration) time.Duration {
	if n := len(c.sights); n > 0 && c.sights[n-1].pushed {
		return bt + max(bt/4, 2*c.bestRTT())
	}
	return p
}

// fetchDue is when the tracker must run the loop again: its next tick, or
// the end of a fresh read's W.
func (t *ChainTracker) fetchDue() time.Time {
	at := t.fetcher.nextAt
	if fr := t.fresh.Load(); fr != nil && !fr.by.IsZero() && (at.IsZero() || fr.by.Before(at)) {
		return fr.by
	}
	return at
}

// fetchCandidate is one voter the loop may fetch, with its explicit
// statePollerDebounce (0: none).
type fetchCandidate struct {
	id       string
	debounce time.Duration
}

// fetchCandidates are the lane's voters the loop may fetch now, sorted by
// id: each with a poller neither backing off nor given up on latest
// (HeadBackingOff). The voter set already leaves out an upstream cordoned
// for another chain's identity.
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
			cand := fetchCandidate{id: id}
			if cfg := ups[i].Config(); cfg != nil && cfg.Evm != nil {
				cand.debounce = cfg.Evm.StatePollerDebounce.Duration()
			}
			out = append(out, cand)
		}
	}
	slices.SortFunc(out, func(a, b fetchCandidate) int { return cmp.Compare(a.id, b.id) })
	return out
}

// eligible reports whether the loop may fetch cand now: no fetch of the
// loop's out to it, and its explicit statePollerDebounce passed since the
// last (#790).
func (c *headFetcher) eligible(cand fetchCandidate, now time.Time) bool {
	if v := c.ups[cand.id]; v != nil && v.out != nil {
		return false
	}
	return cand.debounce <= 0 || !now.Before(c.lastFetch[cand.id].Add(cand.debounce))
}

// next is the eligible voter of cands heard from longest ago: the send of
// its last fetched answer (answered), the loop's or a health poll's or a
// client read's, or of the loop's last fetch of it; ties by id. With
// only the loop fetching it is a fixed rotation; a voter a poll or read
// just sampled waits its turn, so the loop meets the polls instead of
// paying beside them (§19 P20-asym-slow). False with none.
func (c *headFetcher) next(cands []fetchCandidate, now time.Time) (fetchCandidate, bool) {
	heard := func(id string) time.Time {
		at := c.lastFetch[id]
		if v := c.ups[id]; v != nil && v.askedAt.After(at) {
			at = v.askedAt
		}
		return at
	}
	best, ok := fetchCandidate{}, false
	for _, cand := range cands {
		if c.eligible(cand, now) && (!ok || heard(cand.id).Before(heard(best.id))) {
			best, ok = cand, true
		}
	}
	return best, ok
}

// headDemand reports whether the loop runs, and the fastest pace its
// demand needs heads at (0 every block): a read of latest within 2 W, or
// a tap that needs newHeads (demand). With none, only the upstreams'
// health polls fetch heads.
func (t *ChainTracker) headDemand(now time.Time) (pace time.Duration, ok bool) {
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
// (runFresh), then, while the lane has demand and the tick is due, ticks:
// the next tick a period on (the pace, when paced demand alone is
// slower; on a halt, the top sight older than 2 bt, a gap doubled each
// tick, at most W), and a fetch of the rotation's next eligible voter
// unless the top sight is too young (quiet) or a fetch of any voter was
// sent within the period (fetchedAt): a health poll or a client read of
// latest is the tick's sample. A tick is the loop's only periodic fetch.
func (t *ChainTracker) runFetcher() {
	c := &t.fetcher
	defer t.publishCredit()
	now := time.Now()
	t.runFresh(now)
	pace, demanded := t.headDemand(now)
	if !demanded {
		c.nextAt = time.Time{}
		return
	}
	if now.Before(c.nextAt) {
		return
	}
	bt := t.BlockTime()
	p := max(c.period(bt), pace)
	if n := len(c.sights); n > 0 && now.Sub(c.sights[n-1].at) > 2*bt {
		c.halt = min(max(2*c.halt, 2*p), t.W())
	} else {
		c.halt = 0
	}
	c.nextAt = now.Add(max(p, c.halt))
	if n := len(c.sights); n > 0 && now.Sub(c.sights[n-1].at) < c.quiet(p, bt) || now.Sub(c.fetchedAt) < p {
		return
	}
	if cand, ok := c.next(t.fetchCandidates(), now); ok {
		t.fire(cand.id, now, "tick", time.Time{})
	}
}

// freshRead is an idle edge's read of latest (LatestRead): done is closed
// once it ends (endFresh); from is the view's head number as the read
// came, 0 for none. The rest is the tracker goroutine's: asks, the fetches
// it sent; to, the highest number they answered above from; by, W after
// they went.
type freshRead struct {
	done chan struct{}
	from uint64
	sent bool
	asks []*fetchAsk
	to   uint64
	by   time.Time
}

// runFresh sends a new fresh read's fetches, latest from up to q eligible
// voters in rotation order, and ends it once over (freshOver).
func (t *ChainTracker) runFresh(now time.Time) {
	fr := t.fresh.Load()
	if fr == nil {
		return
	}
	c := &t.fetcher
	if !fr.sent {
		fr.sent, fr.by = true, now.Add(t.W())
		cands := t.fetchCandidates()
		for range cands {
			if len(fr.asks) >= max(t.voters.Need, 1) {
				break
			}
			cand, ok := c.next(cands, now)
			if !ok {
				break
			}
			if f := t.fire(cand.id, now, "fresh", time.Time{}); f != nil {
				fr.asks = append(fr.asks, f)
			}
		}
		if len(fr.asks) > 0 {
			c.nextAt = now.Add(c.period(t.BlockTime()))
		}
	}
	if t.freshOver(fr, now) {
		t.endFresh()
	}
}

// freshOver reports whether fresh read fr is served: the view's head rose
// above fr.from and reached the highest number its fetches answered (or
// rose at all, when none answered above from or that number is more than
// the window above the pins' head, §19 U12); or every fetch answered with
// nothing above from; or W passed.
func (t *ChainTracker) freshOver(fr *freshRead, now time.Time) bool {
	if !now.Before(fr.by) {
		return true
	}
	if view := t.state.Load().viewHead(); view != nil && view.number > fr.from {
		if head := t.head(); view.number >= fr.to || head != nil && fr.to > head.number+uint64(t.window) {
			return true
		}
	}
	if fr.to > fr.from {
		return false
	}
	return !slices.ContainsFunc(fr.asks, func(f *fetchAsk) bool { return !f.done })
}

// endFresh ends the fresh read: its reads take the view.
func (t *ChainTracker) endFresh() {
	if fr := t.fresh.Swap(nil); fr != nil {
		close(fr.done)
	}
}

// fire sends the loop's fetch of kind to voter id: a hash Ask newer than
// the last answer taken from it, than the top sight and than floor, so
// neither a fetch already read nor one sent before the top block was seen
// (or, for a proof, before the proof came) meets it.
func (t *ChainTracker) fire(id string, now time.Time, kind string, floor time.Time) *fetchAsk {
	c := &t.fetcher
	f := &fetchAsk{id: id, sent: now, top: c.top(), kind: kind}
	after := c.taken[id]
	for _, at := range []time.Time{floor, c.topAt()} {
		if at.After(after) {
			after = at
		}
	}
	if !t.askHead(id, common.HeadNeedHash, 0, after, common.AskFetcher, func(a common.HeadAnswer) { t.fetchAnswered(f, a) }) {
		return nil
	}
	c.voter(id).out = f
	c.lastFetch[id] = now
	return f
}

// fetchAnswered takes the answer to fetch f on the tracker's goroutine,
// after the observation it carried: its hold evidence (answered), its
// fresh read's number, and its count by kind and outcome: new above f's
// top, same at or below it, joined when another fetch met it, else failed.
func (t *ChainTracker) fetchAnswered(f *fetchAsk, a common.HeadAnswer) {
	c := &t.fetcher
	f.done = true
	if v := c.ups[f.id]; v != nil && v.out == f {
		v.out = nil
	}
	if !a.At.IsZero() {
		if a.At.After(c.taken[f.id]) {
			c.taken[f.id] = a.At
		}
		if a.Outcome == common.AskFetched && a.Err == nil {
			c.sampleRTT(f.id, time.Since(a.At))
		}
	}
	outcome := "failed"
	if sh, ok := a.Header.(SourceHeader); a.Err == nil && ok && sh.h != nil {
		n := sh.h.number
		if !a.At.IsZero() {
			c.answered(f.id, n, a.At)
		}
		if fr := t.fresh.Load(); fr != nil && n > max(fr.to, fr.from) && slices.Contains(fr.asks, f) {
			fr.to = n
		}
		outcome = "same"
		if n > f.top {
			outcome = "new"
		}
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
// fresh read moves the view for the next read.
func (t *ChainTracker) LatestRead(ctx context.Context, number bool) {
	now := time.Now()
	prev := t.latestReadAt.Swap(now.UnixNano())
	fr := t.fresh.Load()
	view := t.state.Load().viewHead()
	if fr == nil && (prev == 0 || now.Sub(time.Unix(0, prev)) >= t.readDemand()) {
		if pace, ok := t.demand(); !ok || pace > 0 {
			next := &freshRead{done: make(chan struct{})}
			if view != nil {
				next.from = view.number
			}
			if t.fresh.CompareAndSwap(nil, next) {
				t.mb.put(trackerMsg{kind: msgTick})
			}
			fr = t.fresh.Load()
		}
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
	if prev := t.latestReadAt.Swap(time.Now().UnixNano()); prev == 0 || time.Since(time.Unix(0, prev)) >= t.readDemand() {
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
// sight: by when it is eligible, else the rotation's next eligible voter
// (by is "" when no voter is known to hold n); at most once per period
// per voter.
func (t *ChainTracker) prove(n uint64, by string) {
	c := &t.fetcher
	now := time.Now()
	if n <= c.top() {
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
	if !ok || now.Before(c.proofAt[cand.id].Add(c.period(t.BlockTime()))) {
		return
	}
	// Evidence from before the proof came, a client read's or a tick's,
	// predates the block: met by it, every proof fetched nothing (P23-band:
	// 0.75 proofs a block, all joined).
	if t.fire(cand.id, now, "proof", now) != nil {
		c.proofAt[cand.id] = now
	}
}
