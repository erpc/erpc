package evm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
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
// heads came on time 3 in a row, and only while they keep coming. Other
// pods' fallback heads are shared but never reset that trust, even when one
// lands before the leader's older head; an unproven, stuck or flapping
// leader leaves the follower fetching itself.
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

	// burst: 3 pods without the lease fall back at once and fetch.
	burst := func() {
		for i := 1; i <= 3; i++ {
			up := newMeshFakeUpstream("trust-up", "https://trust.example/rpc", 6000)
			up.blockNum.Store(block)
			p, _ := newHeadMeshTestPoller(t, hub, fmt.Sprintf("pod-burst-%d", i), up, hmCfg)
			require.NoError(t, p.Ask(ctx, common.HeadNeedFork, 0, time.Time{}, common.AskSettle).Err)
		}
		time.Sleep(30 * time.Millisecond) // the publishes land
	}

	// Pods without the lease share their heads, but those prove no leader:
	// the follower hears them and, with no leader yet, takes its turn.
	burst()
	pFollower.headMeshMu.RLock()
	heard := !pFollower.sharedHeadAt.IsZero()
	pFollower.headMeshMu.RUnlock()
	assert.True(t, heard, "a fallback head is shared as data")
	turnDue(true, "no leader yet: the follower takes its turn")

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
	// Other pods' fallback heads are shared but leave the count alone, so
	// they cannot reset the follower's trust in an on-time leader (with 3+
	// pods each reset made more followers fall back).
	burst()
	turnDue(false, "fallback fetches of other pods leave the trusted leader's turn")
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

	// A fallback fetch sent after the leader's lands first: the leader's
	// older head still counts, so trust lasts from that head, not the one
	// before it.
	lead()
	time.Sleep(350 * time.Millisecond)
	pFollower.headMeshMu.RLock()
	raw, hash := bytes.Clone(pFollower.sharedHeadHeader.h.raw), pFollower.sharedHeadHeader.h.hashHex
	pFollower.headMeshMu.RUnlock()
	leaderSent := time.Now().Add(-10 * time.Millisecond)
	overUp := newMeshFakeUpstream("trust-up", "https://trust.example/rpc", 6000)
	overUp.blockNum.Store(block)
	pOver, _ := newHeadMeshTestPoller(t, hub, "pod-overtake", overUp, hmCfg)
	require.NoError(t, pOver.Ask(ctx, common.HeadNeedFork, 0, time.Time{}, common.AskSettle).Err)
	time.Sleep(30 * time.Millisecond) // the fallback head lands first
	require.NoError(t, pLeader.sharedHead.Publish(ctx, data.SharedHeadState{
		Number: block, Hash: hash, RawHeader: raw,
		SentAt: leaderSent.UnixNano(), RecvAt: time.Now().UnixNano(), Leader: true,
	}, time.Minute))
	time.Sleep(220 * time.Millisecond)
	turnDue(false, "the overtaken leader head counts: its age, not the head before it, sets trust")

	// The follower's own fetches (fallback turns, fork checks) reach the
	// leader as heads of a pod without the lease: they build no trust, and
	// the lease holder never follows anyway. Its own turn stays due.
	for range 3 {
		require.NoError(t, pFollower.Ask(ctx, common.HeadNeedFork, 0, time.Time{}, common.AskSettle).Err)
		time.Sleep(30 * time.Millisecond)
	}
	require.Eventually(t, func() bool {
		pLeader.headMeshMu.RLock()
		defer pLeader.headMeshMu.RUnlock()
		return !pLeader.sharedHeadAt.IsZero()
	}, 2*time.Second, 5*time.Millisecond)
	pLeader.headMeshMu.RLock()
	leaderRun := pLeader.sharedLeaderRun
	pLeader.headMeshMu.RUnlock()
	assert.Zero(t, leaderRun, "a follower's heads built trust")
	leaderCand := clockCandidate{id: "trust-up", poller: followerAt{pLeader}, interval: interval}
	leaderTurns, _ := (&headClock{}).dueTurns([]clockCandidate{leaderCand}, time.Now(), interval)
	assert.Len(t, leaderTurns, 1, "the lease holder skipped its own turn")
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

// meshPodAsks records, per poller, each latest Ask that the poll loop made
// (AskHook): when, and whether it started an upstream fetch.
type meshPodAsks struct {
	mu   sync.Mutex
	asks map[*EvmStatePoller][]AskMet
	at   map[*EvmStatePoller][]time.Time
}

func (r *meshPodAsks) record(e *EvmStatePoller, m AskMet) {
	r.mu.Lock()
	r.asks[e] = append(r.asks[e], m)
	r.at[e] = append(r.at[e], time.Now())
	r.mu.Unlock()
}

// fetches returns the send times of the upstream fetches of latest that the
// Asks of e started (AskMet.At of an AskFetched is the fetch's send time),
// and the count of all Asks of e.
func (r *meshPodAsks) fetches(e *EvmStatePoller) (fetched []time.Time, asks int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, m := range r.asks[e] {
		if m.Outcome == common.AskFetched {
			fetched = append(fetched, m.At)
		}
	}
	return fetched, len(r.asks[e])
}

func maxObservedBlock(in *recordingIntake) int64 {
	in.mu.Lock()
	defer in.mu.Unlock()
	var n int64
	for _, o := range in.obs {
		if o.Header.h != nil {
			n = max(n, int64(o.Header.Cursor().Number))
		}
	}
	return n
}

// The poll rule (spec §6.8 poll demand) and the Head Mesh work together when
// the leader pod's network goes quiet: pod A holds the lease and polls, pod B
// follows once A's heads came on time (headMeshTrustRun). A's network loses
// its poll demand, so A stops polling and stops renewing the lease. B, whose
// network stays busy, falls back to its own polls within the fallback
// budget, takes the lease once A's expires, and its head keeps advancing.
// When A's network wakes, A follows B, whose heads it heard while quiet: it
// neither steals the lease back nor polls beside B.
func TestHeadMesh_QuietLeaderHandsPollingToBusyPod(t *testing.T) {
	ctx := t.Context()
	const (
		interval      = 200 * time.Millisecond // statePollerInterval = poll pace
		cooldown      = 400 * time.Millisecond // pollDemandCooldown
		leaseTtl      = 700 * time.Millisecond // headMesh.leaseTtl (> 2 × pace)
		fallbackAfter = 300 * time.Millisecond // headMesh.fallbackAfter
		blockTime     = 100 * time.Millisecond
		// sched is the scheduling allowance on the lease bound only: the
		// probe sees B's lease at B's first tick after A's lease expired.
		sched = 50 * time.Millisecond
	)
	hub := data.NewInMemoryHeadMeshHub()
	en := true
	hmCfg := &common.HeadMeshConfig{
		Enabled:       &en,
		KeyPrefix:     "us-west-2",
		LeaseTtl:      common.Duration(leaseTtl),
		FallbackAfter: common.Duration(fallbackAfter),
	}

	// Each pod has its own client of the same upstream: identical id and
	// endpoint, so one mesh key, and separate upstream call counters.
	skip := true
	newUp := func() *meshFakeUpstream {
		u := newMeshFakeUpstream("quicknode-eth", "https://eth.quiknode.pro/key", 1000)
		u.cfg.Evm.StatePollerInterval = common.Duration(interval)
		u.cfg.Evm.SkipSyncingCheck = &skip
		return u
	}
	upA, upB := newUp(), newUp()
	require.Equal(t, common.UniqueUpstreamKey(upA), common.UniqueUpstreamKey(upB))
	pA, _ := newHeadMeshTestPoller(t, hub, "pod-a", upA, hmCfg)
	pB, inB := newHeadMeshTestPoller(t, hub, "pod-b", upB, hmCfg)
	require.Equal(t, leaseTtl, pA.headMeshLeaseTtl())
	require.Equal(t, interval+fallbackAfter, pA.headMeshBudget(interval))

	rec := &meshPodAsks{asks: map[*EvmStatePoller][]AskMet{}, at: map[*EvmStatePoller][]time.Time{}}
	hook := func(e *EvmStatePoller, m AskMet) {
		if e == pA || e == pB {
			rec.record(e, m)
		}
	}
	AskHook.Store(&hook)
	t.Cleanup(func() { AskHook.Store(nil) })

	// leaseHeld probes the hub as a third owner with a lease that expires at
	// once: false while the lease is free, true while a pod holds it.
	probe := hub.NewConnector(ctx, nil).(data.HeadMeshConnector)
	leaseKey := fmt.Sprintf("%s/%s/latestHead/%s", data.HeadMeshSchemaVersion, hmCfg.KeyPrefix, common.UniqueUpstreamKey(upA))
	leaseHeld := func() bool {
		got, err := probe.TryAcquireHeadLease(ctx, leaseKey, "probe", time.Nanosecond)
		require.NoError(t, err)
		return !got
	}

	var bg sync.WaitGroup
	stopAll := make(chan struct{})
	defer func() { close(stopAll); bg.Wait() }()

	// The chain makes a block every blockTime.
	var chainMu sync.Mutex
	producedAt := map[int64]time.Time{1000: time.Now()}
	bg.Add(1)
	go func() {
		defer bg.Done()
		tk := time.NewTicker(blockTime)
		defer tk.Stop()
		for n := int64(1001); ; n++ {
			select {
			case <-stopAll:
				return
			case <-tk.C:
			}
			chainMu.Lock()
			producedAt[n] = time.Now()
			chainMu.Unlock()
			upA.blockNum.Store(n)
			upB.blockNum.Store(n)
		}
	}()

	// clients sends a client request to a network's demand every 50 ms until
	// stop closes.
	clients := func(d *common.PollDemand, stop <-chan struct{}) {
		bg.Add(1)
		go func() {
			defer bg.Done()
			tk := time.NewTicker(50 * time.Millisecond)
			defer tk.Stop()
			for {
				d.Request()
				select {
				case <-stop:
					return
				case <-stopAll:
					return
				case <-tk.C:
				}
			}
		}()
	}
	dA := common.NewPollDemand(cooldown, nil)
	dB := common.NewPollDemand(cooldown, nil)
	stopA := make(chan struct{})
	clients(dA, stopA)
	clients(dB, stopAll)

	// Pod A boots first, takes the lease and publishes; pod B boots once A's
	// heads came on time headMeshTrustRun times in a row, so B follows A
	// from its first poll. Each network binds demand after its upstream boots.
	require.NoError(t, pA.Bootstrap(ctx))
	pA.BindDemand(dA)
	require.Eventually(t, func() bool {
		_, ok := pB.headMeshFollows(time.Now(), pB.headMeshBudget(interval))
		return ok
	}, 10*interval, 5*time.Millisecond, "pod B never trusted pod A's heads")
	require.NoError(t, pB.Bootstrap(ctx))
	pB.BindDemand(dB)

	// staleness: how long B has missed a block the chain made, sampled every
	// 5 ms from B's boot to the end; B's served head is the newest block its
	// intake observed, shared or polled.
	var staleMu sync.Mutex
	var maxStale time.Duration
	var maxStaleAt time.Time
	bg.Add(1)
	go func() {
		defer bg.Done()
		tk := time.NewTicker(5 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-stopAll:
				return
			case <-tk.C:
			}
			h := maxObservedBlock(inB)
			chainMu.Lock()
			next, ok := producedAt[h+1]
			chainMu.Unlock()
			if !ok {
				continue
			}
			if s := time.Since(next); s > 0 {
				staleMu.Lock()
				if s > maxStale {
					maxStale, maxStaleAt = s, time.Now()
				}
				staleMu.Unlock()
			}
		}
	}()

	// Phase 1: both networks busy. A polls; B follows and fetches nothing.
	time.Sleep(5 * interval)
	aFetched, _ := rec.fetches(pA)
	bPhase1, bAsks := rec.fetches(pB)
	require.GreaterOrEqual(t, len(aFetched), 3, "the leader pod A polls latest every pace or two")
	require.Positive(t, bAsks, "pod B's poll loop runs")
	require.Empty(t, bPhase1, "pod B follows A (follower_skip) and fetches no latest")
	require.True(t, leaseHeld())

	// Phase 2: A's network goes quiet; B's stays busy.
	close(stopA)
	quietFrom := time.Now()
	require.Eventually(t, func() bool { return !dA.Active() }, cooldown+3*interval, 5*time.Millisecond,
		"pod A's network kept its demand past the cooldown")
	quietAt := time.Now()
	time.Sleep(50 * time.Millisecond) // a pass in flight at the quiet tick ends
	aFetched, aAsks := rec.fetches(pA)
	aCalls := upA.calls.Load()
	require.NotEmpty(t, aFetched)
	aLast := aFetched[len(aFetched)-1]
	t.Logf("pod A: last request %v before quiet; last latest fetch %v after the last request",
		quietAt.Sub(quietFrom), aLast.Sub(quietFrom))
	assert.LessOrEqual(t, aLast.Sub(quietFrom), cooldown+interval,
		"pod A polled past the cooldown + one pace after its last client request")

	// B takes the lease once A's expired: A renewed it at its last Ask at
	// the latest, and B Asks every pace.
	rec.mu.Lock()
	aLastAsk := rec.at[pA][len(rec.at[pA])-1]
	rec.mu.Unlock()
	if d := time.Until(aLastAsk.Add(leaseTtl)); d > 0 {
		time.Sleep(d)
	}
	var leaseAt time.Time
	require.Eventually(t, func() bool {
		if leaseHeld() {
			leaseAt = time.Now()
			return true
		}
		return false
	}, 3*interval, 2*time.Millisecond, "no pod took the lease after pod A's expired")
	t.Logf("pod B holds the lease %v after pod A's last Ask (bound %v)", leaseAt.Sub(aLastAsk), leaseTtl+interval+sched)
	assert.LessOrEqual(t, leaseAt.Sub(aLastAsk), leaseTtl+interval+sched,
		"pod B took the lease later than lease TTL + one pace after pod A's last Ask")

	// Hold the quiet spell for 4 more paces.
	headAtLease := maxObservedBlock(inB)
	time.Sleep(4 * interval)

	aFetched2, aAsks2 := rec.fetches(pA)
	assert.Equal(t, aAsks, aAsks2, "a quiet pod A Asked (and so renewed the lease)")
	assert.Equal(t, len(aFetched), len(aFetched2), "a quiet pod A fetched latest")
	assert.Equal(t, aCalls, upA.calls.Load(), "a quiet pod A sent upstream calls")
	assert.False(t, dA.Active())

	bAll, _ := rec.fetches(pB)
	bFetched := bAll[len(bPhase1):]
	require.NotEmpty(t, bFetched, "pod B never polled after pod A went quiet")
	bFirst := bFetched[0]
	t.Logf("pod B's first own latest fetch %v after pod A's last (bound %v, fallback budget %v); pod B fetched %d times in the spell",
		bFirst.Sub(aLast), leaseTtl+interval, interval+fallbackAfter, len(bFetched))
	assert.True(t, bFirst.After(aLast), "pod B polled before pod A stopped")
	assert.LessOrEqual(t, bFirst.Sub(aLast), leaseTtl+interval,
		"pod B's first own poll came later than lease TTL + one pace after pod A's last poll")
	assert.GreaterOrEqual(t, len(bFetched), 2, "pod B keeps polling once it leads")
	assert.Greater(t, maxObservedBlock(inB), headAtLease, "pod B's head stopped advancing")
	assert.True(t, leaseHeld())

	// Phase 3: A's network wakes and stays busy. B holds the lease and
	// publishes, so A follows: no latest fetch from A, at most one fetch
	// per pace across both pods.
	wakeAt := time.Now()
	clients(dA, stopAll)
	require.Eventually(t, dA.Active, time.Second, 2*time.Millisecond)
	time.Sleep(6 * interval)
	aFetched3, aAsks3 := rec.fetches(pA)
	assert.Greater(t, aAsks3, aAsks2, "a woken pod A did not Ask")
	assert.Equal(t, len(aFetched2), len(aFetched3), "a woken pod A fetched latest beside pod B")
	assert.True(t, leaseHeld(), "nobody holds the lease after pod A woke")

	bFetched3, _ := rec.fetches(pB)
	var window []time.Time
	for _, ts := range append(aFetched3[len(aFetched2):], bFetched3...) {
		if ts.After(wakeAt) {
			window = append(window, ts)
		}
	}
	slices.SortFunc(window, time.Time.Compare)
	assert.GreaterOrEqual(t, len(window), 2, "pod B stopped polling after pod A woke")
	assert.LessOrEqual(t, len(window), 7, "more than one fetch per pace across both pods after wake")
	minGap := time.Duration(1<<63 - 1)
	for i := 1; i < len(window); i++ {
		gap := window[i].Sub(window[i-1])
		minGap = min(minGap, gap)
		// Allow time.Ticker scheduling jitter on pod B's own ticks; double
		// polling from both pods would produce much shorter gaps and >7 fetches.
		assert.GreaterOrEqual(t, gap, interval-25*time.Millisecond, "two latest fetches much less than one pace apart")
	}
	t.Logf("after the wake: %d latest fetches across both pods, min gap %v (pace %v)", len(window), minGap, interval)

	staleMu.Lock()
	t.Logf("pod B's head: max staleness %v at %v after pod A went quiet (bound %v)",
		maxStale, maxStaleAt.Sub(quietAt), leaseTtl+interval)
	assert.LessOrEqual(t, maxStale, leaseTtl+interval, "pod B served a head older than lease TTL + one pace")
	staleMu.Unlock()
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

// Regression test: a lease-holding leader must never skip its own periodic poll
// in tryHeadMeshFresh after hearing a peer's fallback/settle publish. Skipping
// locks the pods into a 2x-interval stale_fallback ping-pong cycle.
func TestHeadMesh_LeaseHolderNeverSkipsPollOnPeerFallbackPublish(t *testing.T) {
	ctx := t.Context()
	hub := data.NewInMemoryHeadMeshHub()
	en := true
	const (
		interval      = 250 * time.Millisecond
		fallbackAfter = 60 * time.Millisecond
	)
	hmCfg := &common.HeadMeshConfig{
		Enabled:       &en,
		KeyPrefix:     "leader-no-skip",
		LeaseTtl:      common.Duration(15 * time.Second),
		FallbackAfter: common.Duration(fallbackAfter),
	}

	leaderUp := newMeshFakeUpstream("mesh-up-a", "https://mesh-a.example/rpc", 5000)
	leaderUp.cfg.Evm.StatePollerInterval = common.Duration(interval)
	followerUp := newMeshFakeUpstream("mesh-up-a", "https://mesh-a.example/rpc", 5000)
	followerUp.cfg.Evm.StatePollerInterval = common.Duration(interval)

	pLeader, _ := newHeadMeshTestPoller(t, hub, "pod-leader", leaderUp, hmCfg)
	pFollower, _ := newHeadMeshTestPoller(t, hub, "pod-follower", followerUp, hmCfg)

	// t=0: Leader polls and acquires the regional lease.
	require.NoError(t, pLeader.Poll(ctx))
	require.Equal(t, int32(1), leaderUp.latestCalls.Load())

	// t=30ms: the follower makes a fallback/settle fetch and shares it.
	time.Sleep(30 * time.Millisecond)
	leaderUp.blockNum.Store(5001)
	followerUp.blockNum.Store(5001)
	settleAns := pFollower.Ask(ctx, common.HeadNeedFork, 0, time.Time{}, common.AskSettle)
	require.NoError(t, settleAns.Err)
	require.Eventually(t, func() bool {
		pLeader.headMeshMu.RLock()
		defer pLeader.headMeshMu.RUnlock()
		return !pLeader.sharedHeadAt.IsZero()
	}, 2*time.Second, 5*time.Millisecond)

	// t=190ms (160ms < interval since the follower's publish, strictly newer
	// than the leader's lastPollAt at t=0): the leader's periodic pollPass
	// runs. It holds the lease, so it polls rather than skipping on the
	// follower's head.
	time.Sleep(160 * time.Millisecond)
	leaderUp.blockNum.Store(5002)
	followerUp.blockNum.Store(5002)
	pLeader.pollPass(interval)
	assert.Equal(t, int32(2), leaderUp.latestCalls.Load(),
		"lease-holding leader must not skip its own poll on a peer's fallback/settle publish")
}

// End-to-end regression test: two Head Mesh pods with realistic upstream HTTP
// RTT where a trusted follower publishes a settle fetch during the leader's
// poll window. Previously, the lease-holding leader skipped subsequent polls
// via tryHeadMeshFresh and lost its 1x cadence while the follower fell back.
func TestHeadMesh_LeaderKeepsCadenceAfterPeerSettlePublish(t *testing.T) {
	ctx := t.Context()
	hub := data.NewInMemoryHeadMeshHub()
	en := true
	const (
		interval      = 200 * time.Millisecond
		fallbackAfter = 60 * time.Millisecond
		leaseTtl      = 15 * time.Second
		rpcRTT        = 30 * time.Millisecond
	)
	hmCfg := &common.HeadMeshConfig{
		Enabled:       &en,
		KeyPrefix:     "sync-wake-mesh",
		LeaseTtl:      common.Duration(leaseTtl),
		FallbackAfter: common.Duration(fallbackAfter),
	}

	skip := true
	newUp := func() *meshFakeUpstream {
		u := newMeshFakeUpstream("mesh-up-b", "https://mesh-b.example/rpc", 8000)
		u.cfg.Evm.StatePollerInterval = common.Duration(interval)
		u.cfg.Evm.SkipSyncingCheck = &skip
		delay := func(callCtx context.Context) {
			select {
			case <-time.After(rpcRTT):
			case <-callCtx.Done():
			}
		}
		u.onLatest.Store(&delay)
		return u
	}
	upA, upB := newUp(), newUp()
	pA, _ := newHeadMeshTestPoller(t, hub, "pod-a", upA, hmCfg)
	pB, _ := newHeadMeshTestPoller(t, hub, "pod-b", upB, hmCfg)

	rec := &meshPodAsks{asks: map[*EvmStatePoller][]AskMet{}, at: map[*EvmStatePoller][]time.Time{}}
	hook := func(e *EvmStatePoller, m AskMet) {
		if e == pA || e == pB {
			rec.record(e, m)
		}
	}
	AskHook.Store(&hook)
	t.Cleanup(func() { AskHook.Store(nil) })

	// Advance chain every 20ms (fast chain).
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		tk := time.NewTicker(20 * time.Millisecond)
		defer tk.Stop()
		for n := int64(8001); ; n++ {
			select {
			case <-stop:
				return
			case <-tk.C:
				upA.blockNum.Store(n)
				upB.blockNum.Store(n)
			}
		}
	}()
	defer func() { close(stop); wg.Wait() }()

	// Pod A starts first and builds a trusted run on pod B.
	dA := common.NewPollDemand(10*time.Second, nil)
	dB := common.NewPollDemand(10*time.Second, nil)
	dA.Request()
	require.NoError(t, pA.Bootstrap(ctx))
	pA.BindDemand(dA)
	require.Eventually(t, func() bool {
		_, ok := pB.headMeshFollows(time.Now(), pB.headMeshBudget(interval))
		return ok
	}, 10*interval, 5*time.Millisecond, "pod B never trusted pod A's heads")

	// Start pod B right after one of pod A's fetches starts (inside pod A's
	// RPC RTT), and trigger a single settle/fallback publish from pod B right
	// after pod A's fetch — previously this locked both pods into a 2x cycle
	// where leader skipped every other tick and follower stale_fallback'd.
	require.NoError(t, pB.Bootstrap(ctx))
	pB.BindDemand(dB)
	dB.Request()
	// Wait for pod A to start a fresh fetch, then have pod B publish a settle
	// head inside pod A's poll window.
	aBefore, _ := rec.fetches(pA)
	require.Eventually(t, func() bool {
		cur, _ := rec.fetches(pA)
		return len(cur) > len(aBefore)
	}, 3*interval, 5*time.Millisecond)
	time.Sleep(rpcRTT / 2)
	require.NoError(t, pB.Ask(ctx, common.HeadNeedFork, 0, time.Time{}, common.AskSettle).Err)

	windowStart := time.Now()
	time.Sleep(7 * interval)

	aAll, _ := rec.fetches(pA)
	bAll, _ := rec.fetches(pB)
	var aWin, bWin []time.Time
	for _, ts := range aAll {
		if ts.After(windowStart) {
			aWin = append(aWin, ts)
		}
	}
	for _, ts := range bAll {
		if ts.After(windowStart) {
			bWin = append(bWin, ts)
		}
	}

	// Pod A (lease leader) must keep polling at ~1x interval (~6-7 times in
	// 7*interval), never dropping to 2x interval (~3 times), and pod B must
	// follow without stale_fallback double-polling.
	require.GreaterOrEqual(t, len(aWin), 5,
		"leader pod A dropped below 1x interval cadence (A=%d B=%d)", len(aWin), len(bWin))
	assert.LessOrEqual(t, len(bWin), 1,
		"follower pod B should not keep falling back while leader A is healthy (A=%d B=%d)", len(aWin), len(bWin))
	for i := 1; i < len(aWin); i++ {
		gap := aWin[i].Sub(aWin[i-1])
		assert.LessOrEqual(t, gap, interval+100*time.Millisecond,
			"leader poll gap %v stretched toward 2x interval (%v)", gap, interval)
	}
}

// Verify that when a Head Mesh leader stops polling, a follower that just
// skipped under the fallback budget re-checks right after budget expiry rather
// than sleeping a full extra interval.
func TestHeadMesh_FollowerFailsOverNearBudgetNotFullExtraInterval(t *testing.T) {
	ctx := t.Context()
	hub := data.NewInMemoryHeadMeshHub()
	en := true
	const (
		interval      = 400 * time.Millisecond
		fallbackAfter = 120 * time.Millisecond // budget = 520ms
	)
	hmCfg := &common.HeadMeshConfig{
		Enabled:       &en,
		KeyPrefix:     "fast-failover",
		LeaseTtl:      common.Duration(15 * time.Second),
		FallbackAfter: common.Duration(fallbackAfter),
	}

	skip := true
	newUp := func() *meshFakeUpstream {
		u := newMeshFakeUpstream("failover-up", "https://failover.example/rpc", 9000)
		u.cfg.Evm.StatePollerInterval = common.Duration(interval)
		u.cfg.Evm.SkipSyncingCheck = &skip
		return u
	}
	leaderUp, followerUp := newUp(), newUp()
	pLeader, _ := newHeadMeshTestPoller(t, hub, "pod-leader", leaderUp, hmCfg)
	pFollower, inFollower := newHeadMeshTestPoller(t, hub, "pod-follower", followerUp, hmCfg)

	// Leader builds headMeshTrustRun=3 on-time heads manually, then stops.
	block := int64(9000)
	var lastLeaderAt time.Time
	for range headMeshTrustRun {
		block++
		leaderUp.blockNum.Store(block)
		followerUp.blockNum.Store(block)
		ans := pLeader.Ask(ctx, common.HeadNeedHash, 0, time.Time{}, common.AskPoll)
		require.NoError(t, ans.Err)
		lastLeaderAt = ans.At
		require.Eventually(t, func() bool {
			o, ok := inFollower.last()
			return ok && o.Header.Cursor().Number == uint64(block)
		}, 2*time.Second, 5*time.Millisecond)
		time.Sleep(80 * time.Millisecond)
	}
	require.True(t, pFollower.HeadMeshCovers(time.Now()))

	// Start follower's pollLoop while leader is silent; chain advances.
	block++
	followerUp.blockNum.Store(block)
	require.NoError(t, pFollower.Bootstrap(ctx))

	// Follower's first periodic tick skips under budget (~480ms < 520ms), then
	// MUST re-check right past budget expiry (~520-620ms) instead of waiting a
	// full extra interval (~880ms).
	require.Eventually(t, func() bool {
		return followerUp.latestCalls.Load() >= 1
	}, interval+fallbackAfter+250*time.Millisecond, 5*time.Millisecond,
		"follower did not fall back shortly after budget expiry")
	elapsed := time.Since(lastLeaderAt)
	assert.Less(t, elapsed, 2*interval,
		"follower failover took %v (>= 2x interval %v); expected recheck near budget %v",
		elapsed, 2*interval, interval+fallbackAfter)
}
