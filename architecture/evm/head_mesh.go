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
	if hmr, ok := sharedState.(data.HeadMeshRegistry); ok && hmr != nil {
		if hmCfg := hmr.HeadMeshConfig(); hmCfg.IsEnabled() {
			e.headMeshCfg = hmCfg
			if hmCfg.IsEvmLatestEnabled() {
				if shv := hmr.GetSharedHead("latestHead/" + common.UniqueUpstreamKey(e.upstream)); shv != nil {
					e.sharedHead = shv
					shv.OnHeader(e.onSharedHead)
				}
			}
			if hmCfg.IsEvmFinalizedEnabled() {
				if sfv := hmr.GetSharedHead("finalizedHead/" + common.UniqueUpstreamKey(e.upstream)); sfv != nil {
					e.sharedFinalized = sfv
					sfv.OnHeader(e.onSharedFinalized)
				}
			}
		}
	}
	if sp, ok := sharedState.(data.ShadowHeadMeshProvider); ok && sp != nil {
		if shadowHmr := sp.ShadowHeadMeshRegistry(); shadowHmr != nil {
			if sCfg := shadowHmr.HeadMeshConfig(); sCfg.IsEnabled() && sCfg.IsEvmLatestEnabled() {
				if shv := shadowHmr.GetSharedHead("latestHead/" + common.UniqueUpstreamKey(e.upstream)); shv != nil {
					e.shadowHead = shv
					e.shadowHeadCfg = sCfg
					shv.OnHeader(e.onShadowSharedHead)
				}
			}
		}
	}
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

// headClockMinInterval returns the network's configured floor on block clock
// head fetch cadence, or 0 when unset.
func (e *EvmStatePoller) headClockMinInterval() time.Duration {
	e.stateMu.RLock()
	cfg := e.cfg
	e.stateMu.RUnlock()
	if cfg != nil && cfg.HeadClockMinInterval > 0 {
		return cfg.HeadClockMinInterval.Duration()
	}
	return 0
}

// headMeshPace is how far apart the leader's fetches of the upstream lie at
// most: its poll interval (and any network headClockMinInterval floor), never
// below the cadence, and the block a clock turn may land after it (latestPace).
func (e *EvmStatePoller) headMeshPace() time.Duration {
	pace := e.pollCadence()
	if cfg := e.upstream.Config(); cfg != nil && cfg.Evm != nil {
		pace = max(pace, cfg.Evm.StatePollerInterval.Duration())
	}
	pace = max(pace, e.headClockMinInterval())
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

func (e *EvmStatePoller) shadowHeadBudget(pace time.Duration) time.Duration {
	fb := 2 * time.Second
	if e.shadowHeadCfg != nil && e.shadowHeadCfg.FallbackAfter.Duration() > 0 {
		fb = e.shadowHeadCfg.FallbackAfter.Duration()
	}
	return pace + fb
}

func (e *EvmStatePoller) shadowHeadLeaseTtl() time.Duration {
	ttl := 15 * time.Second
	if e.shadowHeadCfg != nil && e.shadowHeadCfg.LeaseTtl.Duration() > 0 {
		ttl = e.shadowHeadCfg.LeaseTtl.Duration()
	}
	if scaled := 2 * e.headMeshPace(); scaled > ttl {
		ttl = min(scaled, headMeshMaxLeaseTtl)
	}
	return ttl
}

func (e *EvmStatePoller) shadowHeadFollows(now time.Time, maxAge time.Duration) (time.Time, bool) {
	e.headMeshMu.RLock()
	at, leaderAt, run, leaseUntil := e.shadowHeadAt, e.shadowLeaderAt, e.shadowLeaderRun, e.shadowLeaseUntil
	e.headMeshMu.RUnlock()
	return at, !now.Before(leaseUntil) && run >= headMeshTrustRun && now.Sub(leaderAt) < maxAge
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
	if e.IsObjectNull() {
		return false
	}
	if e.shadowHead != nil {
		if _, ok := e.shadowHeadFollows(at, e.shadowHeadBudget(e.headMeshPace())); ok {
			e.emitHeadMeshEvent("shadow_clock_skip")
		}
	}
	if e.sharedHead == nil {
		return false
	}
	if e.headMeshCfg.IsObserveOnly() {
		if _, ok := e.headMeshFollows(at, e.headMeshBudget(e.headMeshPace())); ok {
			e.emitHeadMeshEvent("shadow_clock_skip")
		}
		return false
	}
	_, ok := e.headMeshFollows(at, e.headMeshBudget(e.headMeshPace()))
	return ok
}

func (e *EvmStatePoller) emitHeadMeshEvent(event string) {
	telemetry.CounterHandle(telemetry.MetricHeadMeshEventsTotal, e.projectId, e.netLabel(), event).Inc()
}

func (e *EvmStatePoller) observeHeadMeshPropagation(mode string, sentAt, recvAt time.Time) {
	d := recvAt.Sub(sentAt)
	if d < 0 {
		d = 0
	}
	telemetry.MetricHeadMeshPropagationSeconds.WithLabelValues(e.projectId, e.netLabel(), mode).Observe(d.Seconds())
}

func (e *EvmStatePoller) recordShadowHeadComparison(peerNum int64) {
	localNum := e.LatestBlock()
	if localNum <= 0 || peerNum <= 0 {
		return
	}
	switch {
	case peerNum > localNum:
		e.emitHeadMeshEvent("shadow_peer_ahead")
	case peerNum == localNum:
		e.emitHeadMeshEvent("shadow_peer_equal")
	default:
		e.emitHeadMeshEvent("shadow_peer_behind")
	}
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
		e.observeHeadMeshPropagation("shadow", sentAt, recvAt)
		e.recordShadowHeadComparison(st.Number)
		return
	}
	e.observeHeadMeshPropagation("active", sentAt, recvAt)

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

// onShadowSharedHead receives heads from a side-by-side observe-only Peer Mesh
// without mutating local poller, intake, or tracker state. Emits propagation
// latency and peer-vs-local head comparisons for production telemetry.
func (e *EvmStatePoller) onShadowSharedHead(st data.SharedHeadState) {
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

	budget := e.shadowHeadBudget(e.headMeshPace())
	e.headMeshMu.Lock()
	if st.Leader && sentAt.After(e.shadowLeaderAt) {
		if st.UpdatedBy != "" && st.UpdatedBy == e.shadowLeaderBy && sentAt.Sub(e.shadowLeaderAt) < budget {
			e.shadowLeaderRun++
		} else {
			e.shadowLeaderRun = 1
		}
		e.shadowLeaderBy, e.shadowLeaderAt = st.UpdatedBy, sentAt
	}
	if !e.shadowHeadAt.IsZero() && sentAt.Before(e.shadowHeadAt) {
		e.headMeshMu.Unlock()
		return
	}
	e.shadowHeadAt = sentAt
	e.headMeshMu.Unlock()

	e.emitHeadMeshEvent("shadow_received")
	e.observeHeadMeshPropagation("shadow", sentAt, recvAt)
	e.recordShadowHeadComparison(st.Number)
}

// publishSharedHead shares a fetched head with the region's other pods,
// marked as the leader's while this pod holds the lease.
func (e *EvmStatePoller) publishSharedHead(sh SourceHeader, sent, recv time.Time) {
	if sh.h == nil || len(sh.h.raw) == 0 {
		return
	}
	var primaryLeader bool
	if e.sharedHead != nil && !e.headMeshCfg.IsFollowerOnly() {
		e.headMeshMu.RLock()
		primaryLeader = time.Now().Before(e.headMeshLeaseUntil)
		e.headMeshMu.RUnlock()
		raw := bytes.Clone(sh.h.raw)
		st := data.SharedHeadState{
			Number:    int64(sh.h.number),
			Hash:      sh.h.hashHex,
			RawHeader: raw,
			SentAt:    sent.UnixNano(),
			RecvAt:    recv.UnixNano(),
			Leader:    primaryLeader,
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
	if e.shadowHead != nil && !e.shadowHeadCfg.IsFollowerOnly() {
		raw := bytes.Clone(sh.h.raw)
		shadowLeaseTtl := e.shadowHeadLeaseTtl()
		shadowSnapTtl := min(max(60*time.Second, 3*shadowLeaseTtl), headMeshMaxClockDriftAge)
		hasPrimary := e.sharedHead != nil
		e.bg.Go(func() {
			ctx, cancel := context.WithTimeout(e.appCtx, e.headMeshOpTimeout())
			defer cancel()
			shadowAcquired, _ := e.shadowHead.TryAcquireLease(ctx, shadowLeaseTtl)
			var leaseUntil time.Time
			if shadowAcquired {
				leaseUntil = time.Now().Add(shadowLeaseTtl)
			}
			e.headMeshMu.Lock()
			e.shadowLeaseUntil = leaseUntil
			e.headMeshMu.Unlock()
			st := data.SharedHeadState{
				Number:    int64(sh.h.number),
				Hash:      sh.h.hashHex,
				RawHeader: raw,
				SentAt:    sent.UnixNano(),
				RecvAt:    recv.UnixNano(),
				Leader:    shadowAcquired || (hasPrimary && primaryLeader),
			}
			if err := e.shadowHead.Publish(ctx, st, shadowSnapTtl); err != nil {
				e.logger.Debug().Err(err).Int64("blockNumber", st.Number).Msg("failed to publish shadow head to peer mesh")
				return
			}
			e.emitHeadMeshEvent("shadow_published")
		})
	}
}

// tryHeadMeshFresh reports whether an already-received regional Head Mesh
// header satisfies a HeadNeedHash Ask within (pace, after) with zero Redis I/O.
func (e *EvmStatePoller) tryHeadMeshFresh(need common.HeadNeed, pace time.Duration, after, now time.Time) (time.Time, bool) {
	if need != common.HeadNeedHash {
		return time.Time{}, false
	}
	if e.shadowHead != nil {
		e.headMeshMu.RLock()
		shadowAt, shadowLeaseUntil := e.shadowHeadAt, e.shadowLeaseUntil
		e.headMeshMu.RUnlock()
		if !now.Before(shadowLeaseUntil) && !shadowAt.IsZero() && withinPace(shadowAt, after, now, pace) {
			e.emitHeadMeshEvent("shadow_follower_skip")
		}
	}
	if e.sharedHead == nil {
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

// finalizedMeshTrustRun is how many on-time finalized heads in a row the lease
// holder must publish before followers skip their own finalized polls.
const finalizedMeshTrustRun = 2

// finalizedMeshBudget computes how far apart a healthy finalized leader's
// publications may land: at least one full-poll interval (and debounce rounded
// up to full-poll ticks when debounce exceeds pollInt) plus FallbackAfter.
func (e *EvmStatePoller) finalizedMeshBudget(debounce time.Duration) time.Duration {
	pollInt := e.pollCadence()
	if cfg := e.upstream.Config(); cfg != nil && cfg.Evm != nil {
		pollInt = max(pollInt, cfg.Evm.StatePollerInterval.Duration())
	}
	pace := max(debounce, pollInt)
	if pollInt > 0 && debounce > pollInt {
		if rem := debounce % pollInt; rem > 0 {
			pace = debounce + (pollInt - rem)
		}
	}
	return pace + e.headMeshFallbackAfter()
}

func (e *EvmStatePoller) onSharedFinalized(st data.SharedHeadState) {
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

	budget := e.finalizedMeshBudget(e.finalizedDebounce())
	e.headMeshMu.Lock()
	if st.Leader && sentAt.After(e.sharedFinLeaderAt) {
		if st.UpdatedBy != "" && st.UpdatedBy == e.sharedFinLeaderBy && sentAt.Sub(e.sharedFinLeaderAt) < budget {
			e.sharedFinLeaderRun++
		} else {
			e.sharedFinLeaderRun = 1
		}
		e.sharedFinLeaderBy, e.sharedFinLeaderAt = st.UpdatedBy, sentAt
	}
	if !e.sharedFinAt.IsZero() && sentAt.Before(e.sharedFinAt) {
		e.headMeshMu.Unlock()
		return
	}
	e.sharedFinAt = sentAt
	e.headMeshMu.Unlock()

	e.emitHeadMeshEvent("finalized_received")
	if e.headMeshCfg.IsEvmFinalizedObserveOnly() {
		return
	}

	if e.finalizedBlockShared != nil {
		e.bg.Go(func() {
			e.finalizedBlockShared.TryUpdate(e.appCtx, st.Number, sentAt)
		})
	} else if e.tracker != nil {
		e.tracker.SetFinalizedBlockNumber(e.upstream, st.Number)
	}
	if bound := e.pollSrc.Load(); bound != nil {
		bound.intake.PolledFinalized(e.upstream.Id(), sh)
	}
}

func (e *EvmStatePoller) publishSharedFinalized(sh SourceHeader, sent, recv time.Time) {
	if e.sharedFinalized == nil || e.headMeshCfg.IsFollowerOnly() || sh.h == nil || len(sh.h.raw) == 0 {
		return
	}
	e.headMeshMu.RLock()
	leader := time.Now().Before(e.finMeshLeaseUntil)
	e.headMeshMu.RUnlock()
	st := data.SharedHeadState{
		Number:    int64(sh.h.number),
		Hash:      sh.h.hashHex,
		RawHeader: bytes.Clone(sh.h.raw),
		SentAt:    sent.UnixNano(),
		RecvAt:    recv.UnixNano(),
		Leader:    leader,
	}
	ttl := max(3*e.finalizedDebounce(), e.headMeshSnapshotTtl())
	if ttl > headMeshMaxClockDriftAge {
		ttl = headMeshMaxClockDriftAge
	}
	e.bg.Go(func() {
		ctx, cancel := context.WithTimeout(e.appCtx, e.headMeshOpTimeout())
		defer cancel()
		if err := e.sharedFinalized.Publish(ctx, st, ttl); err != nil {
			e.logger.Debug().Err(err).Int64("finalizedBlock", st.Number).Msg("failed to publish shared finalized head to mesh")
			return
		}
		e.emitHeadMeshEvent("finalized_published")
	})
}

// tryFinalizedMeshFresh performs a pure in-memory check (zero lease/network
// I/O) for active followers with a trusted fresh leader.
func (e *EvmStatePoller) tryFinalizedMeshFresh(debounce time.Duration) bool {
	if e.sharedFinalized == nil || e.headMeshCfg.IsEvmFinalizedObserveOnly() {
		return false
	}
	now := time.Now()
	budget := e.finalizedMeshBudget(debounce)
	e.headMeshMu.RLock()
	leaderAt, run, leaseUntil := e.sharedFinLeaderAt, e.sharedFinLeaderRun, e.finMeshLeaseUntil
	e.headMeshMu.RUnlock()
	if !now.Before(leaseUntil) && run >= finalizedMeshTrustRun && now.Sub(leaderAt) < budget {
		e.emitHeadMeshEvent("finalized_follower_skip")
		return true
	}
	return false
}

// tryFinalizedMeshSkip coordinates single-leader finalized polling over the
// mesh (direct P2P or Redis). Runs off the foreground path inside the async
// refresh worker so slow broker leases never delay callers past UpdateMaxWait.
func (e *EvmStatePoller) tryFinalizedMeshSkip(ctx context.Context, debounce time.Duration) bool {
	if e.sharedFinalized == nil {
		return false
	}
	now := time.Now()
	ttl := max(2*debounce, e.headMeshLeaseTtl())
	if ttl > headMeshMaxLeaseTtl {
		ttl = headMeshMaxLeaseTtl
	}
	if !e.headMeshCfg.IsFollowerOnly() {
		leaseCtx, cancel := context.WithTimeout(ctx, e.headMeshOpTimeout())
		acquired, err := e.sharedFinalized.TryAcquireLease(leaseCtx, ttl)
		cancel()
		if err != nil {
			e.emitHeadMeshEvent("finalized_lease_error_fallback")
			return false
		}
		var leaseUntil time.Time
		if acquired {
			leaseUntil = time.Now().Add(ttl)
		}
		e.headMeshMu.Lock()
		e.finMeshLeaseUntil = leaseUntil
		e.headMeshMu.Unlock()
		if acquired {
			return false
		}
	}

	budget := e.finalizedMeshBudget(debounce)
	e.headMeshMu.RLock()
	leaderAt, run, leaseUntil := e.sharedFinLeaderAt, e.sharedFinLeaderRun, e.finMeshLeaseUntil
	e.headMeshMu.RUnlock()
	if !now.Before(leaseUntil) && run >= finalizedMeshTrustRun && now.Sub(leaderAt) < budget {
		if e.headMeshCfg.IsEvmFinalizedObserveOnly() {
			e.emitHeadMeshEvent("finalized_shadow_follower_skip")
			return false
		}
		e.emitHeadMeshEvent("finalized_follower_skip")
		return true
	}
	e.emitHeadMeshEvent("finalized_stale_fallback")
	return false
}
