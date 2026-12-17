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

// headMeshBasePace is the upstream's configured periodic poll interval (and any
// network headClockMinInterval floor), never below the cadence (without the
// extra +min(bt, pace) clock-turn slack).
func (e *EvmStatePoller) headMeshBasePace() time.Duration {
	pace := e.pollCadence()
	if cfg := e.upstream.Config(); cfg != nil && cfg.Evm != nil {
		pace = max(pace, cfg.Evm.StatePollerInterval.Duration())
	}
	pace = max(pace, e.headClockMinInterval())
	return pace
}

// headMeshPace is how far apart the leader's fetches of the upstream lie at
// most: its poll interval (and any network headClockMinInterval floor), never
// below the cadence, and the block a clock turn may land after it (latestPace).
func (e *EvmStatePoller) headMeshPace() time.Duration {
	pace := e.headMeshBasePace()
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

// headMeshLeaseRank queries local deterministic HRW ranking for shv without
// holding e.headMeshMu so e.headMeshMu and DirectTransport.peersMu never nest.
func headMeshLeaseRank(shv data.SharedHeadVariable) (rank int, active bool) {
	if checker, ok := shv.(data.StatelessHeadLeaseChecker); ok {
		return checker.HeadLeaseRank()
	}
	return -1, false
}

// headMeshPeerRank queries peerID's local deterministic HRW rank for shv
// without holding e.headMeshMu.
func headMeshPeerRank(shv data.SharedHeadVariable, peerID string) int {
	if checker, ok := shv.(data.StatelessHeadLeaseChecker); ok {
		return checker.PeerLeaseRank(peerID)
	}
	return -1
}

// isHeadMeshLeaderState reports whether this pod currently leads Head Mesh
// polling based on pre-fetched HRW rank and lock-protected lease/backup state.
func isHeadMeshLeaderState(followerOnly bool, now time.Time, rank int, stateless bool, leaseUntil, backupUntil time.Time, backupRank int) bool {
	if followerOnly {
		return false
	}
	if stateless {
		if rank == 0 {
			return true
		}
		return rank > 0 && backupRank == rank && now.Before(backupUntil)
	}
	return now.Before(leaseUntil)
}

func (e *EvmStatePoller) shadowHeadFollows(now time.Time, maxAge time.Duration) (time.Time, bool) {
	rank, stateless := headMeshLeaseRank(e.shadowHead)
	e.headMeshMu.RLock()
	leaderAt, run, leaseUntil := e.shadowLeaderAt, e.shadowLeaderRun, e.shadowLeaseUntil
	e.headMeshMu.RUnlock()
	if isHeadMeshLeaderState(e.shadowHeadCfg.IsFollowerOnly(), now, rank, stateless, leaseUntil, time.Time{}, 0) {
		return time.Time{}, false
	}
	return leaderAt, run >= headMeshTrustRun && now.Sub(leaderAt) < maxAge
}

func (e *EvmStatePoller) headMeshFollowsWithRank(now time.Time, maxAge time.Duration, rank int, stateless bool) (time.Time, bool) {
	e.headMeshMu.RLock()
	leaderAt, run, leaseUntil := e.sharedLeaderAt, e.sharedLeaderRun, e.headMeshLeaseUntil
	backupUntil, backupRank := e.headMeshBackupUntil, e.headMeshBackupRank
	e.headMeshMu.RUnlock()
	if isHeadMeshLeaderState(e.headMeshCfg.IsFollowerOnly(), now, rank, stateless, leaseUntil, backupUntil, backupRank) {
		return time.Time{}, false
	}
	return leaderAt, run >= headMeshTrustRun && now.Sub(leaderAt) < maxAge
}

// headMeshFollows returns the trusted leader's newest head send time, and
// whether this pod follows the regional leader at now: it is not the active
// leader itself, the leader published headMeshTrustRun heads on time in a row,
// and its last is younger than maxAge. A leader never follows: the heads it
// hears are other pods' fallback fetches, not a leader's.
func (e *EvmStatePoller) headMeshFollows(now time.Time, maxAge time.Duration) (time.Time, bool) {
	rank, stateless := headMeshLeaseRank(e.sharedHead)
	return e.headMeshFollowsWithRank(now, maxAge, rank, stateless)
}

// HeadMeshLeaderAt returns the send time of the trusted regional Head Mesh
// leader's newest head when this pod actively follows it (not observe-only,
// not holding the lease or active HRW leader, and trusted for at least
// headMeshTrustRun consecutive on-time heads). Returns zero otherwise.
func (e *EvmStatePoller) HeadMeshLeaderAt() time.Time {
	if e.IsObjectNull() || e.sharedHead == nil || e.headMeshCfg.IsObserveOnly() {
		return time.Time{}
	}
	now := time.Now()
	rank, stateless := headMeshLeaseRank(e.sharedHead)
	e.headMeshMu.RLock()
	leaderAt, run, leaseUntil := e.sharedLeaderAt, e.sharedLeaderRun, e.headMeshLeaseUntil
	backupUntil, backupRank := e.headMeshBackupUntil, e.headMeshBackupRank
	e.headMeshMu.RUnlock()
	if isHeadMeshLeaderState(e.headMeshCfg.IsFollowerOnly(), now, rank, stateless, leaseUntil, backupUntil, backupRank) {
		return time.Time{}
	}
	if run < headMeshTrustRun {
		return time.Time{}
	}
	return leaderAt
}

// HeadMeshCovers reports whether the regional leader covers this upstream at
// at without emitting telemetry side effects.
func (e *EvmStatePoller) HeadMeshCovers(at time.Time) bool {
	if e.IsObjectNull() || e.sharedHead == nil || e.headMeshCfg.IsObserveOnly() {
		return false
	}
	_, ok := e.headMeshFollows(at, e.headMeshBudget(e.headMeshPace()))
	return ok
}

// HeadMeshSkipClockTurn reports whether the regional leader takes this
// upstream's block clock turn at at (dueTurns), recording shadow_clock_skip
// when an observe-only or side-by-side shadow Head Mesh would skip the turn.
func (e *EvmStatePoller) HeadMeshSkipClockTurn(at time.Time) bool {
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

// clearHeadMeshBackup releases active HRW backup leadership after a failed
// upstream fetch so a failing backup pod yields and can follow a healthy peer.
func (e *EvmStatePoller) clearHeadMeshBackup() {
	if e.sharedHead == nil {
		return
	}
	e.headMeshMu.Lock()
	e.headMeshBackupUntil = time.Time{}
	e.headMeshBackupRank = 0
	e.headMeshMu.Unlock()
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

	trustBudget := e.headMeshBudget(e.headMeshPace())
	ignoreBudget := e.headMeshBudget(e.headMeshBasePace())
	var (
		stateless  bool
		senderRank = -1
		curRank    = -1
		rankedBy   string
	)
	if st.Leader {
		_, stateless = headMeshLeaseRank(e.sharedHead)
		if stateless {
			senderRank = headMeshPeerRank(e.sharedHead, st.UpdatedBy)
		}
	}
	e.headMeshMu.Lock()
	if st.Leader && stateless {
		for e.sharedLeaderBy != "" && e.sharedLeaderBy != st.UpdatedBy && e.sharedLeaderBy != rankedBy {
			curBy := e.sharedLeaderBy
			e.headMeshMu.Unlock()
			curRank = headMeshPeerRank(e.sharedHead, curBy)
			rankedBy = curBy
			e.headMeshMu.Lock()
		}
	}
	// Only the lease holder's on-time heads build trust. Another pod's
	// fallback head is shared as data but leaves the count alone: with 3+
	// pods, letting it reset the count made every follower fall back. The
	// count comes before the newest-head check: a fallback fetch sent after
	// the leader's can still land first.
	if st.Leader {
		if stateless && e.headMeshBackupRank > 0 && senderRank >= 0 && senderRank < e.headMeshBackupRank {
			e.headMeshBackupUntil = time.Time{}
			e.headMeshBackupRank = 0
		}
		if sentAt.After(e.sharedLeaderAt) {
			ignoreLeader := stateless &&
				e.sharedLeaderBy != "" &&
				st.UpdatedBy != e.sharedLeaderBy &&
				!e.sharedLeaderRecvAt.IsZero() &&
				recvAt.Sub(e.sharedLeaderRecvAt) < ignoreBudget &&
				curRank >= 0 &&
				(senderRank < 0 || senderRank > curRank)
			if !ignoreLeader {
				if st.UpdatedBy != "" && st.UpdatedBy == e.sharedLeaderBy && sentAt.Sub(e.sharedLeaderAt) < trustBudget {
					e.sharedLeaderRun++
				} else {
					e.sharedLeaderRun = 1
				}
				e.sharedLeaderBy, e.sharedLeaderAt, e.sharedLeaderRecvAt = st.UpdatedBy, sentAt, recvAt
				e.headMeshSilenceSince = time.Time{}
			}
		}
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
		now := time.Now()
		rank, stateless := headMeshLeaseRank(e.sharedHead)
		var (
			renewLease     bool
			leaseTtl       time.Duration
			prevLeaseUntil time.Time
		)
		if stateless {
			if rank == 0 {
				primaryLeader = true
			} else if rank > 0 {
				leaseTtl = e.headMeshLeaseTtl()
				e.headMeshMu.RLock()
				backupActive := e.headMeshBackupRank == rank && now.Before(e.headMeshBackupUntil)
				e.headMeshMu.RUnlock()
				if backupActive {
					// Extend active backup leadership only after a verified
					// successful upstream fetch, re-checking under Lock so a
					// concurrent higher-rank yield in onSharedHead is preserved.
					e.headMeshMu.Lock()
					if e.headMeshBackupRank == rank && now.Before(e.headMeshBackupUntil) {
						e.headMeshBackupUntil = now.Add(leaseTtl)
						primaryLeader = true
					}
					e.headMeshMu.Unlock()
				}
			}
		} else {
			leaseTtl = e.headMeshLeaseTtl()
			e.headMeshMu.RLock()
			prevLeaseUntil = e.headMeshLeaseUntil
			e.headMeshMu.RUnlock()
			primaryLeader = now.Before(prevLeaseUntil)
			if primaryLeader && prevLeaseUntil.Sub(now) < leaseTtl/2 {
				renewLease = e.headMeshRenewing.CompareAndSwap(false, true)
			}
		}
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
		if !e.bg.Go(func() {
			if renewLease {
				defer e.headMeshRenewing.Store(false)
				leaseCtx, leaseCancel := context.WithTimeout(e.appCtx, e.headMeshOpTimeout())
				acquired, err := e.sharedHead.TryAcquireLease(leaseCtx, leaseTtl)
				leaseCancel()
				if err == nil {
					var newUntil time.Time
					if acquired {
						newUntil = time.Now().Add(leaseTtl)
					}
					e.headMeshMu.Lock()
					if acquired {
						if newUntil.After(e.headMeshLeaseUntil) {
							e.headMeshLeaseUntil = newUntil
						}
					} else if !e.headMeshLeaseUntil.After(prevLeaseUntil) {
						e.headMeshLeaseUntil = time.Time{}
					}
					e.headMeshMu.Unlock()
					st.Leader = acquired
				}
			}
			pubCtx, pubCancel := context.WithTimeout(e.appCtx, e.headMeshOpTimeout())
			defer pubCancel()
			if err := e.sharedHead.Publish(pubCtx, st, ttl); err != nil {
				e.logger.Debug().Err(err).Int64("blockNumber", st.Number).Msg("failed to publish shared head to mesh")
				return
			}
			e.emitHeadMeshEvent("published")
		}) && renewLease {
			e.headMeshRenewing.Store(false)
		}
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
// leader header satisfies a HeadNeedHash Ask within (pace, after) with zero Redis I/O.
func (e *EvmStatePoller) tryHeadMeshFresh(need common.HeadNeed, pace time.Duration, after, now time.Time) (time.Time, bool) {
	if need != common.HeadNeedHash {
		return time.Time{}, false
	}
	if e.shadowHead != nil {
		shadowRank, shadowStateless := headMeshLeaseRank(e.shadowHead)
		e.headMeshMu.RLock()
		shadowLeaderAt, shadowLeaseUntil := e.shadowLeaderAt, e.shadowLeaseUntil
		e.headMeshMu.RUnlock()
		shadowLeader := isHeadMeshLeaderState(e.shadowHeadCfg.IsFollowerOnly(), now, shadowRank, shadowStateless, shadowLeaseUntil, time.Time{}, 0)
		if !shadowLeader && !shadowLeaderAt.IsZero() && withinPace(shadowLeaderAt, after, now, pace) {
			e.emitHeadMeshEvent("shadow_follower_skip")
		}
	}
	if e.sharedHead == nil {
		return time.Time{}, false
	}
	rank, stateless := headMeshLeaseRank(e.sharedHead)
	if !e.headMeshCfg.IsFollowerOnly() && stateless && rank == 0 {
		return time.Time{}, false
	}
	e.headMeshMu.RLock()
	leaderAt, leaseUntil := e.sharedLeaderAt, e.headMeshLeaseUntil
	backupUntil, backupRank := e.headMeshBackupUntil, e.headMeshBackupRank
	e.headMeshMu.RUnlock()
	// A leader (lease holder, stateless HRW primary, or active backup) never
	// follows: the heads it hears are other pods' fallback or settle fetches.
	if isHeadMeshLeaderState(e.headMeshCfg.IsFollowerOnly(), now, rank, stateless, leaseUntil, backupUntil, backupRank) {
		return time.Time{}, false
	}
	if !leaderAt.IsZero() && withinPace(leaderAt, after, now, pace) {
		if e.headMeshCfg.IsObserveOnly() {
			e.emitHeadMeshEvent("shadow_follower_skip")
			return time.Time{}, false
		}
		e.emitHeadMeshEvent("follower_skip")
		return leaderAt, true
	}
	return time.Time{}, false
}

// tryHeadMeshLease meets an AskPoll/AskClock at pace that would start an
// upstream fetch: (at, true) skips the fetch for the shared head sent at
// at; false fetches locally, as the lease's leader, on a lease error, or
// unless the pod follows the leader (headMeshFollows) within the pace.
func (e *EvmStatePoller) tryHeadMeshLease(ctx context.Context, pace time.Duration) (time.Time, bool) {
	now := time.Now()
	rank, stateless := headMeshLeaseRank(e.sharedHead)
	if stateless {
		if !e.headMeshCfg.IsFollowerOnly() && rank == 0 {
			e.headMeshMu.Lock()
			e.headMeshBackupUntil = time.Time{}
			e.headMeshBackupRank = 0
			e.headMeshMu.Unlock()
			return time.Time{}, false
		}
		if at, ok := e.headMeshFollowsWithRank(now, e.headMeshBudget(pace), rank, true); ok {
			if e.headMeshCfg.IsObserveOnly() {
				e.emitHeadMeshEvent("shadow_follower_skip")
				return time.Time{}, false
			}
			e.emitHeadMeshEvent("follower_skip")
			return at, true
		}
		if !e.headMeshCfg.IsFollowerOnly() && !e.headMeshCfg.IsObserveOnly() && rank > 0 {
			promoBudget := e.headMeshBudget(max(pace, e.headMeshBasePace()))
			fb := e.headMeshFallbackAfter()
			ttl := e.headMeshLeaseTtl()
			activeBackup := false
			promoted := false
			e.headMeshMu.Lock()
			if e.headMeshBackupRank == rank && now.Before(e.headMeshBackupUntil) {
				// Fetch locally as active backup leader without pre-extending
				// headMeshBackupUntil (publishSharedHead extends on success;
				// fetchLatest clears on failure).
				activeBackup = true
			} else {
				if e.headMeshBackupRank != 0 && e.headMeshBackupRank != rank {
					e.headMeshBackupUntil = time.Time{}
					e.headMeshBackupRank = 0
				}
				threshold := promoBudget + time.Duration(rank-1)*fb
				if e.sharedLeaderAt.IsZero() {
					if e.headMeshSilenceSince.IsZero() || (!e.headMeshLastAskAt.IsZero() && now.Sub(e.headMeshLastAskAt) > promoBudget) {
						e.headMeshSilenceSince = now
					}
					e.headMeshLastAskAt = now
					promoted = now.Sub(e.headMeshSilenceSince) >= threshold
				} else {
					e.headMeshLastAskAt = now
					promoted = now.Sub(e.sharedLeaderAt) >= threshold
				}
				if promoted {
					e.headMeshBackupUntil = now.Add(ttl)
					e.headMeshBackupRank = rank
				}
			}
			e.headMeshMu.Unlock()
			if activeBackup {
				return time.Time{}, false
			}
			if promoted {
				e.emitHeadMeshEvent("backup_leader_promoted")
				return time.Time{}, false
			}
		}
		e.emitHeadMeshEvent("stale_fallback")
		return time.Time{}, false
	}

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
	if at, ok := e.headMeshFollowsWithRank(time.Now(), e.headMeshBudget(pace), -1, false); ok {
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
