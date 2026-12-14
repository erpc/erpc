package erpc

import (
	"context"
	"strings"
	"sync"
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
	Method       string             `json:"m"`
	Class        common.CordonClass `json:"k"`
	Reason       string             `json:"rs,omitempty"`
	SetAtMs      int64              `json:"t"`
	ObservedAtMs int64              `json:"o,omitempty"`
	Active       bool               `json:"a"`
}

type rangeLimitHintItem struct {
	NetworkId   string `json:"n"`
	UpstreamId  string `json:"u"`
	MaxBlocks   int64  `json:"b"`
	RemainingMs int64  `json:"rm,omitempty"`
}

type cordonVoteKey struct {
	projectId  string
	upstreamId string
	method     string
	class      common.CordonClass
}

type appliedHintCordon struct {
	tracker   *health.Tracker
	upstream  common.Upstream
	method    string
	class     common.CordonClass
	expiresAt time.Time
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
//   - Local fresh success always overrides peer cordon hints (compared against SetAtMs).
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

	mu          sync.RWMutex
	projects    map[string]*PreparedProject
	networks    map[string]*Network
	votes       map[cordonVoteKey]map[string]time.Time // key -> sender -> expiresAt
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
		votes:           make(map[cordonVoteKey]map[string]time.Time),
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
					_ = h.topic.Publish(pctx, batch.ProjectId, batch)
					cancel()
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
		pp.networksRegistry.metricsTracker.OnCordonChange(func(up common.Upstream, method string, class common.CordonClass, cordoned bool, reason string, setAtMs int64) {
			if up == nil {
				return
			}
			// Never broadcast operator/unknown classes or re-broadcast mesh hints (loop prevention).
			if !isAllowedMeshCordonClass(class) || strings.HasPrefix(reason, meshHintReasonPrefix) {
				return
			}
			nowMs := time.Now().UnixMilli()
			batch := healthHintBatch{
				ProjectId: projID,
				Cordons: []cordonHintItem{{
					UpstreamId:   up.Id(),
					Method:       method,
					Class:        class,
					Reason:       reason,
					SetAtMs:      setAtMs,
					ObservedAtMs: nowMs,
					Active:       cordoned,
				}},
			}
			h.enqueuePublish(batch)
			telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "cordon", "published").Inc()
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
func (h *HealthMeshHub) PublishRangeLimit(projectId, networkId, upstreamId string, maxBlocks int64, remaining time.Duration) {
	if h == nil || projectId == "" || networkId == "" || upstreamId == "" || maxBlocks <= 0 {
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
			MaxBlocks:   maxBlocks,
			RemainingMs: remMs,
		}},
	}
	h.enqueuePublish(batch)
	telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "getlogs_range", "published").Inc()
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
				if !isAllowedMeshCordonClass(a.Class) || strings.HasPrefix(a.Reason, meshHintReasonPrefix) {
					continue
				}
				cordonItems = append(cordonItems, cordonHintItem{
					UpstreamId:   a.UpstreamId,
					Method:       a.Method,
					Class:        a.Class,
					Reason:       a.Reason,
					SetAtMs:      a.SetAtMs,
					ObservedAtMs: nowMs,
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
				rangeItems = append(rangeItems, rangeLimitHintItem{
					NetworkId:   nw.networkId,
					UpstreamId:  lim.upstreamId,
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

func (h *HealthMeshHub) handleBatch(sender string, batch healthHintBatch) {
	if sender == "" || batch.ProjectId == "" {
		return
	}
	now := time.Now()
	nowMs := now.UnixMilli()

	// 1. Apply deterministic eth_getLogs range limits using the configured remote TTL
	// (capped by the sender's remaining local lifetime when provided).
	for _, r := range batch.Ranges {
		if r.NetworkId == "" || r.UpstreamId == "" || r.MaxBlocks <= 0 {
			continue
		}
		h.mu.RLock()
		nw := h.networks[batch.ProjectId+"/"+r.NetworkId]
		h.mu.RUnlock()
		if nw != nil {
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
		// Strictly reject operator or unknown/unrecognized cordon classes at the mesh boundary.
		if c.UpstreamId == "" || c.Method == "" || !isAllowedMeshCordonClass(c.Class) {
			continue
		}
		up := findUpstreamByID(pp, c.UpstreamId)
		if up == nil {
			continue
		}
		vk := cordonVoteKey{
			projectId:  batch.ProjectId,
			upstreamId: c.UpstreamId,
			method:     c.Method,
			class:      c.Class,
		}

		// Explicit uncordon hint from sender: retract sender's vote.
		if !c.Active {
			h.retractVote(vk, sender, tracker, up)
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

		// Rule 1: Local fresh proof of health ALWAYS wins over a peer hint.
		// Compare against the cordon transition time (SetAtMs), not snapshot refresh time.
		lastOkMs := tracker.LastLocalSuccessMs(c.UpstreamId)
		if lastOkMs > 0 && (c.SetAtMs == 0 || lastOkMs >= c.SetAtMs) {
			telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "cordon", "ignored_local_fresh").Inc()
			continue
		}

		// Record sender's vote and count active distinct peer votes.
		expiresAt := now.Add(h.cordonTtl)
		voteCount := h.recordVote(vk, sender, expiresAt, now)

		// Rule 2: Cold instance (no recent local success within cordonTtl) warms up
		// immediately on 1 peer hint; warm instance requires minPeerQuorum distinct peers.
		isCold := lastOkMs == 0 || nowMs-lastOkMs > h.cordonTtl.Milliseconds()
		required := h.minPeerQuorum
		if isCold {
			required = 1
		}
		if voteCount < required {
			telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "cordon", "ignored_quorum").Inc()
			continue
		}

		// Apply advisory mesh-hint cordon (preserving any existing locally proven cordon).
		existingReason := tracker.CordonClassReason(up, c.Method, c.Class)
		if existingReason != "" && !strings.HasPrefix(existingReason, meshHintReasonPrefix) {
			continue
		}
		if h.observeOnly {
			telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "cordon", "shadow_would_apply").Inc()
			continue
		}
		hintReason := meshHintReasonPrefix + c.Reason
		if c.Reason == "" {
			hintReason = meshHintReasonPrefix + "peer-reported"
		}
		tracker.CordonClass(up, c.Method, hintReason, c.Class)
		h.mu.Lock()
		h.appliedHint[vk] = appliedHintCordon{
			tracker:   tracker,
			upstream:  up,
			method:    c.Method,
			class:     c.Class,
			expiresAt: expiresAt,
		}
		h.mu.Unlock()
		telemetry.CounterHandle(telemetry.MetricMeshHealthHintsTotal, "cordon", "applied").Inc()
	}
}

func (h *HealthMeshHub) recordVote(vk cordonVoteKey, sender string, expiresAt, now time.Time) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	m := h.votes[vk]
	if m == nil {
		m = make(map[string]time.Time)
		h.votes[vk] = m
	}
	m[sender] = expiresAt
	for p, exp := range m {
		if now.After(exp) {
			delete(m, p)
		}
	}
	return len(m)
}

func (h *HealthMeshHub) retractVote(vk cordonVoteKey, sender string, tracker *health.Tracker, up common.Upstream) {
	h.mu.Lock()
	if m := h.votes[vk]; m != nil {
		delete(m, sender)
		if len(m) == 0 {
			delete(h.votes, vk)
			delete(h.appliedHint, vk)
			h.mu.Unlock()
			if !h.observeOnly && strings.HasPrefix(tracker.CordonClassReason(up, vk.method, vk.class), meshHintReasonPrefix) {
				tracker.UncordonClass(up, vk.method, "mesh-hint-retracted", vk.class)
			}
			return
		}
	}
	h.mu.Unlock()
}

func (h *HealthMeshHub) sweepExpiredHints() {
	now := time.Now()
	var expired []appliedHintCordon

	h.mu.Lock()
	for vk, voters := range h.votes {
		for p, exp := range voters {
			if now.After(exp) {
				delete(voters, p)
			}
		}
		if len(voters) == 0 {
			delete(h.votes, vk)
		}
	}
	for vk, app := range h.appliedHint {
		if now.After(app.expiresAt) {
			expired = append(expired, app)
			delete(h.appliedHint, vk)
		}
	}
	h.mu.Unlock()

	for _, app := range expired {
		// Only clear if the cordon is still a mesh-hint (never lift a locally proven cordon).
		if strings.HasPrefix(app.tracker.CordonClassReason(app.upstream, app.method, app.class), meshHintReasonPrefix) {
			app.tracker.UncordonClass(app.upstream, app.method, "mesh-hint-expired", app.class)
		}
	}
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
