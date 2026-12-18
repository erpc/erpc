package upstream

import (
	"context"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/erpc/erpc/common"
)

// countingSlowProxy wraps a TCP forwarder with configurable per-read latency
// and tracks total/peak TCP connections opened by the Redis client.
type countingSlowProxy struct {
	ln          net.Listener
	delay       atomic.Int64
	activeConns atomic.Int64
	peakConns   atomic.Int64
	totalConns  atomic.Int64
}

func newCountingSlowProxy(t testing.TB, target string, initialDelay time.Duration) *countingSlowProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	p := &countingSlowProxy{ln: ln}
	p.delay.Store(int64(initialDelay))
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			p.totalConns.Add(1)
			cur := p.activeConns.Add(1)
			for {
				prev := p.peakConns.Load()
				if cur <= prev || p.peakConns.CompareAndSwap(prev, cur) {
					break
				}
			}
			go func(client net.Conn) {
				defer func() {
					_ = client.Close()
					p.activeConns.Add(-1)
				}()
				srv, err := net.Dial("tcp", target)
				if err != nil {
					return
				}
				defer func() { _ = srv.Close() }()
				go func() {
					_, _ = io.Copy(client, srv)
					_ = client.Close()
				}()
				buf := make([]byte, 32*1024)
				for {
					n, rerr := client.Read(buf)
					if n > 0 {
						if d := time.Duration(p.delay.Load()); d > 0 {
							time.Sleep(d)
						}
						if _, werr := srv.Write(buf[:n]); werr != nil {
							return
						}
					}
					if rerr != nil {
						return
					}
				}
			}(c)
		}
	}()
	return p
}

func (p *countingSlowProxy) Addr() string { return p.ln.Addr().String() }

func TestRedisRateLimitCache_BurstCoalescesAndBoundsConnectionsAndGoroutines(t *testing.T) {
	const (
		poolSize       = 4
		numBudgets     = 8
		callsPerBudget = 200 // within per-budget remoteAdmissionCap(4)=256
		totalCalls     = numBudgets * callsPerBudget
		proxyDelay     = 5 * time.Millisecond
		getTimeout     = 250 * time.Millisecond
	)

	m := miniredis.RunT(t)
	proxy := newCountingSlowProxy(t, m.Addr(), proxyDelay)

	budgetsCfg := make([]*common.RateLimitBudgetConfig, numBudgets)
	for i := range numBudgets {
		budgetsCfg[i] = &common.RateLimitBudgetConfig{
			Id: fmt.Sprintf("burst-budget-%d", i),
			Rules: []*common.RateLimitRuleConfig{{
				Method:   "*",
				MaxCount: 100_000,
				Period:   common.RateLimitPeriodHour,
			}},
		}
	}

	cfg := &common.RateLimiterConfig{
		Store: &common.RateLimitStoreConfig{
			Driver: "redis",
			Redis: &common.RedisConnectorConfig{
				Addr:         proxy.Addr(),
				ConnPoolSize: poolSize,
				GetTimeout:   common.Duration(getTimeout),
			},
			CacheKeyPrefix: "burst_test_",
			OnFailure:      common.RateLimitStoreFailureDeny,
		},
		Budgets: budgetsCfg,
	}
	require.NoError(t, cfg.SetDefaults())
	require.NoError(t, cfg.Validate())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logger := zerolog.Nop()
	reg, err := NewRateLimitersRegistry(ctx, cfg, &logger)
	require.NoError(t, err)
	rc, ok := reg.GetCache().(*redisRateLimitCache)
	require.True(t, ok, "redis store must use redisRateLimitCache")

	budgets := make([]*RateLimiterBudget, numBudgets)
	for i := range numBudgets {
		budgets[i], err = reg.GetBudget(budgetsCfg[i].Id)
		require.NoError(t, err)
	}

	// Without cross-goroutine pipelining, 2000 calls at 5ms RTT across 4 conns
	// takes >= 2.5s and triggers widespread timeouts under a 250ms getTimeout.
	// With opportunistic batching (up to 64 ops/pipeline), all 2000 calls
	// complete well inside 250ms with zero store failures and <= 4 TCP conns.
	var admitted atomic.Int64
	var wg sync.WaitGroup
	start := time.Now()
	for i := range numBudgets {
		b := budgets[i]
		for range callsPerBudget {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ok, err := b.TryAcquirePermit(ctx, "proj", nil, "eth_call", "", "", "", "upstream")
				require.NoError(t, err)
				if ok {
					admitted.Add(1)
				}
			}()
		}
	}
	wg.Wait()
	elapsed := time.Since(start)

	// Under OnFailure: deny, any limit_timeout or admission_full would deny.
	require.Equal(t, int64(totalCalls), admitted.Load(),
		"all %d burst checks across %d budgets must succeed via pipeline batching (elapsed=%v)", totalCalls, numBudgets, elapsed)

	// Hard connection cap: never exceeds connPoolSize (allow +1 for the initial Ping conn).
	require.LessOrEqual(t, proxy.peakConns.Load(), int64(poolSize),
		"peak active TCP connections must stay <= poolSize=%d (saw %d)", poolSize, proxy.peakConns.Load())

	// Hard worker cap: background workers across all budgets combined <= poolSize.
	rc.mu.Lock()
	liveWorkers := rc.workers
	pendingLen := len(rc.pending)
	rc.mu.Unlock()
	require.LessOrEqual(t, liveWorkers, poolSize, "worker goroutines must stay <= poolSize")
	require.Zero(t, pendingLen, "pending queue must be empty after burst")

	// Exact Redis accounting: sum of all burst_test_* counters must equal totalCalls.
	var redisSum int64
	for _, k := range m.Keys() {
		val, err := m.Get(k)
		require.NoError(t, err)
		var n int64
		_, err = fmt.Sscanf(val, "%d", &n)
		require.NoError(t, err)
		redisSum += n
	}
	require.Equal(t, int64(totalCalls), redisSum, "Redis must have recorded every single check")

	// Clean shutdown drains workers without hanging.
	require.NoError(t, rc.Close())
}

func TestRedisRateLimitCache_TimeoutSkipsQueuedOpsAndDrainsCleanly(t *testing.T) {
	const (
		poolSize   = 2
		proxyDelay = 250 * time.Millisecond
		getTimeout = 40 * time.Millisecond
		burstSize  = 100
	)

	m := miniredis.RunT(t)
	proxy := newCountingSlowProxy(t, m.Addr(), proxyDelay)

	cfg := &common.RateLimiterConfig{
		Store: &common.RateLimitStoreConfig{
			Driver: "redis",
			Redis: &common.RedisConnectorConfig{
				Addr:         proxy.Addr(),
				ConnPoolSize: poolSize,
				GetTimeout:   common.Duration(getTimeout),
			},
			CacheKeyPrefix: "timeout_skip_",
			OnFailure:      common.RateLimitStoreFailureDeny,
		},
		Budgets: []*common.RateLimitBudgetConfig{{
			Id: "slow-budget",
			Rules: []*common.RateLimitRuleConfig{{
				Method:   "*",
				MaxCount: 100_000,
				Period:   common.RateLimitPeriodHour,
			}},
		}},
	}
	require.NoError(t, cfg.SetDefaults())
	require.NoError(t, cfg.Validate())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logger := zerolog.Nop()
	reg, err := NewRateLimitersRegistry(ctx, cfg, &logger)
	require.NoError(t, err)
	rc := reg.GetCache().(*redisRateLimitCache)
	budget, err := reg.GetBudget("slow-budget")
	require.NoError(t, err)

	var admitted atomic.Int64
	var wg sync.WaitGroup
	start := time.Now()
	for range burstSize {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := budget.TryAcquirePermit(ctx, "proj", nil, "eth_call", "", "", "", "upstream")
			require.NoError(t, err)
			if ok {
				admitted.Add(1)
			}
		}()
	}
	wg.Wait()
	callerElapsed := time.Since(start)

	// Every caller times out at ~40ms (well below the 250ms proxy delay) and is
	// denied under OnFailure: deny.
	require.Zero(t, admitted.Load())
	require.Less(t, callerElapsed, proxyDelay, "callers must return near getTimeout, not wait for slow Redis")

	// Wait for the <= poolSize in-flight workers to finish their slow round-trip.
	require.Eventually(t, func() bool {
		return len(budget.admission) == 0
	}, 2*time.Second, 10*time.Millisecond, "admission slots must drain right after in-flight workers finish")

	// Queued ops that timed out before dispatch must have been skipped, so
	// Redis received far fewer increments than burstSize.
	var redisSum int64
	for _, k := range m.Keys() {
		val, err := m.Get(k)
		require.NoError(t, err)
		var n int64
		_, err = fmt.Sscanf(val, "%d", &n)
		require.NoError(t, err)
		redisSum += n
	}
	require.Less(t, redisSum, int64(burstSize), "timed-out queued ops must be skipped instead of hitting Redis")
	require.LessOrEqual(t, proxy.peakConns.Load(), int64(poolSize), "TCP connections must never exceed poolSize")

	require.NoError(t, rc.Close())
}

func TestRedisRateLimitCache_WireCompatibilityAndOverLimitLocalCache(t *testing.T) {
	m := miniredis.RunT(t)
	proxy := newCountingSlowProxy(t, m.Addr(), 0)

	cfg := &common.RateLimiterConfig{
		Store: &common.RateLimitStoreConfig{
			Driver: "redis",
			Redis: &common.RedisConnectorConfig{
				Addr:         proxy.Addr(),
				ConnPoolSize: 2,
				GetTimeout:   common.Duration(100 * time.Millisecond),
			},
			CacheKeyPrefix: "erpc_rl_",
			OnFailure:      common.RateLimitStoreFailureAllow,
		},
		Budgets: []*common.RateLimitBudgetConfig{{
			Id: "wire-budget",
			Rules: []*common.RateLimitRuleConfig{{
				Method:   "*",
				MaxCount: 3,
				Period:   common.RateLimitPeriodHour,
			}},
		}},
	}
	require.NoError(t, cfg.SetDefaults())
	require.NoError(t, cfg.Validate())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logger := zerolog.Nop()
	reg, err := NewRateLimitersRegistry(ctx, cfg, &logger)
	require.NoError(t, err)
	budget, err := reg.GetBudget("wire-budget")
	require.NoError(t, err)

	// 3 allowed, 4th exceeds limit and seeds freecache over-limit cache.
	require.Equal(t, int64(3), admitted(t, budget, 4, false))

	keys := m.Keys()
	require.Len(t, keys, 1)
	require.Contains(t, keys[0], "erpc_rl_wire-budget_")
	require.Greater(t, m.TTL(keys[0]), time.Duration(0), "rate-limit key must have a positive TTL")
	valBefore, err := m.Get(keys[0])
	require.NoError(t, err)
	require.Equal(t, "4", valBefore)

	// Subsequent calls in the same window must deny from freecache without
	// incrementing Redis.
	require.Equal(t, int64(0), admitted(t, budget, 10, false))
	valAfter, err := m.Get(keys[0])
	require.NoError(t, err)
	require.Equal(t, "4", valAfter, "over-limit local cache must skip Redis")
}
