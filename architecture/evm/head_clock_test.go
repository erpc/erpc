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

func (n *clockNet) EvmAskHead(_ context.Context, id string, _ common.HeadNeed, _ time.Duration, _ time.Time, reason common.AskReason) common.HeadAnswer {
	sent := time.Now().Add(-n.rtt[id])
	n.mu.Lock()
	if reason == common.AskClock {
		n.asks[id]++
	}
	if n.mint > 0 {
		now := time.Now()
		num := uint64(now.Sub(n.t0) / n.mint)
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
	for _, kind := range []string{"probe", "retry"} {
		sum += testutil.ToFloat64(telemetry.MetricHeadClockTotal.WithLabelValues(n.c.projectId(), n.c.networkLabel(), n.c.laneLabel(), kind, "early"))
	}
	return sum
}

// The block clock's target (spec §6.8): a voter's poll interval is its
// operator's read budget for its head. Voters whose turn is due take the
// block's fetches as the ladder's rungs; with none due, the fastest voter
// takes the block's one fetch. Each voter the clock has not measured
// takes one fetch, which measures its round trip.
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

	t.Run("with no turn due the fastest voter takes the block's one fetch", func(t *testing.T) {
		n := newClockNet(t, "evm:clock-fallback",
			laneVoter{id: "vendor-a", interval: 10 * time.Second, rtt: 200 * time.Millisecond, polled: true},
			laneVoter{id: "vendor-b", interval: 10 * time.Second, rtt: 600 * time.Millisecond, polled: true},
		)
		got := n.clockAsks(t, 10)
		assert.LessOrEqual(t, got["vendor-b"], 1, "the slower voter only takes its measuring fetch: %v", got)
		assert.GreaterOrEqual(t, got["vendor-a"], 9, "the fastest voter takes the fetches: %v", got)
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
	// Scored on its 5 ms lack and the unknown round trip, it took the
	// probe ahead of a measured holder 30 ms away that holds blocks 250
	// ms after their sight.
	t.Run("a voter whose only bound is a lack gets no rung's credit", func(t *testing.T) {
		var c headClock
		c.reset()
		c.sampleRTT("v-good", 30*time.Millisecond)
		c.bound("v-good", 250*time.Millisecond, true)
		c.bound("v-lag", 5*time.Millisecond, false)
		assert.Equal(t, 280*time.Millisecond, c.bestScore([]clockCandidate{{id: "v-good"}, {id: "v-lag"}}), "the measured holder's score")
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
				n.c.plan(cands, bt, 0)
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
			n.c.planArrival(cands, 2*time.Second, sk)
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
	// pause, once set, holds the next newHeads demand check until it
	// closes: a read held as it decides the idle edge.
	pause atomic.Pointer[chan struct{}]
	// registered: the head Asks' answers reach every tracker of the
	// network's lanes (ObserveSourceHeader), not c alone.
	registered bool
}

func (n *edgeNet) EvmAllUpstreams(context.Context) []common.Upstream { return n.ups }

func (n *edgeNet) EvmBlockTime() time.Duration { return 500 * time.Millisecond }

func (n *edgeNet) EvmHashVoters(string, time.Duration) HashVoters {
	return HashVoters{Voters: []string{"node-a"}, Hash: []string{"node-a"}, Need: 1}
}

// EvmHeadsDemand reports no newHeads demand, as a network with no taps.
func (n *edgeNet) EvmHeadsDemand() (time.Duration, bool) {
	if p := n.pause.Swap(nil); p != nil {
		<-*p
	}
	return 0, false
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
		if n.registered {
			ObserveSourceHeader(n, n.ups[0], SourceHeader{h: h}, sent, HeaderPolled)
		} else {
			n.c.observeSource(id, h, sent, HeaderPolled)
		}
	}
	return common.HeadAnswer{Outcome: common.AskFetched, At: sent, Next: sent.Add(time.Hour), Header: askedHeader(raw)}
}

// The idle edge's fetch ends the edge only by its answer (spec §6.8): its
// hedge, with the one voter busy, left the edge open, so the read waits
// for the head the fetch brings, at most W. Ended at the hedge, the read
// served the view from before the idle spell.
func TestIdleEdgeWaitsForItsHedgedFetch(t *testing.T) {
	w := health.FreshnessWindow(500 * time.Millisecond)
	// The walk's fetch of 9 answers this long after the edge's answer:
	// the edge's head reaches the view only then.
	const walk = 200 * time.Millisecond
	for _, tc := range []struct {
		name   string
		answer time.Duration // 0: never within the read
		head   uint64
		from   time.Duration
		to     time.Duration
	}{
		{"ends once the view reaches the fetch's answer", time.Second, 10, time.Second + walk, w},
		{"ends at W without one", 0, 5, w, w + time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newEdgeNet(t)

			if tc.answer > 0 {
				n.hold("0x9")
				time.AfterFunc(tc.answer, func() { close(n.answer) })
				time.AfterFunc(tc.answer+walk, func() { n.release("0x9") })
			}
			start := time.Now()
			n.c.LatestRead(t.Context(), false)
			took := time.Since(start)
			assert.GreaterOrEqual(t, took, tc.from, "the read waits for the edge")
			assert.Less(t, took, tc.to)
			assert.Equal(t, tc.head, n.c.state.Load().viewHead().number, "the view the read serves")
		})
	}
}

// newEdgeNet is an edgeNet whose view stands at block 5 and whose head
// Asks wait until the test closes answer.
func newEdgeNet(t *testing.T) *edgeNet {
	n := &edgeNet{servedChain: newServedChain(t, "evm:edge-hedge"), answer: make(chan struct{})}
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
	return n
}

// After a wake (spec §6.8 quiet spell), every head number read waits for
// the idle edge's fetch. Two reads race at the wake: the first is held as
// it decides the edge. Marked before its edge opened, the first let the
// second find a recent read and no edge, take the clock for running and
// end the wake: both served block 5, the view the quiet spell left.
func TestWokeHeadNumberReadsWaitForTheEdge(t *testing.T) {
	const answer = 300 * time.Millisecond
	n := newEdgeNet(t)
	n.c.woke.Store(time.Now().UnixNano())
	pause := make(chan struct{})
	n.pause.Store(&pause)
	time.AfterFunc(answer, func() { close(n.answer) })
	start := time.Now()
	var wg sync.WaitGroup
	took := make([]time.Duration, 2)
	read := func(i int) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n.c.LatestRead(t.Context(), true)
			took[i] = time.Since(start)
		}()
	}
	read(0)
	require.Eventually(t, func() bool { return n.pause.Load() == nil }, time.Second, time.Millisecond, "the first read is held")
	read(1)
	time.AfterFunc(50*time.Millisecond, func() { close(pause) })
	wg.Wait()
	for i, d := range took {
		assert.GreaterOrEqual(t, d, answer, "head number read %d served the view the quiet spell left", i)
	}
	assert.Equal(t, uint64(10), n.c.state.Load().viewHead().number, "the view the reads serve")
	assert.Zero(t, n.c.woke.Load(), "the edge's close ends the wake")

	// A wake within readDemand of the last read, as a cooldown shorter than
	// 2 W gives: the quiet spell fetched nothing, so the recent read is no
	// running clock, and the head number waits for the edge all the same.
	soon := newEdgeNet(t)
	soon.c.latestReadAt.Store(time.Now().UnixNano())
	soon.c.woke.Store(time.Now().UnixNano())
	time.AfterFunc(answer, func() { close(soon.answer) })
	start = time.Now()
	soon.c.LatestRead(t.Context(), true)
	assert.GreaterOrEqual(t, time.Since(start), answer, "a head number read right after a wake served the view the quiet spell left")
	assert.Equal(t, uint64(10), soon.c.state.Load().viewHead().number, "the view the read serves")
	assert.Zero(t, soon.c.woke.Load(), "the edge's close ends the wake")

	// A lane the waking request makes after the wake: its seed is the view
	// the quiet spell left, so its first head number read waits for its
	// edge too. Made after Woke marked the network's trackers, the lane
	// missed the wake and served block 5 at once.
	lane := newEdgeNet(t)
	nt := &networkTrackers{ctx: t.Context(), window: 32, fetch: newFetchScheduler(t.Context(), lane), groups: map[string]*ChainTracker{"": lane.c}}
	chainTrackers.Store(lane, nt)
	t.Cleanup(func() { chainTrackers.Delete(lane) })
	lane.registered = true
	Woke(lane)
	g := nt.get(lane, "g:node", "node-*", "node")
	require.NotSame(t, lane.c, g)
	require.Equal(t, uint64(5), g.state.Load().viewHead().number, "the lane's seed")
	time.AfterFunc(answer, func() { close(lane.answer) })
	start = time.Now()
	g.LatestRead(t.Context(), true)
	assert.GreaterOrEqual(t, time.Since(start), answer, "a new lane's head number read after a wake served the view the quiet spell left")
	assert.Equal(t, uint64(10), g.state.Load().viewHead().number, "the view the lane's read serves")
	assert.Zero(t, g.woke.Load(), "the lane's edge close ends its wake")

	// A head report taken after the wake that reaches the view ends the wake: the
	// view is no longer the one the quiet spell left, so a head number
	// answers from it at once, with no edge to wait for.
	moved := newEdgeNet(t)
	moved.c.woke.Store(time.Now().Add(-time.Second).UnixNano())
	h, err := parseChainHeader(testHeader(6, testHash("c", 6), testHash("c", 5)))
	require.NoError(t, err)
	moved.c.observeSource("node-a", h, time.Now(), HeaderPolled)
	moved.c.Sync(t.Context())
	require.Equal(t, uint64(6), moved.c.state.Load().viewHead().number, "the vote moved the view")
	assert.Zero(t, moved.c.woke.Load(), "a head report taken after the wake ends it")
	start = time.Now()
	moved.c.LatestRead(t.Context(), true)
	assert.Less(t, time.Since(start), answer, "a head number read after the view moved answers at once")

	// A held block taken after the wake (a read ahead's fetch by number)
	// moves the view but proves no head: the wake stands, and a head
	// number read waits for the edge.
	ahead := newEdgeNet(t)
	ahead.c.woke.Store(time.Now().Add(-time.Second).UnixNano())
	h, err = parseChainHeader(testHeader(6, testHash("c", 6), testHash("c", 5)))
	require.NoError(t, err)
	ahead.c.observeSource("node-a", h, time.Now(), HeaderHeld)
	ahead.c.Sync(t.Context())
	require.Equal(t, uint64(6), ahead.c.state.Load().viewHead().number, "the held block moved the view")
	assert.NotZero(t, ahead.c.woke.Load(), "a held block taken after the wake ended it")
	time.AfterFunc(answer, func() { close(ahead.answer) })
	start = time.Now()
	ahead.c.LatestRead(t.Context(), true)
	assert.GreaterOrEqual(t, time.Since(start), answer, "a head number read served the held block's view at once")
	assert.Equal(t, uint64(10), ahead.c.state.Load().viewHead().number, "the view the read serves")
}
