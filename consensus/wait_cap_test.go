package consensus

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWaitCap_MaxWaitOnResult_BoundsTailLatency verifies that once one
// non-empty response arrives, the analyzer resolves within maxWaitOnResult
// even if a sibling participant is still running.
func TestWaitCap_MaxWaitOnResult_BoundsTailLatency(t *testing.T) {
	logger := zerolog.New(zerolog.NewTestWriter(t))

	pol := newBuilder().
		WithLogger(&logger).
		WithMaxParticipants(3).
		WithAgreementThreshold(3). // require 3 to disable short-circuit
		WithLowParticipantsBehavior(common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult).
		WithMaxWaitOnResult(common.NewStaticDuration(100 * time.Millisecond)).
		Build()

	req := newTestRequest()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var slot atomic.Int32
	start := time.Now()
	resp, err := pol.Run(ctx, req, func(_ context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
		idx := slot.Add(1)
		switch idx {
		case 1:
			// fast non-empty response — arms maxWaitOnResult deadline
			return validResponseWithValue("0xfast"), nil
		case 2:
			// medium speed (well within cap) — also non-empty
			time.Sleep(20 * time.Millisecond)
			return validResponseWithValue("0xfast"), nil
		default:
			// slow straggler — exceeds the cap, should be cancelled
			time.Sleep(2 * time.Second)
			return validResponseWithValue("0xslow"), nil
		}
	})
	elapsed := time.Since(start)

	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Less(t, elapsed, 800*time.Millisecond,
		"wait cap must bound elapsed time well below the straggler's 2s")
}

// TestWaitCap_KeepsReplyThatWaitedDuringAnalysis: the first reply takes longer
// to parse than the cap, as a large Solana block does, and the second reply
// arrives during that parse. The cap must not drop the second reply. Before
// the fix, select picked the cap or the waiting reply at random, so the test
// runs many rounds.
func TestWaitCap_KeepsReplyThatWaitedDuringAnalysis(t *testing.T) {
	logger := zerolog.New(zerolog.NewTestWriter(t))

	pol := newBuilder().
		WithLogger(&logger).
		WithMaxParticipants(2).
		WithAgreementThreshold(2).
		WithLowParticipantsBehavior(common.ConsensusLowParticipantsBehaviorReturnError).
		WithMaxWaitOnResult(common.NewStaticDuration(5 * time.Millisecond)).
		Build()

	for round := 0; round < 12; round++ {
		var slot atomic.Int32
		_, err := pol.Run(context.Background(), newTestRequest(), func(_ context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
			if slot.Add(1) == 2 {
				time.Sleep(5 * time.Millisecond)
				return validResponseWithValue("0x1"), nil
			}
			// The analyzer parses this body lazily; it arrives after 60 ms.
			body, w := io.Pipe()
			go func() {
				time.Sleep(60 * time.Millisecond)
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":["0x1"]}`))
				_ = w.Close()
			}()
			return common.NewNormalizedResponse().WithBody(body), nil
		})
		require.NoError(t, err, "round %d: the cap dropped a reply that arrived before it", round)
	}
}

// TestWaitCap_LoneEmptyWaitsForAVoteThatChecksIt: a 2-of-3 eth_getLogs round
// whose only vote at the empty cap is one `[]`, as from a vendor whose log
// index trails its head, waits past the cap for a vote that can check it.
// A transient missing-data answer (`header not found`) is no such vote,
// before the cap or after it: its node lacks the block. Nor do two of them
// that agree end the round, before the cap or after it, though they meet
// the threshold: the votes still in flight decide. Once a vote ends the
// hold, the round takes every reply already delivered before it seals, so
// a matching reply queued while the analyzer parsed the first still agrees.
func TestWaitCap_LoneEmptyWaitsForAVoteThatChecksIt(t *testing.T) {
	const emptyCap = 10 * time.Millisecond
	headerNotFound := func() error {
		return common.NewErrEndpointMissingData(
			common.NewErrJsonRpcExceptionInternal(-32000, common.JsonRpcErrorMissingData, "header not found", nil, nil),
			nil,
		)
	}
	logs := func() *common.NormalizedResponse { return validResponseWithValue("0xaa") }
	// slowParse is logs whose body the analyzer reads for parse; the
	// next reply arrives meanwhile.
	slowParse := func(parse time.Duration) *common.NormalizedResponse {
		body, w := io.Pipe()
		go func() {
			time.Sleep(parse)
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":["0xaa"]}`))
			_ = w.Close()
		}()
		return common.NewNormalizedResponse().WithBody(body)
	}
	type slot struct {
		after time.Duration
		reply func() (*common.NormalizedResponse, error)
	}
	empty := slot{0, func() (*common.NormalizedResponse, error) { return emptyLogsResponse(), nil }}
	missing := func(after time.Duration) slot {
		return slot{after, func() (*common.NormalizedResponse, error) { return nil, headerNotFound() }}
	}
	matching := func(after time.Duration) slot {
		return slot{after, func() (*common.NormalizedResponse, error) { return logs(), nil }}
	}
	// slowMatching is the first vote that checks the empty: its logs parse
	// while the other matching votes arrive, so the round seals with all.
	slowMatching := slot{8 * emptyCap, func() (*common.NormalizedResponse, error) { return slowParse(3 * emptyCap), nil }}
	cases := []struct {
		name    string
		dispute common.ConsensusDisputeBehavior
		low     common.ConsensusLowParticipantsBehavior
		slots   []slot
	}{
		{"missing data before the cap", common.ConsensusDisputeBehaviorAcceptMostCommonValidResult, common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult,
			[]slot{empty, missing(0), matching(8 * emptyCap)}},
		{"missing data after the cap", common.ConsensusDisputeBehaviorAcceptMostCommonValidResult, common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult,
			[]slot{empty, missing(3 * emptyCap), matching(8 * emptyCap)}},
		{"agreed missing data before the cap", common.ConsensusDisputeBehaviorReturnError, common.ConsensusLowParticipantsBehaviorReturnError,
			[]slot{empty, missing(emptyCap / 2), missing(emptyCap / 2), slowMatching, matching(9 * emptyCap), matching(9 * emptyCap)}},
		{"agreed missing data after the cap", common.ConsensusDisputeBehaviorReturnError, common.ConsensusLowParticipantsBehaviorReturnError,
			[]slot{empty, missing(3 * emptyCap), missing(3 * emptyCap), slowMatching, matching(9 * emptyCap), matching(9 * emptyCap)}},
		{"replies queued while the analyzer parses", common.ConsensusDisputeBehaviorReturnError, common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult, []slot{
			empty,
			{3 * emptyCap, func() (*common.NormalizedResponse, error) { return slowParse(6 * emptyCap), nil }},
			matching(5 * emptyCap),
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logger := zerolog.New(zerolog.NewTestWriter(t))
			pol := newBuilder().
				WithLogger(&logger).
				WithMaxParticipants(len(tc.slots)).
				WithAgreementThreshold(2).
				WithDisputeBehavior(tc.dispute).
				WithPreferNonEmpty(true).
				WithLowParticipantsBehavior(tc.low).
				WithMaxWaitOnEmpty(common.NewStaticDuration(emptyCap)).
				Build()

			var n atomic.Int32
			resp, err := pol.Run(context.Background(), newTestRequest(), func(_ context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
				s := tc.slots[n.Add(1)-1]
				time.Sleep(s.after)
				return s.reply()
			})
			require.NoError(t, err)
			jrr, err := resp.JsonRpcResponse()
			require.NoError(t, err)
			assert.Equal(t, `["0xaa"]`, jrr.GetResultString(), "the logs the empty answer missed are served")
		})
	}
}

// TestWaitCap_MaxWaitOnEmpty_TighterFloor verifies that when ONLY empty
// responses have arrived, the (typically larger) maxWaitOnEmpty cap
// applies — bounded even if no real answer is ever produced.
func TestWaitCap_MaxWaitOnEmpty_TighterFloor(t *testing.T) {
	logger := zerolog.New(zerolog.NewTestWriter(t))

	pol := newBuilder().
		WithLogger(&logger).
		WithMaxParticipants(3).
		WithAgreementThreshold(3).
		WithLowParticipantsBehavior(common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult).
		WithMaxWaitOnEmpty(common.NewStaticDuration(150 * time.Millisecond)).
		Build()

	req := newTestRequest()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var slot atomic.Int32
	start := time.Now()
	_, _ = pol.Run(ctx, req, func(_ context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
		idx := slot.Add(1)
		switch idx {
		case 1:
			// first response is empty — arms maxWaitOnEmpty
			return validResponseWithValue(""), nil
		case 2:
			time.Sleep(20 * time.Millisecond)
			return validResponseWithValue(""), nil
		default:
			// straggler way over the cap
			time.Sleep(2 * time.Second)
			return validResponseWithValue("0xslow"), nil
		}
	})
	elapsed := time.Since(start)

	assert.Less(t, elapsed, 800*time.Millisecond,
		"maxWaitOnEmpty must bound elapsed time well below the straggler's 2s")
}

// TestWaitCap_NoCap_WaitsForEveryone confirms the default behavior is
// unchanged: zero caps = wait for every participant.
func TestWaitCap_NoCap_WaitsForEveryone(t *testing.T) {
	logger := zerolog.New(zerolog.NewTestWriter(t))

	pol := newBuilder().
		WithLogger(&logger).
		WithMaxParticipants(2).
		WithAgreementThreshold(2).
		WithLowParticipantsBehavior(common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult).
		Build()

	req := newTestRequest()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var slot atomic.Int32
	start := time.Now()
	_, _ = pol.Run(ctx, req, func(_ context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
		idx := slot.Add(1)
		if idx == 1 {
			return validResponseWithValue("0x1"), nil
		}
		time.Sleep(250 * time.Millisecond)
		return validResponseWithValue("0x1"), nil
	})
	elapsed := time.Since(start)

	assert.GreaterOrEqual(t, elapsed, 250*time.Millisecond,
		"with no wait cap, consensus must wait for the slower participant")
}

// skippedParticipantErr builds the error a participant slot produces when its
// drawn upstream statically skips the method (e.g. ignoreMethods).
func skippedParticipantErr(method, upstreamId string) error {
	return common.NewErrUpstreamRequestSkipped(
		common.NewErrUpstreamMethodIgnored(method, upstreamId), upstreamId)
}

// TestWaitCap_NotArmedBySkippedParticipants verifies that participants which
// never reached an upstream (config-static skips, exhausted cursors whose
// recorded errors are all skips) do NOT arm the wait caps: the round must
// keep waiting for the only real participant even though it is far slower
// than both caps.
func TestWaitCap_NotArmedBySkippedParticipants(t *testing.T) {
	logger := zerolog.New(zerolog.NewTestWriter(t))

	pol := newBuilder().
		WithLogger(&logger).
		WithMaxParticipants(3).
		WithAgreementThreshold(3). // disable short-circuit; the collection loop must decide
		WithLowParticipantsBehavior(common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult).
		WithMaxWaitOnEmpty(common.NewStaticDuration(30 * time.Millisecond)).
		WithMaxWaitOnResult(common.NewStaticDuration(30 * time.Millisecond)).
		Build()

	req := newTestRequest()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var slot atomic.Int32
	start := time.Now()
	resp, err := pol.Run(ctx, req, func(_ context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
		idx := slot.Add(1)
		switch idx {
		case 1:
			// Config-static skip — produced locally in microseconds.
			return nil, skippedParticipantErr("eth_getLogs", "archive-1")
		case 2:
			// A slot that exhausted the shared cursor after burning its
			// retries on skipped upstreams — also produced in microseconds.
			return nil, common.NewErrFailsafeRetryExceeded(common.ScopeNetwork,
				common.NewErrUpstreamsExhaustedWithCause(errors.Join(
					skippedParticipantErr("eth_getLogs", "archive-1"),
					skippedParticipantErr("eth_getLogs", "archive-2"),
				)), nil)
		default:
			// The only real participant — far beyond both caps.
			time.Sleep(150 * time.Millisecond)
			return validResponseWithValue("0xreal"), nil
		}
	})
	elapsed := time.Since(start)

	require.NoError(t, err,
		"instant skips must not resolve the round with only infrastructure errors")
	require.NotNil(t, resp)
	assert.GreaterOrEqual(t, elapsed, 150*time.Millisecond,
		"round must wait for the real participant; skips must not start the countdown")
}

// TestWaitCap_AllParticipantsSkipped_ResolvesImmediately verifies that when
// every participant skips, the round still terminates promptly: the loop
// collects all (instant) responses and resolves without ever needing a cap.
func TestWaitCap_AllParticipantsSkipped_ResolvesImmediately(t *testing.T) {
	logger := zerolog.New(zerolog.NewTestWriter(t))

	pol := newBuilder().
		WithLogger(&logger).
		WithMaxParticipants(3).
		WithAgreementThreshold(1).
		// Deliberately long caps: termination must come from collecting all
		// responses, not from any timer.
		WithMaxWaitOnEmpty(common.NewStaticDuration(10 * time.Second)).
		WithMaxWaitOnResult(common.NewStaticDuration(10 * time.Second)).
		Build()

	req := newTestRequest()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var slot atomic.Int32
	start := time.Now()
	_, err := pol.Run(ctx, req, func(_ context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
		idx := slot.Add(1)
		return nil, skippedParticipantErr("eth_getLogs", "archive-"+string(rune('0'+idx)))
	})
	elapsed := time.Since(start)

	require.Error(t, err, "an all-skips round has no result to return")
	assert.Less(t, elapsed, 2*time.Second,
		"all-skips round must resolve as soon as every participant has responded")
}

// TestWaitCap_ArmedByRealAttemptFailures pins the intended cap semantics:
// a genuine attempt failure (connection reset, 5xx, timeout) proves the round
// is live and MUST still arm maxWaitOnEmpty, bounding a slow straggler.
func TestWaitCap_ArmedByRealAttemptFailures(t *testing.T) {
	logger := zerolog.New(zerolog.NewTestWriter(t))

	pol := newBuilder().
		WithLogger(&logger).
		WithMaxParticipants(2).
		WithAgreementThreshold(2).
		WithLowParticipantsBehavior(common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult).
		WithMaxWaitOnEmpty(common.NewStaticDuration(50 * time.Millisecond)).
		Build()

	req := newTestRequest()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var slot atomic.Int32
	start := time.Now()
	_, _ = pol.Run(ctx, req, func(_ context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
		idx := slot.Add(1)
		if idx == 1 {
			// Real attempt failure: a plain transport error, not a skip.
			return nil, errors.New("connection reset by peer")
		}
		time.Sleep(2 * time.Second)
		return validResponseWithValue("0xslow"), nil
	})
	elapsed := time.Since(start)

	assert.Less(t, elapsed, 800*time.Millisecond,
		"a real attempt failure must arm maxWaitOnEmpty and bound the straggler")
}

// TestIsNoAttemptError pins the classification used by considerWaitCap.
func TestIsNoAttemptError(t *testing.T) {
	req := newTestRequest()
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"method ignored", common.NewErrUpstreamMethodIgnored("eth_call", "u1"), true},
		{"request skipped wrapping method ignored", skippedParticipantErr("eth_call", "u1"), true},
		{"shadow upstream", common.NewErrUpstreamShadowing("u1"), true},
		{"syncing upstream", common.NewErrUpstreamSyncing("u1"), true},
		{"use-upstream directive mismatch", common.NewErrUpstreamNotAllowed("u9*", "u1"), true},
		{"no upstreams left to select", common.NewErrNoUpstreamsLeftToSelect(req, "all consumed"), true},
		{"exhausted with no recorded errors", common.NewErrUpstreamsExhaustedWithCause(nil), true},
		{"exhausted joining only skips", common.NewErrUpstreamsExhaustedWithCause(errors.Join(
			skippedParticipantErr("eth_call", "u1"),
			skippedParticipantErr("eth_call", "u2"),
		)), true},
		{"exhausted joining a skip and a real failure", common.NewErrUpstreamsExhaustedWithCause(errors.Join(
			skippedParticipantErr("eth_call", "u1"),
			errors.New("connection reset by peer"),
		)), false},
		{"retry-exceeded wrapping exhausted skips", common.NewErrFailsafeRetryExceeded(common.ScopeNetwork,
			common.NewErrUpstreamsExhaustedWithCause(errors.Join(
				skippedParticipantErr("eth_call", "u1"),
			)), nil), true},
		{"retry-exceeded wrapping a real failure", common.NewErrFailsafeRetryExceeded(common.ScopeNetwork,
			errors.New("boom"), nil), false},
		{"plain error", errors.New("boom"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isNoAttemptError(tc.err))
		})
	}

	t.Run("successful result is an attempt", func(t *testing.T) {
		assert.False(t, isNoAttemptResult(&execResult{Result: validResponseWithValue("0x1")}))
	})
	t.Run("nil result is not an attempt", func(t *testing.T) {
		assert.True(t, isNoAttemptResult(nil))
	})
}

// TestWaitCap_DoesNotSealWaivers pins fail-closed waivers on wait-cap: cancel
// alone is not a round-completion barrier (calls may ignore ctx), so a
// MissingData waiver must not fire on the partial bag.
func TestWaitCap_DoesNotSealWaivers(t *testing.T) {
	logger := zerolog.New(zerolog.NewTestWriter(t))
	internal := common.NewFakeUpstream("internal-1", common.WithTags("type:internal"))
	ext1 := common.NewFakeUpstream("external-1", common.WithTags("type:external"))
	ext2 := common.NewFakeUpstream("external-2", common.WithTags("type:external"))

	pol := newBuilder().
		WithLogger(&logger).
		WithMaxParticipants(4).
		WithAgreementThreshold(2).
		WithMaxWaitOnEmpty(common.NewStaticDuration(80 * time.Millisecond)).
		WithRequiredParticipants([]*common.ConsensusRequiredParticipant{
			{Tag: "type:internal", MinParticipants: 1, MinAgreement: 1, WaiveAgreementOnMissingData: true},
			{Tag: "type:external", MinParticipants: 1, MinAgreement: 1},
		}).
		Build()

	req := newTestRequest()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var slot atomic.Int32
	_, err := pol.Run(ctx, req, func(_ context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
		idx := slot.Add(1)
		switch idx {
		case 1:
			return nil, common.NewErrEndpointMissingData(fmt.Errorf("missing trie node"), internal)
		case 2:
			return validResponseWithValue("0xaa").SetUpstream(ext1), nil
		case 3:
			return validResponseWithValue("0xaa").SetUpstream(ext2), nil
		default:
			time.Sleep(2 * time.Second)
			return validResponseWithValue("0xstill-in-flight").SetUpstream(internal), nil
		}
	})
	require.Error(t, err)
	assert.True(t, common.HasErrorCode(err, common.ErrCodeConsensusCompositionDispute),
		"wait-cap must not seal the bag and waive a partial round, got: %v", err)
}

// TestWaitCap_FireAndForgetDoesNotSealWaivers pins the same fail-closed bag
// for fire-and-forget (which also skips cancelRemaining on wait-cap).
func TestWaitCap_FireAndForgetDoesNotSealWaivers(t *testing.T) {
	logger := zerolog.New(zerolog.NewTestWriter(t))
	internal := common.NewFakeUpstream("internal-1", common.WithTags("type:internal"))
	ext1 := common.NewFakeUpstream("external-1", common.WithTags("type:external"))
	ext2 := common.NewFakeUpstream("external-2", common.WithTags("type:external"))

	pol := newBuilder().
		WithLogger(&logger).
		WithMaxParticipants(4).
		WithAgreementThreshold(2).
		WithFireAndForget(true).
		WithMaxWaitOnEmpty(common.NewStaticDuration(80 * time.Millisecond)).
		WithRequiredParticipants([]*common.ConsensusRequiredParticipant{
			{Tag: "type:internal", MinParticipants: 1, MinAgreement: 1, WaiveAgreementOnMissingData: true},
			{Tag: "type:external", MinParticipants: 1, MinAgreement: 1},
		}).
		Build()

	req := newTestRequest()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var slot atomic.Int32
	_, err := pol.Run(ctx, req, func(_ context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
		idx := slot.Add(1)
		switch idx {
		case 1:
			return nil, common.NewErrEndpointMissingData(fmt.Errorf("missing trie node"), internal)
		case 2:
			return validResponseWithValue("0xaa").SetUpstream(ext1), nil
		case 3:
			return validResponseWithValue("0xaa").SetUpstream(ext2), nil
		default:
			time.Sleep(2 * time.Second)
			return validResponseWithValue("0xstill-in-flight").SetUpstream(internal), nil
		}
	})
	require.Error(t, err)
	assert.True(t, common.HasErrorCode(err, common.ErrCodeConsensusCompositionDispute),
		"fire-and-forget wait-cap must not seal the bag and waive a still-running round, got: %v", err)
}
