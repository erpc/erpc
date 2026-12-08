package evm

import (
	"context"
	"errors"
	"fmt"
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
	blockNum atomic.Int64
	calls    atomic.Int32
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
	u.calls.Add(1)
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

func (r *recordingIntake) PollFailed(string, time.Time)       {}
func (r *recordingIntake) PolledFinalized(string, SourceHeader) {}
func (r *recordingIntake) PushSource(string) bool              { return false }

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

	// Pod-2 and Pod-3 periodic polls skip HTTP calls and return AskSharedFresh + header.
	ans2 := p2.Ask(ctx, common.HeadNeedHash, 100*time.Millisecond, time.Time{}, common.AskPoll)
	ans3 := p3.Ask(ctx, common.HeadNeedHash, 100*time.Millisecond, time.Time{}, common.AskClock)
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

	ansRemote := pRemote.Ask(ctx, common.HeadNeedHash, 30*time.Millisecond, time.Time{}, common.AskPoll)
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

	assert.Equal(t, 10*time.Minute, p.headMeshLeaseTtl(300*time.Second))
	assert.Equal(t, 6*time.Minute, p.headMeshLeaseTtl(180*time.Second))
	assert.Equal(t, 15*time.Second, p.headMeshLeaseTtl(5*time.Second))
	assert.Equal(t, headMeshMaxClockDriftAge, p.headMeshSnapshotTtl())
}
