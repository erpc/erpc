package evm

import (
	"container/list"
	"context"
	"reflect"
	"sync"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/telemetry"
)

type netSplitSlotKey struct{}

type networkSplitKey struct {
	network common.Network
	kind    string
}

var networkSplitGates sync.Map // networkSplitKey -> *splitGate

func withNetSplitSlot(ctx context.Context) context.Context {
	return context.WithValue(ctx, netSplitSlotKey{}, true)
}

func hasNetSplitSlot(ctx context.Context) bool {
	v, _ := ctx.Value(netSplitSlotKey{}).(bool)
	return v
}

// networkSplitConcurrency returns the per-network cap on concurrent split
// sub-requests across all incoming requests on one network: the configured
// value, else 2x the per-request concurrency, which lets multiple callers make
// progress while one network's split burst cannot saturate the proxy's CPU and
// starve other networks.
func networkSplitConcurrency(perRequest, configured int) int {
	if configured > 0 {
		return configured
	}
	if perRequest <= 0 {
		perRequest = 10
	}
	return perRequest * 2
}

func getNetworkSplitGate(n common.Network, kind string, limit int) *splitGate {
	if n == nil {
		return nil
	}
	if t := reflect.TypeOf(n); t == nil || !t.Comparable() {
		return nil
	}
	key := networkSplitKey{network: n, kind: kind}
	if raw, ok := networkSplitGates.Load(key); ok {
		g := raw.(*splitGate)
		g.setLimit(limit)
		return g
	}
	raw, loaded := networkSplitGates.LoadOrStore(key, newSplitGate(limit, n.ProjectId(), n.Label(), kind))
	g := raw.(*splitGate)
	if loaded {
		g.setLimit(limit)
	}
	return g
}

// acquireSplitSlot acquires a per-request concurrency slot and, when gate is
// non-nil and ctx does not already hold a network slot, a network slot for r.
// Both waits respect ctx cancellation so cancelled fan-outs stop spawning work.
func acquireSplitSlot(ctx context.Context, reqSem chan struct{}, gate *splitGate, r *common.NormalizedRequest) (context.Context, func(), error) {
	if err := ctx.Err(); err != nil {
		return ctx, nil, err
	}
	select {
	case reqSem <- struct{}{}:
	case <-ctx.Done():
		return ctx, nil, ctx.Err()
	}

	if gate == nil || hasNetSplitSlot(ctx) {
		return ctx, func() { <-reqSem }, nil
	}

	releaseNet, err := gate.acquire(ctx, r.UserId(), splitFlowOf(r))
	if err != nil {
		<-reqSem
		return ctx, nil, err
	}
	return withNetSplitSlot(ctx), func() {
		releaseNet()
		<-reqSem
	}, nil
}

// splitFlowOf is the unit that shares a user's turn: the client batch the
// request came in, else the request itself.
func splitFlowOf(r *common.NormalizedRequest) any {
	if b := r.ClientBatch(); b != nil {
		return b
	}
	return r
}

// splitGate holds the split slots of one network and method family. A free
// slot goes to the users with waiting sub-requests in turn, and within one
// user to its flows (client batches, else single requests) in turn. So one
// caller's backlog delays another caller by at most one turn per waiting
// caller, never by the length of that backlog.
type splitGate struct {
	mu     sync.Mutex
	limit  int
	inUse  int
	users  list.List // *splitUserQueue, in turn order
	byUser map[string]*list.Element

	project, network, kind string
}

type splitUserQueue struct {
	user   string
	flows  list.List // *splitFlowQueue, in turn order
	byFlow map[any]*list.Element
}

type splitFlowQueue struct {
	key     any
	waiters list.List // *splitWaiter, first come first served
}

type splitWaiter struct {
	ready   chan struct{}
	granted bool
	user    *list.Element
	flow    *list.Element
	self    *list.Element
}

func newSplitGate(limit int, project, network, kind string) *splitGate {
	return &splitGate{
		limit:   limit,
		byUser:  make(map[string]*list.Element),
		project: project,
		network: network,
		kind:    kind,
	}
}

func (g *splitGate) setLimit(limit int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.limit == limit {
		return
	}
	g.limit = limit
	g.grantLocked()
}

func (g *splitGate) acquire(ctx context.Context, user string, flow any) (func(), error) {
	g.mu.Lock()
	if g.inUse < g.limit && g.users.Len() == 0 {
		g.inUse++
		g.mu.Unlock()
		g.observe("acquired", 0)
		return g.releaseOnce(), nil
	}
	w := g.enqueueLocked(user, flow)
	g.mu.Unlock()

	start := time.Now()
	select {
	case <-w.ready:
		g.observe("acquired", time.Since(start))
		return g.releaseOnce(), nil
	case <-ctx.Done():
		g.mu.Lock()
		granted := w.granted
		if !granted {
			g.removeLocked(w)
		}
		g.mu.Unlock()
		if granted {
			g.release()
		}
		g.observe("cancelled", time.Since(start))
		return nil, ctx.Err()
	}
}

func (g *splitGate) releaseOnce() func() {
	var once sync.Once
	return func() { once.Do(g.release) }
}

func (g *splitGate) release() {
	g.mu.Lock()
	g.inUse--
	g.grantLocked()
	g.mu.Unlock()
}

func (g *splitGate) enqueueLocked(user string, flow any) *splitWaiter {
	ue, ok := g.byUser[user]
	if !ok {
		ue = g.users.PushBack(&splitUserQueue{user: user, byFlow: make(map[any]*list.Element)})
		g.byUser[user] = ue
	}
	uq := ue.Value.(*splitUserQueue)
	fe, ok := uq.byFlow[flow]
	if !ok {
		fe = uq.flows.PushBack(&splitFlowQueue{key: flow})
		uq.byFlow[flow] = fe
	}
	w := &splitWaiter{ready: make(chan struct{}), user: ue, flow: fe}
	w.self = fe.Value.(*splitFlowQueue).waiters.PushBack(w)
	return w
}

// grantLocked hands free slots to waiters: the front flow of the front user
// gets one, then that flow and that user move to the back of their turns.
func (g *splitGate) grantLocked() {
	for g.inUse < g.limit && g.users.Len() > 0 {
		ue := g.users.Front()
		uq := ue.Value.(*splitUserQueue)
		fe := uq.flows.Front()
		fq := fe.Value.(*splitFlowQueue)
		w := fq.waiters.Remove(fq.waiters.Front()).(*splitWaiter)
		w.granted = true
		g.inUse++
		close(w.ready)
		g.dropEmptyLocked(uq, ue, fq, fe, true)
	}
}

func (g *splitGate) removeLocked(w *splitWaiter) {
	uq := w.user.Value.(*splitUserQueue)
	fq := w.flow.Value.(*splitFlowQueue)
	fq.waiters.Remove(w.self)
	g.dropEmptyLocked(uq, w.user, fq, w.flow, false)
}

func (g *splitGate) dropEmptyLocked(uq *splitUserQueue, ue *list.Element, fq *splitFlowQueue, fe *list.Element, rotate bool) {
	if fq.waiters.Len() == 0 {
		uq.flows.Remove(fe)
		delete(uq.byFlow, fq.key)
	} else if rotate {
		uq.flows.MoveToBack(fe)
	}
	if uq.flows.Len() == 0 {
		g.users.Remove(ue)
		delete(g.byUser, uq.user)
	} else if rotate {
		g.users.MoveToBack(ue)
	}
}

func (g *splitGate) observe(outcome string, waited time.Duration) {
	telemetry.ObserverHandle(telemetry.MetricNetworkSplitSlotWaitSeconds,
		g.project, g.network, g.kind, outcome,
	).Observe(waited.Seconds())
}
