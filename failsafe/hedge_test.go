package failsafe

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHedgeTimerPool_BorrowReleaseLifecycle — the basic pool
// contract: borrow returns a timer Reset to the requested duration,
// release stops + drains it for the next consumer. Reused timers
// must NOT fire on a stale tick from a previous lifecycle.
func TestHedgeTimerPool_BorrowReleaseLifecycle(t *testing.T) {
	// First borrow + release: arm a short timer, let it fire, then
	// release. The pool must drain the channel before storing.
	t1 := borrowHedgeTimer(5 * time.Millisecond)
	<-t1.C // let it fire — channel now has the value queued
	releaseHedgeTimer(t1)

	// Second borrow: get a timer (may or may not be the same one
	// from the pool — sync.Pool is opaque). Arm for a longer
	// duration. The C channel MUST start empty — a stale tick from
	// the previous lifecycle would fire immediately and break
	// hedge timing.
	t2 := borrowHedgeTimer(50 * time.Millisecond)
	select {
	case stale := <-t2.C:
		t.Fatalf("pool returned a timer with a stale tick queued (%v) — drain failed", stale)
	case <-time.After(10 * time.Millisecond):
		// Good — no stale tick.
	}
	// And the new arming must still work.
	select {
	case <-t2.C:
		// fired around 50ms — fine.
	case <-time.After(200 * time.Millisecond):
		t.Fatalf("borrowed timer did not fire on its new Reset duration")
	}
	releaseHedgeTimer(t2)
}

// TestHedgeTimerPool_ReleaseUnfiredTimer — releasing a timer that
// hasn't fired yet must Stop it cleanly. After release, the
// channel must be empty (no late tick leaks to the next consumer).
func TestHedgeTimerPool_ReleaseUnfiredTimer(t *testing.T) {
	t1 := borrowHedgeTimer(1 * time.Second)
	// Don't wait — release immediately while the timer is still armed.
	releaseHedgeTimer(t1)

	// Reborrow: if the previous timer were still armed, we'd risk
	// the next consumer seeing a tick at the ~1s mark.
	t2 := borrowHedgeTimer(10 * time.Millisecond)
	select {
	case <-t2.C:
		// Good — fired on the new duration, not the old 1s arming.
	case <-time.After(100 * time.Millisecond):
		t.Fatalf("borrowed timer did not fire — pool may have lost the C signal")
	}
	releaseHedgeTimer(t2)
}

// TestHedgeTimerPool_NilSafe — releaseHedgeTimer(nil) must be a no-op
// so callers can defer release without checking nil.
func TestHedgeTimerPool_NilSafe(t *testing.T) {
	assert.NotPanics(t, func() { releaseHedgeTimer(nil) })
}

// TestRunHedged_PrimaryWinsNoHedgeFired — the hedge timer pool
// integration. When the primary returns fast (well before the hedge
// delay), maxHedges should never fire. The timer must be borrowed
// AND released exactly once with no leaked goroutines or panics.
func TestRunHedged_PrimaryWinsNoHedgeFired(t *testing.T) {
	var fireCount atomic.Int32
	delayFn := func(idx int) time.Duration { return 100 * time.Millisecond }
	inner := func(ctx context.Context) ([]byte, error) {
		fireCount.Add(1)
		return []byte("primary"), nil
	}
	keep := func(r []byte, err error) bool { return err == nil && r != nil }

	r, err := RunHedged[[]byte](
		context.Background(),
		2, // maxHedges
		delayFn,
		inner,
		keep,
		nil,
		HedgeHooks{},
	)
	require.NoError(t, err)
	assert.Equal(t, []byte("primary"), r)
	assert.Equal(t, int32(1), fireCount.Load(),
		"primary won fast → no hedge attempts should have fired")
}

// TestRunHedged_HedgeFiresOnSlowPrimary — when primary is slower
// than the hedge delay, the hedge must fire. Confirms the pooled
// timer correctly drives the wake-up.
func TestRunHedged_HedgeFiresOnSlowPrimary(t *testing.T) {
	var fireCount atomic.Int32
	delayFn := func(idx int) time.Duration { return 20 * time.Millisecond }
	inner := func(ctx context.Context) ([]byte, error) {
		idx := fireCount.Add(1)
		if idx == 1 {
			// Primary: deliberately slower than hedge delay.
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(200 * time.Millisecond):
				return []byte("primary"), nil
			}
		}
		// Hedge attempt: returns quickly.
		return []byte("hedge"), nil
	}
	keep := func(r []byte, err error) bool { return err == nil && r != nil }

	start := time.Now()
	r, err := RunHedged[[]byte](
		context.Background(),
		1, // maxHedges
		delayFn,
		inner,
		keep,
		nil,
		HedgeHooks{},
	)
	elapsed := time.Since(start)

	require.NoError(t, err)
	assert.Equal(t, []byte("hedge"), r,
		"hedge should win the race since primary is slow")
	assert.Equal(t, int32(2), fireCount.Load(),
		"both primary and hedge should have fired")
	// Hedge fires at ~20ms; should win before primary at 200ms.
	assert.Less(t, elapsed, 150*time.Millisecond,
		"completed time should reflect the hedge winning, not the slow primary")
}

// TestRunHedged_ContextCanceled — when the parent context is
// canceled while the hedge timer is armed, the function must
// return cleanly. This exercises the timer-cleanup defer path.
func TestRunHedged_ContextCanceled(t *testing.T) {
	delayFn := func(idx int) time.Duration { return 1 * time.Second }
	inner := func(ctx context.Context) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	keep := func(r []byte, err error) bool { return err == nil }

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()

	_, err := RunHedged[[]byte](
		ctx,
		1,
		delayFn,
		inner,
		keep,
		nil,
		HedgeHooks{},
	)
	require.Error(t, err)
	assert.True(t, errors.Is(err, context.Canceled),
		"parent-cancel must surface as context.Canceled")
}

func TestRunHedged_HedgeAttemptIndexDistinguishesPrimaryFromHedges(t *testing.T) {
	t.Parallel()
	var seenPrimary, seenHedge atomic.Int32
	r, err := RunHedged[[]byte](
		context.Background(),
		2,
		func(int) time.Duration { return 0 }, // 0 delay exercises scheduling race
		func(ctx context.Context) ([]byte, error) {
			idx := HedgeAttemptIndex(ctx)
			if idx == 0 {
				seenPrimary.Add(1)
				return nil, errors.New("primary failed")
			}
			seenHedge.Add(1)
			return []byte("hedge"), nil
		},
		func(r []byte, err error) bool { return err == nil && r != nil },
		nil,
		HedgeHooks{},
	)
	require.NoError(t, err)
	assert.Equal(t, []byte("hedge"), r)
	assert.Equal(t, int32(1), seenPrimary.Load(), "exactly one attempt must see HedgeAttemptIndex == 0")
	assert.GreaterOrEqual(t, seenHedge.Load(), int32(1))
}

func TestRunHedged_NestedPrimaryResetsHedgeAttemptIndex(t *testing.T) {
	t.Parallel()
	assert.Nil(t, WithHedgeAttemptIndex(nil, 1))
	assert.Equal(t, 0, HedgeAttemptIndex(nil))

	parentCtx := WithHedgeAttemptIndex(context.Background(), 2)
	assert.Equal(t, 2, HedgeAttemptIndex(parentCtx))

	var seenPrimary, seenHedge1 atomic.Int32
	r, err := RunHedged[[]byte](
		parentCtx,
		1,
		func(int) time.Duration { return 0 },
		func(ctx context.Context) ([]byte, error) {
			switch HedgeAttemptIndex(ctx) {
			case 0:
				seenPrimary.Add(1)
				return nil, errors.New("inner primary failed")
			case 1:
				seenHedge1.Add(1)
				return []byte("inner-hedge"), nil
			default:
				t.Errorf("unexpected inherited hedge index %d", HedgeAttemptIndex(ctx))
				return nil, errors.New("inherited")
			}
		},
		func(r []byte, err error) bool { return err == nil && r != nil },
		nil,
		HedgeHooks{},
	)
	require.NoError(t, err)
	assert.Equal(t, []byte("inner-hedge"), r)
	assert.Equal(t, int32(1), seenPrimary.Load(), "inner primary must reset inherited hedge index to 0")
	assert.Equal(t, int32(1), seenHedge1.Load(), "inner hedge must observe index 1")
}

func TestRunHedged_StopWhenIdleExitsImmediatelyWithoutCancellingInFlightHedge(t *testing.T) {
	t.Parallel()

	t.Run("exits immediately on fast primary failure without waiting for hedgeDelay", func(t *testing.T) {
		var calls atomic.Int32
		start := time.Now()
		_, err := RunHedged[[]byte](
			context.Background(),
			2,
			func(int) time.Duration { return 500 * time.Millisecond },
			func(ctx context.Context) ([]byte, error) {
				calls.Add(1)
				return nil, errors.New("all upstreams failed")
			},
			func(r []byte, err error) bool { return err == nil && r != nil },
			nil,
			HedgeHooks{
				StopWhenIdle: func(r any, err error) bool { return err != nil },
			},
		)
		elapsed := time.Since(start)
		require.Error(t, err)
		assert.Equal(t, int32(1), calls.Load(), "StopWhenIdle must prevent redundant hedge launch")
		assert.Less(t, elapsed, 200*time.Millisecond, "must return immediately instead of sleeping for hedgeDelay")
	})

	t.Run("does not stop when a hedge is already in flight", func(t *testing.T) {
		var calls atomic.Int32
		hedgeStarted := make(chan struct{})
		r, err := RunHedged[[]byte](
			context.Background(),
			1,
			func(int) time.Duration { return 15 * time.Millisecond },
			func(ctx context.Context) ([]byte, error) {
				if HedgeAttemptIndex(ctx) == 0 {
					calls.Add(1)
					<-hedgeStarted
					return nil, errors.New("primary failed late")
				}
				calls.Add(1)
				close(hedgeStarted)
				time.Sleep(25 * time.Millisecond)
				return []byte("hedge-won"), nil
			},
			func(r []byte, err error) bool { return err == nil && r != nil },
			nil,
			HedgeHooks{
				StopWhenIdle: func(r any, err error) bool { return true },
			},
		)
		require.NoError(t, err)
		assert.Equal(t, []byte("hedge-won"), r)
		assert.Equal(t, int32(2), calls.Load())
	})
}

func TestRunHedged_SuppressFutureHedges(t *testing.T) {
	t.Parallel()

	t.Run("prevents scheduled hedge when primary suppresses before delay", func(t *testing.T) {
		var calls, hedgeFires atomic.Int32
		r, err := RunHedged[[]byte](
			context.Background(),
			2,
			func(int) time.Duration { return 20 * time.Millisecond },
			func(ctx context.Context) ([]byte, error) {
				calls.Add(1)
				SuppressFutureHedges(ctx)
				time.Sleep(80 * time.Millisecond)
				return []byte("primary-corroborated"), nil
			},
			func(r []byte, err error) bool { return err == nil && r != nil },
			nil,
			HedgeHooks{
				OnFire: func(int, time.Duration) { hedgeFires.Add(1) },
			},
		)
		require.NoError(t, err)
		assert.Equal(t, []byte("primary-corroborated"), r)
		assert.Equal(t, int32(1), calls.Load(), "only primary attempt must run after SuppressFutureHedges")
		assert.Equal(t, int32(0), hedgeFires.Load(), "OnFire must not trigger when hedges are suppressed")
	})

	t.Run("exits immediately without waiting for timer when suppressed primary returns non-kept error", func(t *testing.T) {
		var calls atomic.Int32
		start := time.Now()
		_, err := RunHedged[[]byte](
			context.Background(),
			2,
			func(int) time.Duration { return 500 * time.Millisecond },
			func(ctx context.Context) ([]byte, error) {
				calls.Add(1)
				SuppressFutureHedges(ctx)
				return nil, errors.New("probe failed")
			},
			func(r []byte, err error) bool { return err == nil && r != nil },
			nil,
			HedgeHooks{},
		)
		elapsed := time.Since(start)
		require.Error(t, err)
		assert.Equal(t, int32(1), calls.Load())
		assert.Less(t, elapsed, 200*time.Millisecond, "must exit immediately instead of waiting for suppressed hedge timer")
	})

	t.Run("ClearHedgeScope isolates nested scope from enclosing suppression", func(t *testing.T) {
		assert.Nil(t, ClearHedgeScope(nil))

		var outerCalls atomic.Int32
		r, err := RunHedged[[]byte](
			context.Background(),
			1,
			func(int) time.Duration { return 25 * time.Millisecond },
			func(ctx context.Context) ([]byte, error) {
				if HedgeAttemptIndex(ctx) == 0 {
					outerCalls.Add(1)
					nestedCtx := ClearHedgeScope(ctx)
					assert.Equal(t, 0, HedgeAttemptIndex(nestedCtx))
					// Suppressing inside the cleared nested scope must not suppress the outer hedge.
					SuppressFutureHedges(nestedCtx)
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-time.After(200 * time.Millisecond):
						return []byte("slow-primary"), nil
					}
				}
				outerCalls.Add(1)
				return []byte("outer-hedge"), nil
			},
			func(r []byte, err error) bool { return err == nil && r != nil },
			nil,
			HedgeHooks{},
		)
		require.NoError(t, err)
		assert.Equal(t, []byte("outer-hedge"), r)
		assert.Equal(t, int32(2), outerCalls.Load(), "outer hedge must still fire when nested cleared scope suppressed")
	})

	t.Run("in-flight leg 1 continues and can win when leg 0 suppresses leg 2", func(t *testing.T) {
		var calls atomic.Int32
		leg1Started := make(chan struct{})
		r, err := RunHedged[[]byte](
			context.Background(),
			2,
			func(int) time.Duration { return 25 * time.Millisecond },
			func(ctx context.Context) ([]byte, error) {
				idx := HedgeAttemptIndex(ctx)
				calls.Add(1)
				if idx == 0 {
					<-leg1Started
					SuppressFutureHedges(ctx)
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-time.After(200 * time.Millisecond):
						return []byte("slow-primary"), nil
					}
				}
				if idx == 1 {
					close(leg1Started)
					time.Sleep(60 * time.Millisecond)
					return []byte("leg1-winner"), nil
				}
				return []byte("unexpected-leg2"), nil
			},
			func(r []byte, err error) bool { return err == nil && r != nil },
			nil,
			HedgeHooks{},
		)
		require.NoError(t, err)
		assert.Equal(t, []byte("leg1-winner"), r)
		assert.Equal(t, int32(2), calls.Load(), "leg 1 must finish while leg 2 is suppressed")
	})

	t.Run("nested RunHedged with maxHedges 0 isolates outer suppression without ClearHedgeScope", func(t *testing.T) {
		var outerCalls atomic.Int32
		r, err := RunHedged[[]byte](
			context.Background(),
			1,
			func(int) time.Duration { return 25 * time.Millisecond },
			func(ctx context.Context) ([]byte, error) {
				outerCalls.Add(1)
				if HedgeAttemptIndex(ctx) == 0 {
					_, _ = RunHedged[[]byte](
						ctx,
						0,
						nil,
						func(innerCtx context.Context) ([]byte, error) {
							SuppressFutureHedges(innerCtx)
							return []byte("inner"), nil
						},
						nil,
						nil,
						HedgeHooks{},
					)
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-time.After(200 * time.Millisecond):
						return []byte("slow-primary"), nil
					}
				}
				return []byte("outer-hedge"), nil
			},
			func(r []byte, err error) bool { return err == nil && r != nil },
			nil,
			HedgeHooks{},
		)
		require.NoError(t, err)
		assert.Equal(t, []byte("outer-hedge"), r)
		assert.Equal(t, int32(2), outerCalls.Load())
	})
}

func TestRunHedged_LastResultPreservationAndRelease(t *testing.T) {
	t.Parallel()

	t.Run("preserves non-kept response over subsequent non-kept error", func(t *testing.T) {
		var released atomic.Int32
		leg1Started := make(chan struct{})
		primaryDone := make(chan struct{})
		r, err := RunHedged[[]byte](
			context.Background(),
			1,
			func(int) time.Duration { return 15 * time.Millisecond },
			func(ctx context.Context) ([]byte, error) {
				if HedgeAttemptIndex(ctx) == 0 {
					<-leg1Started
					defer close(primaryDone)
					return []byte("empty-primary"), nil
				}
				close(leg1Started)
				<-primaryDone
				time.Sleep(10 * time.Millisecond)
				return nil, errors.New("no upstreams left to select")
			},
			func([]byte, error) bool { return false },
			func([]byte) { released.Add(1) },
			HedgeHooks{},
		)
		require.NoError(t, err)
		assert.Equal(t, []byte("empty-primary"), r, "subsequent error leg must not clobber valid non-kept response")
		assert.Equal(t, int32(0), released.Load(), "returned response must not be released")
	})

	t.Run("releases superseded non-kept result once pending drains", func(t *testing.T) {
		var released []string
		var mu sync.Mutex
		r, err := RunHedged[[]byte](
			context.Background(),
			1,
			func(int) time.Duration { return 15 * time.Millisecond },
			func(ctx context.Context) ([]byte, error) {
				if HedgeAttemptIndex(ctx) == 0 {
					return []byte("empty-1"), nil
				}
				return []byte("empty-2"), nil
			},
			func([]byte, error) bool { return false },
			func(b []byte) {
				mu.Lock()
				released = append(released, string(b))
				mu.Unlock()
			},
			HedgeHooks{},
		)
		require.NoError(t, err)
		assert.Equal(t, []byte("empty-2"), r)
		assert.Equal(t, []string{"empty-1"}, released, "superseded non-kept result must be released without leaking")
	})

	t.Run("releases prior non-kept result when later hedge wins", func(t *testing.T) {
		var released []string
		var mu sync.Mutex
		r, err := RunHedged[[]byte](
			context.Background(),
			1,
			func(int) time.Duration { return 15 * time.Millisecond },
			func(ctx context.Context) ([]byte, error) {
				if HedgeAttemptIndex(ctx) == 0 {
					return []byte("empty-1"), nil
				}
				return []byte("present-2"), nil
			},
			func(b []byte, err error) bool { return err == nil && string(b) == "present-2" },
			func(b []byte) {
				mu.Lock()
				released = append(released, string(b))
				mu.Unlock()
			},
			HedgeHooks{},
		)
		require.NoError(t, err)
		assert.Equal(t, []byte("present-2"), r)
		assert.Equal(t, []string{"empty-1"}, released)
	})
}

// BenchmarkHedgeTimerPool_vs_NewTimer — pins the pool win. At high
// RPS this allocation differential is the entire reason for the
// pool's existence; if `New` is ever <= `Pool` we should reconsider.
func BenchmarkHedgeTimerPool_vs_NewTimer(b *testing.B) {
	d := 5 * time.Millisecond

	b.Run("DirectNewTimer", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			t := time.NewTimer(d)
			t.Stop()
		}
	})

	b.Run("BorrowReleasePool", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			t := borrowHedgeTimer(d)
			releaseHedgeTimer(t)
		}
	})
}
