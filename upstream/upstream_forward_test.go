package upstream

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/clients"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/failsafe"
	"github.com/erpc/erpc/health"
	"github.com/erpc/erpc/telemetry"
	"github.com/erpc/erpc/thirdparty"
	"github.com/erpc/erpc/util"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stubClient stands in for the transport: it answers each SendRequest with
// whatever fn decides, counting calls so tests can tell whether the upstream
// actually dialed.
type stubClient struct {
	typ   clients.ClientType
	calls atomic.Int32
	fn    func(ctx context.Context, req *common.NormalizedRequest, call int32) (*common.NormalizedResponse, error)
}

func (c *stubClient) GetType() clients.ClientType { return c.typ }

func (c *stubClient) SendRequest(ctx context.Context, req *common.NormalizedRequest) (*common.NormalizedResponse, error) {
	return c.fn(ctx, req, c.calls.Add(1))
}

func newStubClient(fn func(ctx context.Context, req *common.NormalizedRequest, call int32) (*common.NormalizedResponse, error)) *stubClient {
	return &stubClient{typ: clients.ClientTypeHttpJsonRpc, fn: fn}
}

func stubResult(req *common.NormalizedRequest, result string) *common.NormalizedResponse {
	jrr := common.MustNewJsonRpcResponseFromBytes([]byte("1"), []byte(result), nil)
	return common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(jrr)
}

func stubRpcError(req *common.NormalizedRequest) *common.NormalizedResponse {
	jrr := common.MustNewJsonRpcResponse(1, nil, common.NewErrJsonRpcExceptionExternal(-32000, "boom", ""))
	return common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(jrr)
}

func fwdReq(method string) *common.NormalizedRequest {
	return common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"` + method + `","params":[]}`))
}

type fwdEnv struct {
	ctx     context.Context
	logger  zerolog.Logger
	tracker *health.Tracker
	rlr     *RateLimitersRegistry
	vr      *thirdparty.VendorsRegistry
	cr      *clients.ClientRegistry
	ssr     data.SharedStateRegistry
}

func newFwdEnv(t *testing.T, rl *common.RateLimiterConfig) *fwdEnv {
	t.Helper()
	ctx := t.Context()
	lg := zerolog.Nop()
	if rl == nil {
		rl = &common.RateLimiterConfig{}
	}
	rlr, err := NewRateLimitersRegistry(ctx, rl, &lg)
	require.NoError(t, err)
	ssr, err := data.NewSharedStateRegistry(ctx, &lg, &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: common.DriverMemory,
			Memory: &common.MemoryConnectorConfig{MaxItems: 10_000, MaxTotalSize: "64MB"},
		},
	})
	require.NoError(t, err)
	return &fwdEnv{
		ctx:     ctx,
		logger:  lg,
		tracker: health.NewTracker(&lg, "prj", time.Minute),
		rlr:     rlr,
		vr:      thirdparty.NewVendorsRegistry(),
		cr:      clients.NewClientRegistry(&lg, "prj", nil, NewCompositeJsonRpcErrorExtractor()),
		ssr:     ssr,
	}
}

func (e *fwdEnv) newUpstream(t *testing.T, cfg *common.UpstreamConfig) (*Upstream, error) {
	t.Helper()
	if cfg.Endpoint == "" && cfg.VendorName == "" {
		cfg.Endpoint = "http://rpc1.localhost"
	}
	if cfg.Type == "" {
		cfg.Type = common.UpstreamTypeEvm
	}
	return NewUpstream(e.ctx, "prj", cfg, e.cr, e.rlr, e.vr, &e.logger, e.tracker, e.ssr)
}

// mustUpstream builds an upstream through NewUpstream and swaps its transport
// for the stub.
func (e *fwdEnv) mustUpstream(t *testing.T, cfg *common.UpstreamConfig, sc *stubClient) *Upstream {
	t.Helper()
	u, err := e.newUpstream(t, cfg)
	require.NoError(t, err)
	u.Client = sc
	return u
}

func breakerCfg() *common.CircuitBreakerPolicyConfig {
	return &common.CircuitBreakerPolicyConfig{
		FailureThresholdCount:    1,
		FailureThresholdCapacity: 1,
		HalfOpenAfter:            common.Duration(time.Hour),
		SuccessThresholdCount:    1,
		SuccessThresholdCapacity: 1,
	}
}

func TestUpstreamForward_SuccessRecordsAttemptAndLastValidResponse(t *testing.T) {
	env := newFwdEnv(t, nil)
	sc := newStubClient(func(_ context.Context, req *common.NormalizedRequest, _ int32) (*common.NormalizedResponse, error) {
		return stubResult(req, `"0xabc"`), nil
	})
	u := env.mustUpstream(t, &common.UpstreamConfig{Id: "fwd-ok"}, sc)

	req := fwdReq("eth_call")
	resp, err := u.Forward(env.ctx, req, false, false)
	require.NoError(t, err)
	require.NotNil(t, resp)

	assert.Same(t, u, resp.Upstream(), "the response is attributed to the upstream that served it")
	assert.Same(t, resp, req.LastValidResponse())
	assert.Same(t, u, req.LastUpstream())

	log := req.ExecState().UpstreamAttemptLog()
	require.Len(t, log, 1)
	assert.Equal(t, common.UpstreamOutcomeSuccess, log[0].Outcome)
	assert.Equal(t, "fwd-ok", log[0].UpstreamId)
	assert.Equal(t, common.SelectionReasonPrimary, log[0].Reason)
	assert.Equal(t, int64(1), log[0].CreditUnits, "a vendor without pricing costs one credit per request")
	assert.Empty(t, log[0].ErrorCode)

	m := env.tracker.GetUpstreamMethodMetrics(u, "eth_call", common.DataFinalityStateAll)
	assert.Equal(t, int64(1), m.RequestsTotal.Load())
	assert.Equal(t, int64(0), m.ErrorsTotal.Load())
}

func TestUpstreamForward_ResponseShapesClassifyOutcome(t *testing.T) {
	cases := []struct {
		name          string
		method        string
		resp          func(req *common.NormalizedRequest) *common.NormalizedResponse
		wantOutcome   common.UpstreamAttemptOutcome
		wantLastValid bool
	}{
		{"empty hex result on scalar method is success", "eth_call", func(r *common.NormalizedRequest) *common.NormalizedResponse { return stubResult(r, `"0x"`) }, common.UpstreamOutcomeSuccess, true},
		{"scalar placeholder on strict array method is empty", "eth_getLogs", func(r *common.NormalizedRequest) *common.NormalizedResponse { return stubResult(r, `"0x"`) }, common.UpstreamOutcomeEmpty, true},
		{"empty array on collection is empty", "eth_getLogs", func(r *common.NormalizedRequest) *common.NormalizedResponse { return stubResult(r, `[]`) }, common.UpstreamOutcomeEmpty, true},
		{"null result", "eth_getLogs", func(r *common.NormalizedRequest) *common.NormalizedResponse { return stubResult(r, `null`) }, common.UpstreamOutcomeEmpty, true},
		// An error body has no result: it reads as empty, and is never kept as the last valid response.
		{"json-rpc error body", "eth_getLogs", stubRpcError, common.UpstreamOutcomeEmpty, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newFwdEnv(t, nil)
			sc := newStubClient(func(_ context.Context, req *common.NormalizedRequest, _ int32) (*common.NormalizedResponse, error) {
				return tc.resp(req), nil
			})
			u := env.mustUpstream(t, &common.UpstreamConfig{Id: "fwd-shape"}, sc)
			req := fwdReq(tc.method)
			resp, err := u.Forward(env.ctx, req, false, false)
			require.NoError(t, err)
			require.NotNil(t, resp)
			log := req.ExecState().UpstreamAttemptLog()
			require.Len(t, log, 1)
			assert.Equal(t, tc.wantOutcome, log[0].Outcome)
			assert.Equal(t, tc.wantLastValid, req.LastValidResponse() != nil)
		})
	}
}

func TestUpstreamForward_ClientErrorsAreWrappedAndAccounted(t *testing.T) {
	endpoint, _ := url.Parse("http://rpc1.localhost")
	cases := []struct {
		name           string
		err            error
		wantCode       common.ErrorCode
		wantOutcome    common.UpstreamAttemptOutcome
		wantErrorCount int64
		wantRemoteRL   int64
		wantCredits    int64
	}{
		{"capacity exceeded", common.NewErrEndpointCapacityExceeded(errors.New("429")), common.ErrCodeEndpointCapacityExceeded, common.UpstreamOutcomeRateLimited, 0, 1, 1},
		{"missing data", common.NewErrEndpointMissingData(errors.New("no block"), nil), common.ErrCodeEndpointMissingData, common.UpstreamOutcomeMissingData, 0, 0, 1},
		{"request canceled", common.NewErrEndpointRequestCanceled(context.Canceled), common.ErrCodeEndpointRequestCanceled, common.UpstreamOutcomeCancelled, 0, 0, 1},
		{"execution reverted", common.NewErrEndpointExecutionException(errors.New("revert")), common.ErrCodeEndpointExecutionException, common.UpstreamOutcomeExecRevert, 0, 0, 1},
		{"server side", common.NewErrEndpointServerSideException(errors.New("500"), nil, 500), common.ErrCodeEndpointServerSideException, common.UpstreamOutcomeServerError, 1, 0, 1},
		{"transport failure", common.NewErrEndpointTransportFailure(endpoint, errors.New("refused")), common.ErrCodeEndpointTransportFailure, common.UpstreamOutcomeTransportError, 1, 0, 1},
		{"client side", common.NewErrEndpointClientSideException(errors.New("bad params")), common.ErrCodeEndpointClientSideException, common.UpstreamOutcomeClientError, 0, 0, 1},
		{"skipped by client", common.NewErrUpstreamRequestSkipped(errors.New("nope"), "fwd-err"), common.ErrCodeUpstreamRequestSkipped, common.UpstreamOutcomeSkipped, 0, 0, 0},
		{"unclassified error", errors.New("weird"), common.ErrCodeUpstreamRequest, common.UpstreamOutcomeServerError, 1, 0, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newFwdEnv(t, nil)
			sc := newStubClient(func(_ context.Context, req *common.NormalizedRequest, _ int32) (*common.NormalizedResponse, error) {
				// A revert carries a body; it must be released and the slot cleared.
				return stubResult(req, `"0x1"`), tc.err
			})
			u := env.mustUpstream(t, &common.UpstreamConfig{Id: "fwd-err"}, sc)
			req := fwdReq("eth_call")
			// Seed a previous valid response: only a revert must clear it.
			prev := stubResult(req, `"0x2"`)
			req.SetLastValidResponse(env.ctx, prev)

			resp, err := u.Forward(env.ctx, req, false, false)
			require.Error(t, err)
			assert.Nil(t, resp)
			assert.True(t, common.HasErrorCode(err, common.ErrCodeUpstreamRequest), "every client error is wrapped as ErrUpstreamRequest: %v", err)
			assert.True(t, common.HasErrorCode(err, tc.wantCode), "cause code %s preserved: %v", tc.wantCode, err)

			log := req.ExecState().UpstreamAttemptLog()
			require.Len(t, log, 1)
			assert.Equal(t, tc.wantOutcome, log[0].Outcome)
			assert.NotEmpty(t, log[0].ErrorCode)
			assert.Equal(t, tc.wantCredits, log[0].CreditUnits)

			m := env.tracker.GetUpstreamMethodMetrics(u, "eth_call", common.DataFinalityStateAll)
			assert.Equal(t, tc.wantErrorCount, m.ErrorsTotal.Load(), "error-rate counter")
			assert.Equal(t, tc.wantRemoteRL, m.RemoteRateLimitedTotal.Load(), "remote rate-limit counter")

			if tc.wantCode == common.ErrCodeEndpointExecutionException {
				assert.Nil(t, req.LastValidResponse(), "a revert invalidates the last valid response")
			} else {
				assert.Same(t, prev, req.LastValidResponse())
			}
		})
	}
}

func TestUpstreamForward_AttemptErrorDetailIsTruncated(t *testing.T) {
	old := AttemptErrorDetailMaxLen
	AttemptErrorDetailMaxLen = 16
	t.Cleanup(func() { AttemptErrorDetailMaxLen = old })

	env := newFwdEnv(t, nil)
	sc := newStubClient(func(context.Context, *common.NormalizedRequest, int32) (*common.NormalizedResponse, error) {
		return nil, common.NewErrEndpointServerSideException(errors.New("a very long upstream failure message"), nil, 500)
	})
	u := env.mustUpstream(t, &common.UpstreamConfig{Id: "fwd-trunc"}, sc)
	req := fwdReq("eth_call")
	_, err := u.Forward(env.ctx, req, false, false)
	require.Error(t, err)
	log := req.ExecState().UpstreamAttemptLog()
	require.Len(t, log, 1)
	assert.Len(t, log[0].ErrorDetail, 16)
	assert.Greater(t, len(err.Error()), 16, "the caller still gets the full error")
}

func TestUpstreamForward_UnresolvableMethodFailsBeforeDialing(t *testing.T) {
	env := newFwdEnv(t, nil)
	sc := newStubClient(func(context.Context, *common.NormalizedRequest, int32) (*common.NormalizedResponse, error) {
		t.Fatal("must not dial")
		return nil, nil
	})
	u := env.mustUpstream(t, &common.UpstreamConfig{Id: "fwd-bad"}, sc)
	_, err := u.Forward(env.ctx, common.NewNormalizedRequest([]byte(`{not json`)), false, false)
	require.Error(t, err)
	assert.True(t, common.HasErrorCode(err, common.ErrCodeUpstreamRequest))
	assert.Equal(t, int32(0), sc.calls.Load())
}

type syncingPoller struct{ mockEvmStatePollerEnhanced }

func (p *syncingPoller) SyncingState() common.EvmSyncingState { return common.EvmSyncingStateSyncing }

func TestUpstreamForward_SkipRules(t *testing.T) {
	okClient := func() *stubClient {
		return newStubClient(func(_ context.Context, req *common.NormalizedRequest, _ int32) (*common.NormalizedResponse, error) {
			return stubResult(req, `"0x1"`), nil
		})
	}
	cases := []struct {
		name      string
		cfg       *common.UpstreamConfig
		poller    common.EvmStatePoller
		useUps    string
		bypass    bool
		wantCause common.ErrorCode // empty = forwarded
	}{
		{name: "shadow upstream never serves", cfg: &common.UpstreamConfig{Id: "sk", Shadow: &common.ShadowUpstreamConfig{Enabled: true}}, wantCause: common.ErrCodeUpstreamShadowing},
		{name: "syncing upstream skipped when skipWhenSyncing", cfg: &common.UpstreamConfig{Id: "sk", Evm: &common.EvmUpstreamConfig{SkipWhenSyncing: util.BoolPtr(true)}}, poller: &syncingPoller{}, wantCause: common.ErrCodeUpstreamSyncing},
		{name: "syncing upstream served when skipWhenSyncing off", cfg: &common.UpstreamConfig{Id: "sk", Evm: &common.EvmUpstreamConfig{SkipWhenSyncing: util.BoolPtr(false)}}, poller: &syncingPoller{}},
		{name: "ignored method", cfg: &common.UpstreamConfig{Id: "sk", IgnoreMethods: []string{"eth_call"}}, wantCause: common.ErrCodeUpstreamMethodIgnored},
		{name: "ignored method bypassed", cfg: &common.UpstreamConfig{Id: "sk", IgnoreMethods: []string{"eth_call"}}, bypass: true},
		{name: "invalid ignore pattern skips with its error", cfg: &common.UpstreamConfig{Id: "sk", IgnoreMethods: []string{"(eth_"}}, wantCause: ""},
		{name: "use-upstream directive mismatch", cfg: &common.UpstreamConfig{Id: "sk"}, useUps: "other-*", wantCause: common.ErrCodeUpstreamNotAllowed},
		{name: "use-upstream directive match", cfg: &common.UpstreamConfig{Id: "sk"}, useUps: "s*"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newFwdEnv(t, nil)
			sc := okClient()
			u := env.mustUpstream(t, tc.cfg, sc)
			if tc.poller != nil {
				u.evmStatePoller = tc.poller
			}
			req := fwdReq("eth_call")
			if tc.useUps != "" {
				req.SetDirectives(&common.RequestDirectives{UseUpstream: tc.useUps})
			}
			resp, err := u.Forward(env.ctx, req, tc.bypass, false)
			skipped := tc.wantCause != "" || tc.name == "invalid ignore pattern skips with its error"
			if !skipped {
				require.NoError(t, err)
				require.NotNil(t, resp)
				assert.Equal(t, int32(1), sc.calls.Load())
				return
			}
			require.Error(t, err)
			assert.True(t, common.HasErrorCode(err, common.ErrCodeUpstreamRequestSkipped), "%v", err)
			if tc.wantCause != "" {
				assert.True(t, common.HasErrorCode(err, tc.wantCause), "%v", err)
			}
			assert.Equal(t, int32(0), sc.calls.Load(), "a skipped request never dials")
		})
	}
}

func TestUpstreamForward_RateLimitBudget(t *testing.T) {
	rl := &common.RateLimiterConfig{
		Store: &common.RateLimitStoreConfig{Driver: "memory"},
		Budgets: []*common.RateLimitBudgetConfig{{
			Id:    "one-call",
			Rules: []*common.RateLimitRuleConfig{{Method: "eth_call", MaxCount: 1, Period: common.RateLimitPeriodMinute}},
		}},
	}
	ok := func() *stubClient {
		return newStubClient(func(_ context.Context, req *common.NormalizedRequest, _ int32) (*common.NormalizedResponse, error) {
			return stubResult(req, `"0x1"`), nil
		})
	}

	t.Run("exhausted budget rejects without dialing", func(t *testing.T) {
		env := newFwdEnv(t, rl)
		sc := ok()
		u := env.mustUpstream(t, &common.UpstreamConfig{Id: "rl-a", RateLimitBudget: "one-call"}, sc)
		_, err := u.Forward(env.ctx, fwdReq("eth_call"), false, false)
		require.NoError(t, err)
		_, err = u.Forward(env.ctx, fwdReq("eth_call"), false, false)
		require.Error(t, err)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeUpstreamRateLimitRuleExceeded), "%v", err)
		assert.Equal(t, int32(1), sc.calls.Load())
	})

	t.Run("methods without a rule are unlimited", func(t *testing.T) {
		env := newFwdEnv(t, rl)
		sc := ok()
		u := env.mustUpstream(t, &common.UpstreamConfig{Id: "rl-b", RateLimitBudget: "one-call"}, sc)
		for range 3 {
			_, err := u.Forward(env.ctx, fwdReq("eth_getBalance"), false, false)
			require.NoError(t, err)
		}
		assert.Equal(t, int32(3), sc.calls.Load())
	})

	t.Run("unknown budget is an error", func(t *testing.T) {
		env := newFwdEnv(t, rl)
		sc := ok()
		u := env.mustUpstream(t, &common.UpstreamConfig{Id: "rl-c", RateLimitBudget: "missing"}, sc)
		_, err := u.Forward(env.ctx, fwdReq("eth_call"), false, false)
		require.Error(t, err)
		assert.True(t, common.HasErrorCode(err, "ErrRateLimitBudgetNotFound"), "%v", err)
		assert.Equal(t, int32(0), sc.calls.Load())
	})

	t.Run("credit mode charges the method's credit units", func(t *testing.T) {
		env := newFwdEnv(t, &common.RateLimiterConfig{
			Store: &common.RateLimitStoreConfig{Driver: "memory"},
			Budgets: []*common.RateLimitBudgetConfig{{
				Id:    "wallet",
				Rules: []*common.RateLimitRuleConfig{{Method: "*", MaxCount: 10, Period: common.RateLimitPeriodMinute}},
			}},
		})
		sc := ok()
		u := env.mustUpstream(t, &common.UpstreamConfig{
			Id:                 "rl-credit",
			RateLimitBudget:    "wallet",
			RateLimitCountMode: common.RateLimitCountModeCredit,
			CreditUnits:        map[string]int64{"eth_call": 5, "eth_chainId": 0},
		}, sc)
		for i := range 2 {
			_, err := u.Forward(env.ctx, fwdReq("eth_call"), false, false)
			require.NoError(t, err, "call %d fits in 10 credits", i)
		}
		_, err := u.Forward(env.ctx, fwdReq("eth_call"), false, false)
		require.Error(t, err)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeUpstreamRateLimitRuleExceeded))
		// A 0-credit method draws nothing from the exhausted wallet.
		_, err = u.Forward(env.ctx, fwdReq("eth_chainId"), false, false)
		require.NoError(t, err)
	})
}

func TestUpstream_RateLimitCost(t *testing.T) {
	cases := []struct {
		name string
		cfg  *common.UpstreamConfig
		want PermitCost
	}{
		{"request mode is one hit", &common.UpstreamConfig{}, requestPermit},
		{"credit mode uses the method cost", &common.UpstreamConfig{RateLimitCountMode: common.RateLimitCountModeCredit, CreditUnits: map[string]int64{"eth_call": 26}}, PermitCost{Hits: 26, Mode: common.RateLimitCountModeCredit}},
		{"credit mode zero cost is exempt", &common.UpstreamConfig{RateLimitCountMode: common.RateLimitCountModeCredit, CreditUnits: map[string]int64{"*": 0}}, PermitCost{Hits: 0, Mode: common.RateLimitCountModeCredit}},
		{"credit mode clamps to uint32", &common.UpstreamConfig{RateLimitCountMode: common.RateLimitCountModeCredit, CreditUnits: map[string]int64{"*": 1 << 40}}, PermitCost{Hits: 1<<32 - 1, Mode: common.RateLimitCountModeCredit}},
		{"credit mode without table falls back to one credit", &common.UpstreamConfig{RateLimitCountMode: common.RateLimitCountModeCredit}, PermitCost{Hits: 1, Mode: common.RateLimitCountModeCredit}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u := &Upstream{config: tc.cfg}
			assert.Equal(t, tc.want, u.rateLimitCost(fwdReq("eth_call")))
		})
	}
	var nilUps *Upstream
	assert.Equal(t, requestPermit, nilUps.rateLimitCost(fwdReq("eth_call")))
	assert.Equal(t, int64(0), nilUps.attemptCreditUnits(fwdReq("eth_call")))
}

func TestUpstreamForward_UnsupportedClientType(t *testing.T) {
	env := newFwdEnv(t, nil)
	sc := newStubClient(nil)
	sc.typ = clients.ClientType("Carrier-Pigeon")
	u := env.mustUpstream(t, &common.UpstreamConfig{Id: "fwd-pigeon"}, sc)
	_, err := u.Forward(env.ctx, fwdReq("eth_call"), false, false)
	require.Error(t, err)
	assert.True(t, common.HasErrorCode(err, "ErrUpstreamClientInitialization"), "%v", err)
	assert.Contains(t, err.Error(), "could not initialize upstream client")
}

func TestUpstreamForward_RetryPolicy(t *testing.T) {
	serverErr := func() error { return common.NewErrEndpointServerSideException(errors.New("503"), nil, 503) }
	retry := []*common.FailsafeConfig{{Retry: &common.RetryPolicyConfig{MaxAttempts: 3}}}

	t.Run("transient failures are retried until success", func(t *testing.T) {
		env := newFwdEnv(t, nil)
		sc := newStubClient(func(_ context.Context, req *common.NormalizedRequest, call int32) (*common.NormalizedResponse, error) {
			if call < 3 {
				return nil, serverErr()
			}
			return stubResult(req, `"0x1"`), nil
		})
		u := env.mustUpstream(t, &common.UpstreamConfig{Id: "rt-ok", Failsafe: retry}, sc)
		req := fwdReq("eth_call")
		resp, err := u.Forward(env.ctx, req, false, false)
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, int32(3), sc.calls.Load())
		snap := req.ExecState().Snapshot()
		assert.Equal(t, 3, snap.UpstreamAttempts)
		assert.Equal(t, 2, snap.UpstreamRetries)
		log := req.ExecState().UpstreamAttemptLog()
		require.Len(t, log, 3)
		assert.False(t, log[0].IsRetry)
		assert.True(t, log[2].IsRetry)
		assert.Equal(t, common.SelectionReasonRetry, log[2].Reason)
		assert.Equal(t, common.UpstreamOutcomeSuccess, log[2].Outcome)
	})

	t.Run("exhausted retries surface ErrFailsafeRetryExceeded", func(t *testing.T) {
		env := newFwdEnv(t, nil)
		sc := newStubClient(func(context.Context, *common.NormalizedRequest, int32) (*common.NormalizedResponse, error) {
			return nil, serverErr()
		})
		u := env.mustUpstream(t, &common.UpstreamConfig{Id: "rt-fail", Failsafe: retry}, sc)
		_, err := u.Forward(env.ctx, fwdReq("eth_call"), false, false)
		require.Error(t, err)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeFailsafeRetryExceeded), "%v", err)
		assert.Equal(t, int32(3), sc.calls.Load())
	})

	t.Run("non-retryable errors and write methods are attempted once", func(t *testing.T) {
		cases := []struct {
			method string
			err    error
		}{
			{"eth_sendTransaction", serverErr()},
			{"eth_call", common.NewErrEndpointExecutionException(errors.New("revert"))},
			{"eth_call", common.NewErrEndpointCapacityExceeded(errors.New("429"))},
		}
		for _, tc := range cases {
			env := newFwdEnv(t, nil)
			sc := newStubClient(func(context.Context, *common.NormalizedRequest, int32) (*common.NormalizedResponse, error) {
				return nil, tc.err
			})
			u := env.mustUpstream(t, &common.UpstreamConfig{Id: "rt-once", Failsafe: retry}, sc)
			_, err := u.Forward(env.ctx, fwdReq(tc.method), false, false)
			require.Error(t, err)
			assert.Equal(t, int32(1), sc.calls.Load(), "%s / %v", tc.method, tc.err)
		}
	})
}

func TestUpstreamForward_TimeoutPolicyFires(t *testing.T) {
	env := newFwdEnv(t, nil)
	sc := newStubClient(func(ctx context.Context, _ *common.NormalizedRequest, _ int32) (*common.NormalizedResponse, error) {
		<-ctx.Done()
		return nil, context.Cause(ctx)
	})
	u := env.mustUpstream(t, &common.UpstreamConfig{
		Id:       "to-fire",
		Failsafe: []*common.FailsafeConfig{{Timeout: &common.TimeoutPolicyConfig{Duration: common.NewStaticDuration(20 * time.Millisecond)}}},
	}, sc)
	req := fwdReq("eth_call")
	_, err := u.Forward(env.ctx, req, false, false)
	require.Error(t, err)
	assert.True(t, common.HasErrorCode(err, common.ErrCodeFailsafeTimeoutExceeded), "%v", err)
	log := req.ExecState().UpstreamAttemptLog()
	require.Len(t, log, 1)
	assert.Equal(t, common.UpstreamOutcomeTimeout, log[0].Outcome)
}

func TestUpstreamForward_CircuitBreakerOpensAndBlocks(t *testing.T) {
	env := newFwdEnv(t, nil)
	sc := newStubClient(func(context.Context, *common.NormalizedRequest, int32) (*common.NormalizedResponse, error) {
		return nil, common.NewErrEndpointServerSideException(errors.New("500"), nil, 500)
	})
	u := env.mustUpstream(t, &common.UpstreamConfig{
		Id:       "cb-forward",
		Failsafe: []*common.FailsafeConfig{{CircuitBreaker: breakerCfg()}},
	}, sc)

	transitions := telemetry.MetricUpstreamBreakerStateChange.WithLabelValues("prj", "cb-forward", "closed_to_open")
	before := testutil.ToFloat64(transitions)
	assert.Equal(t, failsafe.StateClosed, u.CircuitBreakerState())
	_, err := u.Forward(env.ctx, fwdReq("eth_call"), false, false)
	require.Error(t, err)
	assert.Equal(t, failsafe.StateOpen, u.CircuitBreakerState())
	assert.True(t, u.IsDown("eth_call", common.DataFinalityStateUnknown))

	req := fwdReq("eth_call")
	_, err = u.Forward(env.ctx, req, false, false)
	require.Error(t, err)
	assert.True(t, common.HasErrorCode(err, common.ErrCodeFailsafeCircuitBreakerOpen), "%v", err)
	assert.Equal(t, int32(1), sc.calls.Load(), "an open breaker never dials")
	_ = req

	// The transition hook wired by NewUpstream feeds the breaker metric (async).
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(transitions) == before+1
	}, 5*time.Second, 10*time.Millisecond)
}

// A node that accepts requests and never answers is the breaker's main case:
// its own timeout opens the circuit, while a caller walking away or bringing
// an already-short deadline does not.
func TestUpstreamForward_CircuitBreakerOpensOnHungUpstream(t *testing.T) {
	env := newFwdEnv(t, nil)
	sc := newStubClient(func(context.Context, *common.NormalizedRequest, int32) (*common.NormalizedResponse, error) {
		return nil, common.NewErrEndpointRequestCanceled(context.Canceled)
	})
	u := env.mustUpstream(t, &common.UpstreamConfig{
		Id:       "cb-hung",
		Failsafe: []*common.FailsafeConfig{{CircuitBreaker: breakerCfg()}},
	}, sc)

	_, err := u.Forward(env.ctx, fwdReq("eth_call"), false, false)
	require.Error(t, err)
	assert.Equal(t, failsafe.StateClosed, u.CircuitBreakerState(), "a caller-side cancellation never moves the breaker")

	sc.fn = func(context.Context, *common.NormalizedRequest, int32) (*common.NormalizedResponse, error) {
		return nil, common.NewErrEndpointRequestTimeout(time.Second, context.DeadlineExceeded)
	}
	_, err = u.Forward(env.ctx, fwdReq("eth_call"), false, false)
	require.Error(t, err)
	assert.Equal(t, failsafe.StateOpen, u.CircuitBreakerState(), "an endpoint timeout is a breaker failure")
	assert.True(t, u.IsDown("eth_call", common.DataFinalityStateUnknown))

	_, err = u.Forward(env.ctx, fwdReq("eth_call"), false, false)
	require.Error(t, err)
	assert.True(t, common.HasErrorCode(err, common.ErrCodeFailsafeCircuitBreakerOpen), "%v", err)
	assert.Equal(t, int32(2), sc.calls.Load(), "an open breaker never dials")

	t.Run("caller deadline expiry does not open breaker", func(t *testing.T) {
		env := newFwdEnv(t, nil)
		sc := newStubClient(func(ctx context.Context, _ *common.NormalizedRequest, _ int32) (*common.NormalizedResponse, error) {
			<-ctx.Done()
			return nil, common.NewErrEndpointRequestTimeout(time.Millisecond, context.Cause(ctx))
		})
		u := env.mustUpstream(t, &common.UpstreamConfig{
			Id:       "cb-caller-deadline",
			Failsafe: []*common.FailsafeConfig{{CircuitBreaker: breakerCfg()}},
		}, sc)

		callerCtx, cancel := context.WithDeadline(env.ctx, time.Now().Add(5*time.Millisecond))
		defer cancel()

		_, err := u.Forward(callerCtx, fwdReq("eth_call"), false, false)
		require.Error(t, err)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeEndpointRequestTimeout), "%v", err)
		assert.Equal(t, failsafe.StateClosed, u.CircuitBreakerState(), "a caller-expired deadline must not poison a healthy upstream's breaker")
		assert.False(t, u.IsDown("eth_call", common.DataFinalityStateUnknown))
	})

	t.Run("upstream failsafe timeout opens breaker", func(t *testing.T) {
		env := newFwdEnv(t, nil)
		sc := newStubClient(func(ctx context.Context, _ *common.NormalizedRequest, _ int32) (*common.NormalizedResponse, error) {
			<-ctx.Done()
			return nil, common.NewErrEndpointRequestTimeout(10*time.Millisecond, context.Cause(ctx))
		})
		u := env.mustUpstream(t, &common.UpstreamConfig{
			Id: "cb-own-timeout",
			Failsafe: []*common.FailsafeConfig{{
				Timeout:        &common.TimeoutPolicyConfig{Duration: common.NewStaticDuration(10 * time.Millisecond)},
				CircuitBreaker: breakerCfg(),
			}},
		}, sc)

		_, err := u.Forward(env.ctx, fwdReq("eth_call"), false, false)
		require.Error(t, err)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeFailsafeTimeoutExceeded), "%v", err)
		assert.Equal(t, failsafe.StateOpen, u.CircuitBreakerState(), "an upstream failsafe timeout opens the breaker")
		assert.True(t, u.IsDown("eth_call", common.DataFinalityStateUnknown))
	})

	t.Run("outer network timeout does not open breaker", func(t *testing.T) {
		for _, tc := range []struct {
			name            string
			upstreamTimeout *common.TimeoutPolicyConfig
		}{
			{
				name:            "without upstream timeout",
				upstreamTimeout: nil,
			},
			{
				name:            "with longer upstream timeout",
				upstreamTimeout: &common.TimeoutPolicyConfig{Duration: common.NewStaticDuration(5 * time.Second)},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				env := newFwdEnv(t, nil)
				sc := newStubClient(func(ctx context.Context, _ *common.NormalizedRequest, _ int32) (*common.NormalizedResponse, error) {
					<-ctx.Done()
					return nil, common.NewErrEndpointRequestTimeout(15*time.Millisecond, context.Cause(ctx))
				})
				u := env.mustUpstream(t, &common.UpstreamConfig{
					Id: "cb-outer-net-timeout",
					Failsafe: []*common.FailsafeConfig{{
						Timeout:        tc.upstreamTimeout,
						CircuitBreaker: breakerCfg(),
					}},
				}, sc)

				netCtx, cancel := context.WithTimeoutCause(env.ctx, 15*time.Millisecond, common.ErrDynamicTimeoutExceeded)
				defer cancel()

				_, err := u.Forward(netCtx, fwdReq("eth_call"), false, false)
				require.Error(t, err)
				assert.Equal(t, failsafe.StateClosed, u.CircuitBreakerState(),
					"outer network timeout (ErrDynamicTimeoutExceeded) must not open upstream breaker")
				assert.False(t, u.IsDown("eth_call", common.DataFinalityStateUnknown))
			})
		}
	})

	t.Run("shared HTTP batch mixed deadlines do not open breaker while hung batch does", func(t *testing.T) {
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-release
		}))
		t.Cleanup(func() {
			close(release)
			srv.Close()
		})

		env := newFwdEnv(t, nil)
		batchCfg := &common.JsonRpcUpstreamConfig{
			SupportsBatch: util.BoolPtr(true),
			BatchMaxSize:  2,
			BatchMaxWait:  common.Duration(time.Second),
		}

		// Mixed-deadline batch: 1 short caller deadline + 1 healthy bystander.
		// Neither request should trip the upstream circuit breaker.
		uMixed, err := env.newUpstream(t, &common.UpstreamConfig{
			Id:       "cb-batch-mixed",
			Endpoint: srv.URL,
			JsonRpc:  batchCfg,
			Failsafe: []*common.FailsafeConfig{{CircuitBreaker: breakerCfg()}},
		})
		require.NoError(t, err)

		shortCtx, shortCancel := context.WithTimeout(env.ctx, 40*time.Millisecond)
		defer shortCancel()
		longCtx, longCancel := context.WithTimeout(env.ctx, 5*time.Second)
		defer longCancel()

		req1 := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[]}`))
		req2 := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":2,"method":"eth_call","params":[]}`))

		var wg sync.WaitGroup
		var err1, err2 error
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, err1 = uMixed.Forward(shortCtx, req1, false, false)
		}()
		go func() {
			defer wg.Done()
			_, err2 = uMixed.Forward(longCtx, req2, false, false)
		}()
		wg.Wait()

		require.Error(t, err1)
		assert.True(t, common.HasErrorCode(err1, common.ErrCodeEndpointRequestTimeout), "got %v", err1)
		require.Error(t, err2)
		assert.True(t, common.HasErrorCode(err2, common.ErrCodeEndpointRequestTimeout), "got %v", err2)
		assert.True(t, errors.Is(err2, common.ErrSharedBatchDeadlineExceeded),
			"bystander error must wrap ErrSharedBatchDeadlineExceeded: %v", err2)
		assert.Equal(t, failsafe.StateClosed, uMixed.CircuitBreakerState(),
			"shared HTTP batch earliest-deadline bystander must not poison upstream breaker")
		assert.False(t, uMixed.IsDown("eth_call", common.DataFinalityStateUnknown))

		// Genuine hung batched upstream where upstream failsafe timeout fires
		// must still open the breaker.
		uHung, err := env.newUpstream(t, &common.UpstreamConfig{
			Id:       "cb-batch-hung",
			Endpoint: srv.URL,
			JsonRpc:  batchCfg,
			Failsafe: []*common.FailsafeConfig{{
				Timeout:        &common.TimeoutPolicyConfig{Duration: common.NewStaticDuration(30 * time.Millisecond)},
				CircuitBreaker: breakerCfg(),
			}},
		})
		require.NoError(t, err)

		req3 := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":3,"method":"eth_call","params":[]}`))
		req4 := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":4,"method":"eth_call","params":[]}`))

		var err3, err4 error
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, err3 = uHung.Forward(env.ctx, req3, false, false)
		}()
		go func() {
			defer wg.Done()
			_, err4 = uHung.Forward(env.ctx, req4, false, false)
		}()
		wg.Wait()

		require.Error(t, err3)
		require.Error(t, err4)
		assert.Equal(t, failsafe.StateOpen, uHung.CircuitBreakerState(),
			"hung batched upstream hitting its own timeout must open breaker")
		assert.True(t, uHung.IsDown("eth_call", common.DataFinalityStateUnknown))
	})
}

func TestUpstreamForward_HedgeWinsOverSlowPrimary(t *testing.T) {
	env := newFwdEnv(t, nil)
	sc := newStubClient(func(ctx context.Context, req *common.NormalizedRequest, call int32) (*common.NormalizedResponse, error) {
		if call == 1 {
			<-ctx.Done()
			return nil, common.NewErrEndpointRequestCanceled(ctx.Err())
		}
		return stubResult(req, `"0x1"`), nil
	})
	u := env.mustUpstream(t, &common.UpstreamConfig{
		Id:       "hedge-win",
		Failsafe: []*common.FailsafeConfig{{Hedge: &common.HedgePolicyConfig{MaxCount: 1, Delay: common.NewStaticDuration(10 * time.Millisecond)}}},
	}, sc)
	req := fwdReq("eth_getBalance")
	resp, err := u.Forward(env.ctx, req, false, false)
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, 1, req.ExecState().Snapshot().UpstreamHedges)
	require.Eventually(t, func() bool { return len(req.ExecState().UpstreamAttemptLog()) == 2 }, 5*time.Second, 5*time.Millisecond)
	var hedged *common.UpstreamAttempt
	for _, a := range req.ExecState().UpstreamAttemptLog() {
		if a.IsHedge {
			a := a
			hedged = &a
		}
	}
	require.NotNil(t, hedged, "the hedge attempt is recorded as such")
	assert.Equal(t, common.UpstreamOutcomeSuccess, hedged.Outcome)
	assert.Equal(t, common.SelectionReasonHedge, hedged.Reason)
	// Hedges are speculative fan-out: they do not inflate the request counter.
	m := env.tracker.GetUpstreamMethodMetrics(u, "eth_getBalance", common.DataFinalityStateAll)
	assert.Equal(t, int64(1), m.RequestsTotal.Load())
}

func TestUpstreamForward_NetworkHedgeFlagSkipsRateCounters(t *testing.T) {
	env := newFwdEnv(t, nil)
	sc := newStubClient(func(context.Context, *common.NormalizedRequest, int32) (*common.NormalizedResponse, error) {
		return nil, common.NewErrEndpointServerSideException(errors.New("500"), nil, 500)
	})
	u := env.mustUpstream(t, &common.UpstreamConfig{Id: "net-hedge"}, sc)
	req := fwdReq("eth_call")
	_, err := u.Forward(env.ctx, req, false, true)
	require.Error(t, err)
	m := env.tracker.GetUpstreamMethodMetrics(u, "eth_call", common.DataFinalityStateAll)
	assert.Equal(t, int64(0), m.RequestsTotal.Load())
	assert.Equal(t, int64(0), m.ErrorsTotal.Load())
	log := req.ExecState().UpstreamAttemptLog()
	require.Len(t, log, 1)
	assert.True(t, log[0].IsHedge)
}

func TestUpstreamForward_AutoTunerShrinksBudgetUnderRemoteThrottling(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		wantMax uint32
	}{
		{"remote 429s shrink the budget", common.NewErrEndpointCapacityExceeded(errors.New("429")), 50},
		{"clean traffic grows the budget", nil, 150},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rule := &common.RateLimitRuleConfig{Method: "eth_call", MaxCount: 100, Period: common.RateLimitPeriodMinute}
			env := newFwdEnv(t, &common.RateLimiterConfig{
				Store:   &common.RateLimitStoreConfig{Driver: "memory"},
				Budgets: []*common.RateLimitBudgetConfig{{Id: "tuned", Rules: []*common.RateLimitRuleConfig{rule}}},
			})
			sc := newStubClient(func(_ context.Context, req *common.NormalizedRequest, _ int32) (*common.NormalizedResponse, error) {
				if tc.err != nil {
					return nil, tc.err
				}
				return stubResult(req, `"0x1"`), nil
			})
			u := env.mustUpstream(t, &common.UpstreamConfig{
				Id:              "tuned-ups",
				RateLimitBudget: "tuned",
				RateLimitAutoTune: &common.RateLimitAutoTuneConfig{
					Enabled:            util.BoolPtr(true),
					AdjustmentPeriod:   common.Duration(time.Hour),
					ErrorRateThreshold: 0.1,
					IncreaseFactor:     1.5,
					DecreaseFactor:     0.5,
					MinBudget:          10,
					MaxBudget:          1000,
				},
			}, sc)
			require.NotNil(t, u.rateLimiterAutoTuner)

			// The first sample opens the window; the next ten accumulate in it.
			for range 11 {
				_, _ = u.Forward(env.ctx, fwdReq("eth_call"), false, false)
			}
			assert.Equal(t, uint32(100), rule.MaxCount, "no adjustment inside the window")

			u.rateLimiterAutoTuner.mu.Lock()
			u.rateLimiterAutoTuner.lastAdjustments["eth_call"] = time.Now().Add(-2 * time.Hour)
			u.rateLimiterAutoTuner.mu.Unlock()
			_, _ = u.Forward(env.ctx, fwdReq("eth_call"), false, false)
			assert.Equal(t, tc.wantMax, rule.MaxCount)
		})
	}
}

func (*syncingPoller) HeadBackingOff() bool       { return false }
func (*syncingPoller) CallGasCap() (uint64, bool) { return 0, false }

func TestUpstreamExecutor_PermanentMissingData_NoRetryAndNoBreakerFailure(t *testing.T) {
	md := common.NewErrEndpointMissingData(
		common.NewErrJsonRpcExceptionInternal(12, 12, "requested epoch was a null round (6568208)", nil, nil),
		nil,
	)
	md.(*common.ErrEndpointMissingData).WithPermanentMissingData(true)

	exec := &upstreamExecutor{
		cfg: &common.UpstreamFailsafeConfig{
			Retry: &common.RetryPolicyConfig{MaxAttempts: 3},
		},
	}
	req := fwdReq("eth_getBlockByNumber")
	req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})

	assert.False(t, exec.shouldRetry(req, nil, md, 0),
		"permanent missing-data verdict must not retry against the same upstream even when RetryEmpty=true")
	assert.Equal(t, failsafe.OutcomeIgnore, upstreamBreakerOutcome(context.Background(), nil, md),
		"permanent missing-data verdict must not count as a circuit-breaker failure")

	// Transient missing data with RetryEmpty=true still retries.
	transient := common.NewErrEndpointMissingData(errors.New("block not found"), nil)
	assert.True(t, exec.shouldRetry(req, nil, transient, 0),
		"transient missing data with RetryEmpty=true must still retry")
}

func TestUpstreamForward_AttemptMetricExcludesCacheActivity(t *testing.T) {
	env := newFwdEnv(t, nil)
	sc := newStubClient(func(_ context.Context, req *common.NormalizedRequest, _ int32) (*common.NormalizedResponse, error) {
		return stubResult(req, `"0x1"`), nil
	})
	u := env.mustUpstream(t, &common.UpstreamConfig{Id: "fwd-cache-iso"}, sc)

	req := fwdReq("eth_call")
	st := req.ExecState()
	st.CacheAttempts.Store(2)
	st.CacheRetries.Store(1)
	st.CacheHedges.Store(1)

	m1 := telemetry.CounterHandle(telemetry.MetricUpstreamRequestTotal,
		u.ProjectId, u.VendorName(), u.NetworkLabel(), "fwd-cache-iso", "eth_call",
		"1", req.CompositeType(), common.DataFinalityStateUnknown.String(), req.UserId(), req.AgentName())
	m3 := telemetry.CounterHandle(telemetry.MetricUpstreamRequestTotal,
		u.ProjectId, u.VendorName(), u.NetworkLabel(), "fwd-cache-iso", "eth_call",
		"3", req.CompositeType(), common.DataFinalityStateUnknown.String(), req.UserId(), req.AgentName())
	selPrimary := telemetry.MetricUpstreamSelectionTotal.WithLabelValues(
		u.ProjectId, u.NetworkLabel(), "fwd-cache-iso", "eth_call",
		string(common.SelectionReasonPrimary), common.DataFinalityStateUnknown.String())
	selRetry := telemetry.MetricUpstreamSelectionTotal.WithLabelValues(
		u.ProjectId, u.NetworkLabel(), "fwd-cache-iso", "eth_call",
		string(common.SelectionReasonRetry), common.DataFinalityStateUnknown.String())
	outClean := telemetry.MetricUpstreamAttemptOutcomeTotal.WithLabelValues(
		u.ProjectId, u.NetworkLabel(), "fwd-cache-iso", "eth_call",
		string(common.UpstreamOutcomeSuccess), "false", "false", common.DataFinalityStateUnknown.String())

	m1Before := testutil.ToFloat64(m1)
	m3Before := testutil.ToFloat64(m3)
	selPrimaryBefore := testutil.ToFloat64(selPrimary)
	selRetryBefore := testutil.ToFloat64(selRetry)
	outCleanBefore := testutil.ToFloat64(outClean)

	resp, err := u.Forward(env.ctx, req, false, false)
	require.NoError(t, err)
	require.NotNil(t, resp)

	assert.Equal(t, m1Before+1, testutil.ToFloat64(m1), "first upstream attempt must emit attempt=1")
	assert.Equal(t, m3Before, testutil.ToFloat64(m3), "cache attempts must not inflate attempt label")
	assert.Equal(t, selPrimaryBefore+1, testutil.ToFloat64(selPrimary))
	assert.Equal(t, selRetryBefore, testutil.ToFloat64(selRetry), "cache retries must not mark upstream selection as retry")
	assert.Equal(t, outCleanBefore+1, testutil.ToFloat64(outClean))

	snap := st.Snapshot()
	assert.Equal(t, 1, snap.UpstreamAttempts)
	assert.Equal(t, 2, snap.CacheAttempts)
	assert.Equal(t, 3, snap.Attempts, "ExecState total Attempts stays UpstreamAttempts + CacheAttempts")

	attLog := st.UpstreamAttemptLog()
	require.Len(t, attLog, 1)
	assert.Equal(t, 1, attLog[0].AttemptIdx)
	assert.False(t, attLog[0].IsRetry)
	assert.Equal(t, common.SelectionReasonPrimary, attLog[0].Reason)
}

func TestUpstreamForward_RetryPolicyAttemptLabelsExcludeCache(t *testing.T) {
	serverErr := func() error { return common.NewErrEndpointServerSideException(errors.New("503"), nil, 503) }
	retry := []*common.FailsafeConfig{{Retry: &common.RetryPolicyConfig{MaxAttempts: 3}}}

	env := newFwdEnv(t, nil)
	sc := newStubClient(func(_ context.Context, req *common.NormalizedRequest, call int32) (*common.NormalizedResponse, error) {
		if call < 3 {
			return nil, serverErr()
		}
		return stubResult(req, `"0x1"`), nil
	})
	u := env.mustUpstream(t, &common.UpstreamConfig{Id: "rt-cache-iso", Failsafe: retry}, sc)

	req := fwdReq("eth_call")
	req.ExecState().CacheAttempts.Store(2)

	before := make(map[string]float64, 5)
	for _, att := range []string{"1", "2", "3", "4", "5"} {
		c := telemetry.CounterHandle(telemetry.MetricUpstreamRequestTotal,
			u.ProjectId, u.VendorName(), u.NetworkLabel(), "rt-cache-iso", "eth_call",
			att, req.CompositeType(), common.DataFinalityStateUnknown.String(), req.UserId(), req.AgentName())
		before[att] = testutil.ToFloat64(c)
	}

	resp, err := u.Forward(env.ctx, req, false, false)
	require.NoError(t, err)
	require.NotNil(t, resp)

	for _, att := range []string{"1", "2", "3"} {
		c := telemetry.CounterHandle(telemetry.MetricUpstreamRequestTotal,
			u.ProjectId, u.VendorName(), u.NetworkLabel(), "rt-cache-iso", "eth_call",
			att, req.CompositeType(), common.DataFinalityStateUnknown.String(), req.UserId(), req.AgentName())
		assert.Equal(t, before[att]+1, testutil.ToFloat64(c), "upstream attempt %s must increment once", att)
	}
	for _, att := range []string{"4", "5"} {
		c := telemetry.CounterHandle(telemetry.MetricUpstreamRequestTotal,
			u.ProjectId, u.VendorName(), u.NetworkLabel(), "rt-cache-iso", "eth_call",
			att, req.CompositeType(), common.DataFinalityStateUnknown.String(), req.UserId(), req.AgentName())
		assert.Equal(t, before[att], testutil.ToFloat64(c), "cache attempts must not shift retries to attempt %s", att)
	}

	attLog := req.ExecState().UpstreamAttemptLog()
	require.Len(t, attLog, 3)
	assert.Equal(t, 1, attLog[0].AttemptIdx)
	assert.Equal(t, 2, attLog[1].AttemptIdx)
	assert.Equal(t, 3, attLog[2].AttemptIdx)
}

func TestUpstreamForward_PolicyBypassCountsUpstreamAttempts(t *testing.T) {
	policies := []struct {
		name   string
		policy common.UpstreamPolicies
	}{
		{"timeout-only", common.UpstreamPoliciesTimeoutOnly},
		{"head-ask", common.UpstreamPoliciesHeadAsk},
		{"tracker", common.UpstreamPoliciesTracker},
		{"tracker-fill", common.UpstreamPoliciesTrackerFill},
	}
	for _, tc := range policies {
		t.Run(tc.name, func(t *testing.T) {
			env := newFwdEnv(t, nil)
			sc := newStubClient(func(_ context.Context, req *common.NormalizedRequest, _ int32) (*common.NormalizedResponse, error) {
				return stubResult(req, `"0x1"`), nil
			})
			upsId := "bypass-" + tc.name
			u := env.mustUpstream(t, &common.UpstreamConfig{Id: upsId}, sc)

			req := fwdReq("eth_blockNumber")
			req.SetDirectives(&common.RequestDirectives{UpstreamPolicies: tc.policy})
			req.ExecState().CacheAttempts.Store(1)

			m0 := telemetry.CounterHandle(telemetry.MetricUpstreamRequestTotal,
				u.ProjectId, u.VendorName(), u.NetworkLabel(), upsId, "eth_blockNumber",
				"0", req.CompositeType(), common.DataFinalityStateUnknown.String(), req.UserId(), req.AgentName())
			m1 := telemetry.CounterHandle(telemetry.MetricUpstreamRequestTotal,
				u.ProjectId, u.VendorName(), u.NetworkLabel(), upsId, "eth_blockNumber",
				"1", req.CompositeType(), common.DataFinalityStateUnknown.String(), req.UserId(), req.AgentName())
			m2 := telemetry.CounterHandle(telemetry.MetricUpstreamRequestTotal,
				u.ProjectId, u.VendorName(), u.NetworkLabel(), upsId, "eth_blockNumber",
				"2", req.CompositeType(), common.DataFinalityStateUnknown.String(), req.UserId(), req.AgentName())

			m0Before, m1Before, m2Before := testutil.ToFloat64(m0), testutil.ToFloat64(m1), testutil.ToFloat64(m2)

			_, err := u.Forward(env.ctx, req, false, false)
			require.NoError(t, err)
			assert.Equal(t, m0Before, testutil.ToFloat64(m0), "must not emit attempt=0")
			assert.Equal(t, m1Before+1, testutil.ToFloat64(m1), "first upstream send must emit attempt=1")
			assert.Equal(t, m2Before, testutil.ToFloat64(m2), "cache attempt must not shift first send to attempt=2")

			// A second upstream send on the same request (e.g. tracker sweep) emits attempt=2.
			_, err = u.Forward(env.ctx, req, false, false)
			require.NoError(t, err)
			assert.Equal(t, m2Before+1, testutil.ToFloat64(m2), "second upstream send must emit attempt=2")
			assert.Equal(t, 2, req.ExecState().Snapshot().UpstreamAttempts)
		})
	}
}

func TestUpstreamForward_OpenBreakerDoesNotConsumeUpstreamAttempt(t *testing.T) {
	env := newFwdEnv(t, nil)
	scFail := newStubClient(func(context.Context, *common.NormalizedRequest, int32) (*common.NormalizedResponse, error) {
		return nil, common.NewErrEndpointServerSideException(errors.New("500"), nil, 500)
	})
	scOk := newStubClient(func(_ context.Context, req *common.NormalizedRequest, _ int32) (*common.NormalizedResponse, error) {
		return stubResult(req, `"0x1"`), nil
	})
	u1 := env.mustUpstream(t, &common.UpstreamConfig{
		Id:       "cb-open-u1",
		Failsafe: []*common.FailsafeConfig{{CircuitBreaker: breakerCfg()}},
	}, scFail)
	u2 := env.mustUpstream(t, &common.UpstreamConfig{Id: "cb-open-u2"}, scOk)

	// Trip u1's circuit breaker.
	_, err := u1.Forward(env.ctx, fwdReq("eth_call"), false, false)
	require.Error(t, err)
	require.Equal(t, failsafe.StateOpen, u1.CircuitBreakerState())

	req := fwdReq("eth_call")
	m1 := telemetry.CounterHandle(telemetry.MetricUpstreamRequestTotal,
		u2.ProjectId, u2.VendorName(), u2.NetworkLabel(), "cb-open-u2", "eth_call",
		"1", req.CompositeType(), common.DataFinalityStateUnknown.String(), req.UserId(), req.AgentName())
	m1Before := testutil.ToFloat64(m1)

	_, err = u1.Forward(env.ctx, req, false, false)
	require.Error(t, err)
	assert.True(t, common.HasErrorCode(err, common.ErrCodeFailsafeCircuitBreakerOpen))
	assert.Equal(t, 0, req.ExecState().Snapshot().UpstreamAttempts, "open breaker never dialed and must not consume an upstream attempt")

	resp, err := u2.Forward(env.ctx, req, false, false)
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, m1Before+1, testutil.ToFloat64(m1), "first upstream actually dialed must emit attempt=1")
	assert.Equal(t, 1, req.ExecState().Snapshot().UpstreamAttempts)
}
