package erpc

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/util"
	"github.com/h2non/gock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Tests for hedge CancelIf behavior with transient errors in consensus mode.
//
// Architecture: The network-level failsafe policy order is
// timeout → consensus → retry → hedge (innermost).
// In consensus mode each hedge execution tries ONE upstream (maxLoopIterations=1).
//
// Hedge CancelIf decides if a completed execution's result is "satisfactory":
//   - true  → use this result, cancel pending/running hedge executions
//   - false → keep waiting for other hedge executions to complete
//
// BUG: CancelIf returns true for ALL non-exhaustion errors, including transient
// ones like MissingData and ServerSideException. This means:
//   - Consensus participant's first hedge exec → upstream with MissingData → CancelIf(true)
//   - The participant's recovery hedge (which could try another upstream) is cancelled
//   - The participant is stuck with the MissingData error
//   - If ALL participants hit bad upstreams first, consensus cannot be reached
//
// FIX: CancelIf should return false for transient/retryable errors so the hedge
// continues and the participant can recover via a subsequent hedge execution.

func TestHedgeConsensus_AllUpstreamsMissingData_HedgeRecovery(t *testing.T) {
	// All 3 upstreams return MissingData on first call, then success on second call.
	// With 3 consensus participants and hedge maxCount=1:
	//   - Each participant's first hedge exec hits one upstream → MissingData (fast)
	//   - CancelIf evaluates the MissingData error
	//   - BUG: CancelIf returns true → cancels recovery hedge → participant stuck with error
	//   - FIX: CancelIf returns false → recovery hedge fires → tries upstream again → success
	//
	// With the bug: 0 valid results → consensus fails
	// After fix: 3 valid results → consensus succeeds (3/3 agree)

	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	var rpc1Calls, rpc2Calls, rpc3Calls atomic.Int32

	for i, host := range []string{"rpc1", "rpc2", "rpc3"} {
		counter := []*atomic.Int32{&rpc1Calls, &rpc2Calls, &rpc3Calls}[i]
		endpoint := fmt.Sprintf("http://%s.localhost", host)

		// First call: MissingData (consumed by participant's initial hedge exec)
		gock.New(endpoint).
			Post("").
			Filter(func(r *http.Request) bool {
				return strings.Contains(util.SafeReadBody(r), "eth_getBalance")
			}).
			Times(1).
			Reply(200).
			Map(func(r *http.Response) *http.Response { counter.Add(1); return r }).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    -32000,
					"message": "header not found",
				},
			})

		// Second call: success (consumed by participant's recovery hedge exec)
		gock.New(endpoint).
			Post("").
			Filter(func(r *http.Request) bool {
				return strings.Contains(util.SafeReadBody(r), "eth_getBalance")
			}).
			Times(1).
			Reply(200).
			Map(func(r *http.Response) *http.Response { counter.Add(1); return r }).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  "0xde0b6b3a7640000",
			})
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	network := setupTestNetworkWithHedgeAndConsensus(t, ctx,
		3,
		&common.HedgePolicyConfig{
			Delay:    common.NewStaticDuration(200 * time.Millisecond),
			MaxCount: 1,
		},
		&common.ConsensusPolicyConfig{
			MaxParticipants:         3,
			AgreementThreshold:      2,
			DisputeBehavior:         common.ConsensusDisputeBehaviorAcceptMostCommonValidResult,
			LowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult,
			PreferNonEmpty:          &common.TRUE,
			PreferLargerResponses:   &common.TRUE,
		},
		&common.RetryPolicyConfig{
			MaxAttempts: 1,
		},
	)

	requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBalance","params":["0x123","latest"]}`)
	req := common.NewNormalizedRequest(requestBytes)
	req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})

	resp, err := network.Forward(ctx, req)

	t.Logf("rpc1=%d rpc2=%d rpc3=%d err=%v", rpc1Calls.Load(), rpc2Calls.Load(), rpc3Calls.Load(), err)

	// BUG: All participants' recovery hedges are cancelled by CancelIf → 0 valid results
	// → consensus fails because no agreement can be reached.
	//
	// EXPECTED (after fix): Recovery hedges fire → all participants get success on second
	// call → consensus has 3 agreeing results → success.
	require.NoError(t, err,
		"All participants should recover via hedge after initial MissingData, "+
			"but CancelIf cancels the recovery hedges for transient errors")
	require.NotNil(t, resp)

	jrr, jrrErr := resp.JsonRpcResponse()
	require.NoError(t, jrrErr)
	assert.Contains(t, jrr.GetResultString(), "0xde0b6b3a7640000")

	// Each upstream should be called twice: first MissingData, then success via hedge
	totalCalls := rpc1Calls.Load() + rpc2Calls.Load() + rpc3Calls.Load()
	assert.GreaterOrEqual(t, totalCalls, int32(4),
		"at least 4 upstream calls expected (3 initial + at least 1 hedge recovery)")
}

func TestHedgeConsensus_ServerError_HedgeRecovery(t *testing.T) {
	// Same pattern as MissingData but with HTTP 500 errors.
	// Server-side errors are also transient — CancelIf should NOT cancel hedges.

	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	var rpc1Calls, rpc2Calls, rpc3Calls atomic.Int32

	for i, host := range []string{"rpc1", "rpc2", "rpc3"} {
		counter := []*atomic.Int32{&rpc1Calls, &rpc2Calls, &rpc3Calls}[i]
		endpoint := fmt.Sprintf("http://%s.localhost", host)

		// First call: 500 error
		gock.New(endpoint).
			Post("").
			Filter(func(r *http.Request) bool {
				return strings.Contains(util.SafeReadBody(r), "eth_getBalance")
			}).
			Times(1).
			Reply(500).
			Map(func(r *http.Response) *http.Response { counter.Add(1); return r }).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    -32000,
					"message": "Internal server error",
				},
			})

		// Second call: success
		gock.New(endpoint).
			Post("").
			Filter(func(r *http.Request) bool {
				return strings.Contains(util.SafeReadBody(r), "eth_getBalance")
			}).
			Times(1).
			Reply(200).
			Map(func(r *http.Response) *http.Response { counter.Add(1); return r }).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  "0x5678",
			})
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	network := setupTestNetworkWithHedgeAndConsensus(t, ctx,
		3,
		&common.HedgePolicyConfig{
			Delay:    common.NewStaticDuration(200 * time.Millisecond),
			MaxCount: 1,
		},
		&common.ConsensusPolicyConfig{
			MaxParticipants:         3,
			AgreementThreshold:      2,
			DisputeBehavior:         common.ConsensusDisputeBehaviorAcceptMostCommonValidResult,
			LowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult,
			PreferNonEmpty:          &common.TRUE,
			PreferLargerResponses:   &common.TRUE,
		},
		&common.RetryPolicyConfig{
			MaxAttempts: 1,
		},
	)

	requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBalance","params":["0x123","latest"]}`)
	req := common.NewNormalizedRequest(requestBytes)
	req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})

	resp, err := network.Forward(ctx, req)

	t.Logf("rpc1=%d rpc2=%d rpc3=%d err=%v", rpc1Calls.Load(), rpc2Calls.Load(), rpc3Calls.Load(), err)

	require.NoError(t, err,
		"Server errors are transient — hedge recovery should not be cancelled")
	require.NotNil(t, resp)

	jrr, jrrErr := resp.JsonRpcResponse()
	require.NoError(t, jrrErr)
	assert.Contains(t, jrr.GetResultString(), "0x5678")
}

func TestHedgeConsensus_ExecutionReverted_CancelsHedge(t *testing.T) {
	// Execution reverted is deterministic — all upstreams would return the same
	// result. CancelIf SHOULD cancel hedges for terminal errors to avoid wasting
	// resources. This test verifies the fix doesn't break terminal error cancellation.

	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	var rpc1Calls, rpc2Calls, rpc3Calls atomic.Int32

	for i, host := range []string{"rpc1", "rpc2", "rpc3"} {
		counter := []*atomic.Int32{&rpc1Calls, &rpc2Calls, &rpc3Calls}[i]
		endpoint := fmt.Sprintf("http://%s.localhost", host)

		// All upstreams return execution reverted (deterministic)
		gock.New(endpoint).
			Post("").
			Filter(func(r *http.Request) bool {
				return strings.Contains(util.SafeReadBody(r), "eth_call")
			}).
			Persist().
			Reply(200).
			Map(func(r *http.Response) *http.Response { counter.Add(1); return r }).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    3,
					"message": "execution reverted",
					"data":    "0x08c379a0",
				},
			})
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	network := setupTestNetworkWithHedgeAndConsensus(t, ctx,
		3,
		&common.HedgePolicyConfig{
			Delay:    common.NewStaticDuration(200 * time.Millisecond),
			MaxCount: 1,
		},
		&common.ConsensusPolicyConfig{
			MaxParticipants:         3,
			AgreementThreshold:      2,
			DisputeBehavior:         common.ConsensusDisputeBehaviorAcceptMostCommonValidResult,
			LowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult,
			PreferNonEmpty:          &common.TRUE,
			PreferLargerResponses:   &common.TRUE,
		},
		&common.RetryPolicyConfig{
			MaxAttempts: 1,
		},
	)

	requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0x123"},"latest"]}`)
	req := common.NewNormalizedRequest(requestBytes)
	req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})

	start := time.Now()
	_, err := network.Forward(ctx, req)
	elapsed := time.Since(start)

	t.Logf("rpc1=%d rpc2=%d rpc3=%d elapsed=%v err=%v",
		rpc1Calls.Load(), rpc2Calls.Load(), rpc3Calls.Load(), elapsed, err)

	require.Error(t, err, "execution reverted is a terminal error that should propagate")
	assert.True(t,
		common.HasErrorCode(err, common.ErrCodeEndpointExecutionException),
		"should contain execution exception, got: %v", err)

	// Should complete fast — terminal error cancels hedges, no need to wait
	assert.Less(t, elapsed, 400*time.Millisecond,
		"terminal error should cancel hedges promptly")
}

func TestHedgeConsensus_OneUpstreamMissingData_OthersSucceed_StillWorks(t *testing.T) {
	// When only one upstream returns MissingData and others succeed,
	// the consensus should work regardless of CancelIf behavior because
	// enough participants succeed independently.

	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	// rpc1: always MissingData
	gock.New("http://rpc1.localhost").
		Post("").
		Filter(func(r *http.Request) bool {
			return strings.Contains(util.SafeReadBody(r), "eth_getBalance")
		}).
		Persist().
		Reply(200).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      1,
			"error": map[string]interface{}{
				"code":    -32000,
				"message": "header not found",
			},
		})

	// rpc2 and rpc3: always success
	for _, host := range []string{"rpc2", "rpc3"} {
		gock.New(fmt.Sprintf("http://%s.localhost", host)).
			Post("").
			Filter(func(r *http.Request) bool {
				return strings.Contains(util.SafeReadBody(r), "eth_getBalance")
			}).
			Persist().
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  "0xabc",
			})
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	network := setupTestNetworkWithHedgeAndConsensus(t, ctx,
		3,
		&common.HedgePolicyConfig{
			Delay:    common.NewStaticDuration(100 * time.Millisecond),
			MaxCount: 1,
		},
		&common.ConsensusPolicyConfig{
			MaxParticipants:         3,
			AgreementThreshold:      2,
			DisputeBehavior:         common.ConsensusDisputeBehaviorAcceptMostCommonValidResult,
			LowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult,
			PreferNonEmpty:          &common.TRUE,
			PreferLargerResponses:   &common.TRUE,
		},
		&common.RetryPolicyConfig{
			MaxAttempts: 2,
			Delay:       common.Duration(50 * time.Millisecond),
		},
	)

	requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBalance","params":["0x123","latest"]}`)
	req := common.NewNormalizedRequest(requestBytes)
	req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})

	resp, err := network.Forward(ctx, req)

	// 2 of 3 participants succeed independently → consensus should pass
	require.NoError(t, err)
	require.NotNil(t, resp)

	jrr, jrrErr := resp.JsonRpcResponse()
	require.NoError(t, jrrErr)
	assert.Contains(t, jrr.GetResultString(), "0xabc")
}

func TestHedgeConsensus_MissingDataSlotIdlePastCap_RoundEndsEarly(t *testing.T) {
	// Production shape (BSC recent getLogs, 2-of-3): two vendors answer an
	// empty page, the third has no data yet. Its slot waits idle for its
	// hedge timer, and the round used to wait the whole empty cap for it.
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	isLogs := func(r *http.Request) bool {
		return strings.Contains(util.SafeReadBody(r), "eth_getLogs")
	}
	gock.New("http://rpc1.localhost").
		Post("").
		Filter(isLogs).
		Persist().
		Reply(200).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      1,
			"error":   map[string]interface{}{"code": -32000, "message": "header not found"},
		})
	for _, host := range []string{"rpc2", "rpc3"} {
		gock.New(fmt.Sprintf("http://%s.localhost", host)).
			Post("").
			Filter(isLogs).
			Persist().
			Reply(200).
			JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": []interface{}{}})
	}

	const emptyCap = 600 * time.Millisecond
	forward := func(t *testing.T, hedgeDelay time.Duration) time.Duration {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		network := setupTestNetworkWithHedgeAndConsensus(t, ctx,
			3,
			&common.HedgePolicyConfig{
				Delay:    common.NewStaticDuration(hedgeDelay),
				MaxCount: 1,
			},
			&common.ConsensusPolicyConfig{
				MaxParticipants:         3,
				AgreementThreshold:      2,
				DisputeBehavior:         common.ConsensusDisputeBehaviorAcceptMostCommonValidResult,
				LowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult,
				PreferNonEmpty:          &common.TRUE,
				MaxWaitOnResult:         common.NewStaticDuration(emptyCap),
				MaxWaitOnEmpty:          common.NewStaticDuration(emptyCap),
			},
			&common.RetryPolicyConfig{MaxAttempts: 1},
		)
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x11118880","toBlock":"0x11118880"}]}`))
		start := time.Now()
		resp, err := network.Forward(ctx, req)
		elapsed := time.Since(start)
		require.NoError(t, err)
		require.NotNil(t, resp)
		jrr, jrrErr := resp.JsonRpcResponse()
		require.NoError(t, jrrErr)
		assert.Equal(t, "[]", jrr.GetResultString())
		t.Logf("hedge delay %s: round took %s", hedgeDelay, elapsed)
		return elapsed
	}

	t.Run("HedgeAfterCap_EndsBeforeCap", func(t *testing.T) {
		elapsed := forward(t, 5*time.Second)
		assert.Less(t, elapsed, emptyCap/2, "the slot cannot answer before the cap, so the round must not wait for it")
	})
	t.Run("HedgeBeforeCap_WaitsForHedge", func(t *testing.T) {
		const hedgeDelay = 150 * time.Millisecond
		elapsed := forward(t, hedgeDelay)
		assert.GreaterOrEqual(t, elapsed, hedgeDelay, "the slot's hedge can still answer before the cap, so the round must wait for it")
		assert.Less(t, elapsed, emptyCap)
	})
}

func TestHedgeConsensus_LoneEmptyAtCap_WaitsForSecondVote(t *testing.T) {
	// Production shape (BSC recent getLogs, 2-of-3): one vendor has no data
	// yet, one lags and answers an empty page, and the third holds the logs
	// but answers after the empty cap. The cap used to serve the lone empty.
	const (
		emptyCap  = 50 * time.Millisecond
		logsDelay = 300 * time.Millisecond
	)
	logs := map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": []interface{}{
		map[string]interface{}{"address": "0x55d398326f99059ff775485246999027b3197955", "blockNumber": "0x11118880", "logIndex": "0x0"},
	}}
	noData := map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      1,
		"error":   map[string]interface{}{"code": -32000, "message": "header not found"},
	}
	empty := map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": []interface{}{}}
	isLogs := func(r *http.Request) bool {
		return strings.Contains(util.SafeReadBody(r), "eth_getLogs")
	}
	// answers mocks host's getLogs: first, then every later call later.
	answers := func(host string, first, later map[string]interface{}) {
		gock.New("http://" + host + ".localhost").Post("").Filter(isLogs).Times(1).Reply(200).JSON(first)
		gock.New("http://" + host + ".localhost").Post("").Filter(isLogs).Persist().Reply(200).JSON(later)
	}
	forward := func(t *testing.T, hedgeDelay time.Duration, mocks func()) time.Duration {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()
		mocks()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		network := setupTestNetworkWithHedgeAndConsensus(t, ctx,
			3,
			&common.HedgePolicyConfig{
				Delay:    common.NewStaticDuration(hedgeDelay),
				MaxCount: 1,
			},
			&common.ConsensusPolicyConfig{
				MaxParticipants:         3,
				AgreementThreshold:      2,
				DisputeBehavior:         common.ConsensusDisputeBehaviorAcceptMostCommonValidResult,
				LowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult,
				PreferNonEmpty:          &common.TRUE,
				PreferLargerResponses:   &common.FALSE,
				MaxWaitOnResult:         common.NewStaticDuration(emptyCap),
				MaxWaitOnEmpty:          common.NewStaticDuration(emptyCap),
			},
			&common.RetryPolicyConfig{MaxAttempts: 1},
		)
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x11118880","toBlock":"0x11118880"}]}`))
		start := time.Now()
		resp, err := network.Forward(ctx, req)
		elapsed := time.Since(start)
		t.Logf("hedge delay %s: round took %s", hedgeDelay, elapsed)
		require.NoError(t, err)
		require.NotNil(t, resp)
		jrr, jrrErr := resp.JsonRpcResponse()
		require.NoError(t, jrrErr)
		assert.Contains(t, jrr.GetResultString(), "0x55d398326f99059ff775485246999027b3197955",
			"one empty vote must not end the round while another upstream can still answer")
		return elapsed
	}

	t.Run("LateAnswerAfterCap", func(t *testing.T) {
		elapsed := forward(t, 5*time.Second, func() {
			gock.New("http://rpc1.localhost").Post("").Filter(isLogs).Persist().Reply(200).JSON(noData)
			gock.New("http://rpc2.localhost").Post("").Filter(isLogs).Persist().Reply(200).JSON(empty)
			gock.New("http://rpc3.localhost").Post("").Filter(isLogs).Persist().Reply(200).Delay(logsDelay).JSON(logs)
		})
		assert.GreaterOrEqual(t, elapsed, logsDelay)
	})
	t.Run("SlotsIdlePastCap", func(t *testing.T) {
		// Both slots still out lack the data and wait for their hedge past
		// the cap. The idle rule would end the round on the lone empty; the
		// round holds instead, and the hedge, once the vendors catch up,
		// brings the logs.
		const hedgeDelay = 4 * emptyCap
		elapsed := forward(t, hedgeDelay, func() {
			answers("rpc1", noData, logs)
			answers("rpc2", empty, logs)
			answers("rpc3", noData, logs)
		})
		assert.GreaterOrEqual(t, elapsed, hedgeDelay)
	})
}

func TestHedgeConsensus_SlotAnswerIsKeptAsVote(t *testing.T) {
	block := map[string]interface{}{
		"hash":   "0x5c504ed432cb51138bcf09aa5e8a410dd4a1e204ef84bfed1be16dfba1b22060",
		"number": "0x10",
	}
	nullBody := map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": nil}
	blockBody := map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": block}
	nullRoundBody := map[string]interface{}{"jsonrpc": "2.0", "id": 1, "error": map[string]interface{}{
		"code": 12, "message": "requested epoch was a null round (16)", "data": 16,
	}}
	serverErrorBody := map[string]interface{}{"jsonrpc": "2.0", "id": 1, "error": map[string]interface{}{
		"code": -32603, "message": "internal error",
	}}
	nullRoundIsTheAnswer := func(t *testing.T, resp *common.NormalizedResponse, err error) {
		var jre *common.ErrJsonRpcExceptionInternal
		if err != nil {
			require.ErrorAs(t, err, &jre, "the agreed null round must reach the client, got: %v", err)
		} else {
			require.NotNil(t, resp)
			jrr, jrrErr := resp.JsonRpcResponse()
			require.NoError(t, jrrErr)
			require.NotNil(t, jrr.Error, "the agreed null round must reach the client as an error")
			require.ErrorAs(t, jrr.Error, &jre)
		}
		assert.Equal(t, common.JsonRpcErrorNumber(12), jre.NormalizedCode())
	}
	cases := []struct {
		name               string
		internal, external map[string]interface{}
		// seats, when set, is the round's MaxParticipants with no
		// participant rules, and the upstreams take the seats in order.
		seats int
		check func(t *testing.T, resp *common.NormalizedResponse, err error)
	}{
		{
			// Live smokebox shape: two internals return JSON-RPC null for a pruned
			// block; two archives agree on it. Hedge keep() used to reject that null
			// and the recovery leg then returned n/a ErrUpstreamsExhausted, so the
			// empty vote never reached analysis.groups and the empty-outside-retention
			// waiver could not fire.
			name:     "pruned internals answer null",
			internal: nullBody,
			external: blockBody,
			check: func(t *testing.T, resp *common.NormalizedResponse, err error) {
				require.NoError(t, err, "empty internals must remain consensus votes so the empty-outside-retention waiver can fire, got: %v", err)
				require.NotNil(t, resp)
				jrr, jrrErr := resp.JsonRpcResponse()
				require.NoError(t, jrrErr)
				assert.Contains(t, jrr.GetResultString(), `"number":"0x10"`)
			},
		},
		{
			// Every upstream answers that the height holds no block, as a
			// skipped Solana slot does: a permanent missing-data verdict. Each
			// slot's recovery leg found no upstream left, and its
			// ErrUpstreamsExhausted replaced the slot's answer, so the round
			// failed with low participants.
			name:     "every upstream answers a null round",
			internal: nullRoundBody,
			external: nullRoundBody,
			check:    nullRoundIsTheAnswer,
		},
		{
			// A two-seat round: both seats' upstreams answer a null round, and
			// the two upstreams left fail with a server error. Each seat's
			// hedge leg re-asked a failing upstream, and its later server
			// error replaced the seat's null round: the client got the
			// server error, not the null round the round agreed on.
			name:     "two null-round seats whose hedge legs fail",
			internal: nullRoundBody,
			external: serverErrorBody,
			seats:    2,
			check:    nullRoundIsTheAnswer,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			util.ResetGock()
			t.Cleanup(util.ResetGock)
			util.SetupMocksForEvmStatePoller()

			isOldBlock := func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_getBlockByNumber") && strings.Contains(body, `"0x10"`)
			}
			for i, host := range []string{"rpc1", "rpc2", "rpc3", "rpc4"} {
				reply := tc.internal
				if i >= 2 {
					reply = tc.external
				}
				gock.New(fmt.Sprintf("http://%s.localhost", host)).
					Post("").
					Filter(isOldBlock).
					Persist().
					Reply(200).
					JSON(reply)
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			upstreamConfigs := []*common.UpstreamConfig{
				{Type: common.UpstreamTypeEvm, Id: "rpc1", Endpoint: "http://rpc1.localhost", Tags: []string{"type:internal"}, Evm: &common.EvmUpstreamConfig{ChainId: 123}},
				{Type: common.UpstreamTypeEvm, Id: "rpc2", Endpoint: "http://rpc2.localhost", Tags: []string{"type:internal"}, Evm: &common.EvmUpstreamConfig{ChainId: 123}},
				{Type: common.UpstreamTypeEvm, Id: "rpc3", Endpoint: "http://rpc3.localhost", Tags: []string{"type:external"}, Evm: &common.EvmUpstreamConfig{ChainId: 123}},
				{Type: common.UpstreamTypeEvm, Id: "rpc4", Endpoint: "http://rpc4.localhost", Tags: []string{"type:external"}, Evm: &common.EvmUpstreamConfig{ChainId: 123}},
			}
			consensusCfg := &common.ConsensusPolicyConfig{
				MaxParticipants:       4,
				AgreementThreshold:    2,
				DisputeBehavior:       common.ConsensusDisputeBehaviorReturnError,
				PreferNonEmpty:        &common.TRUE,
				PreferLargerResponses: &common.TRUE,
				// The waiver needs every internal's vote, and a wait cap seals a
				// partial bag fail-closed. The default 5 ms result cap arms once one
				// internal and one external answered, so a slot scheduled late on a
				// busy host lost its vote.
				MaxWaitOnResult: common.NewStaticDuration(5 * time.Second),
				MaxWaitOnEmpty:  common.NewStaticDuration(5 * time.Second),
				// Head 0x11118888 (util.SetupMocksForEvmStatePoller): block 16 is far
				// past retention 100, proven from the request, not from an answer.
				RequiredParticipants: []*common.ConsensusRequiredParticipant{
					{Tag: "type:internal", MinParticipants: 2, MinAgreement: 1, WaiveAgreementOnEmptyOutsideRetention: true, RetentionBlocks: 100},
					{Tag: "type:external", MinParticipants: 2, MinAgreement: 1},
				},
			}
			if tc.seats > 0 {
				consensusCfg.MaxParticipants = tc.seats
				consensusCfg.RequiredParticipants = nil
			}
			require.NoError(t, consensusCfg.SetDefaults())

			networkConfig := &common.NetworkConfig{
				Architecture: common.ArchitectureEvm,
				Evm:          &common.EvmNetworkConfig{ChainId: 123},
				Failsafe: []*common.FailsafeConfig{{
					MatchMethod: "*",
					Hedge: &common.HedgePolicyConfig{
						Delay:    common.NewStaticDuration(50 * time.Millisecond),
						MaxCount: 1,
					},
					Retry:     &common.RetryPolicyConfig{MaxAttempts: 1},
					Consensus: consensusCfg,
				}},
			}

			network := setupTestNetwork(t, ctx, upstreamConfigs, networkConfig)
			if tc.seats > 0 {
				network.PinUpstreamOrderForTest("rpc1", "rpc2", "rpc3", "rpc4")
			}
			req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["0x10",false]}`))
			req.SetDirectives(&common.RequestDirectives{RetryEmpty: false})

			resp, err := network.Forward(ctx, req)
			tc.check(t, resp, err)
		})
	}
}

func setupTestNetworkWithHedgeAndConsensus(
	t *testing.T,
	ctx context.Context,
	numUpstreams int,
	hedgeConfig *common.HedgePolicyConfig,
	consensusConfig *common.ConsensusPolicyConfig,
	retryConfig *common.RetryPolicyConfig,
) *Network {
	t.Helper()

	upstreamConfigs := make([]*common.UpstreamConfig, numUpstreams)
	for i := 0; i < numUpstreams; i++ {
		upstreamConfigs[i] = &common.UpstreamConfig{
			Type:     common.UpstreamTypeEvm,
			Id:       fmt.Sprintf("rpc%d", i+1),
			Endpoint: fmt.Sprintf("http://rpc%d.localhost", i+1),
			Evm: &common.EvmUpstreamConfig{
				ChainId: 123,
			},
		}
	}

	if consensusConfig != nil {
		if err := consensusConfig.SetDefaults(); err != nil {
			t.Fatalf("failed to set defaults on consensus config: %v", err)
		}
	}

	networkConfig := &common.NetworkConfig{
		Architecture: common.ArchitectureEvm,
		Evm: &common.EvmNetworkConfig{
			ChainId: 123,
		},
		Failsafe: []*common.FailsafeConfig{{
			MatchMethod: "*",
			Hedge:       hedgeConfig,
			Consensus:   consensusConfig,
			Retry:       retryConfig,
		}},
	}

	return setupTestNetwork(t, ctx, upstreamConfigs, networkConfig)
}
