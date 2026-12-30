package common

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
)

var errorLabelMode = ErrorLabelModeVerbose

func SetErrorLabelMode(mode LabelMode) {
	if mode == ErrorLabelModeCompact || mode == ErrorLabelModeVerbose {
		errorLabelMode = mode
	}
}

func IsNull(err interface{}) bool {
	if err == nil || err == "" {
		return true
	}

	var be *BaseError
	if errors.As(err.(error), &be) {
		return be.Code == ""
	}

	return err == nil
}

func ErrorSummary(err interface{}) string {
	if err == nil {
		return ""
	}

	s := "ErrUnknown"

	if be, ok := err.(StandardError); ok {
		if errorLabelMode == ErrorLabelModeCompact {
			s = string(be.Base().Code)
			if cause := be.GetCause(); cause != nil {
				// For certain errors their underlying cause has more useful information
				if HasErrorCode(
					be,
					ErrCodeFailsafeRetryExceeded,
					ErrCodeUpstreamRequest,
					ErrCodeUpstreamRequestSkipped,
				) {
					if causeSE, ok := cause.(StandardError); ok {
						cd := causeSE.Base().Code
						// For json-rpc errors let's include their numeric code
						if cd == ErrCodeJsonRpcExceptionInternal {
							s += "/" + fmt.Sprintf("%d", causeSE.DeepSearch("normalizedCode"))
						} else {
							s += "/" + string(causeSE.Base().Code)
						}
					}
				}
			}
		} else {
			s = fmt.Sprintf("%s: %s", be.CodeChain(), cleanUpMessage(be.DeepestMessage()))
		}
	} else if e, ok := err.(interface{ Unwrap() []error }); ok {
		errs := e.Unwrap()
		if len(errs) == 1 {
			s = ErrorSummary(errs[0])
		} else if len(errs) > 0 {
			parts := []string{}
			for _, err := range errs {
				if se, ok := err.(StandardError); ok {
					parts = append(parts, se.CodeChain())
				} else {
					parts = append(parts, err.Error())
				}
			}
			s = strings.Join(parts, ", ")
		} else {
			s = "UnknownMultipleErrors"
		}
	} else if e, ok := err.(error); ok {
		if errorLabelMode == ErrorLabelModeCompact {
			if errors.Is(e, context.DeadlineExceeded) {
				s = "ContextDeadlineExceeded"
			} else if errors.Is(e, context.Canceled) {
				s = "ContextCanceled"
			} else {
				s = "GenericError"
			}
		} else {
			s = cleanUpMessage(e.Error())
		}
	} else if str, ok := err.(string); ok {
		if errorLabelMode == ErrorLabelModeCompact {
			s = "StringError"
		} else {
			s = cleanUpMessage(str)
		}
	} else {
		if errorLabelMode == ErrorLabelModeCompact {
			s = "UnknownError"
		} else {
			s = cleanUpMessage(fmt.Sprintf("%v", err))
		}
	}

	return s
}

func ErrorFingerprint(err interface{}) string {
	summary := ErrorSummary(err)
	summary = regexp.MustCompile(`[^a-zA-Z0-9\s_\.-]+`).ReplaceAllString(summary, " ")
	summary = multipleSpaces.ReplaceAllString(summary, " ")
	if len(summary) > 256 {
		summary = summary[:256]
	}
	return summary
}

// Helper to detect benign client disconnect/cancellation scenarios
// These occur when the downstream client closes the connection or when our
// context is canceled (e.g., hedging canceled other attempts).
func IsClientDisconnect(err error) bool {
	if err == nil {
		return false
	}
	// Fast-path for context cancellations/timeouts
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	// net.ErrClosed and common syscall errors
	// We avoid importing syscall names directly if not already present in the file,
	// and rely on substring checks as a safe fallback across platforms.
	msg := err.Error()
	if msg == "use of closed network connection" ||
		strings.Contains(msg, "use of closed network connection") ||
		strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "connection reset by peer") ||
		strings.Contains(msg, "ECONNRESET") ||
		strings.Contains(msg, "EPIPE") {
		return true
	}
	return false
}

var longHash = regexp.MustCompile(`0x[a-fA-F0-9][a-fA-F0-9]+`)
var txHashErr = regexp.MustCompile(`transaction [a-fA-F0-9][a-fA-F0-9][a-fA-F0-9]+`)
var trieNodeErr = regexp.MustCompile(`trie node [a-fA-F0-9][a-fA-F0-9][a-fA-F0-9]+`)
var revertAddr = regexp.MustCompile(`.*execution reverted.*`)
var ipAddr = regexp.MustCompile(`\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}`)
var ddg = regexp.MustCompile(`\d\d+`)
var newlines = regexp.MustCompile(`[\r\n\t]+`)
var multipleSpaces = regexp.MustCompile(`\s{2,}`)
var longAlphanumeric = regexp.MustCompile(`[a-zA-Z0-9-]{31,}`)

func cleanUpMessage(s string) string {
	s = longHash.ReplaceAllString(s, "0xREDACTED")
	s = txHashErr.ReplaceAllString(s, "transaction 0xREDACTED")
	s = trieNodeErr.ReplaceAllString(s, "trie node 0xREDACTED")
	s = revertAddr.ReplaceAllString(s, "execution reverted")
	s = ipAddr.ReplaceAllString(s, "X.X.X.X")
	s = ddg.ReplaceAllString(s, "XX")
	s = newlines.ReplaceAllString(s, " ")
	s = multipleSpaces.ReplaceAllString(s, " ")
	s = longAlphanumeric.ReplaceAllString(s, "XX")

	if len(s) > 512 {
		s = s[:512]
	}

	return s
}

//
// Base Types
//

type ErrorCode string

type BaseError struct {
	Code    ErrorCode              `json:"code,omitempty"`
	Message string                 `json:"message,omitempty"`
	Cause   error                  `json:"cause,omitempty"`
	Details map[string]interface{} `json:"details,omitempty"`
}

type StandardError interface {
	HasCode(...ErrorCode) bool
	CodeChain() string
	DeepestMessage() string
	DeepSearch(key string) interface{}
	GetCause() error
	Base() *BaseError
	MarshalZerologObject(v *zerolog.Event)
	Error() string
}

type RetryableError interface {
	error
	WithRetryableTowardNetwork(bool) RetryableError
}

func (e *BaseError) WithRetryableTowardNetwork(r bool) RetryableError {
	if e != nil {
		if e.Details == nil {
			e.Details = map[string]interface{}{}
		}
		e.Details["retryableTowardNetwork"] = r
	}
	return e
}

// WithRetryableTowardUpstream marks whether err may be retried against the
// same upstream. Fixed per-node refusals (such as -38026 ClientLimitExceededError)
// set false so network failover moves immediately to another upstream without
// re-entering the refusing upstream's own retry loop.
func (e *BaseError) WithRetryableTowardUpstream(r bool) *BaseError {
	if e != nil {
		if e.Details == nil {
			e.Details = map[string]interface{}{}
		}
		e.Details["retryableTowardUpstream"] = r
	}
	return e
}

// WithPermanentMissingData marks a MissingData verdict as permanent — the data
// is skipped/absent, not merely not-yet-indexed — so a time-delayed re-fetch
// cannot change it. Distinct from retryableTowardNetwork (which governs whether
// another *upstream* is worth trying): a skipped slot stays retryable across
// upstreams for one sweep, yet must not trigger a wait-and-retry afterwards.
func (e *BaseError) WithPermanentMissingData(p bool) *BaseError {
	if e != nil {
		if e.Details == nil {
			e.Details = map[string]interface{}{}
		}
		e.Details["permanentMissingData"] = p
	}
	return e
}

// WithHistorySweepContinuation marks MissingData that exists only to continue a
// serial upstream sweep after an incomplete-but-successful JSON-RPC body — not
// proof that the upstream lacked data other peers had.
func (e *BaseError) WithHistorySweepContinuation(p bool) *BaseError {
	if e != nil {
		if e.Details == nil {
			e.Details = map[string]interface{}{}
		}
		e.Details["historySweepContinuation"] = p
	}
	return e
}

func (e *BaseError) GetCode() ErrorCode {
	return e.Code
}

func (e *BaseError) Unwrap() error {
	return e.Cause
}

func (e *BaseError) Error() string {
	var detailsStr string

	if len(e.Details) > 0 {
		s, er := SonicCfg.Marshal(e.Details)
		if er == nil {
			detailsStr = fmt.Sprintf("(%s)", s)
		} else {
			detailsStr = fmt.Sprintf("(%v)", e.Details)
		}
	}

	if e.Cause == nil {
		if detailsStr == "" {
			return fmt.Sprintf("%s: %s", e.Code, e.Message)
		}
		return fmt.Sprintf("%s: %s -> %s", e.Code, e.Message, detailsStr)
	} else {
		if detailsStr == "" {
			return fmt.Sprintf("%s: %s \ncaused by: %v", e.Code, e.Message, e.Cause.Error())
		}
		return fmt.Sprintf("%s: %s -> %s \ncaused by: %v", e.Code, e.Message, detailsStr, e.Cause.Error())
	}
}

func (e *BaseError) CodeChain() string {
	if e.Cause != nil {
		if be, ok := e.Cause.(StandardError); ok {
			return fmt.Sprintf("%s <- %s", e.GetCode(), be.CodeChain())
		}
	}

	return string(e.Code)
}

func (e *BaseError) DeepestMessage() string {
	if e.Cause != nil {
		if be, ok := e.Cause.(StandardError); ok {
			return be.DeepestMessage()
		}
		if e.Cause != nil {
			return e.Cause.Error()
		}
	}

	return e.Message
}
func (e *BaseError) DeepSearch(key string) interface{} {
	if e.Details != nil {
		if v, ok := e.Details[key]; ok {
			return v
		}
	}
	if e.Cause != nil {
		if be, ok := e.Cause.(StandardError); ok {
			return be.DeepSearch(key)
		}
		if cs, ok := e.Cause.(interface{ Unwrap() []error }); ok {
			for _, err := range cs.Unwrap() {
				if be, ok := err.(StandardError); ok {
					ds := be.DeepSearch(key)
					if ds != nil {
						return ds
					}
				}
			}
		}
	}
	return nil
}

func (e *BaseError) GetCause() error {
	return e.Cause
}

func (e BaseError) MarshalJSON() ([]byte, error) {
	type Alias BaseError

	if e.Code == "" || e.Code == "ErrUnknown" || e.Code == "ErrGeneric" {
		if e.Cause != nil {
			return SonicCfg.Marshal(&struct {
				Alias
				Cause interface{} `json:"cause"`
			}{
				Alias: (Alias)(e),
				Cause: e.Cause.Error(),
			})
		}
		return SonicCfg.Marshal(e.Message)
	}

	cause := e.Cause
	if cs, ok := cause.(interface{ Unwrap() []error }); ok {
		// Handle joined errors
		causes := make([]interface{}, 0)
		for _, err := range cs.Unwrap() {
			if se, ok := err.(StandardError); ok {
				causes = append(causes, se)
			} else {
				causes = append(causes, err.Error())
			}
		}
		return SonicCfg.Marshal(&struct {
			Alias
			Cause []interface{} `json:"cause"`
		}{
			Alias: (Alias)(e),
			Cause: causes,
		})
	} else if cs, ok := cause.(StandardError); ok {
		return SonicCfg.Marshal(&struct {
			Alias
			Cause StandardError `json:"cause"`
		}{
			Alias: (Alias)(e),
			Cause: cs,
		})
	} else if cause != nil {
		return SonicCfg.Marshal(&struct {
			Alias
			Cause BaseError `json:"cause"`
		}{
			Alias: (Alias)(e),
			Cause: BaseError{
				Code:    "ErrGeneric",
				Message: cause.Error(),
			},
		})
	}

	return SonicCfg.Marshal(&struct {
		Alias
		Cause interface{} `json:"-"`
	}{
		Alias: (Alias)(e),
	})
}

func (e *BaseError) HasCode(codes ...ErrorCode) bool {
	for _, code := range codes {
		if e.Code == code {
			return true
		}
	}

	if e.Cause != nil {
		if be, ok := e.Cause.(StandardError); ok {
			return be.HasCode(codes...)
		}
		if cs, ok := e.Cause.(interface{ Unwrap() []error }); ok {
			for _, err := range cs.Unwrap() {
				if be, ok := err.(StandardError); ok {
					if be.HasCode(codes...) {
						return true
					}
				}
			}
		}
	}

	return false
}

func (e *BaseError) Base() *BaseError {
	return e
}

func (e *BaseError) MarshalZerologObject(v *zerolog.Event) {
	if e == nil {
		return
	}
	v.Str("code", string(e.Code))
	v.Str("message", e.Message)
	if e.Cause != nil {
		if multiErr, ok := e.Cause.(interface{ Unwrap() []error }); ok {
			v.Interface("cause", multiErr.Unwrap())
		} else if se, ok := e.Cause.(StandardError); ok {
			v.Object("cause", se)
		} else {
			v.Str("cause", e.Cause.Error())
		}
	}
	if e.Details != nil {
		v.Interface("details", e.Details)
	}
}

//
// Initializer / Task Control
//

// TaskFatalError marks a background initialization task as fatal (non-retryable).
// It is intentionally not a StandardError because it's a control signal for the
// initializer rather than a domain error returned to clients.
type TaskFatalError struct {
	Err error
}

func (e *TaskFatalError) Error() string {
	if e == nil || e.Err == nil {
		return "fatal task error"
	}
	return e.Err.Error()
}

func (e *TaskFatalError) Unwrap() error { return e.Err }

func (e *TaskFatalError) IsTaskFatal() bool { return true }

func NewTaskFatal(err error) error { return &TaskFatalError{Err: err} }

//
// Server
//

type ErrInvalidRequest struct{ BaseError }

const ErrCodeInvalidRequest ErrorCode = "ErrInvalidRequest"

var NewErrInvalidRequest = func(cause error) error {
	e := &ErrInvalidRequest{
		BaseError{
			Code:    ErrCodeInvalidRequest,
			Message: "invalid request body or headers",
			Cause:   cause,
		},
	}
	// An invalid/malformed request is rejected identically by every upstream, so it
	// must never be retried: not failed-over to another upstream (network scope, set
	// here) and not re-tried on the same upstream (upstream scope, enforced via
	// IsRetryableTowardsUpstream). IsClientError additionally makes it info severity
	// (the caller's fault), not a critical infra error.
	e.WithRetryableTowardNetwork(false)
	return e
}

func (e *ErrInvalidRequest) ErrorStatusCode() int {
	return http.StatusBadRequest
}

// ErrClientBatchTooLarge rejects a client batch that addresses more requests
// to one network than its maxClientBatchSize allows. None of the batch runs.
type ErrClientBatchTooLarge struct{ BaseError }

const ErrCodeClientBatchTooLarge ErrorCode = "ErrClientBatchTooLarge"

var NewErrClientBatchTooLarge = func(networkId string, batchSize, maxBatchSize int) error {
	return &ErrClientBatchTooLarge{
		BaseError{
			Code:    ErrCodeClientBatchTooLarge,
			Message: fmt.Sprintf("batch of %d requests to network %s exceeds the limit of %d (maxClientBatchSize)", batchSize, networkId, maxBatchSize),
			Details: map[string]interface{}{
				"networkId":          networkId,
				"batchSize":          batchSize,
				"maxClientBatchSize": maxBatchSize,
			},
		},
	}
}

func (e *ErrClientBatchTooLarge) ErrorStatusCode() int {
	return http.StatusBadRequest
}

// ErrRequestBodyTooLarge rejects an HTTP request body longer than
// server.maxRequestBodySize. Reading stops just past the limit; none of it runs.
type ErrRequestBodyTooLarge struct{ BaseError }

const ErrCodeRequestBodyTooLarge ErrorCode = "ErrRequestBodyTooLarge"

var NewErrRequestBodyTooLarge = func(maxBytes int64) error {
	return &ErrRequestBodyTooLarge{
		BaseError{
			Code:    ErrCodeRequestBodyTooLarge,
			Message: fmt.Sprintf("request body exceeds the limit of %d bytes (maxRequestBodySize)", maxBytes),
			Details: map[string]interface{}{
				"maxRequestBodySize": maxBytes,
			},
		},
	}
}

func (e *ErrRequestBodyTooLarge) ErrorStatusCode() int {
	return http.StatusRequestEntityTooLarge
}

// ErrEndpointResponseTooLarge rejects an upstream JSON-RPC response longer
// than network.maxResponseBytes (counted after gzip decompression). Reading
// stops as soon as the limit is crossed. Deliberately distinct from
// ErrEndpointRequestTooLarge so it neither retries other upstreams nor feeds
// eth_getLogs splitting/merging.
type ErrEndpointResponseTooLarge struct{ BaseError }

const ErrCodeEndpointResponseTooLarge ErrorCode = "ErrEndpointResponseTooLarge"

var NewErrEndpointResponseTooLarge = func(maxBytes int64) error {
	return &ErrEndpointResponseTooLarge{
		BaseError{
			Code:    ErrCodeEndpointResponseTooLarge,
			Message: fmt.Sprintf("upstream response exceeds the limit of %d bytes (maxResponseBytes)", maxBytes),
			Details: map[string]interface{}{
				"maxResponseBytes":       maxBytes,
				"retryableTowardNetwork": false,
			},
		},
	}
}

func (e *ErrEndpointResponseTooLarge) ErrorStatusCode() int {
	return http.StatusRequestEntityTooLarge
}

// ErrSharedResponseLimitExceeded is wrapped as the plain cause of an
// ErrEndpointTransportFailure when a shared upstream response (multi-item HTTP
// batch or WebSocket connection) crosses maxResponseBytes before the oversized
// payload can be attributed to one caller. Because it is a plain error (not a
// StandardError), callers still retry cleanly while upstream health tracking
// and circuit breakers ignore it instead of penalizing a healthy upstream.
var ErrSharedResponseLimitExceeded = errors.New("shared upstream response exceeded maxResponseBytes")

// ErrSharedBatchDeadlineExceeded is wrapped as the plain cause of an
// ErrEndpointRequestTimeout when a shared HTTP JSON-RPC batch is aborted by
// another request's earlier deadline before this request's own deadline
// expired. Because it stays wrapped in ErrEndpointRequestTimeout, bystanders
// remain retryable toward the network while upstream circuit breakers ignore
// it instead of penalizing a healthy upstream for an unrelated tight caller
// deadline.
var ErrSharedBatchDeadlineExceeded = errors.New("shared http batch deadline exceeded before this request's own deadline")

type ErrInvalidUrlPath struct{ BaseError }

const ErrCodeInvalidUrlPath ErrorCode = "ErrInvalidUrlPath"

var NewErrInvalidUrlPath = func(reason, path string) error {
	return &ErrInvalidUrlPath{
		BaseError{
			Code:    ErrCodeInvalidUrlPath,
			Message: fmt.Sprintf("url path is not valid: %s", reason),
			Details: map[string]interface{}{
				"providedPath": path,
			},
		},
	}
}

func (e *ErrInvalidUrlPath) ErrorStatusCode() int {
	return http.StatusBadRequest
}

type ErrInvalidConfig struct{ BaseError }

var NewErrInvalidConfig = func(message string) error {
	return &ErrInvalidConfig{
		BaseError{
			Code:    "ErrInvalidConfig",
			Message: message,
		},
	}
}

type ErrRequestTimeout struct{ BaseError }

var NewErrRequestTimeout = func(timeout time.Duration) error {
	return &ErrRequestTimeout{
		BaseError{
			Code:    "ErrRequestTimeout",
			Message: "request timed out before any upstream could respond",
			Details: map[string]interface{}{
				"timeoutSeconds": timeout.Seconds(),
			},
		},
	}
}

func (e *ErrRequestTimeout) ErrorStatusCode() int {
	return http.StatusGatewayTimeout
}

type ErrInternalServerError struct{ BaseError }

var NewErrInternalServerError = func(cause error) error {
	return &ErrInternalServerError{
		BaseError{
			Code:    "ErrInternalServerError",
			Message: "internal server error",
			Cause:   cause,
		},
	}
}

//
// Auth
//

type ErrAuthUnauthorized struct{ BaseError }

const ErrCodeAuthUnauthorized ErrorCode = "ErrAuthUnauthorized"

// AuthUnauthorizedReason is a stable denial class for ErrAuthUnauthorized.
// Message text is derived from the reason so callers do not invent labels.
type AuthUnauthorizedReason string

const (
	AuthUnauthorizedReasonTokenExpired     AuthUnauthorizedReason = "token_expired"
	AuthUnauthorizedReasonInvalidSignature AuthUnauthorizedReason = "invalid_signature"
)

func (r AuthUnauthorizedReason) Message() string {
	switch r {
	case AuthUnauthorizedReasonTokenExpired:
		return "token expired"
	case AuthUnauthorizedReasonInvalidSignature:
		return "invalid signature"
	default:
		return string(r)
	}
}

// NewErrAuthUnauthorized builds ErrAuthUnauthorized with a closed reason label
// for metrics (Details.reason) and a separate client-facing message.
var NewErrAuthUnauthorized = func(strategy, reason, message string) error {
	return &ErrAuthUnauthorized{
		BaseError{
			Code:    ErrCodeAuthUnauthorized,
			Message: message,
			Details: map[string]interface{}{
				"strategy": strategy,
				"reason":   reason,
			},
		},
	}
}

// NewErrAuthUnauthorizedReason builds ErrAuthUnauthorized with Message from reason.
var NewErrAuthUnauthorizedReason = func(strategy string, reason AuthUnauthorizedReason) error {
	return NewErrAuthUnauthorized(strategy, string(reason), reason.Message())
}

func (e *ErrAuthUnauthorized) ErrorStatusCode() int {
	return http.StatusUnauthorized
}

func (e *ErrAuthUnauthorized) Reason() AuthUnauthorizedReason {
	if e == nil || e.Details == nil {
		return ""
	}
	if r, ok := e.Details["reason"].(AuthUnauthorizedReason); ok {
		return r
	}
	if s, ok := e.Details["reason"].(string); ok {
		return AuthUnauthorizedReason(s)
	}
	return ""
}

type ErrAuthRateLimitRuleExceeded struct{ BaseError }

const ErrCodeAuthRateLimitRuleExceeded ErrorCode = "ErrAuthRateLimitRuleExceeded"

var NewErrAuthRateLimitRuleExceeded = func(projectId, strategy, budget, rule, userId, clientIp string) error {
	return &ErrAuthRateLimitRuleExceeded{
		BaseError{
			Code:    ErrCodeAuthRateLimitRuleExceeded,
			Message: "auth-level rate limit rule exceeded",
			Details: map[string]interface{}{
				"projectId": projectId,
				"strategy":  strategy,
				"budget":    budget,
				"rule":      rule,
				"userId":    userId,
				"clientIp":  clientIp,
			},
		},
	}
}

func (e *ErrAuthRateLimitRuleExceeded) ErrorStatusCode() int {
	return http.StatusTooManyRequests
}

//
// Projects
//

type ErrProjectNotFound struct{ BaseError }

const ErrCodeProjectNotFound ErrorCode = "ErrProjectNotFound"

var NewErrProjectNotFound = func(projectId string) error {
	return &ErrProjectNotFound{
		BaseError{
			Code:    ErrCodeProjectNotFound,
			Message: fmt.Sprintf("project '%s' not configured in the config", projectId),
		},
	}
}

func (e *ErrProjectNotFound) ErrorStatusCode() int {
	return http.StatusNotFound
}

type ErrProjectMethodIgnored struct{ BaseError }

const ErrCodeProjectMethodIgnored ErrorCode = "ErrProjectMethodIgnored"

var NewErrProjectMethodIgnored = func(projectId string, method string) error {
	return &ErrProjectMethodIgnored{
		BaseError{
			Code:    ErrCodeProjectMethodIgnored,
			Message: fmt.Sprintf("method not supported: %s", method),
			Details: map[string]interface{}{
				"projectId": projectId,
				"method":    method,
			},
		},
	}
}

func (e *ErrProjectMethodIgnored) ErrorStatusCode() int {
	return http.StatusOK
}

type ErrProjectAlreadyExists struct{ BaseError }

var NewErrProjectAlreadyExists = func(projectId string) error {
	return &ErrProjectAlreadyExists{
		BaseError{
			Code:    "ErrProjectAlreadyExists",
			Message: "project already exists",
			Details: map[string]interface{}{
				"projectId": projectId,
			},
		},
	}
}

//
// Networks
//

const ErrCodeNetworkNotFound ErrorCode = "ErrNetworkNotFound"

type ErrNetworkNotFound struct{ BaseError }

var NewErrNetworkNotFound = func(networkId string) error {
	return &ErrNetworkNotFound{
		BaseError{
			Code:    ErrCodeNetworkNotFound,
			Message: "network not configured in the config",
			Details: map[string]interface{}{
				"networkId": networkId,
			},
		},
	}
}

func (e *ErrNetworkNotFound) ErrorStatusCode() int {
	return http.StatusNotFound
}

type ErrUnknownNetworkID struct{ BaseError }

var NewErrUnknownNetworkID = func(arch NetworkArchitecture) error {
	return &ErrUnknownNetworkID{
		BaseError{
			Code:    "ErrUnknownNetworkID",
			Message: "could not resolve network ID not from config nor from the upstreams",
			Details: map[string]interface{}{
				"architecture": arch,
			},
		},
	}
}

func (e *ErrUnknownNetworkID) ErrorStatusCode() int {
	return http.StatusBadRequest
}

type ErrUnknownNetworkArchitecture struct{ BaseError }

var NewErrUnknownNetworkArchitecture = func(arch NetworkArchitecture) error {
	return &ErrUnknownNetworkArchitecture{
		BaseError{
			Code:    "ErrUnknownNetworkArchitecture",
			Message: "unknown network architecture",
			Details: map[string]interface{}{
				"architecture": arch,
			},
		},
	}
}

func (e *ErrUnknownNetworkArchitecture) ErrorStatusCode() int {
	return http.StatusBadRequest
}

type ErrNotImplemented struct{ BaseError }

const ErrCodeNotImplemented ErrorCode = "ErrNotImplemented"

var NewErrNotImplemented = func(msg string) error {
	return &ErrNotImplemented{
		BaseError{
			Code:    ErrCodeNotImplemented,
			Message: msg,
		},
	}
}

func (e *ErrNotImplemented) ErrorStatusCode() int {
	return http.StatusNotImplemented
}

type ErrInvalidEvmChainId struct{ BaseError }

var NewErrInvalidEvmChainId = func(chainId any) error {
	return &ErrInvalidEvmChainId{
		BaseError{
			Code:    "ErrInvalidEvmChainId",
			Message: "invalid EVM chain ID, it must be a number",
			Details: map[string]interface{}{
				"chainId": fmt.Sprintf("%+v", chainId),
			},
		},
	}
}

func (e *ErrInvalidEvmChainId) ErrorStatusCode() int {
	return http.StatusBadRequest
}

type ErrFinalizedBlockUnavailable struct{ BaseError }

const ErrCodeFinalizedBlockUnavailable ErrorCode = "ErrFinalizedBlockUnavailable"

var NewErrFinalizedBlockUnavailable = func(blockNumber int64) error {
	return &ErrFinalizedBlockUnavailable{
		BaseError{
			Code:    ErrCodeFinalizedBlockUnavailable,
			Message: "finalized/latest blocks are not available yet when checking block finality",
			Details: map[string]interface{}{
				"blockNumber": blockNumber,
			},
		},
	}
}

//
// Upstreams
//

type UpstreamAwareError struct {
	upstream Upstream `json:"-"`
}

func (e *UpstreamAwareError) Upstream() Upstream {
	return e.upstream
}

type ErrUpstreamClientInitialization struct {
	UpstreamAwareError
	BaseError
}

// Note: ErrUpstreamClientInitialization deliberately does not implement
// IsTaskFatal — the same constructor is used for both permanent
// (chainId-mismatch, parse-error, unsupported-type) and transient (RPC/network
// failure during chainId detection) causes. Call sites that know the cause is
// permanent wrap with common.NewTaskFatal() so the Initializer stops retrying.
// Leaving this unimplemented keeps transient failures retryable — a provider
// outage during startup should be recoverable once the provider returns.

var NewErrUpstreamClientInitialization = func(cause error, upstream Upstream) error {
	return &ErrUpstreamClientInitialization{
		UpstreamAwareError: UpstreamAwareError{
			upstream: upstream,
		},
		BaseError: BaseError{
			Code:    "ErrUpstreamClientInitialization",
			Message: "could not initialize upstream client",
			Cause:   cause,
			Details: map[string]interface{}{
				"upstreamId": upstream.Id(),
			},
		},
	}
}

type ErrUpstreamRequest struct {
	UpstreamAwareError
	BaseError
}

const ErrCodeUpstreamRequest ErrorCode = "ErrUpstreamRequest"

var NewErrUpstreamRequest = func(cause error, upstream Upstream, networkId, method string, duration time.Duration, attempts, retries, hedges int) error {
	details := map[string]interface{}{
		"durationMs": duration.Milliseconds(),
		"networkId":  networkId,
		"method":     method,
		"attempts":   attempts,
		"retries":    retries,
		"hedges":     hedges,
	}
	if upstream != nil && upstream.Id() != "" {
		details["upstreamId"] = upstream.Id()
	}
	return &ErrUpstreamRequest{
		UpstreamAwareError: UpstreamAwareError{
			upstream: upstream,
		},
		BaseError: BaseError{
			Code:    ErrCodeUpstreamRequest,
			Message: "failed to make request to upstream",
			Cause:   cause,
			Details: details,
		},
	}
}

func (e *ErrUpstreamRequest) IsObjectNull() bool {
	return e == nil || e.Code == ""
}

func (e *ErrUpstreamRequest) UpstreamId() string {
	if e.Details == nil {
		return ""
	}
	if upstreamId, ok := e.Details["upstreamId"].(string); ok {
		return upstreamId
	}
	return ""
}

func (e *ErrUpstreamRequest) FromCache() bool {
	return false
}

func (e *ErrUpstreamRequest) Attempts() int {
	if e.Details == nil {
		return 0
	}
	if attempts, ok := e.Details["attempts"].(int); ok {
		return attempts
	}
	return 0
}

func (e *ErrUpstreamRequest) Retries() int {
	if e.Details == nil {
		return 0
	}
	if retries, ok := e.Details["retries"].(int); ok {
		return retries
	}
	return 0
}

func (e *ErrUpstreamRequest) Hedges() int {
	if e.Details == nil {
		return 0
	}
	if hedges, ok := e.Details["hedges"].(int); ok {
		return hedges
	}
	return 0
}

type ErrUpstreamMalformedResponse struct {
	UpstreamAwareError
	BaseError
}

var NewErrUpstreamMalformedResponse = func(cause error, upstream Upstream) error {
	return &ErrUpstreamMalformedResponse{
		UpstreamAwareError: UpstreamAwareError{
			upstream: upstream,
		},
		BaseError: BaseError{
			Code:    "ErrUpstreamMalformedResponse",
			Message: "malformed response from upstream",
			Cause:   cause,
			Details: map[string]interface{}{
				"upstreamId": upstream.Id(),
			},
		},
	}
}

func (e *ErrUpstreamMalformedResponse) ErrorStatusCode() int {
	return http.StatusBadRequest
}

type ErrUpstreamsExhausted struct {
	BaseError
	req *NormalizedRequest
}

func (e *ErrUpstreamsExhausted) Request() *NormalizedRequest {
	return e.req
}

const ErrCodeUpstreamsExhausted ErrorCode = "ErrUpstreamsExhausted"

// orderCauses drains a per-upstream error map into a slice with a deterministic,
// data-safe total order.
//
// sync.Map.Range yields Go-map order, which varies run to run. Everything
// downstream that picks ONE representative cause out of the bundle — most
// visibly TranslateToJsonRpcException's dominance scan — would then hand the
// client a different wire code on every request for an identical set of
// upstream failures. The order imposed here is the single source of
// determinism for all of them.
//
// Two ranks, both architecture-neutral:
//
//  1. Retryable-toward-network causes before terminal ones. When upstreams
//     disagree about the same datum — one says "not available yet", another
//     says "gone forever" — the retryable verdict is the safe representative.
//     Reporting "gone forever" can make a consumer permanently skip data that
//     does exist (unrecoverable); reporting "not yet" merely costs a retry.
//     This reads the very same flag the retry path consults, so no
//     chain-specific error code leaks into common/.
//  2. Then by upstream id, so equally-retryable causes still have exactly one
//     canonical order. Causes that tie on both ranks fall back to their text;
//     if that also ties they are indistinguishable to every consumer.
func orderCauses(ersObj *sync.Map) []error {
	if ersObj == nil {
		return nil
	}
	type orderedCause struct {
		err       error
		key       string
		retryable bool
	}
	ocs := []orderedCause{}
	ersObj.Range(func(key, value any) bool {
		err, ok := value.(error)
		if !ok || err == nil {
			return true
		}
		ocs = append(ocs, orderedCause{
			err:       err,
			key:       causeSortKey(key, err),
			retryable: IsRetryableTowardNetwork(err),
		})
		return true
	})
	sort.Slice(ocs, func(i, j int) bool {
		a, b := &ocs[i], &ocs[j]
		if a.retryable != b.retryable {
			return a.retryable
		}
		if a.key != b.key {
			return a.key < b.key
		}
		// ponytail: Error() only on a key tie (same upstream twice, or
		// upstream-less causes) — never on the common path.
		return a.err.Error() < b.err.Error()
	})
	ers := make([]error, len(ocs))
	for i := range ocs {
		ers[i] = ocs[i].err
	}
	return ers
}

// causeSortKey derives a stable identity for one cause of an exhausted bundle.
// Callers key the map by the Upstream itself; tests key it by id string. Either
// way the id is the natural key (at most one cause per upstream). Falls back to
// the upstream carried on the error, then to the error text — never to the map
// key's address, which would not be stable across runs.
func causeSortKey(key any, err error) string {
	switch k := key.(type) {
	case Upstream:
		if k != nil {
			return k.Id()
		}
	case string:
		return k
	}
	var ue interface{ Upstream() Upstream }
	if errors.As(err, &ue) {
		if up := ue.Upstream(); up != nil {
			return up.Id()
		}
	}
	return err.Error()
}

var NewErrUpstreamsExhausted = func(
	req *NormalizedRequest,
	ersObj *sync.Map,
	prjId, netId, method string,
	duration time.Duration,
	attempts, retries, hedges, upstreams int,
) error {
	ers := orderCauses(ersObj)
	e := &ErrUpstreamsExhausted{
		BaseError: BaseError{
			Code:    ErrCodeUpstreamsExhausted,
			Message: "all upstream attempts failed",
			Cause:   errors.Join(ers...),
			Details: map[string]interface{}{
				"durationMs": duration.Milliseconds(),
				"projectId":  prjId,
				"networkId":  netId,
				"method":     method,
				"attempts":   attempts,
				"retries":    retries,
				"hedges":     hedges,
				"upstreams":  upstreams,
			},
		},
		req: req,
	}

	sm := e.SummarizeCauses()
	if sm != "" {
		e.Message += " (" + sm + ")"
	}

	return e
}

func NewErrUpstreamsExhaustedWithCause(cause error) error {
	return &ErrUpstreamsExhausted{
		BaseError: BaseError{
			Code:    ErrCodeUpstreamsExhausted,
			Message: "all upstream attempts failed",
			Cause:   cause,
		},
	}
}

func (e *ErrUpstreamsExhausted) Upstreams() []Upstream {
	if e == nil {
		return nil
	}
	ups := []Upstream{}
	for _, child := range e.Errors() {
		var ue interface{ Upstream() Upstream }
		if errors.As(child, &ue) {
			if up := ue.Upstream(); up != nil {
				ups = append(ups, up)
			}
		}
	}
	return ups
}

func (e *ErrUpstreamsExhausted) IsObjectNull() bool {
	return e == nil || e.Code == ""
}

func (e *ErrUpstreamsExhausted) CodeChain() string {
	codeChain := string(e.Code)

	if e.Cause == nil {
		return codeChain
	}

	s := e.SummarizeCauses()
	if s != "" {
		return codeChain
	}

	return codeChain
}

func (e *ErrUpstreamsExhausted) SummarizeCauses() string {
	if joinedErr, ok := e.Cause.(interface{ Unwrap() []error }); ok {
		unsupported := 0
		missing := 0
		timeout := 0
		serverError := 0
		rateLimit := 0
		cbOpen := 0
		billing := 0
		skips := 0
		ignores := 0
		auth := 0
		other := 0
		client := 0
		transport := 0
		cancelled := 0
		unsynced := 0
		excluded := 0
		nodeTypeMismatch := 0
		tooLarge := 0
		validation := 0

		for _, e := range joinedErr.Unwrap() {
			if HasErrorCode(e, ErrCodeEndpointUnsupported) {
				unsupported++
				continue
			} else if HasErrorCode(e, ErrCodeEndpointMissingData) {
				missing++
				continue
			} else if HasErrorCode(e, ErrCodeEndpointCapacityExceeded) ||
				HasErrorCode(e, ErrCodeUpstreamRateLimitRuleExceeded) {
				rateLimit++
				continue
			} else if HasErrorCode(e, ErrCodeEndpointBillingIssue) {
				billing++
				continue
			} else if HasErrorCode(e, ErrCodeFailsafeCircuitBreakerOpen) {
				cbOpen++
				continue
			} else if IsTimeout(e) {
				timeout++
				continue
			} else if HasErrorCode(e, ErrCodeEndpointServerSideException) {
				serverError++
				continue
			} else if HasErrorCode(e, ErrCodeUpstreamHedgeCancelled) {
				cancelled++
				continue
			} else if HasErrorCode(e, ErrCodeEndpointClientSideException, ErrCodeJsonRpcRequestUnmarshal, ErrCodeJsonRpcRequestInvalidId, ErrCodeInvalidRequest, ErrCodeInvalidUrlPath) {
				client++
				continue
			} else if HasErrorCode(e, ErrCodeEndpointTransportFailure) {
				transport++
				continue
			} else if HasErrorCode(e, ErrCodeUpstreamSyncing, ErrCodeUpstreamBlockUnavailable) {
				unsynced++
				continue
			} else if HasErrorCode(e, ErrCodeUpstreamExcludedByPolicy) {
				excluded++
				continue
			} else if HasErrorCode(e, ErrCodeUpstreamNodeTypeMismatch) {
				nodeTypeMismatch++
				continue
			} else if HasErrorCode(e, ErrCodeUpstreamMethodIgnored) {
				ignores++
				continue
			} else if HasErrorCode(e, ErrCodeUpstreamRequestSkipped) {
				skips++
				continue
			} else if HasErrorCode(e, ErrCodeEndpointRequestTooLarge, ErrCodeEndpointResponseTooLarge, ErrCodeGetLogsExceededMaxAllowedRange, ErrCodeGetLogsExceededMaxAllowedAddresses, ErrCodeGetLogsExceededMaxAllowedTopics) {
				tooLarge++
				continue
			} else if HasErrorCode(e, ErrCodeEndpointUnauthorized) {
				auth++
				continue
			} else if HasErrorCode(e, ErrCodeEndpointContentValidation) {
				validation++
				continue
			} else {
				other++
			}
		}

		reasons := []string{}
		if unsupported > 0 {
			reasons = append(reasons, fmt.Sprintf("%d upstream unsupported method", unsupported))
		}
		if missing > 0 {
			reasons = append(reasons, fmt.Sprintf("%d upstream missing data", missing))
		}
		if timeout > 0 {
			reasons = append(reasons, fmt.Sprintf("%d upstream timeout", timeout))
		}
		if serverError > 0 {
			reasons = append(reasons, fmt.Sprintf("%d upstream server errors", serverError))
		}
		if rateLimit > 0 {
			reasons = append(reasons, fmt.Sprintf("%d upstream rate limited", rateLimit))
		}
		if cbOpen > 0 {
			reasons = append(reasons, fmt.Sprintf("%d upstream circuit breaker open", cbOpen))
		}
		if billing > 0 {
			reasons = append(reasons, fmt.Sprintf("%d upstream billing issues", billing))
		}
		if transport > 0 {
			reasons = append(reasons, fmt.Sprintf("%d upstream transport errors", transport))
		}
		if excluded > 0 {
			reasons = append(reasons, fmt.Sprintf("%d upstream excluded by policy", excluded))
		}
		if ignores > 0 {
			reasons = append(reasons, fmt.Sprintf("%d upstream method ignored", ignores))
		}
		if skips > 0 {
			reasons = append(reasons, fmt.Sprintf("%d upstream skipped", skips))
		}
		if tooLarge > 0 {
			reasons = append(reasons, fmt.Sprintf("%d upstream too large complaints", tooLarge))
		}
		if auth > 0 {
			reasons = append(reasons, fmt.Sprintf("%d upstream unauthorized", auth))
		}
		if unsynced > 0 {
			reasons = append(reasons, fmt.Sprintf("%d upstream not synced", unsynced))
		}
		if validation > 0 {
			reasons = append(reasons, fmt.Sprintf("%d upstream validation mismatch", validation))
		}
		if other > 0 {
			reasons = append(reasons, fmt.Sprintf("%d upstream unknown errors", other))
		}
		if nodeTypeMismatch > 0 {
			reasons = append(reasons, fmt.Sprintf("%d node type mismatches", nodeTypeMismatch))
		}
		if cancelled > 0 {
			reasons = append(reasons, fmt.Sprintf("%d hedges cancelled", cancelled))
		}
		if client > 0 {
			reasons = append(reasons, fmt.Sprintf("%d user errors", client))
		}

		return strings.Join(reasons, ", ")
	}

	return ""
}

// IsTimeout reports whether err is a deadline that ran out: the request's,
// the network's, or a failsafe timeout.
func IsTimeout(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || HasErrorCode(err, ErrCodeEndpointRequestTimeout, ErrCodeNetworkRequestTimeout, ErrCodeFailsafeTimeoutExceeded)
}

func (e *ErrUpstreamsExhausted) Errors() []error {
	if e == nil || e.Cause == nil {
		return nil
	}

	errs, ok := e.Cause.(interface{ Unwrap() []error })
	if !ok {
		return nil
	}

	return errs.Unwrap()
}

func (e *ErrUpstreamsExhausted) DeepestMessage() string {
	if e.Cause == nil {
		return e.Message
	}

	s := e.SummarizeCauses()
	if s != "" {
		return s
	}

	if joinedErr, ok := e.Cause.(interface{ Unwrap() []error }); ok {
		children := joinedErr.Unwrap()
		if len(children) == 1 && children[0] != nil {
			if ste, ok := children[0].(StandardError); ok {
				return ste.DeepestMessage()
			} else {
				return children[0].Error()
			}
		}
		return ""
	}

	return ""
}

func (e *ErrUpstreamsExhausted) UpstreamId() string {
	if val := e.DeepSearch("upstreamId"); val != nil {
		if s, ok := val.(string); ok {
			return s
		}
	}
	return ""
}

func (e *ErrUpstreamsExhausted) FromCache() bool {
	return false
}

func (e *ErrUpstreamsExhausted) Attempts() int {
	if e.Details == nil {
		return 0
	}
	if attempts, ok := e.Details["attempts"].(int); ok {
		return attempts
	}
	return 0
}

func (e *ErrUpstreamsExhausted) Retries() int {
	if e.Details == nil {
		return 0
	}
	if retries, ok := e.Details["retries"].(int); ok {
		return retries
	}
	return 0
}

func (e *ErrUpstreamsExhausted) Hedges() int {
	if e.Details == nil {
		return 0
	}
	if hedges, ok := e.Details["hedges"].(int); ok {
		return hedges
	}
	return 0
}

type ErrNoUpstreamsLeftToSelect struct{ BaseError }

const ErrCodeNoUpstreamsLeftToSelect ErrorCode = "ErrNoUpstreamsLeftToSelect"

var NewErrNoUpstreamsLeftToSelect = func(r *NormalizedRequest, reason string) error {
	m, _ := r.Method()
	details := map[string]interface{}{
		"method": m,
	}
	for _, u := range r.upstreamList {
		state := "unknown"
		if errVal, ok := r.ErrorsByUpstream.Load(u); ok {
			if err, isErr := errVal.(error); isErr && HasErrorCode(err, ErrCodeEndpointMissingData) {
				state = "empty_response"
			} else {
				state = "errored"
			}
		} else if _, ok := r.ConsumedUpstreams.Load(u); ok {
			state = "consumed"
		} else {
			state = "available"
		}
		details[u.Id()] = state
	}
	return &ErrNoUpstreamsLeftToSelect{
		BaseError{
			Code:    ErrCodeNoUpstreamsLeftToSelect,
			Message: fmt.Sprintf("no upstreams left to select, %s", reason),
			Details: details,
		},
	}
}

type ErrNoUpstreamsDefined struct{ BaseError }

var NewErrNoUpstreamsDefined = func(project string) error {
	return &ErrNoUpstreamsDefined{
		BaseError{
			Code:    "ErrNoUpstreamsDefined",
			Message: "no upstreams defined for project",
			Details: map[string]interface{}{
				"project": project,
			},
		},
	}
}

func (e *ErrNoUpstreamsDefined) ErrorStatusCode() int { return http.StatusNotFound }

type ErrNoUpstreamsFound struct{ BaseError }

var NewErrNoUpstreamsFound = func(project string, network string) error {
	return &ErrNoUpstreamsFound{
		BaseError{
			Code:    "ErrNoUpstreamsFound",
			Message: fmt.Sprintf("no upstreams found for network '%s' and project '%s'", network, project),
			Details: map[string]interface{}{
				"project": project,
				"network": network,
			},
		},
	}
}

func (e *ErrNoUpstreamsFound) ErrorStatusCode() int { return http.StatusNotFound }

// ErrNetworkInitializing indicates that the network is still initializing (e.g., providers
// are being bootstrapped) and the client should retry shortly.
type ErrNetworkInitializing struct{ BaseError }

const ErrCodeNetworkInitializing ErrorCode = "ErrNetworkInitializing"

var NewErrNetworkInitializing = func(project string, network string) error {
	return &ErrNetworkInitializing{
		BaseError{
			Code:    ErrCodeNetworkInitializing,
			Message: fmt.Sprintf("network '%s' for project '%s' is initializing; please retry shortly", network, project),
			Details: map[string]interface{}{
				"project": project,
				"network": network,
			},
		},
	}
}

func (e *ErrNetworkInitializing) ErrorStatusCode() int { return http.StatusServiceUnavailable }

// ErrNetworkNoUpstreamsAvailable is the terminal counterpart of
// ErrNetworkInitializing: the network has been initializing for longer than
// NoUpstreamsAvailableAfter and still has zero upstreams registered.
//
// It exists because "initializing; please retry shortly" is true of the first
// seconds and a lie after the first hour. A chain that no configured upstream
// or provider serves — removed from config, deprecated, never supported — sits
// in that state permanently, so callers keep retrying and operators read the
// message as a temporary blip. This one names the actual condition.
//
// It maps to 404, not 503. The state is terminal rather than transient: once a
// network has sat past NoUpstreamsAvailableAfter with zero upstreams registered,
// no amount of caller retrying changes the outcome — the project does not serve
// that network. A 5xx invites a retry that cannot succeed and reports what is
// really a coverage gap as a server fault. Operators should alert on the
// erpc_network_no_upstreams_available_total counter, which is emitted regardless
// of the wire status.
type ErrNetworkNoUpstreamsAvailable struct{ BaseError }

const ErrCodeNetworkNoUpstreamsAvailable ErrorCode = "ErrNetworkNoUpstreamsAvailable"

var NewErrNetworkNoUpstreamsAvailable = func(project string, network string) error {
	return &ErrNetworkNoUpstreamsAvailable{
		BaseError{
			Code: ErrCodeNetworkNoUpstreamsAvailable,
			Message: fmt.Sprintf(
				"no RPC providers are available for network '%s' in project '%s'",
				network, project,
			),
			Details: map[string]interface{}{
				"project": project,
				"network": network,
			},
		},
	}
}

func (e *ErrNetworkNoUpstreamsAvailable) ErrorStatusCode() int {
	return http.StatusNotFound
}

// ErrNetworkNotSupported indicates that providers do not support the requested network
// and no static upstreams exist. It should be treated as fatal for initialization tasks.
type ErrNetworkNotSupported struct{ BaseError }

const ErrCodeNetworkNotSupported ErrorCode = "ErrNetworkNotSupported"

var NewErrNetworkNotSupported = func(project string, network string) error {
	return &ErrNetworkNotSupported{
		BaseError{
			Code:    ErrCodeNetworkNotSupported,
			Message: fmt.Sprintf("network '%s' is not supported for project '%s'", network, project),
			Details: map[string]interface{}{
				"project": project,
				"network": network,
			},
		},
	}
}

func (e *ErrNetworkNotSupported) ErrorStatusCode() int { return http.StatusNotFound }

type ErrUpstreamNetworkNotDetected struct {
	UpstreamAwareError
	BaseError
}

var NewErrUpstreamNetworkNotDetected = func(projectId string, upstream Upstream) error {
	return &ErrUpstreamNetworkNotDetected{
		UpstreamAwareError: UpstreamAwareError{
			upstream: upstream,
		},
		BaseError: BaseError{
			Code:    "ErrUpstreamNetworkNotDetected",
			Message: "network not detected for upstream either from config nor by calling the endpoint",
			Details: map[string]interface{}{
				"projectId":  projectId,
				"upstreamId": upstream.Id(),
			},
		},
	}
}

type ErrUpstreamInitialization struct{ BaseError }

var NewErrUpstreamInitialization = func(cause error, upstreamId string) error {
	return &ErrUpstreamInitialization{
		BaseError{
			Code:    "ErrUpstreamInitialization",
			Message: "failed to initialize upstream",
			Cause:   cause,
			Details: map[string]interface{}{
				"upstreamId": upstreamId,
			},
		},
	}
}

type ErrUpstreamRequestSkipped struct{ BaseError }

const ErrCodeUpstreamRequestSkipped ErrorCode = "ErrUpstreamRequestSkipped"

var NewErrUpstreamRequestSkipped = func(reason error, upstreamId string) error {
	return &ErrUpstreamRequestSkipped{
		BaseError{
			Code:    ErrCodeUpstreamRequestSkipped,
			Message: "skipped forwarding request to upstream",
			Cause:   reason,
			Details: map[string]interface{}{
				"upstreamId": upstreamId,
			},
		},
	}
}

func (e *ErrUpstreamRequestSkipped) ErrorStatusCode() int {
	return http.StatusNotAcceptable
}

// ErrUpstreamBlockUnavailable indicates the upstream doesn't have the requested block yet,
// but may have it soon (unlike ErrUpstreamRequestSkipped which is permanent).
// This error is retryable at the network level.
type ErrUpstreamBlockUnavailable struct{ BaseError }

const ErrCodeUpstreamBlockUnavailable ErrorCode = "ErrUpstreamBlockUnavailable"

var NewErrUpstreamBlockUnavailable = func(upstreamId string, blockNumber int64, latestBlock int64, finalizedBlock int64) error {
	return &ErrUpstreamBlockUnavailable{
		BaseError{
			Code:    ErrCodeUpstreamBlockUnavailable,
			Message: "upstream does not have the requested block yet",
			Details: map[string]interface{}{
				"upstreamId":     upstreamId,
				"blockNumber":    blockNumber,
				"latestBlock":    latestBlock,
				"finalizedBlock": finalizedBlock,
			},
		},
	}
}

func (e *ErrUpstreamBlockUnavailable) ErrorStatusCode() int {
	return http.StatusServiceUnavailable
}

// ErrUpstreamTagStateStale: the tag-state gate skipped the upstream for a
// tag request, its "latest" state being stale (spec §6.11). Its own code,
// never ErrUpstreamBlockUnavailable, so it never makes an answer -32014.
type ErrUpstreamTagStateStale struct{ BaseError }

const ErrCodeUpstreamTagStateStale ErrorCode = "ErrUpstreamTagStateStale"

var NewErrUpstreamTagStateStale = func(upstreamId string) error {
	return &ErrUpstreamTagStateStale{
		BaseError{
			Code:    ErrCodeUpstreamTagStateStale,
			Message: "upstream executes \"latest\" in stale state",
			Details: map[string]interface{}{
				"upstreamId": upstreamId,
			},
		},
	}
}

func (e *ErrUpstreamTagStateStale) ErrorStatusCode() int {
	return http.StatusServiceUnavailable
}

type ErrUpstreamMethodIgnored struct{ BaseError }

const ErrCodeUpstreamMethodIgnored ErrorCode = "ErrUpstreamMethodIgnored"

var NewErrUpstreamMethodIgnored = func(method string, upstreamId string) error {
	return &ErrUpstreamMethodIgnored{
		BaseError{
			Code:    ErrCodeUpstreamMethodIgnored,
			Message: "method ignored by upstream configuration",
			Details: map[string]interface{}{
				"method":     method,
				"upstreamId": upstreamId,
			},
		},
	}
}

func (e *ErrUpstreamMethodIgnored) ErrorStatusCode() int {
	return http.StatusNotAcceptable
}

type ErrUpstreamSyncing struct{ BaseError }

const ErrCodeUpstreamSyncing ErrorCode = "ErrUpstreamSyncing"

var NewErrUpstreamSyncing = func(upstreamId string) error {
	return &ErrUpstreamSyncing{
		BaseError{
			Code:    ErrCodeUpstreamSyncing,
			Message: "upstream is syncing and should not serve requests",
			Details: map[string]interface{}{
				"upstreamId": upstreamId,
			},
		},
	}
}

func (e *ErrUpstreamSyncing) ErrorStatusCode() int {
	return http.StatusUnprocessableEntity
}

type ErrUpstreamShadowing struct{ BaseError }

const ErrCodeUpstreamShadowing ErrorCode = "ErrUpstreamShadowing"

var NewErrUpstreamShadowing = func(upstreamId string) error {
	return &ErrUpstreamShadowing{
		BaseError{
			Code:    ErrCodeUpstreamShadowing,
			Message: "upstream is shadowing and should not serve real requests",
			Details: map[string]interface{}{
				"upstreamId": upstreamId,
			},
		},
	}
}

type ErrUpstreamNotAllowed struct{ BaseError }

const ErrCodeUpstreamNotAllowed ErrorCode = "ErrUpstreamNotAllowed"

var NewErrUpstreamNotAllowed = func(required, upstreamId string) error {
	return &ErrUpstreamNotAllowed{
		BaseError{
			Code:    ErrCodeUpstreamNotAllowed,
			Message: "upstream not allowed based on use-upstream directive",
			Details: map[string]interface{}{
				"required":   required,
				"upstreamId": upstreamId,
			},
		},
	}
}

type ErrUpstreamHedgeCancelled struct{ BaseError }

const ErrCodeUpstreamHedgeCancelled ErrorCode = "ErrUpstreamHedgeCancelled"

var NewErrUpstreamHedgeCancelled = func(upstreamId string, cause error) error {
	return &ErrUpstreamHedgeCancelled{
		BaseError{
			Code:    ErrCodeUpstreamHedgeCancelled,
			Message: "hedged request cancelled in favor of another upstream response",
			Details: map[string]interface{}{
				"upstreamId": upstreamId,
			},
			Cause: cause,
		},
	}
}

type ErrResponseWriteLock struct{ BaseError }

var NewErrResponseWriteLock = func(writerId string) error {
	return &ErrResponseWriteLock{
		BaseError{
			Code:    "ErrResponseWriteLock",
			Message: "failed to acquire write lock, potentially being writen by another upstream/writer",
			Details: map[string]interface{}{
				"writerId": writerId,
			},
		},
	}
}

//
// Clients
//

type ErrJsonRpcRequestUnmarshal struct {
	BaseError
}

const ErrCodeJsonRpcRequestUnmarshal ErrorCode = "ErrJsonRpcRequestUnmarshal"

var NewErrJsonRpcRequestUnmarshal = func(cause error, body []byte) error {
	if _, ok := cause.(*BaseError); ok {
		return &ErrJsonRpcRequestUnmarshal{
			BaseError{
				Code:    ErrCodeJsonRpcRequestUnmarshal,
				Message: "failed to unmarshal json-rpc request",
				Cause:   cause,
				Details: map[string]interface{}{
					"retryableTowardNetwork": false,
					"body":                   string(body),
				},
			},
		}
	} else if cause != nil {
		return &ErrJsonRpcRequestUnmarshal{
			BaseError{
				Code:    ErrCodeJsonRpcRequestUnmarshal,
				Message: fmt.Sprintf("%s", cause),
				Details: map[string]interface{}{
					"retryableTowardNetwork": false,
					"body":                   string(body),
				},
			},
		}
	}
	return &ErrJsonRpcRequestUnmarshal{
		BaseError{
			Code:    ErrCodeJsonRpcRequestUnmarshal,
			Message: "failed to unmarshal json-rpc request",
			Details: map[string]interface{}{
				"retryableTowardNetwork": false,
				"body":                   string(body),
			},
		},
	}
}

func (e *ErrJsonRpcRequestUnmarshal) ErrorStatusCode() int { return 400 }

// ErrJsonRpcRequestInvalidId is a numeric request id eRPC cannot hold exactly as
// a 64-bit integer (fractional, exponent-form, or outside the signed int64 and
// unsigned uint64 range). Sonic decodes every JSON number as float64, so without
// this check the id was silently cast (1.5 -> 1, 1e19 -> MinInt64) and distinct
// client ids collapsed onto one internal id. It is an Invalid Request (-32600)
// rather than a parse error: the body is well-formed JSON, the id member is what
// is unacceptable.
type ErrJsonRpcRequestInvalidId struct {
	BaseError
}

const ErrCodeJsonRpcRequestInvalidId ErrorCode = "ErrJsonRpcRequestInvalidId"

var NewErrJsonRpcRequestInvalidId = func(idRaw []byte) error {
	return &ErrJsonRpcRequestInvalidId{
		BaseError{
			Code:    ErrCodeJsonRpcRequestInvalidId,
			Message: fmt.Sprintf("json-rpc request id %s cannot be represented as a 64-bit integer", idRaw),
			Details: map[string]interface{}{
				"retryableTowardNetwork": false,
				"id":                     string(idRaw),
			},
		},
	}
}

func (e *ErrJsonRpcRequestInvalidId) ErrorStatusCode() int { return 400 }

type ErrJsonRpcRequestUnresolvableMethod struct {
	BaseError
}

var NewErrJsonRpcRequestUnresolvableMethod = func(rpcRequest interface{}) error {
	return &ErrJsonRpcRequestUnresolvableMethod{
		BaseError{
			Code:    "ErrJsonRpcRequestUnresolvableMethod",
			Message: "could not resolve method in json-rpc request",
			Details: map[string]interface{}{
				"request":                rpcRequest,
				"retryableTowardNetwork": false,
			},
		},
	}
}

type ErrJsonRpcRequestPreparation struct {
	BaseError
}

var NewErrJsonRpcRequestPreparation = func(cause error, details map[string]interface{}) error {
	err := &ErrJsonRpcRequestPreparation{
		BaseError{
			Code:    "ErrJsonRpcRequestPreparation",
			Message: "failed to prepare json-rpc request",
			Cause:   cause,
			Details: details,
		},
	}

	if err.Details == nil {
		err.Details = make(map[string]interface{})
	}

	if _, ok := err.Details["retryableTowardNetwork"]; !ok {
		err.Details["retryableTowardNetwork"] = false
	}

	return err
}

//
// Failsafe
//

type ErrFailsafeConfiguration struct{ BaseError }

var NewErrFailsafeConfiguration = func(cause error, details map[string]interface{}) error {
	return &ErrFailsafeConfiguration{
		BaseError{
			Code:    "ErrFailsafeConfiguration",
			Message: "failed to configure failsafe policy",
			Cause:   cause,
			Details: details,
		},
	}
}

type ErrFailsafeTimeoutExceeded struct{ BaseError }

const ErrCodeFailsafeTimeoutExceeded ErrorCode = "ErrFailsafeTimeoutExceeded"

var NewErrFailsafeTimeoutExceeded = func(scope Scope, cause error, startTime *time.Time) error {
	var duration time.Duration
	if startTime != nil {
		duration = time.Since(*startTime)
	}
	var msg string
	if duration > 0 {
		msg = fmt.Sprintf("failsafe timeout policy exceeded on %s-level after %s", scope, duration)
	} else {
		msg = fmt.Sprintf("failsafe timeout policy exceeded on %s-level", scope)
	}
	return &ErrFailsafeTimeoutExceeded{
		BaseError{
			Code:    ErrCodeFailsafeTimeoutExceeded,
			Message: msg,
			Cause:   cause,
		},
	}
}

func (e *ErrFailsafeTimeoutExceeded) ErrorStatusCode() int {
	return http.StatusGatewayTimeout
}

func (e *ErrFailsafeTimeoutExceeded) DeepestMessage() string {
	if e.Cause != nil {
		if se, ok := e.Cause.(StandardError); ok {
			return fmt.Sprintf("%s: %s", e.Message, se.DeepestMessage())
		} else {
			return fmt.Sprintf("%s: %s", e.Message, e.Cause.Error())
		}
	}
	return e.Message
}

type ErrFailsafeRetryExceeded struct{ BaseError }

const ErrCodeFailsafeRetryExceeded ErrorCode = "ErrFailsafeRetryExceeded"

var NewErrFailsafeRetryExceeded = func(scope Scope, cause error, startTime *time.Time) error {
	var dt map[string]interface{}
	var duration time.Duration
	if startTime != nil {
		duration = time.Since(*startTime)
		dt = map[string]interface{}{
			"durationMs": duration.Milliseconds(),
		}
	}
	var msg string
	if duration > 0 {
		msg = fmt.Sprintf("gave up retrying on %s-level after %s", scope, duration)
	} else {
		msg = fmt.Sprintf("gave up retrying on %s-level", scope)
	}
	return &ErrFailsafeRetryExceeded{
		BaseError{
			Code:    ErrCodeFailsafeRetryExceeded,
			Message: msg,
			Cause:   cause,
			Details: dt,
		},
	}
}

func (e *ErrFailsafeRetryExceeded) DeepestMessage() string {
	if e.Cause != nil {
		if se, ok := e.Cause.(StandardError); ok {
			return fmt.Sprintf("%s: %s", e.Message, se.DeepestMessage())
		} else {
			return fmt.Sprintf("%s: %s", e.Message, e.Cause)
		}
	}
	return e.Message
}

type ErrFailsafeCircuitBreakerOpen struct{ BaseError }

const ErrCodeFailsafeCircuitBreakerOpen ErrorCode = "ErrFailsafeCircuitBreakerOpen"

var NewErrFailsafeCircuitBreakerOpen = func(scope Scope, cause error, startTime *time.Time) error {
	var dt map[string]interface{}
	var duration time.Duration
	if startTime != nil {
		duration = time.Since(*startTime)
		dt = map[string]interface{}{
			"durationMs": duration.Milliseconds(),
		}
	}
	var msg string
	if duration > 0 {
		msg = fmt.Sprintf("failsafe circuit breaker open on %s-level after %s", scope, duration)
	} else {
		msg = fmt.Sprintf("failsafe circuit breaker open on %s-level", scope)
	}
	return &ErrFailsafeCircuitBreakerOpen{
		BaseError{
			Code:    ErrCodeFailsafeCircuitBreakerOpen,
			Message: msg,
			Cause:   cause,
			Details: dt,
		},
	}
}

func (e *ErrFailsafeCircuitBreakerOpen) DeepestMessage() string {
	if e.Cause != nil {
		if se, ok := e.Cause.(StandardError); ok {
			return fmt.Sprintf("%s: %s", e.Message, se.DeepestMessage())
		} else {
			return fmt.Sprintf("%s: %s", e.Message, e.Cause)
		}
	}
	return e.Message
}

//
// Rate Limiters
//

type ErrRateLimitBudgetNotFound struct{ BaseError }

var NewErrRateLimitBudgetNotFound = func(budgetId string) error {
	return &ErrRateLimitBudgetNotFound{
		BaseError{
			Code:    "ErrRateLimitBudgetNotFound",
			Message: "rate limit budget not found",
			Details: map[string]interface{}{
				"budgetId": budgetId,
			},
		},
	}
}

type ErrRateLimitRuleNotFound struct{ BaseError }

var NewErrRateLimitRuleNotFound = func(budgetId, method string) error {
	return &ErrRateLimitRuleNotFound{
		BaseError{
			Code:    "ErrRateLimitRuleNotFound",
			Message: "rate limit rule not found",
			Details: map[string]interface{}{
				"budgetId": budgetId,
				"method":   method,
			},
		},
	}
}

type ErrProjectRateLimitRuleExceeded struct{ BaseError }

const ErrCodeProjectRateLimitRuleExceeded ErrorCode = "ErrProjectRateLimitRuleExceeded"

var NewErrProjectRateLimitRuleExceeded = func(project string, budget string, rule string) error {
	return &ErrProjectRateLimitRuleExceeded{
		BaseError{
			Code:    ErrCodeProjectRateLimitRuleExceeded,
			Message: "project-level rate limit rule exceeded",
			Details: map[string]interface{}{
				"project": project,
				"budget":  budget,
				"rule":    rule,
			},
		},
	}
}

func (e *ErrProjectRateLimitRuleExceeded) ErrorStatusCode() int {
	return http.StatusTooManyRequests
}

type ErrNetworkRateLimitRuleExceeded struct{ BaseError }

const ErrCodeNetworkRateLimitRuleExceeded ErrorCode = "ErrNetworkRateLimitRuleExceeded"

var NewErrNetworkRateLimitRuleExceeded = func(project string, network string, budget string, rule string) error {
	return &ErrNetworkRateLimitRuleExceeded{
		BaseError{
			Code:    ErrCodeNetworkRateLimitRuleExceeded,
			Message: "network-level rate limit rule exceeded",
			Details: map[string]interface{}{
				"project": project,
				"network": network,
				"budget":  budget,
				"rule":    rule,
			},
		},
	}
}

func (e *ErrNetworkRateLimitRuleExceeded) ErrorStatusCode() int {
	return http.StatusTooManyRequests
}

type ErrNetworkRequestTimeout struct{ BaseError }

const ErrCodeNetworkRequestTimeout ErrorCode = "ErrNetworkRequestTimeout"

var NewErrNetworkRequestTimeout = func(duration time.Duration, cause error) error {
	return &ErrNetworkRequestTimeout{
		BaseError{
			Code:    ErrCodeNetworkRequestTimeout,
			Message: fmt.Sprintf("network-level request towards one or more upstreams timed out after %dms", duration.Milliseconds()),
			Cause:   cause,
		},
	}
}

func (e *ErrNetworkRequestTimeout) ErrorStatusCode() int {
	return http.StatusGatewayTimeout
}

type ErrUpstreamRateLimitRuleExceeded struct{ BaseError }

const ErrCodeUpstreamRateLimitRuleExceeded ErrorCode = "ErrUpstreamRateLimitRuleExceeded"

var NewErrUpstreamRateLimitRuleExceeded = func(upstreamId string, budget string, rule string) error {
	return &ErrUpstreamRateLimitRuleExceeded{
		BaseError{
			Code:    ErrCodeUpstreamRateLimitRuleExceeded,
			Message: "upstream-level rate limit rule exceeded",
			Details: map[string]interface{}{
				"upstreamId": upstreamId,
				"budget":     budget,
				"rule":       rule,
			},
		},
	}
}

func (e *ErrUpstreamRateLimitRuleExceeded) ErrorStatusCode() int {
	return http.StatusTooManyRequests
}

type ErrUpstreamExcludedByPolicy struct{ BaseError }

const ErrCodeUpstreamExcludedByPolicy ErrorCode = "ErrUpstreamExcludedByPolicy"

var NewErrUpstreamExcludedByPolicy = func(upstreamId string) error {
	return &ErrUpstreamExcludedByPolicy{
		BaseError{
			Code:    ErrCodeUpstreamExcludedByPolicy,
			Message: "upstream excluded by selection policy evaluation",
			Details: map[string]interface{}{
				"upstreamId": upstreamId,
			},
		},
	}
}

//
// Endpoint (3rd party providers, RPC nodes)
// Main purpose of these error types is internal eRPC error handling (retries, etc)
//

type ErrEndpointUnauthorized struct{ BaseError }

const ErrCodeEndpointUnauthorized = "ErrEndpointUnauthorized"

var NewErrEndpointUnauthorized = func(cause error) error {
	return &ErrEndpointUnauthorized{
		BaseError{
			Code:    ErrCodeEndpointUnauthorized,
			Message: "remote endpoint responded with Unauthorized",
			Cause:   cause,
		},
	}
}

func (e *ErrEndpointUnauthorized) ErrorStatusCode() int {
	return 401
}

type ErrEndpointChainIdMismatch struct{ BaseError }

const ErrCodeEndpointChainIdMismatch = "ErrEndpointChainIdMismatch"

// NewErrEndpointChainIdMismatch marks a PROVEN cross-wired endpoint: the
// server answering for this upstream reported a different chainId than the
// upstream is configured for (e.g. a stale DNS record or reused address
// pointing at another chain's server). Consumers treat this as strong
// evidence the endpoint must not be used (see the state poller's major-move
// guard, which cordons the upstream on this code).
var NewErrEndpointChainIdMismatch = func(detected, expected uint64) error {
	return &ErrEndpointChainIdMismatch{
		BaseError{
			Code:    ErrCodeEndpointChainIdMismatch,
			Message: "endpoint answers for a different chainId than configured (cross-wired endpoint)",
			Details: map[string]interface{}{
				"detectedChainId": detected,
				"expectedChainId": expected,
			},
		},
	}
}

type ErrEndpointUnsupported struct{ BaseError }

const ErrCodeEndpointUnsupported = "ErrEndpointUnsupported"

var NewErrEndpointUnsupported = func(cause error) error {
	return &ErrEndpointUnsupported{
		BaseError{
			Code:    ErrCodeEndpointUnsupported,
			Message: "remote endpoint does not support requested method",
			Cause:   cause,
		},
	}
}

func (e *ErrEndpointUnsupported) ErrorStatusCode() int {
	return http.StatusNotAcceptable
}

// IsServerUnsupportedError reports whether err is an endpoint-unsupported
// refusal returned by a remote endpoint (JSON-RPC -32601 or gRPC/BDS
// UNIMPLEMENTED / UNSUPPORTED_BLOCK_TAG / UNSUPPORTED_METHOD), rather than a
// local client-side refusal for unmappable request parameters or encodings.
func IsServerUnsupportedError(err error) bool {
	if !HasErrorCode(err, ErrCodeEndpointUnsupported) {
		return false
	}
	var jre *ErrJsonRpcExceptionInternal
	return errors.As(err, &jre)
}

type ErrEndpointClientSideException struct{ BaseError }

const ErrCodeEndpointClientSideException = "ErrEndpointClientSideException"

var NewErrEndpointClientSideException = func(cause error) RetryableError {
	return &ErrEndpointClientSideException{
		BaseError{
			Code:    ErrCodeEndpointClientSideException,
			Message: "client-side error when sending request to remote endpoint",
			Cause:   cause,
		},
	}
}

func (e *ErrEndpointClientSideException) ErrorStatusCode() int {
	if e.Cause != nil {
		if er, ok := e.Cause.(*ErrJsonRpcExceptionInternal); ok {
			switch er.NormalizedCode() {
			case JsonRpcErrorEvmReverted, JsonRpcErrorCallException, JsonRpcErrorTransactionRejected:
				return 200
			}
		}
	}

	return http.StatusBadRequest
}

type ErrEndpointExecutionException struct{ BaseError }

const ErrCodeEndpointExecutionException = "ErrEndpointExecutionException"

var NewErrEndpointExecutionException = func(cause error) error {
	return &ErrEndpointExecutionException{
		BaseError{
			Code:    ErrCodeEndpointExecutionException,
			Message: "execution exception on node",
			Cause:   cause,
			Details: map[string]interface{}{
				"retryableTowardNetwork": false,
			},
		},
	}
}

func (e *ErrEndpointExecutionException) ErrorStatusCode() int {
	// Reverted calls are expected to be a successful json-rpc response
	return http.StatusOK
}

type ErrEndpointTransportFailure struct{ BaseError }

const ErrCodeEndpointTransportFailure = "ErrEndpointTransportFailure"

var NewErrEndpointTransportFailure = func(url *url.URL, cause error) error {
	if cause != nil {
		if _, ok := cause.(StandardError); !ok && !errors.Is(cause, ErrSharedResponseLimitExceeded) {
			cause = errors.New(strings.ReplaceAll(cause.Error(), url.String(), ""))
		}
	}
	return &ErrEndpointTransportFailure{
		BaseError{
			Code:    ErrCodeEndpointTransportFailure,
			Message: "failure when sending request to remote endpoint",
			Cause:   cause,
			Details: map[string]interface{}{
				"host": url.Host,
			},
		},
	}
}

type ErrEndpointServerSideException struct {
	BaseError

	// We want to return the same status code as the upstream,
	// to avoid overriding unknown behavior, this way we will
	// have exact same code/message/status code as upstreams in case of unknown errors.
	originalStatusCode int
}

const ErrCodeEndpointServerSideException = "ErrEndpointServerSideException"

var NewErrEndpointServerSideException = func(cause error, details map[string]interface{}, originalStatusCode int) error {
	return &ErrEndpointServerSideException{
		BaseError{
			Code:    ErrCodeEndpointServerSideException,
			Message: "an internal error on remote endpoint",
			Cause:   cause,
			Details: details,
		},
		originalStatusCode,
	}
}

func (e *ErrEndpointServerSideException) ErrorStatusCode() int {
	if e.originalStatusCode != 0 {
		return e.originalStatusCode
	}
	return http.StatusInternalServerError
}

// ErrDynamicTimeoutExceeded is the sentinel set as context cause by the
// timeout policy's context.WithTimeoutCause. It distinguishes policy-driven
// timeouts from parent-context deadlines (e.g. HTTP server timeouts).
var ErrDynamicTimeoutExceeded = errors.New("dynamic timeout exceeded")

type ErrEndpointRequestTimeout struct{ BaseError }

const ErrCodeEndpointRequestTimeout = "ErrEndpointRequestTimeout"

var NewErrEndpointRequestTimeout = func(dur time.Duration, cause error) error {
	return &ErrEndpointRequestTimeout{
		BaseError{
			Code:    ErrCodeEndpointRequestTimeout,
			Message: "remote endpoint request timeout",
			Details: map[string]interface{}{
				"durationMs": dur.Milliseconds(),
			},
			Cause: cause,
		},
	}
}

func (e *ErrEndpointRequestTimeout) ErrorStatusCode() int {
	return http.StatusGatewayTimeout
}

type ErrEndpointRequestCanceled struct{ BaseError }

const ErrCodeEndpointRequestCanceled = "ErrEndpointRequestCanceled"

var NewErrEndpointRequestCanceled = func(cause error) error {
	return &ErrEndpointRequestCanceled{
		BaseError{
			Code:    ErrCodeEndpointRequestCanceled,
			Message: "remote endpoint request canceled (e.g. discarded hedge request)",
			Cause:   cause,
		},
	}
}

type ErrEndpointCapacityExceeded struct{ BaseError }

const ErrCodeEndpointCapacityExceeded = "ErrEndpointCapacityExceeded"

var NewErrEndpointCapacityExceeded = func(cause error) error {
	return &ErrEndpointCapacityExceeded{
		BaseError{
			Code:    ErrCodeEndpointCapacityExceeded,
			Message: "remote endpoint capacity exceeded",
			Cause:   cause,
		},
	}
}

func (e *ErrEndpointCapacityExceeded) ErrorStatusCode() int {
	return http.StatusTooManyRequests
}

type ErrEndpointBillingIssue struct{ BaseError }

const ErrCodeEndpointBillingIssue = "ErrEndpointBillingIssue"

var NewErrEndpointBillingIssue = func(cause error) error {
	return &ErrEndpointBillingIssue{
		BaseError{
			Code:    ErrCodeEndpointBillingIssue,
			Message: "remote endpoint billing issue",
			Cause:   cause,
		},
	}
}

func (e *ErrEndpointBillingIssue) ErrorStatusCode() int {
	return http.StatusPaymentRequired
}

type ErrEndpointMissingData struct {
	UpstreamAwareError
	BaseError
}

const ErrCodeEndpointMissingData = "ErrEndpointMissingData"

var NewErrEndpointMissingData = func(cause error, upstream Upstream) error {
	details := map[string]interface{}{}
	if upstream != nil {
		details["upstreamId"] = upstream.Id()
		if evmUps, ok := upstream.(EvmUpstream); ok {
			if statePoller := evmUps.EvmStatePoller(); statePoller != nil {
				details["latestBlock"] = statePoller.LatestBlock()
				details["finalizedBlock"] = statePoller.FinalizedBlock()
			}
		}
		if cfg := upstream.Config(); cfg != nil {
			if cfg.Evm != nil {
				details["maxAvailableRecentBlocks"] = cfg.Evm.MaxAvailableRecentBlocks
			}
		}
	}

	return &ErrEndpointMissingData{
		UpstreamAwareError: UpstreamAwareError{upstream},
		BaseError: BaseError{
			Code:    ErrCodeEndpointMissingData,
			Message: "remote endpoint does not have this data",
			Cause:   cause,
			Details: details,
		},
	}
}

func (e *ErrEndpointMissingData) ErrorStatusCode() int {
	// Many clients expect status code 200 but error body for "missing data" error variations
	return http.StatusOK
}

type ErrUpstreamNodeTypeMismatch struct{ BaseError }

const ErrCodeUpstreamNodeTypeMismatch = "ErrUpstreamNodeTypeMismatch"

var NewErrUpstreamNodeTypeMismatch = func(cause error, expected EvmNodeType, actual EvmNodeType) error {
	return &ErrUpstreamNodeTypeMismatch{
		BaseError{
			Code:    ErrCodeUpstreamNodeTypeMismatch,
			Message: "node type does not match what is required for this request",
			Cause:   cause,
			Details: map[string]interface{}{
				"expected": expected,
				"actual":   actual,
			},
		},
	}
}

type ErrEndpointRequestTooLarge struct{ BaseError }

const ErrCodeEndpointRequestTooLarge = "ErrEndpointRequestTooLarge"

type TooLargeComplaint string

const EvmBlockRangeTooLarge TooLargeComplaint = "evm_block_range"
const EvmAddressesTooLarge TooLargeComplaint = "evm_addresses"

var NewErrEndpointRequestTooLarge = func(cause error, complaint TooLargeComplaint) error {
	return &ErrEndpointRequestTooLarge{
		BaseError{
			Code:    ErrCodeEndpointRequestTooLarge,
			Message: "remote endpoint complained about too large request (e.g. block range, number of addresses, etc)",
			Cause:   cause,
			Details: map[string]interface{}{
				"complaint": complaint,
			},
		},
	}
}

func (e *ErrEndpointRequestTooLarge) ErrorStatusCode() int {
	return http.StatusRequestEntityTooLarge
}

//
// JSON-RPC
//

//
// These error numbers are necessary to represent errors in json-rpc spec (i.e. numeric codes)
// eRPC will do a best-effort to normalize these errors across 3rd-party providers
// The main purpose of these error numbers is for client usage i.e. internal error handling of erpc must rely on error types above
//

type JsonRpcErrorNumber int

const (
	JsonRpcErrorUnknown JsonRpcErrorNumber = -99999

	// Standard JSON-RPC codes
	JsonRpcErrorCallException        JsonRpcErrorNumber = -32000
	JsonRpcErrorTransactionRejected  JsonRpcErrorNumber = -32003
	JsonRpcErrorClientSideException  JsonRpcErrorNumber = -32600
	JsonRpcErrorUnsupportedException JsonRpcErrorNumber = -32601
	JsonRpcErrorInvalidArgument      JsonRpcErrorNumber = -32602
	JsonRpcErrorServerSideException  JsonRpcErrorNumber = -32603
	JsonRpcErrorParseException       JsonRpcErrorNumber = -32700

	// Defacto codes used by majority of 3rd-party providers
	JsonRpcErrorEvmReverted JsonRpcErrorNumber = 3

	// Normalized blockchain-specific codes by eRPC
	JsonRpcErrorCapacityExceeded JsonRpcErrorNumber = -32005
	JsonRpcErrorEvmLargeRange    JsonRpcErrorNumber = -32012
	JsonRpcErrorMissingData      JsonRpcErrorNumber = -32014
	JsonRpcErrorNodeTimeout      JsonRpcErrorNumber = -32015
	JsonRpcErrorUnauthorized     JsonRpcErrorNumber = -32016
)

// This struct represents an json-rpc error with erpc structure (i.e. code is string)
type ErrJsonRpcExceptionInternal struct{ BaseError }

const ErrCodeJsonRpcExceptionInternal = "ErrJsonRpcExceptionInternal"

var NewErrJsonRpcExceptionInternal = func(originalCode int, normalizedCode JsonRpcErrorNumber, message string, cause error, details map[string]interface{}) *ErrJsonRpcExceptionInternal {
	if details == nil {
		details = make(map[string]interface{})
	}
	if originalCode != 0 {
		details["originalCode"] = originalCode
	}
	if normalizedCode != 0 {
		details["normalizedCode"] = normalizedCode
	}

	return &ErrJsonRpcExceptionInternal{
		BaseError{
			Code:    ErrCodeJsonRpcExceptionInternal,
			Message: message,
			Details: details,
			Cause:   cause,
		},
	}
}

func (e *ErrJsonRpcExceptionInternal) CodeChain() string {
	return fmt.Sprintf("%d <- %s", e.NormalizedCode(), e.BaseError.CodeChain())
}

func (e *ErrJsonRpcExceptionInternal) NormalizedCode() JsonRpcErrorNumber {
	if code, ok := e.Details["normalizedCode"]; ok {
		return code.(JsonRpcErrorNumber)
	}
	return 0
}

func (e *ErrJsonRpcExceptionInternal) OriginalCode() int {
	if code, ok := e.Details["originalCode"]; ok {
		if ic, ok := code.(int); ok {
			return ic
		} else if fc, ok := code.(float64); ok {
			return int(fc)
		}
	}
	return 0
}

// This struct represents an json-rpc error with standard structure (i.e. code is int)
type ErrJsonRpcExceptionExternal struct {
	Code    int    `json:"code,omitempty"`
	Message string `json:"message,omitempty"`

	// Some errors such as execution reverted carry "data" field which has additional information
	Data interface{} `json:"data,omitempty"`
}

func NewErrJsonRpcExceptionExternal(code int, message string, data string) *ErrJsonRpcExceptionExternal {
	return &ErrJsonRpcExceptionExternal{
		Code:    code,
		Message: message,
		Data:    data,
	}
}

func (e *ErrJsonRpcExceptionExternal) Error() string {
	return fmt.Sprintf("%d: %s", e.Code, e.Message)
}

func (e *ErrJsonRpcExceptionExternal) CodeChain() string {
	return fmt.Sprintf("%d", e.Code)
}

func (e *ErrJsonRpcExceptionExternal) HasCode(code ErrorCode) bool {
	// This specific type does not have "cause" as it's directly returned by upstreams
	return false
}

func (e *ErrJsonRpcExceptionExternal) DeepestMessage() string {
	// This specific type does not have "cause" as it's directly returned by upstreams
	return e.Message
}

func (e *ErrJsonRpcExceptionExternal) GetCause() error {
	// This specific type does not have "cause" as it's directly returned by upstreams
	return nil
}

func (e *ErrJsonRpcExceptionExternal) MarshalZerologObject(ev *zerolog.Event) {
	if e == nil {
		return
	}
	ev.Int("code", e.Code)
	ev.Str("message", e.Message)
	if e.Data != nil {
		ev.Interface("data", e.Data)
	}
}

//
// Store
//

type ErrInvalidConnectorDriver struct{ BaseError }

const ErrCodeInvalidConnectorDriver = "ErrInvalidConnectorDriver"

var NewErrInvalidConnectorDriver = func(driver ConnectorDriverType) error {
	return &ErrInvalidConnectorDriver{
		BaseError{
			Code:    ErrCodeInvalidConnectorDriver,
			Message: "invalid store driver",
			Details: map[string]interface{}{
				"driver": driver,
			},
		},
	}
}

type ErrRecordNotFound struct{ BaseError }

const ErrCodeRecordNotFound = "ErrRecordNotFound"

var NewErrRecordNotFound = func(pk, rk, driver string) error {
	return &ErrRecordNotFound{
		BaseError{
			Code:    ErrCodeRecordNotFound,
			Message: "record not found",
			Details: map[string]interface{}{
				"partitionKey": pk,
				"rangeKey":     rk,
				"driver":       driver,
			},
		},
	}
}

type ErrRecordExpired struct{ BaseError }

const ErrCodeRecordExpired = "ErrRecordExpired"

var NewErrRecordExpired = func(pk, rk, driver string, now, expirationTime int64) error {
	return &ErrRecordExpired{
		BaseError{
			Code:    ErrCodeRecordExpired,
			Message: "record expired",
			Details: map[string]interface{}{
				"partitionKey": pk,
				"rangeKey":     rk,
				"driver":       driver,
				"now":          now,
				"expiration":   expirationTime,
			},
		},
	}
}

func HasErrorCode(err error, codes ...ErrorCode) bool {
	if err == nil {
		return false
	}

	if be, ok := err.(StandardError); ok {
		return be.HasCode(codes...)
	}

	if be, ok := err.(*BaseError); ok {
		for _, code := range codes {
			if be.Code == code {
				return true
			}
		}
	}

	if arr, ok := err.(interface{ Unwrap() []error }); ok {
		for _, e := range arr.Unwrap() {
			if HasErrorCode(e, codes...) {
				return true
			}
		}
	}

	return false
}

// IsRetryableTowardNetwork reports whether err should be retried at network
// scope (i.e. against a different upstream). Returns true by default; returns
// false only when:
//
//   - it's an ErrUpstreamsExhausted with no underlying cause (nothing tried,
//     nothing to recover — terminal), OR
//   - every child of a multi-error wrapper cause (ErrUpstreamsExhausted,
//     ErrConsensusDispute, ErrConsensusLowParticipants, or any errors.Join
//     bundle) is itself non-retryable or an upstream's method verdict
//     (unsupported or ignored): the sweep already asked every upstream, and
//     asking again cannot change that answer, OR
//   - any error along the linear Cause chain carries
//     WithRetryableTowardNetwork(false).
//
// Multi-error wrappers are traversed by explicit iteration. The flag lookup
// descends the single-cause chain (so an outer ErrUpstreamRequest wrapping an
// inner ErrEndpointCapacityExceeded with the flag still short-circuits) but
// never enters a multi-error wrapper — that fan-out is handled above and
// descending into it would reintroduce the order-dependent bug that
// DeepSearch had.
func IsRetryableTowardNetwork(err error) bool {
	if err == nil {
		return true
	}

	se, isStandard := err.(StandardError)
	if !isStandard {
		return true
	}

	cause := se.GetCause()

	// Empty ErrUpstreamsExhausted (no cause) is terminal — no upstreams were
	// ever tried, so retrying at the network scope cannot make progress.
	if cause == nil && HasErrorCode(err, ErrCodeUpstreamsExhausted) {
		return false
	}

	// Multi-error wrapper cause (errors.Join-style): retry if ANY child is
	// retryable. Covers ErrUpstreamsExhausted, ErrConsensusDispute, and
	// ErrConsensusLowParticipants uniformly — never descend via DeepSearch.
	if cause != nil {
		if ew, ok := cause.(interface{ Unwrap() []error }); ok {
			if children := ew.Unwrap(); len(children) > 0 {
				for _, child := range children {
					if IsRetryableTowardNetwork(child) && !isUpstreamMethodVerdict(child) {
						return true
					}
				}
				return false
			}
		}
	}

	// Walk the single-cause chain looking for an explicit opt-out. Wrappers
	// like ErrUpstreamRequest typically carry the flag on a deeper cause
	// (ErrEndpointCapacityExceeded, ErrEndpointClientSideException, etc.),
	// so a top-level-only check would miss it. Stop before entering any
	// multi-error wrapper — handled above.
	for cur := error(err); cur != nil; {
		cse, ok := cur.(StandardError)
		if !ok {
			break
		}
		if base := cse.Base(); base != nil && base.Details != nil {
			if rt, ok := base.Details["retryableTowardNetwork"].(bool); ok && !rt {
				return false
			}
		}
		next := cse.GetCause()
		if _, isMulti := next.(interface{ Unwrap() []error }); isMulti {
			break
		}
		cur = next
	}

	return true
}

// IsExplicitlyRetryableTowardNetwork reports whether err explicitly opted into
// retrying across other upstreams via WithRetryableTowardNetwork(true) — e.g.
// a provider-specific compatibility mismatch such as an older node rejecting an
// EIP-1898 object block selector or block tag. Unlike IsRetryableTowardNetwork
// (which defaults to true when unspecified), this returns true only when the
// normalizer positively set retryableTowardNetwork=true.
func IsExplicitlyRetryableTowardNetwork(err error) bool {
	if err == nil {
		return false
	}
	for cur := error(err); cur != nil; {
		cse, ok := cur.(StandardError)
		if !ok {
			break
		}
		if base := cse.Base(); base != nil && base.Details != nil {
			if rt, ok := base.Details["retryableTowardNetwork"].(bool); ok {
				return rt
			}
		}
		next := cse.GetCause()
		if _, isMulti := next.(interface{ Unwrap() []error }); isMulti {
			break
		}
		cur = next
	}
	return false
}

// IsRetryableExecutionException reports whether err is an execution exception
// its normalizer marked WithRetryableTowardNetwork(true): a verdict only as
// fresh as the node's state (eth_sendRawTransaction "nonce too high"), so
// another upstream may still accept the request.
func IsRetryableExecutionException(err error) bool {
	if !HasErrorCode(err, ErrCodeEndpointExecutionException) {
		return false
	}
	se, ok := err.(StandardError)
	if !ok {
		return false
	}
	retryable, ok := se.DeepSearch("retryableTowardNetwork").(bool)
	return ok && retryable
}

// IsExplicitlyNonRetryableTowardUpstream reports whether err explicitly opted
// out of same-upstream retries via WithRetryableTowardUpstream(false).
func IsExplicitlyNonRetryableTowardUpstream(err error) bool {
	if err == nil {
		return false
	}
	for cur := err; cur != nil; {
		cse, ok := cur.(StandardError)
		if !ok {
			break
		}
		if base := cse.Base(); base != nil && base.Details != nil {
			if rt, ok := base.Details["retryableTowardUpstream"].(bool); ok {
				return !rt
			}
		}
		next := cse.GetCause()
		if _, isMulti := next.(interface{ Unwrap() []error }); isMulti {
			break
		}
		cur = next
	}
	return false
}

// isUpstreamMethodVerdict reports whether err's single-cause chain says the
// upstream does not serve the method (-32601 or ignoreMethods). Alone it
// stays retryable toward the network, so a sweep moves on to an upstream
// that may serve it.
func isUpstreamMethodVerdict(err error) bool {
	for cur := err; cur != nil; {
		cse, ok := cur.(StandardError)
		if !ok {
			return false
		}
		if base := cse.Base(); base != nil && (base.Code == ErrCodeEndpointUnsupported || base.Code == ErrCodeUpstreamMethodIgnored) {
			return true
		}
		next := cse.GetCause()
		if _, isMulti := next.(interface{ Unwrap() []error }); isMulti {
			return false
		}
		cur = next
	}
	return false
}

// IsPermanentlyMissingData reports whether a MissingData verdict is permanent —
// the data is skipped/absent, not merely not-yet-indexed — so a time-delayed
// re-fetch cannot change it. Mirrors IsRetryableTowardNetwork's single-cause
// chain walk (never descending into multi-error wrappers). Default false: a
// plain MissingData error is treated as potentially-transient (a not-yet-indexed
// block that may appear as the tip advances), preserving existing retry
// behaviour for every caller that does not set the flag.
func IsPermanentlyMissingData(err error) bool {
	for cur := err; cur != nil; {
		cse, ok := cur.(StandardError)
		if !ok {
			break
		}
		if base := cse.Base(); base != nil && base.Details != nil {
			if p, ok := base.Details["permanentMissingData"].(bool); ok && p {
				return true
			}
		}
		next := cse.GetCause()
		if _, isMulti := next.(interface{ Unwrap() []error }); isMulti {
			break
		}
		cur = next
	}
	return false
}

// IsHistorySweepContinuation reports MissingData emitted to continue a serial
// sweep after an incomplete 200 — not a wrong-empty disagreement with the winner.
func IsHistorySweepContinuation(err error) bool {
	for cur := err; cur != nil; {
		cse, ok := cur.(StandardError)
		if !ok {
			break
		}
		if base := cse.Base(); base != nil && base.Details != nil {
			if p, ok := base.Details["historySweepContinuation"].(bool); ok && p {
				return true
			}
		}
		next := cse.GetCause()
		if _, isMulti := next.(interface{ Unwrap() []error }); isMulti {
			break
		}
		cur = next
	}
	return false
}

// HasRetryableBlockUnavailable reports whether err carries an
// ErrUpstreamBlockUnavailable that waiting for the chain can resolve. A verdict
// wrapped in ErrUpstreamRequestSkipped was already judged non-retryable on that
// upstream (outside its configured bounds) and never counts.
func HasRetryableBlockUnavailable(err error) bool {
	if err == nil {
		return false
	}
	if se, ok := err.(StandardError); ok {
		base := se.Base()
		if base == nil {
			return false
		}
		switch base.Code {
		case ErrCodeUpstreamRequestSkipped:
			return false
		case ErrCodeUpstreamBlockUnavailable:
			return true
		}
		return HasRetryableBlockUnavailable(base.Cause)
	}
	if arr, ok := err.(interface{ Unwrap() []error }); ok {
		for _, e := range arr.Unwrap() {
			if HasRetryableBlockUnavailable(e) {
				return true
			}
		}
	}
	return false
}

func IsRetryableTowardsUpstream(err error) bool {
	if IsExplicitlyNonRetryableTowardUpstream(err) {
		return false
	}
	// Check if this is an exhausted upstreams error with retryable underlying errors
	if HasErrorCode(err, ErrCodeUpstreamsExhausted) {
		if exher, ok := err.(*ErrUpstreamsExhausted); ok {
			errs := exher.Errors()
			if len(errs) > 0 {
				for _, e := range errs {
					if IsRetryableTowardsUpstream(e) {
						return true
					}
				}
			}
			// If we get here, none of the underlying errors were retryable
			return false
		}
	}

	if HasErrorCode(
		err,

		// Circuit breaker is open -> No Retry
		ErrCodeFailsafeCircuitBreakerOpen,

		// Unsupported features and methods -> No Retry
		ErrCodeUpstreamRequestSkipped,
		ErrCodeUpstreamMethodIgnored,
		ErrCodeEndpointUnsupported,

		// Method the network cannot serve in this configuration (stateful method
		// under multiple upstreams, eth_accounts/eth_sign) -> No Retry: this is a
		// deterministic pre-forward rejection, not a transient upstream fault.
		ErrCodeNotImplemented,

		// Do not try when 3rd-party providers run out of monthly capacity or billing issues
		ErrCodeEndpointBillingIssue,

		// 400 / 404 / 405 / 413 -> No Retry
		ErrCodeJsonRpcRequestUnmarshal,
		ErrCodeJsonRpcRequestInvalidId,

		// Invalid/malformed request (e.g. eth_getLogs fromBlock > toBlock, bad
		// params, missing method) -> No Retry: no upstream will accept it, so
		// retrying the same upstream is pointless.
		ErrCodeInvalidRequest,

		// Execution exceptions are not retryable
		ErrCodeEndpointExecutionException,

		// Upstream-level + 401 / 403 -> No Retry
		// RPC vendor billing/capacity/auth -> No Retry
		// Request too-large -> No Retry
		ErrCodeEndpointUnauthorized,
		ErrCodeEndpointRequestTooLarge,
		ErrCodeEndpointResponseTooLarge,

		// Validation failures should NOT be retried on the SAME upstream,
		// but the error itself is retryable by the network (so we can try another upstream).
		// However, IsRetryableTowardsUpstream checks if *this specific upstream* should be retried immediately?
		// No, this function checks if the error indicates a transient issue.
		// Validation errors (ContentMismatch) are NOT transient for the same response, so false.
		ErrCodeEndpointContentValidation,
	) {
		return false
	}

	// A client-side error explicitly marked non-retryable toward the network
	// (malformed arguments/payload) will fail identically on the same upstream too.
	if HasErrorCode(err, ErrCodeEndpointClientSideException) && !IsRetryableTowardNetwork(err) {
		return false
	}

	// If the upstream is hitting capacity limits -> no retry
	if IsCapacityIssue(err) {
		return false
	}

	// Otherwise, consider it retryable
	return true
}

func IsCapacityIssue(err error) bool {
	return HasErrorCode(
		err,
		ErrCodeProjectRateLimitRuleExceeded,
		ErrCodeNetworkRateLimitRuleExceeded,
		ErrCodeUpstreamRateLimitRuleExceeded,
		ErrCodeAuthRateLimitRuleExceeded,
		ErrCodeEndpointCapacityExceeded,
	)
}

func IsClientError(err error) bool {
	return err != nil && (HasErrorCode(
		err,
		ErrCodeEndpointClientSideException,
		ErrCodeJsonRpcRequestUnmarshal,
		ErrCodeJsonRpcRequestInvalidId,
		ErrCodeInvalidRequest,
		ErrCodeGetLogsExceededMaxAllowedRange,
		ErrCodeGetLogsExceededMaxAllowedBatchRange,
		ErrCodeGetLogsExceededMaxAllowedAddresses,
		ErrCodeGetLogsExceededMaxAllowedTopics,
		ErrCodeGetLogsExceededMaxAllowedResponseSize,
		ErrCodeEndpointResponseTooLarge,
		ErrCodeSubscriptionNotFound,
		ErrCodeSubscriptionLimitExceeded,
		ErrCodeFilterNotFound,
		ErrCodeProjectMethodIgnored,
	))
}

// Severity represents how "alert-worthy" an error is.
type Severity string

const (
	SeverityCritical Severity = "critical"
	SeverityWarning  Severity = "warning"
	SeverityInfo     Severity = "info"
)

func ClassifySeverity(err error) Severity {
	if err == nil {
		return SeverityInfo
	}
	if IsClientError(err) || HasErrorCode(err, ErrCodeEndpointExecutionException) {
		return SeverityInfo
	}
	// ErrUpstreamBlockUnavailable / ErrEndpointMissingData are both intentionally
	// retryable (the retry loop is keyed on these codes), but they only mean an
	// upstream hasn't indexed the requested block yet — expected, self-healing
	// conditions, not infra failures an operator must urgently act on.
	if HasErrorCode(err, ErrCodeUpstreamBlockUnavailable, ErrCodeEndpointMissingData) {
		return SeverityWarning
	}
	// ErrNetworkNotSupported is, like block-unavailable, intentionally retryable —
	// upstream/registry.go returns it from the network-readiness wait loop so the
	// auto-retry loop can re-attempt once lazily-registered upstreams warm up. (Do
	// NOT move it into the no-retry list; that would break bootstrap recovery.)
	// Whether it means "client requested an unconfigured network" or "upstreams
	// aren't ready yet", it is a client/transient condition, not a critical infra
	// failure — so it is a warning.
	if HasErrorCode(err, ErrCodeNetworkNotSupported) {
		return SeverityWarning
	}
	if !IsRetryableTowardsUpstream(err) {
		return SeverityWarning
	}
	// Usually context cancellation is due to discarded hedged requests.
	// Theoretically any cancellation must be intentional and must not be considered as a critical error.
	// Upstream timeouts will be DeadlineExceeded errors or other forms of timeout errors which will be classified as SeverityCritical.
	// This is considered warning (not info) because it still means the upstream was too slow to respond (in case of a hedge).
	if HasErrorCode(err, ErrCodeEndpointRequestCanceled) || errors.Is(err, context.Canceled) {
		return SeverityWarning
	}
	return SeverityCritical
}

type ParticipantInfo struct {
	Upstream   string `json:"upstream"`
	ResultHash string `json:"resultHash,omitempty"`
	ErrSummary string `json:"errorSummary,omitempty"`
}

type ErrConsensusDispute struct{ BaseError }

const ErrCodeConsensusDispute ErrorCode = "ErrConsensusDispute"

var NewErrConsensusDispute = func(message string, participants []ParticipantInfo, causes []error) error {
	return &ErrConsensusDispute{
		BaseError{
			Code:    ErrCodeConsensusDispute,
			Message: message,
			Cause:   errors.Join(causes...),
			Details: map[string]interface{}{
				"participants": participants,
			},
		},
	}
}

func (e *ErrConsensusDispute) Errors() []error {
	if e.Cause == nil {
		return nil
	}

	errs, ok := e.Cause.(interface{ Unwrap() []error })
	if !ok {
		return nil
	}

	return errs.Unwrap()
}

func (e *ErrConsensusDispute) ErrorStatusCode() int {
	return http.StatusConflict
}

// ErrConsensusCompositionDispute is returned when a response group won
// consensus by count (agreementThreshold) but does not satisfy the
// winner-composition quotas (`requiredParticipants[].minAgreement`), e.g.
// the agreeing upstreams are all from one provider cluster while the
// operator requires at least one matching a given tag. It is intentionally
// NOT bypassable by disputeBehavior: composition is a data-trust boundary,
// not a liveness preference.
type ErrConsensusCompositionDispute struct{ BaseError }

const ErrCodeConsensusCompositionDispute ErrorCode = "ErrConsensusCompositionDispute"

var NewErrConsensusCompositionDispute = func(message string, participants []ParticipantInfo, causes []error) error {
	return &ErrConsensusCompositionDispute{
		BaseError{
			Code:    ErrCodeConsensusCompositionDispute,
			Message: message,
			Cause:   errors.Join(causes...),
			Details: map[string]interface{}{
				"participants": participants,
			},
		},
	}
}

func (e *ErrConsensusCompositionDispute) Errors() []error {
	if e.Cause == nil {
		return nil
	}

	errs, ok := e.Cause.(interface{ Unwrap() []error })
	if !ok {
		return nil
	}

	return errs.Unwrap()
}

func (e *ErrConsensusCompositionDispute) ErrorStatusCode() int {
	return http.StatusConflict
}

type ErrConsensusLowParticipants struct{ BaseError }

const ErrCodeConsensusLowParticipants ErrorCode = "ErrConsensusLowParticipants"

var NewErrConsensusLowParticipants = func(message string, participants []ParticipantInfo, causes []error) error {
	return &ErrConsensusLowParticipants{
		BaseError{
			Code:    ErrCodeConsensusLowParticipants,
			Message: message,
			Cause:   errors.Join(causes...),
			Details: map[string]interface{}{
				"participants": participants,
			},
		},
	}
}

func (e *ErrConsensusLowParticipants) Errors() []error {
	if e.Cause == nil {
		return nil
	}

	errs, ok := e.Cause.(interface{ Unwrap() []error })
	if !ok {
		return nil
	}

	return errs.Unwrap()
}

func (e *ErrConsensusLowParticipants) ErrorStatusCode() int {
	return http.StatusPreconditionFailed
}

func (e *ErrConsensusLowParticipants) DeepestMessage() string {
	return fmt.Sprintf("%s: %s: %s", e.Code, e.Message, e.SummarizeParticipants())
}

func (e *ErrConsensusLowParticipants) SummarizeParticipants() string {
	if e.Details == nil {
		return ""
	}
	participants, ok := e.Details["participants"].([]ParticipantInfo)
	if !ok {
		return ""
	}
	parts := []string{}
	for _, p := range participants {
		if p.ErrSummary == "" {
			if p.Upstream != "" && p.ResultHash != "" {
				parts = append(parts, fmt.Sprintf("%s = %s", p.Upstream, p.ResultHash))
			} else if p.Upstream != "" {
				parts = append(parts, fmt.Sprintf("%s = NoResult", p.Upstream))
			}
		} else {
			if p.Upstream != "" {
				parts = append(parts, fmt.Sprintf("%s = %s", p.Upstream, p.ErrSummary))
			} else {
				parts = append(parts, p.ErrSummary)
			}
		}
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

type ErrGetLogsExceededMaxAllowedResponseSize struct{ BaseError }

const ErrCodeGetLogsExceededMaxAllowedResponseSize ErrorCode = "ErrGetLogsExceededMaxAllowedResponseSize"

// NewErrGetLogsExceededMaxAllowedResponseSize reports that a MERGED eth_getLogs response
// crossed the network's GetLogsMaxResponseBytes budget. Deliberately its own code rather
// than ErrEndpointRequestTooLarge: the too-large code is what networkPostForward_eth_getLogs
// treats as a cue to split and merge, so raising it here would feed the very path this
// budget exists to bound.
var NewErrGetLogsExceededMaxAllowedResponseSize = func(responseBytes int64, maxAllowedBytes int64) error {
	return &ErrGetLogsExceededMaxAllowedResponseSize{
		BaseError{
			Code:    ErrCodeGetLogsExceededMaxAllowedResponseSize,
			Message: "getLogs response exceeded max allowed size; narrow the block range, addresses or topics",
			Details: map[string]interface{}{
				"responseBytes":   responseBytes,
				"maxAllowedBytes": maxAllowedBytes,
			},
		},
	}
}

func (e *ErrGetLogsExceededMaxAllowedResponseSize) ErrorStatusCode() int {
	return http.StatusRequestEntityTooLarge
}

type ErrGetLogsExceededMaxAllowedRange struct{ BaseError }

const ErrCodeGetLogsExceededMaxAllowedRange ErrorCode = "ErrGetLogsExceededMaxAllowedRange"

var NewErrGetLogsExceededMaxAllowedRange = func(requestRange int64, maxAllowedRange int64) error {
	return &ErrGetLogsExceededMaxAllowedRange{
		BaseError{
			Code:    ErrCodeGetLogsExceededMaxAllowedRange,
			Message: "getLogs request exceeded max allowed range",
			Details: map[string]interface{}{
				"requestRange":    requestRange,
				"maxAllowedRange": maxAllowedRange,
			},
		},
	}
}

func (e *ErrGetLogsExceededMaxAllowedRange) ErrorStatusCode() int {
	return http.StatusRequestEntityTooLarge
}

type ErrGetLogsExceededMaxAllowedBatchRange struct{ BaseError }

const ErrCodeGetLogsExceededMaxAllowedBatchRange ErrorCode = "ErrGetLogsExceededMaxAllowedBatchRange"

var NewErrGetLogsExceededMaxAllowedBatchRange = func(batchRange int64, maxAllowedBatchRange int64) error {
	return &ErrGetLogsExceededMaxAllowedBatchRange{
		BaseError{
			Code:    ErrCodeGetLogsExceededMaxAllowedBatchRange,
			Message: "getLogs requests of one batch exceeded max allowed total range",
			Details: map[string]interface{}{
				"batchRange":           batchRange,
				"maxAllowedBatchRange": maxAllowedBatchRange,
			},
		},
	}
}

func (e *ErrGetLogsExceededMaxAllowedBatchRange) ErrorStatusCode() int {
	return http.StatusRequestEntityTooLarge
}

type ErrGetLogsExceededMaxAllowedAddresses struct{ BaseError }

const ErrCodeGetLogsExceededMaxAllowedAddresses ErrorCode = "ErrGetLogsExceededMaxAllowedAddresses"

var NewErrGetLogsExceededMaxAllowedAddresses = func(requestAddresses int64, maxAllowedAddresses int64) error {
	return &ErrGetLogsExceededMaxAllowedAddresses{
		BaseError{
			Code:    ErrCodeGetLogsExceededMaxAllowedAddresses,
			Message: "getLogs request exceeded max allowed addresses",
			Details: map[string]interface{}{
				"requestAddresses":    requestAddresses,
				"maxAllowedAddresses": maxAllowedAddresses,
			},
		},
	}
}

func (e *ErrGetLogsExceededMaxAllowedAddresses) ErrorStatusCode() int {
	return http.StatusRequestEntityTooLarge
}

type ErrGetLogsExceededMaxAllowedTopics struct{ BaseError }

const ErrCodeGetLogsExceededMaxAllowedTopics ErrorCode = "ErrGetLogsExceededMaxAllowedTopics"

var NewErrGetLogsExceededMaxAllowedTopics = func(requestTopics int64, maxAllowedTopics int64) error {
	return &ErrGetLogsExceededMaxAllowedTopics{
		BaseError{
			Code:    ErrCodeGetLogsExceededMaxAllowedTopics,
			Message: "getLogs request exceeded max allowed topics",
			Details: map[string]interface{}{
				"requestTopics":    requestTopics,
				"maxAllowedTopics": maxAllowedTopics,
			},
		},
	}
}

func (e *ErrGetLogsExceededMaxAllowedTopics) ErrorStatusCode() int {
	return http.StatusRequestEntityTooLarge
}

// ErrEndpointContentValidation is returned when the upstream response data fails validation directives.
// This is generally treated as a retryable error towards the *network* (try another upstream),
// but not retryable towards the *same upstream* (it returned bad data).
type ErrEndpointContentValidation struct {
	UpstreamAwareError
	BaseError
}

const ErrCodeEndpointContentValidation ErrorCode = "ErrEndpointContentValidation"

var NewErrEndpointContentValidation = func(cause error, upstream Upstream) error {
	details := map[string]interface{}{}
	if upstream != nil {
		details["upstreamId"] = upstream.Id()
	}
	return &ErrEndpointContentValidation{
		UpstreamAwareError: UpstreamAwareError{upstream: upstream},
		BaseError: BaseError{
			Code:    ErrCodeEndpointContentValidation,
			Message: "upstream response failed validation content check",
			Cause:   cause,
			Details: details,
		},
	}
}

func (e *ErrEndpointContentValidation) ErrorStatusCode() int {
	return http.StatusBadGateway
}

// NonceExceptionReason indicates the specific reason for a duplicate nonce error
type NonceExceptionReason string

const (
	// NonceExceptionReasonAlreadyKnown means the transaction is already in mempool or has been processed
	NonceExceptionReasonAlreadyKnown NonceExceptionReason = "already_known"
	// NonceExceptionReasonNonceTooLow means the nonce has already been used by another transaction
	NonceExceptionReasonNonceTooLow NonceExceptionReason = "nonce_too_low"
)

// ErrEndpointNonceException indicates that a transaction with this nonce already exists
// either in the mempool or on-chain. This error is used for idempotency handling in eth_sendRawTransaction.
type ErrEndpointNonceException struct{ BaseError }

const ErrCodeEndpointNonceException ErrorCode = "ErrEndpointNonceException"

var NewErrEndpointNonceException = func(cause error, reason NonceExceptionReason) error {
	return &ErrEndpointNonceException{
		BaseError{
			Code:    ErrCodeEndpointNonceException,
			Message: "transaction with this nonce already exists",
			Cause:   cause,
			Details: map[string]interface{}{
				"nonceExceptionReason":   string(reason),
				"retryableTowardNetwork": false,
			},
		},
	}
}

func (e *ErrEndpointNonceException) ErrorStatusCode() int {
	return http.StatusOK
}

//
// WebSocket / Subscription errors
//

type ErrSubscriptionNotFound struct{ BaseError }

const ErrCodeSubscriptionNotFound ErrorCode = "ErrSubscriptionNotFound"

var NewErrSubscriptionNotFound = func(subId string) error {
	return &ErrSubscriptionNotFound{
		BaseError{
			Code:    ErrCodeSubscriptionNotFound,
			Message: "subscription not found",
			Details: map[string]interface{}{
				"subscriptionId": subId,
			},
		},
	}
}

func (e *ErrSubscriptionNotFound) ErrorStatusCode() int {
	return http.StatusNotFound
}

type ErrFilterNotFound struct{ BaseError }

const ErrCodeFilterNotFound ErrorCode = "ErrFilterNotFound"

var NewErrFilterNotFound = func(filterId string) error {
	return &ErrFilterNotFound{
		BaseError{
			Code:    ErrCodeFilterNotFound,
			Message: "filter not found",
			Details: map[string]interface{}{
				"filterId": filterId,
			},
		},
	}
}

// ErrorStatusCode returns 200 OK so standard JSON-RPC HTTP clients parse the
// -32000 "filter not found" error and recreate expired filters.
func (e *ErrFilterNotFound) ErrorStatusCode() int {
	return http.StatusOK
}

type ErrNoSubscriptionSource struct{ BaseError }

const ErrCodeNoSubscriptionSource ErrorCode = "ErrNoSubscriptionSource"

var NewErrNoSubscriptionSource = func(networkId, subType string) error {
	return &ErrNoSubscriptionSource{
		BaseError{
			Code:    ErrCodeNoSubscriptionSource,
			Message: fmt.Sprintf("eth_subscribe %s needs a subscription source, none configured for network %s", subType, networkId),
			Details: map[string]interface{}{
				"networkId": networkId,
				"subType":   subType,
			},
		},
	}
}

func (e *ErrNoSubscriptionSource) ErrorStatusCode() int {
	return http.StatusBadRequest
}

type ErrSubscriptionLimitExceeded struct{ BaseError }

const ErrCodeSubscriptionLimitExceeded ErrorCode = "ErrSubscriptionLimitExceeded"

var NewErrSubscriptionLimitExceeded = func(max int) error {
	return &ErrSubscriptionLimitExceeded{
		BaseError{
			Code:    ErrCodeSubscriptionLimitExceeded,
			Message: "maximum subscriptions per connection exceeded",
			Details: map[string]interface{}{
				"maxPerConnection": max,
			},
		},
	}
}

// NewErrInstanceSubscriptionLimitExceeded is the instance-wide counterpart
// of NewErrSubscriptionLimitExceeded (server.webSocket.maxSubscriptions).
var NewErrInstanceSubscriptionLimitExceeded = func(max int) error {
	return &ErrSubscriptionLimitExceeded{
		BaseError{
			Code:    ErrCodeSubscriptionLimitExceeded,
			Message: "maximum subscriptions per instance exceeded",
			Details: map[string]interface{}{
				"maxPerInstance": max,
			},
		},
	}
}

// NewErrPendingVariantLimitExceeded refuses a newPendingTransactions
// subscribe whose params would open more than max variants on a network.
var NewErrPendingVariantLimitExceeded = func(max int) error {
	return &ErrSubscriptionLimitExceeded{
		BaseError{
			Code:    ErrCodeSubscriptionLimitExceeded,
			Message: "maximum distinct newPendingTransactions params per network exceeded",
			Details: map[string]interface{}{
				"maxVariantsPerNetwork": max,
			},
		},
	}
}

func (e *ErrSubscriptionLimitExceeded) ErrorStatusCode() int {
	return http.StatusTooManyRequests
}
