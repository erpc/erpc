package health

import (
	"sync/atomic"

	"github.com/erpc/erpc/common"
)

func (t *Tracker) recordLocalSuccessMs(upstreamId string, nowMs int64) {
	if upstreamId == "" || nowMs <= 0 {
		return
	}
	if v, ok := t.lastSuccessMs.Load(upstreamId); ok {
		a := v.(*atomic.Int64)
		for {
			cur := a.Load()
			if nowMs <= cur {
				return
			}
			if a.CompareAndSwap(cur, nowMs) {
				return
			}
		}
	}
	a := &atomic.Int64{}
	a.Store(nowMs)
	if actual, loaded := t.lastSuccessMs.LoadOrStore(upstreamId, a); loaded {
		aa := actual.(*atomic.Int64)
		for {
			cur := aa.Load()
			if nowMs <= cur {
				return
			}
			if aa.CompareAndSwap(cur, nowMs) {
				return
			}
		}
	}
}

// LastLocalSuccessMs returns the unix-millis timestamp of the most recent local
// successful request on upstreamId, or 0 if none has been recorded locally.
func (t *Tracker) LastLocalSuccessMs(upstreamId string) int64 {
	if t == nil || upstreamId == "" {
		return 0
	}
	v, ok := t.lastSuccessMs.Load(upstreamId)
	if !ok {
		return 0
	}
	return v.(*atomic.Int64).Load()
}

// OnCordonChange registers a listener notified whenever a cordon class bit is
// set or cleared on this tracker.
func (t *Tracker) OnCordonChange(fn CordonHook) {
	if t == nil || fn == nil {
		return
	}
	t.cordonHooksMu.Lock()
	t.cordonHooks = append(t.cordonHooks, fn)
	t.cordonHooksMu.Unlock()
}

func (t *Tracker) fireCordonHooks(upstream common.Upstream, method string, class common.CordonClass, cordoned bool, reason string, setAtMs int64) {
	t.cordonHooksMu.RLock()
	if len(t.cordonHooks) == 0 {
		t.cordonHooksMu.RUnlock()
		return
	}
	hooks := append([]CordonHook(nil), t.cordonHooks...)
	t.cordonHooksMu.RUnlock()

	for _, fn := range hooks {
		fn(upstream, method, class, cordoned, reason, setAtMs)
	}
}

// CordonClassReason returns the current diagnostic reason stored for a specific
// cordon class on (upstream, method), or "" if that class is not cordoned.
func (t *Tracker) CordonClassReason(upstream common.Upstream, method string, class common.CordonClass) string {
	if t == nil || upstream == nil {
		return ""
	}
	idx, ok := cordonClassIndex(class)
	if !ok {
		return ""
	}
	v, exists := t.upsMetrics.Load(upstreamKey{upstream, method, common.DataFinalityStateAll})
	if !exists {
		return ""
	}
	tm := v.(*TrackedMetrics)
	if tm.CordonMask.Load()&cordonBit(class) == 0 {
		return ""
	}
	if r, ok := tm.cordonReasons[idx].Load().(string); ok {
		return r
	}
	return ""
}

// ActiveNonOperatorCordons returns a snapshot of active availability and
// punishment cordons on this tracker (used for periodic peer mesh warmup
// broadcasts). Operator cordons are excluded so manual overrides remain explicit.
func (t *Tracker) ActiveNonOperatorCordons() []ActiveCordonSnapshot {
	if t == nil {
		return nil
	}
	var out []ActiveCordonSnapshot
	classes := []common.CordonClass{common.CordonClassAvailability, common.CordonClassPunishment}
	t.upsMetrics.Range(func(k, v any) bool {
		uk, ok := k.(upstreamKey)
		if !ok || uk.ups == nil || uk.finality != common.DataFinalityStateAll {
			return true
		}
		tm := v.(*TrackedMetrics)
		mask := tm.CordonMask.Load()
		if mask == 0 {
			return true
		}
		for _, cl := range classes {
			if mask&cordonBit(cl) == 0 {
				continue
			}
			idx, ok := cordonClassIndex(cl)
			if !ok {
				continue
			}
			reason, _ := tm.cordonReasons[idx].Load().(string)
			setAt := tm.cordonSetAtMs[idx].Load()
			out = append(out, ActiveCordonSnapshot{
				UpstreamId: uk.ups.Id(),
				Method:     uk.method,
				Class:      cl,
				Reason:     reason,
				SetAtMs:    setAt,
			})
		}
		return true
	})
	return out
}
