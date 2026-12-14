package evm

import (
	"time"

	"github.com/erpc/erpc/common"
)

// SeedTagStateForTest attaches a stateProber to n pre-populated with one
// "latest" execution-context sample per upstream ID so cross-package tests
// can exercise DecideTagState and FilterFreshTagState deterministically.
// Call the returned cleanup function when the test ends.
func SeedTagStateForTest(n common.Network, samples map[string]int64) func() {
	p := &stateProber{
		network:   n,
		lastProbe: map[string]time.Time{},
		work:      make(chan int64, 1),
		tagWake:   make(chan struct{}, 1),
	}
	now := time.Now()
	for id, block := range samples {
		p.recordTagSample(id, block, now)
	}
	stateProbers.Store(n, p)
	return func() {
		stateProbers.CompareAndDelete(n, p)
	}
}
