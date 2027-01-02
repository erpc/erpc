package evm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
)

// TestExtractJsonRpcError_RequestTooLargeNormalization verifies that
// provider-specific "eth_getLogs too large" error messages are normalized to
// ErrEndpointRequestTooLarge so that network-level getLogsSplitOnError can
// split the request and retry across upstreams.
func TestExtractJsonRpcError_RequestTooLargeNormalization(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		message string
	}{
		{
			name:    "existing: specify less number of address",
			message: "please specify less number of address in the getLogs query",
		},
		{
			name:    "alchemy/drpc: exceed max addresses or topics per search position",
			message: "exceed max addresses or topics per search position",
		},
		{
			name:    "infura: filters limit",
			message: "This query contains 5006 filters. The current limit is 5000.",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := &http.Response{StatusCode: 200, Header: http.Header{}}
			jrErr := common.NewErrJsonRpcExceptionExternal(
				int(common.JsonRpcErrorServerSideException),
				tc.message,
				"",
			)
			jr := common.MustNewJsonRpcResponse(1, nil, jrErr)

			err := ExtractJsonRpcError(r, nil, jr, nil)
			if err == nil {
				t.Fatalf("expected error, got nil")
			}
			if !common.HasErrorCode(err, common.ErrCodeEndpointRequestTooLarge) {
				t.Fatalf("expected ErrEndpointRequestTooLarge, got %T: %v", err, err)
			}
		})
	}
}

// TestExtractJsonRpcError_InsufficientFunds_TracingMethodsRetryable verifies that
// "insufficient funds"/"insufficient balance" replies are retried toward the network
// for tracing methods (trace_*, debug_*, eth_trace*). For those methods the error is a
// state-reconstruction artifact (the traced transaction was mined, so it provably had
// funds; the tracer could not resolve the exact pre-state), and another upstream that
// holds the state typically traces the same block. Writes (eth_sendRawTransaction) and
// live simulations (eth_call) stay deterministic and non-retried.
func TestExtractJsonRpcError_InsufficientFunds_TracingMethodsRetryable(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		method        string
		message       string
		wantRetryable bool
	}{
		{
			name:          "trace_block insufficient funds is retried toward network",
			method:        "trace_block",
			message:       "txIndex 2: insufficient funds for gas * price + value: address 0xD9F2 have 22995378262500 want 123605240381889",
			wantRetryable: true,
		},
		{
			name:          "debug_traceTransaction insufficient balance is retried",
			method:        "debug_traceTransaction",
			message:       "insufficient balance",
			wantRetryable: true,
		},
		{
			name:          "eth_traceBlock insufficient funds is retried (eth_trace prefix)",
			method:        "eth_traceBlock",
			message:       "insufficient funds for gas * price + value",
			wantRetryable: true,
		},
		{
			name:          "eth_sendRawTransaction insufficient funds stays non-retried",
			method:        "eth_sendRawTransaction",
			message:       "insufficient funds for gas * price + value",
			wantRetryable: false,
		},
		{
			name:          "eth_call insufficient funds stays non-retried (live simulation)",
			method:        "eth_call",
			message:       "insufficient funds for gas * price + value",
			wantRetryable: false,
		},
		{
			// Aurora's engine verdict for the mined tx; every Aurora node repeats it.
			name:          "debug_traceTransaction Aurora ERR_OUT_OF_FUND stays non-retried",
			method:        "debug_traceTransaction",
			message:       `Error: EVM tracing failed in transaction 0xe373b20df8aa743e52c77d8aae113810157af9e330c8f4165cce7f2f4f759a80 due to ContractError { message: "ERR_OUT_OF_FUND" }`,
			wantRetryable: false,
		},
		{
			name:          "debug_traceTransaction Aurora NEAR-native tx stays non-retried",
			method:        "debug_traceTransaction",
			message:       "Error: no EVM execution in transaction 0x37c6ca677fb7d9f6fe0d53a72288d89fb37b9483ff90950684de6e697e013a00",
			wantRetryable: false,
		},
		{
			// Aurora engine system call (to 0x4444…192b) the tracer has no EVM record of.
			name:          "debug_traceTransaction Aurora TransactionHashNotFound stays non-retried",
			method:        "debug_traceTransaction",
			message:       "StandaloneError(TransactionHashNotFound(0x1e5f1daaab9c1e10582a8defeb63f0716e8e1071c8a0327e973ff47732f50141))",
			wantRetryable: false,
		},
		{
			// Aurora engine cannot decode its stored record of the tx; same answer every time.
			name:          "debug_traceTransaction Aurora Borsh decode failure stays non-retried",
			method:        "debug_traceTransaction",
			message:       `StandaloneError(Borsh("Unexpected length of input"))`,
			wantRetryable: false,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			req := common.NewNormalizedRequest([]byte(
				`{"jsonrpc":"2.0","method":"` + tc.method + `","params":[],"id":1}`))
			nr := common.NewNormalizedResponse().WithRequest(req)

			r := &http.Response{StatusCode: 200, Header: http.Header{}}
			jrErr := common.NewErrJsonRpcExceptionExternal(
				int(common.JsonRpcErrorCallException),
				tc.message,
				"",
			)
			jr := common.MustNewJsonRpcResponse(1, nil, jrErr)

			err := ExtractJsonRpcError(r, nr, jr, nil)
			if err == nil {
				t.Fatalf("expected error, got nil")
			}
			if !common.HasErrorCode(err, common.ErrCodeEndpointExecutionException) {
				t.Fatalf("expected ErrEndpointExecutionException, got %T: %v", err, err)
			}
			if got := common.IsRetryableTowardNetwork(err); got != tc.wantRetryable {
				t.Fatalf("IsRetryableTowardNetwork: got %v, want %v (method=%s)", got, tc.wantRetryable, tc.method)
			}
		})
	}
}

// TestExtractJsonRpcError_MonadReserveBalanceViolation verifies that Monad's
// `reserve balance violation` — its wording for a sender that cannot cover the
// call, returned as -32000 by eth_call and eth_fillTransaction (where it
// replaced "insufficient balance") — is an execution outcome, not an endpoint
// failure. As a server-side exception every upstream returns the same verdict
// and the network retry policy exhausts all of them for one simulation.
func TestExtractJsonRpcError_MonadReserveBalanceViolation(t *testing.T) {
	t.Parallel()

	req := common.NewNormalizedRequest([]byte(
		`{"jsonrpc":"2.0","method":"eth_call","params":[],"id":1}`))
	nr := common.NewNormalizedResponse().WithRequest(req)

	r := &http.Response{StatusCode: 200, Header: http.Header{}}
	jrErr := common.NewErrJsonRpcExceptionExternal(-32000, "reserve balance violation", "")
	jr := common.MustNewJsonRpcResponse(1, nil, jrErr)

	err := ExtractJsonRpcError(r, nr, jr, nil)
	if !common.HasErrorCode(err, common.ErrCodeEndpointExecutionException) {
		t.Fatalf("expected ErrEndpointExecutionException, got %T: %v", err, err)
	}
	if common.IsRetryableTowardNetwork(err) {
		t.Fatalf("eth_call reserve balance violation must not be retried toward the network")
	}
}

// TestExtractJsonRpcError_GasRequiredExceedsAllowance verifies that the
// eth_estimateGas verdict of go-ethereum's gas estimator for a call that runs
// out of gas at its cap — -32000 "gas required exceeds allowance (N)", as an
// Arbitrum nitro node returns it for a sender whose balance buys only N gas —
// is an execution outcome returned to the caller, not a server-side exception
// that sends the same estimate to every upstream.
func TestExtractJsonRpcError_GasRequiredExceedsAllowance(t *testing.T) {
	t.Parallel()

	req := common.NewNormalizedRequest([]byte(
		`{"jsonrpc":"2.0","method":"eth_estimateGas","params":[],"id":1}`))
	nr := common.NewNormalizedResponse().WithRequest(req)

	r := &http.Response{StatusCode: 200, Header: http.Header{}}
	jrErr := common.NewErrJsonRpcExceptionExternal(-32000, "gas required exceeds allowance (6691)", "")
	jr := common.MustNewJsonRpcResponse(1, nil, jrErr)

	err := ExtractJsonRpcError(r, nr, jr, nil)
	if !common.HasErrorCode(err, common.ErrCodeEndpointExecutionException) {
		t.Fatalf("expected ErrEndpointExecutionException, got %T: %v", err, err)
	}
	if common.IsRetryableTowardNetwork(err) {
		t.Fatalf("eth_estimateGas gas required exceeds allowance must not be retried toward the network")
	}
	if !strings.Contains(err.Error(), "gas required exceeds allowance (6691)") {
		t.Fatalf("expected the node's message to be kept, got: %v", err)
	}
}

// TestExtractJsonRpcError_ProviderGasCap verifies that a node's refusal of a
// call whose gas is above that node's own cap — -32000 "user-specified gas
// exceeds provider limit", Monad's RPC wording — is an execution outcome that
// is not retried on the same upstream, but stays retryable toward the network
// because the cap is per-provider configuration.
func TestExtractJsonRpcError_ProviderGasCap(t *testing.T) {
	t.Parallel()

	for _, method := range []string{"eth_call", "eth_estimateGas"} {
		method := method
		t.Run(method, func(t *testing.T) {
			t.Parallel()

			req := common.NewNormalizedRequest([]byte(
				`{"jsonrpc":"2.0","method":"` + method + `","params":[],"id":1}`))
			nr := common.NewNormalizedResponse().WithRequest(req)

			r := &http.Response{StatusCode: 200, Header: http.Header{}}
			jr := common.MustNewJsonRpcResponse(1, nil,
				common.NewErrJsonRpcExceptionExternal(-32000, "user-specified gas exceeds provider limit", ""))

			err := ExtractJsonRpcError(r, nr, jr, nil)
			if !common.HasErrorCode(err, common.ErrCodeEndpointExecutionException) {
				t.Fatalf("expected ErrEndpointExecutionException, got %T: %v", err, err)
			}
			if common.IsRetryableTowardsUpstream(err) {
				t.Fatalf("the refusing upstream must not be asked again (method=%s)", method)
			}
			if !common.IsRetryableTowardNetwork(err) {
				t.Fatalf("another upstream may allow more gas: must stay retryable toward the network (method=%s)", method)
			}
			if !strings.Contains(err.Error(), "user-specified gas exceeds provider limit") {
				t.Fatalf("expected the node's message to be kept, got: %v", err)
			}
		})
	}
}

// TestExtractJsonRpcError_SimulateEmptyInput verifies that "empty input" —
// go-ethereum's, Erigon's and Nethermind's invalid-params verdict for
// eth_simulateV1 with no block to simulate, which Monad upstreams answer as
// -32000 — is a client-side error that is not retried anywhere: the request
// itself names nothing to simulate.
func TestExtractJsonRpcError_SimulateEmptyInput(t *testing.T) {
	t.Parallel()

	for _, code := range []int{-32000, -32602} {
		req := common.NewNormalizedRequest([]byte(
			`{"jsonrpc":"2.0","method":"eth_simulateV1","params":[{"blockStateCalls":[]},"latest"],"id":1}`))
		nr := common.NewNormalizedResponse().WithRequest(req)

		r := &http.Response{StatusCode: 200, Header: http.Header{}}
		jr := common.MustNewJsonRpcResponse(1, nil,
			common.NewErrJsonRpcExceptionExternal(code, "empty input", ""))

		err := ExtractJsonRpcError(r, nr, jr, nil)
		if !common.HasErrorCode(err, common.ErrCodeEndpointClientSideException) {
			t.Fatalf("code %d: expected ErrEndpointClientSideException, got %T: %v", code, err, err)
		}
		if common.IsRetryableTowardNetwork(err) {
			t.Fatalf("code %d: an empty simulation must not be retried toward the network", code)
		}
		if !strings.Contains(err.Error(), "empty input") {
			t.Fatalf("code %d: expected the node's message to be kept, got: %v", code, err)
		}
	}
}

// TestExtractJsonRpcError_ResponseTooBig_JsonRpseeSizeCap verifies that
// jsonrpsee's oversized-response rejection — used by reth and anything else
// built on it — normalizes to ErrEndpointRequestTooLarge, so the eth_getLogs /
// trace_filter splitters narrow the range instead of the caller taking a hard
// failure. Before this, the message matched none of the range-shaped phrases
// and fell through to a generic server-side exception, which does not split.
func TestExtractJsonRpcError_ResponseTooBig_JsonRpseeSizeCap(t *testing.T) {
	t.Parallel()

	r := &http.Response{StatusCode: 200, Header: http.Header{}}
	jrErr := common.NewErrJsonRpcExceptionExternal(
		-32008,
		"Response is too big",
		"Exceeded max limit of 167772160",
	)
	jr := common.MustNewJsonRpcResponse(1, nil, jrErr)

	err := ExtractJsonRpcError(r, nil, jr, nil)
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	if !common.HasErrorCode(err, common.ErrCodeEndpointRequestTooLarge) {
		t.Fatalf("expected ErrEndpointRequestTooLarge, got %T: %v", err, err)
	}
}

// TestExtractJsonRpcError_ExceededMaxLimit_IsNotASizeComplaint pins the
// deliberate narrowness of the match above. "Exceeded max limit of ..." is the
// Data half of the jsonrpsee message, but the phrasing says nothing about SIZE
// — matching on it would turn a quota or rate complaint into a range-splitting
// retry, which neither fixes the problem nor reports it honestly.
func TestExtractJsonRpcError_ExceededMaxLimit_IsNotASizeComplaint(t *testing.T) {
	t.Parallel()

	r := &http.Response{StatusCode: 200, Header: http.Header{}}
	jrErr := common.NewErrJsonRpcExceptionExternal(
		int(common.JsonRpcErrorServerSideException),
		"Exceeded max limit of 100 requests per second",
		"",
	)
	jr := common.MustNewJsonRpcResponse(1, nil, jrErr)

	err := ExtractJsonRpcError(r, nil, jr, nil)
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	if common.HasErrorCode(err, common.ErrCodeEndpointRequestTooLarge) {
		t.Fatalf("a rate/quota complaint must not normalize to ErrEndpointRequestTooLarge, got %v", err)
	}
}

// TestExtractJsonRpcError_MempoolPolicyRejections verifies that mempool policy
// rejections (observed from Monad's EthTxPoolDropReason, all surfaced as
// -32603 with NO data field) normalize to ErrEndpointExecutionException, not
// ErrEndpointServerSideException, so they never count toward the circuit
// breaker. For eth_sendRawTransaction they stay retryable toward the network
// (pool contents/policies are node-local; another upstream may accept the
// broadcast), consistent with the -32003 "transaction rejected" branch. For
// other methods they are terminal.
//
// data is modeled as nil — the wire shape when the "data" field is absent —
// because a non-nil data value used to be appended to the matched message
// (" Data: <nil>"), which silently broke whole-message checks.
func TestExtractJsonRpcError_MempoolPolicyRejections(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		method    string
		message   string
		data      interface{}
		wantMatch bool
		wantRetry bool
	}{
		{
			name:      "existing transaction had higher priority",
			method:    "eth_sendRawTransaction",
			message:   "An existing transaction had higher priority",
			wantMatch: true,
			wantRetry: true,
		},
		{
			name:      "newer transaction had higher priority",
			method:    "eth_sendRawTransaction",
			message:   "A newer transaction had higher priority",
			wantMatch: true,
			wantRetry: true,
		},
		{
			name:      "transaction fee too low",
			method:    "eth_sendRawTransaction",
			message:   "Transaction fee too low",
			wantMatch: true,
			wantRetry: true,
		},
		{
			name:      "bare rejected with nil data (wire shape)",
			method:    "eth_sendRawTransaction",
			message:   "rejected",
			wantMatch: true,
			wantRetry: true,
		},
		{
			name:      "rejected with whitespace and casing",
			method:    "eth_sendRawTransaction",
			message:   " Rejected ",
			wantMatch: true,
			wantRetry: true,
		},
		{
			name:      "rejected with empty-string data",
			method:    "eth_sendRawTransaction",
			message:   "rejected",
			data:      "",
			wantMatch: true,
			wantRetry: true,
		},
		{
			name:      "non-sendRaw method is matched but terminal",
			method:    "eth_call",
			message:   "An existing transaction had higher priority",
			wantMatch: true,
			wantRetry: false,
		},
		{
			name:      "higher priority fee suggestion is not reclassified",
			method:    "eth_sendRawTransaction",
			message:   "try a higher priority fee",
			wantMatch: false,
		},
		{
			name:      "rejected as substring is not reclassified",
			method:    "eth_sendRawTransaction",
			message:   "transaction rejected by policy",
			wantMatch: false,
		},
		{
			name:      "pool full stays a server-side (breaker-visible) error",
			method:    "eth_sendRawTransaction",
			message:   "Transaction pool is full",
			wantMatch: false,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			req := common.NewNormalizedRequest([]byte(
				`{"jsonrpc":"2.0","method":"` + tc.method + `","params":[],"id":1}`))
			nr := common.NewNormalizedResponse().WithRequest(req)

			r := &http.Response{StatusCode: 200, Header: http.Header{}}
			jrErr := common.NewErrJsonRpcExceptionExternal(-32603, tc.message, "")
			jrErr.Data = tc.data
			jr := common.MustNewJsonRpcResponse(1, nil, jrErr)

			err := ExtractJsonRpcError(r, nr, jr, nil)
			if err == nil {
				t.Fatalf("expected error, got nil")
			}
			if tc.wantMatch {
				if common.HasErrorCode(err, common.ErrCodeEndpointServerSideException) {
					t.Fatalf("expected not ErrEndpointServerSideException, got %v", err)
				}
				if !common.HasErrorCode(err, common.ErrCodeEndpointExecutionException) {
					t.Fatalf("expected ErrEndpointExecutionException, got %T: %v", err, err)
				}
				if got := common.IsRetryableTowardNetwork(err); got != tc.wantRetry {
					t.Fatalf("IsRetryableTowardNetwork = %v, want %v (err: %v)", got, tc.wantRetry, err)
				}
			} else {
				if common.HasErrorCode(err, common.ErrCodeEndpointExecutionException) {
					t.Fatalf("expected not ErrEndpointExecutionException for %q, got %v", tc.message, err)
				}
				if !common.HasErrorCode(err, common.ErrCodeEndpointServerSideException) {
					t.Fatalf("expected ErrEndpointServerSideException fallback for %q, got %T: %v", tc.message, err, err)
				}
			}
		})
	}
}

// HyperEVM embeds 10055 in the message ("Unexpected error (code=10055)"), not
// the JSON-RPC code field (which is typically -32100). Scoped to
// eth_sendRawTransaction only: normalize to nonce-too-low (on-chain verify)
// rather than already-known (blind success), because the same code also covers
// insufficient funds / underpriced. Other methods must keep failover.
func TestExtractJsonRpcError_HyperEVMCode10055(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		method  string
		code    int
		message string
		wantNTL bool
	}{
		{
			name:    "sendRawTransaction observed HyperEVM wire message",
			method:  "eth_sendRawTransaction",
			code:    -32100,
			message: "Unexpected error (code=10055)",
			wantNTL: true,
		},
		{
			name:    "sendRawTransaction code=10055 with other wrapper wording",
			method:  "eth_sendRawTransaction",
			code:    -32603,
			message: "rpc error: code=10055 msg=boundary",
			wantNTL: true,
		},
		{
			name:    "eth_call keeps server-side / failover behavior",
			method:  "eth_call",
			code:    -32100,
			message: "Unexpected error (code=10055)",
			wantNTL: false,
		},
		{
			name:    "nil request does not match",
			method:  "",
			code:    -32100,
			message: "Unexpected error (code=10055)",
			wantNTL: false,
		},
		{
			name:    "unrelated 10055 digit sequence does not match",
			method:  "eth_sendRawTransaction",
			code:    -32000,
			message: "internal error reference 10055",
			wantNTL: false,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var nr *common.NormalizedResponse
			if tc.method != "" {
				req := common.NewNormalizedRequest([]byte(
					`{"jsonrpc":"2.0","method":"` + tc.method + `","params":[],"id":1}`))
				nr = common.NewNormalizedResponse().WithRequest(req)
			}

			r := &http.Response{StatusCode: 200, Header: http.Header{}}
			jrErr := common.NewErrJsonRpcExceptionExternal(tc.code, tc.message, "")
			jr := common.MustNewJsonRpcResponse(1, nil, jrErr)

			err := ExtractJsonRpcError(r, nr, jr, nil)
			if err == nil {
				t.Fatalf("expected error, got nil")
			}
			var ne *common.ErrEndpointNonceException
			isNTL := errors.As(err, &ne) &&
				ne.Details["nonceExceptionReason"] == string(common.NonceExceptionReasonNonceTooLow)
			if isNTL != tc.wantNTL {
				t.Fatalf("expected nonceTooLow=%v, got %T: %v", tc.wantNTL, err, err)
			}
			if tc.wantNTL && common.HasErrorCode(err, common.ErrCodeEndpointServerSideException) {
				t.Fatalf("10055 must not fall through to server-side exception: %v", err)
			}
		})
	}
}

// A TX_REPLAY_ATTACK rejection of an already-accepted transaction normalizes
// to an "already known" nonce exception; other "replay attack" wording does not.
func TestExtractJsonRpcError_ReplayAttackIdempotency(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		message      string
		alreadyKnown bool
	}{
		{
			name:         "observed errmsg token",
			message:      "errcode: 113, errmsg: TX_REPLAY_ATTACK",
			alreadyKnown: true,
		},
		{
			name:    "other replay attack wording",
			message: "replay attack detected",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := &http.Response{StatusCode: 200, Header: http.Header{}}
			jrErr := common.NewErrJsonRpcExceptionExternal(
				int(common.JsonRpcErrorServerSideException),
				tc.message,
				"",
			)
			jr := common.MustNewJsonRpcResponse(1, nil, jrErr)

			err := ExtractJsonRpcError(r, nil, jr, nil)
			if err == nil {
				t.Fatalf("expected error, got nil")
			}
			var ne *common.ErrEndpointNonceException
			isAlreadyKnown := errors.As(err, &ne) &&
				ne.Details["nonceExceptionReason"] == string(common.NonceExceptionReasonAlreadyKnown)
			if isAlreadyKnown != tc.alreadyKnown {
				t.Fatalf("expected alreadyKnown=%v, got %T: %v", tc.alreadyKnown, err, err)
			}
		})
	}
}

// TestExtractJsonRpcError_RethRevertError covers reth's Debug-formatted revert,
// returned as -32603 with the revert bytes only in the message (seen on HyperEVM
// nodes for eth_estimateGas pinned to a block number or "pending"). It is an
// execution outcome: code 3, revert bytes in data, never retried or scored as an
// upstream failure.
func TestExtractJsonRpcError_RethRevertError(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		method   string
		message  string
		wantData interface{}
	}{
		{
			name:     "estimateGas custom error bytes",
			method:   "eth_estimateGas",
			message:  "Failed to estimate gas: InvalidTransaction(Revert(RevertError { output: Some(0x756688fe) }))",
			wantData: "0x756688fe",
		},
		{
			name:     "eth_call revert without output",
			method:   "eth_call",
			message:  "InvalidTransaction(Revert(RevertError { output: None }))",
			wantData: nil,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			req := common.NewNormalizedRequest([]byte(
				`{"jsonrpc":"2.0","method":"` + tc.method + `","params":[],"id":1}`))
			nr := common.NewNormalizedResponse().WithRequest(req)

			r := &http.Response{StatusCode: 200, Header: http.Header{}}
			jrErr := common.NewErrJsonRpcExceptionExternal(-32603, tc.message, "")
			jrErr.Data = nil
			jr := common.MustNewJsonRpcResponse(1, nil, jrErr)

			err := ExtractJsonRpcError(r, nr, jr, nil)
			if !common.HasErrorCode(err, common.ErrCodeEndpointExecutionException) {
				t.Fatalf("expected ErrEndpointExecutionException, got %T: %v", err, err)
			}
			if common.IsRetryableTowardNetwork(err) {
				t.Fatalf("revert must not be retried toward the network")
			}
			jre := &common.ErrJsonRpcExceptionInternal{}
			if !errors.As(err, &jre) {
				t.Fatalf("expected ErrJsonRpcExceptionInternal in chain, got %T", err)
			}
			if got := jre.NormalizedCode(); got != common.JsonRpcErrorEvmReverted {
				t.Fatalf("normalized code: got %d, want %d", got, common.JsonRpcErrorEvmReverted)
			}
			if got := jre.Details["data"]; got != tc.wantData {
				t.Fatalf("data: got %v, want %v", got, tc.wantData)
			}
		})
	}
}

// hl-node's reply when a HyperEVM read precompile (0x…0800 onwards) runs
// against a block for which the node holds no HyperCore state. The trailing
// number is the node's RPC gas cap and differs per provider.
const hyperEvmPrecompileStateGap = "out of gas: gas exhausted during precompiled contract execution: 600000000"

// TestExtractJsonRpcError_HyperEvmPrecompileStateGap verifies that the
// precompile-state gap is classified as missing data, so the network sweep
// moves on to an upstream that holds the state. A generic "out of gas" stays a
// final execution result, and eth_sendRawTransaction keeps its existing
// transaction-rejected handling.
func TestExtractJsonRpcError_HyperEvmPrecompileStateGap(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name            string
		method          string // empty = no request attached to the response
		message         string
		wantCode        common.ErrorCode
		wantNormalized  common.JsonRpcErrorNumber
		wantRetryableNw bool
	}{
		{name: "eth_call", method: "eth_call", message: hyperEvmPrecompileStateGap,
			wantCode: common.ErrCodeEndpointMissingData, wantNormalized: common.JsonRpcErrorMissingData, wantRetryableNw: true},
		{name: "eth_estimateGas", method: "eth_estimateGas", message: hyperEvmPrecompileStateGap,
			wantCode: common.ErrCodeEndpointMissingData, wantNormalized: common.JsonRpcErrorMissingData, wantRetryableNw: true},
		{name: "eth_createAccessList", method: "eth_createAccessList", message: hyperEvmPrecompileStateGap,
			wantCode: common.ErrCodeEndpointMissingData, wantNormalized: common.JsonRpcErrorMissingData, wantRetryableNw: true},
		{name: "eth_simulateV1", method: "eth_simulateV1", message: hyperEvmPrecompileStateGap,
			wantCode: common.ErrCodeEndpointMissingData, wantNormalized: common.JsonRpcErrorMissingData, wantRetryableNw: true},
		{name: "debug_traceCall", method: "debug_traceCall", message: hyperEvmPrecompileStateGap,
			wantCode: common.ErrCodeEndpointMissingData, wantNormalized: common.JsonRpcErrorMissingData, wantRetryableNw: true},
		{name: "unknown method", method: "hl_someFutureCall", message: hyperEvmPrecompileStateGap,
			wantCode: common.ErrCodeEndpointMissingData, wantNormalized: common.JsonRpcErrorMissingData, wantRetryableNw: true},
		{name: "no request attached", method: "", message: hyperEvmPrecompileStateGap,
			wantCode: common.ErrCodeEndpointMissingData, wantNormalized: common.JsonRpcErrorMissingData, wantRetryableNw: true},
		{name: "other gas cap", method: "eth_call", message: "out of gas: gas exhausted during precompiled contract execution: 50000000",
			wantCode: common.ErrCodeEndpointMissingData, wantNormalized: common.JsonRpcErrorMissingData, wantRetryableNw: true},
		{name: "plain out of gas stays a final execution result", method: "eth_call", message: "out of gas",
			wantCode: common.ErrCodeEndpointExecutionException, wantNormalized: common.JsonRpcErrorTransactionRejected, wantRetryableNw: false},
		{name: "eth_sendRawTransaction keeps transaction-rejected handling", method: "eth_sendRawTransaction", message: hyperEvmPrecompileStateGap,
			wantCode: common.ErrCodeEndpointExecutionException, wantNormalized: common.JsonRpcErrorTransactionRejected, wantRetryableNw: true},
		// Pruned-state answers from Alchemy (base eth_getProof) and Nirvana (base eth_getCode/eth_call):
		// another archive upstream can serve them, so fail over instead of retrying as a server fault.
		{name: "eth_getProof no state found", method: "eth_getProof", message: "no state found for block number 52938851",
			wantCode: common.ErrCodeEndpointMissingData, wantNormalized: common.JsonRpcErrorMissingData, wantRetryableNw: true},
		{name: "eth_getCode state pruned", method: "eth_getCode", message: "state at block #51672341 is pruned",
			wantCode: common.ErrCodeEndpointMissingData, wantNormalized: common.JsonRpcErrorMissingData, wantRetryableNw: true},
		// A node that dropped old history names its floor; an archive upstream can still serve the block.
		{name: "eth_getLogs pruned history", method: "eth_getLogs", message: "pruned history unavailable: requested 1000, earliest available 5000",
			wantCode: common.ErrCodeEndpointMissingData, wantNormalized: common.JsonRpcErrorMissingData, wantRetryableNw: true},
		{name: "eth_getBlockByNumber below earliest available", method: "eth_getBlockByNumber", message: "block 100 is before the earliest available block 200",
			wantCode: common.ErrCodeEndpointMissingData, wantNormalized: common.JsonRpcErrorMissingData, wantRetryableNw: true},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var nr *common.NormalizedResponse
			if tc.method != "" {
				req := common.NewNormalizedRequest([]byte(
					`{"jsonrpc":"2.0","method":"` + tc.method + `","params":[],"id":1}`))
				nr = common.NewNormalizedResponse().WithRequest(req)
			}

			r := &http.Response{StatusCode: 200, Header: http.Header{}}
			jrErr := common.NewErrJsonRpcExceptionExternal(-32003, tc.message, "")
			jr := common.MustNewJsonRpcResponse(1, nil, jrErr)

			err := ExtractJsonRpcError(r, nr, jr, nil)
			if !common.HasErrorCode(err, tc.wantCode) {
				t.Fatalf("expected %s, got %T: %v", tc.wantCode, err, err)
			}
			if got := common.IsRetryableTowardNetwork(err); got != tc.wantRetryableNw {
				t.Fatalf("IsRetryableTowardNetwork: got %v, want %v", got, tc.wantRetryableNw)
			}
			jre := &common.ErrJsonRpcExceptionInternal{}
			if !errors.As(err, &jre) {
				t.Fatalf("expected ErrJsonRpcExceptionInternal in chain, got %T", err)
			}
			if got := jre.NormalizedCode(); got != tc.wantNormalized {
				t.Fatalf("normalized code: got %d, want %d", got, tc.wantNormalized)
			}
			if got := jre.Message; got != tc.message {
				t.Fatalf("node message must reach the caller verbatim: got %q, want %q", got, tc.message)
			}
		})
	}
}

func TestExtractJsonRpcError_TooManySubscriptions_IsCapacityExceeded(t *testing.T) {
	t.Parallel()

	r := &http.Response{StatusCode: 200, Header: http.Header{}}
	jrErr := common.NewErrJsonRpcExceptionExternal(
		-32006,
		"Too many subscriptions on the connection",
		"Exceeded max limit of 32",
	)
	jr := common.MustNewJsonRpcResponse(1, nil, jrErr)

	err := ExtractJsonRpcError(r, nil, jr, nil)
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	if !common.HasErrorCode(err, common.ErrCodeEndpointCapacityExceeded) {
		t.Fatalf("expected ErrEndpointCapacityExceeded, got %T: %v", err, err)
	}
}

// TestExtractJsonRpcError_InvalidChainID verifies that an "invalid chain ID"
// upstream error — a client submitting a transaction whose chainId does not
// match the network, via eth_estimateGas or eth_sendRawTransaction — normalizes
// to a non-retryable ExecutionException. Left as the server-side (retryable)
// default it retry-storms across every upstream into a false
// ErrUpstreamsExhausted critical. Unlike "gas required exceeds allowance", it is
// non-retryable for eth_sendRawTransaction too: the chainId mismatch is
// deterministic on every correctly-configured upstream.
func TestExtractJsonRpcError_InvalidChainID(t *testing.T) {
	t.Parallel()

	messages := map[string]string{
		"reth": "invalid chain ID",
		"geth": "invalid sender: invalid chain id for signer: have 1 want 137",
	}
	for client, msg := range messages {
		for _, method := range []string{"eth_estimateGas", "eth_call", "eth_sendRawTransaction"} {
			client, msg, method := client, msg, method
			t.Run(client+"/"+method, func(t *testing.T) {
				t.Parallel()

				req := common.NewNormalizedRequest([]byte(
					`{"jsonrpc":"2.0","method":"` + method + `","params":[],"id":1}`))
				nr := common.NewNormalizedResponse().WithRequest(req)

				r := &http.Response{StatusCode: 200, Header: http.Header{}}
				jrErr := common.NewErrJsonRpcExceptionExternal(
					int(common.JsonRpcErrorCallException),
					msg,
					"",
				)
				jr := common.MustNewJsonRpcResponse(1, nil, jrErr)

				err := ExtractJsonRpcError(r, nr, jr, nil)
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				if !common.HasErrorCode(err, common.ErrCodeEndpointExecutionException) {
					t.Fatalf("expected ErrEndpointExecutionException, got %T: %v", err, err)
				}
				if common.IsRetryableTowardNetwork(err) {
					t.Fatalf("invalid chain ID must be non-retryable toward network (method=%s)", method)
				}
			})
		}
	}
}

// TestExtractJsonRpcError_ExceedsBlockGasLimit verifies that a gas limit above
// the block gas limit — geth txpool ErrGasLimit "exceeds block gas limit", and
// Monad's eth_call / eth_estimateGas "gas limit too high" — normalizes to a
// non-retryable ExecutionException. The block gas limit is consensus state, so
// every upstream refuses the same transaction; left as the server-side
// default, eth_sendRawTransaction was retried and hedged across every upstream
// for 12-14 s before failing.
func TestExtractJsonRpcError_ExceedsBlockGasLimit(t *testing.T) {
	t.Parallel()

	for _, message := range []string{"exceeds block gas limit", "gas limit too high"} {
		for _, method := range []string{"eth_sendRawTransaction", "eth_estimateGas", "eth_call"} {
			message, method := message, method
			t.Run(method+"/"+message, func(t *testing.T) {
				t.Parallel()

				req := common.NewNormalizedRequest([]byte(
					`{"jsonrpc":"2.0","method":"` + method + `","params":[],"id":1}`))
				nr := common.NewNormalizedResponse().WithRequest(req)

				r := &http.Response{StatusCode: 200, Header: http.Header{}}
				jr := common.MustNewJsonRpcResponse(1, nil,
					common.NewErrJsonRpcExceptionExternal(-32000, message, ""))

				err := ExtractJsonRpcError(r, nr, jr, nil)
				if !common.HasErrorCode(err, common.ErrCodeEndpointExecutionException) {
					t.Fatalf("expected ErrEndpointExecutionException, got %T: %v", err, err)
				}
				if common.IsRetryableTowardNetwork(err) {
					t.Fatalf("a gas limit above the block's must be non-retryable toward network")
				}
			})
		}
	}
}

// TestExtractJsonRpcError_Underpriced verifies that "underpriced" refusals
// ("transaction underpriced", "replacement transaction underpriced") normalize
// to an ExecutionException that stays retryable toward the network for
// eth_sendRawTransaction: minimum gas price and mempool contents are
// node-local, so another upstream may accept, but the refusing upstream is not
// asked again. Left as the server-side default, the same upstreams were asked
// over and over until the retry budget ran out.
func TestExtractJsonRpcError_Underpriced(t *testing.T) {
	t.Parallel()

	for _, msg := range []string{"transaction underpriced", "replacement transaction underpriced", "tx underpriced"} {
		msg := msg
		t.Run(msg, func(t *testing.T) {
			t.Parallel()

			req := common.NewNormalizedRequest([]byte(
				`{"jsonrpc":"2.0","method":"eth_sendRawTransaction","params":[],"id":1}`))
			nr := common.NewNormalizedResponse().WithRequest(req)

			r := &http.Response{StatusCode: 200, Header: http.Header{}}
			jr := common.MustNewJsonRpcResponse(1, nil,
				common.NewErrJsonRpcExceptionExternal(-32000, msg, ""))

			err := ExtractJsonRpcError(r, nr, jr, nil)
			if !common.HasErrorCode(err, common.ErrCodeEndpointExecutionException) {
				t.Fatalf("expected ErrEndpointExecutionException, got %T: %v", err, err)
			}
			if common.IsRetryableTowardsUpstream(err) {
				t.Fatalf("%q must not be retried on the upstream that refused it", msg)
			}
			if !common.IsRetryableTowardNetwork(err) {
				t.Fatalf("%q must stay retryable toward other upstreams", msg)
			}
		})
	}
}

// lotusAnswer is the error eRPC makes of an upstream's JSON-RPC error
// object errObj, nil for a result.
func lotusAnswer(t testing.TB, errObj string) error {
	t.Helper()
	var jr *common.JsonRpcResponse
	if errObj == "" {
		jr = common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`null`), nil)
	} else {
		jr = common.MustNewJsonRpcResponseFromBytes([]byte(`1`), nil, []byte(errObj))
	}
	return ExtractJsonRpcError(&http.Response{StatusCode: 200, Header: http.Header{}}, nil, jr, nil)
}

// lotusNull is Lotus's answer that epoch n is a null round.
func lotusNull(t testing.TB, n uint64) error {
	return lotusAnswer(t, fmt.Sprintf(`{"code":12,"message":"requested epoch was a null round (%d)","data":%d}`, n, n))
}

// Only Lotus's null-round answer, code 12 with its message, is evidence
// that a height has no block (spec §6.5 rule 1); the client still gets the
// upstream's code and message.
func TestNullRoundOf(t *testing.T) {
	t.Parallel()
	nullMsg := `{"code":12,"message":"requested epoch was a null round (6545215)"}`
	cases := []struct {
		name  string
		err   error
		epoch uint64
		null  bool
	}{
		{"code 12 with the epoch in data", lotusNull(t, 6545215), 6545215, true},
		{"code 12 with the epoch only in the message", lotusAnswer(t, nullMsg), 6545215, true},
		{"through a sweep's per-upstream errors", common.NewErrUpstreamsExhaustedWithCause(errors.Join(lotusNull(t, 7), errors.New("rpc-b: 429"))), 7, true},
		{"code 1, a future epoch", lotusAnswer(t, `{"code":1,"message":"requested a future epoch (beyond 'latest')"}`), 0, false},
		{"code 12 with another message", lotusAnswer(t, `{"code":12,"message":"actor not found","data":6545215}`), 0, false},
		{"another code with the null-round message", lotusAnswer(t, `{"code":-32000,"message":"requested epoch was a null round (6545215)","data":6545215}`), 0, false},
		{"a timeout", common.NewErrEndpointRequestTimeout(time.Second, context.DeadlineExceeded), 0, false},
		{"a null result", lotusAnswer(t, ""), 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			epoch, null := NullRoundOf(tc.err)
			if null != tc.null || epoch != tc.epoch {
				t.Fatalf("NullRoundOf = %d, %v; want %d, %v (err %v)", epoch, null, tc.epoch, tc.null, tc.err)
			}
		})
	}

	t.Run("the client gets the upstream's code and message", func(t *testing.T) {
		err := lotusNull(t, 6545215)
		if !common.HasErrorCode(err, common.ErrCodeEndpointMissingData) {
			t.Fatalf("null round must classify as ErrEndpointMissingData, got %T (%v)", err, err)
		}
		if !common.IsPermanentlyMissingData(err) {
			t.Fatalf("null round must be marked permanently missing data, got %v", err)
		}
		if !common.IsRetryableTowardNetwork(err) {
			t.Fatalf("null round must stay retryable across upstreams once (e.g. minority fork), got %v", err)
		}
		jre := &common.ErrJsonRpcExceptionInternal{}
		if !errors.As(common.TranslateToJsonRpcException(err), &jre) {
			t.Fatal("no json-rpc exception for the client")
		}
		if jre.NormalizedCode() != 12 || jre.Message != "requested epoch was a null round (6545215)" {
			t.Fatalf("client sees code %d %q", jre.NormalizedCode(), jre.Message)
		}
	})
}

// TestExtractJsonRpcError_InvalidArgumentNonRetryable verifies that specific
// client-mistake invalid-argument/params messages are NOT shadowed by the
// generic code == -32602 || code == -32600 retryable fallback, while preserving
// retryability for batch validation errors, unsupported EIP-1898 block tags,
// and generic unrecognized -32602/-32600 errors.
func TestExtractJsonRpcError_InvalidArgumentNonRetryable(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		reqBody       string
		code          int
		message       string
		data          interface{}
		wantRetryable bool
	}{
		{
			name:          "-32602 invalid argument stops sweep on eth_call latest",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_call","params":[{"to":"0xbad"},"latest"],"id":1}`,
			code:          -32602,
			message:       "invalid argument 0: hex string has length 3, want 40 for common.Address",
			wantRetryable: false,
		},
		{
			name:          "-32602 invalid argument 0 stops sweep even when unrelated selector is safe tag",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_call","params":[{"to":"0xbad"},"safe"],"id":1}`,
			code:          -32602,
			message:       "invalid argument 0: hex string has length 3, want 40 for common.Address",
			wantRetryable: false,
		},
		{
			name:          "-32602 too many arguments stays retryable for mixed-signature fleets (e.g. 4-arg eth_call blockOverrides)",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001"},"latest",{},{}],"id":1}`,
			code:          -32602,
			message:       "too many arguments, want at most 3",
			wantRetryable: true,
		},
		{
			name:          "-32602 missing value for required argument stays retryable for mixed-signature fleets (e.g. 1-arg eth_call with omitted block selector)",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001"}],"id":1}`,
			code:          -32602,
			message:       "missing value for required argument 1",
			wantRetryable: true,
		},
		{
			name:          "-32602 malformed EIP-1898 blockHash object stops sweep",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_getBalance","params":["0x0000000000000000000000000000000000000001",{"blockHash":"0xbad"}],"id":1}`,
			code:          -32602,
			message:       "invalid argument 1: hex string has length 3, want 64 for common.Hash",
			wantRetryable: false,
		},
		{
			name:          "-32602 mutually exclusive EIP-1898 blockHash + blockNumber stops sweep",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_getBalance","params":["0x0000000000000000000000000000000000000001",{"blockHash":"0x1111111111111111111111111111111111111111111111111111111111111111","blockNumber":"0x1"}],"id":1}`,
			code:          -32602,
			message:       "invalid argument 1: cannot specify both BlockHash and BlockNumber, choose one or the other",
			wantRetryable: false,
		},
		{
			name:          "-32602 EIP-1898 blockHash with explicit null blockNumber stays retryable (Geth nullable pointer compatibility)",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_getBalance","params":["0x0000000000000000000000000000000000000001",{"blockHash":"0x1111111111111111111111111111111111111111111111111111111111111111","blockNumber":null}],"id":1}`,
			code:          -32602,
			message:       "invalid argument 1: hex string without 0x prefix",
			wantRetryable: true,
		},
		{
			name:          "-32602 EIP-1898 blockNumber with explicit null blockHash stays retryable",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_getBalance","params":["0x0000000000000000000000000000000000000001",{"blockHash":null,"blockNumber":"latest"}],"id":1}`,
			code:          -32602,
			message:       "invalid argument 1: json: cannot unmarshal object into Go value of type string",
			wantRetryable: true,
		},
		{
			name:          "-32602 EIP-1898 both blockHash and blockNumber null stops sweep",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_getBalance","params":["0x0000000000000000000000000000000000000001",{"blockHash":null,"blockNumber":null}],"id":1}`,
			code:          -32602,
			message:       "invalid argument 1: invalid block selector",
			wantRetryable: false,
		},
		{
			name:          "-32602 EIP-1898 zero-padded blockNumber quantity 0x00 stops sweep",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_getBalance","params":["0x0000000000000000000000000000000000000001",{"blockNumber":"0x00"}],"id":1}`,
			code:          -32602,
			message:       "invalid argument 1: hex number with leading zero digits",
			wantRetryable: false,
		},
		{
			name:          "-32602 EIP-1898 zero-padded blockNumber quantity 0x01 stops sweep",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_getBalance","params":["0x0000000000000000000000000000000000000001",{"blockNumber":"0x01"}],"id":1}`,
			code:          -32602,
			message:       "invalid argument 1: hex number with leading zero digits",
			wantRetryable: false,
		},
		{
			name:          "-32602 EIP-1898 canonical zero quantity 0x0 stays retryable",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_getBalance","params":["0x0000000000000000000000000000000000000001",{"blockNumber":"0x0"}],"id":1}`,
			code:          -32602,
			message:       "invalid argument 1: hex string without 0x prefix",
			wantRetryable: true,
		},
		{
			name:          "-32602 EIP-1898 canonical hex quantity 0x1a stays retryable",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_getBalance","params":["0x0000000000000000000000000000000000000001",{"blockNumber":"0x1a"}],"id":1}`,
			code:          -32602,
			message:       "invalid argument 1: hex string without 0x prefix",
			wantRetryable: true,
		},
		{
			name:          "-32602 invalid params stops sweep",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_call","params":[],"id":1}`,
			code:          -32602,
			message:       "invalid params: missing required argument",
			wantRetryable: false,
		},
		{
			name:          "-32602 param is required stops sweep",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_call","params":[],"id":1}`,
			code:          -32602,
			message:       "param is required",
			wantRetryable: false,
		},
		{
			name:          "-32602 Bad request input parameters stays retryable by default (does not positively establish malformed input)",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_call","params":[],"id":1}`,
			code:          -32602,
			message:       "Bad request input parameters",
			wantRetryable: true,
		},
		{
			name:          "-32602 unknown field on newer EIP param stays retryable by default",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001","authorizationList":[]},"latest"],"id":1}`,
			code:          -32602,
			message:       `invalid argument 0: json: unknown field "authorizationList"`,
			wantRetryable: true,
		},
		{
			name:          "-32602 invalid hex byte stops sweep",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001","data":"0xzz"},"latest"],"id":1}`,
			code:          -32602,
			message:       "invalid argument 0: encoding/hex: invalid byte: U+007A 'z'",
			wantRetryable: false,
		},
		{
			name:          "-32602 eth_getProof odd-length storage key rejected by Erigon stays retryable for Geth failover",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_getProof","params":["0x0000000000000000000000000000000000000001",["0x0"],"latest"],"id":1}`,
			code:          -32602,
			message:       "invalid argument 1: json: cannot unmarshal hex string of odd length into Go value of type common.Hash",
			wantRetryable: true,
		},
		{
			name:          "-32602 eth_getProof short even-length storage key rejected by Erigon stays retryable for Geth failover",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_getProof","params":["0x0000000000000000000000000000000000000001",["0x01"],"latest"],"id":1}`,
			code:          -32602,
			message:       "invalid argument 1: hex string has length 2, want 64 for common.Hash",
			wantRetryable: true,
		},
		{
			name:          "-32602 tag-shaped safe value in eth_getBalance address slot stops sweep (not a block selector)",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_getBalance","params":["safe","latest"],"id":1}`,
			code:          -32602,
			message:       "invalid argument 0: json: cannot unmarshal hex string without 0x prefix into Go value of type common.Address",
			wantRetryable: false,
		},
		{
			name:          "-32600 validation errors in batch stays retryable",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_call","params":[],"id":1}`,
			code:          -32600,
			message:       "Invalid Request",
			data:          map[string]interface{}{"message": "validation errors in batch"},
			wantRetryable: true,
		},
		{
			name:          "-32602 generic unrecognized message stays retryable without explicit sweep opt-in",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_call","params":[{"to":"0x123"}],"id":1}`,
			code:          -32602,
			message:       "value is not an object",
			wantRetryable: true,
		},
		{
			name:          "-32602 EIP-1898 object selector rejected as string unmarshal stays retryable",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_getBalance","params":["0x0000000000000000000000000000000000000001",{"blockHash":"0x1111111111111111111111111111111111111111111111111111111111111111"}],"id":1}`,
			code:          -32602,
			message:       "invalid argument 1: json: cannot unmarshal object into Go value of type string",
			wantRetryable: true,
		},
		{
			name:          "-32602 EIP-1898 object selector rejected by older Geth hex decoder stays retryable",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_getBalance","params":["0x0000000000000000000000000000000000000001",{"blockHash":"0x1111111111111111111111111111111111111111111111111111111111111111"}],"id":1}`,
			code:          -32602,
			message:       "invalid argument 1: hex string without 0x prefix",
			wantRetryable: true,
		},
		{
			name:          "-32602 finalized tag rejected as hex string stays retryable",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_getBlockByNumber","params":["finalized",false],"id":1}`,
			code:          -32602,
			message:       "invalid argument 0: hex string without 0x prefix",
			wantRetryable: true,
		},
		{
			name:          "-32602 safe tag rejected as invalid number stays retryable",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_getBlockByNumber","params":["safe",false],"id":1}`,
			code:          -32602,
			message:       "invalid argument 0: invalid number",
			wantRetryable: true,
		},
		{
			name:          "-32602 EIP-1898 uppercase 0X1 hex quantity stays retryable (Geth has0xPrefix compatibility)",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_getBalance","params":["0x0000000000000000000000000000000000000001",{"blockNumber":"0X1"}],"id":1}`,
			code:          -32602,
			message:       "invalid argument 1: hex string without 0x prefix",
			wantRetryable: true,
		},
		{
			name:          "-32602 bare 32-byte block-hash selector rejected by legacy number-only Geth stays retryable",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_getBalance","params":["0x0000000000000000000000000000000000000001","0x1111111111111111111111111111111111111111111111111111111111111111"],"id":1}`,
			code:          -32602,
			message:       "invalid argument 1: hex number > 64 bits",
			wantRetryable: true,
		},
		{
			name:          "-32602 zero-prefixed bare 32-byte block-hash selector rejected as leading zero by legacy Geth stays retryable",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_getBalance","params":["0x0000000000000000000000000000000000000001","0x0000111111111111111111111111111111111111111111111111111111111111"],"id":1}`,
			code:          -32602,
			message:       "invalid argument 1: hex number with leading zero digits",
			wantRetryable: true,
		},
		{
			name:          "-32602 32-byte value in address argument 0 stops sweep (not a block selector)",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_getBalance","params":["0x1111111111111111111111111111111111111111111111111111111111111111","latest"],"id":1}`,
			code:          -32602,
			message:       "invalid argument 0: hex string has length 64, want 40 for common.Address",
			wantRetryable: false,
		},
		{
			name:          "-32602 Nethermind captured Invalid params with arity mismatch in data stays retryable",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_estimateGas","params":[{"to":"0x0000000000000000000000000000000000000001"},"latest",{},{"baseFee":"0x1"}],"id":1}`,
			code:          -32602,
			message:       "Invalid params",
			data:          "Incorrect parameters count, expected: 3, actual: 4",
			wantRetryable: true,
		},
		{
			name:          "-32602 lowercase invalid params with arity mismatch in data stays retryable",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_estimateGas","params":[{"to":"0x0000000000000000000000000000000000000001"},"latest",{},{"baseFee":"0x1"}],"id":1}`,
			code:          -32602,
			message:       "invalid params",
			data:          "Incorrect parameters count, expected: 3, actual: 4",
			wantRetryable: true,
		},
		{
			name:          "-32602 debug_storageRangeAt EIP-1898 object selector rejected by Geth v1.12 stays retryable",
			reqBody:       `{"jsonrpc":"2.0","method":"debug_storageRangeAt","params":[{"blockHash":"0x1111111111111111111111111111111111111111111111111111111111111111"},0,"0x0000000000000000000000000000000000000001","0x00",10],"id":1}`,
			code:          -32602,
			message:       "invalid argument 0: json: cannot unmarshal non-string into Go value of type common.Hash",
			wantRetryable: true,
		},
		{
			name:          "-32602 debug_storageRangeAt scalar block number rejected by Geth v1.12 common.Hash keeps default retry verdict",
			reqBody:       `{"jsonrpc":"2.0","method":"debug_storageRangeAt","params":["0x10",0,"0x0000000000000000000000000000000000000001","0x00",10],"id":1}`,
			code:          -32602,
			message:       "invalid argument 0: hex string has length 2, want 64 for common.Hash",
			wantRetryable: true,
		},
		{
			name:          "-32602 debug_storageRangeAt latest block tag rejected by Geth v1.12 common.Hash keeps default retry verdict",
			reqBody:       `{"jsonrpc":"2.0","method":"debug_storageRangeAt","params":["latest",0,"0x0000000000000000000000000000000000000001","0x00",10],"id":1}`,
			code:          -32602,
			message:       "invalid argument 0: hex string without 0x prefix",
			wantRetryable: true,
		},
		{
			name:          "-32602 eth_getLogs nested safe block bounds stay retryable",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_getLogs","params":[{"fromBlock":"safe","toBlock":"safe"}],"id":1}`,
			code:          -32602,
			message:       "invalid argument 0: hex string without 0x prefix",
			wantRetryable: true,
		},
		{
			name:          "-32602 eth_getLogs with safe tag but malformed address stops sweep",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_getLogs","params":[{"fromBlock":"safe","toBlock":"safe","address":"0xbad"}],"id":1}`,
			code:          -32602,
			message:       "invalid argument 0: hex string has length 3, want 40 for common.Address",
			wantRetryable: false,
		},
		{
			name:          "-32602 eth_getLogs contradictory blockHash and fromBlock safe stops sweep",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_getLogs","params":[{"blockHash":"0x1111111111111111111111111111111111111111111111111111111111111111","fromBlock":"safe"}],"id":1}`,
			code:          -32602,
			message:       "invalid argument 0: cannot specify both BlockHash and FromBlock/ToBlock, choose one or the other",
			wantRetryable: false,
		},
		{
			name:          "-32602 eth_getLogs contradictory blockHash and fromBlock safe stops sweep even with generic decoder wording",
			reqBody:       `{"jsonrpc":"2.0","method":"eth_getLogs","params":[{"blockHash":"0x1111111111111111111111111111111111111111111111111111111111111111","fromBlock":"safe"}],"id":1}`,
			code:          -32602,
			message:       "invalid argument 0: blockHash and fromBlock are mutually exclusive",
			wantRetryable: false,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := common.NewNormalizedRequest([]byte(tc.reqBody))
			nr := common.NewNormalizedResponse().WithRequest(req)
			r := &http.Response{StatusCode: 200, Header: http.Header{}}
			jrErr := common.NewErrJsonRpcExceptionExternal(tc.code, tc.message, "")
			if tc.data != nil {
				jrErr.Data = tc.data
			}
			jr := common.MustNewJsonRpcResponse(1, nil, jrErr)

			err := ExtractJsonRpcError(r, nr, jr, nil)
			if err == nil {
				t.Fatalf("expected error, got nil")
			}
			if !common.HasErrorCode(err, common.ErrCodeEndpointClientSideException) {
				t.Fatalf("expected ErrEndpointClientSideException, got %T: %v", err, err)
			}
			if got := common.IsRetryableTowardNetwork(err); got != tc.wantRetryable {
				t.Fatalf("IsRetryableTowardNetwork: got %v, want %v (err=%v)", got, tc.wantRetryable, err)
			}
			if !tc.wantRetryable && common.IsRetryableTowardsUpstream(err) {
				t.Fatalf("IsRetryableTowardsUpstream: expected false for non-retryable client error (err=%v)", err)
			}
		})
	}

	t.Run("malformed blocknumber only opts into explicit sweep when request used a compat selector", func(t *testing.T) {
		t.Parallel()
		check := func(reqBody string, wantExplicit bool) {
			req := common.NewNormalizedRequest([]byte(reqBody))
			nr := common.NewNormalizedResponse().WithRequest(req)
			r := &http.Response{StatusCode: 200, Header: http.Header{}}
			jr := common.MustNewJsonRpcResponse(1, nil, common.NewErrJsonRpcExceptionExternal(-32602, "malformed blocknumber", ""))
			err := ExtractJsonRpcError(r, nr, jr, nil)
			if err == nil {
				t.Fatalf("expected error for %s", reqBody)
			}
			if got := common.IsExplicitlyRetryableTowardNetwork(err); got != wantExplicit {
				t.Fatalf("IsExplicitlyRetryableTowardNetwork(%s): got %v, want %v", reqBody, got, wantExplicit)
			}
		}
		check(`{"jsonrpc":"2.0","method":"eth_getBlockByNumber","params":["0xbad",false],"id":1}`, false)
		check(`{"jsonrpc":"2.0","method":"eth_getBlockByNumber","params":["safe",false],"id":1}`, true)
	})

	t.Run("bare 32-byte hash rejected as bad block tag opts into explicit immediate sweep", func(t *testing.T) {
		t.Parallel()
		check := func(reqBody, msg string, wantExplicit bool) {
			req := common.NewNormalizedRequest([]byte(reqBody))
			nr := common.NewNormalizedResponse().WithRequest(req)
			r := &http.Response{StatusCode: 200, Header: http.Header{}}
			jr := common.MustNewJsonRpcResponse(1, nil, common.NewErrJsonRpcExceptionExternal(-32602, msg, ""))
			err := ExtractJsonRpcError(r, nr, jr, nil)
			if err == nil {
				t.Fatalf("expected error for %s", reqBody)
			}
			if got := common.IsExplicitlyRetryableTowardNetwork(err); got != wantExplicit {
				t.Fatalf("IsExplicitlyRetryableTowardNetwork(%s, %q): got %v, want %v", reqBody, msg, got, wantExplicit)
			}
		}
		check(
			`{"jsonrpc":"2.0","method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001","data":"0x"},"0x1111111111111111111111111111111111111111111111111111111111111111"],"id":1}`,
			`bad block tag "0x1111111111111111111111111111111111111111111111111111111111111111": bad u64 hex "0x1111111111111111111111111111111111111111111111111111111111111111"`,
			true,
		)
		check(
			`{"jsonrpc":"2.0","method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001","data":"0x"},"0xbad"],"id":1}`,
			`bad block tag "0xbad": bad u64 hex "0xbad"`,
			false,
		)
	})

	t.Run("scalar hash-expected rejection keeps default retry verdict without forcing unconfigured sweep", func(t *testing.T) {
		t.Parallel()
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"debug_storageRangeAt","params":["0x10",0,"0x0000000000000000000000000000000000000001","0x00",10],"id":1}`))
		nr := common.NewNormalizedResponse().WithRequest(req)
		r := &http.Response{StatusCode: 200, Header: http.Header{}}
		jr := common.MustNewJsonRpcResponse(1, nil, common.NewErrJsonRpcExceptionExternal(-32602, "invalid argument 0: hex string has length 2, want 64 for common.Hash", ""))

		err := ExtractJsonRpcError(r, nr, jr, nil)
		if err == nil {
			t.Fatalf("expected error, got nil")
		}
		if !common.IsRetryableTowardNetwork(err) {
			t.Fatalf("IsRetryableTowardNetwork = false, want true (default retry verdict)")
		}
		if common.IsExplicitlyRetryableTowardNetwork(err) {
			t.Fatalf("IsExplicitlyRetryableTowardNetwork = true, want false (should not force unconfigured sweep)")
		}
	})

	t.Run("HTTP 401 and 403 outrank JSON-RPC -32600 Invalid Request and -32602 invalid argument", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name    string
			status  int
			code    int
			message string
		}{
			{name: "401 with -32600 Invalid Request", status: 401, code: -32600, message: "Invalid Request"},
			{name: "403 with -32600 Invalid Request", status: 403, code: -32600, message: "Invalid Request"},
			{name: "401 with -32602 invalid argument", status: 401, code: -32602, message: "invalid argument 0: hex string has length 3, want 40 for common.Address"},
			{name: "200 with -32600 Invalid Request and invalid api key", status: 200, code: -32600, message: "Invalid Request: invalid api key"},
		} {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"eth_blockNumber","params":[],"id":1}`))
				nr := common.NewNormalizedResponse().WithRequest(req)
				r := &http.Response{StatusCode: tc.status, Header: http.Header{}}
				jr := common.MustNewJsonRpcResponse(1, nil, common.NewErrJsonRpcExceptionExternal(tc.code, tc.message, ""))

				err := ExtractJsonRpcError(r, nr, jr, nil)
				if !common.HasErrorCode(err, common.ErrCodeEndpointUnauthorized) {
					t.Fatalf("expected ErrEndpointUnauthorized, got %T: %v", err, err)
				}
				if !common.IsRetryableTowardNetwork(err) {
					t.Fatalf("ErrEndpointUnauthorized must remain retryable toward network (err=%v)", err)
				}
			})
		}
	})

	t.Run("non-batch -32600 Invalid Request on HTTP 200 preserves server-side fallback", func(t *testing.T) {
		t.Parallel()
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"eth_blockNumber","params":[],"id":1}`))
		nr := common.NewNormalizedResponse().WithRequest(req)
		r := &http.Response{StatusCode: 200, Header: http.Header{}}
		jr := common.MustNewJsonRpcResponse(1, nil, common.NewErrJsonRpcExceptionExternal(-32600, "Invalid Request", ""))

		err := ExtractJsonRpcError(r, nr, jr, nil)
		if !common.HasErrorCode(err, common.ErrCodeEndpointServerSideException) {
			t.Fatalf("expected ErrEndpointServerSideException for non-batch -32600, got %T: %v", err, err)
		}
		if !common.IsRetryableTowardNetwork(err) {
			t.Fatalf("non-batch -32600 must remain retryable toward network (err=%v)", err)
		}
	})

	t.Run("HTTP 5xx with -32602 invalid argument does not become terminal", func(t *testing.T) {
		t.Parallel()
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"eth_call","params":[{"to":"0xbad"},"latest"],"id":1}`))
		nr := common.NewNormalizedResponse().WithRequest(req)
		r := &http.Response{StatusCode: 502, Header: http.Header{}}
		jr := common.MustNewJsonRpcResponse(1, nil, common.NewErrJsonRpcExceptionExternal(-32602, "invalid argument 0: hex string has length 3, want 40 for common.Address", ""))

		err := ExtractJsonRpcError(r, nr, jr, nil)
		if !common.IsRetryableTowardNetwork(err) {
			t.Fatalf("HTTP 502 with -32602 must stay retryable toward network (err=%v)", err)
		}
	})
}

func TestExtractJsonRpcError_PluralDisabledFeatures(t *testing.T) {
	t.Parallel()

	t.Run("plural disabled custom tracer fails over across upstreams without marking method unsupported", func(t *testing.T) {
		t.Parallel()
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"debug_traceBlockByNumber","params":["0x1",{"tracer":"{}"}],"id":1}`))
		nr := common.NewNormalizedResponse().WithRequest(req)
		r := &http.Response{StatusCode: 200, Header: http.Header{}}
		jr := common.MustNewJsonRpcResponse(1, nil, common.NewErrJsonRpcExceptionExternal(-32612, "Custom tracers are disabled by default", ""))

		err := ExtractJsonRpcError(r, nr, jr, nil)
		if !common.HasErrorCode(err, common.ErrCodeEndpointClientSideException) {
			t.Fatalf("expected ErrEndpointClientSideException, got %T: %v", err, err)
		}
		if common.HasErrorCode(err, common.ErrCodeEndpointUnsupported) {
			t.Fatalf("must not classify custom-tracer disablement as ErrEndpointUnsupported (would auto-ignore built-in tracers)")
		}
		if !common.IsExplicitlyRetryableTowardNetwork(err) {
			t.Fatalf("expected explicitly retryable toward network for single-pass failover (err=%v)", err)
		}
	})

	t.Run("method-prefixed disabled custom tracer still avoids auto-ignoring whole debug method", func(t *testing.T) {
		t.Parallel()
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"debug_traceBlockByNumber","params":["0x1",{"tracer":"{}"}],"id":1}`))
		nr := common.NewNormalizedResponse().WithRequest(req)
		r := &http.Response{StatusCode: 200, Header: http.Header{}}
		jr := common.MustNewJsonRpcResponse(1, nil, common.NewErrJsonRpcExceptionExternal(-32612, "Method debug_traceBlockByNumber: custom tracers are disabled", ""))

		err := ExtractJsonRpcError(r, nr, jr, nil)
		if !common.HasErrorCode(err, common.ErrCodeEndpointClientSideException) {
			t.Fatalf("expected ErrEndpointClientSideException, got %T: %v", err, err)
		}
		if common.HasErrorCode(err, common.ErrCodeEndpointUnsupported) {
			t.Fatalf("must not auto-ignore debug_traceBlockByNumber when only custom tracers are disabled")
		}
		if !common.IsExplicitlyRetryableTowardNetwork(err) {
			t.Fatalf("expected single-pass failover toward network (err=%v)", err)
		}
	})

	t.Run("plural disabled methods classify as ErrEndpointUnsupported case-insensitively", func(t *testing.T) {
		t.Parallel()
		for _, msg := range []string{
			"Debug methods are disabled on this node",
			"DEBUG METHODS ARE DISABLED",
			"debug modules are disabled",
		} {
			req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"debug_traceBlockByNumber","params":["0x1",{"tracer":"callTracer"}],"id":1}`))
			nr := common.NewNormalizedResponse().WithRequest(req)
			r := &http.Response{StatusCode: 200, Header: http.Header{}}
			jr := common.MustNewJsonRpcResponse(1, nil, common.NewErrJsonRpcExceptionExternal(-32612, msg, ""))

			err := ExtractJsonRpcError(r, nr, jr, nil)
			if !common.HasErrorCode(err, common.ErrCodeEndpointUnsupported) {
				t.Fatalf("msg=%q: expected ErrEndpointUnsupported, got %T: %v", msg, err, err)
			}
		}
	})

	t.Run("explicit -32601 unsupported code is not shadowed by plural disabled rule", func(t *testing.T) {
		t.Parallel()
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"debug_traceBlockByNumber","params":["0x1"],"id":1}`))
		nr := common.NewNormalizedResponse().WithRequest(req)
		r := &http.Response{StatusCode: 200, Header: http.Header{}}
		jr := common.MustNewJsonRpcResponse(1, nil, common.NewErrJsonRpcExceptionExternal(-32601, "Debug APIs are disabled", ""))

		err := ExtractJsonRpcError(r, nr, jr, nil)
		if !common.HasErrorCode(err, common.ErrCodeEndpointUnsupported) {
			t.Fatalf("expected ErrEndpointUnsupported for -32601, got %T: %v", err, err)
		}
	})

	t.Run("state overrides and block/transaction tracers are not misclassified as ErrEndpointMissingData", func(t *testing.T) {
		t.Parallel()
		for _, msg := range []string{
			"State overrides are disabled",
			"Block tracers are disabled",
			"Transaction tracers are disabled",
			"State diffs are disabled",
		} {
			req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001"},"latest"],"id":1}`))
			nr := common.NewNormalizedResponse().WithRequest(req)
			r := &http.Response{StatusCode: 200, Header: http.Header{}}
			jr := common.MustNewJsonRpcResponse(1, nil, common.NewErrJsonRpcExceptionExternal(-32602, msg, ""))

			err := ExtractJsonRpcError(r, nr, jr, nil)
			if common.HasErrorCode(err, common.ErrCodeEndpointMissingData) {
				t.Fatalf("msg=%q: must not classify as ErrEndpointMissingData", msg)
			}
			if !common.HasErrorCode(err, common.ErrCodeEndpointClientSideException) {
				t.Fatalf("msg=%q: expected ErrEndpointClientSideException, got %T: %v", msg, err, err)
			}
			if !common.IsExplicitlyRetryableTowardNetwork(err) {
				t.Fatalf("msg=%q: expected single-pass failover toward network", msg)
			}
		}
	})

	t.Run("disabled transaction types are non-retryable client errors and never missing data", func(t *testing.T) {
		t.Parallel()
		for _, msg := range []string{
			"Legacy transactions are disabled",
			"Blob transactions are disabled",
			"Unprotected transactions are disabled",
		} {
			req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"eth_sendRawTransaction","params":["0x01"],"id":1}`))
			nr := common.NewNormalizedResponse().WithRequest(req)
			r := &http.Response{StatusCode: 200, Header: http.Header{}}
			jr := common.MustNewJsonRpcResponse(1, nil, common.NewErrJsonRpcExceptionExternal(-32000, msg, ""))

			err := ExtractJsonRpcError(r, nr, jr, nil)
			if common.HasErrorCode(err, common.ErrCodeEndpointMissingData) {
				t.Fatalf("msg=%q: must not classify as ErrEndpointMissingData", msg)
			}
			if !common.HasErrorCode(err, common.ErrCodeEndpointClientSideException) {
				t.Fatalf("msg=%q: expected ErrEndpointClientSideException, got %T: %v", msg, err, err)
			}
			if common.IsRetryableTowardNetwork(err) {
				t.Fatalf("msg=%q: must not be retried or replayed across upstreams (err=%v)", msg, err)
			}
		}
	})

	t.Run("word-boundary check ignores words merely ending in are", func(t *testing.T) {
		t.Parallel()
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"eth_call","params":[],"id":1}`))
		nr := common.NewNormalizedResponse().WithRequest(req)
		r := &http.Response{StatusCode: 200, Header: http.Header{}}
		jr := common.MustNewJsonRpcResponse(1, nil, common.NewErrJsonRpcExceptionExternal(-32000, "middleware disabled temporarily", ""))

		err := ExtractJsonRpcError(r, nr, jr, nil)
		if common.HasErrorCode(err, common.ErrCodeEndpointClientSideException) {
			t.Fatalf("unanchored suffix 'middleware disabled' must not trigger plural disabled client error (got %T: %v)", err, err)
		}
	})
}

func TestGetVendorSpecificErrorIfAny_RespondingUpstreamAndNilSafety(t *testing.T) {
	t.Parallel()

	t.Run("uses responding upstream rather than overwritten req.LastUpstream", func(t *testing.T) {
		t.Parallel()
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"debug_traceBlockByNumber","params":["0x1",{"tracer":"{}"}],"id":1}`))
		otherVendor := &stubErrorVendor{err: common.NewErrEndpointUnsupported(fmt.Errorf("wrong vendor rule"))}
		respondingVendor := &stubErrorVendor{err: nil}
		otherUp := &stubErrorUpstream{vendor: otherVendor}
		respondingUp := &stubErrorUpstream{vendor: respondingVendor}

		// Simulate a concurrent hedge/sweep leg overwriting req.LastUpstream before
		// respondingUp's error response is normalized.
		req.SetLastUpstream(otherUp)
		nr := common.NewNormalizedResponse().WithRequest(req).SetUpstream(respondingUp)
		r := &http.Response{StatusCode: 200, Header: http.Header{}}
		jr := common.MustNewJsonRpcResponse(1, nil, common.NewErrJsonRpcExceptionExternal(-32612, "Custom tracers are disabled by default", ""))

		err := ExtractJsonRpcError(r, nr, jr, respondingUp)
		if !common.HasErrorCode(err, common.ErrCodeEndpointClientSideException) {
			t.Fatalf("expected generic ErrEndpointClientSideException from respondingUp, got %T: %v", err, err)
		}
		if common.HasErrorCode(err, common.ErrCodeEndpointUnsupported) {
			t.Fatalf("must not apply otherUp's vendor error normalizer to respondingUp's response")
		}
	})

	t.Run("falls back to nr.Upstream when explicit upstream parameter is nil", func(t *testing.T) {
		t.Parallel()
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"eth_call","params":[],"id":1}`))
		otherVendor := &stubErrorVendor{err: common.NewErrEndpointUnsupported(fmt.Errorf("wrong vendor"))}
		expectedErr := common.NewErrEndpointCapacityExceeded(fmt.Errorf("nr vendor rule"))
		respondingUp := &stubErrorUpstream{vendor: &stubErrorVendor{err: expectedErr}}
		req.SetLastUpstream(&stubErrorUpstream{vendor: otherVendor})
		nr := common.NewNormalizedResponse().WithRequest(req).SetUpstream(respondingUp)
		r := &http.Response{StatusCode: 200, Header: http.Header{}}
		jr := common.MustNewJsonRpcResponse(1, nil, common.NewErrJsonRpcExceptionExternal(-32000, "some error", ""))

		err := ExtractJsonRpcError(r, nr, jr, nil)
		if !common.HasErrorCode(err, common.ErrCodeEndpointCapacityExceeded) {
			t.Fatalf("expected nr.Upstream() vendor error, got %T: %v", err, err)
		}
	})

	t.Run("nil NormalizedResponse does not panic", func(t *testing.T) {
		t.Parallel()
		r := &http.Response{StatusCode: 200, Header: http.Header{}}
		jr := common.MustNewJsonRpcResponse(1, nil, common.NewErrJsonRpcExceptionExternal(-32612, "Custom tracers are disabled by default", ""))
		err := ExtractJsonRpcError(r, nil, jr, nil)
		if !common.HasErrorCode(err, common.ErrCodeEndpointClientSideException) {
			t.Fatalf("expected ErrEndpointClientSideException with nil nr, got %T: %v", err, err)
		}
	})
}

func TestExtractJsonRpcError_SimulateBlockGasLimitAndBaseFeeCap(t *testing.T) {
	t.Parallel()

	t.Run("eth_simulateV1 -38015 reth wording beats vendor and capacity limit-exceeded rules", func(t *testing.T) {
		t.Parallel()
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"eth_simulateV1","params":[],"id":1}`))
		vendorCap := &stubErrorVendor{err: common.NewErrEndpointCapacityExceeded(fmt.Errorf("vendor limit exceeded"))}
		up := &stubErrorUpstream{vendor: vendorCap}
		nr := common.NewNormalizedResponse().WithRequest(req).SetUpstream(up)
		r := &http.Response{StatusCode: 200, Header: http.Header{}}
		jr := common.MustNewJsonRpcResponse(1, nil, common.NewErrJsonRpcExceptionExternal(-38015, "Block gas limit exceeded by the block's transactions", ""))

		err := ExtractJsonRpcError(r, nr, jr, up)
		if !common.HasErrorCode(err, common.ErrCodeEndpointExecutionException) {
			t.Fatalf("expected ErrEndpointExecutionException, got %T: %v", err, err)
		}
		if common.IsRetryableTowardNetwork(err) || common.IsRetryableTowardsUpstream(err) {
			t.Fatalf("expected -38015 non-retryable, got %v", err)
		}
		var jre *common.ErrJsonRpcExceptionInternal
		if !errors.As(err, &jre) || jre.NormalizedCode() != -38015 || jre.OriginalCode() != -38015 {
			t.Fatalf("expected preserved code -38015, got %#v", jre)
		}
	})

	t.Run("eth_simulateV1 -38015 geth wording is non-retryable execution exception", func(t *testing.T) {
		t.Parallel()
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"eth_simulateV1","params":[],"id":1}`))
		nr := common.NewNormalizedResponse().WithRequest(req)
		r := &http.Response{StatusCode: 200, Header: http.Header{}}
		jr := common.MustNewJsonRpcResponse(1, nil, common.NewErrJsonRpcExceptionExternal(-38015, "block gas limit reached: remaining: 100, required: 200", ""))

		err := ExtractJsonRpcError(r, nr, jr, nil)
		if !common.HasErrorCode(err, common.ErrCodeEndpointExecutionException) {
			t.Fatalf("expected ErrEndpointExecutionException, got %T: %v", err, err)
		}
		if common.IsRetryableTowardNetwork(err) || common.IsRetryableTowardsUpstream(err) {
			t.Fatalf("expected -38015 non-retryable, got %v", err)
		}
		var jre *common.ErrJsonRpcExceptionInternal
		if !errors.As(err, &jre) || jre.NormalizedCode() != -38015 || jre.OriginalCode() != -38015 {
			t.Fatalf("expected preserved code -38015, got %#v", jre)
		}
	})

	t.Run("less than block base fee on eth_call is non-retryable execution exception", func(t *testing.T) {
		t.Parallel()
		for _, msg := range []string{
			"max fee per gas less than block base fee: address 0x1, maxFeePerGas: 1, baseFee: 2",
			"fee cap less than block base fee",
		} {
			req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"eth_call","params":[],"id":1}`))
			nr := common.NewNormalizedResponse().WithRequest(req)
			r := &http.Response{StatusCode: 200, Header: http.Header{}}
			jr := common.MustNewJsonRpcResponse(1, nil, common.NewErrJsonRpcExceptionExternal(-32000, msg, ""))

			err := ExtractJsonRpcError(r, nr, jr, nil)
			if !common.HasErrorCode(err, common.ErrCodeEndpointExecutionException) {
				t.Fatalf("msg=%q: expected ErrEndpointExecutionException, got %T: %v", msg, err, err)
			}
			if common.IsRetryableTowardNetwork(err) || common.IsRetryableTowardsUpstream(err) {
				t.Fatalf("msg=%q: expected non-retryable on eth_call, got %v", msg, err)
			}
		}
	})

	t.Run("less than block base fee on eth_sendRawTransaction stays retryable toward network", func(t *testing.T) {
		t.Parallel()
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"eth_sendRawTransaction","params":["0x01"],"id":1}`))
		nr := common.NewNormalizedResponse().WithRequest(req)
		r := &http.Response{StatusCode: 200, Header: http.Header{}}
		jr := common.MustNewJsonRpcResponse(1, nil, common.NewErrJsonRpcExceptionExternal(-32000, "max fee per gas less than block base fee", ""))

		err := ExtractJsonRpcError(r, nr, jr, nil)
		if !common.HasErrorCode(err, common.ErrCodeEndpointExecutionException) {
			t.Fatalf("expected ErrEndpointExecutionException, got %T: %v", err, err)
		}
		if !common.IsRetryableTowardNetwork(err) {
			t.Fatalf("expected retryable toward network on eth_sendRawTransaction, got %v", err)
		}
	})
}

type stubErrorVendor struct {
	common.Vendor
	err error
}

func (v *stubErrorVendor) GetVendorSpecificErrorIfAny(_ *common.NormalizedRequest, _ *http.Response, _ interface{}, _ map[string]interface{}) error {
	return v.err
}

type stubErrorUpstream struct {
	common.Upstream
	vendor common.Vendor
}

func (u *stubErrorUpstream) Vendor() common.Vendor { return u.vendor }

func TestExtractJsonRpcError_SendRawTxCaseInsensitiveAndMalformed(t *testing.T) {
	t.Parallel()

	t.Run("case-insensitive insufficient funds/balance stays terminal on sendRawTransaction", func(t *testing.T) {
		t.Parallel()
		for _, msg := range []string{
			"Insufficient funds for gas * price + value",
			"Insufficient balance",
			"Reserve balance violation",
		} {
			req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"eth_sendRawTransaction","params":["0x01"],"id":1}`))
			nr := common.NewNormalizedResponse().WithRequest(req)
			r := &http.Response{StatusCode: 200, Header: http.Header{}}
			jr := common.MustNewJsonRpcResponse(1, nil, common.NewErrJsonRpcExceptionExternal(-32000, msg, ""))

			err := ExtractJsonRpcError(r, nr, jr, nil)
			if !common.HasErrorCode(err, common.ErrCodeEndpointExecutionException) {
				t.Fatalf("msg=%q: expected ErrEndpointExecutionException, got %T: %v", msg, err, err)
			}
			if common.IsRetryableTowardNetwork(err) || common.IsRetryableTowardsUpstream(err) {
				t.Fatalf("msg=%q: expected non-retryable, got %v", msg, err)
			}
		}
	})

	t.Run("case-insensitive gas limits and node-local fee rejections normalize as execution exceptions", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			code    int
			message string
		}{
			{-32000, "Out of gas"},
			{-32000, "Gas too low"},
			{-32000, "Gas limit too low"},
			{-32000, "Intrinsic gas too low"},
			{-32000, "Gas required exceeds allowance (0)"},
			{-32000, "Tx fee (10.0 ether) exceeds the configured cap (1.0 ether)"},
			{-32000, ": insufficient fee"},
			{-32000, "invalid gas price. It must be set to value greater than or equal to baseFee"},
		} {
			req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"eth_sendRawTransaction","params":["0x01"],"id":1}`))
			nr := common.NewNormalizedResponse().WithRequest(req)
			r := &http.Response{StatusCode: 200, Header: http.Header{}}
			jr := common.MustNewJsonRpcResponse(1, nil, common.NewErrJsonRpcExceptionExternal(tc.code, tc.message, ""))

			err := ExtractJsonRpcError(r, nr, jr, nil)
			if !common.HasErrorCode(err, common.ErrCodeEndpointExecutionException) {
				t.Fatalf("msg=%q: expected ErrEndpointExecutionException, got %T: %v", tc.message, err, err)
			}
			if common.IsRetryableTowardsUpstream(err) {
				t.Fatalf("msg=%q: expected non-retryable toward same upstream, got %v", tc.message, err)
			}
			if !common.IsRetryableTowardNetwork(err) {
				t.Fatalf("msg=%q: expected retryable toward other upstreams on eth_sendRawTransaction, got %v", tc.message, err)
			}
		}
	})

	t.Run("deterministic malformed raw transaction and decoding rejections are terminal client-side", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			code    int
			message string
		}{
			{-32000, "Invalid RLP."},
			{-32602, "Transaction decoding error"},
			{-32602, "failed to decode signed transaction"},
			{-32602, "failed to decode transaction"},
			{-32600, "reading transaction object failed - rawTx: 0x00"},
			{-32600, "couldn't get address from rawTx: error getting from"},
			{-32000, "Transaction signature is invalid"},
			{-32000, "invalid signature"},
		} {
			req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"eth_sendRawTransaction","params":["0x00"],"id":1}`))
			nr := common.NewNormalizedResponse().WithRequest(req)
			r := &http.Response{StatusCode: 200, Header: http.Header{}}
			jr := common.MustNewJsonRpcResponse(1, nil, common.NewErrJsonRpcExceptionExternal(tc.code, tc.message, ""))

			err := ExtractJsonRpcError(r, nr, jr, nil)
			if !common.HasErrorCode(err, common.ErrCodeEndpointClientSideException) {
				t.Fatalf("msg=%q: expected ErrEndpointClientSideException, got %T: %v", tc.message, err, err)
			}
			if common.IsRetryableTowardNetwork(err) || common.IsRetryableTowardsUpstream(err) {
				t.Fatalf("msg=%q: expected terminal non-retryable, got %v", tc.message, err)
			}
		}
	})

	t.Run("HTTP 401/403 invalid signature stays ErrEndpointUnauthorized", func(t *testing.T) {
		t.Parallel()
		for _, status := range []int{401, 403} {
			req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"eth_sendRawTransaction","params":["0x00"],"id":1}`))
			nr := common.NewNormalizedResponse().WithRequest(req)
			r := &http.Response{StatusCode: status, Header: http.Header{}}
			jr := common.MustNewJsonRpcResponse(1, nil, common.NewErrJsonRpcExceptionExternal(-32000, "Invalid signature", ""))

			err := ExtractJsonRpcError(r, nr, jr, nil)
			if !common.HasErrorCode(err, common.ErrCodeEndpointUnauthorized) {
				t.Fatalf("status=%d: expected ErrEndpointUnauthorized, got %T: %v", status, err, err)
			}
		}
	})

	t.Run("non-sendRawTransaction bare invalid signature does not classify as malformed tx", func(t *testing.T) {
		t.Parallel()
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","method":"eth_call","params":[],"id":1}`))
		nr := common.NewNormalizedResponse().WithRequest(req)
		r := &http.Response{StatusCode: 200, Header: http.Header{}}
		jr := common.MustNewJsonRpcResponse(1, nil, common.NewErrJsonRpcExceptionExternal(-32000, "invalid signature", ""))

		err := ExtractJsonRpcError(r, nr, jr, nil)
		if common.HasErrorCode(err, common.ErrCodeEndpointClientSideException) {
			t.Fatalf("expected eth_call bare invalid signature not to match sendRawTransaction client-side rule, got %v", err)
		}
	})
}
