package erpc

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/erpc/erpc/architecture/evm"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/failsafe"
	"github.com/erpc/erpc/telemetry"
	"github.com/erpc/erpc/util"
	"github.com/h2non/gock"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newFailsafeMemoryCacheDAL(t *testing.T, ctx context.Context, projectId string) common.CacheDAL {
	t.Helper()
	cacheCfg := &common.CacheConfig{
		Connectors: []*common.ConnectorConfig{{
			Id:     "mem-fs",
			Driver: common.DriverMemory,
			Memory: &common.MemoryConnectorConfig{MaxItems: 1000, MaxTotalSize: "16MB"},
			FailsafeForGets: []*common.FailsafeConfig{{
				Timeout: &common.TimeoutPolicyConfig{Duration: common.NewStaticDuration(time.Second)},
			}},
		}},
		Policies: []*common.CachePolicyConfig{{
			Network:   "*",
			Method:    "*",
			Finality:  common.DataFinalityStateUnknown,
			TTL:       common.FixedDuration(time.Minute),
			Connector: "mem-fs",
		}, {
			Network:   "*",
			Method:    "*",
			Finality:  common.DataFinalityStateFinalized,
			TTL:       common.FixedDuration(time.Minute),
			Connector: "mem-fs",
		}, {
			Network:   "*",
			Method:    "*",
			Finality:  common.DataFinalityStateUnfinalized,
			TTL:       common.FixedDuration(time.Minute),
			Connector: "mem-fs",
		}},
	}
	require.NoError(t, cacheCfg.SetDefaults())
	cache, err := evm.NewEvmJsonRpcCache(ctx, &log.Logger, cacheCfg)
	require.NoError(t, err)
	return cache.WithProjectId(projectId)
}

func TestNetworkForward_CacheMissAttemptLabelIsOne(t *testing.T) {
	util.ResetGock()
	defer util.ResetGock()
	util.SetupMocksForEvmStatePoller()

	gock.New("http://rpc1.localhost").
		Post("").
		Times(1).
		Filter(func(r *http.Request) bool {
			return strings.Contains(util.SafeReadBody(r), "eth_getCode")
		}).
		Reply(200).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      1,
			"result":  "0x6001",
		})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	network := setupTestNetwork(t, ctx, []*common.UpstreamConfig{{
		Id:       "att-cache-miss-rpc1",
		Endpoint: "http://rpc1.localhost",
		Type:     common.UpstreamTypeEvm,
		Evm:      &common.EvmUpstreamConfig{ChainId: 123},
	}}, &common.NetworkConfig{
		Architecture: common.ArchitectureEvm,
		Evm:          &common.EvmNetworkConfig{ChainId: 123},
	})
	network.cacheDal = newFailsafeMemoryCacheDAL(t, ctx, network.projectId)

	a1Before := metricSum(telemetry.MetricUpstreamRequestTotal, map[string]string{
		"upstream": "att-cache-miss-rpc1",
		"category": "eth_getCode",
		"attempt":  "1",
	})
	a2Before := metricSum(telemetry.MetricUpstreamRequestTotal, map[string]string{
		"upstream": "att-cache-miss-rpc1",
		"category": "eth_getCode",
		"attempt":  "2",
	})

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getCode","params":["0x0000000000000000000000000000000000000001","0x1"]}`))
	req.SetNetwork(network)
	resp, err := network.Forward(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, resp)
	defer resp.Release()

	snap := req.ExecState().Snapshot()
	assert.Equal(t, 1, snap.CacheAttempts, "failsafe-wrapped cache read must record 1 cache attempt")
	assert.Equal(t, 1, snap.UpstreamAttempts, "first upstream send must record 1 upstream attempt")
	assert.Equal(t, 2, snap.Attempts, "ExecState total Attempts preserves UpstreamAttempts + CacheAttempts for X-ERPC-Attempts")

	assert.Equal(t, 1, resp.Attempts(), "response Attempts must reflect upstream attempts only")
	assert.Equal(t, 0, resp.Retries())
	assert.Equal(t, 0, resp.Hedges())

	a1After := metricSum(telemetry.MetricUpstreamRequestTotal, map[string]string{
		"upstream": "att-cache-miss-rpc1",
		"category": "eth_getCode",
		"attempt":  "1",
	})
	a2After := metricSum(telemetry.MetricUpstreamRequestTotal, map[string]string{
		"upstream": "att-cache-miss-rpc1",
		"category": "eth_getCode",
		"attempt":  "2",
	})
	assert.Equal(t, 1.0, a1After-a1Before, "first upstream call after cache miss must emit attempt=1")
	assert.Equal(t, 0.0, a2After-a2Before, "cache miss must not inflate upstream attempt label to 2")

	attLog := req.ExecState().UpstreamAttemptLog()
	require.Len(t, attLog, 1)
	assert.Equal(t, 1, attLog[0].AttemptIdx)
	assert.False(t, attLog[0].IsRetry)
	assert.False(t, attLog[0].IsHedge)
	assert.Equal(t, common.SelectionReasonPrimary, attLog[0].Reason)
}

func TestNetworkForward_CacheMissThenFailoverAttemptLabels(t *testing.T) {
	util.ResetGock()
	defer util.ResetGock()
	util.SetupMocksForEvmStatePoller()

	gock.New("http://rpc1.localhost").
		Post("").
		Times(1).
		Filter(func(r *http.Request) bool {
			return strings.Contains(util.SafeReadBody(r), "eth_getCode")
		}).
		Reply(503).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      1,
			"error":   map[string]interface{}{"code": -32000, "message": "upstream unavailable"},
		})

	gock.New("http://rpc2.localhost").
		Post("").
		Times(1).
		Filter(func(r *http.Request) bool {
			return strings.Contains(util.SafeReadBody(r), "eth_getCode")
		}).
		Reply(200).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      1,
			"result":  "0x6002",
		})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	network := setupTestNetwork(t, ctx, []*common.UpstreamConfig{{
		Id:       "att-failover-rpc1",
		Endpoint: "http://rpc1.localhost",
		Type:     common.UpstreamTypeEvm,
		Evm:      &common.EvmUpstreamConfig{ChainId: 123},
	}, {
		Id:       "att-failover-rpc2",
		Endpoint: "http://rpc2.localhost",
		Type:     common.UpstreamTypeEvm,
		Evm:      &common.EvmUpstreamConfig{ChainId: 123},
	}}, &common.NetworkConfig{
		Architecture: common.ArchitectureEvm,
		Evm:          &common.EvmNetworkConfig{ChainId: 123},
	})
	network.cacheDal = newFailsafeMemoryCacheDAL(t, ctx, network.projectId)

	r1a1Before := metricSum(telemetry.MetricUpstreamRequestTotal, map[string]string{
		"upstream": "att-failover-rpc1",
		"category": "eth_getCode",
		"attempt":  "1",
	})
	r2a2Before := metricSum(telemetry.MetricUpstreamRequestTotal, map[string]string{
		"upstream": "att-failover-rpc2",
		"category": "eth_getCode",
		"attempt":  "2",
	})
	a3Before := metricSum(telemetry.MetricUpstreamRequestTotal, map[string]string{
		"upstream": "att-failover-rpc2",
		"category": "eth_getCode",
		"attempt":  "3",
	})

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getCode","params":["0x0000000000000000000000000000000000000002","0x1"]}`))
	req.SetNetwork(network)
	resp, err := network.Forward(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, resp)
	defer resp.Release()

	snap := req.ExecState().Snapshot()
	assert.Equal(t, 1, snap.CacheAttempts)
	assert.Equal(t, 2, snap.UpstreamAttempts)
	assert.Equal(t, 3, snap.Attempts)
	assert.Equal(t, 2, resp.Attempts())

	assert.Equal(t, 1.0, metricSum(telemetry.MetricUpstreamRequestTotal, map[string]string{
		"upstream": "att-failover-rpc1",
		"category": "eth_getCode",
		"attempt":  "1",
	})-r1a1Before, "first upstream must emit attempt=1")
	assert.Equal(t, 1.0, metricSum(telemetry.MetricUpstreamRequestTotal, map[string]string{
		"upstream": "att-failover-rpc2",
		"category": "eth_getCode",
		"attempt":  "2",
	})-r2a2Before, "failover upstream must emit attempt=2")
	assert.Equal(t, 0.0, metricSum(telemetry.MetricUpstreamRequestTotal, map[string]string{
		"upstream": "att-failover-rpc2",
		"category": "eth_getCode",
		"attempt":  "3",
	})-a3Before, "cache miss must not shift failover attempt to 3")

	attLog := req.ExecState().UpstreamAttemptLog()
	require.Len(t, attLog, 2)
	assert.Equal(t, 1, attLog[0].AttemptIdx)
	assert.Equal(t, 2, attLog[1].AttemptIdx)
}

func TestNetworkForward_CacheMissThenNetworkHedgeAttemptLabels(t *testing.T) {
	util.ResetGock()
	defer util.ResetGock()
	util.SetupMocksForEvmStatePoller()

	gock.New("http://rpc1.localhost").
		Post("").
		Times(1).
		Filter(func(r *http.Request) bool {
			return strings.Contains(util.SafeReadBody(r), "eth_getCode")
		}).
		Reply(200).
		Delay(250 * time.Millisecond).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      1,
			"result":  "0x6001",
		})

	gock.New("http://rpc2.localhost").
		Post("").
		Times(1).
		Filter(func(r *http.Request) bool {
			return strings.Contains(util.SafeReadBody(r), "eth_getCode")
		}).
		Reply(200).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      1,
			"result":  "0x6002",
		})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	network := setupTestNetwork(t, ctx, []*common.UpstreamConfig{{
		Id:       "att-hedge-rpc1",
		Endpoint: "http://rpc1.localhost",
		Type:     common.UpstreamTypeEvm,
		Evm:      &common.EvmUpstreamConfig{ChainId: 123},
	}, {
		Id:       "att-hedge-rpc2",
		Endpoint: "http://rpc2.localhost",
		Type:     common.UpstreamTypeEvm,
		Evm:      &common.EvmUpstreamConfig{ChainId: 123},
	}}, &common.NetworkConfig{
		Architecture: common.ArchitectureEvm,
		Evm:          &common.EvmNetworkConfig{ChainId: 123},
		Failsafe: []*common.FailsafeConfig{{
			MatchMethod: "*",
			Hedge: &common.HedgePolicyConfig{
				MaxCount: 1,
				Delay:    common.NewStaticDuration(15 * time.Millisecond),
			},
		}},
	})
	network.cacheDal = newFailsafeMemoryCacheDAL(t, ctx, network.projectId)

	r1a1Before := metricSum(telemetry.MetricUpstreamRequestTotal, map[string]string{
		"upstream": "att-hedge-rpc1",
		"category": "eth_getCode",
		"attempt":  "1",
	})
	r2a2Before := metricSum(telemetry.MetricUpstreamRequestTotal, map[string]string{
		"upstream": "att-hedge-rpc2",
		"category": "eth_getCode",
		"attempt":  "2",
	})
	r2a3Before := metricSum(telemetry.MetricUpstreamRequestTotal, map[string]string{
		"upstream": "att-hedge-rpc2",
		"category": "eth_getCode",
		"attempt":  "3",
	})

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getCode","params":["0x0000000000000000000000000000000000000003","0x1"]}`))
	req.SetNetwork(network)
	resp, err := network.Forward(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, resp)
	defer resp.Release()

	snap := req.ExecState().Snapshot()
	assert.Equal(t, 1, snap.CacheAttempts)
	assert.Equal(t, 2, snap.UpstreamAttempts)
	assert.Equal(t, 1, snap.NetworkHedges)
	assert.Equal(t, 2, resp.Attempts())
	assert.Equal(t, 1, resp.Hedges())

	assert.Equal(t, 1.0, metricSum(telemetry.MetricUpstreamRequestTotal, map[string]string{
		"upstream": "att-hedge-rpc1",
		"category": "eth_getCode",
		"attempt":  "1",
	})-r1a1Before, "primary leg must emit attempt=1")
	assert.Equal(t, 1.0, metricSum(telemetry.MetricUpstreamRequestTotal, map[string]string{
		"upstream": "att-hedge-rpc2",
		"category": "eth_getCode",
		"attempt":  "2",
	})-r2a2Before, "hedge leg must emit attempt=2")
	assert.Equal(t, 0.0, metricSum(telemetry.MetricUpstreamRequestTotal, map[string]string{
		"upstream": "att-hedge-rpc2",
		"category": "eth_getCode",
		"attempt":  "3",
	})-r2a3Before, "cache miss must not shift hedge attempt to 3")
}

func TestNetworkForward_CacheRetriesAndHedgesDoNotTaintUpstreamMetrics(t *testing.T) {
	util.ResetGock()
	defer util.ResetGock()
	util.SetupMocksForEvmStatePoller()

	gock.New("http://rpc1.localhost").
		Post("").
		Times(1).
		Filter(func(r *http.Request) bool {
			return strings.Contains(util.SafeReadBody(r), "eth_getCode")
		}).
		Reply(200).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      1,
			"result":  "0x6003",
		})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	network := setupTestNetwork(t, ctx, []*common.UpstreamConfig{{
		Id:       "att-cache-taint-rpc1",
		Endpoint: "http://rpc1.localhost",
		Type:     common.UpstreamTypeEvm,
		Evm:      &common.EvmUpstreamConfig{ChainId: 123},
	}}, &common.NetworkConfig{
		Architecture: common.ArchitectureEvm,
		Evm:          &common.EvmNetworkConfig{ChainId: 123},
	})

	a1Before := metricSum(telemetry.MetricUpstreamRequestTotal, map[string]string{
		"upstream": "att-cache-taint-rpc1",
		"category": "eth_getCode",
		"attempt":  "1",
	})
	a3Before := metricSum(telemetry.MetricUpstreamRequestTotal, map[string]string{
		"upstream": "att-cache-taint-rpc1",
		"category": "eth_getCode",
		"attempt":  "3",
	})
	hedgeBefore := metricSum(telemetry.MetricNetworkHedgedRequestTotal, map[string]string{
		"upstream": "att-cache-taint-rpc1",
		"category": "eth_getCode",
	})
	primarySelBefore := metricSum(telemetry.MetricUpstreamSelectionTotal, map[string]string{
		"upstream": "att-cache-taint-rpc1",
		"category": "eth_getCode",
		"reason":   string(common.SelectionReasonPrimary),
	})
	retrySelBefore := metricSum(telemetry.MetricUpstreamSelectionTotal, map[string]string{
		"upstream": "att-cache-taint-rpc1",
		"category": "eth_getCode",
		"reason":   string(common.SelectionReasonRetry),
	})
	outcomeCleanBefore := metricSum(telemetry.MetricUpstreamAttemptOutcomeTotal, map[string]string{
		"upstream": "att-cache-taint-rpc1",
		"category": "eth_getCode",
		"outcome":  string(common.UpstreamOutcomeSuccess),
		"is_hedge": "false",
		"is_retry": "false",
	})

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getCode","params":["0x0000000000000000000000000000000000000004","0x1"]}`))
	req.SetNetwork(network)
	// Simulate cache-scope activity (2 attempts, 1 retry, 1 hedge) prior to upstream execution.
	st := req.ExecState()
	st.CacheAttempts.Store(2)
	st.CacheRetries.Store(1)
	st.CacheHedges.Store(1)

	resp, err := network.Forward(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, resp)
	defer resp.Release()

	assert.Equal(t, 1, resp.Attempts())
	assert.Equal(t, 0, resp.Retries())
	assert.Equal(t, 0, resp.Hedges())

	assert.Equal(t, 1.0, metricSum(telemetry.MetricUpstreamRequestTotal, map[string]string{
		"upstream": "att-cache-taint-rpc1",
		"category": "eth_getCode",
		"attempt":  "1",
	})-a1Before)
	assert.Equal(t, 0.0, metricSum(telemetry.MetricUpstreamRequestTotal, map[string]string{
		"upstream": "att-cache-taint-rpc1",
		"category": "eth_getCode",
		"attempt":  "3",
	})-a3Before)
	assert.Equal(t, 0.0, metricSum(telemetry.MetricNetworkHedgedRequestTotal, map[string]string{
		"upstream": "att-cache-taint-rpc1",
		"category": "eth_getCode",
	})-hedgeBefore, "cache hedge must not trigger MetricNetworkHedgedRequestTotal")
	assert.Equal(t, 1.0, metricSum(telemetry.MetricUpstreamSelectionTotal, map[string]string{
		"upstream": "att-cache-taint-rpc1",
		"category": "eth_getCode",
		"reason":   string(common.SelectionReasonPrimary),
	})-primarySelBefore)
	assert.Equal(t, 0.0, metricSum(telemetry.MetricUpstreamSelectionTotal, map[string]string{
		"upstream": "att-cache-taint-rpc1",
		"category": "eth_getCode",
		"reason":   string(common.SelectionReasonRetry),
	})-retrySelBefore)
	assert.Equal(t, 1.0, metricSum(telemetry.MetricUpstreamAttemptOutcomeTotal, map[string]string{
		"upstream": "att-cache-taint-rpc1",
		"category": "eth_getCode",
		"outcome":  string(common.UpstreamOutcomeSuccess),
		"is_hedge": "false",
		"is_retry": "false",
	})-outcomeCleanBefore)

	attLog := st.UpstreamAttemptLog()
	require.Len(t, attLog, 1)
	assert.Equal(t, 1, attLog[0].AttemptIdx)
	assert.False(t, attLog[0].IsHedge)
	assert.False(t, attLog[0].IsRetry)
	assert.Equal(t, common.SelectionReasonPrimary, attLog[0].Reason)
}

func TestNetworkForward_NestedForwardFromHedgeLegDoesNotInheritHedgeIndex(t *testing.T) {
	t.Run("nested composite forward with hedge context starts as primary", func(t *testing.T) {
		util.ResetGock()
		defer util.ResetGock()
		util.SetupMocksForEvmStatePoller()

		gock.New("http://rpc1.localhost").
			Post("").
			Times(1).
			Filter(func(r *http.Request) bool {
				return strings.Contains(util.SafeReadBody(r), "eth_getLogs")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  []interface{}{},
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupTestNetwork(t, ctx, []*common.UpstreamConfig{{
			Id:       "att-nested-ctx-rpc1",
			Endpoint: "http://rpc1.localhost",
			Type:     common.UpstreamTypeEvm,
			Evm:      &common.EvmUpstreamConfig{ChainId: 123},
		}}, &common.NetworkConfig{
			Architecture: common.ArchitectureEvm,
			Evm:          &common.EvmNetworkConfig{ChainId: 123},
		})

		hedgedBefore := metricSum(telemetry.MetricNetworkHedgedRequestTotal, map[string]string{
			"upstream": "att-nested-ctx-rpc1",
			"category": "eth_getLogs",
		})
		outcomePrimaryBefore := metricSum(telemetry.MetricUpstreamAttemptOutcomeTotal, map[string]string{
			"upstream": "att-nested-ctx-rpc1",
			"category": "eth_getLogs",
			"is_hedge": "false",
		})
		outcomeHedgeBefore := metricSum(telemetry.MetricUpstreamAttemptOutcomeTotal, map[string]string{
			"upstream": "att-nested-ctx-rpc1",
			"category": "eth_getLogs",
			"is_hedge": "true",
		})

		// Simulate a composite child request (e.g. eth_getLogs split piece) forwarded
		// using an enclosing network hedge leg's context.
		subReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x1","toBlock":"0x2"}]}`))
		subReq.SetCompositeType(common.CompositeTypeLogsSplitOnError)
		subReq.SetNetwork(network)
		hedgeCtx := failsafe.WithHedgeAttemptIndex(ctx, 1)

		resp, err := network.Forward(hedgeCtx, subReq)
		require.NoError(t, err)
		require.NotNil(t, resp)
		defer resp.Release()

		assert.Equal(t, 1, resp.Attempts())
		assert.Equal(t, 0, resp.Hedges())
		assert.Equal(t, 0.0, metricSum(telemetry.MetricNetworkHedgedRequestTotal, map[string]string{
			"upstream": "att-nested-ctx-rpc1",
			"category": "eth_getLogs",
		})-hedgedBefore, "nested forward must not inherit enclosing hedge attempt index")
		assert.Equal(t, 1.0, metricSum(telemetry.MetricUpstreamAttemptOutcomeTotal, map[string]string{
			"upstream": "att-nested-ctx-rpc1",
			"category": "eth_getLogs",
			"is_hedge": "false",
		})-outcomePrimaryBefore)
		assert.Equal(t, 0.0, metricSum(telemetry.MetricUpstreamAttemptOutcomeTotal, map[string]string{
			"upstream": "att-nested-ctx-rpc1",
			"category": "eth_getLogs",
			"is_hedge": "true",
		})-outcomeHedgeBefore)

		attLog := subReq.ExecState().UpstreamAttemptLog()
		require.Len(t, attLog, 1)
		assert.Equal(t, 1, attLog[0].AttemptIdx)
		assert.False(t, attLog[0].IsHedge)
		assert.Equal(t, common.SelectionReasonPrimary, attLog[0].Reason)
	})

	t.Run("network hedge leg spawning eth_getLogs split sub-requests", func(t *testing.T) {
		util.ResetGock()
		defer util.ResetGock()
		util.SetupMocksForEvmStatePoller()

		// Primary leg on rpc1 stalls so the network hedge fires to rpc2.
		gock.New("http://rpc1.localhost").
			Post("").
			Times(1).
			Filter(func(r *http.Request) bool {
				return strings.Contains(util.SafeReadBody(r), "eth_getLogs")
			}).
			Reply(200).
			Delay(250 * time.Millisecond).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  []interface{}{},
			})

		// Hedge leg selects rpc2, whose GetLogsAutoSplittingRangeThreshold=2 splits
		// [0x1, 0x4] into two nested Network.Forward sub-requests ([0x1,0x2] and [0x3,0x4]).
		gock.New("http://rpc2.localhost").
			Post("").
			Times(1).
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_getLogs") &&
					strings.Contains(body, `"fromBlock":"0x1"`) &&
					strings.Contains(body, `"toBlock":"0x2"`)
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  []interface{}{map[string]interface{}{"blockNumber": "0x1", "logIndex": "0x0"}},
			})

		gock.New("http://rpc2.localhost").
			Post("").
			Times(1).
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_getLogs") &&
					strings.Contains(body, `"fromBlock":"0x3"`) &&
					strings.Contains(body, `"toBlock":"0x4"`)
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  []interface{}{map[string]interface{}{"blockNumber": "0x3", "logIndex": "0x0"}},
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupTestNetwork(t, ctx, []*common.UpstreamConfig{{
			Id:       "att-split-hedge-rpc1",
			Endpoint: "http://rpc1.localhost",
			Type:     common.UpstreamTypeEvm,
			Evm:      &common.EvmUpstreamConfig{ChainId: 123},
		}, {
			Id:       "att-split-hedge-rpc2",
			Endpoint: "http://rpc2.localhost",
			Type:     common.UpstreamTypeEvm,
			Evm: &common.EvmUpstreamConfig{
				ChainId:                            123,
				GetLogsAutoSplittingRangeThreshold: 2,
			},
		}}, &common.NetworkConfig{
			Architecture: common.ArchitectureEvm,
			Evm:          &common.EvmNetworkConfig{ChainId: 123},
			Failsafe: []*common.FailsafeConfig{{
				MatchMethod: "*",
				Hedge: &common.HedgePolicyConfig{
					MaxCount: 1,
					Delay:    common.NewStaticDuration(15 * time.Millisecond),
				},
			}},
		})

		var rpc2 common.Upstream
		for _, u := range network.AllUpstreams() {
			if u.Id() == "att-split-hedge-rpc2" {
				rpc2 = u
				break
			}
		}
		require.NotNil(t, rpc2)

		hedgedRpc2Before := metricSum(telemetry.MetricNetworkHedgedRequestTotal, map[string]string{
			"upstream": "att-split-hedge-rpc2",
			"category": "eth_getLogs",
		})
		outcomePrimaryRpc2Before := metricSum(telemetry.MetricUpstreamAttemptOutcomeTotal, map[string]string{
			"upstream": "att-split-hedge-rpc2",
			"category": "eth_getLogs",
			"is_hedge": "false",
		})
		outcomeHedgeRpc2Before := metricSum(telemetry.MetricUpstreamAttemptOutcomeTotal, map[string]string{
			"upstream": "att-split-hedge-rpc2",
			"category": "eth_getLogs",
			"is_hedge": "true",
		})
		trackerReqsBefore := network.metricsTracker.GetUpstreamMethodMetrics(rpc2, "eth_getLogs", common.DataFinalityStateAll).RequestsTotal.Load()

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x1","toBlock":"0x4"}]}`))
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		require.NoError(t, err)
		require.NotNil(t, resp)
		defer resp.Release()

		assert.Equal(t, 1.0, metricSum(telemetry.MetricNetworkHedgedRequestTotal, map[string]string{
			"upstream": "att-split-hedge-rpc2",
			"category": "eth_getLogs",
		})-hedgedRpc2Before, "only the parent hedge leg counts as a network hedge, not the 2 split sub-requests")
		assert.Equal(t, 2.0, metricSum(telemetry.MetricUpstreamAttemptOutcomeTotal, map[string]string{
			"upstream": "att-split-hedge-rpc2",
			"category": "eth_getLogs",
			"is_hedge": "false",
		})-outcomePrimaryRpc2Before, "both split sub-requests must record is_hedge=false")
		assert.Equal(t, 0.0, metricSum(telemetry.MetricUpstreamAttemptOutcomeTotal, map[string]string{
			"upstream": "att-split-hedge-rpc2",
			"category": "eth_getLogs",
			"is_hedge": "true",
		})-outcomeHedgeRpc2Before, "split sub-requests must not inherit is_hedge=true")
		assert.Equal(t, trackerReqsBefore+2, network.metricsTracker.GetUpstreamMethodMetrics(rpc2, "eth_getLogs", common.DataFinalityStateAll).RequestsTotal.Load(),
			"health tracker must record both split sub-requests as non-hedge calls")
	})
}
