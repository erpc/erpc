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
	hmr, ok := sharedState.(data.HeadMeshRegistry)
	if !ok || hmr == nil {
		return
	}
	hmCfg := hmr.HeadMeshConfig()
	if !hmCfg.IsEnabled() {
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
	if e.appCtx.Err() != nil {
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
	if st.Leader && sentAt.After(e.slotLeaderAt) {
		if st.UpdatedBy != "" && st.UpdatedBy == e.slotLeaderBy && sentAt.Sub(e.slotLeaderAt) < budget {
			e.slotLeaderRun++
		} else {
			e.slotLeaderRun = 1
		}
		e.slotLeaderBy, e.slotLeaderAt = st.UpdatedBy, sentAt
	}
	e.slotMeshMu.Unlock()

	if p.Processed > 0 {
		e.SuggestLatestSlot(p.Processed)
	}
	if p.Finalized > 0 {
		e.SuggestFinalizedSlot(p.Finalized)
	}
	if p.FirstAvailableKnown && !e.firstAvailableSlotKnown.Load() {
		e.firstAvailableSlotShared.TryUpdate(e.appCtx, p.FirstAvailable, sentAt)
		e.firstAvailableSlotKnown.Store(true)
	}
	telemetry.CounterHandle(telemetry.MetricHeadMeshEventsTotal, e.projectId, e.upstream.NetworkId(), "svm_received").Inc()
}

// trySvmSlotMesh coordinates single-leader getSlot polling across mesh peers.
// Returns (skipSlots, isLeader). Followers skip getSlot(processed/finalized)
// only once the leader has published svmMeshTrustRun on-time updates in a row.
func (e *SvmStatePoller) trySvmSlotMesh(ctx context.Context, debounce time.Duration) (skip bool, isLeader bool) {
	if e.sharedSlot == nil {
		return false, false
	}
	now := time.Now()
	ttl := e.slotMeshLeaseTtl(debounce)

	if !e.slotMeshCfg.IsFollowerOnly() {
		lctx, cancel := context.WithTimeout(ctx, svmMeshMaxOpTimeout)
		acquired, err := e.sharedSlot.TryAcquireLease(lctx, ttl)
		cancel()
		if err != nil {
			telemetry.CounterHandle(telemetry.MetricHeadMeshEventsTotal, e.projectId, e.upstream.NetworkId(), "svm_lease_error_fallback").Inc()
			return false, false
		}
		var until time.Time
		if acquired {
			until = now.Add(ttl)
		}
		e.slotMeshMu.Lock()
		e.slotLeaseUntil = until
		e.slotMeshMu.Unlock()
		if acquired {
			return false, true
		}
	}

	budget := max(debounce, DefaultPollInterval) + e.slotMeshFallbackAfter()
	e.slotMeshMu.RLock()
	leaderAt, run, leaseUntil := e.slotLeaderAt, e.slotLeaderRun, e.slotLeaseUntil
	e.slotMeshMu.RUnlock()

	if !now.Before(leaseUntil) && run >= svmMeshTrustRun && now.Sub(leaderAt) < budget {
		if e.slotMeshCfg.IsObserveOnly() {
			telemetry.CounterHandle(telemetry.MetricHeadMeshEventsTotal, e.projectId, e.upstream.NetworkId(), "svm_shadow_follower_skip").Inc()
			return false, false
		}
		telemetry.CounterHandle(telemetry.MetricHeadMeshEventsTotal, e.projectId, e.upstream.NetworkId(), "svm_follower_skip").Inc()
		return true, false
	}
	telemetry.CounterHandle(telemetry.MetricHeadMeshEventsTotal, e.projectId, e.upstream.NetworkId(), "svm_stale_fallback").Inc()
	return false, false
}

func (e *SvmStatePoller) publishSharedSlot(isLeader bool, processed, finalized int64) {
	if e.sharedSlot == nil || e.slotMeshCfg.IsFollowerOnly() || (processed <= 0 && finalized <= 0) {
		return
	}
	p := svmSlotPayload{
		Processed:           processed,
		Finalized:           finalized,
		FirstAvailable:      e.firstAvailableSlotShared.GetValue(),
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
