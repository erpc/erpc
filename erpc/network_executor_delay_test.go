package erpc

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func emptyArrayResponseForDelay(t *testing.T) *common.NormalizedResponse {
	t.Helper()
	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockReceipts","params":["0x1"]}`))
	jrr, err := common.NewJsonRpcResponse(1, []interface{}{}, nil)
	require.NoError(t, err)
	return common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(jrr)
}

// Empty-result retries reuse the SAME dynamic block-time delay the block-unavailable
// path uses (EMA block time × BlockUnavailableDelayMultiplier) — there is no separate
// per-policy multiplier. A not-yet-visible block/tx typically appears within ~one
// block, so this waits about that long instead of a hand-tuned constant.
func TestNetworkExecutor_ComputeDelay_EmptyResultUsesDynamicBlockTimeDelay(t *testing.T) {
	cfg := &common.NetworkFailsafeConfig{
		Retry: &common.RetryPolicyConfig{
			MaxAttempts: 2,
			// EmptyResultDelay deliberately unset: the dynamic block-time delay must drive it.
		},
	}
	e := &networkExecutor{
		cfg:                          cfg,
		method:                       "*",
		dynamicBlockUnavailableDelay: func() time.Duration { return 1600 * time.Millisecond }, // e.g. 2s block × 0.8
	}
	resp := emptyArrayResponseForDelay(t)
	got := e.computeDelay(context.Background(), resp.Request(), resp, nil, 0)
	assert.Equal(t, 1600*time.Millisecond, got,
		"empty-result delay must reuse the dynamic block-time delay (block-unavailable mechanism)")
}

// Before the block-time estimate warms up (dynamic delay returns 0), the fixed
// per-policy EmptyResultDelay is used as the fallback.
func TestNetworkExecutor_ComputeDelay_EmptyResultFallsBackToFixed(t *testing.T) {
	cfg := &common.NetworkFailsafeConfig{
		Retry: &common.RetryPolicyConfig{
			MaxAttempts:      2,
			EmptyResultDelay: common.Duration(500 * time.Millisecond),
		},
	}
	e := &networkExecutor{
		cfg:                          cfg,
		method:                       "*",
		dynamicBlockUnavailableDelay: func() time.Duration { return 0 }, // not warmed up
	}
	resp := emptyArrayResponseForDelay(t)
	got := e.computeDelay(context.Background(), resp.Request(), resp, nil, 0)
	assert.Equal(t, 500*time.Millisecond, got,
		"with block time unknown, fall back to fixed EmptyResultDelay")
}

// The single "data not available yet" cap (EmptyResultMaxAttempts) bounds
// block-unavailable and missing-data retries too — not just plain empty results —
// so every not-ready path gets the same one-retry treatment, decoupled from
// MaxAttempts (which governs genuine-error failover).
func TestNetworkExecutor_ShouldRetry_DataUnavailableSharesOneCap(t *testing.T) {
	cfg := &common.NetworkFailsafeConfig{
		Retry: &common.RetryPolicyConfig{
			MaxAttempts:            6, // error-failover ceiling, intentionally higher
			EmptyResultMaxAttempts: 2, // one original + one retry for "not available yet"
		},
	}
	e := &networkExecutor{cfg: cfg, method: "*"}

	bu := common.NewErrUpstreamBlockUnavailable("up1", 100, 99, 50)
	md := common.NewErrEndpointMissingData(errors.New("empty"), nil)

	// First attempt (0): retry fires for both.
	ctx := context.Background()
	assert.Equal(t, "block_unavailable", e.shouldRetryWithReason(ctx, nil, nil, bu, 0))
	assert.Equal(t, "missing_data", e.shouldRetryWithReason(ctx, nil, nil, md, 0))

	// Second attempt (1): the shared cap stops both, even though MaxAttempts=6.
	assert.Equal(t, "", e.shouldRetryWithReason(ctx, nil, nil, bu, 1),
		"block_unavailable must respect EmptyResultMaxAttempts, not MaxAttempts")
	assert.Equal(t, "", e.shouldRetryWithReason(ctx, nil, nil, md, 1),
		"missing_data must respect EmptyResultMaxAttempts, not MaxAttempts")
}

// The former separate BlockUnavailableDelay was merged into EmptyResultDelay, so a
// block-unavailable retry falls back to EmptyResultDelay before block-time warms up.
// ErrUpstreamsExhausted where every cause is -32004 (all providers returned
// "block not available") must retry as missing_data. Before the fix, HasErrorCode
// walking the cause chain matched ErrCodeEndpointMissingData first, hit the
// RetryEmpty=false gate, and returned "" — blocking the retry entirely.
func TestNetworkExecutor_ShouldRetry_ExhaustedAllMissingDataRetries(t *testing.T) {
	cfg := &common.NetworkFailsafeConfig{
		Retry: &common.RetryPolicyConfig{MaxAttempts: 3},
	}
	e := &networkExecutor{cfg: cfg, method: "*"}

	md1 := common.NewErrEndpointMissingData(errors.New("-32004 upstream 1"), nil)
	md2 := common.NewErrEndpointMissingData(errors.New("-32004 upstream 2"), nil)
	exhausted := common.NewErrUpstreamsExhaustedWithCause(errors.Join(md1, md2))

	ctx := context.Background()
	assert.Equal(t, "missing_data", e.shouldRetryWithReason(ctx, nil, nil, exhausted, 0),
		"all-missing ErrUpstreamsExhausted must retry as missing_data")

	// Production: directiveDefaults is nil for Solana, so directives are never set.
	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"getBlock","params":[]}`))
	assert.Equal(t, "missing_data", e.shouldRetryWithReason(ctx, req, nil, exhausted, 0),
		"nil directives must not block all-missing ErrUpstreamsExhausted retry")
}

func TestNetworkExecutor_ComputeDelay_BlockUnavailableUsesEmptyResultDelay(t *testing.T) {
	cfg := &common.NetworkFailsafeConfig{
		Retry: &common.RetryPolicyConfig{
			MaxAttempts:      2,
			EmptyResultDelay: common.Duration(700 * time.Millisecond),
		},
	}
	e := &networkExecutor{
		cfg:                          cfg,
		method:                       "*",
		dynamicBlockUnavailableDelay: func() time.Duration { return 0 }, // not warmed up
	}
	bu := common.NewErrUpstreamBlockUnavailable("up1", 100, 99, 50)
	got := e.computeDelay(context.Background(), nil, nil, bu, 0)
	assert.Equal(t, 700*time.Millisecond, got,
		"block-unavailable fallback now uses the unified EmptyResultDelay")
}

// permMissingData builds a MissingData error flagged permanent (SVM
// -32007/-32009: skipped/authoritatively-absent slot).
func permMissingData(msg string) error {
	md := common.NewErrEndpointMissingData(errors.New(msg), nil)
	md.(*common.ErrEndpointMissingData).WithPermanentMissingData(true)
	return md
}

// When every exhausted cause is a PERMANENT skipped/absent slot, the
// cross-provider sweep already ran and no wait-and-retry can change the verdict,
// so shouldRetryWithReason must surface it now (""). EmptyResultMaxAttempts is
// set HIGH (5) at attempt 0 so a "" proves the permanent short-circuit — not the
// cap. Pins the `if permanent { return "" }` branch in network_executor.go.
func TestNetworkExecutor_ShouldRetry_ExhaustedAllPermanentSkipsIsTerminal(t *testing.T) {
	cfg := &common.NetworkFailsafeConfig{
		Retry: &common.RetryPolicyConfig{MaxAttempts: 6, EmptyResultMaxAttempts: 5},
	}
	e := &networkExecutor{cfg: cfg, method: "*"}

	exhausted := common.NewErrUpstreamsExhaustedWithCause(
		errors.Join(permMissingData("-32007 up1"), permMissingData("-32007 up2")))

	ctx := context.Background()
	assert.Equal(t, "", e.shouldRetryWithReason(ctx, nil, nil, exhausted, 0),
		"all-permanent skipped slots must short-circuit despite high EmptyResultMaxAttempts")

	// Production shape: Solana leaves directives nil (directiveDefaults nil), so
	// the nil-directive path must not resurrect the killed retry either.
	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"getBlock","params":[]}`))
	assert.Equal(t, "", e.shouldRetryWithReason(ctx, req, nil, exhausted, 0),
		"nil directives must not revive a retry the permanent short-circuit killed")
}

// One TRANSIENT sibling among the exhausted causes still warrants the wait: a
// not-yet-indexed block may materialize, so the whole set keeps retrying. Guards
// the ALL-permanent loop against collapsing to ANY-permanent.
func TestNetworkExecutor_ShouldRetry_ExhaustedMixedStillRetries(t *testing.T) {
	cfg := &common.NetworkFailsafeConfig{
		Retry: &common.RetryPolicyConfig{MaxAttempts: 6, EmptyResultMaxAttempts: 5},
	}
	e := &networkExecutor{cfg: cfg, method: "*"}

	transient := common.NewErrEndpointMissingData(errors.New("-32004 not indexed yet"), nil)
	exhausted := common.NewErrUpstreamsExhaustedWithCause(
		errors.Join(permMissingData("-32007 skipped"), transient))

	assert.Equal(t, "missing_data", e.shouldRetryWithReason(context.Background(), nil, nil, exhausted, 0),
		"a transient sibling means a wait-retry can still surface the block")
}

// A SINGLE permanent MissingData (non-exhausted path) short-circuits to "" too,
// while a single TRANSIENT one still retries. Pins the
// `if IsPermanentlyMissingData(err) { return "" }` branch and guards it against
// swallowing transient missing-data.
func TestNetworkExecutor_ShouldRetry_SinglePermanentIsTerminal(t *testing.T) {
	cfg := &common.NetworkFailsafeConfig{
		Retry: &common.RetryPolicyConfig{MaxAttempts: 6, EmptyResultMaxAttempts: 5},
	}
	e := &networkExecutor{cfg: cfg, method: "*"}

	ctx := context.Background()
	assert.Equal(t, "", e.shouldRetryWithReason(ctx, nil, nil, permMissingData("-32009 authoritative skip"), 0),
		"a single permanent skip surfaces now; no wait-retry can change it")

	transient := common.NewErrEndpointMissingData(errors.New("-32004 not indexed yet"), nil)
	assert.Equal(t, "missing_data", e.shouldRetryWithReason(ctx, nil, nil, transient, 0),
		"a single transient MissingData must still retry (wait-and-retry may surface it)")
}

// Pruned nodes skip the block (ErrUpstreamRequestSkipped wrapping
// ErrUpstreamBlockUnavailable) while the archive fails with a retryable 503.
// Waiting a block cannot make the skips serveable, so the retry must neither
// take the block_unavailable reason nor the block-time delay.
func TestNetworkExecutor_PrunedBlockSkipsDoNotWaitForChain(t *testing.T) {
	cfg := &common.NetworkFailsafeConfig{
		Retry: &common.RetryPolicyConfig{MaxAttempts: 2, EmptyResultMaxAttempts: 2},
	}
	e := &networkExecutor{
		cfg:                          cfg,
		method:                       "*",
		dynamicBlockUnavailableDelay: func() time.Duration { return 500 * time.Millisecond },
	}
	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["0x1",false]}`))

	pruned := func(id string) error {
		return common.NewErrUpstreamRequestSkipped(common.NewErrUpstreamBlockUnavailable(id, 1, 1000, 990), id)
	}
	archive := common.NewErrEndpointServerSideException(common.NewErrJsonRpcExceptionInternal(0, common.JsonRpcErrorServerSideException, "archive down", nil, nil), nil, 503)
	exhausted := common.NewErrUpstreamsExhaustedWithCause(errors.Join(pruned("node1"), pruned("node2"), archive))

	ctx := context.Background()
	assert.Equal(t, "retryable_error", e.shouldRetryWithReason(ctx, req, nil, exhausted, 0))
	assert.Equal(t, time.Duration(0), e.computeDelay(ctx, req, nil, exhausted, 0),
		"pruned-block skips must not wait for the chain")
}

// One upstream that is merely behind the head still warrants the catch-up wait,
// even when its siblings skipped the block as pruned.
func TestNetworkExecutor_LaggingSiblingStillWaitsForChain(t *testing.T) {
	cfg := &common.NetworkFailsafeConfig{
		Retry: &common.RetryPolicyConfig{MaxAttempts: 2, EmptyResultMaxAttempts: 2},
	}
	e := &networkExecutor{
		cfg:                          cfg,
		method:                       "*",
		dynamicBlockUnavailableDelay: func() time.Duration { return 500 * time.Millisecond },
	}
	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["0x3e9",false]}`))

	pruned := common.NewErrUpstreamRequestSkipped(common.NewErrUpstreamBlockUnavailable("node1", 1001, 1000, 990), "node1")
	behind := common.NewErrUpstreamBlockUnavailable("node2", 1001, 1000, 990)
	exhausted := common.NewErrUpstreamsExhaustedWithCause(errors.Join(pruned, behind))

	ctx := context.Background()
	assert.Equal(t, "block_unavailable", e.shouldRetryWithReason(ctx, req, nil, exhausted, 0))
	assert.Equal(t, 500*time.Millisecond, e.computeDelay(ctx, req, nil, exhausted, 0))
}

// End-to-end dispatch verification for PR #1677:
//  1. Malformed -32602 "invalid argument" (including when an unrelated selector
//     is "safe") stops upstream retry, network retry, failover sweep, and hedging
//     at a single upstream call.
//  2. Specific "invalid params" and generic unrecognized -32602 do not sweep
//     remaining upstreams when network retry and hedge are disabled, while arity
//     rejections ("too many arguments", "missing value for required argument")
//     stay on the generic -32602 retryable path for mixed-signature fleets.
//  3. Provider-specific block-selector compatibility rejections (EIP-1898 object
//     selectors, bare 32-byte block hashes, nested eth_getLogs block tags, and
//     non-allowlisted methods like debug_storageRangeAt) fail over immediately
//     to a compatible upstream even with no network retry policy.
func TestNetwork_InvalidArgumentDispatchBoundary(t *testing.T) {
	t.Run("malformed invalid argument stops upstream retry, network retry, and hedge even with safe tag", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var up1Calls, up2Calls atomic.Int64
		srv1, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_call" {
				up1Calls.Add(1)
				return nil, &jsonRpcErr{Code: -32602, Message: "invalid argument 0: hex string has length 3, want 40 for common.Address"}
			}
			return "0x0", nil
		})
		srv2, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_call" {
				up2Calls.Add(1)
				return nil, &jsonRpcErr{Code: -32602, Message: "invalid argument 0: hex string has length 3, want 40 for common.Address"}
			}
			return "0x0", nil
		})

		upFailsafe := []*common.FailsafeConfig{{
			MatchMethod: "*",
			Retry:       &common.RetryPolicyConfig{MaxAttempts: 3},
		}}
		upCfgs := []*common.UpstreamConfig{
			{
				Id: "a-up1", Type: common.UpstreamTypeEvm, Endpoint: srv1.URL,
				Failsafe: upFailsafe,
				Evm:      &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
			{
				Id: "b-up2", Type: common.UpstreamTypeEvm, Endpoint: srv2.URL,
				Failsafe: upFailsafe,
				Evm:      &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
		}
		netFailsafe := []*common.FailsafeConfig{{
			MatchMethod: "eth_call",
			Retry:       &common.RetryPolicyConfig{MaxAttempts: 4},
			Hedge: &common.HedgePolicyConfig{
				MaxCount: 1,
				// Large delay keeps this assertion independent of CI scheduling
				// jitter while verifying the hedge race exits immediately rather
				// than waiting for the timer when up1 returns a terminal error.
				Delay: common.NewStaticDuration(5 * time.Second),
			},
		}}

		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, netFailsafe)
		for _, tag := range []string{"latest", "safe"} {
			b1, b2 := up1Calls.Load(), up2Calls.Load()
			start := time.Now()
			req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0xbad"},"` + tag + `"]}`))
			req.SetNetwork(network)
			resp, err := network.Forward(ctx, req)
			elapsed := time.Since(start)
			require.Error(t, err)
			if resp != nil {
				resp.Release()
			}
			assert.Less(t, elapsed, 2*time.Second, "terminal invalid argument must return immediately without waiting out the 5s hedge timer")
			assert.Equal(t, b1+1, up1Calls.Load(), "malformed arg 0 with tag=%s must stop at 1 call on up1", tag)
			assert.Equal(t, b2, up2Calls.Load(), "malformed arg 0 with tag=%s must not sweep or hedge to up2", tag)
		}
	})

	t.Run("invalid params and generic -32602 do not sweep all upstreams when retry and hedge are off", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var up1Calls, up2Calls atomic.Int64
		var errMsg atomic.Value
		errMsg.Store("invalid params: missing required argument")
		makeSrv := func(counter *atomic.Int64) func(string, []json.RawMessage) (any, *jsonRpcErr) {
			return func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
				if method == "eth_getBalance" {
					counter.Add(1)
					return nil, &jsonRpcErr{Code: -32602, Message: errMsg.Load().(string)}
				}
				return "0x0", nil
			}
		}
		srv1, _ := startFakeEvmServer(t, makeSrv(&up1Calls))
		srv2, _ := startFakeEvmServer(t, makeSrv(&up2Calls))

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

		// No network retry and no hedge configured.
		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, nil)

		for _, msg := range []string{"invalid params: missing required argument", "value is not an object"} {
			errMsg.Store(msg)
			b1, b2 := up1Calls.Load(), up2Calls.Load()
			req := common.NewNormalizedRequest([]byte(
				`{"jsonrpc":"2.0","id":1,"method":"eth_getBalance","params":[]}`))
			req.SetNetwork(network)
			resp, err := network.Forward(ctx, req)
			require.Error(t, err)
			if resp != nil {
				resp.Release()
			}
			assert.Equal(t, b1+1, up1Calls.Load(), "msg=%q must stop after first upstream", msg)
			assert.Equal(t, b2, up2Calls.Load(), "msg=%q must not sweep remaining upstreams when retry/hedge are off", msg)
		}
	})

	t.Run("mixed-signature fleet recovers 4-arg and omitted-selector 1-arg eth_call on older upstream arity rejections", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var legacyCalls, modernCalls atomic.Int64
		var legacyErrMsg atomic.Value
		legacyErrMsg.Store("too many arguments, want at most 3")
		legacySrv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_call" {
				legacyCalls.Add(1)
				return nil, &jsonRpcErr{Code: -32602, Message: legacyErrMsg.Load().(string)}
			}
			return "0x0", nil
		})
		modernSrv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_call" {
				modernCalls.Add(1)
				return "0xbeef", nil
			}
			return "0x0", nil
		})

		upCfgs := []*common.UpstreamConfig{
			{
				Id: "a-geth-v110", Type: common.UpstreamTypeEvm, Endpoint: legacySrv.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
			{
				Id: "b-geth-v115", Type: common.UpstreamTypeEvm, Endpoint: modernSrv.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
		}
		netFailsafe := []*common.FailsafeConfig{{
			MatchMethod: "eth_call",
			Retry:       &common.RetryPolicyConfig{MaxAttempts: 2},
		}}

		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, netFailsafe)

		// 1) 4-arg eth_call with blockOverrides rejected by 3-arg node.
		legacyErrMsg.Store("too many arguments, want at most 3")
		req4 := common.NewNormalizedRequest([]byte(
			`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001"},"latest",{},{"baseFee":"0x1"}]}`))
		req4.SetNetwork(network)
		resp4, err := network.Forward(ctx, req4)
		require.NoError(t, err, "4-arg eth_call must recover via network retry onto 4-arg upstream")
		jrr4, err := resp4.JsonRpcResponse()
		require.NoError(t, err)
		assert.Equal(t, `"0xbeef"`, jrr4.GetResultString())
		resp4.Release()

		// 2) 1-arg eth_call with skip-interpolation (omitted optional block selector) rejected by older Geth.
		legacyErrMsg.Store("missing value for required argument 1")
		req1 := common.NewNormalizedRequest([]byte(
			`{"jsonrpc":"2.0","id":2,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001"}]}`))
		req1.SetDirectives(&common.RequestDirectives{SkipInterpolation: true})
		req1.SetNetwork(network)
		resp1, err := network.Forward(ctx, req1)
		require.NoError(t, err, "1-arg eth_call with skip-interpolation must recover via network retry onto modern upstream")
		jrr1, err := resp1.JsonRpcResponse()
		require.NoError(t, err)
		assert.Equal(t, `"0xbeef"`, jrr1.GetResultString())
		resp1.Release()

		assert.Equal(t, int64(2), legacyCalls.Load())
		assert.Equal(t, int64(2), modernCalls.Load())
	})

	t.Run("EIP-1898 object selector rejection fails over immediately regardless of decoder wording", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var up1Calls, up2Calls atomic.Int64
		var legacyErrMsg atomic.Value
		legacyErrMsg.Store("invalid argument 1: json: cannot unmarshal object into Go value of type string")
		srv1, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_getBalance" {
				up1Calls.Add(1)
				return nil, &jsonRpcErr{Code: -32602, Message: legacyErrMsg.Load().(string)}
			}
			return "0x0", nil
		})
		srv2, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_getBalance" {
				up2Calls.Add(1)
				return "0x2a", nil
			}
			return "0x0", nil
		})

		upCfgs := []*common.UpstreamConfig{
			{
				Id: "a-legacy", Type: common.UpstreamTypeEvm, Endpoint: srv1.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
			{
				Id: "b-eip1898", Type: common.UpstreamTypeEvm, Endpoint: srv2.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
		}

		// Intentionally NO network retry policy — failover must happen within the first sweep.
		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, nil)
		for _, msg := range []string{
			"invalid argument 1: json: cannot unmarshal object into Go value of type string",
			"invalid argument 1: hex string without 0x prefix",
		} {
			legacyErrMsg.Store(msg)
			b1, b2 := up1Calls.Load(), up2Calls.Load()
			req := common.NewNormalizedRequest([]byte(
				`{"jsonrpc":"2.0","id":1,"method":"eth_getBalance","params":["0x0000000000000000000000000000000000000001",{"blockHash":"0x1111111111111111111111111111111111111111111111111111111111111111"}]}`))
			req.SetNetwork(network)
			resp, err := network.Forward(ctx, req)
			require.NoError(t, err, "decoder reply %q on valid EIP-1898 selector must fail over to compatible upstream", msg)
			jrr, err := resp.JsonRpcResponse()
			require.NoError(t, err)
			assert.Equal(t, `"0x2a"`, jrr.GetResultString())
			resp.Release()
			assert.Equal(t, b1+1, up1Calls.Load())
			assert.Equal(t, b2+1, up2Calls.Load())
		}
	})

	t.Run("eth_getLogs with nested safe block bounds fails over in mixed fleet", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var legacyCalls, modernCalls atomic.Int64
		legacySrv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_getLogs" {
				legacyCalls.Add(1)
				return nil, &jsonRpcErr{Code: -32602, Message: "invalid argument 0: hex string without 0x prefix"}
			}
			return "0x0", nil
		})
		modernSrv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_getLogs" {
				modernCalls.Add(1)
				return []any{map[string]any{"blockNumber": "0x1", "logIndex": "0x0"}}, nil
			}
			return "0x0", nil
		})

		upCfgs := []*common.UpstreamConfig{
			{
				Id: "a-legacy-geth", Type: common.UpstreamTypeEvm, Endpoint: legacySrv.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
			{
				Id: "b-modern-geth", Type: common.UpstreamTypeEvm, Endpoint: modernSrv.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
		}

		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, nil)
		req := common.NewNormalizedRequest([]byte(
			`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"safe","toBlock":"safe"}]}`))
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		require.NoError(t, err, "eth_getLogs with nested safe block bounds must fail over from legacy node")
		defer resp.Release()

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Contains(t, jrr.GetResultString(), `"0x1"`)
		assert.Equal(t, int64(1), legacyCalls.Load())
		assert.Equal(t, int64(1), modernCalls.Load())
	})

	t.Run("debug_storageRangeAt with EIP-1898 object selector fails over from Geth v1.12 to v1.13+", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var v112Calls, v113Calls atomic.Int64
		v112Srv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
			if method == "debug_storageRangeAt" {
				v112Calls.Add(1)
				return nil, &jsonRpcErr{Code: -32602, Message: "invalid argument 0: json: cannot unmarshal non-string into Go value of type common.Hash"}
			}
			return "0x0", nil
		})
		v113Srv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
			if method == "debug_storageRangeAt" {
				v113Calls.Add(1)
				return map[string]any{"storage": map[string]any{}, "nextKey": nil}, nil
			}
			return "0x0", nil
		})

		upCfgs := []*common.UpstreamConfig{
			{
				Id: "a-geth-v112", Type: common.UpstreamTypeEvm, Endpoint: v112Srv.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
			{
				Id: "b-geth-v113", Type: common.UpstreamTypeEvm, Endpoint: v113Srv.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
		}

		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, nil)
		req := common.NewNormalizedRequest([]byte(
			`{"jsonrpc":"2.0","id":1,"method":"debug_storageRangeAt","params":[{"blockHash":"0x1111111111111111111111111111111111111111111111111111111111111111"},0,"0x0000000000000000000000000000000000000001","0x00",10]}`))
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		require.NoError(t, err, "debug_storageRangeAt with EIP-1898 object selector must fail over from Geth v1.12")
		defer resp.Release()

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Contains(t, jrr.GetResultString(), `"storage"`)
		assert.Equal(t, int64(1), v112Calls.Load())
		assert.Equal(t, int64(1), v113Calls.Load())
	})

	t.Run("debug_storageRangeAt with scalar block number recovers via configured network retry from Geth v1.12 to v1.13+", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var v112Calls, v113Calls atomic.Int64
		v112Srv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
			if method == "debug_storageRangeAt" {
				v112Calls.Add(1)
				return nil, &jsonRpcErr{Code: -32602, Message: "invalid argument 0: hex string has length 2, want 64 for common.Hash"}
			}
			return "0x0", nil
		})
		v113Srv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
			if method == "debug_storageRangeAt" {
				v113Calls.Add(1)
				return map[string]any{"storage": map[string]any{}, "nextKey": nil}, nil
			}
			return "0x0", nil
		})

		upCfgs := []*common.UpstreamConfig{
			{
				Id: "a-geth-v112", Type: common.UpstreamTypeEvm, Endpoint: v112Srv.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
			{
				Id: "b-geth-v113", Type: common.UpstreamTypeEvm, Endpoint: v113Srv.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
		}
		netFailsafe := []*common.FailsafeConfig{{
			MatchMethod: "debug_storageRangeAt",
			Retry:       &common.RetryPolicyConfig{MaxAttempts: 2},
		}}

		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, netFailsafe)
		req := common.NewNormalizedRequest([]byte(
			`{"jsonrpc":"2.0","id":1,"method":"debug_storageRangeAt","params":["0x10",0,"0x0000000000000000000000000000000000000001","0x00",10]}`))
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		require.NoError(t, err, "debug_storageRangeAt with scalar block number must recover via configured network retry from Geth v1.12")
		defer resp.Release()

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Contains(t, jrr.GetResultString(), `"storage"`)
		assert.Equal(t, int64(1), v112Calls.Load())
		assert.Equal(t, int64(1), v113Calls.Load())
	})

	t.Run("eth_getLogs with contradictory blockHash and fromBlock safe stops without sweeping", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var u1Calls, u2Calls atomic.Int64
		u1Srv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_getLogs" {
				u1Calls.Add(1)
				return nil, &jsonRpcErr{Code: -32602, Message: "invalid argument 0: cannot specify both BlockHash and FromBlock/ToBlock, choose one or the other"}
			}
			return "0x0", nil
		})
		u2Srv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_getLogs" {
				u2Calls.Add(1)
				return nil, &jsonRpcErr{Code: -32602, Message: "invalid argument 0: cannot specify both BlockHash and FromBlock/ToBlock, choose one or the other"}
			}
			return "0x0", nil
		})

		upCfgs := []*common.UpstreamConfig{
			{
				Id: "a-primary", Type: common.UpstreamTypeEvm, Endpoint: u1Srv.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
			{
				Id: "b-secondary", Type: common.UpstreamTypeEvm, Endpoint: u2Srv.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
		}

		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, nil)
		req := common.NewNormalizedRequest([]byte(
			`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"blockHash":"0x1111111111111111111111111111111111111111111111111111111111111111","fromBlock":"safe"}]}`))
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		if resp != nil {
			defer resp.Release()
		}
		require.Error(t, err, "contradictory blockHash + fromBlock log filter must fail terminally")
		assert.Equal(t, int64(1), u1Calls.Load(), "must stop after first upstream without sweeping")
		assert.Equal(t, int64(0), u2Calls.Load(), "must not sweep secondary upstream on contradictory log filter")
	})

	t.Run("eth_getBalance with tag-shaped safe in address slot stops without sweeping", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var u1Calls, u2Calls atomic.Int64
		u1Srv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_getBalance" {
				u1Calls.Add(1)
				return nil, &jsonRpcErr{Code: -32602, Message: "invalid argument 0: json: cannot unmarshal hex string without 0x prefix into Go value of type common.Address"}
			}
			return "0x0", nil
		})
		u2Srv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_getBalance" {
				u2Calls.Add(1)
				return nil, &jsonRpcErr{Code: -32602, Message: "invalid argument 0: json: cannot unmarshal hex string without 0x prefix into Go value of type common.Address"}
			}
			return "0x0", nil
		})

		upCfgs := []*common.UpstreamConfig{
			{
				Id: "a-primary", Type: common.UpstreamTypeEvm, Endpoint: u1Srv.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
			{
				Id: "b-secondary", Type: common.UpstreamTypeEvm, Endpoint: u2Srv.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
		}

		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, nil)
		req := common.NewNormalizedRequest([]byte(
			`{"jsonrpc":"2.0","id":1,"method":"eth_getBalance","params":["safe","latest"]}`))
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		if resp != nil {
			defer resp.Release()
		}
		require.Error(t, err, "tag-shaped safe in address slot must fail terminally")
		assert.Equal(t, int64(1), u1Calls.Load(), "must stop after first upstream")
		assert.Equal(t, int64(0), u2Calls.Load(), "must not sweep secondary upstream when address slot rejects safe")
	})

	t.Run("eth_getProof with quantity-encoded storage slot recovers via configured network retry from Erigon to Geth", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			slot   string
			errMsg string
		}{
			{
				name:   "odd-length quantity slot 0x0",
				slot:   "0x0",
				errMsg: "invalid argument 1: json: cannot unmarshal hex string of odd length into Go value of type common.Hash",
			},
			{
				name:   "short even-length slot 0x01",
				slot:   "0x01",
				errMsg: "invalid argument 1: hex string has length 2, want 64 for common.Hash",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()

				var erigonCalls, gethCalls atomic.Int64
				erigonSrv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
					if method == "eth_getProof" {
						erigonCalls.Add(1)
						return nil, &jsonRpcErr{Code: -32602, Message: tc.errMsg}
					}
					return "0x0", nil
				})
				gethSrv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
					if method == "eth_getProof" {
						gethCalls.Add(1)
						return map[string]any{"address": "0x0000000000000000000000000000000000000001", "balance": "0x0"}, nil
					}
					return "0x0", nil
				})

				upCfgs := []*common.UpstreamConfig{
					{
						Id: "a-erigon", Type: common.UpstreamTypeEvm, Endpoint: erigonSrv.URL,
						Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
					},
					{
						Id: "b-geth", Type: common.UpstreamTypeEvm, Endpoint: gethSrv.URL,
						Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
					},
				}
				netFailsafe := []*common.FailsafeConfig{{
					MatchMethod: "eth_getProof",
					Retry:       &common.RetryPolicyConfig{MaxAttempts: 2},
				}}

				network := newEvmRoutingTestNetwork(t, ctx, upCfgs, netFailsafe)
				req := common.NewNormalizedRequest([]byte(
					`{"jsonrpc":"2.0","id":1,"method":"eth_getProof","params":["0x0000000000000000000000000000000000000001",["` + tc.slot + `"],"latest"]}`))
				req.SetNetwork(network)
				resp, err := network.Forward(ctx, req)
				require.NoError(t, err, "eth_getProof short storage slot must recover via configured network retry from Erigon to Geth")
				defer resp.Release()

				jrr, err := resp.JsonRpcResponse()
				require.NoError(t, err)
				assert.Contains(t, jrr.GetResultString(), `"balance"`)
				assert.Equal(t, int64(1), erigonCalls.Load())
				assert.Equal(t, int64(1), gethCalls.Load())
			})
		}
	})

	t.Run("eth_getBalance with bare 32-byte block-hash selector fails over from legacy number-only Geth", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			blockHash string
			errMsg    string
		}{
			{
				name:      "non-zero-prefixed hash rejected as > 64 bits",
				blockHash: "0x1111111111111111111111111111111111111111111111111111111111111111",
				errMsg:    "invalid argument 1: hex number > 64 bits",
			},
			{
				name:      "zero-prefixed hash rejected as leading zero digits",
				blockHash: "0x0000111111111111111111111111111111111111111111111111111111111111",
				errMsg:    "invalid argument 1: hex number with leading zero digits",
			},
			{
				name:      "hash rejected as bad block tag u64 hex",
				blockHash: "0x1111111111111111111111111111111111111111111111111111111111111111",
				errMsg:    `bad block tag "0x1111111111111111111111111111111111111111111111111111111111111111": bad u64 hex "0x1111111111111111111111111111111111111111111111111111111111111111"`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()

				var legacyCalls, modernCalls atomic.Int64
				legacySrv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
					if method == "eth_getBalance" {
						legacyCalls.Add(1)
						return nil, &jsonRpcErr{Code: -32602, Message: tc.errMsg}
					}
					return "0x0", nil
				})
				modernSrv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
					if method == "eth_getBalance" {
						modernCalls.Add(1)
						return "0x7b", nil
					}
					return "0x0", nil
				})

				upCfgs := []*common.UpstreamConfig{
					{
						Id: "a-legacy-geth", Type: common.UpstreamTypeEvm, Endpoint: legacySrv.URL,
						Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
					},
					{
						Id: "b-modern-geth", Type: common.UpstreamTypeEvm, Endpoint: modernSrv.URL,
						Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
					},
				}

				network := newEvmRoutingTestNetwork(t, ctx, upCfgs, nil)
				req := common.NewNormalizedRequest([]byte(
					`{"jsonrpc":"2.0","id":1,"method":"eth_getBalance","params":["0x0000000000000000000000000000000000000001","` + tc.blockHash + `"]}`))
				req.SetNetwork(network)
				resp, err := network.Forward(ctx, req)
				require.NoError(t, err, "bare 32-byte block-hash selector must fail over from number-only legacy node")
				defer resp.Release()

				jrr, err := resp.JsonRpcResponse()
				require.NoError(t, err)
				assert.Equal(t, `"0x7b"`, jrr.GetResultString())
				assert.Equal(t, int64(1), legacyCalls.Load())
				assert.Equal(t, int64(1), modernCalls.Load())
			})
		}
	})

	t.Run("upstream HTTP 401 and 403 with JSON-RPC -32600 Invalid Request fails over to healthy upstream", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			status int
			code   int
			msg    string
		}{
			{name: "HTTP 401 with -32600 Invalid Request", status: http.StatusUnauthorized, code: -32600, msg: "Invalid Request"},
			{name: "HTTP 403 with -32600 Invalid Request", status: http.StatusForbidden, code: -32600, msg: "Invalid Request"},
			{name: "HTTP 401 with -32602 invalid argument", status: http.StatusUnauthorized, code: -32602, msg: "invalid argument 0: hex string has length 3, want 40 for common.Address"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()

				var authFailCalls, healthyCalls atomic.Int64
				authFailSrv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
					if method == "eth_getBalance" {
						authFailCalls.Add(1)
						return nil, &jsonRpcErr{HTTPStatus: tc.status, Code: tc.code, Message: tc.msg}
					}
					return "0x0", nil
				})
				healthySrv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
					if method == "eth_getBalance" {
						healthyCalls.Add(1)
						return "0x99", nil
					}
					return "0x0", nil
				})

				upCfgs := []*common.UpstreamConfig{
					{
						Id: "a-bad-cred", Type: common.UpstreamTypeEvm, Endpoint: authFailSrv.URL,
						Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
					},
					{
						Id: "b-healthy", Type: common.UpstreamTypeEvm, Endpoint: healthySrv.URL,
						Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
					},
				}

				network := newEvmRoutingTestNetwork(t, ctx, upCfgs, nil)
				req := common.NewNormalizedRequest([]byte(
					`{"jsonrpc":"2.0","id":1,"method":"eth_getBalance","params":["0x0000000000000000000000000000000000000001","latest"]}`))
				req.SetNetwork(network)
				resp, err := network.Forward(ctx, req)
				require.NoError(t, err, "HTTP 401/403 with JSON-RPC error must classify as ErrEndpointUnauthorized and fail over")
				defer resp.Release()

				jrr, err := resp.JsonRpcResponse()
				require.NoError(t, err)
				assert.Equal(t, `"0x99"`, jrr.GetResultString())
				assert.Equal(t, int64(1), authFailCalls.Load())
				assert.Equal(t, int64(1), healthyCalls.Load())
			})
		}
	})

	t.Run("mixed-provider 4-arg eth_estimateGas recovers when Nethermind puts arity mismatch in error data", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			message string
		}{
			{name: "captured wire casing (Invalid params)", message: "Invalid params"},
			{name: "lowercase variant (invalid params)", message: "invalid params"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()

				var nethermindCalls, gethCalls atomic.Int64
				nethermindSrv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
					if method == "eth_estimateGas" {
						nethermindCalls.Add(1)
						return nil, &jsonRpcErr{
							Code:    -32602,
							Message: tc.message,
							Data:    "Incorrect parameters count, expected: 3, actual: 4",
						}
					}
					return "0x0", nil
				})
				gethSrv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
					if method == "eth_estimateGas" {
						gethCalls.Add(1)
						return "0x5208", nil
					}
					return "0x0", nil
				})

				upCfgs := []*common.UpstreamConfig{
					{
						Id: "a-nethermind", Type: common.UpstreamTypeEvm, Endpoint: nethermindSrv.URL,
						Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
					},
					{
						Id: "b-geth", Type: common.UpstreamTypeEvm, Endpoint: gethSrv.URL,
						Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
					},
				}
				netFailsafe := []*common.FailsafeConfig{{
					MatchMethod: "eth_estimateGas",
					Retry:       &common.RetryPolicyConfig{MaxAttempts: 2},
				}}

				network := newEvmRoutingTestNetwork(t, ctx, upCfgs, netFailsafe)
				req := common.NewNormalizedRequest([]byte(
					`{"jsonrpc":"2.0","id":1,"method":"eth_estimateGas","params":[{"to":"0x0000000000000000000000000000000000000001"},"latest",{},{"baseFee":"0x1"}]}`))
				req.SetNetwork(network)
				resp, err := network.Forward(ctx, req)
				require.NoError(t, err, "4-arg eth_estimateGas must recover via network retry when Nethermind returns arity mismatch in data")
				defer resp.Release()

				jrr, err := resp.JsonRpcResponse()
				require.NoError(t, err)
				assert.Equal(t, `"0x5208"`, jrr.GetResultString())
				assert.Equal(t, int64(1), nethermindCalls.Load())
				assert.Equal(t, int64(1), gethCalls.Load())
			})
		}
	})
}

func TestNetworkForward_ClientSideExceptionCorroborationStopsAmplification(t *testing.T) {
	t.Run("generic client error stops after 2 distinct upstreams with zero hedges and no retry-exceeded wrapper", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var totalCalls atomic.Int64
		upCfgs := make([]*common.UpstreamConfig, 0, 4)
		for _, id := range []string{"a-up1", "b-up2", "c-up3", "d-up4"} {
			srv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
				if method == "eth_call" {
					totalCalls.Add(1)
					return nil, &jsonRpcErr{Code: -32602, Message: "custom vendor parameter error"}
				}
				return "0x0", nil
			})
			upCfgs = append(upCfgs, &common.UpstreamConfig{
				Id: id, Type: common.UpstreamTypeEvm, Endpoint: srv.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			})
		}

		netFailsafe := []*common.FailsafeConfig{{
			MatchMethod: "eth_call",
			Retry:       &common.RetryPolicyConfig{MaxAttempts: 4},
			Hedge:       &common.HedgePolicyConfig{MaxCount: 1, Delay: common.NewStaticDuration(500 * time.Millisecond)},
		}}

		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, netFailsafe)
		req := common.NewNormalizedRequest([]byte(
			`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001","data":"0x1234"},"latest"]}`))
		req.SetNetwork(network)

		start := time.Now()
		resp, err := network.Forward(ctx, req)
		elapsed := time.Since(start)
		require.Error(t, err)
		assert.Nil(t, resp)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeEndpointClientSideException), "expected client-side exception, got %v", err)
		assert.False(t, common.HasErrorCode(err, common.ErrCodeFailsafeRetryExceeded), "corroborated client error must not wrap in ErrFailsafeRetryExceeded, got %v", err)
		assert.Equal(t, int64(2), totalCalls.Load(), "must stop after 2 distinct upstreams corroborate the client error")
		assert.Equal(t, 0, req.ExecState().Snapshot().Hedges, "must not fire speculative hedges on fast client errors")
		assert.Less(t, elapsed, 400*time.Millisecond, "must not wait for the 500ms hedge delay")
	})

	t.Run("dialect mismatch recovers on 2nd upstream without waiting for hedge timer", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var firstCalls, secondCalls atomic.Int64
		firstSrv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_call" {
				firstCalls.Add(1)
				return nil, &jsonRpcErr{Code: -32602, Message: "custom vendor parameter error"}
			}
			return "0x0", nil
		})
		secondSrv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_call" {
				secondCalls.Add(1)
				return "0xdeadbeef", nil
			}
			return "0x0", nil
		})

		upCfgs := []*common.UpstreamConfig{
			{Id: "a-strict", Type: common.UpstreamTypeEvm, Endpoint: firstSrv.URL, Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
			{Id: "b-lenient", Type: common.UpstreamTypeEvm, Endpoint: secondSrv.URL, Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
		}
		netFailsafe := []*common.FailsafeConfig{{
			MatchMethod: "eth_call",
			Retry:       &common.RetryPolicyConfig{MaxAttempts: 4},
			Hedge:       &common.HedgePolicyConfig{MaxCount: 1, Delay: common.NewStaticDuration(500 * time.Millisecond)},
		}}

		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, netFailsafe)
		req := common.NewNormalizedRequest([]byte(
			`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001","data":"0x1234"},"latest"]}`))
		req.SetNetwork(network)

		start := time.Now()
		resp, err := network.Forward(ctx, req)
		elapsed := time.Since(start)
		require.NoError(t, err)
		defer resp.Release()
		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Equal(t, `"0xdeadbeef"`, jrr.GetResultString())
		assert.Equal(t, int64(1), firstCalls.Load())
		assert.Equal(t, int64(1), secondCalls.Load())
		assert.Less(t, elapsed, 400*time.Millisecond)
	})

	// Rejections that only say this upstream lacks the block or tag (a node that
	// has not indexed or traced it yet) keep sweeping: a third upstream may have it.
	for _, tc := range []struct {
		name, message, tag string
		code               int
	}{
		{"explicit block-tag compatibility opt-in", "pending block is not available", "pending", -32602},
		{"generic not-found answer", "entity not found", "latest", -32000},
	} {
		t.Run(tc.name+" still sweeps past 2 rejecting upstreams", func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var reject1Calls, reject2Calls, okCalls atomic.Int64
			reject1Srv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
				if method == "eth_call" {
					reject1Calls.Add(1)
					return nil, &jsonRpcErr{Code: tc.code, Message: tc.message}
				}
				return "0x0", nil
			})
			reject2Srv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
				if method == "eth_call" {
					reject2Calls.Add(1)
					return nil, &jsonRpcErr{Code: tc.code, Message: tc.message}
				}
				return "0x0", nil
			})
			okSrv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
				if method == "eth_call" {
					okCalls.Add(1)
					return "0x1234", nil
				}
				return "0x0", nil
			})

			upCfgs := []*common.UpstreamConfig{
				{Id: "a-rejects-1", Type: common.UpstreamTypeEvm, Endpoint: reject1Srv.URL, Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
				{Id: "b-rejects-2", Type: common.UpstreamTypeEvm, Endpoint: reject2Srv.URL, Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
				{Id: "c-serves", Type: common.UpstreamTypeEvm, Endpoint: okSrv.URL, Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
			}
			netFailsafe := []*common.FailsafeConfig{{
				MatchMethod: "eth_call",
				Retry:       &common.RetryPolicyConfig{MaxAttempts: 4},
				Hedge:       &common.HedgePolicyConfig{MaxCount: 1, Delay: common.NewStaticDuration(500 * time.Millisecond)},
			}}

			network := newEvmRoutingTestNetwork(t, ctx, upCfgs, netFailsafe)
			req := common.NewNormalizedRequest([]byte(
				`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001","data":"0x1234"},"` + tc.tag + `"]}`))
			req.SetNetwork(network)

			resp, err := network.Forward(ctx, req)
			require.NoError(t, err)
			defer resp.Release()
			jrr, err := resp.JsonRpcResponse()
			require.NoError(t, err)
			assert.Equal(t, `"0x1234"`, jrr.GetResultString())
			assert.Equal(t, int64(1), reject1Calls.Load())
			assert.Equal(t, int64(1), reject2Calls.Load())
			assert.Equal(t, int64(1), okCalls.Load())
		})
	}

	t.Run("generic not-found answer from every upstream asks each once and does not wait for the hedge timer", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		calls := make([]*atomic.Int64, 4)
		upCfgs := make([]*common.UpstreamConfig, 0, len(calls))
		for i, id := range []string{"a-up1", "b-up2", "c-up3", "d-up4"} {
			n := &atomic.Int64{}
			calls[i] = n
			srv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
				if method == "eth_call" {
					n.Add(1)
					return nil, &jsonRpcErr{Code: -32000, Message: "entity not found"}
				}
				return "0x0", nil
			})
			upCfgs = append(upCfgs, &common.UpstreamConfig{
				Id: id, Type: common.UpstreamTypeEvm, Endpoint: srv.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			})
		}
		netFailsafe := []*common.FailsafeConfig{{
			MatchMethod: "eth_call",
			Retry:       &common.RetryPolicyConfig{MaxAttempts: 4},
			Hedge:       &common.HedgePolicyConfig{MaxCount: 1, Delay: common.NewStaticDuration(500 * time.Millisecond)},
		}}

		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, netFailsafe)
		req := common.NewNormalizedRequest([]byte(
			`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001","data":"0x1234"},"latest"]}`))
		req.SetNetwork(network)

		start := time.Now()
		resp, err := network.Forward(ctx, req)
		elapsed := time.Since(start)
		require.Error(t, err)
		assert.Nil(t, resp)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeEndpointClientSideException), "expected client-side exception, got %v", err)
		for i, n := range calls {
			assert.Equal(t, int64(1), n.Load(), "upstream %d asked once", i+1)
		}
		assert.Equal(t, 0, req.ExecState().Snapshot().Hedges)
		assert.Less(t, elapsed, 400*time.Millisecond, "must not wait for the 500ms hedge delay")
	})

	t.Run("single upstream stops immediately without retrying itself or firing hedges", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var calls atomic.Int64
		srv, _ := startFakeEvmServer(t, func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_call" {
				calls.Add(1)
				return nil, &jsonRpcErr{Code: -32602, Message: "custom vendor parameter error"}
			}
			return "0x0", nil
		})

		upCfgs := []*common.UpstreamConfig{
			{Id: "a-only", Type: common.UpstreamTypeEvm, Endpoint: srv.URL, Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
		}
		netFailsafe := []*common.FailsafeConfig{{
			MatchMethod: "eth_call",
			Retry:       &common.RetryPolicyConfig{MaxAttempts: 4},
			Hedge:       &common.HedgePolicyConfig{MaxCount: 1, Delay: common.NewStaticDuration(500 * time.Millisecond)},
		}}

		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, netFailsafe)
		req := common.NewNormalizedRequest([]byte(
			`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001","data":"0x1234"},"latest"]}`))
		req.SetNetwork(network)

		start := time.Now()
		resp, err := network.Forward(ctx, req)
		elapsed := time.Since(start)
		require.Error(t, err)
		assert.Nil(t, resp)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeEndpointClientSideException))
		assert.Equal(t, int64(1), calls.Load())
		assert.Less(t, elapsed, 400*time.Millisecond)
	})
}

func TestNetworkExecutor_ShouldRetry_MixedMissingDataAndTerminalExecutionError(t *testing.T) {
	ctx := context.Background()
	e := &networkExecutor{
		cfg: &common.NetworkFailsafeConfig{
			Retry: &common.RetryPolicyConfig{
				MaxAttempts:            5,
				EmptyResultMaxAttempts: 2,
				EmptyResultDelay:       common.Duration(500 * time.Millisecond),
			},
		},
		method:                       "*",
		dynamicBlockUnavailableDelay: func() time.Duration { return 500 * time.Millisecond },
	}

	makeOutOfGas := func() error {
		execErr := common.NewErrEndpointExecutionException(
			common.NewErrJsonRpcExceptionInternal(
				-32603,
				common.JsonRpcErrorCallException,
				"Failed to call: InvalidTransaction(BasicOutOfGas(30000000))",
				nil,
				nil,
			),
		)
		return execErr.(common.RetryableError).WithRetryableTowardNetwork(true)
	}
	makeClientLimit38026 := func() error {
		execErr := common.NewErrEndpointExecutionException(
			common.NewErrJsonRpcExceptionInternal(-38026, -38026, "simulation gas limit exceeded", nil, nil),
		)
		base := execErr.(common.StandardError).Base()
		base.WithRetryableTowardNetwork(true)
		base.WithRetryableTowardUpstream(false)
		return execErr
	}
	makeServer503 := func() error {
		return common.NewErrEndpointServerSideException(
			common.NewErrJsonRpcExceptionInternal(0, common.JsonRpcErrorServerSideException, "upstream 503", nil, nil),
			nil, 503,
		)
	}
	makeReq := func(finality common.DataFinalityState, retryEmpty *bool) *common.NormalizedRequest {
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001","data":"0x1234"},"0x100"]}`))
		req.SetNetwork(&fakeEvmFinalityNetwork{finality: finality})
		if retryEmpty != nil {
			req.SetDirectives(&common.RequestDirectives{RetryEmpty: *retryEmpty})
		}
		return req
	}
	boolPtr := func(b bool) *bool { return &b }

	nonPermMissing := common.NewErrEndpointMissingData(errors.New("missing trie node"), nil)
	permMissing := permMissingData("call touches state whose answers this reader does not hold")

	t.Run("finalized non-permanent missing data plus OutOfGas does not retry", func(t *testing.T) {
		exhausted := common.NewErrUpstreamsExhaustedWithCause(errors.Join(nonPermMissing, makeOutOfGas()))
		assert.Equal(t, "", e.shouldRetryWithReason(ctx, makeReq(common.DataFinalityStateFinalized, boolPtr(true)), nil, exhausted, 0))
		assert.Equal(t, "", e.shouldRetryWithReason(ctx, makeReq(common.DataFinalityStateFinalized, boolPtr(false)), nil, exhausted, 0))
		assert.Equal(t, "", e.shouldRetryWithReason(ctx, makeReq(common.DataFinalityStateFinalized, nil), nil, exhausted, 0))
	})

	t.Run("permanent missing data plus OutOfGas never retries regardless of finality or RetryEmpty", func(t *testing.T) {
		exhausted := common.NewErrUpstreamsExhaustedWithCause(errors.Join(permMissing, makeOutOfGas(), makeClientLimit38026()))
		assert.Equal(t, "", e.shouldRetryWithReason(ctx, makeReq(common.DataFinalityStateFinalized, boolPtr(true)), nil, exhausted, 0))
		assert.Equal(t, "", e.shouldRetryWithReason(ctx, makeReq(common.DataFinalityStateUnfinalized, boolPtr(true)), nil, exhausted, 0))
		assert.Equal(t, "", e.shouldRetryWithReason(ctx, makeReq(common.DataFinalityStateUnfinalized, boolPtr(false)), nil, exhausted, 0))
		assert.Equal(t, "", e.shouldRetryWithReason(ctx, makeReq(common.DataFinalityStateUnfinalized, nil), nil, exhausted, 0))
	})

	t.Run("unfinalized non-permanent missing data plus OutOfGas honors RetryEmpty and missing_data cap", func(t *testing.T) {
		exhausted := common.NewErrUpstreamsExhaustedWithCause(errors.Join(nonPermMissing, makeOutOfGas()))
		assert.Equal(t, "", e.shouldRetryWithReason(ctx, makeReq(common.DataFinalityStateUnfinalized, boolPtr(false)), nil, exhausted, 0),
			"RetryEmpty=false must not retry mixed MissingData + OutOfGas")
		reqRetryEmpty := makeReq(common.DataFinalityStateUnfinalized, boolPtr(true))
		assert.Equal(t, "missing_data", e.shouldRetryWithReason(ctx, reqRetryEmpty, nil, exhausted, 0),
			"when RetryEmpty=true on unfinalized transient missing data, must use missing_data catch-up rather than execution_exception_retryable")
		assert.Equal(t, 500*time.Millisecond, e.computeDelay(ctx, reqRetryEmpty, nil, exhausted, 0),
			"must use block-time catch-up delay rather than immediate retry backoff")
		assert.Equal(t, "", e.shouldRetryWithReason(ctx, reqRetryEmpty, nil, exhausted, 1),
			"must respect EmptyResultMaxAttempts cap")
	})

	t.Run("exhausted terminal execution errors alone do not retry", func(t *testing.T) {
		exhausted := common.NewErrUpstreamsExhaustedWithCause(errors.Join(makeOutOfGas(), makeClientLimit38026()))
		assert.Equal(t, "", e.shouldRetryWithReason(ctx, nil, nil, exhausted, 0))
		assert.Equal(t, "", e.shouldRetryWithReason(ctx, makeReq(common.DataFinalityStateUnfinalized, boolPtr(true)), nil, exhausted, 0))
	})

	t.Run("transient 503 peer alongside OutOfGas or permanent MissingData still retries", func(t *testing.T) {
		exhaustedWithOutOfGas := common.NewErrUpstreamsExhaustedWithCause(errors.Join(makeOutOfGas(), makeServer503()))
		assert.Equal(t, "retryable_error", e.shouldRetryWithReason(ctx, makeReq(common.DataFinalityStateFinalized, boolPtr(false)), nil, exhaustedWithOutOfGas, 0))

		exhaustedAllThree := common.NewErrUpstreamsExhaustedWithCause(errors.Join(permMissing, makeOutOfGas(), makeServer503()))
		assert.Equal(t, "retryable_error", e.shouldRetryWithReason(ctx, makeReq(common.DataFinalityStateFinalized, boolPtr(false)), nil, exhaustedAllThree, 0))
		assert.Equal(t, time.Duration(0), e.computeDelay(ctx, makeReq(common.DataFinalityStateFinalized, boolPtr(false)), nil, exhaustedAllThree, 0))
	})

	t.Run("single-upstream retryable execution exception still retries for consensus slot rotation", func(t *testing.T) {
		assert.Equal(t, "execution_exception_retryable", e.shouldRetryWithReason(ctx, nil, nil, makeOutOfGas(), 0))
	})
}

func TestNetworkForward_MixedMissingDataAndOutOfGas_NoPostSweepRetryStorm(t *testing.T) {
	runMixedSweep := func(
		t *testing.T,
		blockParam string,
		readerErrMsg string,
		retryEmpty bool,
		withHedge bool,
	) (readerCalls, gasCap1Calls, gasCap2Calls int64, retries, hedges int, elapsed time.Duration, err error) {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var rCalls, g1Calls, g2Calls atomic.Int64
		readerSrv, _ := startFakeEvmServerWithHeads(t, "0x500", "0x400", func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_call" {
				rCalls.Add(1)
				return nil, &jsonRpcErr{Code: -32000, Message: readerErrMsg}
			}
			return "0x0", nil
		})
		gasCap1Srv, _ := startFakeEvmServerWithHeads(t, "0x500", "0x400", func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_call" {
				g1Calls.Add(1)
				return nil, &jsonRpcErr{Code: -32603, Message: "Failed to call: InvalidTransaction(BasicOutOfGas(30000000))"}
			}
			return "0x0", nil
		})
		gasCap2Srv, _ := startFakeEvmServerWithHeads(t, "0x500", "0x400", func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_call" {
				g2Calls.Add(1)
				return nil, &jsonRpcErr{Code: -32603, Message: "Failed to call: InvalidTransaction(BasicOutOfGas(30000000))"}
			}
			return "0x0", nil
		})

		upCfgs := []*common.UpstreamConfig{
			{Id: "a-reader", Type: common.UpstreamTypeEvm, Endpoint: readerSrv.URL, Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
			{Id: "b-gascap-1", Type: common.UpstreamTypeEvm, Endpoint: gasCap1Srv.URL, Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
			{Id: "c-gascap-2", Type: common.UpstreamTypeEvm, Endpoint: gasCap2Srv.URL, Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
		}
		fsCfg := &common.FailsafeConfig{
			MatchMethod: "eth_call",
			Retry: &common.RetryPolicyConfig{
				MaxAttempts: 5,
				Delay:       common.Duration(50 * time.Millisecond),
			},
		}
		if withHedge {
			fsCfg.Hedge = &common.HedgePolicyConfig{
				MaxCount:          1,
				Delay:             common.NewStaticDuration(500 * time.Millisecond),
				StopOnFastFailure: true,
			}
		}

		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, []*common.FailsafeConfig{fsCfg})
		req := common.NewNormalizedRequest([]byte(
			`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001","data":"0x1234"},"` + blockParam + `"]}`))
		req.SetNetwork(network)
		req.SetDirectives(&common.RequestDirectives{RetryEmpty: retryEmpty})

		start := time.Now()
		_, err = network.Forward(ctx, req)
		elapsed = time.Since(start)
		snap := req.ExecState().Snapshot()
		return rCalls.Load(), g1Calls.Load(), g2Calls.Load(), snap.Retries, snap.Hedges, elapsed, err
	}

	t.Run("permanent reader refusal plus OutOfGas on finalized eth_call sweeps once with zero retries and zero hedges", func(t *testing.T) {
		rCalls, g1Calls, g2Calls, retries, hedges, elapsed, err := runMixedSweep(
			t, "0x100", "call touches state whose answers this reader does not hold", true, true,
		)
		require.Error(t, err)
		assert.False(t, common.HasErrorCode(err, common.ErrCodeFailsafeRetryExceeded), "must not wrap in retry-exceeded: %v", err)
		assert.Equal(t, int64(1), rCalls, "reader upstream must be called once")
		assert.Equal(t, int64(1), g1Calls, "gas-capped upstream 1 must be called once")
		assert.Equal(t, int64(1), g2Calls, "gas-capped upstream 2 must be called once")
		assert.Equal(t, 0, retries, "must perform 0 post-sweep network retries")
		assert.Equal(t, 0, hedges, "must fire 0 speculative hedges")
		assert.Less(t, elapsed, 400*time.Millisecond, "must finish without waiting for hedge or retry backoff")
	})

	t.Run("permanent reader refusal plus OutOfGas on unfinalized eth_call sweeps once with zero retries and zero hedges", func(t *testing.T) {
		rCalls, g1Calls, g2Calls, retries, hedges, elapsed, err := runMixedSweep(
			t, "0x4f0", "call touches state whose answers this reader does not hold", true, true,
		)
		require.Error(t, err)
		assert.False(t, common.HasErrorCode(err, common.ErrCodeFailsafeRetryExceeded), "must not wrap in retry-exceeded: %v", err)
		assert.Equal(t, int64(1), rCalls, "reader upstream must be called once")
		assert.Equal(t, int64(1), g1Calls, "gas-capped upstream 1 must be called once")
		assert.Equal(t, int64(1), g2Calls, "gas-capped upstream 2 must be called once")
		assert.Equal(t, 0, retries, "must perform 0 post-sweep network retries")
		assert.Equal(t, 0, hedges, "must fire 0 speculative hedges")
		assert.Less(t, elapsed, 400*time.Millisecond)
	})

	t.Run("non-permanent missing data plus OutOfGas on finalized eth_call sweeps once with zero retries", func(t *testing.T) {
		rCalls, g1Calls, g2Calls, retries, _, _, err := runMixedSweep(
			t, "0x100", "missing trie node", true, false,
		)
		require.Error(t, err)
		assert.False(t, common.HasErrorCode(err, common.ErrCodeFailsafeRetryExceeded), "must not wrap in retry-exceeded: %v", err)
		assert.Equal(t, int64(1), rCalls, "reader upstream must be called once")
		assert.Equal(t, int64(1), g1Calls, "gas-capped upstream 1 must be called once")
		assert.Equal(t, int64(1), g2Calls, "gas-capped upstream 2 must be called once")
		assert.Equal(t, 0, retries, "must perform 0 post-sweep network retries")
	})

	t.Run("non-permanent missing data plus OutOfGas on unfinalized eth_call with RetryEmpty=false sweeps once with zero retries", func(t *testing.T) {
		rCalls, g1Calls, g2Calls, retries, _, _, err := runMixedSweep(
			t, "0x4f0", "missing trie node", false, false,
		)
		require.Error(t, err)
		assert.False(t, common.HasErrorCode(err, common.ErrCodeFailsafeRetryExceeded), "must not wrap in retry-exceeded: %v", err)
		assert.Equal(t, int64(1), rCalls, "reader upstream must be called once")
		assert.Equal(t, int64(1), g1Calls, "gas-capped upstream 1 must be called once")
		assert.Equal(t, int64(1), g2Calls, "gas-capped upstream 2 must be called once")
		assert.Equal(t, 0, retries, "must perform 0 post-sweep network retries")
	})

	t.Run("permanent reader refusal still fails over in-sweep to a healthy peer", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var readerCalls, okCalls atomic.Int64
		readerSrv, _ := startFakeEvmServerWithHeads(t, "0x500", "0x400", func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_call" {
				readerCalls.Add(1)
				return nil, &jsonRpcErr{Code: -32000, Message: "call touches state whose answers this reader does not hold"}
			}
			return "0x0", nil
		})
		okSrv, _ := startFakeEvmServerWithHeads(t, "0x500", "0x400", func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_call" {
				okCalls.Add(1)
				return "0xdeadbeef", nil
			}
			return "0x0", nil
		})

		upCfgs := []*common.UpstreamConfig{
			{Id: "a-reader", Type: common.UpstreamTypeEvm, Endpoint: readerSrv.URL, Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
			{Id: "b-fullnode", Type: common.UpstreamTypeEvm, Endpoint: okSrv.URL, Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
		}
		netFailsafe := []*common.FailsafeConfig{{
			MatchMethod: "eth_call",
			Retry:       &common.RetryPolicyConfig{MaxAttempts: 3, Delay: common.Duration(20 * time.Millisecond)},
		}}
		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, netFailsafe)
		req := common.NewNormalizedRequest([]byte(
			`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001","data":"0x1234"},"0x100"]}`))
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		require.NoError(t, err)
		defer resp.Release()
		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Equal(t, `"0xdeadbeef"`, jrr.GetResultString())
		assert.Equal(t, int64(1), readerCalls.Load())
		assert.Equal(t, int64(1), okCalls.Load())
	})

	t.Run("transient 503 peer recovers on retry while OutOfGas peer stays permanently gated", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var gasCapCalls, transientCalls atomic.Int64
		gasCapSrv, _ := startFakeEvmServerWithHeads(t, "0x500", "0x400", func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_call" {
				gasCapCalls.Add(1)
				return nil, &jsonRpcErr{Code: -32603, Message: "Failed to call: InvalidTransaction(BasicOutOfGas(30000000))"}
			}
			return "0x0", nil
		})
		transientSrv, _ := startFakeEvmServerWithHeads(t, "0x500", "0x400", func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_call" {
				if transientCalls.Add(1) == 1 {
					return nil, &jsonRpcErr{Code: -32000, Message: "temporary backend unavailable", HTTPStatus: http.StatusServiceUnavailable}
				}
				return "0x0001", nil
			}
			return "0x0", nil
		})

		upCfgs := []*common.UpstreamConfig{
			{Id: "a-gascap", Type: common.UpstreamTypeEvm, Endpoint: gasCapSrv.URL, Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
			{Id: "b-transient", Type: common.UpstreamTypeEvm, Endpoint: transientSrv.URL, Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
		}
		netFailsafe := []*common.FailsafeConfig{{
			MatchMethod: "eth_call",
			Retry:       &common.RetryPolicyConfig{MaxAttempts: 3, Delay: common.Duration(20 * time.Millisecond)},
		}}
		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, netFailsafe)
		req := common.NewNormalizedRequest([]byte(
			`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001","data":"0x1234"},"0x100"]}`))
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		require.NoError(t, err)
		defer resp.Release()
		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Equal(t, `"0x0001"`, jrr.GetResultString())
		assert.Equal(t, int64(1), gasCapCalls.Load(), "gas-capped peer must stay gated after sweep 1")
		assert.Equal(t, int64(2), transientCalls.Load(), "503 peer must be retried and succeed")
	})
}
