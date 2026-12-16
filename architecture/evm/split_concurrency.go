package evm

import (
	"context"
	"reflect"
	"sync"

	"github.com/erpc/erpc/common"
)

type netSplitSlotKey struct{}

type networkSplitKey struct {
	network common.Network
	kind    string
}

type networkSplitSem struct {
	mu  sync.Mutex
	cap int
	sem chan struct{}
}

var networkSplitSemaphores sync.Map // networkSplitKey -> *networkSplitSem

func withNetSplitSlot(ctx context.Context) context.Context {
	return context.WithValue(ctx, netSplitSlotKey{}, true)
}

func hasNetSplitSlot(ctx context.Context) bool {
	v, _ := ctx.Value(netSplitSlotKey{}).(bool)
	return v
}

// networkSplitConcurrency returns the per-network cap on concurrent split
// sub-requests across all incoming requests on one network. Bounding at 2x the
// per-request concurrency lets multiple callers make progress while preventing
// one network's split burst from saturating the proxy's CPU and starving other
// networks.
func networkSplitConcurrency(perRequest int) int {
	if perRequest <= 0 {
		perRequest = 10
	}
	return perRequest * 2
}

func getNetworkSplitSemaphore(n common.Network, kind string, perRequest int) chan struct{} {
	if n == nil {
		return nil
	}
	if t := reflect.TypeOf(n); t == nil || !t.Comparable() {
		return nil
	}
	limit := networkSplitConcurrency(perRequest)
	key := networkSplitKey{network: n, kind: kind}
	raw, _ := networkSplitSemaphores.LoadOrStore(key, &networkSplitSem{
		cap: limit,
		sem: make(chan struct{}, limit),
	})
	entry := raw.(*networkSplitSem)
	entry.mu.Lock()
	if entry.cap != limit {
		entry.cap = limit
		entry.sem = make(chan struct{}, limit)
	}
	sem := entry.sem
	entry.mu.Unlock()
	return sem
}

// acquireSplitSlot acquires a per-request concurrency slot and, when netSem is
// non-nil and ctx does not already hold a network slot, a per-network slot.
// Both waits respect ctx cancellation so cancelled fan-outs stop spawning work.
func acquireSplitSlot(ctx context.Context, reqSem, netSem chan struct{}) (context.Context, func(), error) {
	if err := ctx.Err(); err != nil {
		return ctx, nil, err
	}
	select {
	case reqSem <- struct{}{}:
	case <-ctx.Done():
		return ctx, nil, ctx.Err()
	}

	if netSem == nil || hasNetSplitSlot(ctx) {
		return ctx, func() { <-reqSem }, nil
	}

	select {
	case netSem <- struct{}{}:
		return withNetSplitSlot(ctx), func() {
			<-netSem
			<-reqSem
		}, nil
	case <-ctx.Done():
		<-reqSem
		return ctx, nil, ctx.Err()
	}
}
