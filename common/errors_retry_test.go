package common

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestIsRetryableTowardNetwork_EmptyUpstreamsExhausted(t *testing.T) {
	t.Run("ErrUpstreamsExhausted_NoErrors_ShouldNotBeRetryable", func(t *testing.T) {
		// When ErrUpstreamsExhausted has no underlying errors, it should NOT be retryable
		errMap := &sync.Map{}

		exhaustedErr := NewErrUpstreamsExhausted(
			nil, errMap, "project", "evm:1", "eth_call",
			500*time.Millisecond, 1, 0, 0, 0,
		)

		result := IsRetryableTowardNetwork(exhaustedErr)

		assert.False(t, result,
			"ErrUpstreamsExhausted with no underlying errors should NOT be retryable")
	})
}

func TestIsRetryableTowardNetwork_MissingDataError(t *testing.T) {
	t.Run("SingleMissingDataError_ShouldBeRetryable", func(t *testing.T) {
		missingDataErr := NewErrEndpointMissingData(
			NewErrJsonRpcExceptionInternal(-32000, -32014, "missing trie node", nil, nil),
			nil,
		)

		result := IsRetryableTowardNetwork(missingDataErr)

		assert.True(t, result, "Single ErrEndpointMissingData should be retryable toward network")
	})

	t.Run("MissingDataError_RetryableTowardUpstream", func(t *testing.T) {
		missingDataErr := NewErrEndpointMissingData(
			NewErrJsonRpcExceptionInternal(-32000, -32014, "missing trie node", nil, nil),
			nil,
		)

		result := IsRetryableTowardsUpstream(missingDataErr)

		assert.True(t, result, "ErrEndpointMissingData should be retryable toward upstream (respects emptyResultDelay)")
	})

	t.Run("ErrUpstreamsExhausted_AllMissingData_ShouldBeRetryable", func(t *testing.T) {
		err1 := NewErrEndpointMissingData(
			NewErrJsonRpcExceptionInternal(-32000, -32014, "missing trie node 1", nil, nil),
			nil,
		)
		err2 := NewErrEndpointMissingData(
			NewErrJsonRpcExceptionInternal(-32000, -32014, "missing trie node 2", nil, nil),
			nil,
		)

		errMap := &sync.Map{}
		errMap.Store("upstream1", err1)
		errMap.Store("upstream2", err2)

		exhaustedErr := NewErrUpstreamsExhausted(
			nil, errMap, "project", "evm:42161", "eth_call",
			500*time.Millisecond, 1, 0, 0, 2,
		)

		result := IsRetryableTowardNetwork(exhaustedErr)

		assert.True(t, result,
			"ErrUpstreamsExhausted with all ErrEndpointMissingData should be retryable toward network")
	})

	t.Run("ErrUpstreamsExhausted_MixedErrors_ShouldBeRetryable", func(t *testing.T) {
		timeoutErr := NewErrEndpointRequestTimeout(time.Second, nil)
		missingDataErr := NewErrEndpointMissingData(
			NewErrJsonRpcExceptionInternal(-32000, -32014, "missing trie node", nil, nil),
			nil,
		)

		errMap := &sync.Map{}
		errMap.Store("upstream1", timeoutErr)
		errMap.Store("upstream2", missingDataErr)

		exhaustedErr := NewErrUpstreamsExhausted(
			nil, errMap, "project", "evm:1", "eth_call",
			500*time.Millisecond, 1, 0, 0, 2,
		)

		result := IsRetryableTowardNetwork(exhaustedErr)

		assert.True(t, result,
			"ErrUpstreamsExhausted with mixed errors should be retryable toward network")
	})
}

func TestIsRetryableTowardNetwork_ServerSideException(t *testing.T) {
	t.Run("SingleServerSideException_ShouldBeRetryable", func(t *testing.T) {
		serverErr := NewErrEndpointServerSideException(
			NewErrJsonRpcExceptionInternal(-32000, -32000, "Internal server error", nil, nil),
			map[string]interface{}{"statusCode": 500},
			500,
		)

		result := IsRetryableTowardNetwork(serverErr)

		assert.True(t, result, "Single ErrEndpointServerSideException should be retryable toward network")
	})

	t.Run("ErrUpstreamsExhausted_AllServerSideExceptions_ShouldBeRetryable", func(t *testing.T) {
		err1 := NewErrEndpointServerSideException(
			NewErrJsonRpcExceptionInternal(-32000, -32000, "Internal server error", nil, nil),
			map[string]interface{}{"statusCode": 500},
			500,
		)
		err2 := NewErrEndpointServerSideException(
			NewErrJsonRpcExceptionInternal(-32000, -32000, "Internal server error", nil, nil),
			map[string]interface{}{"statusCode": 500},
			500,
		)

		errMap := &sync.Map{}
		errMap.Store("upstream1", err1)
		errMap.Store("upstream2", err2)

		exhaustedErr := NewErrUpstreamsExhausted(
			nil, errMap, "project", "evm:42161", "eth_call",
			500*time.Millisecond, 1, 0, 0, 2,
		)

		result := IsRetryableTowardNetwork(exhaustedErr)

		assert.True(t, result,
			"ErrUpstreamsExhausted with all server-side exceptions should be retryable toward network")
	})
}

func TestIsRetryableTowardNetwork_ExecutionException(t *testing.T) {
	t.Run("ExecutionException_NotRetryableTowardNetwork", func(t *testing.T) {
		execErr := NewErrEndpointExecutionException(
			NewErrJsonRpcExceptionInternal(3, 3, "execution reverted", nil, nil),
		)

		result := IsRetryableTowardNetwork(execErr)

		assert.False(t, result, "ErrEndpointExecutionException should NOT be retryable toward network")
	})

	t.Run("ErrUpstreamsExhausted_AllExecutionExceptions_ShouldNotRetry", func(t *testing.T) {
		err1 := NewErrEndpointExecutionException(
			NewErrJsonRpcExceptionInternal(3, 3, "execution reverted", nil, nil),
		)
		err2 := NewErrEndpointExecutionException(
			NewErrJsonRpcExceptionInternal(3, 3, "execution reverted", nil, nil),
		)

		errMap := &sync.Map{}
		errMap.Store("upstream1", err1)
		errMap.Store("upstream2", err2)

		exhaustedErr := NewErrUpstreamsExhausted(
			nil, errMap, "project", "evm:1", "eth_call",
			500*time.Millisecond, 1, 0, 0, 2,
		)

		result := IsRetryableTowardNetwork(exhaustedErr)

		assert.False(t, result,
			"ErrUpstreamsExhausted with all execution exceptions should NOT be retryable")
	})
}

func TestIsRetryableTowardNetwork_ClientError(t *testing.T) {
	t.Run("ClientError_IsRetryable", func(t *testing.T) {
		clientErr := NewErrEndpointClientSideException(
			NewErrJsonRpcExceptionInternal(-32600, -32600, "Invalid Request", nil, nil),
		)

		result := IsRetryableTowardNetwork(clientErr)

		// Client errors don't have retryableTowardNetwork: false set explicitly,
		// so they're retryable toward network by default
		assert.True(t, result, "Client-side errors are retryable toward network by default")
		assert.True(t, IsRetryableTowardsUpstream(clientErr), "Default client-side errors remain retryable toward upstream")
	})

	t.Run("ClientError_NonRetryableTowardNetwork_StopsUpstreamRetryToo", func(t *testing.T) {
		// Covers both EVM rule 18d and BDS/gRPC InvalidArgument (common/grpc_errors.go)
		// which return ErrEndpointClientSideException.WithRetryableTowardNetwork(false).
		clientErr := NewErrEndpointClientSideException(
			NewErrJsonRpcExceptionInternal(-32602, JsonRpcErrorInvalidArgument, "invalid argument", nil, nil),
		).WithRetryableTowardNetwork(false)

		assert.False(t, IsRetryableTowardNetwork(clientErr))
		assert.False(t, IsRetryableTowardsUpstream(clientErr), "non-retryable client errors must not retry on the same upstream")
	})
}

func TestIsRetryableTowardNetwork_Timeout(t *testing.T) {
	t.Run("TimeoutError_ShouldBeRetryable", func(t *testing.T) {
		timeoutErr := NewErrEndpointRequestTimeout(time.Second, nil)

		result := IsRetryableTowardNetwork(timeoutErr)

		assert.True(t, result, "Timeout errors should be retryable toward network")
	})

	t.Run("ErrUpstreamsExhausted_AllTimeouts_ShouldBeRetryable", func(t *testing.T) {
		err1 := NewErrEndpointRequestTimeout(time.Second, nil)
		err2 := NewErrEndpointRequestTimeout(time.Second, nil)

		errMap := &sync.Map{}
		errMap.Store("upstream1", err1)
		errMap.Store("upstream2", err2)

		exhaustedErr := NewErrUpstreamsExhausted(
			nil, errMap, "project", "evm:1", "eth_call",
			500*time.Millisecond, 1, 0, 0, 2,
		)

		result := IsRetryableTowardNetwork(exhaustedErr)

		assert.True(t, result,
			"ErrUpstreamsExhausted with all timeouts should be retryable toward network")
	})
}

func TestIsRetryableTowardNetwork_UserReportedScenario(t *testing.T) {
	t.Run("MissingTrieNode_ArbitrumScenario", func(t *testing.T) {
		innerErr := NewErrJsonRpcExceptionInternal(
			-32000,
			-32014,
			"missing trie node 0000000000000000000000000000000000000000000000000000000000000000 (path ) <nil>",
			nil,
			map[string]interface{}{"statusCode": 200},
		)

		missingDataErr := NewErrEndpointMissingData(innerErr, nil)

		errMap := &sync.Map{}
		errMap.Store("repository-1-evm:42161", missingDataErr)

		exhaustedErr := NewErrUpstreamsExhausted(
			nil, errMap, "main", "evm:42161", "eth_call",
			132*time.Millisecond, 1, 0, 0, 1,
		)

		result := IsRetryableTowardNetwork(exhaustedErr)

		assert.True(t, result,
			"eth_call with missing trie node should trigger network-level retry")
	})

	t.Run("InternalServerError_ArbitrumScenario", func(t *testing.T) {
		innerErr := NewErrJsonRpcExceptionInternal(
			-32000, -32000, "Internal server error", nil,
			map[string]interface{}{"statusCode": 500},
		)

		serverErr := NewErrEndpointServerSideException(
			innerErr,
			map[string]interface{}{"statusCode": 500},
			500,
		)

		errMap := &sync.Map{}
		errMap.Store("repository-1-evm:42161", serverErr)

		exhaustedErr := NewErrUpstreamsExhausted(
			nil, errMap, "main", "evm:42161", "eth_call",
			73*time.Millisecond, 1, 0, 0, 1,
		)

		result := IsRetryableTowardNetwork(exhaustedErr)

		assert.True(t, result,
			"Internal server error (HTTP 500) should trigger network-level retry")
	})
}

func TestHasErrorCode_NestedErrors(t *testing.T) {
	t.Run("FindsCodeInNestedError", func(t *testing.T) {
		innerErr := NewErrJsonRpcExceptionInternal(-32000, -32014, "missing trie node", nil, nil)
		missingDataErr := NewErrEndpointMissingData(innerErr, nil)

		assert.True(t, HasErrorCode(missingDataErr, ErrCodeEndpointMissingData))
		assert.True(t, HasErrorCode(missingDataErr, ErrCodeJsonRpcExceptionInternal))
	})
}

func TestClassifySeverity_InvalidRequest(t *testing.T) {
	// An invalid/malformed request is the caller's fault, not an infra failure:
	// it must be info severity and must never be retried at either scope.
	err := NewErrInvalidRequest(errors.New("fromBlock (10) must be <= toBlock (5)"))

	t.Run("IsInfoSeverity", func(t *testing.T) {
		assert.Equal(t, SeverityInfo, ClassifySeverity(err),
			"ErrInvalidRequest is a client error and must be info, not critical")
	})
	t.Run("IsClientError", func(t *testing.T) {
		assert.True(t, IsClientError(err))
	})
	t.Run("NotRetryableTowardsUpstream", func(t *testing.T) {
		assert.False(t, IsRetryableTowardsUpstream(err),
			"no upstream will accept a malformed request — same-upstream retry is pointless")
	})
	t.Run("NotRetryableTowardNetwork", func(t *testing.T) {
		assert.False(t, IsRetryableTowardNetwork(err),
			"failing over a malformed request to another upstream is pointless")
	})
}

func TestClassifySeverity_UpstreamBlockUnavailable(t *testing.T) {
	// Block-unavailable means an upstream simply hasn't synced the requested block
	// yet — a warning (self-healing), not a critical infra error. Crucially, its
	// retry nuance (network_executor's block-time catch-up) must be UNCHANGED.
	err := NewErrUpstreamBlockUnavailable("upstream1", 1000, 990, 980)

	t.Run("IsWarningSeverity", func(t *testing.T) {
		assert.Equal(t, SeverityWarning, ClassifySeverity(err),
			"block-unavailable is an expected catch-up condition, not critical")
	})
	t.Run("StaysRetryableTowardsUpstream", func(t *testing.T) {
		assert.True(t, IsRetryableTowardsUpstream(err),
			"REGRESSION GUARD: network_executor block-time catch-up retry depends on this staying true")
	})
	t.Run("StaysRetryableTowardNetwork", func(t *testing.T) {
		assert.True(t, IsRetryableTowardNetwork(err),
			"REGRESSION GUARD: block-unavailable must still fail over across upstreams")
	})
}

func TestClassifySeverity_EndpointMissingData(t *testing.T) {
	// "Block not yet indexed" is an expected transient condition — same rationale as
	// ErrUpstreamBlockUnavailable. Should be warning, not critical.
	err := NewErrEndpointMissingData(
		fmt.Errorf("slot 12345 not yet indexed by provider"),
		nil,
	)

	t.Run("IsWarningSeverity", func(t *testing.T) {
		assert.Equal(t, SeverityWarning, ClassifySeverity(err),
			"missing-data is a self-healing indexing lag condition, not critical")
	})
	t.Run("StaysRetryableTowardsUpstream", func(t *testing.T) {
		assert.True(t, IsRetryableTowardsUpstream(err),
			"REGRESSION GUARD: 500ms indexing-lag retry depends on missing-data staying retryable")
	})
	t.Run("ExhaustedWrappingMissingData_IsWarningSeverity", func(t *testing.T) {
		// ErrUpstreamsExhausted wrapping all-missing causes should also be warning
		// (HasErrorCode recurses through errors.Join).
		exhausted := NewErrUpstreamsExhaustedWithCause(err)
		assert.Equal(t, SeverityWarning, ClassifySeverity(exhausted),
			"exhausted(all-missing-data) is still a transient indexing lag, not critical")
	})
}

func TestClassifySeverity_NetworkNotSupported(t *testing.T) {
	// Either "client requested an unconfigured network" or "upstreams not ready yet
	// during bootstrap" — a client/transient condition, never a critical infra error.
	err := NewErrNetworkNotSupported("myproject", "evm:99999")

	t.Run("IsWarningSeverity", func(t *testing.T) {
		assert.Equal(t, SeverityWarning, ClassifySeverity(err),
			"network-not-supported is client/transient, not a critical infra error")
	})
	t.Run("StaysRetryableTowardsUpstream", func(t *testing.T) {
		assert.True(t, IsRetryableTowardsUpstream(err),
			"REGRESSION GUARD: registry.go's network-readiness wait loop returns this as "+
				"retryable so bootstrap recovery works — it must stay retryable")
	})
}

func TestClassifySeverity_NotImplemented(t *testing.T) {
	// ErrNotImplemented is a deterministic pre-forward rejection — a stateful
	// method under multiple upstreams, or eth_accounts/eth_sign. No upstream
	// will ever accept it and no retry or operator action can fix it, so it must
	// not page: not retryable, warning severity (not the critical fall-through).
	err := NewErrNotImplemented("stateful method requires a single targeted upstream")
	assert.False(t, IsRetryableTowardsUpstream(err),
		"not-implemented is a deterministic rejection — retrying is pointless")
	assert.Equal(t, SeverityWarning, ClassifySeverity(err),
		"not-implemented must be warning, not the critical fall-through")
}

func TestClassifySeverity_SubscriptionNotFound(t *testing.T) {
	// eth_unsubscribe for an already-gone / unknown subscription is a benign
	// client condition (JSON-RPC convention is to return false, not fault). It
	// must classify as a client error → info severity, not the critical
	// fall-through that would page on routine WS unsubscribe churn.
	err := NewErrSubscriptionNotFound("0xdeadbeef")
	assert.True(t, IsClientError(err), "subscription-not-found is a client condition")
	assert.Equal(t, SeverityInfo, ClassifySeverity(err),
		"subscription-not-found must be info, not the critical fall-through")
}

func BenchmarkIsRetryableTowardNetwork(b *testing.B) {
	missingDataErr := NewErrEndpointMissingData(
		NewErrJsonRpcExceptionInternal(-32000, -32014, "missing trie node", nil, nil),
		nil,
	)

	errMap := &sync.Map{}
	errMap.Store("upstream1", missingDataErr)

	exhaustedErr := NewErrUpstreamsExhausted(
		nil, errMap, "project", "evm:1", "eth_call",
		100*time.Millisecond, 1, 0, 0, 1,
	)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		IsRetryableTowardNetwork(exhaustedErr)
	}
}
