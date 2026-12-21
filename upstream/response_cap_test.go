package upstream

import (
	"context"
	"net/url"
	"testing"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/failsafe"
	"github.com/stretchr/testify/assert"
)

func TestUpstreamResponseTooLarge_OutcomeAndBreaker(t *testing.T) {
	u, _ := url.Parse("http://127.0.0.1:8545")
	capErr := common.NewErrEndpointResponseTooLarge(1024)
	sharedErr := common.NewErrEndpointTransportFailure(u, common.ErrSharedResponseLimitExceeded)
	plainTransportErr := common.NewErrEndpointTransportFailure(u, assert.AnError)

	assert.Equal(t, common.UpstreamOutcomeClientError, classifyUpstreamOutcome(nil, capErr))
	assert.Equal(t, failsafe.OutcomeIgnore, upstreamBreakerOutcome(context.Background(), nil, capErr))
	assert.Equal(t, failsafe.OutcomeIgnore, upstreamBreakerOutcome(context.Background(), nil, sharedErr), "shared batch/WS response cap must not trip circuit breaker")
	assert.Equal(t, failsafe.OutcomeFailure, upstreamBreakerOutcome(context.Background(), nil, plainTransportErr), "genuine transport failures must still trip circuit breaker")
}
