package erpc

import (
	"context"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/health"
	"github.com/erpc/erpc/util"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func init() {
	util.ConfigureTestLogger()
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
