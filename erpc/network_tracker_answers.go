package erpc

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/erpc/erpc/architecture/evm"
	"github.com/erpc/erpc/architecture/evm/logfilter"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/mesh"
	"github.com/erpc/erpc/telemetry"
	"github.com/erpc/erpc/util"
	"github.com/rs/zerolog"
)

// trackerShadowLogSem bounds concurrent off-path eth_getLogs shadow probes
// when no ReceiptMeshHub semaphore is attached (e.g. local-only shadow).
var trackerShadowLogSem = make(chan struct{}, 16)

func (n *Network) tryAcquireLogShadowSlot() (release func(), ok bool) {
	if n.receiptHub != nil {
		if !n.receiptHub.TryAcquireShadowSlot() {
			return nil, false
		}
		hub := n.receiptHub
		return hub.ReleaseShadowSlot, true
	}
	select {
	case trackerShadowLogSem <- struct{}{}:
		return func() { <-trackerShadowLogSem }, true
	default:
		return nil, false
	}
}

// AttachPeerMesh binds the optional peer mesh, config, and shared hubs
// onto this network and its chain tracker.
func (n *Network) AttachPeerMesh(m *mesh.Mesh, cfg *common.MeshConfig, receiptHub *evm.ReceiptMeshHub, demandHub *DemandMeshHub, healthHub *HealthMeshHub) {
	if n == nil {
		return
	}
	n.peerMesh = m
	n.meshCfg = cfg
	n.receiptHub = receiptHub
	n.demandHub = demandHub
	n.healthHub = healthHub
	if n.chainTracker != nil {
		n.chainTracker.SetServeHeldAnswers(n.servesTrackerHeldAnswers())
		if receiptHub != nil {
			receiptHub.RegisterTracker(n.projectId, n.networkId, n.chainTracker)
		}
	}
	if demandHub != nil {
		demandHub.RegisterNetwork(n)
	}
	if healthHub != nil {
		healthHub.RegisterNetwork(n)
	}
}

func (n *Network) servesTrackerHeldAnswers() bool {
	if n.meshCfg == nil || !n.meshCfg.IsEnabled() {
		return false
	}
	if n.meshCfg.Pipelines != nil && n.meshCfg.Pipelines.ChainTracker != nil {
		ct := n.meshCfg.Pipelines.ChainTracker
		return ct.IsEnabled() && ct.ServesHeldAnswers()
	}
	return true
}

func (n *Network) isTrackerHeldAnswersObserveOnly() bool {
	return n.meshCfg != nil && n.meshCfg.Pipelines != nil && n.meshCfg.Pipelines.ChainTracker.IsObserveOnly()
}

func (n *Network) allowsPeerReceiptsPull() bool {
	return n.receiptHub != nil &&
		(n.meshCfg == nil || n.meshCfg.Pipelines == nil || n.meshCfg.Pipelines.ChainTracker.IsEnabled())
}

// tryTrackerHeldAnswer attempts to answer eth_getHeaderByNumber,
// eth_getHeaderByHash, eth_getBlockReceipts, and eth_getTransactionReceipt
// from locally held ChainTracker memory, and tip-window eth_getLogs from local
// memory or a bounded <=5ms verified peer mesh pull before hitting external
// caches or upstreams.
//
// Guards:
//   - Skips if SkipCacheRead directive is set (caller asked for fresh upstream).
//   - Skips internal tracker/prober requests (UpstreamPolicies != Configured).
//   - Skips requests governed by a consensus failsafe policy.
//   - For a non-empty use-upstream selector, uses a tracker ONLY when a
//     dedicated partition lane exists for that selection; otherwise falls through.
func (n *Network) tryTrackerHeldAnswer(
	ctx context.Context,
	lg *zerolog.Logger,
	req *common.NormalizedRequest,
	method string,
) (*common.NormalizedResponse, bool) {
	if n.cfg == nil || n.cfg.Architecture != common.ArchitectureEvm || !n.servesTrackerHeldAnswers() {
		return nil, false
	}
	if req.ShouldSkipCacheRead("") || req.UpstreamPolicies() != common.UpstreamPoliciesConfigured {
		return nil, false
	}
	m := strings.ToLower(method)
	if m != "eth_getblockreceipts" && m != "eth_gettransactionreceipt" && m != "eth_getlogs" &&
		m != "eth_getheaderbynumber" && m != "eth_getheaderbyhash" {
		return nil, false
	}

	if fe := n.getFailsafeExecutor(ctx, req); fe != nil && fe.runsConsensus(req) {
		return nil, false
	}

	sel := ""
	if d := req.Directives(); d != nil {
		sel = strings.TrimSpace(d.UseUpstream)
	}
	var t *evm.ChainTracker
	if sel == "" {
		t = n.chainTracker
	} else if l := n.laneFor(sel); l != nil && l.key != "" {
		t = n.trackerOf(l)
	}
	if t == nil {
		return nil, false
	}

	jrq, err := req.JsonRpcRequest(ctx)
	if err != nil || jrq == nil {
		return nil, false
	}
	jrq.RLockWithTrace(ctx)
	params := append([]any(nil), jrq.Params...)
	jrq.RUnlock()
	if len(params) != 1 {
		return nil, false
	}

	allowPeer := sel == "" && n.allowsPeerReceiptsPull()

	var raw json.RawMessage
	var source string
	var hit bool

	switch m {
	case "eth_getheaderbynumber":
		ref, byHash, requireCanonical := extractHeaderByNumberRef(params[0])
		if ref != "" {
			if n.isTrackerHeldAnswersObserveOnly() {
				if t.HasHeldHeader(ref, byHash, requireCanonical) {
					telemetry.CounterHandle(telemetry.MetricTrackerHeldAnswerTotal, n.projectId, n.Label(), m, "shadow_local").Inc()
					lg.Debug().Str("method", m).Str("source", "shadow_local").Msg("shadow hit in chain tracker memory (observeOnly)")
				}
				return nil, false
			}
			raw, source, hit = t.HeldHeader(ref, byHash, requireCanonical)
		}
	case "eth_getheaderbyhash":
		if blockHash, ok := params[0].(string); ok && logfilter.IsHexBytes(blockHash, 32) {
			if n.isTrackerHeldAnswersObserveOnly() {
				if t.HasHeldHeader(blockHash, true, false) {
					telemetry.CounterHandle(telemetry.MetricTrackerHeldAnswerTotal, n.projectId, n.Label(), m, "shadow_local").Inc()
					lg.Debug().Str("method", m).Str("source", "shadow_local").Msg("shadow hit in chain tracker memory (observeOnly)")
				}
				return nil, false
			}
			raw, source, hit = t.HeldHeader(blockHash, true, false)
		}
	case "eth_getblockreceipts":
		ref, requireCanonical := extractBlockReceiptsRef(params[0])
		if ref != "" {
			raw, source, hit = t.HeldBlockReceipts(ctx, ref, requireCanonical)
		}
	case "eth_gettransactionreceipt":
		if txHash, ok := params[0].(string); ok && logfilter.IsHexBytes(txHash, 32) {
			if n.isTrackerHeldAnswersObserveOnly() {
				if t.HasHeldTxReceipt(txHash) {
					telemetry.CounterHandle(telemetry.MetricTrackerHeldAnswerTotal, n.projectId, n.Label(), m, "shadow_local").Inc()
					lg.Debug().Str("method", m).Str("source", "shadow_local").Msg("shadow hit in chain tracker memory (observeOnly)")
				}
				return nil, false
			}
			if raw, hit = t.HeldTxReceipt(txHash); hit {
				source = "local"
			}
		}
	case "eth_getlogs":
		if f := logfilter.ParseStrict(params); f != nil {
			if n.isTrackerHeldAnswersObserveOnly() {
				// Run ALL observeOnly eth_getLogs shadow measurement (bloom,
				// local log scan, and verified peer pull) off the client
				// request path under a bounded concurrency cap with zero
				// response serialization, zero bloom-trust scheduling, and
				// zero ChainTracker state mutation.
				if t.CanPeerPullLogs(f) {
					if release, ok := n.tryAcquireLogShadowSlot(); ok {
						tracker := t
						filter := f
						projId := n.projectId
						netLbl := n.Label()
						canPeer := allowPeer
						baseCtx := n.appCtx
						if baseCtx == nil {
							baseCtx = context.Background()
						}
						budget := 5 * time.Millisecond
						if n.receiptHub != nil {
							if b := n.receiptHub.PullBudget(); b > 0 {
								budget = b
							}
						}
						go func() {
							defer release()
							pctx, cancel := context.WithTimeout(baseCtx, budget)
							defer cancel()
							if ssrc, shit := tracker.CheckHeldLogsShadow(pctx, filter, canPeer); shit {
								telemetry.CounterHandle(telemetry.MetricTrackerHeldAnswerTotal, projId, netLbl, m, "shadow_"+ssrc).Inc()
							}
						}()
					}
				}
				return nil, false
			}
			raw, source, hit = t.HeldLogs(ctx, f, allowPeer)
		}
	}

	if !hit || len(raw) == 0 {
		return nil, false
	}

	if n.isTrackerHeldAnswersObserveOnly() {
		shadowSource := "shadow_" + source
		telemetry.CounterHandle(telemetry.MetricTrackerHeldAnswerTotal, n.projectId, n.Label(), m, shadowSource).Inc()
		lg.Debug().Str("method", m).Str("source", shadowSource).Msg("shadow hit in chain tracker memory (observeOnly)")
		return nil, false
	}

	id := req.ID()
	if id == nil {
		id = util.RandomID()
	}
	idBytes, err := common.SonicCfg.Marshal(id)
	if err != nil {
		return nil, false
	}
	jrr, err := common.NewJsonRpcResponseFromBytes(idBytes, raw, nil)
	if err != nil {
		return nil, false
	}
	resp := common.NewNormalizedResponse().
		WithRequest(req).
		WithJsonRpcResponse(jrr).
		SetSource(common.SourceTracker)

	telemetry.CounterHandle(telemetry.MetricTrackerHeldAnswerTotal, n.projectId, n.Label(), m, source).Inc()
	lg.Debug().Str("method", m).Str("source", source).Msg("response served from chain tracker memory")
	return resp, true
}

func extractHeaderByNumberRef(p any) (ref string, byHash bool, requireCanonical bool) {
	switch v := p.(type) {
	case string:
		if logfilter.IsHexBytes(v, 32) {
			return v, true, false
		}
		if logfilter.IsHexQuantity(v) {
			return v, false, false
		}
		return "", false, false
	case map[string]any:
		for k := range v {
			switch k {
			case "blockHash", "blockNumber", "requireCanonical":
			default:
				return "", false, false
			}
		}
		var rc bool
		if rcVal, hasRC := v["requireCanonical"]; hasRC && rcVal != nil {
			b, ok := rcVal.(bool)
			if !ok {
				return "", false, false
			}
			rc = b
		}
		bhVal, hasHash := v["blockHash"]
		bnVal, hasNum := v["blockNumber"]
		hasHash = hasHash && bhVal != nil
		hasNum = hasNum && bnVal != nil
		if hasHash && hasNum {
			return "", false, false
		}
		if hasHash {
			bh, ok := bhVal.(string)
			if !ok || !logfilter.IsHexBytes(bh, 32) {
				return "", false, false
			}
			return bh, true, rc
		}
		if hasNum {
			bn, ok := bnVal.(string)
			if !ok || !logfilter.IsHexQuantity(bn) {
				return "", false, false
			}
			return bn, false, false
		}
	}
	return "", false, false
}

func extractBlockReceiptsRef(p any) (ref string, requireCanonical bool) {
	switch v := p.(type) {
	case string:
		if logfilter.IsHexBytes(v, 32) || logfilter.IsHexQuantity(v) {
			return v, false
		}
		return "", false
	case map[string]any:
		for k := range v {
			switch k {
			case "blockHash", "blockNumber", "requireCanonical":
			default:
				return "", false
			}
		}
		var rc bool
		if rcVal, hasRC := v["requireCanonical"]; hasRC && rcVal != nil {
			b, ok := rcVal.(bool)
			if !ok {
				return "", false
			}
			rc = b
		}
		bhVal, hasHash := v["blockHash"]
		bnVal, hasNum := v["blockNumber"]
		hasHash = hasHash && bhVal != nil
		hasNum = hasNum && bnVal != nil
		if hasHash && hasNum {
			// Contradictory object carrying both blockHash and blockNumber: fall through.
			return "", false
		}
		if hasHash {
			bh, ok := bhVal.(string)
			if !ok || !logfilter.IsHexBytes(bh, 32) {
				return "", false
			}
			return bh, rc
		}
		if hasNum {
			bn, ok := bnVal.(string)
			if !ok || !logfilter.IsHexQuantity(bn) {
				return "", false
			}
			return bn, rc
		}
	}
	return "", false
}
