package evm

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/health"
	"github.com/erpc/erpc/indexer"
	"github.com/erpc/erpc/telemetry"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// clockNet is a lane of voters the block clock fetches, with 500 ms
// blocks. Each head Ask of a voter that does not trail brings the next
// block, voted through intake as the network does, dated its voter's
// round trip before it returned. A trailing voter asked for a new block
// answers the one before: a voter that does not trail (lead) fetched the
// new block with a fetch sent the trail before it, whose vote arrives at
// the next Ask; asked again, the trailing voter has the block. A timed
// chain (mintEvery) mints its blocks on a clock instead.
type clockNet struct {
	*servedChain
	ups   []common.Upstream
	rtt   map[string]time.Duration
	trail map[string]time.Duration
	lead  string
	c     *ChainTracker
	mu    sync.Mutex
	top   uint64
	owed  *owedVote
	asks  map[string]int // clock Asks per voter
	// realDelay makes EvmAskHead wait for the voter's actual RTT instead of
	// backdating At, so timed cadence tests observe real in-flight latency.
	realDelay bool
	// A timed chain's: block k is minted at t0 + k·mint, none above halt
	// once it is set; heads counts the view heads, sampled is the third,
	// the block time's first sample, and came each block's first answer.
	mint    time.Duration
	t0      time.Time
	halt    uint64
	heads   int
	sampled uint64
	came    map[uint64]time.Time
}

type owedVote struct {
	id   string
	num  uint64
	sent time.Time
}

type laneVoter struct {
	id       string
	interval time.Duration // statePollerInterval
	rtt      time.Duration
	trail    time.Duration
	// polled: its full poll fetched just now (justAsked), so its turn is
	// never due; else only the clock's fetches date its turn.
	polled bool
	// backoff: its head fetches back off this long from the lane's start
	// (backingOff).
	backoff time.Duration
}

// justAsked is a poller whose full poll fetched just now: no turn of it
// is due, so every clock fetch of it is the block's one fetch.
type justAsked struct{ common.EvmStatePoller }

func (justAsked) LatestAskAt() time.Time { return time.Now() }

// askedAt is a poller whose last local fetch happened at a fixed timestamp,
// so tests can control dueTurns ordering deterministically.
type askedAt struct {
	common.EvmStatePoller
	at time.Time
}

func (p askedAt) LatestAskAt() time.Time { return p.at }

// backingOff is a poller whose head fetches back off until until.
type backingOff struct {
	common.EvmStatePoller
	until time.Time
}

func (p backingOff) HeadBackingOff() bool { return time.Now().Before(p.until) }

func newClockNet(t *testing.T, id string, voters ...laneVoter) *clockNet {
	n := &clockNet{servedChain: newServedChain(t, id), rtt: map[string]time.Duration{}, trail: map[string]time.Duration{}, asks: map[string]int{}}
	for _, v := range voters {
		var p common.EvmStatePoller = common.NewFakeEvmStatePoller(0, 0)
		if v.polled {
			p = justAsked{p}
		}
		if v.backoff > 0 {
			p = backingOff{p, time.Now().Add(v.backoff)}
		}
		u := common.NewFakeUpstream(v.id, common.WithEvmStatePoller(p))
		u.Config().Evm = &common.EvmUpstreamConfig{StatePollerInterval: common.Duration(v.interval)}
		n.ups = append(n.ups, u)
		n.rtt[v.id], n.trail[v.id] = v.rtt, v.trail
		if v.trail == 0 {
			n.lead = v.id
		}
	}
	n.c = newChainTracker(t.Context(), n, 32, 0, "", "", "", nil, newFetchScheduler(t.Context(), n))
	return n
}

func (n *clockNet) EvmAllUpstreams(context.Context) []common.Upstream { return n.ups }

// EvmBlockTime is 500 ms; a timed chain's is unknown (0) until its third
// view head, the network's first block time sample (spec §6.7).
func (n *clockNet) EvmBlockTime() time.Duration {
	n.mu.Lock()
	defer n.mu.Unlock()
	switch {
	case n.mint == 0:
		return 500 * time.Millisecond
	case n.sampled == 0:
		return 0
	}
	return n.mint
}

func (n *clockNet) EvmViewHeadMoved(number, _ int64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.heads++; n.heads == 3 {
		n.sampled = uint64(number)
	}
}

// sampledAt is the view head the block time was first sampled at, 0
// before.
func (n *clockNet) sampledAt() uint64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.sampled
}

// mintEvery makes the chain timed: block 1 is minted now and one more
// every bt, each Ask answers the newest block minted, and every block it
// reached is served by number and hash.
func (n *clockNet) mintEvery(bt time.Duration) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.mint, n.t0, n.came = bt, time.Now().Add(-bt), map[uint64]time.Time{}
}

// mintedAt is when a timed chain minted block k.
func (n *clockNet) mintedAt(k uint64) time.Time {
	return n.t0.Add(time.Duration(k) * n.mint)
}

// lag is how long after its mint a timed chain's block k first came in an
// answer; ok false when it never did.
func (n *clockNet) lag(k uint64) (time.Duration, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	at, ok := n.came[k]
	return at.Sub(n.mintedAt(k)), ok
}

func (n *clockNet) EvmHashVoters(string, time.Duration) HashVoters {
	var ids []string
	for _, u := range n.ups {
		ids = append(ids, u.Id())
	}
	return HashVoters{Voters: ids, Hash: ids, Need: 1}
}

// vote is id's fetch, sent at sent, of block num, through intake.
func (n *clockNet) vote(id string, num uint64, sent time.Time) json.RawMessage {
	raw := testHeader(num, testHash("c", num), testHash("c", num-1))
	n.serve(num, testHash("c", num), raw)
	h, err := parseChainHeader(raw)
	if err == nil {
		n.c.observeSource(id, h, sent, HeaderPolled)
	}
	return raw
}

func (n *clockNet) EvmAskHead(ctx context.Context, id string, _ common.HeadNeed, _ time.Duration, _ time.Time, reason common.AskReason) common.HeadAnswer {
	sent := time.Now().Add(-n.rtt[id])
	queryAt := time.Now()
	if n.realDelay {
		sent = time.Now()
		queryAt = sent
		if d := n.rtt[id]; d > 0 {
			timer := time.NewTimer(d)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return common.HeadAnswer{Outcome: common.AskFetched, At: sent, Err: ctx.Err()}
			}
		}
	}
	n.mu.Lock()
	if reason == common.AskClock {
		n.asks[id]++
	}
	if n.mint > 0 {
		now := time.Now()
		num := uint64(queryAt.Sub(n.t0) / n.mint)
		if n.halt > 0 {
			num = min(num, n.halt)
		}
		for k := n.top + 1; k <= num; k++ {
			n.came[k] = now
			n.serve(k, testHash("c", k), testHeader(k, testHash("c", k), testHash("c", k-1)))
		}
		n.top = max(n.top, num)
		n.mu.Unlock()
		raw := n.vote(id, num, sent)
		return common.HeadAnswer{Outcome: common.AskFetched, At: sent, Next: sent.Add(time.Hour), Header: askedHeader(raw)}
	}
	owed := n.owed
	n.owed = nil
	switch {
	case n.trail[id] == 0:
		n.top++
	case owed == nil:
		n.top++
		n.owed = &owedVote{id: n.lead, num: n.top, sent: sent.Add(-n.trail[id])}
	}
	num := n.top
	if n.owed != nil {
		num--
	}
	n.mu.Unlock()
	if owed != nil {
		n.vote(owed.id, owed.num, owed.sent)
	}
	raw := n.vote(id, num, sent)
	return common.HeadAnswer{Outcome: common.AskFetched, At: sent, Next: sent.Add(time.Hour), Header: askedHeader(raw)}
}

// EvmFetchHeld answers a block fetch by number with no block: the tests
// that send one read the clock's plan, not the fetch's answer.
func (n *clockNet) EvmFetchHeld(context.Context, string, uint64) common.HeadAnswer {
	return common.HeadAnswer{Outcome: common.AskFetched, Err: errHeldNotFound}
}

// clockAsks runs the clock under read demand until it sent total fetches,
// and returns them per voter.
func (n *clockNet) clockAsks(t *testing.T, total int) map[string]int {
	got := map[string]int{}
	require.Eventually(t, func() bool {
		n.c.MarkRead()
		n.mu.Lock()
		defer n.mu.Unlock()
		sum := 0
		for id, k := range n.asks {
			got[id], sum = k, sum+k
		}
		return sum >= total
	}, 30*time.Second, 10*time.Millisecond)
	return got
}

// early is the clock's last rungs and tail rungs that answered early.
func (n *clockNet) early() float64 {
	var sum float64
	for _, u := range n.ups {
		for _, kind := range []string{"probe", "retry"} {
			sum += testutil.ToFloat64(telemetry.MetricHeadClockTotal.WithLabelValues(n.c.projectId(), n.c.networkLabel(), n.c.laneLabel(), u.Id(), kind, "early"))
		}
	}
	return sum
}

// The block clock's target (spec §6.8): a voter's poll interval is its
// operator's read budget for its head. Voters whose turn is due take the
// block's fetches as the ladder's rungs; with none due, the first fresh
// voter in selection order takes the block's one fetch. Each voter the
// clock has not measured takes one fetch, which measures its round trip.
func TestBlockClockTarget(t *testing.T) {
	t.Run("voters polled every block take its turns, not the faster one polled every 10 s", func(t *testing.T) {
		n := newClockNet(t, "evm:clock-turns",
			laneVoter{id: "vendor-a", interval: 10 * time.Second, rtt: 100 * time.Millisecond, polled: true},
			laneVoter{id: "node-a", interval: 500 * time.Millisecond, rtt: 300 * time.Millisecond},
			laneVoter{id: "node-b", interval: 500 * time.Millisecond, rtt: 350 * time.Millisecond},
		)
		got := n.clockAsks(t, 20)
		assert.LessOrEqual(t, got["vendor-a"], 3, "a voter polled every 10 s takes about no fetch: %v", got)
		assert.GreaterOrEqual(t, got["node-a"], 7, "each voter polled every block takes its turns: %v", got)
		assert.GreaterOrEqual(t, got["node-b"], 7, "each voter polled every block takes its turns: %v", got)
	})

	t.Run("with no turn due the first cadence-capable fresh voter in selection order takes the block's one fetch", func(t *testing.T) {
		n := newClockNet(t, "evm:clock-fallback",
			laneVoter{id: "vendor-primary", interval: 10 * time.Second, rtt: 300 * time.Millisecond, polled: true},
			laneVoter{id: "vendor-fast", interval: 10 * time.Second, rtt: 20 * time.Millisecond, polled: true},
		)
		got := n.clockAsks(t, 10)
		assert.Equal(t, 0, got["vendor-fast"], "the lower-ranked faster voter takes no fetch while the policy-first voter is fresh and sustains cadence: %v", got)
		assert.GreaterOrEqual(t, got["vendor-primary"], 9, "the policy-first voter takes the fetches: %v", got)
	})

	t.Run("timed fixed-cadence lane keeps cadence-capable policy-first primary with bounded lag and no skipped blocks", func(t *testing.T) {
		const chainBT = 100 * time.Millisecond
		n := newClockNet(t, "evm:clock-timed-primary",
			laneVoter{id: "vendor-primary", interval: 10 * time.Second, rtt: 45 * time.Millisecond, polled: true},
			laneVoter{id: "vendor-fast", interval: 10 * time.Second, rtt: 10 * time.Millisecond, polled: true},
		)
		n.realDelay = true
		n.mintEvery(chainBT)
		require.Eventually(t, func() bool {
			n.c.MarkRead()
			return n.sampledAt() > 0
		}, 10*time.Second, 10*time.Millisecond)
		sampled := n.sampledAt()
		require.Eventually(t, func() bool {
			n.c.MarkRead()
			h, ok := n.c.View().Head()
			return ok && h.Number >= sampled+2
		}, 10*time.Second, 10*time.Millisecond)
		hStart, ok := n.c.View().Head()
		require.True(t, ok)
		startBlock := hStart.Number
		n.mu.Lock()
		basePrimary, baseFast := n.asks["vendor-primary"], n.asks["vendor-fast"]
		n.mu.Unlock()
		require.Eventually(t, func() bool {
			n.c.MarkRead()
			h, ok := n.c.View().Head()
			return ok && h.Number >= startBlock+15
		}, 10*time.Second, 15*time.Millisecond)
		n.mu.Lock()
		gotPrimary := n.asks["vendor-primary"] - basePrimary
		gotFast := n.asks["vendor-fast"] - baseFast
		n.mu.Unlock()
		assert.GreaterOrEqual(t, gotPrimary, 8, "cadence-capable policy-first primary must stay selected under real delays (primary=%d fast=%d)", gotPrimary, gotFast)
		assert.LessOrEqual(t, gotFast, 2, "lower-priority fast voter must not steal steady-state probes (primary=%d fast=%d)", gotPrimary, gotFast)
		var lags []time.Duration
		for k := startBlock + 2; k <= startBlock+14; k++ {
			if l, ok := n.lag(k); ok {
				lags = append(lags, l)
			}
		}
		require.GreaterOrEqual(t, len(lags), 8, "steady-state blocks must be sighted with no collapse in cadence (primary=%d fast=%d lags=%v)", gotPrimary, gotFast, lags)
		slices.Sort(lags)
		assert.LessOrEqual(t, lags[len(lags)/2], 2*chainBT, "median sight lag stays bounded with 45ms primary on 100ms blocks: %v", lags)
	})

	t.Run("an over-cadence due turn is kept as a vote at sight rather than becoming the sole forecast rung", func(t *testing.T) {
		const chainBT = 100 * time.Millisecond
		n := newClockNet(t, "evm:clock-due-over-cadence-alone",
			laneVoter{id: "vendor-slow-due", interval: chainBT, rtt: 160 * time.Millisecond},
			laneVoter{id: "vendor-fast-peer", interval: 10 * time.Second, rtt: 15 * time.Millisecond, polled: true},
		)
		n.realDelay = true
		n.mintEvery(chainBT)
		require.Eventually(t, func() bool {
			n.c.MarkRead()
			return n.sampledAt() > 0
		}, 10*time.Second, 10*time.Millisecond)
		sampled := n.sampledAt()
		require.Eventually(t, func() bool {
			n.c.MarkRead()
			h, ok := n.c.View().Head()
			return ok && h.Number >= sampled+2
		}, 10*time.Second, 10*time.Millisecond)
		hStart, ok := n.c.View().Head()
		require.True(t, ok)
		startBlock := hStart.Number
		n.mu.Lock()
		baseFast := n.asks["vendor-fast-peer"]
		n.mu.Unlock()
		require.Eventually(t, func() bool {
			n.c.MarkRead()
			h, ok := n.c.View().Head()
			return ok && h.Number >= startBlock+15
		}, 10*time.Second, 15*time.Millisecond)
		n.mu.Lock()
		gotFast := n.asks["vendor-fast-peer"] - baseFast
		n.mu.Unlock()
		assert.GreaterOrEqual(t, gotFast, 8, "with no voter with budget that keeps cadence, the cadence-capable peer must take forecast probes instead of letting the 160ms due turn hold the 100ms lane (fast=%d)", gotFast)
		var lags []time.Duration
		for k := startBlock + 2; k <= startBlock+14; k++ {
			if l, ok := n.lag(k); ok {
				lags = append(lags, l)
			}
		}
		require.GreaterOrEqual(t, len(lags), 8, "steady-state blocks must be sighted when slow due turn votes at sight: %v", lags)
		slices.Sort(lags)
		assert.LessOrEqual(t, lags[len(lags)/2], 2*chainBT, "median sight lag stays bounded when slow due turn votes at sight: %v", lags)
	})

	t.Run("an over-cadence due turn is kept as a vote at sight, and the voter with budget takes the forecast probes", func(t *testing.T) {
		const chainBT = 100 * time.Millisecond
		n := newClockNet(t, "evm:clock-due-over-cadence",
			laneVoter{id: "vendor-slow-due", interval: chainBT, rtt: 160 * time.Millisecond},
			laneVoter{id: "vendor-fast-peer", interval: 10 * time.Second, rtt: 15 * time.Millisecond, polled: true},
			laneVoter{id: "free-fast", interval: chainBT, rtt: 15 * time.Millisecond},
		)
		n.realDelay = true
		n.mintEvery(chainBT)
		require.Eventually(t, func() bool {
			n.c.MarkRead()
			return n.sampledAt() > 0
		}, 10*time.Second, 10*time.Millisecond)
		sampled := n.sampledAt()
		require.Eventually(t, func() bool {
			n.c.MarkRead()
			h, ok := n.c.View().Head()
			return ok && h.Number >= sampled+2
		}, 10*time.Second, 10*time.Millisecond)
		hStart, ok := n.c.View().Head()
		require.True(t, ok)
		startBlock := hStart.Number
		n.mu.Lock()
		baseFast, baseFree := n.asks["vendor-fast-peer"], n.asks["free-fast"]
		n.mu.Unlock()
		require.Eventually(t, func() bool {
			n.c.MarkRead()
			h, ok := n.c.View().Head()
			return ok && h.Number >= startBlock+15
		}, 10*time.Second, 15*time.Millisecond)
		n.mu.Lock()
		gotFast, gotFree := n.asks["vendor-fast-peer"]-baseFast, n.asks["free-fast"]-baseFree
		n.mu.Unlock()
		assert.GreaterOrEqual(t, gotFree, 8, "the cadence-capable voter with budget must take the forecast probes, not the 160ms due turn (free=%d)", gotFree)
		assert.LessOrEqual(t, gotFast, 2, "the voter polled every 10 s is asked only when no voter with budget is free (fast=%d)", gotFast)
		var lags []time.Duration
		for k := startBlock + 2; k <= startBlock+14; k++ {
			if l, ok := n.lag(k); ok {
				lags = append(lags, l)
			}
		}
		require.GreaterOrEqual(t, len(lags), 8, "steady-state blocks must be sighted when slow due turn votes at sight: %v", lags)
		slices.Sort(lags)
		assert.LessOrEqual(t, lags[len(lags)/2], 2*chainBT, "median sight lag stays bounded when slow due turn votes at sight: %v", lags)
	})

	t.Run("a policy-first voter whose RTT exceeds block time yields sole probe to a cadence-capable voter", func(t *testing.T) {
		const chainBT = 100 * time.Millisecond
		n := newClockNet(t, "evm:clock-over-cadence",
			laneVoter{id: "vendor-over-bt", interval: 10 * time.Second, rtt: 160 * time.Millisecond, polled: true},
			laneVoter{id: "vendor-keeps-up", interval: 10 * time.Second, rtt: 15 * time.Millisecond, polled: true},
		)
		n.realDelay = true
		n.mintEvery(chainBT)
		// Wait until block time is sampled AND the cold-start 1s probe finishes
		// so steady-state bt=100ms planning is active.
		require.Eventually(t, func() bool {
			n.c.MarkRead()
			return n.sampledAt() > 0
		}, 10*time.Second, 10*time.Millisecond)
		sampled := n.sampledAt()
		require.Eventually(t, func() bool {
			n.c.MarkRead()
			h, ok := n.c.View().Head()
			return ok && h.Number >= sampled+2
		}, 10*time.Second, 10*time.Millisecond)
		hStart, ok := n.c.View().Head()
		require.True(t, ok)
		startBlock := hStart.Number
		n.mu.Lock()
		baseSlow, baseFast := n.asks["vendor-over-bt"], n.asks["vendor-keeps-up"]
		n.mu.Unlock()
		// Keep continuous demand across 15 steady-state blocks (~1.5s).
		require.Eventually(t, func() bool {
			n.c.MarkRead()
			h, ok := n.c.View().Head()
			return ok && h.Number >= startBlock+15
		}, 10*time.Second, 15*time.Millisecond)
		n.mu.Lock()
		afterAsksSlow := n.asks["vendor-over-bt"] - baseSlow
		afterAsksFast := n.asks["vendor-keeps-up"] - baseFast
		n.mu.Unlock()
		assert.GreaterOrEqual(t, afterAsksFast, 8, "cadence-capable voter must take steady-state probes when primary RTT > bt (slow=%d fast=%d)", afterAsksSlow, afterAsksFast)
		assert.LessOrEqual(t, afterAsksSlow, 2, "primary whose RTT exceeds bt must not hold the sole probe after measurement (slow=%d fast=%d)", afterAsksSlow, afterAsksFast)
		// Verify steady-state blocks arrive within a tight freshness budget.
		var lags []time.Duration
		for k := startBlock + 2; k <= startBlock+14; k++ {
			if l, ok := n.lag(k); ok {
				lags = append(lags, l)
			}
		}
		require.GreaterOrEqual(t, len(lags), 8, "steady-state blocks must be sighted once fast voter takes probes: %v", lags)
		slices.Sort(lags)
		assert.LessOrEqual(t, lags[len(lags)/2], 2*chainBT, "median sight lag should stay bounded once fast voter takes probes: %v", lags)
	})

	// node-a has the lowest round trip but gets each block 0.3 block after
	// node-b: its answers come early, and node-b's fetch sent before node-a's
	// brought the block, so node-a lagged whichever answer arrived first.
	t.Run("a voter trailing by 0.3 block is marked late and stops taking the block's fetch", func(t *testing.T) {
		n := newClockNet(t, "evm:clock-trail",
			laneVoter{id: "node-a", interval: 10 * time.Second, rtt: 100 * time.Millisecond, trail: 150 * time.Millisecond, polled: true},
			laneVoter{id: "node-b", interval: 10 * time.Second, rtt: 120 * time.Millisecond, polled: true},
		)
		got := n.clockAsks(t, 14)
		assert.LessOrEqual(t, got["node-a"], 4, "the trailing voter stops taking fetches once marked late: %v", got)
		assert.GreaterOrEqual(t, got["node-b"], 10, "the voter that does not trail takes them: %v", got)
		assert.LessOrEqual(t, n.early(), 2.0, "early answers stop with the trailing target: %v", got)
	})

	// A held read's miss gives a voter the clock never fetched its first
	// bound, a lack: no evidence it holds a block, so no rung's credit.
	// Ranked on its 5 ms lack alone, it took the probe ahead of a measured
	// holder 30 ms away that holds blocks 250 ms after their sight.
	t.Run("a voter whose only bound is a lack gets no rung's credit", func(t *testing.T) {
		var c headClock
		c.reset()
		c.sampleRTT("v-good", 30*time.Millisecond)
		c.bound("v-good", 250*time.Millisecond, true)
		c.bound("v-lag", 5*time.Millisecond, false)
		assert.Equal(t, 250*time.Millisecond, c.bestHeldWait([]clockCandidate{{id: "v-good"}, {id: "v-lag"}}), "the measured holder's held wait")
		assert.True(t, c.ups["v-good"].measured())
		assert.False(t, c.ups["v-lag"].measured())
	})

	// A by-hash answer above the view proves block 6 (spec §6.8 proof
	// probe): its voter's fetch of 6 by number (held) takes the ladder's
	// place, so 6's sight moves no offset and skips no probe. Taken for
	// the ladder's, each such sight stepped the offset down and counted a
	// skipped probe. One that only took the tail's place, S_k having
	// answered below 6 (kEarly), moves it up as the tail's fetch would;
	// on a cache-fed lane the cache's poll brings 6, so the proof only
	// moves the planned probe of its voter to now.
	for _, tc := range []struct {
		name   string
		via    HeaderKind
		kEarly bool
		kinds  []string // the fires the proof sent
		moved  float64  // the offset's move at 6's sight
	}{
		{"a proof's held fetch moves no offset", HeaderPolled, false, []string{"held"}, 0},
		{"a held fetch after an early S_k moves the offset up", HeaderPolled, true, []string{"held"}, 32.0 / 400},
		{"a cache-fed lane's proof sends no held fetch", HeaderCached, false, nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newClockNet(t, "evm:clock-proof", laneVoter{id: "node-a", interval: 500 * time.Millisecond, rtt: 20 * time.Millisecond})
			bt := 500 * time.Millisecond
			var kinds []string
			var rungs []clockRung
			var moved float64
			var skips int
			n.c.mb.put(trackerMsg{kind: msgCall, fn: func() {
				c := &n.c.clock
				start := time.Now().Add(-5 * bt)
				for k := uint64(1); k <= 5; k++ {
					at := start.Add(time.Duration(k-1) * bt)
					c.saw(k, at, at, tc.via, bt, 0)
				}
				c.bound("node-a", 0, true)
				cands := n.c.clockCandidates()
				c.target = 6
				n.c.plan(cands, time.Now(), bt, 0)
				c.kEarly = tc.kEarly
				off := c.off
				now := time.Now()
				c.proven, c.provenBy, c.provenHeld, c.provenAt = 6, "node-a", true, now
				n.c.proveTarget(cands, now, bt)
				for _, f := range c.sent {
					kinds = append(kinds, f.kind)
				}
				rungs = slices.Clone(c.rungs)
				c.saw(6, time.Now(), now, HeaderHeld, bt, 0)
				moved, skips = c.off-off, c.skips
			}})
			n.c.Sync(t.Context())
			assert.Equal(t, tc.kinds, kinds, "the fires the proof sent")
			if tc.via == HeaderCached {
				require.Len(t, rungs, 1)
				assert.Equal(t, "node-a", rungs[0].id, "the planned probe stands, moved to now")
				assert.False(t, rungs[0].at.After(time.Now()), "the planned probe stands, moved to now")
				return
			}
			assert.InDelta(t, tc.moved, moved, 1e-9, "the held fetch's sight moves the offset only after an early S_k")
			assert.Zero(t, skips, "the held fetch skipped no probe")
		})
	}

	// A halted chain under demand: no new target clears the fires sent,
	// while tail rungs go at the turn rate, 4 a second here. Kept once
	// answered, they grew without bound, each scanned at every batch.
	t.Run("a halted chain keeps no answered fire", func(t *testing.T) {
		n := newClockNet(t, "evm:clock-halt",
			laneVoter{id: "node-a", interval: 30 * time.Second, rtt: 20 * time.Millisecond},
			laneVoter{id: "node-b", interval: 30 * time.Second, rtt: 20 * time.Millisecond},
		)
		n.mintEvery(250 * time.Millisecond)
		require.Eventually(t, func() bool {
			n.c.MarkRead()
			return n.sampledAt() > 0
		}, 15*time.Second, 10*time.Millisecond)
		asks := func() int {
			n.mu.Lock()
			defer n.mu.Unlock()
			sum := 0
			for _, k := range n.asks {
				sum += k
			}
			return sum
		}
		n.mu.Lock()
		n.halt = n.top
		n.mu.Unlock()
		before := asks()
		var most, k int
		for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			n.c.MarkRead()
			n.c.mb.put(trackerMsg{kind: msgCall, fn: func() {
				most, k = max(most, len(n.c.clock.sent)), n.c.clock.k
			}})
			n.c.Sync(t.Context())
		}
		assert.GreaterOrEqual(t, asks()-before, 8, "the clock fetches on through the halt")
		assert.LessOrEqual(t, most, k+2, "fires kept at most")
	})

	// A slot chain's rungs (planArrival): node-b's rung sights the target a
	// step before node-a's probe, but node-a is 130 ms further away, so its
	// probe is sent 80 ms before node-b's rung. Laid in sight order, the
	// clock held the probe for that rung: both went at once, node-a's 80 ms
	// late.
	t.Run("a slot chain's fires go in send order", func(t *testing.T) {
		n := newClockNet(t, "evm:clock-arrival-order",
			laneVoter{id: "node-a", interval: 2 * time.Second, rtt: 150 * time.Millisecond},
			laneVoter{id: "node-b", interval: 2 * time.Second, rtt: 20 * time.Millisecond},
		)
		sk := time.Now().Add(time.Second)
		var sent []string
		n.c.mb.put(trackerMsg{kind: msgCall, fn: func() {
			c := &n.c.clock
			c.sampleRTT("node-a", 150*time.Millisecond)
			c.sampleRTT("node-b", 20*time.Millisecond)
			c.bound("node-b", 300*time.Millisecond, true)
			cands := n.c.clockCandidates()
			n.c.planArrival(cands, time.Now(), 2*time.Second, sk)
			n.c.climb(cands, sk.Add(-150*time.Millisecond), 2*time.Second)
			for _, f := range c.sent {
				sent = append(sent, f.id+":"+f.kind)
			}
		}})
		n.c.Sync(t.Context())
		assert.Equal(t, []string{"node-a:probe"}, sent, "at node-a's send time its probe goes, alone")
	})
}

// A cold instance reads the block time as health.ColdBlockTime (1 s)
// until the network's first sample (spec §6.7). Under eth_blockNumber
// reads from the start, each block after the sample comes within a block
// of its mint, plus the cold 1 s while a fetch planned before the sample
// stands. Laid and spaced by the cold 1 s, a 3 s chain's first sights
// came two slots late and the sample put the next fetch three blocks out;
// a 0.25 s chain's plans went seconds out (#1426: 12 s blocks, 145 s).
func TestBlockClockColdStart(t *testing.T) {
	for _, tc := range []struct {
		bt     time.Duration
		blocks uint64 // checked after the sample
	}{
		{3 * time.Second, 2},
		{250 * time.Millisecond, 8},
	} {
		t.Run(tc.bt.String()+" blocks", func(t *testing.T) {
			n := newClockNet(t, "evm:clock-cold-"+tc.bt.String(),
				laneVoter{id: "node-a", interval: 30 * time.Second, rtt: 30 * time.Millisecond},
				laneVoter{id: "node-b", interval: 30 * time.Second, rtt: 30 * time.Millisecond},
			)
			n.mintEvery(tc.bt)
			var last uint64
			for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
				n.c.LatestRead(t.Context(), true)
				if s := n.sampledAt(); s > 0 {
					last = s + tc.blocks
					if _, ok := n.lag(last); ok {
						break
					}
				}
			}
			require.NotZero(t, last, "the block time was sampled")
			for k := last - tc.blocks + 1; k <= last; k++ {
				lag, ok := n.lag(k)
				require.True(t, ok, "block %d never came: the clock fetched nothing after the sample", k)
				bound := tc.bt + health.ColdBlockTime
				if k == last {
					bound = tc.bt
				}
				assert.Less(t, lag, bound, "block %d came %v after its mint", k, lag)
			}
		})
	}

	// Every voter backs off at the start (spec §6.8 candidates): the cold
	// clock lays no fire, so it looks again a block later and fetches once
	// the backoff ends. Disarmed, nothing woke it until the next poll, 30
	// s here, or a read 2 W after this one.
	t.Run("voters backing off at the start", func(t *testing.T) {
		n := newClockNet(t, "evm:clock-cold-backoff",
			laneVoter{id: "node-a", interval: 30 * time.Second, rtt: 30 * time.Millisecond, backoff: 300 * time.Millisecond},
			laneVoter{id: "node-b", interval: 30 * time.Second, rtt: 30 * time.Millisecond, backoff: 300 * time.Millisecond},
		)
		n.c.LatestRead(t.Context(), true)
		assert.Eventually(t, func() bool {
			n.mu.Lock()
			defer n.mu.Unlock()
			return n.asks["node-a"]+n.asks["node-b"] > 0
		}, 2*time.Second, 10*time.Millisecond, "the clock fetches within 2 s of a read, once the backoff ends")
	})

	// A voter's hash age that passed W a moment before each read of the
	// voters (a lane age a lagging group froze, voters a recovered panic
	// left unread) does not spin rearm.
	t.Run("a passed deadline that stands ticks once", func(t *testing.T) {
		n := &staleNext{clockNet: newClockNet(t, "evm:clock-stale-next",
			laneVoter{id: "node-a", interval: 30 * time.Second, rtt: 30 * time.Millisecond})}
		c := newChainTracker(t.Context(), n, 32, 0, "", "", "", nil, newFetchScheduler(t.Context(), n))
		c.mb.put(trackerMsg{kind: msgTick})
		time.Sleep(300 * time.Millisecond)
		assert.LessOrEqual(t, n.reads.Load(), int32(3), "batches in 300 ms")
	})

	// Deadlines that pass during consecutive batches each still arm a wake,
	// whereas a deadline already past before batchStart is ignored.
	t.Run("rearm ticks consecutive deadlines passed during batches", func(t *testing.T) {
		n := newClockNet(t, "evm:rearm-batch-start",
			laneVoter{id: "node-a", interval: 30 * time.Second, rtt: 30 * time.Millisecond})
		c := newChainTracker(t.Context(), n, 32, 0, "", "", "", nil, newFetchScheduler(t.Context(), n))
		onTracker(c, func() {
			// Batch 1: deadline passed during the batch -> armed.
			start1 := time.Now().Add(-5 * time.Millisecond)
			c.clock.nextAt = start1.Add(2 * time.Millisecond)
			c.rearm(start1)
			assert.False(t, c.wakeAt.IsZero(), "first deadline passing during batch arms wake")

			// Batch 2: another deadline passed during this batch -> also armed.
			start2 := time.Now().Add(-5 * time.Millisecond)
			c.clock.nextAt = start2.Add(2 * time.Millisecond)
			c.rearm(start2)
			assert.False(t, c.wakeAt.IsZero(), "second consecutive deadline passing during batch arms wake")

			// Batch 3: deadline already past before batchStart -> ignored (no spin).
			start3 := time.Now()
			c.clock.nextAt = start3.Add(-2 * time.Millisecond)
			c.rearm(start3)
			assert.True(t, c.wakeAt.IsZero(), "stale deadline before batchStart does not arm wake")
		})
	})
}

// staleNext is a lane whose every read of its voters says a voter's hash
// age passed W a millisecond before.
type staleNext struct {
	*clockNet
	reads atomic.Int32
}

func (n *staleNext) EvmHashVoters(selector string, w time.Duration) HashVoters {
	n.reads.Add(1)
	hv := n.clockNet.EvmHashVoters(selector, w)
	hv.Next = time.Now().Add(-time.Millisecond)
	return hv
}

// edgeNet is a lane of one voter with 500 ms blocks whose head Asks wait
// until answer closes, then answer block 10 over the 4 blocks the pins
// lack, which the walk links: an idle edge's fetch slower than its hedge,
// with no other voter to hedge it with.
type edgeNet struct {
	*servedChain
	ups    []common.Upstream
	c      *ChainTracker
	answer chan struct{}
	wokeAt atomic.Int64
}

func (n *edgeNet) PollDemandWokeAt() int64 { return n.wokeAt.Load() }

func (n *edgeNet) EvmAllUpstreams(context.Context) []common.Upstream { return n.ups }

func (n *edgeNet) EvmBlockTime() time.Duration { return 500 * time.Millisecond }

func (n *edgeNet) EvmHashVoters(string, time.Duration) HashVoters {
	return HashVoters{Voters: []string{"node-a"}, Hash: []string{"node-a"}, Need: 1}
}

func (n *edgeNet) EvmAskHead(ctx context.Context, id string, _ common.HeadNeed, _ time.Duration, _ time.Time, _ common.AskReason) common.HeadAnswer {
	sent := time.Now()
	select {
	case <-n.answer:
	case <-ctx.Done():
		return common.HeadAnswer{Outcome: common.AskFetched, Err: ctx.Err()}
	}
	for k := uint64(6); k <= 10; k++ {
		n.serve(k, testHash("c", k), testHeader(k, testHash("c", k), testHash("c", k-1)))
	}
	raw := testHeader(10, testHash("c", 10), testHash("c", 9))
	if h, err := parseChainHeader(raw); err == nil {
		n.c.observeSource(id, h, sent, HeaderPolled)
	}
	return common.HeadAnswer{Outcome: common.AskFetched, At: sent, Next: sent.Add(time.Hour), Header: askedHeader(raw)}
}

// The idle edge's fetch ends the edge only by its answer (spec §6.8): its
// hedge, with the one voter busy, left the edge open, so the read waits
// for the head the fetch brings, at most W. Ended at the hedge, the read
// served the view from before the idle spell. A head number read waits
// only after a quiet-spell wake, until a non-held head report or an idle
// edge completes since the wake (§6.8 poll demand); on a busy network it
// answers at once even when the view's block timestamp is old.
func TestIdleEdgeWaitsForItsHedgedFetch(t *testing.T) {
	w := health.FreshnessWindow(500 * time.Millisecond)
	// The walk's fetch of 9 answers this long after the edge's answer:
	// the edge's head reaches the view only then.
	const walk = 200 * time.Millisecond
	for _, tc := range []struct {
		name          string
		answer        time.Duration // 0: never within the read
		head          uint64
		from          time.Duration
		to            time.Duration
		number        bool
		wokeAfterSeed bool
		heldAfterWake bool
	}{
		{"ends once the view reaches the fetch's answer", time.Second, 10, time.Second + walk, w, false, false, false},
		{"ends at W without one", 0, 5, w, w + time.Second, false, false, false},
		{"a head number after a quiet-spell wake waits too", time.Second, 10, time.Second + walk, w, true, true, false},
		{"a held block after a wake does not end the head number wait", time.Second, 10, time.Second + walk, w, true, true, true},
		{"a head number on a busy network does not wait", 0, 5, 0, 100 * time.Millisecond, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := &edgeNet{servedChain: newServedChain(t, "evm:edge-hedge"), answer: make(chan struct{})}
			if !tc.wokeAfterSeed {
				n.wokeAt.Store(time.Now().UnixNano())
			}
			u := common.NewFakeUpstream("node-a", common.WithEvmStatePoller(common.NewFakeEvmStatePoller(0, 0)))
			u.Config().Evm = &common.EvmUpstreamConfig{StatePollerInterval: common.Duration(30 * time.Second)}
			n.ups = []common.Upstream{u}
			n.c = newChainTracker(t.Context(), n, 32, 0, "", "", "", nil, newFetchScheduler(t.Context(), n))
			// Open a tap so the tracker extends history and walks the 4-block gap
			// 5 -> 10 (unserved HTTP-only lanes re-anchor multi-block gaps directly).
			t.Cleanup(n.c.Want(indexer.ReadOpts{}))
			t.Cleanup(func() {
				select {
				case <-n.answer:
				default:
					close(n.answer)
				}
			})
			for k := uint64(1); k <= 5; k++ {
				h, err := parseChainHeader(testHeader(k, testHash("c", k), testHash("c", k-1)))
				require.NoError(t, err)
				n.c.observeSource("node-a", h, time.Now(), HeaderPolled)
			}
			n.c.Sync(t.Context())
			require.Equal(t, uint64(5), n.c.state.Load().viewHead().number)
			if tc.wokeAfterSeed {
				time.Sleep(time.Millisecond)
				n.wokeAt.Store(time.Now().UnixNano())
			}
			if tc.heldAfterWake {
				h6, err := parseChainHeader(testHeader(6, testHash("c", 6), testHash("c", 5)))
				require.NoError(t, err)
				n.c.observeSource("node-a", h6, time.Now(), HeaderHeld)
				n.c.Sync(t.Context())
			}

			if tc.answer > 0 {
				n.hold("0x9")
				time.AfterFunc(tc.answer, func() { close(n.answer) })
				time.AfterFunc(tc.answer+walk, func() { n.release("0x9") })
			}
			start := time.Now()
			n.c.LatestRead(t.Context(), tc.number)
			took := time.Since(start)
			assert.GreaterOrEqual(t, took, tc.from, "the read waits for the edge")
			assert.Less(t, took, tc.to)
			assert.Equal(t, tc.head, n.c.state.Load().viewHead().number, "the view the read serves")
		})
	}
}

func TestHeadClockSelectionOrder(t *testing.T) {
	const bt = 250 * time.Millisecond // bt/4 = 62.5ms

	makeClock := func() (*ChainTracker, []clockCandidate) {
		n := newClockNet(t, "evm:clock-order",
			laneVoter{id: "cheap-a", interval: 10 * time.Second, rtt: 150 * time.Millisecond, polled: true},
			laneVoter{id: "cheap-b", interval: 10 * time.Second, rtt: 120 * time.Millisecond, polled: true},
			laneVoter{id: "expensive-fast", interval: 10 * time.Second, rtt: 15 * time.Millisecond, polled: true},
		)
		cands := []clockCandidate{
			{id: "cheap-a", interval: 10 * time.Second, poller: justAsked{common.NewFakeEvmStatePoller(0, 0)}},
			{id: "cheap-b", interval: 10 * time.Second, poller: justAsked{common.NewFakeEvmStatePoller(0, 0)}},
			{id: "expensive-fast", interval: 10 * time.Second, poller: justAsked{common.NewFakeEvmStatePoller(0, 0)}},
		}
		c := &n.c.clock
		c.voter("cheap-a").rtt, c.voter("cheap-a").samples = 150*time.Millisecond, 1
		c.voter("cheap-b").rtt, c.voter("cheap-b").samples = 120*time.Millisecond, 1
		c.voter("expensive-fast").rtt, c.voter("expensive-fast").samples = 15*time.Millisecond, 1
		c.bound("cheap-a", 10*time.Millisecond, true)
		c.bound("cheap-b", 10*time.Millisecond, true)
		c.bound("expensive-fast", 0, true)
		return n.c, cands
	}

	t.Run("pick, byFreshness, aheadVoter, and edgeVoters preserve selection order despite lower expensive RTT", func(t *testing.T) {
		tr, cands := makeClock()
		tr.voters.Need = 2
		c := &tr.clock

		picked, ok := c.pick(cands, bt)
		require.True(t, ok)
		assert.Equal(t, "cheap-a", picked.id)
		now := time.Now()
		probe := c.planProbe(cands, now.Add(bt), bt, 0)
		assert.Equal(t, "cheap-a", probe.id)
		assert.Equal(t, now.Add(bt-150*time.Millisecond), probe.at)
		ahead, _ := c.aheadVoter(cands, now, bt)
		assert.Equal(t, "cheap-a", ahead)

		order := c.byFreshness(cands, c.bestHeldWait(cands), bt)
		assert.Equal(t, []string{"cheap-a", "cheap-b", "expensive-fast"}, []string{order[0].id, order[1].id, order[2].id})

		// Idle edge second voter picks cheap-b (policy-second), not expensive-fast.
		assert.Equal(t, []string{"cheap-b"}, tr.edgeVoters(cands, "cheap-a", now, bt))

		// When cheap-a is busy (in-flight / hedged), failover picks cheap-b before expensive-fast.
		c.voter("cheap-a").out = &clockFire{id: "cheap-a"}
		picked, ok = c.pick(cands, bt)
		require.True(t, ok)
		assert.Equal(t, "cheap-b", picked.id)
		ahead, _ = c.aheadVoter(cands, now, bt)
		assert.Equal(t, "cheap-b", ahead)

		// When both cheap voters are busy, failover reaches expensive-fast.
		c.voter("cheap-b").out = &clockFire{id: "cheap-b"}
		picked, ok = c.pick(cands, bt)
		require.True(t, ok)
		assert.Equal(t, "expensive-fast", picked.id)
	})

	t.Run("trailing policy-first voter (> bt/4 heldWait) demotes behind fresh voters and recovers when fresh", func(t *testing.T) {
		tr, cands := makeClock()
		c := &tr.clock

		// cheap-a trails by 100ms (> bt/4 = 62.5ms) while cheap-b and expensive-fast are fresh.
		c.bound("cheap-a", 100*time.Millisecond, false)
		picked, ok := c.pick(cands, bt)
		require.True(t, ok)
		assert.Equal(t, "cheap-b", picked.id, "fresh cheap-b beats trailing cheap-a and still beats expensive-fast")

		order := c.byFreshness(cands, c.bestHeldWait(cands), bt)
		assert.Equal(t, []string{"cheap-b", "expensive-fast", "cheap-a"}, []string{order[0].id, order[1].id, order[2].id})

		// Once cheap-a records a fresh held bound (> 0 and < lack/2), its old lack clears and it reclaims #1.
		c.bound("cheap-a", 10*time.Millisecond, true)
		picked, ok = c.pick(cands, bt)
		require.True(t, ok)
		assert.Equal(t, "cheap-a", picked.id)
	})

	t.Run("plan and cachedProbe do not disqualify a high-RTT cheap due turn as a laggard", func(t *testing.T) {
		tr, _ := makeClock()
		c := &tr.clock
		now := time.Now()
		c.target = 10
		c.sights = []clockSight{{number: 9, slot: 9, at: now.Add(-bt)}}
		c.fit = []clockSight{{number: 9, slot: 9, at: now.Add(-bt)}}

		// cheap-a (150ms RTT, 10ms heldWait) and expensive-fast (15ms RTT, 0ms heldWait) are both due.
		// Old score check compared 150+10=160ms vs 15+0+62.5=77.5ms and kicked cheap-a out of turns!
		dueCands := []clockCandidate{
			{id: "cheap-a", interval: 500 * time.Millisecond, poller: common.NewFakeEvmStatePoller(0, 0)},
			{id: "expensive-fast", interval: 10 * time.Second, poller: justAsked{common.NewFakeEvmStatePoller(0, 0)}},
		}
		tr.plan(dueCands, now, bt, 0)
		require.Len(t, c.rungs, 1)
		assert.Equal(t, "cheap-a", c.rungs[0].id, "high-RTT cheap due turn must not be disqualified by low-RTT expensive voter")
		assert.Empty(t, c.votes)

		// cachedProbe picks cheap-a in selection order even when dueTurns admits
		// BOTH voters (budget = 2 turns) and expensive-fast waited longer.
		bothDue := []clockCandidate{
			{id: "cheap-a", interval: 200 * time.Millisecond, poller: askedAt{common.NewFakeEvmStatePoller(0, 0), now.Add(-1 * time.Second)}},
			{id: "expensive-fast", interval: 200 * time.Millisecond, poller: askedAt{common.NewFakeEvmStatePoller(0, 0), now.Add(-5 * time.Second)}},
		}
		admitted, _ := c.dueTurns(bothDue, now.Add(25*time.Millisecond), bt)
		require.Len(t, admitted, 2, "test requires >=2 admitted due turns so cachedProbe chooses between them")
		require.Equal(t, "expensive-fast", admitted[0].id, "dueTurns must put longest-waiting expensive-fast first before inSelectionOrder")
		tr.cachedProbe(bothDue, now, now.Add(25*time.Millisecond), bt)
		require.Len(t, c.rungs, 1)
		assert.Equal(t, "cheap-a", c.rungs[0].id)
	})

	t.Run("plan ties forecast probe send time to its voter and fireRung reschedules on replacement", func(t *testing.T) {
		tr, cands := makeClock()
		now := time.Now()

		// Case 1: cheap-a (150ms) and cheap-b (120ms) are busy with votes at plan time,
		// so plan selects expensive-fast (15ms) and binds r.id = "expensive-fast".
		// When cheap-a frees up before fire time, fireRung keeps expensive-fast
		// instead of firing cheap-a with only 15ms of lead.
		var plannedID, firedID string
		var plannedAt1, sk1 time.Time
		tr.mb.put(trackerMsg{kind: msgCall, fn: func() {
			c := &tr.clock
			c.target = 10
			c.sights = []clockSight{{number: 9, slot: 9, at: now}}
			c.fit = []clockSight{{number: 9, slot: 9, at: now}}
			c.voter("cheap-a").out = &clockFire{id: "cheap-a", top: 9}
			c.voter("cheap-b").out = &clockFire{id: "cheap-b", top: 9}
			tr.plan(cands, now, bt, 0)
			if len(c.rungs) == 1 {
				plannedID, plannedAt1, sk1 = c.rungs[0].id, c.rungs[0].at, c.sk
				c.voter("cheap-a").out = nil
				c.voter("cheap-b").out = nil
				r := c.rungs[0]
				c.rungs = nil
				tr.fireRung(cands, r, plannedAt1, bt)
				if len(c.sent) == 1 {
					firedID = c.sent[0].id
				}
			}
		}})
		tr.Sync(t.Context())
		assert.Equal(t, "expensive-fast", plannedID)
		assert.Equal(t, sk1.Add(-15*time.Millisecond), plannedAt1)
		assert.Equal(t, "expensive-fast", firedID, "fireRung must honor planned voter whose RTT timed the rung")

		// Case 2: planned voter (cheap-a, 150ms) becomes busy by send time and
		// cheap-b is also busy, so replacement is expensive-fast (15ms). Instead
		// of sending 135ms early, fireRung reschedules to aim - 15ms (respecting floor).
		tr2, cands2 := makeClock()
		pace := 220 * time.Millisecond
		var (
			p2ID, reschedID       string
			p2Aim, p2Floor, gotAt time.Time
			sentLen, rungsLen     int
			stillScheduled        bool
		)
		tr2.mb.put(trackerMsg{kind: msgCall, fn: func() {
			c2 := &tr2.clock
			c2.target = 10
			c2.sights = []clockSight{{number: 9, slot: 9, at: now}}
			c2.fit = []clockSight{{number: 9, slot: 9, at: now}}
			c2.lastFire = now
			tr2.plan(cands2, now, bt, pace)
			if len(c2.rungs) == 1 {
				p2ID = c2.rungs[0].id
				plannedAt := c2.rungs[0].at
				p2Aim = c2.rungs[0].aim
				p2Floor = c2.rungs[0].floor
				c2.voter("cheap-a").out = &clockFire{id: "cheap-a", top: 9}
				c2.voter("cheap-b").out = &clockFire{id: "cheap-b", top: 9}
				r := c2.rungs[0]
				c2.rungs = nil
				tr2.fireRung(cands2, r, plannedAt, bt)
				sentLen = len(c2.sent)
				rungsLen = len(c2.rungs)
				if rungsLen == 1 {
					reschedID = c2.rungs[0].id
					gotAt = c2.rungs[0].at
				}
				stillScheduled = c2.scheduled
			}
		}})
		tr2.Sync(t.Context())
		assert.Equal(t, "cheap-a", p2ID)
		assert.Equal(t, now.Add(pace), p2Floor)
		assert.Zero(t, sentLen, "replacement with shorter RTT must not fire early")
		require.Equal(t, 1, rungsLen)
		assert.Equal(t, "expensive-fast", reschedID)
		wantAt := p2Aim.Add(-15 * time.Millisecond)
		if wantAt.Before(p2Floor) {
			wantAt = p2Floor
		}
		assert.Equal(t, wantAt, gotAt)
		assert.True(t, stillScheduled, "rescheduled probe must remain marked scheduled")

		// Case 3: paced lane with bt < RTT < pace (e.g. integrity follow paced at 1s
		// on a 250ms chain, primary RTT 400ms vs secondary 15ms). planProbe AND fireRung
		// must both evaluate against cadence = max(bt, pace) = 1s so fireRung keeps
		// the 400ms primary instead of replacing it with the 15ms secondary.
		tr3, cands3 := makeClock()
		paceSlow := time.Second
		var p3ID, f3ID string
		tr3.mb.put(trackerMsg{kind: msgCall, fn: func() {
			c3 := &tr3.clock
			c3.voter("cheap-a").rtt, c3.voter("cheap-a").samples = 400*time.Millisecond, 2
			c3.target = 10
			c3.sights = []clockSight{{number: 9, slot: 9, at: now}}
			c3.fit = []clockSight{{number: 9, slot: 9, at: now}}
			c3.lastFire = now
			tr3.plan(cands3, now, bt, paceSlow)
			if len(c3.rungs) == 1 {
				p3ID = c3.rungs[0].id
				r := c3.rungs[0]
				c3.rungs = nil
				tr3.fireRung(cands3, r, r.at, bt)
				if len(c3.sent) == 1 {
					f3ID = c3.sent[0].id
				}
			}
		}})
		tr3.Sync(t.Context())
		assert.Equal(t, "cheap-a", p3ID, "paced lane must plan primary when bt < RTT < pace")
		assert.Equal(t, "cheap-a", f3ID, "fireRung must keep primary using the same paced cadence")
	})

	t.Run("planArrival and addTail follow freshness-then-selection order", func(t *testing.T) {
		tr, cands := makeClock()
		c := &tr.clock
		sk := time.Now().Add(2 * time.Second)
		const slotBT = 2 * time.Second

		// No turn due on slot chain -> probe goes to cheap-a (policy-first), not expensive-fast.
		tr.planArrival(cands, time.Now(), slotBT, sk)
		require.Len(t, c.rungs, 1)
		assert.Equal(t, "cheap-a", c.rungs[0].id)
		assert.Equal(t, sk.Add(-150*time.Millisecond), c.rungs[0].at)

		// Tail retries cycle cheap-a -> cheap-b -> expensive-fast.
		c.rungs = nil
		c.ladder = true
		c.lastDone = time.Now()
		tr.addTail(cands, time.Now(), bt, false)
		tr.addTail(cands, time.Now(), bt, false)
		tr.addTail(cands, time.Now(), bt, false)
		require.Len(t, c.rungs, 3)
		assert.Equal(t, []string{"cheap-a", "cheap-b", "expensive-fast"}, []string{c.rungs[0].id, c.rungs[1].id, c.rungs[2].id})
	})

	t.Run("staleVoters picks stale voters in freshness-then-selection order", func(t *testing.T) {
		n := newClockNet(t, "evm:clock-stale",
			laneVoter{id: "cheap-a", interval: 10 * time.Second, rtt: 150 * time.Millisecond, polled: true},
			laneVoter{id: "cheap-b", interval: 10 * time.Second, rtt: 120 * time.Millisecond, polled: true},
			laneVoter{id: "expensive-fast", interval: 10 * time.Second, rtt: 15 * time.Millisecond, polled: true},
			laneVoter{id: "jumper", interval: 10 * time.Second, rtt: 10 * time.Millisecond, polled: true},
		)
		tr := n.c
		c := &tr.clock
		c.voter("cheap-a").rtt, c.voter("cheap-a").samples = 150*time.Millisecond, 1
		c.voter("cheap-b").rtt, c.voter("cheap-b").samples = 120*time.Millisecond, 1
		c.voter("expensive-fast").rtt, c.voter("expensive-fast").samples = 15*time.Millisecond, 1
		c.bound("cheap-a", 10*time.Millisecond, true)
		c.bound("cheap-b", 10*time.Millisecond, true)
		c.bound("expensive-fast", 0, true)

		cands := []clockCandidate{
			{id: "cheap-a", interval: 10 * time.Second, poller: justAsked{common.NewFakeEvmStatePoller(0, 0)}},
			{id: "cheap-b", interval: 10 * time.Second, poller: justAsked{common.NewFakeEvmStatePoller(0, 0)}},
			{id: "expensive-fast", interval: 10 * time.Second, poller: justAsked{common.NewFakeEvmStatePoller(0, 0)}},
		}
		now := time.Now()

		// Seed pins at block 5 for all 3 non-jumping voters.
		for k := uint64(1); k <= 5; k++ {
			h, err := parseChainHeader(testHeader(k, testHash("a", k), testHash("a", k-1)))
			require.NoError(t, err)
			for _, id := range []string{"cheap-a", "cheap-b", "expensive-fast"} {
				tr.observeSource(id, h, now.Add(-2*time.Second), HeaderPolled)
			}
		}
		tr.Sync(t.Context())
		c.taken["cheap-a"] = now.Add(-2 * time.Second)
		c.taken["cheap-b"] = now.Add(-2 * time.Second)
		c.taken["expensive-fast"] = now.Add(-2 * time.Second)

		// Jumper votes unlinked block 9 (3 on pins vs 1 on jumped tree -> needs 2 voters to outvote pins).
		jh, err := parseChainHeader(testHeader(9, testHash("b", 9), testHash("b", 8)))
		require.NoError(t, err)
		tr.observeSource("jumper", jh, now, HeaderPolled)
		tr.Sync(t.Context())

		stale := tr.staleVoters(cands, cands, bt)
		require.Len(t, stale, 2)
		assert.Equal(t, []string{"cheap-a", "cheap-b"}, []string{stale[0].id, stale[1].id})
	})
}

// nonFetchClockNet wraps clockNet so tests can return synthetic AskSharedFresh
// or AskBackoff answers with zero latency (matching in-memory HRW peer mesh
// follower skips) and count how many times the block clock fires each voter.
type nonFetchClockNet struct {
	*clockNet
	votersOverride func() HashVoters
	askFn          func(id string, reason common.AskReason) common.HeadAnswer
}

func (n *nonFetchClockNet) EvmHashVoters(lane string, bt time.Duration) HashVoters {
	if n.votersOverride != nil {
		return n.votersOverride()
	}
	return n.clockNet.EvmHashVoters(lane, bt)
}

func (n *nonFetchClockNet) EvmAskHead(_ context.Context, id string, _ common.HeadNeed, _ time.Duration, _ time.Time, reason common.AskReason) common.HeadAnswer {
	n.mu.Lock()
	if reason == common.AskClock {
		n.asks[id]++
	}
	n.mu.Unlock()
	return n.askFn(id, reason)
}

func newNonFetchClockNet(t *testing.T, id string, votersOverride func() HashVoters, askFn func(string, common.AskReason) common.HeadAnswer, voters ...laneVoter) *nonFetchClockNet {
	t.Helper()
	base := &clockNet{servedChain: newServedChain(t, id), rtt: map[string]time.Duration{}, trail: map[string]time.Duration{}, asks: map[string]int{}}
	for _, v := range voters {
		var p common.EvmStatePoller = common.NewFakeEvmStatePoller(0, 0)
		if v.polled {
			p = justAsked{p}
		}
		if v.backoff > 0 {
			p = backingOff{p, time.Now().Add(v.backoff)}
		}
		u := common.NewFakeUpstream(v.id, common.WithEvmStatePoller(p))
		u.Config().Evm = &common.EvmUpstreamConfig{StatePollerInterval: common.Duration(v.interval)}
		base.ups = append(base.ups, u)
		base.rtt[v.id], base.trail[v.id] = v.rtt, v.trail
	}
	n := &nonFetchClockNet{clockNet: base, votersOverride: votersOverride, askFn: askFn}
	n.c = newChainTracker(t.Context(), n, 32, 0, "", "", "", nil, newFetchScheduler(t.Context(), n))
	return n
}

func TestHeadClock_NoTightSpinOnSharedFreshOrBackoffAnswers(t *testing.T) {
	t.Run("catch_up fires once per sight on AskSharedFresh with older sharedAt and re-arms on newer sight", func(t *testing.T) {
		var sharedAt atomic.Int64
		sharedAt.Store(time.Now().Add(-500 * time.Millisecond).UnixNano())
		n := newNonFetchClockNet(t, "evm:clock-catchup-nospin", nil, func(string, common.AskReason) common.HeadAnswer {
			return common.HeadAnswer{
				Outcome: common.AskSharedFresh,
				At:      time.Unix(0, sharedAt.Load()),
			}
		},
			laneVoter{id: "a", interval: 10 * time.Second, rtt: 10 * time.Millisecond, polled: true},
			laneVoter{id: "b", interval: 10 * time.Second, rtt: 10 * time.Millisecond, polled: true},
			laneVoter{id: "c", interval: 10 * time.Second, rtt: 10 * time.Millisecond, polled: true},
			laneVoter{id: "jumper", interval: 10 * time.Second, rtt: 10 * time.Millisecond, polled: true},
		)
		tr := n.c

		seedAt := time.Now().Add(-2 * time.Second)
		for k := uint64(1); k <= 5; k++ {
			h, err := parseChainHeader(testHeader(k, testHash("a", k), testHash("a", k-1)))
			require.NoError(t, err)
			for _, id := range []string{"a", "b", "c"} {
				tr.observeSource(id, h, seedAt, HeaderPolled)
			}
		}
		tr.Sync(t.Context())
		tr.MarkRead()

		// Jumper votes unlinked block 9 at now (> sharedAt). Catch-up must try
		// the 2 stale voters once each instead of spinning against in-memory HRW.
		jh9, err := parseChainHeader(testHeader(9, testHash("b", 9), testHash("b", 8)))
		require.NoError(t, err)
		tr.observeSource("jumper", jh9, time.Now(), HeaderPolled)
		tr.Sync(t.Context())

		time.Sleep(120 * time.Millisecond)
		n.mu.Lock()
		totalAfter9 := n.asks["a"] + n.asks["b"] + n.asks["c"]
		n.mu.Unlock()
		require.GreaterOrEqual(t, totalAfter9, 2, "expected initial catch_up attempt for sight 9")
		assert.LessOrEqual(t, totalAfter9, 3, "catch_up must not spin when AskSharedFresh returns an older sharedAt")

		// A newer jumped block (10) sighted strictly after the prior catch_up fire
		// must re-arm catch_up once more without spinning.
		time.Sleep(5 * time.Millisecond)
		jh10, err := parseChainHeader(testHeader(10, testHash("b", 10), testHash("b", 9)))
		require.NoError(t, err)
		tr.observeSource("jumper", jh10, time.Now(), HeaderPolled)
		tr.Sync(t.Context())

		time.Sleep(120 * time.Millisecond)
		n.mu.Lock()
		totalAfter10 := n.asks["a"] + n.asks["b"] + n.asks["c"]
		n.mu.Unlock()
		assert.Greater(t, totalAfter10, totalAfter9, "a newer sight must re-arm catch_up")
		assert.LessOrEqual(t, totalAfter10-totalAfter9, 3, "second sight catch_up must fire at most once per needed voter")
	})

	t.Run("holder and guarantee fire once per sight on AskSharedFresh and AskBackoff", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			outcome common.AskOutcome
			at      time.Time
		}{
			{name: "AskSharedFresh_older_at", outcome: common.AskSharedFresh, at: time.Now().Add(-500 * time.Millisecond)},
			{name: "AskBackoff_zero_at", outcome: common.AskBackoff, at: time.Time{}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				n := newNonFetchClockNet(t, "evm:clock-holder-nospin-"+tc.name, func() HashVoters {
					return HashVoters{
						Voters:    []string{"a", "b"},
						Hash:      []string{"a", "b"},
						Need:      2,
						Guarantee: 1,
						Capping:   []string{"a"},
					}
				}, func(string, common.AskReason) common.HeadAnswer {
					return common.HeadAnswer{Outcome: tc.outcome, At: tc.at}
				},
					laneVoter{id: "a", interval: 10 * time.Second, rtt: 10 * time.Millisecond, polled: true},
					laneVoter{id: "b", interval: 10 * time.Second, rtt: 10 * time.Millisecond, polled: true},
				)
				tr := n.c

				seedAt := time.Now().Add(-2 * time.Second)
				for k := uint64(1); k <= 5; k++ {
					h, err := parseChainHeader(testHeader(k, testHash("d", k), testHash("d", k-1)))
					require.NoError(t, err)
					tr.observeSource("a", h, seedAt, HeaderPolled)
					tr.observeSource("b", h, seedAt, HeaderPolled)
				}
				tr.Sync(t.Context())
				tr.MarkRead()
				tr.Sync(t.Context())
				time.Sleep(50 * time.Millisecond)
				n.mu.Lock()
				asksBefore6 := n.asks["a"]
				n.mu.Unlock()
				assert.LessOrEqual(t, asksBefore6, 1, "guarantee at sight 5 must fire at most once on %s", tc.outcome)

				// b advances to block 6 while a stays at 5 -> triggers holder/guarantee for a.
				h6, err := parseChainHeader(testHeader(6, testHash("d", 6), testHash("d", 5)))
				require.NoError(t, err)
				tr.observeSource("b", h6, time.Now(), HeaderPolled)
				tr.Sync(t.Context())

				time.Sleep(120 * time.Millisecond)
				n.mu.Lock()
				asksAfter6 := n.asks["a"]
				n.mu.Unlock()
				assert.Equal(t, 1, asksAfter6-asksBefore6, "holder/guarantee voter must be tried once per sight on %s", tc.outcome)
			})
		}
	})

	t.Run("cold clock before any sight backs off on AskSharedFresh instead of tight-spinning", func(t *testing.T) {
		n := newNonFetchClockNet(t, "evm:clock-cold-nospin", nil, func(string, common.AskReason) common.HeadAnswer {
			return common.HeadAnswer{
				Outcome: common.AskSharedFresh,
				At:      time.Now().Add(-200 * time.Millisecond),
			}
		},
			laneVoter{id: "a", interval: 10 * time.Second, rtt: 10 * time.Millisecond, polled: true},
		)
		tr := n.c

		tr.MarkRead()
		tr.Sync(t.Context())
		time.Sleep(120 * time.Millisecond)

		n.mu.Lock()
		asksA := n.asks["a"]
		n.mu.Unlock()
		assert.Equal(t, 1, asksA, "cold clock must back off after AskSharedFresh instead of tight-spinning")
	})
}

type fakeMeshCoveredPoller struct {
	common.EvmStatePoller
	lastLocal time.Time
	leaderAt  time.Time
	covers    bool
}

func (p fakeMeshCoveredPoller) LatestAskAt() time.Time      { return p.lastLocal }
func (p fakeMeshCoveredPoller) HeadMeshLeaderAt() time.Time { return p.leaderAt }
func (p fakeMeshCoveredPoller) HeadMeshCovers(time.Time) bool {
	return p.covers
}

func TestHeadClock_HeadMeshCoherence(t *testing.T) {
	t.Run("clockAnswered AskSharedFresh does not double-fire or corrupt kEarly/off while AskInflight and AskFetched keep existing semantics", func(t *testing.T) {
		raw10 := testHeader(10, testHash("a", 10), testHash("a", 9))
		sh10, err := ParseSourceHeader(raw10)
		require.NoError(t, err)

		makeTracker := func() *ChainTracker {
			n := newClockNet(t, "evm:clock-mesh-ans", laneVoter{id: "a", interval: 10 * time.Second, rtt: 10 * time.Millisecond, polled: true})
			tr := n.c
			now := time.Now()
			tr.clock.sights = []clockSight{{number: 10, slot: 10, at: now.Add(-200 * time.Millisecond), from: now.Add(-200 * time.Millisecond)}}
			tr.clock.fit = slices.Clone(tr.clock.sights)
			tr.clock.target = 11
			tr.clock.planned = true
			tr.clock.ladder = true
			tr.clock.off = 0.1
			tr.clock.offSet = true
			tr.clock.ups = map[string]*clockVoter{"a": {}}
			tr.clock.taken = map[string]time.Time{}
			return tr
		}

		// 1. AskSharedFresh below target: NO 0ms refire rung, NO kEarly/early corruption, c.off not pushed up.
		trShared := makeTracker()
		fShared := &clockFire{id: "a", sent: time.Now(), top: 10, kind: "probe"}
		trShared.clock.sent = []*clockFire{fShared}
		trShared.clockAnswered(trShared.clock.seq, fShared, common.HeadAnswer{
			Outcome: common.AskSharedFresh,
			At:      time.Now().Add(-50 * time.Millisecond),
			Header:  sh10,
		})
		assert.Empty(t, trShared.clock.rungs, "AskSharedFresh must not schedule a 0ms refire rung")
		assert.False(t, trShared.clock.kEarly, "AskSharedFresh must not set kEarly")
		assert.False(t, trShared.clock.early, "AskSharedFresh must not set early")

		offBefore := trShared.clock.off
		now := time.Now()
		trShared.clock.saw(11, now, now, HeaderShared, 250*time.Millisecond, 0)
		assert.LessOrEqual(t, trShared.clock.off, offBefore, "skipped mesh probe must never push c.off upward")

		// 2. AskInflight below target: MUST still insert one 0ms refire rung (again=true).
		trInflight := makeTracker()
		fInflight := &clockFire{id: "a", sent: time.Now(), top: 10, kind: "probe"}
		trInflight.clock.sent = []*clockFire{fInflight}
		trInflight.clockAnswered(trInflight.clock.seq, fInflight, common.HeadAnswer{
			Outcome: common.AskInflight,
			At:      time.Now().Add(-50 * time.Millisecond),
			Header:  sh10,
		})
		require.Len(t, trInflight.clock.rungs, 1, "AskInflight must still refire once")
		assert.True(t, trInflight.clock.rungs[0].again)
		assert.Equal(t, "a", trInflight.clock.rungs[0].id)

		// 3. AskFetched below target: MUST still set kEarly and early.
		trFetched := makeTracker()
		fFetched := &clockFire{id: "a", sent: time.Now(), top: 10, kind: "probe"}
		trFetched.clock.sent = []*clockFire{fFetched}
		trFetched.clockAnswered(trFetched.clock.seq, fFetched, common.HeadAnswer{
			Outcome: common.AskFetched,
			At:      time.Now(),
			Header:  sh10,
		})
		assert.Empty(t, trFetched.clock.rungs)
		assert.True(t, trFetched.clock.kEarly, "real AskFetched below target must set kEarly")
		assert.True(t, trFetched.clock.early, "real AskFetched below target must set early")
	})

	t.Run("budget accounts for regional HeadMeshLeaderAt on mesh-covered paid vendors", func(t *testing.T) {
		now := time.Now()
		bt := 250 * time.Millisecond
		paid := clockCandidate{
			id: "paid-vendor",
			poller: fakeMeshCoveredPoller{
				EvmStatePoller: common.NewFakeEvmStatePoller(0, 0),
				lastLocal:      time.Time{},               // follower never polled locally
				leaderAt:       now.Add(-2 * time.Second), // leader fetched 2s ago
				covers:         true,
			},
			interval: 10 * time.Second,
		}
		free := clockCandidate{
			id: "free-node",
			poller: fakeMeshCoveredPoller{
				EvmStatePoller: common.NewFakeEvmStatePoller(0, 0),
				lastLocal:      now.Add(-200 * time.Millisecond),
			},
			interval: 100 * time.Millisecond,
		}
		c := &headClock{ups: map[string]*clockVoter{}}
		pool, until, strictWait := c.budget([]clockCandidate{paid, free}, now, bt, func(string) bool { return false })
		assert.True(t, until.IsZero())
		assert.False(t, strictWait)
		require.Len(t, pool, 1, "10s mesh-covered paid vendor fetched 2s ago by leader must be excluded from probe pool")
		assert.Equal(t, "free-node", pool[0].id)

		// All-strict mesh-covered follower respects leader's last head in both
		// strictBlocked() and budget()'s soonest sleep deadline (no 250ms spin).
		paidStrict := paid
		paidStrict.strict = true
		assert.True(t, c.strictBlocked(paidStrict, now), "strict follower must account for HeadMeshLeaderAt")
		poolStrict, untilStrict, strictWaitStrict := c.budget([]clockCandidate{paidStrict}, now, bt, func(string) bool { return false })
		assert.Empty(t, poolStrict)
		assert.True(t, strictWaitStrict)
		assert.Equal(t, now.Add(8*time.Second), untilStrict, "all-strict mesh follower must sleep until leaderAt+interval, not at+bt")

		// Once leader's last head ages past interval - bt, paid vendor regains budget.
		paidStale := paid
		paidStale.poller = fakeMeshCoveredPoller{
			EvmStatePoller: common.NewFakeEvmStatePoller(0, 0),
			lastLocal:      time.Time{},
			leaderAt:       now.Add(-10 * time.Second),
			covers:         false,
		}
		pool2, _, strictWait2 := c.budget([]clockCandidate{paidStale, free}, now, bt, func(string) bool { return false })
		assert.False(t, strictWait2)
		require.Len(t, pool2, 2, "paid vendor must re-enter pool once regional leader head exceeds interval")

		// Verify EvmStatePoller.HeadMeshLeaderAt() gating on real pollers:
		// active trusted follower returns sharedLeaderAt; untrusted, observeOnly, and leader return zero.
		hub := data.NewInMemoryHeadMeshHub()
		en := true
		obs := true
		activeCfg := &common.HeadMeshConfig{
			Enabled:       &en,
			KeyPrefix:     "leader-at-test",
			LeaseTtl:      common.Duration(15 * time.Second),
			FallbackAfter: common.Duration(500 * time.Millisecond),
		}
		obsCfg := &common.HeadMeshConfig{
			Enabled:       &en,
			ObserveOnly:   &obs,
			KeyPrefix:     "leader-at-test",
			LeaseTtl:      common.Duration(15 * time.Second),
			FallbackAfter: common.Duration(500 * time.Millisecond),
		}
		upL := newMeshFakeUpstream("lat-up", "https://lat.example/rpc", 100)
		upF := newMeshFakeUpstream("lat-up", "https://lat.example/rpc", 100)
		upO := newMeshFakeUpstream("lat-up", "https://lat.example/rpc", 100)
		pLeader, _ := newHeadMeshTestPoller(t, hub, "lat-leader", upL, activeCfg)
		pFollower, _ := newHeadMeshTestPoller(t, hub, "lat-follower", upF, activeCfg)
		pObserve, _ := newHeadMeshTestPoller(t, hub, "lat-observe", upO, obsCfg)

		// Before headMeshTrustRun=3, follower returns zero.
		ans := pLeader.Ask(t.Context(), common.HeadNeedHash, 10*time.Millisecond, time.Time{}, common.AskPoll)
		require.NoError(t, ans.Err)
		require.Eventually(t, func() bool {
			pFollower.headMeshMu.RLock()
			defer pFollower.headMeshMu.RUnlock()
			return pFollower.sharedLeaderRun == 1
		}, 2*time.Second, 5*time.Millisecond)
		assert.True(t, pFollower.HeadMeshLeaderAt().IsZero(), "untrusted run < headMeshTrustRun must return zero")

		for i := int64(1); i < headMeshTrustRun; i++ {
			time.Sleep(15 * time.Millisecond)
			upL.blockNum.Store(100 + i)
			require.NoError(t, pLeader.Ask(t.Context(), common.HeadNeedHash, 10*time.Millisecond, time.Time{}, common.AskPoll).Err)
		}
		require.Eventually(t, func() bool {
			pFollower.headMeshMu.RLock()
			fRun := pFollower.sharedLeaderRun
			pFollower.headMeshMu.RUnlock()
			pObserve.headMeshMu.RLock()
			oRun := pObserve.sharedLeaderRun
			pObserve.headMeshMu.RUnlock()
			return fRun >= headMeshTrustRun && oRun >= headMeshTrustRun
		}, 2*time.Second, 5*time.Millisecond)

		pFollower.headMeshMu.RLock()
		wantAt := pFollower.sharedLeaderAt
		pFollower.headMeshMu.RUnlock()
		assert.True(t, pFollower.HeadMeshLeaderAt().Equal(wantAt), "trusted active follower must expose sharedLeaderAt")
		assert.True(t, pLeader.HeadMeshLeaderAt().IsZero(), "active leader must return zero HeadMeshLeaderAt")
		assert.True(t, pObserve.HeadMeshLeaderAt().IsZero(), "observeOnly follower must return zero HeadMeshLeaderAt")
	})

	t.Run("planProbe schedules mesh-covered candidates past sk without subtracting clockUnknownRTT", func(t *testing.T) {
		sk := time.Now().Add(time.Second)
		coveredCand := clockCandidate{
			id: "mesh-v1",
			poller: fakeMeshCoveredPoller{
				EvmStatePoller: common.NewFakeEvmStatePoller(0, 0),
				covers:         true,
			},
		}
		uncoveredCand := clockCandidate{
			id: "local-v1",
			poller: fakeMeshCoveredPoller{
				EvmStatePoller: common.NewFakeEvmStatePoller(0, 0),
				covers:         false,
			},
		}

		// Unmeasured voter (rttOf == clockUnknownRTT == 150ms):
		// mesh-covered voter MUST schedule AFTER sk at sk + clamp(bt/4, 25ms, 150ms),
		// preserving aim == sk and setting meshHedged == true so fireRung retains
		// probeVoterEligible / pickForProbe semantics.
		cases := []struct {
			bt        time.Duration
			wantDelay time.Duration
		}{
			{bt: 50 * time.Millisecond, wantDelay: 25 * time.Millisecond},
			{bt: 250 * time.Millisecond, wantDelay: 62500 * time.Microsecond},
			{bt: 2 * time.Second, wantDelay: 150 * time.Millisecond},
			{bt: 12 * time.Second, wantDelay: 150 * time.Millisecond},
		}
		for _, tc := range cases {
			c := &headClock{ups: map[string]*clockVoter{}}
			rung := c.planProbe([]clockCandidate{coveredCand}, sk, tc.bt, 0)
			assert.Equal(t, "mesh-v1", rung.id)
			assert.True(t, rung.aim.Equal(sk), "mesh-covered probe must preserve aim=sk for probeVoterEligible/pickForProbe")
			assert.True(t, rung.meshHedged, "mesh-covered probe must set meshHedged=true")
			assert.True(t, rung.at.Equal(sk.Add(tc.wantDelay)), "bt=%v: got at=%v want %v", tc.bt, rung.at.Sub(sk), tc.wantDelay)
		}

		// Non-covered unmeasured voter keeps exact existing sk - clockUnknownRTT scheduling with aim=sk.
		cLocal := &headClock{ups: map[string]*clockVoter{}}
		localRung := cLocal.planProbe([]clockCandidate{uncoveredCand}, sk, 250*time.Millisecond, 0)
		assert.Equal(t, "local-v1", localRung.id)
		assert.True(t, localRung.aim.Equal(sk))
		assert.False(t, localRung.meshHedged)
		assert.True(t, localRung.at.Equal(sk.Add(-clockUnknownRTT)))

		// All-busy fallback path in planProbe also schedules past sk while preserving aim=sk and meshHedged=true.
		cBusy := &headClock{
			sights: []clockSight{{number: 10}},
			ups: map[string]*clockVoter{
				"mesh-v1": {out: &clockFire{top: 10}},
			},
		}
		busyRung := cBusy.planProbe([]clockCandidate{coveredCand}, sk, 250*time.Millisecond, 0)
		assert.Empty(t, busyRung.id)
		assert.True(t, busyRung.aim.Equal(sk))
		assert.True(t, busyRung.meshHedged)
		assert.True(t, busyRung.at.Equal(sk.Add(62500*time.Microsecond)))

		// P1-2: fireRung replacement for an all-busy mesh-hedged rung (id=="", aim==sk)
		// must still use pickForProbe (skipping an over-cadence slow voter in favor of
		// a cadence-capable fresh voter) instead of downgrading to pick().
		bt := 250 * time.Millisecond
		n := newClockNet(t, "evm:clock-mesh-pickforprobe",
			laneVoter{id: "slow", interval: 10 * time.Second, rtt: 400 * time.Millisecond, polled: true},
			laneVoter{id: "fast", interval: 10 * time.Second, rtt: 20 * time.Millisecond, polled: true},
		)
		tr := n.c
		var firedID string
		tr.mb.put(trackerMsg{kind: msgCall, fn: func() {
			c := &tr.clock
			c.ups["slow"] = &clockVoter{rtt: 400 * time.Millisecond, samples: 5, bounds: []holdBound{{d: 10 * time.Millisecond, held: true}}}
			c.ups["fast"] = &clockVoter{rtt: 20 * time.Millisecond, samples: 5, bounds: []holdBound{{d: 10 * time.Millisecond, held: true}}}
			now := time.Now()
			cands := []clockCandidate{
				{id: "slow", poller: fakeMeshCoveredPoller{EvmStatePoller: common.NewFakeEvmStatePoller(0, 0), covers: true}},
				{id: "fast", poller: fakeMeshCoveredPoller{EvmStatePoller: common.NewFakeEvmStatePoller(0, 0), covers: true}},
			}
			r := clockRung{at: now, aim: now.Add(-62500 * time.Microsecond), cadence: bt, kind: "probe", meshHedged: true}
			tr.fireRung(cands, r, now, bt)
			if len(c.sent) == 1 {
				firedID = c.sent[0].id
			}
		}})
		tr.Sync(t.Context())
		assert.Equal(t, "fast", firedID, "mesh-hedged probe replacement must keep pickForProbe cadence filtering")
	})

	// P0-3 regression: 300 consecutive blocks delivered via HeaderShared on a
	// follower must keep c.off stable (never monotonically decaying to -0.5),
	// accumulate skipped_push cleanly, and space addTail retries after
	// AskSharedFresh by >= max(meshProbeHedgeDelay(bt), bt/2).
	t.Run("HeaderShared 300 blocks keeps c.off stable and spaces AskSharedFresh tail retries", func(t *testing.T) {
		bt := 250 * time.Millisecond
		n := newClockNet(t, "evm:clock-mesh-300",
			laneVoter{id: "mesh-v1", interval: 10 * time.Second, rtt: 10 * time.Millisecond, polled: true},
		)
		tr := n.c
		meshCand := clockCandidate{
			id: "mesh-v1",
			poller: fakeMeshCoveredPoller{
				EvmStatePoller: common.NewFakeEvmStatePoller(0, 0),
				lastLocal:      time.Time{},
				leaderAt:       time.Now(),
				covers:         true,
			},
			interval: 10 * time.Second,
		}

		var offAfter300 float64
		var skipsAfter300 int
		var retryDelay time.Duration
		tr.mb.put(trackerMsg{kind: msgCall, fn: func() {
			c := &tr.clock
			base := time.Now().Add(-300 * bt)
			// Seed first sight.
			c.saw(1, base, base, HeaderShared, bt, 0)
			for k := uint64(2); k <= 301; k++ {
				c.target = k
				tr.plan([]clockCandidate{meshCand}, base.Add(time.Duration(k-1)*bt-bt/2), bt, 0)
				at := base.Add(time.Duration(k-1) * bt)
				c.saw(k, at, at, HeaderShared, bt, 0)
			}
			offAfter300 = c.off
			skipsAfter300 = c.skips

			// Simulate a hedged probe resolving via AskSharedFresh below target:
			// addTail must space the next retry by >= max(meshProbeHedgeDelay(bt), bt/2)
			// instead of spinning at tight tailGap.
			c.target = 302
			tr.plan([]clockCandidate{meshCand}, time.Now(), bt, 0)
			c.rungs = nil
			raw301 := testHeader(301, testHash("e", 301), testHash("e", 300))
			sh301, err := ParseSourceHeader(raw301)
			require.NoError(t, err)
			now := time.Now()
			f := &clockFire{id: "mesh-v1", sent: now, top: 301, kind: "probe"}
			c.sent = []*clockFire{f}
			tr.clockAnswered(c.seq, f, common.HeadAnswer{
				Outcome: common.AskSharedFresh,
				At:      now.Add(-50 * time.Millisecond),
				Header:  sh301,
			})
			tr.addTail([]clockCandidate{meshCand}, now, bt, false)
			require.Len(t, c.rungs, 1)
			retryDelay = c.rungs[0].at.Sub(now)
		}})
		tr.Sync(t.Context())

		assert.InDelta(t, 0.1, offAfter300, 1e-9, "300 HeaderShared blocks must not drift c.off down toward -0.5")
		assert.Equal(t, 300, skipsAfter300, "every HeaderShared block arriving before hedged probe must count as skipped_push")
		wantMinDelay := max(meshProbeHedgeDelay(bt), bt/2)
		assert.GreaterOrEqual(t, retryDelay, wantMinDelay-5*time.Millisecond,
			"addTail after AskSharedFresh must wait >= max(meshProbeHedgeDelay(bt), bt/2) (%v), got %v", wantMinDelay, retryDelay)
	})
}
