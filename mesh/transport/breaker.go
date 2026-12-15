package transport

import (
	"sync"
	"time"
)

// PeerBreaker implements a lightweight per-peer circuit breaker so a dead or
// slow peer never degrades client tail latency.
type PeerBreaker struct {
	threshold int
	cooldown  time.Duration

	mu     sync.Mutex
	states map[string]*peerBreakerState
}

type peerBreakerState struct {
	failures  int
	openUntil time.Time
	probing   bool
}

func NewPeerBreaker(threshold int, cooldown time.Duration) *PeerBreaker {
	if threshold <= 0 {
		threshold = 3
	}
	if cooldown <= 0 {
		cooldown = 10 * time.Second
	}
	return &PeerBreaker{
		threshold: threshold,
		cooldown:  cooldown,
		states:    make(map[string]*peerBreakerState),
	}
}

// Allow reports whether a request may be sent to peerID at now.
// When cooldown expires, one caller is admitted as a half-open probe.
func (b *PeerBreaker) Allow(peerID string, now time.Time) bool {
	if b == nil || peerID == "" {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	st, ok := b.states[peerID]
	if !ok || st.openUntil.IsZero() {
		return true
	}
	if now.Before(st.openUntil) {
		return false
	}
	if st.probing {
		return false
	}
	st.probing = true
	return true
}

// IsOpen reports whether peerID's breaker is currently tripped (without
// consuming a half-open probe slot).
func (b *PeerBreaker) IsOpen(peerID string, now time.Time) bool {
	if b == nil || peerID == "" {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	st, ok := b.states[peerID]
	if !ok || st.openUntil.IsZero() {
		return false
	}
	return now.Before(st.openUntil)
}

func (b *PeerBreaker) RecordSuccess(peerID string) (closed bool) {
	if b == nil || peerID == "" {
		return false
	}
	b.mu.Lock()
	if st, ok := b.states[peerID]; ok {
		closed = !st.openUntil.IsZero()
		delete(b.states, peerID)
	}
	b.mu.Unlock()
	return closed
}

func (b *PeerBreaker) RecordFailure(peerID string, now time.Time) (opened bool) {
	if b == nil || peerID == "" {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	st, ok := b.states[peerID]
	if !ok {
		st = &peerBreakerState{}
		b.states[peerID] = st
	}
	st.failures++
	if st.probing || st.failures >= b.threshold {
		wasOpen := !st.openUntil.IsZero() && now.Before(st.openUntil)
		st.openUntil = now.Add(b.cooldown)
		st.probing = false
		return !wasOpen
	}
	return false
}

// OpenCount returns how many peers currently have an active open breaker.
func (b *PeerBreaker) OpenCount(now time.Time) int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	count := 0
	for _, st := range b.states {
		if !st.openUntil.IsZero() && now.Before(st.openUntil) {
			count++
		}
	}
	return count
}
