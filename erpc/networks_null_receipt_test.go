package erpc

import (
	"context"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/util"
	"github.com/h2non/gock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	nullReceiptTxHash   = "0xe39263b2b8ccf8f18f344e860bb8eb62c68f6ee0de8c877131bc469e31af837e"
	nullReceiptMinedTx  = `{"hash":"` + nullReceiptTxHash + `","blockNumber":"0x10","blockHash":"0xabc"}`
	nullReceiptFallback = `{"transactionHash":"` + nullReceiptTxHash + `","blockNumber":"0x10","status":"0x1","logs":[]}`
)

var (
	nullReceiptPrimaries = []string{"rpc1.localhost", "rpc2.localhost"}
	nullReceiptFallbacks = []string{"rpc3.localhost", "rpc4.localhost"}
)

// nullReceiptFixture is the failover fixture with evm.probeNullReceipts set
// and the fallbacks reachable only through the escape, as in production.
func nullReceiptFixture(t *testing.T, ctx context.Context, failover, probe bool, failsafe []*common.FailsafeConfig, mocks func()) *Network {
	t.Helper()
	network, _, _ := setupFailoverFixture(t, ctx, failoverFixtureOpts{
		primaryLatest:  "0x3e8",
		fallbackLatest: "0x3e8",
		enableFailover: failover,
		failsafe:       failsafe,
		mocks:          mocks,
		network: func(cfg *common.NetworkConfig) {
			cfg.Evm.ProbeNullReceipts = util.BoolPtr(probe)
		},
		configure: func(cfgs []*common.UpstreamConfig) {
			for _, c := range cfgs {
				if c.HasTag(common.TagTierFallback) {
					c.Routing = &common.UpstreamRoutingConfig{Probe: common.ProbeModeOff}
				}
			}
		},
	})
	return network
}

// forwardNullReceiptLookup asks the network for the receipt and returns the
// JSON-RPC result. A null receipt is an answer, never an error.
func forwardNullReceiptLookup(t *testing.T, ctx context.Context, network *Network) string {
	t.Helper()
	req := common.NewNormalizedRequest([]byte(
		`{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionReceipt","params":["` + nullReceiptTxHash + `"]}`))
	req.SetNetwork(network)
	resp, err := network.Forward(ctx, req)
	require.NoError(t, err, "a null receipt is an answer, never an error")
	require.NotNil(t, resp)
	defer resp.Release()
	jrr, err := resp.JsonRpcResponse()
	require.NoError(t, err)
	return jrr.GetResultString()
}

func sumCalls(calls func(host, method string) int64, hosts []string, method string) (n int64) {
	for _, h := range hosts {
		n += calls(h, method)
	}
	return n
}

// The primaries return a null receipt; whether the request reaches the
// fallbacks depends on what the network says about the transaction itself.
func TestNetwork_NullReceiptOfMinedTx(t *testing.T) {
	const pendingTx = `{"hash":"` + nullReceiptTxHash + `","blockNumber":null,"blockHash":null}`
	const otherTx = `{"hash":"0x0000000000000000000000000000000000000000000000000000000000000001","blockNumber":"0x10"}`

	cases := []struct {
		name            string
		failover        bool
		probe           bool   // evm.probeNullReceipts
		primaryTx       string // the primaries' eth_getTransactionByHash result
		fallbackReceipt string // the fallbacks' receipt; the real one when empty
		wantReceipt     bool   // the client gets the fallback's receipt
		fallbacksAsked  int64  // receipt requests to the fallback tier
		lookupCalls     int64  // eth_getTransactionByHash calls to the primaries
	}{
		// The first primary to answer the lookup knows the transaction: one call.
		{name: "MinedEscalates", failover: true, probe: true, primaryTx: nullReceiptMinedTx, wantReceipt: true, fallbacksAsked: 1, lookupCalls: 1},
		{name: "PendingKeepsNull", failover: true, probe: true, primaryTx: pendingTx, lookupCalls: 1},
		// No primary knows it: the one lookup asks each of them, as any
		// eth_getTransactionByHash does.
		{name: "UnknownKeepsNull", failover: true, probe: true, primaryTx: "null", lookupCalls: 2},
		// Another transaction's object is no answer, so each primary's null
		// receipt asks again.
		{name: "AnotherTxKeepsNull", failover: true, probe: true, primaryTx: otherTx, lookupCalls: 2},
		// Mined, but the fallbacks have no receipt either: the null is served.
		{name: "MinedNowhereKeepsNull", failover: true, probe: true, primaryTx: nullReceiptMinedTx, fallbackReceipt: "null", fallbacksAsked: 2, lookupCalls: 1},
		{name: "NoFailoverNoLookup", failover: false, probe: true, primaryTx: nullReceiptMinedTx, fallbackReceipt: "null", fallbacksAsked: -1},
		{name: "ProbeOffKeepsNull", failover: true, probe: false, primaryTx: nullReceiptMinedTx},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer util.ResetGock()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			calls := countCalls("eth_getTransactionReceipt", "eth_getTransactionByHash")
			defer gock.Observe(nil)
			network := nullReceiptFixture(t, ctx, tc.failover, tc.probe, nil, func() {
				for _, h := range nullReceiptPrimaries {
					mockCountedMethod(h, "eth_getTransactionReceipt", "null")
					mockCountedMethod(h, "eth_getTransactionByHash", tc.primaryTx)
				}
				fallback := tc.fallbackReceipt
				if fallback == "" {
					fallback = nullReceiptFallback
				}
				for _, h := range nullReceiptFallbacks {
					mockCountedMethod(h, "eth_getTransactionReceipt", fallback)
					mockCountedMethod(h, "eth_getTransactionByHash", "null")
				}
			})

			result := forwardNullReceiptLookup(t, ctx, network)
			if tc.wantReceipt {
				assert.Contains(t, result, `"status":"0x1"`, "the fallback's receipt")
			} else {
				assert.Equal(t, "null", result)
			}
			if tc.fallbacksAsked >= 0 { // without failover the fallbacks are ordinary upstreams
				assert.EqualValues(t, tc.fallbacksAsked, sumCalls(calls, nullReceiptFallbacks, "eth_getTransactionReceipt"), "receipt requests to the fallback tier")
			}
			assert.EqualValues(t, tc.lookupCalls, sumCalls(calls, nullReceiptPrimaries, "eth_getTransactionByHash"), "eth_getTransactionByHash calls to the primaries")
			assert.EqualValues(t, 0, sumCalls(calls, nullReceiptFallbacks, "eth_getTransactionByHash"), "the fallback tier is not asked for the transaction")
		})
	}
}

// The primaries differ: one no longer knows the transaction at all (its
// transaction index is pruned), the other has it mined but lacks the receipt.
// Whichever answers first, the fallback tier holds the receipt and is asked.
func TestNetwork_NullReceiptMixedPrimaries(t *testing.T) {
	for _, tc := range []struct{ name, prunedHost, minedHost string }{
		{name: "TxUnknownOnFirstPrimary", prunedHost: "rpc1.localhost", minedHost: "rpc2.localhost"},
		{name: "TxUnknownOnSecondPrimary", prunedHost: "rpc2.localhost", minedHost: "rpc1.localhost"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer util.ResetGock()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			calls := countCalls("eth_getTransactionReceipt", "eth_getTransactionByHash")
			defer gock.Observe(nil)
			network := nullReceiptFixture(t, ctx, true, true, nil, func() {
				mockCountedMethod(tc.prunedHost, "eth_getTransactionReceipt", "null")
				mockCountedMethod(tc.prunedHost, "eth_getTransactionByHash", "null")
				mockCountedMethod(tc.minedHost, "eth_getTransactionReceipt", "null")
				mockCountedMethod(tc.minedHost, "eth_getTransactionByHash", nullReceiptMinedTx)
				for _, h := range nullReceiptFallbacks {
					mockCountedMethod(h, "eth_getTransactionReceipt", nullReceiptFallback)
					mockCountedMethod(h, "eth_getTransactionByHash", "null")
				}
			})

			assert.Contains(t, forwardNullReceiptLookup(t, ctx, network), `"status":"0x1"`, "the fallback's receipt")
			assert.EqualValues(t, 1, sumCalls(calls, nullReceiptFallbacks, "eth_getTransactionReceipt"), "one fallback asked")
			assert.EqualValues(t, 1, calls(tc.minedHost, "eth_getTransactionByHash"), "one lookup for the request")
			assert.LessOrEqual(t, calls(tc.prunedHost, "eth_getTransactionByHash"), int64(1), "one lookup for the request")
			assert.EqualValues(t, 0, sumCalls(calls, nullReceiptFallbacks, "eth_getTransactionByHash"), "the fallback tier is not asked for the transaction")
		})
	}
}

// The lookup is an ordinary eth_getTransactionByHash: when every primary
// fails it, it takes the fallback escape that request always had, and a
// fallback's answer decides.
func TestNetwork_NullReceiptLookupFailsOnPrimaries(t *testing.T) {
	defer util.ResetGock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	calls := countCalls("eth_getTransactionReceipt", "eth_getTransactionByHash")
	defer gock.Observe(nil)
	network := nullReceiptFixture(t, ctx, true, true, nil, func() {
		for _, h := range nullReceiptPrimaries {
			mockCountedMethod(h, "eth_getTransactionReceipt", "null")
			mockCountedReply(h, "eth_getTransactionByHash", 0, 503, `{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"service unavailable"}}`)
		}
		for _, h := range nullReceiptFallbacks {
			mockCountedMethod(h, "eth_getTransactionReceipt", nullReceiptFallback)
			mockCountedMethod(h, "eth_getTransactionByHash", nullReceiptMinedTx)
		}
	})

	assert.Contains(t, forwardNullReceiptLookup(t, ctx, network), `"status":"0x1"`, "the fallback's receipt")
	assert.EqualValues(t, 1, sumCalls(calls, nullReceiptFallbacks, "eth_getTransactionByHash"), "one fallback answers the lookup")
	assert.EqualValues(t, 1, sumCalls(calls, nullReceiptFallbacks, "eth_getTransactionReceipt"), "one fallback asked for the receipt")
}

// A hedge leg that meets a null receipt while the lookup is out waits for
// that lookup: the request sends one, however many legs it runs.
func TestNetwork_NullReceiptHedgedLegsShareOneLookup(t *testing.T) {
	defer util.ResetGock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	calls := countCalls("eth_getTransactionReceipt", "eth_getTransactionByHash")
	defer gock.Observe(nil)
	// The hedge applies to receipts only, so every eth_getTransactionByHash
	// call counted below is a lookup, not a hedge of one.
	hedge := []*common.FailsafeConfig{{
		MatchMethod: "eth_getTransactionReceipt",
		Hedge:       &common.HedgePolicyConfig{Delay: common.NewStaticDuration(20 * time.Millisecond), MaxCount: 1},
	}}
	network := nullReceiptFixture(t, ctx, true, true, hedge, func() {
		for _, h := range nullReceiptPrimaries {
			mockCountedMethod(h, "eth_getTransactionReceipt", "null")
			mockCountedReply(h, "eth_getTransactionByHash", 150*time.Millisecond, 200, `{"jsonrpc":"2.0","id":1,"result":`+nullReceiptMinedTx+`}`)
		}
		for _, h := range nullReceiptFallbacks {
			mockCountedMethod(h, "eth_getTransactionReceipt", nullReceiptFallback)
			mockCountedMethod(h, "eth_getTransactionByHash", "null")
		}
	})

	assert.Contains(t, forwardNullReceiptLookup(t, ctx, network), `"status":"0x1"`, "the fallback's receipt")
	assert.EqualValues(t, 2, sumCalls(calls, nullReceiptPrimaries, "eth_getTransactionReceipt"), "both legs met a null receipt")
	assert.EqualValues(t, 1, sumCalls(calls, nullReceiptPrimaries, "eth_getTransactionByHash"), "one lookup for the request")
}
