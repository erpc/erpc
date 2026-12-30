package erpc

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/architecture/evm"
	"github.com/erpc/erpc/architecture/evm/integrity"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/failsafe"
	"github.com/erpc/erpc/telemetry"
	"github.com/erpc/erpc/util"
	"github.com/h2non/gock"
	promUtil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNetwork_HedgeSkipTags_ProtectsPaidTierOnHedgeButPreservesFailover(t *testing.T) {
	t.Run("hedge skips tier:expensive and races second cheap upstream", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var cheap1Calls, expCalls, cheap2Calls atomic.Int64
		cheap1Srv, _ := startFakeEvmServer(t, func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_call" {
				cheap1Calls.Add(1)
				time.Sleep(150 * time.Millisecond)
				return "0x11", nil
			}
			return "0x0", nil
		})
		expSrv, _ := startFakeEvmServer(t, func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_call" {
				expCalls.Add(1)
				return "0x22", nil
			}
			return "0x0", nil
		})
		cheap2Srv, _ := startFakeEvmServer(t, func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_call" {
				cheap2Calls.Add(1)
				return "0x33", nil
			}
			return "0x0", nil
		})

		upCfgs := []*common.UpstreamConfig{
			{
				Id: "a-cheap-1", Type: common.UpstreamTypeEvm, Endpoint: cheap1Srv.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
			{
				Id: "b-expensive", Type: common.UpstreamTypeEvm, Endpoint: expSrv.URL,
				Tags: []string{"tier:expensive"},
				Evm:  &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
			{
				Id: "c-cheap-2", Type: common.UpstreamTypeEvm, Endpoint: cheap2Srv.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
		}
		failsafe := []*common.FailsafeConfig{{
			MatchMethod: "eth_call",
			Hedge: &common.HedgePolicyConfig{
				MaxCount: 1,
				Delay:    common.NewStaticDuration(25 * time.Millisecond),
				SkipTags: []string{"tier:expensive"},
			},
		}}

		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, failsafe)
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001"},"latest"]}`))
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		require.NoError(t, err)
		defer resp.Release()

		assert.Equal(t, "c-cheap-2", resp.UpstreamId(), "hedge must skip b-expensive and race c-cheap-2")
		assert.Equal(t, int64(1), cheap1Calls.Load())
		assert.Equal(t, int64(0), expCalls.Load(), "tier:expensive must receive ZERO speculative hedge calls")
		assert.Equal(t, int64(1), cheap2Calls.Load())
	})

	t.Run("hedge skips sole remaining expensive upstream and lets primary win", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var cheapCalls, expCalls atomic.Int64
		cheapSrv, _ := startFakeEvmServer(t, func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_call" {
				cheapCalls.Add(1)
				time.Sleep(80 * time.Millisecond)
				return "0x11", nil
			}
			return "0x0", nil
		})
		expSrv, _ := startFakeEvmServer(t, func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_call" {
				expCalls.Add(1)
				return "0x22", nil
			}
			return "0x0", nil
		})

		upCfgs := []*common.UpstreamConfig{
			{
				Id: "a-cheap", Type: common.UpstreamTypeEvm, Endpoint: cheapSrv.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
			{
				Id: "b-expensive", Type: common.UpstreamTypeEvm, Endpoint: expSrv.URL,
				Tags: []string{"tier:expensive"},
				Evm:  &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
		}
		failsafe := []*common.FailsafeConfig{{
			MatchMethod: "eth_call",
			Hedge: &common.HedgePolicyConfig{
				MaxCount: 1,
				Delay:    common.NewStaticDuration(20 * time.Millisecond),
				SkipTags: []string{"tier:*"},
			},
		}}

		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, failsafe)
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001"},"latest"]}`))
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		require.NoError(t, err)
		defer resp.Release()

		assert.Equal(t, "a-cheap", resp.UpstreamId())
		assert.Equal(t, int64(1), cheapCalls.Load())
		assert.Equal(t, int64(0), expCalls.Load(), "speculative hedge must not call tier:expensive")
	})

	t.Run("primary still fails over to tier:expensive when cheap upstreams fail even after filtered hedge ran", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var cheap1Calls, expCalls, cheap2Calls atomic.Int64
		cheap1Srv, _ := startFakeEvmServer(t, func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_call" {
				cheap1Calls.Add(1)
				// Slow enough for the hedge to fire and pick c-cheap-2 first, then fail.
				time.Sleep(45 * time.Millisecond)
				return nil, &jsonRpcErr{Code: -32000, Message: "internal error"}
			}
			return "0x0", nil
		})
		expSrv, _ := startFakeEvmServer(t, func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_call" {
				expCalls.Add(1)
				return "0x99", nil
			}
			return "0x0", nil
		})
		cheap2Srv, _ := startFakeEvmServer(t, func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_call" {
				cheap2Calls.Add(1)
				return nil, &jsonRpcErr{Code: -32000, Message: "internal error"}
			}
			return "0x0", nil
		})

		upCfgs := []*common.UpstreamConfig{
			{
				Id: "a-cheap-1", Type: common.UpstreamTypeEvm, Endpoint: cheap1Srv.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
			{
				Id: "b-expensive", Type: common.UpstreamTypeEvm, Endpoint: expSrv.URL,
				Tags: []string{"tier:expensive"},
				Evm:  &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
			{
				Id: "c-cheap-2", Type: common.UpstreamTypeEvm, Endpoint: cheap2Srv.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
		}
		failsafe := []*common.FailsafeConfig{{
			MatchMethod: "eth_call",
			Hedge: &common.HedgePolicyConfig{
				MaxCount: 1,
				Delay:    common.NewStaticDuration(15 * time.Millisecond),
				SkipTags: []string{"tier:expensive"},
			},
		}}

		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, failsafe)
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001"},"latest"]}`))
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		require.NoError(t, err, "primary leg must still fail over to b-expensive when cheap pool fails")
		defer resp.Release()

		assert.Equal(t, "b-expensive", resp.UpstreamId())
		assert.Equal(t, int64(1), expCalls.Load())
		assert.GreaterOrEqual(t, cheap1Calls.Load(), int64(1))
	})

	t.Run("filtered hedge sweeps past failing cheap2 to reach cheap3 while skipping expensive1", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var cheap1Calls, expCalls, cheap2Calls, cheap3Calls atomic.Int64
		cheap1Srv, _ := startFakeEvmServer(t, func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_call" {
				cheap1Calls.Add(1)
				time.Sleep(150 * time.Millisecond)
				return "0x11", nil
			}
			return "0x0", nil
		})
		expSrv, _ := startFakeEvmServer(t, func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_call" {
				expCalls.Add(1)
				return "0x22", nil
			}
			return "0x0", nil
		})
		cheap2Srv, _ := startFakeEvmServer(t, func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_call" {
				cheap2Calls.Add(1)
				return nil, &jsonRpcErr{Code: -32000, Message: "transient failure"}
			}
			return "0x0", nil
		})
		cheap3Srv, _ := startFakeEvmServer(t, func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_call" {
				cheap3Calls.Add(1)
				return "0x44", nil
			}
			return "0x0", nil
		})

		upCfgs := []*common.UpstreamConfig{
			{
				Id: "a-cheap-1", Type: common.UpstreamTypeEvm, Endpoint: cheap1Srv.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
			{
				Id: "b-expensive", Type: common.UpstreamTypeEvm, Endpoint: expSrv.URL,
				Tags: []string{"tier:expensive"},
				Evm:  &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
			{
				Id: "c-cheap-2", Type: common.UpstreamTypeEvm, Endpoint: cheap2Srv.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
			{
				Id: "d-cheap-3", Type: common.UpstreamTypeEvm, Endpoint: cheap3Srv.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
		}
		failsafe := []*common.FailsafeConfig{{
			MatchMethod: "eth_call",
			Hedge: &common.HedgePolicyConfig{
				MaxCount: 1,
				Delay:    common.NewStaticDuration(20 * time.Millisecond),
				SkipTags: []string{"tier:expensive"},
			},
		}}

		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, failsafe)
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001"},"latest"]}`))
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		require.NoError(t, err)
		defer resp.Release()

		assert.Equal(t, "d-cheap-3", resp.UpstreamId(), "filtered hedge must advance past failing c-cheap-2 to d-cheap-3")
		assert.Equal(t, int64(0), expCalls.Load(), "tier:expensive must still receive ZERO hedge calls")
		assert.Equal(t, int64(1), cheap2Calls.Load())
		assert.Equal(t, int64(1), cheap3Calls.Load())
	})

	t.Run("bandHolders and logsProbe respect hedge skipTags", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var cheapCalls, expCalls atomic.Int64
		cheapSrv, _ := startFakeEvmServer(t, func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			cheapCalls.Add(1)
			return []any{}, nil
		})
		expSrv, _ := startFakeEvmServer(t, func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			expCalls.Add(1)
			return []any{}, nil
		})

		upCfgs := []*common.UpstreamConfig{
			{
				Id: "a-cheap", Type: common.UpstreamTypeEvm, Endpoint: cheapSrv.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
			{
				Id: "b-expensive", Type: common.UpstreamTypeEvm, Endpoint: expSrv.URL,
				Tags: []string{"tier:expensive"},
				Evm:  &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
		}
		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, nil)
		ups := network.upstreamsRegistry.GetNetworkUpstreams(ctx, network.networkId)
		require.Len(t, ups, 2)

		var cheapUp, expUp common.Upstream
		for _, u := range ups {
			if u.Id() == "a-cheap" {
				cheapUp = u
			} else {
				expUp = u
			}
		}
		require.NotNil(t, cheapUp)
		require.NotNil(t, expUp)

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x400","toBlock":"0x400"}]}`))
		req.SetNetwork(network)
		req.SetUpstreams([]common.Upstream{cheapUp, expUp})

		hedgeCtx := common.WithHedgeSkipTags(ctx, []string{"tier:expensive"})

		// bandHolders must skip b-expensive when a-cheap was already attempted.
		picker := network.bandHolders(hedgeCtx, req, map[string]struct{}{"a-cheap": {}}, 1024)
		assert.Nil(t, picker, "bandHolders must return nil rather than selecting tier:expensive on a filtered hedge leg")

		// logsProbe must never send to b-expensive on a filtered hedge leg.
		var probedIDs []string
		probeCtx, probeCancel := context.WithTimeout(hedgeCtx, 40*time.Millisecond)
		defer probeCancel()
		_, _ = network.logsProbe(probeCtx, req, cheapUp, 1024, func(_ context.Context, v common.Upstream) (*common.NormalizedResponse, error) {
			probedIDs = append(probedIDs, v.Id())
			jrr := common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`[]`), nil)
			return common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(jrr).SetUpstream(v), nil
		})
		assert.NotContains(t, probedIDs, "b-expensive", "logsProbe must never dispatch to tier:expensive on a filtered hedge leg")
	})

	t.Run("filtered hedge does not consume fallback escape before primary reaches tagged fallback", func(t *testing.T) {
		t.Cleanup(util.ResetGock)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var fb1Calls, fb2Calls atomic.Int64
		network, _, _ := setupFailoverFixture(t, ctx, failoverFixtureOpts{
			primaryLatest:  "0x3e8",
			fallbackLatest: "0x3e8",
			enableFailover: true,
			configure: func(cfgs []*common.UpstreamConfig) {
				unboundedAll(cfgs)
				// fallback-1 is a cheap fallback (missing data); fallback-2 is
				// an expensive fallback that succeeds.
				cfgs[3].Tags = append(cfgs[3].Tags, "tier:expensive")
			},
			failsafe: []*common.FailsafeConfig{{
				MatchMethod: "eth_call",
				Hedge: &common.HedgePolicyConfig{
					MaxCount: 1,
					Delay:    common.NewStaticDuration(15 * time.Millisecond),
					SkipTags: []string{"tier:expensive"},
				},
			}},
			mocks: func() {
				// Primary leg stays busy on primary-1 long enough for the
				// hedge leg to exhaust primary-2.
				ethCallMock("rpc1.localhost", 120*time.Millisecond, missingDataBody)
				ethCallMock("rpc2.localhost", 0, missingDataBody)
				countEthCalls("rpc3.localhost", &fb1Calls)
				ethCallMock("rpc3.localhost", 0, missingDataBody)
				countEthCalls("rpc4.localhost", &fb2Calls)
				ethCallMock("rpc4.localhost", 0, `{"jsonrpc":"2.0","id":1,"result":"0x4444"}`)
			},
		})

		escape := telemetry.MetricNetworkFallbackEscapeTotal.WithLabelValues("main", "evm:999", "eth_call")
		escapeBefore := promUtil.ToFloat64(escape)

		for i := 0; i < 3; i++ {
			result, err := forwardEthCall(t, ctx, network, i+1, "0x3e8")
			require.NoError(t, err, "iter %d: primary leg must still escalate to fallback-2 after filtered hedge failed", i)
			assert.Equal(t, "0x4444", result, "iter %d", i)
		}
		assert.GreaterOrEqual(t, fb2Calls.Load(), int64(3), "primary fallback escape must reach tagged fallback-2 on every request")
		assert.Equal(t, escapeBefore+3, promUtil.ToFloat64(escape), "fallback escape must fire once per request for the primary leg")
	})
}

func TestNetwork_HedgeSkipOnRetryAndStopOnFastFailure(t *testing.T) {
	t.Run("fast failing sweep with stopOnFastFailure + skipOnRetry does not sleep or amplify retries", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var up1Calls, up2Calls atomic.Int64
		makeFailSrv := func(counter *atomic.Int64) func(string, []json.RawMessage) (any, *jsonRpcErr) {
			return func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
				if method == "eth_call" {
					counter.Add(1)
					return nil, &jsonRpcErr{Code: -32000, Message: "transient server error"}
				}
				return "0x0", nil
			}
		}
		srv1, _ := startFakeEvmServer(t, makeFailSrv(&up1Calls))
		srv2, _ := startFakeEvmServer(t, makeFailSrv(&up2Calls))

		upCfgs := []*common.UpstreamConfig{
			{
				Id: "a-up1", Type: common.UpstreamTypeEvm, Endpoint: srv1.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
			{
				Id: "b-up2", Type: common.UpstreamTypeEvm, Endpoint: srv2.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
		}
		failsafe := []*common.FailsafeConfig{{
			MatchMethod: "eth_call",
			Retry: &common.RetryPolicyConfig{
				MaxAttempts: 3,
				Delay:       common.Duration(5 * time.Millisecond),
			},
			Hedge: &common.HedgePolicyConfig{
				MaxCount:          1,
				Delay:             common.NewStaticDuration(250 * time.Millisecond),
				SkipOnRetry:       true,
				StopOnFastFailure: true,
			},
		}}

		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, failsafe)
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001"},"latest"]}`))
		req.SetNetwork(network)

		start := time.Now()
		resp, err := network.Forward(ctx, req)
		elapsed := time.Since(start)
		require.Error(t, err)
		if resp != nil {
			resp.Release()
		}

		assert.Less(t, elapsed, 200*time.Millisecond,
			"stopOnFastFailure must return immediately to retry instead of sleeping 250ms per attempt")
		assert.Equal(t, int64(3), up1Calls.Load(), "3 retry attempts × 1 sweep = 3 calls on up1 (no hedge amplification)")
		assert.Equal(t, int64(3), up2Calls.Load(), "3 retry attempts × 1 sweep = 3 calls on up2 (no hedge amplification)")
		assert.Equal(t, int32(0), req.ExecState().NetworkHedges.Load(), "zero redundant hedges fired on fast-failing sweeps")
	})

	t.Run("skipOnRetry fires hedge on slow attempt 0 but does NOT fire hedge on slow retry attempt 1", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var up1Calls, up2Calls atomic.Int64
		srv1, _ := startFakeEvmServer(t, func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_call" {
				n := up1Calls.Add(1)
				if n == 1 {
					// Attempt 0 primary crosses 20ms hedge delay so attempt-0 hedge MUST fire, then fails.
					time.Sleep(55 * time.Millisecond)
					return nil, &jsonRpcErr{Code: -32000, Message: "attempt 0 slow failure"}
				}
				// Attempt 1 retry also crosses 20ms hedge delay, yet skipOnRetry must NOT fire a second hedge.
				time.Sleep(55 * time.Millisecond)
				return "0xretry-ok", nil
			}
			return "0x0", nil
		})
		srv2, _ := startFakeEvmServer(t, func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_call" {
				n := up2Calls.Add(1)
				if n == 1 {
					// Attempt 0 hedge leg runs and fails, forcing retry attempt 1.
					time.Sleep(45 * time.Millisecond)
					return nil, &jsonRpcErr{Code: -32000, Message: "attempt 0 hedge failure"}
				}
				return "0xshould-not-be-hedged", nil
			}
			return "0x0", nil
		})

		upCfgs := []*common.UpstreamConfig{
			{
				Id: "a-up1", Type: common.UpstreamTypeEvm, Endpoint: srv1.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
			{
				Id: "b-up2", Type: common.UpstreamTypeEvm, Endpoint: srv2.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
		}
		failsafe := []*common.FailsafeConfig{{
			MatchMethod: "eth_call",
			Retry: &common.RetryPolicyConfig{
				MaxAttempts: 2,
				Delay:       common.Duration(5 * time.Millisecond),
			},
			Hedge: &common.HedgePolicyConfig{
				MaxCount:    1,
				Delay:       common.NewStaticDuration(20 * time.Millisecond),
				SkipOnRetry: true,
			},
		}}

		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, failsafe)
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001"},"latest"]}`))
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		require.NoError(t, err)
		defer resp.Release()

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Equal(t, `"0xretry-ok"`, jrr.GetResultString(), "retry attempt 1 must wait for primary without firing a hedge to up2")
		assert.Equal(t, int32(1), req.ExecState().NetworkHedges.Load(), "attempt 0 must fire exactly 1 hedge; retry attempt 1 must fire 0")
	})

	t.Run("stopOnFastFailure does not abort recovery hedge on early non-sweep error when maxAttempts is 1", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		exec, err := NewNetworkExecutor(&common.NetworkFailsafeConfig{
			MatchMethod: "eth_call",
			Retry:       &common.RetryPolicyConfig{MaxAttempts: 1},
			Hedge: &common.HedgePolicyConfig{
				MaxCount:          1,
				Delay:             common.NewStaticDuration(20 * time.Millisecond),
				StopOnFastFailure: true,
			},
		}, &log.Logger, nil, nil, nil)
		require.NoError(t, err)

		var calls atomic.Int32
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001"},"latest"]}`))
		resp, err := exec.Run(ctx, req, nil, func(hctx context.Context, r *common.NormalizedRequest) (*common.NormalizedResponse, error) {
			calls.Add(1)
			if failsafe.HedgeAttemptIndex(hctx) == 0 {
				// Early non-sweep error (not ErrUpstreamsExhausted) must NOT trip StopWhenIdle.
				return nil, errors.New("early probe failure")
			}
			jrr := common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`"0x99"`), nil)
			return common.NewNormalizedResponse().WithRequest(r).WithJsonRpcResponse(jrr), nil
		})
		require.NoError(t, err, "scheduled recovery hedge must still fire on a non-sweep error")
		defer resp.Release()

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Equal(t, `"0x99"`, jrr.GetResultString())
		assert.Equal(t, int32(2), calls.Load(), "both primary and recovery hedge must execute")
	})
}

func TestNetwork_HedgeSkipTags_IntegrityAndRefusalSafety(t *testing.T) {
	t.Run("filtered hedge empty eth_getLogs does not bypass logsGate or cancel tagged primary", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var expCalls, cheapCalls atomic.Int64
		// a-exp (tier:expensive) is slow and returns real matching logs.
		gockWhole("http://a-exp.localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					if r.URL.Host != "a-exp.localhost" || !strings.Contains(util.SafeReadBody(r), `"eth_getLogs"`) {
						return false
					}
					expCalls.Add(1)
					return true
				}).
				Reply(200).
				Delay(120 * time.Millisecond).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":[{"blockNumber":"0x65","logIndex":"0x0"}]}`))
		})
		// b-cheap (untagged) answers empty [] immediately on the hedge leg.
		gockWhole("http://b-cheap.localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					if r.URL.Host != "b-cheap.localhost" || !strings.Contains(util.SafeReadBody(r), `"eth_getLogs"`) {
						return false
					}
					cheapCalls.Add(1)
					return true
				}).
				Reply(200).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":[]}`))
		})

		tip, ups := setupServedTipNetworkEvery(t, ctx, []servedTipFixture{
			{id: "a-exp", chainID: 123, latestBlock: 100, tags: []string{"tier:expensive"}},
			{id: "b-cheap", chainID: 123, latestBlock: 100},
		}, &common.EvmServedTipConfig{Quorum: common.ServedTipQuorumMajority}, headRefreshInterval, func(nc *common.NetworkConfig) {
			nc.Failsafe = []*common.FailsafeConfig{{
				MatchMethod: "eth_getLogs",
				Hedge: &common.HedgePolicyConfig{
					MaxCount: 1,
					Delay:    common.NewStaticDuration(15 * time.Millisecond),
					SkipTags: []string{"tier:expensive"},
				},
			}}
		})
		sampleBlockTime(t, tip)
		// Pin block 101 with a non-empty logsBloom synchronously in the tracker so
		// both upstreams reach latestBlock 101 and logsGate classifies 0x65 as LogsMaybe.
		hdr101 := fakeHeader(101, tipHash("b", 101), tipHash("a", 100), 1_700_000_101)
		hdr101["logsBloom"] = "0x" + strings.Repeat("ff", 256)
		raw101, err := json.Marshal(hdr101)
		require.NoError(t, err)
		sh101, err := evm.ParseSourceHeader(raw101)
		require.NoError(t, err)
		for _, u := range ups {
			require.Eventually(t, func() bool {
				tip.intake.Observe(evm.Observation{Upstream: u.Id(), Header: sh101, Kind: evm.HeaderPolled, SentAt: time.Now(), RecvAt: time.Now()})
				return u.EvmStatePoller().LatestBlock() >= 101
			}, 2*time.Second, 5*time.Millisecond)
		}
		evm.SyncTrackersForTest(tip.appCtx, tip)
		tip.cfg.Integrity = &common.IntegrityConfig{
			IntegritySettings: common.IntegritySettings{
				Level: "corroborated",
			},
		}

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x65","toBlock":"0x65"}]}`))
		resp, err := tip.Forward(ctx, req)
		require.NoError(t, err, "tagged primary must return real logs without being cancelled by filtered hedge []")
		defer resp.Release()

		jrr, err := resp.JsonRpcResponse(ctx)
		require.NoError(t, err)
		assert.Contains(t, jrr.GetResultString(), `"0x65"`, "caller must receive real logs from primary rather than uncorroborated [] from filtered hedge")
		assert.Equal(t, int64(1), expCalls.Load(), "tagged primary must be called only once (never probed by filtered hedge)")
		assert.Equal(t, int64(1), cheapCalls.Load(), "cheap hedge must have executed and been rejected by logsGate")
	})

	t.Run("filtered hedge second miss on unannounced band block does not spend shared refusal or cancel primary", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var expCalls, cheap1Calls, cheap2Calls atomic.Int64
		// a-exp (tier:expensive) is slow and returns the real unannounced band block 0x65.
		gockWhole("http://a-exp.localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					if r.URL.Host != "a-exp.localhost" || !strings.Contains(util.SafeReadBody(r), `"eth_getBlockByNumber"`) || !strings.Contains(util.SafeReadBody(r), `"0x65"`) {
						return false
					}
					expCalls.Add(1)
					return true
				}).
				Reply(200).
				Delay(140 * time.Millisecond).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":{"number":"0x65","hash":"0x270f"}}`))
		})
		// b-cheap-1 and c-cheap-2 both answer missing-data fast, causing the filtered
		// hedge leg to experience two misses while a-exp is still in flight.
		for _, tc := range []struct {
			id      string
			counter *atomic.Int64
		}{
			{"b-cheap-1", &cheap1Calls},
			{"c-cheap-2", &cheap2Calls},
		} {
			id, counter := tc.id, tc.counter
			gockWhole("http://"+id+".localhost", func(req *gock.Request) {
				req.Post("").
					Persist().
					Filter(func(r *http.Request) bool {
						if r.URL.Host != id+".localhost" || !strings.Contains(util.SafeReadBody(r), `"eth_getBlockByNumber"`) || !strings.Contains(util.SafeReadBody(r), `"0x65"`) {
							return false
						}
						counter.Add(1)
						return true
					}).
					Reply(200).
					JSON([]byte(missingDataBody))
			})
		}

		tip, _ := setupServedTipNetworkEvery(t, ctx, []servedTipFixture{
			{id: "a-exp", chainID: 123, latestBlock: 100, tags: []string{"tier:expensive"}},
			{id: "b-cheap-1", chainID: 123, latestBlock: 100},
			{id: "c-cheap-2", chainID: 123, latestBlock: 100},
		}, &common.EvmServedTipConfig{Quorum: common.ServedTipQuorumMajority}, headRefreshInterval, func(nc *common.NetworkConfig) {
			nc.Evm.ShortCircuitFutureBlocks = util.BoolPtr(true)
			nc.Failsafe = []*common.FailsafeConfig{{
				MatchMethod: "eth_getBlockByNumber",
				Hedge: &common.HedgePolicyConfig{
					MaxCount: 1,
					Delay:    common.NewStaticDuration(15 * time.Millisecond),
					SkipTags: []string{"tier:expensive"},
				},
			}}
		})
		sampleBlockTime(t, tip)

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["0x65",false]}`))
		resp, err := tip.Forward(ctx, req)
		require.NoError(t, err, "filtered hedge's second miss must not spend shared refusal or cancel primary")
		defer resp.Release()

		jrr, err := resp.JsonRpcResponse(ctx)
		require.NoError(t, err)
		assert.Contains(t, jrr.GetResultString(), `"0x270f"`, "primary leg must complete and return the block")
		assert.False(t, req.HeadRefusal().Spent(), "filtered hedge misses must not set shared HeadRefusal.answered")
		assert.Equal(t, int64(1), expCalls.Load())
		assert.Equal(t, int64(1), cheap1Calls.Load())
		assert.Equal(t, int64(1), cheap2Calls.Load())
	})

	t.Run("filtered hedge rejected raw null does not leak into LastValidResponse when tagged primary errors", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var expCalls, cheap1Calls, cheap2Calls atomic.Int64
		// a-exp (tier:expensive) is slow and fails with a server-side error.
		gockWhole("http://a-exp.localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					if r.URL.Host != "a-exp.localhost" || !strings.Contains(util.SafeReadBody(r), `"eth_getBlockByNumber"`) || !strings.Contains(util.SafeReadBody(r), `"0x65"`) {
						return false
					}
					expCalls.Add(1)
					return true
				}).
				Reply(500).
				Delay(120 * time.Millisecond).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"primary internal error"}}`))
		})
		// b-cheap-1 and c-cheap-2 return raw JSON null on their first call (from
		// the filtered hedge leg, so Upstream.Forward records them into
		// LastValidResponse before head refusal rejects them) and HTTP 500 on any
		// subsequent call (when the unfiltered primary leg sweeps after a-exp fails).
		for _, tc := range []struct {
			id      string
			counter *atomic.Int64
		}{
			{"b-cheap-1", &cheap1Calls},
			{"c-cheap-2", &cheap2Calls},
		} {
			id, counter := tc.id, tc.counter
			gockWhole("http://"+id+".localhost", func(req *gock.Request) {
				req.Post("").
					Times(1).
					Filter(func(r *http.Request) bool {
						if r.URL.Host != id+".localhost" || !strings.Contains(util.SafeReadBody(r), `"eth_getBlockByNumber"`) || !strings.Contains(util.SafeReadBody(r), `"0x65"`) {
							return false
						}
						counter.Add(1)
						return true
					}).
					Reply(200).
					JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":null}`))
			})
			gockWhole("http://"+id+".localhost", func(req *gock.Request) {
				req.Post("").
					Persist().
					Filter(func(r *http.Request) bool {
						if r.URL.Host != id+".localhost" || !strings.Contains(util.SafeReadBody(r), `"eth_getBlockByNumber"`) || !strings.Contains(util.SafeReadBody(r), `"0x65"`) {
							return false
						}
						counter.Add(1)
						return true
					}).
					Reply(500).
					JSON([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"cheap upstream error"}}`))
			})
		}

		tip, _ := setupServedTipNetworkEvery(t, ctx, []servedTipFixture{
			{id: "a-exp", chainID: 123, latestBlock: 100, tags: []string{"tier:expensive"}},
			{id: "b-cheap-1", chainID: 123, latestBlock: 100},
			{id: "c-cheap-2", chainID: 123, latestBlock: 100},
		}, &common.EvmServedTipConfig{Quorum: common.ServedTipQuorumMajority}, headRefreshInterval, func(nc *common.NetworkConfig) {
			nc.Evm.ShortCircuitFutureBlocks = util.BoolPtr(true)
			nc.Failsafe = []*common.FailsafeConfig{{
				MatchMethod: "eth_getBlockByNumber",
				Hedge: &common.HedgePolicyConfig{
					MaxCount: 1,
					Delay:    common.NewStaticDuration(15 * time.Millisecond),
					SkipTags: []string{"tier:expensive"},
				},
			}}
		})
		sampleBlockTime(t, tip)

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["0x65",false]}`))
		resp, err := tip.Forward(ctx, req)
		require.Error(t, err, "rejected filtered hedge raw null must not overwrite primary sweep errors via LastValidResponse")
		if resp != nil {
			resp.Release()
		}
		assert.Nil(t, req.LastValidResponse(), "filtered hedge rejected null must be cleared from LastValidResponse")
		assert.Equal(t, int64(1), expCalls.Load())
		assert.GreaterOrEqual(t, cheap1Calls.Load(), int64(1))
		assert.GreaterOrEqual(t, cheap2Calls.Load(), int64(1))
	})

	t.Run("logsProbe preserves same-provider re-ask when skipTags excludes no peer in routed pool", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		cheap1Srv, _ := startFakeEvmServer(t, func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			return "0x1", nil
		})
		cheap2Srv, _ := startFakeEvmServer(t, func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			return "0x1", nil
		})
		upCfgs := []*common.UpstreamConfig{
			{
				Id: "a-cheap", Type: common.UpstreamTypeEvm, Endpoint: cheap1Srv.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
			{
				Id: "b-cheap", Type: common.UpstreamTypeEvm, Endpoint: cheap2Srv.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
		}
		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, nil)
		// Seed a 1s block time so FreshnessWindow completes within ~1.5s.
		sampleBlockTime(t, network)

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x400","toBlock":"0x400"}]}`))
		req.SetNetwork(network)
		ups := network.upstreamsRegistry.GetNetworkUpstreams(ctx, network.networkId)
		asIface := make([]common.Upstream, len(ups))
		for i, u := range ups {
			asIface[i] = u
		}
		req.SetUpstreams(asIface)

		// Configure skipTags for a tag ("tier:expensive") absent from the routed pool.
		hedgeCtx := common.WithHedgeSkipTags(ctx, []string{"tier:expensive"})
		var reasked atomic.Int32
		resp, err := network.logsProbe(hedgeCtx, req, asIface[0], 1024, func(_ context.Context, v common.Upstream) (*common.NormalizedResponse, error) {
			if v.Id() == "b-cheap" {
				// Peer fails so logsProbe must wait out W and fall through to
				// the same-provider re-ask branch (late && out == 0).
				return nil, errors.New("peer probe failed")
			}
			if v.Id() == "a-cheap" {
				reasked.Add(1)
			}
			jrr := common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`[{"blockNumber":"0x400"}]`), nil)
			return common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(jrr).SetUpstream(v), nil
		})
		require.NoError(t, err, "when skipTags excludes no peer, logsProbe must preserve same-provider re-ask")
		require.NotNil(t, resp)
		defer resp.Release()
		assert.Equal(t, int32(1), reasked.Load(), "a-cheap must be re-asked once W elapses")
	})

	t.Run("stopOnFastFailure keeps recovery hedge on inconclusive null-tx-lookup on last attempt", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var prunedCalls, holderCalls atomic.Int64
		prunedSrv, _ := startFakeEvmServer(t, func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_getTransactionReceipt" {
				prunedCalls.Add(1)
				return nil, nil
			}
			return "0x0", nil
		})
		holderSrv, _ := startFakeEvmServer(t, func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_getTransactionReceipt" {
				if holderCalls.Add(1) == 1 {
					return nil, &jsonRpcErr{Code: -32000, Message: "transient upstream error"}
				}
				return map[string]any{"transactionHash": "0xdeadbeef", "blockNumber": "0x10"}, nil
			}
			return "0x0", nil
		})

		upCfgs := []*common.UpstreamConfig{
			{
				Id: "a-pruned", Type: common.UpstreamTypeEvm, Endpoint: prunedSrv.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
			{
				Id: "b-holder", Type: common.UpstreamTypeEvm, Endpoint: holderSrv.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
		}
		failsafe := []*common.FailsafeConfig{{
			MatchMethod: "eth_getTransactionReceipt",
			Retry:       &common.RetryPolicyConfig{MaxAttempts: 1},
			Hedge: &common.HedgePolicyConfig{
				MaxCount:          1,
				Delay:             common.NewStaticDuration(60 * time.Millisecond),
				StopOnFastFailure: true,
			},
		}}

		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, failsafe)
		network.cfg.Integrity = &common.IntegrityConfig{
			IntegritySettings: common.IntegritySettings{
				Checks: map[string]*common.IntegrityCheckConfig{
					integrity.NullTxLookup: {Enabled: util.BoolPtr(true)},
				},
			},
		}

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionReceipt","params":["0xdeadbeef"]}`))
		req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		require.NoError(t, err)
		defer resp.Release()

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Contains(t, jrr.GetResultString(), "0xdeadbeef", "recovery hedge must fire and recover receipt instead of turning inconclusive null into success")
		assert.GreaterOrEqual(t, holderCalls.Load(), int64(2), "holder upstream must be retried by the scheduled recovery hedge")
	})

	t.Run("stopOnFastFailure keeps recovery hedge on fast 503 sweep when maxAttempts is 1", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var upCalls atomic.Int64
		upSrv, _ := startFakeEvmServer(t, func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_call" {
				if upCalls.Add(1) == 1 {
					return nil, &jsonRpcErr{Code: -32000, Message: "temporary 503 failure"}
				}
				return "0xrecovered", nil
			}
			return "0x0", nil
		})

		upCfgs := []*common.UpstreamConfig{
			{
				Id: "a-up1", Type: common.UpstreamTypeEvm, Endpoint: upSrv.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
		}
		failsafe := []*common.FailsafeConfig{{
			MatchMethod: "eth_call",
			Retry:       &common.RetryPolicyConfig{MaxAttempts: 1},
			Hedge: &common.HedgePolicyConfig{
				MaxCount:          1,
				Delay:             common.NewStaticDuration(40 * time.Millisecond),
				StopOnFastFailure: true,
			},
		}}

		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, failsafe)
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001"},"latest"]}`))
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		require.NoError(t, err, "scheduled recovery hedge must fire on a fast retryable error when no retry attempt remains")
		defer resp.Release()

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Equal(t, `"0xrecovered"`, jrr.GetResultString())
		assert.Equal(t, int64(2), upCalls.Load())
	})

	t.Run("logsProbe when peer is excluded still re-asks allowed upstream for real logs but rejects empty re-ask", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		cheapSrv, _ := startFakeEvmServer(t, func(method string, _ []json.RawMessage) (any, *jsonRpcErr) { return "0x1", nil })
		expSrv, _ := startFakeEvmServer(t, func(method string, _ []json.RawMessage) (any, *jsonRpcErr) { return "0x1", nil })
		upCfgs := []*common.UpstreamConfig{
			{
				Id: "a-cheap", Type: common.UpstreamTypeEvm, Endpoint: cheapSrv.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
			{
				Id: "b-expensive", Type: common.UpstreamTypeEvm, Endpoint: expSrv.URL,
				Tags: []string{"tier:expensive"},
				Evm:  &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
		}
		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, nil)
		sampleBlockTime(t, network)

		ups := network.upstreamsRegistry.GetNetworkUpstreams(ctx, network.networkId)
		asIface := make([]common.Upstream, len(ups))
		for i, u := range ups {
			asIface[i] = u
		}
		hedgeCtx := common.WithHedgeSkipTags(ctx, []string{"tier:expensive"})

		// Case 1: re-asking allowed a-cheap after W returns non-empty logs -> accepted.
		req1 := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x400","toBlock":"0x400"}]}`))
		req1.SetNetwork(network)
		req1.SetUpstreams(asIface)
		resp1, err := network.logsProbe(hedgeCtx, req1, asIface[0], 1024, func(_ context.Context, v common.Upstream) (*common.NormalizedResponse, error) {
			require.Equal(t, "a-cheap", v.Id(), "must only re-ask allowed a-cheap, never b-expensive")
			jrr := common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`[{"blockNumber":"0x400"}]`), nil)
			return common.NewNormalizedResponse().WithRequest(req1).WithJsonRpcResponse(jrr).SetUpstream(v), nil
		})
		require.NoError(t, err, "non-empty logs from re-asking allowed upstream must be returned")
		require.NotNil(t, resp1)
		resp1.Release()

		// Case 2: re-asking allowed a-cheap still returns empty [] -> cleared from LVR and rejected.
		req2 := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":2,"method":"eth_getLogs","params":[{"fromBlock":"0x400","toBlock":"0x400"}]}`))
		req2.SetNetwork(network)
		req2.SetUpstreams(asIface)
		resp2, err := network.logsProbe(hedgeCtx, req2, asIface[0], 1024, func(c context.Context, v common.Upstream) (*common.NormalizedResponse, error) {
			require.Equal(t, "a-cheap", v.Id())
			jrr := common.MustNewJsonRpcResponseFromBytes([]byte(`2`), []byte(`[]`), nil)
			nr := common.NewNormalizedResponse().WithRequest(req2).WithJsonRpcResponse(jrr).SetUpstream(v)
			req2.SetLastValidResponse(c, nr)
			return nr, nil
		})
		require.Error(t, err, "uncorroborated empty re-ask with excluded tagged peer must be rejected")
		assert.Nil(t, resp2)
		assert.Nil(t, req2.LastValidResponse(), "rejected empty re-ask must be cleared from LastValidResponse")
	})

	t.Run("filtered hedge still claims fallback escape when all eligible fallbacks survive skipTags", func(t *testing.T) {
		t.Cleanup(util.ResetGock)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var fb1Calls atomic.Int64
		network, _, _ := setupFailoverFixture(t, ctx, failoverFixtureOpts{
			primaryLatest:  "0x3e8",
			fallbackLatest: "0x3e8",
			enableFailover: true,
			configure: func(cfgs []*common.UpstreamConfig) {
				unboundedAll(cfgs)
				// Neither fallback carries tier:expensive; only a routed primary does.
				cfgs[0].Tags = append(cfgs[0].Tags, "tier:expensive")
			},
			failsafe: []*common.FailsafeConfig{{
				MatchMethod: "eth_call",
				Hedge: &common.HedgePolicyConfig{
					MaxCount: 1,
					Delay:    common.NewStaticDuration(15 * time.Millisecond),
					SkipTags: []string{"tier:expensive"},
				},
			}},
			mocks: func() {
				// Primary leg stays busy on primary-1 for 300ms while hedge exhausts primary-2
				// and immediately escalates to cheap fallback-1.
				ethCallMock("rpc1.localhost", 300*time.Millisecond, missingDataBody)
				ethCallMock("rpc2.localhost", 0, missingDataBody)
				countEthCalls("rpc3.localhost", &fb1Calls)
				ethCallMock("rpc3.localhost", 0, `{"jsonrpc":"2.0","id":1,"result":"0x3333"}`)
				ethCallMock("rpc4.localhost", 0, missingDataBody)
			},
		})

		start := time.Now()
		result, err := forwardEthCall(t, ctx, network, 1, "0x3e8")
		elapsed := time.Since(start)
		require.NoError(t, err)
		assert.Equal(t, "0x3333", result)
		assert.Less(t, elapsed, 220*time.Millisecond, "hedge must race cheap fallback-1 immediately instead of waiting 300ms for primary-1")
		assert.GreaterOrEqual(t, fb1Calls.Load(), int64(1))
	})
}

func TestNetwork_LogsGateSuppressesOuterHedge(t *testing.T) {
	t.Run("suppresses outer hedge while logsProbe corroborates empty eth_getLogs", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var u1Calls, u2Calls, u3Calls atomic.Int64
		// u1 answers [] quickly and triggers logsGate/logsProbe.
		gockWhole("http://u1.localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					if r.URL.Host != "u1.localhost" || !strings.Contains(util.SafeReadBody(r), `"eth_getLogs"`) {
						return false
					}
					u1Calls.Add(1)
					return true
				}).
				Reply(200).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":[]}`))
		})
		// u2 corroborates [] after 150ms (> 50ms outer hedge delay, < logsProbe internal delay).
		gockWhole("http://u2.localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					if r.URL.Host != "u2.localhost" || !strings.Contains(util.SafeReadBody(r), `"eth_getLogs"`) {
						return false
					}
					u2Calls.Add(1)
					return true
				}).
				Reply(200).
				Delay(150 * time.Millisecond).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":[]}`))
		})
		// u3 must never be called because outer hedge is suppressed during logsProbe.
		gockWhole("http://u3.localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					if r.URL.Host != "u3.localhost" || !strings.Contains(util.SafeReadBody(r), `"eth_getLogs"`) {
						return false
					}
					u3Calls.Add(1)
					return true
				}).
				Reply(200).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":[]}`))
		})

		tip, ups := setupServedTipNetworkEvery(t, ctx, []servedTipFixture{
			{id: "u1", chainID: 123, latestBlock: 100},
			{id: "u2", chainID: 123, latestBlock: 100},
			{id: "u3", chainID: 123, latestBlock: 100},
		}, &common.EvmServedTipConfig{Quorum: common.ServedTipQuorumMajority}, headRefreshInterval, func(nc *common.NetworkConfig) {
			nc.Failsafe = []*common.FailsafeConfig{{
				MatchMethod: "eth_getLogs",
				Hedge: &common.HedgePolicyConfig{
					MaxCount: 1,
					Delay:    common.NewStaticDuration(50 * time.Millisecond),
				},
			}}
		})
		sampleBlockTime(t, tip)

		hdr101 := fakeHeader(101, tipHash("b", 101), tipHash("a", 100), 1_700_000_101)
		hdr101["logsBloom"] = "0x" + strings.Repeat("ff", 256)
		raw101, err := json.Marshal(hdr101)
		require.NoError(t, err)
		sh101, err := evm.ParseSourceHeader(raw101)
		require.NoError(t, err)
		for _, u := range ups {
			require.Eventually(t, func() bool {
				tip.intake.Observe(evm.Observation{Upstream: u.Id(), Header: sh101, Kind: evm.HeaderPolled, SentAt: time.Now(), RecvAt: time.Now()})
				return u.EvmStatePoller().LatestBlock() >= 101
			}, 2*time.Second, 5*time.Millisecond)
		}
		evm.SyncTrackersForTest(tip.appCtx, tip)
		tip.cfg.Integrity = &common.IntegrityConfig{
			IntegritySettings: common.IntegritySettings{
				Level: "corroborated",
			},
		}

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x65","toBlock":"0x65"}]}`))
		resp, err := tip.Forward(ctx, req)
		require.NoError(t, err)
		defer resp.Release()

		jrr, err := resp.JsonRpcResponse(ctx)
		require.NoError(t, err)
		assert.Equal(t, "[]", jrr.GetResultString())
		assert.Equal(t, "u2", resp.UpstreamId(), "logsProbe must still corroborate with second holder u2")
		assert.Equal(t, int64(1), u1Calls.Load(), "u1 called once for primary eth_getLogs")
		assert.Equal(t, int64(1), u2Calls.Load(), "u2 called once by logsProbe for corroboration")
		assert.Equal(t, int64(0), u3Calls.Load(), "u3 must receive zero calls because outer hedge was suppressed")
		assert.Equal(t, 0, req.ExecState().Snapshot().NetworkHedges, "zero outer hedges must fire during logsProbe")
	})

	t.Run("still fires outer hedge when primary is slow before entering logsGate", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var u1Calls, u2Calls atomic.Int64
		gockWhole("http://u1.localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					if r.URL.Host != "u1.localhost" || !strings.Contains(util.SafeReadBody(r), `"eth_getLogs"`) {
						return false
					}
					u1Calls.Add(1)
					return true
				}).
				Reply(200).
				Delay(150 * time.Millisecond).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":[{"blockNumber":"0x65","logIndex":"0x0"}]}`))
		})
		gockWhole("http://u2.localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					if r.URL.Host != "u2.localhost" || !strings.Contains(util.SafeReadBody(r), `"eth_getLogs"`) {
						return false
					}
					u2Calls.Add(1)
					return true
				}).
				Reply(200).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":[{"blockNumber":"0x65","logIndex":"0x0"}]}`))
		})

		tip, ups := setupServedTipNetworkEvery(t, ctx, []servedTipFixture{
			{id: "u1", chainID: 123, latestBlock: 100},
			{id: "u2", chainID: 123, latestBlock: 100},
		}, &common.EvmServedTipConfig{Quorum: common.ServedTipQuorumMajority}, headRefreshInterval, func(nc *common.NetworkConfig) {
			nc.Failsafe = []*common.FailsafeConfig{{
				MatchMethod: "eth_getLogs",
				Hedge: &common.HedgePolicyConfig{
					MaxCount: 1,
					Delay:    common.NewStaticDuration(20 * time.Millisecond),
				},
			}}
		})
		sampleBlockTime(t, tip)

		hdr101 := fakeHeader(101, tipHash("b", 101), tipHash("a", 100), 1_700_000_101)
		hdr101["logsBloom"] = "0x" + strings.Repeat("ff", 256)
		raw101, err := json.Marshal(hdr101)
		require.NoError(t, err)
		sh101, err := evm.ParseSourceHeader(raw101)
		require.NoError(t, err)
		for _, u := range ups {
			require.Eventually(t, func() bool {
				tip.intake.Observe(evm.Observation{Upstream: u.Id(), Header: sh101, Kind: evm.HeaderPolled, SentAt: time.Now(), RecvAt: time.Now()})
				return u.EvmStatePoller().LatestBlock() >= 101
			}, 2*time.Second, 5*time.Millisecond)
		}
		evm.SyncTrackersForTest(tip.appCtx, tip)
		tip.cfg.Integrity = &common.IntegrityConfig{
			IntegritySettings: common.IntegritySettings{
				Level: "corroborated",
			},
		}

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x65","toBlock":"0x65"}]}`))
		resp, err := tip.Forward(ctx, req)
		require.NoError(t, err)
		defer resp.Release()

		assert.Equal(t, "u2", resp.UpstreamId(), "slow primary before logsGate must still hedge to u2")
		assert.Equal(t, int64(1), u1Calls.Load())
		assert.Equal(t, int64(1), u2Calls.Load())
		assert.Equal(t, 1, req.ExecState().Snapshot().NetworkHedges)
	})

	t.Run("suppresses outer hedge on literal JSON null eth_getLogs entering logsProbe", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var u1Calls, u2Calls, u3Calls atomic.Int64
		// Both u1 and u2 answer literal null on primary sweep, triggering post-sweep
		// logsGate/logsProbe; u2 then answers [] during logsProbe after 150ms (> 50ms outer hedge).
		gockWhole("http://u1.localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					if r.URL.Host != "u1.localhost" || !strings.Contains(util.SafeReadBody(r), `"eth_getLogs"`) {
						return false
					}
					u1Calls.Add(1)
					return true
				}).
				Reply(200).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":null}`))
		})
		gockWhole("http://u2.localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					if r.URL.Host != "u2.localhost" || !strings.Contains(util.SafeReadBody(r), `"eth_getLogs"`) {
						return false
					}
					n := u2Calls.Add(1)
					return n == 1
				}).
				Reply(200).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":null}`))
		})
		gockWhole("http://u2.localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					if r.URL.Host != "u2.localhost" || !strings.Contains(util.SafeReadBody(r), `"eth_getLogs"`) {
						return false
					}
					return u2Calls.Load() >= 1
				}).
				Reply(200).
				Delay(150 * time.Millisecond).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":[]}`))
		})
		gockWhole("http://u3.localhost", func(req *gock.Request) {
			req.Post("").
				Persist().
				Filter(func(r *http.Request) bool {
					if r.URL.Host != "u3.localhost" || !strings.Contains(util.SafeReadBody(r), `"eth_getLogs"`) {
						return false
					}
					u3Calls.Add(1)
					return true
				}).
				Reply(200).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":null}`))
		})

		tip, ups := setupServedTipNetworkEvery(t, ctx, []servedTipFixture{
			{id: "u1", chainID: 123, latestBlock: 100},
			{id: "u2", chainID: 123, latestBlock: 100},
			{id: "u3", chainID: 123, latestBlock: 100},
		}, &common.EvmServedTipConfig{Quorum: common.ServedTipQuorumMajority}, headRefreshInterval, func(nc *common.NetworkConfig) {
			nc.Failsafe = []*common.FailsafeConfig{{
				MatchMethod: "eth_getLogs",
				Hedge: &common.HedgePolicyConfig{
					MaxCount: 1,
					Delay:    common.NewStaticDuration(50 * time.Millisecond),
				},
			}}
		})
		sampleBlockTime(t, tip)

		hdr101 := fakeHeader(101, tipHash("b", 101), tipHash("a", 100), 1_700_000_101)
		hdr101["logsBloom"] = "0x" + strings.Repeat("ff", 256)
		raw101, err := json.Marshal(hdr101)
		require.NoError(t, err)
		sh101, err := evm.ParseSourceHeader(raw101)
		require.NoError(t, err)
		for _, u := range ups {
			require.Eventually(t, func() bool {
				tip.intake.Observe(evm.Observation{Upstream: u.Id(), Header: sh101, Kind: evm.HeaderPolled, SentAt: time.Now(), RecvAt: time.Now()})
				return u.EvmStatePoller().LatestBlock() >= 101
			}, 2*time.Second, 5*time.Millisecond)
		}
		evm.SyncTrackersForTest(tip.appCtx, tip)
		tip.cfg.Integrity = &common.IntegrityConfig{
			IntegritySettings: common.IntegritySettings{
				Level: "corroborated",
			},
		}

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x65","toBlock":"0x65"}]}`))
		resp, err := tip.Forward(ctx, req)
		require.NoError(t, err)
		defer resp.Release()

		jrr, err := resp.JsonRpcResponse(ctx)
		require.NoError(t, err)
		assert.Equal(t, "[]", jrr.GetResultString())
		assert.Equal(t, 0, req.ExecState().Snapshot().NetworkHedges, "zero outer hedges must fire during post-sweep null logsProbe")
	})

	t.Run("StopOnFastFailure preserves recovery hedge when NullTxLookupOn is false and no retries remain", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var u1Calls atomic.Int64
		u1Srv, _ := startFakeEvmServer(t, func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_getTransactionReceipt" {
				if u1Calls.Add(1) == 1 {
					return nil, nil
				}
				return map[string]any{"transactionHash": "0x" + strings.Repeat("aa", 32), "blockNumber": "0x1", "status": "0x1"}, nil
			}
			return "0x10", nil
		})
		upCfgs := []*common.UpstreamConfig{
			{
				Id: "a-u1", Type: common.UpstreamTypeEvm, Endpoint: u1Srv.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
		}
		// NullTxLookup integrity is off (no Integrity config), MaxAttempts=1 (no outer retries),
		// so StopOnFastFailure must NOT abort before the 60ms recovery hedge can retry.
		failsafeCfg := []*common.FailsafeConfig{{
			MatchMethod: "eth_getTransactionReceipt",
			Retry: &common.RetryPolicyConfig{
				MaxAttempts: 1,
			},
			Hedge: &common.HedgePolicyConfig{
				MaxCount:          1,
				Delay:             common.NewStaticDuration(60 * time.Millisecond),
				StopOnFastFailure: true,
			},
		}}
		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, failsafeCfg)
		network.cfg.Integrity = &common.IntegrityConfig{
			IntegritySettings: common.IntegritySettings{
				Checks: map[string]*common.IntegrityCheckConfig{
					"nullTxLookup": {Enabled: util.BoolPtr(false)},
				},
			},
		}
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionReceipt","params":["0x` + strings.Repeat("aa", 32) + `"]}`))
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		require.NoError(t, err)
		defer resp.Release()

		jrr, err := resp.JsonRpcResponse(ctx)
		require.NoError(t, err)
		assert.False(t, jrr.IsNullResult(), "scheduled recovery hedge must run when NullTxLookupOn is false and no retries remain")
		assert.Equal(t, int64(2), u1Calls.Load())
		assert.Equal(t, 1, req.ExecState().Snapshot().NetworkHedges)
	})
}

func TestNetwork_DisabledCustomTracerFailsOverWithoutAutoIgnore(t *testing.T) {
	t.Run("fails over once for custom tracer without ignoring built-in callTracer", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var u1Calls, u2Calls atomic.Int64
		u1Srv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
			if method == "debug_traceBlockByNumber" {
				u1Calls.Add(1)
				if len(params) >= 2 && strings.Contains(string(params[1]), "callTracer") {
					return []any{map[string]any{"result": map[string]any{"type": "CALL"}}}, nil
				}
				return nil, &jsonRpcErr{Code: -32612, Message: "Custom tracers are disabled by default"}
			}
			return "0x1", nil
		})
		u2Srv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
			if method == "debug_traceBlockByNumber" {
				u2Calls.Add(1)
				return []any{map[string]any{"result": map[string]any{"custom": true}}}, nil
			}
			return "0x1", nil
		})

		upCfgs := []*common.UpstreamConfig{
			{
				Id: "a-u1", Type: common.UpstreamTypeEvm, Endpoint: u1Srv.URL,
				AutoIgnoreUnsupportedMethods: util.BoolPtr(true),
				Evm:                          &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
			{
				Id: "b-u2", Type: common.UpstreamTypeEvm, Endpoint: u2Srv.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
		}
		failsafeCfg := []*common.FailsafeConfig{{
			MatchMethod: "*",
			Retry:       &common.RetryPolicyConfig{MaxAttempts: 3},
			Hedge: &common.HedgePolicyConfig{
				MaxCount:          1,
				Delay:             common.NewStaticDuration(200 * time.Millisecond),
				StopOnFastFailure: true,
			},
		}}

		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, failsafeCfg)

		// Custom JS tracer fails over cleanly in one sweep from a-u1 to b-u2.
		customReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"debug_traceBlockByNumber","params":["0x1",{"tracer":"{}"}]}`))
		customReq.SetNetwork(network)
		resp, err := network.Forward(ctx, customReq)
		require.NoError(t, err)
		defer resp.Release()
		assert.Equal(t, "b-u2", resp.UpstreamId())
		assert.Equal(t, int64(1), u1Calls.Load(), "a-u1 must only be called once for disabled custom tracer")
		assert.Equal(t, int64(1), u2Calls.Load())

		// Give any hypothetical async IgnoreMethod goroutine time to settle, then verify built-in callTracer still routes to a-u1.
		time.Sleep(25 * time.Millisecond)
		builtinReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":2,"method":"debug_traceBlockByNumber","params":["0x1",{"tracer":"callTracer"}]}`))
		builtinReq.SetNetwork(network)
		resp2, err := network.Forward(ctx, builtinReq)
		require.NoError(t, err)
		defer resp2.Release()
		assert.Equal(t, "a-u1", resp2.UpstreamId(), "a-u1 must still serve built-in callTracer after rejecting custom tracer")
		assert.Equal(t, int64(2), u1Calls.Load())
	})

	t.Run("stops immediately without retrying or hedging when every upstream disables custom tracers", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var u1Calls, u2Calls atomic.Int64
		makeDisabledSrv := func(counter *atomic.Int64) string {
			srv, _ := startFakeEvmServer(t, func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
				if method == "debug_traceBlockByNumber" {
					counter.Add(1)
					return nil, &jsonRpcErr{Code: -32612, Message: "Custom tracers are disabled by default"}
				}
				return "0x1", nil
			})
			return srv.URL
		}

		upCfgs := []*common.UpstreamConfig{
			{
				Id: "a-u1", Type: common.UpstreamTypeEvm, Endpoint: makeDisabledSrv(&u1Calls),
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
			{
				Id: "b-u2", Type: common.UpstreamTypeEvm, Endpoint: makeDisabledSrv(&u2Calls),
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
		}
		failsafeCfg := []*common.FailsafeConfig{{
			MatchMethod: "*",
			Retry:       &common.RetryPolicyConfig{MaxAttempts: 3},
			Hedge: &common.HedgePolicyConfig{
				MaxCount:          1,
				Delay:             common.NewStaticDuration(500 * time.Millisecond),
				StopOnFastFailure: true,
			},
		}}

		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, failsafeCfg)
		start := time.Now()
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"debug_traceBlockByNumber","params":["0x1",{"tracer":"{}"}]}`))
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		elapsed := time.Since(start)
		require.Error(t, err)
		assert.Nil(t, resp)
		assert.Equal(t, int64(1), u1Calls.Load(), "a-u1 must never be re-asked across retries or hedges")
		assert.Equal(t, int64(1), u2Calls.Load(), "b-u2 must never be re-asked across retries or hedges")
		assert.Less(t, elapsed, 300*time.Millisecond, "must exit immediately without waiting for 500ms hedge timer")
	})
}

func TestNetwork_LogsProbe_DeprioritizeTags(t *testing.T) {
	newDeprioNetwork := func(t *testing.T, ctx context.Context, deprioParam string, heads map[string]string) (*Network, map[string]common.Upstream) {
		t.Helper()
		headOf := func(id string) string {
			if h, ok := heads[id]; ok && h != "" {
				return h
			}
			return "0x400"
		}
		mkSrv := func(id string) string {
			h := headOf(id)
			srv, _ := startFakeEvmServerWithHeads(t, h, h, func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
				return "0x1", nil
			})
			return srv.URL
		}
		upCfgs := []*common.UpstreamConfig{
			{
				Id: "a-primary", Type: common.UpstreamTypeEvm, Endpoint: mkSrv("a-primary"),
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
			{
				Id: "b-expensive", Type: common.UpstreamTypeEvm, Endpoint: mkSrv("b-expensive"),
				Tags: []string{"tier:expensive"},
				Evm:  &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
			{
				Id: "c-cheap-1", Type: common.UpstreamTypeEvm, Endpoint: mkSrv("c-cheap-1"),
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
			{
				Id: "d-cheap-2", Type: common.UpstreamTypeEvm, Endpoint: mkSrv("d-cheap-2"),
				Tags: []string{"tier:free"},
				Evm:  &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
		}
		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, nil)
		network.cfg.Integrity = &common.IntegrityConfig{
			IntegritySettings: common.IntegritySettings{
				Checks: map[string]*common.IntegrityCheckConfig{
					integrity.GetLogsEmptyGate: {
						Enabled: util.BoolPtr(true),
						Params:  map[string]string{"deprioritizeTags": deprioParam},
					},
				},
			},
		}
		sampleBlockTime(t, network)
		ups := network.upstreamsRegistry.GetNetworkUpstreams(ctx, network.networkId)
		byID := make(map[string]common.Upstream, len(ups))
		for _, u := range ups {
			byID[u.Id()] = u
		}
		require.Len(t, byID, 4)
		return network, byID
	}

	t.Run("deprioritizeUpstreamsByTags performs stable partition, wildcard matching, multi-tag relative order, and true no-alloc fast path", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		_, byID := newDeprioNetwork(t, ctx, "tier:expensive", nil)

		orig := []common.Upstream{byID["a-primary"], byID["b-expensive"], byID["c-cheap-1"], byID["d-cheap-2"]}
		got := deprioritizeUpstreamsByTags(orig, []string{"tier:expensive"})
		assert.Equal(t, []string{"a-primary", "c-cheap-1", "d-cheap-2", "b-expensive"}, []string{got[0].Id(), got[1].Id(), got[2].Id(), got[3].Id()})
		// Original slice must not be mutated.
		assert.Equal(t, "b-expensive", orig[1].Id())

		// Wildcard pattern tested against UNORDERED orig proves wildcard matching actually reorders.
		// Both b-expensive (tier:expensive) and d-cheap-2 (tier:free) match "tier:*", preserving relative order.
		gotWild := deprioritizeUpstreamsByTags(orig, []string{"tier:*"})
		assert.Equal(t, []string{"a-primary", "c-cheap-1", "b-expensive", "d-cheap-2"}, []string{gotWild[0].Id(), gotWild[1].Id(), gotWild[2].Id(), gotWild[3].Id()})

		// Multi-tag unordered set preserves original selector order among deferred peers (b-expensive ahead of d-cheap-2).
		gotMulti := deprioritizeUpstreamsByTags(orig, []string{"tier:free", "tier:expensive"})
		assert.Equal(t, []string{"a-primary", "c-cheap-1", "b-expensive", "d-cheap-2"}, []string{gotMulti[0].Id(), gotMulti[1].Id(), gotMulti[2].Id(), gotMulti[3].Id()})

		// Already-ordered slice returns the exact same backing array (true pointer identity via assert.Same).
		gotNoAlloc := deprioritizeUpstreamsByTags(got, []string{"tier:expensive"})
		assert.Same(t, &got[0], &gotNoAlloc[0], "already-ordered slice must return input slice without allocating")
	})

	t.Run("probes cheaper holder first and never calls tier:expensive when cheap peer agrees", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		network, byID := newDeprioNetwork(t, ctx, "tier:expensive", map[string]string{
			"a-primary":   "0x400",
			"b-expensive": "0x400",
			"c-cheap-1":   "0x400",
			"d-cheap-2":   "0x400",
		})

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x400","toBlock":"0x400"}]}`))
		req.SetNetwork(network)
		// Selection order places b-expensive ahead of c-cheap-1 and d-cheap-2 (e.g. prepaid fill).
		req.SetUpstreams([]common.Upstream{byID["a-primary"], byID["b-expensive"], byID["c-cheap-1"], byID["d-cheap-2"]})

		probed := make(chan string, 8)
		resp, err := network.logsProbe(ctx, req, byID["a-primary"], 1024, func(_ context.Context, v common.Upstream) (*common.NormalizedResponse, error) {
			probed <- v.Id()
			jrr := common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`[]`), nil)
			return common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(jrr).SetUpstream(v), nil
		})
		require.NoError(t, err)
		require.NotNil(t, resp)
		defer resp.Release()
		close(probed)

		var ids []string
		for id := range probed {
			ids = append(ids, id)
		}
		assert.Equal(t, []string{"c-cheap-1"}, ids, "logsProbe must corroborate on cheaper peer first and make 0 calls to b-expensive")
		assert.Equal(t, "c-cheap-1", resp.UpstreamId())
	})

	t.Run("cheap peer returning logs settles maybe_found without touching tier:expensive", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		network, byID := newDeprioNetwork(t, ctx, "tier:expensive", map[string]string{
			"a-primary":   "0x400",
			"b-expensive": "0x400",
			"c-cheap-1":   "0x400",
			"d-cheap-2":   "0x400",
		})

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x400","toBlock":"0x400"}]}`))
		req.SetNetwork(network)
		req.SetUpstreams([]common.Upstream{byID["a-primary"], byID["b-expensive"], byID["c-cheap-1"], byID["d-cheap-2"]})

		probed := make(chan string, 8)
		resp, err := network.logsProbe(ctx, req, byID["a-primary"], 1024, func(_ context.Context, v common.Upstream) (*common.NormalizedResponse, error) {
			probed <- v.Id()
			jrr := common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`[{"blockNumber":"0x400"}]`), nil)
			return common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(jrr).SetUpstream(v), nil
		})
		require.NoError(t, err)
		require.NotNil(t, resp)
		defer resp.Release()
		close(probed)

		var ids []string
		for id := range probed {
			ids = append(ids, id)
		}
		assert.Equal(t, []string{"c-cheap-1"}, ids)
		assert.Equal(t, common.ResultPresent, resp.ResultPresence(ctx))
	})

	t.Run("falls back immediately to tier:expensive when cheaper peers do not hold block", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		network, byID := newDeprioNetwork(t, ctx, "tier:expensive", map[string]string{
			"a-primary":   "0x400",
			"b-expensive": "0x400",
			"c-cheap-1":   "0x3e8", // 1000: lags behind 1024
			"d-cheap-2":   "0x3e8", // 1000: lags behind 1024
		})

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x400","toBlock":"0x400"}]}`))
		req.SetNetwork(network)
		req.SetUpstreams([]common.Upstream{byID["a-primary"], byID["b-expensive"], byID["c-cheap-1"], byID["d-cheap-2"]})

		probed := make(chan string, 8)
		start := time.Now()
		resp, err := network.logsProbe(ctx, req, byID["a-primary"], 1024, func(_ context.Context, v common.Upstream) (*common.NormalizedResponse, error) {
			probed <- v.Id()
			jrr := common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`[]`), nil)
			return common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(jrr).SetUpstream(v), nil
		})
		elapsed := time.Since(start)
		require.NoError(t, err)
		require.NotNil(t, resp)
		defer resp.Release()
		close(probed)

		var ids []string
		for id := range probed {
			ids = append(ids, id)
		}
		assert.Equal(t, []string{"b-expensive"}, ids, "must fall through immediately to tier:expensive when cheap peers lag")
		assert.Less(t, elapsed, 200*time.Millisecond, "fallback to expensive holder must not wait on lagging cheap peers")
	})

	t.Run("falls back to tier:expensive when cheaper peers error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		network, byID := newDeprioNetwork(t, ctx, "tier:expensive", map[string]string{
			"a-primary":   "0x400",
			"b-expensive": "0x400",
			"c-cheap-1":   "0x400",
			"d-cheap-2":   "0x400",
		})

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x400","toBlock":"0x400"}]}`))
		req.SetNetwork(network)
		req.SetUpstreams([]common.Upstream{byID["a-primary"], byID["b-expensive"], byID["c-cheap-1"], byID["d-cheap-2"]})

		probed := make(chan string, 8)
		resp, err := network.logsProbe(ctx, req, byID["a-primary"], 1024, func(_ context.Context, v common.Upstream) (*common.NormalizedResponse, error) {
			probed <- v.Id()
			if v.Id() != "b-expensive" {
				return nil, errors.New("cheap peer transient error")
			}
			jrr := common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`[]`), nil)
			return common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(jrr).SetUpstream(v), nil
		})
		require.NoError(t, err)
		require.NotNil(t, resp)
		defer resp.Release()
		close(probed)

		var ids []string
		for id := range probed {
			ids = append(ids, id)
		}
		assert.Equal(t, []string{"c-cheap-1", "d-cheap-2", "b-expensive"}, ids, "must exhaust cheap holders first then fall back to b-expensive")
		assert.Equal(t, "b-expensive", resp.UpstreamId())
	})

	t.Run("falls through to tier:expensive via logsHedgeDelay when cheap peer stalls", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		network, byID := newDeprioNetwork(t, ctx, "tier:expensive", map[string]string{
			"a-primary":   "0x400",
			"b-expensive": "0x400",
			"c-cheap-1":   "0x400",
			"d-cheap-2":   "0x3e8", // lags behind 1024 so only c-cheap-1 and b-expensive hold 1024
		})

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x400","toBlock":"0x400"}]}`))
		req.SetNetwork(network)
		req.SetUpstreams([]common.Upstream{byID["a-primary"], byID["b-expensive"], byID["c-cheap-1"], byID["d-cheap-2"]})

		probed := make(chan string, 8)
		cheapDone := make(chan struct{})
		resp, err := network.logsProbe(ctx, req, byID["a-primary"], 1024, func(c context.Context, v common.Upstream) (*common.NormalizedResponse, error) {
			if v.Id() == "c-cheap-1" {
				defer close(cheapDone)
				probed <- v.Id()
				// Stall until canceled so logsHedgeDelay fires and falls through to b-expensive.
				<-c.Done()
				return nil, c.Err()
			}
			probed <- v.Id()
			jrr := common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`[]`), nil)
			return common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(jrr).SetUpstream(v), nil
		})
		require.NoError(t, err)
		require.NotNil(t, resp)
		defer resp.Release()
		select {
		case <-cheapDone:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for canceled cheap probe goroutine to exit")
		}
		close(probed)

		var ids []string
		for id := range probed {
			ids = append(ids, id)
		}
		assert.Equal(t, []string{"c-cheap-1", "b-expensive"}, ids, "stalling cheap peer must hedge into b-expensive after logsHedgeDelay")
		assert.Equal(t, "b-expensive", resp.UpstreamId())
	})

	t.Run("filtered hedge skipTags still excludes tagged peers and preserves maybe_filtered_skip", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		network, byID := newDeprioNetwork(t, ctx, "tier:expensive", map[string]string{
			"a-primary":   "0x400",
			"b-expensive": "0x400",
			"c-cheap-1":   "0x3e8", // 1000: lags behind 1024
			"d-cheap-2":   "0x3e8", // 1000: lags behind 1024
		})

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x400","toBlock":"0x400"}]}`))
		req.SetNetwork(network)
		req.SetUpstreams([]common.Upstream{byID["a-primary"], byID["b-expensive"], byID["c-cheap-1"], byID["d-cheap-2"]})

		hedgeCtx := common.WithHedgeSkipTags(ctx, []string{"tier:expensive"})
		probed := make(chan string, 8)
		resp, err := network.logsProbe(hedgeCtx, req, byID["a-primary"], 1024, func(_ context.Context, v common.Upstream) (*common.NormalizedResponse, error) {
			probed <- v.Id()
			jrr := common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`[]`), nil)
			return common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(jrr).SetUpstream(v), nil
		})
		require.Error(t, err, "filtered hedge leg with excluded tier:expensive peer must return maybe_filtered_skip instead of winning with empty []")
		assert.True(t, common.HasErrorCode(err, common.ErrCodeNoUpstreamsLeftToSelect), "expected ErrCodeNoUpstreamsLeftToSelect, got: %v", err)
		assert.Contains(t, err.Error(), "filtered hedge leg could not corroborate empty eth_getLogs")
		assert.Nil(t, resp)
		assert.Nil(t, req.LastValidResponse(), "rejected empty re-ask must not linger in LastValidResponse")
		close(probed)

		var ids []string
		for id := range probed {
			ids = append(ids, id)
		}
		assert.NotContains(t, ids, "b-expensive", "filtered hedge leg must never probe excluded tier:expensive peer")
	})
}

func TestLogsEmptyGateTrustTags(t *testing.T) {
	setup := func(t *testing.T, ctx context.Context, u1Block, u2Block, u3Block int64, trustTags string) (*Network, []common.Upstream) {
		t.Helper()
		// Start fixtures at block 100 so the poller does not pin a zero-bloom mock
		// header at block 101 before intake observes hdr101 (non-zero bloom).
		tip, ups := setupServedTipNetworkEvery(t, ctx, []servedTipFixture{
			{id: "u1", chainID: 123, latestBlock: 100, tags: []string{"logs:atomic-with-head"}},
			{id: "u2", chainID: 123, latestBlock: 100},
			{id: "u3", chainID: 123, latestBlock: 100},
		}, &common.EvmServedTipConfig{Quorum: common.ServedTipQuorumMajority}, headRefreshInterval, nil)
		sampleBlockTime(t, tip)
		tip.PinUpstreamOrderForTest("u1", "u2", "u3")

		hash101 := tipHash("b", 101)
		hdr101 := fakeHeader(101, hash101, tipHash("a", 100), 1_700_000_101)
		hdr101["logsBloom"] = "0x" + strings.Repeat("ff", 256)
		raw101, err := json.Marshal(hdr101)
		require.NoError(t, err)
		sh101, err := evm.ParseSourceHeader(raw101)
		require.NoError(t, err)

		ct := tip.laneTracker("")
		require.NotNil(t, ct)
		targetByID := map[string]int64{"u1": u1Block, "u2": u2Block, "u3": u3Block}
		for _, u := range ups {
			if targetByID[u.Id()] >= 101 {
				require.Eventually(t, func() bool {
					tip.intake.Observe(evm.Observation{Upstream: u.Id(), Header: sh101, Kind: evm.HeaderPolled, SentAt: time.Now(), RecvAt: time.Now()})
					evm.SyncTrackersForTest(tip.appCtx, tip)
					_, held := ct.HeaderByHash(hash101)
					return held && tip.holdsBlock(u, 101)
				}, 2*time.Second, 10*time.Millisecond)
			}
		}

		tip.cfg.Integrity = &common.IntegrityConfig{
			IntegritySettings: common.IntegritySettings{
				Checks: map[string]*common.IntegrityCheckConfig{
					"getLogsEmptyGate": {
						Enabled: util.BoolPtr(true),
						Params:  map[string]string{"trustTags": trustTags},
					},
				},
			},
		}
		out := make([]common.Upstream, len(ups))
		for i, u := range ups {
			out[i] = u
		}
		return tip, out
	}

	t.Run("trusts explicit empty [] from tagged upstream holding block without probing peers", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var u1Calls, u2Calls, u3Calls atomic.Int64
		gockWhole("http://u1.localhost", func(req *gock.Request) {
			req.Post("").Persist().
				Filter(func(r *http.Request) bool {
					if r.URL.Host != "u1.localhost" || !strings.Contains(util.SafeReadBody(r), `"eth_getLogs"`) {
						return false
					}
					u1Calls.Add(1)
					return true
				}).
				Reply(200).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":[]}`))
		})
		for _, pair := range []struct {
			host  string
			count *atomic.Int64
		}{{"u2.localhost", &u2Calls}, {"u3.localhost", &u3Calls}} {
			p := pair
			gockWhole("http://"+p.host, func(req *gock.Request) {
				req.Post("").Persist().
					Filter(func(r *http.Request) bool {
						if r.URL.Host != p.host || !strings.Contains(util.SafeReadBody(r), `"eth_getLogs"`) {
							return false
						}
						p.count.Add(1)
						return true
					}).
					Reply(200).
					JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":[]}`))
			})
		}

		tip, _ := setup(t, ctx, 101, 101, 101, "logs:atomic-with-head")
		beforeTrusted := promUtil.ToFloat64(telemetry.CounterHandle(telemetry.MetricLogsEmptyGateTotal, tip.projectId, tip.Label(), "trusted"))
		beforeAgreed := promUtil.ToFloat64(telemetry.CounterHandle(telemetry.MetricLogsEmptyGateTotal, tip.projectId, tip.Label(), "maybe_agreed"))

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x65","toBlock":"0x65"}]}`))
		resp, err := tip.Forward(ctx, req)
		require.NoError(t, err)
		defer resp.Release()

		jrr, err := resp.JsonRpcResponse(ctx)
		require.NoError(t, err)
		assert.Equal(t, "[]", jrr.GetResultString())
		assert.Equal(t, "u1", resp.UpstreamId())
		assert.Equal(t, int64(1), u1Calls.Load())
		assert.Equal(t, int64(0), u2Calls.Load(), "trusted upstream holding block must not probe peer u2")
		assert.Equal(t, int64(0), u3Calls.Load(), "trusted upstream holding block must not probe peer u3")
		assert.Equal(t, beforeTrusted+1, promUtil.ToFloat64(telemetry.CounterHandle(telemetry.MetricLogsEmptyGateTotal, tip.projectId, tip.Label(), "trusted")))
		assert.Equal(t, beforeAgreed, promUtil.ToFloat64(telemetry.CounterHandle(telemetry.MetricLogsEmptyGateTotal, tip.projectId, tip.Label(), "maybe_agreed")))
	})

	t.Run("does not trust tagged upstream whose verified head lags queried block", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var u1Calls, u2Calls atomic.Int64
		gockWhole("http://u1.localhost", func(req *gock.Request) {
			req.Post("").Persist().
				Filter(func(r *http.Request) bool {
					if r.URL.Host != "u1.localhost" || !strings.Contains(util.SafeReadBody(r), `"eth_getLogs"`) {
						return false
					}
					u1Calls.Add(1)
					return true
				}).
				Reply(200).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":[]}`))
		})
		gockWhole("http://u2.localhost", func(req *gock.Request) {
			req.Post("").Persist().
				Filter(func(r *http.Request) bool {
					if r.URL.Host != "u2.localhost" || !strings.Contains(util.SafeReadBody(r), `"eth_getLogs"`) {
						return false
					}
					u2Calls.Add(1)
					return true
				}).
				Reply(200).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":[{"blockNumber":"0x65","logIndex":"0x0"}]}`))
		})

		tip, ups := setup(t, ctx, 100, 101, 101, "logs:atomic-with-head")
		var u1, u2 common.Upstream
		for _, u := range ups {
			switch u.Id() {
			case "u1":
				u1 = u
			case "u2":
				u2 = u
			}
		}
		require.NotNil(t, u1)
		require.NotNil(t, u2)
		// Allow u1 (at head 100) to answer block 101 directly so logsGate judges u1's [] when !holdsBlock(u1, 101).
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x65","toBlock":"0x65"}]}`))
		req.SetNetwork(tip)
		req.SetUpstreams(ups)
		toBlock, maybe := tip.logsGate(ctx, req, u1, false, true)
		assert.True(t, maybe, "tagged upstream whose head is below block 101 must NOT be trusted")
		assert.Equal(t, int64(101), toBlock)
		assert.False(t, tip.holdsBlock(u1, 101))
		assert.True(t, tip.holdsBlock(u2, 101))
		_ = u1Calls
		_ = u2Calls
	})

	t.Run("does not trust literal JSON null from tagged upstream holding block", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var u1Calls, u2Calls atomic.Int64
		gockWhole("http://u1.localhost", func(req *gock.Request) {
			req.Post("").Persist().
				Filter(func(r *http.Request) bool {
					if r.URL.Host != "u1.localhost" || !strings.Contains(util.SafeReadBody(r), `"eth_getLogs"`) {
						return false
					}
					u1Calls.Add(1)
					return true
				}).
				Reply(200).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":null}`))
		})
		gockWhole("http://u2.localhost", func(req *gock.Request) {
			req.Post("").Persist().
				Filter(func(r *http.Request) bool {
					if r.URL.Host != "u2.localhost" || !strings.Contains(util.SafeReadBody(r), `"eth_getLogs"`) {
						return false
					}
					u2Calls.Add(1)
					return true
				}).
				Reply(200).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":[{"blockNumber":"0x65","logIndex":"0x0"}]}`))
		})

		tip, _ := setup(t, ctx, 101, 101, 101, "logs:atomic-with-head")
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x65","toBlock":"0x65"}]}`))
		resp, err := tip.Forward(ctx, req)
		require.NoError(t, err)
		defer resp.Release()

		assert.Equal(t, common.ResultPresent, resp.ResultPresence(ctx), "literal JSON null from tagged upstream must not be trusted as empty []")
		assert.Equal(t, "u2", resp.UpstreamId())
		assert.Equal(t, int64(1), u1Calls.Load())
		assert.Equal(t, int64(1), u2Calls.Load())
	})

	t.Run("still runs logsProbe on untagged failover peer returning empty []", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var u1Calls, u2Calls, u3Calls atomic.Int64
		// Tagged primary u1 errors out so failover lands on untagged peer u2.
		gockWhole("http://u1.localhost", func(req *gock.Request) {
			req.Post("").Persist().
				Filter(func(r *http.Request) bool {
					if r.URL.Host != "u1.localhost" || !strings.Contains(util.SafeReadBody(r), `"eth_getLogs"`) {
						return false
					}
					u1Calls.Add(1)
					return true
				}).
				Reply(500).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"temporary error"}}`))
		})
		// Untagged failover peer u2 returns false empty [].
		gockWhole("http://u2.localhost", func(req *gock.Request) {
			req.Post("").Persist().
				Filter(func(r *http.Request) bool {
					if r.URL.Host != "u2.localhost" || !strings.Contains(util.SafeReadBody(r), `"eth_getLogs"`) {
						return false
					}
					u2Calls.Add(1)
					return true
				}).
				Reply(200).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":[]}`))
		})
		// Peer u3 holds the real log and settles maybe_found.
		gockWhole("http://u3.localhost", func(req *gock.Request) {
			req.Post("").Persist().
				Filter(func(r *http.Request) bool {
					if r.URL.Host != "u3.localhost" || !strings.Contains(util.SafeReadBody(r), `"eth_getLogs"`) {
						return false
					}
					u3Calls.Add(1)
					return true
				}).
				Reply(200).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":[{"blockNumber":"0x65","logIndex":"0x0"}]}`))
		})

		tip, _ := setup(t, ctx, 101, 101, 101, "logs:atomic-with-head")
		beforeFound := promUtil.ToFloat64(telemetry.CounterHandle(telemetry.MetricLogsEmptyGateTotal, tip.projectId, tip.Label(), "maybe_found"))

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x65","toBlock":"0x65"}]}`))
		resp, err := tip.Forward(ctx, req)
		require.NoError(t, err)
		defer resp.Release()

		assert.Equal(t, common.ResultPresent, resp.ResultPresence(ctx), "untagged failover peer must still run logsProbe and recover real logs")
		assert.Equal(t, "u3", resp.UpstreamId())
		assert.GreaterOrEqual(t, u1Calls.Load(), int64(1))
		assert.Equal(t, int64(1), u2Calls.Load())
		assert.Equal(t, int64(1), u3Calls.Load())
		assert.Equal(t, beforeFound+1, promUtil.ToFloat64(telemetry.CounterHandle(telemetry.MetricLogsEmptyGateTotal, tip.projectId, tip.Label(), "maybe_found")))
	})

	t.Run("does not trust unknown blockHash because block is head+1 and not held", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		unknownHash := tipHash("e", 102)
		for _, host := range []string{"u1.localhost", "u2.localhost", "u3.localhost"} {
			h := host
			gockWhole("http://"+h, func(req *gock.Request) {
				req.Post("").Persist().
					Filter(func(r *http.Request) bool {
						return r.URL.Host == h && strings.Contains(util.SafeReadBody(r), `"eth_getBlockByHash"`)
					}).
					Reply(200).
					JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":null}`))
			})
		}

		tip, ups := setup(t, ctx, 101, 101, 101, "logs:atomic-with-head")
		var u1 common.Upstream
		for _, u := range ups {
			if u.Id() == "u1" {
				u1 = u
			}
		}
		require.NotNil(t, u1)
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"blockHash":"` + unknownHash + `"}]}`))
		req.SetNetwork(tip)
		req.SetUpstreams(ups)
		toBlock, maybe := tip.logsGate(ctx, req, u1, false, true)
		assert.True(t, maybe, "unknown blockHash resolves to head+1 which u1 does not hold, so trustTags must not accept []")
		assert.Equal(t, int64(102), toBlock)
		assert.False(t, tip.holdsBlock(u1, 102))
	})

	t.Run("does not trust tagged upstream on orphan fork after unfinalized reorg until canonical vote catches up", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		tip, ups := setupServedTipNetworkEvery(t, ctx, []servedTipFixture{
			{id: "u1", chainID: 123, latestBlock: 100, tags: []string{"logs:atomic-with-head"}},
			{id: "u2", chainID: 123, latestBlock: 100},
			{id: "u3", chainID: 123, latestBlock: 100},
		}, &common.EvmServedTipConfig{Quorum: common.ServedTipQuorumMajority}, headRefreshInterval, nil)
		sampleBlockTime(t, tip)
		tip.PinUpstreamOrderForTest("u1", "u2", "u3")

		// Pin common ancestor 100 first, then fork height 101:
		// u1 votes on orphan 101_A, while majority (u2, u3) pins canonical 101_B.
		hash100 := tipHash("a", 100)
		hash101Orphan := tipHash("d", 101)
		hash101Canon := tipHash("b", 101)
		mkSH := func(num uint64, h, parent string, ts uint64) evm.SourceHeader {
			hdr := fakeHeader(num, h, parent, ts)
			hdr["logsBloom"] = "0x" + strings.Repeat("ff", 256)
			raw, err := json.Marshal(hdr)
			require.NoError(t, err)
			sh, err := evm.ParseSourceHeader(raw)
			require.NoError(t, err)
			return sh
		}
		sh100 := mkSH(100, hash100, tipHash("a", 99), 1_700_000_100)
		sh101Orphan := mkSH(101, hash101Orphan, hash100, 1_700_000_101)
		sh101Canon := mkSH(101, hash101Canon, hash100, 1_700_000_102)

		ct := tip.laneTracker("")
		require.NotNil(t, ct)
		for _, u := range ups {
			tip.intake.Observe(evm.Observation{Upstream: u.Id(), Header: sh100, Kind: evm.HeaderPolled, SentAt: time.Now(), RecvAt: time.Now()})
		}
		evm.SyncTrackersForTest(tip.appCtx, tip)

		require.Eventually(t, func() bool {
			tip.intake.Observe(evm.Observation{Upstream: "u1", Header: sh101Orphan, Kind: evm.HeaderPolled, SentAt: time.Now(), RecvAt: time.Now()})
			tip.intake.Observe(evm.Observation{Upstream: "u2", Header: sh101Canon, Kind: evm.HeaderPolled, SentAt: time.Now(), RecvAt: time.Now()})
			tip.intake.Observe(evm.Observation{Upstream: "u3", Header: sh101Canon, Kind: evm.HeaderPolled, SentAt: time.Now(), RecvAt: time.Now()})
			evm.SyncTrackersForTest(tip.appCtx, tip)
			hdr, ok := ct.HeaderAt(101)
			return ok && strings.EqualFold(hdr.Hash, hash101Canon) && ct.HoldsCanonical("u2", 101, "")
		}, 2*time.Second, 10*time.Millisecond)

		tip.cfg.Integrity = &common.IntegrityConfig{
			IntegritySettings: common.IntegritySettings{
				Checks: map[string]*common.IntegrityCheckConfig{
					"getLogsEmptyGate": {
						Enabled: util.BoolPtr(true),
						Params:  map[string]string{"trustTags": "logs:atomic-with-head"},
					},
				},
			},
		}

		var u1 common.Upstream
		outUps := make([]common.Upstream, len(ups))
		for i, u := range ups {
			outUps[i] = u
			if u.Id() == "u1" {
				u1 = u
			}
		}
		require.NotNil(t, u1)

		// While u1 sits on orphan 101_A, neither holdsBlock nor HoldsCanonical accepts u1.
		assert.False(t, ct.HoldsCanonical("u1", 101, ""), "orphan-fork voter must not satisfy HoldsCanonical")
		assert.False(t, tip.holdsBlock(u1, 101), "forked voter must not satisfy holdsBlock above fork point")

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x65","toBlock":"0x65"}]}`))
		req.SetNetwork(tip)
		req.SetUpstreams(outUps)
		toBlock, maybe := tip.logsGate(ctx, req, u1, false, true)
		assert.True(t, maybe, "orphan-fork tagged upstream must still run logsProbe")
		assert.Equal(t, int64(101), toBlock)

		// Once u1 catches up to canonical 101_B, trustTags accepts [] again.
		require.Eventually(t, func() bool {
			tip.intake.Observe(evm.Observation{Upstream: "u1", Header: sh101Canon, Kind: evm.HeaderPolled, SentAt: time.Now(), RecvAt: time.Now()})
			evm.SyncTrackersForTest(tip.appCtx, tip)
			return ct.HoldsCanonical("u1", 101, "") && tip.holdsBlock(u1, 101)
		}, 2*time.Second, 10*time.Millisecond)

		toBlock, maybe = tip.logsGate(ctx, req, u1, false, true)
		assert.False(t, maybe, "once u1 votes on undisputed canonical 101_B, trustTags accepts []")
		assert.Equal(t, int64(0), toBlock)
	})

	t.Run("does not trust orphan blockHash even when tagged upstream holds canonical spine", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		tip, ups := setup(t, ctx, 101, 101, 101, "logs:atomic-with-head")
		ct := tip.laneTracker("")
		require.NotNil(t, ct)
		hash101Canon := tipHash("b", 101)
		hash101Orphan := tipHash("c", 101)
		hdrOrphan := fakeHeader(101, hash101Orphan, tipHash("a", 100), 1_700_000_101)
		hdrOrphan["logsBloom"] = "0x" + strings.Repeat("ff", 256)
		rawOrphan, err := json.Marshal(hdrOrphan)
		require.NoError(t, err)
		ct.Observe("u2", rawOrphan, false)
		evm.SyncTrackersForTest(tip.appCtx, tip)
		_, held := ct.HeaderByHash(hash101Orphan)
		require.True(t, held, "orphan header should be held in tracker for hash lookup")

		var u1 common.Upstream
		for _, u := range ups {
			if u.Id() == "u1" {
				u1 = u
			}
		}
		require.NotNil(t, u1)

		assert.True(t, ct.HoldsCanonical("u1", 101, hash101Canon))
		assert.False(t, ct.HoldsCanonical("u1", 101, hash101Orphan))

		reqOrphan := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"blockHash":"` + hash101Orphan + `"}]}`))
		reqOrphan.SetNetwork(tip)
		reqOrphan.SetUpstreams(ups)
		toBlock, maybe := tip.logsGate(ctx, reqOrphan, u1, false, true)
		assert.True(t, maybe, "orphan blockHash must not be trusted via canonical spine vote")
		assert.Equal(t, int64(101), toBlock)

		reqCanon := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":2,"method":"eth_getLogs","params":[{"blockHash":"` + hash101Canon + `"}]}`))
		reqCanon.SetNetwork(tip)
		reqCanon.SetUpstreams(ups)
		toBlock, maybe = tip.logsGate(ctx, reqCanon, u1, false, true)
		assert.False(t, maybe, "canonical pinned blockHash should be trusted when u1 voted on canonical spine")
		assert.Equal(t, int64(0), toBlock)
	})

	t.Run("does not trust tagged upstream with number-only head and no canonical hash vote", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// u2 and u3 pin 101_B; u1 never submits a hash vote for 101 (stays at 100 in ChainTracker)
		// but its state poller reports latestBlock=101 (number-only).
		tip, ups := setup(t, ctx, 100, 101, 101, "logs:atomic-with-head")
		var u1 common.Upstream
		for _, u := range ups {
			if u.Id() == "u1" {
				u1 = u
			}
		}
		require.NotNil(t, u1)
		eu1, ok := u1.(common.EvmUpstream)
		require.True(t, ok)
		eu1.EvmStatePoller().SuggestLatestBlock(101, time.Now())
		require.True(t, tip.holdsBlock(u1, 101), "number-only head satisfies holdsBlock")
		require.False(t, tip.laneTracker("").HoldsCanonical("u1", 101, ""), "number-only head must NOT satisfy HoldsCanonical")

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x65","toBlock":"0x65"}]}`))
		req.SetNetwork(tip)
		req.SetUpstreams(ups)
		toBlock, maybe := tip.logsGate(ctx, req, u1, false, true)
		assert.True(t, maybe, "tagged upstream without canonical hash vote at block 101 must still run logsProbe")
		assert.Equal(t, int64(101), toBlock)
	})
}
