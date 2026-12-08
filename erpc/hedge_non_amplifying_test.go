package erpc

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/telemetry"
	"github.com/erpc/erpc/util"
	promUtil "github.com/prometheus/client_golang/prometheus/testutil"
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
}
