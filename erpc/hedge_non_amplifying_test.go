package erpc

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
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

	t.Run("skipOnRetry still hedges attempt 0 but does not hedge retry attempt 1", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var up1Calls, up2Calls atomic.Int64
		srv1, _ := startFakeEvmServer(t, func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_call" {
				n := up1Calls.Add(1)
				if n == 1 {
					// Attempt 0 fails immediately -> triggers retry attempt 1.
					return nil, &jsonRpcErr{Code: -32000, Message: "transient error"}
				}
				// Attempt 1 is slower than hedge delay (15ms), yet skipOnRetry must NOT fire a hedge!
				time.Sleep(60 * time.Millisecond)
				return "0xretry-ok", nil
			}
			return "0x0", nil
		})
		srv2, _ := startFakeEvmServer(t, func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_call" {
				n := up2Calls.Add(1)
				if n == 1 {
					return nil, &jsonRpcErr{Code: -32000, Message: "transient error"}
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
				MaxCount:          1,
				Delay:             common.NewStaticDuration(15 * time.Millisecond),
				SkipOnRetry:       true,
				StopOnFastFailure: true,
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
		assert.Equal(t, int64(2), up1Calls.Load())
		assert.Equal(t, int64(1), up2Calls.Load(), "up2 must only be hit on attempt 0 sweep, NOT hedged on retry attempt 1")
		assert.Equal(t, int32(0), req.ExecState().NetworkHedges.Load())
	})
}
