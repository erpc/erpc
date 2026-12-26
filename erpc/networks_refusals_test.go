package erpc

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/util"
	"github.com/h2non/gock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A node that refuses an eth_call for asking more gas than its own cap
// ("user-specified gas exceeds provider limit") is not asked again, but the
// call still fails over: the cap is per-provider configuration, so another
// upstream may allow the same gas. A node that lowers the gas to its cap
// instead, as geth does, is asked after the upstreams whose measured cap
// gives the gas, by a retry or a hedge alike.
func TestNetwork_EthCall_ProviderGasCap(t *testing.T) {
	const gasCapError = "user-specified gas exceeds provider limit"
	const callTo = `"to":"0x0000000000000000000000000000000000000001"`
	requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{` + callTo + `,"data":"0x","gas":"0x8f0d1801"},"latest"]}`)

	// gock runs every mock's filter on every request, so each filter checks its
	// own host. It counts only the call under test, not the gas cap probe's.
	ethCallTo := func(host string, calls *atomic.Int32) func(*http.Request) bool {
		return func(r *http.Request) bool {
			body := util.SafeReadBody(r)
			if r.URL.Host != host || !strings.Contains(body, `"eth_call"`) {
				return false
			}
			if strings.Contains(body, callTo) {
				calls.Add(1)
			}
			return true
		}
	}
	gasCapReply := map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      1,
		"error":   map[string]interface{}{"code": -32000, "message": gasCapError},
	}
	newNetwork := func(t *testing.T, ctx context.Context) *Network {
		return setupSendRawTxTestNetworkWithRetry(t, ctx, &common.RetryPolicyConfig{
			MaxAttempts: 6,
			Delay:       common.Duration(10 * time.Millisecond),
		})
	}

	t.Run("FailsOverToAnUpstreamWithAHigherCap", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		var rpc1Calls, rpc2Calls atomic.Int32
		gock.New("http://rpc1.localhost").Post("").Persist().
			Filter(ethCallTo("rpc1.localhost", &rpc1Calls)).
			Reply(200).JSON(gasCapReply)
		gock.New("http://rpc2.localhost").Post("").Persist().
			Filter(ethCallTo("rpc2.localhost", &rpc2Calls)).
			Reply(200).JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": "0x01"})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		resp, err := newNetwork(t, ctx).Forward(ctx, common.NewNormalizedRequest(requestBytes))
		require.NoError(t, err)
		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Equal(t, `"0x01"`, string(jrr.GetResultBytes()))
		assert.LessOrEqual(t, rpc1Calls.Load(), int32(1), "the refusing upstream must not be asked again")
		assert.Equal(t, int32(1), rpc2Calls.Load())
	})

	t.Run("AsksEachUpstreamOnceWhenAllRefuse", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		var rpc1Calls, rpc2Calls atomic.Int32
		gock.New("http://rpc1.localhost").Post("").Persist().
			Filter(ethCallTo("rpc1.localhost", &rpc1Calls)).
			Reply(200).JSON(gasCapReply)
		gock.New("http://rpc2.localhost").Post("").Persist().
			Filter(ethCallTo("rpc2.localhost", &rpc2Calls)).
			Reply(200).JSON(gasCapReply)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		_, err := newNetwork(t, ctx).Forward(ctx, common.NewNormalizedRequest(requestBytes))
		require.Error(t, err)
		assert.Contains(t, err.Error(), gasCapError, "the caller must see the node's reason")
		assert.Equal(t, int32(1), rpc1Calls.Load(), "rpc1 is asked once")
		assert.Equal(t, int32(1), rpc2Calls.Load(), "rpc2 is asked once")
	})

	t.Run("LowersGasToTheNetworkCapAndAsksAnUpstreamThatGivesIt", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		// rpc3 and rpc4 have the same head, so both hold latest.
		upstreamTo := func(id string) *common.UpstreamConfig {
			return &common.UpstreamConfig{Type: common.UpstreamTypeEvm, Id: id, Endpoint: "http://" + id + ".localhost", Evm: &common.EvmUpstreamConfig{ChainId: 123}}
		}
		network := setupSendRawTxNetwork(t, ctx, []*common.UpstreamConfig{upstreamTo("rpc3"), upstreamTo("rpc4")}, &common.NetworkConfig{
			Architecture: common.ArchitectureEvm,
			Evm:          &common.EvmNetworkConfig{ChainId: 123},
			Failsafe: []*common.FailsafeConfig{{
				Retry: &common.RetryPolicyConfig{MaxAttempts: 6, Delay: common.Duration(10 * time.Millisecond)},
				Hedge: &common.HedgePolicyConfig{Delay: common.NewStaticDuration(50 * time.Millisecond), MaxCount: 1},
			}},
		})

		// The upstream the policy orders first gets the low cap, so only the gas
		// order sends a call past it. The high cap answers after the hedge
		// fires, so only the hedge's wait keeps the low cap out of the race.
		// Its provider refuses gas above 1B, as a proxy before a node may.
		const refusedGas = `"gas":"0x8f0d1801"`
		ups := network.upstreamsRegistry.GetNetworkUpstreams(ctx, network.networkId)
		require.Len(t, ups, 2)
		low, high := ups[0].Id(), ups[1].Id()

		// The probe's code answers the gas left as one word, after a cost of 2:
		// the 10M run all of it, the 2^40 run the node's cap.
		answers := map[string]string{"rpc3": "0x03", "rpc4": "0x04"}
		calls := map[string]*atomic.Int32{low: {}, high: {}}
		lastCall := map[string]*atomic.Value{low: {}, high: {}}
		for id, gasCap := range map[string]int64{low: 50_000_000, high: 600_000_000} {
			host := id + ".localhost"
			for gas, left := range map[string]int64{`"gas":"0x989680"`: 10_000_000 - 2, `"gas":"0x10000000000"`: gasCap - 2} {
				probe := gock.New("http://" + host).Post("").Persist().
					Filter(func(r *http.Request) bool {
						body := util.SafeReadBody(r)
						return r.URL.Host == host && strings.Contains(body, `"eth_call"`) && !strings.Contains(body, callTo) && strings.Contains(body, gas)
					}).
					Reply(200)
				if id == high {
					probe.Delay(time.Second)
				}
				probe.JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": fmt.Sprintf("0x%064x", left)})
			}
			countCall := ethCallTo(host, calls[id])
			if id == high {
				gock.New("http://" + host).Post("").Persist().
					Filter(func(r *http.Request) bool {
						return strings.Contains(util.SafeReadBody(r), refusedGas) && countCall(r)
					}).
					Reply(200).Delay(200 * time.Millisecond).JSON(gasCapReply)
			}
			reply := gock.New("http://" + host).Post("").Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					if id == high && strings.Contains(body, refusedGas) || !countCall(r) {
						return false
					}
					if strings.Contains(body, callTo) {
						lastCall[id].Store(body)
					}
					return true
				}).
				Reply(200)
			if id == high {
				reply.Delay(200 * time.Millisecond)
			}
			reply.JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": answers[id]})
		}

		forward := func(gas string) string {
			body := strings.Replace(string(requestBytes), `"gas":"0x8f0d1801"`, gas, 1)
			resp, err := network.Forward(ctx, common.NewNormalizedRequest([]byte(body)))
			require.NoError(t, err)
			jrr, err := resp.JsonRpcResponse()
			require.NoError(t, err)
			return strings.Trim(string(jrr.GetResultBytes()), `"`)
		}

		// A read of the cap starts its probe. The 600M upstream's probe
		// answers late, so the first call finds the 50M cap alone: it is not
		// the network's cap while another upstream's first probe runs, so
		// 100M gas runs whole, on the upstream that may give it.
		require.Eventually(t, func() bool {
			gasCap, _ := ups[0].EvmStatePoller().CallGasCap()
			return gasCap > 0
		}, 5*time.Second, 20*time.Millisecond)
		assert.Equal(t, answers[high], forward(`"gas":"0x5f5e100"`))
		assert.Contains(t, lastCall[high].Load(), `"gas":"0x5f5e100"`)

		require.Eventually(t, func() bool {
			gasCap, measuring := ups[1].EvmStatePoller().CallGasCap()
			return gasCap > 0 && !measuring
		}, 5*time.Second, 20*time.Millisecond)

		// The low upstream's config fixes its cap at 40M, in place of the
		// 50M measured. Two upstreams give 40M, the default quorum, so the
		// network's cap is 40M: 100M gas is lowered to it and runs where the
		// policy orders it, as on any node.
		ups[0].Config().Evm.CallGasCap = 40_000_000
		assert.Equal(t, answers[low], forward(`"gas":"0x5f5e100"`))
		assert.Contains(t, lastCall[low].Load(), `"gas":"0x2625a00"`)

		// A quorum of 1 takes the largest cap: 100M gas runs whole, on the
		// one upstream that gives it.
		network.cfg.Evm.CallGasCapQuorum = 1
		assert.Equal(t, answers[high], forward(`"gas":"0x5f5e100"`))
		assert.Contains(t, lastCall[high].Load(), `"gas":"0x5f5e100"`)

		// A network cap above every upstream's promises what only some give.
		network.cfg.Evm.CallGasCap = 3_000_000_000
		// 30M gas: both caps give it, so the policy's order stands.
		assert.Equal(t, answers[low], forward(`"gas":"0x1c9c380"`))
		// 100M gas: only the 600M cap gives it.
		assert.Equal(t, answers[high], forward(`"gas":"0x5f5e100"`))
		// 2.4B gas: neither cap gives it, so the larger cap goes first. Its
		// refusal ends its attempt, so the 40M cap runs the call.
		assert.Equal(t, answers[low], forward(refusedGas))
		assert.Equal(t, int32(4), calls[high].Load(), "the 600M upstream runs the 100M call three times and goes first for 2.4B")
		assert.Equal(t, int32(3), calls[low].Load(), "the 40M upstream runs the lowered call, the 30M call and the refused 2.4B call")
	})
}

// A Taiko node that meters calls refuses one above the zk gas budget with
// "zk gas limit exceeded". Clients that meter only blocks can still answer it,
// so the call fails over, but no upstream is asked twice.
func TestNetwork_EthCall_ZkGasLimitFailsOverOncePerUpstream(t *testing.T) {
	const refusal = "Revm error: zk gas limit exceeded"
	requestBytes := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001","data":"0x"},"latest"]}`)
	refuse := map[string]interface{}{"jsonrpc": "2.0", "id": 1, "error": map[string]interface{}{"code": -32603, "message": refusal}}
	answer := map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": "0x01"}

	for _, tc := range []struct {
		name      string
		answering int // index in policy order of the upstream that answers, -1 for none
	}{
		{"AnUpstreamThatDoesNotMeterCallsAnswers", 1},
		{"AsksEachUpstreamOnceWhenAllRefuse", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			util.ResetGock()
			t.Cleanup(util.ResetGock)
			util.SetupMocksForEvmStatePoller()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			upstreamTo := func(id string) *common.UpstreamConfig {
				return &common.UpstreamConfig{Type: common.UpstreamTypeEvm, Id: id, Endpoint: "http://" + id + ".localhost", Evm: &common.EvmUpstreamConfig{ChainId: 123}}
			}
			network := setupSendRawTxNetwork(t, ctx, []*common.UpstreamConfig{upstreamTo("rpc1"), upstreamTo("rpc2")}, &common.NetworkConfig{
				Architecture: common.ArchitectureEvm,
				Evm:          &common.EvmNetworkConfig{ChainId: 123},
				Failsafe: []*common.FailsafeConfig{{
					Retry: &common.RetryPolicyConfig{MaxAttempts: 6, Delay: common.Duration(10 * time.Millisecond)},
				}},
			})

			ups := network.upstreamsRegistry.GetNetworkUpstreams(ctx, network.networkId)
			require.Len(t, ups, 2)
			calls := make([]atomic.Int32, len(ups))
			for i, u := range ups {
				host := u.Id() + ".localhost"
				reply := refuse
				if i == tc.answering {
					reply = answer
				}
				gock.New("http://" + host).Post("").Persist().
					Filter(func(r *http.Request) bool {
						body := util.SafeReadBody(r)
						if r.URL.Host != host || !strings.Contains(body, `"eth_call"`) || !strings.Contains(body, `"to":"0x0000000000000000000000000000000000000001"`) {
							return false
						}
						calls[i].Add(1)
						return true
					}).
					Reply(200).JSON(reply)
			}

			resp, err := network.Forward(ctx, common.NewNormalizedRequest(requestBytes))
			if tc.answering >= 0 {
				require.NoError(t, err)
				require.NotNil(t, resp)
				jrr, err := resp.JsonRpcResponse(ctx)
				require.NoError(t, err)
				assert.Equal(t, `"0x01"`, jrr.GetResultString())
			} else {
				require.Error(t, err)
				assert.Contains(t, err.Error(), refusal, "the caller must see the node's reason")
				assert.False(t, common.IsCapacityIssue(err), "the refusal is not throttling")
			}
			for i := range calls {
				assert.LessOrEqual(t, calls[i].Load(), int32(1), "%s is asked at most once", ups[i].Id())
				if tc.answering < 0 || i == tc.answering {
					assert.Equal(t, int32(1), calls[i].Load(), "%s is asked", ups[i].Id())
				}
			}
		})
	}
}

// An eth_simulateV1 with no block to simulate is refused with "empty input"
// by every node: the caller gets that reason after one attempt, not after the
// failsafe has asked every upstream again and again.
func TestNetwork_SimulateV1_EmptyInputIsNotRetried(t *testing.T) {
	util.ResetGock()
	t.Cleanup(util.ResetGock)
	util.SetupMocksForEvmStatePoller()

	var calls atomic.Int32
	for _, host := range []string{"rpc1.localhost", "rpc2.localhost"} {
		host := host
		gock.New("http://" + host).Post("").Persist().
			Filter(func(r *http.Request) bool {
				if r.URL.Host != host || !strings.Contains(util.SafeReadBody(r), `"eth_simulateV1"`) {
					return false
				}
				calls.Add(1)
				return true
			}).
			Reply(200).
			JSON(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      1,
				"error":   map[string]interface{}{"code": -32000, "message": "empty input"},
			})
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	network := setupSendRawTxTestNetworkWithRetry(t, ctx, &common.RetryPolicyConfig{
		MaxAttempts: 6,
		Delay:       common.Duration(10 * time.Millisecond),
	})

	_, err := network.Forward(ctx, common.NewNormalizedRequest([]byte(
		`{"jsonrpc":"2.0","id":1,"method":"eth_simulateV1","params":[{"blockStateCalls":[]},"latest"]}`)))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "empty input", "the caller must see the node's reason")
	assert.Equal(t, int32(1), calls.Load(), "one attempt, then the call fails")
}

// eth_simulateV1 uses the same per-upstream gas caps as eth_call for
// best-effort routing and hedge waiting (using the larger of aggregate
// explicit calls[].gas and blockOverrides.gasLimit as a routing hint, with
// omitted call gas treated as unknown) while leaving calls[].gas and
// blockOverrides.gasLimit unlowered so neither simulated block headers nor
// block-gas validation (-38015) are altered. Missing-block recovery orders by
// the hint without excluding a lower-cap block holder. A node's -38026
// ClientLimitExceededError fails over once per upstream (even when its message
// contains generic "limit exceeded" wording) and preserves -38026 when every
// upstream refuses.
func TestNetwork_SimulateV1_GasCapAndClientLimit(t *testing.T) {
	t.Run("RoutesByCapPreservesParamsVerbatimAndHandlesMultiCallBatch", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		upstreamTo := func(id string) *common.UpstreamConfig {
			return &common.UpstreamConfig{
				Type:     common.UpstreamTypeEvm,
				Id:       id,
				Endpoint: "http://" + id + ".localhost",
				Evm:      &common.EvmUpstreamConfig{ChainId: 123},
			}
		}
		network := setupSendRawTxNetwork(t, ctx, []*common.UpstreamConfig{
			upstreamTo("rpc3"),
			upstreamTo("rpc4"),
		}, &common.NetworkConfig{
			Architecture: common.ArchitectureEvm,
			Evm: &common.EvmNetworkConfig{
				ChainId:          123,
				CallGasCapQuorum: 1,
			},
			Failsafe: []*common.FailsafeConfig{{
				Retry: &common.RetryPolicyConfig{MaxAttempts: 6, Delay: common.Duration(10 * time.Millisecond)},
				Hedge: &common.HedgePolicyConfig{Delay: common.NewStaticDuration(50 * time.Millisecond), MaxCount: 1},
			}},
		})

		// Assign the low cap to whichever upstream the policy orders first so
		// only gas ordering moves it behind the high-cap upstream.
		ups := network.upstreamsRegistry.GetNetworkUpstreams(ctx, network.networkId)
		require.Len(t, ups, 2)
		ups[0].Config().Evm.CallGasCap = 50_000_000
		ups[1].Config().Evm.CallGasCap = 600_000_000
		low, high := ups[0].Id(), ups[1].Id()
		calls := map[string]*atomic.Int32{low: {}, high: {}}
		lastBody := map[string]*atomic.Value{low: {}, high: {}}

		for _, id := range []string{low, high} {
			id := id
			host := id + ".localhost"
			reply := gock.New("http://" + host).Post("").Persist().
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					if r.URL.Host != host || !strings.Contains(body, `"eth_simulateV1"`) {
						return false
					}
					calls[id].Add(1)
					lastBody[id].Store(body)
					return true
				}).
				Reply(200)
			if id == high {
				// Answer after the 50ms hedge fires so only gasFit.waits keeps
				// the 50M upstream out of the race.
				reply.Delay(150 * time.Millisecond)
			}
			// Echo the simulated block header gasLimit from the request when present.
			reply.Map(func(res *http.Response) *http.Response {
				gasLimit := "0x1c9c380"
				if sent, ok := lastBody[id].Load().(string); ok && strings.Contains(sent, `"gasLimit":"0x3b9aca00"`) {
					gasLimit = "0x3b9aca00"
				}
				payload := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":[{"hash":"0x%s","gasLimit":"%s"}]}`, id, gasLimit)
				res.Header.Set("Content-Type", "application/json")
				res.Body = io.NopCloser(strings.NewReader(payload))
				return res
			})
		}

		// Both blockOverrides.gasLimit (1B) and calls[].gas (500M, 800M, 20M)
		// are preserved verbatim while routing past the 50M upstream to the
		// 600M upstream (and keeping the 50M upstream out of the hedge).
		reqBody := `{"jsonrpc":"2.0","id":1,"method":"eth_simulateV1","params":[{"blockStateCalls":[{"blockOverrides":{"gasLimit":"0x3b9aca00"},"calls":[{"to":"0x0000000000000000000000000000000000000001","gas":"0x1dcd6500"},{"to":"0x0000000000000000000000000000000000000002","gas":"0x2faf0800"}]},{"blockOverrides":{"gasLimit":"0x1c9c380"},"calls":[{"to":"0x0000000000000000000000000000000000000003","gas":"0x1312d00"}]}]},"latest"]}`
		resp, err := network.Forward(ctx, common.NewNormalizedRequest([]byte(reqBody)))
		require.NoError(t, err)
		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Contains(t, string(jrr.GetResultBytes()), `"0x`+high+`"`)
		assert.Contains(t, string(jrr.GetResultBytes()), `"gasLimit":"0x3b9aca00"`, "simulated header gasLimit stays 1B")
		assert.Equal(t, int32(1), calls[high].Load(), "600M upstream answers the simulation")
		assert.Equal(t, int32(0), calls[low].Load(), "50M upstream must not run or hedge a high-gas simulation")

		sent, _ := lastBody[high].Load().(string)
		assert.Contains(t, sent, `"gasLimit":"0x3b9aca00"`, "1B blockOverrides.gasLimit preserved verbatim")
		assert.Contains(t, sent, `"gas":"0x2faf0800"`, "800M call gas preserved verbatim")
		assert.Contains(t, sent, `"gas":"0x1dcd6500"`, "500M call gas preserved verbatim")
		assert.Contains(t, sent, `"gasLimit":"0x1c9c380"`, "30M blockOverrides.gasLimit preserved verbatim")
		assert.Contains(t, sent, `"gas":"0x1312d00"`, "20M call gas preserved verbatim")

		// Multi-call batch: two 30M calls each fit 50M individually, but their
		// 60M aggregate crosses the 50M upstream's shared gas pool, so the 600M
		// upstream must handle it and keep the 50M upstream out of the hedge.
		batchReq := `{"jsonrpc":"2.0","id":2,"method":"eth_simulateV1","params":[{"blockStateCalls":[{"calls":[{"to":"0x0000000000000000000000000000000000000001","gas":"0x1c9c380"},{"to":"0x0000000000000000000000000000000000000002","gas":"0x1c9c380"}]}]},"latest"]}`
		resp, err = network.Forward(ctx, common.NewNormalizedRequest([]byte(batchReq)))
		require.NoError(t, err)
		jrr, err = resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Contains(t, string(jrr.GetResultBytes()), `"0x`+high+`"`)
		assert.Equal(t, int32(2), calls[high].Load(), "600M upstream runs the 30M+30M batch")
		assert.Equal(t, int32(0), calls[low].Load(), "50M upstream must not run or hedge a 60M batch")

		// A small 30M simulation fits both upstreams, so the policy's first
		// upstream (low) serves it.
		smallReq := `{"jsonrpc":"2.0","id":3,"method":"eth_simulateV1","params":[{"blockStateCalls":[{"calls":[{"to":"0x0000000000000000000000000000000000000001","gas":"0x1c9c380"}]}]},"latest"]}`
		resp, err = network.Forward(ctx, common.NewNormalizedRequest([]byte(smallReq)))
		require.NoError(t, err)
		jrr, err = resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Contains(t, string(jrr.GetResultBytes()), `"0x`+low+`"`)
		assert.Equal(t, int32(1), calls[low].Load())
	})

	t.Run("PreservesBlockInvalidSimulationVerdictDespiteLowerNetworkCallGasCap", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		// Network callGasCap is 50M, simulated block gasLimit is 60M, and the
		// call declares 70M gas (> 60M block limit). Forwarding 70M verbatim
		// lets the upstream reject it with -38015 ("block gas limit reached")
		// instead of rewriting it to 50M and returning a successful simulation.
		network := setupSendRawTxNetwork(t, ctx, []*common.UpstreamConfig{
			{
				Type:     common.UpstreamTypeEvm,
				Id:       "rpc4",
				Endpoint: "http://rpc4.localhost",
				Evm:      &common.EvmUpstreamConfig{ChainId: 123, CallGasCap: 100_000_000},
			},
		}, &common.NetworkConfig{
			Architecture: common.ArchitectureEvm,
			Evm: &common.EvmNetworkConfig{
				ChainId:    123,
				CallGasCap: 50_000_000,
			},
		})

		var sentBody atomic.Value
		gock.New("http://rpc4.localhost").Post("").Persist().
			Filter(func(r *http.Request) bool {
				body := util.SafeReadBody(r)
				if r.URL.Host != "rpc4.localhost" || !strings.Contains(body, `"eth_simulateV1"`) {
					return false
				}
				sentBody.Store(body)
				return true
			}).
			Reply(200).
			Map(func(res *http.Response) *http.Response {
				sent, _ := sentBody.Load().(string)
				payload := `{"jsonrpc":"2.0","id":1,"result":[{"hash":"0xunexpected-success"}]}`
				if strings.Contains(sent, `"gas":"0x42c1d80"`) {
					payload = `{"jsonrpc":"2.0","id":1,"error":{"code":-38015,"message":"block gas limit reached"}}`
				}
				res.Header.Set("Content-Type", "application/json")
				res.Body = io.NopCloser(strings.NewReader(payload))
				return res
			})

		// blockOverrides.gasLimit = 60M (0x3938700), calls[0].gas = 70M (0x42c1d80).
		invalidReq := `{"jsonrpc":"2.0","id":1,"method":"eth_simulateV1","params":[{"blockStateCalls":[{"blockOverrides":{"gasLimit":"0x3938700"},"calls":[{"to":"0x0000000000000000000000000000000000000001","gas":"0x42c1d80"}]}]},"latest"]}`
		_, err := network.Forward(ctx, common.NewNormalizedRequest([]byte(invalidReq)))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "block gas limit reached")
		assert.Contains(t, sentBody.Load(), `"gas":"0x42c1d80"`, "70M call gas must reach upstream verbatim")
		var jre *common.ErrJsonRpcExceptionInternal
		require.ErrorAs(t, err, &jre)
		assert.Equal(t, -38015, jre.OriginalCode(), "preserve -38015 block gas limit verdict")
	})

	t.Run("ClientAdjustableLimitFailsOverOncePerUpstreamAndPreservesCode", func(t *testing.T) {
		const simReq = `{"jsonrpc":"2.0","id":1,"method":"eth_simulateV1","params":[{"blockStateCalls":[{"blockOverrides":{"gasLimit":"0x3b9aca00"},"calls":[{"to":"0x0000000000000000000000000000000000000001","gas":"0x1dcd6500"}]}]},"latest"]}`
		newScopedRetryNetwork := func(t *testing.T, ctx context.Context) *Network {
			upCfg := func(id string) *common.UpstreamConfig {
				return &common.UpstreamConfig{
					Type:     common.UpstreamTypeEvm,
					Id:       id,
					Endpoint: "http://" + id + ".localhost",
					Evm:      &common.EvmUpstreamConfig{ChainId: 123},
					Failsafe: []*common.FailsafeConfig{{
						Retry: &common.RetryPolicyConfig{
							MaxAttempts: 3,
							Delay:       common.Duration(10 * time.Millisecond),
						},
					}},
				}
			}
			return setupSendRawTxNetwork(t, ctx, []*common.UpstreamConfig{upCfg("rpc1"), upCfg("rpc2")}, &common.NetworkConfig{
				Architecture: common.ArchitectureEvm,
				Evm:          &common.EvmNetworkConfig{ChainId: 123},
				Failsafe: []*common.FailsafeConfig{{
					Retry: &common.RetryPolicyConfig{
						MaxAttempts: 6,
						Delay:       common.Duration(10 * time.Millisecond),
					},
				}},
			})
		}

		for _, tc := range []struct {
			name    string
			message string
		}{
			{name: "StandardMessage", message: "Client adjustable limit reached"},
			{name: "OverlappingLimitExceededWording", message: "simulation gas limit exceeded"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				limitReply := map[string]interface{}{
					"jsonrpc": "2.0",
					"id":      1,
					"error":   map[string]interface{}{"code": -38026, "message": tc.message},
				}

				// Fail over from whichever upstream the policy orders first (refusing
				// with -38026) to the second upstream without retrying the first in
				// either upstream-scope or network-scope retry loops.
				util.ResetGock()
				t.Cleanup(util.ResetGock)
				util.SetupMocksForEvmStatePoller()

				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				network := newScopedRetryNetwork(t, ctx)
				ups := network.upstreamsRegistry.GetNetworkUpstreams(ctx, network.networkId)
				require.Len(t, ups, 2)
				firstHost := ups[0].Id() + ".localhost"
				secondHost := ups[1].Id() + ".localhost"

				var firstCalls, secondCalls atomic.Int32
				gock.New("http://" + firstHost).Post("").Persist().
					Filter(func(r *http.Request) bool {
						if r.URL.Host != firstHost || !strings.Contains(util.SafeReadBody(r), `"eth_simulateV1"`) {
							return false
						}
						firstCalls.Add(1)
						return true
					}).
					Reply(200).JSON(limitReply)
				gock.New("http://" + secondHost).Post("").Persist().
					Filter(func(r *http.Request) bool {
						if r.URL.Host != secondHost || !strings.Contains(util.SafeReadBody(r), `"eth_simulateV1"`) {
							return false
						}
						secondCalls.Add(1)
						return true
					}).
					Reply(200).JSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": []map[string]interface{}{{"hash": "0xok"}}})

				resp, err := network.Forward(ctx, common.NewNormalizedRequest([]byte(simReq)))
				require.NoError(t, err)
				jrr, err := resp.JsonRpcResponse()
				require.NoError(t, err)
				assert.Contains(t, string(jrr.GetResultBytes()), `"0xok"`)
				assert.Equal(t, int32(1), firstCalls.Load(), "refusing upstream must not be retried at upstream or network scope")
				assert.Equal(t, int32(1), secondCalls.Load())

				// When every upstream returns -38026, each is asked once across both
				// retry scopes and -38026 is preserved as an execution exception
				// (not collapsed into -32005 capacity exceeded).
				util.ResetGock()
				util.SetupMocksForEvmStatePoller()
				var rpc1Calls, rpc2Calls atomic.Int32
				for _, pair := range []struct {
					host  string
					count *atomic.Int32
				}{{"rpc1.localhost", &rpc1Calls}, {"rpc2.localhost", &rpc2Calls}} {
					pair := pair
					gock.New("http://" + pair.host).Post("").Persist().
						Filter(func(r *http.Request) bool {
							if r.URL.Host != pair.host || !strings.Contains(util.SafeReadBody(r), `"eth_simulateV1"`) {
								return false
							}
							pair.count.Add(1)
							return true
						}).
						Reply(200).JSON(limitReply)
				}

				ctx2, cancel2 := context.WithCancel(context.Background())
				defer cancel2()
				network2 := newScopedRetryNetwork(t, ctx2)
				_, err = network2.Forward(ctx2, common.NewNormalizedRequest([]byte(simReq)))
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.message)
				assert.True(t, common.HasErrorCode(err, common.ErrCodeEndpointExecutionException), "must stay execution exception")
				assert.False(t, common.HasErrorCode(err, common.ErrCodeEndpointCapacityExceeded), "must not collapse into capacity exceeded")
				var jre *common.ErrJsonRpcExceptionInternal
				require.ErrorAs(t, err, &jre)
				assert.Equal(t, common.JsonRpcErrorNumber(-38026), jre.NormalizedCode(), "preserve -38026 wire code")
				assert.Equal(t, int32(1), rpc1Calls.Load(), "rpc1 asked once across upstream and network retry scopes")
				assert.Equal(t, int32(1), rpc2Calls.Load(), "rpc2 asked once across upstream and network retry scopes")
			})
		}
	})

	t.Run("NearHeadMissFallsBackToLowerCapBlockHolder", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		calls := map[string]*atomic.Int32{"sim1": {}, "sim2": {}, "sim3": {}}
		for id, body := range map[string]string{
			"sim1": `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"header not found"}}`,
			"sim2": `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"header not found"}}`,
			"sim3": `{"jsonrpc":"2.0","id":1,"result":[{"hash":"0xsim3"}]}`,
		} {
			id, body := id, body
			gockWhole("http://"+id+".localhost", func(req *gock.Request) {
				req.Post("").
					Persist().
					Filter(func(r *http.Request) bool {
						reqBody := util.SafeReadBody(r)
						if r.URL.Host != id+".localhost" || !strings.Contains(reqBody, `"eth_simulateV1"`) || !strings.Contains(reqBody, `"0x65"`) {
							return false
						}
						calls[id].Add(1)
						return true
					}).
					Reply(200).
					Map(func(res *http.Response) *http.Response {
						res.Header.Set("Content-Type", "application/json")
						res.Body = io.NopCloser(strings.NewReader(body))
						res.ContentLength = int64(len(body))
						return res
					})
			})
		}

		// Two 600M upstreams (sim1, sim2) lack pinned near-head block 0x65 while
		// sim3 (50M cap) holds it. On a held block, the first miss (sim1) retries
		// via headFirst (sim2), and the second miss (sim2) enters bandNext.
		// Because bandNext keeps skipShort eth_call-only, sim3 is not excluded
		// and answers the 30M call despite the 100M header override hint.
		net, ups := setupServedTipNetwork(t, ctx, []servedTipFixture{
			{id: "sim1", chainID: 123, latestBlock: 100},
			{id: "sim2", chainID: 123, latestBlock: 100},
			{id: "sim3", chainID: 123, latestBlock: 100},
			{id: "sim4", chainID: 123, latestBlock: 100, ignoreMethods: []string{"eth_simulateV1"}},
			{id: "sim5", chainID: 123, latestBlock: 100, ignoreMethods: []string{"eth_simulateV1"}},
		})
		ups[0].Config().Evm.CallGasCap = 600_000_000
		ups[1].Config().Evm.CallGasCap = 600_000_000
		ups[2].Config().Evm.CallGasCap = 50_000_000
		for _, u := range ups {
			voteHead(t, net, u, 100)
		}
		for _, i := range []int{2, 3, 4} {
			voteHead(t, net, ups[i], 0x65)
		}

		// blockOverrides.gasLimit = 100M (0x5f5e100), calls[0].gas = 30M (0x1c9c380), block = 0x65.
		simReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_simulateV1","params":[{"blockStateCalls":[{"blockOverrides":{"gasLimit":"0x5f5e100"},"calls":[{"to":"0x0000000000000000000000000000000000000001","gas":"0x1c9c380"}]}]},"0x65"]}`))
		simReq.SetNetwork(net)
		require.True(t, net.EvmPinned("", 0x65), "0x65 is pinned on the network")

		resp, err := net.Forward(ctx, simReq)
		require.NoError(t, err, "held-block bandNext sweep must fall back to 50M block holder after both 600M upstreams miss")
		jrr, err := resp.JsonRpcResponse(ctx)
		require.NoError(t, err)
		assert.Contains(t, string(jrr.GetResultBytes()), `"0xsim3"`)
		assert.Equal(t, int32(1), calls["sim1"].Load(), "first 600M upstream tried first")
		assert.Equal(t, int32(1), calls["sim2"].Load(), "second 600M upstream tried via headFirst")
		assert.Equal(t, int32(1), calls["sim3"].Load(), "50M holder reached by bandNext recovery sweep")
	})

	t.Run("WaitingHedgesDoNotSkipIntermediateCapUpstreamOnFailover", func(t *testing.T) {
		util.ResetGock()
		t.Cleanup(util.ResetGock)
		util.SetupMocksForEvmStatePoller()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		upstreamTo := func(id string) *common.UpstreamConfig {
			return &common.UpstreamConfig{
				Type:     common.UpstreamTypeEvm,
				Id:       id,
				Endpoint: "http://" + id + ".localhost",
				Evm:      &common.EvmUpstreamConfig{ChainId: 123},
			}
		}
		network := setupSendRawTxNetwork(t, ctx, []*common.UpstreamConfig{
			upstreamTo("rpc1"),
			upstreamTo("rpc2"),
			upstreamTo("rpc3"),
		}, &common.NetworkConfig{
			Architecture: common.ArchitectureEvm,
			Evm: &common.EvmNetworkConfig{
				ChainId:          123,
				CallGasCapQuorum: 1,
			},
			Failsafe: []*common.FailsafeConfig{{
				Retry: &common.RetryPolicyConfig{MaxAttempts: 4, Delay: common.Duration(10 * time.Millisecond)},
				Hedge: &common.HedgePolicyConfig{Delay: common.NewStaticDuration(25 * time.Millisecond), MaxCount: 2},
			}},
		})

		// Assign caps in registered order: low (50M) first, mid (600M) second,
		// high (1B) last. gasShortLast orders them [high, mid, low]. Two hedges
		// fire while high stalls for 90ms and then fails with 503; waiting
		// hedges must not advance UpstreamIdx past mid so failover lands on
		// mid (600M) and never hits low (50M).
		ups := network.upstreamsRegistry.GetNetworkUpstreams(ctx, network.networkId)
		require.Len(t, ups, 3)
		ups[0].Config().Evm.CallGasCap = 50_000_000
		ups[1].Config().Evm.CallGasCap = 600_000_000
		ups[2].Config().Evm.CallGasCap = 1_000_000_000
		low, mid, high := ups[0].Id(), ups[1].Id(), ups[2].Id()

		calls := map[string]*atomic.Int32{low: {}, mid: {}, high: {}}
		for _, id := range []string{low, mid, high} {
			id := id
			host := id + ".localhost"
			reply := gock.New("http://" + host).Post("").Persist().
				Filter(func(r *http.Request) bool {
					if r.URL.Host != host || !strings.Contains(util.SafeReadBody(r), `"eth_simulateV1"`) {
						return false
					}
					calls[id].Add(1)
					return true
				})
			if id == high {
				reply.Reply(503).Delay(90 * time.Millisecond).JSON(map[string]interface{}{
					"jsonrpc": "2.0", "id": 1,
					"error": map[string]interface{}{"code": -32000, "message": "temporary upstream overload"},
				})
			} else {
				reply.Reply(200).JSON(map[string]interface{}{
					"jsonrpc": "2.0", "id": 1,
					"result": []map[string]interface{}{{"hash": "0x" + id}},
				})
			}
		}

		// blockOverrides.gasLimit = 1B (0x3b9aca00), calls[0].gas = 500M (0x1dcd6500).
		reqBody := `{"jsonrpc":"2.0","id":1,"method":"eth_simulateV1","params":[{"blockStateCalls":[{"blockOverrides":{"gasLimit":"0x3b9aca00"},"calls":[{"to":"0x0000000000000000000000000000000000000001","gas":"0x1dcd6500"}]}]},"latest"]}`
		resp, err := network.Forward(ctx, common.NewNormalizedRequest([]byte(reqBody)))
		require.NoError(t, err)
		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Contains(t, string(jrr.GetResultBytes()), `"0x`+mid+`"`, "failover must land on 600M upstream, not skip to 50M")
		assert.Equal(t, int32(1), calls[high].Load(), "1B upstream tried first")
		assert.Equal(t, int32(1), calls[mid].Load(), "600M upstream reached after 1B failed despite 2 waiting hedges")
		assert.Equal(t, int32(0), calls[low].Load(), "50M upstream must never be touched while 600M succeeds")
	})
}
