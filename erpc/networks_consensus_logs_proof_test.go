package erpc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/erpc/erpc/architecture/evm/integrity"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/health"
	"github.com/erpc/erpc/telemetry"
	"github.com/erpc/erpc/test/chainsim"
	"github.com/erpc/erpc/util"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	logsProofBlockTime = 450 * time.Millisecond
	logsProofSlow      = 400 * time.Millisecond
	logsProofEmptyCap  = 50 * time.Millisecond
)

// logsProofRig is BSC's shape: eth_getLogs votes 2-of-3 with a 50 ms empty
// cap, one vendor fast and two slow, and a quota: one of vendors a and c
// (tag `checked`) must agree; c, the faster slow vendor, casts the second
// vote. The network turns the logs gate on, with observeOnly as given.
type logsProofRig struct {
	chain   *chainsim.Chain
	vendors map[string]*chainsim.Vendor
	nw      *Network
	addr    string
	chainID int64
}

func newLogsProofRig(t *testing.T, chainID int64, observeOnly bool) *logsProofRig {
	t.Helper()
	chain := chainsim.NewChain(chainsim.Config{ChainID: chainID, BlockTime: logsProofBlockTime, Seed: 29, History: 20})
	t.Cleanup(chain.Close)
	faults := map[string]chainsim.Faults{"a": {}, "b": {SlowReceipts: 2 * logsProofSlow}, "c": {SlowReceipts: logsProofSlow}}
	r := &logsProofRig{chain: chain, vendors: map[string]*chainsim.Vendor{}, chainID: chainID}
	var ups []*common.UpstreamConfig
	for _, id := range []string{"a", "b", "c"} {
		v, err := chain.AddVendor(id, "vendor-"+id, false)
		require.NoError(t, err)
		v.SetFaults(faults[id])
		up := sourceUpstream(v.ID, v.URL(), common.SubscriptionSourceAlways)
		up.Evm.ChainId = chainID
		// A full poll each block: on a halted chain no block clock turn
		// re-asks a vendor that serves the tip late (HeadDelay).
		up.Evm.StatePollerInterval = common.Duration(logsProofBlockTime)
		up.VendorName = v.Name // three vendors: one alone meets no evidence quorum
		if id != "b" {
			up.Tags = []string{"checked"}
		}
		ups = append(ups, up)
		r.vendors[id] = v
	}
	cfg := sourcesConfig(func(nw *common.NetworkConfig) {
		nw.Evm.ChainId = chainID
		nw.Integrity = &common.IntegrityConfig{IntegritySettings: common.IntegritySettings{
			ObserveOnly: util.BoolPtr(observeOnly),
			Checks:      map[string]*common.IntegrityCheckConfig{integrity.GetLogsEmptyGate: {Enabled: util.BoolPtr(true)}},
		}}
		nw.Failsafe = []*common.FailsafeConfig{{
			MatchMethod: "eth_getLogs",
			Retry:       &common.RetryPolicyConfig{MaxAttempts: 1},
			Consensus: &common.ConsensusPolicyConfig{
				MaxParticipants:         3,
				AgreementThreshold:      2,
				DisputeBehavior:         common.ConsensusDisputeBehaviorAcceptMostCommonValidResult,
				LowParticipantsBehavior: common.ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult,
				MaxWaitOnResult:         common.NewStaticDuration(logsProofEmptyCap),
				MaxWaitOnEmpty:          common.NewStaticDuration(logsProofEmptyCap),
				RequiredParticipants:    []*common.ConsensusRequiredParticipant{{Tag: "checked", MinAgreement: 1}},
			},
		}}
	}, ups...)
	cfg.Server.WaitBeforeShutdown = common.Duration(0).Ptr()
	srv, addr, cancel := startTestERPCServer(t, cfg)
	r.addr = addr
	t.Cleanup(func() {
		_ = srv.Shutdown(&zerolog.Logger{})
		cancel()
		if r.nw != nil {
			r.nw.wait()
		}
	})
	require.Eventually(t, func() bool {
		got, err := srv.erpc.GetNetwork(context.Background(), "test_ws", fmt.Sprintf("evm:%d", chainID))
		r.nw = got
		return err == nil && got != nil
	}, 15*time.Second, 20*time.Millisecond, "network initializes")
	chain.Start()
	chain.WaitTicks(12)
	return r
}

// call sends one request to eRPC: its result, its error and how long the
// answer took. It fails no test, so a require.Eventually condition may call
// it.
func (r *logsProofRig) call(method string, params ...interface{}) (json.RawMessage, json.RawMessage, time.Duration) {
	body, err := json.Marshal(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		return nil, json.RawMessage(err.Error()), 0
	}
	began := time.Now()
	resp, err := http.Post(fmt.Sprintf("http://%s/test_ws/evm/%d", r.addr, r.chainID), "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, json.RawMessage(err.Error()), 0
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	took := time.Since(began)
	var out struct {
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if err == nil {
		err = json.Unmarshal(raw, &out)
	}
	if err != nil {
		return nil, json.RawMessage(fmt.Sprintf("%v: %s", err, raw)), took
	}
	return out.Result, out.Error, took
}

func (r *logsProofRig) getLogs(t *testing.T, filter map[string]interface{}) (json.RawMessage, time.Duration) {
	t.Helper()
	got, rpcErr, took := r.call("eth_getLogs", filter)
	require.Empty(t, rpcErr)
	return got, took
}

func (r *logsProofRig) proved() float64 {
	return testutil.ToFloat64(telemetry.MetricLogsEmptyGateTotal.WithLabelValues("test_ws", r.nw.Label(), "proved"))
}

// head is eRPC's latest block two ticks on: every vendor holds it.
func (r *logsProofRig) head(t *testing.T) uint64 {
	t.Helper()
	r.chain.WaitTicks(2)
	got, rpcErr, _ := r.call("eth_blockNumber")
	require.Empty(t, rpcErr)
	var n hexutil.Uint64
	require.NoError(t, json.Unmarshal(got, &n))
	return uint64(n)
}

// mint halts the chain and mints one canonical block per kind at once, so
// a request names a block of the kind the test chose, not whatever tip the
// ticks reached; it waits until eRPC's evidence shows every vendor holds
// the newest. The chain resumes when the test ends.
func (r *logsProofRig) mint(t *testing.T, kinds ...chainsim.Kind) []*chainsim.Block {
	t.Helper()
	r.chain.Halt(true)
	t.Cleanup(func() { r.chain.Halt(false) })
	r.chain.Plan(kinds...)
	r.chain.Burst(len(kinds), 0)
	return r.minted(t, kinds...)
}

// minted is the top canonical blocks, one per kind and each of its kind,
// once eRPC's evidence shows every vendor holds the tip.
func (r *logsProofRig) minted(t *testing.T, kinds ...chainsim.Kind) []*chainsim.Block {
	t.Helper()
	tip := r.chain.Tip()
	blocks := make([]*chainsim.Block, len(kinds))
	for i := range blocks {
		blocks[i] = r.chain.CanonAt(tip.Number - uint64(len(kinds)-1-i))
		require.Equal(t, kinds[i], blocks[i].Kind(), "block %d", blocks[i].Number)
	}
	r.awaitHeld(t, tip.Number)
	return blocks
}

// awaitHeld waits until eRPC's evidence shows every vendor holds block n.
func (r *logsProofRig) awaitHeld(t *testing.T, n uint64) {
	t.Helper()
	require.Eventually(t, func() bool {
		held := 0
		for _, u := range r.nw.upstreamsRegistry.GetNetworkUpstreams(context.Background(), r.nw.networkId) {
			if r.nw.holdsBlock(u, int64(n)) {
				held++
			}
		}
		return held == len(r.vendors)
	}, 10*time.Second, 20*time.Millisecond, "every vendor holds block %d", n)
}

func logsProofRange(from, to uint64, address string, topic *chainsim.Hash) map[string]interface{} {
	f := map[string]interface{}{"fromBlock": hexutil.EncodeUint64(from), "toBlock": hexutil.EncodeUint64(to), "address": address}
	if topic != nil {
		f["topics"] = []interface{}{topic.Hex()}
	}
	return f
}

// On logsProofRig, a lone empty vote that the held headers prove (spec §6.4
// logs gate, consensus proof) ends the round at once; one they do not prove
// waits for a second vote, which serves the logs the fast vendor's log
// index missed. Only a header whose hash recomputes, at a height the view
// confirms, proves; through a reorg the proof follows the block the request
// names: a dropped block's hash by its own header, its height by the new
// block there. A proven vote outside the quota still waits for the quota.
func TestConsensusLogs_ProvenEmptyNeedsNoSecondVote(t *testing.T) {
	const (
		bt       = logsProofBlockTime
		slow     = logsProofSlow
		emptyCap = logsProofEmptyCap
	)
	r := newLogsProofRig(t, 56, false)
	chain, vendors, nw, call, proved := r.chain, r.vendors, r.nw, r.call, r.proved
	getLogs := func(filter map[string]interface{}) (json.RawMessage, time.Duration) {
		t.Helper()
		return r.getLogs(t, filter)
	}
	head := func() uint64 {
		t.Helper()
		return r.head(t)
	}
	// foreign matches no log of the chain: every header's bloom misses it.
	foreign := hexutil.Encode(bytes.Repeat([]byte{0xde}, 20))
	rng := logsProofRange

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
		b := r.mint(t, chainsim.KindMatching)[0]
		n := b.Number
		before := proved()
		got, took := getLogs(rng(n, n, chainsim.Addrs[0].Hex(), &chainsim.Topics[1]))
		assert.Contains(t, string(got), b.Hash.Hex(), "the logs the fast vendor's index missed are served")
		assert.GreaterOrEqual(t, took, slow, "the lone empty waited for a second vote")
		assert.Equal(t, before, proved())
	})

	t.Run("through a reorg the proof follows the block the request names", func(t *testing.T) {
		vendors["a"].Update(func(f *chainsim.Faults) { f.LogsLag = time.Minute })
		t.Cleanup(func() { vendors["a"].Update(func(f *chainsim.Faults) { f.LogsLag = 0 }) })
		dropped := r.mint(t, chainsim.KindEmpty, chainsim.KindEmpty)
		for _, d := range dropped {
			before := proved()
			got, took := getLogs(rng(d.Number, d.Number, chainsim.Addrs[0].Hex(), &chainsim.Topics[1]))
			assert.Equal(t, "[]", string(got), "empty block %d", d.Number)
			assert.Less(t, took, emptyCap, "empty block %d is proven", d.Number)
			assert.Greater(t, proved(), before)
		}

		chain.Plan(chainsim.KindMatching, chainsim.KindMatching, chainsim.KindMatching)
		chain.Reorg(2)
		renewed := r.minted(t, chainsim.KindMatching, chainsim.KindMatching, chainsim.KindMatching)
		for i, d := range dropped {
			now := renewed[i]
			require.Equal(t, d.Number, now.Number)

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

	t.Run("a header whose hash does not recompute proves nothing", func(t *testing.T) {
		vendors["a"].Update(func(f *chainsim.Faults) { f.LogsLag = time.Minute })
		t.Cleanup(func() { vendors["a"].Update(func(f *chainsim.Faults) { f.LogsLag = 0 }) })
		// Every vendor serves the block's header with a zero logsBloom: its
		// hash is the true header's, so the bloom is not the block's.
		b := chain.Append(chainsim.KindMatching, func(f map[string]json.RawMessage) {
			f["logsBloom"] = json.RawMessage(`"0x` + strings.Repeat("0", 512) + `"`)
		})
		r.awaitHeld(t, b.Number)
		before := proved()
		got, took := getLogs(map[string]interface{}{"blockHash": b.Hash.Hex(), "address": chainsim.Addrs[0].Hex(), "topics": []interface{}{chainsim.Topics[1].Hex()}})
		assert.Contains(t, string(got), b.Hash.Hex(), "the slow vendors' logs are served")
		assert.GreaterOrEqual(t, took, slow, "the lone empty waited for a second vote")
		assert.Equal(t, before, proved())
	})

	t.Run("a head pin one vendor backs proves nothing", func(t *testing.T) {
		// b and c serve block n only after the first call's miss retry,
		// which waits up to W for a holder, has ended.
		late := 3*bt + health.FreshnessWindow(bt) + 2*time.Second
		for _, id := range []string{"b", "c"} {
			vendors[id].Update(func(f *chainsim.Faults) { f.HeadDelay = late })
		}
		t.Cleanup(func() {
			for _, id := range []string{"b", "c"} {
				vendors[id].Update(func(f *chainsim.Faults) { f.HeadDelay = 0 })
			}
		})
		chain.Halt(true)
		t.Cleanup(func() { chain.Halt(false) })
		chain.Plan(chainsim.KindEmpty)
		chain.Burst(1, 0)
		n := chain.Tip().Number
		time.Sleep(3 * bt) // vendor a alone serves block n
		before := proved()
		// The round may end on a's vote or in a dispute; never on the proof.
		call("eth_getLogs", rng(n, n, foreign, nil))
		assert.Equal(t, before, proved(), "block %d has one vote", n)

		// Vendors b and c serve block n too, once eRPC's evidence shows it:
		// before that the round skips them and a's lone vote wins as a low
		// participant count, unproven.
		require.Eventually(t, func() bool {
			held := 0
			for _, u := range nw.upstreamsRegistry.GetNetworkUpstreams(context.Background(), nw.networkId) {
				if nw.holdsBlock(u, int64(n)) {
					held++
				}
			}
			return held == len(vendors)
		}, 2*late, 20*time.Millisecond, "vendors b and c hold block %d", n)
		before = proved()
		got, took := getLogs(rng(n, n, foreign, nil))
		assert.Equal(t, "[]", string(got))
		assert.Less(t, took, emptyCap, "block %d has three votes", n)
		assert.Greater(t, proved(), before)
	})

	t.Run("a proven empty vote outside the quota waits for the quota", func(t *testing.T) {
		// Vendor b, which no quota counts, answers first; vendor a is slow.
		vendors["a"].Update(func(f *chainsim.Faults) { f.SlowReceipts = slow })
		vendors["b"].Update(func(f *chainsim.Faults) { f.SlowReceipts = 0 })
		t.Cleanup(func() {
			vendors["a"].Update(func(f *chainsim.Faults) { f.SlowReceipts = 0 })
			vendors["b"].Update(func(f *chainsim.Faults) { f.SlowReceipts = 2 * slow })
		})
		n := r.mint(t, chainsim.KindEmpty)[0].Number
		got, took := getLogs(rng(n, n, chainsim.Addrs[0].Hex(), nil))
		assert.Equal(t, "[]", string(got))
		assert.GreaterOrEqual(t, took, slow, "vendor b's proven empty waited for vendor a or c")
	})
}

// A lone empty vote on an empty block waits for a second vote when no
// proof may decide it: on Aurora, whose block hash commits the chain id
// and number alone, a header that hashes right proves neither its empty
// root nor its gasUsed; on Polygon PoS, whose state-sync logs before
// PIP-74 enter neither bloom nor roots, a zero bloom proves no empty; a
// chain no profile characterises proves nothing; under observeOnly the
// proof is a verdict that must not touch the response.
func TestConsensusLogs_EmptyBlockUnprovenWaitsForSecondVote(t *testing.T) {
	cases := []struct {
		name        string
		chainID     int64
		observeOnly bool
	}{
		{"a hash that commits no field", 1313161554, false},
		{"a bloom that misses state-sync logs", 137, false},
		{"an uncharacterised chain", 123, false},
		{"observeOnly", 56, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newLogsProofRig(t, tc.chainID, tc.observeOnly)
			n := r.mint(t, chainsim.KindEmpty)[0].Number
			before := r.proved()
			got, took := r.getLogs(t, logsProofRange(n, n, chainsim.Addrs[0].Hex(), &chainsim.Topics[1]))
			assert.Equal(t, "[]", string(got))
			assert.GreaterOrEqual(t, took, logsProofSlow, "the lone empty waited for vendor c's vote")
			assert.Equal(t, before, r.proved())
		})
	}
}
