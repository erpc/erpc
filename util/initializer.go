package util

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bytedance/sonic"
	"github.com/rs/zerolog"
)

type InitializationState int

const (
	StateUninitialized InitializationState = iota
	StateInitializing
	StatePartial
	StateRetrying
	StateReady
	StateFailed
	StateFatal
)

func (s InitializationState) String() string {
	return []string{"uninitialized", "initializing", "partial", "retrying", "ready", "failed", "fatal"}[s]
}

type TaskState int

const (
	TaskPending TaskState = iota
	TaskRunning
	TaskSucceeded
	TaskTimedOut
	TaskFailed
	TaskFatal
)

func (s TaskState) String() string {
	return []string{"pending", "running", "succeeded", "timedOut", "failed", "fatal"}[s]
}

type BootstrapTask struct {
	Name         string
	Fn           func(ctx context.Context) error // Must respect ctx.Done()
	state        atomic.Int32                    // TaskState
	lastErr      atomic.Value                    // error
	lastAttempt  atomic.Value                    // time.Time
	lastFinished atomic.Value                    // time.Time
	ctxCancel    atomic.Value                    // context.CancelFunc
	doneVal      atomic.Value                    // chan struct{}
	attempts     atomic.Int32
	// attemptMu makes "claim Running + bump attempts" and "check attempt id +
	// leave Running" atomic, so a superseded attempt cannot finish the next one.
	// Every write of state holds it.
	attemptMu sync.Mutex
}

func NewBootstrapTask(name string, fn func(ctx context.Context) error) *BootstrapTask {
	t := &BootstrapTask{
		Name: name,
		Fn:   fn,
	}
	return t
}

type TaskError struct {
	TaskName  string
	Err       error
	Timestamp time.Time
	Attempt   int
}

type wrappedError struct {
	err error
}

func (t *BootstrapTask) Error() *TaskError {
	wr, _ := t.lastErr.Load().(wrappedError)
	if wr.err == nil {
		return nil
	}
	return &TaskError{
		TaskName:  t.Name,
		Err:       wr.err,
		Timestamp: t.lastAttempt.Load().(time.Time),
		Attempt:   int(t.attempts.Load()),
	}
}

// createNewDoneChannel re-creates the done channel for a fresh attempt.
// Must be called only after a successful CompareAndSwap to TaskRunning.
func (t *BootstrapTask) createNewDoneChannel() chan struct{} {
	newCh := make(chan struct{})
	t.doneVal.Store(newCh)
	return newCh
}

// Wait waits until the most recent attempt finishes (i.e., "done" is closed)
// or until the context is canceled.
// If the task has never begun (still pending), Wait will block until it eventually starts or ctx is canceled.
func (t *BootstrapTask) Wait(ctx context.Context) error {
	for {
		state := TaskState(t.state.Load())
		if state == TaskSucceeded || state == TaskFailed || state == TaskTimedOut || state == TaskFatal {
			lastErr, ok := t.lastErr.Load().(wrappedError)
			if ok && lastErr.err != nil {
				return lastErr.err
			}
			if state != TaskSucceeded {
				// A retry can start, clearing the error, between the state
				// read and the error read. Never report that as success.
				return fmt.Errorf("task %s %s without a recorded error", t.Name, state)
			}
			return nil
		}
		ch := t.doneVal.Load()
		if ch == nil {
			// The task hasn't started an attempt yet. If the state is no longer pending, break out.
			if state != TaskPending {
				// It's either running, failed, or succeeded => loop again so we re-fetch the channel.
				continue
			}
			// We'll just do a short sleep or yield.
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(10 * time.Millisecond):
				// keep looping until the task actually starts
				continue
			}
		} else {
			// We have a valid channel. Wait on it or until context is canceled.
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ch.(chan struct{}):
				// The attempt ended; re-check the terminal state so every
				// failure kind surfaces lastErr.
				continue
			}
		}
	}
}

// startAttempt moves the task from state `from` to Running and returns the new
// attempt's id, or false when another caller changed the state first.
func (t *BootstrapTask) startAttempt(from TaskState) (int32, bool) {
	t.attemptMu.Lock()
	defer t.attemptMu.Unlock()
	// #nosec G115 - We know TaskState is small enough that int->int32 won't overflow
	if !t.state.CompareAndSwap(int32(from), int32(TaskRunning)) {
		return 0, false
	}
	t.lastErr.Store(wrappedError{err: nil})
	t.lastAttempt.Store(time.Now())
	return t.attempts.Add(1), true
}

// finishAttempt applies terminal only while attemptID is still the current,
// Running attempt, so a reaped or superseded Fn cannot clobber a later retry.
func (t *BootstrapTask) finishAttempt(attemptID int32, terminal TaskState, err error) bool {
	t.attemptMu.Lock()
	defer t.attemptMu.Unlock()
	if t.attempts.Load() != attemptID || TaskState(t.state.Load()) != TaskRunning {
		return false
	}
	t.lastErr.Store(wrappedError{err: err})
	if terminal == TaskFailed || terminal == TaskTimedOut {
		t.lastFinished.Store(time.Now())
	}
	// #nosec G115 - We know TaskState is small enough that int->int32 won't overflow
	return t.state.CompareAndSwap(int32(TaskRunning), int32(terminal))
}

// setCancel records how to cancel attempt attemptID. It returns false when the
// attempt has already ended, so it must not run.
func (t *BootstrapTask) setCancel(attemptID int32, cancel context.CancelFunc) bool {
	t.attemptMu.Lock()
	defer t.attemptMu.Unlock()
	if t.attempts.Load() != attemptID || TaskState(t.state.Load()) != TaskRunning {
		return false
	}
	t.ctxCancel.Store(cancel)
	return true
}

type InitializerConfig struct {
	TaskTimeout   time.Duration
	AutoRetry     bool
	RetryFactor   float64
	RetryMinDelay time.Duration
	RetryMaxDelay time.Duration
}

type Initializer struct {
	appCtx   context.Context
	logger   *zerolog.Logger
	attempts atomic.Int32
	tasks    sync.Map
	tasksMu  sync.Mutex
	// runs runs every task attempt; Wait waits for them.
	runs Goroutines

	autoRetryActive atomic.Bool
	cancelAutoRetry atomic.Value // context.CancelFunc
	wakeAutoRetry   chan struct{}
	autoRetryWg     sync.WaitGroup
	stopMu          sync.Mutex
	stopped         atomic.Bool

	conf *InitializerConfig

	StateUpdates chan InitializationState
}

// Wait waits, once appCtx ended, until no task attempt or auto-retry loop
// runs; none starts after.
func (i *Initializer) Wait() {
	// Marked under stopMu, as Stop does, so no loop is added once Wait runs.
	i.stopMu.Lock()
	i.stopped.Store(true)
	i.stopMu.Unlock()
	i.autoRetryWg.Wait()
	i.runs.Wait()
}

func NewInitializer(appCtx context.Context, logger *zerolog.Logger, conf *InitializerConfig) *Initializer {
	if conf == nil {
		conf = &InitializerConfig{
			TaskTimeout:   120 * time.Second,
			AutoRetry:     true,
			RetryFactor:   1.5,
			RetryMinDelay: 3 * time.Second,
			RetryMaxDelay: 130 * time.Second,
		}
	}
	return &Initializer{
		appCtx:          appCtx,
		logger:          logger,
		attempts:        atomic.Int32{},
		autoRetryActive: atomic.Bool{},
		wakeAutoRetry:   make(chan struct{}, 1),
		conf:            conf,
	}
}

// Schedules tasks for execution (does not block).
// The caller is typically responsible for calling WaitForTasks after this returns.
func (i *Initializer) ExecuteTasks(ctx context.Context, tasks ...*BootstrapTask) error {
	if len(tasks) == 0 {
		return nil
	}
	if i.stopped.Load() {
		return fmt.Errorf("initializer stopped")
	}

	i.tasksMu.Lock()
	if i.stopped.Load() {
		i.tasksMu.Unlock()
		return fmt.Errorf("initializer stopped")
	}
	tasksToWait := make([]*BootstrapTask, 0, len(tasks))
	addedNew := false
	for _, task := range tasks {
		actual, existed := i.tasks.LoadOrStore(task.Name, task)
		if !existed {
			addedNew = true
		}
		bts := actual.(*BootstrapTask)
		i.logger.Debug().Bool("existed", existed).Int32("state", bts.state.Load()).Str("task", task.Name).Msg("executing task")
		tasksToWait = append(tasksToWait, bts)
	}
	i.tasksMu.Unlock()

	started := i.attemptRemainingTasks(true)
	if addedNew || len(started) > 0 {
		i.ensureAutoRetryIfEnabled()
		i.notifyAutoRetry()
		return i.waitForTasks(ctx, true, tasksToWait...)
	}

	return i.waitForTasks(ctx, false, tasksToWait...)
}

func (i *Initializer) WaitForTasks(ctx context.Context) error {
	allTasks := []*BootstrapTask{}
	i.tasks.Range(func(key, value interface{}) bool {
		allTasks = append(allTasks, value.(*BootstrapTask))
		return true
	})
	return i.waitForTasks(ctx, true, allTasks...)
}

// Wait for a set of tasks to complete or ctx to expire. Waits run in
// parallel so one hung task cannot consume the budget of the others.
func (i *Initializer) waitForTasks(ctx context.Context, logWarn bool, tasks ...*BootstrapTask) error {
	if len(tasks) == 0 {
		return nil
	}

	type waitResult struct {
		task *BootstrapTask
		err  error
	}
	errCh := make(chan waitResult, len(tasks))
	for _, task := range tasks {
		go func(task *BootstrapTask) {
			errCh <- waitResult{task: task, err: task.Wait(ctx)}
		}(task)
	}

	var errs []error
	var ctxErr error
	for range tasks {
		res := <-errCh
		if res.err == nil {
			continue
		}
		st := TaskState(res.task.state.Load())
		// A context error for a task still in flight means the wait itself
		// was aborted; a finished TimedOut task is a task failure.
		if (errors.Is(res.err, context.Canceled) || errors.Is(res.err, context.DeadlineExceeded)) &&
			(st == TaskPending || st == TaskRunning) {
			if ctxErr == nil {
				ctxErr = res.err
			}
			continue
		}
		errs = append(errs, res.err)
	}
	if ctxErr != nil {
		return ctxErr
	}
	if len(errs) > 0 {
		total := len(tasks)
		if logWarn {
			i.logger.Warn().Errs("tasks", errs).Msgf("initialization failed: %d/%d tasks failed", len(errs), total)
		} else {
			i.logger.Debug().Errs("tasks", errs).Msgf("initialization failed (cached): %d/%d tasks failed", len(errs), total)
		}
		// Keep the tasks' own errors reachable for typed error checks.
		if len(errs) == 1 {
			return errs[0]
		}
		return errors.Join(append([]error{fmt.Errorf("initialization failed: %d/%d tasks failed", len(errs), total)}, errs...)...)
	}
	return nil
}

// retryBackoff returns the minimum delay that must elapse after a task's last
// attempt before it may run again. It mirrors the auto-retry loop's schedule
// (RetryMinDelay growing by RetryFactor, capped at RetryMaxDelay) so the
// request path and the background loop pace re-attempts identically.
func (i *Initializer) retryBackoff(attempts int32) time.Duration {
	minDelay := i.conf.RetryMinDelay
	maxDelay := i.conf.RetryMaxDelay
	factor := i.conf.RetryFactor
	if minDelay <= 0 {
		minDelay = 3 * time.Second
	}
	if maxDelay <= 0 {
		maxDelay = 130 * time.Second
	}
	if factor < 1 {
		factor = 1.5
	}
	if attempts < 1 {
		return minDelay
	}
	d := float64(minDelay) * math.Pow(factor, float64(attempts-1))
	if d >= float64(maxDelay) {
		return maxDelay
	}
	return time.Duration(d)
}

// taskBackoffAnchor returns when the task's last attempt finished (falling back
// to when it started if no finish time was recorded). Anchoring backoff on finish
// prevents a task whose attempt duration exceeds RetryMinDelay from retrying with
// zero delay.
func (i *Initializer) taskBackoffAnchor(t *BootstrapTask) time.Time {
	if finished, ok := t.lastFinished.Load().(time.Time); ok && !finished.IsZero() {
		return finished
	}
	if started, ok := t.lastAttempt.Load().(time.Time); ok {
		return started
	}
	return time.Time{}
}

// taskReadyForRetry reports whether a failed/timed-out task's backoff has
// elapsed since its last attempt finished. A task with no recorded attempt is
// always ready (it has effectively never run).
func (i *Initializer) taskReadyForRetry(t *BootstrapTask) bool {
	anchor := i.taskBackoffAnchor(t)
	if anchor.IsZero() {
		return true
	}
	return time.Since(anchor) >= i.retryBackoff(t.attempts.Load())
}

// nextRetryDelay computes how long the auto-retry loop should sleep before the
// earliest non-terminal task becomes eligible for another attempt. Using per-task
// backoff keeps a newly added failing task on a short initial retry cadence even
// when an older persistently-failing task has backed off to RetryMaxDelay.
func (i *Initializer) nextRetryDelay() time.Duration {
	minDelay := i.conf.RetryMinDelay
	if minDelay <= 0 {
		minDelay = 3 * time.Second
	}
	maxDelay := i.conf.RetryMaxDelay
	if maxDelay <= 0 {
		maxDelay = 130 * time.Second
	}

	var best time.Duration
	haveDelay := false
	haveRunning := false
	now := time.Now()

	i.tasks.Range(func(_, value interface{}) bool {
		t := value.(*BootstrapTask)
		switch TaskState(t.state.Load()) {
		case TaskPending:
			best = 0
			haveDelay = true
			return false
		case TaskFailed, TaskTimedOut:
			anchor := i.taskBackoffAnchor(t)
			var rem time.Duration
			if !anchor.IsZero() {
				rem = i.retryBackoff(t.attempts.Load()) - now.Sub(anchor)
				if rem < 0 {
					rem = 0
				}
			}
			if !haveDelay || rem < best {
				best = rem
				haveDelay = true
			}
		case TaskRunning:
			haveRunning = true
		}
		return true
	})

	if !haveDelay {
		if haveRunning {
			return minDelay
		}
		return 0
	}
	if best > maxDelay {
		return maxDelay
	}
	return best
}

func (i *Initializer) notifyAutoRetry() {
	if i.wakeAutoRetry == nil {
		return
	}
	select {
	case i.wakeAutoRetry <- struct{}{}:
	default:
	}
}

// attemptRemainingTasks tries to run any tasks in Pending, Failed or TimedOut states again,
// returning the slice of tasks actually started by this call.
// This function must use appContext to avoid premature cancellation of tasks when caller context is cancelled.
// The correct way to enforce timeout is to pass appropriate context to "waitForTasks()" function.
// To enforce timeout of task execution set proper TaskTimeout in InitializerConfig.
// To cancel a running task, use MarkTaskAsFailed() function instead.
//
// respectBackoff gates re-attempts of already-failed/timed-out tasks behind
// their per-task retry backoff so both the request path (ExecuteTasks) and the
// background auto-retry loop pace each task independently.
func (i *Initializer) attemptRemainingTasks(respectBackoff bool) []*BootstrapTask {
	i.tasksMu.Lock()
	defer i.tasksMu.Unlock()
	if i.stopped.Load() {
		return nil
	}

	var tasksToRun []*BootstrapTask

	wg := sync.WaitGroup{}
	i.tasks.Range(func(key, value interface{}) bool {
		wg.Add(1)
		t := value.(*BootstrapTask)
		state := TaskState(t.state.Load())
		if state == TaskPending || state == TaskFailed || state == TaskTimedOut {
			if respectBackoff && (state == TaskFailed || state == TaskTimedOut) && !i.taskReadyForRetry(t) {
				wg.Done()
				return true
			}
			// Attempt to swap from [Pending|Failed|Timeout] -> Running
			if attemptID, ok := t.startAttempt(state); ok {
				// Create a fresh done channel to signal this attempt's completion
				doneCh := t.createNewDoneChannel()
				tasksToRun = append(tasksToRun, t)

				if !i.runs.Go(func() { i.runAttempt(t, doneCh, attemptID, &wg) }) {
					t.finishAttempt(attemptID, TaskFailed, errInitializerStopped)
					wg.Done()
					close(doneCh)
				}
			} else {
				wg.Done()
			}
		} else {
			wg.Done()
		}
		return true
	})

	// Wait for tasks to "start" running. To wait for them to finish, use WaitForTasks()
	wg.Wait()
	return tasksToRun
}

// errInitializerStopped fails an attempt the initializer can no longer
// start: Wait began.
var errInitializerStopped = errors.New("initializer stopped")

// runAttempt runs attempt attemptID of bt and closes doneCh when it ends;
// started is done once the attempt runs or failed to.
func (i *Initializer) runAttempt(bt *BootstrapTask, doneCh chan struct{}, attemptID int32, started *sync.WaitGroup) {
	defer close(doneCh)

	if i.appCtx.Err() != nil {
		if bt.finishAttempt(attemptID, TaskFailed, i.appCtx.Err()) {
			i.logger.Warn().Str("task", bt.Name).Err(i.appCtx.Err()).Msg("initialization task context error")
		}
		started.Done()
		return
	}

	tctx, cancel := context.WithTimeout(i.appCtx, i.conf.TaskTimeout)
	if !bt.setCancel(attemptID, cancel) {
		cancel()
		started.Done()
		return
	}
	started.Done()
	err := bt.Fn(tctx)
	if err == nil {
		// If the function returns nil but context says we're canceled, treat it as an error
		err = tctx.Err()
	}

	if err == nil {
		if bt.finishAttempt(attemptID, TaskSucceeded, nil) {
			lastAttempt, _ := bt.lastAttempt.Load().(time.Time)
			i.logger.Info().Str("task", bt.Name).Dur("durationMs", time.Since(lastAttempt)).Msg("initialization task succeeded")
		}
		return
	}
	// Detect fatal control errors without importing the common package to avoid cycles
	var fatal interface{ IsTaskFatal() bool }
	if errors.As(err, &fatal) {
		// Fatal errors should stop retries
		// Unwrap underlying error if available
		underlying := err
		if uw, ok := err.(interface{ Unwrap() error }); ok && uw.Unwrap() != nil {
			underlying = uw.Unwrap()
		}
		if bt.finishAttempt(attemptID, TaskFatal, underlying) {
			i.logger.Error().Str("task", bt.Name).Err(underlying).Msg("initialization task fatal error")
		}
		return
	}
	if !errors.Is(err, context.Canceled) {
		if cause := context.Cause(tctx); cause != nil {
			err = cause
		}
	} else {
		// Preserve a reason already set (e.g. by reap) when canceled.
		if wr, ok := bt.lastErr.Load().(wrappedError); ok && wr.err != nil {
			err = wr.err
		}
	}
	terminal := TaskFailed
	if errors.Is(err, context.DeadlineExceeded) {
		terminal = TaskTimedOut
	}
	if bt.finishAttempt(attemptID, terminal, err) {
		i.logger.Warn().Str("task", bt.Name).Err(err).Str("state", terminal.String()).Msg("initialization task failed")
	}
}

func (i *Initializer) State() InitializationState {
	var total, pending, running, succeeded, failed, timedOut, fatal int
	i.tasks.Range(func(key, value interface{}) bool {
		t := value.(*BootstrapTask)
		state := TaskState(t.state.Load())
		switch state {
		case TaskPending:
			pending++
		case TaskRunning:
			running++
		case TaskSucceeded:
			succeeded++
		case TaskFailed:
			failed++
		case TaskTimedOut:
			timedOut++
		case TaskFatal:
			fatal++
		}
		total++
		return true
	})
	i.logger.Trace().
		Int32("attempts", i.attempts.Load()).
		Int("total", total).
		Int("pending", pending).
		Int("running", running).
		Int("succeeded", succeeded).
		Int("failed", failed).
		Int("timedOut", timedOut).
		Int("fatal", fatal).
		Msg("calculating initialization state")

	if total == 0 {
		return StateUninitialized
	}
	if total == succeeded {
		return StateReady
	}

	// A fatal task must not mark the whole initializer fatal while other
	// tasks can still recover.
	retryable := failed + timedOut
	inFlight := pending + running
	nonTerminal := inFlight + retryable

	if nonTerminal > 0 {
		atp := i.attempts.Load()
		if atp > 1 {
			return StateRetrying
		}
		if inFlight > 0 {
			return StateInitializing
		}
		// Only retryable tasks left (awaiting auto-retry), nothing in-flight.
		if succeeded > 0 || fatal > 0 {
			return StatePartial
		}
		return StateFailed
	}

	// All terminal: succeeded and/or fatal only.
	if fatal == total {
		return StateFatal
	}
	if fatal > 0 {
		return StatePartial
	}
	return StateInitializing
}

// reapOverdueRunningTasks moves Running tasks whose attempt exceeded
// TaskTimeout to TaskTimedOut, so a Fn that ignores its ctx leaves the task
// retryable instead of Running forever.
func (i *Initializer) reapOverdueRunningTasks() {
	now := time.Now()
	i.tasks.Range(func(_, value interface{}) bool {
		t := value.(*BootstrapTask)
		t.attemptMu.Lock()
		lastAttempt, _ := t.lastAttempt.Load().(time.Time)
		overdue := TaskState(t.state.Load()) == TaskRunning &&
			!lastAttempt.IsZero() && now.Sub(lastAttempt) >= i.conf.TaskTimeout
		if overdue {
			t.lastErr.Store(wrappedError{err: context.DeadlineExceeded})
			t.lastFinished.Store(now)
			t.state.Store(int32(TaskTimedOut))
			// Cancelled after the timeout is published, so the attempt's own
			// result cannot replace it, and under attemptMu, so no retry
			// starts before the attempt is cancelled.
			if cancel, ok := t.ctxCancel.Load().(context.CancelFunc); ok && cancel != nil {
				cancel()
			}
		}
		t.attemptMu.Unlock()
		if overdue {
			i.logger.Warn().
				Str("task", t.Name).
				Dur("runningFor", now.Sub(lastAttempt)).
				Msg("initialization task timed out while still running; reaped for retry")
		}
		return true
	})
}

func (i *Initializer) Status() *InitializerStatus {
	state := i.State()
	return &InitializerStatus{
		State: state,
		Tasks: i.tasksStatus(),
	}
}

func (i *Initializer) Errors() error {
	var errs []error
	i.tasks.Range(func(key, value interface{}) bool {
		// One load: a retry can clear lastErr between two Error() calls.
		if te := value.(*BootstrapTask).Error(); te != nil {
			errs = append(errs, te.Err)
		}
		return true
	})
	return errors.Join(errs...)
}

func (i *Initializer) MarkTaskAsFailed(name string, err error) {
	i.logger.Error().Str("task", name).Err(err).Msg("marking task as failed")
	i.tasks.Range(func(key, value interface{}) bool {
		t := value.(*BootstrapTask)
		if t.Name == name {
			t.attemptMu.Lock()
			t.lastErr.Store(wrappedError{err: err})
			t.lastFinished.Store(time.Now())
			previousState := TaskState(t.state.Swap(int32(TaskFailed)))
			// Cancelled under attemptMu, so no retry starts before this
			// attempt is cancelled.
			if previousState == TaskRunning {
				if ctxCancel, ok := t.ctxCancel.Load().(context.CancelFunc); ok && ctxCancel != nil {
					ctxCancel()
				}
			}
			t.attemptMu.Unlock()
			return false
		}
		return true
	})

	i.ensureAutoRetryIfEnabled()
	i.notifyAutoRetry()
}

func (i *Initializer) Stop(destroyFn func() error) error {
	i.logger.Debug().Msg("stopping initializer")

	// Mark stopped under stopMu before cancelling so ensureAutoRetryIfEnabled
	// cannot Add a new loop after Wait returns (or while Wait sees a zero
	// count). ExecuteTasks / attemptRemainingTasks also refuse work once
	// stopped so they cannot start tasks against destroyFn'd resources.
	i.stopMu.Lock()
	i.stopped.Store(true)
	cancel := i.cancelAutoRetry.Load()
	i.stopMu.Unlock()

	if cancel != nil {
		cancel.(context.CancelFunc)()
	}
	i.autoRetryWg.Wait()

	i.tasksMu.Lock()
	defer i.tasksMu.Unlock()

	// Now, wait for any tasks that might still be running to finish or fail.
	waitCtx, waitCancel := context.WithTimeout(i.appCtx, i.conf.TaskTimeout+100*time.Millisecond)
	defer waitCancel()

	// WaitForTasks will block until all tasks have ended (either succeeded or failed).
	if err := i.WaitForTasks(waitCtx); err != nil {
		i.logger.Warn().Err(err).Msg("failed waiting for tasks to finish within the stop sequence")
	}

	var err error
	if destroyFn != nil {
		err = destroyFn()
	}
	return err
}

type TaskStatus struct {
	Name        string
	State       TaskState
	Err         error
	LastAttempt time.Time
	Attempts    int
}

func (s *TaskStatus) MarshalJSON() ([]byte, error) {
	return sonic.Marshal(map[string]interface{}{
		"name":        s.Name,
		"state":       s.State.String(),
		"err":         s.Err,
		"lastAttempt": s.LastAttempt,
		"attempts":    s.Attempts,
	})
}
func (i *Initializer) tasksStatus() []TaskStatus {
	var statuses []TaskStatus
	i.tasks.Range(func(key, value interface{}) bool {
		t := value.(*BootstrapTask)
		lastAttempt, _ := t.lastAttempt.Load().(time.Time)
		var errVal error
		if ev := t.lastErr.Load(); ev != nil {
			wr, _ := ev.(wrappedError)
			errVal = wr.err
		}
		statuses = append(statuses, TaskStatus{
			Name:        t.Name,
			State:       TaskState(t.state.Load()),
			Err:         errVal,
			LastAttempt: lastAttempt,
			Attempts:    int(t.attempts.Load()),
		})
		return true
	})
	return statuses
}

// RangeTaskStates calls fn(name, state) for each registered task. Return
// false from fn to stop iteration early.
//
// Allocation-free streaming alternative to `Status().Tasks` for callers
// that only need (name, state) and don't want to materialize the full
// `[]TaskStatus`. Pprof on prod showed `tasksStatus`'s growslice +
// per-task TaskStatus allocs at ~10% CPU during the bootstrap-wait
// window, where `summarizeNetworkTasks` was calling Status() every
// 200ms and immediately throwing away the Err / LastAttempt / Attempts
// fields it didn't need.
func (i *Initializer) RangeTaskStates(fn func(name string, state TaskState) bool) {
	i.tasks.Range(func(_, value any) bool {
		t := value.(*BootstrapTask)
		return fn(t.Name, TaskState(t.state.Load()))
	})
}

type InitializerStatus struct {
	State     InitializationState
	LastError error
	Tasks     []TaskStatus
}

func (s *InitializerStatus) MarshalJSON() ([]byte, error) {
	return sonic.Marshal(map[string]interface{}{
		"state":     s.State.String(),
		"lastError": s.LastError,
		"tasks":     s.Tasks,
	})
}

// Start background auto-retry, if configured
func (i *Initializer) ensureAutoRetryIfEnabled() {
	if !i.conf.AutoRetry {
		return
	}
	i.stopMu.Lock()
	defer i.stopMu.Unlock()
	if i.stopped.Load() {
		return
	}
	if !i.hasPendingWork() {
		return
	}
	if i.autoRetryActive.Load() {
		return
	}
	i.autoRetryActive.Store(true)

	rctx, cancel := context.WithCancel(i.appCtx)
	i.cancelAutoRetry.Store(cancel)

	// Add to wait group under stopMu so Stop cannot Wait between Add and go.
	i.autoRetryWg.Add(1)
	go func() {
		defer i.autoRetryWg.Done()
		i.logger.Debug().Msg("initializer auto-retry loop started")
		i.autoRetryLoop(rctx)
		i.logger.Debug().Msg("initializer auto-retry loop finished")
	}()
}

// hasPendingWork reports whether any registered task is still in a non-terminal
// state (pending, running, failed, or timed-out) and could therefore benefit
// from another attempt. Only succeeded and fatal tasks are terminal.
//
// This is the auto-retry loop's stop condition. It deliberately does NOT key off
// State(): State() returns StateFatal as soon as ANY task is fatal, so keying
// the loop off it makes a single permanently-failing task (e.g. an upstream with
// a chainId mismatch) end auto-retry for every sibling task in the same
// initializer. Because one Initializer is shared across many independent
// resources (one bootstrap task per network/upstream), that stranded every
// not-yet-initialized resource until the process restarted.
func (i *Initializer) hasPendingWork() bool {
	pending := false
	i.tasks.Range(func(_, value interface{}) bool {
		switch TaskState(value.(*BootstrapTask).state.Load()) {
		case TaskPending, TaskRunning, TaskFailed, TaskTimedOut:
			pending = true
			return false // found one; stop iterating
		}
		return true
	})
	return pending
}

// Continually attempt tasks until every task is terminal (succeeded or fatal)
// or the context is canceled. Each task follows its own exponential backoff so
// persistently failing tasks calm down without starving newly added tasks or
// re-logging already-fatal/sleeping tasks on every cycle.
func (i *Initializer) autoRetryLoop(ctx context.Context) {
	if cancel := i.cancelAutoRetry.Load(); cancel != nil {
		defer cancel.(context.CancelFunc)()
	}
	defer i.autoRetryActive.Store(false)

	for {
		if ctx.Err() != nil {
			i.logger.Debug().Err(ctx.Err()).Msg("initialization auto-retry interrupted")
			return
		}
		if !i.hasPendingWork() {
			return
		}

		delay := i.nextRetryDelay()
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				i.logger.Debug().Err(ctx.Err()).Msg("initialization auto-retry interrupted")
				return
			case <-i.wakeAutoRetry:
				timer.Stop()
				// A new task was registered or marked failed; re-evaluate nextRetryDelay
				// before attempting so newly added tasks do not wait behind old backoffs.
				continue
			case <-timer.C:
			}
		}

		if ctx.Err() != nil {
			i.logger.Debug().Err(ctx.Err()).Msg("initialization auto-retry interrupted")
			return
		}

		started := i.attemptRemainingTasks(true)
		if len(started) == 0 {
			i.reapOverdueRunningTasks()
			if !i.hasPendingWork() {
				return
			}
			// Guard against tight spin if a timer fired slightly early or all
			// non-terminal tasks are still running.
			pause := i.nextRetryDelay()
			if pause <= 0 {
				pause = time.Millisecond
			}
			timer := time.NewTimer(pause)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-i.wakeAutoRetry:
				timer.Stop()
			case <-timer.C:
			}
			continue
		}

		i.attempts.Add(1)
		// Wait only for the tasks actually started in this retry cycle so
		// already-fatal or still-sleeping tasks are not re-logged every tick.
		waitCtx, waitCancel := context.WithTimeout(ctx, i.conf.TaskTimeout)
		err := i.waitForTasks(waitCtx, true, started...)
		waitCancel()
		i.reapOverdueRunningTasks()

		state := i.State()
		if !i.hasPendingWork() {
			return
		}
		if err != nil {
			nextDelay := i.nextRetryDelay()
			i.logger.Warn().Err(err).Str("state", state.String()).Msgf("initialization auto-retry failed, will retry in %v", nextDelay)
		}
	}
}
