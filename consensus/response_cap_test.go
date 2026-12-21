package consensus

import (
	"testing"

	"github.com/erpc/erpc/common"
	"github.com/stretchr/testify/assert"
)

func TestConsensus_ResponseTooLargeIsAgreedUponAndDistinctHash(t *testing.T) {
	ups := common.NewFakeUpstream("ups-consensus-cap")
	rawErr := common.NewErrEndpointResponseTooLarge(1024)
	wrappedErr := common.NewErrUpstreamRequest(rawErr, ups, "evm:1", "eth_getLogs", 0, 1, 0, 0)

	assert.True(t, isAgreedUponError(rawErr))
	assert.True(t, isAgreedUponError(wrappedErr))
	assert.Equal(t, string(common.ErrCodeEndpointResponseTooLarge), errorToConsensusHash(rawErr))
	assert.Equal(t, string(common.ErrCodeEndpointResponseTooLarge), errorToConsensusHash(wrappedErr))
	assert.NotEqual(t, "error:generic", errorToConsensusHash(wrappedErr))
}
