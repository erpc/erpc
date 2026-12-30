package evm

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type namedTestConnector struct {
	data.Connector
	id string
}

func (c *namedTestConnector) Id() string             { return c.id }
func (c *namedTestConnector) Unwrap() data.Connector { return c.Connector }

func TestUpstreamPreForward_EthGetLogs_SkipsCacheReadOnSplitPieces(t *testing.T) {
	ctx := context.Background()
	nop := zerolog.Nop()

	newCache := func(t *testing.T, conns ...data.Connector) *EvmJsonRpcCache {
		t.Helper()
		policies := make([]*data.CachePolicy, 0, len(conns))
		for _, conn := range conns {
			p, err := data.NewCachePolicy(&common.CachePolicyConfig{
				Network:   "*",
				Method:    "eth_getLogs",
				Connector: conn.Id(),
				Finality:  common.DataFinalityStateFinalized,
			}, conn)
			require.NoError(t, err)
			policies = append(policies, p)
		}
		return &EvmJsonRpcCache{
			policies: policies,
			logger:   &nop,
		}
	}

	wrapFailsafe := func(t *testing.T, id string, conn data.Connector) data.Connector {
		t.Helper()
		fc, err := data.NewFailsafeConnector(ctx, &nop, &namedTestConnector{Connector: conn, id: id}, nil, nil)
		require.NoError(t, err)
		return fc
	}

	u := common.NewFakeUpstream("rpc-small")
	u.Config().Evm = &common.EvmUpstreamConfig{GetLogsAutoSplittingRangeThreshold: 2}

	run := func(t *testing.T, cache *EvmJsonRpcCache, parentSkip string) ([]string, []string) {
		t.Helper()
		var mu sync.Mutex
		var skips []string
		var pins []string

		n := &queryTestNetwork{
			cfg: &common.NetworkConfig{Evm: &common.EvmNetworkConfig{GetLogsSplitConcurrency: 2}},
			forwardFn: func(_ context.Context, r *common.NormalizedRequest) (*common.NormalizedResponse, error) {
				mu.Lock()
				skips = append(skips, r.Directives().SkipCacheRead)
				pins = append(pins, r.Directives().UseUpstream)
				mu.Unlock()
				return covLogsResult(`[]`), nil
			},
		}

		rq := createTestRequest(map[string]interface{}{"fromBlock": "0x1", "toBlock": "0x6"})
		rq.SetNetwork(n)
		rq.SetCacheDal(cache)
		rq.SetDirectives(&common.RequestDirectives{SkipCacheRead: parentSkip})

		handled, resp, err := upstreamPreForward_eth_getLogs(ctx, n, u, rq)
		require.NoError(t, err)
		require.True(t, handled)
		require.NotNil(t, resp)
		assert.Equal(t, parentSkip, rq.Directives().SkipCacheRead, "parent directives must remain unmodified")
		return skips, pins
	}

	t.Run("range-store only skips cache completely on split pieces", func(t *testing.T) {
		rangeConn := wrapFailsafe(t, "range-store", newHeadReportingConnector("range-store", 100, true))
		skips, pins := run(t, newCache(t, rangeConn), "")
		assert.Equal(t, []string{"true", "true", "true"}, skips)
		assert.Equal(t, []string{"rpc-small", "rpc-small", "rpc-small"}, pins)
	})

	t.Run("writable exact-key cache stays readable for cached sub-ranges", func(t *testing.T) {
		kvConn := wrapFailsafe(t, "memory-kv", plainConnector("memory-kv"))
		skips, _ := run(t, newCache(t, kvConn), "")
		assert.Equal(t, []string{"", "", ""}, skips)
	})

	t.Run("hybrid cache skips range-store connectors and keeps exact-key cache readable", func(t *testing.T) {
		rangeConn := wrapFailsafe(t, "range-store", newHeadReportingConnector("range-store", 100, true))
		kvConn := wrapFailsafe(t, "memory-kv", plainConnector("memory-kv"))
		skips, _ := run(t, newCache(t, rangeConn, kvConn), "conn-a")
		assert.Equal(t, []string{"conn-a|range-store", "conn-a|range-store", "conn-a|range-store"}, skips)
	})
}

func TestExecuteGetLogsSubRequests_NetworkBulkheadCapsConcurrentRequests(t *testing.T) {
	ctx := context.Background()
	const perReq = 2
	const netCap = perReq * 2 // 4

	var inFlight atomic.Int32
	var peak atomic.Int32
	entered := make(chan struct{}, netCap*4)
	release := make(chan struct{})

	netA := &queryTestNetwork{
		cfg: &common.NetworkConfig{Evm: &common.EvmNetworkConfig{GetLogsSplitConcurrency: perReq}},
		forwardFn: func(_ context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
			cur := inFlight.Add(1)
			for {
				prev := peak.Load()
				if cur <= prev || peak.CompareAndSwap(prev, cur) {
					break
				}
			}
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
			inFlight.Add(-1)
			return covLogsResult(`[]`), nil
		},
	}

	netB := &queryTestNetwork{
		cfg: &common.NetworkConfig{Evm: &common.EvmNetworkConfig{GetLogsSplitConcurrency: perReq}},
		forwardFn: func(_ context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
			return covLogsResult(`[]`), nil
		},
	}

	subs := []ethGetLogsSubRequest{
		{fromBlock: 1, toBlock: 2},
		{fromBlock: 3, toBlock: 4},
		{fromBlock: 5, toBlock: 6},
		{fromBlock: 7, toBlock: 8},
	}

	var wg sync.WaitGroup
	errs := make(chan error, 6)
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := createTestRequest(map[string]interface{}{"fromBlock": "0x1", "toBlock": "0x8"})
			_, _, err := executeGetLogsSubRequests(ctx, netA, req, subs, "true", "")
			errs <- err
		}()
	}

	// Wait until network A's bulkhead is saturated at netCap.
	for range netCap {
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for network A bulkhead to fill")
		}
	}
	time.Sleep(30 * time.Millisecond)
	assert.Equal(t, int32(netCap), inFlight.Load(), "in-flight sub-requests must stay capped at network bulkhead")
	assert.LessOrEqual(t, peak.Load(), int32(netCap), "peak concurrency must never exceed 2x per-request cap")

	// Unrelated network B must complete immediately while network A is saturated.
	doneB := make(chan error, 1)
	go func() {
		req := createTestRequest(map[string]interface{}{"fromBlock": "0x1", "toBlock": "0x4"})
		_, _, err := executeGetLogsSubRequests(ctx, netB, req, subs[:2], "true", "")
		doneB <- err
	}()
	select {
	case err := <-doneB:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("network B was starved by network A's split bulkhead")
	}

	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	assert.Equal(t, int32(netCap), peak.Load())
}

// One caller's backlog must not starve another caller: free network slots go
// user by user, then client batch by client batch.
func TestExecuteGetLogsSubRequests_NetworkSlotsTakeTurnsByUserThenBatch(t *testing.T) {
	ctx := context.Background()
	const netCap = 2
	const floodRequests, floodPieces = 40, 10

	var floodServed atomic.Int32
	n := &queryTestNetwork{
		cfg: &common.NetworkConfig{Evm: &common.EvmNetworkConfig{
			GetLogsSplitConcurrency:        1,
			GetLogsSplitNetworkConcurrency: netCap,
		}},
		forwardFn: func(_ context.Context, r *common.NormalizedRequest) (*common.NormalizedResponse, error) {
			time.Sleep(5 * time.Millisecond)
			if r.ClientBatch() != nil {
				floodServed.Add(1)
			}
			return covLogsResult(`[]`), nil
		},
	}
	pieces := func(k int) []ethGetLogsSubRequest {
		out := make([]ethGetLogsSubRequest, k)
		for i := range out {
			out[i] = ethGetLogsSubRequest{fromBlock: int64(i*100 + 1), toBlock: int64(i*100 + 100)}
		}
		return out
	}
	request := func(user string, batch *common.ClientBatch) *common.NormalizedRequest {
		req := createTestRequest(map[string]interface{}{"fromBlock": "0x1", "toBlock": "0x3e8"})
		req.SetUser(&common.User{Id: user})
		req.SetClientBatch(batch)
		return req
	}

	// One public batch of 40 requests, 10 pieces each, queues 400 pieces on 2 slots.
	batch := common.NewClientBatch()
	var flood sync.WaitGroup
	for range floodRequests {
		flood.Add(1)
		go func() {
			defer flood.Done()
			_, _, err := executeGetLogsSubRequests(ctx, n, request("public", batch), pieces(floodPieces), "true", "")
			assert.NoError(t, err)
		}()
	}
	require.Eventually(t, func() bool { return floodServed.Load() >= 2*netCap }, 3*time.Second, time.Millisecond)

	for _, tc := range []struct{ name, user string }{
		{"another user", "paying"},
		{"same user, another request", "public"},
	} {
		before := floodServed.Load()
		_, _, err := executeGetLogsSubRequests(ctx, n, request(tc.user, nil), pieces(2), "true", "")
		require.NoError(t, err, tc.name)
		// FIFO slots made this caller wait behind about 38 queued flood pieces.
		assert.LessOrEqual(t, floodServed.Load()-before, int32(3*netCap),
			"%s: the flood took more than its turns while this caller waited", tc.name)
	}
	assert.Less(t, floodServed.Load(), int32(floodRequests*floodPieces), "the flood must still be queued after the other callers finished")
	flood.Wait()
	assert.Equal(t, int32(floodRequests*floodPieces), floodServed.Load())
}

func TestExecuteGetLogsSubRequests_ContextCancellationStopsWaitingForSlot(t *testing.T) {
	const perReq = 1
	const netCap = perReq * 2 // 2

	blockerEntered := make(chan struct{}, netCap)
	releaseBlocker := make(chan struct{})
	var victimForwards atomic.Int32

	netA := &queryTestNetwork{
		cfg: &common.NetworkConfig{Evm: &common.EvmNetworkConfig{GetLogsSplitConcurrency: perReq}},
		forwardFn: func(_ context.Context, r *common.NormalizedRequest) (*common.NormalizedResponse, error) {
			if r.Directives().UseUpstream == "victim" {
				victimForwards.Add(1)
				return covLogsResult(`[]`), nil
			}
			blockerEntered <- struct{}{}
			<-releaseBlocker
			return covLogsResult(`[]`), nil
		},
	}

	// Fill all netCap slots with two slow callers.
	var blockers sync.WaitGroup
	for range netCap {
		blockers.Add(1)
		go func() {
			defer blockers.Done()
			req := createTestRequest(map[string]interface{}{"fromBlock": "0x1", "toBlock": "0x2"})
			_, _, _ = executeGetLogsSubRequests(context.Background(), netA, req, []ethGetLogsSubRequest{{fromBlock: 1, toBlock: 2}}, "true", "blocker")
		}()
	}
	for range netCap {
		select {
		case <-blockerEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out filling bulkhead")
		}
	}

	// Victim arrives while bulkhead is full, then cancels.
	victimCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	manySubs := make([]ethGetLogsSubRequest, 20)
	for i := range manySubs {
		manySubs[i] = ethGetLogsSubRequest{fromBlock: int64(i*2 + 1), toBlock: int64(i*2 + 2)}
	}
	victimReq := createTestRequest(map[string]interface{}{"fromBlock": "0x1", "toBlock": "0x28"})
	start := time.Now()
	_, _, err := executeGetLogsSubRequests(victimCtx, netA, victimReq, manySubs, "true", "victim")
	elapsed := time.Since(start)

	require.Error(t, err)
	assert.True(t, errors.Is(err, context.DeadlineExceeded), "want DeadlineExceeded, got %v", err)
	assert.Less(t, elapsed, time.Second, "cancelled split must exit immediately without waiting for bulkhead")
	assert.Zero(t, victimForwards.Load(), "no sub-request should be dispatched after slot wait cancels")

	// Release blockers and verify bulkhead slots were not leaked.
	close(releaseBlocker)
	blockers.Wait()

	afterReq := createTestRequest(map[string]interface{}{"fromBlock": "0x1", "toBlock": "0x2"})
	_, _, err = executeGetLogsSubRequests(context.Background(), netA, afterReq, []ethGetLogsSubRequest{{fromBlock: 1, toBlock: 2}}, "true", "victim")
	require.NoError(t, err)
	assert.Equal(t, int32(1), victimForwards.Load())
}

func TestExecuteGetLogsSubRequests_CacheHeadSplitIntoUpstreamSplitDoesNotDeadlock(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	const perReq = 1
	const netCap = perReq * 2 // 2

	var innerInFlight atomic.Int32
	var innerPeak atomic.Int32

	u := common.NewFakeUpstream("rpc-small")
	u.Config().Evm = &common.EvmUpstreamConfig{GetLogsAutoSplittingRangeThreshold: 2}

	var n *queryTestNetwork
	n = &queryTestNetwork{
		cfg: &common.NetworkConfig{Evm: &common.EvmNetworkConfig{GetLogsSplitConcurrency: perReq}},
		forwardFn: func(fctx context.Context, r *common.NormalizedRequest) (*common.NormalizedResponse, error) {
			// Piece pinned to upstream represents the leaf call after upstreamPreForward_eth_getLogs.
			if r.Directives().UseUpstream == u.Id() {
				cur := innerInFlight.Add(1)
				for {
					prev := innerPeak.Load()
					if cur <= prev || innerPeak.CompareAndSwap(prev, cur) {
						break
					}
				}
				time.Sleep(10 * time.Millisecond)
				innerInFlight.Add(-1)
				return covLogsResult(`[]`), nil
			}
			// Outer cache-head split piece 2 (blocks 11..18) fans out via upstreamPreForward_eth_getLogs.
			handled, resp, err := upstreamPreForward_eth_getLogs(fctx, n, u, r)
			if handled {
				return resp, err
			}
			return covLogsResult(`[]`), nil
		},
	}

	outerSubs := []ethGetLogsSubRequest{
		{fromBlock: 1, toBlock: 10},  // cached prefix
		{fromBlock: 11, toBlock: 18}, // uncached tail -> splits into 4 upstream pieces
	}

	var wg sync.WaitGroup
	errs := make(chan error, 6)
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := createTestRequest(map[string]interface{}{"fromBlock": "0x1", "toBlock": "0x12"})
			_, _, err := executeGetLogsSubRequestsWithBulkhead(ctx, n, req, outerSubs, "", "", false)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	assert.LessOrEqual(t, innerPeak.Load(), int32(netCap), "inner upstream split pieces must still obey per-network bulkhead")
	assert.GreaterOrEqual(t, innerPeak.Load(), int32(1))
}

func TestExecuteTraceFilterSubRequests_NetworkBulkheadAndContextCancel(t *testing.T) {
	const tracePerReq = 1
	const traceNetCap = tracePerReq * 2 // 2

	var inFlight atomic.Int32
	var peak atomic.Int32
	entered := make(chan struct{}, traceNetCap*4)
	release := make(chan struct{})

	n := &queryTestNetwork{
		cfg: &common.NetworkConfig{Evm: &common.EvmNetworkConfig{
			// Distinct concurrencies verify eth_getLogs and trace_filter keep independent bulkheads.
			GetLogsSplitConcurrency:     5,
			TraceFilterSplitConcurrency: tracePerReq,
		}},
		forwardFn: func(_ context.Context, r *common.NormalizedRequest) (*common.NormalizedResponse, error) {
			method, _ := r.Method()
			if method == "eth_getLogs" {
				return covLogsResult(`[]`), nil
			}
			cur := inFlight.Add(1)
			for {
				prev := peak.Load()
				if cur <= prev || peak.CompareAndSwap(prev, cur) {
					break
				}
			}
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
			inFlight.Add(-1)
			return covLogsResult(`[]`), nil
		},
	}

	subs := []traceFilterSubRequest{
		{method: "trace_filter", fromBlock: 1, toBlock: 2},
		{method: "trace_filter", fromBlock: 3, toBlock: 4},
	}

	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"trace_filter","params":[{"fromBlock":"0x1","toBlock":"0x4"}]}`))
			_, _, err := executeTraceFilterSubRequests(context.Background(), n, req, subs, "true")
			errs <- err
		}()
	}

	for range traceNetCap {
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out filling trace_filter bulkhead")
		}
	}
	time.Sleep(30 * time.Millisecond)
	assert.Equal(t, int32(traceNetCap), inFlight.Load())

	// eth_getLogs on the same network must not be blocked by trace_filter's bulkhead or thrash its cap.
	logsReq := createTestRequest(map[string]interface{}{"fromBlock": "0x1", "toBlock": "0x2"})
	_, _, err := executeGetLogsSubRequests(context.Background(), n, logsReq, []ethGetLogsSubRequest{{fromBlock: 1, toBlock: 2}}, "true", "")
	require.NoError(t, err)

	// Cancelled trace_filter caller exits promptly while bulkhead is full.
	cancelCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	victimReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":2,"method":"trace_filter","params":[{"fromBlock":"0x1","toBlock":"0x4"}]}`))
	_, _, err = executeTraceFilterSubRequests(cancelCtx, n, victimReq, subs, "true")
	require.Error(t, err)
	assert.True(t, errors.Is(err, context.DeadlineExceeded), "want DeadlineExceeded, got %v", err)

	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	assert.Equal(t, int32(traceNetCap), peak.Load())
}
