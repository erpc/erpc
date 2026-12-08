package data

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/telemetry"
	"github.com/erpc/erpc/util"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
)

func init() {
	util.ConfigureTestLogger()
}

func TestSharedVariable(t *testing.T) {
	t.Run("basic remote sync updates local value", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		connector := NewMockConnector("test")
		registry := &sharedStateRegistry{
			appCtx:          ctx,
			clusterKey:      "test",
			logger:          &log.Logger,
			connector:       connector,
			fallbackTimeout: time.Second,
			initializer:     util.NewInitializer(ctx, &log.Logger, nil),
		}

		updates := make(chan CounterInt64State, 10)
		cleanup := func() { close(updates) }

		// Setup mock expectations
		connector.On("WatchCounterInt64", mock.Anything, "test/counter1").
			Return(updates, cleanup, nil)

		connector.On("Get", mock.Anything, ConnectorMainIndex, "test/counter1", "value", nil).
			Return([]byte(`{"v":42,"t":1,"b":"test"}`), nil)

		// Get the counter and verify initial setup
		counter := registry.GetCounterInt64("counter1", 1024).(*counterInt64)
		time.Sleep(100 * time.Millisecond) // Allow goroutine to start

		// Verify initial value was fetched
		assert.Equal(t, int64(42), counter.GetValue())

		// Simulate remote update
		updates <- CounterInt64State{Value: 100, UpdatedAt: 2, UpdatedBy: "test"}
		time.Sleep(100 * time.Millisecond)

		// Verify value was updated
		assert.Equal(t, int64(100), counter.GetValue())
	})

	t.Run("callback is triggered on remote updates", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		connector := NewMockConnector("test")
		registry := &sharedStateRegistry{
			appCtx:          ctx,
			clusterKey:      "test",
			logger:          &log.Logger,
			connector:       connector,
			fallbackTimeout: time.Second,
			initializer:     util.NewInitializer(ctx, &log.Logger, nil),
		}

		updates := make(chan CounterInt64State, 10)
		cleanup := func() { close(updates) }

		connector.On("WatchCounterInt64", mock.Anything, "test/counter2").
			Return(updates, cleanup, nil)

		connector.On("Get", mock.Anything, ConnectorMainIndex, "test/counter2", "value", nil).
			Return([]byte(`{"v":0,"t":1,"b":"test"}`), nil)

		counter := registry.GetCounterInt64("counter2", 1024)

		// Setup callback
		callbackCalled := make(chan int64, 1)
		counter.OnValue(func(val int64) {
			callbackCalled <- val
		})

		// Simulate remote update
		updates <- CounterInt64State{Value: 50, UpdatedAt: 2, UpdatedBy: "test"}

		// Wait for callback
		select {
		case val := <-callbackCalled:
			assert.Equal(t, int64(50), val)
		case <-time.After(time.Second):
			t.Fatal("callback was not called")
		}
	})

	t.Run("remote updates respect ignoreRollbackOf (small rollbacks ignored, large applied once they move)", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		connector := NewMockConnector("test")
		registry := &sharedStateRegistry{
			appCtx:          ctx,
			clusterKey:      "test",
			logger:          &log.Logger,
			connector:       connector,
			fallbackTimeout: time.Second,
			initializer:     util.NewInitializer(ctx, &log.Logger, nil),
		}

		updates := make(chan CounterInt64State, 10)
		cleanup := func() { close(updates) }

		connector.On("WatchCounterInt64", mock.Anything, "test/counter3").
			Return(updates, cleanup, nil)

		// Use realistic timestamps (current time in ms) for this test
		// The timestamp advancement fix uses time.Now().UnixMilli() so we need realistic values
		baseTs := time.Now().UnixMilli()
		connector.On("Get", mock.Anything, ConnectorMainIndex, "test/counter3", "value", nil).
			Return([]byte(fmt.Sprintf(`{"v":10000,"t":%d,"b":"test"}`, baseTs)), nil)

		// ignoreRollbackOf=1024 means ignore rollbacks <= 1024 blocks
		counter := registry.GetCounterInt64("counter3", 1024)
		time.Sleep(100 * time.Millisecond)

		// Verify initial value
		assert.Equal(t, int64(10000), counter.GetValue())

		// Small rollback (gap=500 <= 1024) should be IGNORED
		// Timestamp advances our local timestamp past this remote timestamp
		updates <- CounterInt64State{Value: 9500, UpdatedAt: baseTs + 100, UpdatedBy: "test"}
		time.Sleep(100 * time.Millisecond)
		assert.Equal(t, int64(10000), counter.GetValue(), "small rollback should be ignored")

		// Large rollback (gap=2000 > 1024): held until the lower side moves.
		// Use timestamps that are definitely in the future so none is rejected as stale.
		send := func(v int64) {
			updates <- CounterInt64State{Value: v, UpdatedAt: time.Now().UnixMilli() + 1000, UpdatedBy: "test"}
			time.Sleep(100 * time.Millisecond)
		}
		send(8000)
		assert.Equal(t, int64(10000), counter.GetValue(), "a first large rollback is held")
		send(8000)
		assert.Equal(t, int64(10000), counter.GetValue(), "a source frozen behind repeats one value and never applies")

		// A reading at the real head in between starts the count again: a load
		// balancer that sometimes answers from a node far behind never moves us.
		send(10000)
		send(8005)
		assert.Equal(t, int64(10000), counter.GetValue(), "a head reading in between clears the held rollback")

		// A real deep reorg keeps moving from its new height.
		send(8010)
		assert.Equal(t, int64(8010), counter.GetValue(), "a large rollback that moved is applied")
	})

	t.Run("stale remote updates are rejected", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		connector := NewMockConnector("test")
		registry := &sharedStateRegistry{
			appCtx:          ctx,
			clusterKey:      "test",
			logger:          &log.Logger,
			connector:       connector,
			fallbackTimeout: time.Second,
			initializer:     util.NewInitializer(ctx, &log.Logger, nil),
		}

		updates := make(chan CounterInt64State, 10)
		cleanup := func() { close(updates) }

		connector.On("WatchCounterInt64", mock.Anything, "test/counter3b").
			Return(updates, cleanup, nil)

		// Initial value with timestamp 10
		connector.On("Get", mock.Anything, ConnectorMainIndex, "test/counter3b", "value", nil).
			Return([]byte(`{"v":10000,"t":10,"b":"test"}`), nil)

		counter := registry.GetCounterInt64("counter3b", 1024)
		time.Sleep(100 * time.Millisecond)

		// Verify initial value
		assert.Equal(t, int64(10000), counter.GetValue())

		// Remote update with STALE timestamp should be rejected
		updates <- CounterInt64State{Value: 8000, UpdatedAt: 5, UpdatedBy: "test"}
		time.Sleep(100 * time.Millisecond)

		// Value should remain unchanged because UpdatedAt: 5 < 10 (stale)
		assert.Equal(t, int64(10000), counter.GetValue())
	})

	t.Run("handles watch channel closure gracefully", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		connector := NewMockConnector("test")
		registry := &sharedStateRegistry{
			appCtx:          ctx,
			clusterKey:      "test",
			logger:          &log.Logger,
			connector:       connector,
			fallbackTimeout: time.Second,
			initializer:     util.NewInitializer(ctx, &log.Logger, nil),
		}

		updates := make(chan CounterInt64State, 10)
		cleanup := func() {
			close(updates)
		}

		connector.On("WatchCounterInt64", mock.Anything, "test/counter4").
			Return(updates, cleanup, nil)

		connector.On("Get", mock.Anything, ConnectorMainIndex, "test/counter4", "value", nil).
			Return([]byte(`{"v":42,"t":1,"b":"test"}`), nil)

		counter := registry.GetCounterInt64("counter4", 1024)
		time.Sleep(100 * time.Millisecond)

		// Initial value check
		assert.Equal(t, int64(42), counter.GetValue())

		time.Sleep(100 * time.Millisecond)

		// Counter should retain its last value
		assert.Equal(t, int64(42), counter.GetValue())
	})

	t.Run("handles initial fetch error gracefully", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		connector := NewMockConnector("test")
		registry := &sharedStateRegistry{
			appCtx:          ctx,
			clusterKey:      "test",
			logger:          &log.Logger,
			connector:       connector,
			fallbackTimeout: time.Second,
			initializer:     util.NewInitializer(ctx, &log.Logger, nil),
		}

		updates := make(chan CounterInt64State, 10)
		cleanup := func() { close(updates) }

		connector.On("WatchCounterInt64", mock.Anything, "test/counter6").
			Return(updates, cleanup, nil)

		connector.On("Get", mock.Anything, ConnectorMainIndex, "test/counter6", "value", nil).
			Return([]byte(""), common.NewErrRecordNotFound("test/counter6", "value", "mock"))

		counter := registry.GetCounterInt64("counter6", 1024)
		time.Sleep(100 * time.Millisecond)

		// Initial value should be 0
		assert.Equal(t, int64(0), counter.GetValue())

		// Should still handle updates
		updates <- CounterInt64State{Value: 100, UpdatedAt: 2, UpdatedBy: "test"}
		time.Sleep(100 * time.Millisecond)
		assert.Equal(t, int64(100), counter.GetValue())
	})
}

func TestCounterInt64_TryUpdate_LocalFallback(t *testing.T) {
	tests := []struct {
		name           string
		setupMocks     func(*MockConnector, *MockLock)
		initialValue   int64
		updateValue    int64
		expectedValue  int64
		eventual       bool
		eventualValue  int64
		expectedCalls  int
		expectedRemote bool
	}{
		{
			name: "lock failure falls back to local",
			setupMocks: func(c *MockConnector, l *MockLock) {
				c.On("Lock", mock.Anything, "test", mock.Anything, mock.Anything).
					Return(nil, errors.New("lock failed"))
				// Background push now publishes the local snapshot best-effort even when lock acquisition fails.
				c.On("PublishCounterInt64", mock.Anything, "test", mock.Anything).Return(nil)
			},
			initialValue:   5,
			updateValue:    10,
			expectedValue:  10,
			expectedCalls:  1,
			expectedRemote: false,
		},
		{
			name: "get failure falls back to local",
			setupMocks: func(c *MockConnector, l *MockLock) {
				c.On("Lock", mock.Anything, "test", mock.Anything, mock.Anything).Return(l, nil)
				l.On("Unlock", mock.Anything).Return(nil)
				c.On("Get", mock.Anything, ConnectorMainIndex, "test", "value", nil).
					Return([]byte(""), errors.New("get failed"))
				c.On("Set", mock.Anything, "test", "value", mock.Anything, mock.Anything).
					Return(errors.New("set failed"))
				// Best-effort publish happens before any remote reconciliation attempt.
				c.On("PublishCounterInt64", mock.Anything, "test", mock.Anything).Return(nil)
			},
			initialValue:   5,
			updateValue:    10,
			expectedValue:  10,
			expectedCalls:  1,
			expectedRemote: false,
		},
		{
			name: "remote value higher than update",
			setupMocks: func(c *MockConnector, l *MockLock) {
				c.On("Lock", mock.Anything, "test", mock.Anything, mock.Anything).Return(l, nil)
				l.On("Unlock", mock.Anything).Return(nil)
				remoteUpdatedAt := time.Now().UnixMilli() + 60_000
				c.On("Get", mock.Anything, ConnectorMainIndex, "test", "value", nil).
					Return([]byte(fmt.Sprintf(`{"v":15,"t":%d,"b":"test"}`, remoteUpdatedAt)), nil)
				// Background publish is best-effort.
				c.On("PublishCounterInt64", mock.Anything, "test", mock.Anything).Return(nil).Maybe()
			},
			initialValue: 5,
			updateValue:  10,
			// Foreground is local-only; background reconcile will eventually adopt/push 15.
			expectedValue:  10,
			eventual:       true,
			eventualValue:  15,
			expectedCalls:  1,
			expectedRemote: false,
		},
		{
			name: "successful remote update",
			setupMocks: func(c *MockConnector, l *MockLock) {
				c.On("Lock", mock.Anything, "test", mock.Anything, mock.Anything).Return(l, nil)
				l.On("Unlock", mock.Anything).Return(nil)
				c.On("Get", mock.Anything, ConnectorMainIndex, "test", "value", nil).
					Return([]byte(`{"v":5,"t":1,"b":"test"}`), nil)
				c.On("Set", mock.Anything, "test", "value", mock.Anything, mock.Anything).Return(nil)
				c.On("PublishCounterInt64", mock.Anything, "test", mock.Anything).Return(nil)
			},
			initialValue:   5,
			updateValue:    10,
			expectedValue:  10,
			expectedCalls:  1,
			expectedRemote: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			registry, connector, _ := setupTest("my-dev")
			lock := &MockLock{}
			tt.setupMocks(connector, lock)

			counter := &counterInt64{
				registry:         registry,
				key:              "test",
				ignoreRollbackOf: 1024,
			}
			counter.storeValue(tt.initialValue)

			result := counter.TryUpdate(ctx, tt.updateValue, time.Now())
			assert.Equal(t, tt.expectedValue, result)
			waitBackgroundPush(t, counter)
			if tt.eventual {
				assert.Eventually(t, func() bool {
					return counter.GetValue() == tt.eventualValue
				}, 500*time.Millisecond, 10*time.Millisecond)
			}
			connector.AssertExpectations(t)
			lock.AssertExpectations(t)
		})
	}
}

func TestCounterInt64_TryUpdateIfStale(t *testing.T) {
	tests := []struct {
		name          string
		setupMocks    func(*MockConnector, *MockLock)
		initialValue  int64
		staleness     time.Duration
		updateValue   int64
		lastProcessed time.Time
		expectedValue int64
		eventualValue int64
		eventual      bool
		expectedError error
		expectedCalls int
	}{
		{
			name: "not stale skips update",
			setupMocks: func(c *MockConnector, l *MockLock) {
				// No mocks needed as it should return early
			},
			initialValue:  5,
			staleness:     time.Second,
			updateValue:   10,
			lastProcessed: time.Now(),
			expectedValue: 5,
			expectedError: nil,
			expectedCalls: 0,
		},
		{
			name: "stale local value same as remote unstales local value",
			setupMocks: func(c *MockConnector, l *MockLock) {
				// No remote I/O expected in the synchronous path (local-only).
			},
			initialValue:  5,
			staleness:     time.Second,
			updateValue:   5,
			lastProcessed: time.Now().Add(-2 * time.Second),
			expectedValue: 5,
			expectedError: nil,
			expectedCalls: 1,
		},
		{
			name: "stale value updates successfully",
			setupMocks: func(c *MockConnector, l *MockLock) {
				c.On("Lock", mock.Anything, "test", mock.Anything, mock.Anything).Return(l, nil)
				l.On("Unlock", mock.Anything).Return(nil)
				c.On("Get", mock.Anything, ConnectorMainIndex, "test", "value", nil).
					Return([]byte(`{"v":4,"t":1,"b":"test"}`), nil)
				c.On("Set", mock.Anything, "test", "value", mock.Anything, mock.Anything).Return(nil)
				c.On("PublishCounterInt64", mock.Anything, "test", mock.Anything).Return(nil)
			},
			initialValue:  5,
			staleness:     time.Second,
			updateValue:   10,
			lastProcessed: time.Now().Add(-2 * time.Second),
			expectedValue: 10,
			expectedError: nil,
			expectedCalls: 1,
		},
		{
			name: "stale value with remote higher",
			setupMocks: func(c *MockConnector, l *MockLock) {
				c.On("Lock", mock.Anything, "test", mock.Anything, mock.Anything).Return(l, nil)
				l.On("Unlock", mock.Anything).Return(nil)
				remoteUpdatedAt := time.Now().UnixMilli() + 60_000
				c.On("Get", mock.Anything, ConnectorMainIndex, "test", "value", nil).
					Return([]byte(fmt.Sprintf(`{"v":15,"t":%d,"b":"test"}`, remoteUpdatedAt)), nil)
				// Background push publishes local snapshot best-effort.
				c.On("PublishCounterInt64", mock.Anything, "test", mock.Anything).Return(nil)
			},
			initialValue:  5,
			staleness:     time.Second,
			updateValue:   10,
			lastProcessed: time.Now().Add(-2 * time.Second),
			// Foreground path is local-only: it returns the refresh result (10).
			// Remote reconciliation happens asynchronously and should eventually raise the local value to 15.
			expectedValue: 10,
			eventual:      true,
			eventualValue: 15,
			expectedError: nil,
			expectedCalls: 1,
		},
		{
			name: "update function returns error",
			setupMocks: func(c *MockConnector, l *MockLock) {
				// No remote I/O expected on error; we just mark as fresh to debounce retries.
			},
			initialValue:  5,
			staleness:     time.Second,
			updateValue:   0, // Will return error
			lastProcessed: time.Now().Add(-2 * time.Second),
			expectedValue: 5,
			expectedError: errors.New("update failed"),
			expectedCalls: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			registry, connector, _ := setupTest("my-dev")
			lock := &MockLock{}
			tt.setupMocks(connector, lock)

			counter := &counterInt64{
				registry:         registry,
				key:              "test",
				ignoreRollbackOf: 1024,
			}
			counter.storeValue(tt.initialValue)
			counter.storeReportAt(tt.lastProcessed)

			getNewValue := func(ctx context.Context) (int64, error) {
				if tt.expectedError != nil {
					return 0, tt.expectedError
				}
				return tt.updateValue, nil
			}

			result, err := counter.TryUpdateIfStale(ctx, tt.staleness, getNewValue)

			if tt.expectedError != nil {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tt.expectedValue, result)
			waitBackgroundPush(t, counter)
			if tt.eventual {
				assert.Eventually(t, func() bool {
					return counter.GetValue() == tt.eventualValue
				}, 500*time.Millisecond, 10*time.Millisecond, "counter should eventually converge to the higher remote value")
			}
			connector.AssertExpectations(t)
			lock.AssertExpectations(t)
		})
	}
}

func TestCounterInt64_Concurrency(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	registry, connector, _ := setupTest("my-dev")
	lock := &MockLock{}

	// Remote reconciliation/push is best-effort and deduped; this test focuses on local correctness.
	// Allow background remote activity without asserting exact call counts (which are nondeterministic under coalescing).
	connector.On("Lock", mock.Anything, "test", mock.Anything, mock.Anything).Return(lock, nil).Maybe()
	lock.On("Unlock", mock.Anything).Return(nil).Maybe()
	connector.On("Get", mock.Anything, ConnectorMainIndex, "test", "value", nil).
		Return([]byte(`{"v":5,"t":1,"b":"test"}`), nil).Maybe()
	connector.On("Set", mock.Anything, "test", "value", mock.Anything, mock.Anything).Return(nil).Maybe()
	connector.On("PublishCounterInt64", mock.Anything, "test", mock.Anything).Return(nil).Maybe()

	counter := &counterInt64{
		registry:         registry,
		key:              "test",
		ignoreRollbackOf: 1024,
	}
	counter.storeValue(5)

	// Run multiple goroutines updating the counter
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(val int64) {
			defer wg.Done()
			counter.TryUpdate(ctx, val, time.Now())
		}(int64(i + 10))
	}

	wg.Wait()

	// Verify final state
	assert.Equal(t, int64(19), counter.GetValue()) // Should be highest value
}

func TestCounterInt64_GetValue(t *testing.T) {
	counter := &counterInt64{
		ignoreRollbackOf: 1024,
	}
	counter.storeValue(42)

	assert.Equal(t, int64(42), counter.GetValue())
}

func TestCounterInt64_IsStale(t *testing.T) {
	tests := []struct {
		name          string
		lastProcessed time.Time
		staleness     time.Duration
		expected      bool
	}{
		{
			name:          "not stale",
			lastProcessed: time.Now(),
			staleness:     time.Second,
			expected:      false,
		},
		{
			name:          "stale",
			lastProcessed: time.Now().Add(-2 * time.Second),
			staleness:     time.Second,
			expected:      true,
		},
		{
			name:          "exactly at staleness threshold",
			lastProcessed: time.Now().Add(-time.Second),
			staleness:     time.Second,
			expected:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			counter := &counterInt64{}
			counter.storeReportAt(tt.lastProcessed)
			assert.Equal(t, tt.expected, counter.IsStale(tt.staleness))
		})
	}

	// Freshness is this instance's clock (spec §14): a remote value whose
	// writer reports 5 min ahead is as fresh as its receipt, no longer.
	t.Run("skewed writer's clock does not keep a counter fresh", func(t *testing.T) {
		counter := &counterInt64{
			ignoreRollbackOf: 1024,
			registry:         &sharedStateRegistry{logger: &log.Logger, instanceId: "test"},
		}
		counter.storeValue(100)
		ahead := time.Now().Add(5 * time.Minute).UnixMilli()
		assert.True(t, counter.processNewState(UpdateSourceRemoteSync, CounterInt64State{
			Value: 110, UpdatedAt: ahead, UpdatedBy: "skewed", ReportAt: ahead,
		}))
		assert.False(t, counter.IsStale(50*time.Millisecond))
		time.Sleep(60 * time.Millisecond)
		assert.True(t, counter.IsStale(50*time.Millisecond), "a writer's clock 5 min ahead must not keep the counter fresh")

		// A rejected small drop stamped ahead moves only the order key.
		counter.storeReportAt(time.Now().Add(-time.Second))
		ahead = time.Now().Add(6 * time.Minute).UnixMilli()
		assert.False(t, counter.processNewState(UpdateSourceRemoteSync, CounterInt64State{
			Value: 105, UpdatedAt: ahead, UpdatedBy: "skewed", ReportAt: ahead,
		}))
		assert.True(t, counter.IsStale(50*time.Millisecond))
	})

	// A value and its report time change together: a higher value reported
	// an hour ago reads stale whether it lands before or after a fresh
	// lower probe, and is published with its own age.
	for _, loadFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("older higher report keeps its age, initial load first=%v", loadFirst), func(t *testing.T) {
			counter := &counterInt64{
				ignoreRollbackOf: 1024,
				registry:         &sharedStateRegistry{logger: &log.Logger, instanceId: "test"},
			}
			hourAgo := time.Now().Add(-time.Hour).UnixMilli()
			stored := CounterInt64State{Value: 5000, UpdatedAt: hourAgo, UpdatedBy: "peer", ReportAt: hourAgo}
			if loadFirst {
				counter.processNewState(UpdateSourceInitialFetch, stored)
			}
			counter.processNewValue(UpdateSourceTryUpdate, 1000, time.Now())
			if !loadFirst {
				counter.processNewState(UpdateSourceInitialFetch, stored)
			}
			assert.Equal(t, int64(5000), counter.GetValue())
			assert.True(t, counter.IsStale(time.Minute), "slot 5000 reported an hour ago read fresh")
			assert.Equal(t, hourAgo, counter.localState().ReportAt)
		})
	}
}

// Test that calling setValue directly (as done by remote update watchers or initial value fetch) refreshes the
// internal lastUpdated timestamp so that subsequent IsStale checks reflect the recent update.
func TestCounterInt64_SetValueUpdatesLastUpdated(t *testing.T) {
	counter := &counterInt64{
		ignoreRollbackOf: 1024,
		registry: &sharedStateRegistry{
			logger: &log.Logger,
		},
	}

	// Simulate a write originating from the remote sync by calling setValue directly.
	counter.processNewValue(UpdateSourceTest, 123, time.Now())

	// Immediately after the write the counter must not be considered stale for any reasonable staleness window.
	assert.False(t, counter.IsStale(time.Second), "counter should not be stale right after setValue call")

	// After advancing the clock beyond the staleness window the value should be considered stale.
	time.Sleep(15 * time.Millisecond)
	assert.True(t, counter.IsStale(10*time.Millisecond), "counter should become stale once the window elapses")
}

func TestCounterInt64_TryUpdate_RollbackLogic(t *testing.T) {
	tests := []struct {
		name             string
		setupMocks       func(conn *MockConnector, lock *MockLock)
		initialValue     int64
		updateValue      int64
		ignoreRollbackOf int64
		// heldRollback is a large rollback proposed before updateValue (0 = none).
		heldRollback  int64
		expectedValue int64
		eventual      bool
		eventualValue int64
	}{
		{
			name: "remote lock fails, fallback local, higher update => update",
			setupMocks: func(conn *MockConnector, lock *MockLock) {
				// No Set call is expected because we fail to lock remotely
				conn.On("Lock", mock.Anything, "test", mock.Anything, mock.Anything).
					Return(nil, errors.New("lock failed"))
				// Background push publishes best-effort even when the lock cannot be acquired.
				conn.On("PublishCounterInt64", mock.Anything, "test", mock.Anything).Return(nil)
			},
			initialValue:     5,
			updateValue:      10,
			ignoreRollbackOf: 1024,
			expectedValue:    10,
		},
		{
			name: "remote lock fails, fallback local, lower update within rollback range => ignored",
			setupMocks: func(conn *MockConnector, lock *MockLock) {
				// Small rollback within ignoreRollbackOf is silently ignored (no remote work)
			},
			initialValue:     100,
			updateValue:      95,
			ignoreRollbackOf: 10, // gap=5 <= 10, so rollback is ignored
			expectedValue:    100,
		},
		{
			name: "remote lock fails, fallback local, lower update exceeds rollback range and moved => applied",
			setupMocks: func(conn *MockConnector, lock *MockLock) {
				// Large rollback exceeding ignoreRollbackOf is APPLIED once it moved
				conn.On("Lock", mock.Anything, "test", mock.Anything, mock.Anything).
					Return(nil, errors.New("lock failed"))
				conn.On("PublishCounterInt64", mock.Anything, "test", mock.Anything).Return(nil)
			},
			initialValue:     100,
			heldRollback:     45,
			updateValue:      50,
			ignoreRollbackOf: 40, // gap=50 > 40 and 50 > the held 45, so rollback is APPLIED
			expectedValue:    50,
		},
		{
			name: "lower update exceeds rollback range, first time => held",
			setupMocks: func(conn *MockConnector, lock *MockLock) {
				// A held rollback changes nothing, so no remote work
			},
			initialValue:     100,
			updateValue:      50,
			ignoreRollbackOf: 40,
			expectedValue:    100,
		},
		{
			name: "remote lock succeeds, remote higher => override local; push reconciled value",
			setupMocks: func(conn *MockConnector, lock *MockLock) {
				conn.On("Lock", mock.Anything, "test", mock.Anything, mock.Anything).Return(lock, nil)
				lock.On("Unlock", mock.Anything).Return(nil)
				conn.On("Get", mock.Anything, ConnectorMainIndex, "test", "value", nil).
					Return([]byte(fmt.Sprintf(`{"v":200,"t":%d,"b":"test"}`, time.Now().UnixMilli()+60_000)), nil)
				// Background publish is best-effort.
				conn.On("PublishCounterInt64", mock.Anything, "test", mock.Anything).Return(nil)
			},
			initialValue:     100,
			updateValue:      150,
			ignoreRollbackOf: 1024,
			// Foreground is local-only; background reconcile will eventually adopt/push 200.
			expectedValue: 150,
			eventual:      true,
			eventualValue: 200,
		},
		{
			name: "remote lock succeeds, remote is lower, new update is higher => triggers Set + Publish",
			setupMocks: func(conn *MockConnector, lock *MockLock) {
				conn.On("Lock", mock.Anything, "test", mock.Anything, mock.Anything).Return(lock, nil)
				lock.On("Unlock", mock.Anything).Return(nil)
				// Remote has 100, local has 100, newValue=150 => we do an update
				conn.On("Get", mock.Anything, ConnectorMainIndex, "test", "value", nil).
					Return([]byte(`{"v":100,"t":1,"b":"test"}`), nil)
				// Because newValue (150) is higher, the code will call connector.Set
				conn.On("Set", mock.Anything, "test", "value", mock.Anything, mock.Anything).
					Return(nil)
				// And then PublishCounterInt64
				conn.On("PublishCounterInt64", mock.Anything, "test", mock.Anything).
					Return(nil)
			},
			initialValue:     100,
			updateValue:      150,
			ignoreRollbackOf: 1024,
			expectedValue:    150,
		},
		{
			name: "remote lock succeeds, remote is lower, newValue is also lower within rollback range => ignored",
			setupMocks: func(conn *MockConnector, lock *MockLock) {
				// Small rollback within ignoreRollbackOf is silently ignored (no remote work)
			},
			initialValue:     100,
			updateValue:      95,
			ignoreRollbackOf: 10, // gap=5 <= 10, so rollback is ignored
			expectedValue:    100,
		},
		{
			name: "remote lock succeeds, remote is lower, newValue exceeds rollback range and moved => applied",
			setupMocks: func(conn *MockConnector, lock *MockLock) {
				// Large rollback exceeding ignoreRollbackOf is APPLIED once it moved
				conn.On("Lock", mock.Anything, "test", mock.Anything, mock.Anything).Return(lock, nil)
				lock.On("Unlock", mock.Anything).Return(nil)
				conn.On("Get", mock.Anything, ConnectorMainIndex, "test", "value", nil).
					Return([]byte(`{"v":100,"t":1,"b":"test"}`), nil)
				conn.On("Set", mock.Anything, "test", "value", mock.Anything, mock.Anything).Return(nil)
				conn.On("PublishCounterInt64", mock.Anything, "test", mock.Anything).Return(nil)
			},
			initialValue:     100,
			heldRollback:     45,
			updateValue:      50,
			ignoreRollbackOf: 40, // gap=50 > 40 and 50 > the held 45, so rollback is APPLIED
			expectedValue:    50,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			registry, connector, _ := setupTest("my-dev")
			lock := &MockLock{}
			tt.setupMocks(connector, lock)

			counter := &counterInt64{
				registry:         registry,
				key:              "test",
				ignoreRollbackOf: tt.ignoreRollbackOf,
			}
			counter.storeValue(tt.initialValue)
			if tt.heldRollback > 0 {
				counter.processNewValue(UpdateSourceTryUpdate, tt.heldRollback, time.Now())
			}

			actualValue := counter.TryUpdate(ctx, tt.updateValue, time.Now())
			assert.Equal(t, tt.expectedValue, actualValue,
				"After TryUpdate(%d) with ignoreRollbackOf=%d, value should be %d",
				tt.updateValue, tt.ignoreRollbackOf, tt.expectedValue,
			)
			waitBackgroundPush(t, counter)
			if tt.eventual {
				assert.Eventually(t, func() bool {
					return counter.GetValue() == tt.eventualValue
				}, 500*time.Millisecond, 10*time.Millisecond)
			}

			connector.AssertExpectations(t)
			lock.AssertExpectations(t)
		})
	}
}

func TestCounterInt64_TryUpdateIfStale_NoThunderingHerdEqualValue(t *testing.T) {
	ctx := context.Background()
	registry, connector, _ := setupTest("my-dev")

	counter := &counterInt64{
		registry:         registry,
		key:              "test",
		ignoreRollbackOf: 1024,
	}
	counter.storeValue(5) // Initialize with value 5
	// Force it to look stale.
	counter.storeReportAt(time.Now().Add(-2 * time.Second))

	var calls int32
	refreshFn := func(ctx context.Context) (int64, error) {
		atomic.AddInt32(&calls, 1)
		return 5, nil // identical value
	}

	staleness := time.Second

	// First attempt – should call refreshFn.
	val, err := counter.TryUpdateIfStale(ctx, staleness, refreshFn)
	assert.NoError(t, err)
	assert.Equal(t, int64(5), val)

	// Second attempt inside debounce window – should *not* call refreshFn again.
	val, err = counter.TryUpdateIfStale(ctx, staleness, refreshFn)
	assert.NoError(t, err)
	assert.Equal(t, int64(5), val)
	assert.Equal(t, int32(1), calls, "refreshFn should be invoked exactly once")

	connector.AssertExpectations(t)
}

func TestCounterInt64_TryUpdateIfStale_NoThunderingHerdOnError(t *testing.T) {
	ctx := context.Background()
	registry, connector, _ := setupTest("my-dev")

	counter := &counterInt64{
		registry:         registry,
		key:              "test",
		ignoreRollbackOf: 1024,
	}
	counter.storeValue(5)                                   // Initialize with value 5
	counter.storeReportAt(time.Now().Add(-2 * time.Second)) // force stale

	var calls int32
	refreshErr := errors.New("upstream failure")
	refreshFn := func(ctx context.Context) (int64, error) {
		atomic.AddInt32(&calls, 1)
		return 0, refreshErr
	}

	staleness := time.Second

	// First call should execute refreshFn and propagate the error.
	val, err := counter.TryUpdateIfStale(ctx, staleness, refreshFn)
	assert.Equal(t, refreshErr, err)
	assert.Equal(t, int64(5), val)

	// Second call within debounce window – no second refresh, therefore no error.
	val, err = counter.TryUpdateIfStale(ctx, staleness, refreshFn)
	assert.NoError(t, err)
	assert.Equal(t, int64(5), val)

	// Only one refresh attempt overall.
	assert.Equal(t, int32(1), calls, "refreshFn should be invoked exactly once despite the error")

	connector.AssertExpectations(t)
}

// The background refresh gets at least the caller's context deadline rather
// than being capped at fallbackTimeout.
func TestCounterInt64_TryUpdateIfStale_FnTimeoutFromCtxDeadline(t *testing.T) {
	// refreshFn deliberately returns an error so applyRefreshResult short-circuits
	// before scheduleBackgroundPushCurrent, avoiding a background Publish goroutine
	// that would race across t.Run boundaries.
	refreshErr := errors.New("intentional")
	makeCounter := func(t *testing.T, registry *sharedStateRegistry, key string) *counterInt64 {
		t.Helper()
		c := &counterInt64{
			registry:         registry,
			key:              key,
			ignoreRollbackOf: 1024,
		}
		c.storeValue(5)
		c.storeReportAt(time.Now().Add(-2 * time.Second))
		return c
	}

	t.Run("ctx deadline longer than fallback is honored", func(t *testing.T) {
		registry, _, _ := setupTest("my-dev")
		registry.fallbackTimeout = 500 * time.Millisecond
		registry.updateMaxWait = 5 * time.Second

		counter := makeCounter(t, registry, "test-ctx-deadline")

		const callerDeadline = 4 * time.Second
		ctx, cancel := context.WithTimeout(context.Background(), callerDeadline)
		defer cancel()

		var fnTimeout time.Duration
		refreshFn := func(fnCtx context.Context) (int64, error) {
			if deadline, ok := fnCtx.Deadline(); ok {
				fnTimeout = time.Until(deadline)
			}
			return 0, refreshErr
		}

		_, err := counter.TryUpdateIfStale(ctx, time.Second, refreshFn)
		assert.ErrorIs(t, err, refreshErr)
		assert.Greater(t, fnTimeout, registry.fallbackTimeout,
			"fn timeout should honor caller ctx deadline when longer than fallbackTimeout")
		assert.LessOrEqual(t, fnTimeout, callerDeadline)
	})

	t.Run("no ctx deadline falls back to fallbackTimeout", func(t *testing.T) {
		registry, _, _ := setupTest("my-dev")
		registry.fallbackTimeout = 500 * time.Millisecond

		counter := makeCounter(t, registry, "test-no-deadline")

		var fnTimeout time.Duration
		refreshFn := func(fnCtx context.Context) (int64, error) {
			if deadline, ok := fnCtx.Deadline(); ok {
				fnTimeout = time.Until(deadline)
			}
			return 0, refreshErr
		}

		_, err := counter.TryUpdateIfStale(context.Background(), time.Second, refreshFn)
		assert.ErrorIs(t, err, refreshErr)
		assert.LessOrEqual(t, fnTimeout, registry.fallbackTimeout,
			"fn timeout should be bounded by fallbackTimeout when caller has no deadline")
	})

	t.Run("ctx deadline shorter than fallback uses fallback", func(t *testing.T) {
		registry, _, _ := setupTest("my-dev")
		registry.fallbackTimeout = 2 * time.Second
		registry.updateMaxWait = 5 * time.Second

		counter := makeCounter(t, registry, "test-short-deadline")

		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()

		var fnTimeout time.Duration
		refreshFn := func(fnCtx context.Context) (int64, error) {
			if deadline, ok := fnCtx.Deadline(); ok {
				fnTimeout = time.Until(deadline)
			}
			return 0, refreshErr
		}

		_, err := counter.TryUpdateIfStale(ctx, time.Second, refreshFn)
		assert.ErrorIs(t, err, refreshErr)
		assert.Greater(t, fnTimeout, 500*time.Millisecond,
			"fn timeout should use fallbackTimeout when caller deadline is shorter")
	})
}

func TestCounterInt64_ReaderStarvation(t *testing.T) {
	t.Run("GetValue NOT blocked by long-running TryUpdateIfStale", func(t *testing.T) {
		counter := &counterInt64{
			ignoreRollbackOf: 1024,
		}
		counter.storeValue(42)
		counter.storeReportAt(time.Now().Add(-2 * time.Second)) // Make it stale

		// Track timing of GetValue calls
		getValueDurations := make([]time.Duration, 0)
		getValueMu := sync.Mutex{}

		// Start multiple readers in goroutines
		var readersWg sync.WaitGroup
		for i := 0; i < 10; i++ {
			readersWg.Add(1)
			go func() {
				defer readersWg.Done()
				// Wait a bit to ensure the writer gets the lock first
				time.Sleep(10 * time.Millisecond)

				start := time.Now()
				val := counter.GetValue()
				duration := time.Since(start)

				getValueMu.Lock()
				getValueDurations = append(getValueDurations, duration)
				getValueMu.Unlock()

				// The value might be 42 or 100 depending on when GetValue runs
				assert.Contains(t, []int64{42, 100}, val)
			}()
		}

		// Start a slow update that will hold the write lock
		var updateWg sync.WaitGroup
		updateWg.Add(1)
		go func() {
			defer updateWg.Done()
			// Directly test the mutex contention without mocks
			counter.updateMu.Lock()
			defer counter.updateMu.Unlock()

			// Simulate long-running operation while holding the lock
			time.Sleep(500 * time.Millisecond)
			counter.storeValue(100)
		}()

		// Wait for all operations to complete
		updateWg.Wait()
		readersWg.Wait()

		// Check that readers were NOT blocked
		blockedReaders := 0
		totalTime := time.Duration(0)
		for _, duration := range getValueDurations {
			totalTime += duration
			if duration > 10*time.Millisecond {
				blockedReaders++
			}
		}

		avgTime := totalTime / time.Duration(len(getValueDurations))
		t.Logf("Blocked readers: %d out of 10", blockedReaders)
		t.Logf("Average GetValue time: %v", avgTime)

		// With atomic operations, GetValue should be fast and not blocked
		assert.LessOrEqual(t, blockedReaders, 1, "Expected at most 1 reader to show any delay, but %d were delayed", blockedReaders)
		assert.Less(t, avgTime, 1*time.Millisecond, "Expected average GetValue time to be under 1ms, but was %v", avgTime)
	})

	t.Run("GetValue performance remains fast under concurrent updates", func(t *testing.T) {
		counter := &counterInt64{
			ignoreRollbackOf: 1024,
		}
		counter.storeValue(42)

		// Measure baseline GetValue performance (no contention)
		start := time.Now()
		iterations := 100000
		for i := 0; i < iterations; i++ {
			counter.GetValue()
		}
		baselineDuration := time.Since(start)
		baselinePerOp := baselineDuration.Nanoseconds() / int64(iterations)

		// Now measure with concurrent writers
		stopCh := make(chan struct{})

		// Start writers that continuously update
		for i := 0; i < 5; i++ {
			go func() {
				for {
					select {
					case <-stopCh:
						return
					default:
						counter.updateMu.Lock()
						// Simulate some work while holding lock
						counter.storeValue(counter.GetValue() + 1)
						time.Sleep(1 * time.Millisecond)
						counter.updateMu.Unlock()
					}
				}
			}()
		}

		// Give writers time to start
		time.Sleep(50 * time.Millisecond)

		// Measure GetValue performance under contention
		start = time.Now()
		for i := 0; i < iterations; i++ {
			counter.GetValue()
		}
		contentionDuration := time.Since(start)
		contentionPerOp := contentionDuration.Nanoseconds() / int64(iterations)

		close(stopCh)

		// Calculate slowdown
		var slowdownFactor float64
		if baselinePerOp > 0 {
			slowdownFactor = float64(contentionPerOp) / float64(baselinePerOp)
		} else {
			// If baseline is too fast to measure, just check absolute time
			slowdownFactor = 1.0
		}

		t.Logf("Baseline per op: %dns", baselinePerOp)
		t.Logf("Under contention per op: %dns", contentionPerOp)
		t.Logf("Slowdown factor: %.2fx", slowdownFactor)

		// With atomic operations, GetValue should remain fast even under write contention
		// Allow up to 10x slowdown due to CPU cache effects, but it should be much better than the 40,000x we saw before
		assert.Less(t, slowdownFactor, 10.0, "GetValue should not be significantly slower under load: %.2fx slower", slowdownFactor)

		// Also check absolute performance - should be under 1000ns per operation even under load
		// (increased from 100ns to account for CI environment variations)
		assert.Less(t, contentionPerOp, int64(1000), "GetValue should be fast even under contention: %dns per op", contentionPerOp)
	})
}

// TestSharedVariableTimeoutHandling verifies that when the remote backend is down,
// the shared variable operations fail fast and leave enough time for the actual operation.
func TestSharedVariableTimeoutHandling(t *testing.T) {
	t.Run("operations respect timeout when remote is down", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// Create a connector that simulates a broken Redis connection
		connector := NewMockConnector("broken")
		registry := &sharedStateRegistry{
			appCtx:          ctx,
			logger:          &log.Logger,
			clusterKey:      "test",
			connector:       connector,
			fallbackTimeout: 1 * time.Second,
			lockTtl:         30 * time.Second,
			lockMaxWait:     200 * time.Millisecond,
			updateMaxWait:   200 * time.Millisecond,
			initializer:     util.NewInitializer(ctx, &log.Logger, nil),
		}

		// Setup mock to simulate timeout on Lock
		connector.On("Lock", mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Run(func(args mock.Arguments) {
				ctx := args.Get(0).(context.Context)
				// Wait for context to timeout
				<-ctx.Done()
			}).
			Return(nil, context.DeadlineExceeded)

		// Background push publishes best-effort for fast propagation.
		connector.On("PublishCounterInt64", mock.Anything, "test/timeout-counter", mock.Anything).Return(nil).Maybe()

		// Setup mock for Get to return not found initially
		connector.On("Get", mock.Anything, ConnectorMainIndex, "test/timeout-counter", "value", nil).
			Return(nil, common.NewErrRecordNotFound("test/timeout-counter", "value", "mock"))

		// Setup mock for WatchCounterInt64
		updates := make(chan CounterInt64State, 10)
		cleanup := func() { close(updates) }
		connector.On("WatchCounterInt64", mock.Anything, "test/timeout-counter").
			Return(updates, cleanup, nil)

		// Get a counter variable
		counter := registry.GetCounterInt64("timeout-counter", 100).(*counterInt64)
		time.Sleep(100 * time.Millisecond) // Allow initialization

		// Test TryUpdateIfStale with a parent context that has enough time for lock wait + operations
		operationCtx, operationCancel := context.WithTimeout(ctx, 3*time.Second)
		defer operationCancel()

		executionCount := atomic.Int32{}
		start := time.Now()

		value, err := counter.TryUpdateIfStale(operationCtx, 100*time.Millisecond, func(ctx context.Context) (int64, error) {
			executionCount.Add(1)
			// This simulates the actual operation (e.g., fetching block number)
			select {
			case <-ctx.Done():
				return 0, ctx.Err()
			case <-time.After(100 * time.Millisecond):
				return 42, nil
			}
		})

		elapsed := time.Since(start)

		// The operation should succeed quickly within UpdateMaxWait since fn finishes within budget
		assert.NoError(t, err)
		assert.Equal(t, int64(42), value)
		assert.Equal(t, int32(1), executionCount.Load(), "The fetch function should be called exactly once")
		assert.Less(t, elapsed, 500*time.Millisecond)
		assert.GreaterOrEqual(t, elapsed, 100*time.Millisecond)
	})

	t.Run("TryUpdate respects timeout when remote is down", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		connector := NewMockConnector("broken2")
		registry := &sharedStateRegistry{
			appCtx:          ctx,
			logger:          &log.Logger,
			clusterKey:      "test",
			connector:       connector,
			fallbackTimeout: 1 * time.Second,
			lockTtl:         30 * time.Second,
			initializer:     util.NewInitializer(ctx, &log.Logger, nil),
		}

		// Setup mock to simulate timeout on Lock
		connector.On("Lock", mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Run(func(args mock.Arguments) {
				ctx := args.Get(0).(context.Context)
				// Wait for context to timeout
				<-ctx.Done()
			}).
			Return(nil, context.DeadlineExceeded)

		// Background push publishes best-effort for fast propagation.
		connector.On("PublishCounterInt64", mock.Anything, "test/update-counter", mock.Anything).Return(nil).Maybe()

		// Setup other required mocks
		connector.On("Get", mock.Anything, ConnectorMainIndex, "test/update-counter", "value", nil).
			Return(nil, common.NewErrRecordNotFound("test/update-counter", "value", "mock"))

		updates := make(chan CounterInt64State, 10)
		cleanup := func() { close(updates) }
		connector.On("WatchCounterInt64", mock.Anything, "test/update-counter").
			Return(updates, cleanup, nil)

		counter := registry.GetCounterInt64("update-counter", 100).(*counterInt64)
		time.Sleep(100 * time.Millisecond) // Allow initialization

		operationCtx, operationCancel := context.WithTimeout(ctx, 35*time.Second)
		defer operationCancel()

		start := time.Now()
		value := counter.TryUpdate(operationCtx, 100, time.Now())
		elapsed := time.Since(start)

		assert.Equal(t, int64(100), value)
		// Should wait for lock ttl when lock is held
		assert.Less(t, elapsed, 35*time.Second, "TryUpdate should complete within lock ttl")
	})

	t.Run("validates fallback timeout configuration", func(t *testing.T) {
		// Test that fallback timeout validation works
		cfg := &common.SharedStateConfig{
			ClusterKey:      "test",
			FallbackTimeout: common.Duration(10 * time.Millisecond), // Too short
			LockTtl:         common.Duration(30 * time.Second),
			Connector: &common.ConnectorConfig{
				Id:     "test-memory",
				Driver: common.DriverMemory,
				Memory: &common.MemoryConnectorConfig{MaxItems: 100},
			},
		}

		err := cfg.Validate()
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "should be at least 100ms")

		// Test minimum timeout
		cfg.FallbackTimeout = common.Duration(50 * time.Millisecond)
		err = cfg.Validate()
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "should be at least 100ms")

		// Test valid timeout
		cfg.FallbackTimeout = common.Duration(1 * time.Second)
		err = cfg.Validate()
		assert.NoError(t, err)
	})

	t.Run("rollback callbacks are triggered when large rollback is applied", func(t *testing.T) {
		// Verifies that rollback detection triggers callbacks for monitoring/alerting
		// when a large rollback (gap > ignoreRollbackOf) is APPLIED.
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		connector := NewMockConnector("callback-test")
		registry := &sharedStateRegistry{
			appCtx:          ctx,
			clusterKey:      "test",
			logger:          &log.Logger,
			connector:       connector,
			fallbackTimeout: time.Second,
			lockTtl:         30 * time.Second,
			initializer:     util.NewInitializer(ctx, &log.Logger, nil),
		}

		updates := make(chan CounterInt64State, 10)
		cleanup := func() { close(updates) }

		connector.On("WatchCounterInt64", mock.Anything, "test/callback-counter").
			Return(updates, cleanup, nil)
		connector.On("Get", mock.Anything, ConnectorMainIndex, "test/callback-counter", "value", nil).
			Return([]byte(`{"v":200,"t":1,"b":"test"}`), nil)

		// ignoreRollbackOf=10 means small rollbacks (<= 10) are ignored
		counter := registry.GetCounterInt64("callback-counter", 10).(*counterInt64)
		time.Sleep(50 * time.Millisecond)

		assert.Equal(t, int64(200), counter.GetValue())

		// Track rollback callback invocations
		var callbackMu sync.Mutex
		var callbackCalls []struct{ current, new int64 }
		counter.OnLargeRollback(func(currentVal, newVal int64) {
			callbackMu.Lock()
			callbackCalls = append(callbackCalls, struct{ current, new int64 }{currentVal, newVal})
			callbackMu.Unlock()
		})

		// A large rollback (gap > ignoreRollbackOf=10) is held at first: no value change, no callback
		counter.processNewValue(UpdateSourceRemoteSync, 99, time.Now())
		assert.Equal(t, int64(200), counter.GetValue())

		// Once the lower side moved, it SHOULD be rolled back
		counter.processNewValue(UpdateSourceRemoteSync, 100, time.Now())
		assert.Equal(t, int64(100), counter.GetValue())

		// And callback SHOULD have been triggered
		callbackMu.Lock()
		defer callbackMu.Unlock()
		assert.Len(t, callbackCalls, 1, "rollback callback should be triggered")
		if len(callbackCalls) > 0 {
			assert.Equal(t, int64(200), callbackCalls[0].current)
			assert.Equal(t, int64(100), callbackCalls[0].new)
		}
	})
}

// TestCounterInt64_EarliestBlockSemantics tests that earliest block counters (ignoreRollbackOf=0)
// correctly accept decreases, which is needed when detection finds an earlier available block.
func TestCounterInt64_EarliestBlockSemantics(t *testing.T) {
	t.Run("earliest block accepts decrease via local update (processNewValue)", func(t *testing.T) {
		counter := &counterInt64{
			ignoreRollbackOf: 0, // earliest block mode: accept all rollbacks
			registry: &sharedStateRegistry{
				logger: &log.Logger,
			},
		}
		counter.storeValue(1500) // Initial earliest block

		// Simulate detection that earliest is actually lower (e.g., re-detection found earlier block)
		// This is a DECREASE: 1500 → 1000
		updated := counter.processNewValue(UpdateSourceTryUpdate, 1000, time.Now())
		assert.True(t, updated, "should accept decrease with ignoreRollbackOf=0")
		assert.Equal(t, int64(1000), counter.GetValue())

		// Also accepts increases (forward progress due to pruning)
		updated = counter.processNewValue(UpdateSourceTryUpdate, 2000, time.Now())
		assert.True(t, updated, "should also accept increases")
		assert.Equal(t, int64(2000), counter.GetValue())
	})

	t.Run("earliest block accepts decrease via remote update (processNewState)", func(t *testing.T) {
		counter := &counterInt64{
			ignoreRollbackOf: 0, // earliest block mode: accept all rollbacks
			registry: &sharedStateRegistry{
				logger:     &log.Logger,
				instanceId: "test",
			},
		}
		counter.storeValue(1500)
		counter.updatedAtUnixMs.Store(1)

		// Remote update with fresher timestamp and lower value
		// This is a DECREASE: 1500 → 1000
		updated := counter.processNewState(UpdateSourceRemoteSync, CounterInt64State{
			Value:     1000, // Decrease from 1500
			UpdatedAt: 2,    // Fresher timestamp
			UpdatedBy: "remote-instance",
		})
		assert.True(t, updated, "should accept decrease with ignoreRollbackOf=0 via remote")
		assert.Equal(t, int64(1000), counter.GetValue())
	})

	t.Run("earliest block remote decrease rejected if timestamp is stale", func(t *testing.T) {
		counter := &counterInt64{
			ignoreRollbackOf: 0, // earliest block mode
			registry: &sharedStateRegistry{
				logger:     &log.Logger,
				instanceId: "test",
			},
		}
		counter.storeValue(1000)
		counter.updatedAtUnixMs.Store(10) // Local has timestamp 10

		// Remote update with STALE timestamp (should be rejected regardless of value)
		updated := counter.processNewState(UpdateSourceRemoteSync, CounterInt64State{
			Value:     500, // Even though it's a valid decrease
			UpdatedAt: 5,   // STALE - older than local
			UpdatedBy: "remote-instance",
		})
		assert.False(t, updated, "should reject stale timestamp even for ignoreRollbackOf=0")
		assert.Equal(t, int64(1000), counter.GetValue())
	})
}

// TestCounterInt64_RemoteRollbackCallback tests that large rollback callbacks are triggered
// via remote updates (processNewState) when the rollback is APPLIED.
func TestCounterInt64_RemoteRollbackCallback(t *testing.T) {
	t.Run("large rollback applied and callback fires on remote update", func(t *testing.T) {
		counter := &counterInt64{
			ignoreRollbackOf: 100, // Ignore rollbacks <= 100
			registry: &sharedStateRegistry{
				logger:     &log.Logger,
				instanceId: "test",
			},
		}
		counter.storeValue(10000)
		counter.updatedAtUnixMs.Store(1)
		// A large rollback to 4990 was held before; 5000 shows the lower side moved
		counter.processNewValue(UpdateSourceTryUpdate, 4990, time.Now())

		var callbackMu sync.Mutex
		var callbackCalls []struct{ current, new int64 }
		counter.OnLargeRollback(func(currentVal, newVal int64) {
			callbackMu.Lock()
			callbackCalls = append(callbackCalls, struct{ current, new int64 }{currentVal, newVal})
			callbackMu.Unlock()
		})

		// Remote update with large rollback (gap=5000 > ignoreRollbackOf=100)
		updated := counter.processNewState(UpdateSourceRemoteSync, CounterInt64State{
			Value:     5000, // 5000 blocks rollback
			UpdatedAt: 2,    // Fresher timestamp
			UpdatedBy: "remote-instance",
		})

		// Value SHOULD be rolled back (large rollback is applied)
		assert.True(t, updated)
		assert.Equal(t, int64(5000), counter.GetValue())

		// And callback SHOULD have been triggered
		callbackMu.Lock()
		defer callbackMu.Unlock()
		assert.Len(t, callbackCalls, 1, "rollback callback should fire on remote large rollback")
		if len(callbackCalls) > 0 {
			assert.Equal(t, int64(10000), callbackCalls[0].current)
			assert.Equal(t, int64(5000), callbackCalls[0].new)
		}
	})

	t.Run("small rollback ignored and callback does NOT fire", func(t *testing.T) {
		counter := &counterInt64{
			ignoreRollbackOf: 100, // Ignore rollbacks <= 100
			registry: &sharedStateRegistry{
				logger:     &log.Logger,
				instanceId: "test",
			},
		}
		counter.storeValue(10000)
		counter.updatedAtUnixMs.Store(1)

		var callbackCalls []struct{ current, new int64 }
		counter.OnLargeRollback(func(currentVal, newVal int64) {
			callbackCalls = append(callbackCalls, struct{ current, new int64 }{currentVal, newVal})
		})

		// Remote update with small rollback (gap=50 <= ignoreRollbackOf=100)
		updated := counter.processNewState(UpdateSourceRemoteSync, CounterInt64State{
			Value:     9950, // Only 50 blocks rollback
			UpdatedAt: 2,
			UpdatedBy: "remote-instance",
		})

		// Value should NOT be rolled back (small rollback ignored)
		assert.False(t, updated)
		assert.Equal(t, int64(10000), counter.GetValue())
		assert.Len(t, callbackCalls, 0, "callback should not fire for small rollback")
	})

	// This test verifies the fix for a bug where small rollback rejection would not update
	// the local timestamp correctly, causing reconciliation to fail to push back the higher local value.
	// The fix: when rejecting a small rollback from remote with newer timestamp, advance local
	// timestamp past remote's so our higher value wins reconciliation.
	t.Run("small rollback rejected advances timestamp past remote (reconciliation bug fix)", func(t *testing.T) {
		counter := &counterInt64{
			ignoreRollbackOf: 100, // Ignore rollbacks <= 100
			registry: &sharedStateRegistry{
				logger:     &log.Logger,
				instanceId: "test",
			},
		}
		// Local has value=10000 with timestamp=50
		counter.storeValue(10000)
		counter.updatedAtUnixMs.Store(50)

		// Remote sends a small rollback with newer timestamp
		// Value: 9950 (gap=50 <= 100, small rollback)
		// UpdatedAt: 100 (newer than local's 50)
		remoteState := CounterInt64State{
			Value:     9950,
			UpdatedAt: 100,
			UpdatedBy: "remote-instance",
		}

		updated := counter.processNewState(UpdateSourceRemoteSync, remoteState)

		// Value should NOT be rolled back (small rollback ignored)
		assert.False(t, updated)
		assert.Equal(t, int64(10000), counter.GetValue())

		// CRITICAL: Timestamp should be ADVANCED past remote's timestamp!
		// This ensures our higher local value wins reconciliation:
		//   local.UpdatedAt (>100) > remote.UpdatedAt (100) => TRUE
		// And the higher local value WILL be pushed back to remote.
		localTs := counter.updatedAtMs()
		assert.Greater(t, localTs, int64(100), "timestamp should be advanced past remote's when small rollback is rejected")
		// The order key moved; freshness did not (spec §14).
		assert.True(t, counter.ReportAt().IsZero(), "a rejected remote state is no report")
		assert.True(t, counter.IsStale(time.Hour))
	})

	t.Run("large rollback accepted DOES update timestamp", func(t *testing.T) {
		counter := &counterInt64{
			ignoreRollbackOf: 100, // Ignore rollbacks <= 100
			registry: &sharedStateRegistry{
				logger:     &log.Logger,
				instanceId: "test",
			},
		}
		// Local has value=10000 with timestamp=50
		counter.storeValue(10000)
		counter.updatedAtUnixMs.Store(50)
		// A large rollback to 4990 was held before; 5000 shows the lower side moved
		counter.processNewValue(UpdateSourceTryUpdate, 4990, time.Now())

		// Remote sends a large rollback with newer timestamp
		// Value: 5000 (gap=5000 > 100, large rollback - should be accepted)
		// UpdatedAt: 100 (newer than local's 50)
		remoteState := CounterInt64State{
			Value:     5000,
			UpdatedAt: 100,
			UpdatedBy: "remote-instance",
		}

		updated := counter.processNewState(UpdateSourceRemoteSync, remoteState)

		// Value should be rolled back (large rollback accepted)
		assert.True(t, updated)
		assert.Equal(t, int64(5000), counter.GetValue())

		// Timestamp SHOULD be updated since we accepted the value
		localTs := counter.updatedAtMs()
		assert.Equal(t, int64(100), localTs, "timestamp should be updated when large rollback is accepted")
	})

	t.Run("forward progress update DOES update timestamp", func(t *testing.T) {
		counter := &counterInt64{
			ignoreRollbackOf: 100,
			registry: &sharedStateRegistry{
				logger:     &log.Logger,
				instanceId: "test",
			},
		}
		// Local has value=10000 with timestamp=50
		counter.storeValue(10000)
		counter.updatedAtUnixMs.Store(50)

		// Remote sends a higher value with newer timestamp
		remoteState := CounterInt64State{
			Value:     11000,
			UpdatedAt: 100,
			UpdatedBy: "remote-instance",
		}

		updated := counter.processNewState(UpdateSourceRemoteSync, remoteState)

		// Value should be updated (forward progress)
		assert.True(t, updated)
		assert.Equal(t, int64(11000), counter.GetValue())

		// Timestamp SHOULD be updated since we accepted the value
		localTs := counter.updatedAtMs()
		assert.Equal(t, int64(100), localTs, "timestamp should be updated when value increases")
	})

	t.Run("same value update DOES update timestamp", func(t *testing.T) {
		counter := &counterInt64{
			ignoreRollbackOf: 100,
			registry: &sharedStateRegistry{
				logger:     &log.Logger,
				instanceId: "test",
			},
		}
		// Local has value=10000 with timestamp=50
		counter.storeValue(10000)
		counter.updatedAtUnixMs.Store(50)

		// Remote sends same value with newer timestamp
		remoteState := CounterInt64State{
			Value:     10000,
			UpdatedAt: 100,
			UpdatedBy: "remote-instance",
		}

		updated := counter.processNewState(UpdateSourceRemoteSync, remoteState)

		// Value not changed, but should return false and update timestamp
		assert.False(t, updated)
		assert.Equal(t, int64(10000), counter.GetValue())

		// Timestamp SHOULD be updated to mark as fresh since remote is newer
		localTs := counter.updatedAtMs()
		assert.Equal(t, int64(100), localTs, "timestamp should be updated when same value but newer remote timestamp")
	})
}

// TestCounterInt64_TimestampCollision tests that allocateUpdatedAtMs produces unique timestamps
// even when called rapidly within the same millisecond.
func TestCounterInt64_TimestampCollision(t *testing.T) {
	t.Run("allocateUpdatedAtMs produces monotonically increasing timestamps", func(t *testing.T) {
		base := &baseSharedVariable{}

		// Rapidly allocate many timestamps
		timestamps := make([]int64, 1000)
		for i := 0; i < 1000; i++ {
			timestamps[i] = base.allocateUpdatedAtMs()
		}

		// All should be strictly increasing
		for i := 1; i < len(timestamps); i++ {
			assert.Greater(t, timestamps[i], timestamps[i-1],
				"timestamp %d should be > timestamp %d", i, i-1)
		}
	})

	t.Run("concurrent allocations produce unique timestamps", func(t *testing.T) {
		base := &baseSharedVariable{}

		var wg sync.WaitGroup
		results := make(chan int64, 100)

		// 10 goroutines each allocate 10 timestamps
		for g := 0; g < 10; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < 10; i++ {
					results <- base.allocateUpdatedAtMs()
				}
			}()
		}
		wg.Wait()
		close(results)

		// Collect all timestamps
		seen := make(map[int64]bool)
		for ts := range results {
			assert.False(t, seen[ts], "duplicate timestamp detected: %d", ts)
			seen[ts] = true
		}
		assert.Equal(t, 100, len(seen), "should have 100 unique timestamps")
	})
}

// TestCounterInt64_BackgroundPushCoalescing tests that multiple rapid TryUpdate calls
// are coalesced into fewer remote pushes.
func TestCounterInt64_BackgroundPushCoalescing(t *testing.T) {
	t.Run("rapid updates are coalesced to fewer pushes", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		connector := NewMockConnector("coalesce-test")
		lock := &MockLock{}
		registry := &sharedStateRegistry{
			appCtx:          ctx,
			clusterKey:      "test",
			instanceId:      "test-instance",
			logger:          &log.Logger,
			connector:       connector,
			fallbackTimeout: time.Second,
			lockTtl:         30 * time.Second,
			lockMaxWait:     100 * time.Millisecond,
			initializer:     util.NewInitializer(ctx, &log.Logger, nil),
		}

		// Allow any number of publishes (coalesced)
		var publishCount atomic.Int32
		connector.On("PublishCounterInt64", mock.Anything, "test/coalesce-counter", mock.Anything).
			Run(func(args mock.Arguments) {
				publishCount.Add(1)
			}).Return(nil).Maybe()

		// Allow lock acquisition
		connector.On("Lock", mock.Anything, "test/coalesce-counter", mock.Anything, mock.Anything).
			Return(lock, nil).Maybe()
		lock.On("Unlock", mock.Anything).Return(nil).Maybe()
		connector.On("Get", mock.Anything, ConnectorMainIndex, "test/coalesce-counter", "value", nil).
			Return([]byte(`{"v":0,"t":1,"b":"test"}`), nil).Maybe()
		connector.On("Set", mock.Anything, "test/coalesce-counter", "value", mock.Anything, mock.Anything).
			Return(nil).Maybe()

		counter := &counterInt64{
			registry:         registry,
			key:              "test/coalesce-counter",
			ignoreRollbackOf: 1024,
		}

		// Rapidly fire 100 updates
		for i := 1; i <= 100; i++ {
			counter.TryUpdate(ctx, int64(i), time.Now())
		}

		// Wait for background pushes to complete
		time.Sleep(300 * time.Millisecond)

		// Final value should be 100
		assert.Equal(t, int64(100), counter.GetValue())

		// Publishes should be far fewer than 100 due to coalescing
		// The exact number varies but should definitely be < 50
		publishes := publishCount.Load()
		t.Logf("Total publishes for 100 updates: %d", publishes)
		assert.Less(t, publishes, int32(50), "publishes should be coalesced, got %d", publishes)
	})
}

// TestCounterInt64_SmallRollbackReconciliation tests that when a small rollback is rejected,
// the higher local value is still pushed to remote during background reconciliation.
// This is the integration test for the timestamp advancement fix.
func TestCounterInt64_SmallRollbackReconciliation(t *testing.T) {
	t.Run("rejected small rollback triggers push of higher local value to remote", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		connector := NewMockConnector("small-rollback-reconcile-test")
		lock := &MockLock{}
		registry := &sharedStateRegistry{
			appCtx:          ctx,
			clusterKey:      "test",
			instanceId:      "test-instance",
			logger:          &log.Logger,
			connector:       connector,
			fallbackTimeout: time.Second,
			lockTtl:         30 * time.Second,
			lockMaxWait:     100 * time.Millisecond,
			initializer:     util.NewInitializer(ctx, &log.Logger, nil),
		}

		// Track values pushed to remote
		var pushedValues []int64
		var pushedMu sync.Mutex

		connector.On("PublishCounterInt64", mock.Anything, "test/rollback-counter", mock.Anything).
			Run(func(args mock.Arguments) {
				st := args.Get(2).(CounterInt64State)
				pushedMu.Lock()
				pushedValues = append(pushedValues, st.Value)
				pushedMu.Unlock()
			}).Return(nil).Maybe()

		connector.On("Lock", mock.Anything, "test/rollback-counter", mock.Anything, mock.Anything).
			Return(lock, nil)
		lock.On("Unlock", mock.Anything).Return(nil)

		// Remote has lower value with NEWER timestamp (simulates another instance reporting lower value)
		// This is the scenario: remote has 9950 (t=100), local has 10000 (t=50)
		// Small rollback gap=50 <= ignoreRollbackOf=100, so rollback is rejected
		// But we should still push our higher value to remote
		connector.On("Get", mock.Anything, ConnectorMainIndex, "test/rollback-counter", "value", nil).
			Return([]byte(`{"v":9950,"t":100,"b":"other-instance"}`), nil)

		// Track if Set was called with our higher value
		var setCallValue int64
		var setCallCount int
		var setCallMu sync.Mutex

		connector.On("Set", mock.Anything, "test/rollback-counter", "value", mock.Anything, mock.Anything).
			Run(func(args mock.Arguments) {
				payload := args.Get(3).([]byte)
				var st CounterInt64State
				if err := common.SonicCfg.Unmarshal(payload, &st); err == nil {
					setCallMu.Lock()
					setCallValue = st.Value
					setCallCount++
					setCallMu.Unlock()
				}
			}).Return(nil)

		counter := &counterInt64{
			registry:         registry,
			key:              "test/rollback-counter",
			ignoreRollbackOf: 100, // Ignore rollbacks <= 100
		}
		// Local has higher value but older timestamp
		counter.storeValue(10000)
		counter.updatedAtUnixMs.Store(50) // Older than remote's 100

		// Trigger background push - this should:
		// 1. See remote.UpdatedAt (100) > local.UpdatedAt (50)
		// 2. Try to adopt remote's lower value (9950)
		// 3. Reject it as small rollback (gap=50 <= 100)
		// 4. Advance local timestamp past 100
		// 5. Push local's higher value (10000) to remote
		counter.scheduleBackgroundPushCurrent()

		// Wait for push to complete
		time.Sleep(300 * time.Millisecond)

		// Verify local value is unchanged (rollback rejected)
		assert.Equal(t, int64(10000), counter.GetValue())

		// Verify local timestamp was advanced past remote's
		localTs := counter.updatedAtMs()
		assert.Greater(t, localTs, int64(100), "local timestamp should be advanced past remote's")

		// CRITICAL: Verify Set was called with our higher local value
		setCallMu.Lock()
		assert.Equal(t, int64(10000), setCallValue, "should push higher local value to remote")
		assert.Greater(t, setCallCount, 0, "Set should have been called")
		setCallMu.Unlock()
	})
}

// TestCounterInt64_FresherLocalPushesToStaleRemote tests that when local state is fresher
// than remote, it gets pushed to remote during background reconciliation.
func TestCounterInt64_FresherLocalPushesToStaleRemote(t *testing.T) {
	t.Run("fresher local state is pushed to remote", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		connector := NewMockConnector("fresher-local-test")
		lock := &MockLock{}
		registry := &sharedStateRegistry{
			appCtx:          ctx,
			clusterKey:      "test",
			instanceId:      "test-instance",
			logger:          &log.Logger,
			connector:       connector,
			fallbackTimeout: time.Second,
			lockTtl:         30 * time.Second,
			lockMaxWait:     100 * time.Millisecond,
			initializer:     util.NewInitializer(ctx, &log.Logger, nil),
		}

		// Track if Set was called with our fresher value
		var setCallValue int64
		var setCallMu sync.Mutex

		connector.On("PublishCounterInt64", mock.Anything, "test/fresher-counter", mock.Anything).
			Return(nil).Maybe()
		connector.On("Lock", mock.Anything, "test/fresher-counter", mock.Anything, mock.Anything).
			Return(lock, nil)
		lock.On("Unlock", mock.Anything).Return(nil)

		// Remote has stale state (updatedAt=1)
		connector.On("Get", mock.Anything, ConnectorMainIndex, "test/fresher-counter", "value", nil).
			Return([]byte(`{"v":50,"t":1,"b":"stale-instance"}`), nil)

		connector.On("Set", mock.Anything, "test/fresher-counter", "value", mock.Anything, mock.Anything).
			Run(func(args mock.Arguments) {
				payload := args.Get(3).([]byte)
				var st CounterInt64State
				if err := common.SonicCfg.Unmarshal(payload, &st); err == nil {
					setCallMu.Lock()
					setCallValue = st.Value
					setCallMu.Unlock()
				}
			}).Return(nil)

		counter := &counterInt64{
			registry:         registry,
			key:              "test/fresher-counter",
			ignoreRollbackOf: 1024,
		}
		// Local has fresher state
		counter.storeValue(100)
		counter.updatedAtUnixMs.Store(time.Now().UnixMilli()) // Much fresher than remote's t=1

		// Trigger background push
		counter.scheduleBackgroundPushCurrent()

		// Wait for push to complete
		time.Sleep(200 * time.Millisecond)

		// Verify Set was called with our fresher local value
		setCallMu.Lock()
		assert.Equal(t, int64(100), setCallValue, "should push fresher local value to remote")
		setCallMu.Unlock()
	})
}

func TestCounterInt64_TryUpdate_NoRemoteWriteWithoutAdvance(t *testing.T) {
	registry, connector, ctx := setupTest("no-advance")
	connector.On("PublishCounterInt64", mock.Anything, "test", mock.Anything).Return(nil).Maybe()
	connector.On("Set", mock.Anything, "test", "value", mock.Anything, mock.Anything).Return(nil).Maybe()

	counter := &counterInt64{
		registry:         registry,
		key:              "test",
		ignoreRollbackOf: 1024,
	}
	counter.storeValue(100)
	counter.updatedAtUnixMs.Store(time.Now().UnixMilli())

	assert.Equal(t, int64(100), counter.TryUpdate(ctx, 100, time.Now()))
	assert.Equal(t, int64(100), counter.TryUpdate(ctx, 99, time.Now()))
	time.Sleep(50 * time.Millisecond)
	connector.AssertNotCalled(t, "Set", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	connector.AssertNotCalled(t, "PublishCounterInt64", mock.Anything, mock.Anything, mock.Anything)
}

// A lagging instance advancing its local value must not overwrite a higher
// remote value just because its local timestamp is newer.
func TestCounterInt64_BackgroundPush_DoesNotRegressHigherRemote(t *testing.T) {
	registry, connector, ctx := setupTest("no-regress")

	lock := &MockLock{}
	lock.On("Unlock", mock.Anything).Return(nil)
	connector.On("Lock", mock.Anything, "test", mock.Anything, mock.Anything).Return(lock, nil)
	connector.On("PublishCounterInt64", mock.Anything, "test", mock.Anything).Return(nil).Maybe()
	connector.On("Get", mock.Anything, ConnectorMainIndex, "test", "value", nil).
		Return([]byte(`{"v":105,"t":1,"b":"other-instance"}`), nil)
	connector.On("Set", mock.Anything, "test", "value", mock.Anything, mock.Anything).Return(nil).Maybe()

	counter := &counterInt64{
		registry:         registry,
		key:              "test",
		ignoreRollbackOf: 1024,
	}
	counter.storeValue(100)
	counter.updatedAtUnixMs.Store(time.Now().UnixMilli())

	counter.TryUpdate(ctx, 101, time.Now())
	assert.Eventually(t, func() bool { return counter.GetValue() == 105 }, time.Second, 10*time.Millisecond,
		"local counter should adopt the higher remote value")
	connector.AssertNotCalled(t, "Set", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

// TestCounterInt64_ZeroIsNotAHeadObservation covers the case where a shared head
// counter is asked to move to zero.
//
// Zero is the zero VALUE of an unset CounterInt64State, not an observation of a
// chain. When it reaches a head counter it is read as a rollback the size of the
// entire chain, which is by definition larger than ignoreRollbackOf, so the
// "only real reorgs get applied" rule waves it through and the shared head goes
// to 0 across every instance that receives it.
//
// Observed in production on the goldsky ECS edge on 2026-08-18: upstreams on
// unrelated networks and unrelated vendors recorded
// erpc_upstream_block_head_large_rollback values equal to their chain's full
// height (gravity-mainnet 129,890,975 against a head of 129,890,991;
// zksync-mainnet 71,589,976 against 71,589,993), in region-synchronised bursts
// that lined up with task restarts rather than with anything happening on-chain.
func TestCounterInt64_ZeroIsNotAHeadObservation(t *testing.T) {
	newHeadCounter := func(current int64) *counterInt64 {
		c := &counterInt64{
			ignoreRollbackOf: 1024, // latest/finalized heads: DefaultToleratedBlockHeadRollback
			registry: &sharedStateRegistry{
				logger:     &log.Logger,
				instanceId: "test",
			},
		}
		c.storeValue(current)
		c.updatedAtUnixMs.Store(1)
		return c
	}

	t.Run("remote zero does not roll the head back", func(t *testing.T) {
		counter := newHeadCounter(129_890_991)

		var rollbacks int
		counter.OnLargeRollback(func(int64, int64) { rollbacks++ })

		// Exactly what a restarting instance pushes when it has not polled yet:
		// a well-formed state, a fresher timestamp, and an empty value.
		updated := counter.processNewState(UpdateSourceRemoteSync, CounterInt64State{
			Value:     0,
			UpdatedAt: 2,
			UpdatedBy: "instance-that-just-started",
		})

		assert.False(t, updated, "a zero head must be rejected, not applied")
		assert.Equal(t, int64(129_890_991), counter.GetValue(), "head must survive a remote zero")
		assert.Zero(t, rollbacks, "a zero head is not a reorg and must not fire the rollback callback")
	})

	t.Run("the rejected zero must not keep winning reconciliation", func(t *testing.T) {
		counter := newHeadCounter(129_890_991)

		counter.processNewState(UpdateSourceRemoteSync, CounterInt64State{
			Value:     0,
			UpdatedAt: 500,
			UpdatedBy: "instance-that-just-started",
		})

		// Same handling as a rejected small rollback: our higher local value has
		// to out-rank the remote zero, or reconciliation pushes the zero straight
		// back at us on the next tick and the counter flaps forever.
		assert.Greater(t, counter.updatedAtMs(), int64(500),
			"local timestamp must advance past the rejected remote state")
	})

	t.Run("local zero does not roll the head back", func(t *testing.T) {
		counter := newHeadCounter(71_589_993)

		var rollbacks int
		counter.OnLargeRollback(func(int64, int64) { rollbacks++ })

		updated := counter.processNewValue(UpdateSourceTryUpdate, 0, time.Now())

		assert.False(t, updated, "a zero head must be rejected on the local path too")
		assert.Equal(t, int64(71_589_993), counter.GetValue())
		assert.Zero(t, rollbacks)
	})

	t.Run("negative values are rejected too", func(t *testing.T) {
		counter := newHeadCounter(1_000_000)

		assert.False(t, counter.processNewValue(UpdateSourceTryUpdate, -1, time.Now()))
		assert.Equal(t, int64(1_000_000), counter.GetValue())
	})

	t.Run("a real reorg is still applied", func(t *testing.T) {
		counter := newHeadCounter(1_000_000)

		var rollbacks int
		counter.OnLargeRollback(func(int64, int64) { rollbacks++ })

		// The guard must not blunt the behaviour it sits next to: a genuine deep
		// reorg is a positive value, still exceeds ignoreRollbackOf, and keeps
		// moving from its new height, so its second reading applies.
		assert.False(t, counter.processNewValue(UpdateSourceTryUpdate, 995_000, time.Now()), "a first large rollback is held")
		updated := counter.processNewValue(UpdateSourceTryUpdate, 995_002, time.Now())

		assert.True(t, updated, "a real reorg must still be applied")
		assert.Equal(t, int64(995_002), counter.GetValue())
		assert.Equal(t, 1, rollbacks)
	})

	t.Run("a chain that restarted lower and halted is followed after the hold", func(t *testing.T) {
		counter := newHeadCounter(1_000_000)

		for range 3 {
			assert.False(t, counter.processNewValue(UpdateSourceTryUpdate, 995_000, time.Now()), "a halted lower value is held")
		}
		assert.Equal(t, int64(1_000_000), counter.GetValue())

		// Only lower readings for the whole hold: the source is the chain now.
		held := *counter.state.Load()
		held.heldSince = rollbackClock() - largeRollbackMaxHold
		counter.state.Store(&held)
		assert.True(t, counter.processNewValue(UpdateSourceTryUpdate, 995_000, time.Now()), "a hold never lasts forever")
		assert.Equal(t, int64(995_000), counter.GetValue())
	})

	t.Run("earliest-block counters may still hold zero", func(t *testing.T) {
		// evm_state_poller creates the earliest-block counter with
		// ignoreRollbackOf=0. An archive node's earliest block IS 0, so the floor
		// must not apply there.
		counter := &counterInt64{
			ignoreRollbackOf: 0,
			registry: &sharedStateRegistry{
				logger:     &log.Logger,
				instanceId: "test",
			},
		}
		counter.storeValue(5_000_000)
		counter.updatedAtUnixMs.Store(1)

		updated := counter.processNewValue(UpdateSourceTryUpdate, 0, time.Now())

		assert.True(t, updated, "earliest-block counters legitimately move to 0")
		assert.Equal(t, int64(0), counter.GetValue())
	})
}

// A refresh that outlives updateMaxWait finishes in the background. When the
// caller's deadline extends fnTimeout past fallbackTimeout, a result that
// arrives after fallbackTimeout must still be applied.
func TestCounterInt64_TryUpdateIfStale_AsyncResultWithinExtendedTimeoutIsApplied(t *testing.T) {
	registry, connector, _ := setupTest("my-dev")
	registry.fallbackTimeout = 200 * time.Millisecond
	registry.updateMaxWait = 20 * time.Millisecond
	connector.On("PublishCounterInt64", mock.Anything, "my-dev/test-async-extended", mock.Anything).Return(nil).Maybe()
	connector.On("Lock", mock.Anything, "my-dev/test-async-extended", mock.Anything, mock.Anything).Return(nil, errors.New("not acquired")).Maybe()

	counter := &counterInt64{registry: registry, key: "my-dev/test-async-extended", ignoreRollbackOf: 1024}
	counter.storeValue(5)
	counter.updatedAtUnixMs.Store(time.Now().Add(-2 * time.Second).UnixMilli())

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	refreshFn := func(fnCtx context.Context) (int64, error) {
		select {
		case <-time.After(2 * time.Second):
			return 42, nil
		case <-fnCtx.Done():
			return 0, fnCtx.Err()
		}
	}

	value, err := counter.TryUpdateIfStale(ctx, time.Second, refreshFn)
	if !assert.NoError(t, err) {
		return
	}
	assert.Equal(t, int64(5), value, "foreground returns the current value once updateMaxWait passes")

	assert.Eventually(t, func() bool { return counter.GetValue() == 42 }, 4*time.Second, 20*time.Millisecond,
		"result delivered after fallbackTimeout but within the caller's deadline must be applied")
}

// A remote counter ahead of local by more than ignoreRollbackOf is still
// forward progress. Reconciling under a newer local timestamp must adopt it,
// not push the lower local value (which peers would then treat as a large
// rollback of the head). Then the chain resets (§19 C16): the drop's push
// loses the lock, the counter rises from the drop, and the older higher
// remote state stays the branch the drop left on every path (§14).
func TestCounterInt64_BackgroundPush_AdoptsFarAheadRemote(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	connector := NewMockConnector("far-ahead-remote")
	lock := &MockLock{}
	registry := &sharedStateRegistry{
		appCtx:          ctx,
		clusterKey:      "test",
		instanceId:      "test-instance",
		logger:          &log.Logger,
		connector:       connector,
		fallbackTimeout: time.Second,
		lockTtl:         30 * time.Second,
		lockMaxWait:     100 * time.Millisecond,
		initializer:     util.NewInitializer(ctx, &log.Logger, nil),
	}

	var stored atomic.Value
	lockLost := make(chan struct{})
	connector.On("PublishCounterInt64", mock.Anything, "test/far-ahead", mock.Anything).Return(nil).Maybe()
	connector.On("Lock", mock.Anything, "test/far-ahead", mock.Anything, mock.Anything).Return(lock, nil).Once()
	connector.On("Lock", mock.Anything, "test/far-ahead", mock.Anything, mock.Anything).
		Run(func(mock.Arguments) { close(lockLost) }).
		Return(nil, fmt.Errorf("lock test/far-ahead: %w", ErrLockHeld)).Once()
	connector.On("Lock", mock.Anything, "test/far-ahead", mock.Anything, mock.Anything).Return(lock, nil)
	lock.On("Unlock", mock.Anything).Return(nil)
	// Remote is 5000 ahead of local 100; gap > ignoreRollbackOf (1024).
	// Older remote timestamp: the stale-writer case the upper-bound used to miss.
	connector.On("Get", mock.Anything, ConnectorMainIndex, "test/far-ahead", "value", nil).
		Return([]byte(`{"v":5100,"t":1,"b":"peer"}`), nil)
	connector.On("Set", mock.Anything, "test/far-ahead", "value", mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) { stored.Store(string(args.Get(3).([]byte))) }).
		Return(nil).Maybe()

	counter := &counterInt64{
		registry:         registry,
		key:              "test/far-ahead",
		ignoreRollbackOf: 1024,
	}
	// Local lagging value with a newer timestamp than remote.
	counter.storeValue(100)
	counter.updatedAtUnixMs.Store(time.Now().UnixMilli() + 60_000)

	counter.scheduleBackgroundPushCurrent()

	assert.Eventually(t, func() bool { return counter.GetValue() == 5100 }, 2*time.Second, 20*time.Millisecond,
		"background reconcile must adopt a far-ahead remote instead of keeping the lagging local value")
	assert.Nil(t, stored.Load(), "must not overwrite remote with the lower local value")

	sentBeforeReset := time.Now().Add(-time.Second)
	assert.Equal(t, int64(5100), counter.TryUpdate(ctx, 9, time.Now()), "the reset's first reading is held")
	assert.Equal(t, int64(10), counter.TryUpdate(ctx, 10, time.Now()), "the reset moved on: a large rollback")
	<-lockLost
	assert.Nil(t, stored.Load(), "the drop's push lost the lock")
	assert.Equal(t, int64(11), counter.TryUpdate(ctx, 11, time.Now()))

	if !assert.Eventually(t, func() bool { s, _ := stored.Load().(string); return s != "" }, 2*time.Second, 20*time.Millisecond,
		"reconcile pushes the risen value over the older higher remote") {
		t.Fatalf("counter is %d, remote never written", counter.GetValue())
	}
	var st CounterInt64State
	assert.NoError(t, common.SonicCfg.Unmarshal([]byte(stored.Load().(string)), &st))
	assert.Equal(t, int64(11), st.Value)
	assert.Equal(t, int64(11), counter.GetValue(), "reconcile does not take back the state the drop left")

	assert.False(t, counter.processNewState(UpdateSourceRemoteSync, CounterInt64State{Value: 5100, UpdatedAt: 2, UpdatedBy: "peer"}),
		"a pubsub state stamped before the drop is the branch it left, however high")
	assert.Equal(t, int64(11), counter.TryUpdate(ctx, 5100, sentBeforeReset),
		"a poll sent before the drop is the branch it left")
	assert.Equal(t, int64(11), counter.GetValue())
	assert.True(t, counter.processNewState(UpdateSourceRemoteSync, CounterInt64State{Value: 12, UpdatedAt: counter.updatedAtMs(), UpdatedBy: "peer"}),
		"a higher state stamped after the drop is taken whatever its timestamp")
	assert.Equal(t, int64(12), counter.GetValue())
}

// A head counter is max-only on the pubsub path too (spec §14): after a
// peer stamped the counter 5 min ahead, honest higher values with older
// timestamps still land; an older large drop does not, a newer one does.
func TestCounterInt64_PubsubHeadCounterIsMaxOnly(t *testing.T) {
	registry, connector, _ := setupTest("my-dev")
	// Unbuffered: a send returns once the sync loop took the state, so every
	// state sent before it has been fully handled.
	updates := make(chan CounterInt64State)
	skewed := time.Now().Add(5 * time.Minute).UnixMilli()
	connector.On("WatchCounterInt64", mock.Anything, "my-dev/latest").Return(updates, func() {}, nil)
	connector.On("Get", mock.Anything, ConnectorMainIndex, "my-dev/latest", "value", nil).
		Return([]byte(fmt.Sprintf(`{"v":5000,"t":%d,"b":"skewed-peer"}`, skewed)), nil)

	counter := registry.GetCounterInt64("latest", 1024).(*counterInt64)
	var rollbacks atomic.Int32
	counter.OnLargeRollback(func(int64, int64) { rollbacks.Add(1) })
	assert.Eventually(t, func() bool { return counter.GetValue() == 5000 }, time.Second, 5*time.Millisecond)

	send := func(v, ts int64) {
		updates <- CounterInt64State{Value: v, UpdatedAt: ts, UpdatedBy: "honest-peer"}
	}
	send(5001, time.Now().UnixMilli())
	assert.Eventually(t, func() bool { return counter.GetValue() == 5001 }, time.Second, 5*time.Millisecond,
		"a higher value is taken whatever its timestamp")
	send(5002, time.Now().UnixMilli())
	assert.Eventually(t, func() bool { return counter.GetValue() == 5002 }, time.Second, 5*time.Millisecond)

	stale, small := rejectedTotal(rejectStaleTimestamp), rejectedTotal(rejectSmallRollback)
	send(1000, time.Now().UnixMilli())
	send(4990, time.Now().UnixMilli())
	send(5002, skewed) // a no-op marker: once it is taken, the drops before it were handled
	assert.Equal(t, int64(5002), counter.GetValue(), "a large drop older than the local state is rejected; a small one is noise")
	assert.Equal(t, int32(0), rollbacks.Load())
	assert.Equal(t, 1.0, rejectedTotal(rejectStaleTimestamp)-stale)
	assert.Equal(t, 1.0, rejectedTotal(rejectSmallRollback)-small)

	held := rejectedTotal(rejectHeldRollback)
	send(1000, skewed+1)
	send(1001, skewed+10)
	// The rollback callback runs after the value is stored; wait for it.
	assert.Eventually(t, func() bool { return rollbacks.Load() == 1 }, time.Second, 5*time.Millisecond,
		"a newer large drop is a rollback once its lower side moved")
	assert.Equal(t, int64(1001), counter.GetValue())
	assert.Equal(t, 1.0, rejectedTotal(rejectHeldRollback)-held, "its first reading is held")
	connector.AssertExpectations(t)
}

func rejectedTotal(reason string) float64 {
	return testutil.ToFloat64(telemetry.MetricSharedCounterRemoteRejectedTotal.WithLabelValues(reason))
}

// The rollback write (spec §14): a local rewind takes any drop without
// OnLargeRollback and reaches remote with the rewind mark, over an older
// higher remote; another instance takes a marked drop newer than its own
// state, while an unmarked one stays noise and an older marked one stale.
func TestCounterInt64_RewindMark(t *testing.T) {
	t.Run("local rewind is published marked and outranks the older higher remote", func(t *testing.T) {
		registry, connector, _ := setupTest("my-dev")
		lock := &MockLock{}
		lock.On("Unlock", mock.Anything).Return(nil)
		connector.On("Lock", mock.Anything, "rw", mock.Anything, mock.Anything).Return(lock, nil)
		connector.On("PublishCounterInt64", mock.Anything, "rw", mock.Anything).Return(nil)
		connector.On("Get", mock.Anything, ConnectorMainIndex, "rw", "value", nil).
			Return([]byte(`{"v":5000,"t":1,"b":"peer"}`), nil)
		var stored atomic.Value
		connector.On("Set", mock.Anything, "rw", "value", mock.Anything, mock.Anything).
			Run(func(args mock.Arguments) { stored.Store(string(args.Get(3).([]byte))) }).Return(nil)

		counter := &counterInt64{registry: registry, key: "rw", ignoreRollbackOf: 1024}
		counter.storeValue(5000)
		counter.updatedAtUnixMs.Store(1)
		var events []string
		var mu sync.Mutex
		record := func(e string) { mu.Lock(); events = append(events, e); mu.Unlock() }
		counter.OnRewind(func(v int64) { record(fmt.Sprintf("rewind %d", v)) })
		counter.OnValue(func(v int64) { record(fmt.Sprintf("value %d", v)) })
		counter.OnLargeRollback(func(int64, int64) { record("large rollback") })

		assert.False(t, counter.Rewind(5000), "not below the counter")
		assert.True(t, counter.Rewind(4950))
		assert.Equal(t, int64(4950), counter.GetValue())
		assert.Eventually(t, func() bool { s, _ := stored.Load().(string); return s != "" }, time.Second, 5*time.Millisecond)
		var st CounterInt64State
		assert.NoError(t, common.SonicCfg.Unmarshal([]byte(stored.Load().(string)), &st))
		assert.Equal(t, int64(4950), st.Value)
		assert.True(t, st.Rewind, "the stored state carries the rewind mark")
		assert.Greater(t, st.UpdatedAt, int64(1))
		assert.Equal(t, int64(4950), counter.GetValue(), "the older higher remote does not undo the rewind")
		mu.Lock()
		assert.Equal(t, []string{"rewind 4950", "value 4950"}, events)
		mu.Unlock()
	})

	t.Run("remote marked drop newer than local is taken; unmarked is noise; older is stale", func(t *testing.T) {
		counter := &counterInt64{
			ignoreRollbackOf: 1024,
			registry:         &sharedStateRegistry{logger: &log.Logger, instanceId: "test"},
		}
		counter.storeValue(5000)
		now := time.Now().UnixMilli()
		counter.updatedAtUnixMs.Store(now)
		var rewinds, rollbacks atomic.Int32
		counter.OnRewind(func(int64) { rewinds.Add(1) })
		counter.OnLargeRollback(func(int64, int64) { rollbacks.Add(1) })

		small, stale := rejectedTotal(rejectSmallRollback), rejectedTotal(rejectStaleTimestamp)
		assert.False(t, counter.processNewState(UpdateSourceRemoteSync, CounterInt64State{Value: 4950, UpdatedAt: now + 100_000}))
		assert.Equal(t, int64(5000), counter.GetValue(), "an unmarked small drop is noise")
		assert.Equal(t, 1.0, rejectedTotal(rejectSmallRollback)-small)

		assert.False(t, counter.processNewState(UpdateSourceRemoteSync, CounterInt64State{Value: 4950, UpdatedAt: now + 50_000, Rewind: true}))
		assert.Equal(t, int64(5000), counter.GetValue(), "a marked drop older than the local state is stale")
		assert.Equal(t, 1.0, rejectedTotal(rejectStaleTimestamp)-stale)

		small = rejectedTotal(rejectSmallRollback)
		assert.True(t, counter.processNewState(UpdateSourceRemoteSync, CounterInt64State{Value: 4950, UpdatedAt: now + 300_000, Rewind: true}))
		assert.Equal(t, int64(4950), counter.GetValue())
		assert.Equal(t, now+300_000, counter.updatedAtMs(), "no push-back: the order key is the rewind's")
		assert.Equal(t, int32(1), rewinds.Load())
		assert.Equal(t, int32(0), rollbacks.Load(), "a rewind counts against no upstream")
		assert.Equal(t, 0.0, rejectedTotal(rejectSmallRollback)-small)
		assert.True(t, counter.localState().Rewind)

		assert.False(t, counter.processNewState(UpdateSourceRemoteSync, CounterInt64State{Value: 5000, UpdatedAt: now + 250_000}),
			"a higher state stamped before the rewind is the branch it left")
		assert.True(t, counter.processNewState(UpdateSourceRemoteSync, CounterInt64State{Value: 4951, UpdatedAt: now + 400_000}),
			"a higher state stamped after the rewind is taken")
		assert.False(t, counter.localState().Rewind, "a rise clears the mark")
	})

	t.Run("a poll sent before the rewind does not undo it", func(t *testing.T) {
		registry, connector, _ := setupTest("my-dev")
		connector.On("PublishCounterInt64", mock.Anything, "rw-inflight", mock.Anything).Return(nil).Maybe()
		connector.On("Lock", mock.Anything, "rw-inflight", mock.Anything, mock.Anything).Return(nil, errors.New("lock taken")).Maybe()
		counter := &counterInt64{registry: registry, key: "rw-inflight", ignoreRollbackOf: 1024}
		counter.storeValue(5000)
		sent := time.Now().Add(-time.Second) // the poll left before the switch
		assert.True(t, counter.Rewind(4950))

		assert.Equal(t, int64(4950), counter.TryUpdate(context.Background(), 5000, sent),
			"the old branch's height from a poll sent before the rewind is not a rise")
		assert.True(t, counter.localState().Rewind)
		assert.Equal(t, int64(4951), counter.TryUpdate(context.Background(), 4951, time.Now()),
			"evidence taken after the rewind rises")
		assert.False(t, counter.localState().Rewind)
	})
}

// storeValue sets the counter's value with no drop, as a test's start.
func (c *counterInt64) storeValue(v int64) { c.state.Store(&counterState{v: v}) }

// storeReportAt dates the counter's value at at, as a test's start.
func (c *counterInt64) storeReportAt(at time.Time) {
	s := counterState{}
	if cur := c.state.Load(); cur != nil {
		s = *cur
	}
	s.at = at.UnixMilli()
	c.state.Store(&s)
}
