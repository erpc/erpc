package evm

import (
	"context"
	"errors"
	"fmt"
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
// follows. A's network loses its poll demand, so A stops polling and stops
// renewing the lease. B, whose network stays busy, falls back to its own
// polls within the fallback budget, takes the lease once A's expires, and
// its head keeps advancing. When A's network wakes, A follows B: it neither
// steals the lease back nor polls beside B.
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
	require.Equal(t, leaseTtl, pA.headMeshLeaseTtl(interval))
	require.Equal(t, interval+fallbackAfter, pA.headMeshFallbackBudget(interval))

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
	dA := common.NewPollDemand(cooldown, nil, nil)
	dB := common.NewPollDemand(cooldown, nil, nil)
	stopA := make(chan struct{})
	clients(dA, stopA)
	clients(dB, stopAll)

	// Pod A boots first, takes the lease and publishes; pod B boots after
	// it saw A's header. Each network binds demand after its upstream boots.
	require.NoError(t, pA.Bootstrap(ctx))
	pA.BindDemand(dA)
	require.Eventually(t, func() bool { return maxObservedBlock(inB) >= 1000 }, 2*time.Second, 5*time.Millisecond)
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
	bFetched, bAsks := rec.fetches(pB)
	require.GreaterOrEqual(t, len(aFetched), 3, "the leader pod A polls latest every pace or two")
	require.Positive(t, bAsks, "pod B's poll loop runs")
	require.Empty(t, bFetched, "pod B follows A (follower_skip) and fetches no latest")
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

	bFetched, _ = rec.fetches(pB)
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
	minGap := time.Duration(1<<63 - 1)
	for i := 1; i < len(window); i++ {
		gap := window[i].Sub(window[i-1])
		minGap = min(minGap, gap)
		assert.GreaterOrEqual(t, gap, interval, "two latest fetches less than one pace apart")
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

	assert.Equal(t, 10*time.Minute, p.headMeshLeaseTtl(300*time.Second))
	assert.Equal(t, 6*time.Minute, p.headMeshLeaseTtl(180*time.Second))
	assert.Equal(t, 15*time.Second, p.headMeshLeaseTtl(5*time.Second))
	assert.Equal(t, headMeshMaxClockDriftAge, p.headMeshSnapshotTtl())
}
