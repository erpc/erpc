package evm

import (
	"context"
	"math"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/health"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests pin the chain-identity gate on the out-of-band Suggest* paths.
// A cross-wired / poisoned upstream can answer an ordinary request with a 200-OK
// carrying ANOTHER chain's (much higher) block height; that height reaches the
// shared counter via SuggestLatestBlock / SuggestFinalizedBlock. Without a gate
// it pins a bogus head that skews every lag-based routing decision and does not
// self-heal while the endpoint keeps erroring or serving the wrong chain. A
// MAJOR (> DefaultToleratedBlockHeadRollback) forward jump suggested off-band
// must therefore pass the same fresh eth_chainId check the verified poll path
// uses before it is accepted. Small keep-fresh advances stay ungated and inline.

// suggestGateUpstream is a common.EvmUpstream double with a fully settable
// eth_chainId response (value + error). Its cordons go to the poller's health
// tracker per class, as the real upstream's do, so the poller reads back the
// cordon it set.
type suggestGateUpstream struct {
	id       string
	cfg      *common.UpstreamConfig
	logger   zerolog.Logger
	tracker  *health.Tracker
	mu       sync.Mutex
	chainId  string
	chainErr error
	// heads, while open, holds every head read, as a slow node does.
	heads chan struct{}
	// head is the block a head read answers; none (no answer) while nil.
	head []byte
}

func newSuggestGateUpstream(configuredChainId int64, detected string, detectErr error) *suggestGateUpstream {
	return &suggestGateUpstream{
		id:       "test-ups",
		cfg:      &common.UpstreamConfig{Id: "test-ups", Evm: &common.EvmUpstreamConfig{ChainId: configuredChainId}},
		logger:   zerolog.Nop(),
		chainId:  detected,
		chainErr: detectErr,
	}
}

func (u *suggestGateUpstream) setChainId(detected string, detectErr error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.chainId = detected
	u.chainErr = detectErr
}

func (u *suggestGateUpstream) isCordoned() bool {
	return u.tracker.IsCordoned(u, "*")
}

func (u *suggestGateUpstream) cordonClasses() []common.CordonClass {
	return u.tracker.CordonClasses(u, "*")
}

// common.Upstream
func (u *suggestGateUpstream) Id() string                     { return u.id }
func (u *suggestGateUpstream) VendorName() string             { return "" }
func (u *suggestGateUpstream) NetworkId() string              { return "evm:123" }
func (u *suggestGateUpstream) NetworkLabel() string           { return "evm:123" }
func (u *suggestGateUpstream) Config() *common.UpstreamConfig { return u.cfg }
func (u *suggestGateUpstream) Logger() *zerolog.Logger        { return &u.logger }
func (u *suggestGateUpstream) Vendor() common.Vendor          { return nil }
func (u *suggestGateUpstream) Tracker() common.HealthTracker  { return nil }
func (u *suggestGateUpstream) IgnoreMethod(string)            {}
func (u *suggestGateUpstream) Uncordon(method, reason string) {
	u.UncordonClass(method, reason, common.CordonClassOperator)
}
func (u *suggestGateUpstream) UncordonClass(method, reason string, class common.CordonClass) {
	u.tracker.UncordonClass(u, method, reason, class)
}
func (u *suggestGateUpstream) ShouldHandleMethod(string) (bool, error) {
	return true, nil
}
func (u *suggestGateUpstream) Forward(ctx context.Context, _ *common.NormalizedRequest, _, _ bool) (*common.NormalizedResponse, error) {
	u.mu.Lock()
	heads, head := u.heads, u.head
	u.mu.Unlock()
	if heads != nil {
		select {
		case <-heads:
		case <-ctx.Done():
		}
	}
	if head == nil {
		return nil, nil
	}
	return common.NewNormalizedResponse().WithJsonRpcResponse(common.MustNewJsonRpcResponseFromBytes([]byte(`1`), head, nil)), nil
}

// setHead makes head reads answer block n.
func (u *suggestGateUpstream) setHead(n uint64) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.head = testHeader(n, testHash("a", n), testHash("a", n-1))
}

func (u *suggestGateUpstream) Cordon(method, reason string) {
	u.CordonClass(method, reason, common.CordonClassOperator)
}
func (u *suggestGateUpstream) CordonClass(method, reason string, class common.CordonClass) {
	u.tracker.CordonClass(u, method, reason, class)
}

// common.EvmUpstream
func (u *suggestGateUpstream) EvmGetChainId(context.Context) (string, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.chainId, u.chainErr
}
func (u *suggestGateUpstream) EvmIsBlockFinalized(context.Context, int64, bool) (bool, error) {
	return false, nil
}
func (u *suggestGateUpstream) EvmAssertBlockAvailability(context.Context, string, common.AvailbilityConfidence, bool, int64) (bool, error) {
	return true, nil
}
func (u *suggestGateUpstream) EvmSyncingState() common.EvmSyncingState {
	return common.EvmSyncingStateUnknown
}
func (u *suggestGateUpstream) EvmStatePoller() common.EvmStatePoller { return nil }
func (u *suggestGateUpstream) EvmEffectiveLatestBlock() int64        { return 0 }
func (u *suggestGateUpstream) EvmEffectiveFinalizedBlock() int64     { return 0 }
func (u *suggestGateUpstream) EvmBlockAvailabilityBounds() (int64, int64) {
	return math.MinInt64, math.MaxInt64
}

func newGateTestPoller(t *testing.T, up *suggestGateUpstream) *EvmStatePoller {
	t.Helper()
	appCtx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	logger := zerolog.Nop()
	tracker := health.NewTracker(&logger, "test", 2*time.Second)
	up.tracker = tracker
	ssr, err := data.NewSharedStateRegistry(appCtx, &logger, &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: common.DriverMemory,
			Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
		},
	})
	require.NoError(t, err)
	return NewEvmStatePoller("test", appCtx, &logger, up, tracker, ssr)
}

const gateTolerance = int64(common.DefaultToleratedBlockHeadRollback)

// --- SuggestLatestBlock ---

func TestSuggestLatestBlock_SmallAdvanceAppliesInline(t *testing.T) {
	// Configured chainId matches; but a small advance must never even reach the
	// gate — it applies synchronously.
	up := newSuggestGateUpstream(123, "123", nil)
	p := newGateTestPoller(t, up)

	p.SuggestLatestBlock(1000, time.Now()) // from 0 → inline (cold start)
	require.Equal(t, int64(1000), p.LatestBlock())

	p.SuggestLatestBlock(1000+gateTolerance, time.Now()) // small (== tolerance, not major)
	require.Equal(t, int64(1000+gateTolerance), p.LatestBlock(), "small advance applies inline & synchronously")
	require.False(t, up.isCordoned())
}

func TestSuggestLatestBlock_MajorJumpMatchingChainIdApplies(t *testing.T) {
	up := newSuggestGateUpstream(123, "123", nil) // detected == configured
	p := newGateTestPoller(t, up)

	p.SuggestLatestBlock(1000, time.Now())
	require.Equal(t, int64(1000), p.LatestBlock())

	p.SuggestLatestBlock(1000+gateTolerance+1000, time.Now()) // MAJOR forward jump
	require.Eventually(t, func() bool {
		return p.LatestBlock() == 1000+gateTolerance+1000
	}, 2*time.Second, 10*time.Millisecond, "verified major jump must be applied")
	require.False(t, up.isCordoned(), "a matching chainId must not cordon")
}

func TestSuggestLatestBlock_MajorJumpChainIdMismatchDroppedAndCordoned(t *testing.T) {
	up := newSuggestGateUpstream(123, "999", nil) // detected != configured
	p := newGateTestPoller(t, up)

	p.SuggestLatestBlock(1000, time.Now())
	require.Equal(t, int64(1000), p.LatestBlock())

	p.SuggestLatestBlock(5_000_000, time.Now()) // MAJOR (another chain's height)
	require.Eventually(t, up.isCordoned, 2*time.Second, 10*time.Millisecond, "a proven cross-wired endpoint must be cordoned")
	assert.Equal(t, int64(1000), p.LatestBlock(), "the bogus major jump must NOT enter the shared counter")
}

// chainIdRecheckFast shortens the chain-identity recheck for one test.
func chainIdRecheckFast(t *testing.T) {
	prev := ChainIdCordonRecheck.Load()
	ChainIdCordonRecheck.Store(20 * time.Millisecond)
	t.Cleanup(func() { ChainIdCordonRecheck.Store(prev) })
}

// A fixed endpoint recovers without any further head move: the recheck lifts
// the availability class it set, and only that class, so an operator cordon
// placed meanwhile stays. The lift reads the head first, then lifts the
// class: while that read is out, readers still see the cordon, so neither
// the ceiling nor the voter set takes the counter from before it. A read
// that fails keeps the cordon; the head a read brought goes in.
func TestChainIdCordon_RecheckLiftsOnlyItsAvailabilityCordon(t *testing.T) {
	chainIdRecheckFast(t)
	up := newSuggestGateUpstream(123, "999", nil)
	p := newGateTestPoller(t, up)

	p.SuggestLatestBlock(1000, time.Now())
	require.Equal(t, int64(1000), p.LatestBlock())

	p.SuggestLatestBlock(5_000_000, time.Now())
	require.Eventually(t, up.isCordoned, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, []common.CordonClass{common.CordonClassAvailability}, up.cordonClasses(),
		"a chain-identity mismatch is an availability cordon")
	assert.True(t, p.ChainIdCordoned())

	up.Cordon("*", "ops maintenance")
	up.setChainId("123", nil)
	assert.Never(t, func() bool { return !p.ChainIdCordoned() }, 300*time.Millisecond, 5*time.Millisecond,
		"a lift whose head read failed keeps the cordon")
	heads := make(chan struct{})
	up.mu.Lock()
	up.heads = heads
	up.mu.Unlock()
	up.setHead(1005)
	assert.Never(t, func() bool { return !p.ChainIdCordoned() }, 300*time.Millisecond, 5*time.Millisecond,
		"the cordon shows until the lift's head read answers")
	close(heads)
	require.Eventually(t, func() bool {
		return slices.Equal([]common.CordonClass{common.CordonClassOperator}, up.cordonClasses())
	}, 2*time.Second, 10*time.Millisecond, "matching chainId must lift only the availability class")
	assert.False(t, p.ChainIdCordoned())
	require.Eventually(t, func() bool { return p.LatestBlock() == 1005 }, 2*time.Second, 10*time.Millisecond,
		"the lift's head goes in")
}

// After an operator UncordonAdmin clears every class, an endpoint that still
// answers for another chain is cordoned again by the recheck, so it does not
// stay fail-open for routing.
func TestChainIdCordon_MismatchAfterAdminClearReCordons(t *testing.T) {
	chainIdRecheckFast(t)
	up := newSuggestGateUpstream(123, "999", nil)
	p := newGateTestPoller(t, up)

	p.SuggestLatestBlock(1000, time.Now())
	p.SuggestLatestBlock(5_000_000, time.Now())
	require.Eventually(t, up.isCordoned, 2*time.Second, 10*time.Millisecond)

	up.UncordonClass("*", "ops cleared", common.CordonClassAvailability)
	require.False(t, up.isCordoned())

	require.Eventually(t, func() bool {
		return slices.Contains(up.cordonClasses(), common.CordonClassAvailability)
	}, 2*time.Second, 10*time.Millisecond, "mismatch after admin clear must re-assert the availability cordon")
	assert.True(t, p.ChainIdCordoned())
	assert.Equal(t, int64(1000), p.LatestBlock())
}

// While still cross-wired, a non-major keep-fresh report must be dropped —
// accepting it would poison the shared counter on every tick (spec §5): a
// suggestion, a source header and a finalized report alike. Only the
// recheck's matches lift the cordon; then small advances apply again.
func TestSuggestLatestBlock_CordonedNonMajorAdvanceRejectedUntilRecovered(t *testing.T) {
	chainIdRecheckFast(t)
	up := newSuggestGateUpstream(123, "999", nil)
	p := newGateTestPoller(t, up)

	p.SuggestLatestBlock(1000, time.Now())
	p.SuggestFinalizedBlock(900, time.Now())
	require.Eventually(t, func() bool { return p.FinalizedBlock() == 900 }, 2*time.Second, 10*time.Millisecond)
	p.SuggestLatestBlock(5_000_000, time.Now())
	require.Eventually(t, up.isCordoned, 2*time.Second, 10*time.Millisecond)

	p.SuggestLatestBlock(1000+gateTolerance, time.Now())
	assert.False(t, p.ObserveHead(1001, time.Now()), "a cordoned source header is not accepted")
	p.SuggestFinalizedBlock(950, time.Now())
	require.Never(t, func() bool {
		return p.LatestBlock() != 1000 || p.FinalizedBlock() != 900
	}, 300*time.Millisecond, 20*time.Millisecond, "cordoned non-major reports must be rejected while chainId still mismatches")
	assert.True(t, up.isCordoned())

	up.setHead(1000)
	up.setChainId("123", nil)
	require.Eventually(t, func() bool { return !p.ChainIdCordoned() }, 2*time.Second, 10*time.Millisecond,
		"the recheck lifts the cordon")
	p.SuggestLatestBlock(1001, time.Now())
	assert.Equal(t, int64(1001), p.LatestBlock(), "after the lift a small advance applies inline")
}

func TestSuggestLatestBlock_MajorJumpChainIdErrorDroppedNotCordoned(t *testing.T) {
	// A transient eth_chainId failure (not a proven mismatch) drops the sample
	// for now and does NOT cordon — the next verified poll re-observes it.
	up := newSuggestGateUpstream(123, "", assert.AnError)
	p := newGateTestPoller(t, up)

	p.SuggestLatestBlock(1000, time.Now())
	require.Equal(t, int64(1000), p.LatestBlock())

	p.SuggestLatestBlock(5_000_000, time.Now()) // MAJOR
	require.Never(t, func() bool {
		return p.LatestBlock() != 1000
	}, 300*time.Millisecond, 20*time.Millisecond, "unverifiable major jump must be dropped")
	assert.False(t, up.isCordoned(), "a transient probe error must not cordon")
}

func TestSuggestLatestBlock_MajorJumpTypedMismatchErrorCordons(t *testing.T) {
	// The gRPC BDS client surfaces a cross-wired server as a typed mismatch error
	// on the chainId probe itself — treated as proof, same as a differing answer.
	up := newSuggestGateUpstream(123, "", common.NewErrEndpointChainIdMismatch(999, 123))
	p := newGateTestPoller(t, up)

	p.SuggestLatestBlock(1000, time.Now())
	require.Equal(t, int64(1000), p.LatestBlock())

	p.SuggestLatestBlock(5_000_000, time.Now())
	require.Eventually(t, up.isCordoned, 2*time.Second, 10*time.Millisecond, "typed chainId-mismatch error must cordon")
	assert.Equal(t, int64(1000), p.LatestBlock())
}

func TestSuggestLatestBlock_UnpinnedChainIdSkipsGate(t *testing.T) {
	// Chain identity not pinned yet (ChainId <= 0): there is nothing trustworthy
	// to verify against, so the gate passes and the (cold-start) jump applies.
	up := newSuggestGateUpstream(0, "", assert.AnError)
	p := newGateTestPoller(t, up)

	p.SuggestLatestBlock(1000, time.Now())
	require.Equal(t, int64(1000), p.LatestBlock())

	p.SuggestLatestBlock(5_000_000, time.Now()) // major, but chainId not pinned → not gated
	require.Eventually(t, func() bool {
		return p.LatestBlock() == 5_000_000
	}, 2*time.Second, 10*time.Millisecond)
	require.False(t, up.isCordoned())
}

// --- SuggestFinalizedBlock ---

func TestSuggestFinalizedBlock_MajorJumpMatchingApplies(t *testing.T) {
	up := newSuggestGateUpstream(123, "123", nil)
	p := newGateTestPoller(t, up)

	p.SuggestFinalizedBlock(1000, time.Now())
	require.Eventually(t, func() bool { return p.FinalizedBlock() == 1000 }, 2*time.Second, 10*time.Millisecond)

	// The first suggestion's goroutine publishes the value before it releases
	// the in-progress lock, so a single follow-up suggestion can be skipped.
	// Re-suggest until it is taken.
	require.Eventually(t, func() bool {
		p.SuggestFinalizedBlock(1000+gateTolerance+1000, time.Now()) // MAJOR
		return p.FinalizedBlock() == 1000+gateTolerance+1000
	}, 2*time.Second, 10*time.Millisecond, "verified major finalized jump must be applied")
	require.False(t, up.isCordoned())
}

func TestSuggestFinalizedBlock_MajorJumpChainIdMismatchDroppedAndCordoned(t *testing.T) {
	up := newSuggestGateUpstream(123, "999", nil)
	p := newGateTestPoller(t, up)

	p.SuggestFinalizedBlock(1000, time.Now())
	require.Eventually(t, func() bool { return p.FinalizedBlock() == 1000 }, 2*time.Second, 10*time.Millisecond)

	// Re-suggest until taken: see TestSuggestFinalizedBlock_MajorJumpMatchingApplies.
	require.Eventually(t, func() bool {
		p.SuggestFinalizedBlock(5_000_000, time.Now()) // MAJOR wrong-chain height
		return up.isCordoned()
	}, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, int64(1000), p.FinalizedBlock(), "bogus major finalized jump must not enter the shared counter")
}

// --- majorHeadMoveThreshold ---

// feedBlockTime drives the tracker's block-time EMA to (tsDelta/numDelta)
// seconds per block by replaying observations through the same entry point the
// poller uses. The first sample lands on the third observation, so a handful
// of rounds is plenty.
func feedBlockTime(t *testing.T, p *EvmStatePoller, up common.Upstream, numDelta, tsDelta int64) {
	t.Helper()
	var num int64 = 1_000_000
	var ts int64 = 1_700_000_000
	for i := 0; i < 8; i++ {
		num += numDelta
		ts += tsDelta
		p.tracker.SetLatestBlockNumber(up, num, ts)
	}
	require.NotZero(t, p.tracker.GetNetworkBlockTime(up.NetworkId()),
		"precondition: the block-time EMA must have settled")
}

func TestMajorHeadMoveThreshold(t *testing.T) {
	t.Run("UnknownBlockTimeKeepsTheBlockCountDefault", func(t *testing.T) {
		up := newSuggestGateUpstream(123, "0x7b", nil)
		p := newGateTestPoller(t, up)

		// Cold start: nothing has been measured, so the old constant stands and
		// behaviour is byte-for-byte what it was before.
		require.Zero(t, p.tracker.GetNetworkBlockTime(up.NetworkId()))
		assert.Equal(t, gateTolerance, p.majorHeadMoveThreshold())
	})

	t.Run("SlowChainDerivesATighterThreshold", func(t *testing.T) {
		up := newSuggestGateUpstream(123, "0x7b", nil)
		p := newGateTestPoller(t, up)
		feedBlockTime(t, p, up, 1, 12) // 12s blocks, i.e. Ethereum

		// 60s of chain progress is 5 blocks here, against the 1024 the fixed
		// constant would have allowed — 3.4 hours of this chain.
		assert.Equal(t, int64(5), p.majorHeadMoveThreshold())
	})

	t.Run("FastChainIsClampedToTheOldDefault", func(t *testing.T) {
		up := newSuggestGateUpstream(123, "0x7b", nil)
		p := newGateTestPoller(t, up)
		feedBlockTime(t, p, up, 100, 1) // 10ms blocks — the tracker's fastest

		// 60s would derive 6000 blocks, looser than before. The clamp holds it at
		// the old constant so this change can only ever ADD verification.
		assert.Equal(t, gateTolerance, p.majorHeadMoveThreshold())
	})

	t.Run("VerySlowChainKeepsANonZeroFloor", func(t *testing.T) {
		up := newSuggestGateUpstream(123, "0x7b", nil)
		p := newGateTestPoller(t, up)
		feedBlockTime(t, p, up, 1, 100) // 100s blocks

		// 60s of chain progress rounds to 0 blocks; the floor keeps the gate from
		// firing on every single advance.
		assert.Equal(t, int64(chainIdVerifyMinBlocks), p.majorHeadMoveThreshold())
	})
}
