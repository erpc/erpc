package upstream

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/erpc/erpc/architecture/evm"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/matchers"
	"github.com/failsafe-go/failsafe-go"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
)

// Mock upstream for testing
type mockUpstreamForRetry struct {
	mock.Mock
	common.Upstream
}

func (m *mockUpstreamForRetry) Config() *common.UpstreamConfig {
	args := m.Called()
	return args.Get(0).(*common.UpstreamConfig)
}

func (m *mockUpstreamForRetry) EvmSyncingState() common.EvmSyncingState {
	args := m.Called()
	return args.Get(0).(common.EvmSyncingState)
}

func (m *mockUpstreamForRetry) EvmAssertBlockAvailability(ctx context.Context, forMethod string, confidence common.AvailbilityConfidence, forceRefreshIfStale bool, blockNumber int64) (bool, error) {
	args := m.Called(ctx, forMethod, confidence, forceRefreshIfStale, blockNumber)
	return args.Bool(0), args.Error(1)
}

// Add other required methods to satisfy the interface
func (m *mockUpstreamForRetry) Id() string {
	return "mock-upstream"
}

func (m *mockUpstreamForRetry) NetworkId() string {
	return "evm:123"
}

func (m *mockUpstreamForRetry) VendorName() string {
	return "mock"
}

func (m *mockUpstreamForRetry) Logger() *zerolog.Logger {
	logger := zerolog.New(nil)
	return &logger
}

func (m *mockUpstreamForRetry) EvmStatePoller() common.EvmStatePoller {
	return nil
}

func (m *mockUpstreamForRetry) EvmIsBlockFinalized(ctx context.Context, blockNumber int64, forceFreshIfStale bool) (bool, error) {
	return false, nil
}

func (m *mockUpstreamForRetry) EvmLatestBlock() (int64, error) {
	return 0, nil
}

func (m *mockUpstreamForRetry) EvmFinalizedBlock() (int64, error) {
	return 0, nil
}

func (m *mockUpstreamForRetry) EvmGetChainId(ctx context.Context) (string, error) {
	return "1", nil
}

func (m *mockUpstreamForRetry) EvmEffectiveLatestBlock() int64 {
	return 0
}

func (m *mockUpstreamForRetry) EvmEffectiveFinalizedBlock() int64 {
	return 0
}

func (m *mockUpstreamForRetry) EvmBlockAvailabilityBounds() (int64, int64) {
	return math.MinInt64, math.MaxInt64
}

// Test helper to execute retry policy
func executeRetryPolicy(t *testing.T, cfg *common.RetryPolicyConfig, scope common.Scope, response *common.NormalizedResponse, err error) (attempts int, finalErr error) {
	policy, policyErr := createRetryPolicy(scope, cfg, nil)
	assert.NoError(t, policyErr)

	executor := failsafe.NewExecutor(policy)
	attempts = 0

	_, finalErr = executor.GetWithExecution(func(exec failsafe.Execution[*common.NormalizedResponse]) (*common.NormalizedResponse, error) {
		attempts = exec.Attempts()
		// Always return the same response/error to test if retry logic is triggered
		return response, err
	})

	return attempts, finalErr
}

// Helper to create a mock response
func createMockResponse(isEmpty bool, request *common.NormalizedRequest, upstream common.Upstream) *common.NormalizedResponse {
	resp := common.NewNormalizedResponse().WithRequest(request)
	if upstream != nil {
		resp.SetUpstream(upstream)
	}

	if isEmpty {
		// Set empty result
		resp = resp.WithJsonRpcResponse(common.MustNewJsonRpcResponseFromBytes([]byte(`"0x1"`), []byte(`[]`), nil))
	} else {
		// Set non-empty result
		resp = resp.WithJsonRpcResponse(common.MustNewJsonRpcResponseFromBytes([]byte(`"0x1"`), []byte(`[{"data": "0x123"}]`), nil))
	}

	return resp
}

func TestRetryPolicy_EmptyResultWithConfidence(t *testing.T) {
	tests := []struct {
		name            string
		confidence      common.AvailbilityConfidence
		blockAvailable  bool
		expectedRetries int
		description     string
	}{
		{
			name:            "Finalized_BlockAvailable_NoRetry",
			confidence:      common.AvailbilityConfidenceFinalized,
			blockAvailable:  true,
			expectedRetries: 1, // No retry, only initial attempt
			description:     "When block is finalized and available, should not retry empty response",
		},
		{
			name:            "Finalized_BlockNotAvailable_Retry",
			confidence:      common.AvailbilityConfidenceFinalized,
			blockAvailable:  false,
			expectedRetries: 3, // Should retry up to max attempts
			description:     "When block is not finalized, should retry empty response up to max attempts",
		},
		{
			name:            "BlockHead_BlockAvailable_NoRetry",
			confidence:      common.AvailbilityConfidenceBlockHead,
			blockAvailable:  true,
			expectedRetries: 1, // No retry
			description:     "When block is available at head, should not retry empty response",
		},
		{
			name:            "BlockHead_BlockNotAvailable_Retry",
			confidence:      common.AvailbilityConfidenceBlockHead,
			blockAvailable:  false,
			expectedRetries: 3, // Should retry up to max attempts
			description:     "When block is not available at head, should retry empty response up to max attempts",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create retry config with confidence
			cfg := &common.RetryPolicyConfig{
				MaxAttempts:           3,
				EmptyResultConfidence: tt.confidence,
			}

			// Create mock request
			req := common.NewNormalizedRequest([]byte(`{"method":"eth_getBlockByNumber","params":["0x64",true],"id":1,"jsonrpc":"2.0"}`))
			req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})

			// Create mock upstream
			mockUpstream := new(mockUpstreamForRetry)
			mockUpstream.On("Config").Return(&common.UpstreamConfig{
				Type: common.UpstreamTypeEvm,
				Evm:  &common.EvmUpstreamConfig{},
			}).Maybe()
			mockUpstream.On("EvmSyncingState").Return(common.EvmSyncingStateNotSyncing).Maybe()
			mockUpstream.On("EvmAssertBlockAvailability", mock.Anything, "eth_getBlockByNumber", tt.confidence, false, int64(100)).Return(tt.blockAvailable, nil).Maybe()

			// Create mock response
			mockResp := createMockResponse(true, req, mockUpstream)

			// Execute retry policy
			attempts, _ := executeRetryPolicy(t, cfg, common.ScopeNetwork, mockResp, nil)

			assert.Equal(t, tt.expectedRetries, attempts, tt.description)
			mockUpstream.AssertExpectations(t)
		})
	}
}

func TestRetryPolicy_EmptyResultWithIgnore(t *testing.T) {
	tests := []struct {
		name            string
		method          string
		ignoreList      []string
		expectedRetries int
		description     string
	}{
		{
			name:            "MethodInIgnoreList_ShouldNotRetry",
			method:          "eth_getBalance",
			ignoreList:      []string{"eth_getBalance", "eth_getCode"},
			expectedRetries: 1, // No retry
			description:     "When method is in ignore list, should NOT retry empty response",
		},
		{
			name:            "MethodNotInIgnoreList_CheckAvailability",
			method:          "eth_getTransactionReceipt",
			ignoreList:      []string{"eth_getBalance", "eth_getCode"},
			expectedRetries: 3, // Should retry up to max attempts (no block number in request)
			description:     "When method is not in ignore list and has no block number, should retry",
		},
		{
			name:            "EmptyIgnoreList_CheckAvailability",
			method:          "eth_getBalance",
			ignoreList:      []string{},
			expectedRetries: 1, // No retry
			description:     "When ignore list is empty, should check block availability",
		},
		{
			name:            "NilIgnoreList_CheckAvailability",
			method:          "eth_getBalance",
			ignoreList:      nil,
			expectedRetries: 1, // No retry
			description:     "When ignore list is nil, should check block availability",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create retry config with ignore list
			cfg := &common.RetryPolicyConfig{
				MaxAttempts:           3,
				EmptyResultAccept:     tt.ignoreList,
				EmptyResultConfidence: common.AvailbilityConfidenceBlockHead,
			}

			// Create mock request
			req := common.NewNormalizedRequest([]byte(`{"method":"` + tt.method + `","params":["0x742d35Cc6634C0532925a3b844Bc9e7595f8fA49","0x64"],"id":1,"jsonrpc":"2.0"}`))
			req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})

			// Create mock upstream
			mockUpstream := new(mockUpstreamForRetry)
			mockUpstream.On("Config").Return(&common.UpstreamConfig{
				Type: common.UpstreamTypeEvm,
				Evm:  &common.EvmUpstreamConfig{},
			}).Maybe()
			mockUpstream.On("EvmSyncingState").Return(common.EvmSyncingStateNotSyncing).Maybe()

			// Only expect availability check if method is not in ignore list
			shouldCheckAvailability := true
			for _, ignore := range tt.ignoreList {
				if ignore == tt.method {
					shouldCheckAvailability = false
					break
				}
			}
			if shouldCheckAvailability {
				mockUpstream.On("EvmAssertBlockAvailability", mock.Anything, tt.method, common.AvailbilityConfidenceBlockHead, false, int64(100)).Return(true, nil).Maybe()
			}

			// Create mock response
			mockResp := createMockResponse(true, req, mockUpstream)

			// Execute retry policy
			attempts, _ := executeRetryPolicy(t, cfg, common.ScopeNetwork, mockResp, nil)

			assert.Equal(t, tt.expectedRetries, attempts, tt.description)
			mockUpstream.AssertExpectations(t)
		})
	}
}

func TestRetryPolicy_EdgeCases(t *testing.T) {
	t.Run("NonEmptyResponse_NoRetry", func(t *testing.T) {
		cfg := &common.RetryPolicyConfig{
			MaxAttempts:           3,
			EmptyResultConfidence: common.AvailbilityConfidenceFinalized,
		}

		req := common.NewNormalizedRequest([]byte(`{"method":"eth_getBalance","params":["0x123"],"id":1,"jsonrpc":"2.0"}`))
		req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})

		mockResp := createMockResponse(false, req, nil) // Non-empty response

		attempts, _ := executeRetryPolicy(t, cfg, common.ScopeNetwork, mockResp, nil)
		assert.Equal(t, 1, attempts, "Non-empty response should not be retried")
	})

	t.Run("NoRetryEmptyDirective_NoRetry", func(t *testing.T) {
		cfg := &common.RetryPolicyConfig{
			MaxAttempts:           3,
			EmptyResultConfidence: common.AvailbilityConfidenceFinalized,
		}

		req := common.NewNormalizedRequest([]byte(`{"method":"eth_getBalance","params":["0x123"],"id":1,"jsonrpc":"2.0"}`))
		req.SetDirectives(&common.RequestDirectives{RetryEmpty: false}) // RetryEmpty is false

		mockResp := createMockResponse(true, req, nil)

		attempts, _ := executeRetryPolicy(t, cfg, common.ScopeNetwork, mockResp, nil)
		assert.Equal(t, 1, attempts, "Empty response without RetryEmpty directive should not be retried")
	})

	t.Run("SyncingUpstream_AlwaysRetry", func(t *testing.T) {
		cfg := &common.RetryPolicyConfig{
			MaxAttempts:           3,
			EmptyResultConfidence: common.AvailbilityConfidenceFinalized,
		}

		req := common.NewNormalizedRequest([]byte(`{"method":"eth_getBlockByNumber","params":["0x64",true],"id":1,"jsonrpc":"2.0"}`))
		req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})

		mockUpstream := new(mockUpstreamForRetry)
		mockUpstream.On("Config").Return(&common.UpstreamConfig{
			Type: common.UpstreamTypeEvm,
			Evm:  &common.EvmUpstreamConfig{},
		}).Maybe()
		mockUpstream.On("EvmSyncingState").Return(common.EvmSyncingStateSyncing).Maybe() // Syncing state

		mockResp := createMockResponse(true, req, mockUpstream)

		attempts, _ := executeRetryPolicy(t, cfg, common.ScopeNetwork, mockResp, nil)
		assert.Equal(t, 3, attempts, "Empty response from syncing upstream should always be retried up to max attempts")
	})

	t.Run("NoBlockNumber_AlwaysRetry", func(t *testing.T) {
		cfg := &common.RetryPolicyConfig{
			MaxAttempts:           3,
			EmptyResultConfidence: common.AvailbilityConfidenceFinalized,
		}

		// Request without block number
		req := common.NewNormalizedRequest([]byte(`{"method":"eth_getBalance","params":["0x123"],"id":1,"jsonrpc":"2.0"}`))
		req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})

		mockUpstream := new(mockUpstreamForRetry)
		mockUpstream.On("Config").Return(&common.UpstreamConfig{
			Type: common.UpstreamTypeEvm,
			Evm:  &common.EvmUpstreamConfig{},
		}).Maybe()
		mockUpstream.On("EvmSyncingState").Return(common.EvmSyncingStateNotSyncing).Maybe()

		mockResp := createMockResponse(true, req, mockUpstream)

		attempts, _ := executeRetryPolicy(t, cfg, common.ScopeNetwork, mockResp, nil)
		assert.Equal(t, 3, attempts, "Empty response without block number should be retried up to max attempts")
	})

	t.Run("AvailabilityCheckError_Retry", func(t *testing.T) {
		cfg := &common.RetryPolicyConfig{
			MaxAttempts:           3,
			EmptyResultConfidence: common.AvailbilityConfidenceFinalized,
		}

		req := common.NewNormalizedRequest([]byte(`{"method":"eth_getBlockByNumber","params":["0x64",true],"id":1,"jsonrpc":"2.0"}`))
		req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})

		mockUpstream := new(mockUpstreamForRetry)
		mockUpstream.On("Config").Return(&common.UpstreamConfig{
			Type: common.UpstreamTypeEvm,
			Evm:  &common.EvmUpstreamConfig{},
		}).Maybe()
		mockUpstream.On("EvmSyncingState").Return(common.EvmSyncingStateNotSyncing).Maybe()
		mockUpstream.On("EvmAssertBlockAvailability", mock.Anything, "eth_getBlockByNumber", common.AvailbilityConfidenceFinalized, false, int64(100)).
			Return(false, errors.New("availability check failed")).Maybe()

		mockResp := createMockResponse(true, req, mockUpstream)

		attempts, _ := executeRetryPolicy(t, cfg, common.ScopeNetwork, mockResp, nil)
		assert.Equal(t, 3, attempts, "Empty response with availability check error should be retried up to max attempts")
	})

	t.Run("ErrorResponse_AlwaysRetry", func(t *testing.T) {
		cfg := &common.RetryPolicyConfig{
			MaxAttempts:           3,
			EmptyResultConfidence: common.AvailbilityConfidenceFinalized,
		}

		// Test with error instead of response
		attempts, _ := executeRetryPolicy(t, cfg, common.ScopeNetwork, nil, errors.New("some error"))
		assert.Equal(t, 3, attempts, "Error responses should be retried up to max attempts")
	})

	t.Run("WriteMethod_NoRetry", func(t *testing.T) {
		cfg := &common.RetryPolicyConfig{
			MaxAttempts:           3,
			EmptyResultConfidence: common.AvailbilityConfidenceFinalized,
		}

		req := common.NewNormalizedRequest([]byte(`{"method":"eth_sendTransaction","params":[],"id":1,"jsonrpc":"2.0"}`))
		req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})

		mockResp := createMockResponse(true, req, nil)

		// Write methods should not be retried even with error
		attempts, _ := executeRetryPolicy(t, cfg, common.ScopeNetwork, mockResp, errors.New("some error"))
		assert.Equal(t, 1, attempts, "Write methods should not be retried")
	})
}

func TestRetryPolicy_NonRetryableTowardNetwork(t *testing.T) {
	cfg := &common.RetryPolicyConfig{MaxAttempts: 3}

	t.Run("ExplicitlyNonRetryable_StopsAfterOneAttempt", func(t *testing.T) {
		nonRetryable := common.NewErrEndpointClientSideException(
			errors.New("deterministic client error"),
		).WithRetryableTowardNetwork(false)

		attempts, _ := executeRetryPolicy(t, cfg, common.ScopeNetwork, nil, nonRetryable)
		assert.Equal(t, 1, attempts, "errors marked non-retryable toward network must not retry")
	})

	t.Run("DefaultRetryable_RetriesToMaxAttempts", func(t *testing.T) {
		attempts, _ := executeRetryPolicy(t, cfg, common.ScopeNetwork, nil, errors.New("generic error"))
		assert.Equal(t, 3, attempts, "errors without an explicit non-retryable hint keep default retry behavior")
	})

	// Mixed-bundle regression: ErrUpstreamsExhausted wrapping one explicitly
	// non-retryable child and one plain error must NOT short-circuit. Mirrors
	// IsRetryableTowardNetwork's "any retryable child → retry" semantics and
	// guards against a DeepSearch fan-out picking up the flag from a single
	// child (child order via sync.Map.Range is non-deterministic).
	t.Run("MixedExhausted_FallsThroughToDefaultRetry", func(t *testing.T) {
		nonRetryable := common.NewErrEndpointClientSideException(
			errors.New("deterministic child"),
		).WithRetryableTowardNetwork(false)
		retryable := errors.New("transient child")

		exhausted := &common.ErrUpstreamsExhausted{
			BaseError: common.BaseError{
				Code:    common.ErrCodeUpstreamsExhausted,
				Message: "all upstream attempts failed",
				Cause:   errors.Join(nonRetryable, retryable),
			},
		}

		attempts, _ := executeRetryPolicy(t, cfg, common.ScopeNetwork, nil, exhausted)
		assert.Equal(t, 3, attempts, "mixed exhausted bundle with any retryable child must still retry")
	})

	t.Run("AllNonRetryableExhausted_StopsAfterOneAttempt", func(t *testing.T) {
		a := common.NewErrEndpointClientSideException(
			errors.New("deterministic a"),
		).WithRetryableTowardNetwork(false)
		b := common.NewErrEndpointClientSideException(
			errors.New("deterministic b"),
		).WithRetryableTowardNetwork(false)

		exhausted := &common.ErrUpstreamsExhausted{
			BaseError: common.BaseError{
				Code:    common.ErrCodeUpstreamsExhausted,
				Message: "all upstream attempts failed",
				Cause:   errors.Join(a, b),
			},
		}

		attempts, _ := executeRetryPolicy(t, cfg, common.ScopeNetwork, nil, exhausted)
		assert.Equal(t, 1, attempts, "exhausted bundle where every child is explicitly non-retryable must not retry")
	})
}

func TestRetryPolicy_CombinedConfidenceAndIgnore(t *testing.T) {
	t.Run("MethodInIgnoreList_IgnoresConfidence", func(t *testing.T) {
		cfg := &common.RetryPolicyConfig{
			MaxAttempts:           3,
			EmptyResultConfidence: common.AvailbilityConfidenceFinalized,
			EmptyResultAccept:     []string{"eth_getBalance"},
		}

		req := common.NewNormalizedRequest([]byte(`{"method":"eth_getBalance","params":["0x742d35Cc6634C0532925a3b844Bc9e7595f8fA49","0x64"],"id":1,"jsonrpc":"2.0"}`))
		req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})

		mockUpstream := new(mockUpstreamForRetry)
		mockUpstream.On("Config").Return(&common.UpstreamConfig{
			Type: common.UpstreamTypeEvm,
			Evm:  &common.EvmUpstreamConfig{},
		}).Maybe()
		mockUpstream.On("EvmSyncingState").Return(common.EvmSyncingStateNotSyncing).Maybe()
		// Should not call EvmAssertBlockAvailability because method is in ignore list

		mockResp := createMockResponse(true, req, mockUpstream)

		attempts, _ := executeRetryPolicy(t, cfg, common.ScopeNetwork, mockResp, nil)
		assert.Equal(t, 1, attempts, "Method in ignore list should NOT retry empty response")
		mockUpstream.AssertExpectations(t)
		mockUpstream.AssertNotCalled(t, "EvmAssertBlockAvailability", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("MethodNotInIgnoreList_UsesConfidence", func(t *testing.T) {
		cfg := &common.RetryPolicyConfig{
			MaxAttempts:           3,
			EmptyResultConfidence: common.AvailbilityConfidenceFinalized,
			EmptyResultAccept:     []string{"eth_getBalance"},
		}

		req := common.NewNormalizedRequest([]byte(`{"method":"eth_getBlockByNumber","params":["0x64",true],"id":1,"jsonrpc":"2.0"}`))
		req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})

		mockUpstream := new(mockUpstreamForRetry)
		mockUpstream.On("Config").Return(&common.UpstreamConfig{
			Type: common.UpstreamTypeEvm,
			Evm:  &common.EvmUpstreamConfig{},
		}).Maybe()
		mockUpstream.On("EvmSyncingState").Return(common.EvmSyncingStateNotSyncing).Maybe()
		mockUpstream.On("EvmAssertBlockAvailability", mock.Anything, "eth_getBlockByNumber", common.AvailbilityConfidenceFinalized, false, int64(100)).
			Return(true, nil).Maybe()

		mockResp := createMockResponse(true, req, mockUpstream)

		attempts, _ := executeRetryPolicy(t, cfg, common.ScopeNetwork, mockResp, nil)
		assert.Equal(t, 1, attempts, "Method not in ignore list should use confidence check")
		mockUpstream.AssertExpectations(t)
	})
}

func TestRetryPolicy_UpstreamScope(t *testing.T) {
	t.Run("UpstreamScope_NoEmptyRetryLogic", func(t *testing.T) {
		cfg := &common.RetryPolicyConfig{
			MaxAttempts:           3,
			EmptyResultConfidence: common.AvailbilityConfidenceFinalized,
			EmptyResultAccept:     []string{"eth_getBalance"},
		}

		req := common.NewNormalizedRequest([]byte(`{"method":"eth_getBalance","params":["0x742d35Cc6634C0532925a3b844Bc9e7595f8fA49","0x64"],"id":1,"jsonrpc":"2.0"}`))
		req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})

		mockResp := createMockResponse(true, req, nil)

		// Upstream scope with error should retry
		attempts, _ := executeRetryPolicy(t, cfg, common.ScopeUpstream, mockResp, errors.New("some error"))
		assert.Equal(t, 3, attempts, "Upstream scope should retry on error up to max attempts")

		// Upstream scope without error should not retry empty responses
		attempts, _ = executeRetryPolicy(t, cfg, common.ScopeUpstream, mockResp, nil)
		assert.Equal(t, 1, attempts, "Upstream scope should not retry empty responses without error")
	})
}

func TestRetryPolicy_MaxAttemptsRespected(t *testing.T) {
	cfg := &common.RetryPolicyConfig{
		MaxAttempts:           2, // Only allow 2 attempts total
		EmptyResultConfidence: common.AvailbilityConfidenceBlockHead,
	}

	req := common.NewNormalizedRequest([]byte(`{"method":"eth_getBlockByNumber","params":["0x64",true],"id":1,"jsonrpc":"2.0"}`))
	req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})

	mockUpstream := new(mockUpstreamForRetry)
	mockUpstream.On("Config").Return(&common.UpstreamConfig{
		Type: common.UpstreamTypeEvm,
		Evm:  &common.EvmUpstreamConfig{},
	}).Maybe()
	mockUpstream.On("EvmSyncingState").Return(common.EvmSyncingStateNotSyncing).Maybe()
	mockUpstream.On("EvmAssertBlockAvailability", mock.Anything, "eth_getBlockByNumber", common.AvailbilityConfidenceBlockHead, false, int64(100)).
		Return(false, nil).Maybe() // Block not available, should retry

	mockResp := createMockResponse(true, req, mockUpstream)

	policy, err := createRetryPolicy(common.ScopeNetwork, cfg, nil)
	assert.NoError(t, err)

	executor := failsafe.NewExecutor(policy)
	attempts := 0

	_, _ = executor.GetWithExecution(func(exec failsafe.Execution[*common.NormalizedResponse]) (*common.NormalizedResponse, error) {
		attempts = exec.Attempts()
		// Always return empty response to trigger retry
		return mockResp, nil
	})

	assert.Equal(t, 2, attempts, "Should respect MaxAttempts limit")
}

func TestRetryPolicy_Debug(t *testing.T) {
	// Create retry config with confidence
	cfg := &common.RetryPolicyConfig{
		MaxAttempts:           3,
		EmptyResultConfidence: common.AvailbilityConfidenceFinalized,
	}

	// Create mock request
	req := common.NewNormalizedRequest([]byte(`{"method":"eth_getBlockByNumber","params":["0x64",true],"id":1,"jsonrpc":"2.0"}`))
	req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})

	// Test block extraction
	_, bn, err := evm.ExtractBlockReferenceFromRequest(context.TODO(), req)
	t.Logf("Block extraction: bn=%d, err=%v", bn, err)

	// Create mock upstream
	mockUpstream := new(mockUpstreamForRetry)
	mockUpstream.On("Config").Return(&common.UpstreamConfig{
		Type: common.UpstreamTypeEvm,
		Evm:  &common.EvmUpstreamConfig{},
	}).Maybe()
	mockUpstream.On("EvmSyncingState").Return(common.EvmSyncingStateNotSyncing).Maybe()
	mockUpstream.On("EvmAssertBlockAvailability", mock.Anything, "eth_getBlockByNumber", common.AvailbilityConfidenceFinalized, false, int64(100)).Return(true, nil).Maybe()

	// Create mock response
	mockResp := createMockResponse(true, req, mockUpstream)

	// Execute retry policy
	attempts, _ := executeRetryPolicy(t, cfg, common.ScopeNetwork, mockResp, nil)

	t.Logf("Attempts: %d", attempts)
}

func TestRetryPolicy_SimpleEmpty(t *testing.T) {
	// Very simple test to verify the basic retry logic
	cfg := &common.RetryPolicyConfig{
		MaxAttempts:           2,
		EmptyResultConfidence: common.AvailbilityConfidenceFinalized,
	}

	// Test with error - should retry
	policy, _ := createRetryPolicy(common.ScopeNetwork, cfg, nil)
	executor := failsafe.NewExecutor(policy)
	attempts := 0

	_, _ = executor.GetWithExecution(func(exec failsafe.Execution[*common.NormalizedResponse]) (*common.NormalizedResponse, error) {
		attempts = exec.Attempts()
		return nil, errors.New("some error")
	})

	assert.Equal(t, 2, attempts, "Should retry on error")

	// Test with non-empty response - should NOT retry
	req := common.NewNormalizedRequest([]byte(`{"method":"eth_getBalance","params":["0x123"],"id":1,"jsonrpc":"2.0"}`))
	req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})
	nonEmptyResp := createMockResponse(false, req, nil)

	executor2 := failsafe.NewExecutor(policy)
	attempts2 := 0

	_, _ = executor2.GetWithExecution(func(exec failsafe.Execution[*common.NormalizedResponse]) (*common.NormalizedResponse, error) {
		attempts2 = exec.Attempts()
		return nonEmptyResp, nil
	})

	assert.Equal(t, 1, attempts2, "Should not retry non-empty response")

	// Test with empty response but no RetryEmpty directive - should NOT retry
	req2 := common.NewNormalizedRequest([]byte(`{"method":"eth_getBalance","params":["0x123"],"id":1,"jsonrpc":"2.0"}`))
	req2.SetDirectives(&common.RequestDirectives{RetryEmpty: false})
	emptyResp := createMockResponse(true, req2, nil)

	executor3 := failsafe.NewExecutor(policy)
	attempts3 := 0

	_, _ = executor3.GetWithExecution(func(exec failsafe.Execution[*common.NormalizedResponse]) (*common.NormalizedResponse, error) {
		attempts3 = exec.Attempts()
		return emptyResp, nil
	})

	assert.Equal(t, 1, attempts3, "Should not retry without RetryEmpty directive")
}

func TestRetryPolicy_EmptyWithUpstream(t *testing.T) {
	cfg := &common.RetryPolicyConfig{
		MaxAttempts:           3,
		EmptyResultConfidence: common.AvailbilityConfidenceFinalized,
	}

	// Create mock request with block number
	req := common.NewNormalizedRequest([]byte(`{"method":"eth_getBlockByNumber","params":["0x64",true],"id":1,"jsonrpc":"2.0"}`))
	req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})

	// Test 1: Empty response with no upstream - should retry
	emptyResp := createMockResponse(true, req, nil)

	policy, _ := createRetryPolicy(common.ScopeNetwork, cfg, nil)
	executor := failsafe.NewExecutor(policy)
	attempts := 0

	_, _ = executor.GetWithExecution(func(exec failsafe.Execution[*common.NormalizedResponse]) (*common.NormalizedResponse, error) {
		attempts = exec.Attempts()
		return emptyResp, nil
	})

	assert.Equal(t, 3, attempts, "Should retry empty response with no upstream")

	// Test 2: Empty response with upstream but wrong type - should retry
	mockUpstream := new(mockUpstreamForRetry)
	mockUpstream.On("Config").Return(&common.UpstreamConfig{
		Type: "solana", // Not EVM
	})

	emptyResp2 := createMockResponse(true, req, mockUpstream)

	executor2 := failsafe.NewExecutor(policy)
	attempts2 := 0

	_, _ = executor2.GetWithExecution(func(exec failsafe.Execution[*common.NormalizedResponse]) (*common.NormalizedResponse, error) {
		attempts2 = exec.Attempts()
		return emptyResp2, nil
	})

	assert.Equal(t, 3, attempts2, "Should retry empty response with non-EVM upstream")
}

func TestRetryPolicy_EmptyWithEvmUpstream(t *testing.T) {
	cfg := &common.RetryPolicyConfig{
		MaxAttempts:           3,
		EmptyResultConfidence: common.AvailbilityConfidenceFinalized,
		EmptyResultAccept:     []string{},
	}

	// Create mock request with block number
	req := common.NewNormalizedRequest([]byte(`{"method":"eth_getBlockByNumber","params":["0x64",true],"id":1,"jsonrpc":"2.0"}`))
	req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})

	// Test with EVM upstream that is syncing - should retry
	mockUpstream := new(mockUpstreamForRetry)
	mockUpstream.On("Config").Return(&common.UpstreamConfig{
		Type: common.UpstreamTypeEvm,
		Evm:  &common.EvmUpstreamConfig{},
	})
	mockUpstream.On("EvmSyncingState").Return(common.EvmSyncingStateSyncing)

	emptyResp := createMockResponse(true, req, mockUpstream)

	policy, _ := createRetryPolicy(common.ScopeNetwork, cfg, nil)
	executor := failsafe.NewExecutor(policy)
	attempts := 0

	_, _ = executor.GetWithExecution(func(exec failsafe.Execution[*common.NormalizedResponse]) (*common.NormalizedResponse, error) {
		attempts = exec.Attempts()
		return emptyResp, nil
	})

	assert.Equal(t, 3, attempts, "Should retry empty response when upstream is syncing")
	mockUpstream.AssertNotCalled(t, "EvmAssertBlockAvailability", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)

	// Test with EVM upstream that is NOT syncing and block is available
	mockUpstream2 := new(mockUpstreamForRetry)
	mockUpstream2.On("Config").Return(&common.UpstreamConfig{
		Type: common.UpstreamTypeEvm,
		Evm:  &common.EvmUpstreamConfig{},
	})
	mockUpstream2.On("EvmSyncingState").Return(common.EvmSyncingStateNotSyncing)
	mockUpstream2.On("EvmAssertBlockAvailability", mock.Anything, "eth_getBlockByNumber", common.AvailbilityConfidenceFinalized, false, int64(100)).Return(true, nil)

	emptyResp2 := createMockResponse(true, req, mockUpstream2)

	executor2 := failsafe.NewExecutor(policy)
	attempts2 := 0
	callCount := 0

	_, _ = executor2.GetWithExecution(func(exec failsafe.Execution[*common.NormalizedResponse]) (*common.NormalizedResponse, error) {
		attempts2 = exec.Attempts()
		callCount++
		t.Logf("Attempt %d, call count %d", attempts2, callCount)
		return emptyResp2, nil
	})

	t.Logf("Final attempts: %d", attempts2)
	assert.Equal(t, 1, attempts2, "Should NOT retry empty response when block is available")
	mockUpstream2.AssertExpectations(t)
}

func TestRetryPolicy_TypeAssertion(t *testing.T) {
	// Test type assertion directly
	mockUpstream := new(mockUpstreamForRetry)
	mockUpstream.On("Config").Return(&common.UpstreamConfig{
		Type: common.UpstreamTypeEvm,
		Evm:  &common.EvmUpstreamConfig{},
	})

	// Check if it implements common.Upstream
	var _ common.Upstream = mockUpstream

	// Check if it can be type asserted to EvmUpstream
	if evmUp, ok := interface{}(mockUpstream).(common.EvmUpstream); ok {
		t.Logf("Type assertion to EvmUpstream succeeded: %T", evmUp)
	} else {
		t.Errorf("Type assertion to EvmUpstream failed for %T", mockUpstream)
	}
}

// TestFailsafeMatcher_Behavior covers the matcher selection logic that
// getFailsafeExecutor (and the cache layer) rely on. The previous version of
// this test was vacuous — it constructed FailsafeConfig literals and asserted
// the field values back, never invoking the matcher engine. This rewrite
// exercises matchers.MatchConfig directly with realistic configs.
//
// Replacement for PR #388 review item T-1. See also matchers/matcher_bench_test.go
// for the hot-path performance benchmarks that satisfy review item T-7.
func TestFailsafeMatcher_Behavior(t *testing.T) {
	t.Run("SingleFinality_MatchesOnlyFinalized", func(t *testing.T) {
		cfg := &common.MatcherConfig{
			Method:   "eth_getBlockByNumber",
			Finality: []common.DataFinalityState{common.DataFinalityStateFinalized},
			Action:   common.MatcherInclude,
		}
		// Same method + finalized → match
		assert.True(t, matchers.MatchConfig(cfg, "evm:1", "eth_getBlockByNumber", nil, common.DataFinalityStateFinalized, false))
		// Same method + realtime → reject (finality constraint)
		assert.False(t, matchers.MatchConfig(cfg, "evm:1", "eth_getBlockByNumber", nil, common.DataFinalityStateRealtime, false))
		// Different method → reject
		assert.False(t, matchers.MatchConfig(cfg, "evm:1", "eth_call", nil, common.DataFinalityStateFinalized, false))
	})

	t.Run("ArrayFinality_MatchesAnyOf", func(t *testing.T) {
		cfg := &common.MatcherConfig{
			Method: "eth_*",
			Finality: []common.DataFinalityState{
				common.DataFinalityStateFinalized,
				common.DataFinalityStateUnfinalized,
			},
			Action: common.MatcherInclude,
		}
		assert.True(t, matchers.MatchConfig(cfg, "evm:1", "eth_call", nil, common.DataFinalityStateFinalized, false))
		assert.True(t, matchers.MatchConfig(cfg, "evm:1", "eth_call", nil, common.DataFinalityStateUnfinalized, false))
		assert.False(t, matchers.MatchConfig(cfg, "evm:1", "eth_call", nil, common.DataFinalityStateRealtime, false),
			"realtime not in finality slice → reject")
	})

	t.Run("WildcardMethod_AllVariants", func(t *testing.T) {
		// Lock in WildcardMatch's behavior at the matcher boundary. Pipe-OR
		// patterns are common in production (for example an upstreamDefaults rule matching
		// `eth_getLogs|eth_getBlockReceipts|eth_getTransactionReceipt` shape).
		t.Run("StarMatchesEverything", func(t *testing.T) {
			cfg := &common.MatcherConfig{Method: "*", Action: common.MatcherInclude}
			assert.True(t, matchers.MatchConfig(cfg, "evm:1", "anything_at_all", nil, common.DataFinalityStateFinalized, false))
		})
		t.Run("PrefixGlob", func(t *testing.T) {
			cfg := &common.MatcherConfig{Method: "eth_*", Action: common.MatcherInclude}
			assert.True(t, matchers.MatchConfig(cfg, "evm:1", "eth_call", nil, common.DataFinalityStateFinalized, false))
			assert.False(t, matchers.MatchConfig(cfg, "evm:1", "trace_call", nil, common.DataFinalityStateFinalized, false))
		})
		t.Run("PipeOr", func(t *testing.T) {
			cfg := &common.MatcherConfig{
				Method: "eth_getLogs|eth_getBlockReceipts|eth_getTransactionReceipt",
				Action: common.MatcherInclude,
			}
			assert.True(t, matchers.MatchConfig(cfg, "evm:1", "eth_getLogs", nil, common.DataFinalityStateFinalized, false))
			assert.True(t, matchers.MatchConfig(cfg, "evm:1", "eth_getBlockReceipts", nil, common.DataFinalityStateFinalized, false))
			assert.False(t, matchers.MatchConfig(cfg, "evm:1", "eth_call", nil, common.DataFinalityStateFinalized, false))
		})
	})

	t.Run("NetworkScope_FiltersByChain", func(t *testing.T) {
		// PR #388 review item T-10: Network field on MatcherConfig is the
		// headline new capability per the PR title. Verify the matcher engine
		// honors the network scope.
		cfg := &common.MatcherConfig{
			Network: "evm:1",
			Method:  "eth_*",
			Action:  common.MatcherInclude,
		}
		assert.True(t, matchers.MatchConfig(cfg, "evm:1", "eth_call", nil, common.DataFinalityStateFinalized, false))
		assert.False(t, matchers.MatchConfig(cfg, "evm:137", "eth_call", nil, common.DataFinalityStateFinalized, false),
			"network constraint should reject other chains")
	})

	t.Run("EmptyConstraint_NilMeansNoFilter", func(t *testing.T) {
		// PR #388 pointer-types fix (Bugbot #7): a matcher with no explicit
		// `empty:` field used to default to CacheEmptyBehaviorIgnore (zero
		// value), which silently filtered out empty responses. With the
		// pointer-types refactor, nil now means "no constraint".
		cfg := &common.MatcherConfig{Method: "*", Action: common.MatcherInclude}
		// Both empty and non-empty responses match when no constraint set.
		assert.True(t, matchers.MatchConfig(cfg, "evm:1", "eth_getLogs", nil, common.DataFinalityStateFinalized, true),
			"empty response should match when matcher.Empty is nil")
		assert.True(t, matchers.MatchConfig(cfg, "evm:1", "eth_getLogs", nil, common.DataFinalityStateFinalized, false),
			"non-empty response should match when matcher.Empty is nil")
	})

	t.Run("EmptyConstraint_OnlyMatchesEmpty", func(t *testing.T) {
		only := common.CacheEmptyBehaviorOnly
		cfg := &common.MatcherConfig{Method: "*", Empty: &only, Action: common.MatcherInclude}
		assert.True(t, matchers.MatchConfig(cfg, "evm:1", "eth_getLogs", nil, common.DataFinalityStateFinalized, true),
			"empty:only matcher should match empty responses")
		assert.False(t, matchers.MatchConfig(cfg, "evm:1", "eth_getLogs", nil, common.DataFinalityStateFinalized, false),
			"empty:only matcher should reject non-empty responses")
	})

	t.Run("EmptyConstraint_IgnoreExcludesEmpty", func(t *testing.T) {
		ignore := common.CacheEmptyBehaviorIgnore
		cfg := &common.MatcherConfig{Method: "*", Empty: &ignore, Action: common.MatcherInclude}
		assert.False(t, matchers.MatchConfig(cfg, "evm:1", "eth_getLogs", nil, common.DataFinalityStateFinalized, true),
			"empty:ignore matcher should reject empty responses")
		assert.True(t, matchers.MatchConfig(cfg, "evm:1", "eth_getLogs", nil, common.DataFinalityStateFinalized, false),
			"empty:ignore matcher should match non-empty responses")
	})
}

func executeRetryPolicyWithContext(t *testing.T, cfg *common.RetryPolicyConfig, scope common.Scope, response *common.NormalizedResponse, err error, ctx context.Context) (attempts int, finalErr error) {
	policy, policyErr := createRetryPolicy(scope, cfg, nil)
	assert.NoError(t, policyErr)

	executor := failsafe.NewExecutor(policy).WithContext(ctx)
	attempts = 0

	_, finalErr = executor.GetWithExecution(func(exec failsafe.Execution[*common.NormalizedResponse]) (*common.NormalizedResponse, error) {
		attempts = exec.Attempts()
		return response, err
	})

	return attempts, finalErr
}

func TestRetryPolicy_MissingDataErrorVsEmptyResponse(t *testing.T) {
	t.Run("MissingDataError_MethodInAcceptList_ShouldRetry", func(t *testing.T) {
		cfg := &common.RetryPolicyConfig{
			MaxAttempts:       3,
			EmptyResultAccept: []string{"eth_call"},
		}

		req := common.NewNormalizedRequest([]byte(`{"method":"eth_call","params":[{"to":"0x1234"},"0x64"],"id":1,"jsonrpc":"2.0"}`))
		req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})

		missingDataErr := &common.ErrEndpointMissingData{
			BaseError: common.BaseError{
				Code:    common.ErrCodeEndpointMissingData,
				Message: "remote endpoint does not have this data",
			},
		}
		exhaustedErr := &common.ErrUpstreamsExhausted{
			BaseError: common.BaseError{
				Code:    common.ErrCodeUpstreamsExhausted,
				Message: "all upstream attempts failed",
				Cause:   errors.Join(missingDataErr),
			},
		}

		ctx := context.WithValue(context.Background(), common.RequestContextKey, req)
		attempts, _ := executeRetryPolicyWithContext(t, cfg, common.ScopeNetwork, nil, exhaustedErr, ctx)
		assert.Equal(t, 3, attempts,
			"ErrEndpointMissingData is a transient error (e.g. 'header not found'), "+
				"emptyResultAccept should NOT suppress retry for errors — only for genuinely empty responses")
	})

	t.Run("MissingDataError_RetryEmptyDisabled_NoRetry", func(t *testing.T) {
		cfg := &common.RetryPolicyConfig{
			MaxAttempts:       3,
			EmptyResultAccept: []string{"eth_call"},
		}

		req := common.NewNormalizedRequest([]byte(`{"method":"eth_call","params":[{"to":"0x1234"},"0x64"],"id":1,"jsonrpc":"2.0"}`))
		req.SetDirectives(&common.RequestDirectives{RetryEmpty: false})

		missingDataErr := &common.ErrEndpointMissingData{
			BaseError: common.BaseError{
				Code:    common.ErrCodeEndpointMissingData,
				Message: "remote endpoint does not have this data",
			},
		}
		exhaustedErr := &common.ErrUpstreamsExhausted{
			BaseError: common.BaseError{
				Code:    common.ErrCodeUpstreamsExhausted,
				Message: "all upstream attempts failed",
				Cause:   errors.Join(missingDataErr),
			},
		}

		ctx := context.WithValue(context.Background(), common.RequestContextKey, req)
		attempts, _ := executeRetryPolicyWithContext(t, cfg, common.ScopeNetwork, nil, exhaustedErr, ctx)
		assert.Equal(t, 1, attempts,
			"Explicit RetryEmpty=false should suppress retry for MissingData errors")
	})

	t.Run("MissingDataError_PlusBlockUnavailable_ShouldRetry", func(t *testing.T) {
		cfg := &common.RetryPolicyConfig{
			MaxAttempts:       3,
			EmptyResultAccept: []string{"eth_call"},
		}

		req := common.NewNormalizedRequest([]byte(`{"method":"eth_call","params":[{"to":"0x1234"},"0x64"],"id":1,"jsonrpc":"2.0"}`))
		req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})

		missingDataErr := &common.ErrEndpointMissingData{
			BaseError: common.BaseError{
				Code:    common.ErrCodeEndpointMissingData,
				Message: "remote endpoint does not have this data",
			},
		}
		blockUnavailableErr1 := common.NewErrUpstreamBlockUnavailable("alchemy", 100, 99, 95)
		blockUnavailableErr2 := common.NewErrUpstreamBlockUnavailable("chainstack", 100, 99, 94)
		blockUnavailableErr3 := common.NewErrUpstreamBlockUnavailable("gcs", 100, 99, 95)

		exhaustedErr := &common.ErrUpstreamsExhausted{
			BaseError: common.BaseError{
				Code:    common.ErrCodeUpstreamsExhausted,
				Message: "all upstream attempts failed",
				Cause:   errors.Join(missingDataErr, blockUnavailableErr1, blockUnavailableErr2, blockUnavailableErr3),
			},
		}

		ctx := context.WithValue(context.Background(), common.RequestContextKey, req)
		attempts, _ := executeRetryPolicyWithContext(t, cfg, common.ScopeNetwork, nil, exhaustedErr, ctx)
		assert.Equal(t, 3, attempts,
			"ErrEndpointMissingData + ErrUpstreamBlockUnavailable should retry")
	})

	t.Run("BlockUnavailable_Only_ShouldRetry", func(t *testing.T) {
		cfg := &common.RetryPolicyConfig{
			MaxAttempts:       3,
			EmptyResultAccept: []string{"eth_call"},
		}

		req := common.NewNormalizedRequest([]byte(`{"method":"eth_call","params":[{"to":"0x1234"},"0x64"],"id":1,"jsonrpc":"2.0"}`))
		req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})

		blockUnavailableErr1 := common.NewErrUpstreamBlockUnavailable("alchemy", 100, 99, 95)
		blockUnavailableErr2 := common.NewErrUpstreamBlockUnavailable("chainstack", 100, 99, 94)

		exhaustedErr := &common.ErrUpstreamsExhausted{
			BaseError: common.BaseError{
				Code:    common.ErrCodeUpstreamsExhausted,
				Message: "all upstream attempts failed",
				Cause:   errors.Join(blockUnavailableErr1, blockUnavailableErr2),
			},
		}

		ctx := context.WithValue(context.Background(), common.RequestContextKey, req)
		attempts, _ := executeRetryPolicyWithContext(t, cfg, common.ScopeNetwork, nil, exhaustedErr, ctx)
		assert.Equal(t, 3, attempts,
			"ErrUpstreamBlockUnavailable alone should always retry")
	})
}

func TestResolveBlockUnavailableDelay(t *testing.T) {
	t.Run("DynamicProviderReturnsValue_UseDynamic", func(t *testing.T) {
		provider := func() time.Duration { return 800 * time.Millisecond }
		d := resolveBlockUnavailableDelay(provider, 500*time.Millisecond)
		assert.Equal(t, 800*time.Millisecond, d)
	})

	t.Run("DynamicProviderReturnsZero_FallToStatic", func(t *testing.T) {
		provider := func() time.Duration { return 0 }
		d := resolveBlockUnavailableDelay(provider, 500*time.Millisecond)
		assert.Equal(t, 500*time.Millisecond, d)
	})

	t.Run("NilProvider_FallToStatic", func(t *testing.T) {
		d := resolveBlockUnavailableDelay(nil, 300*time.Millisecond)
		assert.Equal(t, 300*time.Millisecond, d)
	})

	t.Run("NilProvider_NoStatic_FallToNormalBackoff", func(t *testing.T) {
		d := resolveBlockUnavailableDelay(nil, 0)
		assert.Equal(t, time.Duration(-1), d)
	})

	t.Run("DynamicProviderReturnsZero_NoStatic_FallToNormalBackoff", func(t *testing.T) {
		provider := func() time.Duration { return 0 }
		d := resolveBlockUnavailableDelay(provider, 0)
		assert.Equal(t, time.Duration(-1), d)
	})
}

func TestRetryPolicy_DynamicBlockUnavailableDelay(t *testing.T) {
	t.Run("DynamicDelay_UsedWhenBlockUnavailable", func(t *testing.T) {
		cfg := &common.RetryPolicyConfig{
			MaxAttempts: 2,
			Delay:       common.Duration(10 * time.Millisecond),
		}

		dynamicDelay := func() time.Duration { return 50 * time.Millisecond }

		policy, err := createRetryPolicy(common.ScopeNetwork, cfg, dynamicDelay)
		assert.NoError(t, err)

		blockErr := common.NewErrUpstreamBlockUnavailable("upstream-1", 100, 99, 95)
		exhaustedErr := &common.ErrUpstreamsExhausted{
			BaseError: common.BaseError{
				Code:    common.ErrCodeUpstreamsExhausted,
				Message: "all upstream attempts failed",
				Cause:   blockErr,
			},
		}

		executor := failsafe.NewExecutor(policy)
		attempts := 0
		_, _ = executor.GetWithExecution(func(exec failsafe.Execution[*common.NormalizedResponse]) (*common.NormalizedResponse, error) {
			attempts = exec.Attempts()
			return nil, exhaustedErr
		})
		assert.Equal(t, 2, attempts, "should retry on block unavailable with dynamic delay")
	})

	t.Run("DynamicDelay_NotWarm_FallsBackToStatic", func(t *testing.T) {
		cfg := &common.RetryPolicyConfig{
			MaxAttempts:           2,
			Delay:                 common.Duration(10 * time.Millisecond),
			BlockUnavailableDelay: common.Duration(100 * time.Millisecond),
		}

		notWarm := func() time.Duration { return 0 }

		policy, err := createRetryPolicy(common.ScopeNetwork, cfg, notWarm)
		assert.NoError(t, err)

		blockErr := common.NewErrUpstreamBlockUnavailable("upstream-1", 100, 99, 95)
		exhaustedErr := &common.ErrUpstreamsExhausted{
			BaseError: common.BaseError{
				Code:    common.ErrCodeUpstreamsExhausted,
				Message: "all upstream attempts failed",
				Cause:   blockErr,
			},
		}

		executor := failsafe.NewExecutor(policy)
		attempts := 0
		_, _ = executor.GetWithExecution(func(exec failsafe.Execution[*common.NormalizedResponse]) (*common.NormalizedResponse, error) {
			attempts = exec.Attempts()
			return nil, exhaustedErr
		})
		assert.Equal(t, 2, attempts, "should retry using static fallback when dynamic not warm")
	})

	t.Run("NilDynamicDelay_StaticUsed", func(t *testing.T) {
		cfg := &common.RetryPolicyConfig{
			MaxAttempts:           2,
			Delay:                 common.Duration(10 * time.Millisecond),
			BlockUnavailableDelay: common.Duration(100 * time.Millisecond),
		}

		policy, err := createRetryPolicy(common.ScopeNetwork, cfg, nil)
		assert.NoError(t, err)

		blockErr := common.NewErrUpstreamBlockUnavailable("upstream-1", 100, 99, 95)
		exhaustedErr := &common.ErrUpstreamsExhausted{
			BaseError: common.BaseError{
				Code:    common.ErrCodeUpstreamsExhausted,
				Message: "all upstream attempts failed",
				Cause:   blockErr,
			},
		}

		executor := failsafe.NewExecutor(policy)
		attempts := 0
		_, _ = executor.GetWithExecution(func(exec failsafe.Execution[*common.NormalizedResponse]) (*common.NormalizedResponse, error) {
			attempts = exec.Attempts()
			return nil, exhaustedErr
		})
		assert.Equal(t, 2, attempts, "should retry using static delay when no dynamic provider")
	})

	t.Run("DynamicOnly_NoStaticConfig_RetriesWithDynamic", func(t *testing.T) {
		cfg := &common.RetryPolicyConfig{
			MaxAttempts: 2,
			Delay:       common.Duration(10 * time.Millisecond),
		}

		dynamicDelay := func() time.Duration { return 40 * time.Millisecond }

		policy, err := createRetryPolicy(common.ScopeNetwork, cfg, dynamicDelay)
		assert.NoError(t, err)

		blockErr := common.NewErrUpstreamBlockUnavailable("upstream-1", 100, 99, 95)
		exhaustedErr := &common.ErrUpstreamsExhausted{
			BaseError: common.BaseError{
				Code:    common.ErrCodeUpstreamsExhausted,
				Message: "all upstream attempts failed",
				Cause:   blockErr,
			},
		}

		executor := failsafe.NewExecutor(policy)
		attempts := 0
		_, _ = executor.GetWithExecution(func(exec failsafe.Execution[*common.NormalizedResponse]) (*common.NormalizedResponse, error) {
			attempts = exec.Attempts()
			return nil, exhaustedErr
		})
		assert.Equal(t, 2, attempts, "should retry with dynamic delay even without static config")
	})

	t.Run("NonBlockUnavailableError_DynamicNotUsed", func(t *testing.T) {
		cfg := &common.RetryPolicyConfig{
			MaxAttempts: 2,
			Delay:       common.Duration(10 * time.Millisecond),
		}

		callCount := 0
		dynamicDelay := func() time.Duration {
			callCount++
			return 50 * time.Millisecond
		}

		policy, err := createRetryPolicy(common.ScopeNetwork, cfg, dynamicDelay)
		assert.NoError(t, err)

		genericErr := errors.New("some transient error")

		executor := failsafe.NewExecutor(policy)
		attempts := 0
		_, _ = executor.GetWithExecution(func(exec failsafe.Execution[*common.NormalizedResponse]) (*common.NormalizedResponse, error) {
			attempts = exec.Attempts()
			return nil, genericErr
		})
		assert.Equal(t, 2, attempts, "should still retry generic errors")
		assert.Equal(t, 0, callCount, "dynamic provider should not be called for non-block-unavailable errors")
	})
}
