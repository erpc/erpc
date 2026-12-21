package erpc

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStatusCauseForBundle_ResponseTooLargeMajority(t *testing.T) {
	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{}]}`))

	t.Run("2x response too large + 1x retryable 429 returns HTTP 200", func(t *testing.T) {
		var errs sync.Map
		u1 := common.NewFakeUpstream("ups-1")
		u2 := common.NewFakeUpstream("ups-2")
		u3 := common.NewFakeUpstream("ups-3")
		errs.Store(u1, common.NewErrUpstreamRequest(common.NewErrEndpointResponseTooLarge(1024), u1, "evm:1", "eth_getLogs", 0, 1, 0, 0))
		errs.Store(u2, common.NewErrUpstreamRequest(common.NewErrEndpointResponseTooLarge(1024), u2, "evm:1", "eth_getLogs", 0, 1, 0, 0))
		errs.Store(u3, common.NewErrUpstreamRequest(common.NewErrEndpointCapacityExceeded(nil), u3, "evm:1", "eth_getLogs", 0, 1, 0, 0))

		bundle := common.NewErrUpstreamsExhausted(req, &errs, "proj", "evm:1", "eth_getLogs", time.Millisecond, 3, 0, 0, 3)
		errBody := buildErrorResponseBody(req, bundle, bundle, nil)
		status := determineResponseStatusCode(errBody)
		assert.Equal(t, http.StatusOK, status, "majority ErrEndpointResponseTooLarge must not leak minority retryable 429")
	})

	t.Run("1x response too large + 1x retryable 429 tie preserves HTTP 429", func(t *testing.T) {
		var errs sync.Map
		u1 := common.NewFakeUpstream("ups-1")
		u2 := common.NewFakeUpstream("ups-2")
		errs.Store(u1, common.NewErrUpstreamRequest(common.NewErrEndpointResponseTooLarge(1024), u1, "evm:1", "eth_getLogs", 0, 1, 0, 0))
		errs.Store(u2, common.NewErrUpstreamRequest(common.NewErrEndpointCapacityExceeded(nil), u2, "evm:1", "eth_getLogs", 0, 1, 0, 0))

		bundle := common.NewErrUpstreamsExhausted(req, &errs, "proj", "evm:1", "eth_getLogs", time.Millisecond, 2, 0, 0, 2)
		errBody := buildErrorResponseBody(req, bundle, bundle, nil)
		status := determineResponseStatusCode(errBody)
		assert.Equal(t, http.StatusTooManyRequests, status, "1-to-1 tie must preserve HTTP 429 backpressure")
	})
}

func TestNetworkExecutor_ResponseTooLargeOverridesEarlierEmptyBestResp(t *testing.T) {
	ctx := context.Background()
	lg := zerolog.Nop()
	exec := &networkExecutor{
		logger: &lg,
		cfg: &common.NetworkFailsafeConfig{
			Retry: &common.RetryPolicyConfig{
				MaxAttempts:            2,
				EmptyResultMaxAttempts: 2,
				Delay:                  common.Duration(time.Millisecond),
			},
		},
	}
	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"trace_block","params":["0x1"]}`))
	req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})

	attempt := 0
	resp, err := exec.runRetry(ctx, req, func(ctx context.Context, a int) (*common.NormalizedResponse, error) {
		attempt++
		if a == 0 {
			jrr, jerr := common.NewJsonRpcResponseFromBytes([]byte("1"), []byte("[]"), nil)
			require.NoError(t, jerr)
			emptyResp := common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(jrr)
			req.SetLastValidResponse(ctx, emptyResp)
			return emptyResp, nil
		}
		return nil, common.NewErrEndpointResponseTooLarge(1024)
	}, nil, nil)

	assert.Equal(t, 2, attempt)
	assert.Nil(t, resp, "earlier unaccepted empty [] from round 1 must not mask round 2 ErrEndpointResponseTooLarge")
	require.Error(t, err)
	assert.True(t, common.HasErrorCode(err, common.ErrCodeEndpointResponseTooLarge))
	assert.False(t, common.HasErrorCode(err, common.ErrCodeFailsafeRetryExceeded), "authoritative response cap error should not be wrapped in retry-exceeded")
}
