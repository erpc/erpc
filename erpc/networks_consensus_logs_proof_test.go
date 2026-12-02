package erpc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/erpc/erpc/architecture/evm/integrity"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/telemetry"
	"github.com/erpc/erpc/test/chainsim"
	"github.com/erpc/erpc/util"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// BSC's shape: eth_getLogs votes 2-of-3 with a 50 ms empty cap, one vendor
// fast and two slow. A lone empty vote that the held headers prove (spec
// §6.4 logs gate, consensus proof) ends the round at once; one they do not
// prove waits for a second vote, which serves the logs the fast vendor's
// log index missed. Through a reorg the proof follows the block the request
// names: a dropped block's hash by its own header, its height by the new
// block there.
func TestConsensusLogs_ProvenEmptyNeedsNoSecondVote(t *testing.T) {
	const (
		bt       = 450 * time.Millisecond
		slow     = 400 * time.Millisecond
		emptyCap = 50 * time.Millisecond
	)
	chain := chainsim.NewChain(chainsim.Config{ChainID: 123, BlockTime: bt, Seed: 29, History: 20})
	t.Cleanup(chain.Close)
	faults := map[string]chainsim.Faults{"a": {}, "b": {SlowReceipts: slow}, "c": {SlowReceipts: slow}}
	vendors := map[string]*chainsim.Vendor{}
	var ups []*common.UpstreamConfig
	for _, id := range []string{"a", "b", "c"} {
		v, err := chain.AddVendor(id, "vendor-"+id, false)
		require.NoError(t, err)
		v.SetFaults(faults[id])
		vendors[id] = v
		ups = append(ups, sourceUpstream(v.ID, v.URL(), common.SubscriptionSourceAlways))
	}
	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Integrity = &common.IntegrityConfig{IntegritySettings: common.IntegritySettings{
			Checks: map[string]*common.IntegrityCheckConfig{integrity.GetLogsEmptyGate: {Enabled: util.BoolPtr(true)}},
		}}
		nw.Failsafe = []*common.FailsafeConfig{{
			MatchMethod: "eth_getLogs",
			Retry:       &common.RetryPolicyConfig{MaxAttempts: 1},
			Consensus: &common.ConsensusPolicyConfig{
				MaxParticipants:         3,
				AgreementThreshold:      2,
				DisputeBehavior:         common.ConsensusDisputeBehaviorAcceptMostCommonValidResult,
				LowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult,
				MaxWaitOnResult:         common.NewStaticDuration(emptyCap),
				MaxWaitOnEmpty:          common.NewStaticDuration(emptyCap),
			},
		}}
	}, ups...)
	cfg.Server.WaitBeforeShutdown = common.Duration(0).Ptr()
	srv, addr, cancel := startTestERPCServer(t, cfg)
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
		nw = got
		return err == nil && got != nil
	}, 15*time.Second, 20*time.Millisecond, "network initializes")
	chain.Start()
	chain.WaitTicks(12)

	// call sends one request to eRPC: its result, its error and how long the
	// answer took. It fails no test, so a require.Eventually condition may
	// call it.
	call := func(method string, params ...interface{}) (json.RawMessage, json.RawMessage, time.Duration) {
		body, err := json.Marshal(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		if err != nil {
			return nil, json.RawMessage(err.Error()), 0
		}
		began := time.Now()
		resp, err := http.Post(fmt.Sprintf("http://%s/test_ws/evm/123", addr), "application/json", bytes.NewReader(body))
		if err != nil {
			return nil, json.RawMessage(err.Error()), 0
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		took := time.Since(began)
		var r struct {
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if err == nil {
			err = json.Unmarshal(raw, &r)
		}
		if err != nil {
			return nil, json.RawMessage(fmt.Sprintf("%v: %s", err, raw)), took
		}
		return r.Result, r.Error, took
	}
	getLogs := func(filter map[string]interface{}) (json.RawMessage, time.Duration) {
		t.Helper()
		got, rpcErr, took := call("eth_getLogs", filter)
		require.Empty(t, rpcErr)
		return got, took
	}
	proved := func() float64 {
		return testutil.ToFloat64(telemetry.MetricLogsEmptyGateTotal.WithLabelValues("test_ws", nw.Label(), "proved"))
	}
	// head is eRPC's latest block two ticks on: every vendor holds it.
	head := func() uint64 {
		chain.WaitTicks(2)
		got, rpcErr, _ := call("eth_blockNumber")
		require.Empty(t, rpcErr)
		var n hexutil.Uint64
		require.NoError(t, json.Unmarshal(got, &n))
		return uint64(n)
	}
	// foreign matches no log of the chain: every header's bloom misses it.
	foreign := hexutil.Encode(bytes.Repeat([]byte{0xde}, 20))
	rng := func(from, to uint64, address string, topic *chainsim.Hash) map[string]interface{} {
		f := map[string]interface{}{"fromBlock": hexutil.EncodeUint64(from), "toBlock": hexutil.EncodeUint64(to), "address": address}
		if topic != nil {
			f["topics"] = []interface{}{topic.Hex()}
		}
		return f
	}

	t.Run("an empty answer the headers prove ends the round at once", func(t *testing.T) {
		// Bloom trust is earned in the background from the first reads.
		for deadline := time.Now().Add(30 * time.Second); ; {
			n := head()
			before := proved()
			got, took := getLogs(rng(n-3, n, foreign, nil))
			if string(got) == "[]" && proved() > before && took < emptyCap {
				return
			}
			require.True(t, time.Now().Before(deadline), "a proven empty answer is served before the cap; last %s took %s", got, took)
		}
	})

	t.Run("an empty answer the headers do not prove waits for a second vote", func(t *testing.T) {
		vendors["a"].Update(func(f *chainsim.Faults) { f.LogsLag = time.Minute })
		t.Cleanup(func() { vendors["a"].Update(func(f *chainsim.Faults) { f.LogsLag = 0 }) })
		chain.Plan(chainsim.KindMatching)
		n := head()
		b := chain.CanonAt(n)
		require.Equal(t, chainsim.KindMatching, b.Kind(), "block %d", n)
		before := proved()
		got, took := getLogs(rng(n, n, chainsim.Addrs[0].Hex(), &chainsim.Topics[1]))
		assert.Contains(t, string(got), b.Hash.Hex(), "the logs the fast vendor's index missed are served")
		assert.GreaterOrEqual(t, took, slow, "the lone empty waited for a second vote")
		assert.Equal(t, before, proved())
	})

	t.Run("through a reorg the proof follows the block the request names", func(t *testing.T) {
		vendors["a"].Update(func(f *chainsim.Faults) { f.LogsLag = time.Minute })
		t.Cleanup(func() { vendors["a"].Update(func(f *chainsim.Faults) { f.LogsLag = 0 }) })
		chain.Plan(chainsim.KindEmpty, chainsim.KindEmpty)
		head()
		chain.Halt(true)
		time.Sleep(3 * bt) // the tracker pins both empty blocks
		dropped := []*chainsim.Block{chain.CanonAt(chain.Tip().Number - 1), chain.Tip()}
		for _, d := range dropped {
			require.Equal(t, chainsim.KindEmpty, d.Kind(), "block %d", d.Number)
			before := proved()
			got, took := getLogs(rng(d.Number, d.Number, chainsim.Addrs[0].Hex(), &chainsim.Topics[1]))
			assert.Equal(t, "[]", string(got), "empty block %d", d.Number)
			assert.Less(t, took, emptyCap, "empty block %d is proven", d.Number)
			assert.Greater(t, proved(), before)
		}

		chain.Plan(chainsim.KindMatching, chainsim.KindMatching, chainsim.KindMatching)
		chain.Reorg(2)
		chain.Halt(false)
		head()
		for _, d := range dropped {
			now := chain.CanonAt(d.Number)
			require.Equal(t, chainsim.KindMatching, now.Kind(), "block %d", d.Number)

			// The new block holds the log: its header proves nothing, and
			// the slow vendors' votes serve it.
			before := proved()
			got, took := getLogs(rng(d.Number, d.Number, chainsim.Addrs[0].Hex(), &chainsim.Topics[1]))
			assert.Contains(t, string(got), now.Hash.Hex(), "block %d after the reorg", d.Number)
			assert.GreaterOrEqual(t, took, slow, "block %d after the reorg", d.Number)
			assert.Equal(t, before, proved())

			// The dropped block, by its own hash, held no transaction.
			got, took = getLogs(map[string]interface{}{"blockHash": d.Hash.Hex(), "address": chainsim.Addrs[0].Hex()})
			assert.Equal(t, "[]", string(got), "dropped block %d by hash", d.Number)
			assert.Less(t, took, emptyCap, "dropped block %d by hash is proven", d.Number)
		}
	})
}
