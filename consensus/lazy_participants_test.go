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

	// No explicit TiebreakerDelay, only MaxWaitOnResult — tiebreaker must auto-fire
	// at half the wait cap so a single slow initial slot does not cause low-participants.
	pol := newBuilder().
		WithLogger(&logger).
		WithMaxParticipants(3).
		WithAgreementThreshold(2).
		WithLazyParticipants(true).
		WithMaxWaitOnResult(common.NewStaticDuration(160 * time.Millisecond)).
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
			return respWithUpstream("0xauto", ups[2]), nil
		}
	})
	require.NoError(t, err, "auto-tiebreaker at maxWaitOnResult/2 must achieve 2-of-3 quorum before cap fires")
	require.NotNil(t, resp)
	defer resp.Release()
	assert.Equal(t, int32(3), calls.Load())
}

func TestConsensus_LazyParticipants_TwoOfFourSpawnsOnlyNeededReplacement(t *testing.T) {
	t.Parallel()
	logger := zerolog.Nop()

	// 2-of-4: wave 1 launches 2 slots. Slot 0 errors, so only 1 replacement (slot 2)
	// should spawn. When slots 1 and 2 agree, 2-0 >= 4-3 (1) is unassailable and
	// slot 3 must never be called.
	pol := newBuilder().
		WithLogger(&logger).
		WithMaxParticipants(4).
		WithAgreementThreshold(2).
		WithLazyParticipants(true).
		WithDisputeBehavior(common.ConsensusDisputeBehaviorReturnError).
		WithLowParticipantsBehavior(common.ConsensusLowParticipantsBehaviorReturnError).
		Build()

	ups := []common.Upstream{
		newNamedTestUpstream("up-1"),
		newNamedTestUpstream("up-2"),
		newNamedTestUpstream("up-3"),
		newNamedTestUpstream("up-4"),
	}

	var calls atomic.Int32
	resp, err := pol.Run(context.Background(), newTestRequest(), func(_ context.Context, _ *common.NormalizedRequest) (*common.NormalizedResponse, error) {
		idx := int(calls.Add(1)) - 1
		switch idx {
		case 0:
			return nil, common.NewErrEndpointServerSideException(errors.New("502"), nil, 502)
		case 1:
			time.Sleep(15 * time.Millisecond)
			return respWithUpstream("0xquorum", ups[1]), nil
		default:
			return respWithUpstream("0xquorum", ups[idx]), nil
		}
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	defer resp.Release()

	assert.Equal(t, int32(3), calls.Load(), "2-of-4 with one failure and 2 agreeing must not spawn slot 4")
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
