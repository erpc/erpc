package evm

import (
	"context"
	"encoding/json"
	"math/big"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/util"
	gethcommon "github.com/ethereum/go-ethereum/common"
	gethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// meshCoveredPoller wraps a FakeEvmStatePoller and reports HeadMeshCovers(at) = true.
type meshCoveredPoller struct {
	common.EvmStatePoller
	covered bool
}

func (p meshCoveredPoller) HeadMeshCovers(time.Time) bool { return p.covered }

// encodableMismatchHeader returns an Ethereum-encodable block JSON whose
// claimed hash differs from its recomputed RLP hash, so headerProof classifies
// it as ("mismatch", "hash_differs") once headersVerified is true.
func encodableMismatchHeader(t *testing.T, num uint64, claimedHash, parentHash string) *chainHeader {
	t.Helper()
	h := &gethtypes.Header{
		ParentHash:  gethcommon.HexToHash(parentHash),
		UncleHash:   gethtypes.EmptyUncleHash,
		Coinbase:    gethcommon.HexToAddress("0x1111111111111111111111111111111111111111"),
		Root:        gethcommon.HexToHash("0x2222222222222222222222222222222222222222222222222222222222222222"),
		TxHash:      gethcommon.HexToHash("0x3333333333333333333333333333333333333333333333333333333333333333"),
		ReceiptHash: gethcommon.HexToHash("0x4444444444444444444444444444444444444444444444444444444444444444"),
		Difficulty:  big.NewInt(0),
		Number:      new(big.Int).SetUint64(num),
		GasLimit:    30_000_000,
		GasUsed:     21_000,
		Time:        1_700_000_000 + num,
	}
	raw, err := h.MarshalJSON()
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m))
	delete(m, "blockAccessListHash")
	delete(m, "slotNumber")
	m["hash"] = claimedHash
	out, err := json.Marshal(m)
	require.NoError(t, err)
	ch, err := parseChainHeader(out)
	require.NoError(t, err)
	return ch
}

type strictLaneVoter struct {
	voter  laneVoter
	strict bool
}

// pacingClockNet extends clockNet with configurable NetworkConfig (for
// HeadClockMinInterval), strict voter flags, pace recording on EvmAskHead,
// and controllable PollDemandWokeAt.
type pacingClockNet struct {
	*clockNet
	cfg         *common.NetworkConfig
	wokeAt      atomic.Int64
	pacesMu     sync.Mutex
	paces       []time.Duration
	customBlock time.Duration
	heldFetches atomic.Int32
}

func newPacingClockNet(t *testing.T, id string, minInterval time.Duration, bt time.Duration, voters ...strictLaneVoter) *pacingClockNet {
	t.Helper()
	base := &clockNet{
		servedChain: newServedChain(t, id),
		rtt:         map[string]time.Duration{},
		trail:       map[string]time.Duration{},
		asks:        map[string]int{},
	}
	for _, entry := range voters {
		v := entry.voter
		var p common.EvmStatePoller = common.NewFakeEvmStatePoller(0, 0)
		if v.polled {
			p = justAsked{p}
		}
		if v.backoff > 0 {
			p = backingOff{p, time.Now().Add(v.backoff)}
		}
		u := common.NewFakeUpstream(v.id, common.WithEvmStatePoller(p))
		u.Config().Evm = &common.EvmUpstreamConfig{
			StatePollerInterval: common.Duration(v.interval),
		}
		if entry.strict {
			u.Config().Evm.StrictStatePollerInterval = util.BoolPtr(true)
		}
		base.ups = append(base.ups, u)
		base.rtt[v.id], base.trail[v.id] = v.rtt, v.trail
		if v.trail == 0 {
			base.lead = v.id
		}
	}
	cfg := &common.NetworkConfig{
		Architecture: common.ArchitectureEvm,
		Evm: &common.EvmNetworkConfig{
			ChainId:              1,
			HeadClockMinInterval: common.Duration(minInterval),
		},
	}
	n := &pacingClockNet{
		clockNet:    base,
		cfg:         cfg,
		customBlock: bt,
	}
	n.c = newChainTracker(t.Context(), n, 32, 0, "", "", "", nil, newFetchScheduler(t.Context(), n))
	return n
}

func (n *pacingClockNet) Config() *common.NetworkConfig { return n.cfg }

func (n *pacingClockNet) PollDemandWokeAt() int64 { return n.wokeAt.Load() }

func (n *pacingClockNet) EvmBlockTime() time.Duration {
	if n.customBlock > 0 {
		return n.customBlock
	}
	return n.clockNet.EvmBlockTime()
}

func (n *pacingClockNet) EvmAskHead(ctx context.Context, id string, need common.HeadNeed, pace time.Duration, after time.Time, reason common.AskReason) common.HeadAnswer {
	if reason == common.AskClock {
		n.pacesMu.Lock()
		n.paces = append(n.paces, pace)
		n.pacesMu.Unlock()
	}
	return n.clockNet.EvmAskHead(ctx, id, need, pace, after, reason)
}

func (n *pacingClockNet) EvmFetchHeld(ctx context.Context, id string, number uint64) common.HeadAnswer {
	n.heldFetches.Add(1)
	return n.clockNet.EvmFetchHeld(ctx, id, number)
}

func TestHeadClock_AskInflightNoDoubleFireAndLadderPreserved(t *testing.T) {
	t.Run("failed/timed-out AskInflight advances takenAt so holder and catch_up fire once per sight", func(t *testing.T) {
		oldInflightAt := time.Now().Add(-500 * time.Millisecond)
		n := newNonFetchClockNet(t, "evm:clock-inflight-holder-err", func() HashVoters {
			return HashVoters{
				Voters: []string{"a", "b"},
				Hash:   []string{"a", "b"},
				Need:   2,
			}
		}, func(string, common.AskReason) common.HeadAnswer {
			return common.HeadAnswer{
				Outcome: common.AskInflight,
				At:      oldInflightAt,
				Err:     context.DeadlineExceeded,
			}
		},
			laneVoter{id: "a", interval: 10 * time.Second, rtt: 10 * time.Millisecond, polled: true},
			laneVoter{id: "b", interval: 10 * time.Second, rtt: 10 * time.Millisecond, polled: true},
		)
		tr := n.c
		tr.headersVerified().Store(true)

		seedAt := time.Now().Add(-2 * time.Second)
		for k := uint64(1); k <= 5; k++ {
			h := encodableMismatchHeader(t, k, testHash("a", k), testHash("a", k-1))
			tr.observeSource("a", h, seedAt, HeaderPolled)
			tr.observeSource("b", h, seedAt, HeaderPolled)
		}
		tr.Sync(t.Context())
		tr.MarkRead()
		tr.Sync(t.Context())

		// b advances to mismatch block 6 while a stays at 5 -> triggers holder for a.
		h6 := encodableMismatchHeader(t, 6, testHash("a", 6), testHash("a", 5))
		tr.observeSource("b", h6, time.Now(), HeaderPolled)
		tr.Sync(t.Context())

		time.Sleep(120 * time.Millisecond)
		n.mu.Lock()
		asksAfter6 := n.asks["a"]
		n.mu.Unlock()
		assert.Equal(t, 1, asksAfter6, "holder must not double-fire when joining a timed-out AskInflight")

		// A newer mismatch pin (block 7) sighted after that fire re-arms holder cleanly once.
		time.Sleep(5 * time.Millisecond)
		h7 := encodableMismatchHeader(t, 7, testHash("a", 7), testHash("a", 6))
		tr.observeSource("b", h7, time.Now(), HeaderPolled)
		tr.Sync(t.Context())

		time.Sleep(120 * time.Millisecond)
		n.mu.Lock()
		asksAfter7 := n.asks["a"]
		n.mu.Unlock()
		assert.Equal(t, 2, asksAfter7, "newer sight must re-arm holder once")
	})

	t.Run("healthy pre-sight AskInflight returning N-1 still allows one post-sight AskFetched retry", func(t *testing.T) {
		oldInflightAt := time.Now().Add(-500 * time.Millisecond)
		var callCount atomic.Int32
		raw5 := testHeader(5, testHash("d", 5), testHash("d", 4))
		n := newNonFetchClockNet(t, "evm:clock-inflight-healthy-retry", func() HashVoters {
			return HashVoters{
				Voters: []string{"a", "b"},
				Hash:   []string{"a", "b"},
				Need:   2,
			}
		}, func(id string, _ common.AskReason) common.HeadAnswer {
			if callCount.Add(1) == 1 {
				// First call joins a healthy pre-sight in-flight that returns stale block 5.
				return common.HeadAnswer{
					Outcome: common.AskInflight,
					At:      oldInflightAt,
					Header:  askedHeader(raw5),
				}
			}
			// Second call is the single post-sight AskFetched whose At >= seen stops retries.
			return common.HeadAnswer{
				Outcome: common.AskFetched,
				At:      time.Now(),
				Header:  askedHeader(raw5),
			}
		},
			laneVoter{id: "a", interval: 10 * time.Second, rtt: 10 * time.Millisecond, polled: true},
			laneVoter{id: "b", interval: 10 * time.Second, rtt: 10 * time.Millisecond, polled: true},
		)
		tr := n.c
		tr.headersVerified().Store(true)

		seedAt := time.Now().Add(-2 * time.Second)
		for k := uint64(1); k <= 5; k++ {
			h := encodableMismatchHeader(t, k, testHash("d", k), testHash("d", k-1))
			tr.observeSource("a", h, seedAt, HeaderPolled)
			tr.observeSource("b", h, seedAt, HeaderPolled)
		}
		tr.Sync(t.Context())
		tr.MarkRead()
		tr.Sync(t.Context())

		h6 := encodableMismatchHeader(t, 6, testHash("d", 6), testHash("d", 5))
		tr.observeSource("b", h6, time.Now(), HeaderPolled)
		tr.Sync(t.Context())

		require.Eventually(t, func() bool {
			return callCount.Load() >= 2
		}, 2*time.Second, 10*time.Millisecond, "healthy pre-sight AskInflight returning N-1 must allow one post-sight AskFetched retry")
		time.Sleep(100 * time.Millisecond)
		assert.Equal(t, int32(2), callCount.Load(), "must stop after the single post-sight AskFetched")
	})

	t.Run("catch_up fires once per sight when joining a failed AskInflight", func(t *testing.T) {
		oldInflightAt := time.Now().Add(-500 * time.Millisecond)
		n := newNonFetchClockNet(t, "evm:clock-inflight-catchup", nil, func(string, common.AskReason) common.HeadAnswer {
			return common.HeadAnswer{
				Outcome: common.AskInflight,
				At:      oldInflightAt,
				Err:     context.DeadlineExceeded,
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
			h, err := parseChainHeader(testHeader(k, testHash("e", k), testHash("e", k-1)))
			require.NoError(t, err)
			for _, id := range []string{"a", "b", "c"} {
				tr.observeSource(id, h, seedAt, HeaderPolled)
			}
		}
		tr.Sync(t.Context())
		tr.MarkRead()

		jh9, err := parseChainHeader(testHeader(9, testHash("f", 9), testHash("f", 8)))
		require.NoError(t, err)
		tr.observeSource("jumper", jh9, time.Now(), HeaderPolled)
		tr.Sync(t.Context())

		time.Sleep(120 * time.Millisecond)
		n.mu.Lock()
		totalAfter9 := n.asks["a"] + n.asks["b"] + n.asks["c"]
		n.mu.Unlock()
		require.GreaterOrEqual(t, totalAfter9, 2, "expected initial catch_up attempt for sight 9")
		assert.LessOrEqual(t, totalAfter9, 3, "catch_up must not double-fire when joining a failed AskInflight")
	})

	t.Run("ladder probe AskInflight keeps a.At and still inserts its single again=true refire", func(t *testing.T) {
		n := newClockNet(t, "evm:clock-inflight-ladder",
			laneVoter{id: "node-a", interval: 10 * time.Second, rtt: 20 * time.Millisecond, polled: true},
		)
		tr := n.c
		now := time.Now()
		olderAt := now.Add(-150 * time.Millisecond)
		raw5 := testHeader(5, testHash("b", 5), testHash("b", 4))

		var (
			takenProbe, takenHolderHealthy, takenHolderErr time.Time
			rungsAfterProbe, rungsAfterHolderErr           []clockRung
		)
		onTracker(tr, func() {
			c := &tr.clock
			c.sights = []clockSight{{number: 5, slot: 5, at: now.Add(-50 * time.Millisecond)}}
			c.target = 6

			// Ladder probe joining older AskInflight returning same block 5.
			fProbe := &clockFire{id: "node-a", sent: now, after: now.Add(-50 * time.Millisecond), top: 5, kind: "probe"}
			tr.clockAnswered(c.seq, fProbe, common.HeadAnswer{
				Outcome: common.AskInflight,
				At:      olderAt,
				Header:  askedHeader(raw5),
			})
			takenProbe = c.taken["node-a"]
			rungsAfterProbe = append([]clockRung(nil), c.rungs...)

			// Healthy non-ladder holder AskInflight keeps a.At.
			c.taken["node-a"] = time.Time{}
			c.rungs = nil
			fHolderHealthy := &clockFire{id: "node-a", sent: now, after: now.Add(-50 * time.Millisecond), top: 5, kind: "holder"}
			tr.clockAnswered(c.seq, fHolderHealthy, common.HeadAnswer{
				Outcome: common.AskInflight,
				At:      olderAt,
				Header:  askedHeader(raw5),
			})
			takenHolderHealthy = c.taken["node-a"]

			// Failed non-ladder holder AskInflight advances taken to max(f.sent, f.after).
			c.taken["node-a"] = time.Time{}
			c.rungs = nil
			fHolderErr := &clockFire{id: "node-a", sent: now, after: now.Add(-50 * time.Millisecond), top: 5, kind: "holder"}
			tr.clockAnswered(c.seq, fHolderErr, common.HeadAnswer{
				Outcome: common.AskInflight,
				At:      olderAt,
				Err:     context.DeadlineExceeded,
			})
			takenHolderErr = c.taken["node-a"]
			rungsAfterHolderErr = append([]clockRung(nil), c.rungs...)
		})

		assert.Equal(t, olderAt, takenProbe, "ladder AskInflight must keep a.At so again=true refire asks fresh")
		require.Len(t, rungsAfterProbe, 1)
		assert.True(t, rungsAfterProbe[0].again, "ladder AskInflight must still insert again=true refire rung")
		assert.Equal(t, "probe", rungsAfterProbe[0].kind)

		assert.Equal(t, olderAt, takenHolderHealthy, "healthy non-ladder AskInflight must keep a.At")
		assert.Equal(t, now, takenHolderErr, "failed non-ladder AskInflight must advance taken to max(f.sent, f.after)")
		assert.Empty(t, rungsAfterHolderErr)
	})
}

func TestHeadClock_HolderVotersHardening(t *testing.T) {
	const bt = 250 * time.Millisecond
	n := newNonFetchClockNet(t, "evm:clock-holder-hardening", func() HashVoters {
		return HashVoters{
			Voters: []string{"trailing", "mesh-covered", "fresh-a", "fresh-b", "leader"},
			Hash:   []string{"trailing", "mesh-covered", "fresh-a", "fresh-b", "leader"},
			Need:   3,
		}
	}, func(string, common.AskReason) common.HeadAnswer {
		return common.HeadAnswer{Outcome: common.AskBackoff}
	},
		laneVoter{id: "trailing", interval: 10 * time.Second, rtt: 10 * time.Millisecond, polled: true},
		laneVoter{id: "mesh-covered", interval: 10 * time.Second, rtt: 10 * time.Millisecond, polled: true},
		laneVoter{id: "fresh-a", interval: 10 * time.Second, rtt: 10 * time.Millisecond, polled: true},
		laneVoter{id: "fresh-b", interval: 10 * time.Second, rtt: 10 * time.Millisecond, polled: true},
		laneVoter{id: "leader", interval: 10 * time.Second, rtt: 10 * time.Millisecond, polled: true},
	)
	tr := n.c
	tr.headersVerified().Store(true)

	seedAt := time.Now().Add(-2 * time.Second)
	for k := uint64(1); k <= 5; k++ {
		h := encodableMismatchHeader(t, k, testHash("c", k), testHash("c", k-1))
		for _, id := range []string{"trailing", "mesh-covered", "fresh-a", "fresh-b", "leader"} {
			tr.observeSource(id, h, seedAt, HeaderPolled)
		}
	}
	// Leader alone advances to mismatch block 6 -> Need=3, 1 vote on 6 -> lacks = 2.
	h6 := encodableMismatchHeader(t, 6, testHash("c", 6), testHash("c", 5))
	tr.observeSource("leader", h6, time.Now(), HeaderPolled)
	tr.Sync(t.Context())

	now := time.Now()
	allCands := []clockCandidate{
		{id: "trailing", interval: 10 * time.Second, poller: justAsked{common.NewFakeEvmStatePoller(0, 0)}},
		{id: "mesh-covered", interval: 10 * time.Second, poller: meshCoveredPoller{justAsked{common.NewFakeEvmStatePoller(0, 0)}, true}},
		{id: "fresh-a", interval: 10 * time.Second, poller: justAsked{common.NewFakeEvmStatePoller(0, 0)}},
		{id: "fresh-b", interval: 10 * time.Second, poller: justAsked{common.NewFakeEvmStatePoller(0, 0)}},
		{id: "leader", interval: 10 * time.Second, poller: justAsked{common.NewFakeEvmStatePoller(0, 0)}},
	}

	var (
		gotFresh, gotOneInflight, gotTwoInflight, gotPreSight, gotPastDeadline []clockCandidate
		hedgeAtOne, hedgeAtTwo, wantDeadlineA, wantDeadlineB, nextAtRunClock   time.Time
	)
	onTracker(tr, func() {
		c := &tr.clock
		for _, id := range []string{"trailing", "mesh-covered", "fresh-a", "fresh-b"} {
			c.taken[id] = seedAt
		}
		c.sampleRTT("fresh-a", 40*time.Millisecond)
		c.sampleRTT("fresh-b", 80*time.Millisecond)
		// trailing has a 200ms lack (> best 0ms + bt/4 = 62.5ms); mesh-covered, fresh-a, fresh-b are fresh.
		c.bound("trailing", 200*time.Millisecond, false)
		c.bound("mesh-covered", 10*time.Millisecond, true)
		c.bound("fresh-a", 10*time.Millisecond, true)
		c.bound("fresh-b", 10*time.Millisecond, true)

		// 1. No in-flight holder fetches: mesh-covered is NOT skipped (Head Mesh covers 30s-5m
		// and would stall follower Head on mismatch pins); sorts byFreshness before slicing lacks=2.
		gotFresh, _ = tr.holderVoters(allCands, allCands, now, bt)

		// 2. Pre-sight in-flight holder fetch (sent < seen) must NOT cover lacks for pin 6.
		c.voter("fresh-a").out = &clockFire{id: "fresh-a", sent: seedAt, kind: "holder"}
		freeMinusA := []clockCandidate{allCands[0], allCands[1], allCands[3], allCands[4]}
		gotPreSight, _ = tr.holderVoters(freeMinusA, allCands, now, bt)

		// 3. One active post-sight in-flight holder fetch (fresh-a): lacks becomes 1, hedgeAt = fresh-a deadline.
		c.voter("fresh-a").out = &clockFire{id: "fresh-a", sent: now, kind: "holder"}
		wantDeadlineA = now.Add(c.hedgeAfter("fresh-a", bt))
		gotOneInflight, hedgeAtOne = tr.holderVoters(freeMinusA, allCands, now, bt)

		// 4. Two active post-sight in-flight holder fetches (fresh-a, fresh-b): lacks=0 -> nil, hedgeAt = min(deadlineA, deadlineB).
		c.voter("fresh-b").out = &clockFire{id: "fresh-b", sent: now, kind: "holder"}
		wantDeadlineB = now.Add(c.hedgeAfter("fresh-b", bt))
		freeMinusAB := []clockCandidate{allCands[0], allCands[1], allCands[4]}
		gotTwoInflight, hedgeAtTwo = tr.holderVoters(freeMinusAB, allCands, now, bt)

		// 5. Once now reaches fresh-a's hedge deadline (without manually setting out.hedged=true!),
		// fresh-a stops covering lacks so holders[1:] gets hedged cleanly.
		gotPastDeadline, _ = tr.holderVoters(freeMinusAB, allCands, wantDeadlineA, bt)

		// 6. Verify runClock bounds c.nextAt by the active secondary holder's hedge deadline.
		c.voter("fresh-a").out = &clockFire{id: "fresh-a", sent: time.Now(), kind: "holder"}
		c.voter("fresh-b").out = &clockFire{id: "fresh-b", sent: time.Now(), kind: "holder"}
		tr.latestReadAt.Store(time.Now().UnixNano())
		tr.runClock()
		nextAtRunClock = c.nextAt
	})

	require.Len(t, gotFresh, 2)
	assert.Equal(t, []string{"mesh-covered", "fresh-a"}, []string{gotFresh[0].id, gotFresh[1].id},
		"holderVoters must not skip mesh-covered voters and must sort byFreshness before slicing lacks=2")

	require.Len(t, gotPreSight, 2, "pre-sight holder fetch (sent < seen) must not reduce lacks for newer pin")

	require.Len(t, gotOneInflight, 1)
	assert.Equal(t, "mesh-covered", gotOneInflight[0].id)
	assert.Equal(t, wantDeadlineA, hedgeAtOne)

	assert.Empty(t, gotTwoInflight, "two active post-sight holder fetches cover lacks=2")
	assert.Equal(t, wantDeadlineA, hedgeAtTwo, "hedgeAt must be the soonest active holder deadline (%v < %v)", wantDeadlineA, wantDeadlineB)

	require.Len(t, gotPastDeadline, 1, "expired secondary holder must stop covering lacks without mutating out.hedged")
	assert.Equal(t, "mesh-covered", gotPastDeadline[0].id)

	assert.False(t, nextAtRunClock.IsZero())
	assert.LessOrEqual(t, time.Until(nextAtRunClock), 200*time.Millisecond,
		"runClock must bound c.nextAt by the active secondary holder hedge deadline")
}

func TestHeadClock_MinIntervalPacing(t *testing.T) {
	t.Run("clockDemand, readDemand, addTail clamp, fire pace=0, and proveTarget floor", func(t *testing.T) {
		const minInt = 5 * time.Second
		const bt = 250 * time.Millisecond
		n := newPacingClockNet(t, "evm:clock-min-interval-unit", minInt, bt,
			strictLaneVoter{laneVoter{id: "node-a", interval: 10 * time.Second, rtt: 20 * time.Millisecond, polled: true}, false},
		)
		tr := n.c

		assert.Equal(t, max(2*tr.W(), minInt), tr.readDemand())

		// Idle: clockDemand returns false.
		_, ok := tr.clockDemand(time.Now())
		assert.False(t, ok)

		// Under read demand: clockDemand returns minInt, true.
		tr.latestReadAt.Store(time.Now().UnixNano())
		pace, ok := tr.clockDemand(time.Now())
		assert.True(t, ok)
		assert.Equal(t, minInt, pace)

		// addTail clamps retry rung to >= lastFire + pace, proveTarget honors paceFloor
		// (neither firing fireBlock("held") nor scheduling before lastFire+pace),
		// and fire passes 0 (NOT c.pace) to EvmAskHead so headAsk never serves stale errors.
		now := time.Now()
		var tailAt, rungAfterSighted, rungAfterProven time.Time
		onTracker(tr, func() {
			c := &tr.clock
			c.sights = []clockSight{{number: 5, slot: 5, at: now.Add(-bt)}}
			c.fit = []clockSight{{number: 5, slot: 5, at: now.Add(-bt)}}
			c.target = 6
			c.lastFire = now
			c.lastDone = now
			cands := tr.clockCandidates()
			tr.plan(cands, now, bt, minInt)

			// Cache Sighted(6) inside headClockMinInterval must NOT schedule before lastFire + minInt.
			c.proven, c.provenBy, c.provenHeld, c.provenAt = 6, "", false, now.Add(100*time.Millisecond)
			tr.proveTarget(cands, now.Add(100*time.Millisecond), bt)
			require.Len(t, c.rungs, 1)
			rungAfterSighted = c.rungs[0].at

			// By-hash Proven(6, held=true) inside headClockMinInterval must NOT fire fireBlock("held") or move rung earlier.
			c.provedFor = 0
			c.proven, c.provenBy, c.provenHeld, c.provenAt = 6, "node-a", true, now.Add(200*time.Millisecond)
			tr.proveTarget(cands, now.Add(200*time.Millisecond), bt)
			require.Len(t, c.rungs, 1)
			rungAfterProven = c.rungs[0].at

			// addTail clamps retry rung to >= lastFire + pace.
			c.rungs = nil
			tr.addTail(cands, now, bt, false)
			require.Len(t, c.rungs, 1)
			tailAt = c.rungs[0].at

			tr.fire("node-a", now, "probe")
		})
		assert.False(t, rungAfterSighted.Before(now.Add(minInt)), "Sighted must not bypass headClockMinInterval")
		assert.False(t, rungAfterProven.Before(now.Add(minInt)), "Proven must not bypass headClockMinInterval")
		assert.Zero(t, n.heldFetches.Load(), "Proven inside headClockMinInterval must not trigger immediate fireBlock")
		assert.False(t, tailAt.Before(now.Add(minInt)), "addTail must clamp r.at to >= lastFire + pace")

		require.Eventually(t, func() bool {
			n.pacesMu.Lock()
			defer n.pacesMu.Unlock()
			return len(n.paces) >= 1
		}, 2*time.Second, 5*time.Millisecond)
		n.pacesMu.Lock()
		assert.Zero(t, n.paces[0], "fire must pass pace=0 to EvmAskHead (Head Mesh reads HeadClockMinInterval directly)")
		n.pacesMu.Unlock()
	})

	t.Run("paced fast chain caps head fetch rate even on halted tail retries", func(t *testing.T) {
		const bt = 50 * time.Millisecond
		const minInt = 500 * time.Millisecond
		n := newPacingClockNet(t, "evm:clock-min-interval-e2e", minInt, bt,
			strictLaneVoter{laneVoter{id: "node-a", interval: 30 * time.Second, rtt: 10 * time.Millisecond, polled: true}, false},
		)
		n.mintEvery(bt)

		// Cold start via LatestRead wakes cleanly.
		n.c.LatestRead(t.Context(), false)
		require.Eventually(t, func() bool {
			_, ok := n.c.View().Head()
			return ok
		}, 2*time.Second, 10*time.Millisecond)

		n.mu.Lock()
		baseAsks := n.asks["node-a"]
		n.mu.Unlock()

		// Run under continuous reads across 1.2s (24 blocks at 50ms), halting halfway to
		// exercise both planProbe and addTail retry clamping. With minInt=500ms, at most
		// ~2-3 fetches can happen in 1.2s (compared to ~24 without pacing).
		start := time.Now()
		halted := false
		for time.Since(start) < 1200*time.Millisecond {
			if !halted && time.Since(start) >= 600*time.Millisecond {
				n.mu.Lock()
				n.halt = n.top
				n.mu.Unlock()
				halted = true
			}
			n.c.LatestRead(t.Context(), false)
			time.Sleep(30 * time.Millisecond)
		}
		n.mu.Lock()
		gotAsks := n.asks["node-a"] - baseAsks
		n.mu.Unlock()
		assert.GreaterOrEqual(t, gotAsks, 2, "paced clock must keep advancing during demand")
		assert.LessOrEqual(t, gotAsks, 4, "500ms headClockMinInterval over 1.2s must not fire every 50ms block (got %d)", gotAsks)
	})

	t.Run("LatestRead skips premature idle edge within HeadClockMinInterval but wakes on quiet-spell wakeup", func(t *testing.T) {
		const bt = 250 * time.Millisecond
		const minInt = 5 * time.Second
		n := newPacingClockNet(t, "evm:clock-min-interval-edge", minInt, bt,
			strictLaneVoter{laneVoter{id: "node-a", interval: 30 * time.Second, rtt: 10 * time.Millisecond, polled: true}, false},
		)
		tr := n.c

		h1, err := parseChainHeader(testHeader(1, testHash("d", 1), testHash("d", 0)))
		require.NoError(t, err)
		tr.observeSource("node-a", h1, time.Now().Add(-time.Second), HeaderPolled)
		tr.Sync(t.Context())
		require.NotNil(t, tr.state.Load().viewHead())
		tr.lastFireAt.Store(time.Now().Add(-time.Second).UnixNano())
		tr.latestReadAt.Store(time.Now().Add(-20 * time.Second).UnixNano())

		tr.LatestRead(t.Context(), false)
		tr.Sync(t.Context())
		time.Sleep(60 * time.Millisecond)
		n.mu.Lock()
		asksBeforeWake := n.asks["node-a"]
		n.mu.Unlock()
		assert.Zero(t, asksBeforeWake, "LatestRead within HeadClockMinInterval must not trigger premature idle edge fetch")

		n.wokeAt.Store(time.Now().Add(time.Millisecond).UnixNano())
		tr.latestReadAt.Store(time.Now().Add(-20 * time.Second).UnixNano())
		tr.LatestRead(t.Context(), true)
		require.Eventually(t, func() bool {
			n.mu.Lock()
			defer n.mu.Unlock()
			return n.asks["node-a"] >= 1
		}, 2*time.Second, 10*time.Millisecond, "quiet-spell wakeup must still fetch cleanly")
	})
}

func TestHeadMesh_HeadClockMinInterval(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	hub := data.NewInMemoryHeadMeshHub()
	en := true
	const (
		interval      = 10 * time.Second
		minInt        = 30 * time.Second
		fallbackAfter = 2 * time.Second
	)
	hmCfg := &common.HeadMeshConfig{
		Enabled:       &en,
		KeyPrefix:     "us-east-1",
		LeaseTtl:      common.Duration(15 * time.Second),
		FallbackAfter: common.Duration(fallbackAfter),
	}

	skip := true
	newUp := func() *meshFakeUpstream {
		u := newMeshFakeUpstream("paid-rpc", "https://paid.example/key", 500)
		u.cfg.Evm.StatePollerInterval = common.Duration(interval)
		u.cfg.Evm.SkipSyncingCheck = &skip
		return u
	}
	upLeader, upFollower := newUp(), newUp()
	pLeader, _ := newHeadMeshTestPoller(t, hub, "pod-leader", upLeader, hmCfg)
	pFollower, _ := newHeadMeshTestPoller(t, hub, "pod-follower", upFollower, hmCfg)

	// Default (HeadClockMinInterval == 0): headMeshPace uses StatePollerInterval.
	basePace := pLeader.headMeshPace()
	baseLease := pLeader.headMeshLeaseTtl()

	// Set HeadClockMinInterval = 30s (> 10s StatePollerInterval).
	netCfg := &common.NetworkConfig{
		Architecture: common.ArchitectureEvm,
		Evm: &common.EvmNetworkConfig{
			ChainId:              123,
			HeadClockMinInterval: common.Duration(minInt),
		},
	}
	pLeader.SetNetworkConfig(netCfg)
	pFollower.SetNetworkConfig(netCfg)

	assert.Greater(t, pLeader.headMeshPace(), basePace, "headMeshPace must incorporate HeadClockMinInterval when larger than StatePollerInterval")
	assert.Greater(t, pLeader.headMeshLeaseTtl(), baseLease, "headMeshLeaseTtl must scale with HeadClockMinInterval")

	// Leader fetches and publishes 3 heads so follower trusts it (headMeshTrustRun = 3).
	for i := 0; i < headMeshTrustRun; i++ {
		upLeader.blockNum.Store(int64(500 + i + 1))
		a := pLeader.Ask(ctx, common.HeadNeedHash, 0, time.Now().Add(-time.Second), common.AskClock)
		require.NoError(t, a.Err)
		require.Equal(t, common.AskFetched, a.Outcome)
		time.Sleep(15 * time.Millisecond)
	}
	require.Eventually(t, func() bool {
		return pFollower.HeadMeshCovers(time.Now())
	}, 2*time.Second, 10*time.Millisecond)

	// Simulate the leader's shared head being 5s old (> pollCadence ~10ms, < HeadClockMinInterval 30s).
	stale5s := time.Now().Add(-5 * time.Second)
	pFollower.headMeshMu.Lock()
	pFollower.sharedHeadAt = stale5s
	pFollower.sharedLeaderAt = stale5s
	pFollower.headMeshMu.Unlock()

	callsBefore := upFollower.calls.Load()

	// 1. AskClock with after < stale5s resolves via tryHeadMeshFresh using max(pace, HeadClockMinInterval) with zero upstream calls.
	ansFresh := pFollower.Ask(ctx, common.HeadNeedHash, 0, stale5s.Add(-time.Second), common.AskClock)
	assert.Equal(t, common.AskSharedFresh, ansFresh.Outcome)
	assert.Equal(t, callsBefore, upFollower.calls.Load())

	// 2. AskClock with after >= stale5s misses tryHeadMeshFresh, then tryHeadMeshLease evaluates
	// headMeshBudget(max(pace, HeadClockMinInterval)) = 32s > 5s and still skips upstream fetch!
	ansLease := pFollower.Ask(ctx, common.HeadNeedHash, 0, stale5s.Add(time.Second), common.AskClock)
	assert.Equal(t, common.AskSharedFresh, ansLease.Outcome)
	assert.Equal(t, callsBefore, upFollower.calls.Load())

	// 3. P0-1 regression check: on the leader itself, a local fetch older than pollCadence (10ms)
	// MUST NOT be served stale as AskInflight just because HeadClockMinInterval is 30s.
	upLeader.blockNum.Store(600)
	leaderCallsBefore := upLeader.calls.Load()
	ansLeader := pLeader.Ask(ctx, common.HeadNeedHash, 0, time.Now().Add(-time.Minute), common.AskClock)
	assert.NoError(t, ansLeader.Err)
	assert.Equal(t, common.AskFetched, ansLeader.Outcome, "local headAsk must still use pollCadence, not HeadClockMinInterval")
	assert.Greater(t, upLeader.calls.Load(), leaderCallsBefore)
}

func TestHeadClock_StrictStatePollerInterval(t *testing.T) {
	t.Run("mixed strict paid voter and non-strict free voter keeps free at 1/bt and protects strict voter", func(t *testing.T) {
		const bt = 80 * time.Millisecond
		n := newPacingClockNet(t, "evm:clock-strict-mixed", 0, bt,
			strictLaneVoter{laneVoter{id: "paid-strict", interval: 30 * time.Second, rtt: 10 * time.Millisecond, polled: true}, true},
			strictLaneVoter{laneVoter{id: "free-nonstrict", interval: 30 * time.Second, rtt: 15 * time.Millisecond, polled: true}, false},
		)
		n.mintEvery(bt)

		now := time.Now()
		var pool []clockCandidate
		var until time.Time
		var strictWait bool
		onTracker(n.c, func() {
			cands := n.c.clockCandidates()
			pool, until, strictWait = n.c.clock.budget(cands, now, bt, n.c.clock.busy)
		})
		assert.True(t, until.IsZero())
		assert.False(t, strictWait)
		require.Len(t, pool, 1)
		assert.Equal(t, "free-nonstrict", pool[0].id)

		n.c.MarkRead()
		require.Eventually(t, func() bool {
			n.c.MarkRead()
			h, ok := n.c.View().Head()
			return ok && h.Number >= 12
		}, 5*time.Second, 15*time.Millisecond)

		n.mu.Lock()
		paidAsks := n.asks["paid-strict"]
		freeAsks := n.asks["free-nonstrict"]
		n.mu.Unlock()
		assert.LessOrEqual(t, paidAsks, 1, "strict paid voter must never be hammered past its 30s statePollerInterval (paid=%d free=%d)", paidAsks, freeAsks)
		assert.GreaterOrEqual(t, freeAsks, 8, "non-strict free voter must keep 1/bt freshness (paid=%d free=%d)", paidAsks, freeAsks)
	})

	t.Run("strict enforces exact interval with zero bt slack (bt=12s, interval=12s and 15s)", func(t *testing.T) {
		const bt = 12 * time.Second
		now := time.Now()
		for _, tc := range []struct {
			name     string
			interval time.Duration
			elapsed  time.Duration
			wantOpen bool
		}{
			{"12s interval at 11.9s still blocked", 12 * time.Second, 11900 * time.Millisecond, false},
			{"12s interval at 12.0s open", 12 * time.Second, 12 * time.Second, true},
			{"15s interval at 3.0s still blocked (zero bt slack)", 15 * time.Second, 3 * time.Second, false},
			{"15s interval at 14.9s still blocked", 15 * time.Second, 14900 * time.Millisecond, false},
			{"15s interval at 15.0s open", 15 * time.Second, 15 * time.Second, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var c headClock
				c.reset()
				last := now.Add(-tc.elapsed)
				cand := clockCandidate{
					id:       "paid",
					interval: tc.interval,
					strict:   true,
					poller:   askedAt{common.NewFakeEvmStatePoller(0, 0), last},
				}
				assert.Equal(t, !tc.wantOpen, c.strictBlocked(cand, now))
				pool, until, strictWait := c.budget([]clockCandidate{cand}, now, bt, c.busy)
				if tc.wantOpen {
					assert.False(t, strictWait)
					assert.True(t, until.IsZero())
					require.Len(t, pool, 1)
				} else {
					assert.True(t, strictWait)
					assert.Empty(t, pool)
					assert.Equal(t, last.Add(tc.interval), until, "all-strict sleep must wake at exact lastFetch + interval")
				}
			})
		}
	})

	t.Run("all-strict voters sleep until exact interval refresh across budget, planProbe, addTail, and fireRung", func(t *testing.T) {
		const bt = 100 * time.Millisecond
		now := time.Now()
		lastA := now.Add(-2 * time.Second) // 10s interval -> ready at lastA + 10s = now + 8s
		lastB := now.Add(-6 * time.Second) // 10s interval -> ready at lastB + 10s = now + 4s

		n := newPacingClockNet(t, "evm:clock-strict-all-unit", 0, bt,
			strictLaneVoter{laneVoter{id: "paid-a", interval: 10 * time.Second, rtt: 15 * time.Millisecond}, true},
			strictLaneVoter{laneVoter{id: "paid-b", interval: 10 * time.Second, rtt: 15 * time.Millisecond}, true},
		)
		cands := []clockCandidate{
			{id: "paid-a", interval: 10 * time.Second, strict: true, poller: askedAt{common.NewFakeEvmStatePoller(0, 0), lastA}},
			{id: "paid-b", interval: 10 * time.Second, strict: true, poller: askedAt{common.NewFakeEvmStatePoller(0, 0), lastB}},
		}
		wantSoonest := lastB.Add(10 * time.Second)

		var (
			budgetPool  []clockCandidate
			budgetUntil time.Time
			strictWait  bool
			probeRung   clockRung
			tailRung    clockRung
			reschedRung clockRung
			sentLen     int
		)
		onTracker(n.c, func() {
			c := &n.c.clock
			c.sights = []clockSight{{number: 5, slot: 5, at: now.Add(-bt)}}
			c.fit = []clockSight{{number: 5, slot: 5, at: now.Add(-bt)}}
			c.target = 6
			c.lastDone = now
			c.lastFire = now

			budgetPool, budgetUntil, strictWait = c.budget(cands, now, bt, c.busy)
			probeRung = c.planProbe(cands, now.Add(bt), bt, 0)

			c.rungs = nil
			n.c.addTail(cands, now, bt, false)
			require.Len(t, c.rungs, 1)
			tailRung = c.rungs[0]

			c.rungs = nil
			n.c.fireRung(cands, clockRung{id: "paid-a", at: now, kind: "probe"}, now, bt)
			sentLen = len(c.sent)
			require.Len(t, c.rungs, 1)
			reschedRung = c.rungs[0]
		})

		assert.Empty(t, budgetPool)
		assert.True(t, strictWait)
		assert.Equal(t, wantSoonest, budgetUntil)
		assert.Equal(t, wantSoonest, probeRung.at)
		assert.Empty(t, probeRung.id)
		assert.Equal(t, wantSoonest, tailRung.at)
		assert.Zero(t, sentLen)
		assert.Equal(t, wantSoonest, reschedRung.at)

		// An over-cadence strict voter (rtt >= bt) whose interval HAS refreshed must still be returned by budget (no deadlock).
		var slowPool []clockCandidate
		var slowUntil time.Time
		var slowStrictWait bool
		onTracker(n.c, func() {
			c := &n.c.clock
			c.voter("paid-b").rtt = 250 * time.Millisecond
			c.voter("paid-b").samples = 2
			slowPool, slowUntil, slowStrictWait = c.budget(cands, wantSoonest, bt, c.busy)
		})
		assert.False(t, slowStrictWait)
		assert.True(t, slowUntil.IsZero())
		require.Len(t, slowPool, 1)
		assert.Equal(t, "paid-b", slowPool[0].id)
	})

	t.Run("non-strict in-flight wait sets strictWait=false and preserves origin/main planProbe and addTail", func(t *testing.T) {
		const bt = 250 * time.Millisecond
		now := time.Now()
		n := newClockNet(t, "evm:clock-nonstrict-inflight-budget",
			laneVoter{id: "a", interval: 10 * time.Second, rtt: 30 * time.Millisecond, polled: true},
			laneVoter{id: "b", interval: 10 * time.Second, rtt: 30 * time.Millisecond, polled: true},
		)
		cands := []clockCandidate{
			{id: "a", interval: 10 * time.Second, poller: justAsked{common.NewFakeEvmStatePoller(0, 0)}},
			{id: "b", interval: 10 * time.Second, poller: justAsked{common.NewFakeEvmStatePoller(0, 0)}},
		}

		var (
			budgetUntil time.Time
			strictWait  bool
			probeRung   clockRung
			tailRung    clockRung
		)
		onTracker(n.c, func() {
			c := &n.c.clock
			c.sampleRTT("a", 30*time.Millisecond)
			c.sampleRTT("b", 30*time.Millisecond)
			c.sights = []clockSight{{number: 5, slot: 5, at: now}}
			c.fit = []clockSight{{number: 5, slot: 5, at: now}}
			c.target = 6
			c.ladder = true
			c.lastDone = now
			// Simulate an unhedged vote in flight on "a" at top=5 whose hedge is ~100ms out.
			c.voter("a").out = &clockFire{id: "a", sent: now, top: 5, kind: "vote"}

			_, budgetUntil, strictWait = c.budget(cands, now, bt, c.busy)
			// planProbe with sk=now+50ms (before hedge) must still schedule at sk-rtt, NOT wait for hedge.
			probeRung = c.planProbe(cands, now.Add(50*time.Millisecond), bt, 0)
			// addTail must still pick a voter at tailGap (origin/main behavior) rather than sleeping to hedge.
			c.rungs = nil
			n.c.addTail(cands, now, bt, false)
			require.Len(t, c.rungs, 1)
			tailRung = c.rungs[0]
		})
		assert.False(t, budgetUntil.IsZero(), "in-flight non-strict fetch should still return until")
		assert.False(t, strictWait, "in-flight non-strict wait must NOT set strictWait=true")
		assert.Equal(t, now.Add(20*time.Millisecond), probeRung.at, "planProbe must keep sk-rtt for non-strict in-flight wait")
		assert.NotEmpty(t, tailRung.id, "addTail must keep origin/main voter selection when strictWait=false")
	})

	t.Run("mixed strict with all non-strict busy falls back to free in-budget strict voter", func(t *testing.T) {
		const bt = 100 * time.Millisecond
		now := time.Now()
		var c headClock
		c.reset()
		// strict voter has refreshed budget but rtt >= bt (usable=true, keeps=false);
		// non-strict voter is currently busy (out past hedge so Loop 2 skips it).
		c.voter("strict-due").rtt = 250 * time.Millisecond
		c.voter("strict-due").samples = 2
		c.voter("free-busy").rtt = 10 * time.Millisecond
		c.voter("free-busy").samples = 2
		c.voter("free-busy").out = &clockFire{id: "free-busy", sent: now.Add(-time.Second), kind: "probe"}

		cands := []clockCandidate{
			{id: "strict-due", interval: 10 * time.Second, strict: true, poller: askedAt{common.NewFakeEvmStatePoller(0, 0), now.Add(-15 * time.Second)}},
			{id: "free-busy", interval: 10 * time.Second, strict: false, poller: justAsked{common.NewFakeEvmStatePoller(0, 0)}},
		}
		pool, until, strictWait := c.budget(cands, now, bt, c.busy)
		assert.False(t, strictWait)
		assert.True(t, until.IsZero())
		require.Len(t, pool, 1)
		assert.Equal(t, "strict-due", pool[0].id, "when all non-strict voters are busy, free in-budget strict voter should be used")
	})

	t.Run("all-strict warm idle edge unblocks LatestRead immediately, clears plan when !demanded, and handles quiet-spell wake consistently", func(t *testing.T) {
		const bt = 100 * time.Millisecond
		n := newPacingClockNet(t, "evm:clock-strict-edge", 0, bt,
			strictLaneVoter{laneVoter{id: "paid-a", interval: 30 * time.Second, rtt: 10 * time.Millisecond, polled: true}, true},
			strictLaneVoter{laneVoter{id: "paid-b", interval: 30 * time.Second, rtt: 10 * time.Millisecond, polled: true}, true},
		)
		tr := n.c

		// 1. Cold start (no sights/viewHead yet): LatestRead wakes immediately and fetches.
		tr.LatestRead(t.Context(), false)
		require.Eventually(t, func() bool {
			_, ok := tr.View().Head()
			return ok
		}, 2*time.Second, 10*time.Millisecond)

		n.mu.Lock()
		asksAfterCold := n.asks["paid-a"] + n.asks["paid-b"]
		n.mu.Unlock()
		require.GreaterOrEqual(t, asksAfterCold, 1)

		// 2. Warm idle edge (viewHead exists, all strict voters fetched < 30s ago).
		tr.latestReadAt.Store(time.Now().Add(-time.Minute).UnixNano())
		start := time.Now()
		tr.LatestRead(t.Context(), false)
		took := time.Since(start)
		tr.Sync(t.Context())
		time.Sleep(80 * time.Millisecond)

		assert.Less(t, took, 500*time.Millisecond)
		n.mu.Lock()
		asksAfterWarmEdge := n.asks["paid-a"] + n.asks["paid-b"]
		n.mu.Unlock()
		assert.Equal(t, asksAfterCold, asksAfterWarmEdge)

		// 3. P2-2: Unblocking all-strict edge when !demanded clears plan and leaves nextAt zero.
		var nextAtIdle time.Time
		var plannedIdle bool
		onTracker(tr, func() {
			tr.latestReadAt.Store(0)
			ch := make(chan struct{})
			tr.edge.Store(&ch)
			tr.runClock()
			nextAtIdle = tr.clock.nextAt
			plannedIdle = tr.clock.planned
		})
		assert.True(t, nextAtIdle.IsZero(), "idle unblocked all-strict edge must not arm nextAt")
		assert.False(t, plannedIdle)

		// 4. P2-3: Quiet-spell wakeup (AwaitingWakeHead == true) consistency in edgeVoters:
		// prefers unblocked voters first, falls back to cands only when all voters are strict-blocked.
		now := time.Now()
		n.wokeAt.Store(now.Add(time.Minute).UnixNano())
		var idsMixed, idsAllStrict []string
		onTracker(tr, func() {
			tr.voters.Need = 2
			mixed := []clockCandidate{
				{id: "paid-a", interval: 30 * time.Second, strict: true, poller: justAsked{common.NewFakeEvmStatePoller(0, 0)}},
				{id: "free-b", interval: 30 * time.Second, strict: false, poller: justAsked{common.NewFakeEvmStatePoller(0, 0)}},
				{id: "free-c", interval: 30 * time.Second, strict: false, poller: justAsked{common.NewFakeEvmStatePoller(0, 0)}},
			}
			idsMixed = tr.edgeVoters(mixed, "free-b", now, bt)
			allStrict := []clockCandidate{
				{id: "paid-a", interval: 30 * time.Second, strict: true, poller: justAsked{common.NewFakeEvmStatePoller(0, 0)}},
				{id: "paid-b", interval: 30 * time.Second, strict: true, poller: justAsked{common.NewFakeEvmStatePoller(0, 0)}},
			}
			idsAllStrict = tr.edgeVoters(allStrict, "paid-a", now, bt)
		})
		assert.Equal(t, []string{"free-c"}, idsMixed, "quiet-spell wake must prefer unblocked voters over strict-blocked")
		assert.Equal(t, []string{"paid-b"}, idsAllStrict, "quiet-spell wake must fall back to all strict voters when none are unblocked")
	})

	t.Run("all-strict voters end-to-end respect exact statePollerInterval under continuous demand", func(t *testing.T) {
		const bt = 50 * time.Millisecond
		const interval = 450 * time.Millisecond
		n := newPacingClockNet(t, "evm:clock-strict-all-e2e", 0, bt,
			strictLaneVoter{laneVoter{id: "paid-a", interval: interval, rtt: 10 * time.Millisecond}, true},
		)
		n.mintEvery(bt)

		n.c.MarkRead()
		require.Eventually(t, func() bool {
			_, ok := n.c.View().Head()
			return ok
		}, 2*time.Second, 10*time.Millisecond)

		n.mu.Lock()
		baseAsks := n.asks["paid-a"]
		n.mu.Unlock()

		// Run under continuous demand for 1.0s (~20 blocks at 50ms).
		// Exact interval=450ms allows ~2 fetches in 1.0s, never 20.
		start := time.Now()
		for time.Since(start) < time.Second {
			n.c.MarkRead()
			time.Sleep(25 * time.Millisecond)
		}
		n.mu.Lock()
		gotAsks := n.asks["paid-a"] - baseAsks
		n.mu.Unlock()
		assert.GreaterOrEqual(t, gotAsks, 1, "all-strict voter must keep refreshing at its interval")
		assert.LessOrEqual(t, gotAsks, 3, "all-strict 450ms voter over 1s must not be polled at 50ms block cadence (got %d)", gotAsks)
	})
}
