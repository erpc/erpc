package erpc

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/util"
	"github.com/h2non/gock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func init() {
	util.ConfigureTestLogger()
}

// serverSideCause mirrors the plain 5xx upstream failure that
// architecture/evm/error_normalizer.go emits for an unrecognised provider
// error: retryable toward the network, and carrying no transport status of its
// own (determineResponseStatusCode maps it to 200).
func serverSideCause(message string) error {
	return common.NewErrEndpointServerSideException(
		common.NewErrJsonRpcExceptionInternal(
			-32603,
			common.JsonRpcErrorServerSideException,
			message,
			nil,
			nil,
		),
		nil,
		500,
	)
}

// opStackSenderRateLimitCause reproduces the OP-Stack sequencer branch of
// architecture/evm/error_normalizer.go verbatim: a 429-bearing capacity error
// explicitly marked non-retryable toward the network, because every provider
// fronts the same sequencer and failing over is futile.
//
// That marker is what makes this the hardest cause to preserve: orderCauses
// ranks retryable causes first, so this one sorts LAST behind every plain 5xx,
// and TranslateToJsonRpcException's keep-one dominance scan can never elect it.
// If HTTP status were derived from the pruned error, a client hitting the
// sequencer's per-sender limit would be told 200 and resubmit the transaction
// instead of backing off.
func opStackSenderRateLimitCause(t *testing.T) error {
	t.Helper()
	capErr := common.NewErrEndpointCapacityExceeded(
		common.NewErrJsonRpcExceptionInternal(
			-32005,
			common.JsonRpcErrorCapacityExceeded,
			"sender is over rate limit",
			nil,
			nil,
		),
	)
	re, ok := capErr.(common.RetryableError)
	require.Truef(t, ok, "capacity error must be markable non-retryable, got %T", capErr)
	return re.WithRetryableTowardNetwork(false)
}

// unauthorizedCause is a per-upstream 401 (bad/expired provider key), which
// determineResponseStatusCode maps to http.StatusUnauthorized.
func unauthorizedCause() error {
	return common.NewErrEndpointUnauthorized(
		common.NewErrJsonRpcExceptionInternal(
			-32016,
			common.JsonRpcErrorUnauthorized,
			"invalid api key",
			nil,
			nil,
		),
	)
}

// wrappedExhaustedBundle assembles the exact error shape the network retry loop
// hands the HTTP layer: per-upstream causes -> ErrUpstreamsExhausted ->
// ErrFailsafeRetryExceeded.
//
// The ErrFailsafeRetryExceeded wrapper is load-bearing, not decoration. Without
// it buildErrorResponseBody's single-cause shortcut unwraps the bundle before
// translation, and findUpstreamsExhausted is precisely the hop that makes the
// prune reachable through it — so a bundle built without the wrapper would not
// exercise the code path under test at all.
func wrappedExhaustedBundle(causes map[string]error) error {
	m := &sync.Map{}
	for id, cause := range causes {
		m.Store(id, cause)
	}
	exhausted := common.NewErrUpstreamsExhausted(
		nil, m, "prj", "evm:10", "eth_sendRawTransaction",
		time.Second, len(causes), len(causes)-1, 0, len(causes),
	)
	return common.NewErrFailsafeRetryExceeded(common.ScopeNetwork, exhausted, nil)
}

func newSendRawTxRequest(t *testing.T) *common.NormalizedRequest {
	t.Helper()
	req := common.NewNormalizedRequest([]byte(
		`{"jsonrpc":"2.0","id":7,"method":"eth_sendRawTransaction","params":["0xdeadbeef"]}`,
	))
	req.SetNetwork(&Network{networkId: "evm:10"})
	return req
}

// TranslateToJsonRpcException collapses an exhausted bundle to a single
// dominant cause so the client gets a readable message. That prune keeps
// exactly ONE cause, so any status-bearing sibling (429 capacity, 401
// unauthorized) sitting next to plain 5xx failures used to be discarded and the
// response degraded to HTTP 200.
//
// Reordering cannot fix this: when a 429 and a 401 compete, a keep-one prune
// can preserve at most one of them. SURVIVAL of the transport status is
// therefore the property under test — HTTP status must be derived from the
// whole unpruned cause tree.
func TestDetermineResponseStatusCode_ExhaustedBundlePrunePreservesStatus(t *testing.T) {
	for _, tc := range []struct {
		name      string
		causes    map[string]error
		wantOneOf []int
		why       string
	}{
		{
			name: "op-stack sender rate limit survives two 5xx siblings",
			causes: map[string]error{
				"up-a": serverSideCause("upstream a exploded"),
				"up-b": serverSideCause("upstream b exploded"),
				"up-c": opStackSenderRateLimitCause(t),
			},
			wantOneOf: []int{http.StatusTooManyRequests},
			why:       "429 is the only backpressure signal; losing it makes clients resubmit the tx",
		},
		{
			name: "endpoint unauthorized survives two 5xx siblings",
			causes: map[string]error{
				"up-a": serverSideCause("upstream a exploded"),
				"up-b": serverSideCause("upstream b exploded"),
				"up-c": unauthorizedCause(),
			},
			wantOneOf: []int{http.StatusUnauthorized},
			why:       "401 must reach the client so a bad provider key is actionable",
		},
		{
			name: "429 and 401 competing with a 5xx: one of them must survive",
			causes: map[string]error{
				"up-a": serverSideCause("upstream a exploded"),
				"up-b": unauthorizedCause(),
				"up-c": opStackSenderRateLimitCause(t),
			},
			// Two transport statuses compete and a keep-one prune can carry at
			// most one, so no ordering of causes can satisfy this row. It is
			// only satisfiable by reading status from the unpruned tree.
			wantOneOf: []int{http.StatusUnauthorized, http.StatusTooManyRequests},
			why:       "structurally unsatisfiable by reordering; only an unpruned status read passes",
		},
		{
			name: "control: an all-5xx bundle still reports 200",
			causes: map[string]error{
				"up-a": serverSideCause("upstream a exploded"),
				"up-b": serverSideCause("upstream b exploded"),
				"up-c": serverSideCause("upstream c exploded"),
			},
			// Passes both before and after the fix. Without this row the suite
			// would only be asserting "anything but 200".
			wantOneOf: []int{http.StatusOK},
			why:       "JSON-RPC application errors keep 200; the fix must not blanket-escalate",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// sync.Map.Range randomizes independently of insertion order, so
			// replay: the status must be a pure function of the multiset of
			// causes, never of whichever one the prune happens to elect.
			for i := range 20 {
				bundle := wrappedExhaustedBundle(tc.causes)
				body := buildErrorResponseBody(newSendRawTxRequest(t), bundle, bundle, nil)
				require.Containsf(t, tc.wantOneOf, determineResponseStatusCode(body),
					"iteration %d: %s", i, tc.why)
			}
		})
	}
}

// The status fix must be invisible on the wire: the JSON-RPC error object still
// reports the PRUNED dominant cause (the readable 5xx that two upstreams
// agreed on), while the HTTP status reflects the whole tree. Cause is
// `json:"-"`, so widening it must not add anything client-visible.
func TestBuildErrorResponseBody_PrunedBodyKeepsDominantCauseWhileStatusKeepsBundle(t *testing.T) {
	causes := map[string]error{
		"up-a": serverSideCause("upstream a exploded"),
		"up-b": serverSideCause("upstream b exploded"),
		"up-c": opStackSenderRateLimitCause(t),
	}

	for i := range 20 {
		bundle := wrappedExhaustedBundle(causes)
		body := buildErrorResponseBody(newSendRawTxRequest(t), bundle, bundle, nil)

		response, ok := body.(*HttpJsonRpcErrorResponse)
		require.Truef(t, ok, "iteration %d: expected HttpJsonRpcErrorResponse, got %T", i, body)

		errObject, ok := response.Error.(map[string]interface{})
		require.Truef(t, ok, "iteration %d: expected JSON-RPC error object, got %T", i, response.Error)

		// Body: the dominant cause. ErrEndpointServerSideException occurs twice
		// so it wins the tally, and orderCauses breaks the tie by upstream id,
		// making "up-a" the representative on every run.
		require.EqualValuesf(t, common.JsonRpcErrorServerSideException, errObject["code"],
			"iteration %d: body must keep the pruned dominant cause's wire code", i)
		require.Equalf(t, "upstream a exploded", errObject["message"],
			"iteration %d: body must keep the pruned dominant cause's message", i)

		// Status: the whole tree, including the capacity sibling the prune dropped.
		require.Equalf(t, http.StatusTooManyRequests, determineResponseStatusCode(response),
			"iteration %d: status must be derived from the unpruned cause tree", i)

		// Wire contract: only the pruned view is serialized. The widened Cause
		// (which carries every upstream's error, endpoint URLs included) must
		// never reach the client.
		var buf bytes.Buffer
		_, err := writeJsonRpcError(&buf, response)
		require.NoErrorf(t, err, "iteration %d", i)

		var payload map[string]interface{}
		require.NoErrorf(t, common.SonicCfg.Unmarshal(buf.Bytes(), &payload), "iteration %d: %s", i, buf.String())

		keys := make([]string, 0, len(payload))
		for k := range payload {
			keys = append(keys, k)
		}
		require.ElementsMatchf(t, []string{"jsonrpc", "id", "error"}, keys,
			"iteration %d: unexpected client-visible fields in %s", i, buf.String())

		wireError, ok := payload["error"].(map[string]interface{})
		require.Truef(t, ok, "iteration %d: expected serialized error object, got %T", i, payload["error"])
		require.EqualValuesf(t, common.JsonRpcErrorServerSideException, wireError["code"],
			"iteration %d: serialized wire code changed", i)
		require.Equalf(t, "upstream a exploded", wireError["message"],
			"iteration %d: serialized wire message changed", i)
	}
}

// A network no provider serves must not reach the client as a plain JSON-RPC
// application error on HTTP 200. It is a coverage gap rather than a server
// fault, and it is terminal — 404 names it honestly, stops a retry loop that
// cannot succeed, and still engages client-side failover in multi-provider
// setups. The body must name the condition, not promise that a retry helps.
func TestDetermineResponseStatusCode_NoUpstreamsAvailableIs404(t *testing.T) {
	err := common.NewErrNetworkNoUpstreamsAvailable("prjA", "evm:534351")

	require.Equal(t, http.StatusNotFound, determineResponseStatusCode(err))

	body := buildErrorResponseBody(nil, err, err, nil)
	require.Equal(t, http.StatusNotFound, determineResponseStatusCode(body))

	encoded, jerr := common.SonicCfg.Marshal(body)
	require.NoError(t, jerr)
	require.Contains(t, string(encoded), "no RPC providers are available for network 'evm:534351'")
	require.NotContains(t, string(encoded), "retry shortly")
}

// Solana clients (web3.js, @solana/kit) treat any non-200 as a transport
// failure and never read the JSON-RPC code, so a malformed Solana request must
// answer like Agave: HTTP 200 with -32700/-32600 in the body. EVM keeps 400,
// and a bad URL path is a routing error on every architecture.
func TestDetermineResponseStatusCode_SvmRequestErrorsAre200(t *testing.T) {
	unmarshal := common.NewErrJsonRpcRequestUnmarshal(errors.New("bad json"), []byte(`{"jsonrpc":"2.0",`))
	invalidId := common.NewErrJsonRpcRequestInvalidId([]byte("1.5"))
	invalid := common.NewErrInvalidRequest(errors.New("method is required"))
	badPath := common.NewErrInvalidUrlPath("no project", "/x")

	for _, tc := range []struct {
		name     string
		err      error
		nq       *common.NormalizedRequest
		hint     common.NetworkArchitecture
		want     int
		wantCode common.JsonRpcErrorNumber
	}{
		{name: "svm_url_unparseable_body", err: unmarshal, hint: common.ArchitectureSvm, want: http.StatusOK, wantCode: common.JsonRpcErrorParseException},
		{name: "svm_url_invalid_id", err: invalidId, hint: common.ArchitectureSvm, want: http.StatusOK, wantCode: common.JsonRpcErrorClientSideException},
		{name: "svm_url_invalid_request", err: invalid, hint: common.ArchitectureSvm, want: http.StatusOK, wantCode: common.JsonRpcErrorInvalidArgument},
		{name: "svm_body_routed", err: invalid, want: http.StatusOK, wantCode: common.JsonRpcErrorInvalidArgument,
			nq: common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"getBalance","params":[],"networkId":"svm:mainnet-beta"}`))},
		{name: "svm_bad_url_path", err: badPath, hint: common.ArchitectureSvm, want: http.StatusBadRequest, wantCode: common.JsonRpcErrorInvalidArgument},
		{name: "evm_unparseable_body", err: unmarshal, hint: common.ArchitectureEvm, want: http.StatusBadRequest, wantCode: common.JsonRpcErrorParseException},
		{name: "evm_invalid_id", err: invalidId, hint: common.ArchitectureEvm, want: http.StatusBadRequest, wantCode: common.JsonRpcErrorClientSideException},
		{name: "evm_invalid_request", err: invalid, hint: common.ArchitectureEvm, want: http.StatusBadRequest, wantCode: common.JsonRpcErrorInvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.nq != nil {
				_, _ = tc.nq.JsonRpcRequest()
			}
			body := buildErrorResponseBody(tc.nq, tc.err, tc.err, nil, tc.hint)
			require.Equal(t, tc.want, determineResponseStatusCode(body, tc.hint))
			resp, ok := body.(*HttpJsonRpcErrorResponse)
			require.True(t, ok)
			errObj, ok := resp.Error.(map[string]interface{})
			require.True(t, ok)
			require.Equal(t, tc.wantCode, errObj["code"])
		})
	}
}

func missingDataCause(message string) error {
	return common.NewErrEndpointMissingData(
		common.NewErrJsonRpcExceptionInternal(
			-32001,
			common.JsonRpcErrorMissingData,
			message,
			nil,
			nil,
		),
		nil,
	)
}

func retryableCapacityCause(message string) error {
	return common.NewErrEndpointCapacityExceeded(
		common.NewErrJsonRpcExceptionInternal(
			-32005,
			common.JsonRpcErrorCapacityExceeded,
			message,
			nil,
			nil,
		),
	)
}

func newGetLogsByBlockHashRequest(t *testing.T) *common.NormalizedRequest {
	t.Helper()
	req := common.NewNormalizedRequest([]byte(
		`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"blockHash":"0x0000000000000000000000000000000000000000000000000000000000000000"}]}`,
	))
	req.SetNetwork(&Network{networkId: "evm:8453"})
	return req
}

func TestDetermineResponseStatusCode_MissingDataVerdictNotOverriddenByRetryable429(t *testing.T) {
	t.Run("dominant missing data with one retryable 429 sibling answers HTTP 200 and -32014", func(t *testing.T) {
		causes := map[string]error{
			"up-a-limited": retryableCapacityCause("rate limited"),
			"up-b-archive": missingDataCause("block not found: hash 0x0000"),
			"up-c-archive": missingDataCause("block 0x0000 not found"),
		}
		for i := range 20 {
			bundle := wrappedExhaustedBundle(causes)
			body := buildErrorResponseBody(newGetLogsByBlockHashRequest(t), bundle, bundle, nil)
			resp, ok := body.(*HttpJsonRpcErrorResponse)
			require.True(t, ok)
			errObj := resp.Error.(map[string]interface{})
			require.EqualValuesf(t, common.JsonRpcErrorMissingData, errObj["code"], "iteration %d", i)
			require.Containsf(t, errObj["message"], "block not found", "iteration %d", i)
			require.Equalf(t, http.StatusOK, determineResponseStatusCode(resp),
				"iteration %d: retryable 429 sibling must not turn dominant missing-data into HTTP 429", i)
		}
	})

	t.Run("dominant missing data with one server-side sibling answers HTTP 200 and -32014", func(t *testing.T) {
		// Wrap every cause in ErrUpstreamRequest (matching production networks.go)
		// and place the minority server-side upstream alphabetically FIRST to prove
		// TranslateToJsonRpcException peels ErrUpstreamRequest when tallying dominance.
		wrap := func(id string, err error) error {
			return common.NewErrUpstreamRequest(err, common.NewFakeUpstream(id), "evm:8453", "eth_getLogs", time.Millisecond, 1, 0, 0)
		}
		causes := map[string]error{
			"up-a-server":  wrap("up-a-server", serverSideCause("request limit reached")),
			"up-b-archive": wrap("up-b-archive", missingDataCause("block not found: hash 0x0000")),
			"up-c-archive": wrap("up-c-archive", missingDataCause("block 0x0000 not found")),
		}
		for i := range 20 {
			bundle := wrappedExhaustedBundle(causes)
			body := buildErrorResponseBody(newGetLogsByBlockHashRequest(t), bundle, bundle, nil)
			resp, ok := body.(*HttpJsonRpcErrorResponse)
			require.True(t, ok)
			errObj := resp.Error.(map[string]interface{})
			require.EqualValuesf(t, common.JsonRpcErrorMissingData, errObj["code"], "iteration %d", i)
			require.Containsf(t, errObj["message"], "block not found", "iteration %d", i)
			require.Equalf(t, http.StatusOK, determineResponseStatusCode(resp), "iteration %d", i)
		}
	})

	t.Run("non-retryable 429 still survives alongside missing data", func(t *testing.T) {
		causes := map[string]error{
			"up-a": missingDataCause("block not found"),
			"up-b": missingDataCause("block not found"),
			"up-c": opStackSenderRateLimitCause(t),
		}
		bundle := wrappedExhaustedBundle(causes)
		body := buildErrorResponseBody(newSendRawTxRequest(t), bundle, bundle, nil)
		require.Equal(t, http.StatusTooManyRequests, determineResponseStatusCode(body))
	})

	t.Run("dominant missing data with one retryable 401 sibling answers HTTP 200", func(t *testing.T) {
		causes := map[string]error{
			"up-a": missingDataCause("block not found"),
			"up-b": missingDataCause("block not found"),
			"up-c": unauthorizedCause(),
		}
		bundle := wrappedExhaustedBundle(causes)
		body := buildErrorResponseBody(newGetLogsByBlockHashRequest(t), bundle, bundle, nil)
		require.Equal(t, http.StatusOK, determineResponseStatusCode(body))
	})

	t.Run("uncorroborated 1-1 SVM permanent miss and retryable 429 preserves HTTP 429 in both ID orders", func(t *testing.T) {
		svmPermMiss := func() error {
			err := common.NewErrEndpointMissingData(
				common.NewErrJsonRpcExceptionInternal(
					-32009,
					common.JsonRpcErrorNumber(-32009),
					"Slot 123 was skipped, or missing in long-term storage",
					nil,
					nil,
				),
				nil,
			)
			err.(*common.ErrEndpointMissingData).WithPermanentMissingData(true)
			return err
		}
		svmTransientMiss := func() error {
			return common.NewErrEndpointMissingData(
				common.NewErrJsonRpcExceptionInternal(
					-32004,
					common.JsonRpcErrorNumber(-32004),
					"Block not available for slot 123",
					nil,
					nil,
				),
				nil,
			)
		}
		newSvmReq := func() *common.NormalizedRequest {
			req := common.NewNormalizedRequest([]byte(
				`{"jsonrpc":"2.0","id":1,"method":"getBlock","params":[123]}`,
			))
			req.SetNetwork(&Network{networkId: "svm:mainnet-beta"})
			return req
		}
		for _, tc := range []struct {
			name   string
			causes map[string]error
		}{
			{
				name: "missing_upstream_sorts_first",
				causes: map[string]error{
					"up-a-miss": svmPermMiss(),
					"up-b-429":  retryableCapacityCause("rate limited"),
				},
			},
			{
				name: "throttled_upstream_sorts_first",
				causes: map[string]error{
					"up-a-429":  retryableCapacityCause("rate limited"),
					"up-b-miss": svmPermMiss(),
				},
			},
			{
				name: "permanent_and_transient_miss_with_429_perm_first",
				causes: map[string]error{
					"up-a-perm":      svmPermMiss(),
					"up-b-transient": svmTransientMiss(),
					"up-c-429":       retryableCapacityCause("rate limited"),
				},
			},
			{
				name: "permanent_and_transient_miss_with_429_transient_first",
				causes: map[string]error{
					"up-a-transient": svmTransientMiss(),
					"up-b-perm":      svmPermMiss(),
					"up-c-429":       retryableCapacityCause("rate limited"),
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				bundle := wrappedExhaustedBundle(tc.causes)
				body := buildErrorResponseBody(newSvmReq(), bundle, bundle, nil, common.ArchitectureSvm)
				require.Equal(t, http.StatusTooManyRequests, determineResponseStatusCode(body, common.ArchitectureSvm))
			})
		}

		t.Run("two_permanent_misses_with_429_corroborate_HTTP_200", func(t *testing.T) {
			causes := map[string]error{
				"up-a-429":   retryableCapacityCause("rate limited"),
				"up-b-perm1": svmPermMiss(),
				"up-c-perm2": svmPermMiss(),
			}
			bundle := wrappedExhaustedBundle(causes)
			body := buildErrorResponseBody(newSvmReq(), bundle, bundle, nil, common.ArchitectureSvm)
			require.Equal(t, http.StatusOK, determineResponseStatusCode(body, common.ArchitectureSvm))
		})
	})

	t.Run("mixed execution exception and non-retryable sender limit preserves HTTP 429 and billability", func(t *testing.T) {
		execErr := common.NewErrEndpointExecutionException(
			common.NewErrJsonRpcExceptionInternal(
				-32000,
				common.JsonRpcErrorCallException,
				"execution reverted",
				nil,
				nil,
			),
		)
		causes := map[string]error{
			"up-a-exec":  execErr,
			"up-b-limit": opStackSenderRateLimitCause(t),
		}
		bundle := wrappedExhaustedBundle(causes)
		body := buildErrorResponseBody(newSendRawTxRequest(t), bundle, bundle, nil)
		resp, ok := body.(*HttpJsonRpcErrorResponse)
		require.True(t, ok)
		errObj := resp.Error.(map[string]interface{})
		require.Contains(t, errObj["message"], "execution reverted")
		require.Equal(t, http.StatusTooManyRequests, determineResponseStatusCode(resp))
		require.True(t, isBillableItem(context.Background(), resp),
			"execution revert must remain billable even when a sibling non-retryable 429 sets HTTP 429")
	})
}

// Reproduces a malformed eth_getBalance request across a mixed fleet where a
// lagging upstream (whose id sorts first alphabetically) answers
// `-32602 "Unknown block number"` (classified as ErrEndpointMissingData) while
// a caught-up upstream evaluates the request and answers `-32602 "Invalid
// params"` with a non-Geth wording that remains retryable toward the network.
// After retries exhaust into ErrUpstreamsExhausted, the client must see -32602
// rather than -32014.
func TestHttpServer_MixedMissingDataAndInvalidParamsSurfacesInvalidParams(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	gock.New("http://rpc1.localhost").
		Post("").
		Filter(func(r *http.Request) bool {
			return strings.Contains(util.SafeReadBody(r), "eth_getBalance")
		}).
		Persist().
		Reply(200).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      1,
			"error": map[string]interface{}{
				"code":    -32602,
				"message": "Unknown block number",
			},
		})

	gock.New("http://rpc2.localhost").
		Post("").
		Filter(func(r *http.Request) bool {
			return strings.Contains(util.SafeReadBody(r), "eth_getBalance")
		}).
		Persist().
		Reply(200).
		JSON(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      1,
			"error": map[string]interface{}{
				"code":    -32602,
				"message": "Invalid params",
				"data":    "invalid string length at line 1 column 14",
			},
		})

	cfg := &common.Config{
		Server: &common.ServerConfig{
			MaxTimeout: common.Duration(10 * time.Second).Ptr(),
		},
		Projects: []*common.ProjectConfig{{
			Id: "test_project",
			Networks: []*common.NetworkConfig{{
				Architecture: common.ArchitectureEvm,
				Evm:          &common.EvmNetworkConfig{ChainId: 123},
				Failsafe: []*common.FailsafeConfig{{
					Retry: &common.RetryPolicyConfig{
						MaxAttempts: 2,
						Delay:       common.Duration(5 * time.Millisecond),
					},
				}},
			}},
			Upstreams: []*common.UpstreamConfig{
				{
					Id:       "aaa-lagging",
					Endpoint: "http://rpc1.localhost",
					Type:     common.UpstreamTypeEvm,
					Evm:      &common.EvmUpstreamConfig{ChainId: 123},
				},
				{
					Id:       "zzz-caughtup",
					Endpoint: "http://rpc2.localhost",
					Type:     common.UpstreamTypeEvm,
					Evm:      &common.EvmUpstreamConfig{ChainId: 123},
				},
			},
		}},
	}

	sendRequest, _, _, shutdown, _ := createServerTestFixtures(cfg, t)
	defer shutdown()

	statusCode, _, body := sendRequest(
		`{"jsonrpc":"2.0","id":1,"method":"eth_getBalance","params":["0x3078313233","latest"]}`, nil, nil)
	assert.Equal(t, http.StatusOK, statusCode)

	var respObject map[string]interface{}
	require.NoError(t, sonic.UnmarshalString(body, &respObject))
	errObj, ok := respObject["error"].(map[string]interface{})
	require.True(t, ok, "response must carry a JSON-RPC error: %s", body)
	assert.Equal(t, float64(common.JsonRpcErrorInvalidArgument), errObj["code"], "client must see -32602, not -32014: %s", body)
	assert.Equal(t, "Invalid params", errObj["message"])
	assert.Equal(t, "invalid string length at line 1 column 14", errObj["data"])
}
