package evm

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/erpc/erpc/architecture/evm/logfilter"
	"github.com/erpc/erpc/mesh"
	"github.com/erpc/erpc/mesh/discovery"
	"github.com/erpc/erpc/mesh/transport"
	"github.com/erpc/erpc/mesh/transport/direct"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func zeroBloomHex() string {
	return "0x" + hex.EncodeToString(make([]byte, logfilter.BloomLen))
}

func testHeaderWithBloom(n uint64, hash, parent, bloomHex string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(
		`{"number":"0x%x","hash":"%s","parentHash":"%s","timestamp":"0x%x","logsBloom":"%s"}`,
		n, hash, parent, 1_700_000_000+n, bloomHex,
	))
}

type namedLogOnlyNet struct {
	logOnlyNetwork
	proj string
	id   string
}

func (n *namedLogOnlyNet) ProjectId() string { return n.proj }
func (n *namedLogOnlyNet) Id() string        { return n.id }
func (n *namedLogOnlyNet) Label() string     { return n.id }

func TestChainTracker_HeldAnswersLocalAndPeerMeshZstd(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lg := zerolog.Nop()

	// Spin up 2 real direct HTTP/2 mesh nodes (Pod A and Pod B) with zero Redis.
	discA := discovery.NewStaticDiscoverer(nil)
	discB := discovery.NewStaticDiscoverer(nil)

	trA, err := direct.New(direct.Options{
		Self:           discovery.Peer{ID: "pod-a", Region: "us-east-1"},
		Listen:         "127.0.0.1:0",
		Discoverer:     discA,
		RequestTimeout: 25 * time.Millisecond,
	})
	require.NoError(t, err)
	trB, err := direct.New(direct.Options{
		Self:           discovery.Peer{ID: "pod-b", Region: "us-east-1"},
		Listen:         "127.0.0.1:0",
		Discoverer:     discB,
		RequestTimeout: 25 * time.Millisecond,
	})
	require.NoError(t, err)

	mA, err := mesh.New(mesh.Options{Transport: trA, Logger: &lg})
	require.NoError(t, err)
	mB, err := mesh.New(mesh.Options{Transport: trB, Logger: &lg})
	require.NoError(t, err)
	require.NoError(t, mA.Start(ctx))
	require.NoError(t, mB.Start(ctx))
	defer mA.Close()
	defer mB.Close()

	peers := []discovery.Peer{mA.Self(), mB.Self()}
	discA.Update(peers)
	discB.Update(peers)
	require.Eventually(t, func() bool {
		return len(mA.Peers(transport.ScopeRegion)) == 1 && len(mB.Peers(transport.ScopeRegion)) == 1
	}, time.Second, 5*time.Millisecond)

	hubA := NewReceiptMeshHub(mA, transport.ScopeRegion, time.Minute)
	hubB := NewReceiptMeshHub(mB, transport.ScopeRegion, time.Minute)

	netA := &namedLogOnlyNet{proj: "main", id: "evm:1"}
	netB := &namedLogOnlyNet{proj: "main", id: "evm:1"}
	tA := StartChainTrackers(ctx, netA)
	tB := StartChainTrackers(ctx, netB)
	hubA.RegisterTracker("main", "evm:1", tA)
	hubB.RegisterTracker("main", "evm:1", tB)

	// Both pods pin blocks 100 and 101; block 101 has an all-zero logsBloom (proves 0 logs!).
	h99 := testHash("aa", 99)
	h100 := testHash("aa", 100)
	h101 := testHash("aa", 101)

	nonZeroBloom := "0x" + "01" + hex.EncodeToString(make([]byte, logfilter.BloomLen-1))
	for _, trk := range []*ChainTracker{tA, tB} {
		trk.Observe("u1", testHeaderWithBloom(100, h100, h99, nonZeroBloom), true)
		trk.Observe("u1", testHeaderWithBloom(101, h101, h100, zeroBloomHex()), true)
		trk.Sync(ctx)
	}

	// Only Pod A holds full receipts for block 100 (containing tx1 + 1 log from addr1).
	tx1 := testHash("11", 1)
	addr1 := "0x000000000000000000000000000000000000abcd"
	topic0 := testHash("22", 7)
	receipts100 := json.RawMessage(fmt.Sprintf(`[{
		"blockHash": "%s",
		"blockNumber": "0x64",
		"transactionHash": "%s",
		"transactionIndex": "0x0",
		"logsBloom": "%s",
		"logs": [{
			"address": "%s",
			"topics": ["%s"],
			"data": "0x01",
			"blockHash": "%s",
			"blockNumber": "0x64",
			"transactionHash": "%s",
			"transactionIndex": "0x0",
			"logIndex": "0x0"
		}]
	}]`, h100, tx1, nonZeroBloom, addr1, topic0, h100, tx1))

	var b100Hash [32]byte
	require.True(t, decodeHex32(h100, &b100Hash))
	parsed100, err := parseReceipts(receipts100, b100Hash, tA.heldHeader(b100Hash), false, true)
	require.NoError(t, err)
	tA.mb.put(trackerMsg{kind: msgCall, fn: func() {
		tA.holdReceipts(parsed100, "u1")
	}})
	tA.Sync(ctx)

	// 1. Pod A answers locally for eth_getBlockReceipts, eth_getTransactionReceipt, and eth_getLogs.
	raw, src, ok := tA.HeldBlockReceipts(ctx, "0x64", false)
	require.True(t, ok)
	require.Equal(t, "local", src)
	require.Contains(t, string(raw), tx1)

	txRaw, ok := tA.HeldTxReceipt(tx1)
	require.True(t, ok)
	require.Contains(t, string(txRaw), tx1)

	// Unknown tx NEVER synthesizes null — returns ok=false to fall through.
	_, ok = tA.HeldTxReceipt(testHash("99", 9))
	require.False(t, ok)

	// Block 101 has zero logsBloom -> proven empty with 0 receipts fetched!
	f101 := logfilter.Parse([]any{map[string]any{"blockHash": h101, "address": addr1}})
	logs101, src, ok := tB.HeldLogs(ctx, f101, false)
	require.True(t, ok)
	require.Equal(t, "bloom_empty", src)
	require.Equal(t, "[]", string(logs101))

	// 2. Pod B has NO local receipts for block 100 -> pulls from Pod A over direct HTTP/2 mesh!
	// Wait briefly for Pod A's async availability hint to arrive on Pod B.
	time.Sleep(20 * time.Millisecond)

	rawB, srcB, okB := tB.HeldBlockReceipts(ctx, "0x64", true)
	require.True(t, okB)
	require.Equal(t, "peer", srcB)
	require.Contains(t, string(rawB), tx1)

	// Pod B stored the verified peer receipts asynchronously -> subsequent read hits "local"!
	tB.Sync(ctx)
	_, srcB2, okB2 := tB.HeldBlockReceipts(ctx, h100, false)
	require.True(t, okB2)
	require.Equal(t, "local", srcB2)

	// Pod B answers multi-block range [100..101] combining local receipts (100) + bloom_empty (101)!
	fRange := logfilter.Parse([]any{map[string]any{
		"fromBlock": "0x64",
		"toBlock":   "0x65",
		"address":   addr1,
		"topics":    []any{topic0},
	}})
	logsRange, _, okRange := tB.HeldLogs(ctx, fRange, true)
	require.True(t, okRange)
	require.Contains(t, string(logsRange), topic0)

	// Partial range [99..101] where 99 is NOT pinned MUST return ok=false (never partial logs!).
	fPartial := logfilter.Parse([]any{map[string]any{"fromBlock": "0x63", "toBlock": "0x65"}})
	_, _, okPartial := tB.HeldLogs(ctx, fPartial, true)
	require.False(t, okPartial)
}

func TestReceiptMeshHub_RejectsCorruptedPeerReceipts(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lg := zerolog.Nop()

	discBad := discovery.NewStaticDiscoverer(nil)
	discGood := discovery.NewStaticDiscoverer(nil)
	trBad, err := direct.New(direct.Options{Self: discovery.Peer{ID: "bad-peer", Region: "us-east-1"}, Listen: "127.0.0.1:0", Discoverer: discBad})
	require.NoError(t, err)
	trGood, err := direct.New(direct.Options{Self: discovery.Peer{ID: "good-peer", Region: "us-east-1"}, Listen: "127.0.0.1:0", Discoverer: discGood, RequestTimeout: 25 * time.Millisecond})
	require.NoError(t, err)
	mBad, err := mesh.New(mesh.Options{Transport: trBad, Logger: &lg})
	require.NoError(t, err)
	mGood, err := mesh.New(mesh.Options{Transport: trGood, Logger: &lg})
	require.NoError(t, err)
	require.NoError(t, mBad.Start(ctx))
	require.NoError(t, mGood.Start(ctx))
	defer mBad.Close()
	defer mGood.Close()

	all := []discovery.Peer{mBad.Self(), mGood.Self()}
	discBad.Update(all)
	discGood.Update(all)
	require.Eventually(t, func() bool {
		return len(mGood.Peers(transport.ScopeRegion)) == 1
	}, time.Second, 5*time.Millisecond)

	// Bad peer serves forged receipts naming the wrong blockHash.
	wrongHash := testHash("ff", 999)
	trBad.RegisterStore(chainReceiptsNamespace, func(_ context.Context, _ string) ([]byte, bool, error) {
		return []byte(fmt.Sprintf(`[{"blockHash":"%s","blockNumber":"0x64","logs":[]}]`, wrongHash)), true, nil
	}, nil)

	hubGood := NewReceiptMeshHub(mGood, transport.ScopeRegion, time.Minute)
	netGood := &namedLogOnlyNet{proj: "main", id: "evm:1"}
	tGood := StartChainTrackers(ctx, netGood)
	hubGood.RegisterTracker("main", "evm:1", tGood)

	h99 := testHash("bb", 99)
	h100 := testHash("bb", 100)
	tGood.Observe("u1", testHeaderWithBloom(100, h100, h99, zeroBloomHex()), true)
	tGood.Sync(ctx)

	// Good peer MUST reject the forged receipts from bad-peer.
	var b100 [32]byte
	require.True(t, decodeHex32(h100, &b100))
	r, _, hit := hubGood.PullReceipts(ctx, "main", "evm:1", b100, tGood.heldHeader(b100), tGood.fetch.bloom, false)
	require.False(t, hit)
	require.Nil(t, r)
}
