package evm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	bdscommon "github.com/blockchain-data-standards/manifesto/common"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/util"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func init() {
	_ = (&bdscommon.ErrorDetails{}).ProtoReflect().Descriptor()
}

// ErrNullRound is the cause eRPC gives an upstream's answer that the
// height it was asked has no block: a Filecoin null round. Lotus answers
// it with code 12, "requested epoch was a null round (N)", data N; a
// future epoch is code 1 and no null round. It is classified as a
// permanent missing-data verdict: retryable across upstreams once (another
// branch or a fresher node on "latest" may hold a block), never retried
// against the same upstream or after a delay, consensus-valid, and never a
// circuit-breaker or health-score failure. The answer reaches clients as
// the upstream sent it; this cause is the one place that recognises it, so
// no reader matches its text (NullRoundOf).
type ErrNullRound struct{ Epoch uint64 }

func (e *ErrNullRound) Error() string { return fmt.Sprintf("epoch %d is a null round", e.Epoch) }

// NullRoundOf is the epoch an upstream answered is a null round, through
// any wrapping, a sweep's per-upstream errors included.
func NullRoundOf(err error) (uint64, bool) {
	var nr *ErrNullRound
	if errors.As(err, &nr) {
		return nr.Epoch, true
	}
	return 0, false
}

// lotusNullRound is Lotus's code for a null round (ErrNullRound).
const lotusNullRound common.JsonRpcErrorNumber = 12

// nullRoundEpoch recognises Lotus's null-round answer: its code, its
// message, and the epoch in its data, else in its message.
func nullRoundEpoch(code common.JsonRpcErrorNumber, err *common.ErrJsonRpcExceptionExternal) (uint64, bool) {
	if code != lotusNullRound || !strings.HasPrefix(err.Message, "requested epoch was a null round") {
		return 0, false
	}
	switch d := err.Data.(type) {
	case float64:
		if d >= 0 && d == float64(uint64(d)) {
			return uint64(d), true
		}
	case json.Number:
		if n, perr := strconv.ParseUint(string(d), 10, 64); perr == nil {
			return n, true
		}
	}
	var n uint64
	if _, serr := fmt.Sscanf(err.Message, "requested epoch was a null round (%d)", &n); serr == nil {
		return n, true
	}
	return 0, false
}

// reth prints a revert as Debug text in the message and sends no "data" field.
var rethRevertError = regexp.MustCompile(`RevertError \{ output: (?:Some\((0x[0-9a-fA-F]*)\)|None) \}`)

func ExtractJsonRpcError(r *http.Response, nr *common.NormalizedResponse, jr *common.JsonRpcResponse, upstream common.Upstream) error {
	if (jr != nil && jr.Error != nil) || r.StatusCode > 299 {
		var details map[string]interface{} = make(map[string]interface{})
		details["statusCode"] = r.StatusCode
		details["headers"] = util.ExtractUsefulHeaders(r)

		var err *common.ErrJsonRpcExceptionExternal
		if jr != nil && jr.Error != nil {
			err = jr.Error
			if ver := getVendorSpecificErrorIfAny(r, nr, jr, details); ver != nil {
				return ver
			}
		} else {
			err = common.NewErrJsonRpcExceptionExternal(
				int(common.JsonRpcErrorServerSideException),
				fmt.Sprintf("unexpected http failure with status code %d", r.StatusCode),
				"",
			)
		}

		code := common.JsonRpcErrorNumber(err.Code)
		msg := err.Message

		switch err.Data.(type) {
		case string:
			s := err.Data.(string)
			if s != "" {
				// Some providers such as Alchemy prefix the data with this string
				// we omit this prefix for standardization.
				if strings.HasPrefix(s, "Reverted ") {
					details["data"] = s[9:]
				} else {
					details["data"] = s
				}

				// Add the data to the message for text-based checks below
				msg += " Data: " + s
			}
		default:
			// Absent "data" unmarshals to a nil interface; appending it would
			// turn e.g. Monad's bare "rejected" into "rejected Data: <nil>" and
			// silently break every whole-message (equality/suffix) check below.
			if err.Data != nil {
				// passthrough error data as is
				details["data"] = err.Data

				// Add the data as string to the message for text-based checks below
				msg += " Data: " + fmt.Sprintf("%v", err.Data)
			}
		}

		if epoch, ok := nullRoundEpoch(code, err); ok {
			md := common.NewErrEndpointMissingData(
				common.NewErrJsonRpcExceptionInternal(int(code), code, err.Message, &ErrNullRound{Epoch: epoch}, details),
				upstream,
			)
			if me, ok := md.(*common.ErrEndpointMissingData); ok {
				me.WithPermanentMissingData(true)
			}
			return md
		}

		//----------------------------------------------------------------
		// "Request-too-large / range-too-large" errors
		//----------------------------------------------------------------

		if strings.Contains(msg, "Try with this block range") ||
			strings.Contains(msg, "block range is too wide") ||
			strings.Contains(msg, "this block range should work") ||
			strings.Contains(msg, "range too large") ||
			strings.Contains(msg, "exceeds the range") ||
			strings.Contains(msg, "max block range") ||
			strings.Contains(msg, "Max range") ||
			strings.Contains(msg, "logs over more") ||
			strings.Contains(msg, "response size should not") ||
			strings.Contains(msg, "returned more than") ||
			strings.Contains(msg, "exceeds max results") ||
			strings.Contains(msg, "range is too large") ||
			strings.Contains(msg, "too large, max is") ||
			strings.Contains(msg, "response too large") ||
			strings.Contains(msg, "query exceeds limit") ||
			strings.Contains(msg, "limit the query to") ||
			strings.Contains(msg, "maximum block range") ||
			strings.Contains(msg, "range limit exceeded") ||
			strings.Contains(msg, "too many results") ||
			strings.Contains(msg, "try paginating") ||
			(strings.Contains(msg, "maximum") && strings.Contains(msg, "blocks distance")) ||
			strings.Contains(msg, "eth_getLogs is limited") ||
			// Chainstack (-32602) and Filecoin (-32005); as a client or capacity
			// error the first stopped the sweep and the second never split.
			strings.Contains(msg, "block range exceeds") ||
			// thirdweb (-32005).
			strings.Contains(msg, "number of requested blocks") ||
			// jsonrpsee — which reth and everything built on it uses — rejects an
			// oversized response body with "Response is too big" and carries the
			// byte cap in Data ("Exceeded max limit of 167772160"). That is a SIZE
			// complaint, so narrowing the block range is exactly the right remedy
			// and the eth_getLogs / trace_filter splitters already know how. It
			// matched none of the range-shaped phrases above, so it fell through to
			// a generic server-side exception, which does not split and surfaces to
			// the caller as a hard failure.
			//
			// Matched on "is too big" rather than the full sentence so a reworded
			// subject ("Result is too big") still lands here, and deliberately NOT
			// on the Data prefix "Exceeded max limit of" — that phrasing is not
			// specific to size and would swallow rate/quota complaints.
			strings.Contains(msg, "is too big") {
			return common.NewErrEndpointRequestTooLarge(
				common.NewErrJsonRpcExceptionInternal(
					int(code),
					common.JsonRpcErrorEvmLargeRange,
					fmt.Sprintf("request exceeded max allowed range: %s", err.Message),
					nil,
					details,
				),
				common.EvmBlockRangeTooLarge,
			)
		} else if strings.Contains(msg, "specify less number of address") ||
			// Alchemy/DRPC: "exceed max addresses or topics per search position"
			strings.Contains(msg, "addresses or topics per search position") ||
			// Infura: "This query contains N filters. The current limit is 5000."
			(strings.Contains(msg, "filters") && strings.Contains(msg, "current limit is")) {
			return common.NewErrEndpointRequestTooLarge(
				common.NewErrJsonRpcExceptionInternal(
					int(code),
					common.JsonRpcErrorEvmLargeRange,
					fmt.Sprintf("request exceeded max allowed addresses: %s", err.Message),
					nil,
					details,
				),
				common.EvmAddressesTooLarge,
			)
		}

		//----------------------------------------------------------------
		// "Capacity-exceeded / rate-limiting / billing" errors
		//----------------------------------------------------------------

		// OP Stack sequencer per-sender rate limit: all providers route to the
		// same sequencer, so retrying on a different upstream is futile.
		if strings.Contains(msg, "sender is over rate limit") {
			capErr := common.NewErrEndpointCapacityExceeded(
				common.NewErrJsonRpcExceptionInternal(
					int(code),
					common.JsonRpcErrorCapacityExceeded,
					err.Message,
					nil,
					details,
				),
			)
			if re, ok := capErr.(common.RetryableError); ok {
				return re.WithRetryableTowardNetwork(false)
			}
			return capErr
		}

		// jsonrpsee per-connection eth_subscribe cap (reth -32006): a full socket, not an unhealthy upstream.
		if strings.Contains(msg, "Too many subscriptions") {
			return common.NewErrEndpointCapacityExceeded(
				common.NewErrJsonRpcExceptionInternal(
					int(code),
					common.JsonRpcErrorCapacityExceeded,
					err.Message,
					nil,
					details,
				),
			)
		}

		if r.StatusCode == 402 ||
			strings.Contains(msg, "reached the free tier") ||
			strings.Contains(msg, "Monthly capacity limit") ||
			strings.Contains(msg, "limit for your current plan") ||
			strings.Contains(msg, "/billing") {
			// Specific billing-tier exhaustion or subscription limit
			return common.NewErrEndpointBillingIssue(
				common.NewErrJsonRpcExceptionInternal(
					int(code),
					common.JsonRpcErrorCapacityExceeded,
					err.Message,
					nil,
					details,
				),
			)
		} else if r.StatusCode == 429 ||
			// -32005 is the vendors' "limit exceeded" code, sent with any
			// HTTP status; range and billing refusals that share it matched above.
			code == common.JsonRpcErrorCapacityExceeded ||
			strings.Contains(msg, "compute units") ||
			strings.Contains(msg, "requests limited to") ||
			strings.Contains(msg, "has exceeded") ||
			strings.Contains(msg, "Exceeded the quota") ||
			strings.Contains(msg, "Too many requests") ||
			strings.Contains(msg, "Too Many Requests") ||
			strings.Contains(msg, "under too much load") ||
			strings.Contains(msg, "request limit reached") ||
			strings.Contains(msg, "No server available") ||
			strings.Contains(msg, "reached the quota") ||
			strings.Contains(msg, "upgrade your tier") ||
			strings.Contains(msg, "rate limit") ||
			strings.Contains(msg, "too many requests") ||
			strings.Contains(msg, "limit exceeded") {
			return common.NewErrEndpointCapacityExceeded(
				common.NewErrJsonRpcExceptionInternal(
					int(code),
					common.JsonRpcErrorCapacityExceeded,
					err.Message,
					nil,
					details,
				),
			)
		}

		//----------------------------------------------------------------
		// "Block tag" errors (pending/finalized/safe not supported)
		//----------------------------------------------------------------

		isExplicitBlockTagErr := strings.Contains(msg, "pending block is not available") ||
			strings.Contains(msg, "pending block not found") ||
			strings.Contains(msg, "Pending block not found") ||
			strings.Contains(msg, "safe block not found") ||
			strings.Contains(msg, "Safe block not found") ||
			strings.Contains(msg, "finalized block not found") ||
			strings.Contains(msg, "Finalized block not found") ||
			strings.Contains(msg, "finalized is not a supported") ||
			strings.Contains(msg, "pending is not a supported") ||
			strings.Contains(msg, "safe is not a supported") ||
			strings.Contains(msg, "not a supported commitment")
		if isExplicitBlockTagErr || strings.Contains(msg, "malformed blocknumber") {
			// by default, we retry this type of client-side exception as other upstreams might
			// have/support this specific block tag data. Only opt into immediate full-sweep
			// failover when the message explicitly identifies a block-tag incompatibility or
			// the request confirms a valid compatibility-sensitive selector was rejected.
			clientErr := common.NewErrEndpointClientSideException(
				common.NewErrJsonRpcExceptionInternal(
					int(code),
					common.JsonRpcErrorClientSideException,
					err.Message,
					nil,
					details,
				),
			)
			var req *common.NormalizedRequest
			if nr != nil {
				req = nr.Request()
			}
			if isExplicitBlockTagErr || isBlockSelectorCompatibilityRejection(req, strings.ToLower(msg)) {
				return clientErr.WithRetryableTowardNetwork(true)
			}
			return clientErr
		}

		//----------------------------------------------------------------
		// "Known missing data" errors
		//----------------------------------------------------------------

		if IsMissingDataError(err) {
			return common.NewErrEndpointMissingData(
				common.NewErrJsonRpcExceptionInternal(
					int(code),
					common.JsonRpcErrorMissingData,
					err.Message,
					nil,
					details,
				),
				upstream,
			)
		}

		// HyperEVM read precompiles (0x…0800 onwards) execute against HyperCore
		// state for the requested block. Many nodes hold that state only for
		// their live tip; for any other block they answer
		//   -32003 "out of gas: gas exhausted during precompiled contract execution: <rpc gas cap>"
		// while a node that holds the state answers the same call. This is a
		// data gap on the node, not an execution result, so it must not reach
		// the generic "out of gas" branch below, which returns it to the caller
		// as a final execution exception. eth_sendRawTransaction keeps its
		// existing transaction-rejected handling.
		if strings.Contains(msg, "gas exhausted during precompiled contract execution") {
			isSendRawTx := false
			if nr != nil && nr.Request() != nil {
				m, _ := nr.Request().Method()
				isSendRawTx = strings.EqualFold(m, "eth_sendRawTransaction")
			}
			if !isSendRawTx {
				return common.NewErrEndpointMissingData(
					common.NewErrJsonRpcExceptionInternal(
						int(code),
						common.JsonRpcErrorMissingData,
						err.Message,
						nil,
						details,
					),
					upstream,
				)
			}
		}

		//----------------------------------------------------------------
		// "Timeouts / node-level" errors
		//----------------------------------------------------------------

		if strings.Contains(msg, "execution timeout") {
			return common.NewErrEndpointServerSideException(
				common.NewErrJsonRpcExceptionInternal(
					int(code),
					common.JsonRpcErrorNodeTimeout,
					err.Message,
					nil,
					details,
				),
				nil,
				r.StatusCode,
			)
		}

		//----------------------------------------------------------------
		// "EVM reverts and execution" errors
		//----------------------------------------------------------------
		rethRevert := rethRevertError.FindStringSubmatch(msg)
		if len(rethRevert) > 1 && rethRevert[1] != "" && details["data"] == nil {
			details["data"] = rethRevert[1]
		}
		if rethRevert != nil ||
			strings.Contains(msg, "reverted") ||
			strings.Contains(msg, "VM execution error") ||
			strings.Contains(msg, "transaction: revert") ||
			strings.Contains(msg, "VM Exception") ||
			strings.Contains(strings.ToLower(msg), "intrinsic gas too high") {
			execErr := common.NewErrEndpointExecutionException(
				common.NewErrJsonRpcExceptionInternal(
					int(code),
					common.JsonRpcErrorEvmReverted,
					err.Message,
					nil,
					details,
				),
			)
			// For eth_sendRawTransaction, execution reverted is retryable toward other upstreams
			// because different providers may have different simulation/pre-check behavior
			if nr != nil && nr.Request() != nil {
				if m, _ := nr.Request().Method(); strings.ToLower(m) == "eth_sendrawtransaction" {
					if re, ok := execErr.(common.RetryableError); ok {
						return re.WithRetryableTowardNetwork(true)
					}
				}
			}
			return execErr
		}
		// Aurora (Borealis engine) answers debug_trace* with -32603 for
		// per-transaction outcomes that no other node can change:
		//   "no EVM execution in transaction 0x…": a NEAR-native transaction
		//     surfaced in the EVM block, so there is nothing to trace;
		//   "EVM tracing failed in transaction 0x… due to ContractError {…}":
		//     the engine's own verdict for that transaction;
		//   "StandaloneError(TransactionHashNotFound(0x…))": the tracer has no
		//     EVM record of a transaction the chain does list (engine system
		//     calls to 0x4444…192b), for old and new blocks alike;
		//   `StandaloneError(Borsh("Unexpected length of input"))`: the
		//     engine cannot decode its stored record of that transaction and
		//     answers the same way, in ~15 ms, on every attempt.
		// As a server-side exception every request was retried until the
		// failsafe gave up (12 attempts each) and the caller saw
		// ErrUpstreamsExhausted instead of the real reason.
		if strings.Contains(msg, "no EVM execution in transaction") ||
			strings.Contains(msg, "EVM tracing failed in transaction") ||
			strings.Contains(msg, "StandaloneError(TransactionHashNotFound(") ||
			strings.Contains(msg, "StandaloneError(Borsh(") {
			return common.NewErrEndpointExecutionException(
				common.NewErrJsonRpcExceptionInternal(
					int(code),
					common.JsonRpcErrorCallException,
					err.Message,
					nil,
					details,
				),
			)
		}
		// EVM HALTS reported as "EVM error: <HaltReason>".
		//
		// A halt — out of gas, invalid opcode, insufficient funds, stack
		// overflow — is an EXECUTION outcome, exactly like a revert: the
		// EVM ran and stopped for a protocol reason, and every upstream
		// agrees on that verdict. It is not an endpoint failure and must
		// not be scored as one.
		//
		// Without this, upstreams that use revm's own wording fell through
		// to the generic server-side-exception branch below and every
		// out-of-gas call in the stream was counted against the endpoint.
		// Measured 2026-08-20 on a shadow stream: an upstream whose real
		// failure rate was 0.01% read as 7% because its halts were graded
		// as errors.
		//
		// This began as a one-line special case for "EVM error: InvalidJump"
		// (Berachain); the prefix is what actually identifies the class, so
		// it is matched as a prefix and the reason carried through. The
		// InvalidJump wording stays mapped to the geth phrasing Subgraph
		// and other tools already parse.
		if strings.Contains(msg, "EVM error: ") {
			normalized := "revert: " + strings.TrimSpace(
				msg[strings.Index(msg, "EVM error: ")+len("EVM error: "):],
			)
			if strings.Contains(msg, "EVM error: InvalidJump") {
				normalized = "revert: invalid jump destination"
			}
			execErr := common.NewErrEndpointExecutionException(
				common.NewErrJsonRpcExceptionInternal(
					int(code),
					common.JsonRpcErrorEvmReverted,
					normalized,
					nil,
					details,
				),
			)
			// For eth_sendRawTransaction, execution reverted is retryable toward other upstreams
			if nr != nil && nr.Request() != nil {
				if m, _ := nr.Request().Method(); strings.ToLower(m) == "eth_sendrawtransaction" {
					if re, ok := execErr.(common.RetryableError); ok {
						return re.WithRetryableTowardNetwork(true)
					}
				}
			}
			return execErr
		}

		//----------------------------------------------------------------
		// "Duplicate transaction / nonce" errors for eth_sendRawTransaction idempotency
		// IMPORTANT: This must come BEFORE the generic -32003 handling below, because
		// some upstreams use -32003 for "already known" or "nonce too low" messages.
		// Note: "replacement transaction underpriced" is NOT handled here - it is not an
		// idempotent success but a node-local refusal (see the mempool branch below)
		//----------------------------------------------------------------

		ml := strings.ToLower(msg)
		if strings.Contains(ml, "already known") ||
			strings.Contains(ml, "known transaction") ||
			strings.Contains(ml, "already imported") ||
			strings.Contains(ml, "transaction already in mempool") ||
			strings.Contains(ml, "tx already in mempool") ||
			strings.Contains(ml, "already in the mempool") ||
			strings.Contains(ml, "transaction already exists") ||
			strings.Contains(ml, "already have transaction") ||
			strings.Contains(ml, "already exists in mempool") ||
			strings.Contains(ml, "tx_replay_attack") {
			// These indicate the exact same transaction is already known - idempotent success case
			return common.NewErrEndpointNonceException(
				common.NewErrJsonRpcExceptionInternal(
					int(code),
					common.JsonRpcErrorTransactionRejected,
					err.Message,
					nil,
					details,
				),
				common.NonceExceptionReasonAlreadyKnown,
			)
		}

		if strings.Contains(ml, "nonce too low") ||
			strings.Contains(ml, "nonce is too low") ||
			strings.Contains(ml, "nonce has already been used") {
			// These indicate a nonce conflict - requires verification to distinguish
			// between duplicate tx (idempotent) vs different tx with same nonce (error)
			return common.NewErrEndpointNonceException(
				common.NewErrJsonRpcExceptionInternal(
					int(code),
					common.JsonRpcErrorTransactionRejected,
					err.Message,
					nil,
					details,
				),
				common.NonceExceptionReasonNonceTooLow,
			)
		}

		// A nonce above the sender's next nonce (a nonce gap). Nodes that keep
		// no queue for future nonces refuse it (Arbitrum's sequencer; geth-family
		// preChecks on eth_call/eth_estimateGas). Wordings: geth, reth, Nethermind
		// "nonce too high"; Besu "Nonce too high" (-32006) and "Transaction nonce
		// is too distant from current sender nonce"; Erigon "nonce gap too large".
		// The node answered correctly, so the refusal must not count toward the
		// circuit breaker: as a server-side exception a relayer's nonce gap
		// opened the breakers and refused its reads as well.
		if strings.Contains(ml, "nonce too high") ||
			strings.Contains(ml, "nonce is too distant") ||
			strings.Contains(ml, "nonce gap too large") {
			execErr := common.NewErrEndpointExecutionException(
				common.NewErrJsonRpcExceptionInternal(
					int(code),
					common.JsonRpcErrorTransactionRejected,
					err.Message,
					nil,
					details,
				),
			)
			// The verdict is only as fresh as the node's head: an upstream that
			// has not applied the sender's last mined transaction sees the
			// correct next nonce as a gap, for a send and for an eth_call or
			// eth_estimateGas that sets the nonce. Keep failover so an
			// up-to-date upstream can answer; the upstream that refused is not
			// asked again.
			if re, ok := execErr.(common.RetryableError); ok {
				return re.WithRetryableTowardNetwork(true)
			}
			return execErr
		}

		// HyperEVM (Hyperliquid) returns opaque HyperCore↔HyperEVM boundary
		// errors as JSON-RPC -32100 with message "Unexpected error (code=10055)".
		// Per Hyperliquid docs that bucket covers nonce conflicts, duplicate
		// hashes, insufficient funds, and underpriced replacements. Scope the
		// match to eth_sendRawTransaction only — the message is too broad to
		// reinterpret as NonceTooLow on other methods (would stop failover).
		// Treat as nonce-too-low (verify via eth_getTransactionByHash) rather
		// than already-known (blind success).
		// https://hyperliquid.gitbook.io/hyperliquid-docs/for-developers/hyperevm
		if strings.Contains(ml, "code=10055") &&
			nr != nil && nr.Request() != nil {
			if m, _ := nr.Request().Method(); strings.ToLower(m) == "eth_sendrawtransaction" {
				return common.NewErrEndpointNonceException(
					common.NewErrJsonRpcExceptionInternal(
						int(code),
						common.JsonRpcErrorTransactionRejected,
						err.Message,
						nil,
						details,
					),
					common.NonceExceptionReasonNonceTooLow,
				)
			}
		}

		//----------------------------------------------------------------
		// "Mempool policy rejection" errors
		// Observed from Monad, which surfaces every EthTxPoolDropReason as
		// code -32603 with no data field (monad-bft:
		// monad-eth-txpool-types/src/lib.rs as_user_string, and
		// monad-rpc/src/handlers/eth/txn.rs submit_to_txpool):
		//   - "An existing transaction had higher priority" (ExistingHigherPriority)
		//   - "A newer transaction had higher priority"      (ReplacedByHigherPriority)
		//   - "Transaction fee too low"                      (FeeTooLow)
		//   - bare "rejected"                                (TxStatus::Evicted)
		// and from geth-family pools as -32000:
		//   - "transaction underpriced"             (below the node's minimum gas price)
		//   - "replacement transaction underpriced" (fee bump too small for the pool's tx)
		// These are deterministic pool verdicts about the transaction; the
		// node is healthy and answered correctly. Left unclassified they fall
		// through to ErrEndpointServerSideException, which counts toward the
		// circuit breaker: a burst of rejections used to open the catch-all
		// breaker and cordon the upstream for ALL methods, reads included.
		// A server-side exception is also retried on the same upstream, so an
		// eth_sendRawTransaction broadcast asked every upstream again and
		// again until its retry budget ran out.
		// The bare-"rejected" equality intentionally checks err.Message (the
		// pristine wire message), not ml, which may carry a " Data: …" suffix.
		//----------------------------------------------------------------

		if strings.Contains(ml, "existing transaction had higher priority") ||
			strings.Contains(ml, "newer transaction had higher priority") ||
			strings.Contains(ml, "transaction fee too low") ||
			strings.Contains(ml, "underpriced") ||
			strings.EqualFold(strings.TrimSpace(err.Message), "rejected") {
			execErr := common.NewErrEndpointExecutionException(
				common.NewErrJsonRpcExceptionInternal(
					int(code),
					common.JsonRpcErrorTransactionRejected,
					err.Message,
					nil,
					details,
				),
			)
			// Mempool contents and min-fee policies are node-local: another
			// upstream may accept the same broadcast. Keep eth_sendRawTransaction
			// failover, consistent with the -32003 "transaction rejected" branch
			// below; the upstream that refused is not asked again.
			if nr != nil && nr.Request() != nil {
				if m, _ := nr.Request().Method(); strings.ToLower(m) == "eth_sendrawtransaction" {
					if re, ok := execErr.(common.RetryableError); ok {
						return re.WithRetryableTowardNetwork(true)
					}
				}
			}
			return execErr
		}

		//----------------------------------------------------------------
		// "Insufficient funds / balance" errors
		// Note: This comes AFTER nonce/duplicate detection to avoid masking those errors.
		// For eth_sendRawTransaction these are treated as deterministic client-side state
		// failures, so they should not be retried across upstreams by default.
		//----------------------------------------------------------------

		// Monad reports the same condition as "reserve balance violation" from
		// eth_call and eth_fillTransaction (it replaced "insufficient balance").
		if strings.Contains(msg, "insufficient funds") ||
			strings.Contains(msg, "insufficient balance") ||
			strings.Contains(msg, "reserve balance violation") {
			execErr := common.NewErrEndpointExecutionException(
				common.NewErrJsonRpcExceptionInternal(
					int(code),
					common.JsonRpcErrorTransactionRejected,
					err.Message,
					nil,
					details,
				),
			)
			// Tracing methods (trace_*, debug_*, eth_trace*) re-execute historical
			// transactions against the parent block's pre-state. An "insufficient
			// funds" reply there is a state-reconstruction artifact: the transaction
			// was mined, so it provably had funds; the tracer simply could not resolve
			// the exact pre-state. Another upstream that holds the state (e.g. an
			// archive node) usually traces the same block, so retry toward the network.
			// Writes (eth_sendRawTransaction) and live simulations (eth_call /
			// eth_estimateGas) remain deterministic and non-retried.
			if nr != nil && nr.Request() != nil {
				if m, _ := nr.Request().Method(); strings.HasPrefix(m, "trace_") ||
					strings.HasPrefix(m, "debug_") || strings.HasPrefix(m, "eth_trace") {
					if re, ok := execErr.(common.RetryableError); ok {
						return re.WithRetryableTowardNetwork(true)
					}
				}
			}
			return execErr
		}

		//----------------------------------------------------------------
		// "Transaction rejected" or "out of gas" errors
		// Note: This comes AFTER nonce/duplicate detection to avoid masking those errors.
		//
		// "gas required exceeds allowance (N)" is the eth_estimateGas verdict of
		// go-ethereum's gas estimator (eth/gasestimator) when the call still runs
		// out of gas at its cap N (for a sender with a tiny balance, the gas its
		// balance can buy). Seen from Arbitrum nitro nodes, which carry that
		// estimator in their go-ethereum fork. As a server-side exception every
		// upstream was asked and answered the same, and the caller saw
		// ErrUpstreamsExhausted instead of the node's reason.
		//----------------------------------------------------------------

		if code == common.JsonRpcErrorTransactionRejected ||
			strings.Contains(msg, "out of gas") ||
			strings.Contains(msg, "gas too low") ||
			strings.Contains(msg, "gas required exceeds allowance") ||
			strings.Contains(msg, "IntrinsicGas") {

			execErr := common.NewErrEndpointExecutionException(
				common.NewErrJsonRpcExceptionInternal(
					int(code),
					common.JsonRpcErrorTransactionRejected,
					err.Message,
					nil,
					details,
				),
			)
			// For eth_sendRawTransaction, these errors are retryable toward other upstreams
			// because different providers may have different balance-checking or gas-estimation logic
			if nr != nil && nr.Request() != nil {
				if m, _ := nr.Request().Method(); strings.ToLower(m) == "eth_sendrawtransaction" {
					if re, ok := execErr.(common.RetryableError); ok {
						return re.WithRetryableTowardNetwork(true)
					}
				}
			}
			return execErr
		}

		//----------------------------------------------------------------
		// "Invalid chain ID": the transaction's chainId does not match the
		// network. Every upstream answers the same, so it is not retried, not
		// even for eth_sendRawTransaction.
		//----------------------------------------------------------------

		if strings.Contains(ml, "invalid chain id") {
			return common.NewErrEndpointExecutionException(
				common.NewErrJsonRpcExceptionInternal(
					int(code),
					common.JsonRpcErrorTransactionRejected,
					err.Message,
					nil,
					details,
				),
			)
		}

		//----------------------------------------------------------------
		// "Exceeds block gas limit": the transaction's gas limit is above the
		// block gas limit (geth txpool ErrGasLimit). Monad says "gas limit too
		// high" for the same check on eth_call / eth_estimateGas (monad-ethcall
		// executor: gas limit above the block header's). The block gas limit is
		// consensus state, so every upstream refuses the same transaction:
		// not retried, not even for eth_sendRawTransaction.
		//----------------------------------------------------------------

		if strings.Contains(ml, "exceeds block gas limit") ||
			strings.Contains(ml, "gas limit too high") {
			return common.NewErrEndpointExecutionException(
				common.NewErrJsonRpcExceptionInternal(
					int(code),
					common.JsonRpcErrorTransactionRejected,
					err.Message,
					nil,
					details,
				),
			)
		}

		//----------------------------------------------------------------
		// "User-specified gas exceeds provider limit": the call asks for more
		// gas than this node allows for eth_call / eth_estimateGas (Monad's
		// RPC wording for its per-provider gas cap, -32000). The cap is node
		// configuration, not chain state: another upstream may allow more, so
		// the call still fails over across the network, but the upstream that
		// refused is not asked again. Left as the server-side default, one
		// such call was retried and hedged on every upstream until the
		// failsafe gave up (about 70 attempts over 6 upstreams), and the
		// caller saw ErrUpstreamsExhausted instead of the node's reason.
		//----------------------------------------------------------------

		if strings.Contains(ml, "gas exceeds provider limit") {
			execErr := common.NewErrEndpointExecutionException(
				common.NewErrJsonRpcExceptionInternal(
					int(code),
					common.JsonRpcErrorCallException,
					err.Message,
					nil,
					details,
				),
			)
			if re, ok := execErr.(common.RetryableError); ok {
				return re.WithRetryableTowardNetwork(true)
			}
			return execErr
		}

		//----------------------------------------------------------------
		// "Not found" or "disabled" errors (missing data or unsupported)
		//----------------------------------------------------------------

		if strings.Contains(msg, "not found") ||
			strings.Contains(msg, "does not exist") ||
			strings.Contains(msg, "not available") ||
			strings.Contains(msg, "is disabled") ||
			strings.Contains(msg, "is not available") {

			if strings.Contains(msg, "Method") || strings.Contains(msg, "method") ||
				strings.Contains(msg, "Module") || strings.Contains(msg, "module") {
				return common.NewErrEndpointUnsupported(
					common.NewErrJsonRpcExceptionInternal(
						int(code),
						common.JsonRpcErrorUnsupportedException,
						err.Message,
						nil,
						details,
					),
				)
			} else if strings.Contains(msg, "header") ||
				strings.Contains(msg, "block") ||
				strings.Contains(msg, "Header") ||
				strings.Contains(msg, "Block") ||
				strings.Contains(msg, "transaction") ||
				strings.Contains(msg, "Transaction") ||
				strings.Contains(msg, "state") ||
				strings.Contains(msg, "State") {
				return common.NewErrEndpointMissingData(
					common.NewErrJsonRpcExceptionInternal(
						int(code),
						common.JsonRpcErrorMissingData,
						err.Message,
						nil,
						details,
					),
					upstream,
				)
			} else {
				// by default, we retry this type of client-side exception, as the root cause
				// might be an unsupported method or missing data, that another upstream might support.
				return common.NewErrEndpointClientSideException(
					common.NewErrJsonRpcExceptionInternal(
						int(code),
						common.JsonRpcErrorClientSideException,
						err.Message,
						nil,
						details,
					),
				)
			}
		}

		//----------------------------------------------------------------
		// "Unsupported" errors
		//----------------------------------------------------------------

		// Note: do not move this check above "Not found" errors, as we want to
		// avoid premature detection when message is only "not found" (e.g. from Tenderly)

		if r.StatusCode == 415 || r.StatusCode == 405 ||
			code == common.JsonRpcErrorUnsupportedException || // By HTTP status code or explicit JSON-RPC error code
			code == -32004 || code == -32001 || // direct codes from upstream
			strings.Contains(msg, "Unsupported method") ||
			strings.Contains(msg, "not supported") ||
			strings.Contains(msg, "method is not whitelisted") ||
			strings.Contains(msg, "not allowed to access method") ||
			strings.Contains(msg, "is not included in your current plan") {
			method := ""
			if nr != nil && nr.Request() != nil {
				method, _ = nr.Request().Method()
			}
			details["vendorMessage"] = msg
			return common.NewErrEndpointUnsupported(
				common.NewErrJsonRpcExceptionInternal(
					int(code),
					common.JsonRpcErrorUnsupportedException,
					fmt.Sprintf("The method %s does not exist/is not available", method),
					nil,
					details,
				),
			)
		}

		//----------------------------------------------------------------
		// "Malformed transaction" errors (invalid RLP encoding, truncated data, etc.)
		// These indicate the raw transaction bytes are invalid - not retryable
		//----------------------------------------------------------------

		if strings.Contains(ml, "typed transaction too short") ||
			strings.Contains(ml, "transaction too short") ||
			strings.Contains(ml, "rlp: expected input list") ||
			strings.Contains(ml, "rlp: input string too short") ||
			strings.Contains(ml, "rlp: value size exceeds") ||
			strings.Contains(ml, "invalid transaction") ||
			strings.Contains(ml, "transaction type not supported") {
			return common.NewErrEndpointClientSideException(
				common.NewErrJsonRpcExceptionInternal(
					int(code),
					common.JsonRpcErrorInvalidArgument,
					err.Message,
					nil,
					details,
				),
			).WithRetryableTowardNetwork(false)
		}

		//----------------------------------------------------------------
		// "empty input": eth_simulateV1 with no block to simulate
		// (`blockStateCalls: []`). go-ethereum, Erigon and Nethermind refuse
		// it with these words; Monad upstreams answer it as -32000.
		// The request itself is invalid, so no upstream can answer it: not
		// retried. Left as the server-side default, each such call was asked
		// about 36 times over 3 upstreams before the caller saw
		// ErrUpstreamsExhausted. The exact message is matched, not a substring.
		//----------------------------------------------------------------

		if strings.EqualFold(strings.TrimSpace(err.Message), "empty input") {
			return common.NewErrEndpointClientSideException(
				common.NewErrJsonRpcExceptionInternal(
					int(code),
					common.JsonRpcErrorInvalidArgument,
					err.Message,
					nil,
					details,
				),
			).WithRetryableTowardNetwork(false)
		}

		//----------------------------------------------------------------
		// "Invalid Argument / Params / Request" errors
		//----------------------------------------------------------------

		// Even though these errors have invalid argument or params, they are more about a lack of standard
		// for certain args/params for certain methods, among different providers or clients. We will retry them.
		//
		// Examples:
		isBatchValidationErr := false
		if code == -32600 {
			if dt, ok := err.Data.(map[string]interface{}); ok {
				if innerMsg, ok := dt["message"].(string); ok {
					isBatchValidationErr = strings.Contains(innerMsg, "validation errors in batch")
				}
			}
		}
		if strings.Contains(msg, "tx of type") || // Should be retried toward upstreams that support this tx type
			strings.Contains(msg, "invalid type: map, expected BlockNumber, 'latest', or 'earliest'") { // Envio not supporting { blockNumber: XXX, blockHash: YYY } for eth_getBlockReceipts
			return common.NewErrEndpointClientSideException(
				common.NewErrJsonRpcExceptionInternal(
					int(code),
					common.JsonRpcErrorUnsupportedException,
					err.Message,
					nil,
					details,
				),
			).WithRetryableTowardNetwork(true)
		} else if isBatchValidationErr {
			// Return a retryable client-side error so the caller might retry or split the batch.
			return common.NewErrEndpointClientSideException(
				common.NewErrJsonRpcExceptionInternal(
					int(code),
					common.JsonRpcErrorCallException,
					err.Message,
					nil,
					details,
				),
			)
		} else if !isArityMismatchMessage(ml) && (strings.Contains(msg, "param is required") ||
			strings.Contains(msg, "Invalid Request") ||
			strings.Contains(msg, "validation errors") ||
			strings.Contains(msg, "invalid argument") ||
			strings.Contains(msg, "invalid params") ||
			strings.Contains(msg, "Bad request input parameters")) {

			// Specific invalid args/params errors must be checked BEFORE the generic
			// code == -32602 fallback below — standard JSON-RPC invalid-argument
			// responses carry -32602/-32600, so placing the code check first shadowed
			// this branch and retried malformed client requests across every upstream
			// and retry/hedge cycle.
			//
			// Note: arity messages ("too many arguments", "missing value for required
			// argument") are deliberately left on the generic -32602 retryable path
			// below because optional parameter signatures evolve across client versions
			// (e.g. Geth v1.10.26 requires arg 1 on eth_call and accepts at most 3 args,
			// while Geth v1.15+ defaults omitted arg 1 to "latest" and accepts 4 args
			// with blockOverrides); treating arity rejections as terminal would break
			// mixed-signature fleets.
			//
			// Some older nodes reject valid EIP-1898 object block selectors
			// ({"blockHash": ...} / {"blockNumber": ...}) or block tags ("finalized",
			// "safe", "pending") with -32602 "invalid argument N: ..." regardless of
			// decoder wording (e.g. Geth v1.8.27 "hex string without 0x prefix" or
			// "cannot unmarshal object into Go value of type string"). Keep those
			// selector-level provider-compatibility rejections explicitly retryable
			// so another upstream in a mixed fleet answers immediately, while
			// rejections on unrelated arguments (e.g. malformed address at arg 0
			// alongside a "safe" tag at arg 1) stop immediately.
			var req *common.NormalizedRequest
			if nr != nil {
				req = nr.Request()
			}
			clientErr := common.NewErrEndpointClientSideException(
				common.NewErrJsonRpcExceptionInternal(
					int(code),
					common.JsonRpcErrorInvalidArgument,
					err.Message,
					nil,
					details,
				),
			)
			switch classifyBlockSelectorCompatibilityRejection(req, ml) {
			case blockSelectorCompatExplicitSweep:
				return clientErr.WithRetryableTowardNetwork(true)
			case blockSelectorCompatDefaultRetry:
				// The error only establishes the chosen provider's expected
				// type (e.g. Geth v1.12 expecting common.Hash where v1.13+
				// accepts a scalar block number or tag); keep the default
				// generic -32602 retry verdict so configured network retry or
				// hedge can still recover without forcing an unconfigured sweep.
				return clientErr
			default:
				// For specific invalid args/params errors, there is a high chance that the error is due to a mistake that the user
				// has done, and retrying another upstream would not help.
				return clientErr.WithRetryableTowardNetwork(false)
			}
		} else if code == -32602 {
			// For generic invalid args/params errors, we retry.
			return common.NewErrEndpointClientSideException(
				common.NewErrJsonRpcExceptionInternal(
					int(code),
					common.JsonRpcErrorInvalidArgument,
					err.Message,
					nil,
					details,
				),
			)
		}

		//----------------------------------------------------------------
		// "Unauthorized" errors
		//----------------------------------------------------------------

		if r.StatusCode == 401 || r.StatusCode == 403 ||
			strings.Contains(msg, "not allowed to access") ||
			strings.Contains(msg, "invalid api key") ||
			strings.Contains(msg, "key is inactive") ||
			strings.Contains(msg, "unauthorized") {
			return common.NewErrEndpointUnauthorized(
				common.NewErrJsonRpcExceptionInternal(
					int(code),
					common.JsonRpcErrorUnauthorized,
					err.Message,
					nil,
					details,
				),
			)
		}

		//----------------------------------------------------------------
		// Fallback -> we consider it a server-side problem (failover / retry).
		//----------------------------------------------------------------
		return common.NewErrEndpointServerSideException(
			common.NewErrJsonRpcExceptionInternal(
				int(code),
				code,
				err.Message,
				nil,
				details,
			),
			nil,
			r.StatusCode,
		)
	}

	// -----------------------------------------------------------------------
	// Special-case check for reverts: Some clients return a normal 200 status,
	// but an EVM revert payload in jr.Result.
	// -----------------------------------------------------------------------
	if jr != nil && jr.ResultLength() > 0 {
		result := jr.GetResultString()
		dt := result
		// keccak256("Error(string)")
		if len(dt) > 11 && dt[1:11] == "0x08c379a0" {
			return common.NewErrEndpointExecutionException(
				common.NewErrJsonRpcExceptionInternal(
					0,
					common.JsonRpcErrorEvmReverted,
					"transaction reverted",
					nil,
					map[string]interface{}{
						"data": json.RawMessage(result),
					},
				),
			)
		} else {
			// Trace and debug requests might fail due to operation timeout.
			// The response structure is not a standard json-rpc error response,
			// so we need to check the response body for a timeout message.
			// We avoid using JSON parsing to keep it fast on large (50MB) trace data.
			if rq := nr.Request(); rq != nil {
				m, _ := rq.Method()
				if strings.HasPrefix(m, "trace_") ||
					strings.HasPrefix(m, "debug_") ||
					strings.HasPrefix(m, "eth_trace") {
					if strings.Contains(dt, "execution timeout") {
						// Returning a server-side exception so that retry/failover mechanisms retry same and/or other upstreams.
						return common.NewErrEndpointServerSideException(
							common.NewErrJsonRpcExceptionInternal(
								0,
								common.JsonRpcErrorNodeTimeout,
								"execution timeout",
								nil,
								map[string]interface{}{
									"data": json.RawMessage(result),
								},
							),
							nil,
							r.StatusCode,
						)
					}
				}
			}
		}
	}

	// No error detected.
	return nil
}

func ExtractGrpcError(st *status.Status, upstream common.Upstream) error {
	if st == nil || st.Code() == codes.OK {
		return nil
	}

	// Extract error details from gRPC status
	details := make(map[string]interface{})
	details["grpcCode"] = st.Code().String()
	details["grpcMessage"] = st.Message()
	upsId := "n/a"
	if upstream != nil {
		upsId = upstream.Id()
	}
	details["upstreamId"] = upsId

	// Try to extract BDS error details using FromGRPCStatus
	bdsErr, hasBdsError := bdscommon.FromGRPCStatus(st)
	if hasBdsError {
		details["bdsErrorCode"] = bdsErr.Code
		if bdsErr.Cause != nil {
			details["cause"] = bdsErr.Cause.Error()
		}
		if bdsErr.Details != nil {
			for k, v := range bdsErr.Details {
				details[k] = v
			}
		}
	}

	msg := st.Message()
	code := st.Code()

	if hasBdsError {
		switch bdsErr.Code {
		case bdscommon.ErrorCode_UNSUPPORTED_BLOCK_TAG,
			bdscommon.ErrorCode_UNSUPPORTED_METHOD:
			return common.NewErrEndpointUnsupported(
				common.NewErrJsonRpcExceptionInternal(
					int(common.JsonRpcErrorUnsupportedException),
					common.JsonRpcErrorUnsupportedException,
					msg,
					nil,
					details,
				),
			)

		case bdscommon.ErrorCode_RANGE_OUTSIDE_AVAILABLE:
			return common.NewErrEndpointMissingData(
				common.NewErrJsonRpcExceptionInternal(
					int(common.JsonRpcErrorMissingData),
					common.JsonRpcErrorMissingData,
					msg,
					nil,
					details,
				),
				upstream,
			)

		case bdscommon.ErrorCode_INVALID_PARAMETER, bdscommon.ErrorCode_INVALID_REQUEST:
			return common.NewErrEndpointClientSideException(
				common.NewErrJsonRpcExceptionInternal(
					int(common.JsonRpcErrorInvalidArgument),
					common.JsonRpcErrorInvalidArgument,
					msg,
					nil,
					details,
				),
			).WithRetryableTowardNetwork(false)

		case bdscommon.ErrorCode_RATE_LIMITED:
			return common.NewErrEndpointCapacityExceeded(
				common.NewErrJsonRpcExceptionInternal(
					int(common.JsonRpcErrorCapacityExceeded),
					common.JsonRpcErrorCapacityExceeded,
					msg,
					nil,
					details,
				),
			)

		case bdscommon.ErrorCode_TIMEOUT_ERROR:
			return common.NewErrEndpointServerSideException(
				common.NewErrJsonRpcExceptionInternal(
					int(common.JsonRpcErrorNodeTimeout),
					common.JsonRpcErrorNodeTimeout,
					msg,
					nil,
					details,
				),
				nil,
				0,
			)

		case bdscommon.ErrorCode_RANGE_TOO_LARGE:
			return common.NewErrEndpointRequestTooLarge(
				common.NewErrJsonRpcExceptionInternal(
					int(common.JsonRpcErrorEvmLargeRange),
					common.JsonRpcErrorEvmLargeRange,
					msg,
					nil,
					details,
				),
				common.EvmBlockRangeTooLarge,
			)

		case bdscommon.ErrorCode_INTERNAL_ERROR:
			return common.NewErrEndpointServerSideException(
				common.NewErrJsonRpcExceptionInternal(
					int(common.JsonRpcErrorServerSideException),
					common.JsonRpcErrorServerSideException,
					msg,
					nil,
					details,
				),
				nil,
				0,
			)
		}
	}

	switch code {
	case codes.Unimplemented:
		return common.NewErrEndpointUnsupported(
			common.NewErrJsonRpcExceptionInternal(
				int(common.JsonRpcErrorUnsupportedException),
				common.JsonRpcErrorUnsupportedException,
				msg,
				nil,
				details,
			),
		)

	case codes.InvalidArgument:
		return common.NewErrEndpointClientSideException(
			common.NewErrJsonRpcExceptionInternal(
				int(common.JsonRpcErrorInvalidArgument),
				common.JsonRpcErrorInvalidArgument,
				msg,
				nil,
				details,
			),
		).WithRetryableTowardNetwork(false)

	case codes.ResourceExhausted:
		return common.NewErrEndpointCapacityExceeded(
			common.NewErrJsonRpcExceptionInternal(
				int(common.JsonRpcErrorCapacityExceeded),
				common.JsonRpcErrorCapacityExceeded,
				msg,
				nil,
				details,
			),
		)

	case codes.DeadlineExceeded:
		return common.NewErrEndpointServerSideException(
			common.NewErrJsonRpcExceptionInternal(
				int(common.JsonRpcErrorNodeTimeout),
				common.JsonRpcErrorNodeTimeout,
				msg,
				nil,
				details,
			),
			nil,
			0,
		)

	case codes.Unauthenticated, codes.PermissionDenied:
		return common.NewErrEndpointUnauthorized(
			common.NewErrJsonRpcExceptionInternal(
				int(common.JsonRpcErrorUnauthorized),
				common.JsonRpcErrorUnauthorized,
				msg,
				nil,
				details,
			),
		)

	case codes.NotFound, codes.OutOfRange:
		return common.NewErrEndpointMissingData(
			common.NewErrJsonRpcExceptionInternal(
				int(common.JsonRpcErrorMissingData),
				common.JsonRpcErrorMissingData,
				msg,
				nil,
				details,
			),
			upstream,
		)

	case codes.Internal, codes.Unknown, codes.Unavailable:
		return common.NewErrEndpointServerSideException(
			common.NewErrJsonRpcExceptionInternal(
				int(common.JsonRpcErrorServerSideException),
				common.JsonRpcErrorServerSideException,
				msg,
				nil,
				details,
			),
			nil,
			0,
		)

	default:
		return common.NewErrEndpointServerSideException(
			common.NewErrJsonRpcExceptionInternal(
				int(common.JsonRpcErrorServerSideException),
				common.JsonRpcErrorServerSideException,
				msg,
				nil,
				details,
			),
			nil,
			0,
		)
	}
}

func getVendorSpecificErrorIfAny(
	rp *http.Response,
	nr *common.NormalizedResponse,
	jr *common.JsonRpcResponse,
	details map[string]interface{},
) error {
	req := nr.Request()
	if req == nil {
		return nil
	}

	ups := req.LastUpstream()
	if ups == nil {
		return nil
	}

	vn := ups.Vendor()
	if vn == nil {
		return nil
	}

	return vn.GetVendorSpecificErrorIfAny(req, rp, jr, details)
}

// parseInvalidArgumentIndex extracts N from lowercased "invalid argument N: ..."
// messages produced by Geth/Erigon/Reth-style JSON-RPC decoders.
func parseInvalidArgumentIndex(ml string) (int, bool) {
	const prefix = "invalid argument "
	pos := strings.Index(ml, prefix)
	if pos < 0 {
		return 0, false
	}
	rest := ml[pos+len(prefix):]
	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0, false
	}
	idx, err := strconv.Atoi(rest[:end])
	if err != nil {
		return 0, false
	}
	return idx, true
}

func isValidHexString(s string) bool {
	if len(s) < 3 || s[0] != '0' || (s[1] != 'x' && s[1] != 'X') {
		return false
	}
	for i := 2; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// isValidHexQuantity reports whether s is a valid Ethereum JSON-RPC QUANTITY
// (matching Geth hexutil.DecodeUint64: "0x" or "0X" prefix, "0x0"/"0X0" or no
// leading zero in multi-digit hex, at most 16 hex digits).
func isValidHexQuantity(s string) bool {
	if len(s) < 3 || s[0] != '0' || (s[1] != 'x' && s[1] != 'X') {
		return false
	}
	digits := s[2:]
	if len(digits) > 16 {
		return false
	}
	if len(digits) > 1 && digits[0] == '0' {
		return false
	}
	for i := 0; i < len(digits); i++ {
		c := digits[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func isValidEip1898SelectorObject(m map[string]interface{}) bool {
	if len(m) == 0 {
		return false
	}
	// EIP-1898 BlockNumberOrHash objects only carry blockHash, blockNumber,
	// and requireCanonical. Reject any extra keys (such as eth_getLogs
	// filter fields like fromBlock/toBlock/address/topics) so an invalid
	// log filter combining blockHash + fromBlock is never misclassified as
	// an EIP-1898 block selector.
	for k := range m {
		switch k {
		case "blockHash", "blockNumber", "requireCanonical":
		default:
			return false
		}
	}
	if rc, exists := m["requireCanonical"]; exists && rc != nil {
		if _, ok := rc.(bool); !ok {
			return false
		}
	}
	bh, hasHash := m["blockHash"]
	bn, hasNum := m["blockNumber"]
	// Per EIP-1898 / Geth BlockNumberOrHash.UnmarshalJSON, the fields decode as
	// pointers so explicit JSON null behaves as absent, while two non-nil values
	// are mutually exclusive and malformed.
	hasHash = hasHash && bh != nil
	hasNum = hasNum && bn != nil
	if hasHash && hasNum {
		return false
	}
	if hasHash {
		s, ok := bh.(string)
		return ok && len(s) == 66 && isValidHexString(s)
	}
	if hasNum {
		s, ok := bn.(string)
		if !ok {
			return false
		}
		switch s {
		case "latest", "earliest", "pending", "safe", "finalized":
			return true
		default:
			return isValidHexQuantity(s)
		}
	}
	return false
}

func isCompatBlockTag(s string) bool {
	return s == "finalized" || s == "safe" || s == "pending"
}

func isValidFilterBlockBound(v interface{}) (valid bool, compatTag bool) {
	if v == nil {
		return true, false
	}
	s, ok := v.(string)
	if !ok {
		return false, false
	}
	switch s {
	case "latest", "earliest":
		return true, false
	case "pending", "safe", "finalized":
		return true, true
	default:
		return isValidHexQuantity(s), false
	}
}

func isValidFilterAddress(v interface{}) bool {
	if v == nil {
		return true
	}
	switch a := v.(type) {
	case string:
		return len(a) == 42 && isValidHexString(a)
	case []interface{}:
		for _, elem := range a {
			s, ok := elem.(string)
			if !ok || len(s) != 42 || !isValidHexString(s) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// isValidFilterWithCompatTag reports whether an eth_getLogs / eth_newFilter /
// trace_filter filter object at param 0 uses a valid compatibility-sensitive
// block tag ("finalized", "safe", "pending") in fromBlock/toBlock without
// malformed sibling bounds or addresses.
func isValidFilterWithCompatTag(m map[string]interface{}) bool {
	if len(m) == 0 {
		return false
	}
	fromVal, hasFrom := m["fromBlock"]
	toVal, hasTo := m["toBlock"]
	fromOk, fromCompat := isValidFilterBlockBound(fromVal)
	toOk, toCompat := isValidFilterBlockBound(toVal)
	if !fromOk || !toOk {
		return false
	}
	if !((hasFrom && fromCompat) || (hasTo && toCompat)) {
		return false
	}
	if bh, hasHash := m["blockHash"]; hasHash && bh != nil {
		// blockHash cannot be combined with fromBlock/toBlock per EIP-234.
		return false
	}
	if addr, hasAddr := m["address"]; hasAddr && !isValidFilterAddress(addr) {
		return false
	}
	return true
}

// isArityMismatchMessage reports whether a lowercased JSON-RPC error message
// (including appended error.data) describes a parameter-count mismatch across
// evolving method signatures (e.g. Geth "too many arguments" / "missing value
// for required argument", Nethermind "incorrect parameters count, expected: 3,
// actual: 4"). Such replies stay on the generic -32602 retryable path so
// mixed-signature fleets can recover via configured network retry or hedge.
func isArityMismatchMessage(ml string) bool {
	return strings.Contains(ml, "too many arguments") ||
		strings.Contains(ml, "missing value for required argument") ||
		strings.Contains(ml, "incorrect parameters count") ||
		strings.Contains(ml, "wrong number of arguments") ||
		strings.Contains(ml, "invalid number of arguments") ||
		strings.Contains(ml, "invalid params count") ||
		strings.Contains(ml, "invalid argument count") ||
		strings.Contains(ml, "unexpected number of arguments") ||
		strings.Contains(ml, "not enough arguments")
}

// isBareHashBlockNumberRejection reports whether a lowercased decoder error
// indicates a number-only block selector rejected a 32-byte block hash (e.g.
// Geth v1.8.27 "hex number > 64 bits"), rather than a non-selector type error
// such as passing a 32-byte hash in an address slot ("want 40 for common.Address").
func isBareHashBlockNumberRejection(ml string) bool {
	return strings.Contains(ml, "hex number > 64 bits") ||
		strings.Contains(ml, "blocknumber") ||
		strings.Contains(ml, "block number") ||
		strings.Contains(ml, "invalid number") ||
		strings.Contains(ml, "invalid block") ||
		strings.Contains(ml, "unknown block") ||
		strings.Contains(ml, "uint64") ||
		strings.Contains(ml, "cannot unmarshal")
}

// isScalarBlockHashTypeRejection reports whether a lowercased decoder error
// indicates the chosen upstream expected a 32-byte block hash (e.g. Geth v1.12
// debug_storageRangeAt expecting common.Hash) rather than proving a scalar
// block-number quantity or standard block tag is malformed.
func isScalarBlockHashTypeRejection(ml string) bool {
	return strings.Contains(ml, "common.hash") ||
		strings.Contains(ml, "want 64") ||
		strings.Contains(ml, "32 bytes") ||
		strings.Contains(ml, "32-byte") ||
		strings.Contains(ml, "expected hash") ||
		strings.Contains(ml, "expected a hash") ||
		strings.Contains(ml, "invalid hash length")
}

func isStandardBlockTag(s string) bool {
	return s == "latest" || s == "earliest"
}

type blockSelectorCompatVerdict uint8

const (
	blockSelectorCompatNone blockSelectorCompatVerdict = iota
	blockSelectorCompatDefaultRetry
	blockSelectorCompatExplicitSweep
)

// isCompatSelectorParam classifies a single JSON-RPC parameter value as a
// compatibility-sensitive block selector: a valid EIP-1898 object selector,
// a "finalized"/"safe"/"pending" block tag (or filter object carrying valid
// compatibility-sensitive fromBlock/toBlock tags), a bare 32-byte hex string
// (which Geth BlockNumberOrHash accepts as a block hash), a canonical scalar
// hex block-number quantity, or a standard block tag ("latest"/"earliest").
func isCompatSelectorParam(v interface{}) (isObjectSelector, isCompatTag, isBareHash, isScalarQuantity, isStandardTag bool) {
	switch x := v.(type) {
	case map[string]interface{}:
		if isValidEip1898SelectorObject(x) {
			return true, false, false, false, false
		}
		if isValidFilterWithCompatTag(x) {
			return false, true, false, false, false
		}
	case string:
		if isCompatBlockTag(x) {
			return false, true, false, false, false
		}
		if isStandardBlockTag(x) {
			return false, false, false, false, true
		}
		if len(x) == 66 && isValidHexString(x) {
			return false, false, true, false, false
		}
		if isValidHexQuantity(x) {
			return false, false, false, true, false
		}
	}
	return false, false, false, false, false
}

// isBlockSelectorCompatibilityRejection reports whether an invalid-argument
// JSON-RPC error is a proven provider-compatibility rejection warranting an
// explicit immediate sweep across other upstreams.
func isBlockSelectorCompatibilityRejection(req *common.NormalizedRequest, ml string) bool {
	return classifyBlockSelectorCompatibilityRejection(req, ml) == blockSelectorCompatExplicitSweep
}

// classifyBlockSelectorCompatibilityRejection classifies an invalid-argument
// JSON-RPC error against the request parameters:
//   - blockSelectorCompatExplicitSweep: proven compatibility rejection (valid
//     EIP-1898 object selector, bare 32-byte block hash rejected by a
//     block-number decoder, or "finalized"/"safe"/"pending" block tag,
//     including nested fromBlock/toBlock bounds on valid filter objects).
//   - blockSelectorCompatDefaultRetry: error only establishes that the chosen
//     provider expected a 32-byte hash (e.g. Geth v1.12 debug_storageRangeAt
//     expecting common.Hash) when the caller sent a valid scalar block-number
//     quantity or standard block tag, preserving configured network retry/hedge.
//   - blockSelectorCompatNone: genuinely malformed client parameter or
//     contradictory filter fields.
func classifyBlockSelectorCompatibilityRejection(req *common.NormalizedRequest, ml string) blockSelectorCompatVerdict {
	if strings.Contains(ml, "cannot specify both") {
		return blockSelectorCompatNone
	}
	if req == nil {
		if strings.Contains(ml, "cannot unmarshal object into") ||
			strings.Contains(ml, "cannot unmarshal non-string into") {
			return blockSelectorCompatExplicitSweep
		}
		return blockSelectorCompatNone
	}
	jrq, err := req.JsonRpcRequest(context.Background())
	if err != nil || jrq == nil {
		if strings.Contains(ml, "cannot unmarshal object into") ||
			strings.Contains(ml, "cannot unmarshal non-string into") {
			return blockSelectorCompatExplicitSweep
		}
		return blockSelectorCompatNone
	}

	// When the upstream explicitly names the rejected parameter index
	// ("invalid argument N: ..."), inspect jrq.Params[N] directly for ANY method
	// (covering debug_storageRangeAt, eth_getLogs, custom L2 methods, etc. without
	// a hardcoded method allowlist), while rejecting errors pointing at unrelated
	// arguments (e.g. malformed address at arg 0 when arg 1 happens to be "safe",
	// or a 32-byte hash placed in an address slot where the decoder reports
	// "want 40 for common.Address").
	if argIdx, hasArgIdx := parseInvalidArgumentIndex(ml); hasArgIdx {
		jrq.RLock()
		var param interface{}
		inBounds := argIdx >= 0 && argIdx < len(jrq.Params)
		if inBounds {
			param = jrq.Params[argIdx]
		}
		jrq.RUnlock()
		if !inBounds {
			return blockSelectorCompatNone
		}
		isObj, isTag, isHash, isScalarQty, isStdTag := isCompatSelectorParam(param)
		if isObj || isTag {
			return blockSelectorCompatExplicitSweep
		}
		if isHash && isBareHashBlockNumberRejection(ml) {
			return blockSelectorCompatExplicitSweep
		}
		if isScalarQty && isScalarBlockHashTypeRejection(ml) {
			return blockSelectorCompatDefaultRetry
		}
		if isStdTag && (isScalarBlockHashTypeRejection(ml) || strings.Contains(ml, "hex string without 0x prefix")) {
			return blockSelectorCompatDefaultRetry
		}
		return blockSelectorCompatNone
	}

	// Without a positional index in the message, check whether any parameter carries
	// a compatibility-sensitive selector and the message refers to object/block parsing.
	jrq.RLock()
	anyObjectSelector := false
	anyCompatTag := false
	anyBareHash := false
	anyScalarQuantity := false
	anyStandardTag := false
	for _, p := range jrq.Params {
		isObj, isTag, isHash, isScalarQty, isStdTag := isCompatSelectorParam(p)
		if isObj {
			anyObjectSelector = true
		}
		if isTag {
			anyCompatTag = true
		}
		if isHash {
			anyBareHash = true
		}
		if isScalarQty {
			anyScalarQuantity = true
		}
		if isStdTag {
			anyStandardTag = true
		}
	}
	jrq.RUnlock()

	if !anyCompatTag {
		if tag := RequestBlockTag(context.Background(), req); isCompatBlockTag(tag) {
			anyCompatTag = true
		}
	}
	if !anyObjectSelector && !anyCompatTag && !anyBareHash && !anyScalarQuantity && !anyStandardTag {
		return blockSelectorCompatNone
	}

	if anyObjectSelector && (strings.Contains(ml, "cannot unmarshal object into") ||
		strings.Contains(ml, "cannot unmarshal non-string into")) {
		return blockSelectorCompatExplicitSweep
	}
	if anyBareHash && isBareHashBlockNumberRejection(ml) {
		return blockSelectorCompatExplicitSweep
	}
	if anyCompatTag && (strings.Contains(ml, "unknown block") ||
		strings.Contains(ml, "invalid block") ||
		strings.Contains(ml, "unsupported block") ||
		strings.Contains(ml, "block tag") ||
		strings.Contains(ml, "blocknumber") ||
		strings.Contains(ml, "finalized") ||
		strings.Contains(ml, "safe") ||
		strings.Contains(ml, "pending")) {
		return blockSelectorCompatExplicitSweep
	}
	if anyScalarQuantity && isScalarBlockHashTypeRejection(ml) {
		return blockSelectorCompatDefaultRetry
	}
	if anyStandardTag && (isScalarBlockHashTypeRejection(ml) || strings.Contains(ml, "hex string without 0x prefix")) {
		return blockSelectorCompatDefaultRetry
	}
	return blockSelectorCompatNone
}
