package data

import (
	"context"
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
