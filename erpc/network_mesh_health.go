package erpc

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/health"
	"github.com/erpc/erpc/mesh"
	"github.com/erpc/erpc/mesh/transport"
	"github.com/erpc/erpc/telemetry"
)

const (
	healthHintsTopicName     = "health/hints"
	meshHintReasonPrefix     = "mesh-hint:"
	defaultHealthPubInt      = time.Second
	defaultHealthCordonTTL   = 30 * time.Second
	defaultHealthRangeTTL    = 5 * time.Minute
	defaultHealthQuorum      = 2
	healthPublishQueueSize   = 256
	healthPublishOpTimeout   = 200 * time.Millisecond
)

type healthHintBatch struct {
	ProjectId string               `json:"p"`
	Cordons   []cordonHintItem     `json:"c,omitempty"`
	Ranges    []rangeLimitHintItem `json:"r,omitempty"`
}

type cordonHintItem struct {
	UpstreamId   string             `json:"u"`
	UpstreamKey  string             `json:"uk,omitempty"`
	Method       string             `json:"m"`
	Class        common.CordonClass `json:"k"`
	Reason       string             `json:"rs,omitempty"`
	SetAtMs      int64              `json:"t"`
	ObservedAtMs int64              `json:"o,omitempty"`
	Version      uint64             `json:"v,omitempty"`
	Active       bool               `json:"a"`
}

type rangeLimitHintItem struct {
	NetworkId   string `json:"n"`
	UpstreamId  string `json:"u"`
	UpstreamKey string `json:"uk,omitempty"`
	MaxBlocks   int64  `json:"b"`
	RemainingMs int64  `json:"rm,omitempty"`
}

type cordonVoteKey struct {
	projectId  string
	upstreamId string
	method     string
	class      common.CordonClass
}

type cordonVote struct {
	expiresAt time.Time
	setAtMs   int64
}

type peerTransitionState struct {
	version   uint64
	active    bool
	expiresAt time.Time
}

type appliedHintCordon struct {
	tracker   *health.Tracker
	upstream  common.Upstream
	method    string
	class     common.CordonClass
	gen       uint64
	expiresAt time.Time
}

type pendingHintClear struct {
	app    appliedHintCordon
	reason string
}

// HealthMeshHub shares compact async upstream health signals (availability &
// punishment cordons, deterministic eth_getLogs max range caps) across regional
// peers with zero client hot-path latency.
//
// Publishing runs asynchronously over a bounded non-blocking queue so even
// brokered transports (e.g. Redis) never add I/O latency to request or cordon
// hooks.
//
// Anti-poisoning invariants:
//   - Only CordonClassAvailability and CordonClassPunishment are accepted on the wire.
//   - Hints carry and verify common.UniqueUpstreamKey (config hash without exposing secrets)
//     so peers using the same upstreamId for different endpoints never cross-contaminate.
//   - Per-sender monotonic transition versions prevent delayed active snapshots or delayed
//     retractions from reordering concurrent direct deliveries.
//   - Local fresh success always overrides peer cordon hints (compared against SetAtMs) and
//     immediately re-evaluates/clears already-applied mesh hints when quorum no longer holds.
//   - Cold instances (zero recent local traffic to an upstream) warm up on 1 peer hint.
//   - Warm instances require minPeerQuorum distinct agreeing peers before applying a hint.
//   - Peer-hint cordons carry "mesh-hint:" reasons, are never re-published (no loops),
//     and expire automatically after cordonTtl unless corroborated locally.
type HealthMeshHub struct {
	ctx             context.Context
	mesh            *mesh.Mesh
	topic           *mesh.Topic[healthHintBatch]
	pubCh           chan healthHintBatch
	publishInterval time.Duration
	cordonTtl       time.Duration
	rangeLimitTtl   time.Duration
	minPeerQuorum   int
	observeOnly     bool

	appliedCount atomic.Int64

	mu          sync.RWMutex
	projects    map[string]*PreparedProject
	networks    map[string]*Network
	votes       map[cordonVoteKey]map[string]cordonVote          // key -> sender -> vote
	peerSeq     map[cordonVoteKey]map[string]peerTransitionState // key -> sender -> bounded ordering state
	appliedHint map[cordonVoteKey]appliedHintCordon

	startOnce sync.Once
}

func NewHealthMeshHub(ctx context.Context, m *mesh.Mesh, cfg *common.MeshHealthHintsPipelineConfig) *HealthMeshHub {
	if m == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	pubInt := defaultHealthPubInt
	cordonTtl := defaultHealthCordonTTL
	rangeTtl := defaultHealthRangeTTL
	quorum := defaultHealthQuorum
	if cfg != nil {
		if cfg.PublishInterval.Duration() > 0 {
			pubInt = cfg.PublishInterval.Duration()
		}
		if cfg.CordonTtl.Duration() > 0 {
			cordonTtl = cfg.CordonTtl.Duration()
		}
		if cfg.RangeLimitTtl.Duration() > 0 {
			rangeTtl = cfg.RangeLimitTtl.Duration()
		}
		if cfg.MinPeerQuorum > 0 {
			quorum = cfg.MinPeerQuorum
		}
	}
	hub := &HealthMeshHub{
		ctx:             ctx,
		mesh:            m,
		topic:           mesh.NewTopic[healthHintBatch](m, healthHintsTopicName, transport.ScopeRegion),
		pubCh:           make(chan healthHintBatch, healthPublishQueueSize),
		publishInterval: pubInt,
		cordonTtl:       cordonTtl,
		rangeLimitTtl:   rangeTtl,
		minPeerQuorum:   quorum,
		observeOnly:     cfg.IsObserveOnly(),
		projects:        make(map[string]*PreparedProject),
		networks:        make(map[string]*Network),
		votes:           make(map[cordonVoteKey]map[string]cordonVote),
		peerSeq:         make(map[cordonVoteKey]map[string]peerTransitionState),
		appliedHint:     make(map[cordonVoteKey]appliedHintCordon),
	}

	hub.topic.Subscribe(func(sender, _ string, batch healthHintBatch) {
		hub.handleBatch(sender, batch)
	})
	hub.startLoop()
	return hub
}

func isAllowedMeshCordonClass(class common.CordonClass) bool {
	return class == common.CordonClassAvailability || class == common.CordonClassPunishment
}

func (h *HealthMeshHub) enqueuePublish(batch healthHintBatch) {
	if h == nil || batch.ProjectId == "" {
		return
	}
	select {
	case h.pubCh <- batch:
	default:
		// Best-effort drop when queue is saturated; never block request/cordon path.
		if len(batch.Cordons) > 0 {
			telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "cordon", "dropped_queue_full").Add(float64(len(batch.Cordons)))
		}
		if len(batch.Ranges) > 0 {
			telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "getlogs_range", "dropped_queue_full").Add(float64(len(batch.Ranges)))
		}
	}
}

func (h *HealthMeshHub) startLoop() {
	h.startOnce.Do(func() {
		go func() {
			for {
				select {
				case <-h.ctx.Done():
					return
				case batch := <-h.pubCh:
					pctx, cancel := context.WithTimeout(h.ctx, healthPublishOpTimeout)
					err := h.topic.Publish(pctx, batch.ProjectId, batch)
					cancel()
					outcome := "published"
					if err != nil {
						outcome = "publish_error"
					}
					if len(batch.Cordons) > 0 {
						telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "cordon", outcome).Add(float64(len(batch.Cordons)))
					}
					if len(batch.Ranges) > 0 {
						telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "getlogs_range", outcome).Add(float64(len(batch.Ranges)))
					}
				}
			}
		}()
		go func() {
			ticker := time.NewTicker(h.publishInterval)
			defer ticker.Stop()
			for {
				select {
				case <-h.ctx.Done():
					return
				case <-ticker.C:
					h.publishPeriodicSnapshots()
				}
			}
		}()
		// Drive hint expiry independently of publishInterval so a long snapshot
		// interval (e.g. 1h) cannot delay expiring a 30s cordon hint.
		sweepInt := min(h.cordonTtl/2, time.Second)
		if sweepInt < 25*time.Millisecond {
			sweepInt = 25 * time.Millisecond
		}
		go func() {
			ticker := time.NewTicker(sweepInt)
			defer ticker.Stop()
			for {
				select {
				case <-h.ctx.Done():
					return
				case <-ticker.C:
					h.sweepExpiredHints()
				}
			}
		}()
	})
}

func (h *HealthMeshHub) RegisterProject(pp *PreparedProject) {
	if h == nil || pp == nil || pp.Config == nil {
		return
	}
	projID := pp.Config.Id
	h.mu.Lock()
	h.projects[projID] = pp
	h.mu.Unlock()

	if pp.networksRegistry != nil && pp.networksRegistry.metricsTracker != nil {
		tr := pp.networksRegistry.metricsTracker
		tr.OnCordonChange(func(up common.Upstream, method string, class common.CordonClass, cordoned bool, reason string, setAtMs int64, seq uint64) {
			if up == nil {
				return
			}
			// Never broadcast operator/unknown classes or re-broadcast mesh hints (loop prevention).
			if !isAllowedMeshCordonClass(class) || strings.HasPrefix(reason, meshHintReasonPrefix) {
				return
			}
			uk := safeUpstreamKey(up)
			if uk == "" {
				return
			}
			nowMs := time.Now().UnixMilli()
			batch := healthHintBatch{
				ProjectId: projID,
				Cordons: []cordonHintItem{{
					UpstreamId:   up.Id(),
					UpstreamKey:  uk,
					Method:       method,
					Class:        class,
					Reason:       reason,
					SetAtMs:      setAtMs,
					ObservedAtMs: nowMs,
					Version:      seq,
					Active:       cordoned,
				}},
			}
			h.enqueuePublish(batch)
		})
		tr.OnLocalSuccess(func(upstreamId string, nowMs int64) {
			h.onLocalSuccess(projID, upstreamId, nowMs)
		})
	}
}

func (h *HealthMeshHub) RegisterNetwork(n *Network) {
	if h == nil || n == nil {
		return
	}
	h.mu.Lock()
	h.networks[n.projectId+"/"+n.networkId] = n
	h.mu.Unlock()
}

// PublishRangeLimit asynchronously broadcasts a deterministic locally learned
// eth_getLogs max range cap so peers skip wasted oversized probes immediately.
func (h *HealthMeshHub) PublishRangeLimit(projectId, networkId, upstreamId, upstreamKey string, maxBlocks int64, remaining time.Duration) {
	if h == nil || projectId == "" || networkId == "" || upstreamId == "" || maxBlocks <= 0 {
		return
	}
	if upstreamKey == "" {
		h.mu.RLock()
		nw := h.networks[projectId+"/"+networkId]
		h.mu.RUnlock()
		upstreamKey = safeUpstreamKey(findNetworkUpstream(nw, upstreamId))
	}
	if upstreamKey == "" {
		return
	}
	var remMs int64
	if remaining > 0 {
		remMs = remaining.Milliseconds()
	}
	batch := healthHintBatch{
		ProjectId: projectId,
		Ranges: []rangeLimitHintItem{{
			NetworkId:   networkId,
			UpstreamId:  upstreamId,
			UpstreamKey: upstreamKey,
			MaxBlocks:   maxBlocks,
			RemainingMs: remMs,
		}},
	}
	h.enqueuePublish(batch)
}

func (h *HealthMeshHub) publishPeriodicSnapshots() {
	now := time.Now()
	nowMs := now.UnixMilli()

	h.mu.RLock()
	projs := make([]*PreparedProject, 0, len(h.projects))
	for _, pp := range h.projects {
		projs = append(projs, pp)
	}
	netsByProj := make(map[string][]*Network)
	for _, nw := range h.networks {
		if nw != nil {
			netsByProj[nw.projectId] = append(netsByProj[nw.projectId], nw)
		}
	}
	h.mu.RUnlock()

	for _, pp := range projs {
		projID := pp.Config.Id
		var cordonItems []cordonHintItem
		if pp.networksRegistry != nil && pp.networksRegistry.metricsTracker != nil {
			active := pp.networksRegistry.metricsTracker.ActiveNonOperatorCordons()
			for _, a := range active {
				// Only publish locally proven availability/punishment cordons (never echo peer hints).
				if !isAllowedMeshCordonClass(a.Class) || strings.HasPrefix(a.Reason, meshHintReasonPrefix) || a.UpstreamKey == "" {
					continue
				}
				cordonItems = append(cordonItems, cordonHintItem{
					UpstreamId:   a.UpstreamId,
					UpstreamKey:  a.UpstreamKey,
					Method:       a.Method,
					Class:        a.Class,
					Reason:       a.Reason,
					SetAtMs:      a.SetAtMs,
					ObservedAtMs: nowMs,
					Version:      a.Seq,
					Active:       true,
				})
				if len(cordonItems) >= 32 {
					break
				}
			}
		}

		// Also replay unexpired locally learned eth_getLogs range caps (never echoing remote caps)
		// so late-joining cold peers warm up without wasted oversized range probes.
		var rangeItems []rangeLimitHintItem
		for _, nw := range netsByProj[projID] {
			for _, lim := range nw.localGetLogsRangeLimits(now) {
				uk := safeUpstreamKey(findNetworkUpstream(nw, lim.upstreamId))
				if uk == "" {
					continue
				}
				rangeItems = append(rangeItems, rangeLimitHintItem{
					NetworkId:   nw.networkId,
					UpstreamId:  lim.upstreamId,
					UpstreamKey: uk,
					MaxBlocks:   lim.maxBlocks,
					RemainingMs: lim.remaining.Milliseconds(),
				})
				if len(rangeItems) >= 64 {
					break
				}
			}
			if len(rangeItems) >= 64 {
				break
			}
		}

		if len(cordonItems) > 0 || len(rangeItems) > 0 {
			h.enqueuePublish(healthHintBatch{
				ProjectId: projID,
				Cordons:   cordonItems,
				Ranges:    rangeItems,
			})
		}
	}
}

func (h *HealthMeshHub) requiredQuorum(nowMs, lastOkMs int64) int {
	if lastOkMs == 0 || nowMs-lastOkMs > h.cordonTtl.Milliseconds() {
		return 1
	}
	return h.minPeerQuorum
}

func (h *HealthMeshHub) countValidVotesLocked(vk cordonVoteKey, now time.Time, lastOkMs int64) int {
	voters := h.votes[vk]
	if len(voters) == 0 {
		return 0
	}
	valid := 0
	for p, v := range voters {
		if now.After(v.expiresAt) {
			delete(voters, p)
			continue
		}
		if lastOkMs > 0 && (v.setAtMs == 0 || lastOkMs >= v.setAtMs) {
			continue
		}
		valid++
	}
	if len(voters) == 0 {
		delete(h.votes, vk)
	}
	return valid
}

func (h *HealthMeshHub) popAppliedIfInvalidLocked(vk cordonVoteKey, now time.Time, lastOkMs int64, reason string) *pendingHintClear {
	app, ok := h.appliedHint[vk]
	if !ok {
		return nil
	}
	if now.After(app.expiresAt) {
		delete(h.appliedHint, vk)
		h.appliedCount.Store(int64(len(h.appliedHint)))
		return &pendingHintClear{app: app, reason: meshHintReasonPrefix + "expired"}
	}
	if h.countValidVotesLocked(vk, now, lastOkMs) < h.requiredQuorum(now.UnixMilli(), lastOkMs) {
		delete(h.appliedHint, vk)
		h.appliedCount.Store(int64(len(h.appliedHint)))
		return &pendingHintClear{app: app, reason: reason}
	}
	return nil
}

func (h *HealthMeshHub) onLocalSuccess(projectId, upstreamId string, nowMs int64) {
	if h == nil || h.appliedCount.Load() == 0 {
		return
	}
	now := time.UnixMilli(nowMs)
	var toClear []pendingHintClear

	h.mu.Lock()
	for vk := range h.appliedHint {
		if vk.projectId != projectId || vk.upstreamId != upstreamId {
			continue
		}
		if cleared := h.popAppliedIfInvalidLocked(vk, now, nowMs, meshHintReasonPrefix+"local-success"); cleared != nil {
			toClear = append(toClear, *cleared)
		}
	}
	h.mu.Unlock()

	if !h.observeOnly {
		for _, cl := range toClear {
			cl.app.tracker.UncordonClassIfHintOwned(cl.app.upstream, cl.app.method, cl.reason, meshHintReasonPrefix, cl.app.class, cl.app.gen)
		}
	}
}

func (h *HealthMeshHub) handleBatch(sender string, batch healthHintBatch) {
	h.handleBatchAt(sender, batch, time.Now(), nil)
}

func (h *HealthMeshHub) handleBatchAt(sender string, batch healthHintBatch, now time.Time, lastOkOverride func(string) int64) {
	if sender == "" || batch.ProjectId == "" {
		return
	}
	nowMs := now.UnixMilli()

	// 1. Apply deterministic eth_getLogs range limits using the configured remote TTL
	// (capped by the sender's remaining local lifetime when provided). Require an
	// exact common.UniqueUpstreamKey match so same-ID/different-endpoint peers never
	// cross-contaminate and unknown peer-only upstream IDs never enter range memory.
	for _, r := range batch.Ranges {
		if r.NetworkId == "" || r.UpstreamId == "" || r.UpstreamKey == "" || r.MaxBlocks <= 0 {
			continue
		}
		h.mu.RLock()
		nw := h.networks[batch.ProjectId+"/"+r.NetworkId]
		h.mu.RUnlock()
		up := findNetworkUpstream(nw, r.UpstreamId)
		if up == nil || safeUpstreamKey(up) != r.UpstreamKey {
			continue
		}
		ttl := h.rangeLimitTtl
		if r.RemainingMs > 0 {
			if rem := time.Duration(r.RemainingMs) * time.Millisecond; rem < ttl {
				ttl = rem
			}
		}
		if ttl <= 0 {
			continue
		}
		if h.observeOnly {
			telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "getlogs_range", "shadow_would_apply").Inc()
		} else {
			nw.applyRemoteGetLogsRangeLimit(r.UpstreamId, r.MaxBlocks, ttl)
			telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "getlogs_range", "applied").Inc()
		}
	}

	if len(batch.Cordons) == 0 {
		return
	}

	h.mu.RLock()
	pp := h.projects[batch.ProjectId]
	h.mu.RUnlock()
	if pp == nil || pp.networksRegistry == nil || pp.networksRegistry.metricsTracker == nil || pp.upstreamsRegistry == nil {
		return
	}
	tracker := pp.networksRegistry.metricsTracker

	for _, c := range batch.Cordons {
		// Strictly reject operator/unknown classes and verify exact upstream config identity.
		if c.UpstreamId == "" || c.UpstreamKey == "" || c.Method == "" || !isAllowedMeshCordonClass(c.Class) {
			continue
		}
		up := findUpstreamByID(pp, c.UpstreamId)
		if up == nil || safeUpstreamKey(up) != c.UpstreamKey {
			continue
		}
		vk := cordonVoteKey{
			projectId:  batch.ProjectId,
			upstreamId: c.UpstreamId,
			method:     c.Method,
			class:      c.Class,
		}

		var lastOkMs int64
		if lastOkOverride != nil {
			lastOkMs = lastOkOverride(c.UpstreamId)
		} else {
			lastOkMs = tracker.LastLocalSuccessMs(c.UpstreamId)
		}

		// Explicit uncordon hint from sender: retract sender's vote (respecting per-sender version order).
		if !c.Active {
			h.retractVote(vk, sender, c.Version, tracker, up, now, lastOkMs)
			continue
		}

		// Check snapshot observation freshness (ObservedAtMs when present, else SetAtMs)
		// so long-running active cordons remain learnable by late-joining cold peers.
		freshAtMs := c.ObservedAtMs
		if freshAtMs <= 0 {
			freshAtMs = c.SetAtMs
		}
		if freshAtMs > 0 && nowMs-freshAtMs > h.cordonTtl.Milliseconds() {
			continue
		}

		expiresAt := now.Add(h.cordonTtl)
		localFresh := lastOkMs > 0 && (c.SetAtMs == 0 || lastOkMs >= c.SetAtMs)

		// Atomically check per-sender version order, handle local-fresh override
		// (including clearing an already-applied hint whose quorum no longer holds),
		// and record/count post-success peer votes under h.mu.
		staleOrder := false
		var cleared *pendingHintClear
		voteCount := 0

		h.mu.Lock()
		if c.Version > 0 {
			senders := h.peerSeq[vk]
			if senders != nil {
				if prev, ok := senders[sender]; ok && now.Before(prev.expiresAt) {
					if c.Version < prev.version || (c.Version == prev.version && !prev.active) {
						staleOrder = true
					}
				}
			}
			if !staleOrder {
				if senders == nil {
					senders = make(map[string]peerTransitionState)
					h.peerSeq[vk] = senders
				}
				senders[sender] = peerTransitionState{
					version:   c.Version,
					active:    true,
					expiresAt: expiresAt,
				}
			}
		}
		if !staleOrder {
			if localFresh {
				cleared = h.popAppliedIfInvalidLocked(vk, now, lastOkMs, meshHintReasonPrefix+"local-success")
			} else {
				m := h.votes[vk]
				if m == nil {
					m = make(map[string]cordonVote)
					h.votes[vk] = m
				}
				prev := m[sender]
				effectiveSetAt := c.SetAtMs
				if effectiveSetAt == 0 && prev.setAtMs > 0 {
					effectiveSetAt = prev.setAtMs
				}
				m[sender] = cordonVote{expiresAt: expiresAt, setAtMs: effectiveSetAt}
				voteCount = h.countValidVotesLocked(vk, now, lastOkMs)
			}
		}
		h.mu.Unlock()

		if staleOrder {
			continue
		}

		// Rule 1: Local fresh proof of health ALWAYS wins over a peer hint — and
		// clears any previously applied mesh-hint cordon if quorum no longer holds.
		if localFresh {
			if cleared != nil && !h.observeOnly {
				cleared.app.tracker.UncordonClassIfHintOwned(cleared.app.upstream, cleared.app.method, cleared.reason, meshHintReasonPrefix, cleared.app.class, cleared.app.gen)
			}
			telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "cordon", "ignored_local_fresh").Inc()
			continue
		}

		// Rule 2: Cold instance (no recent local success within cordonTtl) warms up
		// immediately on 1 peer hint; warm instance requires minPeerQuorum distinct peers.
		required := h.requiredQuorum(nowMs, lastOkMs)
		if voteCount < required {
			telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "cordon", "ignored_quorum").Inc()
			continue
		}

		if h.observeOnly {
			existingReason := tracker.CordonClassReason(up, c.Method, c.Class)
			if existingReason != "" && !strings.HasPrefix(existingReason, meshHintReasonPrefix) {
				continue
			}
			telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "cordon", "shadow_would_apply").Inc()
			continue
		}
		hintReason := meshHintReasonPrefix + c.Reason
		if c.Reason == "" {
			hintReason = meshHintReasonPrefix + "peer-reported"
		}
		applied, gen := tracker.CordonClassIfNotLocallyOwned(up, c.Method, hintReason, meshHintReasonPrefix, c.Class)
		if !applied {
			continue
		}

		// Re-check quorum under h.mu so a concurrent retraction or local success
		// arriving while CordonClassIfNotLocallyOwned ran cannot leave a stale hint.
		curLastOkMs := lastOkMs
		if lastOkOverride == nil {
			curLastOkMs = tracker.LastLocalSuccessMs(c.UpstreamId)
		}
		superseded := false
		h.mu.Lock()
		if h.countValidVotesLocked(vk, now, curLastOkMs) < h.requiredQuorum(nowMs, curLastOkMs) {
			superseded = true
		} else if cur, ok := h.appliedHint[vk]; !ok || gen >= cur.gen {
			h.appliedHint[vk] = appliedHintCordon{
				tracker:   tracker,
				upstream:  up,
				method:    c.Method,
				class:     c.Class,
				gen:       gen,
				expiresAt: expiresAt,
			}
			h.appliedCount.Store(int64(len(h.appliedHint)))
		}
		h.mu.Unlock()

		if superseded {
			tracker.UncordonClassIfHintOwned(up, c.Method, meshHintReasonPrefix+"superseded", meshHintReasonPrefix, c.Class, gen)
			continue
		}
		telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "cordon", "applied").Inc()
	}
}

func (h *HealthMeshHub) retractVote(vk cordonVoteKey, sender string, version uint64, tracker *health.Tracker, up common.Upstream, now time.Time, lastOkMs int64) {
	var cleared *pendingHintClear

	h.mu.Lock()
	if version > 0 {
		senders := h.peerSeq[vk]
		if senders != nil {
			if prev, ok := senders[sender]; ok && now.Before(prev.expiresAt) && version < prev.version {
				h.mu.Unlock()
				return
			}
		} else {
			senders = make(map[string]peerTransitionState)
			h.peerSeq[vk] = senders
		}
		senders[sender] = peerTransitionState{
			version:   version,
			active:    false,
			expiresAt: now.Add(h.cordonTtl),
		}
	}
	if m := h.votes[vk]; m != nil {
		delete(m, sender)
		if len(m) == 0 {
			delete(h.votes, vk)
		}
	}
	cleared = h.popAppliedIfInvalidLocked(vk, now, lastOkMs, meshHintReasonPrefix+"retracted")
	h.mu.Unlock()

	if cleared != nil && !h.observeOnly {
		tracker.UncordonClassIfHintOwned(up, vk.method, cleared.reason, meshHintReasonPrefix, vk.class, cleared.app.gen)
	}
}

func (h *HealthMeshHub) sweepExpiredHints() {
	now := time.Now()
	var toClear []pendingHintClear

	h.mu.Lock()
	for vk, voters := range h.votes {
		for p, v := range voters {
			if now.After(v.expiresAt) {
				delete(voters, p)
			}
		}
		if len(voters) == 0 {
			delete(h.votes, vk)
		}
	}
	for vk, senders := range h.peerSeq {
		for p, st := range senders {
			if now.After(st.expiresAt) {
				delete(senders, p)
			}
		}
		if len(senders) == 0 {
			delete(h.peerSeq, vk)
		}
	}
	for vk, app := range h.appliedHint {
		lastOkMs := app.tracker.LastLocalSuccessMs(vk.upstreamId)
		reason := meshHintReasonPrefix + "expired"
		if lastOkMs > 0 {
			reason = meshHintReasonPrefix + "local-success"
		}
		if cleared := h.popAppliedIfInvalidLocked(vk, now, lastOkMs, reason); cleared != nil {
			toClear = append(toClear, *cleared)
		}
	}
	h.mu.Unlock()

	if !h.observeOnly {
		for _, cl := range toClear {
			// Atomically clear under cordonMu ONLY if this exact mesh-hint generation
			// still owns the class (never clears a concurrent local cordon).
			cl.app.tracker.UncordonClassIfHintOwned(cl.app.upstream, cl.app.method, cl.reason, meshHintReasonPrefix, cl.app.class, cl.app.gen)
		}
	}
}

func safeUpstreamKey(up common.Upstream) string {
	if up == nil || up.Config() == nil {
		return ""
	}
	return common.UniqueUpstreamKey(up)
}

func findNetworkUpstream(nw *Network, upstreamId string) common.Upstream {
	if nw == nil || nw.upstreamsRegistry == nil || upstreamId == "" {
		return nil
	}
	for _, u := range nw.upstreamsRegistry.GetNetworkUpstreams(nw.appCtx, nw.networkId) {
		if u != nil && u.Id() == upstreamId {
			return u
		}
	}
	return nil
}

func findUpstreamByID(pp *PreparedProject, upstreamId string) common.Upstream {
	if pp == nil || pp.upstreamsRegistry == nil {
		return nil
	}
	for _, u := range pp.upstreamsRegistry.GetAllUpstreams() {
		if u != nil && u.Id() == upstreamId {
			return u
		}
	}
	return nil
}
