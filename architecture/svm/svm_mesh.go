package svm

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/telemetry"
)

const (
	svmMeshMaxOpTimeout = 500 * time.Millisecond
	svmMeshTrustRun     = 2
)

type svmSlotPayload struct {
	Processed           int64 `json:"p,omitempty"`
	Finalized           int64 `json:"f,omitempty"`
	FirstAvailable      int64 `json:"a,omitempty"`
	FirstAvailableKnown bool  `json:"ak,omitempty"`
}

func (e *SvmStatePoller) initSlotMesh(sharedState data.SharedStateRegistry) {
	if e.skipped() {
		return
	}
	hmr, ok := sharedState.(data.HeadMeshRegistry)
	if !ok || hmr == nil {
		return
	}
	hmCfg := hmr.HeadMeshConfig()
	if !hmCfg.IsSvmSlotsEnabled() {
		return
	}
	shv := hmr.GetSharedHead("svmSlot/" + common.UniqueUpstreamKey(e.upstream))
	if shv == nil {
		return
	}
	e.sharedSlot = shv
	e.slotMeshCfg = hmCfg
	shv.OnHeader(e.onSharedSlot)
}

func (e *SvmStatePoller) slotMeshFallbackAfter() time.Duration {
	if e.slotMeshCfg != nil && e.slotMeshCfg.FallbackAfter.Duration() > 0 {
		return e.slotMeshCfg.FallbackAfter.Duration()
	}
	return 2 * time.Second
}

func (e *SvmStatePoller) slotMeshLeaseTtl(debounce time.Duration) time.Duration {
	ttl := 15 * time.Second
	if e.slotMeshCfg != nil && e.slotMeshCfg.LeaseTtl.Duration() > 0 {
		ttl = e.slotMeshCfg.LeaseTtl.Duration()
	}
	if scaled := 2 * max(debounce, DefaultPollInterval); scaled > ttl {
		ttl = scaled
	}
	return ttl
}

func (e *SvmStatePoller) onSharedSlot(st data.SharedHeadState) {
	if e.appCtx.Err() != nil || e.skipped() {
		return
	}
	var p svmSlotPayload
	if err := json.Unmarshal(st.RawHeader, &p); err != nil {
		return
	}
	recvAt := time.Now()
	sentAt := time.Unix(0, st.SentAt)
	if sentAt.After(recvAt) {
		sentAt = recvAt
	}
	if recvAt.Sub(sentAt) > 15*time.Minute {
		return
	}

	debounce := time.Duration(e.debounceInterval.Load())
	budget := max(debounce, DefaultPollInterval) + e.slotMeshFallbackAfter()

	e.slotMeshMu.Lock()
	if st.Leader {
		if p.Processed > 0 {
			if sentAt.After(e.procLeaderAt) {
				if st.UpdatedBy != "" && st.UpdatedBy == e.procLeaderBy && sentAt.Sub(e.procLeaderAt) < budget {
					e.procLeaderRun++
				} else {
					e.procLeaderRun = 1
				}
				e.procLeaderBy, e.procLeaderAt = st.UpdatedBy, sentAt
			}
		} else if !sentAt.Before(e.procLeaderAt) {
			// Leader stopped delivering processed slots: clear processed coverage immediately.
			e.procLeaderRun = 0
		}

		if p.Finalized > 0 {
			if sentAt.After(e.finLeaderAt) {
				if st.UpdatedBy != "" && st.UpdatedBy == e.finLeaderBy && sentAt.Sub(e.finLeaderAt) < budget {
					e.finLeaderRun++
				} else {
					e.finLeaderRun = 1
				}
				e.finLeaderBy, e.finLeaderAt = st.UpdatedBy, sentAt
			}
		} else if !sentAt.Before(e.finLeaderAt) {
			// Leader stopped delivering finalized slots: clear finalized coverage immediately.
			e.finLeaderRun = 0
		}
	}
	e.slotMeshMu.Unlock()

	telemetry.CounterHandle(telemetry.MetricHeadMeshEventsTotal, e.projectId, e.upstream.NetworkId(), "svm_received").Inc()
	if e.slotMeshCfg.IsSvmSlotsObserveOnly() {
		// In observeOnly shadow mode, never call Suggest*Slot or update shared
		// counters so peer samples cannot satisfy local traffic-skip gates.
		return
	}

	// Use private suggest*SlotAt helpers with the validated sentAt timestamp so
	// peer observations preserve rollback ordering (takenBeforeDrop) and never
	// stamp lastExternal*At (reserved for local client traffic liveness).
	if p.Processed > 0 {
		e.suggestLatestSlotAt(p.Processed, sentAt)
	}
	if p.Finalized > 0 {
		e.suggestFinalizedSlotAt(p.Finalized, sentAt)
	}
	if p.FirstAvailableKnown && e.firstAvailableSlotShared != nil && !e.firstAvailableSlotKnown.Load() {
		e.firstAvailableSlotShared.TryUpdate(e.appCtx, p.FirstAvailable, sentAt)
		e.firstAvailableSlotKnown.Store(true)
	}
}

// trySvmSlotMesh coordinates single-leader getSlot polling across mesh peers.
// Returns (skipProcessed, skipFinalized, isLeader). Each commitment earns trust
// independently so a partial leader failure on one commitment never suppresses
// the follower's local probe for that commitment. Local unhealthy endpoints
// never skip local probes via mesh so they verify their own upstream path.
func (e *SvmStatePoller) trySvmSlotMesh(ctx context.Context, debounce time.Duration) (skipProcessed bool, skipFinalized bool, isLeader bool) {
	if e.sharedSlot == nil {
		return false, false, false
	}
	now := time.Now()
	ttl := e.slotMeshLeaseTtl(debounce)

	if !e.slotMeshCfg.IsFollowerOnly() {
		lctx, cancel := context.WithTimeout(ctx, svmMeshMaxOpTimeout)
		acquired, err := e.sharedSlot.TryAcquireLease(lctx, ttl)
		cancel()
		if err != nil {
			telemetry.CounterHandle(telemetry.MetricHeadMeshEventsTotal, e.projectId, e.upstream.NetworkId(), "svm_lease_error_fallback").Inc()
			return false, false, false
		}
		var until time.Time
		if acquired {
			until = now.Add(ttl)
		}
		e.slotMeshMu.Lock()
		e.slotLeaseUntil = until
		e.slotMeshMu.Unlock()
		if acquired {
			return false, false, true
		}
	}

	// Never skip local slot probes when this instance has observed local probe
	// failures or marked the endpoint unhealthy (including shred-lag cordons):
	// verify local liveness and processed slot progression directly.
	if !e.IsHealthy() || e.consecutiveDeadPolls > 0 {
		return false, false, false
	}

	budget := max(debounce, DefaultPollInterval) + e.slotMeshFallbackAfter()
	e.slotMeshMu.RLock()
	procAt, procRun := e.procLeaderAt, e.procLeaderRun
	finAt, finRun := e.finLeaderAt, e.finLeaderRun
	leaseUntil := e.slotLeaseUntil
	e.slotMeshMu.RUnlock()

	if !now.Before(leaseUntil) {
		procFresh := procRun >= svmMeshTrustRun && now.Sub(procAt) < budget
		finFresh := finRun >= svmMeshTrustRun && now.Sub(finAt) < budget
		if procFresh || finFresh {
			if e.slotMeshCfg.IsSvmSlotsObserveOnly() {
				telemetry.CounterHandle(telemetry.MetricHeadMeshEventsTotal, e.projectId, e.upstream.NetworkId(), "svm_shadow_follower_skip").Inc()
				return false, false, false
			}
			telemetry.CounterHandle(telemetry.MetricHeadMeshEventsTotal, e.projectId, e.upstream.NetworkId(), "svm_follower_skip").Inc()
			return procFresh, finFresh, false
		}
	}
	telemetry.CounterHandle(telemetry.MetricHeadMeshEventsTotal, e.projectId, e.upstream.NetworkId(), "svm_stale_fallback").Inc()
	return false, false, false
}

func (e *SvmStatePoller) publishSharedSlot(isLeader bool, processed, finalized int64) {
	if e.sharedSlot == nil || e.skipped() || e.slotMeshCfg.IsFollowerOnly() || (processed <= 0 && finalized <= 0) {
		return
	}
	var firstAvail int64
	if e.firstAvailableSlotShared != nil {
		firstAvail = e.firstAvailableSlotShared.GetValue()
	}
	p := svmSlotPayload{
		Processed:           processed,
		Finalized:           finalized,
		FirstAvailable:      firstAvail,
		FirstAvailableKnown: e.firstAvailableSlotKnown.Load(),
	}
	raw, err := json.Marshal(&p)
	if err != nil {
		return
	}
	num := max(processed, finalized)
	now := time.Now()
	st := data.SharedHeadState{
		Number:    num,
		Hash:      fmt.Sprintf("slot:%d", num),
		RawHeader: raw,
		SentAt:    now.UnixNano(),
		RecvAt:    now.UnixNano(),
		Leader:    isLeader,
	}
	go func() {
		ctx, cancel := context.WithTimeout(e.appCtx, svmMeshMaxOpTimeout)
		defer cancel()
		if err := e.sharedSlot.Publish(ctx, st, 60*time.Second); err == nil {
			telemetry.CounterHandle(telemetry.MetricHeadMeshEventsTotal, e.projectId, e.upstream.NetworkId(), "svm_published").Inc()
		}
	}()
}
