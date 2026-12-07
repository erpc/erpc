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
	reportAt time.Time
	onPoll   func(ctx context.Context, maxAge time.Duration) bool
}

func (p *recordingFinalizedPoller) FinalizedReportAt() time.Time {
	return p.reportAt
}

func (p *recordingFinalizedPoller) RefreshFinalized(ctx context.Context, maxAge time.Duration) bool {
	if p.onPoll != nil {
		return p.onPoll(ctx, maxAge)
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
	mt := health.NewTracker(&logger, "test-prj", time.Minute)

	const step = int64(500)
	past := time.Now().Add(-time.Second)

	var slowPolls, fastPolls atomic.Int32
	var slowFails atomic.Bool
	leadPoller := &recordingFinalizedPoller{
		EvmStatePoller: common.NewFakeEvmStatePoller(520, step),
		reportAt:       time.Now(),
	}
	slowPoller := &recordingFinalizedPoller{
		EvmStatePoller: common.NewFakeEvmStatePoller(520, step-1),
		reportAt:       past,
		onPoll: func(_ context.Context, _ time.Duration) bool {
			slowPolls.Add(1)
			time.Sleep(15 * time.Millisecond)
			return !slowFails.Load()
		},
	}
	fastPoller := &recordingFinalizedPoller{
		EvmStatePoller: common.NewFakeEvmStatePoller(520, step-1),
		reportAt:       past,
		onPoll: func(_ context.Context, _ time.Duration) bool {
			fastPolls.Add(1)
			return true
		},
	}

	lead := common.NewFakeUpstream("voter-lead", common.WithEvmStatePoller(leadPoller))
	slowFirst := common.NewFakeUpstream("voter-policy-first", common.WithEvmStatePoller(slowPoller))
	fastSecond := common.NewFakeUpstream("voter-policy-second", common.WithEvmStatePoller(fastPoller))

	ups := []common.Upstream{lead, slowFirst, fastSecond}
	eng := policy.NewEngine(ctx, &logger, "test-prj", mt, stdlib.Install, nil)
	defer eng.Stop()
	pcfg := &common.SelectionPolicyConfig{}
	require.NoError(t, pcfg.SetDefaults())
	require.NoError(t, eng.RegisterNetwork("evm:123", "", func() []common.Upstream { return ups }, pcfg))
	policy.OverrideOrderForTest(eng, "evm:123", "voter-lead", "voter-policy-first", "voter-policy-second")

	nw := &Network{
		networkId:      "evm:123",
		projectId:      "test-prj",
		logger:         &logger,
		cfg:            &common.NetworkConfig{Architecture: common.ArchitectureEvm, Evm: &common.EvmNetworkConfig{ChainId: 123}},
		metricsTracker: mt,
		policyEngine:   eng,
	}
	nw.servedTipAll.head.Store(&common.EvmHead{Latest: 520, Finalized: step - 1})

	s := nw.voters(tipScope{}, voterQuery{kind: numberVote})
	require.Equal(t, 3, s.count())

	// Warmup at quorum 3 polls both voter-policy-first (15ms) and
	// voter-policy-second (<1ms). Even after voter-policy-second measures
	// much lower finalized RTT, a quorum-2 stepRound must still poll
	// voter-policy-first ahead of voter-policy-second.
	nw.pollFinalized(ctx, "", s, common.ServedTipQuorum(3), time.Second, 0, step)
	assert.Equal(t, int32(1), slowPolls.Load())
	assert.Equal(t, int32(1), fastPolls.Load())

	// Quorum 2: voter-lead is already at step=500, so stepRound lacks 1 voter.
	// Selection order puts voter-policy-first ahead of faster voter-policy-second.
	nw.pollFinalized(ctx, "", s, common.ServedTipQuorum(2), time.Second, 0, step)
	assert.Equal(t, int32(2), slowPolls.Load(), "stepRound must poll policy-first voter")
	assert.Equal(t, int32(1), fastPolls.Load(), "stepRound must not jump ahead to faster policy-second voter")

	// When the policy-first voter fails to refresh, stepRound falls through to the next voter.
	slowFails.Store(true)
	nw.pollFinalized(ctx, "", s, common.ServedTipQuorum(2), time.Second, 0, step)
	assert.Equal(t, int32(3), slowPolls.Load())
	assert.Equal(t, int32(2), fastPolls.Load(), "stepRound falls through to next voter when policy-first does not poll")
}
