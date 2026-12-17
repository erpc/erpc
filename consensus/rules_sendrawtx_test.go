package consensus

import (
	"context"
	"errors"
	"testing"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/util"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func init() {
	util.ConfigureTestLogger()
}

// testError is a simple error for testing purposes
var testError = errors.New("test error")

// TestSendRawTransaction_ConsensusRule tests that eth_sendRawTransaction
// returns the first valid tx hash response immediately without waiting for consensus.
func TestSendRawTransaction_ConsensusRule(t *testing.T) {
	t.Run("returns first valid tx hash without requiring consensus threshold", func(t *testing.T) {
		// Create a response with a valid tx hash
		txHash := "0x1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"
		jrpc, err := common.NewJsonRpcResponse(1, txHash, nil)
		require.NoError(t, err)

		resp := common.NewNormalizedResponse()
		resp.WithJsonRpcResponse(jrpc)

		// Create analysis with single non-empty response
		analysis := &consensusAnalysis{
			config: &config{
				maxParticipants:    3,
				agreementThreshold: 2, // Normally would require 2 upstreams to agree
			},
			groups: map[string]*responseGroup{
				"hash1": {
					Hash:          "hash1",
					Count:         1, // Only 1 upstream responded
					ResponseType:  ResponseTypeNonEmpty,
					LargestResult: resp,
					Results: []*execResult{
						{Result: resp},
					},
				},
			},
			totalParticipants: 1,
			validParticipants: 1,
			method:            "eth_sendRawTransaction",
		}

		// Find and apply the eth_sendRawTransaction rule
		var matchedRule *consensusRule
		for i := range consensusRules {
			if consensusRules[i].Condition(analysis) {
				matchedRule = &consensusRules[i]
				break
			}
		}

		require.NotNil(t, matchedRule, "eth_sendRawTransaction rule should match")
		assert.Contains(t, matchedRule.Description, "tx broadcast")

		result := matchedRule.Action(analysis)
		require.NotNil(t, result)
		require.Nil(t, result.Error, "should not return error")
		require.NotNil(t, result.Result, "should return the tx hash response")

		// Verify the response contains the tx hash
		jrr, err := result.Result.JsonRpcResponse()
		require.NoError(t, err)
		assert.Contains(t, jrr.GetResultString(), txHash)
	})

	t.Run("does not match for other methods", func(t *testing.T) {
		jrpc, err := common.NewJsonRpcResponse(1, "0x5", nil)
		require.NoError(t, err)

		resp := common.NewNormalizedResponse()
		resp.WithJsonRpcResponse(jrpc)

		analysis := &consensusAnalysis{
			config: &config{
				maxParticipants:    3,
				agreementThreshold: 2,
			},
			groups: map[string]*responseGroup{
				"hash1": {
					Hash:          "hash1",
					Count:         1,
					ResponseType:  ResponseTypeNonEmpty,
					LargestResult: resp,
				},
			},
			totalParticipants: 1,
			validParticipants: 1,
			method:            "eth_getTransactionCount", // Different method
		}

		// The eth_sendRawTransaction rule should NOT match
		ruleMatched := consensusRules[0].Condition(analysis)
		assert.False(t, ruleMatched, "eth_sendRawTransaction rule should not match for eth_getTransactionCount")
	})

	t.Run("does not match when only errors present", func(t *testing.T) {
		analysis := &consensusAnalysis{
			config: &config{
				maxParticipants:    3,
				agreementThreshold: 2,
			},
			groups: map[string]*responseGroup{
				"error_hash": {
					Hash:                "error_hash",
					Count:               1,
					ResponseType:        ResponseTypeConsensusError, // Error, not non-empty
					RepresentativeError: testError,
				},
			},
			totalParticipants: 1,
			validParticipants: 0,
			method:            "eth_sendRawTransaction",
		}

		ruleMatched := consensusRules[0].Condition(analysis)
		assert.False(t, ruleMatched, "eth_sendRawTransaction rule should not match when only errors present")
	})

	t.Run("matches when there is at least one valid response among errors", func(t *testing.T) {
		txHash := "0xabcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"
		jrpc, err := common.NewJsonRpcResponse(1, txHash, nil)
		require.NoError(t, err)

		resp := common.NewNormalizedResponse()
		resp.WithJsonRpcResponse(jrpc)

		analysis := &consensusAnalysis{
			config: &config{
				maxParticipants:    3,
				agreementThreshold: 2,
			},
			groups: map[string]*responseGroup{
				"hash1": {
					Hash:          "hash1",
					Count:         1,
					ResponseType:  ResponseTypeNonEmpty,
					LargestResult: resp,
					Results: []*execResult{
						{Result: resp},
					},
				},
				"error_hash": {
					Hash:                "error_hash",
					Count:               2, // More errors than successes
					ResponseType:        ResponseTypeConsensusError,
					RepresentativeError: testError,
				},
			},
			totalParticipants: 3,
			validParticipants: 3,
			method:            "eth_sendRawTransaction",
		}

		// Rule should match because we have at least one non-empty response
		ruleMatched := consensusRules[0].Condition(analysis)
		assert.True(t, ruleMatched, "eth_sendRawTransaction rule should match when there's a valid tx hash")

		// And it should return the valid response
		result := consensusRules[0].Action(analysis)
		require.NotNil(t, result)
		require.Nil(t, result.Error)
		require.NotNil(t, result.Result)
	})
}

// TestSendRawTransaction_ShortCircuitRule tests that eth_sendRawTransaction
// short-circuits as soon as one valid response is received.
func TestSendRawTransaction_ShortCircuitRule(t *testing.T) {
	t.Run("short-circuits on first valid tx hash", func(t *testing.T) {
		txHash := "0x1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"
		jrpc, err := common.NewJsonRpcResponse(1, txHash, nil)
		require.NoError(t, err)

		resp := common.NewNormalizedResponse()
		resp.WithJsonRpcResponse(jrpc)

		analysis := &consensusAnalysis{
			config: &config{
				maxParticipants:    3,
				agreementThreshold: 2,
			},
			groups: map[string]*responseGroup{
				"hash1": {
					Hash:          "hash1",
					Count:         1,
					ResponseType:  ResponseTypeNonEmpty,
					LargestResult: resp,
				},
			},
			totalParticipants: 1,
			validParticipants: 1,
			method:            "eth_sendRawTransaction",
		}

		winner := &slotResult{
			Result: resp,
		}

		// Find and test the eth_sendRawTransaction short-circuit rule (should be first)
		shortCircuitRule := shortCircuitRules[0]
		assert.Contains(t, shortCircuitRule.Description, "tx broadcast")
		assert.Equal(t, "sendrawtx_first_success", shortCircuitRule.Reason)

		shouldShortCircuit := shortCircuitRule.Condition(winner, analysis)
		assert.True(t, shouldShortCircuit, "should short-circuit on first valid tx hash")
	})

	t.Run("does not short-circuit for other methods", func(t *testing.T) {
		jrpc, err := common.NewJsonRpcResponse(1, "0x5", nil)
		require.NoError(t, err)

		resp := common.NewNormalizedResponse()
		resp.WithJsonRpcResponse(jrpc)

		analysis := &consensusAnalysis{
			config: &config{
				maxParticipants:    3,
				agreementThreshold: 2,
			},
			groups: map[string]*responseGroup{
				"hash1": {
					Hash:          "hash1",
					Count:         1,
					ResponseType:  ResponseTypeNonEmpty,
					LargestResult: resp,
				},
			},
			totalParticipants: 1,
			validParticipants: 1,
			method:            "eth_getTransactionCount",
		}

		winner := &slotResult{
			Result: resp,
		}

		// The eth_sendRawTransaction short-circuit rule should NOT match
		shortCircuitRule := shortCircuitRules[0]
		shouldShortCircuit := shortCircuitRule.Condition(winner, analysis)
		assert.False(t, shouldShortCircuit, "should not short-circuit for non-sendRawTransaction methods")
	})

	t.Run("does not short-circuit when only errors present", func(t *testing.T) {
		analysis := &consensusAnalysis{
			config: &config{
				maxParticipants:    3,
				agreementThreshold: 2,
			},
			groups: map[string]*responseGroup{
				"error_hash": {
					Hash:                "error_hash",
					Count:               1,
					ResponseType:        ResponseTypeInfrastructureError,
					RepresentativeError: testError,
				},
			},
			totalParticipants: 1,
			validParticipants: 0,
			method:            "eth_sendRawTransaction",
		}

		winner := &slotResult{
			Error: testError,
		}

		shortCircuitRule := shortCircuitRules[0]
		shouldShortCircuit := shortCircuitRule.Condition(winner, analysis)
		assert.False(t, shouldShortCircuit, "should not short-circuit when only errors present")
	})

	t.Run("short-circuits even with mixed responses (valid + errors)", func(t *testing.T) {
		txHash := "0xabcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"
		jrpc, err := common.NewJsonRpcResponse(1, txHash, nil)
		require.NoError(t, err)

		resp := common.NewNormalizedResponse()
		resp.WithJsonRpcResponse(jrpc)

		analysis := &consensusAnalysis{
			config: &config{
				maxParticipants:    3,
				agreementThreshold: 2,
			},
			groups: map[string]*responseGroup{
				"hash1": {
					Hash:          "hash1",
					Count:         1,
					ResponseType:  ResponseTypeNonEmpty,
					LargestResult: resp,
				},
				"error_hash": {
					Hash:                "error_hash",
					Count:               1,
					ResponseType:        ResponseTypeConsensusError,
					RepresentativeError: testError,
				},
			},
			totalParticipants: 2,
			validParticipants: 2,
			method:            "eth_sendRawTransaction",
		}

		winner := &slotResult{
			Result: resp,
		}

		shortCircuitRule := shortCircuitRules[0]
		shouldShortCircuit := shortCircuitRule.Condition(winner, analysis)
		assert.True(t, shouldShortCircuit, "should short-circuit when there's at least one valid tx hash")
	})
}

// TestSendRawTransaction_RulePriority tests that the eth_sendRawTransaction
// rule takes precedence over other consensus rules.
func TestSendRawTransaction_RulePriority(t *testing.T) {
	t.Run("eth_sendRawTransaction rule is evaluated first", func(t *testing.T) {
		// Verify the eth_sendRawTransaction consensus rule is first
		assert.Contains(t, consensusRules[0].Description, "tx broadcast",
			"eth_sendRawTransaction consensus rule should be first in the rules list")

		// Verify the eth_sendRawTransaction short-circuit rule is first
		assert.Contains(t, shortCircuitRules[0].Description, "tx broadcast",
			"eth_sendRawTransaction short-circuit rule should be first in the rules list")
	})

	t.Run("returns tx hash even when error consensus would normally win", func(t *testing.T) {
		// Scenario: 2 upstreams return error, 1 returns valid tx hash
		// Normal consensus would pick the error (2 vs 1)
		// But eth_sendRawTransaction should return the valid tx hash

		txHash := "0x1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"
		jrpc, err := common.NewJsonRpcResponse(1, txHash, nil)
		require.NoError(t, err)

		resp := common.NewNormalizedResponse()
		resp.WithJsonRpcResponse(jrpc)

		analysis := &consensusAnalysis{
			config: &config{
				maxParticipants:    3,
				agreementThreshold: 2,
			},
			groups: map[string]*responseGroup{
				"tx_hash": {
					Hash:          "tx_hash",
					Count:         1, // Minority
					ResponseType:  ResponseTypeNonEmpty,
					LargestResult: resp,
					Results: []*execResult{
						{Result: resp},
					},
				},
				"error_hash": {
					Hash:                "error_hash",
					Count:               2, // Majority (meets threshold)
					ResponseType:        ResponseTypeConsensusError,
					RepresentativeError: testError,
					Results: []*execResult{
						{Err: testError},
						{Err: testError},
					},
				},
			},
			totalParticipants: 3,
			validParticipants: 3,
			method:            "eth_sendRawTransaction",
		}

		// The eth_sendRawTransaction rule should match first
		assert.True(t, consensusRules[0].Condition(analysis),
			"eth_sendRawTransaction rule should match")

		// And return the tx hash, not the error
		result := consensusRules[0].Action(analysis)
		require.NotNil(t, result)
		assert.Nil(t, result.Error, "should not return error")
		assert.NotNil(t, result.Result, "should return the tx hash response")
	})
}

// TestSendRawTransaction_EmptyResponse tests edge cases with empty responses.
func TestSendRawTransaction_EmptyResponse(t *testing.T) {
	t.Run("does not match for empty responses", func(t *testing.T) {
		// Empty response (e.g., null result)
		jrpc, err := common.NewJsonRpcResponse(1, nil, nil)
		require.NoError(t, err)

		resp := common.NewNormalizedResponse()
		resp.WithJsonRpcResponse(jrpc)

		analysis := &consensusAnalysis{
			config: &config{
				maxParticipants:    3,
				agreementThreshold: 2,
			},
			groups: map[string]*responseGroup{
				"empty_hash": {
					Hash:          "empty_hash",
					Count:         1,
					ResponseType:  ResponseTypeEmpty, // Empty, not non-empty
					LargestResult: resp,
				},
			},
			totalParticipants: 1,
			validParticipants: 1,
			method:            "eth_sendRawTransaction",
		}

		ruleMatched := consensusRules[0].Condition(analysis)
		assert.False(t, ruleMatched, "eth_sendRawTransaction rule should not match for empty responses")
	})
}

// TestSendRawTransaction_Integration tests the complete flow from analysis to result.
func TestSendRawTransaction_Integration(t *testing.T) {
	t.Run("complete flow: single success among multiple participants", func(t *testing.T) {
		// Setup: 3 participants, only 1 returns success
		txHash := "0xdeadbeef1234567890abcdef1234567890abcdef1234567890abcdef12345678"
		jrpc, err := common.NewJsonRpcResponse(1, txHash, nil)
		require.NoError(t, err)

		successResp := common.NewNormalizedResponse()
		successResp.WithJsonRpcResponse(jrpc)

		analysis := &consensusAnalysis{
			config: &config{
				maxParticipants:    3,
				agreementThreshold: 2,
			},
			groups: map[string]*responseGroup{
				"success": {
					Hash:          "success_hash",
					Count:         1,
					ResponseType:  ResponseTypeNonEmpty,
					LargestResult: successResp,
					Results: []*execResult{
						{Result: successResp},
					},
				},
				"infra_error": {
					Hash:                "infra_error_hash",
					Count:               2,
					ResponseType:        ResponseTypeInfrastructureError,
					RepresentativeError: testError,
				},
			},
			totalParticipants: 3,
			validParticipants: 1, // Only 1 valid (non-infra-error)
			method:            "eth_sendRawTransaction",
		}

		// Run through rules to find match
		var result *slotResult
		for _, rule := range consensusRules {
			if rule.Condition(analysis) {
				result = rule.Action(analysis)
				break
			}
		}

		require.NotNil(t, result, "should find a matching rule")
		require.Nil(t, result.Error, "should succeed")
		require.NotNil(t, result.Result, "should have result")

		jrr, err := result.Result.JsonRpcResponse()
		require.NoError(t, err)
		assert.Contains(t, jrr.GetResultString(), txHash)
	})
}

// TestSendRawTransaction_FireAndForget tests the fire-and-forget configuration
// for eth_sendRawTransaction consensus policy.
func TestSendRawTransaction_FireAndForget(t *testing.T) {
	// Create a test logger
	logger := zerolog.New(zerolog.NewTestWriter(t)).With().Timestamp().Logger()

	t.Run("policy builder sets fireAndForget correctly", func(t *testing.T) {
		// Build policy with fireAndForget enabled
		policy := NewConsensusPolicyBuilder().
			WithLogger(&logger).
			WithMaxParticipants(5).
			WithAgreementThreshold(1).
			WithFireAndForget(true).
			Build()

		// Verify the policy was built with fireAndForget
		cp := policy.policy
		require.NotNil(t, cp, "should have a consensusPolicy")
		assert.True(t, cp.config.fireAndForget, "fireAndForget should be enabled")
	})

	t.Run("policy builder defaults fireAndForget to false", func(t *testing.T) {
		// Build policy without explicitly setting fireAndForget
		policy := NewConsensusPolicyBuilder().
			WithLogger(&logger).
			WithMaxParticipants(3).
			WithAgreementThreshold(2).
			Build()

		cp := policy.policy
		require.NotNil(t, cp, "should have a consensusPolicy")
		assert.False(t, cp.config.fireAndForget, "fireAndForget should default to false")
	})

	t.Run("config struct stores fireAndForget value", func(t *testing.T) {
		b := newBuilder()

		// Default should be false
		assert.False(t, b.cfg.fireAndForget)

		// Set to true via builder method
		b.WithFireAndForget(true)
		assert.True(t, b.cfg.fireAndForget)

		// Set back to false
		b.WithFireAndForget(false)
		assert.False(t, b.cfg.fireAndForget)
	})

	t.Run("recommended config for eth_sendRawTransaction", func(t *testing.T) {
		// This test documents the recommended configuration for eth_sendRawTransaction
		// with fire-and-forget mode to broadcast to all nodes
		policy := NewConsensusPolicyBuilder().
			WithLogger(&logger).
			WithMaxParticipants(5).    // Broadcast to many nodes
			WithAgreementThreshold(1). // Return on first success
			WithFireAndForget(true).   // Let remaining requests complete in background
			Build()

		cp := policy.policy

		// Verify all settings for eth_sendRawTransaction best practice
		assert.Equal(t, 5, cp.config.maxParticipants,
			"should broadcast to multiple nodes for wider propagation")
		assert.Equal(t, 1, cp.config.agreementThreshold,
			"should return immediately on first success")
		assert.True(t, cp.config.fireAndForget,
			"should let background requests complete for maximum broadcast")
	})
}

// TestSendRawTransaction_FireAndForget_BehaviorDocs documents the expected behavior
// of fire-and-forget mode vs normal mode when short-circuiting.
func TestSendRawTransaction_FireAndForget_BehaviorDocs(t *testing.T) {
	t.Run("fire-and-forget mode behavior documentation", func(t *testing.T) {
		// This test documents the expected behavior, not the actual implementation
		// The actual cancellation behavior is tested via integration tests

		// When fireAndForget=true and short-circuit occurs:
		// 1. Response is returned immediately to the client
		// 2. Remaining in-flight HTTP requests are NOT cancelled
		// 3. Background goroutine drains remaining responses
		// 4. All upstreams eventually receive the transaction

		cfg := &config{
			maxParticipants:    5,
			agreementThreshold: 1,
			fireAndForget:      true,
		}

		assert.True(t, cfg.fireAndForget,
			"fire-and-forget mode: remaining requests continue in background after short-circuit")
	})

	t.Run("normal mode behavior documentation", func(t *testing.T) {
		// When fireAndForget=false (default) and short-circuit occurs:
		// 1. Response is returned immediately to the client
		// 2. cancelRemaining() is called to cancel context
		// 3. All outstanding attempt executions are explicitly cancelled
		// 4. Background goroutine drains and releases remaining responses

		cfg := &config{
			maxParticipants:    3,
			agreementThreshold: 2,
			fireAndForget:      false,
		}

		assert.False(t, cfg.fireAndForget,
			"normal mode: remaining requests are cancelled after short-circuit to save resources")
	})
}

// TestSendRawTransaction_RejectsMalformedAckBeforeValidHash verifies that a
// malformed broadcast result such as "0x" or "0x0" does NOT trigger the
// sendrawtx_first_success shortcut, and once a real 32-byte tx hash arrives
// the valid hash wins rather than the malformed value.
func TestSendRawTransaction_RejectsMalformedAckBeforeValidHash(t *testing.T) {
	ctx := context.Background()
	cfg := &config{
		maxParticipants:    3,
		agreementThreshold: 2,
		preferNonEmpty:     true,
		disputeBehavior:    common.ConsensusDisputeBehaviorReturnError,
	}
	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["0xdead"]}`))
	u1 := common.NewFakeUpstream("rpc-1")
	u2 := common.NewFakeUpstream("rpc-2")
	u3 := common.NewFakeUpstream("rpc-3")

	mkResp := func(u common.Upstream, raw string, idx int) *execResult {
		jrr := common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(raw), nil)
		resp := common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(jrr)
		resp.SetUpstream(u)
		return &execResult{Result: resp, Index: idx}
	}

	// Step 1: malformed "0x" arrives first with 1 participant still outstanding -> must NOT short-circuit.
	lg := zerolog.Nop()
	exec := &executor{consensusPolicy: &consensusPolicy{logger: &lg, config: cfg}}
	partial := analyze(cfg, []*execResult{
		mkResp(u1, `"0x"`, 0),
		mkResp(u2, `"0x0"`, 1),
	})
	partial.method = "eth_sendRawTransaction"
	if reason, ok := exec.shouldShortCircuit(nil, partial); ok {
		t.Fatalf("malformed broadcast acks \"0x\"/\"0x0\" must not short-circuit, got reason=%q", reason)
	}

	// Step 2: real 32-byte tx hash arrives from u3 -> short-circuits immediately and wins.
	validHash := `"0xabcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"`
	complete := analyze(cfg, []*execResult{
		mkResp(u1, `"0x"`, 0),
		mkResp(u2, `"0x0"`, 1),
		mkResp(u3, validHash, 2),
	})
	complete.method = "eth_sendRawTransaction"
	reason, ok := exec.shouldShortCircuit(nil, complete)
	assert.True(t, ok)
	assert.Equal(t, "sendrawtx_first_success", reason)

	winner := winnerOf(cfg, complete)
	require.NotNil(t, winner)
	require.NoError(t, winner.Error)
	require.NotNil(t, winner.Result)
	jrr, err := winner.Result.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Equal(t, validHash, string(jrr.GetResultBytes()))
}

// TestSvmSendTransaction_RejectsShortBase58AckBefore64ByteSignature verifies
// that a base58 string decoding to fewer than 64 bytes does NOT short-circuit
// Solana sendTransaction consensus, and a real 64-byte base58 signature wins.
func TestSvmSendTransaction_RejectsShortBase58AckBefore64ByteSignature(t *testing.T) {
	ctx := context.Background()
	cfg := &config{
		maxParticipants:    3,
		agreementThreshold: 2,
		preferNonEmpty:     true,
		disputeBehavior:    common.ConsensusDisputeBehaviorReturnError,
	}
	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"sendTransaction","params":["base64tx"]}`))
	u1 := common.NewFakeUpstream("sol-1")
	u2 := common.NewFakeUpstream("sol-2")

	mkResp := func(u common.Upstream, raw string, idx int) *execResult {
		jrr := common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(raw), nil)
		resp := common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(jrr)
		resp.SetUpstream(u)
		return &execResult{Result: resp, Index: idx}
	}

	// Short valid-alphabet base58 (40 chars ~= 29 bytes, NOT a 64-byte signature).
	shortBase58 := `"5VERv8NMvzbJMEkV8xnrLkEaWRtSz9CosKDYjCJj"`
	lg := zerolog.Nop()
	exec := &executor{consensusPolicy: &consensusPolicy{logger: &lg, config: cfg}}
	partial := analyze(cfg, []*execResult{mkResp(u1, shortBase58, 0)})
	partial.method = "sendTransaction"
	if reason, ok := exec.shouldShortCircuit(nil, partial); ok {
		t.Fatalf("short base58 (<64 bytes) must not short-circuit sendTransaction, got reason=%q", reason)
	}

	validSig := `"5VERv8NMvzbJMEkV8xnrLkEaWRtSz9CosKDYjCJjBRnbJLgp8uirBgmQpjKhoR4tjF3ZpRzrFmBV6UjKdiSZkQUW"`
	complete := analyze(cfg, []*execResult{
		mkResp(u1, shortBase58, 0),
		mkResp(u2, validSig, 1),
	})
	complete.method = "sendTransaction"
	reason, ok := exec.shouldShortCircuit(nil, complete)
	assert.True(t, ok)
	assert.Equal(t, "sendrawtx_first_success", reason)

	winner := winnerOf(cfg, complete)
	require.NotNil(t, winner)
	require.NoError(t, winner.Error)
	require.NotNil(t, winner.Result)
	jrr, err := winner.Result.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Equal(t, validSig, string(jrr.GetResultBytes()))
}

// TestSendRawTransaction_OversizedLeadingZeroHashDoesNotPoisonValidHashGroup
// verifies that a malformed 65-hex-digit hash with an extra leading zero (which
// would collide with the valid 64-digit hash under canonicalHexString quantity
// normalization) is excluded before canonical hashing, never poisons the valid
// hash's group or wins consensus, and lets the real 64-digit hash win immediately.
func TestSendRawTransaction_OversizedLeadingZeroHashDoesNotPoisonValidHashGroup(t *testing.T) {
	ctx := context.Background()
	cfg := &config{
		maxParticipants:    3,
		agreementThreshold: 2,
		preferNonEmpty:     true,
		disputeBehavior:    common.ConsensusDisputeBehaviorReturnError,
	}
	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["0xdead"]}`))
	u1 := common.NewFakeUpstream("rpc-1")
	u2 := common.NewFakeUpstream("rpc-2")
	u3 := common.NewFakeUpstream("rpc-3")

	mkResp := func(u common.Upstream, raw string, idx int) *execResult {
		jrr := common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(raw), nil)
		resp := common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(jrr)
		resp.SetUpstream(u)
		return &execResult{Result: resp, Index: idx}
	}

	// 65 hex digits (extra leading zero) vs valid 64 hex digits: both would
	// normalize to the same canonical hex quantity if hashed into valid groups.
	oversizedHash := `"0x0abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"`
	validHash := `"0xabcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"`

	lg := zerolog.Nop()
	exec := &executor{consensusPolicy: &consensusPolicy{logger: &lg, config: cfg}}

	// Case 1: malformed 65-digit hash arrives first, valid 64-digit hash arrives second.
	analysis := analyze(cfg, []*execResult{
		mkResp(u1, oversizedHash, 0),
		mkResp(u2, validHash, 1),
	})
	analysis.method = "eth_sendRawTransaction"

	reason, ok := exec.shouldShortCircuit(nil, analysis)
	assert.True(t, ok, "valid 64-digit hash must still short-circuit even after colliding oversized hash arrived first")
	assert.Equal(t, "sendrawtx_first_success", reason)

	winner := winnerOf(cfg, analysis)
	require.NotNil(t, winner)
	require.NoError(t, winner.Error)
	require.NotNil(t, winner.Result)
	jrr, err := winner.Result.JsonRpcResponse(ctx)
	require.NoError(t, err)
	assert.Equal(t, validHash, string(jrr.GetResultBytes()),
		"winner must be the valid 64-digit hash, never the colliding 65-digit malformed hash")

	// Case 2: two malformed 65-digit hashes without any valid hash must NEVER
	// form a consensus-valid group or return the oversized hash.
	allMalformed := analyze(cfg, []*execResult{
		mkResp(u1, oversizedHash, 0),
		mkResp(u2, oversizedHash, 1),
		mkResp(u3, `"0x0"`, 2),
	})
	allMalformed.method = "eth_sendRawTransaction"
	assert.Equal(t, 0, allMalformed.validParticipants)
	malformedWinner := winnerOf(cfg, allMalformed)
	require.NotNil(t, malformedWinner)
	require.Error(t, malformedWinner.Error, "malformed broadcast acks must not satisfy consensus threshold")
}

// TestTxBroadcast_DoesNotShortCircuitOnClientErrorWhilePeersRemain verifies
// that fast client-side rejections (e.g. Solana -32002 lagging blockhash or
// EVM bad-nonce/underpriced) never short-circuit a tx broadcast to an error
// while other participants are still in flight, since any single valid
// signature/hash overrides any number of errors (consensusRules[0]).
func TestTxBroadcast_DoesNotShortCircuitOnClientErrorWhilePeersRemain(t *testing.T) {
	u1 := common.NewFakeUpstream("rpc-1")
	u2 := common.NewFakeUpstream("rpc-2")
	u3 := common.NewFakeUpstream("rpc-3")

	cfg := &config{
		maxParticipants:         3,
		agreementThreshold:      1,
		disputeBehavior:         common.ConsensusDisputeBehaviorReturnError,
		lowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult,
		fireAndForget:           true,
	}

	lg := zerolog.Nop()
	exec := &executor{consensusPolicy: &consensusPolicy{logger: &lg, config: cfg}}

	clientErr := common.NewErrEndpointClientSideException(
		common.NewErrJsonRpcExceptionInternal(-32002, common.JsonRpcErrorNumber(-32002), "Blockhash not found", nil, nil),
	).WithRetryableTowardNetwork(false)

	for _, method := range []string{"sendTransaction", "sendRawTransaction", "eth_sendRawTransaction"} {
		t.Run(method+"_waits_while_slot_in_flight", func(t *testing.T) {
			// 2 of 3 slots failed fast with the same ClientSideException;
			// 1 slot is still in flight (best.Count=2 > remaining=1).
			partial := analyze(cfg, []*execResult{
				{Err: clientErr, Upstream: u1, Index: 0},
				{Err: clientErr, Upstream: u2, Index: 1},
			})
			partial.method = method
			assert.True(t, partial.hasRemaining())

			reason, ok := exec.shouldShortCircuit(nil, partial)
			assert.False(t, ok, "tx broadcast must not short-circuit to error while a participant is still in flight (got reason=%q)", reason)
		})

		t.Run(method+"_returns_error_once_all_slots_finish", func(t *testing.T) {
			complete := analyze(cfg, []*execResult{
				{Err: clientErr, Upstream: u1, Index: 0},
				{Err: clientErr, Upstream: u2, Index: 1},
				{Err: clientErr, Upstream: u3, Index: 2},
			})
			complete.method = method
			assert.False(t, complete.hasRemaining())

			w := winnerOf(cfg, complete)
			require.NotNil(t, w)
			require.Error(t, w.Error)
			assert.True(t, common.HasErrorCode(w.Error, common.ErrCodeEndpointClientSideException))
		})
	}
}
