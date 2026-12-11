package realworld

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/erpc/erpc/test/chainsim"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"
	"google.golang.org/grpc/codes"
)

// Bounds of the chain-behaviour scenarios (§19 C2, C6, C8, C10, C11, C14,
// C15, C16, C17, C18).
const (
	// c6Halt: the chain makes no block this long (§19 C6); c6Sample: how
	// often Latest is read meanwhile (harness).
	c6Halt   = 3 * time.Minute
	c6Sample = 5 * time.Second

	// c8BlockTime: C8's chain runs at twice the baseline rate (§19 C8).
	c8BlockTime = 100 * time.Millisecond

	// c10Blocks: empty blocks in a row (§19 C10).
	c10Blocks = 100

	// c11Txs: receipts per big block (§19 C11); c11Blocks: block times the
	// chain mints them. c11Bound: a big block's receipts are one tracker
	// fetch, bounded by its 10s (§8), after the healthy bound.
	c11Txs    = 5000
	c11Blocks = 5
	c11Bound  = healthyDelivery + fetchTimeout

	// c14Blocks: blocks two of four voters stay on a branch that does not
	// link (harness).
	c14Blocks = 30

	// c15Run: C15 runs past the 60s after which a tap waiting on one
	// block's receipts closes 1013 (§10.2), with c15Empty empty blocks
	// planned in a row at its start (harness).
	c15Run   = logsCloseSpread + 20*time.Second
	c15Empty = 10

	// c16First: C16's chain runs in the millions before its reset;
	// c16ResetHead: every vendor's head after it (§19 C16). c16Follow:
	// Latest follows a fall past the regression guard's 1024 blocks once
	// the guard's 60s hold fails open (§6.4, erpc/networks.go
	// servedTipRegressionTTL), plus 60s. c16FullPoll: statePollerInterval's
	// default, the full poll that moves the counter of an upstream no
	// source, Ask or client request moves (§6.8).
	c16First     = 5_000_000
	c16ResetHead = 10
	c16Follow    = 2 * time.Minute
	c16FullPoll  = 30 * time.Second
	// c16DeadCursor: a stream resumed from an old-chain cursor ends
	// OUT_OF_RANGE within W of the ceiling's fall (§10.1); the harness
	// opens it once every counter followed, after the fall.
	c16DeadCursor = liveBound + reconnectSlack

	// c17Halt: C17's chain makes no block this long, past maxBackfill
	// (§19 C17). Then c17Blocks blocks come one at a time, each up to
	// c17MaxGap after the last. The EMA grows at most 1.2× per sample
	// (alpha 0.1, samples capped at 3× the EMA, §6.7), so from the
	// chain's 0.2s it needs 26 samples to reach 20s, where W = 3 × bt
	// meets its cap (§1): W stays below the cap for c17Blocks unless one
	// sample across the halt moves it. wCap: W's cap (§1).
	c17Halt   = 30 * time.Minute
	c17Blocks = 20
	c17MaxGap = 60 * time.Second
	wCap      = 60 * time.Second

	// c18FinalityDepth: C18's one vendor finalizes this far below its
	// head, as a parachain whose finality follows its relay chain closely;
	// c18Depth: the reorg replaces the head and the 2 siblings below it,
	// from the fork point 3 below the head, so a pin at the vendor's
	// finalized height reverts (§19 C18). c18PollInterval keeps the full
	// poll, which polls finalized, out of the reorg's few seconds on most
	// pods (harness).
	c18FinalityDepth = 2
	c18Depth         = 3
	c18PollInterval  = 5 * time.Minute
)

// C2: a reorg reorgWindow − 1 deep. As C1, every client that received a
// replaced block is told: newHeads and gRPC from the fork point + 1, logs
// with removed:true; no tap goes out of range (§19 C2; §10.2).
func c2() spec {
	return spec{name: "C2", bound: healthyDelivery, body: func(s *scenario) {
		s.blocks(50)
		oor := make([]float64, len(s.h.pods))
		for pod := range s.h.pods {
			oor[pod] = s.tapsLost(pod)
		}
		s.reorg(reorgWindow - 1)
		s.blocks(25)
		s.requireReorgsTold()
		for pod := range s.h.pods {
			if v := s.tapsLost(pod); v > oor[pod] {
				s.violate(s.name, "pod-%d: %v taps out of range on a %d-deep reorg, inside reorgWindow %d", pod+1, v-oor[pod], reorgWindow-1, reorgWindow)
			}
		}
	}}
}

// C6: the chain makes no block for c6Halt while every client stays
// connected. No wss source reconnects or resubscribes, no gRPC stream or
// ws subscription ends (the clients' oracles), and Latest stays frozen at
// the halted head (§19 C6; §10.2: a Read at the head of a chain that makes
// no blocks waits without end; §15.1 the chain makes no blocks).
func c6() spec {
	return spec{name: "C6", bound: healthyDelivery, body: func(s *scenario) {
		s.blocks(25)
		wss := []string{"ws-a", "ws-b"}
		connects, subs := map[string]int64{}, map[string]int64{}
		for _, key := range wss {
			st := s.vendors[key].Stats()
			connects[key], subs[key] = st.Connects, st.HeadsSubscribes
		}
		s.chain.Halt(true)
		tip := s.chain.Tip()
		at := time.Now()
		s.logf("no blocks for %s from %d", c6Halt, tip.Number)
		time.Sleep(liveBound)
		frozen := make([]uint64, len(s.h.pods))
		moved := make([]bool, len(s.h.pods))
		for time.Since(at) < c6Halt {
			for pod := range s.h.pods {
				var bn hexutil.Uint64
				if err := s.call(pod, &bn, "eth_blockNumber"); err != nil {
					s.violate(s.name, "pod-%d: eth_blockNumber on a halted chain: %v", pod+1, err)
					continue
				}
				switch {
				case frozen[pod] == 0:
					frozen[pod] = uint64(bn)
					if uint64(bn)+headSlackBlocks < tip.Number {
						s.violate(s.name, "pod-%d: eth_blockNumber %d, %d below the halted head %d", pod+1, bn, tip.Number-uint64(bn), tip.Number)
					}
				case uint64(bn) != frozen[pod] && !moved[pod]:
					moved[pod] = true
					s.violate(s.name, "pod-%d: eth_blockNumber moved from %d to %d %s into a halt: Latest not frozen", pod+1, frozen[pod], bn, time.Since(at).Round(time.Second))
				}
			}
			time.Sleep(c6Sample)
		}
		for _, key := range wss {
			st := s.vendors[key].Stats()
			if n := st.Connects - connects[key]; n > 0 {
				s.violate(s.name, "%s got %d connections during a %s halt: a source reconnected", s.upstream(key), n, c6Halt)
			}
			if n := st.HeadsSubscribes - subs[key]; n > 0 {
				s.violate(s.name, "%s got %d newHeads subscribes during a %s halt: a source resubscribed", s.upstream(key), n, c6Halt)
			}
		}
		s.chain.Halt(false)
		s.logf("blocks again after %s", time.Since(at).Round(time.Second))
		s.blocks(25)
	}}
}

// C8: U5 and C1 at twice the rate: 100 ms blocks, every vendor answering
// 429 for u5Blocks, then 1–3 deep reorgs. The results are theirs: nobody
// benched, delivery resumes within u5ResumeBlocks block times, every
// client told of every reorg (§19 C8).
func c8() spec {
	return spec{name: "C8", bound: healthyDelivery, sim: chainsim.Config{BlockTime: c8BlockTime}, body: func(s *scenario) {
		s.blocks(50)
		throttleAll(s)
		s.blocks(25)
		for range 12 {
			s.blocks(15)
			s.reorg(1 + rand.IntN(3))
		}
		s.blocks(25)
		s.requireReorgsTold()
	}}
}

// C10: c10Blocks empty blocks in a row. No vendor gets a receipts call for
// any of them, and every header client gets every one (§19 C10; §11: an
// empty bloom needs no receipts).
func c10() spec {
	return spec{name: "C10", bound: healthyDelivery, body: func(s *scenario) {
		s.blocks(25)
		kinds := make([]chainsim.Kind, c10Blocks)
		for i := range kinds {
			kinds[i] = chainsim.KindEmpty
		}
		s.chain.Plan(kinds...)
		from := time.Now()
		s.blocks(c10Blocks)
		to := time.Now()
		s.blocks(25)
		var empty []*chainsim.Block
		for _, b := range s.chain.MintedBetween(from, to) {
			if b.Kind() == chainsim.KindEmpty {
				empty = append(empty, b)
			}
		}
		if len(empty) < c10Blocks/2 {
			s.violate("harness", "%d empty blocks minted, planned %d", len(empty), c10Blocks)
		}
		for _, b := range empty {
			for key, v := range s.vendors {
				if calls, _ := v.ReceiptsOf(b.Hash); calls > 0 {
					s.violate(s.name, "%s got %d receipts calls for empty block %d", s.upstream(key), calls, b.Number)
				}
			}
		}
		s.requireGot(empty)
	}}
}

// requireGot: every header client received every block of bs.
func (s *scenario) requireGot(bs []*chainsim.Block) {
	var cs []*clientBase
	for _, c := range s.heads {
		cs = append(cs, &c.clientBase)
	}
	for _, g := range s.grpcs {
		cs = append(cs, &g.clientBase)
	}
	for _, c := range cs {
		got := map[hash]bool{}
		c.mu.Lock()
		for _, d := range c.deliveries {
			got[d.hash] = true
		}
		c.mu.Unlock()
		for _, b := range bs {
			if !got[b.Hash] {
				s.violate(c.name, "never received block %d %s", b.Number, short(b.Hash))
				break
			}
		}
	}
}

// C11: for c11Blocks block times every non-empty block holds c11Txs
// receipts, and every upstream has a breaker that opens on 2 failures of 4.
// Every client's logs equal the canonical logs, and no breaker opens:
// tracker fetches never feed one (§19 C11; §8).
func c11() spec {
	breaker := map[string]interface{}{"failsafe": []map[string]interface{}{{
		"matchMethod": "*",
		"circuitBreaker": map[string]interface{}{
			"failureThresholdCount": 2, "failureThresholdCapacity": 4, "halfOpenAfter": "5m",
			"successThresholdCount": 1, "successThresholdCapacity": 1,
		},
	}}}
	up := map[string]map[string]interface{}{}
	for _, v := range baseVendors {
		up[v.key] = breaker
	}
	return spec{name: "C11", bound: c11Bound, up: up, body: func(s *scenario) {
		s.blocks(25)
		s.chain.BigBlocks(c11Txs)
		from := time.Now()
		s.logf("blocks of %d receipts for %d block times", c11Txs, c11Blocks)
		s.blocks(c11Blocks)
		s.chain.BigBlocks(0)
		to := time.Now()
		s.blocks(50)
		big := 0
		for _, b := range s.chain.MintedBetween(from, to) {
			if b.TxCount() == c11Txs {
				big++
			}
		}
		if big == 0 {
			s.violate("harness", "no block of %d receipts minted", c11Txs)
		}
		for pod := range s.h.pods {
			for key := range s.vendors {
				if v, _ := s.projectMetric(pod, "erpc_upstream_breaker_state_change_total", map[string]string{"upstream": s.upstream(key), "transition": "closed_to_open"}); v > 0 {
					s.violate(s.name, "pod-%d: %s's breaker opened %v times on %d-receipt blocks", pod+1, s.upstream(key), v, c11Txs)
				}
			}
		}
	}}
}

// C14: vendor-b (ws-b, http-b), 2 of 4 voters, moves to a branch at the
// canonical heights that links to no block of the chain, for c14Blocks.
// The canonical chain stays: no client gets a block of that branch, and
// Latest never stalls or leaves the canonical heights (§19 C14; §6.5).
func c14() spec {
	return spec{name: "C14", bound: settleDelivery, body: func(s *scenario) {
		s.blocks(25)
		wsb := s.vendors["ws-b"]
		stop := s.watchLatest(func(pod int, bn, tip uint64) {
			s.violate(s.name, "pod-%d: eth_blockNumber %d against the tip %d while vendor-b votes a branch that does not link (slack %d)", pod+1, bn, tip, headSlackBlocks)
		})
		f := s.chain.StartDetached(wsb, s.vendors["http-b"])
		s.mu.Lock()
		s.fork = wsb.Head()
		s.mu.Unlock()
		s.logf("vendor-b on a branch that links nowhere, from %d %s", s.fork.Number, short(s.fork.Hash))
		s.blocks(c14Blocks)
		stop()
		s.chain.EndFork(f)
		s.logf("vendor-b back on the canonical chain")
		s.blocks(25)
		s.requireNoMinorityDelivered()
	}}
}

// C15: a chain whose hashes and roots are not Ethereum's (Hedera, Kaia):
// no header hashes to its hash, and an empty block's transactionsRoot is
// keccak(""), not the empty-trie root. The network sets
// validateTransactionsRoot: false, so a header with gasUsed 0 is an empty
// block. One ws logs client per pod reads every block: no empty block's
// receipts are fetched, no receipts or logs fetch fails, and no tap closes
// 1013 (§19 C15; §11 receipts answer).
func c15() spec {
	return spec{name: "C15", bound: healthyDelivery, sim: chainsim.Config{Foreign: true},
		network: map[string]interface{}{"directiveDefaults": map[string]interface{}{"validateTransactionsRoot": false}},
		clients: func(s *scenario) {
			for pod := range s.h.pods {
				s.addLogs(fmt.Sprintf("p%d-logs", pod+1), pod, 0)
			}
		},
		body: func(s *scenario) {
			s.blocks(25)
			plan := make([]chainsim.Kind, c15Empty)
			for i := range plan {
				plan[i] = chainsim.KindEmpty
			}
			from := s.chain.Plan(plan...).Number + 1
			s.logf("%d empty blocks from %d, then %s of random blocks", c15Empty, from, c15Run)
			time.Sleep(c15Run)
			to := s.chain.Tip().Number
			empty := 0
			for n := from; n <= to; n++ {
				b := s.chain.CanonAt(n)
				if b == nil || b.Kind() != chainsim.KindEmpty {
					continue
				}
				empty++
				for key, v := range s.vendors {
					if calls, _ := v.ReceiptsOf(b.Hash); calls > 0 {
						s.violate(s.name, "%s answered %d receipts calls for empty block %d", s.upstream(key), calls, n)
					}
				}
			}
			if empty < c15Empty {
				s.violate("harness", "only %d empty blocks minted from %d to %d", empty, from, to)
			}
			for pod := range s.h.pods {
				for _, kind := range []string{"receipts", "logs"} {
					if v, _ := s.metric(pod, "erpc_chain_tracker_fetch_total", map[string]string{"kind": kind, "outcome": "error"}); v > 0 {
						s.violate(s.name, "pod-%d: %v failed %s fetches on a chain whose empty blocks carry a foreign root", pod+1, v, kind)
					}
				}
				if v := s.tapsLost(pod); v > 0 {
					s.violate(s.name, "pod-%d: %v taps out of range, 1013 for a logs client", pod+1, v)
				}
			}
		}}
}

// C16: a testnet reset. Every vendor's head drops from the millions to
// c16ResetHead on a new genesis, same chain id. Each pod's eth_blockNumber
// follows within c16Follow; every tap restarts on the new chain (ws logs
// end 1013 and resubscribe, gRPC ends OUT_OF_RANGE and starts over); every
// pod's latest counter of every upstream, and the shared one, follow the
// new chain; a stream resumed from an old-chain cursor no tree holds ends
// OUT_OF_RANGE; and no read is answered from the old chain, though its
// finalized block was cached permanently. A read of an old-chain block
// at or below the Latest the regression guard holds may count
// served_missing, and tap_promise_broken while the old pins stand; no
// other may (§6.4, §14, §10.1, §10.2; §17; §19 C16).
func c16() spec {
	return spec{name: "C16", cache: true, bound: healthyDelivery, sim: chainsim.Config{First: c16First},
		allow: []string{"ws:logs-end", "ws:jump", "grpc:OutOfRange"},
		body: func(s *scenario) {
			s.blocks(25)
			// Finalized trails the vendors' tag by up to one full poll
			// (§6.5); a request naming the tag waits for its refresh (§6.4).
			fin := s.chain.Tip().Number - chainsim.FinalizedLag
			for pod := range s.h.pods {
				b := s.blockOf(s.blockAnswer(pod, "", "eth_getBlockByNumber", "finalized", false))
				if b == nil {
					s.violate(s.name, "pod-%d: eth_getBlockByNumber(finalized) answered no block", pod+1)
					return
				}
				fin = min(fin, b.Number)
			}
			old := s.probeAt(fin - 20)
			if old == nil {
				s.violate("harness", "no old block below the finalized tag holds transactions")
				return
			}
			// A block is cached as final once N ≤ Head.Finalized and N ≤
			// its serving upstream's own finalized report (§6.4 Finality),
			// which trails the tag by up to one full poll: the probe waits
			// until every voter's report on every pod covers it.
			for until := time.Now().Add(c16FullPoll + liveBound); ; time.Sleep(scrapeEvery) {
				low := ""
				for pod := range s.h.pods {
					for key := range s.vendors {
						id := s.upstream(key)
						if v, _ := s.metric(pod, "erpc_upstream_finalized_block_number", map[string]string{"upstream": id}); uint64(v) < old.Number {
							low = fmt.Sprintf("pod-%d: %s finalized %v", pod+1, id, v)
						}
					}
				}
				if low == "" {
					break
				}
				if time.Now().After(until) {
					s.violate(s.name, "%s, below block %d the tag covered %s ago (bound one full poll)", low, old.Number, c16FullPoll+liveBound)
					return
				}
			}
			for pod := range s.h.pods {
				s.requireCachedAs(pod, old.Number, cacheFinal)
				if got := s.blockAnswer(pod, "", "eth_getBlockByNumber", hexutil.EncodeUint64(old.Number), false); got != old.Hash.Hex() {
					s.violate(s.name, "pod-%d: eth_getBlockByNumber(%d) before the reset answered %s", pod+1, old.Number, got)
				}
				if got := s.blockAnswer(pod, "", "eth_getBlockByHash", old.Hash.Hex(), false); got != old.Hash.Hex() {
					s.violate(s.name, "pod-%d: eth_getBlockByHash(%s) before the reset answered %s", pod+1, short(old.Hash), got)
				}
			}
			was := s.chain.Tip()
			// Below the old tip by more than reorgWindow: the old tree,
			// held while its top is inside maxBackfill, no longer holds it.
			dead := s.chain.CanonAt(was.Number - 2*reorgWindow)
			missing0, promise0 := make([]float64, len(s.h.pods)), make([]float64, len(s.h.pods))
			for pod := range s.h.pods {
				missing0[pod], _ = s.metric(pod, "erpc_head_refusal_total", map[string]string{"rule": "served_missing"})
				promise0[pod], _ = s.metric(pod, "erpc_tap_promise_broken_total", nil)
			}
			at := time.Now()
			ex := s.excuse(-1, at)
			tip := s.chain.Reset(c16ResetHead)
			s.logf("testnet reset: head %d %s → %d %s", was.Number, short(was.Hash), tip.Number, short(tip.Hash))
			followed := make([]time.Time, len(s.h.pods))
			for left := len(s.h.pods); left > 0 && time.Since(at) < c16Follow+reconnectSlack; {
				time.Sleep(scrapeEvery)
				for pod := range s.h.pods {
					if !followed[pod].IsZero() {
						continue
					}
					var bn hexutil.Uint64
					if err := s.call(pod, &bn, "eth_blockNumber"); err == nil && uint64(bn) < c16First {
						followed[pod] = time.Now()
						left--
						s.logf("pod-%d: eth_blockNumber %d, %s after the reset", pod+1, bn, time.Since(at).Round(100*time.Millisecond))
					}
				}
			}
			last := at
			for pod, t := range followed {
				switch {
				case t.IsZero():
					s.violate(s.name, "pod-%d: eth_blockNumber still on the old chain %s after the reset (bound %s)", pod+1, time.Since(at).Round(time.Second), c16Follow)
				case t.Sub(at) > c16Follow:
					s.violate(s.name, "pod-%d: eth_blockNumber followed the reset after %s (bound %s)", pod+1, t.Sub(at).Round(time.Second), c16Follow)
				}
				if t.After(last) {
					last = t
				}
			}
			// Reads sent while the guard held Latest end within W of its
			// release, which the pod's eth_blockNumber showed.
			time.Sleep(time.Until(last.Add(liveBound)))
			for pod := range s.h.pods {
				v, _ := s.metric(pod, "erpc_head_refusal_total", map[string]string{"rule": "served_missing"})
				p, _ := s.metric(pod, "erpc_tap_promise_broken_total", nil)
				s.logf("pod-%d: %v served_missing, %v tap_promise_broken while the guard held Latest", pod+1, v-missing0[pod], p-promise0[pod])
				s.owe(pod, "served_missing", v-missing0[pod])
				s.owe(pod, "tap_promise_broken", p-promise0[pod])
			}
			// Taps restart once the pins re-anchor, after Latest follows,
			// within c16Follow; ws logs then close 1013 over
			// logsCloseSpread from their end (§10.2).
			time.Sleep(time.Until(last.Add(logsCloseSpread + reconnectSlack)))
			s.requireCountersFollow()
			for pod := range s.h.pods {
				rctx, cancel := context.WithCancel(s.ctx)
				n := dead.Number
				e, ok := next(s.openStream(rctx, pod, &n, dead.Hash.Bytes()), c16DeadCursor)
				if !ok || e.h != nil || e.code != codes.OutOfRange {
					got := fmt.Sprintf("end %s %s", e.code, e.msg)
					if e.h != nil {
						got = fmt.Sprintf("header %d", e.h.Number)
					} else if !ok {
						got = "nothing"
					}
					s.violate(s.name, "pod-%d: stream resumed from old-chain cursor %d %s: %s within %s, not OUT_OF_RANGE", pod+1, n, short(dead.Hash), got, c16DeadCursor)
				}
				cancel()
			}
			for pod := range s.h.pods {
				var raw json.RawMessage
				err := s.call(pod, &raw, probeMethod, hexutil.EncodeUint64(old.Number))
				if err == nil && len(raw) > 0 && string(raw) != "null" {
					s.violate(s.name, "pod-%d: %s(%d), an old-chain block cached as final, answered %s after the reset", pod+1, probeMethod, old.Number, raw)
				}
				if got := s.blockAnswer(pod, "", "eth_getBlockByNumber", hexutil.EncodeUint64(old.Number), false); got == old.Hash.Hex() {
					s.violate(s.name, "pod-%d: eth_getBlockByNumber(%d) answered the old chain's block after the reset", pod+1, old.Number)
				}
				if got := s.blockAnswer(pod, "", "eth_getBlockByHash", old.Hash.Hex(), false); got == old.Hash.Hex() {
					s.violate(s.name, "pod-%d: eth_getBlockByHash(%s) answered the old chain's block after the reset", pod+1, short(old.Hash))
				}
			}
			var taps []*clientBase
			for _, c := range s.heads {
				taps = append(taps, &c.clientBase)
			}
			for _, g := range s.grpcs {
				taps = append(taps, &g.clientBase)
			}
			for _, c := range s.logs {
				taps = append(taps, &c.clientBase)
			}
			restarted := func(c *clientBase) bool {
				c.mu.Lock()
				defer c.mu.Unlock()
				return slices.ContainsFunc(c.deliveries, func(d delivery) bool { return d.number < c16First && d.at.After(at) })
			}
			waiting := func(c *clientBase) bool { return !restarted(c) }
			for tapsBy := at.Add(c16Follow + logsCloseSpread + reconnectSlack); time.Now().Before(tapsBy) && slices.ContainsFunc(taps, waiting); {
				time.Sleep(scrapeEvery)
			}
			s.endExcuse(ex, time.Now())
			for _, c := range taps {
				if !restarted(c) {
					s.violate(c.name, "received no block of the new chain within %s of the reset", time.Since(at).Round(time.Second))
				}
			}
			for range c5WatchBlocks {
				for pod := range s.h.pods {
					s.requireLatestFollows(pod)
				}
				s.blocks(1)
			}
		}}
}

// requireCountersFollow: on every pod, each upstream's latest block, and
// its shared counter, reach the chain's tip within one full poll and stand
// at or below it: no instance keeps a counter of the old chain (§14).
func (s *scenario) requireCountersFollow() {
	near := func(v float64) bool {
		tip := s.chain.Tip().Number
		return uint64(v) <= tip && uint64(v)+headSlackBlocks >= tip
	}
	within := c16FullPoll + liveBound + reconnectSlack
	for key := range s.vendors {
		up := s.upstream(key)
		for pod := range s.h.pods {
			if v, ok := s.waitMetric(pod, "erpc_upstream_latest_block_number", map[string]string{"upstream": up}, within, near); !ok {
				s.violate(s.name, "pod-%d: %s's latest block %v, not within %d of the tip %d", pod+1, up, v, headSlackBlocks, s.chain.Tip().Number)
			}
		}
		redisKey := upstreamCounterKey(s.upSpec(key), "latestBlock")
		deadline := time.Now().Add(within)
		for {
			st, err := s.h.redis.counter(redisKey)
			if err == nil && near(float64(st.Value)) {
				break
			}
			if time.Now().After(deadline) {
				s.violate(s.name, "shared counter of %s is %d (by %s, err %v), not within %d of the tip %d", up, st.Value, st.UpdatedBy, err, headSlackBlocks, s.chain.Tip().Number)
				break
			}
			time.Sleep(scrapeEvery)
		}
	}
}

// C17: the chain makes no block for c17Halt, past maxBackfill, then
// c17Blocks blocks on demand, each 0 to c17MaxGap after the last, as an
// Orbit chain that mints on traffic. No upstream is benched, W stays
// below its cap while the blocks flow, and every tap gets every block
// within its bound (§6.1, §6.5 rule 1, §6.7; §19 C17). Long tier: the
// halt crosses eRPC's 10-minute timers (PollerGiveUpExpiry,
// HeadsReaskInterval, the gRPC server's MaxConnectionAge); the last is a
// constant, so no shortened copy crosses them all.
func c17() spec {
	return spec{name: "C17", long: true, bound: healthyDelivery, body: func(s *scenario) {
		s.blocks(25)
		benched := func(pod int) float64 {
			v, _ := s.metric(pod, "erpc_upstream_head_benched_total", nil)
			return v
		}
		bench0 := make([]float64, len(s.h.pods))
		for pod := range s.h.pods {
			bench0[pod] = benched(pod)
		}
		s.chain.Halt(true)
		s.logf("no blocks for %s from %d", c17Halt, s.chain.Tip().Number)
		time.Sleep(c17Halt)
		capped := make([]bool, len(s.h.pods))
		watchW := func(d time.Duration) {
			for end := time.Now().Add(d); ; {
				for pod := range s.h.pods {
					bt, ok := s.metric(pod, "erpc_network_dynamic_block_time_milliseconds", nil)
					w := time.Duration(min(max(3*bt, float64(liveBound.Milliseconds())), float64(wCap.Milliseconds()))) * time.Millisecond
					if ok && w >= wCap && !capped[pod] {
						capped[pod] = true
						s.violate(s.name, "pod-%d: block time %vms, W at its %s cap, while blocks flow after a %s halt", pod+1, bt, wCap, c17Halt)
					}
				}
				if time.Now().After(end) {
					return
				}
				time.Sleep(time.Second)
			}
		}
		for i := range c17Blocks {
			s.chain.Burst(1, 0)
			b := s.chain.Tip()
			gap := time.Duration(rand.Int64N(int64(c17MaxGap) + 1))
			s.logf("on-demand block %d/%d: %d %s; next in %s", i+1, c17Blocks, b.Number, short(b.Hash), gap.Round(time.Second))
			watchW(max(gap, healthyDelivery))
		}
		for pod := range s.h.pods {
			bt, _ := s.metric(pod, "erpc_network_dynamic_block_time_milliseconds", nil)
			s.logf("pod-%d: block time %vms after %d on-demand blocks", pod+1, bt, c17Blocks)
			if v := benched(pod); v > bench0[pod] {
				s.violate(s.name, "pod-%d: %v benches across a %s halt and on-demand blocks", pod+1, v-bench0[pod], c17Halt)
			}
		}
		s.chain.Halt(false)
		s.blocks(25)
	}}
}

// C18: one upstream, a wss vendor that finalizes c18FinalityDepth below
// its head. With the chain halted at H, pod-1 polls the finalized tag: its
// own poll answers H − c18FinalityDepth on the pinned path, which covers
// that pin. The other pod reads Head.Finalized from the shared counter
// only. A reorg then replaces H − 2 … H. Each pod counts
// final_hash_changed exactly when its own finalized poll covered the
// reverted pin, and every client is told of the reorg (§6.5 finality; §19
// C18).
func c18() spec {
	return spec{name: "C18", bound: healthyDelivery,
		vendors: []vendorSpec{{"ws-a", "vendor-a", true}},
		faults:  map[string]chainsim.Faults{"ws-a": {FinalityDepth: c18FinalityDepth}},
		upEvm:   map[string]map[string]interface{}{"ws-a": {"statePollerInterval": c18PollInterval.String()}},
		body: func(s *scenario) {
			s.blocks(50)
			up := s.upstream("ws-a")
			polled := func(pod int) float64 {
				v, _ := s.metric(pod, "erpc_upstream_finalized_block_polled_total", map[string]string{"upstream": up})
				return v
			}
			alarms := func(pod int) float64 {
				v, _ := s.metric(pod, "erpc_chain_tracker_invariant_violations_total", map[string]string{"invariant": "final_hash_changed"})
				return v
			}
			finalized := map[string]string{"lane": "all", "axis": "finalized"}
			s.chain.Halt(true)
			time.Sleep(healthyDelivery + reconnectSlack)
			head := s.chain.Tip()
			fin := head.Number - c18FinalityDepth
			polled0, alarms0 := make([]float64, len(s.h.pods)), make([]float64, len(s.h.pods))
			for pod := range s.h.pods {
				polled0[pod], alarms0[pod] = polled(pod), alarms(pod)
			}
			for deadline := time.Now().Add(httpCheckWait); ; {
				got := s.blockAnswer(0, "", "eth_getBlockByNumber", "finalized", false)
				v, _ := s.metric(0, "erpc_network_served_tip_block_number", finalized)
				if polled(0) > polled0[0] && uint64(v) == fin {
					s.logf("pod-1 polled finalized %d with the chain halted at %d (tag answered %s)", fin, head.Number, got)
					break
				}
				if time.Now().After(deadline) {
					s.violate("harness", "pod-1: no finalized poll reached %d within %s (polls %v → %v, Head.Finalized %v, tag %s)", fin, httpCheckWait, polled0[0], polled(0), v, got)
					s.chain.Halt(false)
					return
				}
				time.Sleep(scrapeEvery)
			}
			covered := make([]bool, len(s.h.pods))
			for pod := range s.h.pods {
				if v, ok := s.waitMetric(pod, "erpc_network_served_tip_block_number", finalized, httpCheckWait, func(v float64) bool { return uint64(v) == fin }); !ok {
					s.violate(s.name, "pod-%d: Head.Finalized %v, not the vendor's %d, %s after pod-1 polled it", pod+1, v, fin, httpCheckWait)
				}
				covered[pod] = polled(pod) > polled0[pod]
				s.logf("pod-%d: own finalized poll since the halt: %v", pod+1, covered[pod])
			}
			if !slices.Contains(covered, false) {
				s.violate("harness", "every pod polled finalized during the halt: no pod holds Finalized without its own evidence")
			}
			r := s.reorg(c18Depth)
			s.chain.Halt(false)
			if r.old[0].Number != fin {
				s.violate("harness", "the reorg reverts from %d, not the finalized pin %d", r.old[0].Number, fin)
			}
			time.Sleep(deepReorgDelivery + reconnectSlack)
			for pod := range s.h.pods {
				d := alarms(pod) - alarms0[pod]
				switch {
				case covered[pod] && d == 0:
					s.violate(s.name, "pod-%d: its own finalized poll answered %d %s on the pinned path, the reorg reverted it, and final_hash_changed did not count", pod+1, fin, short(r.old[0].Hash))
				case !covered[pod] && d > 0:
					s.violate(s.name, "pod-%d: %v final_hash_changed for the revert of %d…%d, which no finalized poll of its own covered (Head.Finalized %d from the shared counter)", pod+1, d, r.old[0].Number, head.Number, fin)
				default:
					s.logf("pod-%d: final_hash_changed +%v, own evidence %v", pod+1, d, covered[pod])
				}
			}
			s.requireReorgsTold()
			s.blocks(25)
		}}
}

// C20 bounds (§19 C20): the null rounds in a row, each run c20Gap blocks
// after the last, then the fork case, then c20Tail blocks, so the vendors'
// finalized tag (chainsim.FinalizedLag below the head) passes every null
// height. Reads of latest, eth_blockNumber, finalized and safe every
// c20ReadEvery per pod. c20Behind: canonical blocks above the served
// latest at its answer, the baseline's lag with host slack. c20NullRead: a
// read of a null height answers the upstream's code 12 within it, never a
// wait (§6.5 View). c20Forked serves the fork with a null round for
// c20ForkBlocks blocks.
var c20Runs = []int{1, 2}

const (
	c20Gap        = 40
	c20Tail       = chainsim.FinalizedLag + 30
	c20ReadEvery  = 100 * time.Millisecond
	c20Behind     = 8
	c20NullRead   = time.Second
	c20NullCode   = 12
	c20Forked     = "ws-b"
	c20ForkBlocks = 10
)

// C20: a Filecoin chain whose nodes answer as Lotus does, with a null
// round, then two in a row: block N+1 names N−1 as its parent. Every tap
// gets N−1 then N+1, linked, within the delivery bound; latest stays
// within c20Behind blocks of the chain; no tag read (latest,
// eth_blockNumber, finalized, safe) answers a null height; a read of the
// null height answers the upstream's code 12 within c20NullRead; header
// fetch errors grow by at most one sweep per null height on each pod.
// Then the fork case: c20Forked alone serves a fork where height e was a
// null round, so it answers e with code 12, while the other vendors serve
// the canonical block at e. The canonical chain wins: latest stays within
// c20Behind of the canonical head, reads by number of e and the heights
// above it answer the canonical blocks, and every tap gets the canonical
// blocks from e−1 on, in order, no fork block among them (§6.5 rules 1
// and 2, View; §9; §10.1; §19 C20).
func c20() spec {
	return spec{name: "C20", bound: healthyDelivery, sim: chainsim.Config{Lotus: true}, body: func(s *scenario) {
		s.blocks(20)
		fetchErrors := func(pod int) float64 {
			v, _ := s.metric(pod, "erpc_chain_tracker_fetch_total", map[string]string{"kind": "header", "outcome": "error"})
			return v
		}
		errors0 := make([]float64, len(s.h.pods))
		for pod := range s.h.pods {
			errors0[pod] = fetchErrors(pod)
		}
		ctx, stop := context.WithCancel(s.ctx)
		var readers sync.WaitGroup
		worst := make([]uint64, len(s.h.pods))
		for pod := range s.h.pods {
			readers.Go(func() {
				for ctx.Err() == nil {
					worst[pod] = max(worst[pod], c20Read(s, pod))
					sleepCtx(ctx, c20ReadEvery)
				}
			})
		}
		var nulls []uint64
		for _, k := range c20Runs {
			below := s.chain.Tip()
			s.chain.NullRounds(k)
			for s.chain.Tip() == below {
				s.chain.WaitTicks(1)
			}
			above := s.chain.Tip()
			if above.ParentHash() != below.Hash || above.Number != below.Number+uint64(k)+1 {
				s.violate("harness", "block %d does not follow %d across %d null rounds", above.Number, below.Number, k)
			}
			s.logf("null rounds %d…%d: %d %s names %d %s", below.Number+1, above.Number-1, above.Number, short(above.Hash), below.Number, short(below.Hash))
			for n := below.Number + 1; n < above.Number; n++ {
				nulls = append(nulls, n)
				for pod := range s.h.pods {
					c20ReadNull(s, pod, n)
				}
			}
			s.blocks(c20Gap)
		}
		canon, f := s.chain.StartNullSplit(s.vendors[c20Forked])
		e := canon.Number
		// e is a null height on the fork: one sweep there too.
		nulls = append(nulls, e)
		s.logf("%s on a fork where %d was a null round; the canonical chain has %d %s", s.upstream(c20Forked), e, e, short(canon.Hash))
		s.blocks(c20ForkBlocks)
		// The fork's block above its null round names e−1, so a pod that
		// let the null at e stop canonical e+1 from linking serves the fork.
		for pod := range s.h.pods {
			for n := e; n <= e+c20ForkBlocks/2; n++ {
				want := s.chain.CanonAt(n)
				if got := s.blockAnswer(pod, "", "eth_getBlockByNumber", hexutil.EncodeUint64(n), false); s.blockOf(got) != want {
					s.violate(s.name, "pod-%d: block %d by number answered %s, not the canonical %s", pod+1, n, got, short(want.Hash))
				}
			}
		}
		s.chain.EndFork(f)
		s.logf("%s back on the canonical chain", s.upstream(c20Forked))
		s.blocks(c20Tail)
		c20RequireCanon(s, e-1, e+c20ForkBlocks)
		stop()
		readers.Wait()
		for pod := range s.h.pods {
			if worst[pod] > c20Behind {
				s.violate(s.name, "pod-%d: latest stood %d blocks behind the chain, bound %d", pod+1, worst[pod], c20Behind)
			}
			if d := fetchErrors(pod) - errors0[pod]; d > float64(len(nulls)) {
				s.violate(s.name, "pod-%d: %v header fetch errors over %d null heights, at most one sweep each", pod+1, d, len(nulls))
			} else {
				s.logf("pod-%d: header fetch errors +%v over %d null heights; latest at most %d behind", pod+1, d, len(nulls), worst[pod])
			}
		}
	}}
}

// c20Read reads latest, eth_blockNumber, finalized and safe on pod once.
// Each must answer a block, never a null height; it returns how many
// canonical blocks stood above the served latest when it answered, above
// its newest canonical ancestor for a fork block.
func c20Read(s *scenario, pod int) (behind uint64) {
	for _, tag := range []string{"latest", "finalized", "safe"} {
		var b headJSON
		if err := s.call(pod, &b, "eth_getBlockByNumber", tag, false); err != nil {
			if s.ctx.Err() == nil {
				s.violate(s.name, "pod-%d: %s: %v", pod+1, tag, err)
			}
			continue
		}
		n := uint64(b.Number)
		if s.chain.NullAt(n) {
			s.violate(s.name, "pod-%d: %s answered %d, a null round", pod+1, tag, n)
		}
		if tag == "latest" {
			x := s.chain.Block(b.Hash)
			for x != nil && x.Minority() {
				x = x.Parent
			}
			if x != nil {
				n = x.Number
			}
			tip := s.chain.Tip().Number
			for x := s.chain.CanonAfter(n); x != nil && x.Number <= tip; x = s.chain.CanonAfter(x.Number) {
				behind++
			}
		}
	}
	var bn hexutil.Uint64
	if err := s.call(pod, &bn, "eth_blockNumber"); err == nil && s.chain.NullAt(uint64(bn)) {
		s.violate(s.name, "pod-%d: eth_blockNumber answered %d, a null round", pod+1, uint64(bn))
	}
	return behind
}

// c20RequireCanon fails every tap whose deliveries from height from to to
// are not the canonical blocks there, in order, each once.
func c20RequireCanon(s *scenario, from, to uint64) {
	var want []hash
	for x := s.chain.CanonAt(from); x != nil && x.Number <= to; x = s.chain.CanonAfter(x.Number) {
		want = append(want, x.Hash)
	}
	var cs []*clientBase
	for _, c := range s.heads {
		cs = append(cs, &c.clientBase)
	}
	for _, g := range s.grpcs {
		cs = append(cs, &g.clientBase)
	}
	for _, c := range cs {
		c.mu.Lock()
		var got []delivery
		for _, d := range c.deliveries {
			if d.number >= from && d.number <= to {
				got = append(got, d)
			}
		}
		c.mu.Unlock()
		for i, d := range got {
			if i >= len(want) || d.hash != want[i] {
				s.violate(c.name, "pod-%d: delivery %d in %d…%d is %d %s, not the canonical block (fork block: %v)", d.pod+1, i+1, from, to, d.number, short(d.hash), s.chain.Block(d.hash) != nil && s.chain.Block(d.hash).Minority())
				break
			}
		}
		if len(got) < len(want) {
			s.violate(c.name, "got %d of the %d canonical blocks %d…%d", len(got), len(want), from, to)
		} else {
			s.logf("%s: canonical blocks %d…%d in order", c.name, from, to)
		}
	}
}

// c20ReadNull reads null height n by number on pod: the upstream's answer,
// code c20NullCode, within c20NullRead.
func c20ReadNull(s *scenario, pod int, n uint64) {
	start := time.Now()
	var raw json.RawMessage
	err := s.call(pod, &raw, "eth_getBlockByNumber", hexutil.EncodeUint64(n), false)
	took := time.Since(start)
	var re rpc.Error
	switch {
	case err == nil:
		s.violate(s.name, "pod-%d: null round %d answered %.100s, not the upstream's error", pod+1, n, raw)
	case !errors.As(err, &re) || re.ErrorCode() != c20NullCode:
		s.violate(s.name, "pod-%d: null round %d answered %v, not the upstream's code %d", pod+1, n, err, c20NullCode)
	case took > c20NullRead:
		s.violate(s.name, "pod-%d: null round %d answered after %s, bound %s", pod+1, n, took.Round(time.Millisecond), c20NullRead)
	default:
		s.logf("pod-%d: null round %d answered %q in %s", pod+1, n, err, took.Round(time.Millisecond))
	}
}

// Bounds of C21 (§19 C21): 3 vendors polled every c21Poll, a network
// pollDemandCooldown of c21Cooldown; one eth_blockNumber, no client for
// c21Quiet, then one eth_blockNumber and an eth_getBlockByNumber(latest)
// every c21TagEvery for c21Woken.
const (
	c21Poll     = 30 * time.Second
	c21Cooldown = 2 * time.Minute
	c21Quiet    = 10 * time.Minute
	c21TagEvery = 45 * time.Second
	c21Woken    = 5 * time.Minute
	// c21MinPolls: every upstream polls every c21Poll for the cooldown
	// after the first read (§6.8 full poll, poll demand); the first tick
	// may fall a full interval after the read.
	c21MinPolls = int(c21Cooldown/c21Poll) - 1
	// c21QuietBy: the first tick after the cooldown finds the demand gone
	// and the spell begins (§6.8 poll demand), plus the tracker's processing.
	c21QuietBy = c21Cooldown + c21Poll + healthyDelivery
	// c21WakeWait: the read that ends the spell waits for the idle edge's
	// fetch at most W (§6.8 quiet spell, §7 family 1), plus the tracker's
	// processing.
	c21WakeWait = healthyDelivery
	// c21Sample is harness: how often pod-1's poll counters and gauges are
	// scraped; c21PollSlack: a counter move is seen up to a sample late, so
	// two polls an interval apart may read up to two samples closer.
	c21Sample    = time.Second
	c21PollSlack = 2 * c21Sample
)

// c21Vendors are C21's 3 vendors, each one HTTP upstream: no source
// pushes, so only polls, the block clock and the reads' own fetches move a
// head.
var c21Vendors = []vendorSpec{
	{"http-a", "vendor-a", false}, {"http-b", "vendor-b", false}, {"http-c", "vendor-c", false},
}

// c21Counters are the poll counters of C21's upstreams.
var c21Counters = []string{"erpc_upstream_latest_block_polled_total", "erpc_upstream_finalized_block_polled_total"}

// C21: poll demand's quiet spell and wake (§6.8 full poll, poll demand,
// quiet spell, no alert from quiet; §7 family 1; §19 C21). No client opens
// a tap, integrity is off (no follow tap), so only client requests make
// demand; pod-2 gets no client request at all. Long tier: the spell alone
// is c21Quiet.
func c21() spec {
	upEvm := map[string]map[string]interface{}{}
	for _, v := range c21Vendors {
		upEvm[v.key] = map[string]interface{}{"statePollerInterval": c21Poll.String()}
	}
	return spec{name: "C21", long: true, idle: true, bound: healthyDelivery, vendors: c21Vendors, upEvm: upEvm,
		network: map[string]interface{}{"pollDemandCooldown": c21Cooldown.String()},
		clients: func(*scenario) {},
		body: func(s *scenario) {
			match := func(labels map[string]string) map[string]string {
				m := map[string]string{"project": s.project, "network": s.network()}
				for k, v := range labels {
					m[k] = v
				}
				return m
			}
			// counts are pod's poll counters by "name upstream", nil when
			// the scrape fails or a counter has no series: an absent
			// series would read as a flat 0.
			counts := func(pod int) map[string]float64 {
				ss, err := s.h.pods[pod].scrape()
				if err != nil {
					return nil
				}
				out := map[string]float64{}
				for _, name := range c21Counters {
					for _, v := range c21Vendors {
						up := s.upstream(v.key)
						n, found := sumOf(ss, name, match(map[string]string{"upstream": up}))
						if !found {
							return nil
						}
						out[name+" "+up] = n
					}
				}
				return out
			}
			total := func(c map[string]float64) (n float64) {
				for _, v := range c {
					n += v
				}
				return n
			}
			// pod-2's boot poll ended with its confirmed head (waitServing);
			// its finalized part runs beside the latest one.
			time.Sleep(2 * liveBound)
			idle0 := counts(1)
			s.logf("pod-2 after its boot poll: %v", idle0)

			// Every move of pod-1's poll counters, as seen by a scrape.
			type move struct {
				at time.Time
				n  float64
			}
			moves := map[string][]move{}
			stop := make(chan struct{})
			sampled := make(chan struct{})
			go func() {
				defer close(sampled)
				prev := counts(0)
				for {
					select {
					case <-stop:
						return
					case <-time.After(c21Sample):
					}
					cur := counts(0)
					if cur == nil {
						continue
					}
					now := time.Now()
					for k, v := range cur {
						if prev != nil && v > prev[k] {
							moves[k] = append(moves[k], move{now, v - prev[k]})
						}
					}
					prev = cur
				}
			}()
			// age is how long before sent the chain had moved past n.
			age := func(n uint64, sent time.Time) time.Duration {
				if next := s.chain.CanonAt(n + 1); next != nil && next.MintedAt.Before(sent) {
					return sent.Sub(next.MintedAt)
				}
				return 0
			}

			// One eth_blockNumber, then no client for c21Quiet.
			t0 := time.Now()
			var bn hexutil.Uint64
			if err := s.call(0, &bn, "eth_blockNumber"); err != nil {
				s.violate(s.name, "pod-1: the first eth_blockNumber: %v", err)
			}
			s.logf("pod-1: first eth_blockNumber answered %d", uint64(bn))
			if v, ok := s.waitMetric(0, "erpc_network_poll_demand", nil, c21WakeWait, func(v float64) bool { return v == 1 }); !ok {
				s.violate(s.name, "pod-1: erpc_network_poll_demand %v after the first client request, not 1", v)
			}
			time.Sleep(time.Until(t0.Add(c21Cooldown)))
			if v, ok := s.waitMetric(0, "erpc_network_poll_demand", nil, time.Until(t0.Add(c21QuietBy)), func(v float64) bool { return v == 0 }); !ok {
				s.violate(s.name, "pod-1: erpc_network_poll_demand still %v %s after the only client request (cooldown %s)", v, c21QuietBy, c21Cooldown)
			}
			quietAt := time.Now()
			s.logf("pod-1: quiet spell from %s after the first read", quietAt.Sub(t0).Round(time.Second))
			// A poll its tick sent just before the spell began counts at
			// once; one more W lets it start.
			time.Sleep(c21WakeWait)
			spell0 := counts(0)
			gauges := 0
			for time.Now().Before(t0.Add(c21Quiet)) {
				ss, err := s.h.pods[0].scrape()
				if err != nil {
					s.violate(s.name, "pod-1: scrape %s into the quiet spell: %v", time.Since(quietAt).Round(time.Second), err)
				} else {
					gauges++
					for _, g := range []struct {
						name   string
						labels map[string]string
					}{
						{"erpc_network_poll_demand", nil},
						{"erpc_chain_tracker_confirm_lag_blocks", nil},
						{"erpc_network_served_tip_lag_blocks", map[string]string{"axis": "latest"}},
						{"erpc_network_served_tip_lag_blocks", map[string]string{"axis": "finalized"}},
					} {
						switch v, found := sumOf(ss, g.name, match(g.labels)); {
						case !found:
							s.violate(s.name, "pod-1: %s%v has no series %s into the quiet spell, not 0", g.name, g.labels, time.Since(quietAt).Round(time.Second))
						case v != 0:
							s.violate(s.name, "pod-1: %s%v is %v %s into the quiet spell, not 0", g.name, g.labels, v, time.Since(quietAt).Round(time.Second))
						}
					}
				}
				time.Sleep(c21Sample)
			}
			spell1 := counts(0)
			if spell0 == nil || spell1 == nil {
				s.violate(s.name, "pod-1: poll counters not scraped around the quiet spell: %v, %v", spell0, spell1)
			}
			for k, v := range spell1 {
				if d := v - spell0[k]; d != 0 {
					s.violate(s.name, "pod-1: %s moved %v in the quiet spell (%s)", k, d, time.Since(quietAt).Round(time.Second))
				}
			}
			s.logf("pod-1: quiet spell of %s: %d gauge scrapes, poll counters flat at %v", time.Since(quietAt).Round(time.Second), gauges, spell1)
			if gauges == 0 {
				s.violate(s.name, "pod-1: no scrape in the quiet spell")
			}

			// The wake: one eth_blockNumber, then eth_getBlockByNumber(latest)
			// every c21TagEvery for c21Woken.
			bench0, _ := s.metric(0, "erpc_upstream_head_benched_total", nil)
			refused := func() float64 {
				v, _ := s.metric(0, "erpc_upstream_tag_state_all_stale_total", map[string]string{"outcome": "refused"})
				return v
			}
			refused0 := refused()
			// The view is c21Quiet old: a head number read waits for the idle
			// edge's fetch like a tag read (§7 family 1), so it answers fresh.
			wake := time.Now()
			err := s.call(0, &bn, "eth_blockNumber")
			took := time.Since(wake)
			switch {
			case err != nil:
				s.violate(s.name, "pod-1: eth_blockNumber at the wake: %v", err)
			case took > c21WakeWait:
				s.violate(s.name, "pod-1: eth_blockNumber at the wake answered after %s, more than W %s", took.Round(time.Millisecond), c21WakeWait)
			case age(uint64(bn), wake) > liveBound:
				s.violate(s.name, "pod-1: eth_blockNumber at the wake answered %d, %s old at the send (tip %d), more than W %s", uint64(bn), age(uint64(bn), wake).Round(time.Millisecond), s.chain.Tip().Number, liveBound)
			default:
				s.logf("pod-1: eth_blockNumber at the wake answered %d in %s, %s old at the send", uint64(bn), took.Round(time.Millisecond), age(uint64(bn), wake).Round(time.Millisecond))
			}
			for i := 0; time.Since(wake) < c21Woken; i++ {
				if i > 0 {
					time.Sleep(c21TagEvery)
				}
				sent := time.Now()
				var b headJSON
				err := s.call(0, &b, "eth_getBlockByNumber", "latest", false)
				took := time.Since(sent)
				if err != nil {
					s.violate(s.name, "pod-1: eth_getBlockByNumber(latest) %s after the wake: %v", sent.Sub(wake).Round(time.Second), err)
					continue
				}
				n := uint64(b.Number)
				if a := age(n, sent); a > liveBound {
					s.violate(s.name, "pod-1: eth_getBlockByNumber(latest) %s after the wake answered %d, %s old at the send, more than W %s", sent.Sub(wake).Round(time.Second), n, a.Round(time.Millisecond), liveBound)
				}
				s.logf("pod-1: eth_getBlockByNumber(latest) %s after the wake answered %d in %s, %s old at the send", sent.Sub(wake).Round(time.Second), n, took.Round(time.Millisecond), age(n, sent).Round(time.Millisecond))
			}
			if v, _ := s.metric(0, "erpc_upstream_head_benched_total", nil); v != bench0 {
				s.violate(s.name, "pod-1: erpc_upstream_head_benched_total moved %v -> %v from the wake on", bench0, v)
			}
			if v := refused(); v != refused0 {
				s.violate(s.name, "pod-1: %v tag reads refused all stale from the wake on", v-refused0)
			}
			close(stop)
			<-sampled

			// At most one poll per upstream per c21Poll, by the finalized
			// counter: only a poll fetches finalized. The latest counter also
			// counts the block clock's and the reads' own head fetches, which
			// are not polls (§6.8 full poll, block clock), so it only proves
			// the spell flat above.
			for _, v := range c21Vendors {
				k := c21Counters[1] + " " + s.upstream(v.key)
				var last time.Time
				first := 0
				for _, m := range moves[k] {
					if m.n > 1 {
						s.violate(s.name, "pod-1: %s moved %v within %s at %s", k, m.n, c21Sample, m.at.Format("15:04:05"))
					}
					if !last.IsZero() && m.at.Sub(last) < c21Poll-c21PollSlack {
						s.violate(s.name, "pod-1: %s polled %s after its last poll, less than its interval %s", k, m.at.Sub(last).Round(time.Millisecond), c21Poll)
					}
					if m.at.After(t0) && !m.at.After(t0.Add(c21Cooldown)) {
						first++
					}
					last = m.at
				}
				if first < c21MinPolls {
					s.violate(s.name, "pod-1: %s polled %d times in the %s after the first read, want at least %d", k, first, c21Cooldown, c21MinPolls)
				}
				s.logf("pod-1: %s: %d polls, %d in the cooldown after the first read", k, len(moves[k]), first)
			}

			// The client-less pod fetches nothing after its boot poll.
			idle1 := counts(1)
			if idle0 == nil || idle1 == nil {
				s.violate(s.name, "pod-2: poll counters not scraped: %v, %v", idle0, idle1)
			} else if total(idle1) != total(idle0) {
				s.violate(s.name, "pod-2: poll counters moved with no client: %v -> %v", idle0, idle1)
			}
			if v, ok := s.metric(1, "erpc_network_poll_demand", nil); !ok || v != 0 {
				s.violate(s.name, "pod-2: erpc_network_poll_demand %v (found %t) with no client, not 0", v, ok)
			}
		}}
}
