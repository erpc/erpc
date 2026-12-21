package common

import (
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestPollDemand_RequestTapTickRace covers what a poll demand's users
// cannot order themselves (spec §6.8): a request that lands while a quiet
// spell begins still wakes the pollers, and under a storm of requests,
// taps and ticks the changes alternate and end on the demand's last state.
func TestPollDemand_RequestTapTickRace(t *testing.T) {
	// A request that read active still set stores lastAt while the tick
	// quiets the demand: it woke nothing itself, so the tick wakes for it.
	var d *PollDemand
	var late atomic.Bool
	d = NewPollDemand(50*time.Millisecond, func(active bool) {
		if !active && late.Load() {
			d.lastAt.Store(time.Now().UnixNano())
		}
	})
	d.Request()
	time.Sleep(60 * time.Millisecond)
	woken := d.Woken()
	late.Store(true)
	require.False(t, d.Tick(time.Now()))
	require.True(t, d.Active(), "a request during the quiet was lost")
	select {
	case <-woken:
	default:
		t.Fatal("the wake for the late request did not wake the pollers")
	}

	// Storm: the changes alternate whatever the interleaving.
	var mu sync.Mutex
	var events []bool
	var tapOpen atomic.Bool
	s := NewPollDemand(time.Millisecond, func(active bool) {
		mu.Lock()
		events = append(events, active)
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
		require.Equal(t, i%2 == 0, e, "change %d of %d: wakes and quiets must alternate", i, len(events))
	}
}
