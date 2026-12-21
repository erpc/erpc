package consensus

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/erpc/erpc/common"
	"github.com/rs/zerolog"
)

// responseGroup holds all responses that share the same hash.
type responseGroup struct {
	Hash    string
	Results []*execResult
	Count   int
	IsTie   bool // Flag to indicate a tie with another group

	ResponseType ResponseType
	ResponseSize int // Size of the largest result in the group

	// Cached largest result/error for quick access (prefer largest response even within same consensus group)
	LargestResult *common.NormalizedResponse
	// RepresentativeError is the error every winner rule returns for this group.
	// It is the member with the lowest upstream id (ties broken by attempt
	// index), never the first to arrive: a group can hold members whose codes or
	// messages differ — missing-data groups by verdict, and no group has ever
	// hashed the message — so picking by arrival made the client-visible error
	// depend on which upstream happened to answer first.
	RepresentativeError error
	// repKey is the sort key of the member RepresentativeError came from.
	repKey    representativeKey
	HasResult bool
}

// representativeKey orders a group's error members. Upstream id is the stable
// axis; attempt index only breaks ties when one upstream answered twice, and an
// unattributed result (no upstream) always loses to an attributed one.
type representativeKey struct {
	unattributed bool
	upstreamID   string
	index        int
}

func newRepresentativeKey(r *execResult) representativeKey {
	if r.Upstream == nil {
		return representativeKey{unattributed: true, index: r.Index}
	}
	return representativeKey{upstreamID: r.Upstream.Id(), index: r.Index}
}

func (k representativeKey) before(other representativeKey) bool {
	if k.unattributed != other.unattributed {
		return !k.unattributed
	}
	if k.upstreamID != other.upstreamID {
		return k.upstreamID < other.upstreamID
	}
	return k.index < other.index
}

func (g *responseGroup) participants() []common.ParticipantInfo {
	participants := make([]common.ParticipantInfo, 0, len(g.Results))
	for _, r := range g.Results {
		upsId := "n/a"
		if r.Upstream != nil {
			upsId = r.Upstream.Id()
		}
		participants = append(participants, common.ParticipantInfo{
			Upstream:   upsId,
			ResultHash: r.CachedHash,
			ErrSummary: common.ErrorSummary(r.Err),
		})
	}
	return participants
}

// consensusAnalysis contains the complete, one-time analysis of all collected responses.
type consensusAnalysis struct {
	config            *config
	groups            map[string]*responseGroup
	totalParticipants int
	// collectedResponses is the RAW response count before upstream
	// deduplication — the number of participant slots that have answered.
	// Use for "how many more can arrive" math; use totalParticipants for
	// vote counting.
	collectedResponses int
	// collectionSealed marks the bag round-complete for waivers even when
	// collectedResponses < maxParticipants. Only set when every participant
	// slot has produced a terminal acknowledgement — cancellation alone must
	// not seal (cancel-ignoring / already-buffered results can still arrive).
	collectionSealed  bool
	validParticipants int
	originalRequest   *common.NormalizedRequest
	leaderUpstream    common.Upstream
	method            string // The RPC method being called (e.g., "eth_getTransactionCount")

	// Cached computed values
	cachedBestNonEmpty *responseGroup
	cachedBestEmpty    *responseGroup
	cachedBestError    *responseGroup
	cachedBestByCount  *responseGroup
	cachedBestBySize   *responseGroup
	cachedValidGroups  []*responseGroup

	// evidence is the history-waiver evidence of the participants' chain
	// architecture, resolved on first use by historyEvidence.
	evidence         common.HistoryEvidence
	evidenceResolved bool

	// waiverBlocks memoizes waiverBlock per winning group: confirming a hash
	// lookup's block is a network probe, and one determineWinner can ask
	// for the same group more than once.
	waiverBlocks map[*responseGroup]waiverBlockProof
}

// historyEvidence is the history-waiver evidence of the architecture the
// participants' network id names, or nil when it has none: the waivers then
// fail closed. Every participant serves the request's one network.
func (a *consensusAnalysis) historyEvidence() common.HistoryEvidence {
	if a == nil {
		return nil
	}
	if a.evidenceResolved {
		return a.evidence
	}
	a.evidenceResolved = true
	for _, g := range a.groups {
		for _, r := range g.Results {
			if r != nil && r.Upstream != nil {
				a.evidence = common.HistoryEvidenceOfNetworkId(r.Upstream.NetworkId())
				return a.evidence
			}
		}
	}
	return nil
}

// upstreamsHistoryEvidence is the history-waiver evidence of the
// architecture the upstreams' network id names. Every upstream of a request
// serves its one network, so the first decides.
func upstreamsHistoryEvidence(ups []common.Upstream) common.HistoryEvidence {
	for _, u := range ups {
		if u != nil {
			return common.HistoryEvidenceOfNetworkId(u.NetworkId())
		}
	}
	return nil
}

func newConsensusAnalysis(lg *zerolog.Logger, ctx context.Context, config *config, responses []*execResult) *consensusAnalysis {
	analysis := &consensusAnalysis{
		config: config,
		groups: make(map[string]*responseGroup),
	}

	// Try to extract original request and compute leader upstream once
	if req, ok := ctx.Value(common.RequestContextKey).(*common.NormalizedRequest); ok && req != nil {
		analysis.originalRequest = req
		if method, err := req.Method(); err == nil {
			analysis.method = method
		}
		if net := req.Network(); net != nil && net.Architecture() == common.ArchitectureEvm {
			// The request's Head.Leader: within reach of its Latest (#1154).
			analysis.leaderUpstream = common.EvmHeadOf(net, ctx, req).Leader
		}
	}

	// Classify and hash all responses first so deduplication can rank them.
	// When multiple participants return byte-for-byte identical large payloads
	// (>= 4 KiB) for the same method, reuse the already-validated canonical
	// hash from the first matching response in this round instead of re-scanning
	// the same bytes. Classification (resultResponseType, tx broadcast checks,
	// size) still runs fresh on every response.
	const rawReuseThreshold = 4096
	type hashedRaw struct {
		method string
		raw    []byte
		hash   string
	}
	var seenRaw []hashedRaw
	for _, r := range responses {
		method := resolveResponseMethod(r, ctx, analysis.method)
		var raw []byte
		if r.Err == nil && r.Result != nil {
			if jr := resultToJsonRpcResponse(r.Result, ctx); jr != nil {
				raw = jr.GetResultBytes()
			}
		}
		reusedHash := ""
		if len(raw) >= rawReuseThreshold && len(seenRaw) > 0 {
			for i := range seenRaw {
				if seenRaw[i].method == method && len(seenRaw[i].raw) == len(raw) && bytes.Equal(seenRaw[i].raw, raw) {
					reusedHash = seenRaw[i].hash
					break
				}
			}
		}
		classifyResponseWithMethod(r, ctx, config, method, reusedHash)
		if reusedHash == "" && len(raw) >= rawReuseThreshold && r.CachedHash != "" && r.CachedResponseType != ResponseTypeInfrastructureError {
			seenRaw = append(seenRaw, hashedRaw{method: method, raw: raw, hash: r.CachedHash})
		}
	}

	// Deduplicate by upstream ID: hedge/retry can reselect an upstream that
	// already produced a response for another participant slot, and a single
	// node must not vote twice toward agreementThreshold. Keep the most
	// useful response per upstream (see responseTypeVoteRank); participant
	// counts below reflect distinct upstreams only.
	analysis.collectedResponses = len(responses)
	responses = dedupeByUpstream(responses)
	analysis.totalParticipants = len(responses)

	// Group all responses
	for _, r := range responses {
		if r.CachedResponseType != ResponseTypeInfrastructureError {
			analysis.validParticipants++
		}

		group, exists := analysis.groups[r.CachedHash]
		if !exists {
			group = &responseGroup{
				Hash:         r.CachedHash,
				ResponseType: r.CachedResponseType,
				ResponseSize: r.CachedResponseSize,
			}
			analysis.groups[r.CachedHash] = group
		}

		group.Count++
		group.Results = append(group.Results, r)
		// Track the largest successful response in the group
		if r.Err == nil {
			if !group.HasResult {
				// First successful response in this group
				group.LargestResult = r.Result
				group.ResponseSize = r.CachedResponseSize
				group.RepresentativeError = nil
				group.HasResult = true
			} else if r.CachedResponseSize > group.ResponseSize {
				// Found a larger response in the same consensus group
				group.LargestResult = r.Result
				group.ResponseSize = r.CachedResponseSize
			}
		} else if key := newRepresentativeKey(r); group.RepresentativeError == nil || key.before(group.repKey) {
			group.RepresentativeError = r.Err
			group.repKey = key
		}
	}

	// After grouping, compute tie flags among valid groups by response type (exclude infrastructure errors)
	if len(analysis.groups) > 1 {
		countsByType := make(map[ResponseType]map[int]int)
		for _, g := range analysis.groups {
			if g.ResponseType == ResponseTypeInfrastructureError {
				continue
			}
			if _, ok := countsByType[g.ResponseType]; !ok {
				countsByType[g.ResponseType] = make(map[int]int)
			}
			countsByType[g.ResponseType][g.Count]++
		}
		for _, g := range analysis.groups {
			if g.ResponseType == ResponseTypeInfrastructureError {
				g.IsTie = false
				continue
			}
			g.IsTie = countsByType[g.ResponseType][g.Count] > 1
		}
	}

	// Pre-populate all cached accessors so the struct is effectively
	// immutable after construction. This is critical: after the analyzer
	// goroutine sends the outcome to the caller via outcomeCh (see
	// executor.go runAnalyzer), both goroutines may read the analysis
	// concurrently. Lazy-init under concurrent reads would be a data race.
	analysis.getValidGroups()
	analysis.getBestNonEmpty()
	analysis.getBestEmpty()
	analysis.getBestError()
	analysis.getBestByCount()
	analysis.getBestBySize()

	return analysis
}

// responseTypeVoteRank orders response types by their usefulness as a
// consensus vote: a real result beats a consensus-valid error, which beats
// an infrastructure error. Used by dedupeByUpstream to pick which of an
// upstream's duplicate responses keeps its vote, and by SlotVoteRank.
func responseTypeVoteRank(rt ResponseType) int {
	switch rt {
	case ResponseTypeNonEmpty:
		return 3
	case ResponseTypeEmpty:
		return 2
	case ResponseTypeConsensusError:
		return 1
	default: // ResponseTypeInfrastructureError
		return 0
	}
}

// dedupeByUpstream returns responses with at most one entry per upstream ID
// so a single upstream reselected via hedge/retry counts only once toward
// consensus. Responses must already be classified. The best-ranked response
// wins (e.g. a valid result from a later slot replaces an earlier
// infrastructure error from the same upstream); on equal rank the LAST
// arrival wins — a node answering twice at the chain tip may see advanced
// state, and its latest answer is its vote (keeping the first would drop a
// fresher vote that agrees with the eventual winner and manufacture a
// dispute). The kept entry stays at its first-seen position so arrival
// order is preserved. Responses without an upstream are kept as-is.
// Dropped responses are not released here: the executor's release path
// iterates the raw responses slice and covers them.
func dedupeByUpstream(responses []*execResult) []*execResult {
	byUpstream := make(map[string]int, len(responses)) // upstream ID -> index in out
	out := make([]*execResult, 0, len(responses))
	for _, r := range responses {
		if r.Upstream == nil {
			out = append(out, r)
			continue
		}
		id := r.Upstream.Id()
		if i, seen := byUpstream[id]; seen {
			if responseTypeVoteRank(r.CachedResponseType) >= responseTypeVoteRank(out[i].CachedResponseType) {
				out[i] = r
			}
			continue
		}
		byUpstream[id] = len(out)
		out = append(out, r)
	}
	return out
}

// hasRemaining reports whether more responses can still arrive this round.
// It compares against the RAW collected count, not the deduplicated
// totalParticipants: a deduplicated duplicate consumed a participant slot —
// counting it as still-arriving capacity would suppress short-circuits (and
// hold composition-dispute rounds open) after every slot already answered.
//
// A sealed collection reports false even when collectedResponses <
// maxParticipants — used only when every slot has already acknowledged.
func (a *consensusAnalysis) hasRemaining() bool {
	if a == nil || a.collectionSealed {
		return false
	}
	return a.config.maxParticipants > a.collectedResponses
}

// sealCollection marks the response bag final for waiver evaluation.
// Callers must only seal after every participant slot has produced a
// terminal result/acknowledgement — not merely after cancelling stragglers.
func (a *consensusAnalysis) sealCollection() {
	if a != nil {
		a.collectionSealed = true
	}
}

func (a *consensusAnalysis) participants() []common.ParticipantInfo {
	participants := make([]common.ParticipantInfo, 0, len(a.groups))
	for _, group := range a.groups {
		participants = append(participants, group.participants()...)
	}
	return participants
}

// groupOf returns the response group that produced the winner's result or
// error, matching by pointer identity. Returns nil for synthesized winners
// (dispute/low-participants errors constructed by rules have no backing
// group).
func (a *consensusAnalysis) groupOf(sr *slotResult) *responseGroup {
	if sr == nil {
		return nil
	}
	for _, g := range a.groups {
		if sr.Error != nil && g.RepresentativeError == sr.Error {
			return g
		}
		for _, r := range g.Results {
			if r == nil {
				continue
			}
			if (sr.Result != nil && r.Result == sr.Result) ||
				(sr.Error != nil && r.Err == sr.Error) {
				return g
			}
		}
	}
	return nil
}

// getValidGroups returns all groups of non-empty, empty, or valid consensus errors, skipping infrastructure errors
func (a *consensusAnalysis) getValidGroups() []*responseGroup {
	if a.cachedValidGroups == nil {
		a.cachedValidGroups = make([]*responseGroup, 0, len(a.groups))
		for _, group := range a.groups {
			if group.ResponseType != ResponseTypeInfrastructureError {
				a.cachedValidGroups = append(a.cachedValidGroups, group)
			}
		}
	}
	return a.cachedValidGroups
}

// getBestNonEmpty returns the best non-empty group (cached)
func (a *consensusAnalysis) getBestNonEmpty() *responseGroup {
	if a.cachedBestNonEmpty == nil {
		var best *responseGroup
		for _, group := range a.groups {
			if group.ResponseType != ResponseTypeNonEmpty {
				continue
			}
			if best == nil || group.Count > best.Count || (group.Count == best.Count && group.ResponseSize > best.ResponseSize) {
				best = group
			}
		}
		a.cachedBestNonEmpty = best
	}
	return a.cachedBestNonEmpty
}

// getBestEmpty returns the best empty group (cached)
func (a *consensusAnalysis) getBestEmpty() *responseGroup {
	if a.cachedBestEmpty == nil {
		var best *responseGroup
		for _, group := range a.groups {
			if group.ResponseType == ResponseTypeEmpty {
				if best == nil {
					best = group
					continue
				}
				if group.Count > best.Count {
					best = group
				}
			}
		}
		a.cachedBestEmpty = best
	}
	return a.cachedBestEmpty
}

// getBestError returns the best error group (cached)
func (a *consensusAnalysis) getBestError() *responseGroup {
	if a.cachedBestError == nil {
		var best *responseGroup
		for _, group := range a.groups {
			if group.ResponseType == ResponseTypeConsensusError || group.ResponseType == ResponseTypeInfrastructureError {
				if best == nil {
					best = group
					continue
				}
				if group.Count > best.Count {
					best = group
				}
			}
		}
		a.cachedBestError = best
	}
	return a.cachedBestError
}

// getBestByCount returns the group with highest count (cached)
func (a *consensusAnalysis) getBestByCount() *responseGroup {
	if a.cachedBestByCount == nil && len(a.groups) > 0 {
		var best *responseGroup
		for _, group := range a.groups {
			if best == nil || group.Count > best.Count {
				best = group
			}
		}
		a.cachedBestByCount = best
	}
	return a.cachedBestByCount
}

// getBestBySize returns the largest non-empty group (cached)
func (a *consensusAnalysis) getBestBySize() *responseGroup {
	if a.cachedBestBySize == nil {
		var best *responseGroup
		for _, group := range a.groups {
			if group.ResponseType == ResponseTypeNonEmpty && (best == nil || group.ResponseSize > best.ResponseSize) {
				best = group
			}
		}
		a.cachedBestBySize = best
	}
	return a.cachedBestBySize
}

// isLowParticipants checks if we have insufficient participants
func (a *consensusAnalysis) isLowParticipants(threshold int) bool {
	return a.validParticipants < threshold
}

// getLeaderGroupNonError returns the response group that contains the leader upstream with a non-error response (non-empty or empty).
func (a *consensusAnalysis) getLeaderGroupNonError() *responseGroup {
	if a.leaderUpstream == nil {
		return nil
	}
	for _, group := range a.groups {
		if group.ResponseType == ResponseTypeConsensusError || group.ResponseType == ResponseTypeInfrastructureError {
			continue
		}
		for _, r := range group.Results {
			if r != nil && r.Upstream != nil && r.Err == nil {
				if r.Upstream == a.leaderUpstream {
					return group
				}
			}
		}
	}
	return nil
}

// getLeaderGroupAny returns the response group that contains the leader upstream for any valid response
// (non-empty, empty, or consensus-valid error). Infrastructure errors are ignored since they are not
// meaningful consensus responses.
func (a *consensusAnalysis) getLeaderGroupAny() *responseGroup {
	if a.leaderUpstream == nil {
		return nil
	}
	// search valid groups only (exclude infrastructure errors)
	for _, group := range a.getValidGroups() {
		for _, r := range group.Results {
			if r != nil && r.Upstream != nil && r.Upstream == a.leaderUpstream {
				return group
			}
		}
	}
	return nil
}

// getLeaderFirstErrorIncludingInfra returns the leader's first error from any group,
// including infrastructure errors. Used by leader-preferring behaviors that must
// return the leader's error even when it isn't a consensus-valid error.
func (a *consensusAnalysis) getLeaderFirstErrorIncludingInfra() error {
	if a.leaderUpstream == nil {
		return nil
	}
	for _, group := range a.groups {
		if group == nil || group.RepresentativeError == nil {
			// Fast path: skip groups without cached error
			// Still scan results in case RepresentativeError isn't populated
		}
		for _, r := range group.Results {
			if r != nil && r.Upstream != nil && r.Upstream == a.leaderUpstream && r.Err != nil {
				return r.Err
			}
		}
	}
	return nil
}

// --- Helper and Utility Functions ---

// isClientLimitExceededError reports whether err is -38026
// (ClientLimitExceededError), a local node limit such as --rpc.gascap rather
// than chain state. It must neither count as a consensus vote nor collide with
// generic infrastructure timeouts in the all-infrastructure fallback.
func isClientLimitExceededError(err error) bool {
	var jre *common.ErrJsonRpcExceptionInternal
	return errors.As(err, &jre) && jre.NormalizedCode() == -38026
}

// isConsensusValidError checks if an error can be part of consensus (e.g., EVM revert).
// Local node limit refusals (-38026) do not vote so low-cap nodes cannot outvote
// a participant capable of running the request; other execution exceptions
// (including network-retryable broadcast reverts) keep their existing vote.
func isConsensusValidError(err error) bool {
	return common.HasErrorCode(err, common.ErrCodeEndpointExecutionException) &&
		!isClientLimitExceededError(err)
}

// isAgreedUponError checks for errors that are not execution-related but can be agreed upon (e.g., invalid params).
func isAgreedUponError(err error) bool {
	return common.HasErrorCode(err,
		common.ErrCodeEndpointClientSideException,
		common.ErrCodeEndpointResponseTooLarge,
		common.ErrCodeEndpointUnsupported,
		common.ErrCodeEndpointMissingData,
	)
}

// errorToConsensusHash generates a comparable hash from an error.
//
// Missing-data errors hash by verdict, not by number. A provider's JSON-RPC code
// for "I do not have this" reports its own storage layout, not the chain: agave
// answers a permanently absent slot with -32007 when check_blockstore_root
// settles it locally and -32009 when check_bigtable_result had to ask long-term
// storage, and answers a block it cannot serve with -32001 when its ledger was
// pruned below the slot and -32004 when the slot is above its rooted tip. Two
// honest upstreams therefore landed in different groups and disputed under
// returnError, which is the one outcome neither of them claimed.
//
// EVM is unaffected in practice: every EVM missing-data site already normalizes
// to JsonRpcErrorMissingData, so those responses shared a group before this and
// share one now.
func errorToConsensusHash(err error) string {
	if err == nil {
		return ""
	}
	hash := "error:generic"
	var jre *common.ErrJsonRpcExceptionInternal
	switch {
	case common.HasErrorCode(err, common.ErrCodeEndpointMissingData):
		hash = "missingdata"
	case common.HasErrorCode(err, common.ErrCodeEndpointResponseTooLarge):
		hash = string(common.ErrCodeEndpointResponseTooLarge)
	case errors.As(err, &jre):
		hash = fmt.Sprintf("jsonrpc:%d", jre.NormalizedCode())
	default:
		if se, ok := err.(common.StandardError); ok {
			if base := se.Base(); base != nil {
				hash = string(base.Code)
			}
		}
	}
	// "Skipped for good" and "not indexed yet" are opposite claims about whether
	// asking again can help. One group would hand the caller whichever arrived
	// first, so permanence stays part of the key and the two dispute instead.
	if common.IsPermanentlyMissingData(err) {
		hash += ":permanent"
	}
	return hash
}

// resultToJsonRpcResponse safely converts a result to a JsonRpcResponse.
func resultToJsonRpcResponse(result *common.NormalizedResponse, ctx context.Context) *common.JsonRpcResponse {
	if result == nil {
		return nil
	}
	jr, _ := result.JsonRpcResponse(ctx)
	return jr
}

func resolveResponseMethod(r *execResult, ctx context.Context, fallback string) string {
	if r != nil && r.Result != nil {
		if req := r.Result.Request(); req != nil {
			if method, err := req.Method(); err == nil && method != "" {
				return method
			}
		}
	}
	if fallback != "" {
		return fallback
	}
	if ctx != nil {
		if originalReq, ok := ctx.Value(common.RequestContextKey).(*common.NormalizedRequest); ok && originalReq != nil {
			if method, err := originalReq.Method(); err == nil {
				return method
			}
		}
	}
	return ""
}

// classifyAndHashResponse computes and caches the response type, hash, and size for a result.
func classifyAndHashResponse(r *execResult, ctx context.Context, config *config) {
	classifyResponseWithMethod(r, ctx, config, resolveResponseMethod(r, ctx, ""), "")
}

func classifyResponseWithMethod(r *execResult, ctx context.Context, config *config, method string, precomputedHash string) {
	if r.Err != nil {
		// ErrUpstreamsExhausted means no upstream was reachable — always infrastructure.
		// Its Cause wraps the shared ErrorsByUpstream map which may contain errors from
		// other consensus participants (e.g. execution reverts). Without this guard,
		// HasErrorCode traversal would find those foreign errors and misclassify this
		// as a consensus-valid response, creating phantom voting groups.
		if common.HasErrorCode(r.Err, common.ErrCodeUpstreamsExhausted) {
			r.CachedResponseType = ResponseTypeInfrastructureError
			r.CachedHash = "error:exhausted"
			r.CachedResponseSize = 0
			return
		}

		r.CachedResponseType = errorResponseType(r.Err)
		r.CachedHash, _ = resultOrErrorToHash(r, ctx, config)
		if r.CachedHash == "" {
			if isClientLimitExceededError(r.Err) {
				r.CachedHash = "error:client_limit_exceeded"
			} else {
				r.CachedHash = "error:generic"
			}
		}
		r.CachedResponseSize = 0
		return
	}

	// Successful response
	jr := resultToJsonRpcResponse(r.Result, ctx)
	if jr == nil {
		r.CachedResponseType = ResponseTypeInfrastructureError
		r.CachedHash = "error:generic"
		return
	}

	// Exclude malformed transaction broadcast acknowledgments BEFORE canonical
	// hashing so an oversized hash with a leading zero (e.g. 65 hex digits)
	// cannot collide with the valid 64-digit hash under quantity normalization,
	// poison the group's ResponseType/LargestResult, or meet agreementThreshold.
	if isTxBroadcastMethod(method) && !isValidTxBroadcastAck(method, r.Result) {
		r.CachedResponseType = ResponseTypeInfrastructureError
		r.CachedHash = "error:malformed_broadcast_ack"
		r.CachedResponseSize = 0
		return
	}

	r.CachedResponseType = resultResponseType(ctx, r.Result)

	if size, err := jr.Size(ctx); err == nil {
		r.CachedResponseSize = size
	}

	if precomputedHash != "" {
		r.CachedHash = precomputedHash
		return
	}

	r.CachedHash, _ = resultOrErrorToHash(r, ctx, config)
	if r.CachedHash == "" {
		r.CachedResponseType = ResponseTypeInfrastructureError
		r.CachedHash = "error:generic"
	}
}

// errorResponseType classifies an error answer that is not
// ErrUpstreamsExhausted. Agreed-upon JSON-RPC errors and execution
// exceptions are consensus-valid errors. Only true infrastructure issues
// (like timeouts, network/server failures) are infrastructure errors.
func errorResponseType(err error) ResponseType {
	if isConsensusValidError(err) || isAgreedUponError(err) {
		return ResponseTypeConsensusError
	}
	return ResponseTypeInfrastructureError
}

// resultResponseType classifies a result whose JSON-RPC body parsed using
// semantic ResultPresence:
//   - ResultPresent (including valid scalar zeros "0x0", "0x", 0, false) ->
//     ResponseTypeNonEmpty so PreferNonEmpty never overrides a valid zero majority.
//   - ResultAbsent ("null") -> ResponseTypeEmpty.
//   - ResultEmptySet ("[]" on collection methods) -> ResponseTypeNonEmpty when
//     it is a block-collection array backed by a verified empty header;
//     otherwise ResponseTypeEmpty (while keeping a distinct canonical hash "[]"
//     that never collides with "null").
func resultResponseType(ctx context.Context, result *common.NormalizedResponse) ResponseType {
	if result == nil {
		return ResponseTypeEmpty
	}
	if req := result.Request(); req != nil {
		if method, err := req.Method(); err == nil && isTxBroadcastMethod(method) {
			if isValidTxBroadcastAck(method, result) {
				return ResponseTypeNonEmpty
			}
			return ResponseTypeInfrastructureError
		}
	}
	switch result.ResultPresence(ctx) {
	case common.ResultPresent:
		return ResponseTypeNonEmpty
	case common.ResultEmptySet:
		if req := result.Request(); req != nil {
			if method, err := req.Method(); err == nil && common.IsEmptyBlockProvableMethod(method) && common.HasVerifiedEmptyBlock(req) {
				return ResponseTypeNonEmpty
			}
		}
		return ResponseTypeEmpty
	default:
		return ResponseTypeEmpty
	}
}

// SlotVoteRank ranks one answer of a consensus slot by its value as a vote,
// as classifyAndHashResponse and responseTypeVoteRank rank it. An answer
// from no upstream at all (ErrUpstreamsExhausted, ErrNoUpstreamsLeftToSelect)
// ranks below every upstream's own answer.
func SlotVoteRank(ctx context.Context, result *common.NormalizedResponse, err error) int {
	if err != nil {
		if common.HasErrorCode(err, common.ErrCodeUpstreamsExhausted, common.ErrCodeNoUpstreamsLeftToSelect) {
			return -1
		}
		return responseTypeVoteRank(errorResponseType(err))
	}
	if resultToJsonRpcResponse(result, ctx) == nil {
		return responseTypeVoteRank(ResponseTypeInfrastructureError)
	}
	return responseTypeVoteRank(resultResponseType(ctx, result))
}

// resultOrErrorToHash computes a hash for a result, considering both success and error cases.
func resultOrErrorToHash(r *execResult, ctx context.Context, config *config) (string, error) {
	if r.Err != nil {
		if isConsensusValidError(r.Err) || isAgreedUponError(r.Err) {
			return errorToConsensusHash(r.Err), nil
		}
		return "", errNotConsensusValid // Infrastructure errors are not hashed for consensus
	}

	// Successful result
	jr := resultToJsonRpcResponse(r.Result, ctx)
	if jr == nil {
		return "", errNoJsonRpcResponse
	}

	method := ""
	if r.Result != nil {
		if req := r.Result.Request(); req != nil {
			method, _ = req.Method()
		}
	}
	if method == "" && ctx != nil {
		if originalReq, ok := ctx.Value(common.RequestContextKey).(*common.NormalizedRequest); ok && originalReq != nil {
			method, _ = originalReq.Method()
		}
	}

	if config.ignoreFields != nil && method != "" {
		if fields, ok := methodFields(config.ignoreFields, method); ok {
			return jr.CanonicalHashWithIgnoredFieldsForMethod(method, fields, ctx)
		}
	}
	return jr.CanonicalHashForMethod(method, ctx)
}
