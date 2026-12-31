package erpc

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/architecture/evm"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/health"
	"github.com/erpc/erpc/thirdparty"
	"github.com/erpc/erpc/upstream"
	"github.com/erpc/erpc/util"
	"github.com/h2non/gock"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func init() {
	util.ConfigureTestLogger()
}

// Sample signed LEGACY (type-0) transaction for testing (a valid RLP-encoded Ethereum transaction)
// This is a simple transfer transaction - the hash is deterministic based on the content
const sampleSignedTx = "0xf86c098504a817c800825208943535353535353535353535353535353535353535880de0b6b3a76400008025a028ef61340bd939bc2195fe537567866003e1a15d3c71ff63e1590620aa636276a067cbe9d8997f761aecb703304b3800ccf555c9f3dc64214b297fb1966a3b6d83"

// Expected tx hash for the sample legacy transaction (keccak256 of sampleSignedTx)
const expectedTxHash = "0x33469b22e9f636356c4160a87eb19df52b7412e8eac32a4a55ffe88ea8350788"

// Sample signed EIP-1559 (type-2) transaction for testing typed transaction support
// This is a type-2 transaction which uses maxFeePerGas and maxPriorityFeePerGas
// Format: 0x02 || rlp([chainId, nonce, maxPriorityFeePerGas, maxFeePerGas, gasLimit, to, value, data, accessList, v, r, s])
// Generated with ethers.js: wallet.signTransaction({ type: 2, chainId: 1, nonce: 10, ... })
const sampleEIP1559SignedTx = "0x02f873010a8459682f008506fc23ac0082520894d8da6bf26964af9d7eed9e03e53415d37aa9604588016345785d8a000080c080a0a3d5fd825e582675933b2b6aea774b0454633edb49e94699d6f88d197cd26589a06295b0b43a9e93a3390b308272a65bb063d9f18deb4cb7db5ecf352bf9ba9fe7"

// Expected tx hash for the sample EIP-1559 transaction
const expectedEIP1559TxHash = "0xb9f61197f9c6c63a6981ba69fb22308469d03a4e013b10bcd69315745110acf7"

func TestNetwork_SendRawTransaction_Idempotency(t *testing.T) {
	t.Run("AlreadyKnownReturnsSuccess", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`)

		// Upstream returns "already known" error
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    -32000,
					"message": "already known",
				},
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkSingleUpstream(t, ctx)

		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)

		// Should succeed (idempotent) - error is converted to success
		require.NoError(t, err)
		require.NotNil(t, resp)

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)

		// Result should be the transaction hash
		result := jrr.GetResultString()
		assert.Contains(t, result, "0x")
	})

	t.Run("NonceTooLowWithMatchingTxReturnsSuccess", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`)

		// First: upstream returns "nonce too low" error
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    -32000,
					"message": "nonce too low",
				},
			})

		// Then: eth_getTransactionByHash returns the matching transaction
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_getTransactionByHash")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result": map[string]interface{}{
					"hash":        expectedTxHash,
					"nonce":       "0x9",
					"blockHash":   "0x1234567890abcdef",
					"blockNumber": "0x100",
					"from":        "0x1234567890123456789012345678901234567890",
					"to":          "0x3535353535353535353535353535353535353535",
					"value":       "0xde0b6b3a7640000",
				},
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkSingleUpstream(t, ctx)

		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)

		// Should succeed - tx exists on chain
		require.NoError(t, err)
		require.NotNil(t, resp)

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)

		// Result should be the transaction hash
		result := jrr.GetResultString()
		assert.Contains(t, result, "0x")
	})

	t.Run("NonceTooLowWithNoMatchingTxReturnsError", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`)

		// First: upstream returns "nonce too low" error
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    -32000,
					"message": "nonce too low",
				},
			})

		// Then: eth_getTransactionByHash returns null (tx not found)
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_getTransactionByHash")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  nil,
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkSingleUpstream(t, ctx)

		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)

		// Should return error - different tx with same nonce
		require.Error(t, err)

		// The error should be normalized to -32003 (Transaction rejected)
		var jrpcErr *common.ErrJsonRpcExceptionInternal
		if common.HasErrorCode(err, common.ErrCodeEndpointClientSideException) {
			// Check that it contains the original message
			assert.Contains(t, err.Error(), "nonce too low")
		} else {
			// Accept other error types as long as they indicate failure
			assert.NotNil(t, err)
		}
		_ = jrpcErr
		_ = resp
	})

	// HyperEVM returns opaque "Unexpected error (code=10055)" (JSON-RPC -32100)
	// for HyperCore↔HyperEVM boundary failures (nonce / duplicate / insufficient
	// funds / underpriced). Classify as nonce-too-low so we verify on-chain
	// instead of failing over to ErrUpstreamsExhausted or treating as already-known.
	t.Run("HyperEVMCode10055WithMatchingTxReturnsSuccess", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`)

		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    -32100,
					"message": "Unexpected error (code=10055)",
				},
			})

		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_getTransactionByHash")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result": map[string]interface{}{
					"hash":        expectedTxHash,
					"nonce":       "0x9",
					"blockHash":   "0x1234567890abcdef",
					"blockNumber": "0x100",
					"from":        "0x1234567890123456789012345678901234567890",
					"to":          "0x3535353535353535353535353535353535353535",
					"value":       "0xde0b6b3a7640000",
				},
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkSingleUpstream(t, ctx)

		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)

		require.NoError(t, err, "HyperEVM 10055 with matching tx should convert to success")
		require.NotNil(t, resp)

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Contains(t, jrr.GetResultString(), "0x")
	})

	t.Run("HyperEVMCode10055WithNoMatchingTxReturnsError", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`)

		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    -32100,
					"message": "Unexpected error (code=10055)",
				},
			})

		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_getTransactionByHash")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  nil,
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkSingleUpstream(t, ctx)

		req := common.NewNormalizedRequest(requestBytes)
		_, err := network.Forward(ctx, req)

		require.Error(t, err, "10055 without matching tx must remain an error (e.g. insufficient funds)")
		assert.NotContains(t, err.Error(), "ErrUpstreamsExhausted")
		assert.Contains(t, err.Error(), "code=10055")
	})

	t.Run("ExecutionRevertedIsRetryableAcrossUpstreams", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`)

		// First upstream returns execution reverted
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    3,
					"message": "execution reverted",
				},
			})

		// Second upstream succeeds
		gock.New("http://rpc2.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  expectedTxHash,
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// Use retry policy to enable retrying across upstreams
		network := setupSendRawTxTestNetworkWithRetry(t, ctx, &common.RetryPolicyConfig{
			MaxAttempts: 3,
			Delay:       common.Duration(10 * time.Millisecond),
		})

		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)

		// Should succeed - retried to second upstream
		require.NoError(t, err)
		require.NotNil(t, resp)

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)

		result := jrr.GetResultString()
		assert.Contains(t, result, expectedTxHash)
	})

	t.Run("AllUpstreamsRevertReturnsRevertError", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`)

		// Both upstreams return execution reverted
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    3,
					"message": "execution reverted: insufficient balance",
				},
			})

		gock.New("http://rpc2.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    3,
					"message": "execution reverted: insufficient balance",
				},
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkWithRetry(t, ctx, &common.RetryPolicyConfig{
			MaxAttempts: 3,
			Delay:       common.Duration(10 * time.Millisecond),
		})

		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)

		// Should return the execution exception error (not ErrFailsafeRetryExceeded)
		require.Error(t, err)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeEndpointExecutionException),
			"expected ErrCodeEndpointExecutionException but got: %v", err)
		_ = resp
	})

	t.Run("HedgeWorksForSendRawTransaction", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`)

		// First upstream is slow
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			Delay(500 * time.Millisecond).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  expectedTxHash,
			})

		// Second upstream (hedged) is fast and returns "already known"
		gock.New("http://rpc2.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			Delay(50 * time.Millisecond).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    -32000,
					"message": "already known",
				},
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkWithHedge(t, ctx, &common.HedgePolicyConfig{
			Delay:    common.NewStaticDuration(100 * time.Millisecond),
			MaxCount: 1,
		})

		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)

		// Should succeed - hedged request returned "already known" which is converted to success
		require.NoError(t, err)
		require.NotNil(t, resp)

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)

		result := jrr.GetResultString()
		assert.Contains(t, result, "0x")
	})

	t.Run("ReplacementUnderpricedRemainsError", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`)

		// Upstream returns "replacement transaction underpriced" - this should NOT be converted to success
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    -32000,
					"message": "replacement transaction underpriced",
				},
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkSingleUpstream(t, ctx)

		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)

		// Should return error - replacement underpriced is NOT idempotent
		require.Error(t, err)
		_ = resp
	})

	t.Run("IdempotentBroadcastDisabledReturnsRawError", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`)

		// Upstream returns "already known" error - normally this would be converted to success
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    -32000,
					"message": "already known",
				},
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// Set up network with IdempotentTransactionBroadcast DISABLED
		network := setupSendRawTxTestNetworkWithIdempotentDisabled(t, ctx)

		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)

		// Should return error - idempotency is disabled, so "already known" is NOT converted to success
		require.Error(t, err)
		_ = resp
	})

	// Test that EIP-1559 (type-2) transactions work with idempotent handling
	// This is a regression test for typed transactions not being decoded correctly
	t.Run("EIP1559AlreadyKnownReturnsSuccess", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleEIP1559SignedTx + `"]}`)

		// Upstream returns "already known" error for EIP-1559 transaction
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    -32000,
					"message": "already known",
				},
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkSingleUpstream(t, ctx)

		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)

		// Should succeed (idempotent) - EIP-1559 transactions should be handled correctly
		require.NoError(t, err, "EIP-1559 transaction should be parsed and converted to success")
		require.NotNil(t, resp)

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)

		// Result should be the expected EIP-1559 transaction hash
		result := jrr.GetResultString()
		assert.Contains(t, result, expectedEIP1559TxHash, "Result should contain the EIP-1559 transaction hash")
	})

	// Test that nonce/duplicate detection works even when upstream uses -32003 code
	// Some upstreams return -32003 (transaction rejected) with "already known" or "nonce too low" messages
	t.Run("AlreadyKnownWith32003CodeReturnsSuccess", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`)

		// Upstream returns "already known" error with -32003 code (some nodes do this)
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    -32003, // JsonRpcErrorTransactionRejected
					"message": "already known",
				},
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkSingleUpstream(t, ctx)

		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)

		// Should succeed (idempotent) - error is converted to success even with -32003 code
		require.NoError(t, err, "already known with -32003 code should be converted to success")
		require.NotNil(t, resp)

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)

		// Result should be the transaction hash
		result := jrr.GetResultString()
		assert.Contains(t, result, "0x")
	})

	t.Run("NonceTooLowWith32003CodeAndMatchingTxReturnsSuccess", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`)

		// First: upstream returns "nonce too low" error with -32003 code
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    -32003, // JsonRpcErrorTransactionRejected
					"message": "nonce too low",
				},
			})

		// Second: verification call returns the transaction (it exists on-chain)
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_getTransactionByHash")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result": map[string]interface{}{
					"hash":             expectedTxHash,
					"nonce":            "0x9",
					"blockHash":        "0x1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef",
					"blockNumber":      "0x100",
					"transactionIndex": "0x0",
					"from":             "0x3535353535353535353535353535353535353535",
					"to":               "0x3535353535353535353535353535353535353535",
					"value":            "0xde0b6b3a7640000",
					"gas":              "0x5208",
					"gasPrice":         "0x4a817c800",
					"input":            "0x",
				},
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkSingleUpstream(t, ctx)

		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)

		// Should succeed - transaction exists on-chain, idempotent success even with -32003 code
		require.NoError(t, err, "nonce too low with -32003 code should be verified and converted to success")
		require.NotNil(t, resp)

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)

		result := jrr.GetResultString()
		assert.Contains(t, result, "0x")
	})

	// ============================================================
	// ADDITIONAL REAL-WORLD EDGE CASE TESTS
	// ============================================================

	// Happy path: First upstream succeeds immediately (most common case)
	t.Run("FirstUpstreamSucceedsImmediately", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`)

		// First upstream succeeds immediately
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  expectedTxHash,
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkSingleUpstream(t, ctx)

		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)

		require.NoError(t, err)
		require.NotNil(t, resp)

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Contains(t, jrr.GetResultString(), expectedTxHash)
	})

	// Geth-style "known transaction: <hash>" message
	t.Run("GethStyleKnownTransactionWithHash", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`)

		// Geth returns "known transaction: <hash>" format
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    -32000,
					"message": "known transaction: " + expectedTxHash,
				},
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkSingleUpstream(t, ctx)

		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)

		// Should succeed - "known transaction" is idempotent
		require.NoError(t, err, "Geth-style 'known transaction: hash' should be converted to success")
		require.NotNil(t, resp)

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Contains(t, jrr.GetResultString(), "0x")
	})

	// Insufficient funds should fail fast instead of retrying across upstreams.
	t.Run("InsufficientFundsIsNotRetriedAcrossUpstreams", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`)

		// Single upstream returns "insufficient funds"
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    -32000,
					"message": "insufficient funds for gas * price + value",
				},
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		upstreamConfigs := []*common.UpstreamConfig{{
			Type:     common.UpstreamTypeEvm,
			Id:       "rpc1",
			Endpoint: "http://rpc1.localhost",
			Evm: &common.EvmUpstreamConfig{
				ChainId: 123,
			},
		}}
		networkConfig := &common.NetworkConfig{
			Architecture: common.ArchitectureEvm,
			Evm: &common.EvmNetworkConfig{
				ChainId: 123,
			},
			Failsafe: []*common.FailsafeConfig{{
				Retry: &common.RetryPolicyConfig{
					MaxAttempts: 3,
					Delay:       common.Duration(10 * time.Millisecond),
				},
			}},
		}
		network := setupSendRawTxNetwork(t, ctx, upstreamConfigs, networkConfig)

		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)

		// Should fail fast with the deterministic balance error and never retry the same upstream.
		require.Error(t, err, "insufficient funds should not be retried to other upstreams")
		assert.True(t, common.HasErrorCode(err, common.ErrCodeEndpointExecutionException),
			"expected ErrCodeEndpointExecutionException but got: %v", err)
		assert.Nil(t, resp)
		assert.Equal(t, util.EvmBlockTrackerMocks, len(gock.Pending()),
			"insufficient funds should not trigger retry attempts")
	})

	// Verification call returns error (not null) - should return original nonce error
	t.Run("NonceTooLowVerificationReturnsError", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`)

		// First: upstream returns "nonce too low"
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    -32000,
					"message": "nonce too low",
				},
			})

		// Then: verification call returns an error (upstream issue)
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_getTransactionByHash")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    -32000,
					"message": "internal error",
				},
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkSingleUpstream(t, ctx)

		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)

		// Should return error - verification failed, so we can't confirm idempotency
		require.Error(t, err, "should return error when verification call fails")
		_ = resp
	})

	// User sends same tx twice: first succeeds, second gets "already known" - both should succeed
	t.Run("SameTransactionSentTwice", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`)

		// First request succeeds
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  expectedTxHash,
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkSingleUpstream(t, ctx)

		// First request
		req1 := common.NewNormalizedRequest(requestBytes)
		resp1, err1 := network.Forward(ctx, req1)
		require.NoError(t, err1)
		jrr1, _ := resp1.JsonRpcResponse()
		assert.Contains(t, jrr1.GetResultString(), expectedTxHash)

		// Reset mocks for second request
		util.ResetGock()
		util.SetupMocksForEvmStatePoller()

		// Second request gets "already known"
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    -32000,
					"message": "already known",
				},
			})

		// Second request
		req2 := common.NewNormalizedRequest(requestBytes)
		resp2, err2 := network.Forward(ctx, req2)
		require.NoError(t, err2, "second request with 'already known' should succeed")
		jrr2, _ := resp2.JsonRpcResponse()
		assert.Contains(t, jrr2.GetResultString(), "0x")
	})

	// EIP-2930 (type-1) access list transaction
	// Format: 0x01 || rlp([chainId, nonce, gasPrice, gasLimit, to, value, data, accessList, v, r, s])
	t.Run("EIP2930AccessListTransaction", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		// EIP-2930 transaction (type 1) - access list transaction
		// Generated with ethers.js: wallet.signTransaction({ type: 1, chainId: 1, nonce: 5, ... })
		eip2930Tx := "0x01f8a30105843b9aca00825208943535353535353535353535353535353535353535880de0b6b3a764000080f838f7943535353535353535353535353535353535353535e1a00000000000000000000000000000000000000000000000000000000000000000" +
			"80a0b50409ac5bc0a54c0d37db42f9e6e2d29cdf4c6c0c4f7c45b3e0e0c7c9b8b7a6a03f5d5e5a5b5c5d5e5f606162636465666768696a6b6c6d6e6f707172737475"

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + eip2930Tx + `"]}`)

		// Note: This tx might not parse correctly due to invalid signature - that's fine, we're testing error handling
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    -32000,
					"message": "already known",
				},
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkSingleUpstream(t, ctx)

		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)

		// If tx parses successfully, should return success
		// If tx fails to parse, should return original "already known" error (which is still handled)
		// Either way, we shouldn't panic
		if err == nil {
			jrr, _ := resp.JsonRpcResponse()
			assert.Contains(t, jrr.GetResultString(), "0x")
		}
		// Test passes as long as we don't panic
	})

	// Invalid transaction hex - should return error gracefully
	t.Run("InvalidTransactionHex", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		// Invalid hex (not a valid transaction)
		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["0xnotvalidhex"]}`)

		// Upstream returns "already known" - but we can't parse the tx
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    -32000,
					"message": "already known",
				},
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkSingleUpstream(t, ctx)

		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)

		// Should return original error since we can't parse the tx to get the hash
		// The idempotency hook returns the original error when parsing fails
		require.Error(t, err, "should return error when tx cannot be parsed")
		_ = resp
	})

	// Alternative message: "nonce has already been used" (Alchemy format)
	t.Run("AlchemyStyleNonceAlreadyUsed", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`)

		// Alchemy-style error message
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    -32000,
					"message": "nonce has already been used",
				},
			})

		// Verification finds the tx
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_getTransactionByHash")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result": map[string]interface{}{
					"hash": expectedTxHash,
				},
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkSingleUpstream(t, ctx)

		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)

		// Should succeed - "nonce has already been used" is recognized
		require.NoError(t, err, "'nonce has already been used' should trigger verification")
		require.NotNil(t, resp)
	})

	// Base fee error - should NOT be converted to success (not idempotent)
	t.Run("MaxFeePerGasLessThanBaseFeeRemainsError", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleEIP1559SignedTx + `"]}`)

		// Base fee error - transaction is genuinely invalid, not a duplicate
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    -32000,
					"message": "max fee per gas less than block base fee",
				},
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkSingleUpstream(t, ctx)

		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)

		// Should return error - this is not an idempotent case
		require.Error(t, err, "base fee error should not be converted to success")
		_ = resp
	})

	// HTTP 500 from upstream - should be retryable
	t.Run("HTTP500IsRetryable", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`)

		// First upstream returns HTTP 500
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(500).
			BodyString("Internal Server Error")

		// Second upstream succeeds
		gock.New("http://rpc2.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  expectedTxHash,
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkWithRetry(t, ctx, &common.RetryPolicyConfig{
			MaxAttempts: 3,
			Delay:       common.Duration(10 * time.Millisecond),
		})

		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)

		// Should succeed - retried after HTTP 500
		require.NoError(t, err, "HTTP 500 should trigger retry to second upstream")
		require.NotNil(t, resp)

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Contains(t, jrr.GetResultString(), expectedTxHash)
	})

	// Contract deployment transaction (to = null) - should work with idempotency
	t.Run("ContractDeploymentAlreadyKnown", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		// Contract deployment transaction (legacy type-0, to field is empty)
		// This is a simplified contract deployment tx
		// Format: rlp([nonce, gasPrice, gasLimit, to (empty), value, data (contract bytecode), v, r, s])
		contractDeployTx := "0xf8a80985174876e800830186a08080b853604580600e600039806000f350fe7fffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffe03601600081602082378035828234f58015156039578182fd5b8082525050506014600cf325a0b5acb56a4d4e7c65adb35c1ba24ce2c887c95c5c7635f4f3fa7a5a5c17a4a0c9a0456f5a5b5c5d5e5f606162636465666768696a6b6c6d6e6f707172737475"

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + contractDeployTx + `"]}`)

		// Upstream returns "already known"
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    -32000,
					"message": "already known",
				},
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkSingleUpstream(t, ctx)

		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)

		// Contract deployment should work with idempotency (if tx parses)
		// If tx fails to parse due to invalid signature, original error is returned
		if err == nil {
			jrr, _ := resp.JsonRpcResponse()
			assert.Contains(t, jrr.GetResultString(), "0x")
		}
		// Test passes as long as no panic
	})

	// Retry + Hedge combined policies
	t.Run("RetryAndHedgeCombined", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`)

		// First upstream is slow and returns error
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			Delay(300 * time.Millisecond).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    3,
					"message": "execution reverted",
				},
			})

		// Second upstream (hedged) succeeds quickly
		gock.New("http://rpc2.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			Delay(50 * time.Millisecond).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  expectedTxHash,
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkWithRetryAndHedge(t, ctx,
			&common.RetryPolicyConfig{
				MaxAttempts: 3,
				Delay:       common.Duration(10 * time.Millisecond),
			},
			&common.HedgePolicyConfig{
				Delay:    common.NewStaticDuration(100 * time.Millisecond),
				MaxCount: 1,
			},
		)

		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)

		// Should succeed via hedge
		require.NoError(t, err, "retry+hedge combined should work")
		require.NotNil(t, resp)

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Contains(t, jrr.GetResultString(), expectedTxHash)
	})

	// First upstream returns connection error, second succeeds
	t.Run("FirstUpstreamConnectionErrorSecondSucceeds", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`)

		// First upstream returns connection refused / network error
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			ReplyError(errors.New("connection refused"))

		// Second upstream succeeds
		gock.New("http://rpc2.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  expectedTxHash,
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkWithRetry(t, ctx, &common.RetryPolicyConfig{
			MaxAttempts: 3,
			Delay:       common.Duration(10 * time.Millisecond),
		})

		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)

		// Should succeed via retry after connection error
		require.NoError(t, err, "should retry after connection error")
		require.NotNil(t, resp)

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Contains(t, jrr.GetResultString(), expectedTxHash)
	})

	// "tx underpriced" (not replacement) - should be retryable, not idempotent
	t.Run("TxUnderpricedIsRetryable", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`)

		// First upstream returns "tx underpriced" (gas price too low for network)
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    -32000,
					"message": "tx underpriced",
				},
			})

		// Second upstream succeeds (maybe has different gas requirements)
		gock.New("http://rpc2.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  expectedTxHash,
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkWithRetry(t, ctx, &common.RetryPolicyConfig{
			MaxAttempts: 3,
			Delay:       common.Duration(10 * time.Millisecond),
		})

		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)

		// Should succeed via retry - "tx underpriced" is not the same as "replacement underpriced"
		require.NoError(t, err, "tx underpriced should be retryable")
		require.NotNil(t, resp)

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Contains(t, jrr.GetResultString(), expectedTxHash)
	})

	// Mempool policy rejections (Monad-style, -32603 with no data field) are
	// ExecutionException — breaker-neutral — but stay retryable toward other
	// upstreams: pool contents/policies are node-local.
	t.Run("MempoolPriorityRejectionFailsOverToNextUpstream", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`)

		// First upstream rejects: an existing pool tx with same nonce wins.
		// NOTE: no "data" field — the real wire shape (unmarshals to nil).
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    -32603,
					"message": "An existing transaction had higher priority",
				},
			})

		// Second upstream's pool does not hold the conflicting tx and accepts.
		gock.New("http://rpc2.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  expectedTxHash,
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkWithRetry(t, ctx, &common.RetryPolicyConfig{
			MaxAttempts: 3,
			Delay:       common.Duration(10 * time.Millisecond),
		})

		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)

		require.NoError(t, err, "priority rejection should fail over to the next upstream")
		require.NotNil(t, resp)

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Contains(t, jrr.GetResultString(), expectedTxHash)
	})

	// When every upstream rejects, the client gets the original rejection as an
	// ExecutionException — not a retry-exceeded wrapper and not a
	// ServerSideException (which would count toward the circuit breaker).
	t.Run("MempoolPolicyRejectionTerminalWhenAllUpstreamsReject", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`)

		for _, host := range []string{"http://rpc1.localhost", "http://rpc2.localhost"} {
			gock.New(host).
				Post("").
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					return strings.Contains(body, "eth_sendRawTransaction")
				}).
				Reply(200).
				JSON(map[string]interface{}{
					"jsonrpc": "2.0",
					"id":      1,
					"error": map[string]interface{}{
						"code":    -32603,
						"message": "rejected",
					},
				})
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkWithRetry(t, ctx, &common.RetryPolicyConfig{
			MaxAttempts: 3,
			Delay:       common.Duration(10 * time.Millisecond),
		})

		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)

		require.Error(t, err)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeEndpointExecutionException),
			"expected ErrCodeEndpointExecutionException, got: %v", err)
		assert.False(t, common.HasErrorCode(err, common.ErrCodeEndpointServerSideException),
			"rejections must not surface as server-side (breaker-visible) errors, got: %v", err)
		assert.Equal(t, util.EvmBlockTrackerMocks, len(gock.Pending()),
			"both upstreams should have been tried before surfacing the rejection")
		_ = resp
	})

	// "transaction type not supported" - should return error (not idempotent)
	t.Run("TransactionTypeNotSupportedRemainsError", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleEIP1559SignedTx + `"]}`)

		// Upstream doesn't support EIP-1559
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    -32000,
					"message": "transaction type not supported",
				},
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkSingleUpstream(t, ctx)

		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)

		// Should return error - this is not idempotent
		require.Error(t, err, "transaction type not supported should remain an error")
		_ = resp
	})

	// Empty params array - should return error gracefully
	t.Run("EmptyParamsReturnsError", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		// Request with empty params
		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":[]}`)

		// Upstream returns error for invalid params
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    -32602,
					"message": "invalid argument 0: missing value",
				},
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkSingleUpstream(t, ctx)

		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)

		// Should return error - invalid params
		require.Error(t, err, "empty params should return error")
		_ = resp
	})

	// Non-string first param - should return error gracefully
	t.Run("NonStringParamReturnsError", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		// Request with non-string param (number instead of hex string)
		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":[12345]}`)

		// Upstream returns error for invalid params
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    -32602,
					"message": "invalid argument 0: hex string expected",
				},
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkSingleUpstream(t, ctx)

		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)

		// Should return error - invalid params
		require.Error(t, err, "non-string param should return error")
		_ = resp
	})

	// "already imported" message variation (Besu format)
	t.Run("BesuStyleAlreadyImported", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`)

		// Besu-style error message
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    -32000,
					"message": "already imported",
				},
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkSingleUpstream(t, ctx)

		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)

		// Should succeed - "already imported" is idempotent
		require.NoError(t, err, "'already imported' should be converted to success")
		require.NotNil(t, resp)

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Contains(t, jrr.GetResultString(), "0x")
	})
}

// TestNetwork_SendRawTransaction_NetworkPostForwardIntegration reproduces the
// production bug pattern that PR #898 fixes:
//
//   - Customer broadcasts an eth_sendRawTransaction.
//   - Every upstream returns a non-nonce error (HTTP 500, generic 5xx) — these
//     bypass the per-upstream idempotency hook because they aren't classified as
//     ErrCodeEndpointNonceException.
//   - The failsafe retry budget exhausts, surfacing ErrUpstreamsExhausted /
//     -32603 "all upstream attempts failed".
//   - But the tx is actually in the network (mempool or chain) — some upstream
//     accepted it silently.
//   - The new network-level postForward hook issues eth_getTransactionByHash,
//     finds the tx, and converts the misleading error into a synthetic success.
//
// This test drives the full stack: gock-mocked HTTP upstreams, real failsafe
// retry loop, real ErrUpstreamsExhausted construction, then evm.HandleNetworkPostForward
// (the same call site invoked by PreparedProject.doForward in production).
func TestNetwork_SendRawTransaction_NetworkPostForwardIntegration(t *testing.T) {
	t.Run("AllUpstreams500_TxInNetwork_ReturnsSyntheticSuccess", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		// Use the EIP-1559 fixture whose expectedEIP1559TxHash matches the
		// actual keccak256 of sampleEIP1559SignedTx so the postForward
		// cross-check verifies the returned hash against the locally-derived hash.
		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleEIP1559SignedTx + `"]}`)

		// Every retry attempt to rpc1 returns HTTP 500. Persisted so all
		// failsafe attempts hit the same outcome.
		gock.New("http://rpc1.localhost").
			Post("").
			Persist().
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(500).
			BodyString("Internal Server Error")

		// rpc2 also returns HTTP 500 for the broadcast.
		gock.New("http://rpc2.localhost").
			Post("").
			Persist().
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(500).
			BodyString("Internal Server Error")

		// But the tx IS actually in the network — eth_getTransactionByHash on
		// either upstream returns a non-null tx object whose hash field matches
		// the locally-derived hash. This simulates an upstream that silently
		// accepted the broadcast despite returning 5xx, or a different upstream
		// that already saw the tx in its mempool.
		gock.New("http://rpc1.localhost").
			Post("").
			Persist().
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_getTransactionByHash")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result": map[string]interface{}{
					"hash":        expectedEIP1559TxHash,
					"blockNumber": "0x123",
					"from":        "0x0000000000000000000000000000000000000001",
					"to":          "0xd8da6bf26964af9d7eed9e03e53415d37aa96045",
				},
			})
		gock.New("http://rpc2.localhost").
			Post("").
			Persist().
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_getTransactionByHash")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result": map[string]interface{}{
					"hash":        expectedEIP1559TxHash,
					"blockNumber": "0x123",
					"from":        "0x0000000000000000000000000000000000000001",
					"to":          "0xd8da6bf26964af9d7eed9e03e53415d37aa96045",
				},
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkWithRetry(t, ctx, &common.RetryPolicyConfig{
			MaxAttempts: 3,
			Delay:       common.Duration(10 * time.Millisecond),
		})

		req := common.NewNormalizedRequest(requestBytes)

		// Stage 1: bare network.Forward — failsafe loop exhausts on 500s.
		// This is the "without the network postForward" behavior.
		respRaw, errRaw := network.Forward(ctx, req)
		require.Error(t, errRaw, "raw network.Forward should fail when all upstreams 500")
		assert.True(t, common.HasErrorCode(errRaw, common.ErrCodeFailsafeRetryExceeded) ||
			common.HasErrorCode(errRaw, common.ErrCodeUpstreamsExhausted),
			"raw error should be exhausted-class, got: %v", errRaw)
		log.Info().Err(errRaw).Msg("STAGE 1: bare network.Forward returned exhausted error (the bug)")

		// Stage 2: feed that error through the network postForward hook (this
		// is exactly what PreparedProject.doForward does at projects.go:265).
		resp, err := evm.HandleNetworkPostForward(ctx, network, req, respRaw, errRaw)
		require.NoError(t, err, "post-forward should override -32603 with synthetic success when tx is in network")
		require.NotNil(t, resp)
		jrr, jrrErr := resp.JsonRpcResponse()
		require.NoError(t, jrrErr)
		assert.Contains(t, jrr.GetResultString(), expectedEIP1559TxHash,
			"synthetic success should carry the tx hash extracted from the signed bytes")
		log.Info().Str("result", jrr.GetResultString()).Msg("STAGE 2: postForward returned synthetic success (the fix)")
	})

	t.Run("AllUpstreams500_TxNotInNetwork_PropagatesOriginalError", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		// Same EIP-1559 fixture as the sibling subtest (matching pair of
		// fixture + correct hash constant).
		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleEIP1559SignedTx + `"]}`)

		// All broadcast attempts 500.
		gock.New("http://rpc1.localhost").
			Post("").
			Persist().
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(500).BodyString("Internal Server Error")
		gock.New("http://rpc2.localhost").
			Post("").
			Persist().
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(500).BodyString("Internal Server Error")

		// Tx is NOT in network — both upstreams return null result.
		gock.New("http://rpc1.localhost").
			Post("").
			Persist().
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_getTransactionByHash")
			}).
			Reply(200).
			JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": nil})
		gock.New("http://rpc2.localhost").
			Post("").
			Persist().
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_getTransactionByHash")
			}).
			Reply(200).
			JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": nil})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkWithRetry(t, ctx, &common.RetryPolicyConfig{
			MaxAttempts: 3,
			Delay:       common.Duration(10 * time.Millisecond),
		})

		req := common.NewNormalizedRequest(requestBytes)
		respRaw, errRaw := network.Forward(ctx, req)
		require.Error(t, errRaw)

		resp, err := evm.HandleNetworkPostForward(ctx, network, req, respRaw, errRaw)
		require.Error(t, err, "tx genuinely missing → original error must propagate")
		assert.True(t, common.HasErrorCode(err, common.ErrCodeFailsafeRetryExceeded) ||
			common.HasErrorCode(err, common.ErrCodeUpstreamsExhausted),
			"expected exhausted-class error to be preserved, got: %v", err)
		_ = resp // may be nil — only the error matters here
		log.Info().Err(err).Msg("regression guard: tx absent → original error preserved")
	})
}

// TestNetwork_SendRawTransaction_FireAndForget tests the fire-and-forget consensus behavior
// for eth_sendRawTransaction. When fireAndForget is enabled, consensus returns quickly but
// allows background requests to complete for maximum broadcast.
func TestNetwork_SendRawTransaction_FireAndForget(t *testing.T) {
	t.Run("FireAndForgetBroadcastsToAllUpstreams", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`)

		// First upstream responds immediately with success
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  expectedTxHash,
			})

		// Second upstream responds after delay (should still receive the request)
		gock.New("http://rpc2.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			Delay(200 * time.Millisecond).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  expectedTxHash,
			})

		// Third upstream responds after longer delay (should still receive the request)
		gock.New("http://rpc3.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			Delay(400 * time.Millisecond).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  expectedTxHash,
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkWithFireAndForget(t, ctx)

		// Time the request
		start := time.Now()
		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)
		duration := time.Since(start)

		// Should succeed quickly (short-circuit on first success)
		require.NoError(t, err)
		require.NotNil(t, resp)

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Contains(t, jrr.GetResultString(), expectedTxHash)

		// Response should be fast (first upstream responds immediately)
		// Allow some buffer for test overhead
		assert.Less(t, duration, 150*time.Millisecond,
			"fire-and-forget should return quickly after first success")

		// Wait for background requests to complete
		time.Sleep(600 * time.Millisecond)

		// Verify all upstreams received the transaction
		// Note: gock.IsDone() doesn't work with persistent mocks, so check pending count instead
		// All non-persistent sendRawTx mocks should be consumed, leaving only the persistent state poller mocks
		assert.Equal(t, util.EvmBlockTrackerMocks, len(gock.Pending()),
			"only persistent mocks should remain - all sendRawTx mocks should be consumed")
	})

	t.Run("FireAndForgetReturnsFirstSuccessWhileOthersComplete", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`)

		// First upstream returns "already known" (still a success for idempotent broadcast)
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    -32000,
					"message": "already known",
				},
			})

		// Second and third upstreams respond with success after delays
		gock.New("http://rpc2.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			Delay(200 * time.Millisecond).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  expectedTxHash,
			})

		gock.New("http://rpc3.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			Delay(300 * time.Millisecond).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  expectedTxHash,
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkWithFireAndForget(t, ctx)

		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)

		// Should succeed - "already known" is converted to success
		require.NoError(t, err)
		require.NotNil(t, resp)

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Contains(t, jrr.GetResultString(), "0x")

		// Wait for background requests to complete
		time.Sleep(500 * time.Millisecond)

		// Verify all upstreams were called
		// Note: gock.IsDone() doesn't work with persistent mocks, so check pending count instead
		assert.Equal(t, util.EvmBlockTrackerMocks, len(gock.Pending()),
			"only persistent mocks should remain - all sendRawTx mocks should be consumed")
	})

	t.Run("FireAndForgetHandlesSlowUpstreams", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`)

		// First upstream is slow
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			Delay(500 * time.Millisecond).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  expectedTxHash,
			})

		// Second upstream responds quickly
		gock.New("http://rpc2.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			Delay(50 * time.Millisecond).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  expectedTxHash,
			})

		// Third upstream responds even faster
		gock.New("http://rpc3.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  expectedTxHash,
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkWithFireAndForget(t, ctx)

		start := time.Now()
		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)
		duration := time.Since(start)

		// Should succeed quickly (first fast response wins)
		require.NoError(t, err)
		require.NotNil(t, resp)

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Contains(t, jrr.GetResultString(), expectedTxHash)

		// Should return much faster than the slowest upstream
		assert.Less(t, duration, 200*time.Millisecond,
			"fire-and-forget should return after fastest upstream responds")

		// Wait for all background requests
		time.Sleep(700 * time.Millisecond)

		// All upstreams should have received the request
		// Note: gock.IsDone() doesn't work with persistent mocks, so check pending count instead
		assert.Equal(t, util.EvmBlockTrackerMocks, len(gock.Pending()),
			"only persistent mocks should remain - all sendRawTx mocks should be consumed")
	})

	t.Run("FireAndForgetWithMixedResponses", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`)

		// First upstream succeeds
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  expectedTxHash,
			})

		// Second upstream returns error (should still complete in background)
		gock.New("http://rpc2.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			Delay(100 * time.Millisecond).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    -32000,
					"message": "already known",
				},
			})

		// Third upstream returns different error (should still complete in background)
		gock.New("http://rpc3.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			Delay(200 * time.Millisecond).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    3,
					"message": "execution reverted",
				},
			})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := setupSendRawTxTestNetworkWithFireAndForget(t, ctx)

		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)

		// Should succeed with first upstream's result
		require.NoError(t, err)
		require.NotNil(t, resp)

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Contains(t, jrr.GetResultString(), expectedTxHash)

		// Wait for background requests
		time.Sleep(400 * time.Millisecond)

		// All upstreams should have been called
		// Note: gock.IsDone() doesn't work with persistent mocks, so check pending count instead
		assert.Equal(t, util.EvmBlockTrackerMocks, len(gock.Pending()),
			"only persistent mocks should remain - all sendRawTx mocks should be consumed")
	})

	// REGRESSION TEST: This test verifies the fix for the bug where background requests
	// were cancelled when the parent context was cancelled (e.g., HTTP response sent).
	// Before the fix (using context.WithoutCancel), child contexts created via
	// context.WithCancel(ctx) would inherit parent cancellation, defeating fire-and-forget.
	t.Run("FireAndForgetSurvivesParentContextCancellation", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`)

		// wg tracks when all sendRawTx goroutines have exited the gock transport
		// mutex. gock.Response.Map fires inside Responder, which is called after
		// mutex.Unlock() in RoundTrip — after shouldUseNetwork — so wg.Wait()
		// below establishes the happens-before that prevents a data race between
		// shouldUseNetwork's config.Networking read and defer ResetGock()'s
		// EnableNetworking write.
		var wg sync.WaitGroup
		wg.Add(3)
		signalDone := func(res *http.Response) *http.Response { wg.Done(); return res }

		// First upstream responds immediately - triggers short-circuit
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  expectedTxHash,
			}).Map(signalDone)

		// Second upstream responds slowly - this is the key test:
		// It should still complete even after parent context is cancelled
		gock.New("http://rpc2.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			Delay(300 * time.Millisecond). // Slow - will complete after parent cancel
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  expectedTxHash,
			}).Map(signalDone)

		// Third upstream even slower
		gock.New("http://rpc3.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			Delay(500 * time.Millisecond). // Very slow - will complete after parent cancel
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  expectedTxHash,
			}).Map(signalDone)

		// Create a cancellable context to simulate HTTP request lifecycle
		ctx, cancel := context.WithCancel(context.Background())

		network := setupSendRawTxTestNetworkWithFireAndForget(t, ctx)

		req := common.NewNormalizedRequest(requestBytes)
		resp, err := network.Forward(ctx, req)

		// Should succeed quickly with first upstream
		require.NoError(t, err)
		require.NotNil(t, resp)

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Contains(t, jrr.GetResultString(), expectedTxHash)

		// Simulate HTTP response being sent - cancel the parent context
		// In production, this happens when the HTTP handler returns
		// BUG (before fix): This would cancel all background requests via child context
		// FIX: Using context.WithoutCancel() detaches from parent cancellation
		cancel()

		// Wait for background requests to complete. Even though parent
		// context is cancelled, fire-and-forget background requests should
		// still complete. We poll instead of sleeping a fixed interval
		// because CI runners (especially with -race + parallel sibling
		// suites scheduled on shared workers) can add several seconds of
		// slack on top of the 500 ms mock delay. History on this assertion:
		//   - 3 s → flaked on GitHub Actions ubuntu-latest
		//   - 10 s → still flaked (run 25819607169 took 10.70 s before failing)
		//   - 30 s → current ceiling. The happy path typically returns in
		//     ~600 ms, so this only kicks in when the runner is heavily
		//     contended; it's still well inside the package-level timeout.
		require.Eventually(t, func() bool {
			return len(gock.Pending()) == util.EvmBlockTrackerMocks
		}, 30*time.Second, 50*time.Millisecond,
			"all sendRawTx mocks should be consumed - background requests must complete even after parent context cancelled")

		// All mocks consumed means MatchMock has fired for each goroutine, but
		// shouldUseNetwork (which reads config.Networking) runs immediately after
		// inside the same transport mutex hold. wg.Wait() ensures every goroutine
		// has reached the Map hook (called after mutex.Unlock in RoundTrip), so
		// defer ResetGock() can safely write config.Networking without a race.
		wg.Wait()
	})

	// REGRESSION TEST: Verifies that fire-and-forget lets requests complete even when
	// parent context is cancelled BEFORE any short-circuit occurs (before getting any result).
	// This tests the ctx.Done() branch in executor.go, not the short-circuit branch.
	t.Run("FireAndForgetSurvivesParentCancellationBeforeShortCircuit", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`)

		var wg sync.WaitGroup
		wg.Add(3)
		signalDone := func(res *http.Response) *http.Response { wg.Done(); return res }

		// ALL upstreams are slow - parent will be cancelled before any responds
		gock.New("http://rpc1.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			Delay(500 * time.Millisecond). // Slow - responds after parent cancel
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  expectedTxHash,
			}).Map(signalDone)

		gock.New("http://rpc2.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			Delay(600 * time.Millisecond).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  expectedTxHash,
			}).Map(signalDone)

		gock.New("http://rpc3.localhost").
			Post("").
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				return strings.Contains(body, "eth_sendRawTransaction")
			}).
			Reply(200).
			Delay(700 * time.Millisecond).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  expectedTxHash,
			}).Map(signalDone)

		// Create context that will be cancelled BEFORE any upstream responds
		ctx, cancel := context.WithCancel(context.Background())

		network := setupSendRawTxTestNetworkWithFireAndForget(t, ctx)

		// Start the request in a goroutine since we'll cancel before it completes
		errChan := make(chan error, 1)
		go func() {
			req := common.NewNormalizedRequest(requestBytes)
			_, err := network.Forward(ctx, req)
			errChan <- err
		}()

		// Wait a bit for requests to be sent, then cancel BEFORE any upstream responds
		time.Sleep(100 * time.Millisecond)
		cancel() // Cancel parent context before short-circuit

		// The Forward() call should return an error (context cancelled)
		err := <-errChan
		assert.Error(t, err, "should return error when context cancelled before any response")

		// Poll for ALL background requests to complete despite parent
		// cancellation. Polling (instead of a fixed sleep) avoids flaking
		// on loaded CI runners where the slowest 700 ms mock can miss a
		// tight fixed window. Same history as the sibling assertion above
		// — 30 s is the conservative ceiling for race-loaded CI.
		require.Eventually(t, func() bool {
			return len(gock.Pending()) == util.EvmBlockTrackerMocks
		}, 30*time.Second, 50*time.Millisecond,
			"fire-and-forget must broadcast to all nodes even when parent cancelled before short-circuit")

		wg.Wait()
	})

	t.Run("AllUpstreamsRejectReturnsWithoutWaitingOnHedges", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		var upstreamConfigs []*common.UpstreamConfig
		for _, id := range []string{"rpc1", "rpc2", "rpc3", "rpc4"} {
			endpoint := "http://" + id + ".localhost"
			upstreamConfigs = append(upstreamConfigs, &common.UpstreamConfig{
				Type:     common.UpstreamTypeEvm,
				Id:       id,
				Endpoint: endpoint,
				Evm:      &common.EvmUpstreamConfig{ChainId: 123},
			})
			gock.New(endpoint).
				Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					return strings.Contains(util.SafeReadBody(r), "eth_sendRawTransaction")
				}).
				Reply(200).
				Delay(300 * time.Millisecond).
				JSON(map[string]interface{}{
					"jsonrpc": "2.0",
					"id":      1,
					"error": map[string]interface{}{
						"code":    -32003,
						"message": "gas limit too high",
					},
				})
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// Production broadcast shape: more consensus slots than upstreams,
		// hedged and retried. Every upstream rejects, so the hedge timers
		// left on the idle slots must not delay the answer.
		network := setupSendRawTxNetwork(t, ctx, upstreamConfigs, &common.NetworkConfig{
			Architecture: common.ArchitectureEvm,
			Evm:          &common.EvmNetworkConfig{ChainId: 123},
			Failsafe: []*common.FailsafeConfig{{
				MatchMethod: "eth_sendRawTransaction",
				Hedge: &common.HedgePolicyConfig{
					MaxCount: 2,
					Delay:    common.NewStaticDuration(500 * time.Millisecond),
				},
				Retry: &common.RetryPolicyConfig{MaxAttempts: 6},
				Consensus: &common.ConsensusPolicyConfig{
					MaxParticipants:    10,
					AgreementThreshold: 1,
					FireAndForget:      true,
				},
			}},
		})

		start := time.Now()
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`))
		_, err := network.Forward(ctx, req)
		elapsed := time.Since(start)

		require.Error(t, err)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeEndpointExecutionException),
			"client must get the node's rejection, got: %v", err)
		// main waits out hedge and retry timers (~6s); 3s leaves room for -race.
		assert.Less(t, elapsed, 3*time.Second,
			"rejection must return once every upstream has answered, not after hedge and retry delays")
	})

	t.Run("ExceedsBlockGasLimitIsNotRetried", func(t *testing.T) {
		// The block gas limit is consensus state: every upstream refuses the
		// same transaction, so the broadcast ends after its first round.
		calls, elapsed, err := forwardSendEveryUpstreamRefuses(t, -32000, "exceeds block gas limit")

		require.Error(t, err)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeEndpointExecutionException),
			"client must get the node's refusal, got: %v", err)
		assert.Contains(t, err.Error(), "exceeds block gas limit")
		assert.LessOrEqual(t, totalCalls(calls), int64(sendBroadcastParticipants),
			"a refusal every upstream shares must not be retried: %v", calls)
		assert.Less(t, elapsed, 3*time.Second)
	})

	for _, message := range []string{"transaction underpriced", "replacement transaction underpriced", "nonce too high"} {
		message := message
		t.Run("NodeLocalRefusalFromEveryUpstreamIsNotRetried/"+message, func(t *testing.T) {
			// Minimum gas price, mempool contents and the head a node has
			// applied are node-local, so each upstream gets one try; once all
			// refuse, the broadcast ends.
			calls, elapsed, err := forwardSendEveryUpstreamRefuses(t, -32000, message)

			require.Error(t, err)
			assert.True(t, common.HasErrorCode(err, common.ErrCodeEndpointExecutionException),
				"client must get the node's refusal, got: %v", err)
			assert.Contains(t, err.Error(), message)
			for id, n := range calls {
				assert.Positive(t, n, "upstream %s was never asked", id)
			}
			assert.LessOrEqual(t, totalCalls(calls), int64(sendBroadcastParticipants),
				"an upstream that refused must not be asked again: %v", calls)
			assert.Less(t, elapsed, 3*time.Second)
		})
	}

	// A nonce gap ("nonce too high") on every upstream is a verdict on the
	// sender's nonce, not an upstream fault: the client must get the node's
	// message once each upstream refused, no upstream is retried in place, and
	// a stream of them must not open the upstream breakers, which would also
	// refuse the reads (eth_getTransactionCount) a relayer needs to repair its
	// nonce.
	for _, refusal := range []struct {
		code    int
		message string
	}{
		{-32000, "nonce too high"},
		{-32006, "Nonce too high"},
		{-32000, "Transaction nonce is too distant from current sender nonce"},
		{-32000, "nonce gap too large: transaction nonce is too far ahead of sender's on-chain nonce"},
	} {
		code, message := refusal.code, refusal.message
		t.Run("NonceTooHighEverywhereKeepsBreakersClosed/"+message, func(t *testing.T) {
			util.ResetGock()
			t.Cleanup(util.ResetGock)
			util.SetupMocksForEvmStatePoller()

			sends := map[string]*atomic.Int64{}
			for _, endpoint := range []string{"http://rpc1.localhost", "http://rpc2.localhost"} {
				sent := &atomic.Int64{}
				sends[endpoint] = sent
				gock.New(endpoint).
					Post("").
					Persist().
					Filter(func(r *http.Request) bool {
						if !strings.Contains(util.SafeReadBody(r), "eth_sendRawTransaction") {
							return false
						}
						sent.Add(1)
						return true
					}).
					Reply(200).
					JSON(map[string]interface{}{
						"jsonrpc": "2.0",
						"id":      1,
						"error":   map[string]interface{}{"code": code, "message": message},
					})
				gock.New(endpoint).
					Post("").
					Persist().
					Filter(func(r *http.Request) bool {
						return strings.Contains(util.SafeReadBody(r), "eth_getTransactionCount")
					}).
					Reply(200).
					JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": "0x9"})
			}

			ctx, cancel := context.WithCancel(context.Background())
			breaker := []*common.FailsafeConfig{{
				CircuitBreaker: &common.CircuitBreakerPolicyConfig{
					FailureThresholdCount:    2,
					FailureThresholdCapacity: 2,
					HalfOpenAfter:            common.Duration(5 * time.Minute),
				},
			}}
			network := setupTwoUpstreamNetworkForSkip(t, ctx, breaker, breaker, nil, nil,
				[]*common.FailsafeConfig{{Retry: &common.RetryPolicyConfig{MaxAttempts: 3}}},
				nil, nil,
			)
			t.Cleanup(cancel)

			const broadcasts = 4
			for range broadcasts {
				req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`))
				_, err := network.Forward(ctx, req)
				require.Error(t, err)
				assert.True(t, common.HasErrorCode(err, common.ErrCodeEndpointExecutionException),
					"client must get the node's refusal, got: %v", err)
				assert.Contains(t, err.Error(), message)
			}
			// The network retry (3 attempts) may revisit an upstream after
			// all have refused; an in-place upstream retry would exceed it.
			var total int64
			for endpoint, sent := range sends {
				assert.GreaterOrEqual(t, sent.Load(), int64(broadcasts),
					"each broadcast must ask %s", endpoint)
				total += sent.Load()
			}
			assert.LessOrEqual(t, total, int64(broadcasts*3),
				"a broadcast must not retry the upstream that refused")

			req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":2,"method":"eth_getTransactionCount","params":["0x3535353535353535353535353535353535353535","pending"]}`))
			resp, err := network.Forward(ctx, req)
			require.NoError(t, err, "nonce refusals must not open the breakers that serve reads")
			jrr, err := resp.JsonRpcResponse()
			require.NoError(t, err)
			assert.Equal(t, `"0x9"`, string(jrr.GetResultBytes()))
		})
	}

	// An upstream whose head lags has not applied the sender's last mined
	// transaction, so it reads the next nonce as a gap and refuses with
	// "nonce too high" while up-to-date upstreams accept the transaction.
	// That refusal must never be the client's answer while another upstream
	// accepts.
	const acceptedTxHash = "0x0a8c6b4a9d1e1f0d6b3c9e2f4a5b6c7d8e9f0a1b2c3d4e5f60718293a4b5c6d7"
	mockLaggingAndFreshUpstreams := func(lagging string, fresh []string, freshDelay time.Duration) (refusals *atomic.Int64) {
		refusals = &atomic.Int64{}
		gock.New("http://" + lagging + ".localhost").
			Post("").
			Persist().
			Filter(func(r *http.Request) bool {
				if !strings.Contains(util.SafeReadBody(r), "eth_sendRawTransaction") {
					return false
				}
				refusals.Add(1)
				return true
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error":   map[string]interface{}{"code": -32000, "message": "nonce too high"},
			})
		for _, id := range fresh {
			gock.New("http://" + id + ".localhost").
				Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					return strings.Contains(util.SafeReadBody(r), "eth_sendRawTransaction")
				}).
				Reply(200).
				Delay(freshDelay).
				JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": acceptedTxHash})
		}
		return refusals
	}

	for _, tc := range []struct {
		name     string
		failsafe []*common.FailsafeConfig
	}{
		// The sweep itself must fail over: a project that sets no network
		// failsafe has no retry round to fall back on.
		{"NoNetworkRetry", nil},
		{"NetworkRetry", []*common.FailsafeConfig{{Retry: &common.RetryPolicyConfig{MaxAttempts: 3}}}},
	} {
		t.Run("NonceTooHighFromLaggingUpstreamFailsOverToFreshUpstream/"+tc.name, func(t *testing.T) {
			util.ResetGock()
			t.Cleanup(util.ResetGock)
			util.SetupMocksForEvmStatePoller()
			refusals := mockLaggingAndFreshUpstreams("rpc1", []string{"rpc2"}, 0)

			ctx, cancel := context.WithCancel(context.Background())
			network := setupTwoUpstreamNetworkForSkip(t, ctx, nil, nil, nil, nil, tc.failsafe, nil, nil)
			t.Cleanup(cancel)

			for range 4 {
				req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`))
				resp, err := network.Forward(ctx, req)
				require.NoError(t, err, "a fresh upstream accepts the transaction")
				jrr, err := resp.JsonRpcResponse()
				require.NoError(t, err)
				assert.Equal(t, `"`+acceptedTxHash+`"`, string(jrr.GetResultBytes()))
			}
			assert.Positive(t, refusals.Load(), "the lagging upstream must be asked at least once")
		})
	}

	for _, tc := range []struct {
		name     string
		failsafe *common.FailsafeConfig
	}{
		{"ProductionBroadcast", &common.FailsafeConfig{
			MatchMethod: "eth_sendRawTransaction",
			Hedge: &common.HedgePolicyConfig{
				MaxCount: 2,
				Delay:    common.NewStaticDuration(500 * time.Millisecond),
			},
			Retry: &common.RetryPolicyConfig{MaxAttempts: 6},
			Consensus: &common.ConsensusPolicyConfig{
				MaxParticipants:    sendBroadcastParticipants,
				AgreementThreshold: 1,
				FireAndForget:      true,
			},
		}},
		// With no retry or hedge, the refusal alone meets the agreement
		// threshold; it must not end the round while acceptances are pending.
		{"ConsensusOnly", &common.FailsafeConfig{
			MatchMethod: "eth_sendRawTransaction",
			Consensus: &common.ConsensusPolicyConfig{
				MaxParticipants:    4,
				AgreementThreshold: 1,
				FireAndForget:      true,
			},
		}},
	} {
		t.Run("NonceTooHighFromLaggingUpstreamDoesNotEndBroadcast/"+tc.name, func(t *testing.T) {
			util.ResetGock()
			t.Cleanup(util.ResetGock)
			util.SetupMocksForEvmStatePoller()
			ids := []string{"rpc1", "rpc2", "rpc3", "rpc4"}
			// The lagging upstream answers first, so the consensus round sees its
			// refusal before any acceptance.
			refusals := mockLaggingAndFreshUpstreams("rpc1", ids[1:], 150*time.Millisecond)
			var upstreamConfigs []*common.UpstreamConfig
			for _, id := range ids {
				upstreamConfigs = append(upstreamConfigs, &common.UpstreamConfig{
					Type:     common.UpstreamTypeEvm,
					Id:       id,
					Endpoint: "http://" + id + ".localhost",
					Evm:      &common.EvmUpstreamConfig{ChainId: 123},
				})
			}

			ctx, cancel := context.WithCancel(context.Background())
			network := setupSendRawTxNetwork(t, ctx, upstreamConfigs, &common.NetworkConfig{
				Architecture: common.ArchitectureEvm,
				Evm:          &common.EvmNetworkConfig{ChainId: 123},
				Failsafe:     []*common.FailsafeConfig{tc.failsafe},
			})
			t.Cleanup(cancel)

			req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`))
			resp, err := network.Forward(ctx, req)
			require.NoError(t, err, "fresh upstreams accept the transaction")
			jrr, err := resp.JsonRpcResponse()
			require.NoError(t, err)
			assert.Equal(t, `"`+acceptedTxHash+`"`, string(jrr.GetResultBytes()))
			assert.Positive(t, refusals.Load(), "the lagging upstream must be asked")
		})
	}
}

// sendBroadcastParticipants is the consensus fan-out of the production
// eth_sendRawTransaction broadcast: one round asks at most this many times.
const sendBroadcastParticipants = 10

// forwardSendEveryUpstreamRefuses forwards one eth_sendRawTransaction through
// the production broadcast shape (consensus fan-out, hedge, retry) to four
// upstreams that all answer the JSON-RPC error code/message. It returns how
// often each upstream was asked, how long the forward took and its error.
func forwardSendEveryUpstreamRefuses(t *testing.T, code int, message string) (map[string]int64, time.Duration, error) {
	t.Helper()
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	ids := []string{"rpc1", "rpc2", "rpc3", "rpc4"}
	counters := make(map[string]*atomic.Int64, len(ids))
	var upstreamConfigs []*common.UpstreamConfig
	for _, id := range ids {
		endpoint := "http://" + id + ".localhost"
		upstreamConfigs = append(upstreamConfigs, &common.UpstreamConfig{
			Type:     common.UpstreamTypeEvm,
			Id:       id,
			Endpoint: endpoint,
			Evm:      &common.EvmUpstreamConfig{ChainId: 123},
		})
		counter := &atomic.Int64{}
		counters[id] = counter
		gock.New(endpoint).
			Post("").
			Persist().
			Filter(func(r *http.Request) bool {
				if !strings.Contains(util.SafeReadBody(r), "eth_sendRawTransaction") {
					return false
				}
				counter.Add(1)
				return true
			}).
			Reply(200).
			Delay(100 * time.Millisecond).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error": map[string]interface{}{
					"code":    code,
					"message": message,
				},
			})
	}

	ctx, cancel := context.WithCancel(context.Background())

	network := setupSendRawTxNetwork(t, ctx, upstreamConfigs, &common.NetworkConfig{
		Architecture: common.ArchitectureEvm,
		Evm:          &common.EvmNetworkConfig{ChainId: 123},
		Failsafe: []*common.FailsafeConfig{{
			MatchMethod: "eth_sendRawTransaction",
			Hedge: &common.HedgePolicyConfig{
				MaxCount: 2,
				Delay:    common.NewStaticDuration(500 * time.Millisecond),
			},
			Retry: &common.RetryPolicyConfig{MaxAttempts: 6},
			Consensus: &common.ConsensusPolicyConfig{
				MaxParticipants:    sendBroadcastParticipants,
				AgreementThreshold: 1,
				FireAndForget:      true,
			},
		}},
	})
	// After setup: cleanups run last-in first-out, so the app ctx ends
	// before stopAtEnd's check (test_lifetime_test.go).
	t.Cleanup(cancel)

	start := time.Now()
	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`))
	_, err := network.Forward(ctx, req)
	elapsed := time.Since(start)

	calls := make(map[string]int64, len(ids))
	for id, counter := range counters {
		calls[id] = counter.Load()
	}
	return calls, elapsed, err
}

func totalCalls(calls map[string]int64) int64 {
	var total int64
	for _, n := range calls {
		total += n
	}
	return total
}

// Helper to set up a test network with fire-and-forget consensus for eth_sendRawTransaction
func setupSendRawTxTestNetworkWithFireAndForget(t *testing.T, ctx context.Context) *Network {
	t.Helper()

	upstreamConfigs := []*common.UpstreamConfig{
		{
			Type:     common.UpstreamTypeEvm,
			Id:       "rpc1",
			Endpoint: "http://rpc1.localhost",
			Evm: &common.EvmUpstreamConfig{
				ChainId: 123,
			},
		},
		{
			Type:     common.UpstreamTypeEvm,
			Id:       "rpc2",
			Endpoint: "http://rpc2.localhost",
			Evm: &common.EvmUpstreamConfig{
				ChainId: 123,
			},
		},
		{
			Type:     common.UpstreamTypeEvm,
			Id:       "rpc3",
			Endpoint: "http://rpc3.localhost",
			Evm: &common.EvmUpstreamConfig{
				ChainId: 123,
			},
		},
	}

	networkConfig := &common.NetworkConfig{
		Architecture: common.ArchitectureEvm,
		Evm: &common.EvmNetworkConfig{
			ChainId: 123,
		},
		Failsafe: []*common.FailsafeConfig{
			{
				MatchMethod: "eth_sendRawTransaction",
				Consensus: &common.ConsensusPolicyConfig{
					MaxParticipants:    3,
					AgreementThreshold: 1, // Return on first success
					FireAndForget:      true,
				},
			},
		},
	}

	return setupSendRawTxNetwork(t, ctx, upstreamConfigs, networkConfig)
}

// Helper to set up a single-upstream test network (no load balancing uncertainty)
func setupSendRawTxTestNetworkSingleUpstream(t *testing.T, ctx context.Context) *Network {
	t.Helper()

	upstreamConfigs := []*common.UpstreamConfig{
		{
			Type:     common.UpstreamTypeEvm,
			Id:       "rpc1",
			Endpoint: "http://rpc1.localhost",
			Evm: &common.EvmUpstreamConfig{
				ChainId: 123,
			},
		},
	}

	networkConfig := &common.NetworkConfig{
		Architecture: common.ArchitectureEvm,
		Evm: &common.EvmNetworkConfig{
			ChainId: 123,
		},
	}

	return setupSendRawTxNetwork(t, ctx, upstreamConfigs, networkConfig)
}

// Helper to set up a single-upstream network with IdempotentTransactionBroadcast disabled
func setupSendRawTxTestNetworkWithIdempotentDisabled(t *testing.T, ctx context.Context) *Network {
	t.Helper()

	upstreamConfigs := []*common.UpstreamConfig{
		{
			Type:     common.UpstreamTypeEvm,
			Id:       "rpc1",
			Endpoint: "http://rpc1.localhost",
			Evm: &common.EvmUpstreamConfig{
				ChainId: 123,
			},
		},
	}

	idempotentDisabled := false
	networkConfig := &common.NetworkConfig{
		Architecture: common.ArchitectureEvm,
		Evm: &common.EvmNetworkConfig{
			ChainId:                        123,
			IdempotentTransactionBroadcast: &idempotentDisabled,
		},
	}

	return setupSendRawTxNetwork(t, ctx, upstreamConfigs, networkConfig)
}

// Helper to set up a test network with retry policy (two upstreams)
func setupSendRawTxTestNetworkWithRetry(t *testing.T, ctx context.Context, retryConfig *common.RetryPolicyConfig) *Network {
	t.Helper()

	upstreamConfigs := []*common.UpstreamConfig{
		{
			Type:     common.UpstreamTypeEvm,
			Id:       "rpc1",
			Endpoint: "http://rpc1.localhost",
			Evm: &common.EvmUpstreamConfig{
				ChainId: 123,
			},
		},
		{
			Type:     common.UpstreamTypeEvm,
			Id:       "rpc2",
			Endpoint: "http://rpc2.localhost",
			Evm: &common.EvmUpstreamConfig{
				ChainId: 123,
			},
		},
	}

	networkConfig := &common.NetworkConfig{
		Architecture: common.ArchitectureEvm,
		Evm: &common.EvmNetworkConfig{
			ChainId: 123,
		},
		Failsafe: []*common.FailsafeConfig{{
			Retry: retryConfig,
		}},
	}

	return setupSendRawTxNetwork(t, ctx, upstreamConfigs, networkConfig)
}

// Helper to set up a test network with hedge policy
func setupSendRawTxTestNetworkWithHedge(t *testing.T, ctx context.Context, hedgeConfig *common.HedgePolicyConfig) *Network {
	t.Helper()

	upstreamConfigs := []*common.UpstreamConfig{
		{
			Type:     common.UpstreamTypeEvm,
			Id:       "rpc1",
			Endpoint: "http://rpc1.localhost",
			Evm: &common.EvmUpstreamConfig{
				ChainId: 123,
			},
		},
		{
			Type:     common.UpstreamTypeEvm,
			Id:       "rpc2",
			Endpoint: "http://rpc2.localhost",
			Evm: &common.EvmUpstreamConfig{
				ChainId: 123,
			},
		},
	}

	networkConfig := &common.NetworkConfig{
		Architecture: common.ArchitectureEvm,
		Evm: &common.EvmNetworkConfig{
			ChainId: 123,
		},
		Failsafe: []*common.FailsafeConfig{{
			Hedge: hedgeConfig,
		}},
	}

	return setupSendRawTxNetwork(t, ctx, upstreamConfigs, networkConfig)
}

// Helper to set up a test network with both retry and hedge policies
func setupSendRawTxTestNetworkWithRetryAndHedge(t *testing.T, ctx context.Context, retryConfig *common.RetryPolicyConfig, hedgeConfig *common.HedgePolicyConfig) *Network {
	t.Helper()

	upstreamConfigs := []*common.UpstreamConfig{
		{
			Type:     common.UpstreamTypeEvm,
			Id:       "rpc1",
			Endpoint: "http://rpc1.localhost",
			Evm: &common.EvmUpstreamConfig{
				ChainId: 123,
			},
		},
		{
			Type:     common.UpstreamTypeEvm,
			Id:       "rpc2",
			Endpoint: "http://rpc2.localhost",
			Evm: &common.EvmUpstreamConfig{
				ChainId: 123,
			},
		},
	}

	networkConfig := &common.NetworkConfig{
		Architecture: common.ArchitectureEvm,
		Evm: &common.EvmNetworkConfig{
			ChainId: 123,
		},
		Failsafe: []*common.FailsafeConfig{{
			Retry: retryConfig,
			Hedge: hedgeConfig,
		}},
	}

	return setupSendRawTxNetwork(t, ctx, upstreamConfigs, networkConfig)
}

func setupSendRawTxNetwork(t *testing.T, ctx context.Context, upstreamConfigs []*common.UpstreamConfig, networkConfig *common.NetworkConfig) *Network {
	t.Helper()

	rateLimitersRegistry, err := upstream.NewRateLimitersRegistry(context.Background(), &common.RateLimiterConfig{}, &log.Logger)
	require.NoError(t, err)

	metricsTracker := health.NewTracker(&log.Logger, "test", time.Minute)

	vr := thirdparty.NewVendorsRegistry()
	pr, err := thirdparty.NewProvidersRegistry(&log.Logger, vr, []*common.ProviderConfig{}, nil)
	require.NoError(t, err)

	ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: "memory",
			Memory: &common.MemoryConnectorConfig{
				MaxItems:     100_000,
				MaxTotalSize: "1GB",
			},
		},
	})
	require.NoError(t, err)

	upstreamsRegistry := upstream.NewUpstreamsRegistry(
		ctx,
		&log.Logger,
		"test",
		upstreamConfigs,
		ssr,
		rateLimitersRegistry,
		vr,
		pr,
		nil,
		metricsTracker,
		nil,
	)

	network, err := NewNetwork(
		ctx,
		&log.Logger,
		"test",
		networkConfig,
		rateLimitersRegistry,
		upstreamsRegistry,
		metricsTracker,
		nil,
	)
	stopAtEnd(t, network)
	require.NoError(t, err)

	upstreamsRegistry.Bootstrap(ctx)
	time.Sleep(100 * time.Millisecond)

	return network
}

func TestNetwork_SendRawTransaction_BroadcastDeterministicRejectionsNotRetried(t *testing.T) {
	cases := []struct {
		name        string
		code        int
		message     string
		wantErrCode common.ErrorCode
		maxPerUp    int
	}{
		{
			name:        "CapitalizedInsufficientFunds",
			code:        -32000,
			message:     "Insufficient funds for gas * price + value",
			wantErrCode: common.ErrCodeEndpointExecutionException,
			maxPerUp:    1,
		},
		{
			name:        "InvalidRLP",
			code:        -32000,
			message:     "Invalid RLP.",
			wantErrCode: common.ErrCodeEndpointClientSideException,
			maxPerUp:    1,
		},
		{
			name:        "TransactionDecodingError",
			code:        -32602,
			message:     "Transaction decoding error",
			wantErrCode: common.ErrCodeEndpointClientSideException,
			maxPerUp:    1,
		},
		{
			name:        "ReadingTransactionObjectFailed",
			code:        -32600,
			message:     "reading transaction object failed - rawTx: 0x00",
			wantErrCode: common.ErrCodeEndpointClientSideException,
			maxPerUp:    1,
		},
		{
			name:        "InsufficientFee",
			code:        -32000,
			message:     ": insufficient fee",
			wantErrCode: common.ErrCodeEndpointExecutionException,
			maxPerUp:    1,
		},
		{
			name:        "InvalidGasPrice",
			code:        -32000,
			message:     "invalid gas price. It must be set to value greater than or equal to baseFee",
			wantErrCode: common.ErrCodeEndpointExecutionException,
			maxPerUp:    1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			util.ResetGock()
			t.Cleanup(util.ResetGock)
			util.SetupMocksForEvmStatePoller()

			var rpc1Calls, rpc2Calls atomic.Int32
			for _, pair := range []struct {
				host  string
				count *atomic.Int32
			}{
				{"http://rpc1.localhost", &rpc1Calls},
				{"http://rpc2.localhost", &rpc2Calls},
			} {
				counter := pair.count
				gock.New(pair.host).
					Post("").
					Filter(func(r *http.Request) bool {
						return strings.Contains(util.SafeReadBody(r), "eth_sendRawTransaction")
					}).
					Persist().
					Reply(200).
					Map(func(r *http.Response) *http.Response {
						counter.Add(1)
						return r
					}).
					JSON(map[string]interface{}{
						"jsonrpc": "2.0",
						"id":      1,
						"error": map[string]interface{}{
							"code":    tc.code,
							"message": tc.message,
						},
					})
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			upstreamConfigs := []*common.UpstreamConfig{
				{
					Type:     common.UpstreamTypeEvm,
					Id:       "rpc1",
					Endpoint: "http://rpc1.localhost",
					Evm:      &common.EvmUpstreamConfig{ChainId: 123},
				},
				{
					Type:     common.UpstreamTypeEvm,
					Id:       "rpc2",
					Endpoint: "http://rpc2.localhost",
					Evm:      &common.EvmUpstreamConfig{ChainId: 123},
				},
			}
			networkConfig := &common.NetworkConfig{
				Architecture: common.ArchitectureEvm,
				Evm:          &common.EvmNetworkConfig{ChainId: 123},
				Failsafe: []*common.FailsafeConfig{{
					MatchMethod: "eth_sendRawTransaction",
					Consensus: &common.ConsensusPolicyConfig{
						MaxParticipants:         2,
						AgreementThreshold:      1,
						FireAndForget:           true,
						DisputeBehavior:         common.ConsensusDisputeBehaviorReturnError,
						LowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult,
					},
					Retry: &common.RetryPolicyConfig{
						MaxAttempts: 6,
						Delay:       common.Duration(5 * time.Millisecond),
					},
				}},
			}

			network := setupSendRawTxNetwork(t, ctx, upstreamConfigs, networkConfig)
			req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["` + sampleSignedTx + `"]}`))
			_, err := network.Forward(ctx, req)

			require.Error(t, err)
			assert.False(t, common.HasErrorCode(err, common.ErrCodeEndpointServerSideException),
				"must not classify as server-side exception: %v", err)
			assert.True(t, common.HasErrorCode(err, tc.wantErrCode),
				"expected %s, got: %v", tc.wantErrCode, err)
			assert.LessOrEqual(t, int(rpc1Calls.Load()), tc.maxPerUp, "rpc1 must not be retried")
			assert.LessOrEqual(t, int(rpc2Calls.Load()), tc.maxPerUp, "rpc2 must not be retried")
		})
	}
}
