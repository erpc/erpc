package data

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type SharedVariable interface {
	IsStale(staleness time.Duration) bool
}

type CounterInt64SharedVariable interface {
	SharedVariable
	GetValue() int64
	TryUpdateIfStale(ctx context.Context, staleness time.Duration, getNewValue func(ctx context.Context) (int64, error)) (int64, error)
	// UpdateIfStale is TryUpdateIfStale waiting for the refresh, its own or
	// the one in flight, until ctx ends instead of UpdateMaxWait.
	UpdateIfStale(ctx context.Context, staleness time.Duration, getNewValue func(ctx context.Context) (int64, error)) int64
	// TryUpdate reports newValue, its evidence taken at at (ReportAt).
	TryUpdate(ctx context.Context, newValue int64, at time.Time) int64
	// Report is TryUpdate that publishes an unchanged newValue too, so a
	// peer dates the counter (ReportAt) by this report as this instance
	// does. For a poll's own answers: one publish per poll at most.
	Report(newValue int64, at time.Time) int64
	OnValue(callback func(int64))
	// OnReport fires with ReportAt after each new value, its OnValue first,
	// and after each newer report of the same value, local or remote.
	OnReport(callback func(at time.Time))
	OnLargeRollback(callback func(currentVal, newVal int64))
	// Rewind lowers a head counter to newValue, a hash-proven height (spec
	// §14 rollback write): any drop, no OnLargeRollback, published with a
	// rewind mark. It reports whether the value moved.
	Rewind(newValue int64) bool
	// OnRewind fires on a rewind, local or remote, before OnValue.
	OnRewind(callback func(newVal int64))
	// ReportAt is when the evidence for the counter's value was taken, by
	// this instance's clock (spec §6.4, §14): a fetch's or a refresh's send
	// time, since its answer can show no later value than the source had
	// then; a remote value's writer report time or its receive time,
	// whichever is older, and none for an undated one. A new value brings
	// its own; the same value reported again never dates it back. Zero
	// before any.
	ReportAt() time.Time
	// Reported is GetValue and ReportAt from one snapshot: the time dates
	// that value, never one that replaced it between two reads.
	Reported() (value int64, at time.Time)
	// Publish publishes the counter's state as this instance holds it, its
	// ReportAt included, so a peer dates the value as this instance does. For
	// a poll whose evidence came from traffic (TryUpdate publishes no
	// unchanged value): one publish per poll at most, as Report.
	Publish()
	// Pull reads the counter's stored state now and applies it as the
	// store's watch does, for a reader that needs a peer's report before
	// the watch brings it (DynamoDB's watch reads every statePollInterval).
	Pull(ctx context.Context)
}

type baseSharedVariable struct {
	// updatedAtUnixMs is the reconcile order key: the newest state's
	// UpdatedAt, by its writer's clock. It never decides freshness (spec
	// §14), since a writer's clock may run ahead of this instance's.
	//
	// Semantics: unix milliseconds, monotonic increasing within a process.
	updatedAtUnixMs atomic.Int64
}

func (v *baseSharedVariable) updatedAtMs() int64 {
	return v.updatedAtUnixMs.Load()
}

// allocateUpdatedAtMs allocates a strictly-increasing UpdatedAt timestamp (unix ms) for a local update.
// It also stores the allocated value into updatedAtUnixMs, ensuring uniqueness even under concurrency.
func (v *baseSharedVariable) allocateUpdatedAtMs() int64 {
	for {
		current := v.updatedAtUnixMs.Load()
		next := time.Now().UnixMilli()
		if next <= current {
			next = current + 1
		}
		if v.updatedAtUnixMs.CompareAndSwap(current, next) {
			return next
		}
	}
}

// updateUpdatedAtMs atomically advances updatedAtUnixMs if newUpdatedAt is newer.
// Returns true if updatedAtUnixMs was advanced.
func (v *baseSharedVariable) updateUpdatedAtMs(newUpdatedAt int64) bool {
	for {
		current := v.updatedAtUnixMs.Load()
		if newUpdatedAt <= current {
			return false
		}
		if v.updatedAtUnixMs.CompareAndSwap(current, newUpdatedAt) {
			return true
		}
	}
}

// advanceTimestampPast advances updatedAtUnixMs to be strictly greater than remoteTs.
// Uses current wall clock if it's newer, otherwise uses remoteTs + 1.
// This is used when rejecting a remote value (e.g., small rollback) but wanting to
// ensure our local state will "win" the next reconciliation and get pushed to remote.
func (v *baseSharedVariable) advanceTimestampPast(remoteTs int64) {
	for {
		current := v.updatedAtUnixMs.Load()
		// Explicit check: if already past remoteTs, no action needed
		if current > remoteTs {
			return
		}
		// current <= remoteTs, need to advance past remoteTs
		next := time.Now().UnixMilli()
		if next <= remoteTs {
			next = remoteTs + 1
		}
		// At this point: next > remoteTs (guaranteed)
		if v.updatedAtUnixMs.CompareAndSwap(current, next) {
			return
		}
		// CAS failed, another goroutine modified timestamp - retry
	}
}

// counterState is a counter's value with its report time, the times of its
// last large drop or rewind and the large drop it holds, swapped as one
// pointer so they never disagree (spec §14). A head counter keeps those
// times while it rises from the drop: a higher state stamped before dropKey,
// or a local rise whose evidence predates dropAt, is the branch the drop left.
type counterState struct {
	v int64
	// at is when the value's evidence was taken, unix ms (ReportAt); 0 is
	// undated. A new value brings its own, so a value never reads as fresh
	// as another's report; the same value seen again keeps the newer one.
	at int64
	// rewind: the value is a rollback write (Rewind), local or remote; a
	// rise clears it.
	rewind bool
	// dropAt is this instance's clock, unix ms, when the drop was applied.
	dropAt int64
	// dropKey is the drop's order key (UpdatedAt): the remote writer's
	// stamp, or the key this instance allocated for its own drop.
	dropKey int64
	// held is the value the last large drop proposed since a reading within
	// ignoreRollbackOf (0 = none), heldSince (rollbackClock) when that run
	// of large drops began; see admits.
	held      int64
	heldSince time.Duration
}

// largeRollbackMaxHold bounds how long a large drop waits for its lower
// side to move. Readings at the real head in between restart the wait, so
// a provider that now and then answers from a node stuck far behind never
// reaches it, while a chain that restarted lower and halted there is
// followed after it: a hold that could last forever would be a frozen head.
const largeRollbackMaxHold = 5 * time.Minute

// rollbackClockBase anchors rollbackClock, a monotonic clock: a wall-clock
// step must not end or stretch a hold.
var rollbackClockBase = time.Now()

func rollbackClock() time.Duration { return time.Since(rollbackClockBase) }

func (s *counterState) value() int64 {
	if s == nil {
		return 0
	}
	return s.v
}

func (s *counterState) rewound() bool { return s != nil && s.rewind }

func (s *counterState) reportAt() int64 {
	if s == nil {
		return 0
	}
	return s.at
}

// rise is the state of a rise to v reported at at: the drop's times stay,
// a held drop goes (a reading above the value is the real head).
func (s *counterState) rise(v, at int64) *counterState {
	if s == nil {
		return &counterState{v: v, at: at}
	}
	return &counterState{v: v, at: at, dropAt: s.dropAt, dropKey: s.dropKey}
}

// stampedBeforeDrop: a remote state with order key ts predates the drop.
func (s *counterState) stampedBeforeDrop(ts int64) bool { return s != nil && ts < s.dropKey }

// takenBeforeDrop: local evidence taken at at predates the drop.
func (s *counterState) takenBeforeDrop(at time.Time) bool {
	return s != nil && at.UnixMilli() < s.dropAt
}

// admits reports whether a large drop to v applies now. A real deep reorg
// or a chain restarted lower keeps moving from its new height, so the drop
// applies once a proposal is above the one held. A source frozen far
// behind, such as a provider's load balancer sometimes answering from a
// stuck node, repeats one value, and its readings at the real head in
// between clear the hold (unheld), so its drop never applies. Lower
// readings alone for largeRollbackMaxHold also apply.
func (s *counterState) admits(v int64, now time.Duration) bool {
	return s.held > 0 && (v > s.held || now-s.heldSince >= largeRollbackMaxHold)
}

// hold is the state holding a large drop to v; a run of them keeps the
// time it began.
func (s *counterState) hold(v int64, now time.Duration) *counterState {
	h := *s
	h.held = v
	if s.held <= 0 {
		h.heldSince = now
	}
	return &h
}

// unheld is the state without its held drop, nil when it holds none: the
// steady state needs no swap.
func (s *counterState) unheld() *counterState {
	if s == nil || s.held == 0 {
		return nil
	}
	u := *s
	u.held, u.heldSince = 0, 0
	return &u
}

// seen is the state whose value was reported again at at: the held drop
// goes and the newer report time stays; nil when nothing changes.
func (s *counterState) seen(at int64) *counterState {
	if s == nil {
		if at <= 0 {
			return nil
		}
		return &counterState{at: at}
	}
	if s.held == 0 && at <= s.at {
		return nil
	}
	u := *s
	u.held, u.heldSince = 0, 0
	u.at = max(s.at, at)
	return &u
}

type counterInt64 struct {
	baseSharedVariable
	// attemptAtUnixMs is this instance's clock when its last refresh ended
	// (an answer, an error or the foreground timeout) or a waited refresh
	// started (UpdateIfStale): it debounces the next refresh, since a
	// report dated by a slow fetch's send time can be older than the
	// debounce at once.
	attemptAtUnixMs atomic.Int64
	registry        *sharedStateRegistry
	key             string
	state           atomic.Pointer[counterState]
	updateMu        sync.Mutex
	// refreshing is closed when the refresh that outlived its caller's
	// foreground wait lands; nil while none does. updateMu guards it.
	refreshing             chan struct{}
	valueCallbacks         []func(int64)
	reportCallbacks        []func(time.Time)
	ignoreRollbackOf       int64
	largeRollbackCallbacks []func(localVal, newVal int64)
	rewindCallbacks        []func(newVal int64)
	callbackMu             sync.RWMutex
	// bgPushInProgress dedupes best-effort remote reconciliation/push operations.
	// It MUST NOT be held while waiting on updateMu; remote sync should never block request flow.
	bgPushInProgress sync.Mutex
	// bgPushRequested indicates a newer value should be pushed after the current push attempt.
	// This avoids dropping updates when scheduleBackgroundPushCurrent() is called while a push is in progress.
	bgPushRequested atomic.Bool
}

func (c *counterInt64) GetValue() int64 {
	return c.state.Load().value()
}

// dropTo is the state of a head counter dropped to v, reported at at;
// remoteTs is the remote drop's order key, 0 for a local drop, whose key is
// the one allocateUpdatedAtMs gives next. Other counters keep no drop,
// their decreases are ordinary (earliest, cordon, floors).
func (c *counterInt64) dropTo(v int64, rewind bool, remoteTs, at int64) *counterState {
	if c.ignoreRollbackOf <= 0 {
		return &counterState{v: v, at: at}
	}
	now := time.Now().UnixMilli()
	key := remoteTs
	if key <= 0 {
		key = max(now, c.updatedAtMs()+1)
	}
	return &counterState{v: v, at: at, rewind: rewind, dropAt: now, dropKey: key}
}

// IsStale: no report and no refresh attempt within staleness, by this
// instance's clock (spec §14).
func (c *counterInt64) IsStale(staleness time.Duration) bool {
	at := max(c.state.Load().reportAt(), c.attemptAtUnixMs.Load())
	if at <= 0 {
		return true
	}
	return time.Since(time.UnixMilli(at)) > staleness
}

func (c *counterInt64) ReportAt() time.Time {
	_, at := c.Reported()
	return at
}

func (c *counterInt64) Reported() (int64, time.Time) {
	s := c.state.Load()
	if ms := s.reportAt(); ms > 0 {
		return s.value(), time.UnixMilli(ms)
	}
	return s.value(), time.Time{}
}

func (c *counterInt64) Publish() {
	c.scheduleBackgroundPushCurrent()
}

func (c *counterInt64) Pull(ctx context.Context) {
	if st, ok := c.tryGetRemoteState(ctx, c.registry.connector); ok {
		c.processNewState(UpdateSourceRemoteSync, st)
	}
}

// seen dates cur's value as reported again at at (counterState.seen); false
// when the CAS lost to another change.
func (c *counterInt64) seen(cur *counterState, at int64) bool {
	u := cur.seen(at)
	if u == nil {
		return true
	}
	if !c.state.CompareAndSwap(cur, u) {
		return false
	}
	if u.at > cur.reportAt() {
		c.triggerReportCallback(u.at)
	}
	return true
}

// processNewState applies a remote state (pubsub, initial fetch, reconcile).
// Head counters (ignoreRollbackOf > 0: latest, finalized) are max-only on
// every path: a higher value wins whatever its timestamp unless it is
// stamped before the counter's last large drop or rewind, a drop of up to
// ignoreRollbackOf is noise, timestamps decide only larger drops, and a
// larger drop applies once its lower side moved (admits) (spec §14, #1243,
// #222, #1362). Other counters (earliest, cordon, floors) take any change,
// in timestamp order. Each rule reads the state its CAS replaces.
//
// A rejected drop with a newer timestamp moves the order key past it, so
// the higher local value wins the next reconcile and goes back to remote.
func (c *counterInt64) processNewState(source string, st CounterInt64State) bool {
	isRemoteUpdate := st.UpdatedAt > 0
	if !isRemoteUpdate {
		st.UpdatedAt = c.allocateUpdatedAtMs()
	}
	newVal := st.Value
	for {
		cur := c.state.Load()
		currentValue := cur.value()
		newer := !isRemoteUpdate || st.UpdatedAt > c.updatedAtMs()

		if c.ignoreRollbackOf == 0 && !newer && newVal != currentValue {
			countRejected(rejectStaleTimestamp)
			return false
		}

		if newVal == currentValue {
			// The same value seen again: its report time can only move on.
			if !c.seen(cur, remoteReportAt(st)) {
				continue
			}
			// A remote state of the same value only moves the order key. A
			// concurrent change after the load takes a fresh key, so the key
			// never dates a different local value by the remote's clock.
			if isRemoteUpdate && c.updateUpdatedAtMs(st.UpdatedAt) {
				if c.GetValue() != newVal {
					c.allocateUpdatedAtMs()
				}
			}
			return false
		}

		if newVal > currentValue {
			if cur.stampedBeforeDrop(st.UpdatedAt) {
				countRejected(rejectStaleTimestamp)
				return false
			}
			if !c.state.CompareAndSwap(cur, cur.rise(newVal, remoteReportAt(st))) {
				continue
			}
			if isRemoteUpdate {
				c.updateUpdatedAtMs(st.UpdatedAt)
			}
			c.registry.logger.Trace().
				Str("source", source).
				Str("key", c.key).
				Int64("from", currentValue).
				Int64("to", newVal).
				Int64("updatedAt", st.UpdatedAt).
				Msg("counter value increased (remote)")
			c.triggerValueCallback(newVal)
			return true
		}

		// A head counter never legitimately moves to zero or below: zero is
		// the zero value of an unset state (an instance that pushes before
		// its first poll, an empty record with a live timestamp), and as a
		// rollback the size of the chain it would pass the large-rollback
		// rule on every instance (#258, #1084). Earliest counters
		// (ignoreRollbackOf 0) may hold 0 on an archive node. The order key
		// moves past it as for a small rollback, so reconcile does not hand
		// the zero back.
		if newVal <= 0 && c.ignoreRollbackOf > 0 {
			if isRemoteUpdate {
				c.advanceTimestampPast(st.UpdatedAt)
				countRejected(rejectNonPositive)
			}
			c.registry.logger.Warn().
				Str("source", source).
				Str("key", c.key).
				Int64("currentValue", currentValue).
				Int64("newVal", newVal).
				Msg("rejected non-positive value for a head counter (remote)")
			return false
		}

		// A rewind-marked drop newer than the local state is another
		// instance's rollback write: taken whatever its size, never pushed
		// back, counted against no upstream.
		if st.Rewind && c.ignoreRollbackOf > 0 {
			if !newer {
				countRejected(rejectStaleTimestamp)
				return false
			}
			if !c.state.CompareAndSwap(cur, c.dropTo(newVal, true, st.UpdatedAt, remoteReportAt(st))) {
				continue
			}
			c.rewound(source, currentValue, newVal, st.UpdatedAt)
			return true
		}

		gap := currentValue - newVal
		if gap <= c.ignoreRollbackOf {
			if !c.clearHeld(cur) {
				continue
			}
			if isRemoteUpdate {
				c.advanceTimestampPast(st.UpdatedAt)
				countRejected(rejectSmallRollback)
			}
			c.registry.logger.Trace().
				Str("source", source).
				Str("key", c.key).
				Int64("currentValue", currentValue).
				Int64("newVal", newVal).
				Int64("gap", gap).
				Int64("ignoreRollbackOf", c.ignoreRollbackOf).
				Msg("small rollback ignored (remote)")
			return false
		}

		// Timestamps decide large drops: an older one is a state this
		// instance already moved past.
		if !newer {
			countRejected(rejectStaleTimestamp)
			return false
		}
		if now := rollbackClock(); c.ignoreRollbackOf > 0 && !cur.admits(newVal, now) {
			if !c.state.CompareAndSwap(cur, cur.hold(newVal, now)) {
				continue
			}
			// Same bookkeeping as a small rollback, so the higher local
			// value wins the next reconcile.
			if isRemoteUpdate {
				c.advanceTimestampPast(st.UpdatedAt)
				countRejected(rejectHeldRollback)
			}
			c.registry.logger.Debug().
				Str("source", source).
				Str("key", c.key).
				Int64("currentValue", currentValue).
				Int64("newVal", newVal).
				Msg("large rollback held until the lower head moves (remote)")
			return false
		}
		if !c.state.CompareAndSwap(cur, c.dropTo(newVal, false, st.UpdatedAt, remoteReportAt(st))) {
			continue
		}
		if isRemoteUpdate {
			c.updateUpdatedAtMs(st.UpdatedAt)
		}
		c.registry.logger.Trace().
			Str("source", source).
			Str("key", c.key).
			Int64("from", currentValue).
			Int64("to", newVal).
			Int64("gap", gap).
			Int64("updatedAt", st.UpdatedAt).
			Msg("large rollback applied (remote)")
		c.triggerValueCallback(newVal)
		c.triggerLargeRollback(currentValue, newVal)
		return true
	}
}

// processNewValue applies a local report (TryUpdate, a refresh); at is when
// its evidence was taken (ReportAt). Earliest counters (ignoreRollbackOf 0)
// take any change; head counters ignore drops of up to ignoreRollbackOf as
// noise from lagging nodes and take larger ones as rollbacks once the
// lower side moved (admits). A rise whose evidence predates the last large
// drop or rewind (a poll sent before the switch) is the branch the drop left.
func (c *counterInt64) processNewValue(source string, newVal int64, at time.Time) bool {
	for {
		cur := c.state.Load()
		currentValue := cur.value()
		if newVal == currentValue {
			// Same value: it is fresh evidence, which debounces refreshes.
			if !c.seen(cur, at.UnixMilli()) {
				continue
			}
			c.allocateUpdatedAtMs()
			return false
		}

		if newVal > currentValue {
			if cur.takenBeforeDrop(at) {
				c.registry.logger.Trace().
					Str("source", source).
					Str("key", c.key).
					Int64("currentValue", currentValue).
					Int64("newVal", newVal).
					Msg("rise from evidence older than the drop ignored (local)")
				return false
			}
			if !c.state.CompareAndSwap(cur, cur.rise(newVal, at.UnixMilli())) {
				continue
			}
			c.allocateUpdatedAtMs()
			c.registry.logger.Trace().
				Str("source", source).
				Str("key", c.key).
				Int64("from", currentValue).
				Int64("to", newVal).
				Msg("counter value increased (local)")
			c.triggerValueCallback(newVal)
			return true
		}

		// See processNewState: zero is an unset state, not a head.
		if newVal <= 0 && c.ignoreRollbackOf > 0 {
			c.registry.logger.Warn().
				Str("source", source).
				Str("key", c.key).
				Int64("currentValue", currentValue).
				Int64("newVal", newVal).
				Msg("rejected non-positive value for a head counter (local)")
			return false
		}

		gap := currentValue - newVal
		if gap <= c.ignoreRollbackOf {
			if !c.clearHeld(cur) {
				continue
			}
			c.registry.logger.Trace().
				Str("source", source).
				Str("key", c.key).
				Int64("currentValue", currentValue).
				Int64("newVal", newVal).
				Int64("gap", gap).
				Int64("ignoreRollbackOf", c.ignoreRollbackOf).
				Msg("small rollback ignored (local)")
			return false
		}

		if now := rollbackClock(); c.ignoreRollbackOf > 0 && !cur.admits(newVal, now) {
			if !c.state.CompareAndSwap(cur, cur.hold(newVal, now)) {
				continue
			}
			c.registry.logger.Debug().
				Str("source", source).
				Str("key", c.key).
				Int64("currentValue", currentValue).
				Int64("newVal", newVal).
				Msg("large rollback held until the lower head moves (local)")
			return false
		}

		if !c.state.CompareAndSwap(cur, c.dropTo(newVal, false, 0, at.UnixMilli())) {
			continue
		}
		c.allocateUpdatedAtMs()
		c.registry.logger.Trace().
			Str("source", source).
			Str("key", c.key).
			Int64("from", currentValue).
			Int64("to", newVal).
			Int64("gap", gap).
			Msg("large rollback applied (local)")
		c.triggerValueCallback(newVal)
		c.triggerLargeRollback(currentValue, newVal)
		return true
	}
}

// clearHeld drops cur's held large drop: a reading landed within
// ignoreRollbackOf of the counter, so its source answers from the real head
// again. False when the state moved under it.
func (c *counterInt64) clearHeld(cur *counterState) bool {
	u := cur.unheld()
	return u == nil || c.state.CompareAndSwap(cur, u)
}

func (c *counterInt64) triggerLargeRollback(currentVal, newVal int64) {
	c.callbackMu.RLock()
	callbacks := make([]func(localVal, newVal int64), len(c.largeRollbackCallbacks))
	copy(callbacks, c.largeRollbackCallbacks)
	c.callbackMu.RUnlock()
	for _, cb := range callbacks {
		if cb != nil {
			cb(currentVal, newVal)
		}
	}
}

func (c *counterInt64) triggerValueCallback(val int64) {
	c.callbackMu.RLock()
	callbacks := make([]func(int64), len(c.valueCallbacks))
	copy(callbacks, c.valueCallbacks)
	c.callbackMu.RUnlock()

	for _, cb := range callbacks {
		if cb != nil {
			cb(val)
		}
	}
	c.triggerReportCallback(c.state.Load().reportAt())
}

func (c *counterInt64) triggerReportCallback(at int64) {
	if at <= 0 {
		return
	}
	c.callbackMu.RLock()
	callbacks := make([]func(time.Time), len(c.reportCallbacks))
	copy(callbacks, c.reportCallbacks)
	c.callbackMu.RUnlock()
	for _, cb := range callbacks {
		cb(time.UnixMilli(at))
	}
}

func (c *counterInt64) TryUpdate(ctx context.Context, newValue int64, at time.Time) int64 {
	ctx, span := common.StartSpan(ctx, "CounterInt64.TryUpdate",
		trace.WithAttributes(
			attribute.String("key", c.key),
		),
	)
	defer span.End()
	if common.IsTracingDetailed() {
		span.SetAttributes(
			attribute.Int64("new_value", newValue),
		)
	}
	// IMPORTANT: TryUpdate must never wait on updateMu.
	// updateMu exists to coordinate expensive refresh execution in TryUpdateIfStale (thundering herd control),
	// but local counter advancement must remain fast even if a refresh is in-flight.
	updated := c.processNewValue(UpdateSourceTryUpdate, newValue, at)

	// Schedule background push when value was actually updated (increase OR decrease).
	// With unified semantics, all value changes are propagated to remote.
	// Note: Value can be 0 for valid cases like earliest block = genesis.
	if updated {
		c.scheduleBackgroundPushCurrent()
	}
	return c.GetValue()
}

func (c *counterInt64) Report(newValue int64, at time.Time) int64 {
	if c.processNewValue(UpdateSourceTryUpdate, newValue, at) || c.GetValue() == newValue {
		c.scheduleBackgroundPushCurrent()
	}
	return c.GetValue()
}

// TryUpdateIfStale refreshes the counter by executeNewValueFn when no report
// and no refresh attempt is within staleness, waiting for it at most
// UpdateMaxWait: past that foreground budget the refresh goes on in the
// background and the current value is returned.
func (c *counterInt64) TryUpdateIfStale(ctx context.Context, staleness time.Duration, executeNewValueFn func(ctx context.Context) (int64, error)) (int64, error) {
	ctx, span := common.StartSpan(ctx, "CounterInt64.TryUpdateIfStale",
		trace.WithAttributes(
			attribute.String("key", c.key),
			attribute.Int64("staleness_ms", staleness.Milliseconds()),
		),
	)
	defer span.End()

	if !c.IsStale(staleness) {
		span.SetAttributes(attribute.Bool("skipped_not_stale", true))
		return c.GetValue(), nil
	}

	// Track time waiting for mutex
	_, mutexSpan := common.StartSpan(ctx, "CounterInt64.TryUpdateIfStale.AcquireMutex")
	c.updateMu.Lock()
	mutexSpan.End()
	defer c.updateMu.Unlock()

	// Double-check staleness after acquiring mutex
	if !c.IsStale(staleness) {
		span.SetAttributes(attribute.Bool("skipped_not_stale_after_mutex", true))
		return c.GetValue(), nil
	}

	initialVal := c.GetValue()
	span.SetAttributes(attribute.Int64("initial_value", initialVal))
	// IMPORTANT: Foreground path MUST be local-only and bounded by updateMaxWait.
	// Do NOT acquire distributed locks or do any remote I/O here, otherwise degraded shared state
	// (e.g. Redis lock acquisition) can block normal request flow.
	span.SetAttributes(attribute.Bool("foreground_remote_io_disabled", true))

	resultCh, fnTimeout := c.startRefresh(ctx, executeNewValueFn)

	timer := time.NewTimer(c.registry.updateMaxWait)
	defer timer.Stop()
	span.SetAttributes(attribute.String("role", "local"))

	select {
	case r := <-resultCh:
		span.SetAttributes(
			attribute.String("result_path", "got_result"),
			attribute.Bool("async_refresh", false),
		)
		// Always behave like "follower" in the synchronous path: local update only,
		// remote reconciliation/push happens asynchronously via scheduleBackgroundPushCurrent().
		return c.applyRefreshResult(initialVal, r)
	case <-timer.C:
		span.SetAttributes(
			attribute.String("result_path", "timeout"),
			attribute.Bool("async_refresh", true),
		)
		c.markFreshAttempt()
		c.refreshing = make(chan struct{})
		c.continueAsyncRefresh(resultCh, fnTimeout, c.refreshing)
		return initialVal, nil
	}
}

// UpdateIfStale is TryUpdateIfStale for a caller that waits for a fresh
// value until ctx ends instead of UpdateMaxWait (spec §6.4 Finality): it
// starts the refresh, or joins the one in flight, and returns the value
// once that refresh lands. The refresh runs on the app's context, so a
// waiter that leaves ends no other waiter's refresh.
func (c *counterInt64) UpdateIfStale(ctx context.Context, staleness time.Duration, executeNewValueFn func(ctx context.Context) (int64, error)) int64 {
	ctx, span := common.StartSpan(ctx, "CounterInt64.UpdateIfStale",
		trace.WithAttributes(
			attribute.String("key", c.key),
			attribute.Int64("staleness_ms", staleness.Milliseconds()),
		),
	)
	defer span.End()

	c.updateMu.Lock()
	done := c.refreshing
	if done == nil && c.IsStale(staleness) {
		resultCh, fnTimeout := c.startRefresh(ctx, executeNewValueFn)
		c.markFreshAttempt()
		done = make(chan struct{})
		c.refreshing = done
		c.continueAsyncRefresh(resultCh, fnTimeout, done)
	}
	c.updateMu.Unlock()
	span.SetAttributes(attribute.Bool("waited", done != nil))
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
		}
	}
	return c.GetValue()
}

// startRefresh runs executeNewValueFn in the background on the app's
// context; its one result, a panic's included, arrives on the channel.
// fnTimeout is sized for remote storage ops; it honors a longer caller
// deadline since the refresh itself can legitimately take longer.
func (c *counterInt64) startRefresh(ctx context.Context, executeNewValueFn func(ctx context.Context) (int64, error)) (<-chan refreshResult, time.Duration) {
	fnTimeout := c.registry.fallbackTimeout
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining > fnTimeout {
			fnTimeout = remaining
		}
	}

	resultCh := make(chan refreshResult, 1)
	if !c.registry.background.Go(func() {
		fnCtx, fnCancel := context.WithTimeout(c.registry.appCtx, fnTimeout)
		defer fnCancel()

		// Create a span for the actual RPC/refresh call - this is usually what takes time
		_, fnSpan := common.StartSpan(ctx, "CounterInt64.TryUpdateIfStale.ExecuteRefresh",
			trace.WithAttributes(
				attribute.String("key", c.key),
				attribute.Int64("timeout_ms", fnTimeout.Milliseconds()),
			),
		)
		started := time.Now()
		// A panic in the refresh fails it, so its caller and the async
		// helper get an error instead of the process crashing.
		defer func() {
			if rec := recover(); rec != nil {
				telemetry.MetricUnexpectedPanicTotal.WithLabelValues(
					"shared-state-refresh",
					"key:"+c.key,
					common.ErrorFingerprint(rec),
				).Inc()
				c.registry.logger.Error().Interface("panic", rec).Str("key", c.key).Str("stack", string(debug.Stack())).
					Msg("unexpected panic in a shared counter refresh")
				fnSpan.End()
				resultCh <- refreshResult{err: fmt.Errorf("shared counter refresh of %s panicked: %v", c.key, rec), started: started}
			}
		}()
		value, err := executeNewValueFn(fnCtx)
		if err != nil {
			fnSpan.SetAttributes(attribute.String("error", err.Error()))
		} else {
			fnSpan.SetAttributes(attribute.Int64("result_value", value))
		}
		fnSpan.End()

		resultCh <- refreshResult{val: value, err: err, started: started}
	}) {
		resultCh <- refreshResult{err: fmt.Errorf("shared counter refresh of %s: registry stopped", c.key), started: time.Now()}
	}
	return resultCh, fnTimeout
}

func (c *counterInt64) OnValue(cb func(int64)) {
	c.callbackMu.Lock()
	defer c.callbackMu.Unlock()
	c.valueCallbacks = append(c.valueCallbacks, cb)
}

func (c *counterInt64) OnReport(cb func(time.Time)) {
	c.callbackMu.Lock()
	defer c.callbackMu.Unlock()
	c.reportCallbacks = append(c.reportCallbacks, cb)
}

func (c *counterInt64) OnLargeRollback(cb func(currentVal, newVal int64)) {
	c.callbackMu.Lock()
	defer c.callbackMu.Unlock()
	c.largeRollbackCallbacks = append(c.largeRollbackCallbacks, cb)
}

func (c *counterInt64) OnRewind(cb func(newVal int64)) {
	c.callbackMu.Lock()
	defer c.callbackMu.Unlock()
	c.rewindCallbacks = append(c.rewindCallbacks, cb)
}

func (c *counterInt64) Rewind(newValue int64) bool {
	if c.ignoreRollbackOf <= 0 || newValue <= 0 {
		return false
	}
	for {
		cur := c.state.Load()
		current := cur.value()
		if newValue >= current {
			return false
		}
		if !c.state.CompareAndSwap(cur, c.dropTo(newValue, true, 0, time.Now().UnixMilli())) {
			continue
		}
		c.rewound(UpdateSourceRewind, current, newValue, 0)
		c.scheduleBackgroundPushCurrent()
		return true
	}
}

// rewound is the bookkeeping of a rewind its CAS applied; remoteTs is the
// remote state's order key, 0 for a local rewind, which takes a fresh one.
// OnRewind fires before OnValue, so the health tracker holds the rewound
// head when OnValue's readers wake.
func (c *counterInt64) rewound(source string, currentValue, newVal, remoteTs int64) {
	if remoteTs > 0 {
		c.updateUpdatedAtMs(remoteTs)
	} else {
		c.allocateUpdatedAtMs()
	}
	c.registry.logger.Debug().
		Str("source", source).
		Str("key", c.key).
		Int64("from", currentValue).
		Int64("to", newVal).
		Msg("counter rewound")
	c.callbackMu.RLock()
	callbacks := make([]func(int64), len(c.rewindCallbacks))
	copy(callbacks, c.rewindCallbacks)
	c.callbackMu.RUnlock()
	for _, cb := range callbacks {
		if cb != nil {
			cb(newVal)
		}
	}
	c.triggerValueCallback(newVal)
}

// remoteReportAt dates a remote state by its writer's report in unix ms,
// never later than its arrival: a writer's clock can make a value read
// older, never fresher (spec §14). 0 for an undated state.
func remoteReportAt(st CounterInt64State) int64 {
	if st.ReportAt <= 0 {
		return 0
	}
	return min(st.ReportAt, time.Now().UnixMilli())
}

func (c *counterInt64) markFreshAttempt() {
	c.attemptAtUnixMs.Store(time.Now().UnixMilli())
}

type refreshResult struct {
	val     int64
	err     error
	started time.Time
}

func (c *counterInt64) applyRefreshResult(initialVal int64, r refreshResult) (int64, error) {
	c.markFreshAttempt()
	if r.err != nil {
		return initialVal, r.err
	}
	updated := c.processNewValue(UpdateSourceTryUpdateIfStale, r.val, r.started)
	if updated {
		c.scheduleBackgroundPushCurrent()
	}
	return c.GetValue(), nil
}

// continueAsyncRefresh applies the refresh's result when it lands, then
// closes done, which c.refreshing holds until then. Caller holds updateMu.
func (c *counterInt64) continueAsyncRefresh(resultCh <-chan refreshResult, fnTimeout time.Duration, done chan struct{}) {
	if !c.registry.background.Go(func() {
		defer func() {
			c.updateMu.Lock()
			if c.refreshing == done {
				c.refreshing = nil
			}
			c.updateMu.Unlock()
			close(done)
		}()
		// Bound the helper's lifetime. The paired refresh worker is capped by
		// fnCtx (fnTimeout), but if a downstream call ignores its context the
		// worker may never send and this goroutine would leak permanently.
		// Cap at fnTimeout + a small buffer; drop the eventual value in the
		// pathological case — the next TryUpdateIfStale will refresh again.
		timer := time.NewTimer(fnTimeout + time.Second)
		defer timer.Stop()

		select {
		case r, ok := <-resultCh:
			if !ok {
				return
			}
			// Apply result locally; remote push is scheduled async and MUST NOT block request flow.
			c.updateMu.Lock()
			_, _ = c.applyRefreshResult(c.GetValue(), r)
			c.updateMu.Unlock()
		case <-timer.C:
			return
		case <-c.registry.appCtx.Done():
			return
		}
	}) {
		c.refreshing = nil
		close(done)
	}
}

// tryAcquireLock takes the counter's remote lock and returns where its
// holder reads and writes the counter (storeUnder); nil when not taken.
func (c *counterInt64) tryAcquireLock(ctx context.Context) (lockedStore, func()) {
	lock, err := c.registry.connector.Lock(ctx, c.key, c.registry.lockTtl, c.registry.lockMaxWait)
	if err != nil {
		// Log differently based on error type
		if errors.Is(err, ErrLockHeld) {
			c.registry.logger.Debug().Err(err).Str("key", c.key).Msg("lock held by another instance, proceeding with local lock")
		} else if errors.Is(err, context.DeadlineExceeded) {
			c.registry.logger.Warn().Err(err).Str("key", c.key).Msg("lock attempt timed out")
		} else {
			c.registry.logger.Warn().Err(err).Str("key", c.key).Msg("failed to remotely lock counter will only use local lock")
		}
	}
	if lock != nil && !lock.IsNil() {
		c.registry.logger.Debug().Str("key", c.key).Msg("acquired remote lock for counter")
		return storeUnder(lock, c.registry.connector), func() {
			unlockCtx, cancel := context.WithTimeout(c.registry.appCtx, c.registry.lockTtl)
			defer cancel()
			if err := lock.Unlock(unlockCtx); err != nil {
				// "lock was already expired" is expected when operations take longer than anticipated
				if strings.Contains(err.Error(), "lock was already expired") {
					c.registry.logger.Debug().Err(err).Str("key", c.key).Int64("lock_ttl_ms", c.registry.lockTtl.Milliseconds()).Msg("lock expired during operations (expected behavior)")
				} else {
					c.registry.logger.Debug().Err(err).Str("key", c.key).Int64("lock_ttl_ms", c.registry.lockTtl.Milliseconds()).Msg("failed to unlock counter, so it will be expired after ttl")
				}
			} else {
				c.registry.logger.Debug().Str("key", c.key).Msg("released remote lock for counter")
			}
		}
	}
	return nil, nil
}

func (c *counterInt64) localState() CounterInt64State {
	s := c.state.Load()
	return CounterInt64State{
		Value:     s.value(),
		UpdatedAt: c.updatedAtMs(),
		UpdatedBy: c.registry.instanceId,
		Rewind:    s.rewound(),
		ReportAt:  s.reportAt(),
	}
}

func (c *counterInt64) tryGetRemoteState(ctx context.Context, store lockedStore) (CounterInt64State, bool) {
	remoteVal, err := store.Get(ctx, ConnectorMainIndex, c.key, "value", nil)
	if err != nil {
		if common.HasErrorCode(err, common.ErrCodeRecordNotFound) {
			c.registry.logger.Debug().Err(err).Str("key", c.key).Msg("remote counter value not found, will initialize it")
		} else {
			c.registry.logger.Warn().Err(err).Str("key", c.key).Msg("failed to get remote counter value")
		}
		return CounterInt64State{}, false
	}
	st, ok := parseCounterState(c.key, remoteVal)
	if !ok {
		c.registry.logger.Debug().Str("key", c.key).Msg("failed to parse remote counter state (treating as missing)")
	}
	return st, ok
}

// storeRemoteState writes st to store under the caller's lock, within
// fallbackTimeout, and returns the state it stored.
func (c *counterInt64) storeRemoteState(store lockedStore, st CounterInt64State) (CounterInt64State, bool) {
	if st.UpdatedBy == "" {
		st.UpdatedBy = c.registry.instanceId
	}
	payload, err := common.SonicCfg.Marshal(st)
	if err != nil {
		c.registry.logger.Debug().Err(err).
			Str("key", c.key).
			Int64("value", st.Value).
			Msg("failed to marshal counter state for remote update")
		return st, false
	}

	setCtx, setCancel := context.WithTimeout(c.registry.appCtx, c.registry.fallbackTimeout)
	err = store.Set(setCtx, c.key, "value", payload, nil)
	setCancel()
	if err != nil {
		c.registry.logger.Debug().Err(err).
			Str("key", c.key).
			Int64("value", st.Value).
			Msg("failed to update remote counter value")
		return st, false
	}
	return st, true
}

// publishStoredState tells other instances about a stored state, within
// fallbackTimeout.
func (c *counterInt64) publishStoredState(st CounterInt64State) {
	pubCtx, pubCancel := context.WithTimeout(c.registry.appCtx, c.registry.fallbackTimeout)
	err := c.registry.connector.PublishCounterInt64(pubCtx, c.key, st)
	pubCancel()
	if err != nil {
		c.registry.logger.Debug().Err(err).
			Str("key", c.key).
			Int64("value", st.Value).
			Msg("failed to publish stored counter value")
		return
	}
	c.registry.logger.Debug().
		Str("key", c.key).
		Int64("value", st.Value).
		Int64("updatedAt", st.UpdatedAt).
		Str("updatedBy", st.UpdatedBy).
		Msg("published counter value to remote")
}

// scheduleBackgroundPushCurrent dedupes and pushes the current local value to the
// remote store under a lock, without blocking the caller.
func (c *counterInt64) scheduleBackgroundPushCurrent() {
	// Always mark that a push is needed.
	c.bgPushRequested.Store(true)

	// Only one goroutine at a time runs the push loop.
	if !c.bgPushInProgress.TryLock() {
		return
	}

	go func() {
		defer func() {
			c.bgPushInProgress.Unlock()
			// Close the race window: if someone set bgPushRequested between our Swap(false)
			// returning false and their TryLock failing, respawn a worker.
			if c.bgPushRequested.Load() {
				c.scheduleBackgroundPushCurrent()
			}
		}()

		for {
			// Coalesce: if no push is requested at loop start, we're done.
			if !c.bgPushRequested.Swap(false) {
				return
			}

			// Snapshot local state (atomic reads; never block request flow here)
			local := c.localState()
			// Skip only if UpdatedAt indicates uninitialized; Value can be 0 (e.g., earliest = genesis)
			if local.UpdatedAt <= 0 {
				continue
			}

			// Best-effort fast propagation (no distributed lock): publish the latest state so
			// other instances can update their local counters quickly via WatchCounterInt64.
			// A remote round trip, so fallbackTimeout bounds it: lockMaxWait (a lock
			// wait) failed every publish once a round trip took longer, and stopped sharing.
			pubCtx, pubCancel := context.WithTimeout(c.registry.appCtx, c.registry.fallbackTimeout)
			_ = c.registry.connector.PublishCounterInt64(pubCtx, c.key, local)
			pubCancel()

			// Lock to reconcile. Each try is a remote round trip of up to
			// fallbackTimeout (the connector's setTimeout): bounded by lockMaxWait, a
			// backend slower than it failed every try and never reconciled.
			// lockMaxWait only bounds how long a lock another instance holds delays
			// the next publish; a try that starts by then still gets fallbackTimeout.
			lockCtx, lockCancel := context.WithTimeout(c.registry.appCtx, c.registry.lockMaxWait+c.registry.fallbackTimeout)
			store, unlock := c.tryAcquireLock(lockCtx)
			lockCancel()
			if unlock == nil {
				// Held elsewhere or failed: the publish above carries this value; a newer
				// one sets bgPushRequested and runs this loop again.
				continue
			}

			var stored CounterInt64State
			storedOk := false
			func() {
				defer unlock()

				// Reconcile with remote under the distributed lock.
				getCtx, getCancel := context.WithTimeout(c.registry.appCtx, c.registry.fallbackTimeout)
				remote, remoteOk := c.tryGetRemoteState(getCtx, store)
				getCancel()

				// Adopt the newer state by UpdatedAt ordering.
				if remoteOk && remote.UpdatedAt > local.UpdatedAt {
					c.updateMu.Lock()
					_ = c.processNewState(UpdateSourceRemoteCheck, remote)
					c.updateMu.Unlock()
					local = c.localState()
				}

				// Remote ahead is forward progress: adopt it instead of
				// overwriting it with a lower local value. ignoreRollbackOf
				// only applies to decreases (see processNewValue); capping
				// adoption by that threshold let a newer-timestamp lagging
				// writer push a regression that peers then treated as a
				// large rollback. Only head counters are max-only; the
				// others keep timestamp order. A remote state stamped before
				// the last drop is rejected and the local state pushed over it.
				if remoteOk && c.ignoreRollbackOf > 0 && remote.Value > local.Value &&
					c.processNewState(UpdateSourceRemoteCheck, remote) {
					return
				}

				// If our local state is newer (or remote missing), push it to remote.
				// Skip only if UpdatedAt indicates uninitialized; Value can be 0 (e.g., earliest = genesis)
				if local.UpdatedAt <= 0 {
					return
				}

				if !remoteOk || local.UpdatedAt > remote.UpdatedAt {
					stored, storedOk = c.storeRemoteState(store, local)
				}
			}()

			// Publish after unlock: the lock guards the store, not the broadcast,
			// and lockTtl covers only the read and the write.
			if storedOk {
				c.publishStoredState(stored)
			}
		}
	}()
}
