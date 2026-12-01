package svm

import (
	"sync/atomic"
	"time"

	"github.com/erpc/erpc/health"
)

// readDemand is how long a read keeps a network's pollers probing: 2 W at
// Solana's slot time, the EVM lane's rule (evm ChainTracker.readDemand).
var readDemand = 2 * health.FreshnessWindow(DefaultPollInterval)

// Demand is an SVM network's read demand: its pollers probe only while a
// request reached the network within readDemand, and the request that ends
// an idle spell wakes them at once.
type Demand struct {
	// readAt is the UnixNano of the last MarkRead, 0 before the first.
	readAt atomic.Int64
	edge   atomic.Pointer[chan struct{}]
}

func NewDemand() *Demand {
	d := &Demand{}
	ch := make(chan struct{})
	d.edge.Store(&ch)
	return d
}

// MarkRead records a request that reads the network's slots. It reports
// whether the request ended an idle spell, which woke the pollers.
func (d *Demand) MarkRead() bool {
	now := time.Now().UnixNano()
	if prev := d.readAt.Swap(now); prev != 0 && time.Duration(now-prev) < readDemand {
		return false
	}
	ch := make(chan struct{})
	close(*d.edge.Swap(&ch))
	return true
}

// Active reports whether a request read the network within readDemand of now.
func (d *Demand) Active(now time.Time) bool {
	at := d.readAt.Load()
	return at != 0 && now.Sub(time.Unix(0, at)) < readDemand
}

// Woken returns a channel the next MarkRead that ends an idle spell closes.
func (d *Demand) Woken() <-chan struct{} {
	return *d.edge.Load()
}
