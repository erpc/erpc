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
	e.headMeshStartedAt = time.Now()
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

func (e *EvmStatePoller) headMeshLeaseTtl(pace time.Duration) time.Duration {
	ttl := 15 * time.Second
	if e.headMeshCfg != nil && e.headMeshCfg.LeaseTtl.Duration() > 0 {
		ttl = e.headMeshCfg.LeaseTtl.Duration()
	}
	if scaled := 2 * pace; scaled > ttl {
		ttl = min(scaled, headMeshMaxLeaseTtl)
	}
	return ttl
}

func (e *EvmStatePoller) headMeshSnapshotTtl() time.Duration {
	ttl := 60 * time.Second
	pace := e.pollCadence()
	if cfg := e.upstream.Config(); cfg != nil && cfg.Evm != nil {
		if iv := cfg.Evm.StatePollerInterval.Duration(); iv > pace {
			pace = iv
		}
	}
	if lease := e.headMeshLeaseTtl(pace); 3*lease > ttl {
		ttl = min(3*lease, headMeshMaxClockDriftAge)
	}
	return ttl
}

func (e *EvmStatePoller) headMeshFallbackBudget(pace time.Duration) time.Duration {
	fb := 2 * time.Second
	if e.headMeshCfg != nil && e.headMeshCfg.FallbackAfter.Duration() > 0 {
		fb = e.headMeshCfg.FallbackAfter.Duration()
	}
	if pace > 0 {
		return pace + fb
	}
	return fb
}

func (e *EvmStatePoller) emitHeadMeshEvent(event string) {
	telemetry.CounterHandle(telemetry.MetricHeadMeshEventsTotal, e.projectId, e.netLabel(), event).Inc()
}

func (e *EvmStatePoller) latestSharedHeader() common.EvmHeader {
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

	e.headMeshMu.Lock()
	if !e.sharedHeadAt.IsZero() && sentAt.Before(e.sharedHeadAt) {
		e.headMeshMu.Unlock()
		return
	}
	e.sharedHeadHeader = sh
	e.sharedHeadAt = sentAt
	e.sharedHeadRecvAt = recvAt
	e.headMeshMu.Unlock()

	e.emitHeadMeshEvent("received")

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

func (e *EvmStatePoller) publishSharedHead(sh SourceHeader, sent, recv time.Time) {
	if e.sharedHead == nil || e.headMeshCfg.IsFollowerOnly() || sh.h == nil || len(sh.h.raw) == 0 {
		return
	}
	raw := bytes.Clone(sh.h.raw)
	st := data.SharedHeadState{
		Number:    int64(sh.h.number),
		Hash:      sh.h.hashHex,
		RawHeader: raw,
		SentAt:    sent.UnixNano(),
		RecvAt:    recv.UnixNano(),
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

// tryHeadMeshAnswer reports whether the Regional Redis Head Mesh satisfies an
// Ask without sending an upstream HTTP request. Fork checks (HeadNeedFork) and
// dispute settlements (AskSettle) always bypass the mesh and poll locally.
func (e *EvmStatePoller) tryHeadMeshAnswer(ctx context.Context, need common.HeadNeed, pace time.Duration, after time.Time, reason common.AskReason) (time.Time, bool) {
	if e.sharedHead == nil || need == common.HeadNeedFork {
		return time.Time{}, false
	}

	e.headMeshMu.RLock()
	sharedAt := e.sharedHeadAt
	sharedRecv := e.sharedHeadRecvAt
	e.headMeshMu.RUnlock()

	now := time.Now()
	if need == common.HeadNeedHash && !sharedAt.IsZero() && withinPace(sharedAt, after, now, pace) {
		e.emitHeadMeshEvent("follower_skip")
		return sharedAt, true
	}

	// Only periodic polls and block-clock turns defer to the regional leader
	// lease; refusal/settle/fork asks always verify directly when stale.
	if reason != common.AskPoll && reason != common.AskClock {
		return time.Time{}, false
	}

	budget := e.headMeshFallbackBudget(pace)
	peerFresh := !sharedRecv.IsZero() && now.Sub(sharedRecv) < budget

	if e.headMeshCfg.IsFollowerOnly() {
		if peerFresh {
			e.emitHeadMeshEvent("follower_skip")
			return sharedAt, true
		}
		e.emitHeadMeshEvent("stale_fallback")
		return time.Time{}, false
	}

	leaseCtx, cancel := context.WithTimeout(ctx, e.headMeshOpTimeout())
	defer cancel()
	acquired, err := e.sharedHead.TryAcquireLease(leaseCtx, e.headMeshLeaseTtl(pace))
	if err != nil {
		e.logger.Debug().Err(err).Msg("head mesh lease check failed; falling back to local poll")
		e.emitHeadMeshEvent("lease_error_fallback")
		return time.Time{}, false
	}
	if acquired {
		return time.Time{}, false
	}

	if peerFresh {
		e.emitHeadMeshEvent("follower_skip")
		return sharedAt, true
	}
	// Brief startup grace window while a healthy leader finishes its first poll.
	if sharedRecv.IsZero() && now.Sub(e.headMeshStartedAt) < e.headMeshCfg.FallbackAfter.Duration() {
		e.emitHeadMeshEvent("follower_skip")
		return now, true
	}
	e.emitHeadMeshEvent("stale_fallback")
	return time.Time{}, false
}
