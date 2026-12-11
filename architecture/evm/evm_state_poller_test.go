package evm

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/health"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakePollerUpstream is a minimal common.Upstream implementation whose Forward
// simply counts invocations and fails, which is enough to observe how many
// poll loops are live without standing up a real JSON-RPC endpoint.
type fakePollerUpstream struct {
	cfg             *common.UpstreamConfig
	logger          zerolog.Logger
	forwards        atomic.Int64
	syncingForwards atomic.Int64
}

func (f *fakePollerUpstream) Id() string                     { return f.cfg.Id }
func (f *fakePollerUpstream) VendorName() string             { return "test" }
func (f *fakePollerUpstream) NetworkId() string              { return "evm:123" }
func (f *fakePollerUpstream) NetworkLabel() string           { return "evm:123" }
func (f *fakePollerUpstream) Config() *common.UpstreamConfig { return f.cfg }
func (f *fakePollerUpstream) Logger() *zerolog.Logger        { return &f.logger }
func (f *fakePollerUpstream) Vendor() common.Vendor          { return nil }
func (f *fakePollerUpstream) Tracker() common.HealthTracker  { return nil }
func (f *fakePollerUpstream) Forward(ctx context.Context, nq *common.NormalizedRequest, byPassMethodExclusion, isHedgeAttempt bool) (*common.NormalizedResponse, error) {
	f.forwards.Add(1)
	if m, err := nq.Method(); err == nil && m == "eth_syncing" {
		f.syncingForwards.Add(1)
	}
	return nil, errors.New("fake upstream: forward always fails")
}
func (f *fakePollerUpstream) Cordon(method string, reason string)   {}
func (f *fakePollerUpstream) Uncordon(method string, reason string) {}
func (f *fakePollerUpstream) IgnoreMethod(method string)            {}
func (f *fakePollerUpstream) ShouldHandleMethod(method string) (bool, error) {
	return true, nil
}

var _ common.Upstream = (*fakePollerUpstream)(nil)

func newTestStatePoller(t *testing.T, interval, debounce time.Duration) (*EvmStatePoller, *fakePollerUpstream, context.Context) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	logger := zerolog.Nop()
	up := &fakePollerUpstream{
		logger: logger,
		cfg: &common.UpstreamConfig{
			Id:   "test-upstream",
			Type: common.UpstreamTypeEvm,
			Evm: &common.EvmUpstreamConfig{
				ChainId:             123,
				StatePollerInterval: common.Duration(interval),
				StatePollerDebounce: common.Duration(debounce),
			},
		},
	}

	ssr, err := data.NewSharedStateRegistry(ctx, &logger, &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: "memory",
			Memory: &common.MemoryConnectorConfig{
				MaxItems:     100_000,
				MaxTotalSize: "1GB",
			},
		},
	})
	require.NoError(t, err)

	tracker := health.NewTracker(&logger, "test", 2*time.Second)
	poller := NewEvmStatePoller("test", ctx, &logger, up, tracker, ssr)
	return poller, up, ctx
}

// countGoroutinesStable samples runtime.NumGoroutine after letting transient
// goroutines (Poll's short-lived workers) finish.
func countGoroutinesStable() int {
	time.Sleep(150 * time.Millisecond)
	runtime.GC()
	return runtime.NumGoroutine()
}

func TestEvmStatePoller_RepeatedBootstrapDoesNotLeakTickerGoroutines(t *testing.T) {
	// Long interval: the ticker never fires during the test, so any goroutine
	// growth is the ticker goroutines themselves.
	poller, _, ctx := newTestStatePoller(t, time.Hour, time.Millisecond)

	before := countGoroutinesStable()

	// Simulate what a retried/re-executed bootstrap task does: call Bootstrap
	// over and over on the same poller. Poll errors are irrelevant here.
	for range 25 {
		_ = poller.Bootstrap(ctx)
	}

	after := countGoroutinesStable()

	// Exactly one ticker goroutine must exist (allow small scheduler noise).
	// Without the started-guard this grows by one goroutine per Bootstrap.
	assert.LessOrEqual(t, after-before, 3,
		"expected a single ticker goroutine after 25 Bootstrap calls, got %d new goroutines", after-before)
}

func TestEvmStatePoller_RepeatedBootstrapDoesNotMultiplyPollRate(t *testing.T) {
	// Short interval and tiny debounce so every tick reaches Forward.
	poller, up, ctx := newTestStatePoller(t, 40*time.Millisecond, time.Millisecond)

	_ = poller.Bootstrap(ctx)

	base1 := up.forwards.Load()
	time.Sleep(600 * time.Millisecond)
	singleTickerCalls := up.forwards.Load() - base1
	require.Greater(t, singleTickerCalls, int64(0), "single ticker should be polling")

	// Re-bootstrap several times; with the guard this must not add tickers.
	for range 4 {
		_ = poller.Bootstrap(ctx)
	}

	base2 := up.forwards.Load()
	time.Sleep(600 * time.Millisecond)
	afterRebootstrapCalls := up.forwards.Load() - base2

	// With five tickers the second window would see ~5x the calls of the
	// first. Allow generous scheduling slack, but reject any multiplication.
	assert.Less(t, afterRebootstrapCalls, singleTickerCalls*2+8,
		"poll rate multiplied after repeated Bootstrap calls: first window %d calls, second window %d calls",
		singleTickerCalls, afterRebootstrapCalls)
}

func TestEvmStatePoller_IgnoreSyncingCheck_ImmediatelyNotSyncing(t *testing.T) {
	// ignoreSyncingCheck: true must set syncingState = NotSyncing without ever
	// calling eth_syncing (i.e. without any Forward calls for the syncing check).
	poller, up, ctx := newTestStatePoller(t, 40*time.Millisecond, time.Millisecond)

	skipSyncing := true
	up.cfg.Evm.SkipSyncingCheck = &skipSyncing

	_ = poller.Bootstrap(ctx)

	// Give the poller a couple of ticks to run.
	time.Sleep(120 * time.Millisecond)

	assert.Equal(t, common.EvmSyncingStateNotSyncing, poller.SyncingState(),
		"ignoreSyncingCheck should mark upstream as NotSyncing immediately")
	assert.Equal(t, int64(0), up.syncingForwards.Load(),
		"skipSyncingCheck should not call eth_syncing on the upstream")
}

func TestEvmStatePoller_BootstrapWithZeroIntervalStartsNothing(t *testing.T) {
	poller, up, ctx := newTestStatePoller(t, 0, 0)

	before := countGoroutinesStable()
	require.NoError(t, poller.Bootstrap(ctx))
	require.NoError(t, poller.Bootstrap(ctx))
	after := countGoroutinesStable()

	assert.LessOrEqual(t, after-before, 0, "interval=0 must not start any poll loop")
	assert.Equal(t, int64(0), up.forwards.Load(), "interval=0 must not poll the upstream")
	assert.False(t, poller.Enabled)
}

// Request-path polls (block-availability gates, block-skip refresh) share
// one fetch (spec §6.8 Ask): concurrent ones join it, and after its node
// failure the next ones back off.
func TestEvmStatePoller_RequestPathPollsAreCoalesced(t *testing.T) {
	poller, up, ctx := covPollerNew(t, "test-upstream", func(string, []interface{}) (*common.NormalizedResponse, error) {
		return nil, common.NewErrEndpointServerSideException(errors.New("boom"), nil, 500)
	})
	covPollerDebounce(poller, time.Minute)

	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = poller.PollLatestBlockNumber(ctx)
		}()
	}
	wg.Wait()
	for range 20 {
		_, _ = poller.PollLatestBlockNumber(ctx)
	}
	assert.Equal(t, 1, up.callCount("eth_getBlockByNumber"))
}

// The poll loop follows the network's poll demand (spec §6.8): the boot
// poll runs without it, a tick without it fetches nothing and is owed, the
// request that ends the quiet spell pays the owed tick at once, not at the
// next tick, and the first tick after the cooldown stops the polls again.
func TestEvmStatePoller_PollDemand(t *testing.T) {
	const interval = 400 * time.Millisecond
	poller, up, ctx := newTestStatePoller(t, interval, time.Millisecond)
	_ = poller.Bootstrap(ctx) // the fake fails every fetch
	// The network binds demand after its upstreams bootstrap.
	d := common.NewPollDemand(200*time.Millisecond, nil)
	poller.BindDemand(d)
	time.Sleep(100 * time.Millisecond)
	booted := up.forwards.Load()
	require.Greater(t, booted, int64(0), "the boot poll runs without demand")

	// Ticks at 400 and 800 ms find no demand: both owed, nothing fetched.
	time.Sleep(900 * time.Millisecond)
	require.Equal(t, booted, up.forwards.Load(), "a tick without demand fetched")

	// About 200 ms before the next tick, a request wakes the network.
	d.Request()
	require.Eventually(t, func() bool { return up.forwards.Load() > booted }, 150*time.Millisecond, 5*time.Millisecond,
		"the wake did not pay the owed tick at once")
	time.Sleep(100 * time.Millisecond)
	woken := up.forwards.Load()

	// No request since: the next tick quiets the network and later ticks
	// stay owed.
	time.Sleep(3 * interval)
	require.False(t, d.Active(), "the cooldown passed and the network is still active")
	require.Equal(t, woken, up.forwards.Load(), "a quiet network polled")
}

// Regression test: an off-tick fetch (e.g. block clock) that satisfies the
// next periodic tick via withinPace must reschedule the following tick to
// interval after that fetch instead of sleeping a full extra interval (~2x).
func TestEvmStatePoller_OffTickFetchReschedulesInsteadOfDoublingInterval(t *testing.T) {
	const interval = 250 * time.Millisecond
	var head atomic.Int64
	head.Store(1000)
	poller, up, ctx := covPollerNew(t, "off-tick-reschedule", func(method string, params []interface{}) (*common.NormalizedResponse, error) {
		return covPollerBlocks(head.Add(1), 900)(method, params)
	})
	covPollerDebounce(poller, 10*time.Millisecond)
	skip := true
	up.cfg.Evm.StatePollerInterval = common.Duration(interval)
	up.cfg.Evm.SkipSyncingCheck = &skip

	var mu sync.Mutex
	var pollFetches []time.Time
	hook := func(e *EvmStatePoller, m AskMet) {
		if e == poller && m.Reason == common.AskPoll && m.Outcome == common.AskFetched {
			mu.Lock()
			pollFetches = append(pollFetches, m.At)
			mu.Unlock()
		}
	}
	AskHook.Store(&hook)
	t.Cleanup(func() { AskHook.Store(nil) })

	require.NoError(t, poller.Bootstrap(ctx))
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(pollFetches) >= 1
	}, time.Second, 5*time.Millisecond)

	// Wait 35ms (well under 250ms interval, above 10ms debounce) and perform an
	// off-tick clock fetch. The scheduled tick at t=250ms will see withinPace
	// satisfied by this t=35ms fetch; the next poll MUST fire at ~t=285ms
	// (~250ms after offTickAt), NOT at t=500ms (~465ms after offTickAt).
	time.Sleep(35 * time.Millisecond)
	offTick := poller.Ask(ctx, common.HeadNeedHash, 0, time.Time{}, common.AskClock)
	require.NoError(t, offTick.Err)
	require.Equal(t, common.AskFetched, offTick.Outcome)
	offTickAt := offTick.At

	var nextPollAt time.Time
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, ts := range pollFetches {
			if ts.After(offTickAt) {
				nextPollAt = ts
				return true
			}
		}
		return false
	}, 3*interval, 5*time.Millisecond)

	gap := nextPollAt.Sub(offTickAt)
	assert.LessOrEqual(t, gap, interval+80*time.Millisecond,
		"off-tick fetch stretched next poll gap to %v (interval=%v); expected reschedule near 1x interval", gap, interval)
	assert.GreaterOrEqual(t, gap, interval-30*time.Millisecond,
		"rescheduled poll fired too early: %v (interval=%v)", gap, interval)
}

// Regression test: waking multiple upstreams simultaneously on a shared
// PollDemand must stagger their subsequent intervals instead of phase-locking
// every upstream to the exact same millisecond, while never polling faster
// than statePollerInterval.
func TestEvmStatePoller_PollDemandWakeStaggersUpstreams(t *testing.T) {
	const (
		interval = 300 * time.Millisecond
		nUp      = 8
	)
	d := common.NewPollDemand(10*time.Second, nil)
	skip := true

	pollers := make([]*EvmStatePoller, nUp)
	var mu sync.Mutex
	fetches := make(map[*EvmStatePoller][]time.Time, nUp)
	var wakeAt atomic.Int64

	hook := func(e *EvmStatePoller, m AskMet) {
		w := wakeAt.Load()
		if w == 0 || m.Reason != common.AskPoll || m.Outcome != common.AskFetched {
			return
		}
		if m.At.UnixNano() < w {
			return
		}
		mu.Lock()
		if _, tracked := fetches[e]; tracked {
			fetches[e] = append(fetches[e], m.At)
		}
		mu.Unlock()
	}
	AskHook.Store(&hook)
	t.Cleanup(func() { AskHook.Store(nil) })

	for i := range nUp {
		var head atomic.Int64
		head.Store(2000)
		p, up, ctx := covPollerNew(t, "wake-stagger-"+string(rune('a'+i)), func(method string, params []interface{}) (*common.NormalizedResponse, error) {
			return covPollerBlocks(head.Add(1), 1900)(method, params)
		})
		covPollerDebounce(p, 10*time.Millisecond)
		up.cfg.Evm.StatePollerInterval = common.Duration(interval)
		up.cfg.Evm.SkipSyncingCheck = &skip
		pollers[i] = p
		mu.Lock()
		fetches[p] = nil
		mu.Unlock()
		require.NoError(t, p.Bootstrap(ctx))
		p.BindDemand(d)
	}

	// Let every poller hit its first idle tick and park on <-woken.
	time.Sleep(interval + 80*time.Millisecond)

	// Wake all upstreams together with one request.
	wakeAt.Store(time.Now().UnixNano())
	d.Request()

	// Wait until every upstream has completed its immediate wake poll and its
	// first post-wake scheduled poll.
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, p := range pollers {
			if len(fetches[p]) < 2 {
				return false
			}
		}
		return true
	}, 3*interval, 5*time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	var minT2, maxT2 time.Time
	for i, p := range pollers {
		t1, t2 := fetches[p][0], fetches[p][1]
		gap := t2.Sub(t1)
		assert.GreaterOrEqual(t, gap, interval-25*time.Millisecond,
			"upstream %d polled faster than interval after wake: %v", i, gap)
		assert.LessOrEqual(t, gap, interval+interval/5+80*time.Millisecond,
			"upstream %d wake stagger exceeded bounded grace: %v", i, gap)
		if minT2.IsZero() || t2.Before(minT2) {
			minT2 = t2
		}
		if maxT2.IsZero() || t2.After(maxT2) {
			maxT2 = t2
		}
	}
	spread := maxT2.Sub(minT2)
	assert.GreaterOrEqual(t, spread, 15*time.Millisecond,
		"post-wake polls stayed phase-locked across %d upstreams (spread=%v)", nUp, spread)
}

func TestEvmStatePoller_NextPollDelay(t *testing.T) {
	poller, _, _ := newTestStatePoller(t, 10*time.Second, 50*time.Millisecond)
	covPollerDebounce(poller, 50*time.Millisecond)
	en := true
	poller.headMeshCfg = &common.HeadMeshConfig{
		Enabled:       &en,
		FallbackAfter: common.Duration(2 * time.Second),
	}
	now := time.Unix(1700000100, 0)
	const interval = 10 * time.Second

	t.Run("normal fetched subtracts RPC elapsed time", func(t *testing.T) {
		ans := common.HeadAnswer{Outcome: common.AskFetched, At: now.Add(-300 * time.Millisecond)}
		assert.Equal(t, 9700*time.Millisecond, poller.nextPollDelay(interval, ans, false, now))
	})

	t.Run("off-tick inflight reschedules from fetch send time", func(t *testing.T) {
		ans := common.HeadAnswer{Outcome: common.AskInflight, At: now.Add(-6 * time.Second)}
		assert.Equal(t, 4*time.Second, poller.nextPollDelay(interval, ans, false, now))
	})

	t.Run("fetched on wake adds bounded stagger without polling faster than interval", func(t *testing.T) {
		ans := common.HeadAnswer{Outcome: common.AskFetched, At: now.Add(-100 * time.Millisecond)}
		for range 50 {
			got := poller.nextPollDelay(interval, ans, true, now)
			assert.GreaterOrEqual(t, got, 9900*time.Millisecond)
			assert.Less(t, got, 9900*time.Millisecond+2*time.Second)
		}
	})

	t.Run("hung, slow or failed fetch waits a full interval", func(t *testing.T) {
		hung := common.HeadAnswer{Outcome: common.AskInflight, At: now.Add(-15 * time.Second)}
		assert.Equal(t, interval, poller.nextPollDelay(interval, hung, false, now))
		slow := common.HeadAnswer{Outcome: common.AskFetched, At: now.Add(-15 * time.Second)}
		assert.Equal(t, interval, poller.nextPollDelay(interval, slow, false, now))
		failed := common.HeadAnswer{Outcome: common.AskFetched, At: now.Add(-300 * time.Millisecond), Err: errors.New("boom")}
		assert.Equal(t, interval, poller.nextPollDelay(interval, failed, false, now))
		waitEnded := common.HeadAnswer{Outcome: common.AskFetched, At: now.Add(-300 * time.Millisecond), Err: context.DeadlineExceeded}
		assert.Equal(t, 9700*time.Millisecond, poller.nextPollDelay(interval, waitEnded, false, now),
			"the poll's own wait ending is no failed fetch: keep the fetch-anchored delay")
	})

	t.Run("shared fresh on-time leader targets leader plus follower offset", func(t *testing.T) {
		// Leader fetched 5s ago; follower should wake at ~5s + [0.5s, 1.5s) = [5.5s, 6.5s).
		ans := common.HeadAnswer{Outcome: common.AskSharedFresh, At: now.Add(-5 * time.Second)}
		for range 50 {
			got := poller.nextPollDelay(interval, ans, false, now)
			assert.GreaterOrEqual(t, got, 5500*time.Millisecond)
			assert.Less(t, got, 6500*time.Millisecond)
		}
	})

	t.Run("shared fresh late leader rechecks right after fallback budget", func(t *testing.T) {
		// Leader fetched 11s ago (budget = 12s, minDelay = 50ms, slack = 1s):
		// follower should recheck in 1s + 50ms + [0, 1s) = [1.05s, 2.05s).
		ans := common.HeadAnswer{Outcome: common.AskSharedFresh, At: now.Add(-11 * time.Second)}
		for range 50 {
			got := poller.nextPollDelay(interval, ans, false, now)
			assert.GreaterOrEqual(t, got, 1050*time.Millisecond)
			assert.Less(t, got, 2050*time.Millisecond)
		}
	})

	t.Run("zero timestamp or backoff falls back to interval", func(t *testing.T) {
		assert.Equal(t, interval, poller.nextPollDelay(interval, common.HeadAnswer{Outcome: common.AskBackoff}, false, now))
		got := poller.nextPollDelay(interval, common.HeadAnswer{Outcome: common.AskBackoff}, true, now)
		assert.GreaterOrEqual(t, got, interval)
		assert.Less(t, got, interval+2*time.Second)
	})
}
