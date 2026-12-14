package evm

import (
	"bytes"
	"context"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/telemetry"
)

const (
	headMeshMaxClockDriftAge = 15 * time.Minute
	headMeshMaxOpTimeout     = 500 * time.Millisecond
	headMeshMaxLeaseTtl      = 10 * time.Minute
	// headMeshTrustRun is how many heads in a row the lease holder must
	// publish on time (headMeshBudget) before a follower skips its own
	// fetch. Until then, and after any late head, it polls the upstream
	// itself: a stuck or flapping leader costs fetches, never freshness.
	// Heads of pods without the lease are shared but leave the count alone.
	headMeshTrustRun = 3
)

func (e *EvmStatePoller) initHeadMesh(sharedState data.SharedStateRegistry) {
	hmr, ok := sharedState.(data.HeadMeshRegistry)
	if !ok || hmr == nil {
		return
	}
	hmCfg := hmr.HeadMeshConfig()
	if !hmCfg.IsEnabled() {
		return
	}
	shv := hmr.GetSharedHead("latestHead/" + common.UniqueUpstreamKey(e.upstream))
	if shv == nil {
		return
	}
	e.sharedHead = shv
	e.headMeshCfg = hmCfg
	shv.OnHeader(e.onSharedHead)
}

func (e *EvmStatePoller) headMeshOpTimeout() time.Duration {
	t := headMeshMaxOpTimeout
	if e.sharedStateRegistry != nil {
		if fb := e.sharedStateRegistry.GetFallbackTimeout(); fb > 0 && fb < t {
			t = fb
		}
	}
	return t
}

// headMeshPace is how far apart the leader's fetches of the upstream lie at
// most: its poll interval, never below the cadence, and the block a clock
// turn may land after it (latestPace).
func (e *EvmStatePoller) headMeshPace() time.Duration {
	pace := e.pollCadence()
	if cfg := e.upstream.Config(); cfg != nil && cfg.Evm != nil {
		pace = max(pace, cfg.Evm.StatePollerInterval.Duration())
	}
	return pace + min(e.tracker.GetNetworkBlockTime(e.upstream.NetworkId()), pace)
}

// headMeshLeaseTtl outlives two of the leader's paces, so a healthy leader
// keeps the lease from one fetch to the next.
func (e *EvmStatePoller) headMeshLeaseTtl() time.Duration {
	ttl := 15 * time.Second
	if e.headMeshCfg != nil && e.headMeshCfg.LeaseTtl.Duration() > 0 {
		ttl = e.headMeshCfg.LeaseTtl.Duration()
	}
	if scaled := 2 * e.headMeshPace(); scaled > ttl {
		ttl = min(scaled, headMeshMaxLeaseTtl)
	}
	return ttl
}

func (e *EvmStatePoller) headMeshSnapshotTtl() time.Duration {
	ttl := 60 * time.Second
	if lease := e.headMeshLeaseTtl(); 3*lease > ttl {
		ttl = min(3*lease, headMeshMaxClockDriftAge)
	}
	return ttl
}

func (e *EvmStatePoller) headMeshFallbackAfter() time.Duration {
	if e.headMeshCfg != nil && e.headMeshCfg.FallbackAfter.Duration() > 0 {
		return e.headMeshCfg.FallbackAfter.Duration()
	}
	return 2 * time.Second
}

// headMeshBudget is how old a shared head may be at pace: pace and
// FallbackAfter.
func (e *EvmStatePoller) headMeshBudget(pace time.Duration) time.Duration {
	return pace + e.headMeshFallbackAfter()
}

// headMeshFollows returns the newest shared head's send time, and whether
// this pod follows the regional leader at now: it does not hold the lease
// itself, the lease holder published headMeshTrustRun heads on time in a
// row, and its last is younger than maxAge. A lease holder never follows:
// the heads it hears are other pods' fallback fetches, not a leader's.
func (e *EvmStatePoller) headMeshFollows(now time.Time, maxAge time.Duration) (time.Time, bool) {
	e.headMeshMu.RLock()
	at, leaderAt, run, leaseUntil := e.sharedHeadAt, e.sharedLeaderAt, e.sharedLeaderRun, e.headMeshLeaseUntil
	e.headMeshMu.RUnlock()
	return at, !now.Before(leaseUntil) && run >= headMeshTrustRun && now.Sub(leaderAt) < maxAge
}

// HeadMeshCovers reports whether the regional leader takes this upstream's
// block clock turn at at: the pod follows a leader whose last head is
// younger than the leader's pace allows (dueTurns).
func (e *EvmStatePoller) HeadMeshCovers(at time.Time) bool {
	if e.IsObjectNull() || e.sharedHead == nil || e.headMeshCfg.IsObserveOnly() {
		return false
	}
	_, ok := e.headMeshFollows(at, e.headMeshBudget(e.headMeshPace()))
	return ok
}

func (e *EvmStatePoller) emitHeadMeshEvent(event string) {
	telemetry.CounterHandle(telemetry.MetricHeadMeshEventsTotal, e.projectId, e.netLabel(), event).Inc()
}

func (e *EvmStatePoller) latestSharedHeader() common.EvmHeader {
	if e.headMeshCfg.IsObserveOnly() {
		return nil
	}
	e.headMeshMu.RLock()
	sh := e.sharedHeadHeader
	e.headMeshMu.RUnlock()
	if sh.h == nil {
		return nil
	}
	return sh
}

func (e *EvmStatePoller) onSharedHead(st data.SharedHeadState) {
	if e.appCtx.Err() != nil || e.ChainIdCordoned() {
		return
	}
	sh, err := ParseSourceHeader(st.RawHeader)
	if err != nil || sh.h == nil || int64(sh.h.number) != st.Number || sh.h.hashHex == "" {
		return
	}
	recvAt := time.Now()
	sentAt := time.Unix(0, st.SentAt)
	if sentAt.After(recvAt) {
		sentAt = recvAt
	}
	if recvAt.Sub(sentAt) > headMeshMaxClockDriftAge {
		return
	}

	budget := e.headMeshBudget(e.headMeshPace())
	e.headMeshMu.Lock()
	// Only the lease holder's on-time heads build trust. Another pod's
	// fallback head is shared as data but leaves the count alone: with 3+
	// pods, letting it reset the count made every follower fall back. The
	// count comes before the newest-head check: a fallback fetch sent after
	// the leader's can still land first.
	if st.Leader && sentAt.After(e.sharedLeaderAt) {
		if st.UpdatedBy != "" && st.UpdatedBy == e.sharedLeaderBy && sentAt.Sub(e.sharedLeaderAt) < budget {
			e.sharedLeaderRun++
		} else {
			e.sharedLeaderRun = 1
		}
		e.sharedLeaderBy, e.sharedLeaderAt = st.UpdatedBy, sentAt
	}
	if !e.sharedHeadAt.IsZero() && sentAt.Before(e.sharedHeadAt) {
		e.headMeshMu.Unlock()
		return
	}
	if !e.headMeshCfg.IsObserveOnly() {
		e.sharedHeadHeader = sh
	}
	e.sharedHeadAt = sentAt
	e.sharedHeadRecvAt = recvAt
	e.headMeshMu.Unlock()

	e.emitHeadMeshEvent("received")
	if e.headMeshCfg.IsObserveOnly() {
		return
	}

	if bound := e.pollSrc.Load(); bound != nil {
		if e.observe(bound, sh, nil, HeaderShared, sentAt, recvAt) {
			if e.tracker != nil && e.latestBlockShared != nil && e.latestBlockShared.GetValue() >= st.Number {
				e.tracker.SetLatestBlockNumber(e.upstream, st.Number, sh.Timestamp())
			}
		}
		return
	}

	if e.tracker != nil {
		e.tracker.SetLatestBlockNumber(e.upstream, st.Number, sh.Timestamp())
	}
	if e.latestBlockShared != nil {
		e.bg.Go(func() {
			e.latestBlockShared.TryUpdate(e.appCtx, st.Number, sentAt)
		})
	}
}

// publishSharedHead shares a fetched head with the region's other pods,
// marked as the leader's while this pod holds the lease.
func (e *EvmStatePoller) publishSharedHead(sh SourceHeader, sent, recv time.Time) {
	if e.sharedHead == nil || e.headMeshCfg.IsFollowerOnly() || sh.h == nil || len(sh.h.raw) == 0 {
		return
	}
	e.headMeshMu.RLock()
	leader := time.Now().Before(e.headMeshLeaseUntil)
	e.headMeshMu.RUnlock()
	raw := bytes.Clone(sh.h.raw)
	st := data.SharedHeadState{
		Number:    int64(sh.h.number),
		Hash:      sh.h.hashHex,
		RawHeader: raw,
		SentAt:    sent.UnixNano(),
		RecvAt:    recv.UnixNano(),
		Leader:    leader,
	}
	ttl := e.headMeshSnapshotTtl()
	e.bg.Go(func() {
		ctx, cancel := context.WithTimeout(e.appCtx, e.headMeshOpTimeout())
		defer cancel()
		if err := e.sharedHead.Publish(ctx, st, ttl); err != nil {
			e.logger.Debug().Err(err).Int64("blockNumber", st.Number).Msg("failed to publish shared head to mesh")
			return
		}
		e.emitHeadMeshEvent("published")
	})
}

// tryHeadMeshFresh reports whether an already-received regional Head Mesh
// header satisfies a HeadNeedHash Ask within (pace, after) with zero Redis I/O.
func (e *EvmStatePoller) tryHeadMeshFresh(need common.HeadNeed, pace time.Duration, after, now time.Time) (time.Time, bool) {
	if e.sharedHead == nil || need != common.HeadNeedHash {
		return time.Time{}, false
	}
	e.headMeshMu.RLock()
	sharedAt, leaseUntil := e.sharedHeadAt, e.headMeshLeaseUntil
	e.headMeshMu.RUnlock()
	// A lease holder never follows: the heads it hears are other pods'
	// fallback or settle fetches, not a leader's.
	if now.Before(leaseUntil) {
		return time.Time{}, false
	}
	if !sharedAt.IsZero() && withinPace(sharedAt, after, now, pace) {
		if e.headMeshCfg.IsObserveOnly() {
			e.emitHeadMeshEvent("shadow_follower_skip")
			return time.Time{}, false
		}
		e.emitHeadMeshEvent("follower_skip")
		return sharedAt, true
	}
	return time.Time{}, false
}

// tryHeadMeshLease meets an AskPoll/AskClock at pace that would start an
// upstream fetch: (at, true) skips the fetch for the shared head sent at
// at; false fetches locally, as the lease's leader, on a lease error, or
// unless the pod follows the leader (headMeshFollows) within the pace.
func (e *EvmStatePoller) tryHeadMeshLease(ctx context.Context, pace time.Duration) (time.Time, bool) {
	if !e.headMeshCfg.IsFollowerOnly() {
		ttl := e.headMeshLeaseTtl()
		leaseCtx, cancel := context.WithTimeout(ctx, e.headMeshOpTimeout())
		acquired, err := e.sharedHead.TryAcquireLease(leaseCtx, ttl)
		cancel()
		if err != nil {
			e.logger.Debug().Err(err).Msg("head mesh lease check failed; falling back to local poll")
			e.emitHeadMeshEvent("lease_error_fallback")
			return time.Time{}, false
		}
		var leaseUntil time.Time
		if acquired {
			leaseUntil = time.Now().Add(ttl)
		}
		e.headMeshMu.Lock()
		e.headMeshLeaseUntil = leaseUntil
		e.headMeshMu.Unlock()
		if acquired {
			return time.Time{}, false
		}
	}
	// Read the shared head after the lease round-trip, so one published
	// while TryAcquireLease was in flight counts.
	if at, ok := e.headMeshFollows(time.Now(), e.headMeshBudget(pace)); ok {
		if e.headMeshCfg.IsObserveOnly() {
			e.emitHeadMeshEvent("shadow_follower_skip")
			return time.Time{}, false
		}
		e.emitHeadMeshEvent("follower_skip")
		return at, true
	}
	e.emitHeadMeshEvent("stale_fallback")
	return time.Time{}, false
}
