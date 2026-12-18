package erpc

import (
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/telemetry"
	"github.com/erpc/erpc/util"
	"github.com/h2non/gock"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The methods eRPC answers itself, over HTTP, against one upstream that
// answers each of them with its own (different) value: on by default with no
// upstream call, routed to the upstream once a network turns them off, and
// routed when a request skips the cache read.
func TestHttpServer_LocalAnswers(t *testing.T) {
	upstreamAnswers := map[string]string{
		"eth_chainId":        `"0x7b"`,
		"net_version":        `"7777"`,
		"net_listening":      `false`,
		"net_peerCount":      `"0x40"`,
		"web3_clientVersion": `"Geth/v1.14.0"`,
		"eth_syncing":        `{"startingBlock":"0x0","currentBlock":"0x1","highestBlock":"0x2"}`,
	}
	localAnswers := map[string]any{
		"eth_chainId":   "0x7b",
		"net_version":   "123",
		"net_listening": true,
		"net_peerCount": "0x1",
		"eth_syncing":   false,
	}
	require.ElementsMatch(t, common.LocalAnswerMethods(), keys(upstreamAnswers), "every local answer is covered")

	var mu sync.Mutex
	calls := map[string]int{}
	callsOf := func(method string) int {
		mu.Lock()
		defer mu.Unlock()
		return calls[method]
	}
	mockUpstream := func() {
		util.ResetGock()
		for method, result := range upstreamAnswers {
			gock.New("http://rpc1.localhost").Post("").Persist().
				Filter(func(r *http.Request) bool {
					// gock filters see every outgoing request, the test client's too.
					if r.URL.Host != "rpc1.localhost" || !strings.Contains(util.SafeReadBody(r), `"`+method+`"`) {
						return false
					}
					mu.Lock()
					calls[method]++
					mu.Unlock()
					return true
				}).
				Reply(200).
				JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":` + result + `}`))
		}
		gock.New("http://rpc1.localhost").Post("").Persist().
			Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), "eth_getBlockByNumber") }).
			Reply(200).
			JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":{"number":"0x100","timestamp":"0x6702a8f0"}}`))
	}
	config := func(off map[string]bool) *common.Config {
		return &common.Config{
			Server: &common.ServerConfig{MaxTimeout: common.Duration(5 * time.Second).Ptr()},
			Projects: []*common.ProjectConfig{{
				Id: "test_project",
				Networks: []*common.NetworkConfig{{
					Architecture: common.ArchitectureEvm,
					Evm:          &common.EvmNetworkConfig{ChainId: 123, LocalAnswers: off},
				}},
				Upstreams: []*common.UpstreamConfig{{
					Id:       "rpc1",
					Type:     common.UpstreamTypeEvm,
					Endpoint: "http://rpc1.localhost",
					Evm: &common.EvmUpstreamConfig{
						ChainId:             123,
						StatePollerInterval: common.Duration(time.Hour),
						SkipSyncingCheck:    util.BoolPtr(true),
					},
				}},
			}},
		}
	}
	call := func(t *testing.T, send func(string, map[string]string, map[string]string) (int, map[string]string, string), method string, headers map[string]string) (result any, upstreamCalls int) {
		t.Helper()
		before := callsOf(method)
		status, _, body := send(`{"jsonrpc":"2.0","id":7,"method":"`+method+`","params":[]}`, headers, nil)
		require.Equal(t, http.StatusOK, status, "%s: %s", method, body)
		var parsed map[string]any
		require.NoError(t, sonic.UnmarshalString(body, &parsed), "%s: %s", method, body)
		require.Nil(t, parsed["error"], "%s: %s", method, body)
		return parsed["result"], callsOf(method) - before
	}
	upstreamValue := func(t *testing.T, method string) any {
		var v any
		require.NoError(t, sonic.UnmarshalString(upstreamAnswers[method], &v))
		return v
	}
	// answeredBy counts the successful requests for method that the metrics
	// name source answered, as both the vendor and the upstream.
	answeredBy := func(source, method string) float64 {
		return metricSum(telemetry.MetricNetworkSuccessfulRequests, map[string]string{
			"project": "test_project", "vendor": source, "upstream": source, "category": method,
		})
	}
	// answers is the sample count and sum of erpc_network_answer_duration_seconds
	// for method, which times the upstream try that answered.
	answers := func(method string) (uint64, float64) {
		return histogramTotals(telemetry.MetricNetworkAnswerDuration, map[string]string{"project": "test_project", "category": method})
	}
	answerCount := func(method string) uint64 {
		n, _ := answers(method)
		return n
	}

	t.Run("on by default: eRPC answers, no upstream call", func(t *testing.T) {
		mockUpstream()
		t.Cleanup(util.ResetGock)
		send, _, _, shutdown, _ := createServerTestFixtures(config(nil), t)
		defer shutdown()

		for method := range upstreamAnswers {
			before := answeredBy(common.SourceLocal, method)
			tries := answerCount(method)
			got, n := call(t, send, method, nil)
			assert.Zero(t, n, "%s must not reach the upstream", method)
			assert.Equal(t, 1.0, answeredBy(common.SourceLocal, method)-before, "%s is counted as a <local> answer", method)
			assert.Equal(t, tries, answerCount(method), "%s: a local answer sent no try, so it has no answer duration", method)
			if method == "web3_clientVersion" {
				assert.True(t, strings.HasPrefix(got.(string), "erpc/"), "%s = %v", method, got)
				continue
			}
			assert.Equal(t, localAnswers[method], got, method)
		}

		tries := answerCount("net_peerCount")
		got, n := call(t, send, "net_peerCount", map[string]string{"X-ERPC-Skip-Cache-Read": "true"})
		assert.Equal(t, 1, n, "skip-cache-read asks the upstream")
		assert.Equal(t, upstreamValue(t, "net_peerCount"), got)
		assert.Equal(t, tries+1, answerCount("net_peerCount"), "the upstream's answer times its try")
	})

	t.Run("off per method: routed to the upstream", func(t *testing.T) {
		mockUpstream()
		t.Cleanup(util.ResetGock)
		off := map[string]bool{}
		for method := range upstreamAnswers {
			off[method] = false
		}
		send, _, _, shutdown, _ := createServerTestFixtures(config(off), t)
		defer shutdown()

		for method := range upstreamAnswers {
			tries := answerCount(method)
			got, n := call(t, send, method, nil)
			assert.Equal(t, 1, n, "%s must reach the upstream", method)
			assert.Equal(t, upstreamValue(t, method), got, method)
			assert.Equal(t, tries+1, answerCount(method), "%s: the upstream's answer times its try", method)
		}
	})

	t.Run("the answer duration times only the try that answered", func(t *testing.T) {
		// The first try fails slowly, the retry answers at once, and the
		// answer is then served from the cache.
		const slow = 300 * time.Millisecond
		mockUpstream()
		defer util.ResetGock()
		isBalance := func(r *http.Request) bool {
			if r.URL.Host != "rpc1.localhost" || !strings.Contains(util.SafeReadBody(r), `"eth_getBalance"`) {
				return false
			}
			mu.Lock()
			calls["eth_getBalance"]++
			mu.Unlock()
			return true
		}
		gock.New("http://rpc1.localhost").Post("").Times(1).Filter(isBalance).
			Reply(500).Delay(slow).
			JSON([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"internal error"}}`))
		gock.New("http://rpc1.localhost").Post("").Persist().Filter(isBalance).
			Reply(200).
			JSON([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x10"}`))

		cfg := config(nil)
		cfg.Projects[0].Networks[0].Failsafe = []*common.FailsafeConfig{{
			MatchMethod: "*",
			Retry:       &common.RetryPolicyConfig{MaxAttempts: 2},
		}}
		cfg.Database = &common.DatabaseConfig{EvmJsonRpcCache: &common.CacheConfig{
			Connectors: []*common.ConnectorConfig{{
				Id: "memory", Driver: common.DriverMemory,
				Memory: &common.MemoryConnectorConfig{MaxItems: 1000, MaxTotalSize: "10MB"},
			}},
			Policies: []*common.CachePolicyConfig{
				{Network: "*", Method: "eth_getBalance", Finality: common.DataFinalityStateFinalized, Connector: "memory", TTL: common.FixedDuration(time.Minute)},
				{Network: "*", Method: "eth_getBalance", Finality: common.DataFinalityStateUnknown, Connector: "memory", TTL: common.FixedDuration(time.Minute)},
			},
		}}
		send, _, _, shutdown, _ := createServerTestFixtures(cfg, t)
		defer shutdown()

		balance := `{"jsonrpc":"2.0","id":7,"method":"eth_getBalance","params":["0x0000000000000000000000000000000000000001","0x1"]}`
		get := func() int {
			t.Helper()
			before := callsOf("eth_getBalance")
			status, _, body := send(balance, nil, nil)
			require.Equal(t, http.StatusOK, status, body)
			require.NotContains(t, body, `"error"`, body)
			require.Contains(t, body, `"0x10"`, body)
			return callsOf("eth_getBalance") - before
		}

		network := map[string]string{"project": "test_project", "upstream": "rpc1", "category": "eth_getBalance"}
		netCount, netSum := histogramTotals(telemetry.MetricNetworkRequestDuration, network)
		ansCount, ansSum := answers("eth_getBalance")
		require.Equal(t, 2, get(), "the failed try and the retry both reach the upstream")
		netCount2, netSum2 := histogramTotals(telemetry.MetricNetworkRequestDuration, network)
		ansCount2, ansSum2 := answers("eth_getBalance")
		assert.Equal(t, netCount+1, netCount2)
		assert.Equal(t, ansCount+1, ansCount2, "one answer, one observation")
		assert.GreaterOrEqual(t, netSum2-netSum, slow.Seconds(), "the request duration holds the failed try")
		assert.Less(t, ansSum2-ansSum, slow.Seconds(), "the answer duration excludes the failed try")

		// The cache write is asynchronous: repeat until an answer comes from it.
		require.Eventually(t, func() bool {
			before := answerCount("eth_getBalance")
			if get() != 0 {
				return false
			}
			assert.Equal(t, before, answerCount("eth_getBalance"), "a cache answer sent no try, so it has no answer duration")
			return true
		}, 5*time.Second, 50*time.Millisecond, "a later request is served from the cache")
	})

	t.Run("a network staticResponse wins over the local answer", func(t *testing.T) {
		mockUpstream()
		defer util.ResetGock()
		cfg := config(nil)
		cfg.Projects[0].Networks[0].StaticResponses = []*common.StaticResponseConfig{
			{Method: "web3_clientVersion", Response: &common.StaticResponseBodyConfig{Result: "my-chain/v1"}},
		}
		send, _, _, shutdown, _ := createServerTestFixtures(cfg, t)
		defer shutdown()

		before := answeredBy(common.SourceStatic, "web3_clientVersion")
		got, n := call(t, send, "web3_clientVersion", nil)
		assert.Zero(t, n)
		assert.Equal(t, "my-chain/v1", got)
		assert.Equal(t, 1.0, answeredBy(common.SourceStatic, "web3_clientVersion")-before, "a static response is counted as <static>")

		got, n = call(t, send, "net_version", nil)
		assert.Zero(t, n)
		assert.Equal(t, localAnswers["net_version"], got, "methods without a static response keep the local answer")
	})

	t.Run("a method without a local answer is refused in config", func(t *testing.T) {
		cfg := config(map[string]bool{"eth_getBalance": false})
		require.NoError(t, cfg.SetDefaults(nil))
		err := cfg.Validate()
		require.ErrorContains(t, err, "localAnswers.eth_getBalance")
	})
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// histogramTotals sums the sample count and sum of c's series whose labels
// include match.
func histogramTotals(c prometheus.Collector, match map[string]string) (uint64, float64) {
	ch := make(chan prometheus.Metric, 256)
	go func() {
		c.Collect(ch)
		close(ch)
	}()
	var count uint64
	var sum float64
	for m := range ch {
		var pb dto.Metric
		if m.Write(&pb) != nil {
			continue
		}
		have := make(map[string]string, len(pb.GetLabel()))
		for _, l := range pb.GetLabel() {
			have[l.GetName()] = l.GetValue()
		}
		ok := true
		for k, v := range match {
			ok = ok && have[k] == v
		}
		if ok {
			count += pb.GetHistogram().GetSampleCount()
			sum += pb.GetHistogram().GetSampleSum()
		}
	}
	return count, sum
}
