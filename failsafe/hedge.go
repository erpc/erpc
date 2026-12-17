package failsafe

import (
	"context"
	"fmt"
	"reflect"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"
)

// hedgeTimerPool reuses *time.Timer across requests. Each `RunHedged`
// call allocates a Timer to schedule the NEXT hedge attempt; at high
// RPS that's tens of thousands of allocs/sec just for the dispatcher.
// Pooled timers must be carefully Stop()'d + drained on Put to avoid
// the next consumer firing on a stale tick.
//
// Heap profile on prod showed `time.NewTimer` as a per-request alloc
// site inside `RunHedged`. The pool eliminates it on the hot path
// where the timer is short-lived and used exactly once.
var hedgeTimerPool = sync.Pool{
	New: func() any {
		// `time.Hour` is arbitrary; we Reset to the real duration on
		// every Get. Initialized then Stopped so the channel is empty
		// when the first consumer pulls it from the pool.
		t := time.NewTimer(time.Hour)
		if !t.Stop() {
			<-t.C
		}
		return t
	},
}

// borrowHedgeTimer returns a *time.Timer ready to be Reset(d). The
// caller MUST eventually call `releaseHedgeTimer(t)` to return it to
// the pool — failing to do so just leaks the timer to the GC (still
// correct, just slower).
func borrowHedgeTimer(d time.Duration) *time.Timer {
	t := hedgeTimerPool.Get().(*time.Timer)
	t.Reset(d)
	return t
}

// releaseHedgeTimer stops `t` (draining any pending tick on `t.C`)
// and returns it to the pool. Safe to call multiple times. Pair with
// `borrowHedgeTimer`.
func releaseHedgeTimer(t *time.Timer) {
	if t == nil {
		return
	}
	// Stop + drain so the channel is empty for the next consumer.
	// Stop returns false when the timer has already fired (or been
	// stopped) — in either case we try to drain in case a tick is
	// still queued. The `default` keeps us non-blocking when the
	// channel is already empty.
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	hedgeTimerPool.Put(t)
}

type hedgeAttemptIndexKey struct{}
type hedgeSuppressKey struct{}

// SuppressFutureHedges prevents the enclosing RunHedged call from firing
// additional speculative hedge legs (for example, once the primary leg enters a
// self-hedging corroboration phase such as logsGate/logsProbe). Already-running
// sibling legs are unaffected.
func SuppressFutureHedges(ctx context.Context) {
	if ctx == nil {
		return
	}
	if flag, _ := ctx.Value(hedgeSuppressKey{}).(*atomic.Bool); flag != nil {
		flag.Store(true)
	}
}

// ClearHedgeScope resets any inherited hedge attempt index and suppression
// handle on ctx so a nested execution scope (such as a child Network.Forward)
// cannot observe or suppress an enclosing RunHedged call.
func ClearHedgeScope(ctx context.Context) context.Context {
	if ctx == nil {
		return nil
	}
	if HedgeAttemptIndex(ctx) != 0 {
		ctx = WithHedgeAttemptIndex(ctx, 0)
	}
	if flag, _ := ctx.Value(hedgeSuppressKey{}).(*atomic.Bool); flag != nil {
		ctx = context.WithValue(ctx, hedgeSuppressKey{}, (*atomic.Bool)(nil))
	}
	return ctx
}

// WithHedgeAttemptIndex returns a copy of ctx carrying the given 0-based
// hedge attempt index (0 for primary / non-hedged execution, 1..maxHedges for
// speculative hedges). Callers entering a fresh execution scope (such as a
// nested Network.Forward) should reset this to 0 so child requests do not
// inherit an enclosing hedge leg's index.
func WithHedgeAttemptIndex(ctx context.Context, idx int) context.Context {
	if ctx == nil {
		return nil
	}
	return context.WithValue(ctx, hedgeAttemptIndexKey{}, idx)
}

// HedgeAttemptIndex reports the 0-based attempt index inside RunHedged's inner
// callback: 0 for the primary attempt and 1..maxHedges for speculative hedges.
// Assigned synchronously before spawning each goroutine so callers can reliably
// distinguish primary from hedge attempts regardless of goroutine scheduling.
func HedgeAttemptIndex(ctx context.Context) int {
	if ctx == nil {
		return 0
	}
	v, _ := ctx.Value(hedgeAttemptIndexKey{}).(int)
	return v
}

// HedgeHooks lets the caller observe and guide hedge events. OnFire fires when
// an extra hedge attempt is spawned — useful for metric increments. OnIdle
// fires when every attempt returned without a winner and the next hedge waits
// for its timer; next is when that hedge fires. StopWhenIdle, when set, is
// consulted when a non-kept result drops pending to 0 while hedgeTimer is still
// armed; returning true returns that result immediately instead of waiting for
// the next hedge timer.
type HedgeHooks struct {
	OnFire       func(fireIdx int, delay time.Duration)
	OnIdle       func(next time.Time)
	StopWhenIdle func(r any, err error) bool
}

// hedgeResult is the value posted to the result channel by every
// participating goroutine. The receive loop selects exactly one winner
// based on the keep predicate; every other non-zero result is passed
// to the release callback.
type hedgeResult[R any] struct {
	r   R
	err error
}

// RunHedged runs `inner` in parallel up to maxHedges+1 times, racing for
// the first acceptable result. The first attempt fires immediately; each
// subsequent attempt fires after delayFn(idx) (idx starts at 1).
//
// Semantics:
//
//   - keep(r, err) decides whether a returned (r, err) is the winner.
//     When keep returns false, the result is treated as "not good
//     enough" and the race continues with the remaining hedges.
//
//   - release(r) is called once per non-kept R that was actually
//     produced. Pass nil when R has no cleanup (e.g. []byte). The
//     winner is NEVER released — the caller owns it.
//
//   - Sibling cancellation: once a winner is selected, ctx is canceled
//     for all in-flight hedges. Goroutines that complete after the
//     winner detect siblingCtx.Done() and release their results.
//
//   - Goroutine safety: every goroutine writes exactly once to the
//     result channel (cap = maxHedges+1, so sends never block).
func RunHedged[R any](
	parentCtx context.Context,
	maxHedges int,
	delayFn func(idx int) time.Duration,
	inner func(ctx context.Context) (R, error),
	keep func(r R, err error) bool,
	release func(R),
	hooks HedgeHooks,
) (R, error) {
	var zero R
	if maxHedges < 0 {
		maxHedges = 0
	}

	siblingCtx, cancelAll := context.WithCancel(parentCtx)
	defer cancelAll()

	var suppressed *atomic.Bool
	if maxHedges > 0 {
		suppressed = &atomic.Bool{}
		siblingCtx = context.WithValue(siblingCtx, hedgeSuppressKey{}, suppressed)
	} else if prev, _ := siblingCtx.Value(hedgeSuppressKey{}).(*atomic.Bool); prev != nil {
		siblingCtx = context.WithValue(siblingCtx, hedgeSuppressKey{}, (*atomic.Bool)(nil))
	}

	releaseIfNonZero := func(r R) {
		if release == nil {
			return
		}
		if !reflect.ValueOf(&r).Elem().IsZero() {
			release(r)
		}
	}

	resultCh := make(chan hedgeResult[R], maxHedges+1)
	fired := 0

	fire := func(idx int) {
		fired++
		if hooks.OnFire != nil && idx > 0 {
			// Best-effort: delayFn was already evaluated above; we don't
			// re-evaluate here. The hook just reports "hedge idx fired".
			hooks.OnFire(idx, 0)
		}
		attemptCtx := siblingCtx
		if idx > 0 || HedgeAttemptIndex(siblingCtx) != 0 {
			attemptCtx = WithHedgeAttemptIndex(siblingCtx, idx)
		}
		go func() {
			// A panic here would kill the process: no caller frame can recover a
			// goroutine. Surface it as this attempt's error instead.
			r, err := func() (r R, err error) {
				defer func() {
					if rec := recover(); rec != nil {
						err = fmt.Errorf("hedge attempt panic: %v\n%s", rec, debug.Stack())
					}
				}()
				return inner(attemptCtx)
			}()
			select {
			case resultCh <- hedgeResult[R]{r: r, err: err}:
			default:
				// Channel full (shouldn't happen given cap); release the result
				// to avoid leaking.
				releaseIfNonZero(r)
			}
		}()
	}

	var deferred []R
	flushDeferred := func() {
		for _, r := range deferred {
			releaseIfNonZero(r)
		}
		deferred = deferred[:0]
	}

	// Primary attempt fires immediately.
	fire(0)

	var pending int = 1
	var winner hedgeResult[R]
	var winnerSet bool
	var lastResult hedgeResult[R]
	var lastResultSet bool

	// Schedule next hedge timer if we have hedges left. Timer comes
	// from `hedgeTimerPool` — at high RPS this `time.NewTimer` was
	// a per-request alloc visible in the heap profile.
	var hedgeTimer *time.Timer
	// hedgeAt is when hedgeTimer fires.
	var hedgeAt time.Time
	resetHedgeTimer := func() {
		if hedgeTimer != nil {
			releaseHedgeTimer(hedgeTimer)
			hedgeTimer = nil
		}
		if fired-1 >= maxHedges {
			return
		}
		nextIdx := fired
		d := time.Duration(0)
		if delayFn != nil {
			d = delayFn(nextIdx)
		}
		if d < 0 {
			d = 0
		}
		hedgeAt = time.Now().Add(d)
		hedgeTimer = borrowHedgeTimer(d)
	}
	resetHedgeTimer()
	// Final cleanup — release whichever timer is currently armed at
	// loop exit (winner found / parent canceled / no candidates left).
	defer func() {
		if hedgeTimer != nil {
			releaseHedgeTimer(hedgeTimer)
		}
	}()

	getHedgeC := func() <-chan time.Time {
		if hedgeTimer == nil {
			return nil
		}
		return hedgeTimer.C
	}

	// Continue until all in-flight are done AND no more hedges can fire.
	// Without the hedgeTimer guard, a fast non-kept primary would exit
	// the loop before a scheduled hedge has a chance to spawn its
	// recovery attempt — losing the whole point of hedging.
	for pending > 0 || hedgeTimer != nil {
		select {
		case <-parentCtx.Done():
			// Timer cleanup handled by the deferred release at function
			// exit — no explicit Stop needed here.
			cancelAll()
			// Drain pending goroutines, releasing their results.
			for pending > 0 {
				res := <-resultCh
				pending--
				releaseIfNonZero(res.r)
			}
			if lastResultSet {
				releaseIfNonZero(lastResult.r)
				lastResultSet = false
			}
			flushDeferred()
			return zero, parentCtx.Err()

		case <-getHedgeC():
			releaseHedgeTimer(hedgeTimer)
			hedgeTimer = nil
			if suppressed != nil && suppressed.Load() {
				continue
			}
			// Hedge fires per its scheduled delay regardless of whether
			// a primary has already returned with an error. The race
			// continues if no winner was kept — operators want
			// recovery attempts even after a transient primary failure.
			fire(fired)
			pending++
			resetHedgeTimer()

		case res := <-resultCh:
			pending--
			if winnerSet {
				// We already have a winner — this is a late arrival.
				releaseIfNonZero(res.r)
				continue
			}
			if keep == nil || keep(res.r, res.err) {
				winner = res
				winnerSet = true
				cancelAll()
				if hedgeTimer != nil {
					releaseHedgeTimer(hedgeTimer)
					hedgeTimer = nil
				}
				// Continue draining; remaining goroutines will be released.
				continue
			}
			// Not a winner — remember it so we can return it later if
			// every sibling also ends up not-kept. Prefer preserving a prior
			// non-kept response (err == nil) over a subsequent error (e.g. a
			// tag-filtered hedge leg returning ErrNoUpstreamsLeftToSelect),
			// and defer releasing superseded results until pending == 0 so
			// concurrent sibling legs cannot observe a released response.
			if lastResultSet {
				if lastResult.err == nil && res.err != nil {
					deferred = append(deferred, res.r)
				} else {
					deferred = append(deferred, lastResult.r)
					lastResult = res
				}
			} else {
				lastResult = res
				lastResultSet = true
			}
			// If we have no more hedges to fire and no in-flight — or the caller
			// signaled that idle waiting after a completed attempt should stop —
			// return the best non-kept result immediately.
			if pending == 0 {
				flushDeferred()
				if hedgeTimer == nil || (suppressed != nil && suppressed.Load()) {
					return lastResult.r, lastResult.err
				}
				if hooks.StopWhenIdle != nil && hooks.StopWhenIdle(lastResult.r, lastResult.err) {
					return lastResult.r, lastResult.err
				}
			}
			if pending == 0 && hooks.OnIdle != nil {
				hooks.OnIdle(hedgeAt)
			}
		}
	}

	if winnerSet {
		if lastResultSet {
			releaseIfNonZero(lastResult.r)
		}
		flushDeferred()
		return winner.r, winner.err
	}
	flushDeferred()
	if lastResultSet {
		return lastResult.r, lastResult.err
	}
	return zero, nil
}
