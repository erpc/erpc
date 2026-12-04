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
	d := common.NewPollDemand(200*time.Millisecond, nil, nil)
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
