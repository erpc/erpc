package erpc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/telemetry"
	"github.com/erpc/erpc/thirdparty"
	"github.com/erpc/erpc/upstream"
	"github.com/erpc/erpc/util"
	"github.com/h2non/gock"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// shadowCmpFixture is a bootstrapped project with primary rpc1 and the given
// shadow upstreams on network evm:123.
type shadowCmpFixture struct {
	ctx     context.Context
	prj     *PreparedProject
	network *Network
}

// newShadowCmpFixture bootstraps the project; tweak, when set, edits the
// primary's and the network's config first.
func newShadowCmpFixture(t *testing.T, projectId string, tweak func(primary *common.UpstreamConfig, network *common.NetworkConfig), shadows ...*common.UpstreamConfig) *shadowCmpFixture {
	t.Helper()
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: "memory",
			Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
		},
	})
	require.NoError(t, err)
	rlr, err := upstream.NewRateLimitersRegistry(ctx, &common.RateLimiterConfig{}, &log.Logger)
	require.NoError(t, err)

	primary := &common.UpstreamConfig{
		Id:       "rpc1",
		Type:     common.UpstreamTypeEvm,
		Endpoint: "http://rpc1.localhost",
		Evm: &common.EvmUpstreamConfig{
			ChainId:             123,
			StatePollerInterval: common.Duration(200 * time.Millisecond),
			StatePollerDebounce: common.Duration(50 * time.Millisecond),
		},
	}
	netCfg := &common.NetworkConfig{
		Architecture: common.ArchitectureEvm,
		Evm:          &common.EvmNetworkConfig{ChainId: 123},
	}
	if tweak != nil {
		tweak(primary, netCfg)
	}
	ups := []*common.UpstreamConfig{primary}
	for _, s := range shadows {
		s.Type = common.UpstreamTypeEvm
		if s.Evm == nil {
			s.Evm = &common.EvmUpstreamConfig{}
		}
		s.Evm.ChainId = 123
		s.Evm.StatePollerInterval = common.Duration(200 * time.Millisecond)
		s.Evm.StatePollerDebounce = common.Duration(50 * time.Millisecond)
		if s.Shadow == nil {
			s.Shadow = &common.ShadowUpstreamConfig{}
		}
		s.Shadow.Enabled = true
		ups = append(ups, s)
	}

	reg, err := NewProjectsRegistry(ctx, &log.Logger, []*common.ProjectConfig{{
		Id:        projectId,
		Networks:  []*common.NetworkConfig{netCfg},
		Upstreams: ups,
	}}, ssr, nil, nil, rlr, thirdparty.NewVendorsRegistry(), nil, nil)
	require.NoError(t, err)
	reg.Bootstrap(ctx)

	prj, err := reg.GetProject(projectId)
	require.NoError(t, err)
	network, err := prj.GetNetwork(ctx, util.EvmNetworkId(123))
	require.NoError(t, err)
	require.Len(t, network.ShadowUpstreams(), len(shadows), "every shadow upstream is registered as shadow")

	return &shadowCmpFixture{ctx: ctx, prj: prj, network: network}
}

// shadowUpstream returns the registered shadow upstream with the given id.
func (f *shadowCmpFixture) shadowUpstream(t *testing.T, id string) *upstream.Upstream {
	t.Helper()
	for _, u := range f.network.ShadowUpstreams() {
		if u.Id() == id {
			return u
		}
	}
	t.Fatalf("shadow upstream %s not found", id)
	return nil
}

// shadowCmpWaitHead blocks until the upstream's state poller reports the given head.
func shadowCmpWaitHead(t *testing.T, u *upstream.Upstream, head int64) {
	t.Helper()
	require.Eventually(t, func() bool {
		sp := u.EvmStatePoller()
		return sp != nil && sp.LatestBlock() == head
	}, 3*time.Second, 10*time.Millisecond, "poller for %s should settle on %d (poller=%v)", u.Id(), head, func() interface{} {
		if sp := u.EvmStatePoller(); sp != nil {
			return sp.LatestBlock()
		}
		return nil
	}())
}

// shadowCmpHits records the request bodies one mocked host receives for one method.
type shadowCmpHits struct {
	mu     sync.Mutex
	bodies []string
}

func (h *shadowCmpHits) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.bodies)
}

func (h *shadowCmpHits) last() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.bodies) == 0 {
		return ""
	}
	return h.bodies[len(h.bodies)-1]
}

// shadowCmpMock answers every `method` call to `host` with `reply` (a JSON-RPC
// envelope) and records the request bodies.
func shadowCmpMock(host, method, reply string) *shadowCmpHits {
	h := &shadowCmpHits{}
	gockWhole("http://"+host, func(req *gock.Request) {
		req.Post("").Persist().
			Filter(func(r *http.Request) bool {
				if r.URL.Host != host {
					return false
				}
				body := util.SafeReadBody(r)
				if !strings.Contains(body, `"`+method+`"`) {
					return false
				}
				h.mu.Lock()
				h.bodies = append(h.bodies, body)
				h.mu.Unlock()
				return true
			}).
			Reply(200).JSON([]byte(reply))
	})
	return h
}

// gockWhole registers the mock that build sets up on a request to uri once
// build returns: gock.New registers first, and its Persist and Filter then
// write fields that a running network's requests read.
func gockWhole(uri string, build func(*gock.Request)) {
	gock.Intercept()
	req, res := gock.NewRequest(), gock.NewResponse()
	mock := gock.NewMock(req, res)
	build(req.URL(uri))
	gock.Register(mock)
}

// shadowCmpCount sums the counter series of c whose labels include every pair in match.
func shadowCmpCount(c prometheus.Collector, match map[string]string) float64 {
	ch := make(chan prometheus.Metric, 256)
	go func() {
		c.Collect(ch)
		close(ch)
	}()
	total := 0.0
	for m := range ch {
		var pb dto.Metric
		if m.Write(&pb) != nil || pb.Counter == nil {
			continue
		}
		got := make(map[string]string, len(pb.GetLabel()))
		for _, lp := range pb.GetLabel() {
			got[lp.GetName()] = lp.GetValue()
		}
		ok := true
		for k, v := range match {
			if got[k] != v {
				ok = false
				break
			}
		}
		if ok {
			total += pb.Counter.GetValue()
		}
	}
	return total
}

// shadowCmpOutcome snapshots the three shadow outcome counters for one upstream+method.
type shadowCmpOutcome struct {
	identical, mismatch, errors float64
}

func shadowCmpOutcomes(upsId, method string) shadowCmpOutcome {
	sel := map[string]string{"upstream": upsId, "category": method}
	return shadowCmpOutcome{
		identical: shadowCmpCount(telemetry.MetricShadowResponseIdenticalTotal, sel),
		mismatch:  shadowCmpCount(telemetry.MetricShadowResponseMismatchTotal, sel),
		errors:    shadowCmpCount(telemetry.MetricShadowResponseErrorTotal, sel),
	}
}

// shadowCmpAwait waits until the outcome counters of upsId/method moved by want
// relative to before, then asserts they moved by exactly want.
func shadowCmpAwait(t *testing.T, upsId, method string, before, want shadowCmpOutcome) {
	t.Helper()
	diff := func() shadowCmpOutcome {
		now := shadowCmpOutcomes(upsId, method)
		return shadowCmpOutcome{
			identical: now.identical - before.identical,
			mismatch:  now.mismatch - before.mismatch,
			errors:    now.errors - before.errors,
		}
	}
	require.Eventually(t, func() bool {
		d := diff()
		return d.identical+d.mismatch+d.errors >= want.identical+want.mismatch+want.errors
	}, 3*time.Second, 10*time.Millisecond, "shadow outcome for %s/%s never recorded", upsId, method)
	assert.Equal(t, want, diff(), "shadow outcome for %s/%s", upsId, method)
}

// shadowCmpResponse builds a primary response for body with the given raw
// JSON-RPC result or error.
func shadowCmpResponse(network *Network, body, result, rpcErr string) *common.NormalizedResponse {
	req := common.NewNormalizedRequest([]byte(body))
	req.SetNetwork(network)
	var res, errB []byte
	if result != "" {
		res = []byte(result)
	}
	if rpcErr != "" {
		errB = []byte(rpcErr)
	}
	jrr := common.MustNewJsonRpcResponseFromBytes([]byte("1"), res, errB)
	return common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(jrr)
}

// shadowCmpResultOf returns the raw "result" member of a JSON-RPC envelope.
func shadowCmpResultOf(t *testing.T, envelope string) string {
	t.Helper()
	var env map[string]interface{}
	require.NoError(t, common.SonicCfg.Unmarshal([]byte(envelope), &env))
	out, err := common.SonicCfg.Marshal(env["result"])
	require.NoError(t, err)
	return string(out)
}

func shadowCmpForward(t *testing.T, f *shadowCmpFixture, method, params string) string {
	t.Helper()
	req := common.NewNormalizedRequest([]byte(
		fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"%s","params":%s}`, method, params)))
	resp, err := f.prj.Forward(f.ctx, util.EvmNetworkId(123), req)
	require.NoError(t, err)
	jrr, err := resp.JsonRpcResponse(f.ctx)
	require.NoError(t, err)
	return jrr.GetResultString()
}

// TestShadowCompare_ForwardPath drives PreparedProject.Forward with a primary
// and two shadows (one ignoring the "ts" field of shadowcmp_obj) and checks
// the client answer comes from the primary while each shadow's comparison
// outcome lands in the matching counter.
func TestShadowCompare_ForwardPath(t *testing.T) {
	f := newShadowCmpFixture(t, "shadowcmp_fwd", nil,
		&common.UpstreamConfig{
			Id:       "shadowcmp-fwd-ign",
			Endpoint: "http://rpc2.localhost",
			Shadow: &common.ShadowUpstreamConfig{
				IgnoreFields: map[string][]string{"shadowcmp_obj": {"ts"}},
			},
		},
		&common.UpstreamConfig{
			Id:       "shadowcmp-fwd-plain",
			Endpoint: "http://rpc3.localhost",
		},
	)
	const ign, plain = "shadowcmp-fwd-ign", "shadowcmp-fwd-plain"

	// The shadows poll heads far above the primary's (rpc2, rpc3 mocks). A
	// shadow only receives copies, so its head must move no network value
	// that routing reads: the finalized head and the primary's lag.
	primary := f.network.upstreamsRegistry.GetNetworkUpstreams(f.ctx, f.network.networkId)[0]
	shadowCmpWaitHead(t, primary, 0x11118888)
	shadowCmpWaitHead(t, f.shadowUpstream(t, ign), 0x22228888)
	shadowCmpWaitHead(t, f.shadowUpstream(t, plain), 0x33338888)
	tr, net := f.network.metricsTracker, f.network.networkId
	require.Eventually(t, func() bool { return tr.GetNetworkFinalizedBlock(net) == 0x11117777 },
		3*time.Second, 10*time.Millisecond, "the network finalized head is the primary's")
	require.Never(t, func() bool {
		return tr.GetNetworkFinalizedBlock(net) != 0x11117777 ||
			tr.GetUpstreamMethodMetrics(primary, "*", common.DataFinalityStateAll).BlockHeadLag.Load() != 0
	}, time.Second, 20*time.Millisecond, "a shadow's head moved the network finalized head or the primary's lag")

	cases := []struct {
		name          string
		method        string
		params        string
		primary       string
		shadow        string
		wantIgn       shadowCmpOutcome
		wantPlain     shadowCmpOutcome
		mismatchLabel map[string]string
	}{
		{
			name:      "IdenticalResult",
			method:    "shadowcmp_same",
			params:    `[]`,
			primary:   `{"jsonrpc":"2.0","id":1,"result":"0x10"}`,
			shadow:    `{"jsonrpc":"2.0","id":1,"result":"0x10"}`,
			wantIgn:   shadowCmpOutcome{identical: 1},
			wantPlain: shadowCmpOutcome{identical: 1},
		},
		{
			name:          "LargerShadowResultMismatches",
			method:        "shadowcmp_larger",
			params:        `[]`,
			primary:       `{"jsonrpc":"2.0","id":1,"result":"0x10"}`,
			shadow:        `{"jsonrpc":"2.0","id":1,"result":"0x1000"}`,
			wantIgn:       shadowCmpOutcome{mismatch: 1},
			wantPlain:     shadowCmpOutcome{mismatch: 1},
			mismatchLabel: map[string]string{"emptyish": "false", "larger": "true"},
		},
		{
			name:          "EmptyShadowAgainstNonEmptyPrimaryMismatches",
			method:        "shadowcmp_emptyshadow",
			params:        `[]`,
			primary:       `{"jsonrpc":"2.0","id":1,"result":"0x10"}`,
			shadow:        `{"jsonrpc":"2.0","id":1,"result":null}`,
			wantIgn:       shadowCmpOutcome{mismatch: 1},
			wantPlain:     shadowCmpOutcome{mismatch: 1},
			mismatchLabel: map[string]string{"emptyish": "true", "larger": "false"},
		},
		{
			name:          "ScalarZeroShadowAgainstNonZeroPrimaryNotEmptyish",
			method:        "shadowcmp_zeroshadow",
			params:        `[]`,
			primary:       `{"jsonrpc":"2.0","id":1,"result":"0x10"}`,
			shadow:        `{"jsonrpc":"2.0","id":1,"result":"0x0"}`,
			wantIgn:       shadowCmpOutcome{mismatch: 1},
			wantPlain:     shadowCmpOutcome{mismatch: 1},
			mismatchLabel: map[string]string{"emptyish": "false", "larger": "false"},
		},
		{
			name:      "DifferentEmptyShapesNowMismatch",
			method:    "shadowcmp_bothempty",
			params:    `[]`,
			primary:   `{"jsonrpc":"2.0","id":1,"result":"0x0"}`,
			shadow:    `{"jsonrpc":"2.0","id":1,"result":"0x"}`,
			wantIgn:   shadowCmpOutcome{mismatch: 1},
			wantPlain: shadowCmpOutcome{mismatch: 1},
		},
		{
			name:      "CanonicalZeroHexVariantsAreIdentical",
			method:    "eth_getBalance",
			params:    `["0x0000000000000000000000000000000000000001","0x1"]`,
			primary:   `{"jsonrpc":"2.0","id":1,"result":"0x0"}`,
			shadow:    `{"jsonrpc":"2.0","id":1,"result":"0x0000"}`,
			wantIgn:   shadowCmpOutcome{identical: 1},
			wantPlain: shadowCmpOutcome{identical: 1},
		},
		{
			name:      "DistinctZeroWidthDataMismatches",
			method:    "eth_getCode",
			params:    `["0x0000000000000000000000000000000000000001","0x1"]`,
			primary:   `{"jsonrpc":"2.0","id":1,"result":"0x00"}`,
			shadow:    `{"jsonrpc":"2.0","id":1,"result":"0x0000"}`,
			wantIgn:   shadowCmpOutcome{mismatch: 1},
			wantPlain: shadowCmpOutcome{mismatch: 1},
		},
		{
			name:      "IgnoredFieldDifferenceOnlyMatchesWhenConfigured",
			method:    "shadowcmp_obj",
			params:    `[]`,
			primary:   `{"jsonrpc":"2.0","id":1,"result":{"v":"0x1","ts":"0x5"}}`,
			shadow:    `{"jsonrpc":"2.0","id":1,"result":{"v":"0x1","ts":"0x6"}}`,
			wantIgn:   shadowCmpOutcome{identical: 1},
			wantPlain: shadowCmpOutcome{mismatch: 1},
		},
		{
			name:      "ShadowServerErrorCountsAsError",
			method:    "shadowcmp_err",
			params:    `[]`,
			primary:   `{"jsonrpc":"2.0","id":1,"result":"0x10"}`,
			shadow:    `{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"internal failure"}}`,
			wantIgn:   shadowCmpOutcome{errors: 1},
			wantPlain: shadowCmpOutcome{errors: 1},
		},
		{
			name:          "ShadowRevertAgainstPrimaryResultMismatches",
			method:        "eth_call",
			params:        `[{"to":"0x0000000000000000000000000000000000000001","data":"0x"},"latest"]`,
			primary:       `{"jsonrpc":"2.0","id":1,"result":"0x01"}`,
			shadow:        `{"jsonrpc":"2.0","id":1,"error":{"code":3,"message":"execution reverted","data":"0x"}}`,
			wantIgn:       shadowCmpOutcome{mismatch: 1},
			wantPlain:     shadowCmpOutcome{mismatch: 1},
			mismatchLabel: map[string]string{"finality": "realtime", "emptyish": "false", "larger": "false"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			shadowCmpMock("rpc1.localhost", tc.method, tc.primary)
			shadowCmpMock("rpc2.localhost", tc.method, tc.shadow)
			shadowCmpMock("rpc3.localhost", tc.method, tc.shadow)

			beforeIgn := shadowCmpOutcomes(ign, tc.method)
			beforePlain := shadowCmpOutcomes(plain, tc.method)
			var beforeLabeled float64
			if tc.mismatchLabel != nil {
				sel := map[string]string{"upstream": plain, "category": tc.method}
				for k, v := range tc.mismatchLabel {
					sel[k] = v
				}
				beforeLabeled = shadowCmpCount(telemetry.MetricShadowResponseMismatchTotal, sel)
			}

			got := shadowCmpForward(t, f, tc.method, tc.params)
			assert.JSONEq(t, shadowCmpResultOf(t, tc.primary), got, "client receives the primary's result")

			shadowCmpAwait(t, ign, tc.method, beforeIgn, tc.wantIgn)
			shadowCmpAwait(t, plain, tc.method, beforePlain, tc.wantPlain)

			if tc.mismatchLabel != nil {
				sel := map[string]string{"upstream": plain, "category": tc.method}
				for k, v := range tc.mismatchLabel {
					sel[k] = v
				}
				assert.Equal(t, 1.0, shadowCmpCount(telemetry.MetricShadowResponseMismatchTotal, sel)-beforeLabeled,
					"mismatch carries labels %v", tc.mismatchLabel)
			}
		})
	}
}

// TestShadowCompare_SkipConditions mirrors a concrete-height eth_getBalance
// through shadowTargets and executeShadowRequests, the path Forward takes.
// Only the control shadow may be sent the request; the ignored-method,
// zero-sample-rate, invalid-pattern and broadcast-only shadows are no
// targets, and the out-of-range one is skipped before any goroutine is
// spawned. A transaction broadcast then reaches only the shadow that asks for
// broadcasts (shadow.txBroadcasts), never the control shadow.
func TestShadowCompare_SkipConditions(t *testing.T) {
	zero := 0.0
	skipPoller := true
	// The broadcast-only shadow is polled for nothing, but bootstrap still asks
	// its chain id; no state-poller mock covers rpc6.
	answerChainId := func(*common.UpstreamConfig, *common.NetworkConfig) {
		shadowCmpMock("rpc6.localhost", "eth_chainId", `{"jsonrpc":"2.0","id":1,"result":"0x7b"}`)
	}
	f := newShadowCmpFixture(t, "shadowcmp_skip", answerChainId,
		&common.UpstreamConfig{
			Id:            "shadowcmp-skip-ignored",
			Endpoint:      "http://rpc2.localhost",
			IgnoreMethods: []string{"eth_getBalance"},
		},
		&common.UpstreamConfig{
			Id:       "shadowcmp-skip-sampled",
			Endpoint: "http://rpc3.localhost",
			Shadow:   &common.ShadowUpstreamConfig{SampleRate: &zero},
		},
		&common.UpstreamConfig{
			Id:       "shadowcmp-skip-recent",
			Endpoint: "http://rpc4.localhost",
			Evm:      &common.EvmUpstreamConfig{MaxAvailableRecentBlocks: 100},
		},
		&common.UpstreamConfig{
			Id:            "shadowcmp-skip-badpattern",
			Endpoint:      "http://rpc5.localhost",
			IgnoreMethods: []string{"(eth_getBalance"},
		},
		&common.UpstreamConfig{
			Id:       "shadowcmp-skip-control",
			Endpoint: "http://rpc7.localhost",
		},
		&common.UpstreamConfig{
			Id:            "shadowcmp-skip-txbroadcast",
			Endpoint:      "http://rpc6.localhost",
			Evm:           &common.EvmUpstreamConfig{SkipStatePoller: &skipPoller},
			IgnoreMethods: []string{"*"},
			AllowMethods:  []string{"eth_sendRawTransaction"},
			Shadow:        &common.ShadowUpstreamConfig{TxBroadcasts: true},
		},
	)
	control := f.shadowUpstream(t, "shadowcmp-skip-control")
	shadowCmpWaitHead(t, control, 0x33338888)
	shadowCmpWaitHead(t, f.shadowUpstream(t, "shadowcmp-skip-recent"), 0x33338888)

	const method = "eth_getBalance"
	reply := `{"jsonrpc":"2.0","id":1,"result":"0x64"}`
	skipped := map[string]*shadowCmpHits{
		"shadowcmp-skip-ignored":     shadowCmpMock("rpc2.localhost", method, reply),
		"shadowcmp-skip-sampled":     shadowCmpMock("rpc3.localhost", method, reply),
		"shadowcmp-skip-recent":      shadowCmpMock("rpc4.localhost", method, reply),
		"shadowcmp-skip-badpattern":  shadowCmpMock("rpc5.localhost", method, reply),
		"shadowcmp-skip-txbroadcast": shadowCmpMock("rpc6.localhost", method, reply),
	}
	controlHits := shadowCmpMock("rpc7.localhost", method, reply)

	before := map[string]shadowCmpOutcome{}
	for id := range skipped {
		before[id] = shadowCmpOutcomes(id, method)
	}
	beforeControl := shadowCmpOutcomes("shadowcmp-skip-control", method)

	resp := shadowCmpResponse(f.network,
		`{"jsonrpc":"2.0","id":1,"method":"eth_getBalance","params":["0x0000000000000000000000000000000000000001","0x1"]}`,
		`"0x64"`, "")
	f.prj.executeShadowRequests(f.ctx, f.network, f.prj.shadowTargets(f.network, resp.Request(), method, f.network.ShadowUpstreams()), resp.Request(), resp, nil, common.DataFinalityStateUnknown)

	shadowCmpAwait(t, "shadowcmp-skip-control", method, beforeControl, shadowCmpOutcome{identical: 1})
	assert.Equal(t, 1, controlHits.count(), "control shadow is sent the request once")
	for id, hits := range skipped {
		assert.Equal(t, 0, hits.count(), "%s must not be sent the request", id)
		assert.Equal(t, before[id], shadowCmpOutcomes(id, method), "%s records no outcome", id)
	}

	const send = "eth_sendRawTransaction"
	const txHash = `"0x13c62105bdc5c15eb6825beb8d50b93fc0e89d0a1aaf73fd368cc20e064e8d42"`
	sendReply := `{"jsonrpc":"2.0","id":1,"result":` + txHash + `}`
	broadcastHits := shadowCmpMock("rpc6.localhost", send, sendReply)
	controlSendHits := shadowCmpMock("rpc7.localhost", send, sendReply)
	beforeBroadcast := shadowCmpOutcomes("shadowcmp-skip-txbroadcast", send)
	beforeControlSend := shadowCmpOutcomes("shadowcmp-skip-control", send)

	// An explicit UseUpstream selector excluding the broadcast shadow must make zero shadow sends.
	pinnedResp := shadowCmpResponse(f.network,
		`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["0x02f86b01808477359400850ba43b740082520894a945795deeb15285ede344e5a879befbb66422868080c080a025b76172bf96df79d1b1ee384429fa2c5427d7721b98204c37b15268d7beac63a07bdf55da1629431667b7afced8a52450af2104c5b06a920fac583e2006538269"]}`,
		txHash, "")
	pinnedResp.Request().SetDirectives(&common.RequestDirectives{UseUpstream: "primary-only"})
	assert.Empty(t, f.prj.shadowTargets(f.network, pinnedResp.Request(), send, f.network.ShadowUpstreams()), "pinned send excluding broadcast shadow picks no shadow targets")
	assert.Equal(t, 0, broadcastHits.count(), "pinned send must not dispatch to excluded broadcast shadow")

	// Failed primary sends (JSON-RPC error or primary transport error) must not be forwarded to broadcast shadows.
	errSendResp := shadowCmpResponse(f.network,
		`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["0x02f86b01808477359400850ba43b740082520894a945795deeb15285ede344e5a879befbb66422868080c080a025b76172bf96df79d1b1ee384429fa2c5427d7721b98204c37b15268d7beac63a07bdf55da1629431667b7afced8a52450af2104c5b06a920fac583e2006538269"]}`,
		"", `{"code":-32000,"message":"insufficient funds"}`)
	f.prj.executeShadowRequests(f.ctx, f.network, f.prj.shadowTargets(f.network, errSendResp.Request(), send, f.network.ShadowUpstreams()), errSendResp.Request(), errSendResp, nil, common.DataFinalityStateUnknown)
	f.prj.executeShadowRequests(f.ctx, f.network, f.prj.shadowTargets(f.network, errSendResp.Request(), send, f.network.ShadowUpstreams()), errSendResp.Request(), nil, errors.New("primary unavailable"), common.DataFinalityStateUnknown)
	assert.Equal(t, 0, broadcastHits.count(), "failed primary sends must not dispatch to broadcast shadows")

	// Unpinned send reaches the broadcast shadow once and skips non-broadcast shadows.
	sendResp := shadowCmpResponse(f.network,
		`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["0x02f86b01808477359400850ba43b740082520894a945795deeb15285ede344e5a879befbb66422868080c080a025b76172bf96df79d1b1ee384429fa2c5427d7721b98204c37b15268d7beac63a07bdf55da1629431667b7afced8a52450af2104c5b06a920fac583e2006538269"]}`,
		txHash, "")
	f.prj.executeShadowRequests(f.ctx, f.network, f.prj.shadowTargets(f.network, sendResp.Request(), send, f.network.ShadowUpstreams()), sendResp.Request(), sendResp, nil, common.DataFinalityStateUnknown)

	shadowCmpAwait(t, "shadowcmp-skip-txbroadcast", send, beforeBroadcast, shadowCmpOutcome{identical: 1})
	assert.Equal(t, 1, broadcastHits.count(), "the broadcast shadow is sent the transaction once")
	assert.Equal(t, 0, controlSendHits.count(), "a shadow without txBroadcasts is never sent a transaction")
	assert.Equal(t, beforeControlSend, shadowCmpOutcomes("shadowcmp-skip-control", send), "the control shadow records no broadcast outcome")

	// An explicit UseUpstream selector matching the broadcast shadow still dispatches.
	matchingResp := shadowCmpResponse(f.network,
		`{"jsonrpc":"2.0","id":1,"method":"eth_sendRawTransaction","params":["0x02f86b01808477359400850ba43b740082520894a945795deeb15285ede344e5a879befbb66422868080c080a025b76172bf96df79d1b1ee384429fa2c5427d7721b98204c37b15268d7beac63a07bdf55da1629431667b7afced8a52450af2104c5b06a920fac583e2006538269"]}`,
		txHash, "")
	matchingResp.Request().SetDirectives(&common.RequestDirectives{UseUpstream: "shadowcmp-skip-txbroadcast"})
	assert.Len(t, f.prj.shadowTargets(f.network, matchingResp.Request(), send, f.network.ShadowUpstreams()), 1, "pinned send matching broadcast shadow keeps that target")
}

// TestShadowCompare_TxBroadcastForwardPath drives PreparedProject.Forward end-to-end
// for eth_sendRawTransaction with a txBroadcasts shadow sharing a tag with the primary:
// a primary-only UseUpstream pin excludes the shadow, primary JSON-RPC and HTTP errors
// after dispatch send zero shadow copies, and both a shared-tag pin and an unpinned
// accepted send dispatch once to the shadow.
func TestShadowCompare_TxBroadcastForwardPath(t *testing.T) {
	skipPoller := true
	const sharedTag = "tx-send-pool"
	const shadowId = "shadowcmp-txfwd-builder"
	tweak := func(primary *common.UpstreamConfig, network *common.NetworkConfig) {
		primary.Tags = []string{sharedTag}
		shadowCmpMock("rpc6.localhost", "eth_chainId", `{"jsonrpc":"2.0","id":1,"result":"0x7b"}`)
	}
	f := newShadowCmpFixture(t, "shadowcmp_txfwd", tweak,
		&common.UpstreamConfig{
			Id:            shadowId,
			Endpoint:      "http://rpc6.localhost",
			Tags:          []string{sharedTag},
			Evm:           &common.EvmUpstreamConfig{SkipStatePoller: &skipPoller},
			IgnoreMethods: []string{"*"},
			AllowMethods:  []string{"eth_sendRawTransaction"},
			Shadow:        &common.ShadowUpstreamConfig{TxBroadcasts: true},
		},
	)

	const send = "eth_sendRawTransaction"
	const rawTx = "0x02f86b01808477359400850ba43b740082520894a945795deeb15285ede344e5a879befbb66422868080c080a025b76172bf96df79d1b1ee384429fa2c5427d7721b98204c37b15268d7beac63a07bdf55da1629431667b7afced8a52450af2104c5b06a920fac583e2006538269"
	const txHash = `"0x13c62105bdc5c15eb6825beb8d50b93fc0e89d0a1aaf73fd368cc20e064e8d42"`
	okReply := `{"jsonrpc":"2.0","id":1,"result":` + txHash + `}`
	rpcErrReply := `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"insufficient funds"}}`

	broadcastHits := shadowCmpMock("rpc6.localhost", send, okReply)

	newSendReq := func(tx string, useUpstream string) *common.NormalizedRequest {
		req := common.NewNormalizedRequest([]byte(
			fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"%s","params":["%s"]}`, send, tx)))
		if useUpstream != "" {
			req.SetDirectives(&common.RequestDirectives{UseUpstream: useUpstream})
		}
		return req
	}

	// Route primary responses by unique rawTx marker so each case runs against a fresh mock reply.
	mockPrimaryTx := func(marker string, status int, reply string) *shadowCmpHits {
		h := &shadowCmpHits{}
		gockWhole("http://rpc1.localhost", func(req *gock.Request) {
			req.Post("").Persist().
				Filter(func(r *http.Request) bool {
					if r.URL.Host != "rpc1.localhost" {
						return false
					}
					body := util.SafeReadBody(r)
					if !strings.Contains(body, `"`+send+`"`) || !strings.Contains(body, marker) {
						return false
					}
					h.mu.Lock()
					h.bodies = append(h.bodies, body)
					h.mu.Unlock()
					return true
				}).
				Reply(status).JSON([]byte(reply))
		})
		return h
	}

	txPinnedExcluded := rawTx[:len(rawTx)-2] + "01"
	txPrimaryRpcErr := rawTx[:len(rawTx)-2] + "02"
	txPrimaryHttpErr := rawTx[:len(rawTx)-2] + "03"
	txPinnedShared := rawTx[:len(rawTx)-2] + "04"
	txUnpinned := rawTx[:len(rawTx)-2] + "05"

	mockPrimaryTx(txPinnedExcluded, 200, okReply)
	mockPrimaryTx(txPrimaryRpcErr, 200, rpcErrReply)
	mockPrimaryTx(txPrimaryHttpErr, 500, `{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"internal server error"}}`)
	mockPrimaryTx(txPinnedShared, 200, okReply)
	mockPrimaryTx(txUnpinned, 200, okReply)

	// 1. Primary-only UseUpstream selector excludes the shadow even when primary succeeds.
	resp, err := f.prj.Forward(f.ctx, util.EvmNetworkId(123), newSendReq(txPinnedExcluded, "rpc1"))
	require.NoError(t, err)
	jrr, err := resp.JsonRpcResponse(f.ctx)
	require.NoError(t, err)
	assert.Equal(t, txHash, jrr.GetResultString())

	// 2. Primary JSON-RPC error after dispatch must not trigger the broadcast shadow.
	_, err = f.prj.Forward(f.ctx, util.EvmNetworkId(123), newSendReq(txPrimaryRpcErr, ""))
	require.Error(t, err)

	// 3. Primary HTTP 500 server error after dispatch must not trigger the broadcast shadow.
	_, err = f.prj.Forward(f.ctx, util.EvmNetworkId(123), newSendReq(txPrimaryHttpErr, ""))
	require.Error(t, err)

	require.Never(t, func() bool {
		return broadcastHits.count() > 0
	}, 150*time.Millisecond, 10*time.Millisecond, "excluded pin and failed primary sends must not reach broadcast shadow")

	// 4. Shared-tag UseUpstream selector matching both primary and shadow dispatches once to the shadow.
	beforeShared := shadowCmpOutcomes(shadowId, send)
	resp, err = f.prj.Forward(f.ctx, util.EvmNetworkId(123), newSendReq(txPinnedShared, sharedTag))
	require.NoError(t, err)
	jrr, err = resp.JsonRpcResponse(f.ctx)
	require.NoError(t, err)
	assert.Equal(t, txHash, jrr.GetResultString())
	shadowCmpAwait(t, shadowId, send, beforeShared, shadowCmpOutcome{identical: 1})
	assert.Equal(t, 1, broadcastHits.count(), "shared-tag pin dispatches once to broadcast shadow")
	assert.Contains(t, broadcastHits.last(), txPinnedShared)

	// 5. Unpinned accepted send dispatches once more to the broadcast shadow.
	beforeUnpinned := shadowCmpOutcomes(shadowId, send)
	resp, err = f.prj.Forward(f.ctx, util.EvmNetworkId(123), newSendReq(txUnpinned, ""))
	require.NoError(t, err)
	jrr, err = resp.JsonRpcResponse(f.ctx)
	require.NoError(t, err)
	assert.Equal(t, txHash, jrr.GetResultString())
	shadowCmpAwait(t, shadowId, send, beforeUnpinned, shadowCmpOutcome{identical: 1})
	assert.Equal(t, 2, broadcastHits.count(), "unpinned accepted send dispatches once to broadcast shadow")
	assert.Contains(t, broadcastHits.last(), txUnpinned)
}

// shadowCmpWriter is a result writer whose Size fails or panics.
type shadowCmpWriter struct {
	sizeErr  error
	panicMsg string
}

func (w *shadowCmpWriter) WriteTo(io.Writer, bool) (int64, error) { return 0, nil }
func (w *shadowCmpWriter) IsEmptyArray() bool                     { return false }
func (w *shadowCmpWriter) Size(...context.Context) (int, error) {
	if w.panicMsg != "" {
		panic(w.panicMsg)
	}
	return 0, w.sizeErr
}

// TestShadowCompare_EarlyReturns covers the inputs executeShadowRequests
// refuses before mirroring: no response, no shadows, no request, an
// unsizable primary, and a panic (recovered and counted).
func TestShadowCompare_EarlyReturns(t *testing.T) {
	f := newShadowCmpFixture(t, "shadowcmp_early", nil, &common.UpstreamConfig{
		Id:       "shadowcmp-early",
		Endpoint: "http://rpc2.localhost",
	})
	const method = "shadowcmp_early"
	hits := shadowCmpMock("rpc2.localhost", method, `{"jsonrpc":"2.0","id":1,"result":"0x1"}`)
	shadows := f.network.ShadowUpstreams()
	body := `{"jsonrpc":"2.0","id":1,"method":"shadowcmp_early","params":[]}`

	writerResp := func(w *shadowCmpWriter) *common.NormalizedResponse {
		req := common.NewNormalizedRequest([]byte(body))
		req.SetNetwork(f.network)
		jrr := &common.JsonRpcResponse{}
		jrr.SetResultWriter(w)
		return common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(jrr)
	}
	panicSel := map[string]string{"scope": "shadow-upstreams", "extra": "network:" + f.network.Label()}

	cases := []struct {
		name      string
		shadows   []*upstream.Upstream
		resp      *common.NormalizedResponse
		wantPanic float64
	}{
		{name: "NilResponse", shadows: shadows, resp: nil},
		{name: "NoShadowUpstreams", shadows: nil, resp: shadowCmpResponse(f.network, body, `"0x1"`, "")},
		{
			name:    "ResponseWithoutRequest",
			shadows: shadows,
			resp: common.NewNormalizedResponse().WithJsonRpcResponse(
				common.MustNewJsonRpcResponseFromBytes([]byte("1"), []byte(`"0x1"`), nil)),
		},
		{name: "PrimarySizeError", shadows: shadows, resp: writerResp(&shadowCmpWriter{sizeErr: errors.New("size unavailable")})},
		{name: "PanicIsRecoveredAndCounted", shadows: shadows, resp: writerResp(&shadowCmpWriter{panicMsg: "shadowcmp boom"}), wantPanic: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := shadowCmpOutcomes("shadowcmp-early", method)
			beforePanic := shadowCmpCount(telemetry.MetricUnexpectedPanicTotal, panicSel)

			require.NotPanics(t, func() {
				var req *common.NormalizedRequest
				if tc.resp != nil {
					req = tc.resp.Request()
				}
				f.prj.executeShadowRequests(f.ctx, f.network, tc.shadows, req, tc.resp, nil, common.DataFinalityStateUnknown)
			})

			assert.Equal(t, 0, hits.count(), "no shadow request is sent")
			assert.Equal(t, before, shadowCmpOutcomes("shadowcmp-early", method), "no shadow outcome is recorded")
			assert.Equal(t, tc.wantPanic, shadowCmpCount(telemetry.MetricUnexpectedPanicTotal, panicSel)-beforePanic)
		})
	}
}

// TestShadowCompare_DirectVerdicts covers comparison outcomes only reachable
// with a hand-built primary response: both sides reverting, a primary whose
// hash cannot be computed, a body-less primary request, and PinBlockTag.
func TestShadowCompare_DirectVerdicts(t *testing.T) {
	f := newShadowCmpFixture(t, "shadowcmp_direct", nil, &common.UpstreamConfig{
		Id:       "shadowcmp-direct",
		Endpoint: "http://rpc2.localhost",
		Shadow: &common.ShadowUpstreamConfig{
			PinBlockTag:  true,
			IgnoreFields: map[string][]string{"shadowcmp_ignhash": {"ts"}},
		},
	})
	const upsId = "shadowcmp-direct"
	shadow := f.shadowUpstream(t, upsId)
	shadowCmpWaitHead(t, shadow, 0x22228888)
	shadows := f.network.ShadowUpstreams()

	t.Run("BothRevertedIsIdentical", func(t *testing.T) {
		const method = "eth_estimateGas"
		shadowCmpMock("rpc2.localhost", method,
			`{"jsonrpc":"2.0","id":1,"error":{"code":3,"message":"execution reverted","data":"0x"}}`)
		before := shadowCmpOutcomes(upsId, method)
		resp := shadowCmpResponse(f.network,
			`{"jsonrpc":"2.0","id":1,"method":"eth_estimateGas","params":[{"to":"0x0000000000000000000000000000000000000001","data":"0x"}]}`,
			"", `{"code":3,"message":"execution reverted"}`)
		f.prj.executeShadowRequests(f.ctx, f.network, shadows, resp.Request(), resp, nil, common.DataFinalityStateUnknown)
		shadowCmpAwait(t, upsId, method, before, shadowCmpOutcome{identical: 1})
	})

	// A primary without a result cannot be hashed; the comparison proceeds
	// against an empty expected hash and reports a mismatch with the
	// non-empty shadow, with and without ignore fields.
	for _, method := range []string{"shadowcmp_nohash", "shadowcmp_ignhash"} {
		t.Run("PrimaryHashFailureMismatches/"+method, func(t *testing.T) {
			shadowCmpMock("rpc2.localhost", method, `{"jsonrpc":"2.0","id":1,"result":{"v":"0x1","ts":"0x2"}}`)
			before := shadowCmpOutcomes(upsId, method)
			resp := shadowCmpResponse(f.network,
				fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"%s","params":[]}`, method), "", "")
			f.prj.executeShadowRequests(f.ctx, f.network, shadows, resp.Request(), resp, nil, common.DataFinalityStateUnknown)
			shadowCmpAwait(t, upsId, method, before, shadowCmpOutcome{mismatch: 1})
		})
	}

	t.Run("BodylessRequestIsMarshalledWithDirectives", func(t *testing.T) {
		const method = "shadowcmp_bodyless"
		hits := shadowCmpMock("rpc2.localhost", method, `{"jsonrpc":"2.0","id":1,"result":"0x7"}`)
		before := shadowCmpOutcomes(upsId, method)
		req := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest(method, []interface{}{"0xabc"}))
		req.SetNetwork(f.network)
		req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})
		resp := common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(
			common.MustNewJsonRpcResponseFromBytes([]byte("1"), []byte(`"0x7"`), nil))
		f.prj.executeShadowRequests(f.ctx, f.network, shadows, resp.Request(), resp, nil, common.DataFinalityStateUnknown)
		shadowCmpAwait(t, upsId, method, before, shadowCmpOutcome{identical: 1})
		assert.Contains(t, hits.last(), `"0xabc"`, "shadow receives the marshalled params")
	})

	pinBody := `{"jsonrpc":"2.0","id":1,"method":"eth_getBalance","params":["0x0000000000000000000000000000000000000001","latest"]}`
	pinResp := func(blockNumber int64) *common.NormalizedResponse {
		resp := shadowCmpResponse(f.network, pinBody, `"0x5"`, "")
		resp.Request().SetDirectives(&common.RequestDirectives{RetryEmpty: true})
		if blockNumber > 0 {
			resp.SetEvmBlockNumber(blockNumber)
		}
		return resp
	}

	// One persistent mock serves both pin subtests: gock answers with the
	// first matching mock, so a second registration would never be hit.
	pinHits := shadowCmpMock("rpc2.localhost", "eth_getBalance", `{"jsonrpc":"2.0","id":1,"result":"0x5"}`)

	t.Run("PinBlockTagUsesPrimaryBlockNumber", func(t *testing.T) {
		before := shadowCmpOutcomes(upsId, "eth_getBalance")
		pr := pinResp(0x1234)
		f.prj.executeShadowRequests(f.ctx, f.network, shadows, pr.Request(), pr, nil, common.DataFinalityStateUnknown)
		shadowCmpAwait(t, upsId, "eth_getBalance", before, shadowCmpOutcome{identical: 1})
		assert.Contains(t, pinHits.last(), `"0x1234"`, "latest is pinned to the primary's block number")
		assert.NotContains(t, pinHits.last(), `"latest"`)
	})

	// An answer with no number of its own: the primary was sent the
	// request's Latest, not the serving upstream's head.
	var primary common.Upstream
	for _, u := range f.prj.upstreamsRegistry.GetNetworkUpstreams(f.ctx, util.EvmNetworkId(123)) {
		if u.Id() == "rpc1" {
			shadowCmpWaitHead(t, u, 0x11118888)
			primary = u
		}
	}
	require.NotNil(t, primary)
	headResp := func(dirs *common.RequestDirectives) *common.NormalizedResponse {
		resp := pinResp(0)
		resp.Request().SetDirectives(dirs)
		resp.Request().TakeEvmHead(&common.EvmHead{Latest: 0x2000})
		resp.SetUpstream(primary)
		return resp
	}

	t.Run("PinBlockTagFallsBackToRequestLatest", func(t *testing.T) {
		before := shadowCmpOutcomes(upsId, "eth_getBalance")
		hr := headResp(&common.RequestDirectives{RetryEmpty: true})
		f.prj.executeShadowRequests(f.ctx, f.network, shadows, hr.Request(), hr, nil, common.DataFinalityStateUnknown)
		shadowCmpAwait(t, upsId, "eth_getBalance", before, shadowCmpOutcome{identical: 1})
		assert.Contains(t, pinHits.last(), `"0x2000"`, "latest is pinned to the request's Latest, the number the primary was sent")
	})

	t.Run("PinBlockTagUsesServingUpstreamHeadWhenTagReachedIt", func(t *testing.T) {
		before := shadowCmpOutcomes(upsId, "eth_getBalance")
		hr := headResp(&common.RequestDirectives{RetryEmpty: true, SkipInterpolation: true})
		f.prj.executeShadowRequests(f.ctx, f.network, shadows, hr.Request(), hr, nil, common.DataFinalityStateUnknown)
		shadowCmpAwait(t, upsId, "eth_getBalance", before, shadowCmpOutcome{identical: 1})
		assert.Contains(t, pinHits.last(), `"0x11118888"`, "skip-interpolation sent the tag as is: latest is pinned to the serving upstream's head")
	})

	t.Run("UnresolvableRequestIsNotMirrored", func(t *testing.T) {
		const method = "shadowcmp_unresolvable"
		hits := shadowCmpMock("rpc2.localhost", method, `{"jsonrpc":"2.0","id":1,"result":"0x1"}`)
		before := shadowCmpOutcomes(upsId, "")
		req := common.NewNormalizedRequest(nil)
		req.SetNetwork(f.network)
		resp := common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(
			common.MustNewJsonRpcResponseFromBytes([]byte("1"), []byte(`"0x1"`), nil))
		f.prj.executeShadowRequests(f.ctx, f.network, shadows, resp.Request(), resp, nil, common.DataFinalityStateUnknown)
		// The clone fails inside the mirror goroutine; give it time to run.
		require.Never(t, func() bool { return hits.count() > 0 }, 300*time.Millisecond, 20*time.Millisecond)
		assert.Equal(t, before, shadowCmpOutcomes(upsId, ""), "no outcome is recorded")
	})
}

// TestShadowCompare_ForwardPathPinsLatestTag sends an eth_call at "latest"
// through PreparedProject.Forward to a primary plus a PinBlockTag shadow, for
// each way the primary can be sent the tag: translated to the network head,
// untranslated (translateLatestTag: false), replaced by the primary's own
// evm.pinLatestTag, or both. The client gets the primary's answer, and the
// shadow is sent the primary's height in place of the tag.
func TestShadowCompare_ForwardPathPinsLatestTag(t *testing.T) {
	const head = "0x11118888"
	for _, tc := range []struct {
		name                  string
		translate, primaryPin bool
	}{
		{"Translated", true, false},
		{"Untranslated", false, false},
		{"PrimaryPins", true, true},
		{"UntranslatedPrimaryPins", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newShadowCmpFixture(t, "shadowcmp_pinfwd_"+tc.name, func(primary *common.UpstreamConfig, network *common.NetworkConfig) {
				primary.Evm.PinLatestTag = util.BoolPtr(tc.primaryPin)
				if !tc.translate {
					network.Methods = &common.MethodsConfig{
						PreserveDefaultMethods: true,
						Definitions: map[string]*common.CacheMethodConfig{
							"eth_call": {ReqRefs: [][]interface{}{{1}}, RespRefs: [][]interface{}{}, TranslateLatestTag: util.BoolPtr(false)},
						},
					}
				}
			}, &common.UpstreamConfig{
				Id:       "shadowcmp-pinfwd",
				Endpoint: "http://rpc2.localhost",
				Shadow:   &common.ShadowUpstreamConfig{PinBlockTag: true},
			})
			for _, u := range f.prj.upstreamsRegistry.GetNetworkUpstreams(f.ctx, util.EvmNetworkId(123)) {
				shadowCmpWaitHead(t, u, 0x11118888)
				voteHead(t, f.network, u, 0x11118888) // the view moves on hashed heads
			}
			primaryHits := shadowCmpMock("rpc1.localhost", "eth_call", `{"jsonrpc":"2.0","id":1,"result":"0x5"}`)
			shadowHits := shadowCmpMock("rpc2.localhost", "eth_call", `{"jsonrpc":"2.0","id":1,"result":"0x5"}`)
			before := shadowCmpOutcomes("shadowcmp-pinfwd", "eth_call")

			got := shadowCmpForward(t, f, "eth_call", `[{"to":"0x0000000000000000000000000000000000000001","data":"0x97ce1c51"},"latest"]`)
			assert.Equal(t, `"0x5"`, got)

			shadowCmpAwait(t, "shadowcmp-pinfwd", "eth_call", before, shadowCmpOutcome{identical: 1})
			if tc.translate {
				assert.Equal(t, head, shadowCmpBlockTag(t, primaryHits.last()), "primary is sent the head")
			} else {
				assert.Equal(t, "latest", shadowCmpBlockTag(t, primaryHits.last()), "the tag reaches the primary as is, whatever it pins (spec §7)")
			}
			assert.Equal(t, head, shadowCmpBlockTag(t, shadowHits.last()), "shadow is sent the primary's height")
		})
	}
}

// shadowCmpBlockTag returns the block selector, params[1], of a request body.
func shadowCmpBlockTag(t *testing.T, body string) string {
	t.Helper()
	var sent struct {
		Params []interface{} `json:"params"`
	}
	require.NoError(t, common.SonicCfg.Unmarshal([]byte(body), &sent))
	require.Len(t, sent.Params, 2)
	tag, _ := sent.Params[1].(string)
	return tag
}
