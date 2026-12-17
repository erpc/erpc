package erpc

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/health"
	"github.com/erpc/erpc/thirdparty"
	"github.com/erpc/erpc/upstream"
	"github.com/erpc/erpc/util"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/h2non/gock"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// Tests focus on lazy-loading behavior and initializer states (Ready/Fatal/Initializing)
// while ensuring the first request can wait up to the adaptive timeout and later
// attempts short-circuit according to state.

func TestNetworksBootstrap_SlowProviderUpstreams_InitializeThenServe(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()
	defer util.AssertNoPendingMocks(t, 0)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	mt := health.NewTracker(&log.Logger, "prjA", 2*time.Second)

	// Provider that generates a single upstream; we simulate slow endpoint readiness by delaying the first real call.
	vr := thirdparty.NewVendorsRegistry()
	pr, err := thirdparty.NewProvidersRegistry(&log.Logger, vr, []*common.ProviderConfig{
		{
			Id:                 "erpc-provider",
			Vendor:             "erpc",
			UpstreamIdTemplate: "erpc-<NETWORK>",
			Settings: common.VendorSettings{
				// Use local mocked endpoint so vendor checks and bootstrap hit gock
				"endpoint": "http://rpc1.localhost",
				"secret":   "abc",
			},
		},
	}, nil)
	require.NoError(t, err)

	ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{Driver: "memory", Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"}},
	})
	require.NoError(t, err)

	rlr, err := upstream.NewRateLimitersRegistry(context.Background(), &common.RateLimiterConfig{}, &log.Logger)
	require.NoError(t, err)

	upr := upstream.NewUpstreamsRegistry(
		ctx,
		&log.Logger,
		"prjA",
		[]*common.UpstreamConfig{},
		ssr,
		rlr,
		vr,
		pr,
		nil,
		mt,
		nil,
	)

	// Network config without static upstreams to force provider path
	ncfg := &common.NetworkConfig{Architecture: common.ArchitectureEvm, Evm: &common.EvmNetworkConfig{ChainId: 123}}
	net, err := NewNetwork(ctx, &log.Logger, "prjA", ncfg, rlr, upr, mt, nil)
	stopAtEnd(t, net)
	require.NoError(t, err)

	// Prepare upstreams with provider tasks and wait; we expect initialization to succeed after provider config conversion.
	upr.Bootstrap(ctx)
	require.NoError(t, upr.PrepareUpstreamsForNetwork(ctx, util.EvmNetworkId(123)))
	require.NoError(t, net.Bootstrap(ctx))
}

func TestNetworksBootstrap_UnsupportedNetwork_FatalFast(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()
	defer util.AssertNoPendingMocks(t, 0)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	mt := health.NewTracker(&log.Logger, "prjA", 2*time.Second)

	vr := thirdparty.NewVendorsRegistry()
	// Providers list empty => unsupported network when there are no static upstreams
	pr, err := thirdparty.NewProvidersRegistry(&log.Logger, vr, []*common.ProviderConfig{}, nil)
	require.NoError(t, err)

	ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{Connector: &common.ConnectorConfig{Driver: "memory", Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"}}})
	require.NoError(t, err)

	rlr, err := upstream.NewRateLimitersRegistry(context.Background(), &common.RateLimiterConfig{}, &log.Logger)
	require.NoError(t, err)

	upr := upstream.NewUpstreamsRegistry(ctx, &log.Logger, "prjA", []*common.UpstreamConfig{}, ssr, rlr, vr, pr, nil, mt, nil)

	// No static upstreams; network id is valid but unsupported by providers -> fatal
	err = upr.PrepareUpstreamsForNetwork(ctx, util.EvmNetworkId(999999))
	require.Error(t, err)
	require.Contains(t, err.Error(), string(common.ErrCodeNetworkNotSupported))
}

func TestNetworksBootstrap_ProviderInitializing_503Retry(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()
	defer util.AssertNoPendingMocks(t, 0)

	// Short context to force the timeout path while provider tasks still initializing
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	mt := health.NewTracker(&log.Logger, "prjA", 2*time.Second)
	vr := thirdparty.NewVendorsRegistry()
	// Use a provider but do not allow enough time for it to finish
	pr, err := thirdparty.NewProvidersRegistry(&log.Logger, vr, []*common.ProviderConfig{
		{
			Id:                 "erpc-provider",
			Vendor:             "erpc",
			UpstreamIdTemplate: "erpc-<NETWORK>",
			Settings: common.VendorSettings{
				// Point to a slow/unavailable host to keep initializer in initializing state
				"endpoint": "http://rpc9.localhost",
				"secret":   "abc",
			},
		},
	}, nil)
	require.NoError(t, err)

	ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{Connector: &common.ConnectorConfig{Driver: "memory", Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"}}})
	require.NoError(t, err)

	rlr, err := upstream.NewRateLimitersRegistry(context.Background(), &common.RateLimiterConfig{}, &log.Logger)
	require.NoError(t, err)

	upr := upstream.NewUpstreamsRegistry(ctx, &log.Logger, "prjA", []*common.UpstreamConfig{}, ssr, rlr, vr, pr, nil, mt, nil)

	// Make provider JSON-RPC fail immediately to keep initializer in initializing state until context times out
	gock.New("http://rpc9.localhost").
		Post("").
		Times(1).
		Reply(500)

	err = upr.PrepareUpstreamsForNetwork(ctx, util.EvmNetworkId(123))
	require.Error(t, err)
	require.Contains(t, err.Error(), string(common.ErrCodeNetworkInitializing))
	_ = gock.IsDone()
}

// methodCounter is a fake JSON-RPC endpoint's count of requests by method.
type methodCounter struct {
	mu sync.Mutex
	by map[string]int
}

func (c *methodCounter) add(method string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.by[method]++
}

func (c *methodCounter) snapshot() map[string]int {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]int, len(c.by))
	for k, v := range c.by {
		out[k] = v
	}
	return out
}

// startCountingRpc serves JSON-RPC with answer and counts every request by
// method; answer returns a result, or an error when its code is non-zero.
func startCountingRpc(t *testing.T, answer func(method string, params []json.RawMessage) (result any, code int, message string)) (*httptest.Server, *methodCounter) {
	t.Helper()
	c := &methodCounter{by: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any               `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		c.add(req.Method)
		res, code, msg := answer(req.Method, req.Params)
		body := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		if code != 0 {
			body["error"] = map[string]any{"code": code, "message": msg}
		} else {
			body["result"] = res
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(srv.Close)
	return srv, c
}

// A send-only upstream (an endpoint that answers -32601 to every method but
// eth_sendRawTransaction) registers with its configured chain id, receives
// nothing but the client sends routed to it, casts no head vote and stays
// selectable for a broadcast send.
func TestNetworksBootstrap_SendOnlyUpstream(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)

	const head = int64(0x500)
	header := func(n int64) map[string]any {
		return map[string]any{
			"number":     fmt.Sprintf("0x%x", n),
			"hash":       fmt.Sprintf("0x%064x", n),
			"parentHash": fmt.Sprintf("0x%064x", n-1),
			"timestamp":  fmt.Sprintf("0x%x", time.Now().Unix()-(head-n)*2),
		}
	}
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	tx, err := types.SignTx(types.NewTx(&types.LegacyTx{Nonce: 7, Gas: 21000, GasPrice: big.NewInt(1), Value: big.NewInt(1)}), types.NewEIP155Signer(big.NewInt(123)), key)
	require.NoError(t, err)
	rawTx, err := tx.MarshalBinary()
	require.NoError(t, err)
	txHash := tx.Hash().Hex()
	// mined: the tx is on chain, so a re-send answers "nonce too low"; the
	// send-only upstream answers at once, rpc-a later.
	var mined atomic.Bool
	const nonceTooLow = "nonce too low: next nonce 8, tx nonce 7"

	rpcA, rpcACalls := startCountingRpc(t, func(method string, params []json.RawMessage) (any, int, string) {
		switch method {
		case "eth_chainId":
			return "0x7b", 0, ""
		case "eth_syncing":
			return false, 0, ""
		case "eth_blockNumber":
			return fmt.Sprintf("0x%x", head), 0, ""
		case "eth_sendRawTransaction":
			if mined.Load() {
				time.Sleep(300 * time.Millisecond)
				return nil, -32000, nonceTooLow
			}
			return txHash, 0, ""
		case "eth_getTransactionByHash":
			if mined.Load() {
				return map[string]any{"hash": txHash, "nonce": "0x7", "blockNumber": fmt.Sprintf("0x%x", head)}, 0, ""
			}
			return nil, 0, ""
		case "eth_getBlockByNumber":
			var ref string
			_ = json.Unmarshal(params[0], &ref)
			switch ref {
			case "latest", "pending":
				return header(head), 0, ""
			case "finalized", "safe":
				return header(head - 64), 0, ""
			case "earliest":
				return header(0), 0, ""
			}
			if n, err := common.HexToInt64(ref); err == nil && n <= head {
				return header(n), 0, ""
			}
			return nil, 0, ""
		}
		return nil, -32601, "the method " + method + " does not exist/is not available"
	})
	sequencer, sequencerCalls := startCountingRpc(t, func(method string, _ []json.RawMessage) (any, int, string) {
		if method == "eth_sendRawTransaction" {
			if mined.Load() {
				return nil, -32000, nonceTooLow
			}
			return txHash, 0, ""
		}
		return nil, -32601, "rpc method is not allowed"
	})

	cfg := &common.Config{}
	require.NoError(t, yaml.Unmarshal([]byte(fmt.Sprintf(`
server:
  maxTimeout: 10s
projects:
  - id: test_project
    networks:
      - architecture: evm
        evm:
          chainId: 123
        failsafe:
          - matchMethod: eth_sendRawTransaction
            retry:
              maxAttempts: 6
            consensus:
              maxParticipants: 10
              agreementThreshold: 1
              fireAndForget: true
          - matchMethod: "*"
            retry:
              maxAttempts: 2
    upstreams:
      - id: rpc-a
        endpoint: %s
        evm:
          chainId: 123
          statePollerInterval: 200ms
      - id: sequencer-a
        endpoint: %s
        evm:
          chainId: 123
          skipStatePoller: true
        ignoreMethods: ['*']
        allowMethods: ['eth_sendRawTransaction']
`, rpcA.URL, sequencer.URL)), cfg))

	sendRequest, _, _, shutdown, erpcInstance := createServerTestFixtures(cfg, t)
	defer shutdown()
	require.NoError(t, cfg.Validate(), "the send-only config must validate")

	call := func(method, params string) map[string]any {
		t.Helper()
		status, _, body := sendRequest(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"%s","params":%s}`, method, params), nil, nil)
		require.Equal(t, http.StatusOK, status, body)
		var out map[string]any
		require.NoError(t, json.Unmarshal([]byte(body), &out), body)
		return out
	}

	// 1. The first request initializes the network; both upstreams register.
	require.Equal(t, fmt.Sprintf("0x%x", head), call("eth_blockNumber", `[]`)["result"])
	nw, err := erpcInstance.GetNetwork(context.Background(), "test_project", util.EvmNetworkId(123))
	require.NoError(t, err)
	var seq common.Upstream
	require.Eventually(t, func() bool {
		for _, u := range nw.upstreamsRegistry.GetNetworkUpstreams(context.Background(), nw.networkId) {
			if u.Id() == "sequencer-a" {
				seq = u
			}
		}
		return seq != nil
	}, 5*time.Second, 50*time.Millisecond, "the send-only upstream must register")

	// 2. Idle over several of rpc-a's poll intervals: the sequencer gets no
	// background request, while rpc-a is polled.
	before := rpcACalls.snapshot()["eth_getBlockByNumber"]
	time.Sleep(2 * time.Second)
	require.Greater(t, rpcACalls.snapshot()["eth_getBlockByNumber"], before, "rpc-a must keep being polled")
	require.Equal(t, map[string]int{"eth_chainId": 1}, sequencerCalls.snapshot(), "an idle send-only upstream gets only its one chain id probe")

	// 3. It has no head: it lags 0, is not benched, and casts no vote.
	require.Zero(t, seq.(common.EvmUpstream).EvmStatePoller().LatestBlock())
	mt := nw.metricsTracker
	require.Zero(t, mt.GetUpstreamMethodMetrics(seq, "*", common.DataFinalityStateAll).BlockHeadLag.Load())
	require.False(t, mt.IsHeadBenched(seq))
	for _, kind := range []voteKind{numberVote, hashVote, admissionVote} {
		nw.voters(tipScope{}, voterQuery{kind: kind}).each(func(u common.Upstream, _ int64) bool {
			require.NotEqual(t, "sequencer-a", u.Id(), "a send-only upstream must cast no vote of kind %d", kind)
			return true
		})
	}

	// 4. A client send is broadcast to both upstreams.
	require.Equal(t, txHash, call("eth_sendRawTransaction", fmt.Sprintf(`["0x%x"]`, rawTx))["result"])
	require.Eventually(t, func() bool {
		return rpcACalls.snapshot()["eth_sendRawTransaction"] == 1 && sequencerCalls.snapshot()["eth_sendRawTransaction"] == 1
	}, 5*time.Second, 50*time.Millisecond, "the send must reach both upstreams")

	// 5. Client reads never reach it, and the served tip is rpc-a's head.
	for range 5 {
		require.Equal(t, fmt.Sprintf("0x%x", head), call("eth_getBlockByNumber", `["latest",false]`)["result"].(map[string]any)["number"])
		require.Equal(t, fmt.Sprintf("0x%x", head), call("eth_blockNumber", `[]`)["result"])
	}
	time.Sleep(time.Second)
	require.Equal(t, map[string]int{"eth_chainId": 1, "eth_sendRawTransaction": 1}, sequencerCalls.snapshot(),
		"the send-only upstream must receive nothing but the client send")

	// 6. A re-send of the mined tx: the send-only upstream's fast "nonce too
	// low", which it cannot verify, must not decide the broadcast; rpc-a's
	// verified answer wins and the client gets the tx hash.
	mined.Store(true)
	require.Equal(t, txHash, call("eth_sendRawTransaction", fmt.Sprintf(`["0x%x"]`, rawTx))["result"])
	for m := range sequencerCalls.snapshot() {
		require.Contains(t, []string{"eth_chainId", "eth_sendRawTransaction"}, m, "the send-only upstream must receive only sends")
	}
}

// A request for an unconfigured / unsupported network must return
// ErrNetworkNotSupported and transition the network bootstrap task to TaskFatal
// so the NetworksRegistry initializer stops retrying unknown chain IDs forever.
func TestNetworksBootstrap_LazyUnsupportedNetworkStopsRetrying(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	prjCfg := &common.ProjectConfig{Id: "prj-unsupported"}
	require.NoError(t, prjCfg.SetDefaults(nil))

	ssr, err := data.NewSharedStateRegistry(ctx, &log.Logger, &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: "memory",
			Memory: &common.MemoryConnectorConfig{MaxItems: 1000, MaxTotalSize: "10MB"},
		},
	})
	require.NoError(t, err)

	rlr, err := upstream.NewRateLimitersRegistry(ctx, &common.RateLimiterConfig{}, &log.Logger)
	require.NoError(t, err)

	vr := thirdparty.NewVendorsRegistry()
	pr, err := thirdparty.NewProvidersRegistry(&log.Logger, vr, nil, nil)
	require.NoError(t, err)

	mt := health.NewTracker(&log.Logger, "prj-unsupported", time.Minute)
	upr := upstream.NewUpstreamsRegistry(ctx, &log.Logger, "prj-unsupported", nil, ssr, rlr, vr, pr, nil, mt, nil)
	t.Cleanup(func() { upr.Wait() })

	prj := &PreparedProject{Config: prjCfg}
	nr := NewNetworksRegistry(prj, ctx, upr, mt, nil, nil, rlr, nil, &log.Logger)
	nr.initializer = util.NewInitializer(ctx, &log.Logger, &util.InitializerConfig{
		TaskTimeout:   5 * time.Second,
		AutoRetry:     true,
		RetryFactor:   1.5,
		RetryMinDelay: 15 * time.Millisecond,
		RetryMaxDelay: 50 * time.Millisecond,
	})
	t.Cleanup(func() { _ = nr.initializer.Stop(nil) })

	nw, err := nr.GetNetwork(ctx, "evm:999999")
	require.Nil(t, nw)
	require.Error(t, err)
	require.True(t, common.HasErrorCode(err, common.ErrCodeNetworkNotSupported), "got: %v", err)
	require.Equal(t, util.StateFatal, nr.initializer.State())

	// Subsequent requests must return ErrNetworkNotSupported immediately
	// without adding retries or changing the task attempt count.
	statusBefore := nr.initializer.Status()
	require.Len(t, statusBefore.Tasks, 1)
	require.Equal(t, util.TaskFatal, statusBefore.Tasks[0].State)
	attemptsBefore := statusBefore.Tasks[0].Attempts

	time.Sleep(120 * time.Millisecond)
	for range 5 {
		nw, err = nr.GetNetwork(ctx, "evm:999999")
		require.Nil(t, nw)
		require.Error(t, err)
		require.True(t, common.HasErrorCode(err, common.ErrCodeNetworkNotSupported), "got: %v", err)
	}

	statusAfter := nr.initializer.Status()
	require.Equal(t, attemptsBefore, statusAfter.Tasks[0].Attempts, "unsupported network task must not retry after reaching TaskFatal")
}
