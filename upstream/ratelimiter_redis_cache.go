package upstream

import (
	"context"
	"errors"
	randv2 "math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coocood/freecache"
	pb "github.com/envoyproxy/go-control-plane/envoy/service/ratelimit/v3"
	"github.com/envoyproxy/ratelimit/src/config"
	"github.com/envoyproxy/ratelimit/src/limiter"
	"github.com/envoyproxy/ratelimit/src/stats"
	"github.com/envoyproxy/ratelimit/src/utils"
	goredis "github.com/redis/go-redis/v9"
)

const (
	rlRedisDefaultMaxBatchOps = 64
	rlRedisWorkerIdleTimeout  = 10 * time.Second
	rlRedisMinSocketTimeout   = 2 * time.Second
)

var (
	errRateLimiterAdmissionFull = errors.New("rate limiter queue full")
	errRateLimiterStoreClosed   = errors.New("rate limiter store closed")
)

// contextRateLimitCache is implemented by remote rate-limit caches that honor
// caller context deadlines directly without spawning a goroutine per request.
//
// When onWireDone is non-nil, the cache guarantees onWireDone is invoked once
// any Redis I/O initiated for the call finishes (or before returning if the
// call never reached the wire, e.g. local over-limit cache hit or pre-dispatch
// cancellation).
type contextRateLimitCache interface {
	DoLimitContext(
		ctx context.Context,
		request *pb.RateLimitRequest,
		limits []*config.RateLimit,
		onWireDone func(),
	) ([]*pb.RateLimitResponse_DescriptorStatus, error)
}

type rlKeyCmd struct {
	descriptorIdx int
	key           string
	hits          uint64
	expSec        int64
}

const (
	opQueued    int32 = 0
	opInFlight  int32 = 1
	opCancelled int32 = 2
)

type rlBatchOp struct {
	cmds       []rlKeyCmd
	results    []uint64
	done       chan error
	onWireDone func()
	state      atomic.Int32
}

func (op *rlBatchOp) finish(err error) {
	if op.onWireDone != nil {
		op.onWireDone()
	}
	op.done <- err
}

// redisRateLimitCache implements limiter.RateLimitCache and
// contextRateLimitCache over a bounded go-redis pool with zero-delay
// opportunistic cross-goroutine pipeline batching.
//
// At low concurrency, an available worker immediately flushes a single check
// with zero artificial batching window. Under burst concurrency (when all
// poolSize workers are busy), incoming checks wait in a bounded FIFO queue and
// the first finishing worker coalesces up to maxBatchOps checks into one Redis
// pipeline over one TCP connection.
//
// Invariants:
//   - Physical TCP connections are bounded by connPoolSize (go-redis
//     MaxActiveConns == PoolSize).
//   - Background worker goroutines are bounded by connPoolSize across all
//     budgets combined (no goroutine-per-request spawning).
//   - Callers return promptly when ctx expires; checks still queued when ctx
//     expires are marked cancelled and skipped without touching Redis.
//   - Redis keys, TTLs, and freecache over-limit short-circuiting are
//     wire-identical to envoyproxy/ratelimit's fixedRateLimitCacheImpl.
type redisRateLimitCache struct {
	client                     *goredis.Client
	base                       *limiter.BaseRateLimiter
	expirationJitterMaxSeconds int64

	maxActive     int
	maxBatchOps   int
	maxPending    int
	socketTimeout time.Duration

	mu      sync.Mutex
	closed  bool
	workers int
	busy    int
	pending []*rlBatchOp

	wakeCh  chan struct{}
	closeCh chan struct{}
	wg      sync.WaitGroup
}

func newRedisRateLimitCache(
	client *goredis.Client,
	poolSize int,
	maxTimeout time.Duration,
	expirationJitterMaxSeconds int64,
	nearLimitRatio float32,
	cacheKeyPrefix string,
	statsManager stats.Manager,
) *redisRateLimitCache {
	if poolSize <= 0 {
		poolSize = 8
	}
	maxPending := max(remoteAdmissionCap(poolSize)*2, 4096)
	socketTimeout := max(rlRedisMinSocketTimeout, maxTimeout)

	return &redisRateLimitCache{
		client: client,
		// Pass jitterMax=0 to BaseRateLimiter; we draw expiry jitter lock-free
		// via math/rand/v2 instead of a global locked rand.Source.
		base: limiter.NewBaseRateLimit(
			utils.NewTimeSourceImpl(),
			nil,
			0,
			freecache.NewCache(overLimitCacheBytes),
			nearLimitRatio,
			cacheKeyPrefix,
			statsManager,
		),
		expirationJitterMaxSeconds: expirationJitterMaxSeconds,
		maxActive:                  poolSize,
		maxBatchOps:                rlRedisDefaultMaxBatchOps,
		maxPending:                 maxPending,
		socketTimeout:              socketTimeout,
		wakeCh:                     make(chan struct{}, poolSize),
		closeCh:                    make(chan struct{}),
	}
}

// DoLimit satisfies limiter.RateLimitCache for callers without error handling.
func (c *redisRateLimitCache) DoLimit(
	ctx context.Context,
	request *pb.RateLimitRequest,
	limits []*config.RateLimit,
) []*pb.RateLimitResponse_DescriptorStatus {
	statuses, err := c.DoLimitContext(ctx, request, limits, nil)
	if err != nil {
		return nil
	}
	return statuses
}

// DoLimitContext evaluates request against Redis using opportunistic pipeline
// batching and honors ctx cancellation while waiting.
func (c *redisRateLimitCache) DoLimitContext(
	ctx context.Context,
	request *pb.RateLimitRequest,
	limits []*config.RateLimit,
	onWireDone func(),
) ([]*pb.RateLimitResponse_DescriptorStatus, error) {
	hitsAddends := utils.GetHitsAddends(request)
	cacheKeys := c.base.GenerateCacheKeys(request, limits, hitsAddends)

	n := len(request.Descriptors)
	isOverLimitWithLocalCache := make([]bool, n)
	var cmds []rlKeyCmd

	for i, ck := range cacheKeys {
		if ck.Key == "" {
			continue
		}
		if c.base.IsOverLimitWithLocalCache(ck.Key) {
			isOverLimitWithLocalCache[i] = true
			continue
		}
		expSec := utils.UnitToDivider(limits[i].Limit.Unit)
		if c.expirationJitterMaxSeconds > 0 {
			expSec += randv2.Int64N(c.expirationJitterMaxSeconds) // #nosec G404 -- non-cryptographic TTL expiry jitter
		}
		if cmds == nil {
			cmds = make([]rlKeyCmd, 0, n-i)
		}
		cmds = append(cmds, rlKeyCmd{
			descriptorIdx: i,
			key:           ck.Key,
			hits:          hitsAddends[i],
			expSec:        expSec,
		})
	}

	results := make([]uint64, n)
	if len(cmds) == 0 {
		if onWireDone != nil {
			onWireDone()
		}
		return c.buildStatuses(cacheKeys, limits, hitsAddends, results, isOverLimitWithLocalCache), nil
	}

	op := &rlBatchOp{
		cmds:       cmds,
		results:    results,
		done:       make(chan error, 1),
		onWireDone: onWireDone,
	}

	if err := c.enqueue(op); err != nil {
		if onWireDone != nil {
			onWireDone()
		}
		return nil, err
	}

	select {
	case err := <-op.done:
		if err != nil {
			return nil, err
		}
	case <-ctx.Done():
		if op.state.CompareAndSwap(opQueued, opCancelled) {
			if onWireDone != nil {
				onWireDone()
			}
		}
		return nil, ctx.Err()
	}

	return c.buildStatuses(cacheKeys, limits, hitsAddends, results, isOverLimitWithLocalCache), nil
}

func (c *redisRateLimitCache) buildStatuses(
	cacheKeys []limiter.CacheKey,
	limits []*config.RateLimit,
	hitsAddends []uint64,
	results []uint64,
	isOverLimitWithLocalCache []bool,
) []*pb.RateLimitResponse_DescriptorStatus {
	statuses := make([]*pb.RateLimitResponse_DescriptorStatus, len(cacheKeys))
	for i, ck := range cacheKeys {
		limitAfter := results[i]
		limitBefore := uint64(0)
		if limitAfter >= hitsAddends[i] {
			limitBefore = limitAfter - hitsAddends[i]
		}
		li := limiter.NewRateLimitInfo(limits[i], limitBefore, limitAfter, 0, 0)
		statuses[i] = c.base.GetResponseDescriptorStatus(ck.Key, li, isOverLimitWithLocalCache[i], hitsAddends[i])
	}
	return statuses
}

func (c *redisRateLimitCache) enqueue(op *rlBatchOp) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errRateLimiterStoreClosed
	}
	if len(c.pending) >= c.maxPending {
		c.mu.Unlock()
		return errRateLimiterAdmissionFull
	}
	c.pending = append(c.pending, op)
	if c.busy == c.workers && c.workers < c.maxActive {
		c.workers++
		c.wg.Add(1)
		go c.worker()
	}
	select {
	case c.wakeCh <- struct{}{}:
	default:
	}
	c.mu.Unlock()
	return nil
}

// popBatchLocked drains up to maxBatchOps non-cancelled ops from the FIFO queue.
// Caller must hold c.mu.
func (c *redisRateLimitCache) popBatchLocked() []*rlBatchOp {
	if len(c.pending) == 0 {
		return nil
	}

	var batch []*rlBatchOp
	consumed := 0
	for consumed < len(c.pending) && len(batch) < c.maxBatchOps {
		op := c.pending[consumed]
		c.pending[consumed] = nil
		consumed++
		if !op.state.CompareAndSwap(opQueued, opInFlight) {
			continue
		}
		if batch == nil {
			rem := len(c.pending) - consumed + 1
			batch = make([]*rlBatchOp, 0, min(rem, c.maxBatchOps))
		}
		batch = append(batch, op)
	}

	if consumed == len(c.pending) {
		c.pending = nil
	} else {
		// Compact remaining slice so popped backing slots are GC'd.
		remaining := len(c.pending) - consumed
		copy(c.pending, c.pending[consumed:])
		for i := remaining; i < len(c.pending); i++ {
			c.pending[i] = nil
		}
		c.pending = c.pending[:remaining]
	}

	return batch
}

func (c *redisRateLimitCache) worker() {
	defer c.wg.Done()
	idleTimer := time.NewTimer(rlRedisWorkerIdleTimeout)
	defer idleTimer.Stop()

	for {
		c.mu.Lock()
		batch := c.popBatchLocked()
		if len(batch) > 0 {
			c.busy++
			c.mu.Unlock()

			c.execBatch(batch)

			c.mu.Lock()
			c.busy--
			c.mu.Unlock()
			continue
		}
		if c.closed {
			c.workers--
			c.mu.Unlock()
			return
		}
		c.mu.Unlock()

		if !idleTimer.Stop() {
			select {
			case <-idleTimer.C:
			default:
			}
		}
		idleTimer.Reset(rlRedisWorkerIdleTimeout)

		select {
		case <-c.wakeCh:
		case <-c.closeCh:
			c.mu.Lock()
			c.workers--
			c.mu.Unlock()
			return
		case <-idleTimer.C:
			c.mu.Lock()
			if len(c.pending) == 0 {
				c.workers--
				c.mu.Unlock()
				return
			}
			c.mu.Unlock()
		}
	}
}

type batchIncrHandle struct {
	opIdx  int
	resIdx int
	cmd    *goredis.IntCmd
}

func (c *redisRateLimitCache) execBatch(batch []*rlBatchOp) {
	execCtx, cancel := context.WithTimeout(context.Background(), c.socketTimeout)
	defer cancel()

	pipe := c.client.Pipeline()
	totalCmds := 0
	for _, op := range batch {
		totalCmds += len(op.cmds)
	}
	handles := make([]batchIncrHandle, 0, totalCmds)

	for opIdx, op := range batch {
		for _, kc := range op.cmds {
			incrCmd := pipe.IncrBy(execCtx, kc.key, int64(kc.hits))
			pipe.Expire(execCtx, kc.key, time.Duration(kc.expSec)*time.Second)
			handles = append(handles, batchIncrHandle{
				opIdx:  opIdx,
				resIdx: kc.descriptorIdx,
				cmd:    incrCmd,
			})
		}
	}

	_, execErr := pipe.Exec(execCtx)
	if execErr == nil {
		for _, h := range handles {
			val, err := h.cmd.Result()
			if err != nil {
				execErr = err
				break
			}
			batch[h.opIdx].results[h.resIdx] = uint64(val)
		}
	}

	if execErr == nil {
		for _, op := range batch {
			op.finish(nil)
		}
		return
	}

	// On pipeline error, deliver per-op command errors if present, otherwise
	// the transport-level execErr.
	opErrs := make([]error, len(batch))
	for _, h := range handles {
		if opErrs[h.opIdx] == nil {
			if cmdErr := h.cmd.Err(); cmdErr != nil {
				opErrs[h.opIdx] = cmdErr
			}
		}
	}
	for i, op := range batch {
		err := opErrs[i]
		if err == nil {
			err = execErr
		}
		op.finish(err)
	}
}

// Flush satisfies limiter.RateLimitCache (no-op; Redis updates synchronously).
func (c *redisRateLimitCache) Flush() {}

// Close stops background workers, rejects queued callers, and closes the Redis
// client pool. Safe to call multiple times.
func (c *redisRateLimitCache) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	queued := c.pending
	c.pending = nil
	close(c.closeCh)
	c.mu.Unlock()

	for _, op := range queued {
		if op.state.CompareAndSwap(opQueued, opInFlight) {
			op.finish(errRateLimiterStoreClosed)
		}
	}

	c.wg.Wait()
	if c.client != nil {
		return c.client.Close()
	}
	return nil
}
