package health

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/telemetry"
	"github.com/prometheus/client_golang/prometheus"
	promUtil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTracker(t *testing.T) {
	projectID := "test-project"
	windowSize := 2000 * time.Millisecond

	telemetry.SetHistogramBuckets("0.05,0.5,5,30")

	t.Run("BasicMetricsCollection", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, projectID, windowSize)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		tracker.Bootstrap(ctx)

		ups1 := common.NewFakeUpstream("a")
		ups2 := common.NewFakeUpstream("b")

		// Simulate requests
		simulateRequestMetrics(tracker, ups1, "method1", 100, 10)
		simulateRequestMetrics(tracker, ups2, "method1", 50, 5)

		metrics1 := tracker.GetUpstreamMethodMetrics(ups1, "method1", common.DataFinalityStateAll)
		metrics2 := tracker.GetUpstreamMethodMetrics(ups2, "method1", common.DataFinalityStateAll)

		assert.Equal(t, int64(100), metrics1.RequestsTotal.Load())
		assert.Equal(t, int64(10), metrics1.ErrorsTotal.Load())

		assert.Equal(t, int64(50), metrics2.RequestsTotal.Load())
		assert.Equal(t, int64(5), metrics2.ErrorsTotal.Load())
	})

	t.Run("MetricsOverTime", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, projectID, windowSize)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		tracker.Bootstrap(ctx)

		ups := common.NewFakeUpstream("a")

		// First window
		simulateRequestMetrics(tracker, ups, "method1", 100, 10)

		metrics1 := tracker.GetUpstreamMethodMetrics(ups, "method1", common.DataFinalityStateAll)
		assert.Equal(t, int64(100), metrics1.RequestsTotal.Load())
		assert.Equal(t, int64(10), metrics1.ErrorsTotal.Load())

		time.Sleep(windowSize + 10*time.Millisecond)

		// Second window
		simulateRequestMetrics(tracker, ups, "method1", 50, 5)

		metrics2 := tracker.GetUpstreamMethodMetrics(ups, "method1", common.DataFinalityStateAll)
		assert.Equal(t, int64(50), metrics2.RequestsTotal.Load())
		assert.Equal(t, int64(5), metrics2.ErrorsTotal.Load())
	})

	t.Run("RateLimitingMetrics", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, projectID, windowSize)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		tracker.Bootstrap(ctx)

		ups := common.NewFakeUpstream("a")

		simulateRateLimitedRequestMetrics(tracker, ups, "method1", 100, 10)

		metrics := tracker.GetUpstreamMethodMetrics(ups, "method1", common.DataFinalityStateAll)
		assert.Equal(t, int64(100), metrics.RequestsTotal.Load())
		assert.Equal(t, int64(10), metrics.RemoteRateLimitedTotal.Load())
	})

	t.Run("LatencyMetrics", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, projectID, windowSize)
		resetMetrics()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		tracker.Bootstrap(ctx)

		ups := common.NewFakeUpstream("a")

		simulateRequestMetricsWithLatency(tracker, ups, "method1", 10, 0.05)

		metrics := tracker.GetUpstreamMethodMetrics(ups, "method1", common.DataFinalityStateAll)
		assert.GreaterOrEqual(t, metrics.ResponseQuantiles.GetQuantile(0.90).Seconds(), 0.04)
		assert.LessOrEqual(t, metrics.ResponseQuantiles.GetQuantile(0.90).Seconds(), 0.06)
	})

	t.Run("MultipleUpstreamsComparison", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, projectID, windowSize)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		tracker.Bootstrap(ctx)

		ups1 := common.NewFakeUpstream("a")
		ups2 := common.NewFakeUpstream("b")
		ups3 := common.NewFakeUpstream("c")

		simulateRequestMetrics(tracker, ups1, "method1", 100, 10)
		simulateRequestMetrics(tracker, ups2, "method1", 80, 5)
		simulateRequestMetrics(tracker, ups3, "method1", 120, 15)

		metrics1 := tracker.GetUpstreamMethodMetrics(ups1, "method1", common.DataFinalityStateAll)
		metrics2 := tracker.GetUpstreamMethodMetrics(ups2, "method1", common.DataFinalityStateAll)
		metrics3 := tracker.GetUpstreamMethodMetrics(ups3, "method1", common.DataFinalityStateAll)

		// Check if metrics are collected correctly
		assert.Equal(t, int64(100), metrics1.RequestsTotal.Load())
		assert.Equal(t, int64(80), metrics2.RequestsTotal.Load())
		assert.Equal(t, int64(120), metrics3.RequestsTotal.Load())

		// Check if error rates are calculated correctly
		errorRate1 := float64(metrics1.ErrorsTotal.Load()) / float64(metrics1.RequestsTotal.Load())
		errorRate2 := float64(metrics2.ErrorsTotal.Load()) / float64(metrics2.RequestsTotal.Load())
		errorRate3 := float64(metrics3.ErrorsTotal.Load()) / float64(metrics3.RequestsTotal.Load())

		assert.True(t, errorRate2 < errorRate1 && errorRate1 < errorRate3, "Error rates should be ordered: ups2 < ups1 < ups3")
	})

	t.Run("ResetMetrics", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, projectID, windowSize)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		tracker.Bootstrap(ctx)

		ups := common.NewFakeUpstream("a")

		simulateRequestMetrics(tracker, ups, "method1", 100, 10)

		metricsBefore := tracker.GetUpstreamMethodMetrics(ups, "method1", common.DataFinalityStateAll)
		assert.Equal(t, int64(100), metricsBefore.RequestsTotal.Load())
		assert.Equal(t, int64(10), metricsBefore.ErrorsTotal.Load())
		assert.Equal(t, int64(0), metricsBefore.RemoteRateLimitedTotal.Load())

		time.Sleep(windowSize + 10*time.Millisecond)

		metricsAfter := tracker.GetUpstreamMethodMetrics(ups, "method1", common.DataFinalityStateAll)
		assert.Equal(t, int64(0), metricsAfter.RequestsTotal.Load())
		assert.Equal(t, int64(0), metricsAfter.ErrorsTotal.Load())
		assert.Equal(t, int64(0), metricsAfter.RemoteRateLimitedTotal.Load())
	})

	t.Run("DifferentMethods", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, projectID, windowSize)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		tracker.Bootstrap(ctx)

		ups := common.NewFakeUpstream("a")

		simulateRequestMetrics(tracker, ups, "method1", 100, 10)
		simulateRequestMetrics(tracker, ups, "method2", 50, 5)

		metrics1 := tracker.GetUpstreamMethodMetrics(ups, "method1", common.DataFinalityStateAll)
		metrics2 := tracker.GetUpstreamMethodMetrics(ups, "method2", common.DataFinalityStateAll)

		assert.Equal(t, int64(100), metrics1.RequestsTotal.Load())
		assert.Equal(t, int64(50), metrics2.RequestsTotal.Load())
	})

	t.Run("LongTermMetrics", func(t *testing.T) {
		longWindowSize := 500 * time.Millisecond
		tracker := NewTracker(&log.Logger, projectID, longWindowSize)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		tracker.Bootstrap(ctx)

		ups := common.NewFakeUpstream("a")

		for i := 0; i < 5; i++ {
			simulateRequestMetrics(tracker, ups, "method1", 20, 2)
			time.Sleep(50 * time.Millisecond)
		}

		metrics := tracker.GetUpstreamMethodMetrics(ups, "method1", common.DataFinalityStateAll)
		assert.Equal(t, int64(100), metrics.RequestsTotal.Load())
		assert.Equal(t, int64(10), metrics.ErrorsTotal.Load())
	})

	t.Run("LongTermMetricsReset", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, projectID, windowSize)
		resetMetrics()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		tracker.Bootstrap(ctx)

		ups := common.NewFakeUpstream("a")

		for i := 0; i < 5; i++ {
			simulateRequestMetrics(tracker, ups, "method1", 20, 2)

			metrics := tracker.GetUpstreamMethodMetrics(ups, "method1", common.DataFinalityStateAll)
			assert.Equal(t, int64(20), metrics.RequestsTotal.Load())
			assert.Equal(t, int64(2), metrics.ErrorsTotal.Load())

			time.Sleep(windowSize + 10*time.Millisecond)
		}
	})

	t.Run("MultipleMethodsRequestsIncreaseNetworkOverall", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, projectID, windowSize)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		tracker.Bootstrap(ctx)

		ups := common.NewFakeUpstream("a")
		simulateRequestMetrics(tracker, ups, "method1", 100, 10)
		simulateRequestMetrics(tracker, ups, "method2", 50, 5)

		metrics1 := tracker.GetUpstreamMethodMetrics(ups, "*", common.DataFinalityStateAll)

		assert.Equal(t, int64(150), metrics1.RequestsTotal.Load())
	})

	t.Run("MultipleMethodsRequestsIncreaseUpstreamOverall", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, projectID, windowSize)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		tracker.Bootstrap(ctx)

		ups := common.NewFakeUpstream("a")
		simulateRequestMetrics(tracker, ups, "method1", 100, 10)
		simulateRequestMetrics(tracker, ups, "method2", 50, 5)

		metrics1 := tracker.GetUpstreamMethodMetrics(ups, "*", common.DataFinalityStateAll)

		assert.Equal(t, int64(150), metrics1.RequestsTotal.Load())
	})

	t.Run("LatencyCorrectP90AcrossMethods", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, projectID, windowSize)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		tracker.Bootstrap(ctx)

		ups := common.NewFakeUpstream("a")
		simulateRequestMetricsWithLatency(tracker, ups, "method1", 10, 0.06)
		simulateRequestMetricsWithLatency(tracker, ups, "method2", 90, 0.02)

		metrics1 := tracker.GetUpstreamMethodMetrics(ups, "*", common.DataFinalityStateAll)
		qt := metrics1.ResponseQuantiles.GetQuantile(0.90).Seconds()
		assert.GreaterOrEqual(t, qt, 0.02)
		assert.LessOrEqual(t, qt, 0.021)
	})

	t.Run("LatencyCorrectP90SingleMethod", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, projectID, windowSize)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		tracker.Bootstrap(ctx)

		ups := common.NewFakeUpstream("a")
		simulateRequestMetricsWithLatency(tracker, ups, "method1", 10, 0.06)
		simulateRequestMetricsWithLatency(tracker, ups, "method1", 90, 0.02)

		metrics1 := tracker.GetUpstreamMethodMetrics(ups, "method1", common.DataFinalityStateAll)
		assert.GreaterOrEqual(t, metrics1.ResponseQuantiles.GetQuantile(0.90).Seconds(), 0.02)
		assert.LessOrEqual(t, metrics1.ResponseQuantiles.GetQuantile(0.90).Seconds(), 0.03)
	})
}

func simulateRequestMetrics(tracker *Tracker, upstream common.Upstream, method string, total, errors int) {
	for i := 0; i < total; i++ {
		tracker.RecordUpstreamRequest(upstream, method, common.DataFinalityStateUnknown)
		if i < errors {
			tracker.RecordUpstreamFailure(upstream, method, common.DataFinalityStateUnknown, fmt.Errorf("test problem"))
		}
	}
}

func simulateRateLimitedRequestMetrics(tracker *Tracker, upstream common.Upstream, method string, total, remoteLimited int) {
	for i := 0; i < total; i++ {
		tracker.RecordUpstreamRequest(upstream, method, common.DataFinalityStateUnknown)
		if i < remoteLimited {
			tracker.RecordUpstreamRemoteRateLimited(context.Background(), upstream, method, nil)
		}
	}
}

func simulateRequestMetricsWithLatency(tracker *Tracker, upstream common.Upstream, method string, total int, latency float64) {
	wg := sync.WaitGroup{}
	for i := 0; i < total; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tracker.RecordUpstreamRequest(upstream, method, common.DataFinalityStateUnknown)
			tracker.RecordUpstreamDuration(upstream, method, time.Duration(latency*float64(time.Second)), true, "none", common.DataFinalityStateUnknown, "n/a")
		}()
	}
	wg.Wait()
}

func resetMetrics() {
	if telemetry.MetricUpstreamRequestTotal != nil {
		telemetry.MetricUpstreamRequestTotal.Reset()
	}
	if telemetry.MetricUpstreamRequestDuration != nil {
		telemetry.MetricUpstreamRequestDuration.Reset()
	}
	if telemetry.MetricUpstreamErrorTotal != nil {
		telemetry.MetricUpstreamErrorTotal.Reset()
	}
	if telemetry.MetricRateLimitsTotal != nil {
		telemetry.MetricRateLimitsTotal.Reset()
	}
}

func TestBlockHeadLagPersistsAcrossResets(t *testing.T) {
	projectID := "test-project"
	windowSize := 100 * time.Millisecond // Short window for faster testing

	tracker := NewTracker(&log.Logger, projectID, windowSize)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tracker.Bootstrap(ctx)

	ups1 := common.NewFakeUpstream("upstream1")
	ups2 := common.NewFakeUpstream("upstream2")
	ups3 := common.NewFakeUpstream("upstream3")

	// First, ensure TrackedMetrics exist by recording some requests
	tracker.RecordUpstreamRequest(ups1, "method1", common.DataFinalityStateUnknown)
	tracker.RecordUpstreamRequest(ups2, "method1", common.DataFinalityStateUnknown)
	tracker.RecordUpstreamRequest(ups3, "method1", common.DataFinalityStateUnknown)
	tracker.RecordUpstreamFailure(ups1, "method1", common.DataFinalityStateUnknown, fmt.Errorf("test error"))

	// Now set different block numbers to create lag. The network head is the
	// second-highest reporter, so ups3 corroborates ups1's head.
	tracker.SetLatestBlockNumber(ups1, 1000, 0) // ups1 is at block 1000
	tracker.SetLatestBlockNumber(ups3, 1000, 0)
	tracker.SetLatestBlockNumber(ups2, 990, 0) // ups2 is behind by 10 blocks

	// Get initial metrics AFTER setting block numbers
	metrics1Before := tracker.GetUpstreamMethodMetrics(ups1, "method1", common.DataFinalityStateAll)
	metrics2Before := tracker.GetUpstreamMethodMetrics(ups2, "method1", common.DataFinalityStateAll)

	// Debug: Print actual lag values
	t.Logf("Before reset - ups1 lag: %d, ups2 lag: %d",
		metrics1Before.BlockHeadLag.Load(),
		metrics2Before.BlockHeadLag.Load())

	// Verify initial state
	assert.Equal(t, int64(0), metrics1Before.BlockHeadLag.Load())  // ups1 is at network head
	assert.Equal(t, int64(10), metrics2Before.BlockHeadLag.Load()) // ups2 is 10 blocks behind
	assert.Equal(t, int64(1), metrics1Before.RequestsTotal.Load())
	assert.Equal(t, int64(1), metrics1Before.ErrorsTotal.Load())

	// Wait for reset cycle
	time.Sleep(windowSize + 50*time.Millisecond)

	// Get metrics after reset
	metrics1After := tracker.GetUpstreamMethodMetrics(ups1, "method1", common.DataFinalityStateAll)
	metrics2After := tracker.GetUpstreamMethodMetrics(ups2, "method1", common.DataFinalityStateAll)

	// Debug: Print actual lag values after reset
	t.Logf("After reset - ups1 lag: %d, ups2 lag: %d",
		metrics1After.BlockHeadLag.Load(),
		metrics2After.BlockHeadLag.Load())

	// Verify cumulative metrics were reset
	assert.Equal(t, int64(0), metrics1After.RequestsTotal.Load())
	assert.Equal(t, int64(0), metrics1After.ErrorsTotal.Load())
	assert.Equal(t, int64(0), metrics2After.RequestsTotal.Load())

	// Verify block head lag persisted (the key fix)
	assert.Equal(t, int64(0), metrics1After.BlockHeadLag.Load(), "upstream1 should still be at network head")
	assert.Equal(t, int64(10), metrics2After.BlockHeadLag.Load(), "upstream2 should still be 10 blocks behind")

	// Test that block lag can still be updated after reset
	tracker.SetLatestBlockNumber(ups2, 1000, 0) // ups2 catches up
	metrics2Updated := tracker.GetUpstreamMethodMetrics(ups2, "method1", common.DataFinalityStateAll)
	assert.Equal(t, int64(0), metrics2Updated.BlockHeadLag.Load(), "upstream2 should now be caught up")
}

func TestFinalizationLagPersistsAcrossResets(t *testing.T) {
	projectID := "test-project"
	windowSize := 100 * time.Millisecond // Short window for faster testing

	tracker := NewTracker(&log.Logger, projectID, windowSize)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tracker.Bootstrap(ctx)

	ups1 := common.NewFakeUpstream("upstream1")
	ups2 := common.NewFakeUpstream("upstream2")
	ups3 := common.NewFakeUpstream("upstream3")

	// First, ensure TrackedMetrics exist by recording some requests
	tracker.RecordUpstreamRequest(ups1, "method1", common.DataFinalityStateUnknown)
	tracker.RecordUpstreamRequest(ups2, "method1", common.DataFinalityStateUnknown)
	tracker.RecordUpstreamRequest(ups3, "method1", common.DataFinalityStateUnknown)

	// Now set different finalized block numbers to create lag; ups3
	// corroborates ups1's finalized head.
	tracker.SetFinalizedBlockNumber(ups1, 900) // ups1 finalized at block 900
	tracker.SetFinalizedBlockNumber(ups3, 900)
	tracker.SetFinalizedBlockNumber(ups2, 880) // ups2 finalized at block 880 (behind by 20)

	// Get initial metrics
	metrics1Before := tracker.GetUpstreamMethodMetrics(ups1, "method1", common.DataFinalityStateAll)
	metrics2Before := tracker.GetUpstreamMethodMetrics(ups2, "method1", common.DataFinalityStateAll)

	// Verify initial state
	assert.Equal(t, int64(0), metrics1Before.FinalizationLag.Load())  // ups1 is at network finalization head
	assert.Equal(t, int64(20), metrics2Before.FinalizationLag.Load()) // ups2 is 20 blocks behind
	assert.Equal(t, int64(1), metrics1Before.RequestsTotal.Load())

	// Wait for reset cycle
	time.Sleep(windowSize + 50*time.Millisecond)

	// Get metrics after reset
	metrics1After := tracker.GetUpstreamMethodMetrics(ups1, "method1", common.DataFinalityStateAll)
	metrics2After := tracker.GetUpstreamMethodMetrics(ups2, "method1", common.DataFinalityStateAll)

	// Verify cumulative metrics were reset
	assert.Equal(t, int64(0), metrics1After.RequestsTotal.Load())
	assert.Equal(t, int64(0), metrics2After.RequestsTotal.Load())

	// Verify finalization lag persisted (the key fix)
	assert.Equal(t, int64(0), metrics1After.FinalizationLag.Load(), "upstream1 should still be at network finalization head")
	assert.Equal(t, int64(20), metrics2After.FinalizationLag.Load(), "upstream2 should still be 20 blocks behind in finalization")

	// Test that finalization lag can still be updated after reset
	tracker.SetFinalizedBlockNumber(ups2, 900) // ups2 catches up
	metrics2Updated := tracker.GetUpstreamMethodMetrics(ups2, "method1", common.DataFinalityStateAll)
	assert.Equal(t, int64(0), metrics2Updated.FinalizationLag.Load(), "upstream2 should now be caught up in finalization")
}

// feedHead brings the network of peers to head, one block every blockSecs.
func feedHead(tr *Tracker, head, blockSecs int64, peers ...common.Upstream) {
	for i := int64(3); i >= 0; i-- {
		for _, p := range peers {
			tr.SetLatestBlockNumber(p, head-i, 1_600_000_000+(head-i)*blockSecs)
		}
	}
}

func TestFinalizedPollerDebounceCreditsFinalizationLag(t *testing.T) {
	tracker := NewTracker(&log.Logger, "test-project", 5*time.Minute)
	start := time.Unix(1700000000, 0)
	var elapsed time.Duration
	tracker.SetClockForTest(func() time.Time { return start.Add(elapsed) })

	upsFastA := common.NewFakeUpstream("fast-a")
	upsFastB := common.NewFakeUpstream("fast-b")
	upsSlow := common.NewFakeUpstream("slow-fin")
	upsSlow.Config().Evm = &common.EvmUpstreamConfig{
		ChainId:                 123,
		StatePollerInterval:     common.Duration(10 * time.Second),
		FinalizedPollerDebounce: common.Duration(5 * time.Minute),
	}

	// All three report finalized 1000 at t=0, over 3h behind the head: the whole
	// debounce applies.
	feedHead(tracker, 2000, 12, upsFastA, upsFastB)
	tracker.SetFinalizedBlockNumber(upsFastA, 1000)
	tracker.SetFinalizedBlockNumber(upsFastB, 1000)
	tracker.SetFinalizedBlockNumber(upsSlow, 1000)

	// At t=2m (well past 10s StatePollerInterval, inside 5m FinalizedPollerDebounce),
	// fast peers advance network finalized to 1050. upsSlow keeps full credit: lag stays 0.
	elapsed = 2 * time.Minute
	tracker.SetFinalizedBlockNumber(upsFastA, 1050)
	tracker.SetFinalizedBlockNumber(upsFastB, 1050)
	assert.Equal(t, int64(0),
		tracker.GetUpstreamMethodMetrics(upsSlow, "*", common.DataFinalityStateAll).FinalizationLag.Load(),
		"finalizedPollerDebounce credits upstream within its debounce window")

	// At t=6m (past 5m FinalizedPollerDebounce + 10s tick boundary), fast peers advance to 1100.
	// Credit freezes at the last in-window grant (+50), so the 50 new blocks count as lag.
	elapsed = 6 * time.Minute
	tracker.SetFinalizedBlockNumber(upsFastA, 1100)
	tracker.SetFinalizedBlockNumber(upsFastB, 1100)
	assert.Equal(t, int64(50),
		tracker.GetUpstreamMethodMetrics(upsSlow, "*", common.DataFinalityStateAll).FinalizationLag.Load(),
		"once past finalizedPollerDebounce, missing reports count as finalization lag")

	t.Run("no credit past a fast chain's own finality delay", func(t *testing.T) {
		tr := NewTracker(&log.Logger, "test-project", 5*time.Minute)
		var dt time.Duration
		tr.SetClockForTest(func() time.Time { return start.Add(dt) })

		a := common.NewFakeUpstream("fast-fin-a")
		b := common.NewFakeUpstream("fast-fin-b")
		slow := common.NewFakeUpstream("fast-fin-slow")
		slow.Config().Evm = &common.EvmUpstreamConfig{
			ChainId:                 123,
			StatePollerInterval:     common.Duration(10 * time.Second),
			FinalizedPollerDebounce: common.Duration(5 * time.Minute),
		}

		feedHead(tr, 1002, 1, a, b)
		tr.SetFinalizedBlockNumber(a, 1000)
		tr.SetFinalizedBlockNumber(b, 1000)
		tr.SetFinalizedBlockNumber(slow, 1000)

		// 2m on, finality is still 2s behind the head and slow has not reported.
		dt = 2 * time.Minute
		feedHead(tr, 1122, 1, a, b)
		tr.SetFinalizedBlockNumber(a, 1120)
		tr.SetFinalizedBlockNumber(b, 1120)
		assert.Equal(t, int64(120),
			tr.GetUpstreamMethodMetrics(slow, "*", common.DataFinalityStateAll).FinalizationLag.Load(),
			"a 5m debounce does not hide a voter that stopped on a fast-finality chain")
	})

	// Non-multiple and equal debounce/interval cases: because the periodic ticker
	// runs independently of when the last attempt completed (or of an off-phase
	// demand refresh), credit must cover finalizedPollerDebounce + statePollerInterval.
	t.Run("equal debounce and interval credits across a skipped boundary tick", func(t *testing.T) {
		tr := NewTracker(&log.Logger, "test-project", 5*time.Minute)
		var dt time.Duration
		tr.SetClockForTest(func() time.Time { return start.Add(dt) })

		a := common.NewFakeUpstream("eq-a")
		b := common.NewFakeUpstream("eq-b")
		slow := common.NewFakeUpstream("eq-slow")
		slow.Config().Evm = &common.EvmUpstreamConfig{
			ChainId:                 123,
			StatePollerInterval:     common.Duration(30 * time.Second),
			FinalizedPollerDebounce: common.Duration(30 * time.Second),
		}

		feedHead(tr, 2000, 12, a, b)
		tr.SetFinalizedBlockNumber(a, 1000)
		tr.SetFinalizedBlockNumber(b, 1000)
		tr.SetFinalizedBlockNumber(slow, 1000)

		// First tick at +30s can arrive <30s after attempt completion and skip;
		// next eligible tick is at +60s, so lag stays 0 at +45s.
		dt = 45 * time.Second
		tr.SetFinalizedBlockNumber(a, 1040)
		tr.SetFinalizedBlockNumber(b, 1040)
		assert.Equal(t, int64(0),
			tr.GetUpstreamMethodMetrics(slow, "*", common.DataFinalityStateAll).FinalizationLag.Load(),
			"lag stays 0 while waiting for the next eligible tick past the 30s boundary")

		dt = 65 * time.Second
		tr.SetFinalizedBlockNumber(a, 1070)
		tr.SetFinalizedBlockNumber(b, 1070)
		assert.Equal(t, int64(30),
			tr.GetUpstreamMethodMetrics(slow, "*", common.DataFinalityStateAll).FinalizationLag.Load(),
			"past d+interval (60s), missing reports count as finalization lag")
	})

	t.Run("non-multiple debounce credits through next eligible poll tick", func(t *testing.T) {
		tr := NewTracker(&log.Logger, "test-project", 5*time.Minute)
		var dt time.Duration
		tr.SetClockForTest(func() time.Time { return start.Add(dt) })

		a := common.NewFakeUpstream("tick-a")
		b := common.NewFakeUpstream("tick-b")
		slow := common.NewFakeUpstream("tick-slow")
		slow.Config().Evm = &common.EvmUpstreamConfig{
			ChainId:                 123,
			StatePollerInterval:     common.Duration(30 * time.Second),
			FinalizedPollerDebounce: common.Duration(45 * time.Second),
		}

		feedHead(tr, 2000, 12, a, b)
		tr.SetFinalizedBlockNumber(a, 1000)
		tr.SetFinalizedBlockNumber(b, 1000)
		tr.SetFinalizedBlockNumber(slow, 1000)

		// Even after an off-phase demand refresh, d+interval (75s) bounds the wait
		// until the next eligible periodic tick.
		dt = 70 * time.Second
		tr.SetFinalizedBlockNumber(a, 1040)
		tr.SetFinalizedBlockNumber(b, 1040)
		assert.Equal(t, int64(0),
			tr.GetUpstreamMethodMetrics(slow, "*", common.DataFinalityStateAll).FinalizationLag.Load(),
			"lag stays 0 within d+interval (75s)")

		dt = 80 * time.Second
		tr.SetFinalizedBlockNumber(a, 1070)
		tr.SetFinalizedBlockNumber(b, 1070)
		assert.Equal(t, int64(30),
			tr.GetUpstreamMethodMetrics(slow, "*", common.DataFinalityStateAll).FinalizationLag.Load(),
			"past d+interval (75s), missing reports count as finalization lag")
	})

	t.Run("longer base statePollerDebounce wins tick slack calculation", func(t *testing.T) {
		tr := NewTracker(&log.Logger, "test-project", 5*time.Minute)
		var dt time.Duration
		tr.SetClockForTest(func() time.Time { return start.Add(dt) })

		a := common.NewFakeUpstream("base-a")
		b := common.NewFakeUpstream("base-b")
		slow := common.NewFakeUpstream("base-slow")
		slow.Config().Evm = &common.EvmUpstreamConfig{
			ChainId:                 123,
			StatePollerInterval:     common.Duration(30 * time.Second),
			StatePollerDebounce:     common.Duration(45 * time.Second),
			FinalizedPollerDebounce: common.Duration(10 * time.Second),
		}

		feedHead(tr, 2000, 12, a, b)
		tr.SetFinalizedBlockNumber(a, 1000)
		tr.SetFinalizedBlockNumber(b, 1000)
		tr.SetFinalizedBlockNumber(slow, 1000)

		// Effective periodic debounce is max(10s, 45s) = 45s; +30s tick skips and
		// next eligible tick is +60s (tight upper bound 45s+30s = 75s).
		dt = 50 * time.Second
		tr.SetFinalizedBlockNumber(a, 1040)
		tr.SetFinalizedBlockNumber(b, 1040)
		assert.Equal(t, int64(0),
			tr.GetUpstreamMethodMetrics(slow, "*", common.DataFinalityStateAll).FinalizationLag.Load(),
			"lag stays 0 at +50s while waiting for the next eligible tick past 45s base debounce")

		dt = 80 * time.Second
		tr.SetFinalizedBlockNumber(a, 1070)
		tr.SetFinalizedBlockNumber(b, 1070)
		assert.Equal(t, int64(30),
			tr.GetUpstreamMethodMetrics(slow, "*", common.DataFinalityStateAll).FinalizationLag.Load(),
			"past effective+interval (75s), missing reports count as finalization lag")
	})
}

// TestWildcardLagMirroredForPeerUpstreams is the regression test for the
// incident where blockNumberLagAbove silently never fired for CB-open upstreams.
//
// The scenario: ups2 is lagging far behind ups1. ups2's own poller never fires
// (simulating a CB-open upstream). Only ups1 calls SetLatestBlockNumber. The fix
// ensures updateNetworkLagMetrics mirrors the computed lag onto {ups2,"*",All} so
// evalScope:network policies read the correct non-zero value.
func TestWildcardLagMirroredForPeerUpstreams(t *testing.T) {
	tracker := NewTracker(&log.Logger, "test-project", 5*time.Minute)
	tracker.Bootstrap(context.Background())

	ups1 := common.NewFakeUpstream("upstream1")
	ups2 := common.NewFakeUpstream("upstream2")
	ups3 := common.NewFakeUpstream("upstream3")

	// Register both upstreams with traffic so their per-method buckets exist.
	tracker.RecordUpstreamRequest(ups1, "eth_blockNumber", common.DataFinalityStateUnknown)
	tracker.RecordUpstreamRequest(ups2, "eth_blockNumber", common.DataFinalityStateUnknown)

	// ups2 reports a stale block (simulating its last report before going CB-open).
	// After this, ups2's own poller never fires again.
	tracker.SetLatestBlockNumber(ups2, 900, 0)

	// ups1 and ups3 advance the tip to 1000 (the head is the second-highest
	// reporter, so it takes two). updateNetworkLagMetrics now computes ups2's
	// lag as 100 and must mirror it onto {ups2,"*",All} — the peer-write path
	// that was previously missing.
	tracker.SetLatestBlockNumber(ups1, 1000, 0)
	tracker.SetLatestBlockNumber(ups3, 1000, 0)

	// evalScope:network reads {ups, "*", All}.BlockHeadLag
	ups2WildcardLag := tracker.GetUpstreamMethodMetrics(ups2, "*", common.DataFinalityStateAll).BlockHeadLag.Load()
	require.EqualValues(t, 100, ups2WildcardLag,
		"peer upstream lag must reach {ups,\"*\",All} via updateNetworkLagMetrics even without its own poller firing")

	// ups1 is at the tip — its wildcard lag must be 0.
	ups1WildcardLag := tracker.GetUpstreamMethodMetrics(ups1, "*", common.DataFinalityStateAll).BlockHeadLag.Load()
	require.EqualValues(t, 0, ups1WildcardLag)

	// ups4 never served traffic and nothing read its metrics, so it is not in
	// the request index. It reports the tip, then its poller stops while the
	// chain goes on: its lag must follow the head all the same, or it reads
	// "at tip" for good (HeadCredit and lag policies read this bucket).
	ups4 := common.NewFakeUpstream("upstream4")
	tracker.SetLatestBlockNumber(ups4, 1000, 0)
	tracker.SetLatestBlockNumber(ups1, 1010, 0)
	tracker.SetLatestBlockNumber(ups3, 1010, 0)
	m, ok := tracker.upsMetrics.Load(upstreamKey{ups4, "*", common.DataFinalityStateAll})
	require.True(t, ok)
	require.EqualValues(t, 10, m.(*TrackedMetrics).BlockHeadLag.Load(),
		"an unindexed reporter's lag must follow the network head after its poller stops")
}

// TestBlockHeadMissing_DistinguishesNeverReportedFromAtTip (erpc#1129): an
// upstream that never reports a positive head is skipped by the lag rollup,
// so its BlockHeadLag stays 0 — indistinguishable from "at the tip" by value.
// BlockHeadMissing separates the two once the network has a head, clears as
// soon as the upstream reports one, and exempts upstreams configured with
// skipStatePoller (EVM or SVM) because eRPC deliberately never polls them.
func TestBlockHeadMissing_DistinguishesNeverReportedFromAtTip(t *testing.T) {
	tracker := NewTracker(&log.Logger, "test-project", 5*time.Minute)
	tracker.Bootstrap(context.Background())

	require.False(t, tracker.BlockHeadMissing(nil))

	// Read-only lookup on a cold/unknown network must not allocate metadata entries.
	cold := common.NewFakeUpstream("cold", common.WithFakeUpstreamNetworkID("evm:999999"))
	require.False(t, tracker.BlockHeadMissing(cold))
	_, hasColdNet := tracker.metadata.Load(metadataKey{nil, "evm:999999"})
	_, hasColdUps := tracker.metadata.Load(metadataKey{cold, "evm:999999"})
	require.False(t, hasColdNet, "BlockHeadMissing must not write network metadata on read")
	require.False(t, hasColdUps, "BlockHeadMissing must not write upstream metadata on read")

	tip := common.NewFakeUpstream("tip")
	peer := common.NewFakeUpstream("peer")
	genesis := common.NewFakeUpstream("genesis")
	for _, u := range []common.Upstream{tip, peer, genesis} {
		tracker.RecordUpstreamRequest(u, "eth_blockNumber", common.DataFinalityStateUnknown)
	}

	// No head anywhere yet: nothing is missing, there is nothing to lag behind.
	require.False(t, tracker.BlockHeadMissing(genesis))

	tracker.SetLatestBlockNumber(tip, 1000, 0)
	tracker.SetLatestBlockNumber(peer, 1000, 0)
	tracker.SetLatestBlockNumber(genesis, 0, 0) // discarded as non-positive

	lagOf := func(u common.Upstream) int64 {
		return tracker.GetUpstreamMethodMetrics(u, "*", common.DataFinalityStateAll).BlockHeadLag.Load()
	}
	require.EqualValues(t, 0, lagOf(tip))
	require.EqualValues(t, 0, lagOf(genesis), "the skipped rollup leaves lag at 0, same as the tip")
	require.False(t, tracker.BlockHeadMissing(tip))
	require.True(t, tracker.BlockHeadMissing(genesis), "network has a head, this upstream never reported one")

	// EVM upstream with skipStatePoller: true is exempt even when the network has a head.
	skip := true
	evmSkipped := common.NewFakeUpstream("evm-skip-poller")
	evmSkipped.Config().Evm = &common.EvmUpstreamConfig{ChainId: 123, SkipStatePoller: &skip}
	require.False(t, tracker.BlockHeadMissing(evmSkipped),
		"evm.skipStatePoller: true must exempt the upstream from BlockHeadMissing")

	// SVM upstream with skipStatePoller: true is exempt even when the SVM network has a head.
	svmTip := common.NewFakeUpstream("svm-tip", common.WithFakeUpstreamNetworkID("solana:mainnet"))
	svmPeer := common.NewFakeUpstream("svm-peer", common.WithFakeUpstreamNetworkID("solana:mainnet"))
	svmMissing := common.NewFakeUpstream("svm-missing", common.WithFakeUpstreamNetworkID("solana:mainnet"))
	svmSkipped := common.NewFakeUpstream("svm-skip-poller", common.WithFakeUpstreamNetworkID("solana:mainnet"))
	svmSkipped.Config().Evm = nil
	svmSkipped.Config().Svm = &common.SvmUpstreamConfig{Cluster: "mainnet-beta", SkipStatePoller: &skip}
	tracker.SetLatestBlockNumber(svmTip, 500_000, 0)
	tracker.SetLatestBlockNumber(svmPeer, 500_000, 0)
	require.True(t, tracker.BlockHeadMissing(svmMissing),
		"precondition: SVM network has a head so a non-skipped SVM upstream with no head is missing")
	require.False(t, tracker.BlockHeadMissing(svmSkipped),
		"svm.skipStatePoller: true must exempt the upstream from BlockHeadMissing")

	tracker.SetLatestBlockNumber(genesis, 900, 0)
	require.False(t, tracker.BlockHeadMissing(genesis))
	require.EqualValues(t, 100, lagOf(genesis))
}

func TestSetLatestBlockTimestampForNetwork(t *testing.T) {
	t.Run("SetsTimestampAndRecordsDistance", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, "test-project", 5*time.Minute)
		tracker.Bootstrap(context.Background())

		ups := common.NewFakeUpstream("test-upstream")

		// Get current time and create a block timestamp 10 seconds ago
		now := time.Now().Unix()
		blockNumber := int64(1000)
		blockTimestamp := now - 10

		tracker.SetLatestBlockNumber(ups, blockNumber, blockTimestamp)

		// Verify the timestamp was stored at network level (FakeUpstream uses "evm:123" as network)
		ntwMdKey := metadataKey{nil, "evm:123"}
		ntwMeta := tracker.getMetadata(ntwMdKey)
		storedTimestamp := ntwMeta.evmLatestBlockTimestamp.Load()

		assert.Equal(t, blockTimestamp, storedTimestamp, "Expected timestamp to be stored")
		assert.Equal(t, blockNumber, ntwMeta.evmLatestBlockNumber.Load(), "Expected block number to be stored")
	})

	t.Run("OnlyUpdatesWithNewerTimestamp", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, "test-project", 5*time.Minute)
		tracker.Bootstrap(context.Background())

		ups := common.NewFakeUpstream("test-upstream-2")

		// Set initial block and timestamp
		now := time.Now().Unix()
		initialTimestamp := now - 20
		tracker.SetLatestBlockNumber(ups, 1000, initialTimestamp)

		ntwMdKey := metadataKey{nil, "evm:123"}
		ntwMeta := tracker.getMetadata(ntwMdKey)
		stored := ntwMeta.evmLatestBlockTimestamp.Load()

		assert.Equal(t, initialTimestamp, stored, "Expected initial timestamp to be set")

		// Try to set an older timestamp with same block - should not update
		olderTimestamp := now - 30
		tracker.SetLatestBlockNumber(ups, 1000, olderTimestamp)
		stored = ntwMeta.evmLatestBlockTimestamp.Load()

		assert.Equal(t, initialTimestamp, stored, "Timestamp should not update to older value")

		// Set a newer block with newer timestamp - should update
		newerTimestamp := now - 5
		tracker.SetLatestBlockNumber(ups, 2000, newerTimestamp)
		stored = ntwMeta.evmLatestBlockTimestamp.Load()

		assert.Equal(t, newerTimestamp, stored, "Expected newer timestamp to be set")
		assert.Equal(t, int64(2000), ntwMeta.evmLatestBlockNumber.Load(), "Expected block number to be updated")
	})

	t.Run("IgnoresNonPositiveTimestamp", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, "test-project", 5*time.Minute)
		tracker.Bootstrap(context.Background())

		ups := common.NewFakeUpstream("test-upstream-3")

		// Try to set zero timestamp - should be ignored (timestamp not updated)
		tracker.SetLatestBlockNumber(ups, 500, 0)

		ntwMdKey := metadataKey{nil, "evm:123"}
		ntwMeta := tracker.getMetadata(ntwMdKey)
		stored := ntwMeta.evmLatestBlockTimestamp.Load()

		assert.Equal(t, int64(0), stored, "Expected zero timestamp to be ignored")
		assert.Equal(t, int64(500), ntwMeta.evmLatestBlockNumber.Load(), "Block number should still be updated")

		// Try to set negative timestamp - should be ignored
		tracker.SetLatestBlockNumber(ups, 600, -100)
		stored = ntwMeta.evmLatestBlockTimestamp.Load()

		assert.Equal(t, int64(0), stored, "Expected negative timestamp to be ignored")
		assert.Equal(t, int64(600), ntwMeta.evmLatestBlockNumber.Load(), "Block number should still be updated")
	})

	t.Run("CalculatesCorrectDistance", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, "test-project", 5*time.Minute)
		tracker.Bootstrap(context.Background())

		ups := common.NewFakeUpstream("test-upstream-4")

		// Create a block timestamp that's exactly 15 seconds old
		now := time.Now().Unix()
		blockTimestamp := now - 15
		blockNumber := int64(3000)

		tracker.SetLatestBlockNumber(ups, blockNumber, blockTimestamp)

		// The distance should be approximately 15 seconds (allowing for small timing variations)
		ntwMdKey := metadataKey{nil, "evm:123"}
		ntwMeta := tracker.getMetadata(ntwMdKey)
		storedTimestamp := ntwMeta.evmLatestBlockTimestamp.Load()

		currentTime := time.Now().Unix()
		expectedDistance := currentTime - blockTimestamp

		// Allow 2 seconds variance for test execution time
		assert.GreaterOrEqual(t, expectedDistance, int64(14), "Distance should be at least 14 seconds")
		assert.LessOrEqual(t, expectedDistance, int64(17), "Distance should be at most 17 seconds")
		assert.Equal(t, blockTimestamp, storedTimestamp, "Expected timestamp to be stored correctly")
		assert.Equal(t, blockNumber, ntwMeta.evmLatestBlockNumber.Load(), "Expected block number to be stored")
	})

	t.Run("AtomicUpdateOnlyWhenBlockNumberIncreases", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, "test-project", 5*time.Minute)
		tracker.Bootstrap(context.Background())

		ups := common.NewFakeUpstream("test-upstream-5")

		// Set initial block and timestamp
		now := time.Now().Unix()
		tracker.SetLatestBlockNumber(ups, 1000, now-20)

		ntwMdKey := metadataKey{nil, "evm:123"}
		ntwMeta := tracker.getMetadata(ntwMdKey)

		// Verify both were set
		assert.Equal(t, int64(1000), ntwMeta.evmLatestBlockNumber.Load())
		assert.Equal(t, now-20, ntwMeta.evmLatestBlockTimestamp.Load())

		// Try to update with same block number but newer timestamp - should NOT update
		tracker.SetLatestBlockNumber(ups, 1000, now-10)
		assert.Equal(t, int64(1000), ntwMeta.evmLatestBlockNumber.Load(), "Block number should stay same")
		assert.Equal(t, now-20, ntwMeta.evmLatestBlockTimestamp.Load(), "Timestamp should NOT update when block doesn't increase")

		// Update with higher block number and newer timestamp - BOTH should update
		tracker.SetLatestBlockNumber(ups, 2000, now-5)
		assert.Equal(t, int64(2000), ntwMeta.evmLatestBlockNumber.Load(), "Block number should update")
		assert.Equal(t, now-5, ntwMeta.evmLatestBlockTimestamp.Load(), "Timestamp should update atomically with block")

		// Update with higher block but older timestamp - both should update to reflect current state
		tracker.SetLatestBlockNumber(ups, 3000, now-15)
		assert.Equal(t, int64(3000), ntwMeta.evmLatestBlockNumber.Load(), "Block number should update")
		assert.Equal(t, now-15, ntwMeta.evmLatestBlockTimestamp.Load(), "Timestamp should update to match latest block's timestamp")
	})

	t.Run("ParsesTimestampAsIntegerFromProvider", func(t *testing.T) {
		// Test that verifies when a provider returns timestamp as an integer (not hex string),
		// it's correctly parsed and the distance metric is calculated
		tracker := NewTracker(&log.Logger, "test-project", 5*time.Minute)
		tracker.Bootstrap(context.Background())

		ups := common.NewFakeUpstream("test-upstream-int")

		// Simulate a block response with timestamp as integer (common with some providers)
		now := time.Now().Unix()
		blockNumber := int64(5000)
		blockTimestamp := now - 25 // 25 seconds old

		// Directly test the parsing logic that fetchBlock uses
		// Simulate what PeekStringByPath returns for an integer timestamp
		timestampAsString := fmt.Sprintf("%d", blockTimestamp) // Integer becomes decimal string via PeekStringByPath

		var parsedTimestamp int64
		if !strings.HasPrefix(timestampAsString, "0x") {
			parsedTimestamp, _ = strconv.ParseInt(timestampAsString, 10, 64)
		}

		assert.Equal(t, blockTimestamp, parsedTimestamp, "Integer timestamp should parse correctly as decimal")

		// Now test the full flow
		tracker.SetLatestBlockNumber(ups, blockNumber, parsedTimestamp)

		ntwMdKey := metadataKey{nil, "evm:123"}
		ntwMeta := tracker.getMetadata(ntwMdKey)
		storedTimestamp := ntwMeta.evmLatestBlockTimestamp.Load()

		assert.Equal(t, parsedTimestamp, storedTimestamp, "Integer timestamp should be stored")
		assert.Equal(t, blockNumber, ntwMeta.evmLatestBlockNumber.Load(), "Block number should be stored")

		// Verify distance is calculated correctly
		currentTime := time.Now().Unix()
		expectedDistance := currentTime - blockTimestamp
		assert.GreaterOrEqual(t, expectedDistance, int64(24), "Distance should be at least 24 seconds")
		assert.LessOrEqual(t, expectedDistance, int64(27), "Distance should be at most 27 seconds")
	})

	t.Run("ParsesTimestampAsHexFromProvider", func(t *testing.T) {
		// Test that verifies when a provider returns timestamp as hex string,
		// it's correctly parsed and the distance metric is calculated
		tracker := NewTracker(&log.Logger, "test-project", 5*time.Minute)
		tracker.Bootstrap(context.Background())

		ups := common.NewFakeUpstream("test-upstream-hex")

		// Simulate a block response with timestamp as hex string (standard EVM format)
		now := time.Now().Unix()
		blockNumber := int64(6000)
		blockTimestamp := now - 30 // 30 seconds old

		// Simulate what PeekStringByPath returns for a hex timestamp
		timestampAsHexString := fmt.Sprintf("0x%x", blockTimestamp)

		var parsedTimestamp int64
		if strings.HasPrefix(timestampAsHexString, "0x") {
			parsedTimestamp, _ = common.HexToInt64(timestampAsHexString)
		}

		assert.Equal(t, blockTimestamp, parsedTimestamp, "Hex timestamp should parse correctly")

		// Now test the full flow
		tracker.SetLatestBlockNumber(ups, blockNumber, parsedTimestamp)

		ntwMdKey := metadataKey{nil, "evm:123"}
		ntwMeta := tracker.getMetadata(ntwMdKey)
		storedTimestamp := ntwMeta.evmLatestBlockTimestamp.Load()

		assert.Equal(t, parsedTimestamp, storedTimestamp, "Hex timestamp should be stored")
		assert.Equal(t, blockNumber, ntwMeta.evmLatestBlockNumber.Load(), "Block number should be stored")

		// Verify distance is calculated correctly
		currentTime := time.Now().Unix()
		expectedDistance := currentTime - blockTimestamp
		assert.GreaterOrEqual(t, expectedDistance, int64(29), "Distance should be at least 29 seconds")
		assert.LessOrEqual(t, expectedDistance, int64(32), "Distance should be at most 32 seconds")
	})
}

func TestRecordUpstreamFailure_IgnoresHedgeCancellationErrors(t *testing.T) {
	// Hedge cancellations and bare client-disconnect cancellations both reach
	// the tracker as ErrCodeEndpointRequestCanceled / ErrCodeUpstreamHedgeCancelled.
	// They must not increment ErrorsTotal: hedge attempts are excluded
	// entirely at the call site in upstream.tryForward (so they shouldn't even
	// reach here), and any cancellation that does is almost always a client
	// disconnect — not the upstream's fault. Slowness is captured by
	// ResponseQuantiles instead, which already feeds selection scoring.
	projectID := "test-project"
	tracker := NewTracker(&log.Logger, projectID, 10*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tracker.Bootstrap(ctx)

	ups := common.NewFakeUpstream("qn-upstream")
	method := "trace_block"

	t.Run("RequestCanceled_not_counted_as_failure", func(t *testing.T) {
		tracker.RecordUpstreamRequest(ups, method, common.DataFinalityStateUnknown)
		tracker.RecordUpstreamFailure(ups, method, common.DataFinalityStateUnknown, common.NewErrEndpointRequestCanceled(fmt.Errorf("context canceled")))

		mt := tracker.GetUpstreamMethodMetrics(ups, method, common.DataFinalityStateAll)
		require.NotNil(t, mt)
		assert.Equal(t, int64(1), mt.RequestsTotal.Load(), "request should be counted")
		assert.Equal(t, int64(0), mt.ErrorsTotal.Load(), "cancellation should NOT count as error")
		assert.Equal(t, float64(0), mt.ErrorRate(), "error rate should be zero")
	})

	t.Run("HedgeCancelled_not_counted_as_failure", func(t *testing.T) {
		ups2 := common.NewFakeUpstream("qn-upstream-2")
		tracker.RecordUpstreamRequest(ups2, method, common.DataFinalityStateUnknown)
		tracker.RecordUpstreamFailure(ups2, method, common.DataFinalityStateUnknown,
			common.NewErrUpstreamHedgeCancelled("qn-upstream-2", fmt.Errorf("context canceled")))

		mt := tracker.GetUpstreamMethodMetrics(ups2, method, common.DataFinalityStateAll)
		require.NotNil(t, mt)
		assert.Equal(t, int64(1), mt.RequestsTotal.Load(), "request should be counted")
		assert.Equal(t, int64(0), mt.ErrorsTotal.Load(), "hedge cancellation should NOT count as error")
	})

	t.Run("real_errors_still_counted", func(t *testing.T) {
		ups3 := common.NewFakeUpstream("qn-upstream-3")
		tracker.RecordUpstreamRequest(ups3, method, common.DataFinalityStateUnknown)
		tracker.RecordUpstreamFailure(ups3, method, common.DataFinalityStateUnknown, fmt.Errorf("connection refused"))

		mt := tracker.GetUpstreamMethodMetrics(ups3, method, common.DataFinalityStateAll)
		require.NotNil(t, mt)
		assert.Equal(t, int64(1), mt.RequestsTotal.Load())
		assert.Equal(t, int64(1), mt.ErrorsTotal.Load(), "real errors should still be counted")
	})

	t.Run("mixed_real_and_cancelled_errors", func(t *testing.T) {
		ups4 := common.NewFakeUpstream("qn-upstream-4")

		for i := 0; i < 10; i++ {
			tracker.RecordUpstreamRequest(ups4, method, common.DataFinalityStateUnknown)
		}
		for i := 0; i < 5; i++ {
			tracker.RecordUpstreamFailure(ups4, method, common.DataFinalityStateUnknown, fmt.Errorf("timeout"))
		}
		// 5 cancellations — must be ignored (could be hedge losses or
		// client disconnects; neither attributable to upstream quality).
		for i := 0; i < 5; i++ {
			tracker.RecordUpstreamFailure(ups4, method, common.DataFinalityStateUnknown, common.NewErrEndpointRequestCanceled(fmt.Errorf("context canceled")))
		}

		mt := tracker.GetUpstreamMethodMetrics(ups4, method, common.DataFinalityStateAll)
		require.NotNil(t, mt)
		assert.Equal(t, int64(10), mt.RequestsTotal.Load())
		assert.Equal(t, int64(5), mt.ErrorsTotal.Load(), "only real errors counted, not cancellations")
		assert.InDelta(t, 0.5, mt.ErrorRate(), 0.001, "error rate reflects only real failures")
	})
}

// TestRecordUpstreamFailure_AllSkipCodesIgnored locks in the full matrix of
// error codes that the tracker treats as non-quality signals.  Adding
// RequestCanceled / HedgeCancelled here was the open question from PR #878
// — they live in this list because they don't unambiguously attribute to
// upstream quality at the tracker layer.
func TestRecordUpstreamFailure_AllSkipCodesIgnored(t *testing.T) {
	tracker := NewTracker(&log.Logger, "test-project", 10*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tracker.Bootstrap(ctx)

	method := "eth_call"

	cases := []struct {
		name string
		err  error
	}{
		{"ExecutionException", common.NewErrEndpointExecutionException(fmt.Errorf("execution reverted"))},
		{"ExcludedByPolicy", common.NewErrUpstreamExcludedByPolicy("ups")},
		{"RequestSkipped", common.NewErrUpstreamRequestSkipped(fmt.Errorf("skipped"), "ups")},
		{"Shadowing", common.NewErrUpstreamShadowing("ups")},
		{"Unsupported", common.NewErrEndpointUnsupported(fmt.Errorf("not supported"))},
		{"CapacityExceeded", common.NewErrEndpointCapacityExceeded(fmt.Errorf("429"))},
		{"ClientSideException", common.NewErrEndpointClientSideException(fmt.Errorf("400"))},
		{"RequestTooLarge", common.NewErrEndpointRequestTooLarge(fmt.Errorf("exceeds max results"), common.EvmBlockRangeTooLarge)},
		{"RequestCanceled", common.NewErrEndpointRequestCanceled(fmt.Errorf("context canceled"))},
		{"UpstreamHedgeCancelled", common.NewErrUpstreamHedgeCancelled("ups", fmt.Errorf("context canceled"))},
		{"BlockUnavailable", common.NewErrUpstreamBlockUnavailable("ups", 1000, 999, 990)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ups := common.NewFakeUpstream("ups-" + tc.name)
			tracker.RecordUpstreamRequest(ups, method, common.DataFinalityStateUnknown)
			tracker.RecordUpstreamFailure(ups, method, common.DataFinalityStateUnknown, tc.err)

			mt := tracker.GetUpstreamMethodMetrics(ups, method, common.DataFinalityStateAll)
			require.NotNil(t, mt)
			assert.Equal(t, int64(1), mt.RequestsTotal.Load(), "request counted")
			assert.Equal(t, int64(0), mt.ErrorsTotal.Load(),
				"%s should NOT count as an upstream failure", tc.name)
			assert.Equal(t, float64(0), mt.ErrorRate(), "ErrorRate stays zero")
		})
	}
}

// TestRates_RealErrorsOnlyAffectRates is a defense against quietly bleeding
// cancellations into ErrorRate / ThrottledRate / MisbehaviorRate. Cancellations
// reaching the tracker (whether labeled as hedge losses or bare client cancels)
// must leave all three rates untouched relative to the real-error baseline.
func TestRates_RealErrorsOnlyAffectRates(t *testing.T) {
	tracker := NewTracker(&log.Logger, "test-project", 10*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tracker.Bootstrap(ctx)

	method := "eth_call"
	ups := common.NewFakeUpstream("mixed-ups")

	// 100 attempts total; 25 cancellations; 10 throttled; 5 misbehaviors; 8 real errors.
	for i := 0; i < 100; i++ {
		tracker.RecordUpstreamRequest(ups, method, common.DataFinalityStateUnknown)
	}
	for i := 0; i < 25; i++ {
		tracker.RecordUpstreamFailure(ups, method, common.DataFinalityStateUnknown,
			common.NewErrEndpointRequestCanceled(fmt.Errorf("context canceled")))
	}
	for i := 0; i < 10; i++ {
		tracker.RecordUpstreamRemoteRateLimited(ctx, ups, method, nil)
	}
	for i := 0; i < 5; i++ {
		tracker.RecordUpstreamMisbehavior(ups, method, common.DataFinalityStateUnknown)
	}
	for i := 0; i < 8; i++ {
		tracker.RecordUpstreamFailure(ups, method, common.DataFinalityStateUnknown, fmt.Errorf("connection refused"))
	}

	mt := tracker.GetUpstreamMethodMetrics(ups, method, common.DataFinalityStateAll)
	require.NotNil(t, mt)
	assert.Equal(t, int64(100), mt.RequestsTotal.Load())
	assert.Equal(t, int64(8), mt.ErrorsTotal.Load(), "only real errors counted")
	assert.InDelta(t, 0.08, mt.ErrorRate(), 0.001, "ErrorRate = 8/100, cancellations excluded from numerator")
	assert.InDelta(t, 0.10, mt.ThrottledRate(), 0.001, "ThrottledRate = 10/100, untouched")
	assert.InDelta(t, 0.05, mt.MisbehaviorRate(), 0.001, "MisbehaviorRate = 5/100, untouched")
}

func TestRecordUpstreamDuration_OnlySuccessInQuantile(t *testing.T) {
	projectID := "test-latency"
	tracker := NewTracker(&log.Logger, projectID, 10*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tracker.Bootstrap(ctx)

	method := "eth_call"

	t.Run("success_latency_recorded_in_quantile", func(t *testing.T) {
		ups := common.NewFakeUpstream("ups-success")
		tracker.RecordUpstreamRequest(ups, method, common.DataFinalityStateUnknown)
		tracker.RecordUpstreamDuration(ups, method, 200*time.Millisecond, true, "none", common.DataFinalityStateUnknown, "")

		mt := tracker.GetUpstreamMethodMetrics(ups, method, common.DataFinalityStateAll)
		require.NotNil(t, mt)
		q := mt.ResponseQuantiles.GetQuantile(0.70)
		assert.Greater(t, q.Seconds(), 0.0, "successful latency should be in quantile")
	})

	t.Run("error_latency_not_in_quantile", func(t *testing.T) {
		ups := common.NewFakeUpstream("ups-error")
		tracker.RecordUpstreamRequest(ups, method, common.DataFinalityStateUnknown)
		tracker.RecordUpstreamDuration(ups, method, 50*time.Millisecond, false, "none", common.DataFinalityStateUnknown, "")

		mt := tracker.GetUpstreamMethodMetrics(ups, method, common.DataFinalityStateAll)
		require.NotNil(t, mt)
		q := mt.ResponseQuantiles.GetQuantile(0.70)
		assert.Equal(t, 0.0, q.Seconds(), "error latency should NOT be in quantile")
	})

	t.Run("empty_response_latency_should_not_be_in_quantile", func(t *testing.T) {
		// The upstream.go caller passes isSuccess=false for emptyish responses.
		// This ensures fast empty responses don't inflate the latency quantile.
		ups := common.NewFakeUpstream("ups-empty")
		tracker.RecordUpstreamRequest(ups, method, common.DataFinalityStateUnknown)
		tracker.RecordUpstreamDuration(ups, method, 10*time.Millisecond, false, "none", common.DataFinalityStateUnknown, "")

		mt := tracker.GetUpstreamMethodMetrics(ups, method, common.DataFinalityStateAll)
		require.NotNil(t, mt)
		q := mt.ResponseQuantiles.GetQuantile(0.70)
		assert.Equal(t, 0.0, q.Seconds(), "empty response latency should NOT inflate quantile")
	})

	t.Run("execution_exception_latency_should_be_in_quantile", func(t *testing.T) {
		// ExecutionException (e.g. revert) is valid blockchain state — its latency
		// should count. The upstream.go caller passes isSuccess=true for these.
		ups := common.NewFakeUpstream("ups-revert")
		tracker.RecordUpstreamRequest(ups, method, common.DataFinalityStateUnknown)
		tracker.RecordUpstreamDuration(ups, method, 150*time.Millisecond, true, "none", common.DataFinalityStateUnknown, "")

		mt := tracker.GetUpstreamMethodMetrics(ups, method, common.DataFinalityStateAll)
		require.NotNil(t, mt)
		q := mt.ResponseQuantiles.GetQuantile(0.70)
		assert.Greater(t, q.Seconds(), 0.0, "execution exception latency should be in quantile")
	})
}

// The ledger fans one misbehavior across several in-process rollup buckets so
// scoring can read it per-method, per-finality and in aggregate. Prometheus does
// its OWN aggregation, so the exported counter must be incremented exactly once
// per event — emitting inside the rollup loops would silently multiply every
// misbehavior by the fan-out (2x with finality tracking off, 4x with it on) and
// every rate built on it would be wrong by that factor.
func TestRecordUpstreamMisbehavior_ExportsExactlyOnePerEvent(t *testing.T) {
	tracker := NewTracker(&log.Logger, "test-misbehavior-export", 10*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tracker.Bootstrap(ctx)

	ups := common.NewFakeUpstream("upstream-a")
	labels := []string{
		"test-misbehavior-export",
		ups.VendorName(),
		ups.NetworkLabel(),
		ups.Id(),
		"eth_getBlockByHash",
		common.DataFinalityStateFinalized.String(),
	}
	ctr := telemetry.CounterHandle(telemetry.MetricUpstreamMisbehaviorTotal, labels...)
	before := promUtil.ToFloat64(ctr)

	const events = 7
	for i := 0; i < events; i++ {
		tracker.RecordUpstreamMisbehavior(ups, "eth_getBlockByHash", common.DataFinalityStateFinalized)
	}

	assert.Equal(t, float64(events), promUtil.ToFloat64(ctr)-before,
		"one recorded misbehavior must export exactly one increment, regardless of rollup fan-out")

	// And the in-process ledger scoring reads still sees the same events, so the
	// export is additive rather than a replacement.
	mt := tracker.GetUpstreamMethodMetrics(ups, "eth_getBlockByHash", common.DataFinalityStateAll)
	require.NotNil(t, mt)
	assert.Equal(t, int64(events), mt.MisbehaviorsTotal.Load())
}

func TestRecordUpstreamMisbehavior_WrongEmpty(t *testing.T) {
	projectID := "test-misbehavior"
	tracker := NewTracker(&log.Logger, projectID, 10*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tracker.Bootstrap(ctx)

	method := "trace_block"

	t.Run("wrong_empty_increments_misbehavior", func(t *testing.T) {
		ups := common.NewFakeUpstream("alchemy")
		for i := 0; i < 10; i++ {
			tracker.RecordUpstreamRequest(ups, method, common.DataFinalityStateUnknown)
		}

		// 3 wrong-empty responses: both failure AND misbehavior
		for i := 0; i < 3; i++ {
			tracker.RecordUpstreamFailure(ups, method, common.DataFinalityStateUnknown, common.NewErrEndpointMissingData(fmt.Errorf("empty"), ups))
			tracker.RecordUpstreamMisbehavior(ups, method, common.DataFinalityStateUnknown)
		}

		mt := tracker.GetUpstreamMethodMetrics(ups, method, common.DataFinalityStateAll)
		require.NotNil(t, mt)
		assert.Equal(t, int64(3), mt.ErrorsTotal.Load(), "wrong-empty should count as error")
		assert.Equal(t, int64(3), mt.MisbehaviorsTotal.Load(), "wrong-empty should count as misbehavior")
		assert.InDelta(t, 0.3, mt.ErrorRate(), 0.001)
		assert.InDelta(t, 0.3, mt.MisbehaviorRate(), 0.001)
	})

	t.Run("wrong_empty_double_penalty_vs_regular_error", func(t *testing.T) {
		upsWrongEmpty := common.NewFakeUpstream("ups-wrong-empty")
		upsRegularErr := common.NewFakeUpstream("ups-regular-err")

		for i := 0; i < 10; i++ {
			tracker.RecordUpstreamRequest(upsWrongEmpty, method, common.DataFinalityStateUnknown)
			tracker.RecordUpstreamRequest(upsRegularErr, method, common.DataFinalityStateUnknown)
		}

		// Both have same error rate
		for i := 0; i < 3; i++ {
			tracker.RecordUpstreamFailure(upsWrongEmpty, method, common.DataFinalityStateUnknown, common.NewErrEndpointMissingData(fmt.Errorf("empty"), upsWrongEmpty))
			tracker.RecordUpstreamMisbehavior(upsWrongEmpty, method, common.DataFinalityStateUnknown)
			tracker.RecordUpstreamFailure(upsRegularErr, method, common.DataFinalityStateUnknown, fmt.Errorf("timeout"))
		}

		mtWE := tracker.GetUpstreamMethodMetrics(upsWrongEmpty, method, common.DataFinalityStateAll)
		mtRE := tracker.GetUpstreamMethodMetrics(upsRegularErr, method, common.DataFinalityStateAll)

		assert.Equal(t, mtWE.ErrorRate(), mtRE.ErrorRate(), "same error rate")
		assert.Greater(t, mtWE.MisbehaviorRate(), mtRE.MisbehaviorRate(),
			"wrong-empty should have higher misbehavior rate than regular errors")
		assert.Equal(t, float64(0), mtRE.MisbehaviorRate(),
			"regular errors should have zero misbehavior rate")
	})
}

// feedBlockDetection is a test helper that directly calls updateBlockTimeSample
// with controlled block timestamps, bypassing SetLatestBlockNumber.
func feedBlockDetection(tracker *Tracker, networkId, netLabel string, blockNumber, blockTimestamp int64) {
	ntwMeta := tracker.getMetadata(metadataKey{nil, networkId})
	tracker.updateBlockTimeSample(ntwMeta, netLabel, blockNumber, blockTimestamp)
}

func TestGetNetworkBlockTime(t *testing.T) {
	const networkId = "evm:123"
	const netLabel = "evm:123"

	t.Run("UnknownChainNoSamples_ReturnsZero", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, "test-project", 5*time.Minute)
		d := tracker.GetNetworkBlockTime("evm:99999")
		assert.Equal(t, time.Duration(0), d)
	})

	t.Run("SingleObservation_ReturnsZero", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, "test-project", 5*time.Minute)
		feedBlockDetection(tracker, networkId, netLabel, 1000, 1700000000)
		d := tracker.GetNetworkBlockTime(networkId)
		assert.Equal(t, time.Duration(0), d, "single observation should return 0")
	})

	t.Run("BeforeFirstSample_ReturnsZero", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, "test-project", 5*time.Minute)
		baseBlock := int64(1000)
		baseTs := int64(1700000000)

		// The first block may sit anywhere in its second: a sample spans the
		// first two timestamp changes after it (spec §6.7).
		for i := int64(0); i < 2; i++ {
			feedBlockDetection(tracker, networkId, netLabel, baseBlock+i, baseTs+i*6)
		}
		d := tracker.GetNetworkBlockTime(networkId)
		assert.Equal(t, time.Duration(0), d, "before the first sample should return 0")

		feedBlockDetection(tracker, networkId, netLabel, baseBlock+2, baseTs+12)
		d = tracker.GetNetworkBlockTime(networkId)
		assert.InDelta(t, 6.0, d.Seconds(), 0.5, "the first sample seeds the block time")
	})

	t.Run("ConvergesToTrueBlockTime", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, "test-project", 5*time.Minute)
		baseBlock := int64(1000)
		baseTs := int64(1700000000)

		for i := int64(0); i <= 50; i++ {
			feedBlockDetection(tracker, networkId, netLabel, baseBlock+i, baseTs+i*2)
		}
		d := tracker.GetNetworkBlockTime(networkId)
		assert.InDelta(t, 2.0, d.Seconds(), 0.1, "should converge to 2s block time")
	})

	t.Run("FastChain_SubSecondBlocks", func(t *testing.T) {
		// Arbitrum-like: ~4 blocks per second. Consecutive blocks share the same
		// integer-second timestamp. Samples are skipped until timestamp ticks,
		// then blockGap normalization recovers the correct per-block time.
		tracker := NewTracker(&log.Logger, "test-project", 5*time.Minute)
		baseBlock := int64(1000)
		baseTs := int64(1700000000)

		// 128 blocks at ~4 blocks/second (250ms each)
		for i := int64(0); i < 128; i++ {
			feedBlockDetection(tracker, networkId, netLabel, baseBlock+i, baseTs+i/4)
		}

		d := tracker.GetNetworkBlockTime(networkId)
		assert.Greater(t, d, time.Duration(0), "fast chain should produce a block time")
		assert.Less(t, d, 1*time.Second, "fast chain block time should be sub-second")
		assert.InDelta(t, 0.25, d.Seconds(), 0.05, "should converge to ~250ms")
	})

	t.Run("FastChain_PolledHeads_ConvergeUnbiased", func(t *testing.T) {
		// A steady 300 ms chain with integer-second timestamps, through the
		// poll path: three upstreams each polled every 210 ms (the 0.7 bt
		// cadence) plus up to 200 ms of jitter, answering with the head as of
		// up to 200 ms before the poll. The network head is their
		// corroborated head, so each sample spans 3 or more blocks across a
		// truncated second at either end.
		tracker := NewTracker(&log.Logger, "test-project", 5*time.Minute)
		tracker.Bootstrap(context.Background())
		start := time.Unix(1700000000, 0)
		var clock time.Duration
		tracker.SetClockForTest(func() time.Time { return start.Add(clock) })
		ups := []common.Upstream{common.NewFakeUpstream("a"), common.NewFakeUpstream("b"), common.NewFakeUpstream("c")}
		const bt, offset = 300 * time.Millisecond, 137 * time.Millisecond
		rng := rand.New(rand.NewPCG(1, 2))
		jitter := func() time.Duration { return time.Duration(rng.Int64N(int64(200 * time.Millisecond))) }
		next := []time.Duration{time.Second, time.Second + 70*time.Millisecond, time.Second + 130*time.Millisecond}
		var published []time.Duration
		for clock < 10*time.Minute {
			i := 0
			for k := range next {
				if next[k] < next[i] {
					i = k
				}
			}
			clock = next[i]
			next[i] += 210*time.Millisecond + jitter()
			n := int64((clock - jitter() - offset) / bt)
			tracker.SetLatestBlockNumber(ups[i], 1000+n, start.Add(offset+time.Duration(n)*bt).Unix())
			if clock > time.Minute {
				published = append(published, tracker.GetNetworkBlockTime(ups[i].NetworkId()))
			}
		}
		var sum time.Duration
		for _, d := range published {
			sum += d
		}
		mean := sum / time.Duration(len(published))
		assert.InDelta(t, bt.Seconds(), mean.Seconds(), 0.003, "mean block time %v over %d reads", mean, len(published))
		slices.Sort(published)
		p1, p99 := published[len(published)/100], published[len(published)*99/100]
		assert.InDelta(t, bt.Seconds(), p1.Seconds(), 0.005, "p1 %v", p1)
		assert.InDelta(t, bt.Seconds(), p99.Seconds(), 0.005, "p99 %v", p99)
	})

	t.Run("RejectsAbsurdValues", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, "test-project", 5*time.Minute)
		feedBlockDetection(tracker, networkId, netLabel, 1000, 1700000000)
		feedBlockDetection(tracker, networkId, netLabel, 1001, 1700000200)
		feedBlockDetection(tracker, networkId, netLabel, 1002, 1700000400)
		feedBlockDetection(tracker, networkId, netLabel, 1003, 1700000600)

		d := tracker.GetNetworkBlockTime(networkId)
		assert.Equal(t, time.Duration(0), d, "should reject absurd block times")
	})

	t.Run("EMA_RecoverFromBadEarlySamples", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, "test-project", 5*time.Minute)
		baseBlock := int64(1000)
		baseTs := int64(1700000000)

		feedBlockDetection(tracker, networkId, netLabel, baseBlock, baseTs)
		feedBlockDetection(tracker, networkId, netLabel, baseBlock+1, baseTs+60)

		for i := int64(2); i <= 60; i++ {
			feedBlockDetection(tracker, networkId, netLabel, baseBlock+i, baseTs+60+(i-1)*2)
		}
		d := tracker.GetNetworkBlockTime(networkId)
		assert.InDelta(t, 2.0, d.Seconds(), 0.5, "EMA should recover from bad early data")
	})

	t.Run("ConcurrentGoroutinesSafety", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, "test-project", 5*time.Minute)
		tracker.Bootstrap(context.Background())
		ups := common.NewFakeUpstream("ups1")

		var wg sync.WaitGroup
		for g := 0; g < 10; g++ {
			wg.Add(1)
			go func(offset int64) {
				defer wg.Done()
				for i := int64(1); i <= 20; i++ {
					block := 1000 + offset*20 + i
					ts := int64(1700000000) + block*2
					tracker.SetLatestBlockNumber(ups, block, ts)
				}
			}(int64(g))
		}
		wg.Wait()

		d := tracker.GetNetworkBlockTime(ups.NetworkId())
		if d > 0 {
			assert.Less(t, d.Seconds(), 120.0, "should be within sane bounds")
		}
	})

	t.Run("OutOfOrderBlocksIgnored", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, "test-project", 5*time.Minute)
		baseBlock := int64(1000)
		baseTs := int64(1700000000)

		for i := int64(0); i <= 15; i++ {
			feedBlockDetection(tracker, networkId, netLabel, baseBlock+i, baseTs+i*12)
		}
		before := tracker.GetNetworkBlockTime(networkId)
		assert.InDelta(t, 12.0, before.Seconds(), 0.5)

		feedBlockDetection(tracker, networkId, netLabel, 1005, baseTs+5*12)
		after := tracker.GetNetworkBlockTime(networkId)
		assert.Equal(t, before, after, "out-of-order block should not change block time")
	})

	t.Run("LargeBlockGapNormalizesPerBlock", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, "test-project", 5*time.Minute)
		feedBlockDetection(tracker, networkId, netLabel, 1000, 1700000000)
		feedBlockDetection(tracker, networkId, netLabel, 1100, 1700000200)

		for i := int64(1); i <= 15; i++ {
			feedBlockDetection(tracker, networkId, netLabel, 1100+i, 1700000200+i*2)
		}
		d := tracker.GetNetworkBlockTime(networkId)
		assert.InDelta(t, 2.0, d.Seconds(), 0.2, "large block gap should normalize to per-block time")
	})

	t.Run("FirstSampleSeedsEMA", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, "test-project", 5*time.Minute)
		baseBlock := int64(1000)
		baseTs := int64(1700000000)

		for i := int64(0); i < 2; i++ {
			feedBlockDetection(tracker, networkId, netLabel, baseBlock+i, baseTs+i*3)
		}
		assert.Equal(t, time.Duration(0), tracker.GetNetworkBlockTime(networkId),
			"one timestamp change is no sample yet")

		feedBlockDetection(tracker, networkId, netLabel, baseBlock+2, baseTs+6)
		d := tracker.GetNetworkBlockTime(networkId)
		assert.InDelta(t, 3.0, d.Seconds(), 0.1, "the first sample is the block time")
	})

	t.Run("EMA_AdaptsToNewBlockTime", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, "test-project", 5*time.Minute)
		baseBlock := int64(1000)
		baseTs := int64(1700000000)

		for i := int64(0); i < 40; i++ {
			feedBlockDetection(tracker, networkId, netLabel, baseBlock+i, baseTs+i*10)
		}
		d := tracker.GetNetworkBlockTime(networkId)
		assert.InDelta(t, 10.0, d.Seconds(), 0.5, "should show 10s block time")

		lastBlock := baseBlock + 39
		lastTs := baseTs + 39*10
		for i := int64(1); i <= 50; i++ {
			feedBlockDetection(tracker, networkId, netLabel, lastBlock+i, lastTs+i*3)
		}
		d = tracker.GetNetworkBlockTime(networkId)
		assert.InDelta(t, 3.0, d.Seconds(), 0.2, "EMA should adapt to new 3s block time")
	})

	// ---------------------------------------------------------------
	// Edge-case tests
	// ---------------------------------------------------------------

	t.Run("EdgeCase_Startup_GracefulRampUp", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, "test-project", 5*time.Minute)
		baseBlock := int64(18_000_000)
		baseTs := int64(1700000000)

		feedBlockDetection(tracker, networkId, netLabel, baseBlock, baseTs)
		assert.Equal(t, time.Duration(0), tracker.GetNetworkBlockTime(networkId))

		feedBlockDetection(tracker, networkId, netLabel, baseBlock+1, baseTs+12)
		assert.Equal(t, time.Duration(0), tracker.GetNetworkBlockTime(networkId))

		feedBlockDetection(tracker, networkId, netLabel, baseBlock+2, baseTs+24)
		d := tracker.GetNetworkBlockTime(networkId)
		assert.Greater(t, d, time.Duration(0), "observation 3: block time should be emitted")
		assert.InDelta(t, 12.0, d.Seconds(), 0.5)

		feedBlockDetection(tracker, networkId, netLabel, baseBlock+3, baseTs+36)
		assert.InDelta(t, 12.0, tracker.GetNetworkBlockTime(networkId).Seconds(), 0.5)
	})

	t.Run("EdgeCase_NodeDowntime_BlockGapNormalization", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, "test-project", 5*time.Minute)
		baseBlock := int64(1000)
		baseTs := int64(1700000000)

		for i := int64(0); i <= 20; i++ {
			feedBlockDetection(tracker, networkId, netLabel, baseBlock+i, baseTs+i*2)
		}
		d := tracker.GetNetworkBlockTime(networkId)
		assert.InDelta(t, 2.0, d.Seconds(), 0.2, "steady state should be ~2s")

		lastBlock := baseBlock + 20
		lastTs := baseTs + 20*2
		downtime := int64(300) // 5 minutes in seconds
		blocksProducedDuringDowntime := int64(150)

		feedBlockDetection(tracker, networkId, netLabel,
			lastBlock+blocksProducedDuringDowntime, lastTs+downtime)

		d = tracker.GetNetworkBlockTime(networkId)
		assert.InDelta(t, 2.0, d.Seconds(), 0.3,
			"block-gap normalization should produce ~2s, not a 5-minute spike")
	})

	t.Run("EdgeCase_ChainHalt_SingleBlockAfterLongPause", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, "test-project", 5*time.Minute)
		baseBlock := int64(1000)
		baseTs := int64(1700000000)

		for i := int64(0); i <= 30; i++ {
			feedBlockDetection(tracker, networkId, netLabel, baseBlock+i, baseTs+i*2)
		}
		steadyState := tracker.GetNetworkBlockTime(networkId)
		assert.InDelta(t, 2.0, steadyState.Seconds(), 0.1, "pre-halt steady state")

		lastBlock := baseBlock + 30
		lastTs := baseTs + 30*2
		haltDuration := int64(600) // 10 min in seconds

		feedBlockDetection(tracker, networkId, netLabel, lastBlock+1, lastTs+haltDuration)

		spiked := tracker.GetNetworkBlockTime(networkId)
		assert.InDelta(t, 2.4, spiked.Seconds(), 0.01,
			"the 600s span across the halt counts as 3× the 2s EMA: 0.1×6s + 0.9×2s")

		resumeBlock := lastBlock + 1
		resumeTs := lastTs + haltDuration
		for i := int64(1); i <= 40; i++ {
			feedBlockDetection(tracker, networkId, netLabel, resumeBlock+i, resumeTs+i*2)
		}
		recovered := tracker.GetNetworkBlockTime(networkId)
		assert.Less(t, recovered.Seconds(), 10.0,
			"after 40 normal blocks, EMA should be recovering toward 2s")

		for i := int64(41); i <= 100; i++ {
			feedBlockDetection(tracker, networkId, netLabel, resumeBlock+i, resumeTs+i*2)
		}
		fullyRecovered := tracker.GetNetworkBlockTime(networkId)
		assert.InDelta(t, 2.0, fullyRecovered.Seconds(), 0.5,
			"after 100 normal blocks, EMA should be very close to 2s")
	})

	t.Run("EdgeCase_ChainHalt_MultipleBlocksBurst", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, "test-project", 5*time.Minute)
		baseBlock := int64(1000)
		baseTs := int64(1700000000)

		for i := int64(0); i <= 30; i++ {
			feedBlockDetection(tracker, networkId, netLabel, baseBlock+i, baseTs+i*12)
		}
		assert.InDelta(t, 12.0, tracker.GetNetworkBlockTime(networkId).Seconds(), 0.5)

		lastBlock := baseBlock + 30
		lastTs := baseTs + 30*12
		halt := int64(600)

		feedBlockDetection(tracker, networkId, netLabel, lastBlock+1, lastTs+halt)
		spiked := tracker.GetNetworkBlockTime(networkId)
		assert.InDelta(t, 14.4, spiked.Seconds(), 0.05, "the span across the halt counts as 3× the 12s EMA: 0.1×36s + 0.9×12s")

		for i := int64(2); i <= 5; i++ {
			feedBlockDetection(tracker, networkId, netLabel, lastBlock+i, lastTs+halt+(i-1))
		}
		afterBurst := tracker.GetNetworkBlockTime(networkId)
		assert.Less(t, afterBurst.Seconds(), spiked.Seconds(),
			"burst of blocks should pull EMA back down from spike")
	})

	t.Run("EdgeCase_QuietChainThenResumes", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, "test-project", 5*time.Minute)
		baseBlock := int64(1000)
		baseTs := int64(1700000000)

		for i := int64(0); i <= 30; i++ {
			feedBlockDetection(tracker, networkId, netLabel, baseBlock+i, baseTs+i*2)
		}
		normal := tracker.GetNetworkBlockTime(networkId)
		assert.InDelta(t, 2.0, normal.Seconds(), 0.1, "phase 1: normal 2s blocks")

		lastBlock := baseBlock + 30
		lastTs := baseTs + 30*2
		for i := int64(1); i <= 30; i++ {
			feedBlockDetection(tracker, networkId, netLabel, lastBlock+i, lastTs+i*10)
		}
		slow := tracker.GetNetworkBlockTime(networkId)
		assert.Greater(t, slow.Seconds(), 5.0, "phase 2: EMA should be moving toward 10s")
		assert.Less(t, slow.Seconds(), 11.0, "phase 2: EMA should not overshoot")

		lastBlock += 30
		lastTs += 30 * 10
		for i := int64(1); i <= 50; i++ {
			feedBlockDetection(tracker, networkId, netLabel, lastBlock+i, lastTs+i*2)
		}
		resumed := tracker.GetNetworkBlockTime(networkId)
		assert.InDelta(t, 2.0, resumed.Seconds(), 0.5,
			"phase 3: EMA should recover back to ~2s")
	})

	t.Run("EdgeCase_SameTimestamp_AccumulatesBlockGap", func(t *testing.T) {
		// Fast chain: 4 blocks per second share the same timestamp.
		// Prev should NOT advance on same-timestamp blocks, so blockGap
		// accumulates until the timestamp ticks.
		tracker := NewTracker(&log.Logger, "test-project", 5*time.Minute)
		baseBlock := int64(1000)
		baseTs := int64(1700000000)

		feedBlockDetection(tracker, networkId, netLabel, baseBlock, baseTs)
		// 3 blocks at same timestamp — all skipped, prev stays at (1000, baseTs)
		feedBlockDetection(tracker, networkId, netLabel, baseBlock+1, baseTs)
		feedBlockDetection(tracker, networkId, netLabel, baseBlock+2, baseTs)
		feedBlockDetection(tracker, networkId, netLabel, baseBlock+3, baseTs)

		// Timestamp ticks: blockGap=4, tsDelta=1s → 250ms/block
		feedBlockDetection(tracker, networkId, netLabel, baseBlock+4, baseTs+1)

		// Need more samples for EMA to emit (minSamples=3)
		for i := int64(5); i < 20; i++ {
			feedBlockDetection(tracker, networkId, netLabel, baseBlock+i, baseTs+i/4)
		}

		d := tracker.GetNetworkBlockTime(networkId)
		assert.Greater(t, d, time.Duration(0), "should produce block time from timestamp-based sampling")
		assert.InDelta(t, 0.25, d.Seconds(), 0.1, "should converge to ~250ms via blockGap normalization")
	})

	t.Run("EdgeCase_BackwardsTimestamp_Rejected", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, "test-project", 5*time.Minute)
		baseBlock := int64(1000)
		baseTs := int64(1700000000)

		for i := int64(0); i <= 10; i++ {
			feedBlockDetection(tracker, networkId, netLabel, baseBlock+i, baseTs+i*5)
		}
		before := tracker.GetNetworkBlockTime(networkId)
		assert.InDelta(t, 5.0, before.Seconds(), 0.5)

		// Block with same timestamp — skipped, prev unchanged
		feedBlockDetection(tracker, networkId, netLabel, baseBlock+11, baseTs+10*5)
		after := tracker.GetNetworkBlockTime(networkId)
		assert.Equal(t, before, after, "same timestamp should not change block time")

		// Block with backwards timestamp — skipped, prev unchanged
		feedBlockDetection(tracker, networkId, netLabel, baseBlock+12, baseTs+9*5)
		afterSkew := tracker.GetNetworkBlockTime(networkId)
		assert.Equal(t, before, afterSkew, "backwards timestamp should not change block time")

		// Normal block resumes — prev was still at (1010, baseTs+50), so this works
		feedBlockDetection(tracker, networkId, netLabel, baseBlock+13, baseTs+13*5)
		afterResume := tracker.GetNetworkBlockTime(networkId)
		assert.InDelta(t, 5.0, afterResume.Seconds(), 1.0, "should recover after skew")
	})
}

// TestTracker_CordonEventMetrics verifies the new cordon observability
// signals: every cordon/uncordon transition increments the per-upstream
// event counter, and uncordon ALSO observes the cordon-duration
// histogram so dashboards can answer "how long did this incident last?".
func TestTracker_CordonEventMetrics(t *testing.T) {
	t.Run("cordon_then_uncordon_records_paired_events_and_duration", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, "test-project", 2*time.Second)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		tracker.Bootstrap(ctx)

		ups := common.NewFakeUpstream("under-incident")
		networkID := ups.NetworkId()
		cordonCounter := telemetry.MetricUpstreamCordonEventTotal.WithLabelValues(
			"test-project", networkID, ups.Id(), "cordon")
		uncordonCounter := telemetry.MetricUpstreamCordonEventTotal.WithLabelValues(
			"test-project", networkID, ups.Id(), "uncordon")
		beforeCordonCount := promUtil.ToFloat64(cordonCounter)
		beforeUncordonCount := promUtil.ToFloat64(uncordonCounter)

		tracker.CordonClass(ups, "*", "vendor maintenance", common.CordonClassOperator)
		assert.Equal(t, beforeCordonCount+1, promUtil.ToFloat64(cordonCounter),
			"cordon event counter increments on OFF→ON edge")

		// Tracked cordon-start timestamp survives an already-cordoned
		// refresh (operator updating context with another Cordon call)
		// — only the OFF→ON edge records start so durations measure
		// real outages.
		tm := tracker.getUpsMetrics(upstreamKey{ups, "*", common.DataFinalityStateAll})
		startedAt := tm.CordonedAtMs.Load()
		require.NotZero(t, startedAt, "CordonedAtMs must be set on OFF→ON edge")

		time.Sleep(5 * time.Millisecond)
		tracker.CordonClass(ups, "*", "vendor maintenance (extended)", common.CordonClassOperator)
		require.Equal(t, startedAt, tm.CordonedAtMs.Load(),
			"already-cordoned re-cordon must preserve original start timestamp")
		assert.Equal(t, beforeCordonCount+1, promUtil.ToFloat64(cordonCounter),
			"already-cordoned re-cordon must NOT increment the event counter")

		// Hold the cordon briefly so the duration histogram observes a
		// non-zero value, then uncordon.
		time.Sleep(20 * time.Millisecond)
		histBefore := promUtil.CollectAndCount(telemetry.MetricUpstreamCordonDurationSeconds)
		tracker.UncordonClass(ups, "*", "vendor resolved", common.CordonClassOperator)
		histAfter := promUtil.CollectAndCount(telemetry.MetricUpstreamCordonDurationSeconds)

		assert.Equal(t, int64(0), tm.CordonedAtMs.Load(),
			"CordonedAtMs reset to 0 on uncordon")
		assert.False(t, tm.CordonMask.Load() != 0, "Cordoned flag must be false after uncordon")
		assert.Equal(t, beforeUncordonCount+1, promUtil.ToFloat64(uncordonCounter),
			"uncordon event counter increments on ON→OFF edge")
		assert.GreaterOrEqual(t, histAfter, histBefore,
			"cordon-duration histogram must have observed the duration on uncordon")
	})

	t.Run("uncordon_with_unrecognized_class_does_not_clear_operator_cordon", func(t *testing.T) {
		// cordonBit() aliases an unknown class to the operator bit so a stray
		// Cordon fails closed. Uncordon must NOT inherit that aliasing: clearing
		// the operator bit for an unrecognized class would fail OPEN, lifting a
		// real operator cordon. An unknown-class uncordon must be a no-op.
		tracker := NewTracker(&log.Logger, "test-project", 2*time.Second)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		tracker.Bootstrap(ctx)

		ups := common.NewFakeUpstream("operator-cordoned")
		tracker.CordonClass(ups, "*", "vendor maintenance", common.CordonClassOperator)
		tm := tracker.getUpsMetrics(upstreamKey{ups, "*", common.DataFinalityStateAll})
		require.NotZero(t, tm.CordonMask.Load(), "operator cordon must be set")

		tracker.UncordonClass(ups, "*", "spurious", common.CordonClass("some-future-class"))
		assert.NotZero(t, tm.CordonMask.Load(),
			"an unrecognized-class uncordon must leave the operator cordon intact")

		// The real operator uncordon clears only the operator bit.
		tracker.UncordonClass(ups, "*", "vendor resolved", common.CordonClassOperator)
		assert.Zero(t, tm.CordonMask.Load(), "operator uncordon clears the operator cordon")
	})

	t.Run("cordon_with_unrecognized_class_advances_operator_generation", func(t *testing.T) {
		// cordonBit aliases an unknown class to the operator bit; the operator
		// generation must advance too, or an admin uncordon snapshot taken
		// before this cordon would clear it as if it predated the snapshot.
		tracker := NewTracker(&log.Logger, "test-project", 2*time.Second)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		tracker.Bootstrap(ctx)

		ups := common.NewFakeUpstream("unknown-class-gen")
		before := tracker.CordonGens(ups, "*")
		tracker.CordonClass(ups, "*", "future detector", common.CordonClass("some-future-class"))
		after := tracker.CordonGens(ups, "*")
		assert.Greater(t, after[2], before[2], "unknown class advances the operator generation")

		// A snapshot taken before the cordon must not clear it.
		tracker.UncordonClassesAtMostGens(ups, "*", "admin recovery", before)
		tm := tracker.getUpsMetrics(upstreamKey{ups, "*", common.DataFinalityStateAll})
		assert.NotZero(t, tm.CordonMask.Load(),
			"post-snapshot unknown-class cordon survives the admin clear")
	})

	t.Run("operator_uncordon_leaves_punishment_and_availability_bits", func(t *testing.T) {
		tracker := NewTracker(&log.Logger, "test-project", 2*time.Second)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		tracker.Bootstrap(ctx)

		ups := common.NewFakeUpstream("multi-class-operator")
		tracker.CordonClass(ups, "*", "misbehaving in consensus", common.CordonClassPunishment)
		tracker.CordonClass(ups, "*", "poller lag", common.CordonClassAvailability)
		tracker.CordonClass(ups, "*", "vendor maintenance", common.CordonClassOperator)

		tracker.UncordonClass(ups, "*", "vendor resolved", common.CordonClassOperator)
		classes := tracker.CordonClasses(ups, "*")
		hasPunishment, hasAvailability, hasOperator := false, false, false
		for _, c := range classes {
			switch c {
			case common.CordonClassPunishment:
				hasPunishment = true
			case common.CordonClassAvailability:
				hasAvailability = true
			case common.CordonClassOperator:
				hasOperator = true
			}
		}
		assert.True(t, hasPunishment, "punishment bit must survive operator uncordon")
		assert.True(t, hasAvailability, "availability bit must survive operator uncordon")
		assert.False(t, hasOperator, "operator bit must clear")
	})

	t.Run("partial_uncordon_restores_remaining_class_reason", func(t *testing.T) {
		// LastCordonedReason is a single snapshot. Cordon overwrites it, so a
		// later availability cordon would leave an availability reason after
		// only punishment remains — unless Uncordon restores a remaining
		// class's stored reason. erpc_listCordoned / CordonedReason read that
		// snapshot.
		tracker := NewTracker(&log.Logger, "test-project", 2*time.Second)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		tracker.Bootstrap(ctx)

		ups := common.NewFakeUpstream("multi-class")
		tracker.CordonClass(ups, "*", "misbehaving in consensus", common.CordonClassPunishment)
		reason, ok := tracker.CordonedReason(ups, "*")
		require.True(t, ok)
		assert.Equal(t, "misbehaving in consensus", reason)

		tracker.CordonClass(ups, "*", "poller lag", common.CordonClassAvailability)
		reason, ok = tracker.CordonedReason(ups, "*")
		require.True(t, ok)
		assert.Equal(t, "poller lag", reason)

		tracker.UncordonClass(ups, "*", "availability recovered", common.CordonClassAvailability)
		require.True(t, tracker.IsCordoned(ups, "*"), "punishment bit must still be set")
		reason, ok = tracker.CordonedReason(ups, "*")
		require.True(t, ok)
		assert.Equal(t, "misbehaving in consensus", reason,
			"surviving punishment cordon must keep its own reason after availability is cleared")
	})

	t.Run("idle_sweep_evicts_silent_methods", func(t *testing.T) {
		// Defends against the method-flood attack vector — a hostile
		// client sending unique JSON-RPC method names to grow the
		// per-method tracker map without bound. After the attack
		// stops, the idle sweep must drop those buckets within a few
		// rotations and the steady-state memory should track only
		// methods that received recent traffic.
		tracker := NewTracker(&log.Logger, "test-project", 2*time.Second)
		// Aggressive threshold so the test doesn't wait minutes.
		// Just shy of the sweep cadence so the second sweep cycle
		// catches still-silent buckets.
		tracker.SetIdleEvictionAfter(150 * time.Millisecond)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		tracker.Bootstrap(ctx)

		ups := common.NewFakeUpstream("flood-target")

		for i := 0; i < 200; i++ {
			tracker.RecordUpstreamRequest(ups, fmt.Sprintf("eth_random%d", i), common.DataFinalityStateUnknown)
		}
		hotMethod := "eth_blockNumber"

		countBefore := 0
		tracker.upsMetrics.Range(func(k, _ any) bool {
			if k.(upstreamKey).method != "*" {
				countBefore++
			}
			return true
		})
		require.GreaterOrEqual(t, countBefore, 200,
			"all 200 flood methods should have spawned per-method entries")

		// Eviction needs (a) idleEvictionAfter to elapse, AND (b) the
		// sweep cadence — sweepEveryRotations × interval. With
		// windowSize=2s and rollingBuckets=10, sweep fires every 2s.
		// Generous margin to absorb CI jitter.
		require.Eventually(t, func() bool {
			// Keep the hot method alive across the wait so it survives.
			tracker.RecordUpstreamRequest(ups, hotMethod, common.DataFinalityStateUnknown)
			n := 0
			tracker.upsMetrics.Range(func(k, _ any) bool {
				if k.(upstreamKey).method != "*" {
					n++
				}
				return true
			})
			return n <= 1
		}, 5*time.Second, 100*time.Millisecond,
			"flooded methods should have evicted after going idle past the threshold")

		_, ok := tracker.upsMetrics.Load(upstreamKey{ups, hotMethod, common.DataFinalityStateAll})
		assert.True(t, ok, "hot method must NOT be evicted while it keeps receiving traffic")
	})

	t.Run("idle_sweep_releases_prom_observer_series", func(t *testing.T) {
		// Verifies the second half of the method-flood defense: the
		// IN-MEMORY observer cache shrinks AND the Prometheus
		// registry side actually releases the series. Without
		// DeleteLabelValues, even an evicted cache entry would leave
		// the label-set in the registry forever, and the next
		// `/metrics` scrape would still emit it.
		tracker := NewTracker(&log.Logger, "test-project-prom", 2*time.Second)
		tracker.SetIdleEvictionAfter(150 * time.Millisecond)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		tracker.Bootstrap(ctx)

		ups := common.NewFakeUpstream("prom-flood-target")

		// Drive the observer cache via real duration records — that's
		// the only path that lazy-creates entries in urdObsCache.
		for i := 0; i < 50; i++ {
			method := fmt.Sprintf("eth_prom_random%d", i)
			tracker.RecordUpstreamDuration(ups, method, 5*time.Millisecond, true, "none", common.DataFinalityStateUnknown, "user-a")
		}

		// Pre-sweep: the cache holds at least 50 unique label tuples
		// AND the underlying MetricVec sees them all.
		cacheBefore := 0
		tracker.urdObsCache.Range(func(_, _ any) bool { cacheBefore++; return true })
		require.GreaterOrEqual(t, cacheBefore, 50,
			"observer cache should hold an entry per unique method")
		metricBefore := promUtil.CollectAndCount(telemetry.MetricUpstreamRequestDuration)
		require.GreaterOrEqual(t, metricBefore, 50,
			"Prometheus registry should hold a series per unique method (got %d)", metricBefore)

		// Wait past the idle threshold + a sweep cycle. Sweep fires
		// once per windowSize (2s) so 2.5s is enough.
		require.Eventually(t, func() bool {
			n := 0
			tracker.urdObsCache.Range(func(_, _ any) bool { n++; return true })
			return n == 0
		}, 5*time.Second, 100*time.Millisecond,
			"observer cache should have evicted every flood entry once idle")

		// Critical: the Prom registry shrunk too. Without
		// DeleteLabelValues this count would still be ≥ 50 even after
		// the in-memory cache cleared.
		metricAfter := promUtil.CollectAndCount(telemetry.MetricUpstreamRequestDuration)
		require.Less(t, metricAfter, metricBefore,
			"Prometheus registry must release evicted series — without DeleteLabelValues the count stays sticky (got after=%d, before=%d)",
			metricAfter, metricBefore)

		// A projected label maps several full tuples onto one series:
		// user on the duration histogram, category on the rate-limit
		// counter. Releasing an idle tuple must keep that series, which the
		// other tuples' cached handles still write to.
		origReg := prometheus.DefaultRegisterer
		t.Cleanup(func() {
			prometheus.DefaultRegisterer = prometheus.NewRegistry()
			require.NoError(t, telemetry.Configure(&telemetry.Options{HistogramBuckets: "0.05,0.5,5,30"}))
			prometheus.DefaultRegisterer = origReg
		})
		reg := prometheus.NewRegistry()
		prometheus.DefaultRegisterer = reg
		require.NoError(t, telemetry.Configure(&telemetry.Options{Customizations: []telemetry.Customization{
			{
				Subject: "upstream_request_duration_seconds",
				Labels:  []telemetry.LabelCustomization{{Subject: "user", Action: telemetry.ActionDrop}},
			},
			{
				Subject: "rate_limits_total",
				Labels:  []telemetry.LabelCustomization{{Subject: "category", Action: telemetry.ActionDrop}},
			},
		}}))

		projected := NewTracker(&log.Logger, "test-project-projected", 2*time.Second)
		projected.SetIdleEvictionAfter(150 * time.Millisecond)
		projected.Bootstrap(ctx)
		shared := common.NewFakeUpstream("projected-target")
		observed, limited := 0, 0
		record := func(user, method string) {
			projected.RecordUpstreamDuration(shared, "eth_call", 5*time.Millisecond, true, "none", common.DataFinalityStateUnknown, user)
			observed++
			projected.RecordUpstreamRemoteRateLimited(ctx, shared, method, nil)
			limited++
		}
		idleCached := func() bool {
			found := false
			projected.urdObsCache.Range(func(k, _ any) bool {
				found = found || k.(urdoKey).user == "idle-user"
				return true
			})
			projected.remoteRateLimitedCounterCache.Range(func(k, _ any) bool {
				found = found || k.(rrltKey).category == "eth_idle"
				return true
			})
			return found
		}
		record("idle-user", "eth_idle")
		require.Eventually(t, func() bool {
			record("busy-user", "eth_call")
			return !idleCached()
		}, 5*time.Second, 50*time.Millisecond,
			"idle tuples' handles should be evicted while the busy tuples keep recording")
		record("busy-user", "eth_call")

		families, err := reg.Gather()
		require.NoError(t, err)
		var sampleCount uint64
		var limitCount float64
		for _, mf := range families {
			for _, m := range mf.GetMetric() {
				for _, lp := range m.GetLabel() {
					if lp.GetName() != "upstream" || lp.GetValue() != "projected-target" {
						continue
					}
					switch mf.GetName() {
					case "erpc_upstream_request_duration_seconds":
						sampleCount += m.GetHistogram().GetSampleCount()
					case "erpc_rate_limits_total":
						limitCount += m.GetCounter().GetValue()
					}
				}
			}
		}
		require.EqualValues(t, observed, sampleCount,
			"the projected histogram series must keep every observation after one of its tuples is evicted")
		require.EqualValues(t, limited, limitCount,
			"the projected counter series must keep every increment after one of its tuples is evicted")
	})

	t.Run("idle_sweep_preserves_cordoned_state", func(t *testing.T) {
		// Cordon is operator-set; it must never be evicted by the
		// idle sweep, even if the cordoned (upstream, method) has
		// received zero traffic since the cordon was applied.
		tracker := NewTracker(&log.Logger, "test-project", 2*time.Second)
		tracker.SetIdleEvictionAfter(50 * time.Millisecond)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		tracker.Bootstrap(ctx)

		ups := common.NewFakeUpstream("cordoned-method-target")
		tracker.RecordUpstreamRequest(ups, "eth_call", common.DataFinalityStateUnknown)
		tracker.CordonClass(ups, "eth_call", "investigated regression", common.CordonClassOperator)

		// Wait through a couple of sweep cycles.
		time.Sleep(2500 * time.Millisecond)

		// `Cordon` stores on the all-finalities key; the sweep skips
		// any entry where `Cordoned == true`, so the cordoned bucket
		// MUST survive.
		tm, ok := tracker.upsMetrics.Load(upstreamKey{ups, "eth_call", common.DataFinalityStateAll})
		require.True(t, ok, "cordoned per-method entry must NOT be evicted by the idle sweep")
		assert.True(t, tm.(*TrackedMetrics).CordonMask.Load() != 0,
			"cordon flag must still be set after the sweep")
	})

	t.Run("uncordon_when_not_cordoned_is_idempotent", func(t *testing.T) {
		// Uncordoning a never-cordoned upstream must not panic, must not
		// observe the duration histogram, and must not increment the
		// event counter. Important because operator scripts may run
		// reconcile-style "uncordon everything" passes.
		tracker := NewTracker(&log.Logger, "test-project", 2*time.Second)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		tracker.Bootstrap(ctx)

		ups := common.NewFakeUpstream("never-cordoned")
		networkID := ups.NetworkId()
		uncordonCounter := telemetry.MetricUpstreamCordonEventTotal.WithLabelValues(
			"test-project", networkID, ups.Id(), "uncordon")
		before := promUtil.ToFloat64(uncordonCounter)

		require.NotPanics(t, func() {
			tracker.UncordonClass(ups, "*", "spurious uncordon", common.CordonClassOperator)
		})
		tm := tracker.getUpsMetrics(upstreamKey{ups, "*", common.DataFinalityStateAll})
		assert.False(t, tm.CordonMask.Load() != 0)
		assert.Equal(t, int64(0), tm.CordonedAtMs.Load())
		assert.Equal(t, before, promUtil.ToFloat64(uncordonCounter),
			"no-op uncordon must NOT increment the event counter")
	})
}

// TestGetUpstreamMetrics_ScopedByNetwork pins the O(per-network)
// behavior of the indexed lookup. With multiple networks × upstreams
// in the tracker, calling GetUpstreamMetrics(u) must return ONLY
// `u`'s per-method buckets, not entries belonging to other upstreams
// or other networks. Validates that the upstreamsByNetwork-driven
// implementation hasn't broken the response shape.
func TestGetUpstreamMetrics_ScopedByNetwork(t *testing.T) {
	tracker := NewTracker(&log.Logger, "test", 60*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tracker.Bootstrap(ctx)

	// Two networks, two upstreams each, several methods.
	uA := common.NewFakeUpstream("a", common.WithFakeUpstreamNetworkID("evm:1"))
	uB := common.NewFakeUpstream("b", common.WithFakeUpstreamNetworkID("evm:1"))
	uC := common.NewFakeUpstream("c", common.WithFakeUpstreamNetworkID("evm:10"))
	uD := common.NewFakeUpstream("d", common.WithFakeUpstreamNetworkID("evm:10"))

	for _, u := range []common.Upstream{uA, uB, uC, uD} {
		for _, m := range []string{"eth_call", "eth_getLogs", "eth_chainId"} {
			tracker.RecordUpstreamRequest(u, m, common.DataFinalityStateUnknown)
		}
	}

	gotA := tracker.GetUpstreamMetrics(uA)
	// Expected: every method we recorded for uA (eth_call/eth_getLogs/
	// eth_chainId) plus the wildcard "*" aggregate `getUpsKeys` writes.
	require.Contains(t, gotA, "eth_call")
	require.Contains(t, gotA, "eth_getLogs")
	require.Contains(t, gotA, "eth_chainId")
	require.Contains(t, gotA, "*")

	// Critically: no entries for uB / uC / uD slip through. The pre-fix
	// implementation walked the GLOBAL map and filtered by ID; the
	// index-based path must produce the same result without scanning
	// other entries.
	for method, tm := range gotA {
		require.NotNil(t, tm, "method %q must have non-nil metrics", method)
	}

	gotC := tracker.GetUpstreamMetrics(uC)
	require.Contains(t, gotC, "eth_call")
	require.Contains(t, gotC, "eth_getLogs")
	// uC's metrics must NOT include uD's (same network, different upstream).
	// We can't directly check identity, but counts should reflect ONLY uC's
	// recorded requests:
	assert.Equal(t, int64(1), gotC["eth_call"].RequestsTotal.Load(),
		"uC's eth_call bucket should have 1 request, not include uD's")
}

// TestGetUpstreamMetrics_DistinctUpstreamsSameID_Buckets — the
// upstreamsByNetwork index dedups on (ups_id, method). Test that the
// indexed lookup correctly returns metrics for an upstream when
// multiple upstreams might share method names. Critical guard against
// regressing the per-upstream filter.
func TestGetUpstreamMetrics_DistinctUpstreamsSameID_Buckets(t *testing.T) {
	tracker := NewTracker(&log.Logger, "test", 60*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tracker.Bootstrap(ctx)

	uA := common.NewFakeUpstream("ups-A", common.WithFakeUpstreamNetworkID("evm:1"))
	uB := common.NewFakeUpstream("ups-B", common.WithFakeUpstreamNetworkID("evm:1"))

	// Differing request volumes per upstream — if the per-upstream
	// filter is broken (e.g., returning uB's bucket when querying uA),
	// the counts will be wrong.
	for i := 0; i < 50; i++ {
		tracker.RecordUpstreamRequest(uA, "eth_call", common.DataFinalityStateUnknown)
	}
	for i := 0; i < 13; i++ {
		tracker.RecordUpstreamRequest(uB, "eth_call", common.DataFinalityStateUnknown)
	}

	got := tracker.GetUpstreamMetrics(uA)
	require.NotNil(t, got["eth_call"])
	assert.Equal(t, int64(50), got["eth_call"].RequestsTotal.Load(),
		"GetUpstreamMetrics(uA) must return uA's count, not uB's")

	got = tracker.GetUpstreamMetrics(uB)
	require.NotNil(t, got["eth_call"])
	assert.Equal(t, int64(13), got["eth_call"].RequestsTotal.Load())
}

// TestTracker_PollPausedPreservesLagAndPreventsBenching verifies that upstreams
// whose head pollers are parked for lack of poll demand (spec §6.8):
//   - do not accrue false latest or finalized lag or get benched while active
//     push peers keep advancing the network head;
//   - keep any real lag that existed before the pause instead of erasing it;
//   - receive one fresh poll period of credit on ResumeHeads so wake polls can
//     land before pushes count as lag, while still detecting stuck or silent
//     upstreams immediately once awake.
func TestTracker_PollPausedPreservesLagAndPreventsBenching(t *testing.T) {
	tracker := NewTracker(&log.Logger, "test", 60*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tracker.Bootstrap(ctx)

	now := time.Unix(1_700_000_000, 0)
	tracker.SetClockForTest(func() time.Time { return now })

	makeUps := func(id string, pollInterval time.Duration) common.Upstream {
		u := common.NewFakeUpstream(id)
		u.Config().Evm = &common.EvmUpstreamConfig{
			ChainId:             123,
			StatePollerInterval: common.Duration(pollInterval),
		}
		return u
	}

	wsA := makeUps("ws-a", 10*time.Second)
	wsB := makeUps("ws-b", 10*time.Second)
	httpOk := makeUps("http-ok", 10*time.Second)
	httpLag := makeUps("http-lag", 10*time.Second)
	httpDead := makeUps("http-dead", 10*time.Second)

	var paused atomic.Bool
	tracker.SetPollPaused(httpOk, paused.Load)
	tracker.SetPollPaused(httpLag, paused.Load)
	tracker.SetPollPaused(httpDead, paused.Load)

	lagOf := func(u common.Upstream) int64 {
		return tracker.GetUpstreamMethodMetrics(u, "*", common.DataFinalityStateAll).BlockHeadLag.Load()
	}
	finLagOf := func(u common.Upstream) int64 {
		return tracker.GetUpstreamMethodMetrics(u, "*", common.DataFinalityStateAll).FinalizationLag.Load()
	}

	// All upstreams report initially at block 1000 (finalized 900); http-lag is
	// genuinely 50 blocks behind.
	ts := now.Unix()
	tracker.SetLatestBlockNumber(wsA, 1000, ts)
	tracker.SetLatestBlockNumber(wsB, 1000, ts)
	tracker.SetLatestBlockNumber(httpOk, 1000, ts)
	tracker.SetLatestBlockNumber(httpDead, 1000, ts)
	tracker.SetLatestBlockNumber(httpLag, 950, ts-50)
	for _, u := range []common.Upstream{wsA, wsB, httpOk, httpDead} {
		tracker.SetFinalizedBlockNumber(u, 900)
	}
	tracker.SetFinalizedBlockNumber(httpLag, 850)

	// Advance 20s while active: http-dead stops reporting so its 10s credit
	// expires and accrues real lag before the quiet spell starts.
	now = now.Add(5 * time.Second)
	ts = now.Unix()
	tracker.SetLatestBlockNumber(wsA, 1005, ts)
	tracker.SetLatestBlockNumber(wsB, 1005, ts)
	tracker.SetLatestBlockNumber(httpOk, 1005, ts)
	tracker.SetLatestBlockNumber(httpLag, 955, ts-50)

	now = now.Add(10 * time.Second) // 15s since http-dead reported (>10s pollPeriod)
	ts = now.Unix()
	tracker.SetLatestBlockNumber(wsA, 1015, ts)
	tracker.SetLatestBlockNumber(wsB, 1015, ts)
	tracker.SetLatestBlockNumber(httpOk, 1015, ts)
	tracker.SetLatestBlockNumber(httpLag, 965, ts-50)
	require.Equal(t, int64(0), lagOf(httpOk))
	require.Equal(t, int64(50), lagOf(httpLag))
	require.Equal(t, int64(10), lagOf(httpDead), "http-dead accrued 10 blocks of pre-pause lag after credit froze at 1005")

	// Quiet spell starts: HTTP pollers pause while WS peers keep pushing for 1 hour (500 blocks).
	paused.Store(true)
	tracker.PauseHead(httpOk)
	tracker.PauseHead(httpLag)
	tracker.PauseHead(httpDead)

	for i := int64(1); i <= 50; i++ {
		now = now.Add(time.Minute)
		ts = now.Unix()
		h := 1015 + i*10
		tracker.SetLatestBlockNumber(wsA, h, ts)
		tracker.SetLatestBlockNumber(wsB, h, ts)
		tracker.SetFinalizedBlockNumber(wsA, 900+i*10)
		tracker.SetFinalizedBlockNumber(wsB, 900+i*10)
	}

	assert.Equal(t, int64(0), lagOf(httpOk), "healthy paused upstream stays at 0 lag during quiet spell")
	assert.Equal(t, int64(0), finLagOf(httpOk), "healthy paused upstream stays at 0 finalization lag during quiet spell")
	assert.Equal(t, int64(50), lagOf(httpLag), "pre-pause lagging upstream keeps its exact 50-block lag")
	assert.Equal(t, int64(10), lagOf(httpDead), "pre-pause dead upstream keeps its 10-block pre-pause lag without erasing or inflating it")
	assert.False(t, tracker.IsHeadBenched(httpOk), "paused upstream must not be benched during quiet spell")
	assert.False(t, tracker.IsHeadBenched(httpLag), "paused upstream must not be benched during quiet spell")
	assert.False(t, tracker.IsHeadBenched(httpDead), "paused upstream must not be benched during quiet spell")

	// Wake: ResumeHeads restarts one fresh poll period of credit for paused upstreams.
	paused.Store(false)
	tracker.ResumeHeads("evm:123")
	// Racing PauseHead after wake must be a no-op because paused is now false.
	tracker.PauseHead(httpOk)

	// Push 3s after wake (within 10s pollPeriod, before wake polls finish): credit holds.
	now = now.Add(3 * time.Second)
	ts = now.Unix()
	tracker.SetLatestBlockNumber(wsA, 1518, ts)
	tracker.SetLatestBlockNumber(wsB, 1518, ts)
	assert.Equal(t, int64(0), lagOf(httpOk), "wake grace covers pushes arriving before wake poll finishes")
	assert.Equal(t, int64(50), lagOf(httpLag))
	assert.Equal(t, int64(10), lagOf(httpDead))

	// http-ok reports caught up; http-lag reports stuck at 965 -> real lag jumps immediately.
	tracker.SetLatestBlockNumber(httpOk, 1518, ts)
	tracker.SetLatestBlockNumber(httpLag, 965, ts-553)
	assert.Equal(t, int64(0), lagOf(httpOk))
	assert.Equal(t, int64(553), lagOf(httpLag), "stuck wake poll immediately reports full real lag")

	// http-dead stays silent past the 10s wake grace and 30s stall window -> lag resumes growing and it gets benched.
	for i := int64(1); i <= 6; i++ {
		now = now.Add(8 * time.Second)
		ts = now.Unix()
		h := 1518 + i*5
		tracker.SetLatestBlockNumber(wsA, h, ts)
		tracker.SetLatestBlockNumber(wsB, h, ts)
		tracker.SetLatestBlockNumber(httpOk, h, ts)
	}
	assert.Greater(t, lagOf(httpDead), int64(10), "silent upstream accrues lag again once wake grace expires")
	assert.True(t, tracker.IsHeadBenched(httpDead), "silent upstream is benched after stall window once awake")
	assert.False(t, tracker.IsHeadBenched(httpOk))
}

// BenchmarkGetUpstreamMetrics_IndexScaling proves the optimization:
// GetUpstreamMetrics per-call cost should NOT scale with the GLOBAL
// number of tracker entries (which was the bug — `sync.Map.Range` was
// walking everything). With the upstreamsByNetwork index it scales
// only with the per-NETWORK key count.
//
// Setup: populate the tracker with N networks × 5 upstreams × 30
// methods (= 150N total entries). Then call GetUpstreamMetrics on
// ONE upstream. Allocation and time should be near-constant in N.
func BenchmarkGetUpstreamMetrics_IndexScaling(b *testing.B) {
	for _, networks := range []int{1, 10, 50} {
		b.Run(fmt.Sprintf("networks=%d", networks), func(b *testing.B) {
			tracker := NewTracker(&log.Logger, "bench", 60*time.Second)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tracker.Bootstrap(ctx)

			var target common.Upstream
			for n := 0; n < networks; n++ {
				netID := "evm:" + strconv.Itoa(n)
				for u := 0; u < 5; u++ {
					ups := common.NewFakeUpstream(
						"u-"+strconv.Itoa(n)+"-"+strconv.Itoa(u),
						common.WithFakeUpstreamNetworkID(netID),
					)
					if n == 0 && u == 0 {
						target = ups
					}
					for m := 0; m < 30; m++ {
						method := "method_" + strconv.Itoa(m)
						tracker.RecordUpstreamRequest(ups, method, common.DataFinalityStateUnknown)
					}
				}
			}

			b.ResetTimer()
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_ = tracker.GetUpstreamMetrics(target)
			}
		})
	}
}

func TestHeadReportCreditCoversPollJitterGraceAndStillFlagsSilentUpstream(t *testing.T) {
	tracker := NewTracker(&log.Logger, "test-project", 5*time.Minute)
	start := time.Unix(1700000000, 0)
	var elapsed time.Duration
	tracker.SetClockForTest(func() time.Time { return start.Add(elapsed) })

	fastA := common.NewFakeUpstream("fast-a")
	fastA.Config().Evm = &common.EvmUpstreamConfig{ChainId: 123, StatePollerInterval: common.Duration(5 * time.Second)}
	fastB := common.NewFakeUpstream("fast-b")
	fastB.Config().Evm = &common.EvmUpstreamConfig{ChainId: 123, StatePollerInterval: common.Duration(5 * time.Second)}
	slow := common.NewFakeUpstream("slow-10s")
	slow.Config().Evm = &common.EvmUpstreamConfig{ChainId: 123, StatePollerInterval: common.Duration(10 * time.Second)}

	// t=0: all three report block 1000 on a 100ms-block chain (~10 blocks/s).
	tracker.SetLatestBlockNumber(fastA, 1000, start.Unix())
	tracker.SetLatestBlockNumber(fastB, 1000, start.Unix())
	tracker.SetLatestBlockNumber(slow, 1000, start.Unix())

	// t=10s and t=11.9s: inside 10s pollPeriod + 2s jitter/failover/wake grace.
	// Healthy slow poller must keep 0 lag rather than crossing blockNumberLagAbove(16)
	// on ordinary RTT, wake stagger, or Head Mesh failover.
	for _, step := range []struct {
		at    time.Duration
		block int64
	}{
		{10 * time.Second, 1100},
		{11 * time.Second, 1110},
		{11900 * time.Millisecond, 1119},
	} {
		elapsed = step.at
		ts := start.Add(elapsed).Unix()
		tracker.SetLatestBlockNumber(fastA, step.block, ts)
		tracker.SetLatestBlockNumber(fastB, step.block, ts)
		assert.Equal(t, int64(0),
			tracker.GetUpstreamMethodMetrics(slow, "*", common.DataFinalityStateAll).BlockHeadLag.Load(),
			"slow poller should retain lag credit within pollPeriod + grace at %v", step.at)
	}

	// t=14s (2s past the 12s credit window): an upstream whose poller actually stopped
	// must quickly accrue honest lag rather than staying blind until headBench (30s+).
	elapsed = 14 * time.Second
	ts := start.Add(elapsed).Unix()
	tracker.SetLatestBlockNumber(fastA, 1140, ts)
	tracker.SetLatestBlockNumber(fastB, 1140, ts)
	assert.Equal(t, int64(21),
		tracker.GetUpstreamMethodMetrics(slow, "*", common.DataFinalityStateAll).BlockHeadLag.Load(),
		"past pollPeriod + grace, missing reports must accrue lag")

	// Zero-interval unconfigured upstream must keep 0 grace so existing
	// non-polled lag semantics stay unchanged; finalized axis shares the same grace.
	noInterval := common.NewFakeUpstream("no-interval")
	assert.Equal(t, time.Duration(0), headReportCreditPeriod(noInterval, 0))
	assert.Equal(t, time.Duration(0), finalizedPollPeriod(noInterval, &NetworkMetadata{}, &NetworkMetadata{}))
	assert.Equal(t, 12*time.Second, finalizedPollPeriod(slow, &NetworkMetadata{}, &NetworkMetadata{}))
}
