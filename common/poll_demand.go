package common

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultPollDemandCooldown is networks[].pollDemandCooldown's default.
const DefaultPollDemandCooldown = time.Hour

// PollDemand is a network's poll demand on this instance (spec §6.8 poll
// demand): its upstreams' state polls run while a client request reached
// the network within the cooldown, or a tap on it is open. A tick without
// demand fetches nothing and is owed; the request or tap that ends the
// quiet spell wakes the pollers, which pay their owed ticks at once.
type PollDemand struct {
	cooldown time.Duration
	// lastAt is the UnixNano of the last client request, 0 before the first.
	lastAt atomic.Int64
	// held: a tap on the network is open. Stored only under mu.
	held atomic.Bool
	// mu orders the wakes and quiets, so onWake and onQuiet run in the
	// order active took and the gauges they set end on its last value.
	mu sync.Mutex
	// active is latched: the pollers poll while it is set. False at boot,
	// when only the boot poll runs. Stored only under mu.
	active atomic.Bool
	// spell: a tick was skipped since the last wake.
	spell atomic.Bool
	woken atomic.Pointer[chan struct{}]
	fresh atomic.Pointer[freshGate]
	// spellEnd is the gate of the last wake that ended a quiet spell, kept
	// after the gate opens: SpellLeft reads it.
	spellEnd atomic.Pointer[freshGate]

	onWake  func(spell bool)
	onQuiet func()
}

// freshGate is armed at a wake that ends a quiet spell (at); the first
// view reads use that a woken poll answered closes ch (Refreshed). A read
// waits on it until max after the wake: a view no poll answered by then
// is stale under demand, and no read waits on that.
type freshGate struct {
	ch chan struct{}
	at time.Time
}

// left reports whether a view whose next poll is due at due is the view
// the spell this gate ended left: due before the wake. Shared counters
// date reports in milliseconds, so it compares at that grain.
func (g *freshGate) left(due time.Time) bool {
	return due.UnixMilli() < g.at.UnixMilli()
}

// NewPollDemand returns a demand without demand: active false, so the
// first request or open tap wakes it. onWake runs at each wake, told
// whether it ended a quiet spell; onQuiet when a tick finds the demand
// gone. Either may be nil.
func NewPollDemand(cooldown time.Duration, onWake func(spell bool), onQuiet func()) *PollDemand {
	if cooldown <= 0 {
		cooldown = DefaultPollDemandCooldown
	}
	d := &PollDemand{cooldown: cooldown, onWake: onWake, onQuiet: onQuiet}
	ch := make(chan struct{})
	d.woken.Store(&ch)
	return d
}

// Request marks a client request; it is on every request's path.
func (d *PollDemand) Request() {
	d.lastAt.Store(time.Now().UnixNano())
	if !d.active.Load() {
		d.wake()
	}
}

// Hold records whether a tap on the network is open, as open reads it.
// open runs under mu: of tap changes that race, the last to run reads
// the taps after all of them, so held ends on their last state.
func (d *PollDemand) Hold(open func() bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	o := open()
	d.held.Store(o)
	if o && !d.active.Load() {
		d.wakeLocked()
	}
}

func (d *PollDemand) demanded(now time.Time) bool {
	return d.held.Load() || now.UnixNano()-d.lastAt.Load() < int64(d.cooldown)
}

// Tick reports whether a poll's tick at now has demand, so it polls.
// A tick without demand is owed; the wake pays it. A tick polls only
// after the wake: one that finds a request's demand before its wake
// wakes for it, so no poll answers before the gate and onWake.
func (d *PollDemand) Tick(now time.Time) bool {
	if d.active.Load() && d.demanded(now) {
		return true
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	// A wake may have come while this tick waited for mu, or a request's
	// demand may still wait for its wake.
	if d.demanded(time.Now()) {
		if !d.active.Load() {
			d.wakeLocked()
		}
		return true
	}
	d.spell.Store(true)
	if d.active.Load() {
		d.active.Store(false)
		if d.onQuiet != nil {
			d.onQuiet()
		}
		// A request may have stored lastAt after the check above and read
		// active still set, so it woke nothing: wake for it.
		if d.demanded(time.Now()) {
			d.wakeLocked()
		}
	}
	return false
}

// wake wakes the pollers, unless a wake latched active first.
func (d *PollDemand) wake() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.active.Load() {
		d.wakeLocked()
	}
}

// wakeLocked arms the fresh gate and runs onWake before it latches active
// and wakes the pollers: a request that reads active set skips mu, so it
// must find the gate armed and the trackers told (onWake), and a woken
// poll's report must find the health streaks onWake ended.
func (d *PollDemand) wakeLocked() {
	sp := d.spell.Swap(false)
	if sp {
		g := &freshGate{ch: make(chan struct{}), at: time.Now()}
		d.spellEnd.Store(g)
		d.fresh.Store(g)
	}
	if d.onWake != nil {
		d.onWake(sp)
	}
	d.active.Store(true)
	ch := make(chan struct{})
	close(*d.woken.Swap(&ch))
}

// Active reports whether the pollers poll: latched at a wake, cleared by
// the first tick without demand.
func (d *PollDemand) Active() bool {
	return d.active.Load()
}

// Woken is closed at the next wake.
func (d *PollDemand) Woken() <-chan struct{} {
	return *d.woken.Load()
}

// Refreshed marks a view reads use, its next poll due at due: a poll's
// answer stands until then. A view not due before the wake that ended a
// quiet spell is a woken poll's answer, fetched since or reused by its
// debounce, and ends the wait of reads sent since the wake. One due
// before the wake is the view the spell left, however fresh, and ends
// none.
func (d *PollDemand) Refreshed(due time.Time) {
	g := d.fresh.Load()
	if g == nil || g.left(due) {
		return
	}
	if d.fresh.CompareAndSwap(g, nil) {
		close(g.ch)
	}
}

// SpellLeft reports whether a view whose next poll is due at due is the
// view the last quiet spell left: due before the wake that ended it. That
// view bounds no read, however fresh, until a poll answers it again.
func (d *PollDemand) SpellLeft(due time.Time) bool {
	g := d.spellEnd.Load()
	return g != nil && g.left(due)
}

// WaitFresh waits, after the wake that ended a quiet spell, for the first
// view due at or after that wake (Refreshed), at most max after the wake or
// until ctx ends.
func (d *PollDemand) WaitFresh(ctx context.Context, max time.Duration) {
	g := d.fresh.Load()
	if g == nil {
		return
	}
	left := time.Until(g.at.Add(max))
	if left <= 0 {
		d.fresh.CompareAndSwap(g, nil)
		return
	}
	t := time.NewTimer(left)
	defer t.Stop()
	select {
	case <-g.ch:
	case <-ctx.Done():
	case <-t.C:
	}
}
