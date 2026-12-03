package common

import (
	"context"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestPollDemand walks a network's poll demand (spec §6.8) through the
// interleavings its users cannot order themselves: requests and ticks
// that meet a wake still in onWake, the fresh gate, a request that lands
// while a quiet spell begins, the gate's expiry, and a storm of requests,
// taps and ticks whose wakes and quiets must alternate.
func TestPollDemand(t *testing.T) {
	const cooldown = 300 * time.Millisecond
	release := make(chan struct{})
	var hold atomic.Bool
	wakes := make(chan bool, 8)
	var quiets atomic.Int32
	var lateRequest atomic.Bool
	var d *PollDemand
	d = NewPollDemand(cooldown, func(spell bool) {
		wakes <- spell
		if hold.Load() {
			<-release
		}
	}, func() {
		quiets.Add(1)
		if lateRequest.Load() {
			// A request that read active still set before this quiet
			// stored lastAt: it woke nothing itself.
			d.lastAt.Store(time.Now().UnixNano())
		}
	})
	closedWithin := func(ch <-chan struct{}, wait time.Duration) bool {
		select {
		case <-ch:
			return true
		case <-time.After(wait):
			return false
		}
	}

	// Boot: no demand yet; the tick is owed and a quiet spell runs.
	require.False(t, d.Tick(time.Now()))
	require.False(t, d.Active())

	// A request ends the spell; its onWake is held. A second request, a
	// tick and a poll answer must all wait for the wake to finish.
	hold.Store(true)
	woken := d.Woken()
	go d.Request()
	require.True(t, <-wakes, "the wake ends a quiet spell")
	secondRequested, secondServed := make(chan struct{}), make(chan struct{})
	go func() {
		d.Request()
		close(secondRequested)
		d.WaitFresh(context.Background(), time.Minute)
		close(secondServed)
	}()
	ticked := make(chan bool, 1)
	go func() { ticked <- d.Tick(time.Now()) }()
	require.False(t, closedWithin(secondRequested, 50*time.Millisecond), "a request passed a wake still in onWake")
	select {
	case <-ticked:
		t.Fatal("a tick polled before the wake finished")
	default:
	}
	require.False(t, d.Active(), "active published before onWake returned")
	close(release)
	require.True(t, <-ticked)
	require.True(t, closedWithin(woken, time.Second), "the wake closes Woken")
	require.True(t, d.Active())
	require.True(t, closedWithin(secondRequested, time.Second))
	require.False(t, closedWithin(secondServed, 50*time.Millisecond), "a read passed the gate before a poll refreshed a view")
	d.Refreshed(time.Now().Add(-time.Second))
	require.False(t, closedWithin(secondServed, 50*time.Millisecond), "a view due before the wake passed the gate")
	d.Refreshed(time.Now())
	require.True(t, closedWithin(secondServed, time.Second))
	hold.Store(false)

	// The cooldown passes: the first tick without demand quiets the
	// network, and a request landing during onQuiet is woken for.
	time.Sleep(cooldown + 50*time.Millisecond)
	lateRequest.Store(true)
	woken = d.Woken()
	require.False(t, d.Tick(time.Now()), "the quieting tick is owed")
	lateRequest.Store(false)
	require.Equal(t, int32(1), quiets.Load())
	require.True(t, <-wakes, "the late request's wake ends the spell")
	require.True(t, d.Active())
	require.True(t, closedWithin(woken, time.Second), "the owed tick is paid")

	// No poll refreshes a view: the read waits at most max after the wake,
	// and the expired gate stops every later read from waiting.
	start := time.Now()
	d.WaitFresh(context.Background(), 100*time.Millisecond)
	waited := time.Since(start)
	require.GreaterOrEqual(t, waited, 50*time.Millisecond)
	require.Less(t, waited, time.Second)
	start = time.Now()
	d.WaitFresh(context.Background(), 100*time.Millisecond)
	require.Less(t, time.Since(start), 50*time.Millisecond)

	// Storm: wakes and quiets alternate whatever the interleaving, so the
	// gauges they set end on the demand's last state.
	var mu sync.Mutex
	var events []bool
	var tapOpen atomic.Bool
	s := NewPollDemand(time.Millisecond, func(bool) {
		mu.Lock()
		events = append(events, true)
		mu.Unlock()
	}, func() {
		mu.Lock()
		events = append(events, false)
		mu.Unlock()
	})
	stop := time.Now().Add(300 * time.Millisecond)
	var wg sync.WaitGroup
	for i := range 9 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(stop) {
				switch i % 3 {
				case 0:
					s.Request()
				case 1:
					s.Tick(time.Now())
				default:
					tapOpen.Store(rand.IntN(2) == 0)
					s.Hold(tapOpen.Load)
				}
				time.Sleep(time.Duration(rand.IntN(500)) * time.Microsecond)
			}
		}()
	}
	wg.Wait()
	tapOpen.Store(false)
	s.Hold(tapOpen.Load)
	time.Sleep(5 * time.Millisecond)
	require.False(t, s.Tick(time.Now()))
	require.False(t, s.Active())
	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, events)
	for i, e := range events {
		require.Equal(t, i%2 == 0, e, "event %d of %d: wakes and quiets must alternate", i, len(events))
	}
	require.False(t, events[len(events)-1], "the storm ends quiet")
}
