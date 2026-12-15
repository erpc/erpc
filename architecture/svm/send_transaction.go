package svm

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"github.com/erpc/erpc/common"
	"go.opentelemetry.io/otel/attribute"
)

const (
	svmSignatureLen = 64
	// Solana caps serialized transactions at 1232 bytes (MTU), so a valid
	// transaction can carry at most 19 64-byte signatures plus a message.
	svmMaxTxBytes    = 2048
	svmMaxSignatures = 19
)

// isIdempotentBroadcastDisabled reports whether the SVM network has explicitly
// opted out of sendTransaction / sendRawTransaction idempotency handling.
// A nil config or nil pointer means enabled (the default).
func isIdempotentBroadcastDisabled(n common.Network) bool {
	if n == nil {
		return false
	}
	cfg := n.Config()
	if cfg == nil || cfg.Svm == nil || cfg.Svm.IdempotentTransactionBroadcast == nil {
		return false
	}
	return !*cfg.Svm.IdempotentTransactionBroadcast
}

// upstreamPostForward_sendTransaction converts Solana "AlreadyProcessed"
// preflight rejections into idempotent success responses carrying the
// transaction's primary base58 Ed25519 signature.
//
// Unlike EVM "nonce too low", Solana's status cache keys on the transaction's
// signature itself (which signs the exact message and recent blockhash), so
// AlreadyProcessed proves this exact transaction was already processed on-chain
// without needing a follow-up lookup.
//
// Every other preflight failure (BlockhashNotFound, InsufficientFundsForFee,
// InstructionError, AccountNotFound, invalid signature, etc.) propagates
// untouched.
func upstreamPostForward_sendTransaction(
	ctx context.Context,
	n common.Network,
	rq *common.NormalizedRequest,
	rs *common.NormalizedResponse,
	re error,
) (*common.NormalizedResponse, error) {
	if re == nil || rq == nil || isIdempotentBroadcastDisabled(n) {
		return rs, re
	}

	if !isSvmAlreadyProcessedError(re) {
		return rs, re
	}

	ctx, span := common.StartDetailSpan(ctx, "Upstream.PostForwardHook.svmSendTransaction")
	defer span.End()

	sig, err := extractSignatureFromSendTransaction(ctx, rq)
	if err != nil {
		span.SetAttributes(attribute.String("parse_error", err.Error()))
		if n != nil {
			n.Logger().Debug().Err(err).Msg("failed to extract svm signature from sendTransaction request; returning original error")
		}
		return rs, re
	}

	span.SetAttributes(
		attribute.String("tx_signature", sig),
		attribute.Bool("idempotent_success", true),
	)

	jrr, err := common.NewJsonRpcResponse(rq.ID(), sig, nil)
	if err != nil {
		return rs, re
	}

	if rs != nil {
		rs.Release()
	}

	resp := common.NewNormalizedResponse().
		WithRequest(rq).
		WithJsonRpcResponse(jrr).
		SetSource(common.SourceIdempotent)

	return resp, nil
}

// isSvmAlreadyProcessedError reports whether err is a Solana preflight
// rejection indicating the exact transaction signature has already been
// processed on-chain.
//
// Matches:
//   - Agave structured preflight payload: details["data"].(map)["err"] == "AlreadyProcessed"
//     (with code -32002 SendTransactionPreflightFailure or -32000 generic server error)
//   - Message text containing "already been processed" or "alreadyprocessed"
//     when carried inside an endpoint client-side preflight error.
func isSvmAlreadyProcessedError(err error) bool {
	if err == nil {
		return false
	}
	// Never treat transport, timeout, rate-limit, or server errors as AlreadyProcessed.
	if common.HasErrorCode(err,
		common.ErrCodeEndpointServerSideException,
		common.ErrCodeEndpointCapacityExceeded,
		common.ErrCodeEndpointRequestTimeout,
		common.ErrCodeEndpointRequestCanceled,
		common.ErrCodeEndpointTransportFailure,
		common.ErrCodeEndpointUnauthorized,
		common.ErrCodeEndpointUnsupported,
	) {
		return false
	}
	var jre *common.ErrJsonRpcExceptionInternal
	if !errors.As(err, &jre) || jre == nil {
		return false
	}
	orig := jre.OriginalCode()
	norm := int(jre.NormalizedCode())
	if orig != svmCodeSendTxPreflightFailure &&
		orig != svmCodeServerError &&
		norm != svmCodeSendTxPreflightFailure &&
		norm != svmCodeServerError {
		return false
	}
	if jre.Details != nil {
		if dataMap, ok := jre.Details["data"].(map[string]interface{}); ok {
			if errVal, ok := dataMap["err"].(string); ok && strings.EqualFold(errVal, "AlreadyProcessed") {
				return true
			}
		}
	}
	low := strings.ToLower(jre.Message)
	return strings.Contains(low, "already been processed") || strings.Contains(low, "alreadyprocessed")
}

// extractSignatureFromSendTransaction decodes the signed transaction wire bytes
// from params[0] (honoring params[1].encoding: "base64" or default "base58"),
// parses the compact-u16 signature array header (shared by both legacy and
// versioned v0 Solana transactions), and returns the base58-encoded first
// 64-byte signature.
func extractSignatureFromSendTransaction(ctx context.Context, rq *common.NormalizedRequest) (string, error) {
	jrpc, err := rq.JsonRpcRequest(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to get JSON-RPC request: %w", err)
	}
	if len(jrpc.Params) == 0 {
		return "", errors.New("no params in sendTransaction request")
	}

	encodedTx, ok := jrpc.Params[0].(string)
	if !ok || encodedTx == "" {
		return "", errors.New("first param is not a non-empty string")
	}

	encoding := "base58"
	if len(jrpc.Params) >= 2 {
		if opts, ok := jrpc.Params[1].(map[string]interface{}); ok {
			if enc, ok := opts["encoding"].(string); ok && enc != "" {
				encoding = strings.ToLower(enc)
			}
		}
	}

	var raw []byte
	switch encoding {
	case "base64":
		raw, err = base64.StdEncoding.DecodeString(encodedTx)
		if err != nil {
			return "", fmt.Errorf("failed to decode base64 transaction: %w", err)
		}
	case "base58":
		raw, err = svmBase58Decode(encodedTx)
		if err != nil {
			return "", fmt.Errorf("failed to decode base58 transaction: %w", err)
		}
	default:
		return "", fmt.Errorf("unsupported sendTransaction encoding %q", encoding)
	}

	if len(raw) == 0 || len(raw) > svmMaxTxBytes {
		return "", fmt.Errorf("invalid serialized transaction length %d", len(raw))
	}

	numSigs, offset, err := decodeCompactU16(raw)
	if err != nil {
		return "", err
	}
	if numSigs < 1 || numSigs > svmMaxSignatures {
		return "", fmt.Errorf("invalid signature count %d", numSigs)
	}
	// Transaction bytes must hold all signatures plus a non-empty message body.
	sigBytesEnd := offset + numSigs*svmSignatureLen
	if len(raw) <= sigBytesEnd {
		return "", fmt.Errorf("truncated transaction: len=%d need>%d", len(raw), sigBytesEnd)
	}

	firstSig := raw[offset : offset+svmSignatureLen]
	nonZero := false
	for _, b := range firstSig {
		if b != 0 {
			nonZero = true
			break
		}
	}
	if !nonZero {
		return "", errors.New("primary transaction signature is all zero")
	}

	return svmBase58Encode(firstSig), nil
}

// decodeCompactU16 parses Solana's canonical short_vec compact-u16 prefix.
func decodeCompactU16(raw []byte) (int, int, error) {
	if len(raw) == 0 {
		return 0, 0, errors.New("empty compact-u16")
	}
	b0 := raw[0]
	if b0 < 0x80 {
		return int(b0), 1, nil
	}
	if len(raw) < 2 {
		return 0, 0, errors.New("truncated 2-byte compact-u16")
	}
	b1 := raw[1]
	if b1 < 0x80 {
		if b1 == 0 {
			return 0, 0, errors.New("non-canonical 2-byte compact-u16")
		}
		return int(b0&0x7f) | (int(b1) << 7), 2, nil
	}
	if len(raw) < 3 {
		return 0, 0, errors.New("truncated 3-byte compact-u16")
	}
	b2 := raw[2]
	if b2 == 0 || b2 > 0x03 {
		return 0, 0, errors.New("invalid 3-byte compact-u16")
	}
	return int(b0&0x7f) | (int(b1&0x7f) << 7) | (int(b2) << 14), 3, nil
}

// svmBase58Encode encodes raw bytes to canonical Bitcoin/Solana base58.
func svmBase58Encode(input []byte) string {
	if len(input) == 0 {
		return ""
	}
	zeros := 0
	for zeros < len(input) && input[zeros] == 0 {
		zeros++
	}
	// log(256)/log(58) ≈ 1.3657; allocate with headroom.
	buf := make([]byte, (len(input)-zeros)*138/100+1)
	length := 0
	for _, b := range input[zeros:] {
		carry := int(b)
		i := 0
		for k := len(buf) - 1; (carry != 0 || i < length) && k >= 0; k, i = k-1, i+1 {
			carry += 256 * int(buf[k])
			buf[k] = byte(carry % 58)
			carry /= 58
		}
		length = i
	}
	start := len(buf) - length
	for start < len(buf) && buf[start] == 0 {
		start++
	}
	out := make([]byte, zeros+(len(buf)-start))
	for i := 0; i < zeros; i++ {
		out[i] = '1'
	}
	for i, v := range buf[start:] {
		out[zeros+i] = base58Alphabet[v]
	}
	return string(out)
}

// svmBase58Decode decodes canonical Bitcoin/Solana base58 bytes up to svmMaxTxBytes.
func svmBase58Decode(s string) ([]byte, error) {
	if s == "" {
		return nil, errors.New("empty base58 string")
	}
	// A 2048-byte buffer encodes to at most 2800 base58 chars.
	if len(s) > 2800 {
		return nil, fmt.Errorf("base58 payload too long (%d chars)", len(s))
	}
	zeros := 0
	for zeros < len(s) && s[zeros] == '1' {
		zeros++
	}
	// log(58)/log(256) ≈ 0.7322; allocate with headroom.
	buf := make([]byte, (len(s)-zeros)*733/1000+1)
	length := 0
	for i := zeros; i < len(s); i++ {
		d := strings.IndexByte(base58Alphabet, s[i])
		if d < 0 {
			return nil, fmt.Errorf("invalid base58 character %q", s[i])
		}
		carry := d
		j := 0
		for k := len(buf) - 1; (carry != 0 || j < length) && k >= 0; k, j = k-1, j+1 {
			carry += 58 * int(buf[k])
			buf[k] = byte(carry & 0xff)
			carry >>= 8
		}
		length = j
	}
	start := len(buf) - length
	for start < len(buf) && buf[start] == 0 {
		start++
	}
	out := make([]byte, zeros+(len(buf)-start))
	copy(out[zeros:], buf[start:])
	return out, nil
}
