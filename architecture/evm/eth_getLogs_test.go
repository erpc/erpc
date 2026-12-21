package evm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/util"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func init() {
	util.ConfigureTestLogger()
}

var _ common.Network = (*mockNetwork)(nil)

type mockNetwork struct {
	mock.Mock
	common.Network
}

// Provide a default Label implementation to avoid nil deref in tests when metric labels are used.
func (m *mockNetwork) Label() string {
	// If explicitly mocked, return mocked value
	for _, c := range m.ExpectedCalls {
		if c.Method == "Label" {
			args := m.Called()
			if s, ok := args.Get(0).(string); ok {
				return s
			}
		}
	}
	// Fallbacks: use Id if available, else a static test label
	for _, c := range m.ExpectedCalls {
		if c.Method == "Id" {
			return m.Id()
		}
	}
	return "test"
}

func (m *mockNetwork) Id() string {
	args := m.Called()
	return args.Get(0).(string)
}

func (m *mockNetwork) Forward(
	ctx context.Context,
	req *common.NormalizedRequest,
) (*common.NormalizedResponse, error) {
	args := m.Called(ctx, req)
	// Retrieve arguments from the mock and return them
	respFn, eFn := args.Get(0).(func(ctx context.Context, r *common.NormalizedRequest) (*common.NormalizedResponse, error))
	if respFn != nil {
		resp, err := respFn(ctx, req)
		if resp == nil && err == nil {
			panic("Forward() returned nil for both resp and error eFn: " + fmt.Sprintf("%T", eFn))
		}
		return resp, err
	}
	respRaw, eRs := args.Get(0).(*common.NormalizedResponse)
	err, eEr := args.Get(1).(error)
	if respRaw == nil && err == nil {
		panic("Forward() returned nil for both resp and error eFn: " + fmt.Sprintf("%T", eFn) + " eRs: " + fmt.Sprintf("%T", eRs) + " eEr: " + fmt.Sprintf("%T", eEr))
	}
	return respRaw, err
}

// SweepUpstreams serves tracker fetches from the same mocked Forward.
func (m *mockNetwork) SweepUpstreams(ctx context.Context, req *common.NormalizedRequest, _ string, check func(*common.NormalizedResponse) error) (*common.NormalizedResponse, error) {
	resp, err := m.Forward(ctx, req)
	if err != nil {
		return nil, err
	}
	return resp, check(resp)
}

func (m *mockNetwork) Config() *common.NetworkConfig {
	args := m.Called()
	return args.Get(0).(*common.NetworkConfig)
}

func (m *mockNetwork) ProjectId() string {
	args := m.Called()
	return args.Get(0).(string)
}

func (m *mockNetwork) Logger() *zerolog.Logger {
	return &log.Logger
}

func (m *mockNetwork) EvmStatePoller() common.EvmStatePoller {
	args := m.Called()
	if args.Get(0) == nil {
		return nil
	}
	return args.Get(0).(common.EvmStatePoller)
}

// EvmHead reads the stubbed "HeadLatest" and
// "HeadFinalized" calls, each with the request bound to
// ctx; an axis a test does not stub is unknown (0).
func (m *mockNetwork) EvmHead(ctx context.Context, req *common.NormalizedRequest) common.EvmHead {
	if req != nil {
		ctx = context.WithValue(ctx, common.RequestContextKey, req)
	}
	return common.EvmHead{
		Latest:    m.headAxis("HeadLatest", ctx),
		Finalized: m.headAxis("HeadFinalized", ctx),
	}
}
func (m *mockNetwork) EvmLaneHead(string, string) common.EvmHead {
	return m.EvmHead(context.Background(), nil)
}

func (m *mockNetwork) headAxis(method string, ctx context.Context) (v int64) {
	defer func() {
		if recover() != nil {
			v = 0
		}
	}()
	return m.MethodCalled(method, ctx).Get(0).(int64)
}

var _ common.EvmUpstream = (*mockEvmUpstream)(nil)

type mockEvmUpstream struct {
	mock.Mock
	common.EvmUpstream
}

func (m *mockEvmUpstream) Logger() *zerolog.Logger {
	return &log.Logger
}

func (m *mockEvmUpstream) Config() *common.UpstreamConfig {
	args := m.Called()
	return args.Get(0).(*common.UpstreamConfig)
}

func (m *mockEvmUpstream) NetworkId() string {
	args := m.Called()
	return args.Get(0).(string)
}

func (m *mockEvmUpstream) NetworkLabel() string {
	// If explicitly mocked, use the mock value
	for _, c := range m.ExpectedCalls {
		if c.Method == "NetworkLabel" {
			args := m.Called()
			if s, ok := args.Get(0).(string); ok {
				return s
			}
		}
	}
	// Fallback to NetworkId
	return m.NetworkId()
}

func (m *mockEvmUpstream) Id() string {
	args := m.Called()
	return args.Get(0).(string)
}

func (m *mockEvmUpstream) VendorName() string {
	args := m.Called()
	return args.Get(0).(string)
}

func (m *mockEvmUpstream) EvmStatePoller() common.EvmStatePoller {
	args := m.Called()
	return args.Get(0).(common.EvmStatePoller)
}

func (m *mockEvmUpstream) EvmAssertBlockAvailability(ctx context.Context, forMethod string, confidence common.AvailbilityConfidence, forceRefreshIfStale bool, blockNumber int64) (bool, error) {
	args := m.Called(ctx, forMethod, confidence, forceRefreshIfStale, blockNumber)
	return args.Bool(0), args.Error(1)
}

// EvmBlockAvailabilityBounds: no configured bounds, as an upstream without
// blockAvailability.
func (m *mockEvmUpstream) EvmBlockAvailabilityBounds() (int64, int64) {
	return math.MinInt64, math.MaxInt64
}

var _ common.EvmStatePoller = (*mockStatePoller)(nil)

type mockStatePoller struct {
	mock.Mock
	common.EvmStatePoller
}

func (m *mockStatePoller) LatestBlock() int64 {
	args := m.Called()
	lb, ok := args.Get(0).(int64)
	if !ok {
		panic("LatestBlock() returned non-int64 value")
	}
	return lb
}

func (m *mockStatePoller) FinalizedBlock() int64 {
	args := m.Called()
	fb, ok := args.Get(0).(int64)
	if !ok {
		panic("FinalizedBlock() returned non-int64 value")
	}
	return fb
}

func (m *mockStatePoller) IsObjectNull() bool {
	return false
}

func (m *mockStatePoller) Wait() {}

func (m *mockStatePoller) GetDiagnostics() *common.EvmStatePollerDiagnostics {
	return &common.EvmStatePollerDiagnostics{
		Enabled:      true,
		SyncingState: common.EvmSyncingStateNotSyncing.String(),
	}
}

func TestSplitEthGetLogsRequest(t *testing.T) {
	tests := []struct {
		name          string
		request       *common.NormalizedRequest
		lastErr       error
		expectedSplit []ethGetLogsSubRequest
		expectError   bool
	}{
		{
			name: "split by block range",
			request: createTestRequest(map[string]interface{}{
				"fromBlock": "0x1",
				"toBlock":   "0x4",
				"address":   "0x123",
				"topics":    []interface{}{"0xabc"},
			}),
			expectedSplit: []ethGetLogsSubRequest{
				{fromBlock: 1, toBlock: 2, address: "0x123", topics: []interface{}{"0xabc"}},
				{fromBlock: 3, toBlock: 4, address: "0x123", topics: []interface{}{"0xabc"}},
			},
		},
		{
			name: "split by addresses",
			request: createTestRequest(map[string]interface{}{
				"fromBlock": "0x1",
				"toBlock":   "0x1",
				"address":   []interface{}{"0x123", "0x456"},
				"topics":    []interface{}{"0xabc"},
			}),
			expectedSplit: []ethGetLogsSubRequest{
				{fromBlock: 1, toBlock: 1, address: []interface{}{"0x123"}, topics: []interface{}{"0xabc"}},
				{fromBlock: 1, toBlock: 1, address: []interface{}{"0x456"}, topics: []interface{}{"0xabc"}},
			},
		},
		{
			name: "split by topics",
			request: createTestRequest(map[string]interface{}{
				"fromBlock": "0x1",
				"toBlock":   "0x1",
				"address":   "0x123",
				"topics":    []interface{}{[]interface{}{"0xabc", "0xdef"}},
			}),
			expectedSplit: []ethGetLogsSubRequest{
				{fromBlock: 1, toBlock: 1, address: "0x123", topics: []interface{}{[]interface{}{"0xabc"}}},
				{fromBlock: 1, toBlock: 1, address: "0x123", topics: []interface{}{[]interface{}{"0xdef"}}},
			},
		},
		{
			name: "split by topics - odd count",
			request: createTestRequest(map[string]interface{}{
				"fromBlock": "0x1",
				"toBlock":   "0x1",
				"address":   "0x123",
				// Use topic0 OR-list odd count
				"topics": []interface{}{[]interface{}{"0xabc", "0xdef", "0xghi"}},
			}),
			expectedSplit: []ethGetLogsSubRequest{
				{fromBlock: 1, toBlock: 1, address: "0x123", topics: []interface{}{[]interface{}{"0xabc"}}},
				{fromBlock: 1, toBlock: 1, address: "0x123", topics: []interface{}{[]interface{}{"0xdef", "0xghi"}}},
			},
		},
		{
			name: "split by block range - odd count",
			request: createTestRequest(map[string]interface{}{
				"fromBlock": "0x1",
				"toBlock":   "0x5",
				"address":   "0x123",
				"topics":    []interface{}{"0xabc"},
			}),
			expectedSplit: []ethGetLogsSubRequest{
				{fromBlock: 1, toBlock: 2, address: "0x123", topics: []interface{}{"0xabc"}},
				{fromBlock: 3, toBlock: 5, address: "0x123", topics: []interface{}{"0xabc"}},
			},
		},
		{
			name: "invalid fromBlock",
			request: createTestRequest(map[string]interface{}{
				"fromBlock": "invalid",
				"toBlock":   "0x1",
			}),
			expectError: true,
		},
		{
			name: "cannot split further",
			request: createTestRequest(map[string]interface{}{
				"fromBlock": "0x1",
				"toBlock":   "0x1",
				"address":   "0x123",
				"topics":    []interface{}{"0xabc"},
			}),
			expectError: true,
		},
		{
			name: "split by topics0 OR list",
			request: createTestRequest(map[string]interface{}{
				"fromBlock": "0x1",
				"toBlock":   "0x1",
				"address":   "0x123",
				"topics":    []interface{}{[]interface{}{"0xabc", "0xdef"}},
			}),
			expectedSplit: []ethGetLogsSubRequest{
				{fromBlock: 1, toBlock: 1, address: "0x123", topics: []interface{}{[]interface{}{"0xabc"}}},
				{fromBlock: 1, toBlock: 1, address: "0x123", topics: []interface{}{[]interface{}{"0xdef"}}},
			},
		},
		{
			name: "split by topics0 OR list - odd count",
			request: createTestRequest(map[string]interface{}{
				"fromBlock": "0x1",
				"toBlock":   "0x1",
				"address":   "0x123",
				"topics":    []interface{}{[]interface{}{"0xabc", "0xdef", "0xghi"}},
			}),
			expectedSplit: []ethGetLogsSubRequest{
				{fromBlock: 1, toBlock: 1, address: "0x123", topics: []interface{}{[]interface{}{"0xabc"}}},
				{fromBlock: 1, toBlock: 1, address: "0x123", topics: []interface{}{[]interface{}{"0xdef", "0xghi"}}},
			},
		},
		{
			name: "split blockHash by addresses",
			request: createTestRequest(map[string]interface{}{
				"blockHash": "0x1111111111111111111111111111111111111111111111111111111111111111",
				"address":   []interface{}{"0x123", "0x456"},
				"topics":    []interface{}{"0xabc"},
			}),
			expectedSplit: []ethGetLogsSubRequest{
				{blockHash: "0x1111111111111111111111111111111111111111111111111111111111111111", address: []interface{}{"0x123"}, topics: []interface{}{"0xabc"}},
				{blockHash: "0x1111111111111111111111111111111111111111111111111111111111111111", address: []interface{}{"0x456"}, topics: []interface{}{"0xabc"}},
			},
		},
		{
			name: "split blockHash by topics0 OR list",
			request: createTestRequest(map[string]interface{}{
				"blockHash": "0x2222222222222222222222222222222222222222222222222222222222222222",
				"address":   "0x123",
				"topics":    []interface{}{[]interface{}{"0xabc", "0xdef"}},
			}),
			expectedSplit: []ethGetLogsSubRequest{
				{blockHash: "0x2222222222222222222222222222222222222222222222222222222222222222", address: "0x123", topics: []interface{}{[]interface{}{"0xabc"}}},
				{blockHash: "0x2222222222222222222222222222222222222222222222222222222222222222", address: "0x123", topics: []interface{}{[]interface{}{"0xdef"}}},
			},
		},
		{
			name: "cannot split blockHash further",
			request: createTestRequest(map[string]interface{}{
				"blockHash": "0x3333333333333333333333333333333333333333333333333333333333333333",
				"address":   "0x123",
				"topics":    []interface{}{"0xabc"},
			}),
			expectError: true,
		},
		{
			name: "split blockHash deduplicates repeated addresses across cases",
			request: createTestRequest(map[string]interface{}{
				"blockHash": "0x4444444444444444444444444444444444444444444444444444444444444444",
				"address":   []interface{}{"0xAaA", "0xBbB", "0xaaa"},
				"topics":    []interface{}{"0xabc"},
			}),
			expectedSplit: []ethGetLogsSubRequest{
				{blockHash: "0x4444444444444444444444444444444444444444444444444444444444444444", address: []interface{}{"0xaaa"}, topics: []interface{}{"0xabc"}},
				{blockHash: "0x4444444444444444444444444444444444444444444444444444444444444444", address: []interface{}{"0xbbb"}, topics: []interface{}{"0xabc"}},
			},
		},
		{
			name: "split blockHash deduplicates repeated topics0 OR list",
			request: createTestRequest(map[string]interface{}{
				"blockHash": "0x5555555555555555555555555555555555555555555555555555555555555555",
				"address":   "0x123",
				"topics":    []interface{}{[]interface{}{"0xAbC", "0xDeF", "0xabc"}},
			}),
			expectedSplit: []ethGetLogsSubRequest{
				{blockHash: "0x5555555555555555555555555555555555555555555555555555555555555555", address: "0x123", topics: []interface{}{[]interface{}{"0xabc"}}},
				{blockHash: "0x5555555555555555555555555555555555555555555555555555555555555555", address: "0x123", topics: []interface{}{[]interface{}{"0xdef"}}},
			},
		},
		{
			name: "cannot split blockHash when duplicates collapse to single unique address",
			request: createTestRequest(map[string]interface{}{
				"blockHash": "0x6666666666666666666666666666666666666666666666666666666666666666",
				"address":   []interface{}{"0xAbC", "0xabc"},
				"topics":    []interface{}{"0x111"},
			}),
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := splitEthGetLogsRequest(tt.request)

			if tt.expectError {
				assert.Error(t, err)
				return
			}

			assert.NoError(t, err)
			assert.Equal(t, tt.expectedSplit, result)
		})
	}
}

func TestExecuteGetLogsSubRequests(t *testing.T) {
	tests := []struct {
		name        string
		subRequests []ethGetLogsSubRequest
		mockSetup   func(*mockNetwork, *mockEvmUpstream)
		expectError bool
		expectCache bool
	}{
		{
			name: "successful execution",
			subRequests: []ethGetLogsSubRequest{
				{fromBlock: 1, toBlock: 2},
				{fromBlock: 3, toBlock: 4},
			},
			mockSetup: func(n *mockNetwork, u *mockEvmUpstream) {
				n.On("Config").Return(&common.NetworkConfig{Evm: &common.EvmNetworkConfig{GetLogsSplitConcurrency: 200}}).Maybe()
				n.On("ProjectId").Return("test")
				n.On("Forward", mock.Anything, mock.Anything).Return(
					common.NewNormalizedResponse().WithJsonRpcResponse(
						common.MustNewJsonRpcResponseFromBytes([]byte(`"0x1"`), []byte(`["log1"]`), nil),
					),
					nil,
				).Once()
				n.On("Forward", mock.Anything, mock.Anything).Return(
					common.NewNormalizedResponse().WithJsonRpcResponse(
						common.MustNewJsonRpcResponseFromBytes([]byte(`"0x1"`), []byte(`["log2"]`), nil),
					),
					nil,
				).Once()
				u.On("Id").Return("rpc1").Maybe()
				u.On("NetworkId").Return("evm:123").Maybe()
				u.On("NetworkLabel").Return("evm:123").Maybe()
				u.On("VendorName").Return("test").Maybe()
			},
		},
		{
			name: "successful execution with cache",
			subRequests: []ethGetLogsSubRequest{
				{fromBlock: 1, toBlock: 2},
				{fromBlock: 3, toBlock: 4},
			},
			mockSetup: func(n *mockNetwork, u *mockEvmUpstream) {
				n.On("Config").Return(&common.NetworkConfig{Evm: &common.EvmNetworkConfig{GetLogsSplitConcurrency: 200}}).Maybe()
				n.On("ProjectId").Return("test")
				n.On("Forward", mock.Anything, mock.Anything).Return(
					common.NewNormalizedResponse().WithJsonRpcResponse(
						common.MustNewJsonRpcResponseFromBytes([]byte(`"0x1"`), []byte(`["log1"]`), nil),
					).SetFromCache(true),
					nil,
				).Once()
				n.On("Forward", mock.Anything, mock.Anything).Return(
					common.NewNormalizedResponse().WithJsonRpcResponse(
						common.MustNewJsonRpcResponseFromBytes([]byte(`"0x1"`), []byte(`["log2"]`), nil),
					).SetFromCache(true),
					nil,
				).Once()
				u.On("Id").Return("rpc1").Maybe()
				u.On("NetworkId").Return("evm:123").Maybe()
				u.On("NetworkLabel").Return("evm:123").Maybe()
				u.On("VendorName").Return("test").Maybe()
			},
			expectCache: true,
		},
		{
			name: "partial failure",
			subRequests: []ethGetLogsSubRequest{
				{fromBlock: 1, toBlock: 2},
				{fromBlock: 3, toBlock: 4},
			},
			mockSetup: func(n *mockNetwork, u *mockEvmUpstream) {
				n.On("Id").Return("evm:123")
				n.On("Config").Return(&common.NetworkConfig{Evm: &common.EvmNetworkConfig{GetLogsSplitConcurrency: 200}}).Maybe()
				n.On("ProjectId").Return("test")
				n.On("Forward", mock.Anything, mock.Anything).
					Return(
						func(ctx context.Context, r *common.NormalizedRequest) (*common.NormalizedResponse, error) {
							return common.NewNormalizedResponse().WithJsonRpcResponse(
								common.MustNewJsonRpcResponseFromBytes([]byte(`"0x1"`), []byte(`["log2"]`), nil),
							), nil
						},
						nil,
					).Times(1).
					Return(nil, errors.New("failed")).Times(3)
				u.On("Id").Return("rpc1").Maybe()
				u.On("NetworkId").Return("evm:123").Maybe()
				u.On("NetworkLabel").Return("evm:123").Maybe()
				u.On("VendorName").Return("test").Maybe()
			},
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockNetwork := new(mockNetwork)
			mockUpstream := new(mockEvmUpstream)

			if tt.mockSetup != nil {
				tt.mockSetup(mockNetwork, mockUpstream)
			}

			ctx := context.Background()
			req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"eth_getLogs","params":[{"fromBlock":"0x1","toBlock":"0x2","address":"0x123","topics":["0xabc"]}],"id":1}`))

			result, fromCache, err := executeGetLogsSubRequests(ctx, mockNetwork, req, tt.subRequests, "", "")

			if tt.expectError {
				assert.Error(t, err)
				return
			}

			assert.NoError(t, err)
			assert.NotNil(t, result)
			assert.Equal(t, tt.expectCache, fromCache)

			mockNetwork.AssertExpectations(t)
			mockUpstream.AssertExpectations(t)
		})
	}
}

func TestUpstreamPreForward_eth_getLogs(t *testing.T) {
	tests := []struct {
		name        string
		setup       func() (*mockNetwork, *mockEvmUpstream, *common.NormalizedRequest)
		expectSplit bool
		expectError bool
	}{
		{
			name: "genesis_range_still_checks_availability",
			setup: func() (*mockNetwork, *mockEvmUpstream, *common.NormalizedRequest) {
				n := new(mockNetwork)
				u := new(mockEvmUpstream)
				r := createTestRequest(map[string]interface{}{
					"fromBlock": "0x0",
					"toBlock":   "0x5",
				})
				n.On("Id").Return("evm:123")
				n.On("Config").Return(&common.NetworkConfig{
					Evm: &common.EvmNetworkConfig{
						Integrity: &common.EvmIntegrityConfig{
							EnforceGetLogsBlockRange: util.BoolPtr(true),
							EnforceHighestBlock:      util.BoolPtr(true),
						},
					},
				})
				u.On("Id").Return("rpc1").Maybe()
				stp := new(mockStatePoller)
				u.On("EvmStatePoller").Return(stp)
				stp.On("LatestBlock").Return(int64(1000))
				u.On("EvmAssertBlockAvailability", mock.Anything, "eth_getLogs", common.AvailbilityConfidenceBlockHead, false, int64(5)).Return(true, nil)
				u.On("EvmAssertBlockAvailability", mock.Anything, "eth_getLogs", common.AvailbilityConfidenceBlockHead, false, int64(0)).Return(true, nil)

				return n, u, r
			},
			expectSplit: false,
			expectError: false,
		},
		{
			name: "range_within_limits",
			setup: func() (*mockNetwork, *mockEvmUpstream, *common.NormalizedRequest) {
				n := new(mockNetwork)
				u := new(mockEvmUpstream)
				r := createTestRequest(map[string]interface{}{
					"fromBlock": "0x1",
					"toBlock":   "0x5",
				})
				n.On("Id").Return("evm:123")
				n.On("Config").Return(&common.NetworkConfig{
					Evm: &common.EvmNetworkConfig{
						Integrity: &common.EvmIntegrityConfig{
							EnforceGetLogsBlockRange: util.BoolPtr(true),
							EnforceHighestBlock:      util.BoolPtr(true),
						},
					},
				})
				u.On("Id").Return("rpc1").Maybe()
				stp := new(mockStatePoller)
				u.On("EvmStatePoller").Return(stp)
				stp.On("LatestBlock").Return(int64(1000))
				// Mock the new EvmAssertBlockAvailability calls
				u.On("EvmAssertBlockAvailability", mock.Anything, "eth_getLogs", common.AvailbilityConfidenceBlockHead, false, int64(5)).Return(true, nil)
				u.On("EvmAssertBlockAvailability", mock.Anything, "eth_getLogs", common.AvailbilityConfidenceBlockHead, false, int64(1)).Return(true, nil)

				return n, u, r
			},
			expectSplit: false,
			expectError: false,
		},
		{
			name: "range_exceeds_auto_splitting_range_threshold",
			setup: func() (*mockNetwork, *mockEvmUpstream, *common.NormalizedRequest) {
				n := new(mockNetwork)
				u := new(mockEvmUpstream)
				r := createTestRequest(map[string]interface{}{
					"fromBlock": "0x1",
					"toBlock":   "0x15", // 21 blocks
				})
				n.On("Id").Return("evm:123")
				n.On("Config").Return(&common.NetworkConfig{
					Evm: &common.EvmNetworkConfig{
						Integrity: &common.EvmIntegrityConfig{
							EnforceGetLogsBlockRange: util.BoolPtr(true),
							EnforceHighestBlock:      util.BoolPtr(true),
						},
					},
				})
				u.On("Id").Return("rpc1").Maybe()
				stp := new(mockStatePoller)
				u.On("EvmStatePoller").Return(stp)
				stp.On("LatestBlock").Return(int64(1000))
				// Availability checks
				u.On("EvmAssertBlockAvailability", mock.Anything, "eth_getLogs", common.AvailbilityConfidenceBlockHead, false, int64(21)).Return(true, nil)
				u.On("EvmAssertBlockAvailability", mock.Anything, "eth_getLogs", common.AvailbilityConfidenceBlockHead, false, int64(1)).Return(true, nil)

				return n, u, r
			},
			expectSplit: false,
			expectError: false,
		},
		{
			name: "range_exceeds_max_allowed_range_hard_limit",
			setup: func() (*mockNetwork, *mockEvmUpstream, *common.NormalizedRequest) {
				n := new(mockNetwork)
				u := new(mockEvmUpstream)
				r := createTestRequest(map[string]interface{}{
					"fromBlock": "0x1",
					"toBlock":   "0x14", // 20 blocks
				})
				n.On("Id").Return("evm:123")
				n.On("Config").Return(&common.NetworkConfig{
					Evm: &common.EvmNetworkConfig{
						Integrity: &common.EvmIntegrityConfig{
							EnforceGetLogsBlockRange: util.BoolPtr(true),
							EnforceHighestBlock:      util.BoolPtr(true),
						},
					},
				})
				u.On("Id").Return("rpc1").Maybe()
				stp := new(mockStatePoller)
				u.On("EvmStatePoller").Return(stp)
				stp.On("LatestBlock").Return(int64(1000))
				// Availability checks
				u.On("EvmAssertBlockAvailability", mock.Anything, "eth_getLogs", common.AvailbilityConfidenceBlockHead, false, int64(20)).Return(true, nil)
				u.On("EvmAssertBlockAvailability", mock.Anything, "eth_getLogs", common.AvailbilityConfidenceBlockHead, false, int64(1)).Return(true, nil)

				return n, u, r
			},
			expectSplit: false,
			expectError: false,
		},
		{
			name: "address_list_exceeds_max_allowed_addresses_hard_limit",
			setup: func() (*mockNetwork, *mockEvmUpstream, *common.NormalizedRequest) {
				n := new(mockNetwork)
				u := new(mockEvmUpstream)

				// Suppose we have 3 addresses while limit is 2
				r := createTestRequest(map[string]interface{}{
					"fromBlock": "0x1",
					"toBlock":   "0x2",
					"address":   []interface{}{"0xABC", "0xDEF", "0x123"},
				})
				n.On("Id").Return("evm:123")
				n.On("Config").Return(&common.NetworkConfig{
					Evm: &common.EvmNetworkConfig{
						Integrity: &common.EvmIntegrityConfig{
							EnforceGetLogsBlockRange: util.BoolPtr(true),
							EnforceHighestBlock:      util.BoolPtr(true),
						},
					},
				})
				u.On("Id").Return("rpc1").Maybe()
				stp := new(mockStatePoller)
				u.On("EvmStatePoller").Return(stp)
				stp.On("LatestBlock").Return(int64(1000))
				// Availability checks
				u.On("EvmAssertBlockAvailability", mock.Anything, "eth_getLogs", common.AvailbilityConfidenceBlockHead, false, int64(2)).Return(true, nil)
				u.On("EvmAssertBlockAvailability", mock.Anything, "eth_getLogs", common.AvailbilityConfidenceBlockHead, false, int64(1)).Return(true, nil)

				return n, u, r
			},
			expectSplit: false,
			expectError: false,
		},
		{
			name: "topics_list_exceeds_max_allowed_topics_hard_limit",
			setup: func() (*mockNetwork, *mockEvmUpstream, *common.NormalizedRequest) {
				n := new(mockNetwork)
				u := new(mockEvmUpstream)
				r := createTestRequest(map[string]interface{}{
					"fromBlock": "0x1",
					"toBlock":   "0x2",
					// Only topic0 is counted for limit; use OR-list in position 0
					"topics": []interface{}{[]interface{}{"0xAAA", "0xBBB", "0xCCC"}},
				})

				n.On("Id").Return("evm:123")
				n.On("Config").Return(&common.NetworkConfig{
					Evm: &common.EvmNetworkConfig{
						Integrity: &common.EvmIntegrityConfig{
							EnforceGetLogsBlockRange: util.BoolPtr(true),
							EnforceHighestBlock:      util.BoolPtr(true),
						},
					},
				})
				u.On("Id").Return("rpc1").Maybe()
				stp := new(mockStatePoller)
				u.On("EvmStatePoller").Return(stp)
				stp.On("LatestBlock").Return(int64(1000))
				// Availability checks
				u.On("EvmAssertBlockAvailability", mock.Anything, "eth_getLogs", common.AvailbilityConfidenceBlockHead, false, int64(2)).Return(true, nil)
				u.On("EvmAssertBlockAvailability", mock.Anything, "eth_getLogs", common.AvailbilityConfidenceBlockHead, false, int64(1)).Return(true, nil)

				return n, u, r
			},
			expectSplit: false,
			expectError: false,
		},
		{
			name: "blockHash_is_present",
			setup: func() (*mockNetwork, *mockEvmUpstream, *common.NormalizedRequest) {
				n := new(mockNetwork)
				u := new(mockEvmUpstream)
				r := createTestRequest(map[string]interface{}{
					"fromBlock": "0x1",
					"toBlock":   "0x5",
					"blockHash": "0x123",
				})
				n.On("Id").Return("evm:123")
				n.On("Config").Return(&common.NetworkConfig{
					Evm: &common.EvmNetworkConfig{
						Integrity: &common.EvmIntegrityConfig{
							EnforceGetLogsBlockRange: util.BoolPtr(true),
							EnforceHighestBlock:      util.BoolPtr(true),
						},
					},
				})
				u.On("Id").Return("rpc1").Maybe()
				return n, u, r
			},
			expectSplit: false,
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n, u, r := tt.setup()
			u.On("Config").Return(&common.UpstreamConfig{}).Maybe()

			handled, resp, err := upstreamPreForward_eth_getLogs(context.Background(), n, u, r)

			if tt.expectError {
				assert.Error(t, err)
				return
			} else if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}

			assert.Equal(t, tt.expectSplit, handled)
			if handled {
				assert.NotNil(t, resp)
			}

			n.AssertExpectations(t)
			u.AssertExpectations(t)
		})
	}
}

func TestNetworkPostForward_eth_getLogs(t *testing.T) {
	tests := []struct {
		name        string
		setup       func() (*mockNetwork, *mockEvmUpstream, *common.NormalizedRequest)
		inputError  error
		expectSplit bool
		expectError bool
	}{
		{
			name: "no_error",
			setup: func() (*mockNetwork, *mockEvmUpstream, *common.NormalizedRequest) {
				n := new(mockNetwork)
				u := new(mockEvmUpstream)
				r := createTestRequest(nil)

				n.On("Id").Return("evm:123").Maybe()
				u.On("Id").Return("rpc1").Maybe()

				return n, u, r
			},
			inputError:  nil,
			expectSplit: false,
		},
		{
			name: "auto_split_request_too_large_error",
			setup: func() (*mockNetwork, *mockEvmUpstream, *common.NormalizedRequest) {
				n := new(mockNetwork)
				u := new(mockEvmUpstream)
				r := createTestRequest(map[string]interface{}{
					"fromBlock": "0x1",
					"toBlock":   "0x2",
				})
				n.On("Id").Return("evm:123").Maybe()
				n.On("ProjectId").Return("test")
				n.On("Forward", mock.Anything, mock.Anything).Return(
					common.NewNormalizedResponse().WithJsonRpcResponse(
						common.MustNewJsonRpcResponseFromBytes([]byte(`"0x1"`), []byte(`["log1"]`), nil),
					),
					nil,
				).Times(1)
				n.On("Forward", mock.Anything, mock.Anything).Return(
					common.NewNormalizedResponse().WithJsonRpcResponse(
						common.MustNewJsonRpcResponseFromBytes([]byte(`"0x1"`), []byte(`["log2"]`), nil),
					),
					nil,
				).Times(1)
				u.On("Id").Return("rpc1").Maybe()
				u.On("NetworkId").Return("evm:123").Maybe()
				u.On("NetworkLabel").Return("evm:123").Maybe()
				u.On("VendorName").Return("test").Maybe()
				n.On("Config").Return(&common.NetworkConfig{Evm: &common.EvmNetworkConfig{GetLogsSplitOnError: util.BoolPtr(true)}}).Maybe()

				return n, u, r
			},
			inputError:  common.NewErrEndpointRequestTooLarge(errors.New("too large"), common.EvmBlockRangeTooLarge),
			expectSplit: true,
		},
		{
			name: "not_splitting_request_too_large_error",
			setup: func() (*mockNetwork, *mockEvmUpstream, *common.NormalizedRequest) {
				n := new(mockNetwork)
				u := new(mockEvmUpstream)
				r := createTestRequest(map[string]interface{}{
					"fromBlock": "0x1",
					"toBlock":   "0x2",
				})
				n.On("Id").Return("evm:123").Maybe()
				u.On("Id").Return("rpc1").Maybe()
				n.On("Config").Return(&common.NetworkConfig{Evm: &common.EvmNetworkConfig{GetLogsSplitOnError: util.BoolPtr(false)}}).Maybe()

				return n, u, r
			},
			inputError:  common.NewErrEndpointRequestTooLarge(errors.New("too large"), common.EvmBlockRangeTooLarge),
			expectSplit: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n, u, r := tt.setup()

			resp, err := networkPostForward_eth_getLogs(
				context.Background(),
				n,
				r,
				common.NewNormalizedResponse(),
				tt.inputError,
			)

			if tt.expectError {
				assert.Error(t, err)
				return
			}

			if tt.expectSplit {
				assert.NotNil(t, resp)
			}

			n.AssertExpectations(t)
			u.AssertExpectations(t)
		})
	}
}

func TestGetLogsMultiResponseWriter_WithEmptySubResponse(t *testing.T) {
	nonEmpty := common.MustNewJsonRpcResponseFromBytes([]byte(`"0x1"`), []byte(`[{"logIndex":1,"address":"0x123","topics":["0xabc"],"data":"0x1234567890"}]`), nil)
	emptyResp := common.MustNewJsonRpcResponseFromBytes([]byte(`"0x1"`), []byte(`[]`), nil)
	nullResp := common.MustNewJsonRpcResponseFromBytes([]byte(`"0x1"`), []byte(`null`), nil)

	t.Run("FirstFillLastEmpty", func(t *testing.T) {
		// Create the multi-response writer with both responses.
		ne1, _ := nonEmpty.Clone()
		er1, _ := emptyResp.Clone()
		writer := NewGetLogsMultiResponseWriter([]*common.JsonRpcResponse{ne1, er1})

		var buf bytes.Buffer
		writtenBytes, err := writer.WriteTo(&buf, false)
		assert.NoError(t, err, "WriteTo should not return an error")
		assert.Greater(t, writtenBytes, int64(0), "WriteTo should write some bytes")

		mergedJSON := buf.Bytes()
		// Validate that the merged JSON output is valid.
		assert.True(t, json.Valid(mergedJSON), "Merged JSON should be valid")

		// Unmarshal the merged JSON to verify its structure.
		var logs []map[string]interface{}
		err = json.Unmarshal(mergedJSON, &logs)
		assert.NoError(t, err, "Unmarshal of merged JSON should succeed")

		assert.Equal(t, 1, len(logs), "Expected only one log from non-empty sub-response")
		if len(logs) > 0 {
			assert.Equal(t, "0x1234567890", logs[0]["data"], "Expected the log to be '0x1234567890'")
		} else {
			assert.Fail(t, "Expected at least one log from non-empty sub-response")
		}
	})

	t.Run("FirstEmptyLastFill", func(t *testing.T) {
		// Create the multi-response writer with both responses.
		er2, _ := emptyResp.Clone()
		ne2, _ := nonEmpty.Clone()
		writer := NewGetLogsMultiResponseWriter([]*common.JsonRpcResponse{er2, ne2})

		var buf bytes.Buffer
		writtenBytes, err := writer.WriteTo(&buf, false)
		assert.NoError(t, err, "WriteTo should not return an error")
		assert.Greater(t, writtenBytes, int64(0), "WriteTo should write some bytes")

		mergedJSON := buf.Bytes()
		// Validate that the merged JSON output is valid.
		assert.True(t, json.Valid(mergedJSON), "Merged JSON should be valid")

		// Unmarshal the merged JSON to verify its structure.
		var logs []map[string]interface{}
		err = json.Unmarshal(mergedJSON, &logs)
		assert.NoError(t, err, "Unmarshal of merged JSON should succeed")

		assert.Equal(t, 1, len(logs), "Expected only one log from non-empty sub-response")
		if len(logs) > 0 {
			assert.Equal(t, "0x1234567890", logs[0]["data"], "Expected the log to be '0x1234567890'")
		} else {
			assert.Fail(t, "Expected at least one log from non-empty sub-response")
		}
	})

	t.Run("FirstFillMidNullLastEmpty", func(t *testing.T) {
		// Create the multi-response writer with both responses.
		er3, _ := emptyResp.Clone()
		ne3, _ := nonEmpty.Clone()
		writer := NewGetLogsMultiResponseWriter([]*common.JsonRpcResponse{er3, ne3})

		var buf bytes.Buffer
		writtenBytes, err := writer.WriteTo(&buf, false)
		assert.NoError(t, err, "WriteTo should not return an error")
		assert.Greater(t, writtenBytes, int64(0), "WriteTo should write some bytes")

		mergedJSON := buf.Bytes()
		// Validate that the merged JSON output is valid.
		assert.True(t, json.Valid(mergedJSON), "Merged JSON should be valid")

		// Unmarshal the merged JSON to verify its structure.
		var logs []map[string]interface{}
		err = json.Unmarshal(mergedJSON, &logs)
		assert.NoError(t, err, "Unmarshal of merged JSON should succeed")

		assert.Equal(t, 1, len(logs), "Expected only one log from non-empty sub-response")
		if len(logs) > 0 {
			assert.Equal(t, "0x1234567890", logs[0]["data"], "Expected the log to be '0x1234567890'")
		} else {
			assert.Fail(t, "Expected at least one log from non-empty sub-response")
		}
	})

	t.Run("FirstNullMidMixLastEmpty", func(t *testing.T) {
		// Create the multi-response writer with both responses.
		nu1, _ := nullResp.Clone()
		ne4, _ := nonEmpty.Clone()
		er4, _ := emptyResp.Clone()
		nu2, _ := nullResp.Clone()
		er5, _ := emptyResp.Clone()
		ne5, _ := nonEmpty.Clone()
		writer := NewGetLogsMultiResponseWriter([]*common.JsonRpcResponse{nu1, ne4, er4, nu2, er5, ne5})

		var buf bytes.Buffer
		writtenBytes, err := writer.WriteTo(&buf, false)
		assert.NoError(t, err, "WriteTo should not return an error")
		assert.Greater(t, writtenBytes, int64(0), "WriteTo should write some bytes")

		mergedJSON := buf.Bytes()
		// Validate that the merged JSON output is valid.
		assert.True(t, json.Valid(mergedJSON), "Merged JSON should be valid")

		// Unmarshal the merged JSON to verify its structure.
		var logs []map[string]interface{}
		err = json.Unmarshal(mergedJSON, &logs)
		assert.NoError(t, err, "Unmarshal of merged JSON should succeed")

		assert.Equal(t, 2, len(logs), "Expected only one log from non-empty sub-response")
		if len(logs) > 0 {
			assert.Equal(t, "0x1234567890", logs[0]["data"], "Expected the 1st log to be '0x1234567890'")
			assert.Equal(t, "0x1234567890", logs[1]["data"], "Expected the 2nd log to be '0x1234567890'")
		} else {
			assert.Fail(t, "Expected at least one log from non-empty sub-response")
		}
	})
}

func TestGetLogsMultiResponseWriter_ReleaseIdempotentSizeAfterRelease(t *testing.T) {
	r1 := common.MustNewJsonRpcResponseFromBytes([]byte(`"0x1"`), []byte(`[1]`), nil)
	r2 := common.MustNewJsonRpcResponseFromBytes([]byte(`"0x1"`), []byte(`[2,3]`), nil)
	writer := NewGetLogsMultiResponseWriter([]*common.JsonRpcResponse{r1, r2})
	sz1, err := writer.Size()
	assert.NoError(t, err)
	assert.Greater(t, sz1, 0)
	writer.Release()
	writer.Release() // idempotent
	sz2, err := writer.Size()
	assert.NoError(t, err)
	assert.Equal(t, 0, sz2)
}

// race-prone scenario: concurrently writing a merged result while subresponses are freed.
// This emulates HTTP server writing to client while cleanup kicks in.
func TestGetLogsMultiResponseWriter_ConcurrentWriteAndFree_NoParseBodyPanic(t *testing.T) {
	// Prepare two non-empty JsonRpcResponses
	r1 := common.MustNewJsonRpcResponseFromBytes([]byte(`"0x1"`), []byte(`[1]`), nil)
	r2 := common.MustNewJsonRpcResponseFromBytes([]byte(`"0x1"`), []byte(`[2]`), nil)
	writer := NewGetLogsMultiResponseWriter([]*common.JsonRpcResponse{r1, r2})

	// Wrap into a parent response to exercise WriteTo path that uses writer.WriteTo
	parent := &common.JsonRpcResponse{}
	_ = parent.SetID("0xparent")
	parent.SetResultWriter(writer)

	// Concurrency: one goroutine writes the full response repeatedly; another frees aggressively
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 100; i++ {
			var buf bytes.Buffer
			// should never error due to missing body
			_, err := parent.WriteTo(&buf)
			if err != nil {
				// surface error for visibility without failing flaky runs immediately
				return
			}
		}
	}()

	// Meanwhile, repeatedly call Release on writer and on child responses to simulate cleanup
	for i := 0; i < 100; i++ {
		writer.Release()
		r1.Free()
		r2.Free()
		// Re-set resultWriter to keep WriteTo path active even after Release
		parent.SetResultWriter(writer)
	}

	<-done
	// Finally, attempt one more write to ensure stability post-concurrency
	var buf bytes.Buffer
	_, _ = parent.WriteTo(&buf)
}

// Ensure WriteResultTo handles a writer that is released mid-stream without panic.
func TestGetLogsMultiResponseWriter_SubResponseFreedDuringWrite_NoPanic(t *testing.T) {
	// Use real JsonRpcResponses only
	ne := common.MustNewJsonRpcResponseFromBytes([]byte(`"0x1"`), []byte(`[9]`), nil)
	fr := common.MustNewJsonRpcResponseFromBytes([]byte(`"0x2"`), []byte(`[1,2,3]`), nil)
	writer := NewGetLogsMultiResponseWriter([]*common.JsonRpcResponse{ne, fr})

	done := make(chan struct{})
	go func() {
		defer close(done)
		var buf bytes.Buffer
		// Attempt to write while another goroutine may free sub-responses
		_, _ = writer.WriteTo(&buf, false)
	}()

	// Concurrently free the second sub-response multiple times
	for i := 0; i < 100; i++ {
		fr.Free()
	}
	// Optionally release the writer to trigger internal frees
	writer.Release()
	<-done
}

// TestGetLogsMultiResponseWriter_SkipsMalformedNonArrayChild verifies that
// split eth_getLogs merging validates each child is a JSON array before
// trimming outer brackets: malformed non-array scalars/objects (such as `"0x"`,
// `123`, or `{}`) are skipped rather than spliced into invalid JSON, while
// valid and whitespace-padded arrays merge cleanly.
func TestGetLogsMultiResponseWriter_SkipsMalformedNonArrayChild(t *testing.T) {
	valid1 := common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`[{"address":"0x1"}]`), nil)
	malformedStr := common.MustNewJsonRpcResponseFromBytes([]byte(`2`), []byte(`"0x"`), nil)
	malformedNum := common.MustNewJsonRpcResponseFromBytes([]byte(`3`), []byte(`123`), nil)
	malformedObj := common.MustNewJsonRpcResponseFromBytes([]byte(`4`), []byte(`{"bad":true}`), nil)
	paddedValid := common.MustNewJsonRpcResponseFromBytes([]byte(`5`), []byte("  [{\"address\":\"0x2\"}] \n"), nil)

	writer := NewGetLogsMultiResponseWriter([]*common.JsonRpcResponse{
		valid1, malformedStr, malformedNum, malformedObj, paddedValid,
	})
	assert.False(t, writer.IsEmptyArray())

	var buf bytes.Buffer
	_, err := writer.WriteTo(&buf, false)
	require.NoError(t, err)
	assert.JSONEq(t, `[{"address":"0x1"},{"address":"0x2"}]`, buf.String())

	// All-malformed children must still produce a valid empty JSON array.
	onlyBad := NewGetLogsMultiResponseWriter([]*common.JsonRpcResponse{malformedStr, malformedNum, malformedObj})
	assert.True(t, onlyBad.IsEmptyArray())
	buf.Reset()
	_, err = onlyBad.WriteTo(&buf, false)
	require.NoError(t, err)
	assert.Equal(t, `[]`, buf.String())
}

func TestNetworkPostForward_NoSplitOnNonTooLargeError(t *testing.T) {
	n := new(mockNetwork)
	r := createTestRequest(map[string]interface{}{
		"fromBlock": "0x1",
		"toBlock":   "0x2",
	})
	n.On("Config").Return(&common.NetworkConfig{Evm: &common.EvmNetworkConfig{GetLogsSplitOnError: util.BoolPtr(true)}}).Maybe()
	resp, err := networkPostForward_eth_getLogs(context.Background(), n, r, nil, common.NewErrEndpointMissingData(errors.New("missing"), nil))
	assert.Nil(t, resp)
	assert.Error(t, err)
}

func TestNetworkPreForward_eth_getLogs_blockHash_with_filters(t *testing.T) {
	addr := "0x" + strings.Repeat("a", 40)
	topic := "0x" + strings.Repeat("d", 64)
	// Both hooks, the project one guarding the cache read and the network one
	// as backstop, must agree on every filter.
	run := func(address, topics interface{}) (bool, error) {
		var outs [2]struct {
			handled bool
			err     error
		}
		for i := range outs {
			r := createTestRequest(map[string]interface{}{
				"blockHash": "0x" + strings.Repeat("b", 64),
				"address":   address,
				"topics":    topics,
			})
			var resp *common.NormalizedResponse
			if i == 0 {
				outs[i].handled, resp, outs[i].err = projectPreForward_eth_getLogs(context.Background(), new(mockNetwork), r)
			} else {
				outs[i].handled, resp, outs[i].err = networkPreForward_eth_getLogs(context.Background(), new(mockNetwork), nil, r)
			}
			assert.Nil(t, resp)
		}
		assert.Equal(t, outs[0].handled, outs[1].handled, "%v %v", address, topics)
		assert.Equal(t, outs[0].err == nil, outs[1].err == nil, "%v %v", address, topics)
		return outs[0].handled, outs[0].err
	}

	handled, err := run([]interface{}{addr}, []interface{}{[]interface{}{topic}, nil})
	assert.NoError(t, err)
	assert.False(t, handled)

	// A value of the wrong length must refuse, never pass on: a cache that
	// drops it widens the filter to every log (a 32-byte "address" once did).
	for _, bad := range []struct{ address, topics interface{} }{
		{"0x" + strings.Repeat("a", 64), nil},
		{[]interface{}{addr, "0xA"}, nil},
		{addr, []interface{}{"0x" + strings.Repeat("d", 62)}},
		{nil, []interface{}{nil, []interface{}{topic, "0xzz" + strings.Repeat("d", 62)}}},
		{nil, []interface{}{nil, nil, nil, nil, topic}},
	} {
		handled, err := run(bad.address, bad.topics)
		assert.True(t, handled, "%v %v", bad.address, bad.topics)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeInvalidRequest), "%v %v", bad.address, bad.topics)
	}
}

func TestExecuteGetLogsSubRequests_DeterministicOrder(t *testing.T) {
	mockNetwork := new(mockNetwork)
	mockUpstream := new(mockEvmUpstream)
	mockNetwork.On("Config").Return(&common.NetworkConfig{Evm: &common.EvmNetworkConfig{GetLogsSplitConcurrency: 10}}).Maybe()
	mockNetwork.On("ProjectId").Return("test")
	// Return sub-responses with artificial delays to scramble completion order
	mockNetwork.On("Forward", mock.Anything, mock.Anything).Return(
		func(ctx context.Context, r *common.NormalizedRequest) (*common.NormalizedResponse, error) {
			jreq, _ := r.JsonRpcRequest()
			filter := jreq.Params[0].(map[string]interface{})
			fb := filter["fromBlock"].(string)
			if fb == "0x2" {
				time.Sleep(30 * time.Millisecond)
			} else if fb == "0x3" {
				time.Sleep(10 * time.Millisecond)
			}
			body := []byte(fmt.Sprintf(`["log-%s"]`, fb))
			return common.NewNormalizedResponse().WithJsonRpcResponse(common.MustNewJsonRpcResponseFromBytes([]byte(`"0x1"`), body, nil)), nil
		},
		nil,
	).Times(3)

	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"eth_getLogs","params":[{"fromBlock":"0x1","toBlock":"0x3"}],"id":1}`))
	subs := []ethGetLogsSubRequest{
		{fromBlock: 0x1, toBlock: 0x1},
		{fromBlock: 0x2, toBlock: 0x2},
		{fromBlock: 0x3, toBlock: 0x3},
	}
	jrr, _, err := executeGetLogsSubRequests(context.Background(), mockNetwork, req, subs, "", "")
	assert.NoError(t, err)
	var buf bytes.Buffer
	_, _ = jrr.WriteTo(&buf)
	var out map[string]interface{}
	_ = json.Unmarshal(buf.Bytes(), &out)
	arr := out["result"].([]interface{})
	assert.Equal(t, []interface{}{"log-0x1", "log-0x2", "log-0x3"}, arr)

	mockNetwork.AssertExpectations(t)
	mockUpstream.AssertExpectations(t)
}

// TestExecuteGetLogsSubRequests_MalformedNonArrayChildFailsSplit verifies that
// when one split child returns a malformed non-array or missing result (`"0x"`,
// `{}`, `""`, or omitted bytes) next to a valid log array, executeGetLogsSubRequests
// fails the split instead of dropping the child and returning a partial range,
// while still preserving intentional JSON `null` compatibility.
func TestExecuteGetLogsSubRequests_MalformedNonArrayChildFailsSplit(t *testing.T) {
	for _, tc := range []struct {
		name      string
		childBody []byte
		wantErr   bool
	}{
		{"ScalarHex", []byte(`"0x"`), true},
		{"EmptyObject", []byte(`{}`), true},
		{"EmptyString", []byte(`""`), true},
		{"MissingResultBytes", nil, true},
		{"IntentionalJsonNull", []byte(`null`), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockNetwork := new(mockNetwork)
			mockNetwork.On("Config").Return(&common.NetworkConfig{Evm: &common.EvmNetworkConfig{GetLogsSplitConcurrency: 2}}).Maybe()
			mockNetwork.On("ProjectId").Return("test")
			mockNetwork.On("Label").Return("evm:1").Maybe()
			mockNetwork.On("Forward", mock.Anything, mock.Anything).Return(
				func(ctx context.Context, r *common.NormalizedRequest) (*common.NormalizedResponse, error) {
					jreq, _ := r.JsonRpcRequest()
					filter := jreq.Params[0].(map[string]interface{})
					if filter["fromBlock"].(string) == "0x1" {
						return common.NewNormalizedResponse().WithJsonRpcResponse(
							common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`[{"address":"0x1"}]`), nil),
						), nil
					}
					return common.NewNormalizedResponse().WithJsonRpcResponse(
						common.MustNewJsonRpcResponseFromBytes([]byte(`1`), tc.childBody, nil),
					), nil
				},
				nil,
			).Times(2)

			req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"eth_getLogs","params":[{"fromBlock":"0x1","toBlock":"0x2"}],"id":1}`))
			subs := []ethGetLogsSubRequest{
				{fromBlock: 0x1, toBlock: 0x1},
				{fromBlock: 0x2, toBlock: 0x2},
			}
			res, _, err := executeGetLogsSubRequests(context.Background(), mockNetwork, req, subs, "", "")
			if tc.wantErr {
				require.Error(t, err, "%s child must fail the split rather than returning a partial range", tc.name)
				assert.Nil(t, res)
				assert.Contains(t, err.Error(), "non-array")
			} else {
				require.NoError(t, err, "intentional JSON null child must remain compatible")
				require.NotNil(t, res)
				var buf bytes.Buffer
				_, werr := res.WriteResultTo(&buf, false)
				require.NoError(t, werr)
				assert.JSONEq(t, `[{"address":"0x1"}]`, buf.String())
			}
			mockNetwork.AssertExpectations(t)
		})
	}
}

func TestExecuteGetLogsSubRequests_WithNestedSplits(t *testing.T) {
	// Setup mocks
	mockNetwork := new(mockNetwork)
	mockUpstream := new(mockEvmUpstream)

	// Configure upstream
	mockUpstream.On("Config").Return(&common.UpstreamConfig{
		Evm: &common.EvmUpstreamConfig{
			GetLogsAutoSplittingRangeThreshold: 1,
		},
	})
	mockUpstream.On("Id").Return("rpc1").Maybe()
	mockUpstream.On("NetworkId").Return("evm:123").Maybe()
	mockUpstream.On("NetworkLabel").Return("evm:123").Maybe()
	mockUpstream.On("VendorName").Return("test").Maybe()
	mockUpstream.On("Config").Return(&common.UpstreamConfig{
		Evm: &common.EvmUpstreamConfig{
			GetLogsAutoSplittingRangeThreshold: 1,
		},
	})

	// Setup request that will trigger nested splits
	req := createTestRequest(map[string]interface{}{
		"fromBlock": "0x1",
		"toBlock":   "0x4",
		"address":   []interface{}{"0x123", "0x456"}, // Will split by address
		"topics":    []interface{}{"0xabc", "0xdef"}, // Will split by topics
	})
	mockNetwork.On("ProjectId").Return("test")
	mockNetwork.On("Config").Return(&common.NetworkConfig{Evm: &common.EvmNetworkConfig{GetLogsSplitConcurrency: 200}}).Maybe()

	// Mock network responses for the nested splits
	// Each block range (0x1-0x2, 0x3-0x4) will be split by address (0x123, 0x456)
	// and then by topics (0xabc, 0xdef)
	mockNetwork.On("Forward", mock.Anything, mock.Anything).Return(
		func(ctx context.Context, r *common.NormalizedRequest) (*common.NormalizedResponse, error) {
			// Extract params to generate appropriate response
			jrr, err := r.JsonRpcRequest()
			assert.NoError(t, err)
			filter := jrr.Params[0].(map[string]interface{})

			fromBlock := filter["fromBlock"].(string)
			toBlock := filter["toBlock"].(string)

			// Generate response based on the combination
			var subJrr *common.JsonRpcResponse
			switch {
			case fromBlock == "0x1" && toBlock == "0x4":
				subJrr, _, err = executeGetLogsSubRequests(ctx, mockNetwork, req, []ethGetLogsSubRequest{
					{fromBlock: 0x1, toBlock: 0x2, address: []interface{}{"0x123", "0x456"}, topics: []interface{}{"0xabc", "0xdef"}},
					{fromBlock: 0x3, toBlock: 0x4, address: []interface{}{"0x123", "0x456"}, topics: []interface{}{"0xabc", "0xdef"}},
				}, "", "")
				if err != nil {
					return nil, err
				}
			case fromBlock == "0x5" && toBlock == "0x8":
				subJrr, _, err = executeGetLogsSubRequests(ctx, mockNetwork, req, []ethGetLogsSubRequest{
					{fromBlock: 0x5, toBlock: 0x6, address: []interface{}{"0x123", "0x456"}, topics: []interface{}{"0xabc", "0xdef"}},
					{fromBlock: 0x7, toBlock: 0x8, address: []interface{}{"0x123", "0x456"}, topics: []interface{}{"0xabc", "0xdef"}},
				}, "", "")
				if err != nil {
					return nil, err
				}

			case fromBlock == "0x1" && toBlock == "0x2":
				subJrr = common.MustNewJsonRpcResponseFromBytes([]byte(`"0x1"`), []byte(`[{"logIndex":"0x1","address":"0x123","topics":["0xabc"],"data":"0x1"}]`), nil)
			case fromBlock == "0x3" && toBlock == "0x4":
				subJrr = common.MustNewJsonRpcResponseFromBytes([]byte(`"0x1"`), []byte(`[{"logIndex":"0x2","address":"0x123","topics":["0xdef"],"data":"0x2"}]`), nil)

			case fromBlock == "0x5" && toBlock == "0x6":
				subJrr = common.MustNewJsonRpcResponseFromBytes([]byte(`"0x1"`), []byte(`[{"logIndex":"0x3","address":"0x456","topics":["0xabc"],"data":"0x3"}]`), nil)
			case fromBlock == "0x7" && toBlock == "0x8":
				subJrr = common.MustNewJsonRpcResponseFromBytes([]byte(`"0x1"`), []byte(`[{"logIndex":"0x4","address":"0x456","topics":["0xdef"],"data":"0x4"}]`), nil)
			}

			return common.NewNormalizedResponse().WithJsonRpcResponse(subJrr), nil
		},
		nil,
	).Times(6)

	// Execute the request
	jrr, _, err := executeGetLogsSubRequests(context.Background(), mockNetwork, req, []ethGetLogsSubRequest{
		{fromBlock: 0x1, toBlock: 0x4, address: []interface{}{"0x123", "0x456"}, topics: []interface{}{"0xabc", "0xdef"}},
		{fromBlock: 0x5, toBlock: 0x8, address: []interface{}{"0x123", "0x456"}, topics: []interface{}{"0xabc", "0xdef"}},
	}, "", "")

	// Verify results
	assert.NoError(t, err)
	assert.NotNil(t, jrr)

	var buf bytes.Buffer
	jrr.WriteTo(&buf)

	var resp map[string]interface{}
	err = json.Unmarshal(buf.Bytes(), &resp)
	assert.NoError(t, err)
	result, ok := resp["result"].([]interface{})
	assert.True(t, ok)
	assert.Equal(t, 4, len(result), "Expected 4 logs instead of %d in the response: %s", len(result), buf.String())

	for _, log := range result {
		logMap, ok := log.(map[string]interface{})
		assert.True(t, ok)
		assert.Contains(t, logMap, "logIndex")
	}
}

func TestNetworkPreForward_eth_getLogs(t *testing.T) {
	ctx := context.Background()

	t.Run("short_circuit_on_blockHash", func(t *testing.T) {
		n := new(mockNetwork)
		r := createTestRequest(map[string]interface{}{
			"fromBlock": "0x1",
			"toBlock":   "0x5",
			"blockHash": "0xabc",
		})

		handled, resp, err := networkPreForward_eth_getLogs(ctx, n, nil, r)
		assert.NoError(t, err)
		assert.False(t, handled)
		assert.Nil(t, resp)
	})

	t.Run("range_validation_error_when_from_gt_to", func(t *testing.T) {
		n := new(mockNetwork)
		r := createTestRequest(map[string]interface{}{
			"fromBlock": "0x5",
			"toBlock":   "0x1",
		})

		handled, resp, err := networkPreForward_eth_getLogs(ctx, n, nil, r)
		assert.True(t, handled)
		assert.Nil(t, resp)
		assert.Error(t, err)
	})

	t.Run("genesis_range_still_enforces_max_allowed_range", func(t *testing.T) {
		n := new(mockNetwork)
		n.On("Config").Return(&common.NetworkConfig{
			Evm: &common.EvmNetworkConfig{GetLogsMaxAllowedRange: 10},
		})
		// 0x0–0x1ff is 512 blocks. Block 0 must not be treated as unresolved.
		r := createTestRequest(map[string]interface{}{
			"fromBlock": "0x0",
			"toBlock":   "0x1ff",
		})

		handled, resp, err := networkPreForward_eth_getLogs(ctx, n, nil, r)
		assert.True(t, handled)
		assert.Nil(t, resp)
		assert.Error(t, err)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeGetLogsExceededMaxAllowedRange))
		n.AssertExpectations(t)
	})

	t.Run("genesis_block_within_cap_passes", func(t *testing.T) {
		n := new(mockNetwork)
		n.On("Config").Return(&common.NetworkConfig{
			Evm: &common.EvmNetworkConfig{GetLogsMaxAllowedRange: 10},
		})
		r := createTestRequest(map[string]interface{}{
			"fromBlock": "0x0",
			"toBlock":   "0x0",
		})

		handled, resp, err := networkPreForward_eth_getLogs(ctx, n, nil, r)
		assert.False(t, handled)
		assert.NoError(t, err)
		assert.Nil(t, resp)
		n.AssertExpectations(t)
	})

	t.Run("enforce_max_allowed_range_hard_limit", func(t *testing.T) {
		n := new(mockNetwork)
		n.On("Config").Return(&common.NetworkConfig{
			Evm: &common.EvmNetworkConfig{GetLogsMaxAllowedRange: 3},
		})
		r := createTestRequest(map[string]interface{}{
			"fromBlock": "0x1",
			"toBlock":   "0x5", // 5 blocks > 3
		})

		handled, resp, err := networkPreForward_eth_getLogs(ctx, n, nil, r)
		assert.True(t, handled)
		assert.Nil(t, resp)
		assert.Error(t, err)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeGetLogsExceededMaxAllowedRange))
		n.AssertExpectations(t)
	})

	t.Run("enforce_max_allowed_addresses_hard_limit", func(t *testing.T) {
		n := new(mockNetwork)
		n.On("Config").Return(&common.NetworkConfig{
			Evm: &common.EvmNetworkConfig{GetLogsMaxAllowedAddresses: 2},
		})
		r := createTestRequest(map[string]interface{}{
			"fromBlock": "0x1",
			"toBlock":   "0x2",
			"address":   []interface{}{"0x" + strings.Repeat("a", 40), "0x" + strings.Repeat("b", 40), "0x" + strings.Repeat("c", 40)},
		})

		handled, resp, err := networkPreForward_eth_getLogs(ctx, n, nil, r)
		assert.True(t, handled)
		assert.Nil(t, resp)
		assert.Error(t, err)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeGetLogsExceededMaxAllowedAddresses))
		n.AssertExpectations(t)
	})

	t.Run("enforce_max_allowed_topics_hard_limit", func(t *testing.T) {
		n := new(mockNetwork)
		n.On("Config").Return(&common.NetworkConfig{
			Evm: &common.EvmNetworkConfig{GetLogsMaxAllowedTopics: 2},
		})
		r := createTestRequest(map[string]interface{}{
			"fromBlock": "0x1",
			"toBlock":   "0x2",
			"topics":    []interface{}{[]interface{}{"0x" + strings.Repeat("a", 64), "0x" + strings.Repeat("b", 64), "0x" + strings.Repeat("c", 64)}},
		})

		handled, resp, err := networkPreForward_eth_getLogs(ctx, n, nil, r)
		assert.True(t, handled)
		assert.Nil(t, resp)
		assert.Error(t, err)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeGetLogsExceededMaxAllowedTopics))
		n.AssertExpectations(t)
	})

	// Tests for block tag resolution before validation (fixes bypass when using "latest", "finalized", etc.)
	t.Run("latest_toBlock_resolved_before_max_range_validation", func(t *testing.T) {
		n := new(mockNetwork)
		n.On("HeadLatest", mock.Anything).Return(int64(1000))
		n.On("HeadFinalized", mock.Anything).Return(int64(990)).Maybe()
		n.On("Config").Return(&common.NetworkConfig{
			Evm: &common.EvmNetworkConfig{GetLogsMaxAllowedRange: 10}, // max 10 blocks
		})

		// Request from block 1 to "latest" (1000) - range of 1000 blocks exceeds limit of 10
		r := createTestRequest(map[string]interface{}{
			"fromBlock": "0x1",
			"toBlock":   "latest",
		})

		handled, resp, err := networkPreForward_eth_getLogs(ctx, n, nil, r)
		assert.True(t, handled)
		assert.Nil(t, resp)
		assert.Error(t, err)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeGetLogsExceededMaxAllowedRange))
		n.AssertExpectations(t)
	})

	t.Run("finalized_toBlock_resolved_before_max_range_validation", func(t *testing.T) {
		n := new(mockNetwork)
		n.On("HeadLatest", mock.Anything).Return(int64(1000)).Maybe()
		n.On("HeadFinalized", mock.Anything).Return(int64(990))
		n.On("Config").Return(&common.NetworkConfig{
			Evm: &common.EvmNetworkConfig{GetLogsMaxAllowedRange: 10}, // max 10 blocks
		})

		// Request from block 1 to "finalized" (990) - range of 990 blocks exceeds limit of 10
		r := createTestRequest(map[string]interface{}{
			"fromBlock": "0x1",
			"toBlock":   "finalized",
		})

		handled, resp, err := networkPreForward_eth_getLogs(ctx, n, nil, r)
		assert.True(t, handled)
		assert.Nil(t, resp)
		assert.Error(t, err)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeGetLogsExceededMaxAllowedRange))
		n.AssertExpectations(t)
	})

	t.Run("latest_toBlock_passes_when_within_range", func(t *testing.T) {
		n := new(mockNetwork)
		n.On("HeadLatest", mock.Anything).Return(int64(10))
		n.On("HeadFinalized", mock.Anything).Return(int64(5)).Maybe()
		n.On("Config").Return(&common.NetworkConfig{
			Evm: &common.EvmNetworkConfig{GetLogsMaxAllowedRange: 100}, // max 100 blocks
		})

		// Request from block 1 to "latest" (10) - range of 10 blocks within limit
		r := createTestRequest(map[string]interface{}{
			"fromBlock": "0x1",
			"toBlock":   "latest",
		})

		handled, resp, err := networkPreForward_eth_getLogs(ctx, n, nil, r)
		assert.False(t, handled) // Not handled means validation passed, continue to upstream
		assert.NoError(t, err)
		assert.Nil(t, resp)
		n.AssertExpectations(t)
	})

	t.Run("safe_and_pending_tags_skip_validation_gracefully", func(t *testing.T) {
		n := new(mockNetwork)
		// "safe" and "pending" cannot be resolved to a block number
		// Config() may or may not be called depending on code path
		n.On("Config").Return(&common.NetworkConfig{
			Evm: &common.EvmNetworkConfig{GetLogsMaxAllowedRange: 10},
		}).Maybe()

		// Request with "pending" - cannot resolve, so validation is skipped
		r := createTestRequest(map[string]interface{}{
			"fromBlock": "0x1",
			"toBlock":   "pending",
		})

		handled, resp, err := networkPreForward_eth_getLogs(ctx, n, nil, r)
		// Should not error - validation is skipped when tags cannot be resolved
		assert.False(t, handled)
		assert.NoError(t, err)
		assert.Nil(t, resp)
		n.AssertExpectations(t)
	})

	t.Run("latest_fromBlock_and_latest_toBlock_resolved_correctly", func(t *testing.T) {
		n := new(mockNetwork)
		n.On("HeadLatest", mock.Anything).Return(int64(1000))
		n.On("HeadFinalized", mock.Anything).Return(int64(990)).Maybe()
		n.On("Config").Return(&common.NetworkConfig{
			Evm: &common.EvmNetworkConfig{GetLogsMaxAllowedRange: 100},
		})

		// Both fromBlock and toBlock are "latest" - range is 1 block (same block)
		r := createTestRequest(map[string]interface{}{
			"fromBlock": "latest",
			"toBlock":   "latest",
		})

		handled, resp, err := networkPreForward_eth_getLogs(ctx, n, nil, r)
		assert.False(t, handled) // Validation passed
		assert.NoError(t, err)
		assert.Nil(t, resp)
		n.AssertExpectations(t)
	})
}

func TestProjectPreForward_eth_getLogs_UseUpstreamTip(t *testing.T) {
	// Selected upstream tip is 1000; the unscoped tip is 2000. From block 996
	// to latest is 5 blocks against the selected tip and 1005 against the
	// unscoped one. Cap is 10.
	newNet := func(selected int64) *mockNetwork {
		n := new(mockNetwork)
		n.On("Config").Return(&common.NetworkConfig{
			Evm: &common.EvmNetworkConfig{GetLogsMaxAllowedRange: 10},
		})
		n.On("ProjectId").Return("test")
		if selected > 0 {
			n.On("HeadLatest", mock.MatchedBy(func(ctx context.Context) bool {
				req, ok := ctx.Value(common.RequestContextKey).(*common.NormalizedRequest)
				return ok && req != nil && req.Directives() != nil && req.Directives().UseUpstream == "slow"
			})).Return(selected)
		}
		n.On("HeadLatest", mock.Anything).Return(int64(2000)).Maybe()
		return n
	}
	req := func(useUpstream string) *common.NormalizedRequest {
		r := createTestRequest(map[string]interface{}{
			"fromBlock": "0x3e4", // 996
			"toBlock":   "latest",
		})
		if useUpstream != "" {
			r.SetDirectives(&common.RequestDirectives{UseUpstream: useUpstream})
		}
		return r
	}

	t.Run("selected_tip_within_cap", func(t *testing.T) {
		n := newNet(1000)
		handled, resp, err := projectPreForward_eth_getLogs(context.Background(), n, req("slow"))
		assert.False(t, handled)
		assert.NoError(t, err)
		assert.Nil(t, resp)
		n.AssertExpectations(t)
	})

	t.Run("unscoped_tip_exceeds_cap", func(t *testing.T) {
		n := newNet(0)
		handled, resp, err := projectPreForward_eth_getLogs(context.Background(), n, req(""))
		assert.True(t, handled)
		assert.Nil(t, resp)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeGetLogsExceededMaxAllowedRange))
		n.AssertExpectations(t)
	})
}

func createTestRequest(filter interface{}) *common.NormalizedRequest {
	params := []interface{}{filter}
	jrq := common.NewJsonRpcRequest("eth_getLogs", params)
	return common.NewNormalizedRequestFromJsonRpcRequest(jrq)
}

func TestGetLogsConcreteRangeSize(t *testing.T) {
	ctx := context.Background()
	sizeOf := func(filter interface{}) (float64, bool) {
		jrq, err := createTestRequest(filter).JsonRpcRequest(ctx)
		if err != nil {
			t.Fatalf("failed to build request: %v", err)
		}
		return getLogsConcreteRangeSize(ctx, jrq)
	}

	tests := []struct {
		name         string
		filter       interface{}
		expectedSize float64
		expectedOk   bool
	}{
		{
			name:         "multi-block concrete range",
			filter:       map[string]interface{}{"fromBlock": "0x1", "toBlock": "0x4"},
			expectedSize: 4,
			expectedOk:   true,
		},
		{
			name:         "single block",
			filter:       map[string]interface{}{"fromBlock": "0x10", "toBlock": "0x10"},
			expectedSize: 1,
			expectedOk:   true,
		},
		{
			name:         "genesis single block",
			filter:       map[string]interface{}{"fromBlock": "0x0", "toBlock": "0x0"},
			expectedSize: 1,
			expectedOk:   true,
		},
		{
			name:         "from genesis",
			filter:       map[string]interface{}{"fromBlock": "0x0", "toBlock": "0x5"},
			expectedSize: 6,
			expectedOk:   true,
		},
		{
			name:       "blockHash filter (EIP-234) has no range",
			filter:     map[string]interface{}{"blockHash": "0xabc"},
			expectedOk: false,
		},
		{
			name:       "block tag is not concrete",
			filter:     map[string]interface{}{"fromBlock": "0x1", "toBlock": "latest"},
			expectedOk: false,
		},
		{
			name:       "missing toBlock",
			filter:     map[string]interface{}{"fromBlock": "0x1"},
			expectedOk: false,
		},
		{
			name:       "inverted range",
			filter:     map[string]interface{}{"fromBlock": "0x4", "toBlock": "0x1"},
			expectedOk: false,
		},
		{
			name:       "malformed fromBlock",
			filter:     map[string]interface{}{"fromBlock": "invalid", "toBlock": "0x4"},
			expectedOk: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			size, ok := sizeOf(tt.filter)
			assert.Equal(t, tt.expectedOk, ok)
			if tt.expectedOk {
				assert.Equal(t, tt.expectedSize, size)
			}
		})
	}
}

func TestUpstreamPreForward_eth_getLogs_BlockHeadTolerance(t *testing.T) {
	ctx := context.Background()
	i64ptr := func(v int64) *int64 { return &v }

	makeNetwork := func(maxRetryable *int64) *mockNetwork {
		n := new(mockNetwork)
		n.On("Id").Return("evm:123").Maybe()
		n.On("ProjectId").Return("test").Maybe()
		n.On("Config").Return(&common.NetworkConfig{
			Evm: &common.EvmNetworkConfig{
				Integrity: &common.EvmIntegrityConfig{
					EnforceGetLogsBlockRange: util.BoolPtr(true),
				},
				MaxRetryableBlockDistance: maxRetryable,
			},
		}).Maybe()
		return n
	}

	t.Run("hard_fails_when_toBlock_ahead_by_1", func(t *testing.T) {
		n := makeNetwork(i64ptr(128))
		u := new(mockEvmUpstream)
		poller := &fixedPoller{latest: 100, finalized: 100}

		u.On("Id").Return("u1").Maybe()
		u.On("Config").Return(&common.UpstreamConfig{Evm: &common.EvmUpstreamConfig{}}).Maybe()
		u.On("EvmStatePoller").Return(poller).Maybe()
		// toBlock=101, upstream says not available; the network holds no
		// range wait (rangeHolder), so nothing admits it (spec §6.4 Sites).
		u.On("EvmAssertBlockAvailability", mock.Anything, "eth_getLogs", common.AvailbilityConfidenceBlockHead, false, int64(101)).
			Return(false, nil).
			Once()

		r := createTestRequest(map[string]interface{}{
			"fromBlock": "0x65", // 101
			"toBlock":   "0x65",
		})

		handled, resp, err := upstreamPreForward_eth_getLogs(ctx, n, u, r)
		assert.True(t, handled)
		assert.Nil(t, resp)
		assert.Error(t, err)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeUpstreamBlockUnavailable))
	})

	t.Run("still_hard_fails_when_toBlock_ahead_beyond_maxRetryableDistance", func(t *testing.T) {
		n := makeNetwork(i64ptr(128))
		u := new(mockEvmUpstream)
		poller := &fixedPoller{latest: 100, finalized: 100}

		u.On("Id").Return("u1").Maybe()
		u.On("Config").Return(&common.UpstreamConfig{Evm: &common.EvmUpstreamConfig{}}).Maybe()
		u.On("EvmStatePoller").Return(poller).Maybe()
		// toBlock=301 (0x12d), upstream says not available
		u.On("EvmAssertBlockAvailability", mock.Anything, "eth_getLogs", common.AvailbilityConfidenceBlockHead, false, int64(301)).
			Return(false, nil).
			Once()

		r := createTestRequest(map[string]interface{}{
			"fromBlock": "0x12d",
			"toBlock":   "0x12d",
		})

		handled, resp, err := upstreamPreForward_eth_getLogs(ctx, n, u, r)
		assert.True(t, handled)
		assert.Nil(t, resp)
		assert.Error(t, err)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeUpstreamBlockUnavailable))
	})
}

type fixedPoller struct {
	common.EvmStatePoller
	latest    int64
	finalized int64
}

func (p *fixedPoller) LatestBlock() int64                                   { return p.latest }
func (p *fixedPoller) PollLatestBlockNumber(context.Context) (int64, error) { return p.latest, nil }
func (p *fixedPoller) AskReaching(context.Context, int64, time.Duration, common.AskReason) common.HeadAnswer {
	return common.HeadAnswer{Block: p.latest}
}
func (p *fixedPoller) Ask(context.Context, common.HeadNeed, time.Duration, time.Time, common.AskReason) common.HeadAnswer {
	return common.HeadAnswer{}
}
func (p *fixedPoller) AskBackground(common.HeadNeed, time.Duration, time.Time, common.AskReason) common.HeadAnswer {
	return common.HeadAnswer{}
}
func (p *fixedPoller) RefreshFinalized(context.Context, time.Duration) bool { return true }
func (p *fixedPoller) FinalizedReportAt() time.Time                         { return time.Time{} }
func (p *fixedPoller) LatestReportAt() time.Time                            { return time.Time{} }
func (p *fixedPoller) LatestAskAt() time.Time                               { return time.Time{} }
func (p *fixedPoller) ClockTurn(time.Time)                                  {}

func (p *fixedPoller) FinalizedBlock() int64 { return p.finalized }

func (p *fixedPoller) IsObjectNull() bool { return false }

// TestExecuteGetLogsSubRequests_MergedResponseSizeBudget covers the bound on the MERGED
// eth_getLogs response. Splitting exists to get past an upstream's per-request limits, so
// without this budget nothing caps what a single client request can make the proxy hold:
// the halves are fetched concurrently and merged whole. Zero must keep that historical
// behaviour, so both directions are asserted here.
func TestExecuteGetLogsSubRequests_MergedResponseSizeBudget(t *testing.T) {
	// ~120 bytes of result per sub-response.
	bigLog := `["` + strings.Repeat("a", 116) + `"]`

	newReq := func() *common.NormalizedRequest {
		return common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"eth_getLogs","params":[{"fromBlock":"0x1","toBlock":"0x8"}],"id":1}`))
	}
	subs := []ethGetLogsSubRequest{
		{fromBlock: 1, toBlock: 2}, {fromBlock: 3, toBlock: 4},
		{fromBlock: 5, toBlock: 6}, {fromBlock: 7, toBlock: 8},
	}
	setup := func(n *mockNetwork, maxBytes int64) {
		n.On("Config").Return(&common.NetworkConfig{Evm: &common.EvmNetworkConfig{
			GetLogsSplitConcurrency: 1, // deterministic: one piece at a time
			GetLogsMaxResponseBytes: maxBytes,
		}}).Maybe()
		n.On("Id").Return("evm:123").Maybe()
		n.On("ProjectId").Return("test").Maybe()
		// A fresh response per call: the executor releases each one, so a single
		// shared object would come back bodyless on the second sub-request.
		n.On("Forward", mock.Anything, mock.Anything).Return(
			func(ctx context.Context, r *common.NormalizedRequest) (*common.NormalizedResponse, error) {
				return common.NewNormalizedResponse().WithJsonRpcResponse(
					common.MustNewJsonRpcResponseFromBytes([]byte(`"0x1"`), []byte(bigLog), nil),
				), nil
			},
			nil,
		).Maybe()
	}

	t.Run("merged response over budget is refused, not assembled", func(t *testing.T) {
		n := new(mockNetwork)
		setup(n, 200) // two pieces fit, the third crosses

		result, _, err := executeGetLogsSubRequests(context.Background(), n, newReq(), subs, "", "")

		require.Error(t, err)
		assert.Nil(t, result)
		assert.True(t,
			common.HasErrorCode(err, common.ErrCodeGetLogsExceededMaxAllowedResponseSize),
			"want ErrGetLogsExceededMaxAllowedResponseSize, got %v", err)
		// Must NOT surface as the code that drives splitting, or the refusal would feed
		// the very path it exists to bound.
		assert.False(t, common.HasErrorCode(err, common.ErrCodeEndpointRequestTooLarge),
			"budget refusal must not be reported as ErrEndpointRequestTooLarge")
		assert.True(t, common.IsClientError(err), "the client asked for too much; this is a 4xx")
	})

	t.Run("zero budget keeps the historical unbounded behaviour", func(t *testing.T) {
		n := new(mockNetwork)
		setup(n, 0)

		result, _, err := executeGetLogsSubRequests(context.Background(), n, newReq(), subs, "", "")

		require.NoError(t, err)
		require.NotNil(t, result)
		size, err := result.Size(context.Background())
		require.NoError(t, err)
		assert.Greater(t, size, 200, "all four pieces should have been merged")
	})
}

type mockBudgetNetwork struct {
	mockNetwork
	budgets map[string]*common.RateLimitBudgetConfig
}

func (m *mockBudgetNetwork) GetRateLimitBudgetConfig(budgetId string) *common.RateLimitBudgetConfig {
	if m == nil || m.budgets == nil {
		return nil
	}
	return m.budgets[budgetId]
}

func TestProjectAndNetworkPreForward_GetLogsMaxAllowedRangeByBudget(t *testing.T) {
	ctx := context.Background()
	budgets := map[string]*common.RateLimitBudgetConfig{
		"public-tier": {
			Id: "public-tier",
			GetLogsMaxAllowedRangeByNetwork: map[string]int64{
				"evm:143": 2000,
			},
		},
		"vip-tier": {
			Id:                     "vip-tier",
			GetLogsMaxAllowedRange: 50000,
		},
	}

	makeNet := func(networkId string, defaultCap int64) *mockBudgetNetwork {
		n := &mockBudgetNetwork{budgets: budgets}
		n.On("Id").Return(networkId).Maybe()
		n.On("Label").Return(networkId).Maybe()
		n.On("ProjectId").Return("test_project").Maybe()
		n.On("Config").Return(&common.NetworkConfig{
			Architecture: common.ArchitectureEvm,
			Evm: &common.EvmNetworkConfig{
				GetLogsMaxAllowedRange: defaultCap,
			},
		}).Maybe()
		return n
	}

	makeLogsReq := func(from, to int64, budget string) *common.NormalizedRequest {
		fromHex, _ := common.NormalizeHex(from)
		toHex, _ := common.NormalizeHex(to)
		jrq := common.NewJsonRpcRequest("eth_getLogs", []interface{}{
			map[string]interface{}{"fromBlock": fromHex, "toBlock": toHex},
		})
		nq := common.NewNormalizedRequestFromJsonRpcRequest(jrq)
		if budget != "" {
			nq.SetUser(&common.User{Id: "caller", RateLimitBudget: budget})
		}
		return nq
	}

	t.Run("budget per-network cap tighter than network default rejects at project and network pre-forward", func(t *testing.T) {
		n := makeNet("evm:143", 20000)

		// 2001 blocks rejected for public-tier
		handled, _, err := projectPreForward_eth_getLogs(ctx, n, makeLogsReq(1000, 3000, "public-tier"))
		assert.True(t, handled)
		require.Error(t, err)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeGetLogsExceededMaxAllowedRange))
		assert.Contains(t, err.Error(), "2000")

		// Backstop in networkPreForward enforces the same cap
		handled, _, err = networkPreForward_eth_getLogs(ctx, n, nil, makeLogsReq(1000, 3000, "public-tier"))
		assert.True(t, handled)
		require.Error(t, err)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeGetLogsExceededMaxAllowedRange))

		// Exactly 2000 blocks allowed for public-tier
		handled, _, err = projectPreForward_eth_getLogs(ctx, n, makeLogsReq(1001, 3000, "public-tier"))
		assert.False(t, handled)
		assert.NoError(t, err)
	})

	t.Run("other networks keep network default when budget only caps one chain", func(t *testing.T) {
		n := makeNet("evm:1", 20000)
		handled, _, err := projectPreForward_eth_getLogs(ctx, n, makeLogsReq(1, 10000, "public-tier"))
		assert.False(t, handled)
		assert.NoError(t, err)
	})

	t.Run("unknown budget or unauthenticated request falls back to network default", func(t *testing.T) {
		n := makeNet("evm:143", 20000)

		// Paying customer with a budget not defined in eRPC gets network default (20k)
		handled, _, err := projectPreForward_eth_getLogs(ctx, n, makeLogsReq(1, 10000, "paid-tier-external"))
		assert.False(t, handled)
		assert.NoError(t, err)

		// Over network default still rejected
		handled, _, err = projectPreForward_eth_getLogs(ctx, n, makeLogsReq(1, 20001, "paid-tier-external"))
		assert.True(t, handled)
		require.Error(t, err)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeGetLogsExceededMaxAllowedRange))

		// No user gets network default
		handled, _, err = projectPreForward_eth_getLogs(ctx, n, makeLogsReq(1, 10000, ""))
		assert.False(t, handled)
		assert.NoError(t, err)
	})

	t.Run("budget cap wider than network default allows larger range for vip budget", func(t *testing.T) {
		n := makeNet("evm:143", 20000)
		handled, _, err := projectPreForward_eth_getLogs(ctx, n, makeLogsReq(1, 30000, "vip-tier"))
		assert.False(t, handled)
		assert.NoError(t, err)

		handled, _, err = projectPreForward_eth_getLogs(ctx, n, makeLogsReq(1, 50001, "vip-tier"))
		assert.True(t, handled)
		require.Error(t, err)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeGetLogsExceededMaxAllowedRange))
	})
}
