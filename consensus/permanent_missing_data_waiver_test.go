package consensus

import (
	"context"
	"testing"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/telemetry"
	dto "github.com/prometheus/client_model/go"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func solanaMissingDataErr(code int, msg string, permanent bool) error {
	jrpc := common.NewErrJsonRpcExceptionInternal(
		code,
		common.JsonRpcErrorMissingData,
		msg,
		nil,
		nil,
	)
	md := common.NewErrEndpointMissingData(jrpc, nil)
	md.(*common.ErrEndpointMissingData).WithPermanentMissingData(permanent)
	return md
}

func waivedInternalExternalReqs(internalMinParticipants int) []*common.ConsensusRequiredParticipant {
	return []*common.ConsensusRequiredParticipant{
		{Tag: "type:internal", MinParticipants: internalMinParticipants, MinAgreement: 1, WaiveAgreementOnMissingData: true},
		{Tag: "type:external", MinParticipants: 2, MinAgreement: 1},
	}
}

func waiverCounterValue(t *testing.T, tag, reason string) float64 {
	t.Helper()
	var m dto.Metric
	err := telemetry.MetricConsensusCompositionWaived.WithLabelValues("", "", tag, reason).Write(&m)
	require.NoError(t, err)
	return m.GetCounter().GetValue()
}

// Mix 2-of-4 skipped Solana slot: 2 pruned internals return transient -32001
// ("First available block: ...") while 2 archive externals return permanent
// -32009 ("Slot was skipped, or missing in long-term storage").
// Hashes must stay split, the permanent archive skip must be promoted under
// waiveAgreementOnMissingData (independent of upstream ID order), and the
// missing_data waiver counter must increment.
func TestPermanentMissingDataPromotion_Mix2of4_SkippedSlot(t *testing.T) {
	cfg := &config{
		maxParticipants:         4,
		agreementThreshold:      2,
		preferNonEmpty:          true,
		disputeBehavior:         common.ConsensusDisputeBehaviorReturnError,
		lowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorReturnError,
		requiredParticipants:    waivedInternalExternalReqs(2),
	}

	orderings := []struct {
		name string
		i1   string
		i2   string
		e1   string
		e2   string
	}{
		{name: "internals_first", i1: "a-int-1", i2: "a-int-2", e1: "z-ext-1", e2: "z-ext-2"},
		{name: "externals_first", i1: "z-int-1", i2: "z-int-2", e1: "a-ext-1", e2: "a-ext-2"},
	}

	for _, tc := range orderings {
		t.Run(tc.name, func(t *testing.T) {
			int1 := taggedUpstream(tc.i1, "type:internal")
			int2 := taggedUpstream(tc.i2, "type:internal")
			ext1 := taggedUpstream(tc.e1, "type:external")
			ext2 := taggedUpstream(tc.e2, "type:external")

			before := waiverCounterValue(t, "type:internal", waiverReasonMissingData)

			for run := 0; run < 10; run++ {
				analysis := analyze(cfg, []*execResult{
					errorFrom(int1, solanaMissingDataErr(-32001, "Block 100 not available, first available block is 200", false), 0),
					errorFrom(int2, solanaMissingDataErr(-32001, "Block 100 not available, first available block is 200", false), 1),
					errorFrom(ext1, solanaMissingDataErr(-32009, "Slot 100 was skipped, or missing in long-term storage", true), 2),
					errorFrom(ext2, solanaMissingDataErr(-32009, "Slot 100 was skipped, or missing in long-term storage", true), 3),
				})
				require.False(t, analysis.hasRemaining())
				require.Contains(t, analysis.groups, "missingdata", "transient missing data must stay in missingdata group")
				require.Contains(t, analysis.groups, "missingdata:permanent", "permanent missing data must stay in missingdata:permanent group")

				winner := winnerOf(cfg, analysis)
				require.NotNil(t, winner.Error)
				assert.False(t, common.HasErrorCode(winner.Error, common.ErrCodeConsensusDispute), "must not dispute: %v", winner.Error)
				assert.False(t, common.HasErrorCode(winner.Error, common.ErrCodeConsensusCompositionDispute), "must not composition-dispute: %v", winner.Error)
				assert.True(t, common.HasErrorCode(winner.Error, common.ErrCodeEndpointMissingData), "expected MissingData, got: %v", winner.Error)
				assert.True(t, common.IsPermanentlyMissingData(winner.Error), "promoted winner must be permanent -32009, got: %v", winner.Error)
			}

			after := waiverCounterValue(t, "type:internal", waiverReasonMissingData)
			assert.Equal(t, before+10, after, "missing_data waiver counter must increment on every promotion")
		})
	}
}

// Mix 3-of-5 skipped slot: 3 pruned internals (-32001) outnumber 2 archive
// externals (-32009). Rules pick missingdata (count 3), enforceWinnerComposition
// rejects it for missing type:external, and promoteAbstentionWinner promotes
// the 2-vote permanent archive skip.
func TestPermanentMissingDataPromotion_Mix3of5_PrunedInternalsOutnumberArchives(t *testing.T) {
	cfg := &config{
		maxParticipants:         5,
		agreementThreshold:      2,
		preferNonEmpty:          true,
		disputeBehavior:         common.ConsensusDisputeBehaviorReturnError,
		lowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorReturnError,
		requiredParticipants:    waivedInternalExternalReqs(3),
	}

	int1 := taggedUpstream("int-1", "type:internal")
	int2 := taggedUpstream("int-2", "type:internal")
	int3 := taggedUpstream("int-3", "type:internal")
	ext1 := taggedUpstream("ext-1", "type:external")
	ext2 := taggedUpstream("ext-2", "type:external")

	before := waiverCounterValue(t, "type:internal", waiverReasonMissingData)

	analysis := analyze(cfg, []*execResult{
		errorFrom(int1, solanaMissingDataErr(-32001, "pruned", false), 0),
		errorFrom(int2, solanaMissingDataErr(-32001, "pruned", false), 1),
		errorFrom(int3, solanaMissingDataErr(-32001, "pruned", false), 2),
		errorFrom(ext1, solanaMissingDataErr(-32009, "skipped", true), 3),
		errorFrom(ext2, solanaMissingDataErr(-32009, "skipped", true), 4),
	})
	require.False(t, analysis.hasRemaining())

	winner := winnerOf(cfg, analysis)
	require.NotNil(t, winner.Error)
	assert.True(t, common.HasErrorCode(winner.Error, common.ErrCodeEndpointMissingData), "got: %v", winner.Error)
	assert.True(t, common.IsPermanentlyMissingData(winner.Error), "must promote 2-vote archive permanent skip over 3-vote pruned internals")
	assert.Equal(t, before+1, waiverCounterValue(t, "type:internal", waiverReasonMissingData))
}

// Safety: 3 transient (-32004, block not yet available) vs 1 outlier permanent
// (-32009) with waiver opted in. Keeping the hash split ensures the 3-vote
// transient majority wins strictly and the 1 outlier cannot hijack permanence.
func TestPermanentMissingDataPromotion_Safety_OutlierPermanentDoesNotHijackTransientMajority(t *testing.T) {
	cfg := &config{
		maxParticipants:         4,
		agreementThreshold:      2,
		preferNonEmpty:          true,
		disputeBehavior:         common.ConsensusDisputeBehaviorReturnError,
		lowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorReturnError,
		requiredParticipants:    waivedInternalExternalReqs(2),
	}

	int1 := taggedUpstream("int-1", "type:internal")
	int2 := taggedUpstream("int-2", "type:internal")
	ext1 := taggedUpstream("ext-1", "type:external")
	ext2 := taggedUpstream("ext-2", "type:external")

	analysis := analyze(cfg, []*execResult{
		errorFrom(int1, solanaMissingDataErr(-32004, "Block not available for slot 999", false), 0),
		errorFrom(int2, solanaMissingDataErr(-32004, "Block not available for slot 999", false), 1),
		errorFrom(ext1, solanaMissingDataErr(-32004, "Block not available for slot 999", false), 2),
		errorFrom(ext2, solanaMissingDataErr(-32009, "Slot 999 was skipped", true), 3),
	})
	require.False(t, analysis.hasRemaining())

	winner := winnerOf(cfg, analysis)
	require.NotNil(t, winner.Error)
	assert.True(t, common.HasErrorCode(winner.Error, common.ErrCodeEndpointMissingData), "got: %v", winner.Error)
	assert.False(t, common.IsPermanentlyMissingData(winner.Error), "1 permanent outlier must not hijack 3-vote transient majority")
}

// Safety: on a non-skipped historical slot, 2 fast pruned internals (-32001) +
// 1 broken external (-32009) must NOT short-circuit before the 2nd archive
// answers, and once the 2nd archive returns the real block, must NOT declare a
// permanent skip.
func TestPermanentMissingDataPromotion_Safety_PrunedInternalsAndOneBadArchiveDoNotShortCircuitHealthyArchive(t *testing.T) {
	cfg := &config{
		maxParticipants:         4,
		agreementThreshold:      2,
		preferNonEmpty:          true,
		disputeBehavior:         common.ConsensusDisputeBehaviorReturnError,
		lowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorReturnError,
		requiredParticipants:    waivedInternalExternalReqs(2),
	}

	int1 := taggedUpstream("int-1", "type:internal")
	int2 := taggedUpstream("int-2", "type:internal")
	ext1 := taggedUpstream("ext-1", "type:external")
	ext2 := taggedUpstream("ext-2", "type:external")

	lg := zerolog.Nop()
	e := &executor{consensusPolicy: &consensusPolicy{logger: &lg, config: cfg}}

	// Mid-round: 2 pruned internals + 1 bad external; 2nd archive still in flight.
	mid := analyze(cfg, []*execResult{
		errorFrom(int1, solanaMissingDataErr(-32001, "pruned", false), 0),
		errorFrom(int2, solanaMissingDataErr(-32001, "pruned", false), 1),
		errorFrom(ext1, solanaMissingDataErr(-32009, "bad archive skip", true), 2),
	})
	require.True(t, mid.hasRemaining())
	midWinner := e.determineWinner(context.Background(), &lg, mid)
	require.NotNil(t, midWinner.Error)
	assert.True(t, common.HasErrorCode(midWinner.Error, common.ErrCodeConsensusCompositionDispute), "got: %v", midWinner.Error)
	_, sc := e.shouldShortCircuit(midWinner, mid)
	assert.False(t, sc, "must not cancel healthy archive still in flight")

	// End of round: healthy archive returns the block.
	full := analyze(cfg, []*execResult{
		errorFrom(int1, solanaMissingDataErr(-32001, "pruned", false), 0),
		errorFrom(int2, solanaMissingDataErr(-32001, "pruned", false), 1),
		errorFrom(ext1, solanaMissingDataErr(-32009, "bad archive skip", true), 2),
		resultFrom(t, ext2, "0xblockdata", 3),
	})
	require.False(t, full.hasRemaining())
	fullWinner := e.determineWinner(context.Background(), &lg, full)
	require.NotNil(t, fullWinner.Error)
	assert.False(t, common.IsPermanentlyMissingData(fullWinner.Error), "single bad archive must not win permanent skip")
	assert.True(t, common.HasErrorCode(fullWinner.Error, common.ErrCodeConsensusCompositionDispute), "got: %v", fullWinner.Error)
}

// Safety: unwaived externals disagreeing on permanence must still dispute even
// when a separate tag (type:internal) has waived via ErrEndpointMissingData.
func TestPermanentMissingDataPromotion_Safety_UnwaivedExternalPermanenceTieStillDisputes(t *testing.T) {
	t.Run("3v3_tie_with_waived_internal_in_transient_group", func(t *testing.T) {
		cfg := &config{
			maxParticipants:         6,
			agreementThreshold:      2,
			preferNonEmpty:          true,
			disputeBehavior:         common.ConsensusDisputeBehaviorReturnError,
			lowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorReturnError,
			requiredParticipants: []*common.ConsensusRequiredParticipant{
				{Tag: "type:internal", MinParticipants: 1, MinAgreement: 1, WaiveAgreementOnMissingData: true},
				{Tag: "type:external", MinParticipants: 5, MinAgreement: 2},
			},
		}

		int1 := taggedUpstream("int-1", "type:internal")
		ext1 := taggedUpstream("ext-1", "type:external")
		ext2 := taggedUpstream("ext-2", "type:external")
		ext3 := taggedUpstream("ext-3", "type:external")
		ext4 := taggedUpstream("ext-4", "type:external")
		ext5 := taggedUpstream("ext-5", "type:external")

		// missingdata: {int1, ext1, ext2} (3 votes; 2 unwaived externals >= threshold)
		// missingdata:permanent: {ext3, ext4, ext5} (3 votes)
		// Tied 3-vs-3; removing waived int1 leaves 2 unwaived externals at threshold -> must dispute.
		analysis := analyze(cfg, []*execResult{
			errorFrom(int1, solanaMissingDataErr(-32001, "pruned", false), 0),
			errorFrom(ext1, solanaMissingDataErr(-32004, "not yet available", false), 1),
			errorFrom(ext2, solanaMissingDataErr(-32004, "not yet available", false), 2),
			errorFrom(ext3, solanaMissingDataErr(-32009, "skipped", true), 3),
			errorFrom(ext4, solanaMissingDataErr(-32009, "skipped", true), 4),
			errorFrom(ext5, solanaMissingDataErr(-32009, "skipped", true), 5),
		})
		require.False(t, analysis.hasRemaining())

		winner := winnerOf(cfg, analysis)
		require.NotNil(t, winner.Error)
		assert.False(t, common.IsPermanentlyMissingData(winner.Error), "unwaived external permanence tie must not promote permanent skip")
		assert.True(t, common.HasErrorCode(winner.Error, common.ErrCodeConsensusDispute), "expected dispute, got: %v", winner.Error)
	})

	t.Run("2v2_tie_with_waived_internal_in_permanent_group", func(t *testing.T) {
		cfg := &config{
			maxParticipants:         4,
			agreementThreshold:      2,
			preferNonEmpty:          true,
			disputeBehavior:         common.ConsensusDisputeBehaviorReturnError,
			lowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorReturnError,
			requiredParticipants: []*common.ConsensusRequiredParticipant{
				{Tag: "type:internal", MinParticipants: 1, MinAgreement: 1, WaiveAgreementOnMissingData: true},
				{Tag: "type:external", MinParticipants: 3, MinAgreement: 1},
			},
		}

		int1 := taggedUpstream("int-1", "type:internal")
		ext1 := taggedUpstream("ext-1", "type:external")
		ext2 := taggedUpstream("ext-2", "type:external")
		ext3 := taggedUpstream("ext-3", "type:external")

		// missingdata: {ext1, ext2} (2 unwaived externals >= threshold)
		// missingdata:permanent: {int1, ext3} (2 votes)
		analysis := analyze(cfg, []*execResult{
			errorFrom(int1, solanaMissingDataErr(-32009, "skipped", true), 0),
			errorFrom(ext1, solanaMissingDataErr(-32004, "not yet available", false), 1),
			errorFrom(ext2, solanaMissingDataErr(-32004, "not yet available", false), 2),
			errorFrom(ext3, solanaMissingDataErr(-32009, "skipped", true), 3),
		})
		require.False(t, analysis.hasRemaining())

		winner := winnerOf(cfg, analysis)
		require.NotNil(t, winner.Error)
		assert.False(t, common.IsPermanentlyMissingData(winner.Error), "unwaived external permanence tie must not promote permanent skip")
		assert.True(t, common.HasErrorCode(winner.Error, common.ErrCodeConsensusDispute), "expected dispute, got: %v", winner.Error)
	})
}

// Safety: without waiveAgreementOnMissingData, transient vs permanent ties
// must continue to dispute.
func TestPermanentMissingDataPromotion_Safety_WaiverOffStillDisputes(t *testing.T) {
	cfg := &config{
		maxParticipants:         4,
		agreementThreshold:      2,
		preferNonEmpty:          true,
		disputeBehavior:         common.ConsensusDisputeBehaviorReturnError,
		lowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorReturnError,
		requiredParticipants: []*common.ConsensusRequiredParticipant{
			{Tag: "type:internal", MinParticipants: 2, MinAgreement: 1, WaiveAgreementOnMissingData: false},
			{Tag: "type:external", MinParticipants: 2, MinAgreement: 1, WaiveAgreementOnMissingData: false},
		},
	}

	int1 := taggedUpstream("int-1", "type:internal")
	int2 := taggedUpstream("int-2", "type:internal")
	ext1 := taggedUpstream("ext-1", "type:external")
	ext2 := taggedUpstream("ext-2", "type:external")

	analysis := analyze(cfg, []*execResult{
		errorFrom(int1, solanaMissingDataErr(-32001, "pruned", false), 0),
		errorFrom(int2, solanaMissingDataErr(-32001, "pruned", false), 1),
		errorFrom(ext1, solanaMissingDataErr(-32009, "skipped", true), 2),
		errorFrom(ext2, solanaMissingDataErr(-32009, "skipped", true), 3),
	})
	require.False(t, analysis.hasRemaining())

	winner := winnerOf(cfg, analysis)
	require.NotNil(t, winner.Error)
	assert.True(t, common.HasErrorCode(winner.Error, common.ErrCodeConsensusDispute), "waiver-off permanence tie must dispute, got: %v", winner.Error)
}

// Safety: mid-round (2 externals return -32009, 1 internal returns -32001, 2nd
// internal still in flight) must stay a provisional composition dispute and
// suppress short-circuit so a late internal data vote can still arrive.
func TestPermanentMissingDataPromotion_Safety_MidRoundDefersUntilRoundComplete(t *testing.T) {
	cfg := &config{
		maxParticipants:         4,
		agreementThreshold:      2,
		preferNonEmpty:          true,
		disputeBehavior:         common.ConsensusDisputeBehaviorReturnError,
		lowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorReturnError,
		requiredParticipants:    waivedInternalExternalReqs(2),
	}

	int1 := taggedUpstream("int-1", "type:internal")
	ext1 := taggedUpstream("ext-1", "type:external")
	ext2 := taggedUpstream("ext-2", "type:external")

	lg := zerolog.Nop()
	e := &executor{consensusPolicy: &consensusPolicy{logger: &lg, config: cfg}}

	analysis := analyze(cfg, []*execResult{
		errorFrom(int1, solanaMissingDataErr(-32001, "pruned", false), 0),
		errorFrom(ext1, solanaMissingDataErr(-32009, "skipped", true), 1),
		errorFrom(ext2, solanaMissingDataErr(-32009, "skipped", true), 2),
	})
	require.True(t, analysis.hasRemaining())

	winner := e.determineWinner(context.Background(), &lg, analysis)
	require.NotNil(t, winner.Error)
	assert.True(t, common.HasErrorCode(winner.Error, common.ErrCodeConsensusCompositionDispute), "expected provisional composition dispute, got: %v", winner.Error)
	_, sc := e.shouldShortCircuit(winner, analysis)
	assert.False(t, sc, "must not short-circuit before round completes")
}

// Safety: if a matching internal returns NonEmpty data while its sibling
// returns -32001, the data vote holds the internal quota and blocks promotion
// of the external -32009 group.
func TestPermanentMissingDataPromotion_Safety_InternalDataHoldsQuota(t *testing.T) {
	cfg := &config{
		maxParticipants:         4,
		agreementThreshold:      2,
		preferNonEmpty:          true,
		disputeBehavior:         common.ConsensusDisputeBehaviorReturnError,
		lowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorReturnError,
		requiredParticipants:    waivedInternalExternalReqs(2),
	}

	int1 := taggedUpstream("int-1", "type:internal")
	int2 := taggedUpstream("int-2", "type:internal")
	ext1 := taggedUpstream("ext-1", "type:external")
	ext2 := taggedUpstream("ext-2", "type:external")

	analysis := analyze(cfg, []*execResult{
		errorFrom(int1, solanaMissingDataErr(-32001, "pruned", false), 0),
		resultFrom(t, int2, "0xblockdata", 1),
		errorFrom(ext1, solanaMissingDataErr(-32009, "skipped", true), 2),
		errorFrom(ext2, solanaMissingDataErr(-32009, "skipped", true), 3),
	})
	require.False(t, analysis.hasRemaining())

	winner := winnerOf(cfg, analysis)
	require.NotNil(t, winner.Error)
	assert.False(t, common.IsPermanentlyMissingData(winner.Error), "internal data vote must hold quota and prevent permanent skip promotion")
	assert.True(t, common.HasErrorCode(winner.Error, common.ErrCodeConsensusCompositionDispute), "got: %v", winner.Error)
}

// Safety: a competing at-threshold execution revert must block permanent
// MissingData promotion even when internal MissingData abstainers waive.
func TestPermanentMissingDataPromotion_Safety_CompetingRevertBlocksPromotion(t *testing.T) {
	cfg := &config{
		maxParticipants:         6,
		agreementThreshold:      2,
		preferNonEmpty:          true,
		disputeBehavior:         common.ConsensusDisputeBehaviorReturnError,
		lowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorReturnError,
		requiredParticipants: []*common.ConsensusRequiredParticipant{
			{Tag: "type:internal", MinParticipants: 2, MinAgreement: 1, WaiveAgreementOnMissingData: true},
			{Tag: "type:external", MinParticipants: 4, MinAgreement: 2},
		},
	}

	int1 := taggedUpstream("int-1", "type:internal")
	int2 := taggedUpstream("int-2", "type:internal")
	ext1 := taggedUpstream("ext-1", "type:external")
	ext2 := taggedUpstream("ext-2", "type:external")
	ext3 := taggedUpstream("ext-3", "type:external")
	ext4 := taggedUpstream("ext-4", "type:external")

	execErr := common.NewErrEndpointExecutionException(
		common.NewErrJsonRpcExceptionInternal(3, 3, "execution reverted", nil, nil),
	)

	analysis := analyze(cfg, []*execResult{
		errorFrom(int1, solanaMissingDataErr(-32001, "pruned", false), 0),
		errorFrom(int2, solanaMissingDataErr(-32001, "pruned", false), 1),
		errorFrom(ext1, solanaMissingDataErr(-32009, "skipped", true), 2),
		errorFrom(ext2, solanaMissingDataErr(-32009, "skipped", true), 3),
		errorFrom(ext3, execErr, 4),
		errorFrom(ext4, execErr, 5),
	})
	require.False(t, analysis.hasRemaining())

	winner := winnerOf(cfg, analysis)
	require.NotNil(t, winner.Error)
	assert.False(t, common.IsPermanentlyMissingData(winner.Error), "competing at-threshold revert must block permanent MissingData promotion")
}

// When an at-threshold NonEmpty group exists alongside missingdata:permanent
// and waived internal missingdata, the NonEmpty path must run and never fall
// through to promote the permanent MissingData error.
func TestPermanentMissingDataPromotion_NonEmptyPreferredOverPermanentMissingData(t *testing.T) {
	cfg := &config{
		maxParticipants:         6,
		agreementThreshold:      2,
		preferNonEmpty:          true,
		disputeBehavior:         common.ConsensusDisputeBehaviorReturnError,
		lowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorReturnError,
		requiredParticipants: []*common.ConsensusRequiredParticipant{
			{Tag: "type:internal", MinParticipants: 2, MinAgreement: 1, WaiveAgreementOnMissingData: true},
			{Tag: "type:external", MinParticipants: 4, MinAgreement: 2},
		},
	}

	int1 := taggedUpstream("int-1", "type:internal")
	int2 := taggedUpstream("int-2", "type:internal")
	ext1 := taggedUpstream("ext-1", "type:external")
	ext2 := taggedUpstream("ext-2", "type:external")
	ext3 := taggedUpstream("ext-3", "type:external")
	ext4 := taggedUpstream("ext-4", "type:external")

	analysis := analyze(cfg, []*execResult{
		errorFrom(int1, solanaMissingDataErr(-32001, "pruned", false), 0),
		errorFrom(int2, solanaMissingDataErr(-32001, "pruned", false), 1),
		errorFrom(ext1, solanaMissingDataErr(-32009, "skipped", true), 2),
		errorFrom(ext2, solanaMissingDataErr(-32009, "skipped", true), 3),
		resultFrom(t, ext3, "0xblockdata", 4),
		resultFrom(t, ext4, "0xblockdata", 5),
	})
	require.False(t, analysis.hasRemaining())

	winner := winnerOf(cfg, analysis)
	assert.Nil(t, winner.Error, "expected NonEmpty data to win over permanent MissingData, got: %v", winner.Error)
	require.NotNil(t, winner.Result)
}

// Moving-tip 2-vs-2 tie: 1 internal + 1 external agree on the finalized block
// (already satisfying every requiredParticipants quota without needing a waiver)
// while the other internal + external lag behind and return transient -32004.
// promoteAbstentionWinner must promote the quota-satisfying NonEmpty group once
// the round completes, while still disputing against permanent MissingData (-32009).
func TestPromoteAbstentionWinner_QuotaSatisfiedNonEmptyBeatsTransientMissingDataTie(t *testing.T) {
	cfg := &config{
		maxParticipants:         4,
		agreementThreshold:      2,
		preferNonEmpty:          true,
		disputeBehavior:         common.ConsensusDisputeBehaviorReturnError,
		lowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorReturnError,
		requiredParticipants:    waivedInternalExternalReqs(2),
	}

	int1 := taggedUpstream("internal-purple", "type:internal")
	int2 := taggedUpstream("internal-red", "type:internal")
	ext1 := taggedUpstream("quicknode", "type:external")
	ext2 := taggedUpstream("alchemy", "type:external")

	t.Run("transient_missing_data_tie_promotes_quota_satisfying_non_empty", func(t *testing.T) {
		before := waiverCounterValue(t, "type:internal", waiverReasonMissingData)

		for run := 0; run < 10; run++ {
			analysis := analyze(cfg, []*execResult{
				resultFrom(t, ext1, "0xfinalizedblock", 0),
				resultFrom(t, int1, "0xfinalizedblock", 1),
				errorFrom(int2, solanaMissingDataErr(-32004, "Block not available for slot 481463953", false), 2),
				errorFrom(ext2, solanaMissingDataErr(-32004, "Block not available for slot 481463953", false), 3),
			})
			require.False(t, analysis.hasRemaining())

			winner := winnerOf(cfg, analysis)
			require.Nil(t, winner.Error, "quota-satisfying NonEmpty must win over tied transient -32004, got: %v", winner.Error)
			require.NotNil(t, winner.Result)
		}

		// No quota was waived because internal-purple already satisfied type:internal.
		assert.Equal(t, before, waiverCounterValue(t, "type:internal", waiverReasonMissingData))
	})

	t.Run("permanent_missing_data_tie_still_disputes", func(t *testing.T) {
		analysis := analyze(cfg, []*execResult{
			resultFrom(t, ext1, "0xfinalizedblock", 0),
			resultFrom(t, int1, "0xfinalizedblock", 1),
			errorFrom(int2, solanaMissingDataErr(-32009, "Slot was skipped", true), 2),
			errorFrom(ext2, solanaMissingDataErr(-32009, "Slot was skipped", true), 3),
		})
		require.False(t, analysis.hasRemaining())

		winner := winnerOf(cfg, analysis)
		require.NotNil(t, winner.Error, "NonEmpty vs permanent skipped-slot tie must dispute")
		assert.True(t, common.HasErrorCode(winner.Error, common.ErrCodeConsensusDispute), "got: %v", winner.Error)
	})

	t.Run("transient_missing_data_outnumbers_quota_satisfying_non_empty", func(t *testing.T) {
		cfg5 := &config{
			maxParticipants:         5,
			agreementThreshold:      2,
			preferNonEmpty:          true,
			disputeBehavior:         common.ConsensusDisputeBehaviorReturnError,
			lowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorReturnError,
			requiredParticipants:    waivedInternalExternalReqs(3),
		}
		int3 := taggedUpstream("internal-blue", "type:internal")

		before := waiverCounterValue(t, "type:internal", waiverReasonMissingData)

		// 3 transient -32004 vs 2 agreeing NonEmpty (1 internal + 1 external).
		// NonEmpty already satisfies both quotas without waiving; round is complete.
		analysis := analyze(cfg5, []*execResult{
			resultFrom(t, ext1, "0xfinalizedblock", 0),
			resultFrom(t, int1, "0xfinalizedblock", 1),
			errorFrom(int2, solanaMissingDataErr(-32004, "Block not available for slot 481463953", false), 2),
			errorFrom(int3, solanaMissingDataErr(-32004, "Block not available for slot 481463953", false), 3),
			errorFrom(ext2, solanaMissingDataErr(-32004, "Block not available for slot 481463953", false), 4),
		})
		require.False(t, analysis.hasRemaining())

		winner := winnerOf(cfg5, analysis)
		require.Nil(t, winner.Error, "quota-satisfying NonEmpty must win over outnumbering transient -32004, got: %v", winner.Error)
		require.NotNil(t, winner.Result)
		assert.Equal(t, before, waiverCounterValue(t, "type:internal", waiverReasonMissingData))
	})

	t.Run("mid_round_with_remaining_participants_does_not_promote", func(t *testing.T) {
		cfg5 := &config{
			maxParticipants:         5,
			agreementThreshold:      2,
			preferNonEmpty:          true,
			disputeBehavior:         common.ConsensusDisputeBehaviorReturnError,
			lowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorReturnError,
			requiredParticipants:    waivedInternalExternalReqs(3),
		}
		lg := zerolog.Nop()
		e := &executor{consensusPolicy: &consensusPolicy{logger: &lg, config: cfg5}}

		// 2 NonEmpty vs 2 transient -32004, with 5th participant still in flight.
		analysis := analyze(cfg5, []*execResult{
			resultFrom(t, ext1, "0xfinalizedblock", 0),
			resultFrom(t, int1, "0xfinalizedblock", 1),
			errorFrom(int2, solanaMissingDataErr(-32004, "Block not available for slot 481463953", false), 2),
			errorFrom(ext2, solanaMissingDataErr(-32004, "Block not available for slot 481463953", false), 3),
		})
		require.True(t, analysis.hasRemaining())

		winner := e.determineWinner(context.Background(), &lg, analysis)
		require.NotNil(t, winner.Error, "mid-round tie must defer until remaining participants finish")
		assert.True(t, common.HasErrorCode(winner.Error, common.ErrCodeConsensusDispute), "got: %v", winner.Error)
		_, sc := e.shouldShortCircuit(winner, analysis)
		assert.False(t, sc, "must not short-circuit while 5th participant is still in flight")
	})
}

func consensusUpstreamErrorCount(t *testing.T, labels metricsLabels, upstreamId, respType, errCode string) float64 {
	t.Helper()
	var m dto.Metric
	err := telemetry.MetricConsensusUpstreamErrors.WithLabelValues(
		labels.projectId,
		labels.networkId,
		upstreamId,
		labels.category,
		labels.finalityStr,
		respType,
		errCode,
		labels.userId,
		labels.agentName,
	).Write(&m)
	require.NoError(t, err)
	return m.GetCounter().GetValue()
}

// Verify trackAndPunishMisbehavingUpstreams resolves error winners via
// analysis.groupOf(winner) rather than falling back to the largest-count group.
// In 3-pruned-internals (-32001) vs 2-archive-externals (-32009), the promoted
// winner is missingdata:permanent (count 2): the 2 archive externals must be
// treated as agreeing (0 upstream error increments), the 3 pruned internals as
// disagreeing consensus errors (not misbehavior), and nobody punished.
func TestPermanentMissingDataPromotion_MisbehaviorTracksPromotedWinnerGroup(t *testing.T) {
	t.Run("promoted_permanent_missing_data_resolves_winner_group", func(t *testing.T) {
		cfg := &config{
			maxParticipants:         5,
			agreementThreshold:      2,
			preferNonEmpty:          true,
			disputeBehavior:         common.ConsensusDisputeBehaviorReturnError,
			lowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorReturnError,
			requiredParticipants:    waivedInternalExternalReqs(3),
		}
		int1 := taggedUpstream("misbeh-int-1", "type:internal")
		int2 := taggedUpstream("misbeh-int-2", "type:internal")
		int3 := taggedUpstream("misbeh-int-3", "type:internal")
		ext1 := taggedUpstream("misbeh-ext-1", "type:external")
		ext2 := taggedUpstream("misbeh-ext-2", "type:external")

		labels := metricsLabels{
			projectId:   "proj-perm-md-misbeh",
			networkId:   "svm:mainnet",
			method:      "getBlock",
			category:    "getBlock",
			finalityStr: "finalized",
			finality:    common.DataFinalityStateFinalized,
			userId:      "u",
			agentName:   "ag",
		}

		e := newPunishingExecutor(t, cfg, nil, zerolog.Disabled)
		lg := zerolog.Nop()
		analysis := analyze(cfg, []*execResult{
			errorFrom(int1, solanaMissingDataErr(-32001, "pruned", false), 0),
			errorFrom(int2, solanaMissingDataErr(-32001, "pruned", false), 1),
			errorFrom(int3, solanaMissingDataErr(-32001, "pruned", false), 2),
			errorFrom(ext1, solanaMissingDataErr(-32009, "skipped", true), 3),
			errorFrom(ext2, solanaMissingDataErr(-32009, "skipped", true), 4),
		})
		winner := e.determineWinner(context.Background(), &lg, analysis)
		require.True(t, common.IsPermanentlyMissingData(winner.Error))
		require.NotNil(t, analysis.groupOf(winner))
		require.Equal(t, "missingdata:permanent", analysis.groupOf(winner).Hash)

		beforeExt1 := consensusUpstreamErrorCount(t, labels, ext1.Id(), ResponseTypeConsensusError.String(), "ErrEndpointMissingData")
		beforeExt2 := consensusUpstreamErrorCount(t, labels, ext2.Id(), ResponseTypeConsensusError.String(), "ErrEndpointMissingData")
		beforeInt1 := consensusUpstreamErrorCount(t, labels, int1.Id(), ResponseTypeConsensusError.String(), "ErrEndpointMissingData")
		beforeInt2 := consensusUpstreamErrorCount(t, labels, int2.Id(), ResponseTypeConsensusError.String(), "ErrEndpointMissingData")
		beforeInt3 := consensusUpstreamErrorCount(t, labels, int3.Id(), ResponseTypeConsensusError.String(), "ErrEndpointMissingData")

		e.trackAndPunishMisbehavingUpstreams(&lg, nil, labels, winner, analysis)

		// Winning archive externals must NOT be charged as disagreeing errors.
		assert.Equal(t, beforeExt1, consensusUpstreamErrorCount(t, labels, ext1.Id(), ResponseTypeConsensusError.String(), "ErrEndpointMissingData"))
		assert.Equal(t, beforeExt2, consensusUpstreamErrorCount(t, labels, ext2.Id(), ResponseTypeConsensusError.String(), "ErrEndpointMissingData"))
		// Pruned internals disagree with the promoted permanent group and are tracked as upstream errors (not misbehavior).
		assert.Equal(t, beforeInt1+1, consensusUpstreamErrorCount(t, labels, int1.Id(), ResponseTypeConsensusError.String(), "ErrEndpointMissingData"))
		assert.Equal(t, beforeInt2+1, consensusUpstreamErrorCount(t, labels, int2.Id(), ResponseTypeConsensusError.String(), "ErrEndpointMissingData"))
		assert.Equal(t, beforeInt3+1, consensusUpstreamErrorCount(t, labels, int3.Id(), ResponseTypeConsensusError.String(), "ErrEndpointMissingData"))

		for _, u := range []common.Upstream{int1, int2, int3, ext1, ext2} {
			assert.Equal(t, 0, misbehaviorCount(u), "consensus errors must not record data misbehavior for %s", u.Id())
		}
	})

	t.Run("promoted_non_empty_over_transient_missing_data_does_not_punish_lagging_peers", func(t *testing.T) {
		cfg := &config{
			maxParticipants:         4,
			agreementThreshold:      2,
			preferNonEmpty:          true,
			disputeBehavior:         common.ConsensusDisputeBehaviorReturnError,
			lowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorReturnError,
			requiredParticipants:    waivedInternalExternalReqs(2),
		}
		int1 := taggedUpstream("tip-int-1", "type:internal")
		int2 := taggedUpstream("tip-int-2", "type:internal")
		ext1 := taggedUpstream("tip-ext-1", "type:external")
		ext2 := taggedUpstream("tip-ext-2", "type:external")

		labels := metricsLabels{
			projectId:   "proj-tip-tie-misbeh",
			networkId:   "svm:mainnet",
			method:      "getBlock",
			category:    "getBlock",
			finalityStr: "finalized",
			finality:    common.DataFinalityStateFinalized,
			userId:      "u",
			agentName:   "ag",
		}

		e := newPunishingExecutor(t, cfg, nil, zerolog.Disabled)
		lg := zerolog.Nop()
		analysis := analyze(cfg, []*execResult{
			resultFrom(t, ext1, "0xfinalizedblock", 0),
			resultFrom(t, int1, "0xfinalizedblock", 1),
			errorFrom(int2, solanaMissingDataErr(-32004, "Block not available", false), 2),
			errorFrom(ext2, solanaMissingDataErr(-32004, "Block not available", false), 3),
		})
		winner := e.determineWinner(context.Background(), &lg, analysis)
		require.Nil(t, winner.Error)
		require.NotNil(t, winner.Result)

		beforeInt2 := consensusUpstreamErrorCount(t, labels, int2.Id(), ResponseTypeConsensusError.String(), "ErrEndpointMissingData")
		beforeExt2 := consensusUpstreamErrorCount(t, labels, ext2.Id(), ResponseTypeConsensusError.String(), "ErrEndpointMissingData")

		e.trackAndPunishMisbehavingUpstreams(&lg, nil, labels, winner, analysis)

		// Lagging -32004 peers are tracked as consensus upstream errors, never as data misbehavior.
		assert.Equal(t, beforeInt2+1, consensusUpstreamErrorCount(t, labels, int2.Id(), ResponseTypeConsensusError.String(), "ErrEndpointMissingData"))
		assert.Equal(t, beforeExt2+1, consensusUpstreamErrorCount(t, labels, ext2.Id(), ResponseTypeConsensusError.String(), "ErrEndpointMissingData"))
		for _, u := range []common.Upstream{int1, int2, ext1, ext2} {
			assert.Equal(t, 0, misbehaviorCount(u), "lagging transient MissingData must not record misbehavior for %s", u.Id())
		}
	})
}
