package evm

import (
	"context"
	"errors"
	"fmt"
	"net/url"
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

type meshFakeUpstream struct {
	*suggestGateUpstream
	blockNum    atomic.Int64
	calls       atomic.Int32
	latestCalls atomic.Int32
	failErr     atomic.Pointer[error]
	onLatest    atomic.Pointer[func(context.Context)]
}

func newMeshFakeUpstream(id, endpoint string, initialBlock int64) *meshFakeUpstream {
	u := newSuggestGateUpstream(1, "0x1", nil)
	u.id = id
	u.cfg = &common.UpstreamConfig{
		Id:       id,
		Endpoint: endpoint,
		Evm: &common.EvmUpstreamConfig{
			ChainId:             1,
			StatePollerInterval: common.Duration(500 * time.Millisecond),
			StatePollerDebounce: common.Duration(10 * time.Millisecond),
		},
	}
	f := &meshFakeUpstream{suggestGateUpstream: u}
	f.blockNum.Store(initialBlock)
	return f
}

func (u *meshFakeUpstream) Forward(ctx context.Context, req *common.NormalizedRequest, _ bool, _ bool) (*common.NormalizedResponse, error) {
	jrq, err := req.JsonRpcRequest()
	if err != nil {
		return nil, err
	}
	if jrq.Method == "eth_chainId" {
		return common.NewNormalizedResponse().WithJsonRpcResponse(
			common.MustNewJsonRpcResponseFromBytes([]byte(`"1"`), []byte(`"0x1"`), nil),
		), nil
	}
	if jrq.Method == "eth_syncing" {
		return common.NewNormalizedResponse().WithJsonRpcResponse(
			common.MustNewJsonRpcResponseFromBytes([]byte(`"1"`), []byte(`false`), nil),
		), nil
	}
	isLatest := jrq.Method == "eth_getBlockByNumber" && len(jrq.Params) > 0 && jrq.Params[0] == "latest"
	if isLatest {
		if fn := u.onLatest.Load(); fn != nil && *fn != nil {
			(*fn)(ctx)
		}
		u.latestCalls.Add(1)
	}
	u.calls.Add(1)
	if ep := u.failErr.Load(); ep != nil && *ep != nil {
		return nil, *ep
	}
	n := uint64(u.blockNum.Load())
	raw := testHeader(n, testHash("a", n), testHash("a", n-1))
	return common.NewNormalizedResponse().WithJsonRpcResponse(
		common.MustNewJsonRpcResponseFromBytes([]byte(`"1"`), raw, nil),
	), nil
}

type recordingIntake struct {
	mu  sync.Mutex
	obs []Observation
}

func (r *recordingIntake) Observe(o Observation) bool {
	r.mu.Lock()
	r.obs = append(r.obs, o)
	r.mu.Unlock()
	return true
}

func (r *recordingIntake) PollFailed(string, time.Time)         {}
func (r *recordingIntake) PolledFinalized(string, SourceHeader) {}
func (r *recordingIntake) PushSource(string) bool               { return false }

func (r *recordingIntake) last() (Observation, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.obs) == 0 {
		return Observation{}, false
	}
	return r.obs[len(r.obs)-1], true
}

func newHeadMeshTestPoller(t *testing.T, hub *data.InMemoryHeadMeshHub, podID string, up *meshFakeUpstream, hmCfg *common.HeadMeshConfig) (*EvmStatePoller, *recordingIntake) {
	t.Helper()
	ctx := t.Context()
	lg := zerolog.Nop()
	mem, err := data.NewMemoryConnector(ctx, &lg, "mem-"+podID, &common.MemoryConnectorConfig{MaxItems: 1000, MaxTotalSize: "10MB"})
	require.NoError(t, err)
	ssCfg := &common.SharedStateConfig{
		ClusterKey:      "test-cluster",
		FallbackTimeout: common.Duration(2 * time.Second),
		LockTtl:         common.Duration(5 * time.Second),
		LockMaxWait:     common.Duration(100 * time.Millisecond),
		UpdateMaxWait:   common.Duration(50 * time.Millisecond),
		HeadMesh:        hmCfg,
	}
	reg := data.NewSharedStateRegistryWithConnector(ctx, &lg, ssCfg, podID, hub.NewConnector(ctx, mem))
	tracker := health.NewTracker(&lg, "test-proj", time.Minute)
	up.tracker = tracker
	p := NewEvmStatePoller("test-proj", ctx, &lg, up, tracker, reg)
	p.stateMu.Lock()
	p.debounceInterval = 10 * time.Millisecond
	p.stateMu.Unlock()
	intake := &recordingIntake{}
	p.BindIntake(intake)
	t.Cleanup(p.Wait)
	return p, intake
}

func TestHeadMesh_SingleLeaderDedupesReplicasAndFeedsIntake(t *testing.T) {
	ctx := t.Context()
	hub := data.NewInMemoryHeadMeshHub()
	en := true
	hmCfg := &common.HeadMeshConfig{
		Enabled:       &en,
		KeyPrefix:     "us-west-2",
		LeaseTtl:      common.Duration(15 * time.Second),
		FallbackAfter: common.Duration(500 * time.Millisecond),
	}

	// All 3 pods share the same upstream endpoint -> identical UniqueUpstreamKey.
	sharedUp := newMeshFakeUpstream("quicknode-eth", "https://eth.quiknode.pro/key", 500)
	p1, in1 := newHeadMeshTestPoller(t, hub, "pod-1", sharedUp, hmCfg)
	p2, in2 := newHeadMeshTestPoller(t, hub, "pod-2", sharedUp, hmCfg)
	p3, in3 := newHeadMeshTestPoller(t, hub, "pod-3", sharedUp, hmCfg)

	// Pod-1 acquires the regional lease and polls upstream (1 HTTP call).
	ans1 := p1.Ask(ctx, common.HeadNeedHash, 100*time.Millisecond, time.Time{}, common.AskPoll)
	require.NoError(t, ans1.Err)
	assert.Equal(t, common.AskFetched, ans1.Outcome)
	assert.Equal(t, int32(1), sharedUp.calls.Load())

	// Pod-2 and Pod-3 ingest block 500 via Redis pub/sub without any upstream HTTP calls.
	require.Eventually(t, func() bool {
		o2, ok2 := in2.last()
		o3, ok3 := in3.last()
		return ok2 && ok3 && o2.Header.Cursor().Number == 500 && o3.Header.Cursor().Number == 500 &&
			o2.Kind == HeaderShared && o3.Kind == HeaderShared
	}, 2*time.Second, 5*time.Millisecond)

	// Pod-2 and Pod-3 take the shared head, fresh within their pace, with no HTTP call.
	ans2 := p2.Ask(ctx, common.HeadNeedHash, time.Second, time.Time{}, common.AskPoll)
	ans3 := p3.Ask(ctx, common.HeadNeedHash, time.Second, time.Time{}, common.AskClock)
	require.NoError(t, ans2.Err)
	require.NoError(t, ans3.Err)
	assert.Equal(t, common.AskSharedFresh, ans2.Outcome)
	assert.Equal(t, common.AskSharedFresh, ans3.Outcome)
	require.NotNil(t, ans2.Header)
	require.NotNil(t, ans3.Header)
	assert.Equal(t, int32(1), sharedUp.calls.Load(), "followers must make zero upstream HTTP calls")

	// Advance chain to block 501; after pace elapses, only leader polls again.
	time.Sleep(110 * time.Millisecond)
	sharedUp.blockNum.Store(501)
	ans1Next := p1.Ask(ctx, common.HeadNeedHash, 100*time.Millisecond, time.Time{}, common.AskPoll)
	require.NoError(t, ans1Next.Err)
	assert.Equal(t, common.AskFetched, ans1Next.Outcome)
	assert.Equal(t, int32(2), sharedUp.calls.Load())

	require.Eventually(t, func() bool {
		o1, _ := in1.last()
		o2, _ := in2.last()
		o3, _ := in3.last()
		return o1.Header.Cursor().Number == 501 && o2.Header.Cursor().Number == 501 && o3.Header.Cursor().Number == 501
	}, 2*time.Second, 5*time.Millisecond)
}

// followerAt is a follower's poller whose own last fetch is long past, so
// only the Head Mesh decides whether its block clock turn is due.
type followerAt struct{ *EvmStatePoller }

func (followerAt) LatestAskAt() time.Time { return time.Time{} }

// A follower leaves an upstream's block clock turns to the regional leader,
// and skips a fetch for the leader's shared head, only after the leader's
// heads came on time 3 in a row, and only while they keep coming. An
// unproven, stuck or flapping leader leaves the follower fetching itself.
func TestHeadMesh_FollowerTrustsOnlyAnOnTimeLeader(t *testing.T) {
	ctx := t.Context()
	hub := data.NewInMemoryHeadMeshHub()
	en := true
	const (
		interval      = 300 * time.Millisecond // the leader's turn: heads under 500ms apart are on time
		fallbackAfter = 200 * time.Millisecond // a clock Ask takes a shared head under 210ms old
	)
	hmCfg := &common.HeadMeshConfig{
		Enabled:       &en,
		KeyPrefix:     "trust-test",
		LeaseTtl:      common.Duration(15 * time.Second),
		FallbackAfter: common.Duration(fallbackAfter),
	}
	leaderUp := newMeshFakeUpstream("trust-up", "https://trust.example/rpc", 6000)
	leaderUp.cfg.Evm.StatePollerInterval = common.Duration(interval)
	followerUp := newMeshFakeUpstream("trust-up", "https://trust.example/rpc", 6000)
	followerUp.cfg.Evm.StatePollerInterval = common.Duration(interval)
	pLeader, _ := newHeadMeshTestPoller(t, hub, "pod-leader", leaderUp, hmCfg)
	pFollower, inFollower := newHeadMeshTestPoller(t, hub, "pod-follower", followerUp, hmCfg)

	block := int64(6000)
	lead := func() {
		block++
		leaderUp.blockNum.Store(block)
		followerUp.blockNum.Store(block)
		ans := pLeader.Ask(ctx, common.HeadNeedHash, 0, time.Time{}, common.AskClock)
		require.NoError(t, ans.Err)
		require.Equal(t, common.AskFetched, ans.Outcome, "the lease holder fetches")
		require.Eventually(t, func() bool {
			o, ok := inFollower.last()
			return ok && o.Kind == HeaderShared && o.Header.Cursor().Number == uint64(block)
		}, 2*time.Second, 5*time.Millisecond)
	}
	// turnDue: the follower's block clock takes the upstream's turn itself.
	turnDue := func(want bool, why string) {
		cand := clockCandidate{id: "trust-up", poller: followerAt{pFollower}, interval: interval}
		turns, _ := (&headClock{}).dueTurns([]clockCandidate{cand}, time.Now(), interval)
		assert.Equal(t, want, len(turns) == 1, why)
	}
	// ask: a block clock fire at the follower.
	ask := func(wantFetch bool, why string) {
		before := followerUp.latestCalls.Load()
		ans := pFollower.Ask(ctx, common.HeadNeedHash, 0, time.Time{}, common.AskClock)
		require.NoError(t, ans.Err)
		require.NotNil(t, ans.Header)
		assert.Equal(t, uint64(block), ans.Header.(SourceHeader).Cursor().Number, why)
		if wantFetch {
			assert.Equal(t, common.AskFetched, ans.Outcome, why)
			assert.Equal(t, before+1, followerUp.latestCalls.Load(), why)
		} else {
			assert.Equal(t, common.AskSharedFresh, ans.Outcome, why)
			assert.Equal(t, before, followerUp.latestCalls.Load(), why)
		}
	}

	lead()
	time.Sleep(100 * time.Millisecond)
	turnDue(true, "one shared head proves nothing yet: the follower takes its turn")
	ask(true, "one shared head proves nothing yet: the follower fetches")
	time.Sleep(200 * time.Millisecond)
	lead()
	time.Sleep(interval)
	lead()
	time.Sleep(100 * time.Millisecond)
	turnDue(false, "3 on-time heads: the leader takes the follower's turn")
	ask(false, "3 on-time heads: a fresh shared head meets the fire")
	time.Sleep(200 * time.Millisecond)
	turnDue(false, "the leader's next turn is not late yet")
	ask(true, "a shared head older than the fire's pace: the fire fetches, so tips stay fresh")

	// The leader stops: once its next head is late, the follower takes the turn.
	time.Sleep(interval)
	turnDue(true, "a stuck leader: the follower takes its turn")

	// The leader comes back late, then flaps: each late head restarts the count.
	lead()
	time.Sleep(100 * time.Millisecond)
	turnDue(true, "a late head restarts the count")
	ask(true, "a late head restarts the count")
	time.Sleep(150 * time.Millisecond)
	lead()
	time.Sleep(2 * interval)
	lead()
	time.Sleep(100 * time.Millisecond)
	turnDue(true, "a flapping leader stays unproven")
	time.Sleep(150 * time.Millisecond)
	lead()
	time.Sleep(interval)
	lead()
	time.Sleep(100 * time.Millisecond)
	turnDue(false, "3 on-time heads again: the leader takes the turn again")
	ask(false, "3 on-time heads again: a fresh shared head meets the fire")
	assert.Equal(t, int32(block-6000), leaderUp.latestCalls.Load(), "the leader fetched each time")
}

func TestHeadMesh_StaleLeaderAndRedisErrorFallbackAutomatically(t *testing.T) {
	ctx := t.Context()
	hub := data.NewInMemoryHeadMeshHub()
	en := true
	hmCfg := &common.HeadMeshConfig{
		Enabled:       &en,
		LeaseTtl:      common.Duration(15 * time.Second),
		FallbackAfter: common.Duration(80 * time.Millisecond),
	}

	sharedUp := newMeshFakeUpstream("alchemy-eth", "https://eth.alchemy.com/key", 700)
	pLeader, _ := newHeadMeshTestPoller(t, hub, "pod-leader", sharedUp, hmCfg)
	pFollower, inFollower := newHeadMeshTestPoller(t, hub, "pod-follower", sharedUp, hmCfg)

	// Leader polls once and populates follower.
	ansL := pLeader.Ask(ctx, common.HeadNeedHash, 30*time.Millisecond, time.Time{}, common.AskPoll)
	require.NoError(t, ansL.Err)
	require.Eventually(t, func() bool {
		o, ok := inFollower.last()
		return ok && o.Header.Cursor().Number == 700
	}, 2*time.Second, 5*time.Millisecond)
	assert.Equal(t, int32(1), sharedUp.calls.Load())

	// Leader crashes (stops polling), lease has NOT expired yet, chain moves to 701.
	sharedUp.blockNum.Store(701)
	time.Sleep(130 * time.Millisecond) // > pace(30ms) + fallbackAfter(80ms)

	// Follower automatically falls back to local HTTP poll despite leader still holding lease!
	ansF := pFollower.Ask(ctx, common.HeadNeedHash, 30*time.Millisecond, time.Time{}, common.AskPoll)
	require.NoError(t, ansF.Err)
	assert.Equal(t, common.AskFetched, ansF.Outcome)
	assert.Equal(t, int32(2), sharedUp.calls.Load())

	// Redis error during lease check fails open immediately to local HTTP poll.
	hub.SetLeaseError(errors.New("redis connection refused"))
	time.Sleep(40 * time.Millisecond)
	sharedUp.blockNum.Store(702)
	ansErrFallback := pFollower.Ask(ctx, common.HeadNeedHash, 30*time.Millisecond, time.Time{}, common.AskPoll)
	require.NoError(t, ansErrFallback.Err)
	assert.Equal(t, common.AskFetched, ansErrFallback.Outcome)
	assert.Equal(t, int32(3), sharedUp.calls.Load())
	hub.SetLeaseError(nil)
}

func TestHeadMesh_ForkAndSettleAlwaysBypassMesh(t *testing.T) {
	ctx := t.Context()
	hub := data.NewInMemoryHeadMeshHub()
	en := true
	hmCfg := &common.HeadMeshConfig{
		Enabled:       &en,
		LeaseTtl:      common.Duration(15 * time.Second),
		FallbackAfter: common.Duration(2 * time.Second),
	}

	sharedUp := newMeshFakeUpstream("chainstack-eth", "https://eth.core.chainstack.com/key", 800)
	pLeader, _ := newHeadMeshTestPoller(t, hub, "pod-leader", sharedUp, hmCfg)
	pFollower, inFollower := newHeadMeshTestPoller(t, hub, "pod-follower", sharedUp, hmCfg)

	ansL := pLeader.Ask(ctx, common.HeadNeedHash, 5*time.Second, time.Time{}, common.AskPoll)
	require.NoError(t, ansL.Err)
	require.Eventually(t, func() bool {
		o, ok := inFollower.last()
		return ok && o.Header.Cursor().Number == 800
	}, 2*time.Second, 5*time.Millisecond)
	assert.Equal(t, int32(1), sharedUp.calls.Load())

	// Fork verification MUST bypass mesh and poll locally even with fresh shared head.
	forkAns := pFollower.Ask(ctx, common.HeadNeedFork, 0, time.Time{}, common.AskSettle)
	require.NoError(t, forkAns.Err)
	assert.Equal(t, common.AskFetched, forkAns.Outcome)
	assert.Equal(t, int32(2), sharedUp.calls.Load())

	// Dispute settlement with `after = now` MUST bypass follower lease and poll locally.
	time.Sleep(15 * time.Millisecond)
	settleAns := pFollower.Ask(ctx, common.HeadNeedHash, 10*time.Millisecond, time.Now(), common.AskSettle)
	require.NoError(t, settleAns.Err)
	assert.Equal(t, common.AskFetched, settleAns.Outcome)
	assert.Equal(t, int32(3), sharedUp.calls.Load())
}

func TestHeadMesh_FollowerOnlyCrossRegionModeAndDisabledDefault(t *testing.T) {
	ctx := t.Context()
	hub := data.NewInMemoryHeadMeshHub()
	en := true
	followerOnly := true

	primaryCfg := &common.HeadMeshConfig{
		Enabled:       &en,
		KeyPrefix:     "global-eth",
		LeaseTtl:      common.Duration(15 * time.Second),
		FallbackAfter: common.Duration(80 * time.Millisecond),
	}
	remoteCfg := &common.HeadMeshConfig{
		Enabled:       &en,
		KeyPrefix:     "global-eth",
		LeaseTtl:      common.Duration(15 * time.Second),
		FallbackAfter: common.Duration(80 * time.Millisecond),
		FollowerOnly:  &followerOnly,
	}

	sharedUp := newMeshFakeUpstream("quicknode-global", "https://global.quiknode.pro/key", 900)
	pPrimary, _ := newHeadMeshTestPoller(t, hub, "use1-pod-1", sharedUp, primaryCfg)
	pRemote, inRemote := newHeadMeshTestPoller(t, hub, "euc1-pod-1", sharedUp, remoteCfg)

	// Primary polls -> remote region consumes via mesh with 0 upstream HTTP calls.
	require.NoError(t, pPrimary.Ask(ctx, common.HeadNeedHash, 30*time.Millisecond, time.Time{}, common.AskPoll).Err)
	require.Eventually(t, func() bool {
		o, ok := inRemote.last()
		return ok && o.Header.Cursor().Number == 900
	}, 2*time.Second, 5*time.Millisecond)

	ansRemote := pRemote.Ask(ctx, common.HeadNeedHash, time.Second, time.Time{}, common.AskPoll)
	require.NoError(t, ansRemote.Err)
	assert.Equal(t, common.AskSharedFresh, ansRemote.Outcome)
	assert.Equal(t, int32(1), sharedUp.calls.Load())

	// If primary stops publishing past fallbackAfter, remote falls back locally.
	time.Sleep(130 * time.Millisecond)
	sharedUp.blockNum.Store(901)
	ansFallback := pRemote.Ask(ctx, common.HeadNeedHash, 30*time.Millisecond, time.Time{}, common.AskPoll)
	require.NoError(t, ansFallback.Err)
	assert.Equal(t, common.AskFetched, ansFallback.Outcome)
	assert.Equal(t, int32(2), sharedUp.calls.Load())

	// Disabled headMesh keeps all pods polling independently.
	disabledUp := newMeshFakeUpstream("disabled-up", "https://disabled.example/key", 1000)
	pA, _ := newHeadMeshTestPoller(t, hub, "off-1", disabledUp, nil)
	pB, _ := newHeadMeshTestPoller(t, hub, "off-2", disabledUp, nil)
	require.NoError(t, pA.Ask(ctx, common.HeadNeedHash, 100*time.Millisecond, time.Time{}, common.AskPoll).Err)
	require.NoError(t, pB.Ask(ctx, common.HeadNeedHash, 100*time.Millisecond, time.Time{}, common.AskPoll).Err)
	assert.Equal(t, int32(2), disabledUp.calls.Load(), fmt.Sprintf("expected both disabled pods to poll locally"))
}

func TestHeadMesh_UnboundEndFetchNoPanicAndNoStaleReplay(t *testing.T) {
	ctx := t.Context()
	hub := data.NewInMemoryHeadMeshHub()
	en := true
	hmCfg := &common.HeadMeshConfig{
		Enabled:       &en,
		KeyPrefix:     "stage",
		LeaseTtl:      common.Duration(15 * time.Second),
		FallbackAfter: common.Duration(2 * time.Second),
	}

	sharedUp := newMeshFakeUpstream("arb-blockpi", "https://arbitrum.blockpi.network/v1/rpc/key", 1100)
	pLeader, _ := newHeadMeshTestPoller(t, hub, "pod-leader", sharedUp, hmCfg)
	require.NoError(t, pLeader.Ask(ctx, common.HeadNeedHash, 5*time.Second, time.Time{}, common.AskPoll).Err)

	// Construct Pod B WITHOUT calling BindIntake yet (matching real eRPC startup order
	// where NewEvmStatePoller subscribes to HeadMesh and runs startup fetches before BindIntake).
	lg := zerolog.Nop()
	mem, err := data.NewMemoryConnector(ctx, &lg, "mem-pod-unbound", &common.MemoryConnectorConfig{MaxItems: 1000, MaxTotalSize: "10MB"})
	require.NoError(t, err)
	ssCfg := &common.SharedStateConfig{
		ClusterKey:      "test-cluster",
		FallbackTimeout: common.Duration(2 * time.Second),
		LockTtl:         common.Duration(5 * time.Second),
		LockMaxWait:     common.Duration(100 * time.Millisecond),
		UpdateMaxWait:   common.Duration(50 * time.Millisecond),
		HeadMesh:        hmCfg,
	}
	reg := data.NewSharedStateRegistryWithConnector(ctx, &lg, ssCfg, "pod-unbound", hub.NewConnector(ctx, mem))
	tracker := health.NewTracker(&lg, "test-proj", time.Minute)
	pUnbound := NewEvmStatePoller("test-proj", ctx, &lg, sharedUp, tracker, reg)
	pUnbound.stateMu.Lock()
	pUnbound.debounceInterval = 10 * time.Millisecond
	pUnbound.stateMu.Unlock()
	t.Cleanup(pUnbound.Wait)

	// Wait until Pod B receives Pod A's shared header snapshot while pollSrc is still nil.
	require.Eventually(t, func() bool {
		return pUnbound.latestSharedHeader() != nil
	}, 2*time.Second, 5*time.Millisecond)

	// Force a local fetch (HeadNeedFork bypasses mesh) while unbound; previously endFetch
	// called e.observe(nil, msh, ...) and panicked with SIGSEGV.
	sharedUp.blockNum.Store(1101)
	forkAns := pUnbound.Ask(ctx, common.HeadNeedFork, 0, time.Time{}, common.AskSettle)
	require.NoError(t, forkAns.Err)
	assert.Equal(t, common.AskFetched, forkAns.Outcome)
	assert.Equal(t, uint64(1101), forkAns.Header.(SourceHeader).Cursor().Number)

	// Once BindIntake runs, intake receives the unbound polled header (1101).
	inB := &recordingIntake{}
	pUnbound.BindIntake(inB)
	obs, ok := inB.last()
	require.True(t, ok)
	assert.Equal(t, HeaderPolled, obs.Kind)
	assert.Equal(t, uint64(1101), obs.Header.Cursor().Number)

	// Subsequent local fetches when bound MUST NOT replay the older shared header (1100)
	// in endFetch after observing the fresh polled header (1102).
	sharedUp.blockNum.Store(1102)
	ansNext := pUnbound.Ask(ctx, common.HeadNeedFork, 0, time.Time{}, common.AskSettle)
	require.NoError(t, ansNext.Err)
	obs2, ok2 := inB.last()
	require.True(t, ok2)
	assert.Equal(t, HeaderForkPolled, obs2.Kind)
	assert.Equal(t, uint64(1102), obs2.Header.Cursor().Number)
}

func TestHeadMesh_SlowPollerLeaseAndSnapshotScaling(t *testing.T) {
	hub := data.NewInMemoryHeadMeshHub()
	en := true
	hmCfg := &common.HeadMeshConfig{
		Enabled:       &en,
		LeaseTtl:      common.Duration(15 * time.Second),
		FallbackAfter: common.Duration(2 * time.Second),
	}
	up := newMeshFakeUpstream("testnet-alchemy", "https://sepolia.g.alchemy.com/v2/key", 2000)
	up.cfg.Evm.StatePollerInterval = common.Duration(300 * time.Second)
	p, _ := newHeadMeshTestPoller(t, hub, "pod-slow", up, hmCfg)

	assert.Equal(t, 10*time.Minute, p.headMeshLeaseTtl())
	assert.Equal(t, headMeshMaxClockDriftAge, p.headMeshSnapshotTtl())
	up.cfg.Evm.StatePollerInterval = common.Duration(180 * time.Second)
	assert.Equal(t, 6*time.Minute, p.headMeshLeaseTtl())
	up.cfg.Evm.StatePollerInterval = common.Duration(5 * time.Second)
	assert.Equal(t, 15*time.Second, p.headMeshLeaseTtl())
}

type countingSharedHead struct {
	data.SharedHeadVariable
	leaseAttempts atomic.Int32
}

func (c *countingSharedHead) TryAcquireLease(ctx context.Context, ttl time.Duration) (bool, error) {
	c.leaseAttempts.Add(1)
	return c.SharedHeadVariable.TryAcquireLease(ctx, ttl)
}

func TestHeadMesh_PeriodicPollPassDoesNotSkipOnJitterOrStarveFollowers(t *testing.T) {
	ctx := t.Context()
	hub := data.NewInMemoryHeadMeshHub()
	en := true
	const (
		interval      = 250 * time.Millisecond
		fallbackAfter = 50 * time.Millisecond // < interval, matching typical slow-poller configs (budget = 300ms)
	)
	hmCfg := &common.HeadMeshConfig{
		Enabled:       &en,
		KeyPrefix:     "jitter-test",
		LeaseTtl:      common.Duration(15 * time.Second),
		FallbackAfter: common.Duration(fallbackAfter),
	}

	// Separate upstream counters sharing the exact same endpoint URL (same UniqueUpstreamKey)
	// so we can assert the follower never triggers a direct stale_fallback latest fetch.
	leaderUp := newMeshFakeUpstream("jitter-up", "https://jitter.example/rpc", 3000)
	leaderUp.cfg.Evm.StatePollerInterval = common.Duration(interval)
	followerUp := newMeshFakeUpstream("jitter-up", "https://jitter.example/rpc", 3000)
	followerUp.cfg.Evm.StatePollerInterval = common.Duration(interval)

	pLeader, _ := newHeadMeshTestPoller(t, hub, "pod-leader", leaderUp, hmCfg)
	pFollower, inFollower := newHeadMeshTestPoller(t, hub, "pod-follower", followerUp, hmCfg)

	// t=0: Bootstrap Poll fetches block 3000 and seeds lastPollAt on leader;
	// follower receives block 3000 and records lastPollAt via its own initial pass.
	require.NoError(t, pLeader.Poll(ctx))
	assert.Equal(t, int32(1), leaderUp.latestCalls.Load())
	require.Eventually(t, func() bool {
		o, ok := inFollower.last()
		return ok && o.Header.Cursor().Number == 3000
	}, 2*time.Second, 5*time.Millisecond)
	pFollower.pollPass(interval)
	assert.Equal(t, int32(0), followerUp.latestCalls.Load())

	// t=150ms (< interval): simulate an early leader ticker wake.
	// Without after=lastPollAt, withinPace(at, zero, now, 250ms) skipped this poll,
	// leaving the follower's sharedRecv stuck at t=0.
	leaderUp.blockNum.Store(3001)
	followerUp.blockNum.Store(3001)
	time.Sleep(150 * time.Millisecond)
	pLeader.pollPass(interval)
	assert.Equal(t, int32(2), leaderUp.latestCalls.Load(), "early periodic tick must still poll instead of skipping to 2*interval")

	require.Eventually(t, func() bool {
		o, ok := inFollower.last()
		return ok && o.Header.Cursor().Number == 3001 && o.Kind == HeaderShared
	}, 2*time.Second, 5*time.Millisecond)

	// t=320ms (> interval+fallbackAfter=300ms since t=0, but 170ms < interval since t=150ms):
	// if the leader had skipped at t=150ms, the follower would now exceed budget(300ms)
	// and fire a direct stale_fallback fetch on followerUp. With the fix, the follower
	// consumes the t=150ms publish and skips without any upstream latest call.
	time.Sleep(170 * time.Millisecond)
	pFollower.pollPass(interval)
	assert.Equal(t, int32(0), followerUp.latestCalls.Load(), "follower must not hit stale_fallback across interval+fallbackAfter when leader polls on schedule")

	// Spec §6.8 preservation: an explicit mid-interval fetch (e.g. refusal Ask)
	// taken strictly after lastPollAt must still satisfy the leader's next pollPass.
	leaderUp.blockNum.Store(3002)
	time.Sleep(20 * time.Millisecond) // > debounceInterval(10ms), < interval(250ms)
	refusalAns := pLeader.Ask(ctx, common.HeadNeedHash, 0, time.Time{}, common.AskRefusal)
	require.NoError(t, refusalAns.Err)
	assert.Equal(t, common.AskFetched, refusalAns.Outcome)
	assert.Equal(t, int32(3), leaderUp.latestCalls.Load())

	pLeader.pollPass(interval)
	assert.Equal(t, int32(3), leaderUp.latestCalls.Load(), "pollPass must still reuse a newer mid-interval fetch")
}

func TestHeadMesh_LocalDebounceInflightAndBackoffDoNotTouchLease(t *testing.T) {
	ctx := t.Context()
	hub := data.NewInMemoryHeadMeshHub()
	en := true
	hmCfg := &common.HeadMeshConfig{
		Enabled:       &en,
		KeyPrefix:     "lease-guard-test",
		LeaseTtl:      common.Duration(15 * time.Second),
		FallbackAfter: common.Duration(2 * time.Second),
	}

	sharedUp := newMeshFakeUpstream("lease-guard-up", "https://lease-guard.example/rpc", 4000)
	pLeader, _ := newHeadMeshTestPoller(t, hub, "pod-leader", sharedUp, hmCfg)
	pHealthy, _ := newHeadMeshTestPoller(t, hub, "pod-healthy", sharedUp, hmCfg)

	wrapped := &countingSharedHead{SharedHeadVariable: pLeader.sharedHead}
	pLeader.sharedHead = wrapped

	// 1. Initial poll acquires lease once and fetches.
	ans1 := pLeader.Ask(ctx, common.HeadNeedHash, 5*time.Second, time.Time{}, common.AskPoll)
	require.NoError(t, ans1.Err)
	assert.Equal(t, common.AskFetched, ans1.Outcome)
	assert.Equal(t, int32(1), wrapped.leaseAttempts.Load())
	assert.Equal(t, int32(1), sharedUp.latestCalls.Load())

	// Clear received shared head so tryHeadMeshFresh does not short-circuit; local
	// a.last withinPace debounce must resolve without calling TryAcquireLease.
	pLeader.headMeshMu.Lock()
	pLeader.sharedHeadAt = time.Time{}
	pLeader.sharedHeadRecvAt = time.Time{}
	pLeader.headMeshMu.Unlock()

	ansDebounced := pLeader.Ask(ctx, common.HeadNeedHash, 5*time.Second, time.Time{}, common.AskPoll)
	require.NoError(t, ansDebounced.Err)
	assert.Equal(t, common.AskInflight, ansDebounced.Outcome)
	assert.Equal(t, int32(1), wrapped.leaseAttempts.Load(), "fresh local debounce must not touch Redis lease")
	assert.Equal(t, int32(1), sharedUp.latestCalls.Load())

	// 2. Concurrent AskPoll joining an in-flight local fetch must not touch Redis lease.
	entered := make(chan struct{})
	release := make(chan struct{})
	var blockOnce sync.Once
	gateFn := func(callCtx context.Context) {
		blockOnce.Do(func() {
			close(entered)
			select {
			case <-release:
			case <-callCtx.Done():
			}
		})
	}
	sharedUp.onLatest.Store(&gateFn)
	sharedUp.blockNum.Store(4001)

	done1 := make(chan common.HeadAnswer, 1)
	go func() {
		done1 <- pLeader.Ask(ctx, common.HeadNeedHash, 5*time.Second, ans1.At, common.AskPoll)
	}()
	<-entered
	assert.Equal(t, int32(2), wrapped.leaseAttempts.Load())

	joined := make(chan struct{})
	var joinOnce sync.Once
	hook := func(e *EvmStatePoller, m AskMet) {
		if e == pLeader && m.Outcome == common.AskInflight && !m.InHand {
			joinOnce.Do(func() { close(joined) })
		}
	}
	AskHook.Store(&hook)
	defer AskHook.Store(nil)

	done2 := make(chan common.HeadAnswer, 1)
	go func() {
		done2 <- pLeader.Ask(ctx, common.HeadNeedHash, 5*time.Second, ans1.At, common.AskPoll)
	}()
	select {
	case <-joined:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("timed out waiting for concurrent AskPoll to join inflight fetch")
	}
	close(release)
	res1 := <-done1
	res2 := <-done2
	AskHook.Store(nil)
	require.NoError(t, res1.Err)
	require.NoError(t, res2.Err)
	assert.Equal(t, common.AskFetched, res1.Outcome)
	assert.Equal(t, common.AskInflight, res2.Outcome)
	assert.Equal(t, int32(2), wrapped.leaseAttempts.Load(), "AskPoll joining local inflight fetch must not touch Redis lease")
	sharedUp.onLatest.Store(nil)

	// 3. Failure backoff must not renew or acquire the Redis lease, allowing a
	// healthy peer to take over leadership once the lease expires.
	pLeader.stateMu.Lock()
	pLeader.debounceInterval = 150 * time.Millisecond // backoffDelay(150ms, 1) = 300ms
	pLeader.stateMu.Unlock()

	var upstreamErr error = common.NewErrEndpointTransportFailure(&url.URL{Scheme: "https", Host: "lease-guard.example"}, errors.New("upstream 503 unavailable"))
	sharedUp.failErr.Store(&upstreamErr)
	failAns := pLeader.Ask(ctx, common.HeadNeedHash, 150*time.Millisecond, res1.At, common.AskPoll)
	require.Error(t, failAns.Err)
	assert.Equal(t, int32(3), wrapped.leaseAttempts.Load())

	// Expire leader lease; while pLeader is in failure backoff, its poll attempts
	// must NOT re-acquire the lease, so pHealthy takes leadership immediately.
	hub.ExpireAllLeases()
	backoffAns := pLeader.Ask(ctx, common.HeadNeedHash, 150*time.Millisecond, failAns.At, common.AskPoll)
	assert.Equal(t, common.AskBackoff, backoffAns.Outcome)
	assert.Equal(t, int32(3), wrapped.leaseAttempts.Load(), "backed-off poller must not acquire or renew Redis lease")

	sharedUp.failErr.Store(nil)
	sharedUp.blockNum.Store(4002)
	healthyAns := pHealthy.Ask(ctx, common.HeadNeedHash, 5*time.Second, res1.At, common.AskPoll)
	require.NoError(t, healthyAns.Err)
	assert.Equal(t, common.AskFetched, healthyAns.Outcome)
}
