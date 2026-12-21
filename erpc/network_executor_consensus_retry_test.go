package erpc

import (
	"context"
	"testing"

	"github.com/erpc/erpc/common"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubConsensusRunner struct{}

func (stubConsensusRunner) Run(
	ctx context.Context,
	req *common.NormalizedRequest,
	inner func(ctx context.Context, req *common.NormalizedRequest) (*common.NormalizedResponse, error),
) (*common.NormalizedResponse, error) {
	return inner(ctx, req)
}

func (stubConsensusRunner) HasSelector() bool { return false }

// Regression test: consensus slots (oneUpstreamOnly) must still honor
// RetryEmpty=false on transient ErrEndpointMissingData (e.g. Solana -32004
// when polling at the finalized tip) instead of retrying and wrapping in
// ErrFailsafeRetryExceeded.
func TestShouldRetryWithReason_ConsensusSlotRespectsRetryEmptyFalse(t *testing.T) {
	ctx := context.Background()
	lg := zerolog.Nop()

	fsCfg := &common.NetworkFailsafeConfig{
		MatchMethod: "getBlock",
		Retry: &common.RetryPolicyConfig{
			MaxAttempts: 2,
		},
		Consensus: &common.ConsensusPolicyConfig{
			MaxParticipants:    4,
			AgreementThreshold: 2,
		},
	}
	exec, err := NewNetworkExecutor(fsCfg, &lg, stubConsensusRunner{}, nil, nil)
	require.NoError(t, err)

	missingErr := common.NewErrEndpointMissingData(
		common.NewErrJsonRpcExceptionInternal(-32004, common.JsonRpcErrorMissingData, "Block not available for slot 481464544", nil, nil),
		nil,
	)

	t.Run("RetryEmpty_false_does_not_retry_in_consensus_slot", func(t *testing.T) {
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"getBlock","params":[481464544,{"commitment":"finalized"}],"id":1}`))
		req.SetDirectives(&common.RequestDirectives{RetryEmpty: false})
		require.True(t, exec.runsConsensus(req))
		assert.Equal(t, "", exec.shouldRetryWithReason(ctx, req, nil, missingErr, 0))
	})

	t.Run("RetryEmpty_true_retries_transient_missing_data_in_consensus_slot", func(t *testing.T) {
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"getBlock","params":[481464544,{"commitment":"finalized"}],"id":1}`))
		req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})
		require.True(t, exec.runsConsensus(req))
		assert.Equal(t, "missing_data", exec.shouldRetryWithReason(ctx, req, nil, missingErr, 0))
	})
}
