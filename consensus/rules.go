package consensus

import (
	"context"
	"math/big"

	"github.com/erpc/erpc/common"
)

// consensusRule represents a single consensus decision rule
type consensusRule struct {
	Description string
	Condition   func(a *consensusAnalysis) bool
	Action      func(a *consensusAnalysis) *slotResult
}

type shortCircuitRule struct {
	Description string
	Reason      string
	Condition   func(winner *slotResult, a *consensusAnalysis) bool
}

// isTxBroadcastMethod reports whether a method is a transaction
// broadcast, where any single valid response (tx hash / signature) is
// sufficient — the transaction propagates through the network on its
// own, so waiting for agreement only adds duplicate broadcasts.
// Covers EVM eth_sendRawTransaction and the SVM equivalents
// (sendTransaction plus its sendRawTransaction alias).
//
// Matched case-insensitively to agree with dispatch (architecture/*/hooks.go),
// so the exemption never turns on the casing the client happened to send.
func isTxBroadcastMethod(method string) bool {
	return common.IsTxBroadcastMethod(method)
}

// isValidTxBroadcastAck reports whether res carries a protocol-valid broadcast
// acknowledgment (32-byte non-zero EVM tx hash or 64-byte decoded base58 SVM
// signature).
func isValidTxBroadcastAck(method string, res *common.NormalizedResponse) bool {
	if res == nil {
		return false
	}
	jr := resultToJsonRpcResponse(res, context.Background())
	if jr == nil {
		return false
	}
	return common.IsValidTxBroadcastAck(method, jr.GetResultBytes())
}

// consensusRules defines all consensus rules in priority order
// Rules are evaluated from most specific/nuanced to most generic, and ideally those that error must come before those that return a result.
var consensusRules = []consensusRule{
	// Tx broadcasts (eth_sendRawTransaction / SVM sendTransaction): return
	// first valid tx hash/signature immediately. For transaction
	// broadcasting, we don't need consensus - any single valid response is
	// sufficient because the transaction will propagate through the network.
	{
		Description: "tx broadcast: return first valid tx hash/signature response",
		Condition: func(a *consensusAnalysis) bool {
			if !isTxBroadcastMethod(a.method) {
				return false
			}
			// Check if we have any protocol-valid tx hash/signature acknowledgment.
			for _, g := range a.groups {
				if g.ResponseType == ResponseTypeNonEmpty && g.Count >= 1 && isValidTxBroadcastAck(a.method, g.LargestResult) {
					return true
				}
			}
			return false
		},
		Action: func(a *consensusAnalysis) *slotResult {
			// Return the first protocol-valid tx hash/signature response.
			for _, g := range a.groups {
				if g.ResponseType == ResponseTypeNonEmpty && g.LargestResult != nil && isValidTxBroadcastAck(a.method, g.LargestResult) {
					return &slotResult{
						Result: g.LargestResult,
					}
				}
			}
			// Shouldn't reach here since condition already verified, but fallback to dispute
			return &slotResult{
				Error: common.NewErrConsensusDispute(
					"no valid tx hash response found",
					a.participants(),
					nil,
				),
			}
		},
	},
	// PreferHighestValueFor: when configured for this method, return the response with highest field values
	// that meets the agreementThreshold. This rule takes precedence over all other consensus rules.
	{
		Description: "prefer-highest-value-for: return highest value where at least agreementThreshold upstreams agree",
		Condition: func(a *consensusAnalysis) bool {
			// Check if this method has preferHighestValueFor configured
			fields, ok := methodFields(a.config.preferHighestValueFor, a.method)
			if !ok || len(fields) == 0 {
				return false
			}
			// Only match if at least one valid group has extractable values
			for _, group := range a.getValidGroups() {
				if group.LargestResult != nil {
					if extractFieldValues(group.LargestResult, fields) != nil {
						return true
					}
				}
			}
			return false // No extractable values, fall through to other rules
		},
		Action: func(a *consensusAnalysis) *slotResult {
			fields, _ := methodFields(a.config.preferHighestValueFor, a.method)
			threshold := a.config.agreementThreshold
			if threshold < 1 {
				threshold = 1
			}

			// Group responses by their numeric value (not by hash).
			// This handles cases where same value has different JSON formatting.
			type valueGroup struct {
				values       []*big.Int
				count        int
				response     *common.NormalizedResponse
				responseSize int
			}
			valueGroups := make(map[string]*valueGroup) // key is string representation of values

			for _, group := range a.getValidGroups() {
				for _, result := range group.Results {
					if result == nil || result.Result == nil || result.Err != nil {
						continue
					}
					values := extractFieldValues(result.Result, fields)
					if values == nil {
						continue
					}
					// Create a key from the values for grouping
					key := valuesToKey(values)
					if vg, exists := valueGroups[key]; exists {
						vg.count++
						// Keep the largest response in case of ties
						if result.CachedResponseSize > vg.responseSize {
							vg.response = result.Result
							vg.responseSize = result.CachedResponseSize
						}
					} else {
						valueGroups[key] = &valueGroup{
							values:       values,
							count:        1,
							response:     result.Result,
							responseSize: result.CachedResponseSize,
						}
					}
				}
			}

			// Find the highest value that meets the threshold
			var best *valueGroup
			for _, vg := range valueGroups {
				if vg.count < threshold {
					continue // Doesn't meet minimum agreement
				}
				if best == nil || compareValueChains(vg.values, best.values) > 0 {
					best = vg
				}
			}

			if best != nil {
				return &slotResult{
					Result: best.response,
				}
			}

			// No value met the threshold - return dispute error
			return &slotResult{
				Error: common.NewErrConsensusDispute(
					"no value met agreement threshold for highest-value comparison",
					a.participants(),
					nil,
				),
			}
		},
	},
	// BlockHeadLeader: OnlyBlockHeadLeader behavior for disputes
	{
		Description: "only-block-head-leader on dispute: prefer leader; non-error if available else leader error",
		Condition: func(a *consensusAnalysis) bool {
			if a.config.disputeBehavior != common.ConsensusDisputeBehaviorOnlyBlockHeadLeader {
				return false
			}
			// Trigger only when we do not already have a valid group meeting threshold (i.e., dispute path)
			var bestValid *responseGroup
			for _, g := range a.getValidGroups() {
				if bestValid == nil || g.Count > bestValid.Count {
					bestValid = g
				}
			}
			if bestValid != nil && bestValid.Count >= a.config.agreementThreshold {
				return false
			}
			// Always handle in dispute mode; action decides whether to return leader result or leader error
			return true
		},
		Action: func(a *consensusAnalysis) *slotResult {
			if g := a.getLeaderGroupNonError(); g != nil {
				return &slotResult{Result: g.LargestResult}
			}
			// If leader exists but only has an error, return that error (prefer leader strictly),
			// including infrastructure errors.
			if err := a.getLeaderFirstErrorIncludingInfra(); err != nil {
				return &slotResult{Error: err}
			}
			return &slotResult{
				Error: common.NewErrConsensusDispute("not enough agreement among responses", a.participants(), nil),
			}
		},
	},
	// BlockHeadLeader: OnlyBlockHeadLeader behavior for low participants
	{
		Description: "only-block-head-leader on low participants: select leader's non-error result if available",
		Condition: func(a *consensusAnalysis) bool {
			if a.config.lowParticipantsBehavior != common.ConsensusLowParticipantsBehaviorOnlyBlockHeadLeader {
				return false
			}
			if !a.isLowParticipants(a.config.agreementThreshold) {
				return false
			}
			// Trigger for any low participants case under OnlyBlockHeadLeader; action will decide outcome
			return true
		},
		Action: func(a *consensusAnalysis) *slotResult {
			if g := a.getLeaderGroupNonError(); g != nil {
				return &slotResult{Result: g.LargestResult}
			}
			// If the leader's own response is a consensus error, return that error.
			// RepresentativeError is the lowest upstream id in the group, and a
			// missing-data group can hold different codes and messages, so it is
			// not the leader's. Infrastructure errors stay on the low-participants
			// path: getLeaderGroupAny does not search those groups.
			if gAny := a.getLeaderGroupAny(); gAny != nil {
				for _, r := range gAny.Results {
					if r != nil && r.Upstream == a.leaderUpstream && r.Err != nil {
						return &slotResult{Error: r.Err}
					}
				}
			}
			return &slotResult{
				Error: common.NewErrConsensusLowParticipants("not enough participants", a.participants(), nil),
			}
		},
	},
	// BlockHeadLeader: PreferBlockHeadLeader behavior for dispute/low participants – prefer leader group if exists, else fallback
	{
		Description: "prefer-block-head-leader: prefer leader's non-error group when no threshold winner",
		Condition: func(a *consensusAnalysis) bool {
			preferDispute := a.config.disputeBehavior == common.ConsensusDisputeBehaviorPreferBlockHeadLeader
			preferLow := a.config.lowParticipantsBehavior == common.ConsensusLowParticipantsBehaviorPreferBlockHeadLeader && a.isLowParticipants(a.config.agreementThreshold)
			if !(preferDispute || preferLow) {
				return false
			}
			// Apply only when there is no valid group meeting threshold
			var bestValid *responseGroup
			for _, g := range a.getValidGroups() {
				if bestValid == nil || g.Count > bestValid.Count {
					bestValid = g
				}
			}
			if bestValid != nil && bestValid.Count >= a.config.agreementThreshold {
				return false
			}
			// Prefer leader group if available; otherwise let subsequent rules (accept-most-common) handle
			return a.getLeaderGroupNonError() != nil
		},
		Action: func(a *consensusAnalysis) *slotResult {
			if g := a.getLeaderGroupNonError(); g != nil {
				return &slotResult{Result: g.LargestResult}
			}
			return &slotResult{
				Error: common.NewErrConsensusDispute("not enough agreement among responses", a.participants(), nil),
			}
		},
	},
	// PreferLargerResponses + AcceptMostCommon: when no group meets threshold, choose the largest non-empty
	{
		Description: "prefer-larger + accept-most-common: choose largest non-empty below threshold",
		Condition: func(a *consensusAnalysis) bool {
			if !a.config.preferLargerResponses {
				return false
			}
			// Apply only when AcceptMostCommon is active in the current context
			isDisputeAcceptMost := a.config.disputeBehavior == common.ConsensusDisputeBehaviorAcceptMostCommonValidResult
			isLowParticipantsAcceptMost := a.config.lowParticipantsBehavior == common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult && a.isLowParticipants(a.config.agreementThreshold)
			if !(isDisputeAcceptMost || isLowParticipantsAcceptMost) {
				return false
			}
			best := a.getBestByCount()
			return best == nil || best.Count < a.config.agreementThreshold
		},
		Action: func(a *consensusAnalysis) *slotResult {
			largest := a.getBestBySize()
			if largest != nil {
				return &slotResult{Result: largest.LargestResult}
			}
			return &slotResult{
				Error: common.NewErrConsensusDispute("not enough agreement among responses", a.participants(), nil),
			}
		},
	},
	// AcceptMostCommon + PreferNonEmpty: even if empty or consensus error meets threshold, choose best non-empty
	{
		Description: "accept-most-common + prefer-non-empty: choose non-empty even if empty or error meets threshold",
		Condition: func(a *consensusAnalysis) bool {
			if !a.config.preferNonEmpty {
				return false
			}
			// Active only when AcceptMostCommon is in effect for the current context
			isDisputeAcceptMost := a.config.disputeBehavior == common.ConsensusDisputeBehaviorAcceptMostCommonValidResult
			isLowParticipantsAcceptMost := a.config.lowParticipantsBehavior == common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult && a.isLowParticipants(a.config.agreementThreshold)
			if !(isDisputeAcceptMost || isLowParticipantsAcceptMost) {
				return false
			}
			// Gate on the counts, not on getBestByCount(): on equal counts Go map
			// iteration can return the non-empty as "best", which would skip this
			// rule and let the generic threshold winner randomly pick empty (flake
			// on tied above-threshold empty vs non-empty groups).
			//
			// Only fire while an empty/error group at threshold is at least tied
			// with the leading non-empty. When a non-empty group strictly leads by
			// count there is nothing to rescue here, and firing would pick that
			// group by count — overriding PreferLargerResponses, which the later
			// rules honour.
			bestEmptyOrErrAbove := 0
			bestNonEmptyCount := 0
			for _, g := range a.groups {
				switch g.ResponseType {
				case ResponseTypeNonEmpty:
					if g.Count > bestNonEmptyCount {
						bestNonEmptyCount = g.Count
					}
				case ResponseTypeEmpty, ResponseTypeConsensusError:
					if g.Count >= a.config.agreementThreshold && g.Count > bestEmptyOrErrAbove {
						bestEmptyOrErrAbove = g.Count
					}
				}
			}
			return bestEmptyOrErrAbove > 0 && bestNonEmptyCount > 0 && bestEmptyOrErrAbove >= bestNonEmptyCount
		},
		Action: func(a *consensusAnalysis) *slotResult {
			var bestNonEmpty *responseGroup
			for _, g := range a.groups {
				if g.ResponseType == ResponseTypeNonEmpty && (bestNonEmpty == nil || g.Count > bestNonEmpty.Count || (g.Count == bestNonEmpty.Count && g.ResponseSize > bestNonEmpty.ResponseSize)) {
					bestNonEmpty = g
				}
			}
			if bestNonEmpty != nil {
				return &slotResult{Result: bestNonEmpty.LargestResult}
			}
			return &slotResult{
				Error: common.NewErrConsensusDispute("not enough agreement among responses", a.participants(), nil),
			}
		},
	},
	// When multiple groups meet threshold but there is a tie and no explicit preference, dispute
	// This must come before the generic threshold winner rule. We consider ties only among non-empty
	// and empty groups; if any consensus-valid error group meets threshold, let the generic rule handle it.
	{
		Description: "dispute when there is a tie at or above threshold without preference",
		Condition: func(a *consensusAnalysis) bool {
			if a.config.preferNonEmpty { // preference exists; let other rules handle
				return false
			}
			if a.config.preferLargerResponses {
				return false
			}
			validGroups := a.getValidGroups()
			bestCount := 0
			hasBestConsensusErr := false
			for _, g := range validGroups {
				if g.Count > bestCount {
					bestCount = g.Count
					hasBestConsensusErr = g.ResponseType == ResponseTypeConsensusError
				} else if g.Count == bestCount && g.ResponseType == ResponseTypeConsensusError {
					hasBestConsensusErr = true
				}
			}
			if bestCount < a.config.agreementThreshold {
				return false
			}
			// If the best is an agreed error, allow generic threshold rule to return it
			if hasBestConsensusErr {
				return false
			}
			// Count how many valid groups share the best valid count
			countWithBest := 0
			for _, g := range validGroups {
				if g.ResponseType == ResponseTypeConsensusError {
					continue
				}
				if g.Count == bestCount {
					countWithBest++
					if countWithBest > 1 {
						return true
					}
				}
			}
			return false
		},
		Action: func(a *consensusAnalysis) *slotResult {
			return &slotResult{
				Error: common.NewErrConsensusDispute("not enough agreement among responses", a.participants(), nil),
			}
		},
	},
	// AcceptMostCommon: when below threshold, prefer non-empty over empty
	{
		Description: "accept-most-common below threshold prefers non-empty over empty",
		Condition: func(a *consensusAnalysis) bool {
			if !a.config.preferNonEmpty {
				return false
			}
			// Apply AcceptMostCommon only in the correct context:
			// - Dispute context when DisputeBehavior = AcceptMostCommon
			// - Low participants context when LowParticipantsBehavior = AcceptMostCommon
			isDisputeAcceptMost := a.config.disputeBehavior == common.ConsensusDisputeBehaviorAcceptMostCommonValidResult
			isLowParticipantsAcceptMost := a.config.lowParticipantsBehavior == common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult && a.isLowParticipants(a.config.agreementThreshold)
			if !(isDisputeAcceptMost || isLowParticipantsAcceptMost) {
				return false
			}
			// Apply only when below threshold, there exists at least one non-empty group and at least one empty group
			best := a.getBestByCount()
			if best == nil || best.Count >= a.config.agreementThreshold {
				return false
			}
			nonEmptyGroups := 0
			hasEmpty := false
			for _, g := range a.groups {
				if g.ResponseType == ResponseTypeNonEmpty {
					nonEmptyGroups++
				}
				if g.ResponseType == ResponseTypeEmpty {
					hasEmpty = true
				}
			}
			return hasEmpty && nonEmptyGroups == 1
		},
		Action: func(a *consensusAnalysis) *slotResult {
			var bestNonEmpty *responseGroup
			for _, g := range a.groups {
				if g.ResponseType == ResponseTypeNonEmpty && (bestNonEmpty == nil || g.Count > bestNonEmpty.Count || (g.Count == bestNonEmpty.Count && g.ResponseSize > bestNonEmpty.ResponseSize)) {
					bestNonEmpty = g
				}
			}
			if bestNonEmpty != nil {
				return &slotResult{Result: bestNonEmpty.LargestResult}
			}
			return &slotResult{
				Error: common.NewErrConsensusDispute("not enough agreement among responses", a.participants(), nil),
			}
		},
	},
	// AcceptMostCommon: when below threshold, prefer non-empty over consensus-valid error
	{
		Description: "accept-most-common below threshold prefers non-empty over consensus error",
		Condition: func(a *consensusAnalysis) bool {
			if !a.config.preferNonEmpty {
				return false
			}
			isDisputeAcceptMost := a.config.disputeBehavior == common.ConsensusDisputeBehaviorAcceptMostCommonValidResult
			isLowParticipantsAcceptMost := a.config.lowParticipantsBehavior == common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult && a.isLowParticipants(a.config.agreementThreshold)
			if !(isDisputeAcceptMost || isLowParticipantsAcceptMost) {
				return false
			}
			best := a.getBestByCount()
			if best == nil || best.Count >= a.config.agreementThreshold {
				return false
			}
			if best.ResponseType != ResponseTypeConsensusError {
				return false
			}
			for _, g := range a.groups {
				if g.ResponseType == ResponseTypeNonEmpty {
					return true
				}
			}
			return false
		},
		Action: func(a *consensusAnalysis) *slotResult {
			var bestNonEmpty *responseGroup
			for _, g := range a.groups {
				if g.ResponseType == ResponseTypeNonEmpty && (bestNonEmpty == nil || g.Count > bestNonEmpty.Count || (g.Count == bestNonEmpty.Count && g.ResponseSize > bestNonEmpty.ResponseSize)) {
					bestNonEmpty = g
				}
			}
			if bestNonEmpty != nil {
				return &slotResult{Result: bestNonEmpty.LargestResult}
			}
			return &slotResult{
				Error: common.NewErrConsensusDispute("not enough agreement among responses", a.participants(), nil),
			}
		},
	},
	// ReturnError + PreferNonEmpty: dispute when Empty would win against any
	// NonEmpty (promoteAbstentionWinner may later release via empty-outside-
	// retention). Gate on group presence (not getBestByCount) so a tied
	// NonEmpty cannot win by map iteration and mask a genuine result. Only
	// dispute when the empty group is competitive with the best NonEmpty
	// (count >=) — a strict NonEmpty majority (e.g. empty=2, non-empty=4 at
	// threshold 2) must still win without synthesizing a dispute.
	//
	// A MissingData-only ConsensusError tie is disputed ONLY when a
	// requiredParticipants entry opts into waiveAgreementOnMissingData — the
	// dispute is what promoteAbstentionWinner releases (composition_test /
	// waiver e2e pin this). Without the opt-in, a missing×N+data×N tie falls
	// to the generic threshold-winner (map order, same as main). A revert
	// ConsensusError is never disputed here — it stays the agreed error.
	{
		Description: "return error when empty/missing-data-waivable consensus-error would win but non-empty exists (above threshold)",
		Condition: func(a *consensusAnalysis) bool {
			if a.config.disputeBehavior != common.ConsensusDisputeBehaviorReturnError {
				return false
			}
			if !a.config.preferNonEmpty {
				return false
			}
			missingDataWaivable := anyMissingDataWaiverOptIn(a.config.requiredParticipants)
			bestEmpty := 0
			bestMissingDataErr := 0
			bestNonEmpty := 0
			hasAnyNonEmpty := false
			for _, g := range a.groups {
				if g == nil {
					continue
				}
				switch g.ResponseType {
				case ResponseTypeEmpty:
					if g.Count > bestEmpty {
						bestEmpty = g.Count
					}
				case ResponseTypeConsensusError:
					if missingDataWaivable && groupIsMissingDataAbstention(g) && g.Count > bestMissingDataErr {
						bestMissingDataErr = g.Count
					}
				case ResponseTypeNonEmpty:
					hasAnyNonEmpty = true
					if g.Count > bestNonEmpty {
						bestNonEmpty = g.Count
					}
				}
			}
			th := a.config.agreementThreshold
			if bestEmpty >= th && hasAnyNonEmpty && bestEmpty >= bestNonEmpty {
				return true
			}
			return bestMissingDataErr >= th && bestNonEmpty >= th && bestMissingDataErr >= bestNonEmpty
		},
		Action: func(a *consensusAnalysis) *slotResult {
			return &slotResult{Error: common.NewErrConsensusDispute("not enough agreement among responses", a.participants(), nil)}
		},
	},
	// AcceptMostCommon + PreferNonEmpty: when above threshold and both non-empty
	// and consensus-error meet, choose the best non-empty. Under ReturnError,
	// ConsensusError ties go through the dispute→promoteAbstentionWinner path
	// above (MissingData waiver only) so PreferNonEmpty alone cannot mask a
	// genuine agreed execution error.
	{
		Description: "accept-most-common + prefer-non-empty: above threshold choose non-empty over consensus error",
		Condition: func(a *consensusAnalysis) bool {
			if !a.config.preferNonEmpty {
				return false
			}
			isDisputeAcceptMost := a.config.disputeBehavior == common.ConsensusDisputeBehaviorAcceptMostCommonValidResult
			isLowParticipantsAcceptMost := a.config.lowParticipantsBehavior == common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult && a.isLowParticipants(a.config.agreementThreshold)
			if !(isDisputeAcceptMost || isLowParticipantsAcceptMost) {
				return false
			}
			best := a.getBestByCount()
			if best == nil || best.Count < a.config.agreementThreshold {
				return false
			}
			hasNonEmptyAbove := false
			hasConsensusErrAbove := false
			for _, g := range a.getValidGroups() {
				if g.Count >= a.config.agreementThreshold {
					switch g.ResponseType {
					case ResponseTypeNonEmpty:
						hasNonEmptyAbove = true
					case ResponseTypeConsensusError:
						hasConsensusErrAbove = true
					}
				}
			}
			return hasNonEmptyAbove && hasConsensusErrAbove
		},
		Action: func(a *consensusAnalysis) *slotResult {
			var bestNonEmpty *responseGroup
			for _, g := range a.getValidGroups() {
				if g.ResponseType == ResponseTypeNonEmpty && (bestNonEmpty == nil || g.Count > bestNonEmpty.Count || (g.Count == bestNonEmpty.Count && g.ResponseSize > bestNonEmpty.ResponseSize)) {
					bestNonEmpty = g
				}
			}
			if bestNonEmpty != nil {
				return &slotResult{Result: bestNonEmpty.LargestResult}
			}
			return &slotResult{
				Error: common.NewErrConsensusDispute("not enough agreement among responses", a.participants(), nil),
			}
		},
	},
	// Tie above threshold when no active preference resolves it -> dispute.
	//
	// When preferLargerResponses is off, preferNonEmpty alone only breaks ties
	// between NonEmpty and Empty/ConsensusError (handled by earlier rules). It
	// cannot distinguish two tied NonEmpty groups (e.g. 2×"0x1" vs 2×"0x100"),
	// two tied Empty groups (e.g. 2×null vs 2×[]), or two tied ConsensusError
	// groups — all of those must dispute deterministically rather than letting
	// the generic threshold rule return whichever tied group Go map iteration
	// visits first.
	{
		Description: "dispute when there is a tie at or above threshold without a resolving preference",
		Condition: func(a *consensusAnalysis) bool {
			if a.config.preferLargerResponses {
				return false
			}
			// Compute the leading count strictly over valid groups (excluding
			// infrastructure error groups) so e.g. 3 transport failures + 2
			// present-A + 2 present-B still detects the 2-2 tie and disputes.
			validGroups := a.getValidGroups()
			bestCount := 0
			for _, g := range validGroups {
				if g.Count > bestCount {
					bestCount = g.Count
				}
			}
			if bestCount < a.config.agreementThreshold {
				return false
			}
			if !a.config.preferNonEmpty {
				countWithBest := 0
				for _, g := range validGroups {
					if g.Count == bestCount {
						countWithBest++
						if countWithBest > 1 {
							return true
						}
					}
				}
				return false
			}
			nonEmptyAtBest := 0
			emptyAtBest := 0
			errAtBest := 0
			nonMissingErrAtBest := 0
			for _, g := range validGroups {
				if g.Count != bestCount {
					continue
				}
				switch g.ResponseType {
				case ResponseTypeNonEmpty:
					nonEmptyAtBest++
				case ResponseTypeEmpty:
					emptyAtBest++
				case ResponseTypeConsensusError:
					errAtBest++
					if !groupIsMissingDataAbstention(g) {
						nonMissingErrAtBest++
					}
				}
			}
			// Dispute any same-class tie (2x data-A vs 2x data-B, 2x null vs 2x [],
			// 2x err-A vs 2x err-B), any empty-vs-consensus-error tie (2x null vs
			// 2x revert), and any present-vs-non-missing-error tie (e.g. 2x eth_call
			// success vs 2x execution revert), since preferNonEmpty under ReturnError
			// must not mask an agreed execution error or pick by map iteration order.
			// Missing-data abstentions without a waiver opt-in remain excluded so
			// missing×2 + data×2 keeps its established default behavior.
			return nonEmptyAtBest > 1 || emptyAtBest > 1 || errAtBest > 1 ||
				(nonEmptyAtBest > 0 && emptyAtBest > 0) ||
				(emptyAtBest > 0 && errAtBest > 0) ||
				(nonEmptyAtBest > 0 && nonMissingErrAtBest > 0)
		},
		Action: func(a *consensusAnalysis) *slotResult {
			return &slotResult{
				Error: common.NewErrConsensusDispute("not enough agreement among responses", a.participants(), nil),
			}
		},
	},
	// PreferLargerResponses: any above-threshold scenario with multiple valid groups -> choose largest non-empty
	{
		Description: "prefer-larger: when above threshold and multiple valid groups, choose largest non-empty",
		Condition: func(a *consensusAnalysis) bool {
			if !a.config.preferLargerResponses {
				return false
			}
			best := a.getBestByCount()
			if best == nil || best.Count < a.config.agreementThreshold {
				return false
			}
			// Activate when there is more than one valid group above threshold (could have different counts)
			numValidAbove := 0
			for _, g := range a.getValidGroups() {
				if g.Count >= a.config.agreementThreshold {
					numValidAbove++
					if numValidAbove > 1 {
						return true
					}
				}
			}
			return false
		},
		Action: func(a *consensusAnalysis) *slotResult {
			// Choose the largest non-empty among all, regardless of count tie specifics
			largest := a.getBestBySize()
			if largest != nil {
				return &slotResult{Result: largest.LargestResult}
			}
			return &slotResult{
				Error: common.NewErrConsensusDispute("not enough agreement among responses", a.participants(), nil),
			}
		},
	},
	// PreferLargerResponses: if a smaller result meets threshold but a larger non-empty exists, respect preference
	{
		Description: "prefer-larger + accept-most-common: choose largest when smaller meets threshold and larger exists",
		Condition: func(a *consensusAnalysis) bool {
			if !a.config.preferLargerResponses {
				return false
			}
			// Apply only for AcceptMostCommon in the current context
			isDisputeAcceptMost := a.config.disputeBehavior == common.ConsensusDisputeBehaviorAcceptMostCommonValidResult
			isLowParticipantsAcceptMost := a.config.lowParticipantsBehavior == common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult && a.isLowParticipants(a.config.agreementThreshold)
			if !(isDisputeAcceptMost || isLowParticipantsAcceptMost) {
				return false
			}
			best := a.getBestByCount()
			if best == nil || best.Count < a.config.agreementThreshold {
				return false
			}
			if best.ResponseType != ResponseTypeNonEmpty {
				return false
			}
			// Check if a larger non-empty exists
			for _, g := range a.getValidGroups() {
				if g.ResponseType == ResponseTypeNonEmpty && g.ResponseSize > best.ResponseSize {
					return true
				}
			}
			return false
		},
		Action: func(a *consensusAnalysis) *slotResult {
			largest := a.getBestBySize()
			if largest != nil {
				return &slotResult{Result: largest.LargestResult}
			}
			return &slotResult{Error: common.NewErrConsensusDispute("not enough agreement among responses", a.participants(), nil)}
		},
	},
	// ReturnError behavior: if a smaller non-empty meets threshold but a larger non-empty exists (below threshold), dispute.
	{
		Description: "return-error: smaller winner at threshold but larger non-empty exists with preference -> dispute",
		Condition: func(a *consensusAnalysis) bool {
			if a.config.disputeBehavior != common.ConsensusDisputeBehaviorReturnError {
				return false
			}
			if !a.config.preferLargerResponses {
				return false
			}
			best := a.getBestByCount()
			if best == nil || best.Count < a.config.agreementThreshold || best.ResponseType != ResponseTypeNonEmpty {
				return false
			}
			// Trigger only when the larger non-empty exists but is below threshold (single or minority)
			for _, g := range a.getValidGroups() {
				if g.ResponseType == ResponseTypeNonEmpty && g.ResponseSize > best.ResponseSize && g.Count < a.config.agreementThreshold {
					return true
				}
			}
			return false
		},
		Action: func(a *consensusAnalysis) *slotResult {
			return &slotResult{Error: common.NewErrConsensusDispute("not enough agreement among responses", a.participants(), nil)}
		},
	},
	{
		Description: "accept-most-common valid group below threshold with a unique leader",
		Condition: func(a *consensusAnalysis) bool {
			// Only active when AcceptMostCommon is applicable for the present context
			isDisputeAcceptMost := a.config.disputeBehavior == common.ConsensusDisputeBehaviorAcceptMostCommonValidResult
			isLowParticipantsAcceptMost := a.config.lowParticipantsBehavior == common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult && a.isLowParticipants(a.config.agreementThreshold)
			if !(isDisputeAcceptMost || isLowParticipantsAcceptMost) {
				return false
			}
			// Determine best and second best among valid groups by count
			var best *responseGroup
			second := 0
			for _, g := range a.getValidGroups() {
				if best == nil || g.Count > best.Count {
					if best != nil {
						if best.Count > second {
							second = best.Count
						}
					}
					best = g
				} else if g.Count > second {
					second = g.Count
				}
			}
			if best == nil {
				return false
			}
			// Below threshold and strictly unique leader
			return best.Count < a.config.agreementThreshold && best.Count > second
		},
		Action: func(a *consensusAnalysis) *slotResult {
			// Pick the unique best-by-count valid group; resolve by response type
			var best *responseGroup
			second := 0
			for _, g := range a.getValidGroups() {
				if best == nil || g.Count > best.Count {
					if best != nil {
						if best.Count > second {
							second = best.Count
						}
					}
					best = g
				} else if g.Count > second {
					second = g.Count
				}
			}
			if best == nil || best.Count <= second {
				return &slotResult{
					Error: common.NewErrConsensusDispute("not enough agreement among responses", a.participants(), nil),
				}
			}
			if best.ResponseType == ResponseTypeConsensusError {
				return &slotResult{Error: best.RepresentativeError}
			}
			return &slotResult{Result: best.LargestResult}
		},
	},
	{
		Description: "low participants + accept-most-common: return best valid by priority and consider non-empty ties as dispute",
		Condition: func(a *consensusAnalysis) bool {
			if a.config.lowParticipantsBehavior != common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult {
				return false
			}
			return a.validParticipants < a.config.agreementThreshold && len(a.getValidGroups()) > 0
		},
		Action: func(a *consensusAnalysis) *slotResult {
			if bestNonEmpty := a.getBestNonEmpty(); bestNonEmpty != nil {
				if bestNonEmpty.IsTie {
					return &slotResult{
						Error: common.NewErrConsensusDispute("not enough agreement among responses", a.participants(), nil),
					}
				}
				return &slotResult{Result: bestNonEmpty.LargestResult}
			}
			if bestEmpty := a.getBestEmpty(); bestEmpty != nil {
				return &slotResult{Result: bestEmpty.LargestResult}
			}
			if bestError := a.getBestError(); bestError != nil {
				return &slotResult{Error: bestError.RepresentativeError}
			}
			return &slotResult{
				Error: common.NewErrConsensusLowParticipants("not enough participants", a.participants(), nil),
			}
		},
	},
	{
		Description: "consensus on result or error achieved if there is a valid group that meets the agreement threshold",
		Condition: func(a *consensusAnalysis) bool {
			// Consider only valid groups (non-empty, empty, and consensus-valid errors)
			var bestValid *responseGroup
			for _, g := range a.getValidGroups() {
				if bestValid == nil || g.Count > bestValid.Count {
					bestValid = g
				}
			}
			return bestValid != nil && bestValid.Count >= a.config.agreementThreshold
		},
		Action: func(a *consensusAnalysis) *slotResult {
			// Pick winner among valid groups only
			var bestValid *responseGroup
			for _, g := range a.getValidGroups() {
				if bestValid == nil || g.Count > bestValid.Count {
					bestValid = g
				}
			}
			if bestValid == nil {
				return &slotResult{
					Error: common.NewErrConsensusDispute("not enough agreement among responses", a.participants(), nil),
				}
			}
			if bestValid.ResponseType == ResponseTypeConsensusError {
				return &slotResult{Error: bestValid.RepresentativeError}
			}
			return &slotResult{Result: bestValid.LargestResult}
		},
	},
	{
		Description: "dispute when multiple valid groups exist and none meet the agreement threshold",
		Condition: func(a *consensusAnalysis) bool {
			best := a.getBestByCount()
			if best == nil {
				return false
			}
			return best.Count < a.config.agreementThreshold && len(a.getValidGroups()) > 1
		},
		Action: func(a *consensusAnalysis) *slotResult {
			return &slotResult{
				Error: common.NewErrConsensusDispute("not enough agreement among responses", a.participants(), nil),
			}
		},
	},
	// All participants responded with infrastructure errors (no valid participants), but they agree
	// on the same error and meet threshold: return the agreed error
	{
		Description: "all participants have identical infrastructure errors meeting threshold -> return error",
		Condition: func(a *consensusAnalysis) bool {
			if a.validParticipants > 0 {
				return false
			}
			best := a.getBestByCount()
			if best == nil || best.ResponseType != ResponseTypeInfrastructureError {
				return false
			}
			return best.Count >= a.config.agreementThreshold
		},
		Action: func(a *consensusAnalysis) *slotResult {
			best := a.getBestByCount()
			if best != nil && best.RepresentativeError != nil {
				return &slotResult{Error: best.RepresentativeError}
			}
			return &slotResult{
				Error: common.NewErrConsensusLowParticipants("not enough participants", a.participants(), nil),
			}
		},
	},
	// Low participants + ReturnError behavior
	{
		Description: "low participants with ReturnError behavior",
		Condition: func(a *consensusAnalysis) bool {
			if a.config.lowParticipantsBehavior != common.ConsensusLowParticipantsBehaviorReturnError {
				return false
			}
			// Low participants when valid (non-infra-error) responses are fewer than threshold
			return a.validParticipants < a.config.agreementThreshold
		},
		Action: func(a *consensusAnalysis) *slotResult {
			return &slotResult{
				Error: common.NewErrConsensusLowParticipants("not enough participants", a.participants(), nil),
			}
		},
	},
	{
		Description: "consider low participants when no responses are available",
		Condition: func(a *consensusAnalysis) bool {
			return len(a.groups) == 0
		},
		Action: func(a *consensusAnalysis) *slotResult {
			return &slotResult{
				Error: common.NewErrConsensusLowParticipants("no responses available", nil, nil),
			}
		},
	},
	{
		Description: "none of the rules were able to resolve consensus",
		Condition: func(a *consensusAnalysis) bool {
			return true
		},
		Action: func(a *consensusAnalysis) *slotResult {
			return &slotResult{
				Error: common.NewErrConsensusLowParticipants("none of the rules were able to resolve consensus", nil, nil),
			}
		},
	},
}

var shortCircuitRules = []shortCircuitRule{
	{
		Description: "tx broadcast: short-circuit on first valid tx hash/signature response",
		Reason:      "sendrawtx_first_success",
		Condition: func(w *slotResult, a *consensusAnalysis) bool {
			// Applies to tx broadcasts only (eth_sendRawTransaction and the
			// SVM sendTransaction/sendRawTransaction pair).
			if !isTxBroadcastMethod(a.method) {
				return false
			}
			// Short-circuit as soon as we have any protocol-valid tx hash/signature.
			// Once a tx is accepted by any node, it will propagate through the
			// network, so we don't need to wait for consensus.
			for _, g := range a.groups {
				if g.ResponseType == ResponseTypeNonEmpty && g.Count >= 1 && isValidTxBroadcastAck(a.method, g.LargestResult) {
					return true
				}
			}
			return false
		},
	},
	{
		Description: "consensus-valid error meets agreement threshold -> short-circuit to error",
		Reason:      "consensus_error_threshold",
		Condition: func(w *slotResult, a *consensusAnalysis) bool {
			best := a.getBestByCount()
			if best == nil {
				return false
			}
			if best.ResponseType != ResponseTypeConsensusError {
				return false
			}
			if best.Count < a.config.agreementThreshold {
				return false
			}
			// For tx broadcasts, any single valid tx hash/signature overrides any
			// number of errors (consensusRules[0]). A node-local refusal
			// ("nonce too high", "underpriced", lagging blockhash, preflight drift)
			// does not bind an outstanding participant, so never short-circuit to
			// an error while other broadcast participants are still in flight.
			if isTxBroadcastMethod(a.method) && a.hasRemaining() {
				return false
			}
			// Don't short-circuit when preferHighestValueFor is configured for this method;
			// we need all responses to find the truly highest value.
			if _, ok := methodFields(a.config.preferHighestValueFor, a.method); ok {
				return false
			}
			// Don't short-circuit to an error under AcceptMostCommon when a preference
			// could change the winner (PreferNonEmpty or PreferLargerResponses).
			// We intentionally avoid early termination even if a non-empty/larger has
			// not yet arrived, to allow preferred valid results to participate.
			// PreferNonEmpty alone must not block this: it only promotes non-empty
			// over Empty / MissingData-abstention results, never over an already-
			// agreed ConsensusError, so waiting cannot change the winner here.
			acceptMostCommon := a.config.disputeBehavior == common.ConsensusDisputeBehaviorAcceptMostCommonValidResult ||
				(a.config.lowParticipantsBehavior == common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult && a.isLowParticipants(a.config.agreementThreshold))
			if acceptMostCommon && (a.config.preferNonEmpty || a.config.preferLargerResponses) {
				return false
			}
			if a.hasRemaining() {
				secondCount := 0
				validAbove := 0
				for _, g := range a.getValidGroups() {
					if g.Count >= a.config.agreementThreshold {
						validAbove++
					}
					if g.Hash == best.Hash {
						continue
					}
					if g.Count > secondCount {
						secondCount = g.Count
					}
				}
				remaining := a.config.maxParticipants - a.collectedResponses
				if a.config.preferLargerResponses {
					// Under preferLargerResponses (Rule 14), any second valid group reaching
					// agreementThreshold changes the outcome to the largest non-empty (or a
					// dispute when only empty/error groups exist).
					if validAbove > 1 || secondCount+remaining >= a.config.agreementThreshold {
						return false
					}
				} else if best.Count-secondCount <= remaining {
					// When preferLargerResponses is off and remaining slots could still tie
					// this error quorum, require an unassailable lead just like unassailable_lead.
					return false
				}
			}
			return true
		},
	},
	{
		Description: "winner meets agreement threshold, is non-empty, and lead is unassailable (no possible tie with remaining)",
		Reason:      "unassailable_lead",
		Condition: func(w *slotResult, a *consensusAnalysis) bool {
			// With remaining participants, avoid short-circuiting when a preference could still
			// change the winner. In particular, when PreferLargerResponses is enabled, a later
			// larger response can override a smaller above-threshold winner regardless of counts.
			best := a.getBestByCount()
			if a.hasRemaining() {
				// Do not short-circuit when preferHighestValueFor is configured for this method;
				// we need all responses to find the truly highest value.
				if _, ok := methodFields(a.config.preferHighestValueFor, a.method); ok {
					return false
				}
				// Do not short-circuit while PreferLargerResponses is enabled; a larger result
				// arriving later may change the final decision even if the current leader is
				// above threshold.
				if a.config.preferLargerResponses {
					return false
				}
				// If PreferNonEmpty is enabled and the current leader is empty, allow more
				// responses to arrive, since the preference could change the winner.
				if a.config.preferNonEmpty && best != nil && best.ResponseType == ResponseTypeEmpty {
					return false
				}
			}
			if best == nil || best.ResponseType != ResponseTypeNonEmpty || best.Count < a.config.agreementThreshold {
				return false
			}
			// Compute second best among valid groups (non-infrastructure)
			secondCount := 0
			for _, g := range a.getValidGroups() {
				if g.Hash == best.Hash {
					continue
				}
				if g.Count > secondCount {
					secondCount = g.Count
				}
			}
			// Raw collected count, not deduplicated votes: a deduplicated
			// duplicate consumed a slot and can no longer arrive.
			remaining := a.config.maxParticipants - a.collectedResponses
			// Only short-circuit when remaining votes cannot even tie the current
			// leader: a tie (leadOverSecond == remaining) can turn a 2-1 lead into
			// a 2-2 dispute once the final vote lands (e.g. two data votes vs two
			// null/empty votes under returnError).
			leadOverSecond := best.Count - secondCount
			return leadOverSecond > remaining
		},
	},
}
