package common

import (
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
	// mu orders the wakes and quiets, so onChange runs in the order active
	// took and ends on its last value.
	mu sync.Mutex
	// active is latched: the pollers poll while it is set. False at boot,
	// when only the boot poll runs. Stored only under mu.
	active atomic.Bool
	// wokeAt is the UnixNano when active last transitioned false -> true.
	wokeAt atomic.Int64
	woken  atomic.Pointer[chan struct{}]
	// onChange runs under mu at each change of active, before a wake
	// latches it: a woken poll's answer finds what it did.
	onChange func(active bool)
}

// NewPollDemand returns a demand without demand: active false, so the
// first request or open tap wakes it. onChange may be nil.
func NewPollDemand(cooldown time.Duration, onChange func(active bool)) *PollDemand {
	if cooldown <= 0 {
		cooldown = DefaultPollDemandCooldown
	}
	d := &PollDemand{cooldown: cooldown, onChange: onChange}
	ch := make(chan struct{})
	d.woken.Store(&ch)
	return d
}

// Cooldown returns the configured inactivity window before demand quiets.
func (d *PollDemand) Cooldown() time.Duration {
	if d == nil {
		return 0
	}
	return d.cooldown
}

// Held reports whether a local tap is currently holding demand open.
func (d *PollDemand) Held() bool {
	if d == nil {
		return false
	}
	return d.held.Load()
}

// Request marks a client request; it is on every request's path.
func (d *PollDemand) Request() {
	d.lastAt.Store(time.Now().UnixNano())
	if !d.active.Load() {
		d.mu.Lock()
		d.wakeLocked()
		d.mu.Unlock()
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
	if o {
		d.wakeLocked()
	}
}

func (d *PollDemand) demanded(now time.Time) bool {
	if d.held.Load() {
		return true
	}
	last := d.lastAt.Load()
	return last > 0 && now.UnixNano()-last < int64(d.cooldown)
}

// Tick reports whether a poll's tick at now has demand, so it polls. A
// tick without demand is owed; the wake pays it (Woken).
func (d *PollDemand) Tick(now time.Time) bool {
	if d.active.Load() && d.demanded(now) {
		return true
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.demanded(time.Now()) {
		d.wakeLocked()
		return true
	}
	if d.active.Load() {
		d.active.Store(false)
		if d.onChange != nil {
			d.onChange(false)
		}
		// A request may have stored lastAt after the check above and read
		// active still set, so it woke nothing: wake for it.
		if d.demanded(time.Now()) {
			d.wakeLocked()
		}
	}
	return false
}

// wakeLocked latches active and wakes the pollers, unless active is set.
func (d *PollDemand) wakeLocked() {
	if d.active.Load() {
		return
	}
	d.wokeAt.Store(time.Now().UnixNano())
	if d.onChange != nil {
		d.onChange(true)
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

// WokeAt returns the UnixNano when the network last woke from quiet (or 0
// before its first wake).
func (d *PollDemand) WokeAt() int64 {
	return d.wokeAt.Load()
}

// Woken is closed at the next wake.
func (d *PollDemand) Woken() <-chan struct{} {
	return *d.woken.Load()
}
