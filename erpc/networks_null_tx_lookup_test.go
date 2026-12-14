package erpc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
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

func TestNullTxLookup_MinConfirmationsCancelsSlowTail(t *testing.T) {
	const (
		bt         = 400 * time.Millisecond
		hedgeDelay = 1200 * time.Millisecond
		fast       = 15 * time.Millisecond
		slow       = 600 * time.Millisecond
	)
	fixedOrder := &common.SelectionPolicyConfig{
		EvalFunc: `(upstreams, ctx) => upstreams.slice().sort((a, b) => (a.id < b.id ? -1 : a.id > b.id ? 1 : 0))`,
	}
	unknown := "0x" + fmt.Sprintf("%064x", 0xbeef)

	t.Run("minConfirmations=2 settles on fast quorum and cancels slow peers without waiting for hedge", func(t *testing.T) {
		vendors := map[string]chainsim.Faults{
			"http-a": {SlowTxReceipts: fast},
			"http-b": {SlowTxReceipts: fast},
			"http-c": {},
			"http-d": {},
		}
		quorum := &common.IntegrityConfig{IntegritySettings: common.IntegritySettings{
			Checks: map[string]*common.IntegrityCheckConfig{
				integrity.NullTxLookup: {
					Params: map[string]string{"minConfirmations": "2"},
				},
			},
		}}
		var proxyC, proxyD *slowTxProxy
		node := newNullNodeWithOptions(t, bt, hedgeDelay, quorum, vendors, nullNodeOptions{
			selectionPolicy: fixedOrder,
			wrapEndpoint: func(id, targetURL string) string {
				switch id {
				case "http-c":
					proxyC = newSlowTxProxy(t, targetURL, slow)
					return proxyC.srv.URL
				case "http-d":
					proxyD = newSlowTxProxy(t, targetURL, slow)
					return proxyD.srv.URL
				default:
					return targetURL
				}
			},
		})
		require.NotNil(t, proxyC)
		require.NotNil(t, proxyD)

		for range 3 {
			before := node.calls("eth_getTransactionReceipt")
			res, took := node.lookup("eth_getTransactionReceipt", unknown)
			after := node.calls("eth_getTransactionReceipt")
			assert.Equal(t, "null", string(res))
			assert.Less(t, took, slow/2, "settled on the 2-upstream fast quorum without waiting for slow peers or hedge")
			// Fast peers http-a and http-b each answer once (no hedge, no empty retry).
			assert.EqualValues(t, 1, after[0]-before[0], "http-a asked once")
			assert.EqualValues(t, 1, after[1]-before[1], "http-b asked once")
		}
		// Slow peers must never complete a delayed receipt call; any call that arrived must be cancelled.
		require.Eventually(t, func() bool {
			return proxyC.cancelled.Load() == proxyC.received.Load() &&
				proxyD.cancelled.Load() == proxyD.received.Load()
		}, time.Second, 5*time.Millisecond, "in-flight slow receipt calls are cancelled when quorum settles")
		assert.Zero(t, proxyC.completed.Load(), "http-c must not complete a slow receipt call")
		assert.Zero(t, proxyD.completed.Load(), "http-d must not complete a slow receipt call")
	})

	t.Run("minConfirmations=1 lets first clean null win without sweeping other upstreams", func(t *testing.T) {
		vendors := map[string]chainsim.Faults{
			"http-a": {SlowTxReceipts: fast},
			"http-b": {SlowTxReceipts: slow},
			"http-c": {SlowTxReceipts: slow},
			"http-d": {SlowTxReceipts: slow},
		}
		quorumOne := &common.IntegrityConfig{IntegritySettings: common.IntegritySettings{
			Checks: map[string]*common.IntegrityCheckConfig{
				integrity.NullTxLookup: {
					Params: map[string]string{"minConfirmations": "1"},
				},
			},
		}}
		node := newNullNodeWithOptions(t, bt, hedgeDelay, quorumOne, vendors, nullNodeOptions{
			selectionPolicy: fixedOrder,
		})
		for _, method := range []string{"eth_getTransactionReceipt", "eth_getTransactionByHash"} {
			before := node.calls(method)
			res, took := node.lookup(method, unknown)
			after := node.calls(method)
			assert.Equal(t, "null", string(res))
			assert.Less(t, took, slow/2, "%s settled on first clean null", method)
			assert.EqualValues(t, 1, after[0]-before[0], "%s asked first upstream once", method)
			for i := 1; i < len(node.vendors); i++ {
				assert.EqualValues(t, 0, after[i]-before[i], "%s skipped peer %s", method, node.vendors[i].ID)
			}
		}
	})

	t.Run("transient errors do not count toward minConfirmations so recovery hedge still finds receipt", func(t *testing.T) {
		vendors := map[string]chainsim.Faults{
			"http-a": {SlowTxReceipts: fast},
			"http-b": {SlowTxReceipts: fast},
			"http-c": {SlowTxReceipts: fast},
			"http-d": {SlowTxReceipts: fast},
		}
		quorum := &common.IntegrityConfig{IntegritySettings: common.IntegritySettings{
			Checks: map[string]*common.IntegrityCheckConfig{
				integrity.NullTxLookup: {
					Params: map[string]string{"minConfirmations": "2"},
				},
			},
		}}
		node := newNullNodeWithOptions(t, bt, hedgeDelay, quorum, vendors, nullNodeOptions{
			selectionPolicy: fixedOrder,
		})
		vendor := func(id string) *chainsim.Vendor {
			return node.vendors[slices.IndexFunc(node.vendors, func(v *chainsim.Vendor) bool { return v.ID == id })]
		}
		var b *chainsim.Block
		for n := node.chain.Tip().Number - 10; ; n-- {
			if c := node.chain.CanonAt(n); c != nil && c.TxCount() > 0 {
				b = c
				break
			}
		}
		holder := vendor("http-d")
		// Only http-a answers a clean null (pruned); http-b, http-c, and holder fail transiently,
		// so minConfirmations=2 is not met and the recovery hedge stays armed until holder heals.
		vendor("http-a").Update(func(f *chainsim.Faults) { f.Pruned = 5 })
		vendor("http-b").Update(func(f *chainsim.Faults) { f.Pruned = 0; f.TxReceiptsDown = true })
		vendor("http-c").Update(func(f *chainsim.Faults) { f.Pruned = 0; f.TxReceiptsDown = true })
		holder.Update(func(f *chainsim.Faults) { f.Pruned = 0; f.TxReceiptsDown = true })
		t.Cleanup(func() {
			for _, v := range node.vendors {
				v.Update(func(f *chainsim.Faults) { f.Pruned, f.TxReceiptsDown = 0, false })
			}
		})
		heal := time.AfterFunc(hedgeDelay/2, func() {
			holder.Update(func(f *chainsim.Faults) { f.TxReceiptsDown = false })
		})
		defer heal.Stop()

		res, took := node.lookup("eth_getTransactionReceipt", b.TxHash(0).Hex())
		assert.Contains(t, string(res), b.TxHash(0).Hex(), "result: %s", res)
		assert.GreaterOrEqual(t, took, hedgeDelay, "hedge recovered when transient errors blocked quorum")
	})
}

func TestNullTxLookup_NullSweepIgnoresObjectNull(t *testing.T) {
	ctx := context.Background()
	lg := zerolog.Nop()
	nw := &Network{
		logger: &lg,
		cfg:    &common.NetworkConfig{Architecture: common.ArchitectureEvm, Evm: &common.EvmNetworkConfig{ChainId: 1}},
	}
	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionReceipt","params":["0x0000000000000000000000000000000000000000000000000000000000000001"]}`))

	upObjNull := common.NewFakeUpstream("u-objnull")
	upSlow := common.NewFakeUpstream("u-slow")
	upCleanNull := common.NewFakeUpstream("u-clean")

	t.Run("object-null response does not satisfy minConfirmations so slow holder still wins", func(t *testing.T) {
		jrr := &common.JsonRpcResponse{}
		require.NoError(t, jrr.SetID(0))
		objNullResp := common.NewNormalizedResponse().
			WithRequest(req).
			WithJsonRpcResponse(jrr)
		require.True(t, objNullResp.IsObjectNull(ctx))

		queue := []common.Upstream{upObjNull, upSlow}
		idx := 0
		next := func() (common.Upstream, error) {
			if idx >= len(queue) {
				return nil, common.NewErrNoUpstreamsLeftToSelect(req, "done")
			}
			u := queue[idx]
			idx++
			return u, nil
		}
		foundResp := common.NewNormalizedResponse().
			WithRequest(req).
			WithJsonRpcResponse(common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`{"transactionHash":"0x1"}`), nil))
		send := func(c context.Context, u common.Upstream) (*common.NormalizedResponse, error) {
			if u.Id() == "u-objnull" {
				return objNullResp, nil
			}
			select {
			case <-c.Done():
				return nil, c.Err()
			case <-time.After(40 * time.Millisecond):
				return foundResp, nil
			}
		}
		got := nw.nullSweep(ctx, req, "eth_getTransactionReceipt", next, map[string]struct{}{}, send, 2)
		require.Same(t, foundResp, got, "object-null must not short-circuit the sweep before the real holder responds")
	})

	t.Run("json-rpc error response without transport err does not satisfy minConfirmations", func(t *testing.T) {
		queue := []common.Upstream{upObjNull, upSlow}
		idx := 0
		next := func() (common.Upstream, error) {
			if idx >= len(queue) {
				return nil, common.NewErrNoUpstreamsLeftToSelect(req, "done")
			}
			u := queue[idx]
			idx++
			return u, nil
		}
		foundResp := common.NewNormalizedResponse().
			WithRequest(req).
			WithJsonRpcResponse(common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`{"transactionHash":"0x1"}`), nil))
		send := func(c context.Context, u common.Upstream) (*common.NormalizedResponse, error) {
			if u.Id() == "u-objnull" {
				// Empty body response resolves to a JsonRpcResponse with parse error.
				return common.NewNormalizedResponse().WithRequest(req), nil
			}
			select {
			case <-c.Done():
				return nil, c.Err()
			case <-time.After(40 * time.Millisecond):
				return foundResp, nil
			}
		}
		got := nw.nullSweep(ctx, req, "eth_getTransactionReceipt", next, map[string]struct{}{}, send, 2)
		require.Same(t, foundResp, got, "json-rpc error response must not count toward null quorum")
	})

	t.Run("clean ResultAbsent satisfies minConfirmations and cancels slow peer", func(t *testing.T) {
		queue := []common.Upstream{upCleanNull, upSlow}
		idx := 0
		next := func() (common.Upstream, error) {
			if idx >= len(queue) {
				return nil, common.NewErrNoUpstreamsLeftToSelect(req, "done")
			}
			u := queue[idx]
			idx++
			return u, nil
		}
		slowCancelled := make(chan struct{}, 1)
		send := func(c context.Context, u common.Upstream) (*common.NormalizedResponse, error) {
			if u.Id() == "u-clean" {
				return common.NewNormalizedResponse().
					WithRequest(req).
					WithJsonRpcResponse(common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`null`), nil)), nil
			}
			<-c.Done()
			slowCancelled <- struct{}{}
			return nil, c.Err()
		}
		got := nw.nullSweep(ctx, req, "eth_getTransactionReceipt", next, map[string]struct{}{}, send, 2)
		assert.Nil(t, got)
		select {
		case <-slowCancelled:
		case <-time.After(time.Second):
			t.Fatal("expected slow peer context to be cancelled once clean null quorum was met")
		}
	})
}

type slowTxProxy struct {
	srv       *httptest.Server
	delayNs   atomic.Int64
	received  atomic.Int64
	cancelled atomic.Int64
	completed atomic.Int64
}

func newSlowTxProxy(t *testing.T, targetURL string, initialDelay time.Duration) *slowTxProxy {
	t.Helper()
	p := &slowTxProxy{}
	p.delayNs.Store(int64(initialDelay))
	client := &http.Client{Timeout: 5 * time.Second}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		isTxLookup := bytes.Contains(body, []byte("eth_getTransactionReceipt")) || bytes.Contains(body, []byte("eth_getTransactionByHash"))
		if isTxLookup {
			p.received.Add(1)
			if d := time.Duration(p.delayNs.Load()); d > 0 {
				timer := time.NewTimer(d)
				select {
				case <-r.Context().Done():
					timer.Stop()
					p.cancelled.Add(1)
					return
				case <-timer.C:
				}
			}
		}
		req, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, bytes.NewReader(body))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			if isTxLookup && r.Context().Err() != nil {
				p.cancelled.Add(1)
			}
			return
		}
		defer resp.Body.Close()
		if isTxLookup {
			p.completed.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(p.srv.Close)
	return p
}

type nullNodeOptions struct {
	selectionPolicy *common.SelectionPolicyConfig
	wrapEndpoint    func(id, targetURL string) string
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
	return newNullNodeWithOptions(t, bt, hedgeDelay, integ, faults, nullNodeOptions{})
}

func newNullNodeWithOptions(t *testing.T, bt, hedgeDelay time.Duration, integ *common.IntegrityConfig, faults map[string]chainsim.Faults, opts nullNodeOptions) *nullNode {
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: bt, Seed: 13, History: 20})
	t.Cleanup(chain.Close)
	n := &nullNode{t: t, chain: chain}
	var ups []*common.UpstreamConfig
	for _, id := range slices.Sorted(maps.Keys(faults)) {
		v, err := chain.AddVendor(id, "vendor-"+id, false)
		require.NoError(t, err)
		v.SetFaults(faults[id])
		n.vendors = append(n.vendors, v)
		endpoint := v.URL()
		if opts.wrapEndpoint != nil {
			endpoint = opts.wrapEndpoint(v.ID, endpoint)
		}
		ups = append(ups, sourceUpstream(v.ID, endpoint, common.SubscriptionSourceAlways))
	}
	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.DirectiveDefaults = &common.DirectiveDefaultsConfig{RetryEmpty: util.BoolPtr(true)}
		nw.Integrity = integ
		nw.SelectionPolicy = opts.selectionPolicy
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
