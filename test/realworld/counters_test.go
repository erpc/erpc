package realworld

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/erpc/erpc/test/chainsim"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

// Bounds of the shared-counter scenarios (spec §14; §19 X5, C5, N6).
const (
	// x5Skew: the skewed writer's clock runs this far ahead (§19 X5).
	x5Skew = 5 * time.Minute
	// flowWatch: how long a counter flow is watched (harness).
	flowWatch = 30 * time.Second
	// c5Depth: C5's rewind on every vendor (§19 C5). c5Follow: Latest,
	// eth_call(latest) and getBlockByNumber(latest) follow a rewound chain
	// within 2 bt (§14 rollback write). c5WatchBlocks: how long C5 checks
	// after that (harness).
	c5Depth       = 50
	c5Follow      = 2 * blockTime
	c5WatchBlocks = 25
	// n6Down: redis is down this long, then back empty (§19 N6). n6Stage:
	// how long each other N6 stage holds its fault, and the healthy stage
	// that sets their bounds; n6Flap: the flapping stage, which takes
	// redis away and back every n6FlapEvery. n6Behind and n6Ahead: the
	// stale and ahead stages' counters, in blocks below and above the
	// tip, within the counters' rollback tolerance (1024): a pod keeps its
	// higher value over the stale one, and the ahead one until the chain
	// passes it (§14). n6Rejoin is harness, not spec: the redis client's
	// reconnect backoff, within which the pods write counters again.
	n6Down      = 60 * time.Second
	n6Stage     = 30 * time.Second
	n6Flap      = 60 * time.Second
	n6FlapEvery = 3 * time.Second
	n6Behind    = 300
	n6Ahead     = 150
	n6Rejoin    = 30 * time.Second
	// n6FlowWatch (harness): after each stage, how long pod-2, cut from
	// ws-a, is watched hearing ws-a's head from pod-1 through redis.
	n6FlowWatch = 10 * time.Second
	// n6ReadSlack (harness): a fault stage's tip read p99 is at most the
	// healthy stage's plus this: no read waits on redis (§15.1).
	n6ReadSlack = 100 * time.Millisecond
	// n6FetchFactor, n6FetchSlack (harness): a pod's head fetches per
	// block in a fault stage are at most n6FetchFactor times the healthy
	// stage's plus n6FetchSlack: without the other pod's counters a pod
	// may fetch the other's share too; more is a fetch storm.
	n6FetchFactor = 2.0
	n6FetchSlack  = 0.1
	// n6GoroutineSlack (harness): once every fault lifted, a pod runs at
	// most this many more goroutines than in the healthy stage. A pod
	// runs about 110, give or take 25 with its open connections; a leak
	// per redis command or reconnect passes it within one stage.
	n6GoroutineSlack = 50
	// n6DialFactor, n6DialSlack (harness): in a stage where redis answers
	// within fallbackTimeout, a pod opens at most n6DialFactor times the
	// healthy stage's connections to redis plus n6DialSlack (its pool
	// grows while commands take longer). A command cut short by its
	// timeout drops its connection, so more is a command redis answers
	// timing out, one redial per push.
	n6DialFactor = 2
	n6DialSlack  = 10
)

// cut is one pod cut from one vendor key: that pod hears the vendor's head
// only through the other pod's shared counter.
type cut struct {
	pod int
	key string
}

// x5Cuts: pod-2 hears ws-a, and pod-1 ws-b, only from the other pod.
var x5Cuts = []cut{{1, "ws-a"}, {0, "ws-b"}}

// X5: a peer whose clock runs x5Skew ahead publishes ws-a's and ws-b's
// latest counters at their current heads. The honest pods' later, higher
// numbers carry older timestamps, and still win: a higher remote value is
// taken whatever its timestamp (§14, #1243). Each pod, cut from one wss
// vendor, keeps that vendor's latest block within W of the tip from the
// other pod's counter.
func x5() spec {
	return spec{name: "X5", bound: healthyDelivery, body: func(s *scenario) {
		s.blocks(25)
		s.cutLinks(x5Cuts, true)
		s.blocks(10)
		for _, c := range x5Cuts {
			key := upstreamCounterKey(s.upSpec(c.key), "latestBlock")
			st, err := s.h.redis.counter(key)
			if err != nil {
				s.violate("harness", "redis holds no counter %s for %s: %v", key, c.key, err)
				continue
			}
			v := max(int64(s.vendors[c.key].Head().Number), st.Value)
			if err := s.h.redis.writeCounter(key, v, time.Now().Add(x5Skew), "skewed-peer"); err != nil {
				s.t.Fatal(err)
			}
			s.logf("a peer %s ahead published %s's latest %d (was %d by %s)", x5Skew, c.key, v, st.Value, st.UpdatedBy)
		}
		s.requireFlow(x5Cuts, flowWatch, "after a peer published it with UpdatedAt +5 min")
		s.cutLinks(x5Cuts, false)
		s.blocks(25)
	}}
}

// cutLinks black-holes, or heals, each cut's link.
func (s *scenario) cutLinks(cs []cut, on bool) {
	for _, c := range cs {
		s.proxies[c.key].set(s.h.pods[c.pod], linkFaults{BlackHole: on})
	}
}

// requireFlow watches each cut pod's latest block of its cut vendor for
// watch: from W on, it stays within W of the tip (§14: a counter the
// other pod moved reaches this one).
func (s *scenario) requireFlow(cs []cut, watch time.Duration, why string) {
	start := time.Now()
	failed := map[int]bool{}
	for time.Since(start) < watch {
		time.Sleep(scrapeEvery)
		if time.Since(start) < liveBound {
			continue
		}
		for _, c := range cs {
			if failed[c.pod] {
				continue
			}
			tip := s.chain.Tip().Number
			v, ok := s.metric(c.pod, "erpc_upstream_latest_block_number", map[string]string{"upstream": s.upstream(c.key)})
			if !ok || uint64(v)+headSlackBlocks < tip {
				failed[c.pod] = true
				s.violate(s.name, "pod-%d: %s's latest block %v (exported %v), below the tip %d by more than %d, %s %s: the other pod's numbers stopped reaching it",
					c.pod+1, c.key, v, ok, tip, headSlackBlocks, time.Since(start).Round(time.Second), why)
			}
		}
	}
}

// C5: the head rewinds c5Depth blocks on every vendor; the chain goes on
// from there. From c5Follow after the rewind, every pod's
// eth_blockNumber, getBlockByNumber(latest) and eth_call(latest) succeed on
// the rewound chain (§14 rollback write). The rewind is deeper than
// reorgWindow, so newHeads restarts and ws logs close 1013, as in C3.
// Latest falls by a pins move, so latest_regressed stays 0 (§17).
func c5() spec {
	return spec{name: "C5", bound: deepReorgDelivery, allow: []string{"ws:logs-end", "ws:jump"}, body: func(s *scenario) {
		s.blocks(50)
		r := s.rewind(c5Depth)
		time.Sleep(time.Until(r.at.Add(c5Follow)))
		for range c5WatchBlocks {
			for pod := range s.h.pods {
				s.requireLatestFollows(pod)
			}
			s.blocks(1)
		}
		// Logs taps close 1013 over logsCloseSpread; the logs oracle reads
		// their clients after the closes and reconnects, as C3 does.
		time.Sleep(time.Until(r.at.Add(max(deepReorgDelivery, logsCloseSpread) + reconnectSlack)))
		s.blocks(25)
	}}
}

// requireLatestFollows: pod's eth_blockNumber, getBlockByNumber(latest) and
// eth_call(latest) to Multicall3 getBlockNumber() succeed, at or below the
// chain's tip, on its canonical blocks.
func (s *scenario) requireLatestFollows(pod int) {
	var bn hexutil.Uint64
	if err := s.call(pod, &bn, "eth_blockNumber"); err != nil {
		s.violate(s.name, "pod-%d: eth_blockNumber: %v", pod+1, err)
	} else if tip := s.chain.Tip().Number; uint64(bn) > tip {
		s.violate(s.name, "pod-%d: eth_blockNumber %d above the rewound tip %d", pod+1, bn, tip)
	}
	var raw json.RawMessage
	var b struct {
		Number hexutil.Uint64 `json:"number"`
		Hash   hash           `json:"hash"`
	}
	switch err := s.call(pod, &raw, "eth_getBlockByNumber", "latest", false); {
	case err != nil:
		s.violate(s.name, "pod-%d: eth_getBlockByNumber(latest): %v", pod+1, err)
	case len(raw) == 0 || string(raw) == "null":
		s.violate(s.name, "pod-%d: eth_getBlockByNumber(latest) answered null", pod+1)
	case json.Unmarshal(raw, &b) != nil:
		s.violate(s.name, "pod-%d: eth_getBlockByNumber(latest) answered %s", pod+1, raw)
	default:
		if want := s.chain.CanonAt(uint64(b.Number)); want == nil || want.Hash != b.Hash {
			s.violate(s.name, "pod-%d: eth_getBlockByNumber(latest) answered %d %s, not a block of the rewound chain", pod+1, b.Number, short(b.Hash))
		}
	}
	var res hexutil.Bytes
	call := map[string]interface{}{"to": chainsim.Multicall3.Hex(), "data": chainsim.GetBlockNumberSig}
	if err := s.call(pod, &res, "eth_call", call, "latest"); err != nil {
		s.violate(s.name, "pod-%d: eth_call(latest): %v", pod+1, err)
	} else if at, tip := new(big.Int).SetBytes(res).Uint64(), s.chain.Tip().Number; at > tip {
		s.violate(s.name, "pod-%d: eth_call(latest) executed at %d, above the rewound tip %d", pod+1, at, tip)
	}
}

// N6: redis fails in each way of n6Faults, one stage after another, after a
// healthy stage that sets the bounds (§19 N6). Through every stage, each
// pod serves eth_blockNumber and getBlockByNumber(latest) within W of the
// tip, never above it and never lower than it served before; its tip read
// p99 stays within the healthy one's plus n6ReadSlack, and its head
// fetches per block within n6FetchFactor of the healthy ones. Where redis
// answers within fallbackTimeout, the pods write the push upstreams'
// counters to redis at the tip and keep their connections. After each
// stage the pods write those counters to redis again, at the tip, and a
// counter one pod moves reaches the other (no wedge), after the healthy
// stage too; after the last, no pod restarted or leaked goroutines.
func n6() spec {
	return spec{name: "N6", bound: healthyDelivery, body: func(s *scenario) {
		s.blocks(25)
		w := s.watchServing()
		pids, g0 := s.pids(), s.goroutines()
		healthy := s.n6Span("healthy", true, func() { time.Sleep(n6Stage) })
		s.n6Flow("after healthy")
		var spans []n6Span
		for _, f := range n6Faults {
			spans = append(spans, s.n6Span(f.name, f.answers, func() { f.hold(s) }))
			s.n6Stored("after " + f.name)
			s.n6Flow("after " + f.name)
		}
		w.stop()
		s.n6Judge(w, healthy, spans)
		g1 := s.goroutines()
		for pod, pid := range s.pids() {
			if pid != pids[pod] {
				s.violate(s.name, "pod-%d: process %d is now %d: it restarted", pod+1, pids[pod], pid)
			}
			s.logf("pod-%d goroutines: healthy %.0f, after every stage %.0f", pod+1, g0[pod], g1[pod])
			if g0[pod] <= 0 || g1[pod] <= 0 {
				s.violate(s.name, "pod-%d: goroutine scrape failed (healthy %.0f, after every stage %.0f)", pod+1, g0[pod], g1[pod])
			} else if g1[pod] > g0[pod]+n6GoroutineSlack {
				s.violate(s.name, "pod-%d: %.0f goroutines after every stage, %.0f healthy (bound +%d): a leak", pod+1, g1[pod], g0[pod], n6GoroutineSlack)
			}
		}
		s.blocks(25)
	}}
}

// n6Flow cuts pod-2 from ws-a for n6FlowWatch, so it hears ws-a's head
// only from pod-1 through redis (requireFlow), then waits for it to
// reconnect, at most silentReconnect. The cut closes the socket and
// refuses reconnects: a read sent to ws-a fails at once, where a
// black-holed socket held the logs tap's tip receipts reads to their
// timeout, 3.5 s each, on every image.
func (s *scenario) n6Flow(when string) {
	pod, px := s.h.pods[1], s.proxies["ws-a"]
	px.set(pod, linkFaults{Refuse: true})
	px.closeAll(pod)
	s.requireFlow([]cut{{1, "ws-a"}}, n6FlowWatch, when)
	before := px.accepts(pod)
	px.set(pod, linkFaults{})
	for start := time.Now(); px.accepts(pod) == before && time.Since(start) < silentReconnect; {
		time.Sleep(scrapeEvery)
	}
}

// n6Faults are N6's fault stages, in order. Each holds its fault on redis
// and lifts it. answers: redis answers every command within
// fallbackTimeout through the fault.
var n6Faults = []struct {
	name    string
	answers bool
	hold    func(s *scenario)
}{
	// Each redis command answers a round trip later: the proxy delays
	// every chunk half of it each way. Under 300 ms the pods still share
	// and store their counters: redis holds them at the tip, and a
	// counter one pod moves reaches the other.
	{"slow-300ms", true, func(s *scenario) {
		s.redisFaults(linkFaults{Latency: 150 * time.Millisecond}, func() {
			time.Sleep(n6Stage - n6FlowWatch)
			s.n6Stored("under slow-300ms")
			s.n6Flow("under slow-300ms")
		})
	}},
	{"slow-3s", false, func(s *scenario) {
		s.redisFaults(linkFaults{Latency: 1500 * time.Millisecond}, func() { time.Sleep(n6Stage) })
	}},
	// TCP accepts, nothing answers, no reset: only timeouts end a command.
	{"blackhole", false, func(s *scenario) { s.redisFaults(linkFaults{BlackHole: true}, func() { time.Sleep(n6Stage) }) }},
	{"flapping", false, (*scenario).redisFlap},
	{"stale", false, (*scenario).redisStale},
	{"ahead", false, (*scenario).redisAhead},
	{"down", false, func(s *scenario) {
		if err := s.h.redis.down(n6Down); err != nil {
			s.t.Fatalf("redis restart: %v", err)
		}
	}},
}

// redisFaults holds faults on every pod's link to redis while hold runs,
// then lifts them.
func (s *scenario) redisFaults(f linkFaults, hold func()) {
	for _, p := range s.h.pods {
		s.h.redis.px.set(p, f)
	}
	hold()
	for _, p := range s.h.pods {
		s.h.redis.px.set(p, linkFaults{})
	}
}

// redisAway takes redis away from every pod (connections refused, open
// ones closed), or brings it back; redis keeps its data.
func (s *scenario) redisAway(away bool) {
	for _, p := range s.h.pods {
		s.h.redis.px.set(p, linkFaults{Refuse: away})
		if away {
			s.h.redis.px.closeAll(p)
		}
	}
}

// redisFlap takes redis away and back every n6FlapEvery for n6Flap.
func (s *scenario) redisFlap() {
	for end := time.Now().Add(n6Flap); time.Now().Before(end); {
		s.redisAway(true)
		time.Sleep(n6FlapEvery)
		s.redisAway(false)
		time.Sleep(n6FlapEvery)
	}
}

// redisStale brings redis back from a restart holding every upstream's
// latest counter n6Behind blocks below the tip, stamped now, as a restore
// from an old snapshot, then holds n6Stage.
func (s *scenario) redisStale() {
	s.redisAway(true)
	s.h.redis.stop()
	if err := s.h.redis.launch(); err != nil {
		s.t.Fatalf("redis restart: %v", err)
	}
	v := int64(s.chain.Tip().Number) - n6Behind
	for key := range s.vendors {
		if err := s.h.redis.writeCounter(upstreamCounterKey(s.upSpec(key), "latestBlock"), v, time.Now(), "stale-snapshot"); err != nil {
			s.t.Fatal(err)
		}
	}
	s.logf("redis back holding every latest counter at %d, %d below the tip", v, n6Behind)
	s.redisAway(false)
	time.Sleep(n6Stage)
}

// redisAhead has a peer publish ws-b's latest counter n6Ahead blocks above
// the tip, a block no upstream holds, and holds until the chain passes it.
func (s *scenario) redisAhead() {
	v := s.chain.Tip().Number + n6Ahead
	if err := s.h.redis.writeCounter(upstreamCounterKey(s.upSpec("ws-b"), "latestBlock"), int64(v), time.Now(), "bad-peer"); err != nil {
		s.t.Fatal(err)
	}
	s.logf("a peer published %s's latest %d, %d above the tip", s.upstream("ws-b"), v, n6Ahead)
	s.blocks(5)
	for pod := range s.h.pods {
		got, _ := s.metric(pod, "erpc_upstream_latest_block_number", map[string]string{"upstream": s.upstream("ws-b")})
		s.logf("pod-%d holds %s's latest at %.0f, tip %d", pod+1, s.upstream("ws-b"), got, s.chain.Tip().Number)
	}
	for s.chain.Tip().Number <= v {
		s.blocks(1)
	}
}

// n6Stored: within n6Rejoin from now, redis holds each push upstream's
// latest counter within W of the tip and at most at it: the pods write
// their counters, and a stale or ahead one is gone. when names the moment
// in messages ("after slow-3s").
func (s *scenario) n6Stored(when string) {
	from := time.Now()
	for _, key := range []string{"ws-a", "ws-b"} {
		ckey := upstreamCounterKey(s.upSpec(key), "latestBlock")
		for {
			st, err := s.h.redis.counter(ckey)
			tip := s.chain.Tip().Number
			if err == nil && uint64(st.Value)+headSlackBlocks >= tip && uint64(st.Value) <= tip {
				s.logf("%s: %s's counter in redis at %d by %s, tip %d, %s later", when, s.upstream(key), st.Value, st.UpdatedBy, tip, time.Since(from).Round(100*time.Millisecond))
				break
			}
			if time.Since(from) > n6Rejoin {
				s.violate(s.name, "%s: redis holds %s's counter at %d (err %v), not within %d of the tip %d, %s later", when, s.upstream(key), st.Value, err, headSlackBlocks, tip, n6Rejoin)
				break
			}
			time.Sleep(scrapeEvery)
		}
	}
}

// n6Span is one N6 stage: its window and each pod's head fetches in it.
type n6Span struct {
	name     string
	from, to time.Time
	fetch    fetchSpan
	// dials are the connections each pod opened to redis in the stage.
	dials []int64
	// answers: redis answered every command within fallbackTimeout.
	answers bool
}

// n6Span runs hold as stage name and returns its span.
func (s *scenario) n6Span(name string, answers bool, hold func()) n6Span {
	s.logf("N6 stage %s", name)
	a, from := s.fetchMark(), time.Now()
	dials := make([]int64, len(s.h.pods))
	for i, p := range s.h.pods {
		dials[i] = s.h.redis.px.accepts(p)
	}
	hold()
	sp := n6Span{name: name, from: from, to: time.Now(), dials: dials, answers: answers}
	sp.fetch.add(a, s.fetchMark())
	for i, p := range s.h.pods {
		sp.dials[i] = s.h.redis.px.accepts(p) - sp.dials[i]
	}
	return sp
}

// n6Judge prints each stage's tip reads, redis dials and head fetches, and
// holds every fault stage to the healthy one's bounds.
func (s *scenario) n6Judge(w *servingWatch, healthy n6Span, spans []n6Span) {
	_, hp99, _ := w.took(healthy.from, healthy.to)
	var b strings.Builder
	fmt.Fprintf(&b, "%-11s %6s %8s %8s %8s  %-14s %s\n", "stage", "reads", "p50", "p99", "max", "redis dials", "head fetches per block by pod")
	for i, sp := range append([]n6Span{healthy}, spans...) {
		p50, p99, n := w.took(sp.from, sp.to)
		var rates []string
		for pod := range sp.fetch.fetches {
			rate := sp.fetch.fetches[pod] / float64(max(sp.fetch.blocks, 1))
			rates = append(rates, fmt.Sprintf("%.3f", rate))
			bound := n6FetchFactor*healthy.fetch.fetches[pod]/float64(max(healthy.fetch.blocks, 1)) + n6FetchSlack
			if i > 0 && rate > bound {
				s.violate(s.name, "%s: pod-%d sent %.3f head fetches per block over %d blocks, bound %.3f: a fetch storm", sp.name, pod+1, rate, sp.fetch.blocks, bound)
			}
		}
		fmt.Fprintf(&b, "%-11s %6d %8s %8s %8s  %-14s %s\n", sp.name, n, p50, p99, w.longest(sp.from, sp.to), fmt.Sprint(sp.dials), strings.Join(rates, " "))
		if i > 0 && p99 > hp99+n6ReadSlack {
			s.violate(s.name, "%s", s.h.host.verdict(sp.from, sp.to, fmt.Sprintf("%s: tip read p99 %s over %d reads, bound %s (healthy %s + %s)", sp.name, p99, n, hp99+n6ReadSlack, hp99, n6ReadSlack)))
		}
		for pod, d := range sp.dials {
			if bound := n6DialFactor*healthy.dials[pod] + n6DialSlack; i > 0 && sp.answers && d > bound {
				s.violate(s.name, "%s: pod-%d opened %d connections to redis, bound %d (healthy %d): commands redis answers time out and redial", sp.name, pod+1, d, bound, healthy.dials[pod])
			}
		}
	}
	s.logf("N6 stages:\n%s", b.String())
}

// servingWatch is every pod's tip reads through N6 (watchServing).
type servingWatch struct {
	stop  func()
	mu    sync.Mutex
	reads []tipRead
}

// tipRead is one tip read: when it was sent, and how long it took.
type tipRead struct {
	at   time.Time
	took time.Duration
}

// took is the p50 and p99 of the reads sent in [from, to], and their count.
func (w *servingWatch) took(from, to time.Time) (p50, p99 time.Duration, n int) {
	ds := w.window(from, to)
	return pctl(ds, 50), pctl(ds, 99), len(ds)
}

// longest is the longest read sent in [from, to], 0 with none.
func (w *servingWatch) longest(from, to time.Time) time.Duration {
	ds := w.window(from, to)
	return pctl(ds, 100)
}

// window is how long each read sent in [from, to] took, ascending.
func (w *servingWatch) window(from, to time.Time) []time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	var ds []time.Duration
	for _, r := range w.reads {
		if !r.at.Before(from) && r.at.Before(to) {
			ds = append(ds, r.took)
		}
	}
	slices.Sort(ds)
	return ds
}

// watchServing reads eth_blockNumber and getBlockByNumber(latest) on every
// pod each block until stop, timing each, and fails a pod once per read
// and fault when a read fails, falls more than headSlackBlocks below the
// tip (a wedge or a frozen tip), answers above the tip (a block no
// upstream holds) or below a number the pod served before (backwards).
func (s *scenario) watchServing() *servingWatch {
	w := &servingWatch{}
	done := make(chan struct{})
	var wg sync.WaitGroup
	for pod := range s.h.pods {
		wg.Add(1)
		go func() {
			defer wg.Done()
			failed := map[string]bool{}
			fail := func(read, fault, format string, args ...interface{}) {
				if !failed[read+fault] {
					failed[read+fault] = true
					s.violate(s.name, "pod-%d: %s %s", pod+1, read, fmt.Sprintf(format, args...))
				}
			}
			served := map[string]uint64{}
			for {
				select {
				case <-done:
					return
				case <-time.After(s.chain.BlockTime()):
				}
				for _, read := range []string{viewHead, viewLatest} {
					low := s.chain.Tip().Number
					at := time.Now()
					n, err := s.tipRead(pod, read)
					took := time.Since(at)
					high := s.chain.Tip().Number
					w.mu.Lock()
					w.reads = append(w.reads, tipRead{at: at, took: took})
					w.mu.Unlock()
					if took >= n6ReadSlack/4 {
						s.tr.logf("slow tip read: pod-%d %s took %s, sent %s", pod+1, read, took.Round(time.Millisecond), at.Format("15:04:05.000"))
					}
					switch {
					case err != nil:
						fail(read, "error", "failed: %v", err)
					case n+headSlackBlocks < low:
						fail(read, "behind", "answered %d against the tip %d", n, low)
					case n > high:
						fail(read, "ahead", "answered %d above the tip %d: a block no upstream holds", n, high)
					case n < served[read]:
						fail(read, "backwards", "answered %d after %d", n, served[read])
					}
					if err == nil {
						served[read] = max(served[read], n)
					}
				}
			}
		}()
	}
	w.stop = func() { close(done); wg.Wait() }
	return w
}

// tipRead reads pod's head number by read: viewHead (eth_blockNumber) or
// viewLatest (getBlockByNumber(latest)'s number).
func (s *scenario) tipRead(pod int, read string) (uint64, error) {
	if read == viewHead {
		var bn hexutil.Uint64
		err := s.call(pod, &bn, "eth_blockNumber")
		return uint64(bn), err
	}
	var b *struct {
		Number hexutil.Uint64 `json:"number"`
	}
	if err := s.call(pod, &b, "eth_getBlockByNumber", "latest", false); err != nil {
		return 0, err
	}
	if b == nil {
		return 0, errors.New("null block")
	}
	return uint64(b.Number), nil
}

// pids is each pod's process id, 0 for a pod not running.
func (s *scenario) pids() []int {
	out := make([]int, len(s.h.pods))
	for i, p := range s.h.pods {
		p.mu.Lock()
		if p.cmd != nil {
			out[i] = p.cmd.Process.Pid
		}
		p.mu.Unlock()
	}
	return out
}

// goroutines is each pod's go_goroutines gauge, 0 when its scrape fails.
func (s *scenario) goroutines() []float64 {
	out := make([]float64, len(s.h.pods))
	for i, p := range s.h.pods {
		if ss, err := p.scrape(); err == nil {
			out[i], _ = sumOf(ss, "go_goroutines", nil)
		}
	}
	return out
}
