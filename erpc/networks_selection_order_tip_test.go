package erpc

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/health"
	"github.com/erpc/erpc/internal/policy"
	"github.com/erpc/erpc/internal/policy/stdlib"
	"github.com/erpc/erpc/util"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func init() {
	util.ConfigureTestLogger()
}

type recordingFinalizedPoller struct {
	common.EvmStatePoller
	finalized atomic.Int64
	reportAt  atomic.Int64
	onPoll    func(ctx context.Context, p *recordingFinalizedPoller, maxAge time.Duration) bool
}

func newRecordingFinalizedPoller(latest, finalized int64, reportAt time.Time, onPoll func(ctx context.Context, p *recordingFinalizedPoller, maxAge time.Duration) bool) *recordingFinalizedPoller {
	p := &recordingFinalizedPoller{
		EvmStatePoller: common.NewFakeEvmStatePoller(latest, finalized),
		onPoll:         onPoll,
	}
	p.finalized.Store(finalized)
	p.reportAt.Store(reportAt.UnixNano())
	return p
}

func (p *recordingFinalizedPoller) FinalizedBlock() int64 {
	return p.finalized.Load()
}

func (p *recordingFinalizedPoller) FinalizedReportAt() time.Time {
	return time.Unix(0, p.reportAt.Load())
}

func (p *recordingFinalizedPoller) RefreshFinalized(ctx context.Context, maxAge time.Duration) bool {
	if p.onPoll != nil {
		return p.onPoll(ctx, p, maxAge)
	}
	return true
}

func TestNetwork_PreferUpstreams_PreservesSelectionOrderForHeadReads(t *testing.T) {
	ctx := context.Background()
	logger := zerolog.Nop()
	mt := health.NewTracker(&logger, "test-prj", time.Minute)

	const tip = int64(1000)
	slowFirst := common.NewFakeUpstream("policy-first", common.WithEvmStatePoller(common.NewFakeEvmStatePoller(tip, tip-16)))
	fastSecond := common.NewFakeUpstream("policy-second", common.WithEvmStatePoller(common.NewFakeEvmStatePoller(tip, tip-16)))
	laggingFirst := common.NewFakeUpstream("lagging-first", common.WithEvmStatePoller(common.NewFakeEvmStatePoller(tip-5, tip-20)))

	// Make policy-second dramatically faster on eth_getBlockByNumber than policy-first.
	for range 20 {
		mt.RecordUpstreamDuration(slowFirst, headFamilyMethod, 40*time.Millisecond, true, "none", common.DataFinalityStateAll, "n/a")
		mt.RecordUpstreamDuration(fastSecond, headFamilyMethod, 2*time.Millisecond, true, "none", common.DataFinalityStateAll, "n/a")
		mt.RecordUpstreamDuration(laggingFirst, headFamilyMethod, 40*time.Millisecond, true, "none", common.DataFinalityStateAll, "n/a")
	}

	nw := &Network{
		networkId:      "evm:123",
		projectId:      "test-prj",
		logger:         &logger,
		cfg:            &common.NetworkConfig{Architecture: common.ArchitectureEvm, Evm: &common.EvmNetworkConfig{ChainId: 123}},
		metricsTracker: mt,
	}
	nw.servedTipAll.head.Store(&common.EvmHead{Latest: tip, Finalized: tip - 16, Firm: tip - 2, Leader: fastSecond})

	t.Run("numbered tip read keeps selection order among holders", func(t *testing.T) {
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["0x3e8",false]}`))
		got := nw.preferUpstreams(ctx, req, "eth_getBlockByNumber", []common.Upstream{slowFirst, fastSecond}, tip, false)
		assert.Equal(t, []string{"policy-first", "policy-second"}, ids(got))
	})

	t.Run("latest tag read keeps selection order among holders", func(t *testing.T) {
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["latest",false]}`))
		got := nw.preferUpstreams(ctx, req, "eth_getBlockByNumber", []common.Upstream{slowFirst, fastSecond}, tip, true)
		assert.Equal(t, []string{"policy-first", "policy-second"}, ids(got))
	})

	t.Run("tip receipts read keeps selection order among holders", func(t *testing.T) {
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockReceipts","params":["0x3e8"]}`))
		got := nw.preferUpstreams(ctx, req, "eth_getBlockReceipts", []common.Upstream{slowFirst, fastSecond}, tip, false)
		assert.Equal(t, []string{"policy-first", "policy-second"}, ids(got))
	})

	t.Run("lagging policy-first still moves behind tip holder", func(t *testing.T) {
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["0x3e8",false]}`))
		got := nw.preferUpstreams(ctx, req, "eth_getBlockByNumber", []common.Upstream{laggingFirst, fastSecond}, tip, false)
		assert.Equal(t, []string{"policy-second", "lagging-first"}, ids(got))
	})
}

func TestNetwork_BandOrderAndBandHolders_PreserveSelectionOrder(t *testing.T) {
	ctx := context.Background()
	logger := zerolog.Nop()
	mt := health.NewTracker(&logger, "test-prj", time.Minute)

	const block = int64(1001)
	slowFirst := common.NewFakeUpstream("policy-first", common.WithEvmStatePoller(common.NewFakeEvmStatePoller(block, 980)))
	fastSecond := common.NewFakeUpstream("policy-second", common.WithEvmStatePoller(common.NewFakeEvmStatePoller(block, 980)))
	for range 20 {
		mt.RecordUpstreamDuration(slowFirst, headFamilyMethod, 40*time.Millisecond, true, "none", common.DataFinalityStateAll, "n/a")
		mt.RecordUpstreamDuration(fastSecond, headFamilyMethod, 2*time.Millisecond, true, "none", common.DataFinalityStateAll, "n/a")
	}

	nw := &Network{
		networkId:      "evm:123",
		projectId:      "test-prj",
		logger:         &logger,
		cfg:            &common.NetworkConfig{Architecture: common.ArchitectureEvm, Evm: &common.EvmNetworkConfig{ChainId: 123}},
		metricsTracker: mt,
	}
	nw.servedTipAll.head.Store(&common.EvmHead{Latest: 1000, Finalized: 980})

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["0x3e9",false]}`))
	req.SetUpstreams([]common.Upstream{slowFirst, fastSecond})

	ordered := nw.bandOrder(req, []common.Upstream{slowFirst, fastSecond}, block, 1000, 0)
	assert.Equal(t, []string{"policy-first", "policy-second"}, ids(ordered))

	next := nw.bandHolders(ctx, req, map[string]struct{}{}, block)
	require.NotNil(t, next)
	u1, err := next()
	require.NoError(t, err)
	assert.Equal(t, "policy-first", u1.Id())
	u2, err := next()
	require.NoError(t, err)
	assert.Equal(t, "policy-second", u2.Id())
}

func TestNetwork_PollFinalized_StepRoundFollowsSelectionOrder(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logger := zerolog.Nop()

	newStepNetwork := func(t *testing.T, ups []common.Upstream, order []string, prevFinalized int64) *Network {
		t.Helper()
		mt := health.NewTracker(&logger, "test-prj", time.Minute)
		eng := policy.NewEngine(ctx, &logger, "test-prj", mt, stdlib.Install, nil)
		t.Cleanup(eng.Stop)
		pcfg := &common.SelectionPolicyConfig{}
		require.NoError(t, pcfg.SetDefaults())
		require.NoError(t, eng.RegisterNetwork("evm:123", "", func() []common.Upstream { return ups }, pcfg))
		policy.OverrideOrderForTest(eng, "evm:123", order...)
		nw := &Network{
			networkId:      "evm:123",
			projectId:      "test-prj",
			logger:         &logger,
			cfg:            &common.NetworkConfig{Architecture: common.ArchitectureEvm, Evm: &common.EvmNetworkConfig{ChainId: 123}},
			metricsTracker: mt,
			policyEngine:   eng,
		}
		nw.servedTipAll.head.Store(&common.EvmHead{Latest: 520, Finalized: prevFinalized})
		return nw
	}

	t.Run("responsive policy-first voter satisfies step without spilling to faster backup", func(t *testing.T) {
		const step = int64(500)
		past := time.Now().Add(-time.Second)

		var primaryPolls, fastPolls atomic.Int32
		leadPoller := newRecordingFinalizedPoller(520, step, time.Now(), nil)
		primaryPoller := newRecordingFinalizedPoller(520, step-1, past, func(rctx context.Context, p *recordingFinalizedPoller, _ time.Duration) bool {
			primaryPolls.Add(1)
			select {
			case <-time.After(15 * time.Millisecond):
				p.finalized.Store(step)
				p.reportAt.Store(time.Now().UnixNano())
			case <-rctx.Done():
			}
			return true
		})
		fastPoller := newRecordingFinalizedPoller(520, step-1, past, func(_ context.Context, p *recordingFinalizedPoller, _ time.Duration) bool {
			fastPolls.Add(1)
			p.finalized.Store(step)
			p.reportAt.Store(time.Now().UnixNano())
			return true
		})

		lead := common.NewFakeUpstream("voter-lead", common.WithEvmStatePoller(leadPoller))
		primary := common.NewFakeUpstream("voter-policy-first", common.WithEvmStatePoller(primaryPoller))
		fast := common.NewFakeUpstream("voter-policy-second", common.WithEvmStatePoller(fastPoller))

		nw := newStepNetwork(t, []common.Upstream{lead, primary, fast}, []string{"voter-lead", "voter-policy-first", "voter-policy-second"}, step-1)
		s := nw.voters(tipScope{}, voterQuery{kind: numberVote})
		require.Equal(t, 3, s.count())

		nw.pollFinalized(ctx, "", s, common.ServedTipQuorum(2), time.Second, 0, step)
		assert.Equal(t, int32(1), primaryPolls.Load(), "stepRound must poll policy-first voter")
		assert.Equal(t, int32(0), fastPolls.Load(), "stepRound must not spill to faster backup while policy-first responds within hedge delay")
		assert.Equal(t, step, nw.servedTipAll.published().Finalized, "lane must publish the confirmed finalized step")
	})

	t.Run("failing or stale policy-first voter returning true falls through when step is live", func(t *testing.T) {
		const step = int64(500)
		past := time.Now().Add(-time.Second)

		var primaryPolls, fastPolls atomic.Int32
		leadPoller := newRecordingFinalizedPoller(520, step, time.Now(), nil)
		// Models production RefreshFinalized returning true after UpdateIfStale
		// even when the upstream failed or remained below step.
		primaryPoller := newRecordingFinalizedPoller(520, step-1, past, func(_ context.Context, _ *recordingFinalizedPoller, _ time.Duration) bool {
			primaryPolls.Add(1)
			return true
		})
		fastPoller := newRecordingFinalizedPoller(520, step-1, past, func(_ context.Context, p *recordingFinalizedPoller, _ time.Duration) bool {
			fastPolls.Add(1)
			p.finalized.Store(step)
			p.reportAt.Store(time.Now().UnixNano())
			return true
		})

		lead := common.NewFakeUpstream("voter-lead", common.WithEvmStatePoller(leadPoller))
		primary := common.NewFakeUpstream("voter-policy-first", common.WithEvmStatePoller(primaryPoller))
		fast := common.NewFakeUpstream("voter-policy-second", common.WithEvmStatePoller(fastPoller))

		nw := newStepNetwork(t, []common.Upstream{lead, primary, fast}, []string{"voter-lead", "voter-policy-first", "voter-policy-second"}, step-1)
		s := nw.voters(tipScope{}, voterQuery{kind: numberVote})
		require.Equal(t, 3, s.count())

		nw.pollFinalized(ctx, "", s, common.ServedTipQuorum(2), time.Second, 0, step)
		assert.Equal(t, int32(1), primaryPolls.Load())
		assert.Equal(t, int32(1), fastPolls.Load(), "stepRound must fall through when policy-first returns true without reaching step")
		assert.Equal(t, step, nw.servedTipAll.published().Finalized, "lane must publish finalized step via fallback voter")
	})

	t.Run("slow policy-first voter on a due quorum-2 step hedges and publishes within freshness budget", func(t *testing.T) {
		const step = int64(500)
		const w = 400 * time.Millisecond
		past := time.Now().Add(-time.Second)

		var slowPolls, fast1Polls, fast2Polls atomic.Int32
		slowPrimaryPoller := newRecordingFinalizedPoller(520, step-1, past, func(rctx context.Context, p *recordingFinalizedPoller, _ time.Duration) bool {
			slowPolls.Add(1)
			// Takes 1s (> W), unblocking immediately when waiter ctx is cancelled
			// (matching counterInt64.UpdateIfStale).
			select {
			case <-time.After(time.Second):
				p.finalized.Store(step)
				p.reportAt.Store(time.Now().UnixNano())
			case <-rctx.Done():
			}
			return true
		})
		fast1Poller := newRecordingFinalizedPoller(520, step-1, past, func(rctx context.Context, p *recordingFinalizedPoller, _ time.Duration) bool {
			fast1Polls.Add(1)
			select {
			case <-time.After(15 * time.Millisecond):
				p.finalized.Store(step)
				p.reportAt.Store(time.Now().UnixNano())
			case <-rctx.Done():
			}
			return true
		})
		fast2Poller := newRecordingFinalizedPoller(520, step-1, past, func(rctx context.Context, p *recordingFinalizedPoller, _ time.Duration) bool {
			fast2Polls.Add(1)
			select {
			case <-time.After(15 * time.Millisecond):
				p.finalized.Store(step)
				p.reportAt.Store(time.Now().UnixNano())
			case <-rctx.Done():
			}
			return true
		})

		slowPrimary := common.NewFakeUpstream("voter-slow-primary", common.WithEvmStatePoller(slowPrimaryPoller))
		fast1 := common.NewFakeUpstream("voter-fast-1", common.WithEvmStatePoller(fast1Poller))
		fast2 := common.NewFakeUpstream("voter-fast-2", common.WithEvmStatePoller(fast2Poller))

		nw := newStepNetwork(t, []common.Upstream{slowPrimary, fast1, fast2}, []string{"voter-slow-primary", "voter-fast-1", "voter-fast-2"}, step-1)
		s := nw.voters(tipScope{}, voterQuery{kind: numberVote})
		require.Equal(t, 3, s.count())

		start := time.Now()
		nw.pollFinalized(ctx, "", s, common.ServedTipQuorum(2), w, 0, step)
		elapsed := time.Since(start)

		assert.Equal(t, int32(1), slowPolls.Load(), "initial slots still try policy-first voter")
		assert.Equal(t, int32(1), fast1Polls.Load())
		assert.Equal(t, int32(1), fast2Polls.Load(), "bounded hedge must poll next eligible voter when policy-first stalls")
		assert.Equal(t, step, nw.servedTipAll.published().Finalized, "lane must publish finalized quorum from fast voters")
		assert.Less(t, elapsed, w, "finalized quorum must publish within W rather than waiting for 1s slow primary (elapsed=%s)", elapsed)
	})

	t.Run("responsive stale primaries on a due quorum-2 step probe ready backups and publish step", func(t *testing.T) {
		const step = int64(500)
		past := time.Now().Add(-time.Second)

		var stale1Polls, stale2Polls, ready1Polls, ready2Polls atomic.Int32
		stale1 := newRecordingFinalizedPoller(520, step-1, past, func(_ context.Context, _ *recordingFinalizedPoller, _ time.Duration) bool {
			stale1Polls.Add(1)
			return true
		})
		stale2 := newRecordingFinalizedPoller(520, step-1, past, func(_ context.Context, _ *recordingFinalizedPoller, _ time.Duration) bool {
			stale2Polls.Add(1)
			return true
		})
		ready1 := newRecordingFinalizedPoller(520, step-1, past, func(_ context.Context, p *recordingFinalizedPoller, _ time.Duration) bool {
			ready1Polls.Add(1)
			p.finalized.Store(step)
			p.reportAt.Store(time.Now().UnixNano())
			return true
		})
		ready2 := newRecordingFinalizedPoller(520, step-1, past, func(_ context.Context, p *recordingFinalizedPoller, _ time.Duration) bool {
			ready2Polls.Add(1)
			p.finalized.Store(step)
			p.reportAt.Store(time.Now().UnixNano())
			return true
		})

		u1 := common.NewFakeUpstream("voter-stale-1", common.WithEvmStatePoller(stale1))
		u2 := common.NewFakeUpstream("voter-stale-2", common.WithEvmStatePoller(stale2))
		u3 := common.NewFakeUpstream("voter-ready-1", common.WithEvmStatePoller(ready1))
		u4 := common.NewFakeUpstream("voter-ready-2", common.WithEvmStatePoller(ready2))

		nw := newStepNetwork(t, []common.Upstream{u1, u2, u3, u4}, []string{"voter-stale-1", "voter-stale-2", "voter-ready-1", "voter-ready-2"}, step-1)
		s := nw.voters(tipScope{}, voterQuery{kind: numberVote})
		require.Equal(t, 4, s.count())

		nw.pollFinalized(ctx, "", s, common.ServedTipQuorum(2), time.Second, 0, step)
		assert.Equal(t, int32(1), stale1Polls.Load())
		assert.Equal(t, int32(1), stale2Polls.Load())
		assert.Equal(t, int32(1), ready1Polls.Load(), "bounded backup probe must check ready backup after stale primaries")
		assert.Equal(t, int32(1), ready2Polls.Load(), "bounded backup probe must confirm quorum on second ready backup")
		assert.Equal(t, step, nw.servedTipAll.published().Finalized, "lane must publish finalized step confirmed by ready backups")
	})

	t.Run("early due step with all voters below step bounds backup probing to one lacks wave", func(t *testing.T) {
		const step = int64(500)
		past := time.Now().Add(-time.Second)

		var polls [6]atomic.Int32
		ups := make([]common.Upstream, 6)
		order := make([]string, 6)
		for i := range ups {
			idx := i
			id := "voter-" + string(rune('a'+i))
			order[i] = id
			p := newRecordingFinalizedPoller(520, step-1, past, func(_ context.Context, _ *recordingFinalizedPoller, _ time.Duration) bool {
				polls[idx].Add(1)
				return true
			})
			ups[i] = common.NewFakeUpstream(id, common.WithEvmStatePoller(p))
		}

		nw := newStepNetwork(t, ups, order, step-1)
		s := nw.voters(tipScope{}, voterQuery{kind: numberVote})
		require.Equal(t, 6, s.count())

		nw.pollFinalized(ctx, "", s, common.ServedTipQuorum(2), time.Second, 0, step)
		assert.Equal(t, int32(1), polls[0].Load())
		assert.Equal(t, int32(1), polls[1].Load())
		assert.Equal(t, int32(1), polls[2].Load(), "bounded backup wave probes first lacks backups")
		assert.Equal(t, int32(1), polls[3].Load(), "bounded backup wave probes second lacks backup")
		assert.Equal(t, int32(0), polls[4].Load(), "voters beyond the bounded backup wave must stay unpolled on an early due step")
		assert.Equal(t, int32(0), polls[5].Load(), "voters beyond the bounded backup wave must stay unpolled on an early due step")
		assert.Equal(t, step-1, nw.servedTipAll.published().Finalized)
	})
}
