package svm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// makeSignedSvmTx builds a minimal valid Solana wire-format transaction:
// compact-u16(len(sigs)) || sigs... || message.
func makeSignedSvmTx(sigs [][]byte, msg []byte) []byte {
	var out []byte
	out = append(out, byte(len(sigs)))
	for _, s := range sigs {
		out = append(out, s...)
	}
	out = append(out, msg...)
	return out
}

func sampleSig(seed byte, leadingZeros int) []byte {
	sig := make([]byte, svmSignatureLen)
	for i := leadingZeros; i < svmSignatureLen; i++ {
		sig[i] = byte((int(seed) + i*7 + 1) % 251)
		if sig[i] == 0 {
			sig[i] = 1
		}
	}
	return sig
}

func makeSvmPreflightErr(code int, msg string, data map[string]interface{}) error {
	details := map[string]interface{}{"statusCode": 200}
	if data != nil {
		details["data"] = data
	}
	inner := common.NewErrJsonRpcExceptionInternal(code, common.JsonRpcErrorNumber(code), msg, nil, details)
	return common.NewErrEndpointClientSideException(inner).WithRetryableTowardNetwork(false)
}

func TestSvmBase58RoundTripAndAckValidity(t *testing.T) {
	t.Parallel()
	cases := [][]byte{
		sampleSig(1, 0),
		sampleSig(2, 3), // leading zeros -> leading '1's
		sampleSig(9, 10),
	}
	for i, sig := range cases {
		enc := svmBase58Encode(sig)
		dec, err := svmBase58Decode(enc)
		require.NoError(t, err, "case %d", i)
		assert.Equal(t, sig, dec, "case %d round-trip mismatch", i)
		assert.True(t, common.IsValidTxBroadcastAck("sendTransaction", []byte(fmt.Sprintf("%q", enc))),
			"case %d encoded signature must pass IsValidTxBroadcastAck", i)
	}
}

func TestDecodeCompactU16(t *testing.T) {
	t.Parallel()
	v, n, err := decodeCompactU16([]byte{1})
	require.NoError(t, err)
	assert.Equal(t, 1, v)
	assert.Equal(t, 1, n)

	v, n, err = decodeCompactU16([]byte{0x80, 0x01})
	require.NoError(t, err)
	assert.Equal(t, 128, v)
	assert.Equal(t, 2, n)

	v, n, err = decodeCompactU16([]byte{0x80, 0x80, 0x01})
	require.NoError(t, err)
	assert.Equal(t, 16384, v)
	assert.Equal(t, 3, n)

	_, _, err = decodeCompactU16([]byte{0x80, 0x00})
	assert.Error(t, err, "non-canonical 2-byte compact-u16 must be rejected")

	_, _, err = decodeCompactU16([]byte{0x80})
	assert.Error(t, err, "truncated compact-u16 must be rejected")
}

func TestHandleUpstreamPostForward_SendTransactionIdempotency(t *testing.T) {
	t.Parallel()
	h := &SvmArchitectureHandler{}
	net := &fakeNetwork{cfg: &common.NetworkConfig{
		Architecture: common.ArchitectureSvm,
		Svm:          &common.SvmNetworkConfig{Cluster: "mainnet-beta"},
	}}

	sig1 := sampleSig(42, 0)
	sig2 := sampleSig(77, 2)
	wantSig1 := svmBase58Encode(sig1)
	msg := make([]byte, 48)
	msg[0] = 0x80 // versioned v0 prefix

	txSingle := makeSignedSvmTx([][]byte{sig1}, msg)
	txMulti := makeSignedSvmTx([][]byte{sig1, sig2}, msg)

	t.Run("base64 structured AlreadyProcessed converts to idempotent success", func(t *testing.T) {
		body := fmt.Sprintf(
			`{"jsonrpc":"2.0","id":7,"method":"sendTransaction","params":[%q,{"encoding":"base64"}]}`,
			base64.StdEncoding.EncodeToString(txSingle),
		)
		req := common.NewNormalizedRequest([]byte(body))
		err := makeSvmPreflightErr(svmCodeSendTxPreflightFailure, "Transaction simulation failed", map[string]interface{}{
			"err":  "AlreadyProcessed",
			"logs": []interface{}{},
		})

		resp, outErr := h.HandleUpstreamPostForward(context.Background(), net, nil, req, nil, err, false)
		require.NoError(t, outErr)
		require.NotNil(t, resp)
		vendor, up := resp.SourceLabels()
		assert.Equal(t, common.SourceIdempotent, vendor)
		assert.Equal(t, common.SourceIdempotent, up)

		jrr, jErr := resp.JsonRpcResponse(context.Background())
		require.NoError(t, jErr)
		var gotSig string
		require.NoError(t, json.Unmarshal(jrr.GetResultBytes(), &gotSig))
		assert.Equal(t, wantSig1, gotSig)
	})

	t.Run("base58 default encoding and multi-sig returns primary signature", func(t *testing.T) {
		body := fmt.Sprintf(
			`{"jsonrpc":"2.0","id":8,"method":"sendRawTransaction","params":[%q]}`,
			svmBase58Encode(txMulti),
		)
		req := common.NewNormalizedRequest([]byte(body))
		err := makeSvmPreflightErr(svmCodeSendTxPreflightFailure, "Transaction simulation failed: This transaction has already been processed", nil)

		resp, outErr := h.HandleUpstreamPostForward(context.Background(), net, nil, req, nil, err, false)
		require.NoError(t, outErr)
		require.NotNil(t, resp)
		vendor, up := resp.SourceLabels()
		assert.Equal(t, common.SourceIdempotent, vendor)
		assert.Equal(t, common.SourceIdempotent, up)

		jrr, jErr := resp.JsonRpcResponse(context.Background())
		require.NoError(t, jErr)
		var gotSig string
		require.NoError(t, json.Unmarshal(jrr.GetResultBytes(), &gotSig))
		assert.Equal(t, wantSig1, gotSig)
	})

	t.Run("other preflight errors propagate unchanged", func(t *testing.T) {
		body := fmt.Sprintf(
			`{"jsonrpc":"2.0","id":9,"method":"sendTransaction","params":[%q,{"encoding":"base64"}]}`,
			base64.StdEncoding.EncodeToString(txSingle),
		)
		for _, tc := range []struct {
			name string
			err  error
		}{
			{
				name: "BlockhashNotFound",
				err: makeSvmPreflightErr(svmCodeSendTxPreflightFailure, "Transaction simulation failed: Blockhash not found", map[string]interface{}{
					"err": "BlockhashNotFound",
				}),
			},
			{
				name: "InsufficientFundsForFee",
				err: makeSvmPreflightErr(svmCodeSendTxPreflightFailure, "Transaction simulation failed", map[string]interface{}{
					"err": "InsufficientFundsForFee",
				}),
			},
			{
				name: "ServerSideException even with text",
				err: common.NewErrEndpointServerSideException(
					common.NewErrJsonRpcExceptionInternal(svmCodeServerError, svmCodeServerError, "already been processed", nil, nil),
					nil, 500,
				),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := common.NewNormalizedRequest([]byte(body))
				resp, outErr := h.HandleUpstreamPostForward(context.Background(), net, nil, req, nil, tc.err, false)
				assert.Nil(t, resp)
				assert.Error(t, outErr)
			})
		}
	})

	t.Run("disabled via SvmNetworkConfig returns original error", func(t *testing.T) {
		disabledNet := &fakeNetwork{cfg: &common.NetworkConfig{
			Architecture: common.ArchitectureSvm,
			Svm: &common.SvmNetworkConfig{
				Cluster:                        "mainnet-beta",
				IdempotentTransactionBroadcast: util.BoolPtr(false),
			},
		}}
		body := fmt.Sprintf(
			`{"jsonrpc":"2.0","id":10,"method":"sendTransaction","params":[%q,{"encoding":"base64"}]}`,
			base64.StdEncoding.EncodeToString(txSingle),
		)
		req := common.NewNormalizedRequest([]byte(body))
		err := makeSvmPreflightErr(svmCodeSendTxPreflightFailure, "Transaction simulation failed", map[string]interface{}{
			"err": "AlreadyProcessed",
		})
		resp, outErr := h.HandleUpstreamPostForward(context.Background(), disabledNet, nil, req, nil, err, false)
		assert.Nil(t, resp)
		assert.Error(t, outErr)
	})

	t.Run("all-zero signature in payload returns original error", func(t *testing.T) {
		zeroTx := makeSignedSvmTx([][]byte{make([]byte, svmSignatureLen)}, msg)
		body := fmt.Sprintf(
			`{"jsonrpc":"2.0","id":11,"method":"sendTransaction","params":[%q,{"encoding":"base64"}]}`,
			base64.StdEncoding.EncodeToString(zeroTx),
		)
		req := common.NewNormalizedRequest([]byte(body))
		err := makeSvmPreflightErr(svmCodeSendTxPreflightFailure, "Transaction simulation failed", map[string]interface{}{
			"err": "AlreadyProcessed",
		})
		resp, outErr := h.HandleUpstreamPostForward(context.Background(), net, nil, req, nil, err, false)
		assert.Nil(t, resp)
		assert.Error(t, outErr)
	})
}

func TestHandleUpstreamPostForward_TxBroadcastPreservesInfraErrors(t *testing.T) {
	t.Parallel()
	h := &SvmArchitectureHandler{}
	net := &fakeNetwork{cfg: &common.NetworkConfig{Architecture: common.ArchitectureSvm}}

	slotCtx := common.WithConsensusSlot(context.Background())

	t.Run("sendTransaction preserves 503 and 429 as retryable infra errors uniformly", func(t *testing.T) {
		for _, ctx := range []context.Context{context.Background(), slotCtx} {
			req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"sendTransaction","params":["base64tx"]}`))

			serverErr := common.NewErrEndpointServerSideException(nil, nil, 503)
			_, got := h.HandleUpstreamPostForward(ctx, net, nil, req, nil, serverErr, false)
			assert.Same(t, serverErr, got)
			assert.False(t, common.IsClientError(got), "sendTransaction must not disguise 503 as ClientSideException")
			assert.True(t, common.IsRetryableTowardNetwork(got), "sendTransaction must stay retryable toward standby upstreams")

			capErr := common.NewErrEndpointCapacityExceeded(nil)
			_, gotCap := h.HandleUpstreamPostForward(ctx, net, nil, req, nil, capErr, false)
			assert.Same(t, capErr, gotCap)
			assert.False(t, common.IsClientError(gotCap))
		}
	})

	t.Run("requestAirdrop keeps non-retryable guard both outside and inside consensus slot", func(t *testing.T) {
		for _, ctx := range []context.Context{context.Background(), slotCtx} {
			req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":3,"method":"requestAirdrop","params":["pubkey",1000]}`))
			serverErr := common.NewErrEndpointServerSideException(nil, nil, 503)

			_, got := h.HandleUpstreamPostForward(ctx, net, nil, req, nil, serverErr, false)
			assert.True(t, common.IsClientError(got))
			assert.False(t, common.IsRetryableTowardNetwork(got))
		}
	})
}
