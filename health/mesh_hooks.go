package health

import (
	"strings"
	"sync/atomic"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/telemetry"
)

func (t *Tracker) recordLocalSuccessMs(upstreamId string, nowMs int64) {
	if upstreamId == "" || nowMs <= 0 {
		return
	}
	effectiveMs := nowMs
	if v, ok := t.lastSuccessMs.Load(upstreamId); ok {
		a := v.(*atomic.Int64)
		for {
			cur := a.Load()
			if nowMs <= cur {
				effectiveMs = cur
				break
			}
			if a.CompareAndSwap(cur, nowMs) {
				break
			}
		}
	} else {
		a := &atomic.Int64{}
		a.Store(nowMs)
		if actual, loaded := t.lastSuccessMs.LoadOrStore(upstreamId, a); loaded {
			aa := actual.(*atomic.Int64)
			for {
				cur := aa.Load()
				if nowMs <= cur {
					effectiveMs = cur
					break
				}
				if aa.CompareAndSwap(cur, nowMs) {
					break
				}
			}
		}
	}
	if hooks := t.localSuccessHooks.Load(); hooks != nil {
		for _, fn := range *hooks {
			fn(upstreamId, effectiveMs)
		}
	}
}

// OnLocalSuccess registers a listener invoked whenever a local request succeeds
// on an upstream. Listeners must be fast and non-blocking.
func (t *Tracker) OnLocalSuccess(fn LocalSuccessHook) {
	if t == nil || fn == nil {
		return
	}
	t.localSuccessMu.Lock()
	var next []LocalSuccessHook
	if cur := t.localSuccessHooks.Load(); cur != nil {
		next = append(next, (*cur)...)
	}
	next = append(next, fn)
	t.localSuccessHooks.Store(&next)
	t.localSuccessMu.Unlock()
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

func (t *Tracker) fireCordonHooks(upstream common.Upstream, method string, class common.CordonClass, cordoned bool, reason string, setAtMs int64, seq uint64) {
	t.cordonHooksMu.RLock()
	if len(t.cordonHooks) == 0 {
		t.cordonHooksMu.RUnlock()
		return
	}
	hooks := append([]CordonHook(nil), t.cordonHooks...)
	t.cordonHooksMu.RUnlock()

	for _, fn := range hooks {
		fn(upstream, method, class, cordoned, reason, setAtMs, seq)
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

// CordonClassIfNotLocallyOwned atomically installs a peer-hint cordon for
// (upstream, method, class) under tm.cordonMu ONLY when that class is not
// already held by a locally proven cordon (reason without hintPrefix). Returns
// whether the hint was applied and its per-class generation.
func (t *Tracker) CordonClassIfNotLocallyOwned(
	upstream common.Upstream,
	method, reason, hintPrefix string,
	class common.CordonClass,
) (bool, uint64) {
	if t == nil || upstream == nil {
		return false, 0
	}
	bit, known := cordonClassBits[class]
	idx, ok := cordonClassIndex(class)
	if !known || !ok {
		return false, 0
	}
	tm := t.getUpsMetrics(upstreamKey{upstream, method, common.DataFinalityStateAll})
	tm.cordonMu.Lock()
	var prevReason string
	if tm.CordonMask.Load()&bit != 0 {
		existing, _ := tm.cordonReasons[idx].Load().(string)
		if existing != "" && !strings.HasPrefix(existing, hintPrefix) {
			tm.cordonMu.Unlock()
			return false, 0
		}
		prevReason = existing
	}
	prev := tm.CordonMask.Or(bit)
	tm.storeCordonReason(class, reason)
	tm.LastCordonedReason.Store(reason)
	nowMs := time.Now().UnixMilli()
	gen := tm.cordonGen[idx].Add(1)
	seq := tm.cordonSeq[idx].Add(1)
	tm.cordonSetAtMs[idx].Store(nowMs)
	if prev == 0 {
		tm.CordonedAtMs.Store(nowMs)
		telemetry.MetricUpstreamCordonEventTotal.WithLabelValues(
			t.projectId, upstream.NetworkId(), upstream.Id(), "cordon",
		).Inc()
	}
	if prevReason != "" && prevReason != reason {
		t.getCordonedGauge(upstream, method, prevReason).Set(0)
	}
	t.getCordonedGauge(upstream, method, reason).Set(1)
	tm.cordonMu.Unlock()
	t.fireCordonHooks(upstream, method, class, true, reason, nowMs, seq)
	return true, gen
}

// UncordonClassIfHintOwned atomically clears (upstream, method, class) under
// tm.cordonMu ONLY if the class is still owned by a hint with hintPrefix (and,
// when maxGen > 0, tm.cordonGen[idx] <= maxGen). Prevents a concurrent local
// cordon or a newer hint refresh from being cleared by stale expiry/retraction.
func (t *Tracker) UncordonClassIfHintOwned(
	upstream common.Upstream,
	method, reason, hintPrefix string,
	class common.CordonClass,
	maxGen uint64,
) bool {
	if t == nil || upstream == nil {
		return false
	}
	bit, known := cordonClassBits[class]
	idx, ok := cordonClassIndex(class)
	if !known || !ok {
		return false
	}
	v, exists := t.upsMetrics.Load(upstreamKey{upstream, method, common.DataFinalityStateAll})
	if !exists {
		return false
	}
	tm := v.(*TrackedMetrics)
	tm.cordonMu.Lock()
	if tm.CordonMask.Load()&bit == 0 {
		tm.cordonMu.Unlock()
		return false
	}
	existing, _ := tm.cordonReasons[idx].Load().(string)
	if !strings.HasPrefix(existing, hintPrefix) {
		tm.cordonMu.Unlock()
		return false
	}
	if maxGen > 0 && tm.cordonGen[idx].Load() > maxGen {
		tm.cordonMu.Unlock()
		return false
	}
	seq := t.uncordonLocked(upstream, method, reason, class, tm)
	tm.cordonMu.Unlock()
	t.fireCordonHooks(upstream, method, class, false, reason, time.Now().UnixMilli(), seq)
	return true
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
		if !ok || uk.ups == nil || uk.ups.Config() == nil || uk.finality != common.DataFinalityStateAll {
			return true
		}
		tm := v.(*TrackedMetrics)
		if tm.CordonMask.Load() == 0 {
			return true
		}
		upsKey := common.UniqueUpstreamKey(uk.ups)
		tm.cordonMu.Lock()
		mask := tm.CordonMask.Load()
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
			seq := tm.cordonSeq[idx].Load()
			out = append(out, ActiveCordonSnapshot{
				UpstreamId:  uk.ups.Id(),
				UpstreamKey: upsKey,
				Method:      uk.method,
				Class:       cl,
				Reason:      reason,
				SetAtMs:     setAt,
				Seq:         seq,
			})
		}
		tm.cordonMu.Unlock()
		return true
	})
	return out
}
