package erpc

import (
	"context"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/erpc/erpc/architecture/evm"
	"github.com/erpc/erpc/common"
)

const (
	// blockHashIndexGenCap is the per-generation cap for the two-generation
	// (blockHash -> blockNumber) cache. Two generations hold up to 65,536
	// hashes (~3 MiB with zero heap pointers) before rotating the older half.
	blockHashIndexGenCap = 32768

	// missingBlockHashGenCap bounds the short-lived per-(upstream, blockHash)
	// negative cache used when a bounded upstream misses a hash whose number
	// this instance has not seen yet.
	missingBlockHashGenCap = 4096

	// pendingMissingThreshold is how many consecutive ErrEndpointMissingData
	// answers on "pending" requests within pendingStreakWindow (while a sibling
	// upstream succeeded) stop routing "pending" requests of that method to the
	// upstream.
	pendingMissingThreshold = 3
)

// Variables so tests run fast.
var (
	missingBlockHashTTL  = 60 * time.Second
	pendingTagOffFor     = 10 * time.Minute
	pendingStreakWindow  = 1 * time.Minute
	unsupportedTagOffFor = 10 * time.Minute
	getLogsRangeLimitTTL = 10 * time.Minute
)

// blockHashIndex remembers immutable (blockHash -> blockNumber) mappings seen
// on responses and cache hits, plus a short-lived per-(upstream, blockHash)
// miss cache for bounded upstreams. Safe for concurrent use; zero value ready.
type blockHashIndex struct {
	mu   sync.RWMutex
	curr map[[32]byte]int64
	prev map[[32]byte]int64

	missMu   sync.RWMutex
	missCurr map[missingHashKey]time.Time
	missPrev map[missingHashKey]time.Time
}

type missingHashKey struct {
	upstreamId string
	method     string
	hash       [32]byte
}

func (idx *blockHashIndex) lookup(ref string) int64 {
	h, ok := parseBlockHash32(ref)
	if !ok {
		return 0
	}
	idx.mu.RLock()
	bn := idx.curr[h]
	if bn == 0 {
		bn = idx.prev[h]
	}
	idx.mu.RUnlock()
	return bn
}

func (idx *blockHashIndex) record(ref string, bn int64) {
	if bn <= 0 {
		return
	}
	h, ok := parseBlockHash32(ref)
	if !ok {
		return
	}
	idx.mu.RLock()
	_, seen := idx.curr[h]
	idx.mu.RUnlock()
	if seen {
		return
	}
	idx.mu.Lock()
	if _, seen := idx.curr[h]; seen {
		idx.mu.Unlock()
		return
	}
	if idx.curr == nil {
		idx.curr = make(map[[32]byte]int64, 1024)
	} else if len(idx.curr) >= blockHashIndexGenCap {
		idx.prev = idx.curr
		idx.curr = make(map[[32]byte]int64, 1024)
	}
	idx.curr[h] = bn
	idx.mu.Unlock()
}

func (idx *blockHashIndex) isMissing(upstreamId, method, ref string, now time.Time) bool {
	h, ok := parseBlockHash32(ref)
	if !ok {
		return false
	}
	k := missingHashKey{upstreamId: upstreamId, method: method, hash: h}
	idx.missMu.RLock()
	until, found := idx.missCurr[k]
	if !found {
		until, found = idx.missPrev[k]
	}
	idx.missMu.RUnlock()
	return found && now.Before(until)
}

func (idx *blockHashIndex) noteMissing(upstreamId, method, ref string, now time.Time) {
	h, ok := parseBlockHash32(ref)
	if !ok {
		return
	}
	k := missingHashKey{upstreamId: upstreamId, method: method, hash: h}
	until := now.Add(missingBlockHashTTL)
	idx.missMu.Lock()
	if idx.missCurr == nil {
		idx.missCurr = make(map[missingHashKey]time.Time, 128)
	} else if len(idx.missCurr) >= missingBlockHashGenCap {
		idx.missPrev = idx.missCurr
		idx.missCurr = make(map[missingHashKey]time.Time, 128)
	}
	idx.missCurr[k] = until
	idx.missMu.Unlock()
}

// pendingTagBackoff tracks upstreams that repeatedly return
// ErrEndpointMissingData on "pending" requests (e.g. stateless readers without
// a transaction pool) while sibling upstreams succeed, backing them off for
// pendingTagOffFor before re-probing. Zero value is ready for use.
type pendingTagBackoff struct {
	mu     sync.RWMutex
	streak map[pendingKey]pendingStreak
	off    map[pendingKey]time.Time
}

type pendingKey struct {
	upstreamId string
	method     string
}

type pendingStreak struct {
	count int
	last  time.Time
}

func (p *pendingTagBackoff) isOff(upstreamId, method string, now time.Time) bool {
	p.mu.RLock()
	until, ok := p.off[pendingKey{upstreamId: upstreamId, method: method}]
	p.mu.RUnlock()
	return ok && now.Before(until)
}

func (p *pendingTagBackoff) noteSuccess(upstreamId, method string) {
	k := pendingKey{upstreamId: upstreamId, method: method}
	p.mu.RLock()
	_, hasStreak := p.streak[k]
	_, hasOff := p.off[k]
	p.mu.RUnlock()
	if !hasStreak && !hasOff {
		return
	}
	p.mu.Lock()
	delete(p.streak, k)
	delete(p.off, k)
	p.mu.Unlock()
}

func (p *pendingTagBackoff) noteMissing(upstreamId, method string, now time.Time) (latched bool) {
	k := pendingKey{upstreamId: upstreamId, method: method}
	p.mu.Lock()
	if p.streak == nil {
		p.streak = make(map[pendingKey]pendingStreak)
	}
	st := p.streak[k]
	if st.count > 0 && now.Sub(st.last) > pendingStreakWindow {
		st.count = 0
	}
	st.count++
	st.last = now
	if st.count >= pendingMissingThreshold {
		delete(p.streak, k)
		if p.off == nil {
			p.off = make(map[pendingKey]time.Time)
		}
		p.off[k] = now.Add(pendingTagOffFor)
		latched = true
	} else {
		p.streak[k] = st
	}
	p.mu.Unlock()
	return latched
}

// unsupportedTagBackoff tracks per-(upstream, method, blockTag) capability
// refusals (server-returned ErrEndpointUnsupported on a literal wire block tag
// such as "safe", "pending", "finalized", "latest", or "earliest"). Backing off
// at (upstream, method, tag) granularity avoids repeating doomed calls against
// upstreams whose allowMethods lists the method (or without auto-ignore) while
// keeping concrete numeric block reads on the same upstream eligible. Zero
// value is ready for use.
type unsupportedTagBackoff struct {
	active atomic.Bool
	mu     sync.RWMutex
	off    map[unsupportedTagKey]time.Time
}

type unsupportedTagKey struct {
	upstreamId string
	method     string
	tag        string
}

func (u *unsupportedTagBackoff) hasEntries() bool {
	return u.active.Load()
}

func (u *unsupportedTagBackoff) isOff(upstreamId, method, tag string, now time.Time) bool {
	if tag == "" || !u.active.Load() {
		return false
	}
	u.mu.RLock()
	until, ok := u.off[unsupportedTagKey{upstreamId: upstreamId, method: method, tag: tag}]
	u.mu.RUnlock()
	return ok && now.Before(until)
}

func (u *unsupportedTagBackoff) noteUnsupported(upstreamId, method, tag string, now time.Time) (newlyLatched bool) {
	if upstreamId == "" || method == "" || tag == "" {
		return false
	}
	k := unsupportedTagKey{upstreamId: upstreamId, method: method, tag: tag}
	u.mu.Lock()
	if u.off == nil {
		u.off = make(map[unsupportedTagKey]time.Time, 8)
	}
	prev, existed := u.off[k]
	newlyLatched = !existed || !now.Before(prev)
	u.off[k] = now.Add(unsupportedTagOffFor)
	u.active.Store(true)
	u.mu.Unlock()
	return newlyLatched
}

func (u *unsupportedTagBackoff) noteSuccess(upstreamId, method, tag string) {
	if tag == "" || !u.active.Load() {
		return
	}
	k := unsupportedTagKey{upstreamId: upstreamId, method: method, tag: tag}
	u.mu.RLock()
	_, ok := u.off[k]
	u.mu.RUnlock()
	if !ok {
		return
	}
	u.mu.Lock()
	delete(u.off, k)
	if len(u.off) == 0 {
		u.active.Store(false)
	}
	u.mu.Unlock()
}

// parseBlockHash32 parses a 66-char "0x..." hex block hash into a 32-byte
// array without heap allocations.
func parseBlockHash32(s string) ([32]byte, bool) {
	var out [32]byte
	if len(s) != 66 || s[0] != '0' || (s[1] != 'x' && s[1] != 'X') {
		return out, false
	}
	for i := 0; i < 32; i++ {
		hi, ok1 := hexNibble(s[2+i*2])
		lo, ok2 := hexNibble(s[3+i*2])
		if !ok1 || !ok2 {
			return out, false
		}
		out[i] = (hi << 4) | lo
	}
	return out, true
}

func hexNibble(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	case b >= 'A' && b <= 'F':
		return b - 'A' + 10, true
	default:
		return 0, false
	}
}

// noteBlockHash passively records any (blockHash -> blockNumber) pair present
// in an EVM response (cache hit or upstream answer) using the method's
// configured respRefs, or the first log element of a non-empty eth_getLogs
// response. Because blockHash cryptographically commits to the header number,
// the mapping is immutable.
func (n *Network) noteBlockHash(ctx context.Context, req *common.NormalizedRequest, resp *common.NormalizedResponse) {
	if n.cfg == nil || n.cfg.Architecture != common.ArchitectureEvm {
		return
	}
	if req == nil || resp == nil || resp.IsObjectNull(ctx) || resp.ResultPresence(ctx) != common.ResultPresent {
		return
	}
	if method, err := req.Method(); err == nil && strings.EqualFold(method, "eth_getLogs") {
		// Avoid materializing composite multi-response split buffers; each split
		// sub-request already passes through noteBlockHash individually.
		if req.IsCompositeRequest() {
			return
		}
		if u := resp.Upstream(); u != nil && n.isForkDemoted(u) {
			return
		}
		jrr, err := resp.JsonRpcResponse(ctx)
		if err != nil || jrr == nil {
			return
		}
		hash, err := jrr.PeekStringByPath(ctx, 0, "blockHash")
		if err != nil || len(hash) != 66 {
			return
		}
		numStr, err := jrr.PeekStringByPath(ctx, 0, "blockNumber")
		if err != nil || numStr == "" {
			return
		}
		bn, err := common.HexToInt64(numStr)
		if err != nil || bn <= 0 {
			return
		}
		if u := resp.Upstream(); u != nil && n.forkedBelow(u, bn) {
			return
		}
		if jrq, err := req.JsonRpcRequest(ctx); err == nil && jrq != nil {
			jrq.RLock()
			if len(jrq.Params) >= 1 {
				if filter, ok := jrq.Params[0].(map[string]interface{}); ok {
					if reqHash, ok := filter["blockHash"].(string); ok && reqHash != "" {
						if !strings.EqualFold(hash, strings.TrimSpace(reqHash)) {
							jrq.RUnlock()
							return
						}
					} else {
						if fb, ok := filter["fromBlock"].(string); ok && strings.HasPrefix(fb, "0x") {
							if from, err := common.HexToInt64(fb); err == nil && from >= 0 && bn < from {
								jrq.RUnlock()
								return
							}
						}
						if tb, ok := filter["toBlock"].(string); ok && strings.HasPrefix(tb, "0x") {
							if to, err := common.HexToInt64(tb); err == nil && to >= 0 && bn > to {
								jrq.RUnlock()
								return
							}
						}
					}
				}
			}
			jrq.RUnlock()
		}
		n.blockHashes.record(hash, bn)
		return
	}
	he := common.HistoryEvidenceOfNetworkId(string(common.ArchitectureEvm) + ":")
	if he == nil {
		return
	}
	if bn, hash := he.AnswerBlock(ctx, req, resp); bn > 0 && len(hash) == 66 {
		n.blockHashes.record(hash, bn)
	}
}

// resolveBlockHashNumber resolves a 66-char block hash to its block number
// using the chain tracker (held window + bounded immutable header cache) first,
// then the passive blockHash index.
func (n *Network) resolveBlockHashNumber(ref string) int64 {
	if len(ref) != 66 {
		return 0
	}
	if n.chainTracker != nil {
		if bn, ok := n.chainTracker.KnownNumber(ref); ok && bn > 0 {
			return bn
		}
	}
	return n.blockHashes.lookup(ref)
}

// ResolveBlockHashNumber exposes resolveBlockHashNumber to architecture/evm
// hooks (0 RPC calls, pure in-memory lookup).
func (n *Network) ResolveBlockHashNumber(ref string) int64 {
	return n.resolveBlockHashNumber(ref)
}

// EvmReachedHead exposes u's uncredited reached head to architecture/evm
// block-availability hooks.
func (n *Network) EvmReachedHead(u common.Upstream) int64 {
	return n.reachedHead(u, 0)
}

// EvmMaxRetryableBlockDistance exposes maxRetryableBlockDistance to
// architecture/evm block-availability hooks.
func (n *Network) EvmMaxRetryableBlockDistance() int64 {
	return n.maxRetryableBlockDistance()
}

// extractRequestBlockRefAndNumber returns a request's block number and raw
// block reference (hash or tag), resolving block hashes through the tracker
// and passive index when no numeric block is cached on req.
func (n *Network) extractRequestBlockRefAndNumber(ctx context.Context, req *common.NormalizedRequest) (string, int64) {
	var bn int64
	if v := req.EvmBlockNumber(); v != nil {
		if n64, ok := v.(int64); ok {
			bn = n64
		}
	}
	ref, _ := req.EvmBlockRef().(string)
	if bn <= 0 && len(ref) != 66 {
		if r, x, ebn := evm.ExtractBlockReferenceFromRequest(ctx, req); ebn == nil {
			if ref == "" {
				ref = r
			}
			if x > 0 {
				bn = x
			}
		}
	}
	if bn <= 0 && len(ref) == 66 {
		bn = n.resolveBlockHashNumber(ref)
	}
	return ref, bn
}

// filterPendingSupported drops upstreams backed off for "pending" on method
// when at least one other upstream remains and the caller did not pin
// UseUpstream.
func (n *Network) filterPendingSupported(ctx context.Context, req *common.NormalizedRequest, method string, ups []common.Upstream) []common.Upstream {
	if n.cfg == nil || n.cfg.Architecture != common.ArchitectureEvm || len(ups) <= 1 {
		return ups
	}
	if d := req.Directives(); d != nil && d.UseUpstream != "" {
		return ups
	}
	if evm.RequestBlockTag(ctx, req) != "pending" {
		return ups
	}
	now := time.Now()
	var kept []common.Upstream
	for i, u := range ups {
		if n.pendingTagOff.isOff(u.Id(), method, now) {
			if kept == nil {
				kept = make([]common.Upstream, i, len(ups))
				copy(kept, ups[:i])
			}
			continue
		}
		if kept != nil {
			kept = append(kept, u)
		}
	}
	if kept == nil || len(kept) == 0 {
		return ups
	}
	return kept
}

// filterUnsupportedTag drops upstreams backed off for (method, wireTag) after a
// server-returned ErrEndpointUnsupported, failing open when every candidate is
// backed off or when the caller pinned UseUpstream.
func (n *Network) filterUnsupportedTag(ctx context.Context, req *common.NormalizedRequest, method string, tagReads bool, ups []common.Upstream) []common.Upstream {
	if n.cfg == nil || n.cfg.Architecture != common.ArchitectureEvm || len(ups) <= 1 || !n.unsupportedTagOff.hasEntries() {
		return ups
	}
	if d := req.Directives(); d != nil && d.UseUpstream != "" {
		return ups
	}
	wireTag := ""
	if tagReads {
		wireTag = "latest"
	} else {
		wireTag = common.EvmWireBlockTag(ctx, req)
	}
	if wireTag == "" {
		return ups
	}
	now := time.Now()
	var kept []common.Upstream
	for i, u := range ups {
		if n.unsupportedTagOff.isOff(u.Id(), method, wireTag, now) {
			if kept == nil {
				kept = make([]common.Upstream, i, len(ups))
				copy(kept, ups[:i])
			}
			continue
		}
		if kept != nil {
			kept = append(kept, u)
		}
	}
	if kept == nil || len(kept) == 0 {
		return ups
	}
	return kept
}

// recordEvmRoutingFeedback updates pending-tag backoff and bounded-upstream
// missing-hash memory after another upstream answered req with non-empty data.
func (n *Network) recordEvmRoutingFeedback(ctx context.Context, req *common.NormalizedRequest, method string, winner common.Upstream, u common.Upstream, upstreamErr error, targetBlock int64) {
	if n.cfg == nil || n.cfg.Architecture != common.ArchitectureEvm {
		return
	}
	if common.IsHistorySweepContinuation(upstreamErr) {
		return
	}
	now := time.Now()
	if evm.RequestBlockTag(ctx, req) == "pending" {
		if n.pendingTagOff.noteMissing(u.Id(), method, now) && n.logger != nil {
			n.logger.Debug().
				Str("network", n.Label()).
				Str("upstream", u.Id()).
				Str("method", method).
				Dur("for", pendingTagOffFor).
				Msg("pending tag backoff: skipping upstream for pending requests")
		}
		return
	}
	if targetBlock <= 0 {
		if eu, ok := u.(common.EvmUpstream); ok {
			minBound, maxBound := eu.EvmBlockAvailabilityBounds()
			if minBound != math.MinInt64 || maxBound != math.MaxInt64 {
				ref, _ := n.extractRequestBlockRefAndNumber(ctx, req)
				if len(ref) == 66 {
					n.blockHashes.noteMissing(u.Id(), method, ref, now)
				}
			}
		}
	}
}

// getLogsRangeMemory remembers per-upstream eth_getLogs block-range limits
// learned from deterministic range-limit rejections. Entries expire after
// getLogsRangeLimitTTL so upgraded vendor plans recover automatically.
// Zero value is ready for use.
type getLogsRangeMemory struct {
	mu     sync.RWMutex
	limits map[string]rangeLimitSlot
}

type learnedRangeLimit struct {
	maxBlocks int64
	until     time.Time
}

type rangeLimitSlot struct {
	local  learnedRangeLimit
	remote learnedRangeLimit
}

type localRangeLimitSnapshot struct {
	upstreamId string
	maxBlocks  int64
	remaining  time.Duration
}

func (m *getLogsRangeMemory) learned(upstreamId string, now time.Time) int64 {
	m.mu.RLock()
	slot, ok := m.limits[upstreamId]
	m.mu.RUnlock()
	if !ok {
		return 0
	}
	var best int64
	if slot.local.maxBlocks > 0 && now.Before(slot.local.until) {
		best = slot.local.maxBlocks
	}
	if slot.remote.maxBlocks > 0 && now.Before(slot.remote.until) {
		if best == 0 || slot.remote.maxBlocks < best {
			best = slot.remote.maxBlocks
		}
	}
	return best
}

func (m *getLogsRangeMemory) noteLimit(upstreamId string, maxBlocks int64, now time.Time) (int64, bool) {
	return m.noteLimitWithTTL(upstreamId, maxBlocks, getLogsRangeLimitTTL, true, now)
}

func (m *getLogsRangeMemory) noteLimitWithTTL(upstreamId string, maxBlocks int64, ttl time.Duration, local bool, now time.Time) (int64, bool) {
	if upstreamId == "" || maxBlocks <= 0 || ttl <= 0 {
		return 0, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.limits == nil {
		m.limits = make(map[string]rangeLimitSlot, 8)
	}
	slot := m.limits[upstreamId]
	until := now.Add(ttl)

	target := &slot.remote
	if local {
		target = &slot.local
	}
	if target.maxBlocks > 0 && now.Before(target.until) {
		if target.maxBlocks < maxBlocks {
			// A looser observation must not refresh or extend an active tighter cap;
			// letting the tighter cap expire on its original TTL ensures automatic
			// recovery when a provider raises its limit.
			return target.maxBlocks, false
		}
		if target.maxBlocks == maxBlocks {
			nextUntil := until
			if !local && target.until.Before(nextUntil) {
				nextUntil = target.until
			}
			*target = learnedRangeLimit{maxBlocks: target.maxBlocks, until: nextUntil}
			m.limits[upstreamId] = slot
			return target.maxBlocks, false
		}
	}
	*target = learnedRangeLimit{maxBlocks: maxBlocks, until: until}
	m.limits[upstreamId] = slot
	return maxBlocks, true
}

func (m *getLogsRangeMemory) activeLocalLimits(now time.Time) []localRangeLimitSnapshot {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if len(m.limits) == 0 {
		return nil
	}
	out := make([]localRangeLimitSnapshot, 0, len(m.limits))
	for upID, slot := range m.limits {
		if slot.local.maxBlocks > 0 && now.Before(slot.local.until) {
			out = append(out, localRangeLimitSnapshot{
				upstreamId: upID,
				maxBlocks:  slot.local.maxBlocks,
				remaining:  slot.local.until.Sub(now),
			})
		}
	}
	return out
}

// LearnedGetLogsMaxRange implements evm.GetLogsRangeMemory.
func (n *Network) LearnedGetLogsMaxRange(upstreamId string) int64 {
	if n == nil || n.cfg == nil || n.cfg.Architecture != common.ArchitectureEvm {
		return 0
	}
	return n.getLogsMaxRange.learned(upstreamId, time.Now())
}

// NoteGetLogsRangeLimit implements evm.GetLogsRangeMemory.
func (n *Network) NoteGetLogsRangeLimit(upstreamId string, maxBlocks int64) {
	if n == nil || n.cfg == nil || n.cfg.Architecture != common.ArchitectureEvm {
		return
	}
	if applied, updated := n.getLogsMaxRange.noteLimit(upstreamId, maxBlocks, time.Now()); updated {
		if n.logger != nil {
			n.logger.Debug().
				Str("network", n.Label()).
				Str("upstream", upstreamId).
				Int64("maxBlocks", applied).
				Dur("ttl", getLogsRangeLimitTTL).
				Msg("eth_getLogs range memory: learned per-upstream max block range")
		}
		if n.healthHub != nil {
			if up := findNetworkUpstream(n, upstreamId); up != nil {
				n.healthHub.PublishRangeLimit(n.projectId, n.networkId, upstreamId, safeUpstreamKey(up), applied, getLogsRangeLimitTTL)
			}
		}
	}
}

// applyRemoteGetLogsRangeLimit records a deterministic range limit shared by a
// mesh peer using the configured remote TTL without re-publishing or echoing.
func (n *Network) applyRemoteGetLogsRangeLimit(upstreamId string, maxBlocks int64, ttl time.Duration) {
	if n == nil || n.cfg == nil || n.cfg.Architecture != common.ArchitectureEvm {
		return
	}
	n.getLogsMaxRange.noteLimitWithTTL(upstreamId, maxBlocks, ttl, false, time.Now())
}

func (n *Network) localGetLogsRangeLimits(now time.Time) []localRangeLimitSnapshot {
	if n == nil || n.cfg == nil || n.cfg.Architecture != common.ArchitectureEvm {
		return nil
	}
	return n.getLogsMaxRange.activeLocalLimits(now)
}
