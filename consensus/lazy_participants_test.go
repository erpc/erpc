package consensus

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newNamedTestUpstream(id string, tags ...string) common.Upstream {
	return common.NewFakeUpstream(id, common.WithTags(tags...))
}

func respWithUpstream(val string, up common.Upstream) *common.NormalizedResponse {
	r := validResponseWithValue(val)
	if up != nil {
		r.SetUpstream(up)
	}
	return r
}

func TestConsensus_LazyParticipants_AgreementSkipsTiebreaker(t *testing.T) {
	t.Parallel()
	logger := zerolog.Nop()

	pol := newBuilder().
		WithLogger(&logger).
		WithMaxParticipants(3).
		WithAgreementThreshold(2).
		WithLazyParticipants(true).
		WithPreferNonEmpty(true).
		WithDisputeBehavior(common.ConsensusDisputeBehaviorAcceptMostCommonValidResult).
		WithLowParticipantsBehavior(common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult).
		Build()

	up1 := newNamedTestUpstream("up-1")
	up2 := newNamedTestUpstream("up-2")
	up3 := newNamedTestUpstream("up-3")
	ups := []common.Upstream{up1, up2, up3}

	req := newTestRequest()
	var calls atomic.Int32
	resp, err := pol.Run(context.Background(), req, func(_ context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
		idx := int(calls.Add(1)) - 1
		return respWithUpstream("0xagreed", ups[idx]), nil
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	defer resp.Release()

	assert.Equal(t, int32(2), calls.Load(), "2-of-3 agreement in wave 1 must never invoke tiebreaker slot 3")
	assert.Equal(t, int32(2), req.ExecState().ConsensusSlots.Load(), "ExecState.ConsensusSlots must reflect actual spawned slots")
}

func TestConsensus_LazyParticipants_DisagreementSpawnsTiebreaker(t *testing.T) {
	t.Parallel()
	logger := zerolog.Nop()

	pol := newBuilder().
		WithLogger(&logger).
		WithMaxParticipants(3).
		WithAgreementThreshold(2).
		WithLazyParticipants(true).
		WithDisputeBehavior(common.ConsensusDisputeBehaviorReturnError).
		WithLowParticipantsBehavior(common.ConsensusLowParticipantsBehaviorReturnError).
		Build()

	ups := []common.Upstream{
		newNamedTestUpstream("up-1"),
		newNamedTestUpstream("up-2"),
		newNamedTestUpstream("up-3"),
	}
	answers := []string{"0xaaa", "0xbbb", "0xaaa"}

	req := newTestRequest()
	var calls atomic.Int32
	resp, err := pol.Run(context.Background(), req, func(_ context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
		idx := int(calls.Add(1)) - 1
		return respWithUpstream(answers[idx], ups[idx]), nil
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	defer resp.Release()

	jrr, err := resp.JsonRpcResponse()
	require.NoError(t, err)
	assert.Equal(t, `["0xaaa"]`, jrr.GetResultString())
	assert.Equal(t, int32(3), calls.Load(), "disagreement in wave 1 must invoke tiebreaker slot 3")
	assert.Equal(t, int32(3), req.ExecState().ConsensusSlots.Load())
}

func TestConsensus_LazyParticipants_FastInfraErrorSpawnsTiebreakerImmediately(t *testing.T) {
	t.Parallel()
	logger := zerolog.Nop()

	pol := newBuilder().
		WithLogger(&logger).
		WithMaxParticipants(3).
		WithAgreementThreshold(2).
		WithLazyParticipants(true).
		WithDisputeBehavior(common.ConsensusDisputeBehaviorReturnError).
		WithLowParticipantsBehavior(common.ConsensusLowParticipantsBehaviorReturnError).
		Build()

	ups := []common.Upstream{
		newNamedTestUpstream("up-1"),
		newNamedTestUpstream("up-2"),
		newNamedTestUpstream("up-3"),
	}

	slot3Started := make(chan struct{})
	releaseSlot2 := make(chan struct{})

	var calls atomic.Int32
	resp, err := pol.Run(context.Background(), newTestRequest(), func(_ context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
		idx := int(calls.Add(1)) - 1
		switch idx {
		case 0:
			// Immediate infrastructure error -> slot 3 MUST launch without waiting for slot 2.
			return nil, common.NewErrEndpointServerSideException(errors.New("503"), nil, 503)
		case 1:
			// Wait until slot 3 has actually started so we prove slot 3 launched in parallel.
			select {
			case <-slot3Started:
			case <-time.After(2 * time.Second):
				return nil, errors.New("timed out waiting for immediate tiebreaker spawn")
			}
			close(releaseSlot2)
			return respWithUpstream("0xok", ups[1]), nil
		default:
			close(slot3Started)
			<-releaseSlot2
			return respWithUpstream("0xok", ups[2]), nil
		}
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	defer resp.Release()
	assert.Equal(t, int32(3), calls.Load())
}

func TestConsensus_LazyParticipants_TiebreakerDelayOvertakesStraggler(t *testing.T) {
	t.Parallel()
	logger := zerolog.Nop()

	pol := newBuilder().
		WithLogger(&logger).
		WithMaxParticipants(3).
		WithAgreementThreshold(2).
		WithLazyParticipants(true).
		WithTiebreakerDelay(common.NewStaticDuration(35 * time.Millisecond)).
		WithDisputeBehavior(common.ConsensusDisputeBehaviorReturnError).
		WithLowParticipantsBehavior(common.ConsensusLowParticipantsBehaviorReturnError).
		Build()

	ups := []common.Upstream{
		newNamedTestUpstream("up-1"),
		newNamedTestUpstream("up-2"),
		newNamedTestUpstream("up-3"),
	}

	var calls atomic.Int32
	var stragglerCancelled atomic.Bool
	start := time.Now()
	resp, err := pol.Run(context.Background(), newTestRequest(), func(ctx context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
		idx := int(calls.Add(1)) - 1
		switch idx {
		case 0:
			return respWithUpstream("0xfast", ups[0]), nil
		case 1:
			// Stalled initial participant — must be overtaken by tiebreakerDelay and cancelled.
			select {
			case <-ctx.Done():
				stragglerCancelled.Store(true)
				return nil, ctx.Err()
			case <-time.After(3 * time.Second):
				return respWithUpstream("0xslow", ups[1]), nil
			}
		default:
			return respWithUpstream("0xfast", ups[2]), nil
		}
	})
	elapsed := time.Since(start)
	require.NoError(t, err)
	require.NotNil(t, resp)
	defer resp.Release()

	assert.Equal(t, int32(3), calls.Load())
	assert.Less(t, elapsed, 800*time.Millisecond, "tiebreakerDelay must overtake stalled slot 2 quickly")
	assert.Eventually(t, stragglerCancelled.Load, time.Second, 5*time.Millisecond, "short-circuit must cancel hung initial slot")
}

func TestConsensus_LazyParticipants_AutoTiebreakerBeforeMaxWaitOnResult(t *testing.T) {
	t.Parallel()
	logger := zerolog.Nop()

	// No explicit TiebreakerDelay, only MaxWaitOnResult=200ms: tiebreaker fires
	// at half the wait cap (~100ms) and preserves a full wait-cap vote budget
	// for the newly-launched reserve so a 150ms agreeing reserve succeeds
	// instead of turning an eager quorum into a low-participants failure.
	pol := newBuilder().
		WithLogger(&logger).
		WithMaxParticipants(3).
		WithAgreementThreshold(2).
		WithLazyParticipants(true).
		WithMaxWaitOnResult(common.NewStaticDuration(200 * time.Millisecond)).
		WithDisputeBehavior(common.ConsensusDisputeBehaviorReturnError).
		WithLowParticipantsBehavior(common.ConsensusLowParticipantsBehaviorReturnError).
		Build()

	ups := []common.Upstream{
		newNamedTestUpstream("up-1"),
		newNamedTestUpstream("up-2"),
		newNamedTestUpstream("up-3"),
	}

	var calls atomic.Int32
	resp, err := pol.Run(context.Background(), newTestRequest(), func(ctx context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
		idx := int(calls.Add(1)) - 1
		switch idx {
		case 0:
			return respWithUpstream("0xauto", ups[0]), nil
		case 1:
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(2 * time.Second):
				return respWithUpstream("0xslow", ups[1]), nil
			}
		default:
			// Reserve latency (150ms) lies between half (100ms) and all (200ms) of maxWaitOnResult.
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(150 * time.Millisecond):
				return respWithUpstream("0xauto", ups[2]), nil
			}
		}
	})
	require.NoError(t, err, "reserve with 150ms latency under 200ms maxWaitOnResult must preserve full vote budget")
	require.NotNil(t, resp)
	defer resp.Release()
	assert.Equal(t, int32(3), calls.Load())
}

func TestConsensus_LazyParticipants_EvenNSplitQuorumAndStrictMajority(t *testing.T) {
	t.Parallel()
	logger := zerolog.Nop()

	// 2-of-4 with strict majority initialWave = 4/2 + 1 = 3:
	// - When 3 agree (A, A, A), lead 3 > 1 remaining -> skips slot 4.
	// - When 2 agree + 1 infra error (A, A, err), lead 2 > 1 remaining -> skips slot 4.
	// - When split (A, A, B), lead 2-1 = 1 is NOT > 1 remaining -> MUST spawn slot 4
	//   so A/A vs B/B is detected as ErrConsensusDispute rather than suppressed.
	newPol := func() *Consensus {
		return newBuilder().
			WithLogger(&logger).
			WithMaxParticipants(4).
			WithAgreementThreshold(2).
			WithLazyParticipants(true).
			WithPreferLargerResponses(false).
			WithDisputeBehavior(common.ConsensusDisputeBehaviorReturnError).
			WithLowParticipantsBehavior(common.ConsensusLowParticipantsBehaviorReturnError).
			Build()
	}

	t.Run("2-of-4 A/A/B spawns slot 4 and detects A/A vs B/B split quorum dispute", func(t *testing.T) {
		ups := []common.Upstream{
			newNamedTestUpstream("up-1"),
			newNamedTestUpstream("up-2"),
			newNamedTestUpstream("up-3"),
			newNamedTestUpstream("up-4"),
		}
		answers := []string{"0xaaa", "0xaaa", "0xbbb", "0xbbb"}
		var calls atomic.Int32
		resp, err := newPol().Run(context.Background(), newTestRequest(), func(_ context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
			idx := int(calls.Add(1)) - 1
			if idx == 2 {
				// Let slots 0 and 1 (A/A) arrive first so wave 1 (spawned=3 < 4)
				// exercises the lazy strict-lead guard on A/A/B before slot 4 spawns.
				time.Sleep(15 * time.Millisecond)
			}
			return respWithUpstream(answers[idx], ups[idx]), nil
		})
		require.Error(t, err, "A/A vs B/B must produce a split-quorum dispute, not silently return A")
		assert.True(t, common.HasErrorCode(err, common.ErrCodeConsensusDispute), "got %v", err)
		if resp != nil {
			resp.Release()
		}
		assert.Equal(t, int32(4), calls.Load(), "slot 4 must run when wave 1 splits A/A/B")
	})

	t.Run("2-of-4 with one infra failure and two agreeing has strict lead 2 > 1 and skips slot 4", func(t *testing.T) {
		ups := []common.Upstream{
			newNamedTestUpstream("up-1"),
			newNamedTestUpstream("up-2"),
			newNamedTestUpstream("up-3"),
			newNamedTestUpstream("up-4"),
		}
		var calls atomic.Int32
		resp, err := newPol().Run(context.Background(), newTestRequest(), func(_ context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
			idx := int(calls.Add(1)) - 1
			if idx == 0 {
				return nil, common.NewErrEndpointServerSideException(errors.New("502"), nil, 502)
			}
			return respWithUpstream("0xquorum", ups[idx]), nil
		})
		require.NoError(t, err)
		require.NotNil(t, resp)
		defer resp.Release()
		assert.Equal(t, int32(3), calls.Load(), "2 agreeing + 1 infra error has strict lead 2 > 1 reserve, skipping slot 4")
	})
}

func TestConsensus_LazyParticipants_SixParticipantInfraErrorReplacesImmediately(t *testing.T) {
	t.Parallel()
	logger := zerolog.Nop()

	// 2-of-6 with ReturnError (canShortCircuitErr=true): initial wave is 6/2+1 = 4.
	// If slots 0 and 1 fail with infra errors (bestErr == 0), only 2 slots remain
	// in flight which cannot achieve a strict lead over 2 reserves (2 is not > 2).
	// A hypothetical consensus-error quorum (bestErr == 0) must NOT postpone
	// launching slot 5 immediately in parallel with slots 2 and 3.
	pol := newBuilder().
		WithLogger(&logger).
		WithMaxParticipants(6).
		WithAgreementThreshold(2).
		WithLazyParticipants(true).
		WithPreferLargerResponses(false).
		WithDisputeBehavior(common.ConsensusDisputeBehaviorReturnError).
		WithLowParticipantsBehavior(common.ConsensusLowParticipantsBehaviorReturnError).
		Build()

	ups := []common.Upstream{
		newNamedTestUpstream("up-1"),
		newNamedTestUpstream("up-2"),
		newNamedTestUpstream("up-3"),
		newNamedTestUpstream("up-4"),
		newNamedTestUpstream("up-5"),
		newNamedTestUpstream("up-6"),
	}

	slot5Started := make(chan struct{})
	var slot5Once sync.Once
	var calls atomic.Int32
	resp, err := pol.Run(context.Background(), newTestRequest(), func(_ context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
		idx := int(calls.Add(1)) - 1
		switch idx {
		case 0, 1:
			return nil, common.NewErrEndpointServerSideException(errors.New("503"), nil, 503)
		case 2, 3:
			// Block until slot 5 actually launches, proving immediate replacement without waiting.
			select {
			case <-slot5Started:
			case <-time.After(2 * time.Second):
				return nil, errors.New("timed out waiting for immediate slot 5 replacement")
			}
			return respWithUpstream("0xok", ups[idx]), nil
		default:
			slot5Once.Do(func() { close(slot5Started) })
			return respWithUpstream("0xok", ups[idx]), nil
		}
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	defer resp.Release()
	// 3 agreeing (slots 2, 3, 4) vs 0 with 1 reserve left (3 > 1) -> skips slot 6!
	assert.Equal(t, int32(5), calls.Load(), "must immediately spawn slot 5 on two infra errors and skip slot 6 once 3 agree")
}

func TestConsensus_LazyParticipants_EagerFallbacks(t *testing.T) {
	t.Parallel()
	logger := zerolog.Nop()

	t.Run("preferLargerResponses stays eager", func(t *testing.T) {
		pol := newBuilder().
			WithLogger(&logger).
			WithMaxParticipants(3).
			WithAgreementThreshold(2).
			WithLazyParticipants(true).
			WithPreferLargerResponses(true).
			Build()

		ups := []common.Upstream{newNamedTestUpstream("u1"), newNamedTestUpstream("u2"), newNamedTestUpstream("u3")}
		var calls atomic.Int32
		resp, err := pol.Run(context.Background(), newTestRequest(), func(_ context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
			idx := int(calls.Add(1)) - 1
			return respWithUpstream("0x1", ups[idx]), nil
		})
		require.NoError(t, err)
		defer resp.Release()
		assert.Equal(t, int32(3), calls.Load())
	})

	t.Run("preferHighestValueFor stays eager", func(t *testing.T) {
		pol := newBuilder().
			WithLogger(&logger).
			WithMaxParticipants(3).
			WithAgreementThreshold(2).
			WithLazyParticipants(true).
			WithPreferHighestValueFor(map[string][]string{"eth_blockNumber": {"result"}}).
			Build()

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber","params":[]}`))
		ups := []common.Upstream{newNamedTestUpstream("u1"), newNamedTestUpstream("u2"), newNamedTestUpstream("u3")}
		var calls atomic.Int32
		resp, err := pol.Run(context.Background(), req, func(_ context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
			idx := int(calls.Add(1)) - 1
			return respWithUpstream("0x10", ups[idx]), nil
		})
		require.NoError(t, err)
		defer resp.Release()
		assert.Equal(t, int32(3), calls.Load())
	})

	t.Run("fireAndForget stays eager", func(t *testing.T) {
		pol := newBuilder().
			WithLogger(&logger).
			WithMaxParticipants(3).
			WithAgreementThreshold(2).
			WithLazyParticipants(true).
			WithFireAndForget(true).
			Build()

		ups := []common.Upstream{newNamedTestUpstream("u1"), newNamedTestUpstream("u2"), newNamedTestUpstream("u3")}
		var calls atomic.Int32
		var wg sync.WaitGroup
		wg.Add(3)
		resp, err := pol.Run(context.Background(), newTestRequest(), func(_ context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
			idx := int(calls.Add(1)) - 1
			defer wg.Done()
			return respWithUpstream("0x1", ups[idx]), nil
		})
		require.NoError(t, err)
		defer resp.Release()
		wg.Wait()
		assert.Equal(t, int32(3), calls.Load())
	})
}

func TestConsensus_LazyParticipants_RequiredParticipantsAndCompositionDispute(t *testing.T) {
	t.Parallel()
	logger := zerolog.Nop()

	// 2-of-3 with minAgreement: 1 for tag:archive. If initial wave returns 2
	// non-archive agreements, composition dispute is provisional and MUST spawn
	// slot 3 so archive can complete the winning group.
	pol := newBuilder().
		WithLogger(&logger).
		WithMaxParticipants(3).
		WithAgreementThreshold(2).
		WithLazyParticipants(true).
		WithRequiredParticipants([]*common.ConsensusRequiredParticipant{
			{Tag: "role:archive", MinParticipants: 1, MinAgreement: 1},
		}).
		WithDisputeBehavior(common.ConsensusDisputeBehaviorReturnError).
		WithLowParticipantsBehavior(common.ConsensusLowParticipantsBehaviorReturnError).
		Build()

	ups := []common.Upstream{
		newNamedTestUpstream("cheap-1", "role:cheap"),
		newNamedTestUpstream("cheap-2", "role:cheap"),
		newNamedTestUpstream("archive-3", "role:archive"),
	}

	var calls atomic.Int32
	resp, err := pol.Run(context.Background(), newTestRequest(), func(_ context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
		idx := int(calls.Add(1)) - 1
		return respWithUpstream("0xverified", ups[idx]), nil
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	defer resp.Release()
	assert.Equal(t, int32(3), calls.Load(), "provisional composition dispute must spawn reserve slot 3 to satisfy minAgreement")

	// Exercise real SetUpstreams + NextUpstream quota front-loading for
	// participation-only requiredParticipants (minAgreement == 0) when promoted
	// count (4) exceeds the ordinary initial wave (5/2 + 1 = 3): all 4 tagged
	// upstreams must be promoted and selected in wave 1 while the 5th stays unspawned.
	t.Run("SetUpstreams + NextUpstream expands initial wave for promoted quotas", func(t *testing.T) {
		pol5 := newBuilder().
			WithLogger(&logger).
			WithMaxParticipants(5).
			WithAgreementThreshold(2).
			WithLazyParticipants(true).
			WithPreferLargerResponses(false).
			WithRequiredParticipants([]*common.ConsensusRequiredParticipant{
				{Tag: "role:archive", MinParticipants: 2},
				{Tag: "role:canary", MinParticipants: 2},
			}).
			WithDisputeBehavior(common.ConsensusDisputeBehaviorReturnError).
			WithLowParticipantsBehavior(common.ConsensusLowParticipantsBehaviorReturnError).
			Build()

		// Deliberately place the 4 tagged upstreams AFTER the untagged cheap node
		// so only real quota front-loading brings them into wave 1.
		req5 := newTestRequest()
		req5.SetUpstreams([]common.Upstream{
			newNamedTestUpstream("cheap-1", "role:cheap"),
			newNamedTestUpstream("archive-1", "role:archive"),
			newNamedTestUpstream("archive-2", "role:archive"),
			newNamedTestUpstream("canary-1", "role:canary"),
			newNamedTestUpstream("canary-2", "role:canary"),
		})

		ctx5, cancel5 := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel5()

		var mu sync.Mutex
		selected := make([]string, 0, 5)
		allSelected := make(chan struct{})
		resp5, err := pol5.Run(ctx5, req5, func(ctx context.Context, r *common.NormalizedRequest) (*common.NormalizedResponse, error) {
			u, selErr := r.NextUpstream()
			if selErr != nil {
				return nil, selErr
			}
			mu.Lock()
			selected = append(selected, u.Id())
			if len(selected) == 4 {
				close(allSelected)
			}
			mu.Unlock()
			// Wait until all 4 wave-1 goroutines have recorded their selection
			// so short-circuiting on 3 votes cannot race with the 4th append.
			select {
			case <-allSelected:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return respWithUpstream("0xverified", u), nil
		})
		require.NoError(t, err)
		require.NotNil(t, resp5)
		defer resp5.Release()

		mu.Lock()
		gotSelected := append([]string(nil), selected...)
		mu.Unlock()
		assert.ElementsMatch(t, []string{"archive-1", "archive-2", "canary-1", "canary-2"}, gotSelected,
			"all 4 quota-promoted upstreams must run in wave 1 via NextUpstream while cheap-1 remains unspawned")
		assert.Equal(t, int32(4), req5.ExecState().ConsensusSlots.Load())
	})

	// Policies with requiredParticipants.minAgreement > 0 fall back to eager
	// dispatch so a slow promoted archive never strands a responsive reserve archive.
	t.Run("minAgreement quota falls back to eager so slow promoted archive never strands responsive reserve", func(t *testing.T) {
		pol5 := newBuilder().
			WithLogger(&logger).
			WithMaxParticipants(5).
			WithAgreementThreshold(2).
			WithLazyParticipants(true).
			WithPreferLargerResponses(false).
			WithMaxWaitOnEmpty(common.NewStaticDuration(100 * time.Millisecond)).
			WithMaxWaitOnResult(common.NewStaticDuration(100 * time.Millisecond)).
			WithRequiredParticipants([]*common.ConsensusRequiredParticipant{
				{Tag: "role:archive", MinParticipants: 1, MinAgreement: 1},
			}).
			WithDisputeBehavior(common.ConsensusDisputeBehaviorReturnError).
			WithLowParticipantsBehavior(common.ConsensusLowParticipantsBehaviorReturnError).
			Build()

		req5 := newTestRequest()
		req5.SetUpstreams([]common.Upstream{
			newNamedTestUpstream("ord-1"),
			newNamedTestUpstream("ord-2"),
			newNamedTestUpstream("ord-3"),
			newNamedTestUpstream("archive-slow", "role:archive"),
			newNamedTestUpstream("archive-fast", "role:archive"),
		})

		ctx5, cancel5 := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel5()

		resp5, err := pol5.Run(ctx5, req5, func(ctx context.Context, r *common.NormalizedRequest) (*common.NormalizedResponse, error) {
			u, selErr := r.NextUpstream()
			if selErr != nil {
				return nil, selErr
			}
			if u.Id() == "archive-slow" {
				// Stalled promoted archive that would otherwise strand the round.
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(5 * time.Second):
					return respWithUpstream("0xverified", u), nil
				}
			}
			return respWithUpstream("0xverified", u), nil
		})
		require.NoError(t, err, "provisional composition dispute must release archive-fast reserve instead of stranding on archive-slow")
		require.NotNil(t, resp5)
		defer resp5.Release()
		assert.Equal(t, int32(5), req5.ExecState().ConsensusSlots.Load(), "reserve slot 5 (archive-fast) must have been dispatched")
	})
}

func TestConsensus_LazyParticipants_CallerCancelDoesNotSpawnReserve(t *testing.T) {
	t.Parallel()
	logger := zerolog.Nop()

	pol := newBuilder().
		WithLogger(&logger).
		WithMaxParticipants(3).
		WithAgreementThreshold(2).
		WithLazyParticipants(true).
		WithTiebreakerDelay(common.NewStaticDuration(200 * time.Millisecond)).
		Build()

	ctx, cancel := context.WithCancel(context.Background())
	var calls atomic.Int32
	started := make(chan struct{}, 2)

	done := make(chan error, 1)
	go func() {
		_, err := pol.Run(ctx, newTestRequest(), func(sctx context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
			calls.Add(1)
			started <- struct{}{}
			<-sctx.Done()
			return nil, sctx.Err()
		})
		done <- err
	}()

	<-started
	<-started
	cancel()

	err := <-done
	require.ErrorIs(t, err, context.Canceled)
	time.Sleep(40 * time.Millisecond)
	assert.Equal(t, int32(2), calls.Load(), "cancelled round must never spawn reserve tiebreaker slot 3")
}

func TestConsensus_LazyParticipants_ConcurrentRaceStress(t *testing.T) {
	t.Parallel()
	logger := zerolog.Nop()

	pol := newBuilder().
		WithLogger(&logger).
		WithMaxParticipants(3).
		WithAgreementThreshold(2).
		WithLazyParticipants(true).
		WithTiebreakerDelay(common.NewStaticDuration(20 * time.Millisecond)).
		WithMaxWaitOnResult(common.NewStaticDuration(80 * time.Millisecond)).
		WithDisputeBehavior(common.ConsensusDisputeBehaviorAcceptMostCommonValidResult).
		WithLowParticipantsBehavior(common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult).
		Build()

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			ups := []common.Upstream{
				newNamedTestUpstream(fmt.Sprintf("u1-%d", i)),
				newNamedTestUpstream(fmt.Sprintf("u2-%d", i)),
				newNamedTestUpstream(fmt.Sprintf("u3-%d", i)),
			}
			var calls atomic.Int32
			resp, err := pol.Run(context.Background(), newTestRequest(), func(_ context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
				idx := int(calls.Add(1)) - 1
				if i%3 == 0 && idx == 0 {
					return respWithUpstream("0xother", ups[idx]), nil
				}
				if i%3 == 1 && idx == 1 {
					return nil, common.NewErrEndpointServerSideException(errors.New("500"), nil, 500)
				}
				return respWithUpstream("0xwin", ups[idx]), nil
			})
			require.NoError(t, err)
			if resp != nil {
				resp.Release()
			}
		}()
	}
	wg.Wait()
}

func TestConsensus_LazyParticipants_ErrorThresholdDoesNotSkipOutvotingReserves(t *testing.T) {
	t.Parallel()
	logger := zerolog.Nop()

	t.Run("2-of-5 initial E/E/A spawns reserves A/A so 3-of-5 success outvotes 2-of-5 error", func(t *testing.T) {
		pol := newBuilder().
			WithLogger(&logger).
			WithMaxParticipants(5).
			WithAgreementThreshold(2).
			WithLazyParticipants(true).
			WithPreferLargerResponses(false).
			WithDisputeBehavior(common.ConsensusDisputeBehaviorReturnError).
			WithLowParticipantsBehavior(common.ConsensusLowParticipantsBehaviorReturnError).
			Build()

		ups := []common.Upstream{
			newNamedTestUpstream("u1"),
			newNamedTestUpstream("u2"),
			newNamedTestUpstream("u3"),
			newNamedTestUpstream("u4"),
			newNamedTestUpstream("u5"),
		}
		var calls atomic.Int32
		execErr := common.NewErrEndpointExecutionException(
			common.NewErrJsonRpcExceptionInternal(3, common.JsonRpcErrorEvmReverted, "execution reverted", nil, nil),
		)
		resp, err := pol.Run(context.Background(), newTestRequest(), func(_ context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
			idx := int(calls.Add(1)) - 1
			switch idx {
			case 0, 1:
				// First two initial slots return the same consensus-valid error immediately.
				return nil, execErr
			case 2:
				// Third initial slot votes slightly later with success A.
				time.Sleep(25 * time.Millisecond)
				return respWithUpstream("0xsuccess", ups[idx]), nil
			default:
				// Reserves 3 and 4 agree on success A -> 3 A vs 2 E.
				return respWithUpstream("0xsuccess", ups[idx]), nil
			}
		})
		require.NoError(t, err, "2-of-5 error must not short-circuit while 3 reserves/slots can still outvote it")
		require.NotNil(t, resp)
		defer resp.Release()

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Equal(t, `["0xsuccess"]`, jrr.GetResultString())
		assert.Equal(t, int32(5), calls.Load(), "both reserves must be spawned to resolve E/E/A vs A/A")
	})

	t.Run("2-of-5 initial E/E/E has strict lead and short-circuits without reserves", func(t *testing.T) {
		pol := newBuilder().
			WithLogger(&logger).
			WithMaxParticipants(5).
			WithAgreementThreshold(2).
			WithLazyParticipants(true).
			WithPreferLargerResponses(false).
			WithDisputeBehavior(common.ConsensusDisputeBehaviorReturnError).
			WithLowParticipantsBehavior(common.ConsensusLowParticipantsBehaviorReturnError).
			Build()

		var calls atomic.Int32
		execErr := common.NewErrEndpointExecutionException(
			common.NewErrJsonRpcExceptionInternal(3, common.JsonRpcErrorEvmReverted, "execution reverted", nil, nil),
		)
		resp, err := pol.Run(context.Background(), newTestRequest(), func(_ context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
			calls.Add(1)
			return nil, execErr
		})
		require.Error(t, err)
		if resp != nil {
			resp.Release()
		}
		assert.Equal(t, int32(3), calls.Load(), "3-of-5 unanimous consensus-valid error has strict lead (3 > 2 remaining) and skips reserves")
	})

	t.Run("2-of-5 with last reserve already started still blocks non-strict error short-circuit while A reserves are in flight", func(t *testing.T) {
		pol := newBuilder().
			WithLogger(&logger).
			WithMaxParticipants(5).
			WithAgreementThreshold(2).
			WithLazyParticipants(true).
			WithTiebreakerDelay(common.NewStaticDuration(25 * time.Millisecond)).
			WithPreferLargerResponses(false).
			WithDisputeBehavior(common.ConsensusDisputeBehaviorReturnError).
			WithLowParticipantsBehavior(common.ConsensusLowParticipantsBehaviorReturnError).
			Build()

		ups := []common.Upstream{
			newNamedTestUpstream("u1"),
			newNamedTestUpstream("u2"),
			newNamedTestUpstream("u3"),
			newNamedTestUpstream("u4"),
			newNamedTestUpstream("u5"),
		}
		var calls atomic.Int32
		allFiveStarted := make(chan struct{})
		secondErrSent := make(chan struct{})
		execErr := common.NewErrEndpointExecutionException(
			common.NewErrJsonRpcExceptionInternal(3, common.JsonRpcErrorEvmReverted, "execution reverted", nil, nil),
		)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		resp, err := pol.Run(ctx, newTestRequest(), func(slotCtx context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
			idx := int(calls.Add(1)) - 1
			if idx == 4 {
				close(allFiveStarted)
			}
			switch idx {
			case 0:
				// First error arrives early so the round waits and tiebreakerDelay
				// spawns both reserve slots (3 and 4).
				return nil, execErr
			case 1:
				// Wait until slot 4 (the final reserve) is already started, then
				// deliver the second matching error so E/E/A exists with spawned==5.
				select {
				case <-allFiveStarted:
				case <-slotCtx.Done():
					return nil, slotCtx.Err()
				}
				time.Sleep(10 * time.Millisecond)
				close(secondErrSent)
				return nil, execErr
			case 2:
				// Wait until slot 4 is started, then deliver success A slightly before E#2.
				select {
				case <-allFiveStarted:
				case <-slotCtx.Done():
					return nil, slotCtx.Err()
				}
				return respWithUpstream("0xsuccess", ups[idx]), nil
			default:
				// Both reserves (3 and 4) are in flight when E#2 arrives; once E#2
				// has been analysed (which must NOT short-circuit), deliver A/A -> 3 A vs 2 E.
				select {
				case <-secondErrSent:
				case <-slotCtx.Done():
					return nil, slotCtx.Err()
				}
				time.Sleep(25 * time.Millisecond)
				return respWithUpstream("0xsuccess", ups[idx]), nil
			}
		})
		require.NoError(t, err, "strict-lead error guard must hold even after final reserve starts while agreeing reserves are in flight")
		require.NotNil(t, resp)
		defer resp.Release()

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Equal(t, `["0xsuccess"]`, jrr.GetResultString())
		assert.Equal(t, int32(5), calls.Load())
	})
}

func TestConsensus_LazyParticipants_ReserveExtendsActiveCapBudgetNotLongerCap(t *testing.T) {
	t.Parallel()
	logger := zerolog.Nop()

	t.Run("maxWaitOnEmpty < maxWaitOnResult extends by maxWaitOnEmpty", func(t *testing.T) {
		pol := newBuilder().
			WithLogger(&logger).
			WithMaxParticipants(3).
			WithAgreementThreshold(2).
			WithLazyParticipants(true).
			WithMaxWaitOnEmpty(common.NewStaticDuration(40 * time.Millisecond)).
			WithMaxWaitOnResult(common.NewStaticDuration(250 * time.Millisecond)).
			WithDisputeBehavior(common.ConsensusDisputeBehaviorAcceptMostCommonValidResult).
			WithLowParticipantsBehavior(common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult).
			Build()

		ups := []common.Upstream{
			newNamedTestUpstream("u1"),
			newNamedTestUpstream("u2"),
			newNamedTestUpstream("u3"),
		}
		var calls atomic.Int32
		start := time.Now()
		resp, err := pol.Run(context.Background(), newTestRequest(), func(ctx context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
			idx := int(calls.Add(1)) - 1
			if idx == 0 {
				return respWithUpstream("0xonly", ups[0]), nil
			}
			// Both peer and reserve are silent so the wait cap must fire.
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Second):
				return respWithUpstream("0xonly", ups[idx]), nil
			}
		})
		elapsed := time.Since(start)
		require.NoError(t, err)
		require.NotNil(t, resp)
		defer resp.Release()

		assert.Equal(t, int32(3), calls.Load(), "reserve slot must still launch before the cap expires")
		assert.Less(t, elapsed, 180*time.Millisecond, "extension must use active 40ms maxWaitOnEmpty cap (~60ms), not 250ms maxWaitOnResult (~270ms)")
	})

	t.Run("maxWaitOnResult < maxWaitOnEmpty extends by tightened maxWaitOnResult", func(t *testing.T) {
		pol := newBuilder().
			WithLogger(&logger).
			WithMaxParticipants(3).
			WithAgreementThreshold(2).
			WithLazyParticipants(true).
			WithMaxWaitOnEmpty(common.NewStaticDuration(250 * time.Millisecond)).
			WithMaxWaitOnResult(common.NewStaticDuration(40 * time.Millisecond)).
			WithDisputeBehavior(common.ConsensusDisputeBehaviorAcceptMostCommonValidResult).
			WithLowParticipantsBehavior(common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult).
			Build()

		ups := []common.Upstream{
			newNamedTestUpstream("u1"),
			newNamedTestUpstream("u2"),
			newNamedTestUpstream("u3"),
		}
		var calls atomic.Int32
		start := time.Now()
		resp, err := pol.Run(context.Background(), newTestRequest(), func(ctx context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
			idx := int(calls.Add(1)) - 1
			if idx == 0 {
				// Non-empty reply arrives first and tightens the cap from 250ms to 40ms.
				return respWithUpstream("0xonly", ups[0]), nil
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Second):
				return respWithUpstream("0xonly", ups[idx]), nil
			}
		})
		elapsed := time.Since(start)
		require.NoError(t, err)
		require.NotNil(t, resp)
		defer resp.Release()

		assert.Equal(t, int32(3), calls.Load())
		assert.Less(t, elapsed, 180*time.Millisecond, "extension must use tightened 40ms maxWaitOnResult cap (~60ms), not 250ms maxWaitOnEmpty")
	})
}
