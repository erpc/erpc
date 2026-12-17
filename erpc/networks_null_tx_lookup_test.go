package erpc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/architecture/evm/integrity"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/test/chainsim"
	"github.com/erpc/erpc/util"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func init() {
	util.ConfigureTestLogger()
}

// A transaction lookup by hash that every vendor answers null is answered
// once each vendor said so: no hedge waits, no empty retry asks again, on a
// 0.4 s chain where no Head is ever quiet for a hedge delay. After the
// first null the vendors left are asked at once, so the null takes the
// first answer and the slowest one, not their sum. A vendor that holds the
// transaction answers it; one that failed transiently keeps the hedge, which
// finds it (spec §6.4 null tx lookup). This check is enabled by default with
// zero integrity config; explicitly opting out via
// integrity.checks.nullTxLookup.enabled=false restores the hedge and empty
// retry wait. Full HTTP server on a running simulated chain.
func TestNullTxLookup_AnsweredOnceEveryVendorSaysNull(t *testing.T) {
	const (
		bt         = 400 * time.Millisecond
		hedgeDelay = time.Second
		slow       = 200 * time.Millisecond
	)
	vendors := map[string]chainsim.Faults{"http-a": {}, "http-b": {}, "http-c": {}, "http-d": {}}
	unknown := "0x" + fmt.Sprintf("%064x", 0xdead)

	t.Run("with nullTxLookup explicitly disabled a null waits for the hedge and the empty retry", func(t *testing.T) {
		disabled := &common.IntegrityConfig{IntegritySettings: common.IntegritySettings{
			Checks: map[string]*common.IntegrityCheckConfig{integrity.NullTxLookup: {Enabled: util.BoolPtr(false)}},
		}}
		off := newNullNode(t, bt, hedgeDelay, disabled, vendors)
		before := off.calls("eth_getTransactionReceipt")
		res, took := off.lookup("eth_getTransactionReceipt", unknown)
		after := off.calls("eth_getTransactionReceipt")
		assert.Equal(t, "null", string(res))
		assert.GreaterOrEqual(t, took, hedgeDelay, "the hedge fired")
		for i := range off.vendors {
			assert.Greater(t, after[i]-before[i], int64(1), "vendor %s is asked again", off.vendors[i].ID)
		}
	})

	// nil integrity config enables nullTxLookup by default.
	node := newNullNode(t, bt, hedgeDelay, nil, vendors)
	vendor := func(id string) *chainsim.Vendor {
		return node.vendors[slices.IndexFunc(node.vendors, func(v *chainsim.Vendor) bool { return v.ID == id })]
	}
	oldTx := func() *chainsim.Block {
		for n := node.chain.Tip().Number - 10; ; n-- {
			if c := node.chain.CanonAt(n); c != nil && c.TxCount() > 0 {
				return c
			}
		}
	}
	// pruneBut prunes every vendor but holder, so only it holds an old
	// block's transaction.
	pruneBut := func(t *testing.T, holder *chainsim.Vendor) {
		for _, v := range node.vendors {
			if v != holder {
				v.Update(func(f *chainsim.Faults) { f.Pruned = 5 })
			}
		}
		t.Cleanup(func() {
			for _, v := range node.vendors {
				v.Update(func(f *chainsim.Faults) { f.Pruned, f.SlowTxReceipts, f.TxReceiptsDown = 0, 0, false })
			}
		})
	}

	for _, method := range []string{"eth_getTransactionReceipt", "eth_getTransactionByHash"} {
		t.Run(method+": a null from every vendor is the answer, asked at once after the first", func(t *testing.T) {
			for _, v := range node.vendors {
				v.Update(func(f *chainsim.Faults) { f.SlowTxReceipts = slow })
			}
			t.Cleanup(func() {
				for _, v := range node.vendors {
					v.Update(func(f *chainsim.Faults) { f.SlowTxReceipts = 0 })
				}
			})
			before := node.calls(method)
			res, took := node.lookup(method, unknown)
			after := node.calls(method)
			assert.Equal(t, "null", string(res))
			// One after another the four took 4 × 200 ms; the first, then
			// the other three together, take 2 × 200 ms.
			assert.Less(t, took, 3*slow, "the vendors after the first are asked at once")
			for i := range node.vendors {
				assert.EqualValues(t, 1, after[i]-before[i], "vendor %s is asked once: no hedge, no empty retry", node.vendors[i].ID)
			}
		})

		t.Run(method+": the one vendor that holds the transaction answers it", func(t *testing.T) {
			b, holder := oldTx(), vendor("http-c")
			pruneBut(t, holder)
			holder.Update(func(f *chainsim.Faults) { f.SlowTxReceipts = slow })
			res, took := node.lookup(method, b.TxHash(0).Hex())
			assert.Contains(t, string(res), b.TxHash(0).Hex(), "result: %s", res)
			assert.Less(t, took, hedgeDelay, "found in the first sweep")
		})

		t.Run(method+": a vendor that failed transiently keeps the hedge, which finds it", func(t *testing.T) {
			b, holder := oldTx(), vendor("http-c")
			pruneBut(t, holder)
			holder.Update(func(f *chainsim.Faults) { f.TxReceiptsDown = true })
			heal := time.AfterFunc(hedgeDelay/2, func() {
				holder.Update(func(f *chainsim.Faults) { f.TxReceiptsDown = false })
			})
			defer heal.Stop()
			before := holder.MethodCalls(method)
			res, took := node.lookup(method, b.TxHash(0).Hex())
			assert.Contains(t, string(res), b.TxHash(0).Hex(), "result: %s", res)
			assert.GreaterOrEqual(t, took, hedgeDelay, "the hedge found it")
			assert.GreaterOrEqual(t, holder.MethodCalls(method)-before, int64(2), "the hedge asked http-c again")
		})
	}
}

// nullNode is one eRPC instance on a running simulated chain whose HTTP
// vendors have the given faults, the given integrity, a hedge of delay and
// the default empty retry on transaction lookups, and retry-empty on for
// every request.
type nullNode struct {
	t       *testing.T
	chain   *chainsim.Chain
	vendors []*chainsim.Vendor
	addr    string
}

func newNullNode(t *testing.T, bt, hedgeDelay time.Duration, integ *common.IntegrityConfig, faults map[string]chainsim.Faults) *nullNode {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: bt, Seed: 13, History: 20})
	t.Cleanup(chain.Close)
	n := &nullNode{t: t, chain: chain}
	var ups []*common.UpstreamConfig
	for _, id := range slices.Sorted(maps.Keys(faults)) {
		v, err := chain.AddVendor(id, "vendor-"+id, false)
		require.NoError(t, err)
		v.SetFaults(faults[id])
		n.vendors = append(n.vendors, v)
		ups = append(ups, sourceUpstream(v.ID, v.URL(), common.SubscriptionSourceAlways))
	}
	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.DirectiveDefaults = &common.DirectiveDefaultsConfig{RetryEmpty: util.BoolPtr(true)}
		nw.Integrity = integ
		nw.Failsafe = []*common.FailsafeConfig{{
			MatchMethod: "eth_getTransactionReceipt|eth_getTransactionByHash",
			Hedge:       &common.HedgePolicyConfig{Delay: common.NewStaticDuration(hedgeDelay), MaxCount: 1},
			Retry:       &common.RetryPolicyConfig{MaxAttempts: 2, EmptyResultDelay: common.Duration(100 * time.Millisecond)},
		}}
	}, ups...)
	cfg.Server.WaitBeforeShutdown = common.Duration(0).Ptr()
	srv, addr, cancel := startTestERPCServer(t, cfg)
	n.addr = addr
	var nw *Network
	t.Cleanup(func() {
		_ = srv.Shutdown(&zerolog.Logger{})
		cancel()
		if nw != nil {
			nw.wait()
		}
	})
	require.Eventually(t, func() bool {
		got, err := srv.erpc.GetNetwork(context.Background(), "test_ws", "evm:123")
		if err != nil || got == nil {
			return false
		}
		nw = got
		return true
	}, 15*time.Second, 20*time.Millisecond, "network initializes")
	chain.Start()
	chain.WaitTicks(12)
	return n
}

// lookup asks method of tx over HTTP: its result and how long the answer
// took.
func (n *nullNode) lookup(method, tx string) (json.RawMessage, time.Duration) {
	began := time.Now()
	resp, err := http.Post(fmt.Sprintf("http://%s/test_ws/evm/123", n.addr), "application/json",
		bytes.NewReader([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":[%q]}`, method, tx))))
	require.NoError(n.t, err)
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(n.t, err)
	took := time.Since(began)
	require.Equal(n.t, http.StatusOK, resp.StatusCode, "body: %s", raw)
	var r struct {
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	require.NoError(n.t, json.Unmarshal(raw, &r), "body: %s", raw)
	require.Empty(n.t, r.Error, "body: %s", raw)
	return r.Result, took
}

// calls are the method calls each vendor got.
func (n *nullNode) calls(method string) []int64 {
	out := make([]int64, len(n.vendors))
	for i, v := range n.vendors {
		out[i] = v.MethodCalls(method)
	}
	return out
}

type stubEndpointUpstream struct {
	common.Upstream
	id  string
	cfg *common.UpstreamConfig
}

func (s *stubEndpointUpstream) Id() string                   { return s.id }
func (s *stubEndpointUpstream) Config() *common.UpstreamConfig { return s.cfg }

func TestCanonicalEndpointKey(t *testing.T) {
	t.Parallel()
	mk := func(id, endpoint string) common.Upstream {
		return &stubEndpointUpstream{id: id, cfg: &common.UpstreamConfig{Id: id, Endpoint: endpoint}}
	}

	assert.Equal(t,
		canonicalEndpointKey(mk("u-http", "https://rpc.example.com/SecretToken/")),
		canonicalEndpointKey(mk("u-ws", "wss://RPC.EXAMPLE.COM:443/SecretToken")),
		"https and wss with same host and path must collapse to one canonical key",
	)
	assert.Equal(t,
		canonicalEndpointKey(mk("u-http80", "http://node.example.com:80/v1")),
		canonicalEndpointKey(mk("u-ws80", "ws://node.example.com/v1/")),
	)
	assert.NotEqual(t,
		canonicalEndpointKey(mk("u1", "http://127.0.0.1:8545/")),
		canonicalEndpointKey(mk("u2", "http://127.0.0.1:8546/")),
		"distinct non-default ports must remain separate",
	)
	assert.NotEqual(t,
		canonicalEndpointKey(mk("u1", "https://rpc.example.com/TokenA")),
		canonicalEndpointKey(mk("u2", "https://rpc.example.com/tokena")),
		"path case must remain sensitive",
	)
	assert.NotEqual(t,
		canonicalEndpointKey(mk("u-grpc", "grpc://reader.local:50051")),
		canonicalEndpointKey(mk("u-http", "https://reader.local:50051")),
		"grpc must not collide with http/ws",
	)
	assert.NotEqual(t,
		canonicalEndpointKey(mk("u1", "")),
		canonicalEndpointKey(mk("u2", "")),
		"empty endpoints must fall back to distinct upstream IDs",
	)
	assert.NotEqual(t,
		canonicalEndpointKey(mk("u1", "https://keyA:s@rpc.example.com/v1")),
		canonicalEndpointKey(mk("u2", "https://keyB:s@rpc.example.com/v1")),
		"distinct HTTP basic auth credentials must not collide",
	)
	assert.NotEqual(t,
		canonicalEndpointKey(mk("u1", "https://rpc.example.com/a%2Fb")),
		canonicalEndpointKey(mk("u2", "https://rpc.example.com/a/b")),
		"escaped path segments must not collide with raw slashes",
	)
	assert.Equal(t,
		canonicalEndpointKey(mk("u-v6-http", "http://[::1]:80/rpc")),
		canonicalEndpointKey(mk("u-v6-ws", "ws://[::1]/rpc/")),
		"IPv6 HTTP/WS twins with default port must collapse cleanly",
	)
	assert.NotEqual(t,
		canonicalEndpointKey(mk("u-slash1", "/")),
		canonicalEndpointKey(mk("u-slash2", "/")),
		"hostless malformed endpoints must fall back to distinct upstream IDs",
	)
	assert.NotEqual(t,
		canonicalEndpointKey(mk("u-raw-rpc", "rpc://node.example.com/v1")),
		canonicalEndpointKey(mk("u-https", "https://node.example.com/v1")),
		"literal custom rpc:// scheme must not collide with normalized https://",
	)
	assert.NotEqual(t,
		canonicalEndpointKey(&stubEndpointUpstream{
			id: "u-hdr-a",
			cfg: &common.UpstreamConfig{
				Id:       "u-hdr-a",
				Endpoint: "https://gateway.example.com/rpc",
				JsonRpc:  &common.JsonRpcUpstreamConfig{Headers: map[string]string{"Authorization": "Bearer a"}},
			},
		}),
		canonicalEndpointKey(&stubEndpointUpstream{
			id: "u-hdr-b",
			cfg: &common.UpstreamConfig{
				Id:       "u-hdr-b",
				Endpoint: "https://gateway.example.com/rpc",
				JsonRpc:  &common.JsonRpcUpstreamConfig{Headers: map[string]string{"Authorization": "Bearer b"}},
			},
		}),
		"distinct JSON-RPC headers must not collide",
	)
	assert.NotEqual(t,
		canonicalEndpointKey(&stubEndpointUpstream{
			id: "u-full",
			cfg: &common.UpstreamConfig{
				Id:       "u-full",
				Endpoint: "https://node.example.com/v1",
				Evm:      &common.EvmUpstreamConfig{NodeType: common.EvmNodeTypeFull},
			},
		}),
		canonicalEndpointKey(&stubEndpointUpstream{
			id: "u-archive",
			cfg: &common.UpstreamConfig{
				Id:       "u-archive",
				Endpoint: "wss://node.example.com/v1",
				Evm:      &common.EvmUpstreamConfig{NodeType: common.EvmNodeTypeArchive},
			},
		}),
		"pruned full node and archive twin must not collapse",
	)
}

func TestNullTxLookup_IntegrityConfigValidation(t *testing.T) {
	t.Parallel()
	valid := &common.IntegrityConfig{
		IntegritySettings: common.IntegritySettings{
			Checks: map[string]*common.IntegrityCheckConfig{
				integrity.NullTxLookup: {Enabled: util.BoolPtr(true), Params: map[string]string{"quorum": "2"}},
			},
		},
	}
	assert.NoError(t, valid.Validate())

	for _, bad := range []map[string]string{
		{"quorum": "1"},
		{"quorum": "0"},
		{"quorum": "-2"},
		{"quorum": "two"},
		{"quorom": "2"},
	} {
		cfg := &common.IntegrityConfig{
			IntegritySettings: common.IntegritySettings{
				Checks: map[string]*common.IntegrityCheckConfig{
					integrity.NullTxLookup: {Enabled: util.BoolPtr(true), Params: bad},
				},
			},
		}
		assert.Error(t, cfg.Validate(), "params %v must be rejected loudly at config load", bad)
	}
}

func TestNullSweep_CanonicalEndpointDeduplication(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var sharedCalls, distinctCalls atomic.Int64
	sharedSrv, _ := startFakeEvmServerWithHeads(t, "0x500", "0x400", func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
		if method == "eth_getTransactionReceipt" {
			sharedCalls.Add(1)
			return nil, nil
		}
		return "0x0", nil
	})
	distinctSrv, _ := startFakeEvmServerWithHeads(t, "0x500", "0x400", func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
		if method == "eth_getTransactionReceipt" {
			distinctCalls.Add(1)
			return nil, nil
		}
		return "0x0", nil
	})

	// Two upstreams pointing to the same canonical backend (with trailing slash difference)
	// plus one distinct backend.
	upCfgs := []*common.UpstreamConfig{
		{
			Id: "a-primary", Type: common.UpstreamTypeEvm, Endpoint: sharedSrv.URL,
			Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
		},
		{
			Id: "b-twin", Type: common.UpstreamTypeEvm, Endpoint: sharedSrv.URL + "/",
			Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
		},
		{
			Id: "c-distinct", Type: common.UpstreamTypeEvm, Endpoint: distinctSrv.URL,
			Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
		},
	}
	failsafeCfg := []*common.FailsafeConfig{{
		MatchMethod: "eth_getTransactionReceipt",
		Retry:       &common.RetryPolicyConfig{MaxAttempts: 2, EmptyResultDelay: common.Duration(100 * time.Millisecond)},
		Hedge:       &common.HedgePolicyConfig{MaxCount: 1, Delay: common.NewStaticDuration(600 * time.Millisecond)},
	}}

	network := newEvmRoutingTestNetwork(t, ctx, upCfgs, failsafeCfg)
	start := time.Now()
	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionReceipt","params":["0x000000000000000000000000000000000000000000000000000000000000dead"]}`))
	req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})
	req.SetNetwork(network)
	resp, err := network.Forward(ctx, req)
	elapsed := time.Since(start)
	require.NoError(t, err)
	defer resp.Release()

	jrr, err := resp.JsonRpcResponse()
	require.NoError(t, err)
	assert.Equal(t, "null", jrr.GetResultString())
	assert.Equal(t, int64(1), sharedCalls.Load(), "duplicate canonical endpoint twin must not be queried twice")
	assert.Equal(t, int64(1), distinctCalls.Load(), "distinct backend must still be queried once")
	assert.Less(t, elapsed, 400*time.Millisecond, "settled deduplicated null must exit immediately without waiting for hedge timer")
}

func TestNullSweep_BoundedQuorum(t *testing.T) {
	quorumIntegrity := func(q string) *common.IntegrityConfig {
		return &common.IntegrityConfig{
			IntegritySettings: common.IntegritySettings{
				Checks: map[string]*common.IntegrityCheckConfig{
					integrity.NullTxLookup: {
						Enabled: util.BoolPtr(true),
						Params:  map[string]string{"quorum": q},
					},
				},
			},
		}
	}

	t.Run("settles null after quorum=2 tip-synced full-history upstreams without touching remaining peers", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var c1, c2, c3, c4 atomic.Int64
		mkSrv := func(counter *atomic.Int64) string {
			srv, _ := startFakeEvmServerWithHeads(t, "0x500", "0x400", func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
				if method == "eth_getTransactionReceipt" {
					counter.Add(1)
					return nil, nil
				}
				return "0x0", nil
			})
			return srv.URL
		}

		upCfgs := []*common.UpstreamConfig{
			{Id: "a-u1", Type: common.UpstreamTypeEvm, Endpoint: mkSrv(&c1), Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
			{Id: "b-u2", Type: common.UpstreamTypeEvm, Endpoint: mkSrv(&c2), Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
			{Id: "c-u3", Type: common.UpstreamTypeEvm, Endpoint: mkSrv(&c3), Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
			{Id: "d-u4", Type: common.UpstreamTypeEvm, Endpoint: mkSrv(&c4), Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
		}
		failsafeCfg := []*common.FailsafeConfig{{
			MatchMethod: "eth_getTransactionReceipt",
			Retry:       &common.RetryPolicyConfig{MaxAttempts: 2, EmptyResultDelay: common.Duration(100 * time.Millisecond)},
			Hedge:       &common.HedgePolicyConfig{MaxCount: 1, Delay: common.NewStaticDuration(600 * time.Millisecond)},
		}}

		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, failsafeCfg)
		network.cfg.Integrity = quorumIntegrity("2")

		start := time.Now()
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionReceipt","params":["0x000000000000000000000000000000000000000000000000000000000000dead"]}`))
		req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		elapsed := time.Since(start)
		require.NoError(t, err)
		defer resp.Release()

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Equal(t, "null", jrr.GetResultString())
		assert.Equal(t, int64(1), c1.Load())
		assert.Equal(t, int64(1), c2.Load())
		assert.Equal(t, int64(0), c3.Load(), "3rd peer must not be called once quorum=2 settled")
		assert.Equal(t, int64(0), c4.Load(), "4th peer must not be called once quorum=2 settled")
		assert.Less(t, elapsed, 400*time.Millisecond, "quorum-settled null must not wait for hedge delay")
	})

	t.Run("pruned and frozen upstreams do not count toward quorum so archive peer still finds old tx", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var cPruned1, cPruned2, cFrozen, cArchive atomic.Int64
		mkNullSrv := func(counter *atomic.Int64) string {
			srv, _ := startFakeEvmServerWithHeads(t, "0x500", "0x400", func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
				if method == "eth_getTransactionReceipt" {
					counter.Add(1)
					return nil, nil
				}
				return "0x0", nil
			})
			return srv.URL
		}
		archiveSrv, _ := startFakeEvmServerWithHeads(t, "0x500", "0x400", func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_getTransactionReceipt" {
				cArchive.Add(1)
				return map[string]any{"transactionHash": "0xoldtx", "blockNumber": "0x10"}, nil
			}
			return "0x0", nil
		})

		latestMinus := int64(100)
		exactUpper := int64(500)
		upCfgs := []*common.UpstreamConfig{
			{
				Id: "a-pruned1", Type: common.UpstreamTypeEvm, Endpoint: mkNullSrv(&cPruned1),
				Evm: &common.EvmUpstreamConfig{
					ChainId:             8453,
					StatePollerInterval: common.Duration(time.Hour),
					BlockAvailability:   &common.EvmBlockAvailabilityConfig{Lower: &common.EvmAvailabilityBoundConfig{LatestBlockMinus: &latestMinus}},
				},
			},
			{
				Id: "b-pruned2", Type: common.UpstreamTypeEvm, Endpoint: mkNullSrv(&cPruned2),
				Evm: &common.EvmUpstreamConfig{
					ChainId:                  8453,
					StatePollerInterval:      common.Duration(time.Hour),
					MaxAvailableRecentBlocks: 100,
				},
			},
			{
				Id: "c-frozen", Type: common.UpstreamTypeEvm, Endpoint: mkNullSrv(&cFrozen),
				Evm: &common.EvmUpstreamConfig{
					ChainId:             8453,
					StatePollerInterval: common.Duration(time.Hour),
					BlockAvailability:   &common.EvmBlockAvailabilityConfig{Upper: &common.EvmAvailabilityBoundConfig{ExactBlock: &exactUpper}},
				},
			},
			{
				Id: "d-archive", Type: common.UpstreamTypeEvm, Endpoint: archiveSrv.URL,
				Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
			},
		}
		failsafeCfg := []*common.FailsafeConfig{{
			MatchMethod: "eth_getTransactionReceipt",
			Hedge:       &common.HedgePolicyConfig{MaxCount: 1, Delay: common.NewStaticDuration(600 * time.Millisecond)},
		}}

		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, failsafeCfg)
		network.cfg.Integrity = quorumIntegrity("2")

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionReceipt","params":["0xoldtx"]}`))
		req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		require.NoError(t, err)
		defer resp.Release()

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Contains(t, jrr.GetResultString(), "0xoldtx", "archive peer must be reached when earlier peers are pruned/frozen")
		assert.Equal(t, int64(1), cArchive.Load())
	})

	t.Run("lagging upstream does not count toward quorum so tip-synced peer still finds fresh tx", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var cLag, cTip1, cTip2 atomic.Int64
		lagSrv, _ := startFakeEvmServerWithHeads(t, "0x4fc", "0x400", func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_getTransactionReceipt" {
				cLag.Add(1)
				return nil, nil
			}
			return "0x0", nil
		})
		tip1Srv, _ := startFakeEvmServerWithHeads(t, "0x500", "0x400", func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_getTransactionReceipt" {
				cTip1.Add(1)
				return nil, nil
			}
			return "0x0", nil
		})
		tip2Srv, _ := startFakeEvmServerWithHeads(t, "0x500", "0x400", func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_getTransactionReceipt" {
				cTip2.Add(1)
				return map[string]any{"transactionHash": "0xfreshtx", "blockNumber": "0x500"}, nil
			}
			return "0x0", nil
		})

		upCfgs := []*common.UpstreamConfig{
			{Id: "a-lag", Type: common.UpstreamTypeEvm, Endpoint: lagSrv.URL, Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
			{Id: "b-tip1", Type: common.UpstreamTypeEvm, Endpoint: tip1Srv.URL, Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
			{Id: "c-tip2", Type: common.UpstreamTypeEvm, Endpoint: tip2Srv.URL, Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
		}
		failsafeCfg := []*common.FailsafeConfig{{
			MatchMethod: "eth_getTransactionReceipt",
			Hedge:       &common.HedgePolicyConfig{MaxCount: 1, Delay: common.NewStaticDuration(600 * time.Millisecond)},
		}}

		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, failsafeCfg)
		network.cfg.Integrity = quorumIntegrity("2")

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionReceipt","params":["0xfreshtx"]}`))
		req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		require.NoError(t, err)
		defer resp.Release()

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Contains(t, jrr.GetResultString(), "0xfreshtx", "lagging a-lag must not count toward quorum=2")
		assert.Equal(t, int64(1), cTip2.Load())
	})

	t.Run("erroring peer promotes next peer until quorum=2 is reached without touching 4th peer", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var c1, c2, c3, c4 atomic.Int64
		u1Srv, _ := startFakeEvmServerWithHeads(t, "0x500", "0x400", func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_getTransactionReceipt" {
				c1.Add(1)
				return nil, nil
			}
			return "0x0", nil
		})
		u2Srv, _ := startFakeEvmServerWithHeads(t, "0x500", "0x400", func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_getTransactionReceipt" {
				c2.Add(1)
				return nil, &jsonRpcErr{Code: -32000, Message: "temporary failure"}
			}
			return "0x0", nil
		})
		u3Srv, _ := startFakeEvmServerWithHeads(t, "0x500", "0x400", func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_getTransactionReceipt" {
				c3.Add(1)
				return nil, nil
			}
			return "0x0", nil
		})
		u4Srv, _ := startFakeEvmServerWithHeads(t, "0x500", "0x400", func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_getTransactionReceipt" {
				c4.Add(1)
				return nil, nil
			}
			return "0x0", nil
		})

		upCfgs := []*common.UpstreamConfig{
			{Id: "a-u1", Type: common.UpstreamTypeEvm, Endpoint: u1Srv.URL, Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
			{Id: "b-u2", Type: common.UpstreamTypeEvm, Endpoint: u2Srv.URL, Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
			{Id: "c-u3", Type: common.UpstreamTypeEvm, Endpoint: u3Srv.URL, Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
			{Id: "d-u4", Type: common.UpstreamTypeEvm, Endpoint: u4Srv.URL, Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
		}
		failsafeCfg := []*common.FailsafeConfig{{
			MatchMethod: "eth_getTransactionReceipt",
			Retry:       &common.RetryPolicyConfig{MaxAttempts: 2},
			Hedge:       &common.HedgePolicyConfig{MaxCount: 1, Delay: common.NewStaticDuration(600 * time.Millisecond)},
		}}

		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, failsafeCfg)
		network.cfg.Integrity = quorumIntegrity("2")

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionReceipt","params":["0x000000000000000000000000000000000000000000000000000000000000beef"]}`))
		req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		require.NoError(t, err)
		defer resp.Release()

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Equal(t, "null", jrr.GetResultString())
		assert.Equal(t, int64(1), c1.Load())
		assert.Equal(t, int64(1), c2.Load())
		assert.Equal(t, int64(1), c3.Load(), "c-u3 must be promoted after b-u2 errored")
		assert.Equal(t, int64(0), c4.Load(), "d-u4 must remain untouched once a-u1 and c-u3 reach quorum=2")
	})

	t.Run("recovers tx via retry when peer errors prevent reaching quorum=2", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var c1, c2 atomic.Int64
		u1Srv, _ := startFakeEvmServerWithHeads(t, "0x500", "0x400", func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_getTransactionReceipt" {
				c1.Add(1)
				return nil, nil
			}
			return "0x0", nil
		})
		u2Srv, _ := startFakeEvmServerWithHeads(t, "0x500", "0x400", func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_getTransactionReceipt" {
				if c2.Add(1) == 1 {
					return nil, &jsonRpcErr{Code: -32000, Message: "temporary failure"}
				}
				return map[string]any{"transactionHash": "0xrecovered", "blockNumber": "0x500"}, nil
			}
			return "0x0", nil
		})

		upCfgs := []*common.UpstreamConfig{
			{Id: "a-u1", Type: common.UpstreamTypeEvm, Endpoint: u1Srv.URL, Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
			{Id: "b-u2", Type: common.UpstreamTypeEvm, Endpoint: u2Srv.URL, Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
		}
		failsafeCfg := []*common.FailsafeConfig{{
			MatchMethod: "eth_getTransactionReceipt",
			Retry:       &common.RetryPolicyConfig{MaxAttempts: 2, Delay: common.Duration(10 * time.Millisecond)},
			Hedge:       &common.HedgePolicyConfig{MaxCount: 1, Delay: common.NewStaticDuration(100 * time.Millisecond)},
		}}

		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, failsafeCfg)
		network.cfg.Integrity = quorumIntegrity("2")

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionReceipt","params":["0xrecovered"]}`))
		req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		require.NoError(t, err)
		defer resp.Release()

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Contains(t, jrr.GetResultString(), "0xrecovered", "must recover tx when quorum=2 was not reached due to transient peer error")
		assert.GreaterOrEqual(t, c2.Load(), int64(2))
	})

	t.Run("prioritizes qualifying tip-synced peers before pruned or lagging peers", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var cQual1, cPruned, cLag, cQual2 atomic.Int64
		mkNull := func(head string, counter *atomic.Int64) string {
			srv, _ := startFakeEvmServerWithHeads(t, head, "0x400", func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
				if method == "eth_getTransactionReceipt" {
					counter.Add(1)
					return nil, nil
				}
				return "0x0", nil
			})
			return srv.URL
		}
		latestMinus := int64(100)
		upCfgs := []*common.UpstreamConfig{
			{Id: "a-qual1", Type: common.UpstreamTypeEvm, Endpoint: mkNull("0x500", &cQual1), Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
			{Id: "b-pruned", Type: common.UpstreamTypeEvm, Endpoint: mkNull("0x500", &cPruned), Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour), BlockAvailability: &common.EvmBlockAvailabilityConfig{Lower: &common.EvmAvailabilityBoundConfig{LatestBlockMinus: &latestMinus}}}},
			{Id: "c-lag", Type: common.UpstreamTypeEvm, Endpoint: mkNull("0x4fc", &cLag), Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
			{Id: "d-qual2", Type: common.UpstreamTypeEvm, Endpoint: mkNull("0x500", &cQual2), Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
		}
		failsafeCfg := []*common.FailsafeConfig{{
			MatchMethod: "eth_getTransactionReceipt",
			Hedge:       &common.HedgePolicyConfig{MaxCount: 1, Delay: common.NewStaticDuration(600 * time.Millisecond)},
		}}
		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, failsafeCfg)
		network.cfg.Integrity = quorumIntegrity("2")

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionReceipt","params":["0x000000000000000000000000000000000000000000000000000000000000c0de"]}`))
		req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		require.NoError(t, err)
		defer resp.Release()

		assert.Equal(t, int64(1), cQual1.Load())
		assert.Equal(t, int64(1), cQual2.Load(), "d-qual2 must be partitioned ahead of pruned and lagging peers")
		assert.Equal(t, int64(0), cPruned.Load(), "pruned peer must not be queried before qualifying d-qual2")
		assert.Equal(t, int64(0), cLag.Load(), "lagging peer must not be queried before qualifying d-qual2")
	})

	t.Run("preserves LastValidResponse null fallback when third peer 503 exhausts retries", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		mkNull := func() string {
			srv, _ := startFakeEvmServerWithHeads(t, "0x500", "0x400", func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
				if method == "eth_getTransactionReceipt" {
					return nil, nil
				}
				return "0x0", nil
			})
			return srv.URL
		}
		errSrv, _ := startFakeEvmServerWithHeads(t, "0x500", "0x400", func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_getTransactionReceipt" {
				return nil, &jsonRpcErr{Code: -32000, Message: "backend overloaded"}
			}
			return "0x0", nil
		})
		upCfgs := []*common.UpstreamConfig{
			{Id: "a-u1", Type: common.UpstreamTypeEvm, Endpoint: mkNull(), Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
			{Id: "b-u2", Type: common.UpstreamTypeEvm, Endpoint: mkNull(), Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
			{Id: "c-err", Type: common.UpstreamTypeEvm, Endpoint: errSrv.URL, Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
		}
		failsafeCfg := []*common.FailsafeConfig{{
			MatchMethod: "eth_getTransactionReceipt",
			Retry:       &common.RetryPolicyConfig{MaxAttempts: 2, Delay: common.Duration(5 * time.Millisecond)},
		}}
		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, failsafeCfg)

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionReceipt","params":["0x000000000000000000000000000000000000000000000000000000000000f00d"]}`))
		req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})
		req.SetNetwork(network)
		_, _ = network.Forward(ctx, req)

		lv := req.LastValidResponse()
		require.NotNil(t, lv, "LastValidResponse must remain preserved as null fallback after sweep")
		jrr, jerr := lv.JsonRpcResponse()
		require.NoError(t, jerr)
		assert.Equal(t, "null", jrr.GetResultString())
	})

	t.Run("eth_getTransactionByHash sweeps all unique peers even when quorum=2 is set", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var c1, c2, c3 atomic.Int64
		mkNull := func(counter *atomic.Int64) string {
			srv, _ := startFakeEvmServerWithHeads(t, "0x500", "0x400", func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
				if method == "eth_getTransactionByHash" {
					counter.Add(1)
					return nil, nil
				}
				return "0x0", nil
			})
			return srv.URL
		}
		mempoolSrv, _ := startFakeEvmServerWithHeads(t, "0x500", "0x400", func(method string, _ []json.RawMessage) (any, *jsonRpcErr) {
			if method == "eth_getTransactionByHash" {
				c3.Add(1)
				return map[string]any{"hash": "0xpendingtx"}, nil
			}
			return "0x0", nil
		})
		upCfgs := []*common.UpstreamConfig{
			{Id: "a-u1", Type: common.UpstreamTypeEvm, Endpoint: mkNull(&c1), Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
			{Id: "b-u2", Type: common.UpstreamTypeEvm, Endpoint: mkNull(&c2), Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
			{Id: "c-u3", Type: common.UpstreamTypeEvm, Endpoint: mempoolSrv.URL, Evm: &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)}},
		}
		failsafeCfg := []*common.FailsafeConfig{{
			MatchMethod: "eth_getTransactionByHash",
		}}
		network := newEvmRoutingTestNetwork(t, ctx, upCfgs, failsafeCfg)
		network.cfg.Integrity = quorumIntegrity("2")

		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionByHash","params":["0xpendingtx"]}`))
		req.SetDirectives(&common.RequestDirectives{RetryEmpty: true})
		req.SetNetwork(network)
		resp, err := network.Forward(ctx, req)
		require.NoError(t, err)
		defer resp.Release()

		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Contains(t, jrr.GetResultString(), "0xpendingtx", "eth_getTransactionByHash must still sweep 3rd peer for pending mempool tx")
		assert.Equal(t, int64(1), c3.Load())
	})

	t.Run("EveryCanonicalUpstreamAnsweredEmpty does not let non-retryable error cover unanswered twin", func(t *testing.T) {
		t.Parallel()
		u1 := &stubEndpointUpstream{id: "u1-ws", cfg: &common.UpstreamConfig{Id: "u1-ws", Endpoint: "wss://node.example.com/v1"}}
		u2 := &stubEndpointUpstream{id: "u2-http", cfg: &common.UpstreamConfig{Id: "u2-http", Endpoint: "https://node.example.com/v1"}}
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionReceipt","params":["0x1"]}`))
		req.SetUpstreams([]common.Upstream{u1, u2})
		req.ErrorsByUpstream.Store(u1, common.NewErrEndpointUnsupported(fmt.Errorf("ws disabled")))
		assert.False(t, req.EveryCanonicalUpstreamAnsweredEmpty(canonicalEndpointKey), "ErrEndpointUnsupported on u1-ws must not cover unanswered HTTP twin u2-http")

		req.ErrorsByUpstream.Store(u1, common.NewErrEndpointMissingData(fmt.Errorf("null"), u1))
		assert.True(t, req.EveryCanonicalUpstreamAnsweredEmpty(canonicalEndpointKey), "explicit ErrEndpointMissingData on u1-ws covers canonical twin u2-http")
	})
}
