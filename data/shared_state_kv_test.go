package data

import (
	"context"
	"fmt"
	"net"
	"os/exec"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestSharedStateRegistry_LocalKV_CRUDAndTTL(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ssr, err := NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
		ClusterKey: "cluster-a",
		Connector: &common.ConnectorConfig{
			Driver: common.DriverMemory,
			Memory: &common.MemoryConnectorConfig{MaxItems: 1000, MaxTotalSize: "10MB"},
		},
	})
	require.NoError(t, err)

	reg := ssr.(*sharedStateRegistry)
	now := time.Unix(1_700_000_000, 0)
	reg.localKV.now = func() time.Time { return now }

	// Immediate read-after-write visibility (no async buffer race).
	require.NoError(t, ssr.SetValue(ctx, "filters/1", []byte(`{"cursor":10}`), 5*time.Minute))
	got, err := ssr.GetValue(ctx, "filters/1")
	require.NoError(t, err)
	assert.Equal(t, `{"cursor":10}`, string(got))

	// Mutating returned slice must not corrupt stored state.
	got[0] = 'X'
	got2, err := ssr.GetValue(ctx, "filters/1")
	require.NoError(t, err)
	assert.Equal(t, `{"cursor":10}`, string(got2))

	// Before expiry: still visible.
	now = now.Add(4 * time.Minute)
	_, err = ssr.GetValue(ctx, "filters/1")
	require.NoError(t, err)

	// At expiry: treated as not found and evicted.
	now = now.Add(time.Minute)
	_, err = ssr.GetValue(ctx, "filters/1")
	require.Error(t, err)
	assert.True(t, common.HasErrorCode(err, common.ErrCodeRecordNotFound))

	// Delete is idempotent.
	require.NoError(t, ssr.SetValue(ctx, "filters/2", []byte("v2"), time.Minute))
	require.NoError(t, ssr.DeleteValue(ctx, "filters/2"))
	require.NoError(t, ssr.DeleteValue(ctx, "filters/2"))
	_, err = ssr.GetValue(ctx, "filters/2")
	assert.True(t, common.HasErrorCode(err, common.ErrCodeRecordNotFound))
}

func TestSharedStateRegistry_LocalKV_LockContentionAndReclaim(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ssr, err := NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
		ClusterKey: "cluster-lock",
		Connector: &common.ConnectorConfig{
			Driver: common.DriverMemory,
			Memory: &common.MemoryConnectorConfig{MaxItems: 1000, MaxTotalSize: "10MB"},
		},
	})
	require.NoError(t, err)

	reg := ssr.(*sharedStateRegistry)

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			lk, lerr := ssr.LockKey(ctx, "filters/contended", time.Second, 2*time.Second)
			require.NoError(t, lerr)
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(2 * time.Millisecond)
			inFlight.Add(-1)
			require.NoError(t, lk.Unlock(ctx))
			// Idempotent double unlock must not corrupt semaphore.
			require.NoError(t, lk.Unlock(ctx))
		}()
	}
	wg.Wait()
	assert.Equal(t, int32(1), maxInFlight.Load(), "lock must provide mutual exclusion")

	// After all holders unlock, the ref-counted lock entry is reclaimed (zero leak).
	reg.localKV.mu.Lock()
	remainingLocks := len(reg.localKV.locks)
	reg.localKV.mu.Unlock()
	assert.Equal(t, 0, remainingLocks)

	// Wait timeout fails cleanly and also reclaims its ref.
	held, err := ssr.LockKey(ctx, "filters/timeout", time.Second, time.Second)
	require.NoError(t, err)
	_, err = ssr.LockKey(ctx, "filters/timeout", time.Second, 15*time.Millisecond)
	require.Error(t, err)
	require.NoError(t, held.Unlock(ctx))

	reg.localKV.mu.Lock()
	assert.Equal(t, 0, len(reg.localKV.locks))
	reg.localKV.mu.Unlock()
}

func TestSharedStateRegistry_DistributedConnector_KVAndLockDelegation(t *testing.T) {
	reg, mockConn, ctx := setupTest("prod-shard1")

	expectedTTL := 5 * time.Minute
	mockConn.On("Set", mock.Anything, "prod-shard1/filters/abc", sharedKVRangeKey, []byte("payload"), mock.MatchedBy(func(d *time.Duration) bool {
		return d != nil && *d == expectedTTL
	})).Return(nil).Once()
	mockConn.On("Get", mock.Anything, ConnectorMainIndex, "prod-shard1/filters/abc", sharedKVRangeKey, nil).Return([]byte("payload"), nil).Once()
	mockConn.On("Delete", mock.Anything, "prod-shard1/filters/abc", sharedKVRangeKey).Return(nil).Once()

	mockLock := &MockLock{}
	mockLock.On("Unlock", mock.Anything).Return(nil).Once()
	mockConn.On("Lock", mock.Anything, "prod-shard1/filters/abc:lock", 10*time.Second, 500*time.Millisecond).Return(mockLock, nil).Once()

	require.NoError(t, reg.SetValue(ctx, "filters/abc", []byte("payload"), expectedTTL))
	val, err := reg.GetValue(ctx, "filters/abc")
	require.NoError(t, err)
	assert.Equal(t, "payload", string(val))

	lk, err := reg.LockKey(ctx, "filters/abc", 10*time.Second, 500*time.Millisecond)
	require.NoError(t, err)
	require.NoError(t, lk.Unlock(ctx))
	require.NoError(t, reg.DeleteValue(ctx, "filters/abc"))

	mockConn.AssertExpectations(t)
	mockLock.AssertExpectations(t)
}

func TestSharedStateRegistry_LocalKV_TouchAndFencedCAS(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ssr, err := NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
		ClusterKey: "cluster-cas",
		Connector: &common.ConnectorConfig{
			Driver: common.DriverMemory,
			Memory: &common.MemoryConnectorConfig{MaxItems: 1000, MaxTotalSize: "10MB"},
		},
	})
	require.NoError(t, err)

	reg := ssr.(*sharedStateRegistry)
	now := time.Unix(1_700_000_000, 0)
	reg.localKV.now = func() time.Time { return now }

	key := "filters/{0x01}"
	require.NoError(t, ssr.SetValue(ctx, key, []byte(`{"rev":1}`), 2*time.Minute))

	// TouchValue extends expiry without touching value.
	now = now.Add(time.Minute)
	ok, err := ssr.TouchValue(ctx, key, 2*time.Minute)
	require.NoError(t, err)
	assert.True(t, ok)

	// Past original expiry (+2m from t0), still alive because TouchValue extended to t0+3m.
	now = now.Add(90 * time.Second)
	got, err := ssr.GetValue(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, `{"rev":1}`, string(got))

	// Fenced CAS succeeds under matching lock and bytes.
	lk1, err := ssr.LockKey(ctx, key, 10*time.Second, time.Second)
	require.NoError(t, err)
	swapped, err := ssr.CompareAndSetValue(ctx, key, []byte(`{"rev":1}`), []byte(`{"rev":2,"cid":"op-1"}`), 2*time.Minute, lk1)
	require.NoError(t, err)
	assert.True(t, swapped)
	// Replaying the exact same uniquely tagged commit while still fenced succeeds idempotently.
	swapped, err = ssr.CompareAndSetValue(ctx, key, []byte(`{"rev":1}`), []byte(`{"rev":2,"cid":"op-1"}`), 2*time.Minute, lk1)
	require.NoError(t, err)
	assert.True(t, swapped)
	// A different conflicting commit under the same expectedOld still fails.
	swapped, err = ssr.CompareAndSetValue(ctx, key, []byte(`{"rev":1}`), []byte(`{"rev":2,"cid":"op-conflict"}`), 2*time.Minute, lk1)
	require.NoError(t, err)
	assert.False(t, swapped)
	require.NoError(t, lk1.Unlock(ctx))

	// Stale expectedOld fails CAS cleanly without overwriting rev 2.
	lk2, err := ssr.LockKey(ctx, key, 10*time.Second, time.Second)
	require.NoError(t, err)
	swapped, err = ssr.CompareAndSetValue(ctx, key, []byte(`{"rev":1}`), []byte(`{"rev":99}`), 2*time.Minute, lk2)
	require.NoError(t, err)
	assert.False(t, swapped)

	// Advancing clock past lk2 lease expires lk2: another holder acquires lock.
	// Replaying the exact uniquely-tagged bytes already stored succeeds idempotently
	// without writing, whereas any unapplied write under expired lk2 fails with ErrLockFenceLost.
	now = now.Add(15 * time.Second)
	lk3, err := ssr.LockKey(ctx, key, 10*time.Second, time.Second)
	require.NoError(t, err)
	swapped, err = ssr.CompareAndSetValue(ctx, key, []byte(`{"rev":1}`), []byte(`{"rev":2,"cid":"op-1"}`), 2*time.Minute, lk2)
	require.NoError(t, err)
	assert.True(t, swapped, "already-persisted unique commit must be acknowledged even after lease expiry")
	swapped, err = ssr.CompareAndSetValue(ctx, key, []byte(`{"rev":2,"cid":"op-1"}`), []byte(`{"rev":3}`), 2*time.Minute, lk2)
	require.ErrorIs(t, err, ErrLockFenceLost)
	assert.False(t, swapped)
	// Expired lock also cannot CompareAndDeleteValue.
	deleted, err := ssr.CompareAndDeleteValue(ctx, key, []byte(`{"rev":2,"cid":"op-1"}`), lk2)
	require.ErrorIs(t, err, ErrLockFenceLost)
	assert.False(t, deleted)
	// Stale expectedOld under valid lock also does not delete.
	deleted, err = ssr.CompareAndDeleteValue(ctx, key, []byte(`{"rev":1}`), lk3)
	require.NoError(t, err)
	assert.False(t, deleted)
	// Matching expectedOld under valid lock deletes atomically.
	deleted, err = ssr.CompareAndDeleteValue(ctx, key, []byte(`{"rev":2,"cid":"op-1"}`), lk3)
	require.NoError(t, err)
	assert.True(t, deleted)
	require.NoError(t, lk2.Unlock(ctx))
	require.NoError(t, lk3.Unlock(ctx))

	// Deleted key: TouchValue returns false (never resurrects) and CAS returns false.
	ok, err = ssr.TouchValue(ctx, key, 2*time.Minute)
	require.NoError(t, err)
	assert.False(t, ok)
	swapped, err = ssr.CompareAndSetValue(ctx, key, []byte(`{"rev":2}`), []byte(`{"rev":3}`), 2*time.Minute, nil)
	require.NoError(t, err)
	assert.False(t, swapped)
	_, err = ssr.GetValue(ctx, key)
	assert.True(t, common.HasErrorCode(err, common.ErrCodeRecordNotFound))
}

func TestSharedStateRegistry_RealRedis_TouchAndFencedCAS(t *testing.T) {
	redisBin, err := exec.LookPath("redis-server")
	if err != nil {
		t.Skip("redis-server not installed")
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())

	redisCmd := exec.Command(redisBin, "--port", fmt.Sprintf("%d", port), "--bind", "127.0.0.1", "--save", "", "--appendonly", "no", "--loglevel", "warning")
	require.NoError(t, redisCmd.Start())
	t.Cleanup(func() {
		if redisCmd.Process != nil {
			_ = redisCmd.Process.Kill()
			_, _ = redisCmd.Process.Wait()
		}
	})

	redisAddr := fmt.Sprintf("127.0.0.1:%d", port)
	require.Eventually(t, func() bool {
		c, derr := net.DialTimeout("tcp", redisAddr, 100*time.Millisecond)
		if derr != nil {
			return false
		}
		_ = c.Close()
		return true
	}, 5*time.Second, 25*time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ssr, err := NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
		ClusterKey:      "redis-cas-test",
		FallbackTimeout: common.Duration(3 * time.Second),
		LockTtl:         common.Duration(5 * time.Second),
		LockMaxWait:     common.Duration(500 * time.Millisecond),
		Connector: &common.ConnectorConfig{
			Id:     "redis-cas",
			Driver: common.DriverRedis,
			Redis: &common.RedisConnectorConfig{
				URI:               "redis://" + redisAddr,
				GetTimeout:        common.Duration(time.Second),
				SetTimeout:        common.Duration(time.Second),
				InitTimeout:       common.Duration(3 * time.Second),
				LockRetryInterval: common.Duration(20 * time.Millisecond),
			},
		},
	})
	require.NoError(t, err)

	key := "vfilter/v1/p/evm:1/{0xdeadbeef}"
	require.Eventually(t, func() bool {
		return ssr.SetValue(ctx, key, []byte(`{"rev":1}`), 2*time.Second) == nil
	}, 5*time.Second, 50*time.Millisecond)

	// TouchValue extends TTL without touching value.
	ok, err := ssr.TouchValue(ctx, key, 10*time.Second)
	require.NoError(t, err)
	assert.True(t, ok)

	// Fenced CAS succeeds while lock is valid.
	lk1, err := ssr.LockKey(ctx, key, 150*time.Millisecond, time.Second)
	require.NoError(t, err)
	swapped, err := ssr.CompareAndSetValue(ctx, key, []byte(`{"rev":1}`), []byte(`{"rev":2,"cid":"op-redis-1"}`), 10*time.Second, lk1)
	require.NoError(t, err)
	assert.True(t, swapped)

	// Replaying the exact same commit while lk1 is still fenced (simulating a
	// go-redis script retry after a dropped reply) returns true idempotently,
	// whereas a conflicting commit with a different cid returns false.
	swapped, err = ssr.CompareAndSetValue(ctx, key, []byte(`{"rev":1}`), []byte(`{"rev":2,"cid":"op-redis-1"}`), 10*time.Second, lk1)
	require.NoError(t, err)
	assert.True(t, swapped)
	swapped, err = ssr.CompareAndSetValue(ctx, key, []byte(`{"rev":1}`), []byte(`{"rev":2,"cid":"op-redis-conflict"}`), 10*time.Second, lk1)
	require.NoError(t, err)
	assert.False(t, swapped)

	// Wait for lk1 lease to expire in Redis -> another caller acquires lock.
	// Replaying the already-applied unique commit succeeds idempotently without writing,
	// whereas any unapplied write under expired lk1 fails with ErrLockFenceLost.
	time.Sleep(220 * time.Millisecond)
	lk2, err := ssr.LockKey(ctx, key, 2*time.Second, time.Second)
	require.NoError(t, err)
	defer func() { _ = lk2.Unlock(ctx) }()

	swapped, err = ssr.CompareAndSetValue(ctx, key, []byte(`{"rev":1}`), []byte(`{"rev":2,"cid":"op-redis-1"}`), 10*time.Second, lk1)
	require.NoError(t, err)
	assert.True(t, swapped, "already-persisted unique commit must be acknowledged after lease expiry")
	swapped, err = ssr.CompareAndSetValue(ctx, key, []byte(`{"rev":2,"cid":"op-redis-1"}`), []byte(`{"rev":99}`), 10*time.Second, lk1)
	require.ErrorIs(t, err, ErrLockFenceLost)
	assert.False(t, swapped)

	// Expired lk1 also fails CompareAndDeleteValue with ErrLockFenceLost without deleting rev 2.
	deleted, err := ssr.CompareAndDeleteValue(ctx, key, []byte(`{"rev":2,"cid":"op-redis-1"}`), lk1)
	require.ErrorIs(t, err, ErrLockFenceLost)
	assert.False(t, deleted)

	// Value in Redis is still rev 2 (stale holder never overwrote or deleted it).
	got, err := ssr.GetValue(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, `{"rev":2,"cid":"op-redis-1"}`, string(got))

	// Valid lk2 with wrong bytes does not delete; matching bytes deletes atomically.
	deleted, err = ssr.CompareAndDeleteValue(ctx, key, []byte(`{"rev":1}`), lk2)
	require.NoError(t, err)
	assert.False(t, deleted)
	deleted, err = ssr.CompareAndDeleteValue(ctx, key, []byte(`{"rev":2,"cid":"op-redis-1"}`), lk2)
	require.NoError(t, err)
	assert.True(t, deleted)

	// Deleted key -> TouchValue returns false (never resurrects) and CAS returns false.
	ok, err = ssr.TouchValue(ctx, key, 10*time.Second)
	require.NoError(t, err)
	assert.False(t, ok)
	swapped, err = ssr.CompareAndSetValue(ctx, key, []byte(`{"rev":2}`), []byte(`{"rev":3}`), 10*time.Second, lk2)
	require.NoError(t, err)
	assert.False(t, swapped)
	_, err = ssr.GetValue(ctx, key)
	assert.True(t, common.HasErrorCode(err, common.ErrCodeRecordNotFound))
}

func TestSharedStateRegistry_RealRedis_FailsafeWrappedAtomicKV(t *testing.T) {
	redisBin, err := exec.LookPath("redis-server")
	if err != nil {
		t.Skip("redis-server not installed")
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())

	redisCmd := exec.Command(redisBin, "--port", fmt.Sprintf("%d", port), "--bind", "127.0.0.1", "--save", "", "--appendonly", "no", "--loglevel", "warning")
	require.NoError(t, redisCmd.Start())
	t.Cleanup(func() {
		if redisCmd.Process != nil {
			_ = redisCmd.Process.Kill()
			_, _ = redisCmd.Process.Wait()
		}
	})

	redisAddr := fmt.Sprintf("127.0.0.1:%d", port)
	require.Eventually(t, func() bool {
		c, derr := net.DialTimeout("tcp", redisAddr, 100*time.Millisecond)
		if derr != nil {
			return false
		}
		_ = c.Close()
		return true
	}, 5*time.Second, 25*time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Configure both failsafeForGets and failsafeForSets so NewConnector wraps
	// RedisConnector in FailsafeConnector.
	ssr, err := NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
		ClusterKey:      "redis-fs-test",
		FallbackTimeout: common.Duration(3 * time.Second),
		LockTtl:         common.Duration(5 * time.Second),
		LockMaxWait:     common.Duration(500 * time.Millisecond),
		Connector: &common.ConnectorConfig{
			Id:     "redis-failsafe",
			Driver: common.DriverRedis,
			Redis: &common.RedisConnectorConfig{
				URI:               "redis://" + redisAddr,
				GetTimeout:        common.Duration(time.Second),
				SetTimeout:        common.Duration(time.Second),
				InitTimeout:       common.Duration(3 * time.Second),
				LockRetryInterval: common.Duration(20 * time.Millisecond),
			},
			FailsafeForGets: []*common.FailsafeConfig{
				{MatchMethod: "*", Timeout: &common.TimeoutPolicyConfig{Duration: common.NewStaticDuration(time.Second)}},
			},
			FailsafeForSets: []*common.FailsafeConfig{
				{MatchMethod: "*", Timeout: &common.TimeoutPolicyConfig{Duration: common.NewStaticDuration(time.Second)}},
			},
		},
	})
	require.NoError(t, err)

	reg, ok := ssr.(*sharedStateRegistry)
	require.True(t, ok)
	_, wrapped := reg.connector.(*FailsafeConnector)
	require.True(t, wrapped, "expected RedisConnector to be wrapped in FailsafeConnector")

	key := "vfilter/v1/p/evm:1/{0xfeedface}"
	require.Eventually(t, func() bool {
		return ssr.SetValue(ctx, key, []byte(`{"rev":1}`), 2*time.Second) == nil
	}, 5*time.Second, 50*time.Millisecond)

	// TouchValue, CompareAndSetValue, and CompareAndDeleteValue must all work
	// cleanly through FailsafeConnector (never returning ErrUnsupportedAtomicKV).
	touched, err := ssr.TouchValue(ctx, key, 10*time.Second)
	require.NoError(t, err)
	assert.True(t, touched)

	lk, err := ssr.LockKey(ctx, key, 2*time.Second, time.Second)
	require.NoError(t, err)
	defer func() { _ = lk.Unlock(ctx) }()

	swapped, err := ssr.CompareAndSetValue(ctx, key, []byte(`{"rev":1}`), []byte(`{"rev":2,"cid":"fs-op-1"}`), 10*time.Second, lk)
	require.NoError(t, err)
	assert.True(t, swapped)

	got, err := ssr.GetValue(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, `{"rev":2,"cid":"fs-op-1"}`, string(got))

	deleted, err := ssr.CompareAndDeleteValue(ctx, key, []byte(`{"rev":2,"cid":"fs-op-1"}`), lk)
	require.NoError(t, err)
	assert.True(t, deleted)
}

func TestSharedStateRegistry_LocalKV_MemoryAdmissionBounds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 1. MaxItems cap rejects new records once full and reclaims on expiry or delete.
	ssrItems, err := NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
		ClusterKey: "cap-items",
		Connector: &common.ConnectorConfig{
			Driver: common.DriverMemory,
			Memory: &common.MemoryConnectorConfig{MaxItems: 2, MaxTotalSize: "1MB"},
		},
	})
	require.NoError(t, err)
	regItems := ssrItems.(*sharedStateRegistry)
	now := time.Unix(1_700_000_000, 0)
	regItems.localKV.now = func() time.Time { return now }

	require.NoError(t, ssrItems.SetValue(ctx, "k1", []byte("a"), time.Minute))
	require.NoError(t, ssrItems.SetValue(ctx, "k2", []byte("b"), time.Minute))
	sweepsBefore := regItems.localKV.sweepCount
	for i := 0; i < 20; i++ {
		err = ssrItems.SetValue(ctx, fmt.Sprintf("k-rej-%d", i), []byte("c"), time.Minute)
		require.ErrorIs(t, err, ErrSharedStateCapacityExceeded)
	}
	assert.Equal(t, sweepsBefore, regItems.localKV.sweepCount, "repeated rejected admissions while no entry can be expired must not rescan the store")

	// Overwriting an existing key stays within MaxItems.
	require.NoError(t, ssrItems.SetValue(ctx, "k1", []byte("a2"), time.Minute))

	// Deleting k2 frees a slot for k3.
	require.NoError(t, ssrItems.DeleteValue(ctx, "k2"))
	require.NoError(t, ssrItems.SetValue(ctx, "k3", []byte("c"), time.Minute))

	// Extend both live keys past t0+1m (so conservative nextExpiry is t0+1m while
	// true minimum expiry is t0+2m): at t0+70s, at most ONE sweep recomputes
	// nextExpiry, and subsequent rejected admissions perform zero rescans.
	now = now.Add(30 * time.Second)
	okT1, err := ssrItems.TouchValue(ctx, "k1", 90*time.Second)
	require.NoError(t, err)
	require.True(t, okT1)
	okT3, err := ssrItems.TouchValue(ctx, "k3", 90*time.Second)
	require.NoError(t, err)
	require.True(t, okT3)
	now = now.Add(40 * time.Second) // t0+70s: past old nextExpiry (t0+60s), before real expiry (t0+120s)
	sweepsAtExtend := regItems.localKV.sweepCount
	for i := 0; i < 20; i++ {
		err = ssrItems.SetValue(ctx, fmt.Sprintf("k-still-full-%d", i), []byte("x"), time.Minute)
		require.ErrorIs(t, err, ErrSharedStateCapacityExceeded)
	}
	assert.LessOrEqual(t, regItems.localKV.sweepCount-sweepsAtExtend, uint64(1), "at most one sweep should recompute nextExpiry when store stays full")

	// Advancing clock past real TTL lets k4 sweep expired entries and succeed.
	now = now.Add(2 * time.Minute)
	require.NoError(t, ssrItems.SetValue(ctx, "k4", []byte("d"), time.Minute))

	// 2. MaxTotalSize cap rejects oversized records rather than silently dropping writes.
	ssrBytes, err := NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
		ClusterKey: "cap-bytes",
		Connector: &common.ConnectorConfig{
			Driver: common.DriverMemory,
			Memory: &common.MemoryConnectorConfig{MaxItems: 100, MaxTotalSize: "120B"},
		},
	})
	require.NoError(t, err)

	payload := make([]byte, 70)
	require.NoError(t, ssrBytes.SetValue(ctx, "f1", payload, time.Minute))
	// Second 70-byte payload + key overhead exceeds 120B budget.
	err = ssrBytes.SetValue(ctx, "f2", payload, time.Minute)
	require.ErrorIs(t, err, ErrSharedStateCapacityExceeded)

	// CompareAndSetValue growing an entry beyond MaxTotalSize also fails explicitly.
	swapped, err := ssrBytes.CompareAndSetValue(ctx, "f1", payload, make([]byte, 200), time.Minute, nil)
	require.ErrorIs(t, err, ErrSharedStateCapacityExceeded)
	assert.False(t, swapped)
	// Existing value remains intact.
	got, err := ssrBytes.GetValue(ctx, "f1")
	require.NoError(t, err)
	assert.Len(t, got, 70)
}

func TestSharedStateRegistry_UnsupportedBackendRejectsAtomicKV(t *testing.T) {
	reg, _, ctx := setupTest("non-atomic")

	ok, err := reg.TouchValue(ctx, "filters/1", time.Minute)
	require.ErrorIs(t, err, ErrUnsupportedAtomicKV)
	assert.False(t, ok)

	swapped, err := reg.CompareAndSetValue(ctx, "filters/1", []byte("old"), []byte("new"), time.Minute, nil)
	require.ErrorIs(t, err, ErrUnsupportedAtomicKV)
	assert.False(t, swapped)

	deleted, err := reg.CompareAndDeleteValue(ctx, "filters/1", []byte("old"), nil)
	require.ErrorIs(t, err, ErrUnsupportedAtomicKV)
	assert.False(t, deleted)
}

// TestSharedStateRegistry_LocalKV_ExpiryCheckedAfterMutexAcquire verifies that
// compareAndSet, compareAndDelete, and touch sample the clock AFTER acquiring
// s.mu so a caller blocked on s.mu across a lease or record expiry cannot pass
// a stale timestamp through the fence or revive an expired entry.
func TestSharedStateRegistry_LocalKV_ExpiryCheckedAfterMutexAcquire(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	var clockMu sync.Mutex
	s := newLocalEphemeralStore()
	s.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	ctx := context.Background()
	require.NoError(t, s.set("k-cas", []byte("v1"), 10*time.Second))
	lkCAS, err := s.lock(ctx, "k-cas", 50*time.Millisecond, time.Second)
	require.NoError(t, err)

	require.NoError(t, s.set("k-cad", []byte("v1"), 10*time.Second))
	lkCAD, err := s.lock(ctx, "k-cad", 50*time.Millisecond, time.Second)
	require.NoError(t, err)

	require.NoError(t, s.set("k-touch", []byte("v1"), 50*time.Millisecond))

	// Hold s.mu before launching all three mutations so they enter their
	// functions before the deadline, then cross the deadline while blocked on s.mu.
	s.mu.Lock()
	type casRes struct {
		ok  bool
		err error
	}
	casCh := make(chan casRes, 1)
	cadCh := make(chan casRes, 1)
	touchCh := make(chan bool, 1)
	started := make(chan struct{}, 3)

	go func() {
		started <- struct{}{}
		ok, cerr := s.compareAndSet(ctx, "k-cas", []byte("v1"), []byte("v2"), 10*time.Second, lkCAS)
		casCh <- casRes{ok: ok, err: cerr}
	}()
	go func() {
		started <- struct{}{}
		ok, cerr := s.compareAndDelete(ctx, "k-cad", []byte("v1"), lkCAD)
		cadCh <- casRes{ok: ok, err: cerr}
	}()
	go func() {
		started <- struct{}{}
		touchCh <- s.touch("k-touch", 10*time.Second)
	}()

	for i := 0; i < 3; i++ {
		<-started
	}
	// Give goroutines a moment to block on s.mu.Lock(), then advance clock past expiry.
	time.Sleep(15 * time.Millisecond)
	advance(100 * time.Millisecond)
	s.mu.Unlock()

	rCAS := <-casCh
	assert.ErrorIs(t, rCAS.err, ErrLockFenceLost, "CAS blocked across lease expiry must fail with ErrLockFenceLost")
	assert.False(t, rCAS.ok)

	rCAD := <-cadCh
	assert.ErrorIs(t, rCAD.err, ErrLockFenceLost, "CAD blocked across lease expiry must fail with ErrLockFenceLost")
	assert.False(t, rCAD.ok)

	rTouch := <-touchCh
	assert.False(t, rTouch, "touch blocked across record expiry must not revive expired record")

	// Verify k-cas and k-cad were NOT mutated and k-touch was evicted as expired.
	gotCAS, err := s.get("k-cas")
	require.NoError(t, err)
	assert.Equal(t, []byte("v1"), gotCAS)
	gotCAD, err := s.get("k-cad")
	require.NoError(t, err)
	assert.Equal(t, []byte("v1"), gotCAD)
	_, err = s.get("k-touch")
	assert.True(t, common.HasErrorCode(err, common.ErrCodeRecordNotFound))
}

// TestSharedStateRegistry_LocalKV_CanceledContextRejectsCommit verifies that
// in-memory CompareAndSetValue and CompareAndDeleteValue reject new writes when
// ctx is already canceled or cancels while waiting for s.mu, even while the
// lock lease is still valid.
func TestSharedStateRegistry_LocalKV_CanceledContextRejectsCommit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ssr, err := NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
		ClusterKey: "cluster-ctx-cancel",
		Connector: &common.ConnectorConfig{
			Driver: common.DriverMemory,
			Memory: &common.MemoryConnectorConfig{MaxItems: 1000, MaxTotalSize: "10MB"},
		},
	})
	require.NoError(t, err)

	key := "filters/{0xcancel}"
	require.NoError(t, ssr.SetValue(ctx, key, []byte(`{"rev":1}`), 2*time.Minute))
	lk, err := ssr.LockKey(ctx, key, 10*time.Second, time.Second)
	require.NoError(t, err)
	defer func() { _ = lk.Unlock(ctx) }()

	// 1. Pre-canceled context rejects both CAS and CAD while leaving value intact.
	preCanceled, preCancel := context.WithCancel(ctx)
	preCancel()

	swapped, err := ssr.CompareAndSetValue(preCanceled, key, []byte(`{"rev":1}`), []byte(`{"rev":2}`), 2*time.Minute, lk)
	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, swapped)

	deleted, err := ssr.CompareAndDeleteValue(preCanceled, key, []byte(`{"rev":1}`), lk)
	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, deleted)

	got, err := ssr.GetValue(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, `{"rev":1}`, string(got))

	// 2. Context canceled while blocked waiting on s.mu must still reject the write.
	reg := ssr.(*sharedStateRegistry)
	s := reg.localKV
	fkey := reg.namespacedKey(key)

	casCtx, casCancel := context.WithCancel(ctx)
	cadCtx, cadCancel := context.WithCancel(ctx)

	s.mu.Lock()
	type res struct {
		ok  bool
		err error
	}
	casCh := make(chan res, 1)
	cadCh := make(chan res, 1)
	started := make(chan struct{}, 2)

	go func() {
		started <- struct{}{}
		ok, cerr := s.compareAndSet(casCtx, fkey, []byte(`{"rev":1}`), []byte(`{"rev":3}`), 2*time.Minute, lk)
		casCh <- res{ok: ok, err: cerr}
	}()
	go func() {
		started <- struct{}{}
		ok, cerr := s.compareAndDelete(cadCtx, fkey, []byte(`{"rev":1}`), lk)
		cadCh <- res{ok: ok, err: cerr}
	}()

	<-started
	<-started
	time.Sleep(15 * time.Millisecond)
	casCancel()
	cadCancel()
	s.mu.Unlock()

	rCAS := <-casCh
	require.ErrorIs(t, rCAS.err, context.Canceled)
	assert.False(t, rCAS.ok)

	rCAD := <-cadCh
	require.ErrorIs(t, rCAD.err, context.Canceled)
	assert.False(t, rCAD.ok)

	got2, err := ssr.GetValue(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, `{"rev":1}`, string(got2), "canceled commits must not mutate stored state")
}
