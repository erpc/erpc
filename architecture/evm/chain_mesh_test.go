package evm

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/architecture/evm/logfilter"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/mesh"
	"github.com/erpc/erpc/mesh/discovery"
	"github.com/erpc/erpc/mesh/transport"
	"github.com/erpc/erpc/mesh/transport/direct"
	redistransport "github.com/erpc/erpc/mesh/transport/redis"
	"github.com/erpc/erpc/telemetry"
	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	gethtypes "github.com/ethereum/go-ethereum/core/types"
	gethtrie "github.com/ethereum/go-ethereum/trie"
	"github.com/prometheus/client_golang/prometheus/testutil"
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

// buildVerifiedBlockAndReceipts constructs a real RLP-hash-verified Ethereum
// header and matching JSON-RPC receipt array whose MPT receiptsRoot and
// logsBloom match cryptographically.
func buildVerifiedBlockAndReceipts(
	t *testing.T,
	number uint64,
	parentHash gethcommon.Hash,
	txHash gethcommon.Hash,
	addr gethcommon.Address,
	topic0 gethcommon.Hash,
	logData []byte,
	withReceipts bool,
) (headerJSON json.RawMessage, blockHashHex string, receiptsJSON json.RawMessage) {
	t.Helper()

	var rcpts gethtypes.Receipts
	var blockBloom gethtypes.Bloom
	var receiptsRoot gethcommon.Hash

	if withReceipts {
		rcpt := &gethtypes.Receipt{
			Type:              gethtypes.DynamicFeeTxType,
			Status:            gethtypes.ReceiptStatusSuccessful,
			CumulativeGasUsed: 21000,
			Logs: []*gethtypes.Log{
				{
					Address: addr,
					Topics:  []gethcommon.Hash{topic0},
					Data:    logData,
				},
			},
		}
		rcpt.Bloom = gethtypes.CreateBloom(rcpt)
		blockBloom = rcpt.Bloom
		rcpts = gethtypes.Receipts{rcpt}
		receiptsRoot = gethtypes.DeriveSha(rcpts, gethtrie.NewStackTrie(nil))
	} else {
		receiptsRoot = gethtypes.EmptyReceiptsHash
	}

	txRoot := gethtypes.EmptyTxsHash
	if withReceipts {
		txRoot = gethcommon.HexToHash("0x1111111111111111111111111111111111111111111111111111111111111111")
	}

	hdr := &gethtypes.Header{
		ParentHash:  parentHash,
		UncleHash:   gethtypes.EmptyUncleHash,
		Coinbase:    gethcommon.Address{},
		Root:        gethtypes.EmptyRootHash,
		TxHash:      txRoot,
		ReceiptHash: receiptsRoot,
		Bloom:       blockBloom,
		Difficulty:  big.NewInt(0),
		Number:      new(big.Int).SetUint64(number),
		GasLimit:    30_000_000,
		GasUsed:     21000,
		Time:        1_700_000_000 + number,
		Extra:       []byte{},
		MixDigest:   gethcommon.Hash{},
		Nonce:       gethtypes.BlockNonce{},
		BaseFee:     big.NewInt(1_000_000_000),
	}
	if !withReceipts {
		hdr.GasUsed = 0
	}
	bHash := hdr.Hash()
	blockHashHex = strings.ToLower(bHash.Hex())

	hdrMap := map[string]any{
		"number":           hexutil.EncodeUint64(number),
		"hash":             blockHashHex,
		"parentHash":       strings.ToLower(hdr.ParentHash.Hex()),
		"sha3Uncles":       strings.ToLower(hdr.UncleHash.Hex()),
		"miner":            strings.ToLower(hdr.Coinbase.Hex()),
		"stateRoot":        strings.ToLower(hdr.Root.Hex()),
		"transactionsRoot": strings.ToLower(hdr.TxHash.Hex()),
		"receiptsRoot":     strings.ToLower(hdr.ReceiptHash.Hex()),
		"logsBloom":        hexutil.Encode(hdr.Bloom[:]),
		"difficulty":       hexutil.EncodeBig(hdr.Difficulty),
		"gasLimit":         hexutil.EncodeUint64(hdr.GasLimit),
		"gasUsed":          hexutil.EncodeUint64(hdr.GasUsed),
		"timestamp":        hexutil.EncodeUint64(hdr.Time),
		"extraData":        hexutil.Encode(hdr.Extra),
		"mixHash":          strings.ToLower(hdr.MixDigest.Hex()),
		"nonce":            hexutil.Encode(hdr.Nonce[:]),
		"baseFeePerGas":    hexutil.EncodeBig(hdr.BaseFee),
	}
	if withReceipts {
		hdrMap["transactions"] = []string{strings.ToLower(txHash.Hex())}
	} else {
		hdrMap["transactions"] = []string{}
	}
	var err error
	headerJSON, err = json.Marshal(hdrMap)
	require.NoError(t, err)

	if !withReceipts {
		return headerJSON, blockHashHex, json.RawMessage("[]")
	}

	rcptObj := map[string]any{
		"type":              hexutil.EncodeUint64(uint64(rcpts[0].Type)),
		"status":            hexutil.EncodeUint64(rcpts[0].Status),
		"cumulativeGasUsed": hexutil.EncodeUint64(rcpts[0].CumulativeGasUsed),
		"gasUsed":           hexutil.EncodeUint64(21000),
		"blockHash":         blockHashHex,
		"blockNumber":       hexutil.EncodeUint64(number),
		"transactionHash":   strings.ToLower(txHash.Hex()),
		"transactionIndex":  "0x0",
		"logsBloom":         hexutil.Encode(rcpts[0].Bloom[:]),
		"logs": []map[string]any{
			{
				"address":          strings.ToLower(addr.Hex()),
				"topics":           []string{strings.ToLower(topic0.Hex())},
				"data":             hexutil.Encode(logData),
				"blockHash":        blockHashHex,
				"blockNumber":      hexutil.EncodeUint64(number),
				"transactionHash":  strings.ToLower(txHash.Hex()),
				"transactionIndex": "0x0",
				"logIndex":         "0x0",
				"removed":          false,
			},
		},
	}
	receiptsJSON, err = json.Marshal([]map[string]any{rcptObj})
	require.NoError(t, err)
	return headerJSON, blockHashHex, receiptsJSON
}

type namedLogOnlyNet struct {
	logOnlyNetwork
	proj string
	id   string
}

func (n *namedLogOnlyNet) ProjectId() string { return n.proj }
func (n *namedLogOnlyNet) Id() string        { return n.id }
func (n *namedLogOnlyNet) Label() string     { return n.id }

func TestChainTracker_HeldAnswersLocalPeerReorgAndNoMemo(t *testing.T) {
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
	hubA.SetPullBudget(250 * time.Millisecond)
	hubB.SetPullBudget(250 * time.Millisecond)

	netA := &namedLogOnlyNet{proj: "main", id: "evm:1"}
	netB := &namedLogOnlyNet{proj: "main", id: "evm:1"}
	tA := StartChainTrackers(ctx, netA)
	tB := StartChainTrackers(ctx, netB)
	tA.SetServeHeldAnswers(true)
	tB.SetServeHeldAnswers(true)
	hubA.RegisterTracker("main", "evm:1", tA)
	hubB.RegisterTracker("main", "evm:1", tB)

	// Build real hash-verified blocks 100 (with tx1 + 1 log) and 101 (empty bloom).
	parent99 := gethcommon.HexToHash(testHash("aa", 99))
	tx1Hash := gethcommon.HexToHash(testHash("11", 1))
	tx1 := strings.ToLower(tx1Hash.Hex())
	addr1 := gethcommon.HexToAddress("0x000000000000000000000000000000000000abcd")
	topic0Hash := gethcommon.HexToHash(testHash("22", 7))
	topic0 := strings.ToLower(topic0Hash.Hex())

	hdr100, h100, receipts100 := buildVerifiedBlockAndReceipts(t, 100, parent99, tx1Hash, addr1, topic0Hash, []byte{0x01}, true)
	hdr101, h101, _ := buildVerifiedBlockAndReceipts(t, 101, gethcommon.HexToHash(h100), gethcommon.Hash{}, gethcommon.Address{}, gethcommon.Hash{}, nil, false)

	for _, trk := range []*ChainTracker{tA, tB} {
		trk.Observe("u1", hdr100, true)
		trk.Observe("u1", hdr101, true)
		trk.Sync(ctx)
	}

	// Only Pod A holds full receipts for block 100.
	var b100Hash [32]byte
	require.True(t, decodeHex32(h100, &b100Hash))
	parsed100, err := parseReceipts(receipts100, b100Hash, tA.heldHeader(b100Hash), false, true)
	require.NoError(t, err)
	tA.mb.put(trackerMsg{kind: msgCall, fn: func() {
		tA.holdReceipts(parsed100, "u1")
	}})
	tA.Sync(ctx)

	// 1. Pod A answers locally for eth_getBlockReceipts (including requireCanonical), eth_getTransactionReceipt, and eth_getLogs.
	raw, src, ok := tA.HeldBlockReceipts(ctx, "0x64", false)
	require.True(t, ok)
	require.Equal(t, "local", src)
	require.Contains(t, string(raw), tx1)

	rawCan, srcCan, okCan := tA.HeldBlockReceipts(ctx, h100, true)
	require.True(t, okCan)
	require.Equal(t, "local", srcCan)
	require.Contains(t, string(rawCan), tx1)

	txRaw, ok := tA.HeldTxReceipt(tx1)
	require.True(t, ok)
	require.Contains(t, string(txRaw), tx1)

	// Unknown tx NEVER synthesizes null — returns ok=false to fall through.
	_, ok = tA.HeldTxReceipt(testHash("99", 9))
	require.False(t, ok)

	// Block 101 has zero logsBloom -> proven empty with 0 receipts fetched!
	f101 := logfilter.Parse([]any{map[string]any{"blockHash": h101, "address": strings.ToLower(addr1.Hex())}})
	logs101, src, ok := tB.HeldLogs(ctx, f101, false)
	require.True(t, ok)
	require.Equal(t, "bloom_empty", src)
	require.Equal(t, "[]", string(logs101))

	// 2. Pod B has NO local receipts for block 100 -> pulls from Pod A over direct HTTP/2 mesh
	// for eth_getLogs, cryptographically verifies receiptsRoot + RawTransactions, and reconstructs
	// canonical log-only records (fromLogs=true).
	time.Sleep(20 * time.Millisecond)

	// Verbatim eth_getBlockReceipts on Pod B MUST NOT serve unauthenticated peer RPC receipt fields.
	_, _, okBlockRcptPeer := tB.HeldBlockReceipts(ctx, "0x64", false)
	require.False(t, okBlockRcptPeer, "peer receipts must not serve unauthenticated verbatim eth_getBlockReceipts fields")

	// eth_getLogs on Pod B pulls from Pod A, verifies receiptsRoot + RawTransactions, and answers from "peer"!
	f100 := logfilter.Parse([]any{map[string]any{"blockHash": h100, "address": strings.ToLower(addr1.Hex()), "topics": []any{topic0}}})
	logsB100, srcB, okB := tB.HeldLogs(ctx, f100, true)
	require.True(t, okB)
	require.Equal(t, "peer", srcB)
	require.Contains(t, string(logsB100), tx1)
	require.Contains(t, string(logsB100), topic0)

	// Pod B stored the verified peer logs asynchronously -> subsequent read hits "local"!
	tB.Sync(ctx)
	logsB100Local, srcB2, okB2 := tB.HeldLogs(ctx, f100, false)
	require.True(t, okB2)
	require.Equal(t, "local", srcB2)
	require.Contains(t, string(logsB100Local), topic0)

	// 3. One-off HTTP HeldLogs queries MUST NOT memoize filter keys in r.matches.
	for i := 0; i < 40; i++ {
		distinctAddr := fmt.Sprintf("0x%040x", i+1)
		f := logfilter.Parse([]any{map[string]any{"blockHash": h100, "address": distinctAddr}})
		_, _, hit := tB.HeldLogs(ctx, f, false)
		require.True(t, hit)
	}
	heldB100 := tB.heldReceiptsOf(b100Hash)
	require.NotNil(t, heldB100)
	memoCount := 0
	heldB100.matches.Range(func(_, _ any) bool {
		memoCount++
		return true
	})
	require.Equal(t, 0, memoCount, "HTTP HeldLogs queries must not grow per-block r.matches memo")

	// Pod B answers multi-block range [100..101] combining local receipts (100) + bloom_empty (101)!
	fRange := logfilter.Parse([]any{map[string]any{
		"fromBlock": "0x64",
		"toBlock":   "0x65",
		"address":   strings.ToLower(addr1.Hex()),
		"topics":    []any{topic0},
	}})
	logsRange, _, okRange := tB.HeldLogs(ctx, fRange, true)
	require.True(t, okRange)
	require.Contains(t, string(logsRange), topic0)

	// Partial range [99..101] where 99 is NOT pinned MUST return ok=false (never partial logs!).
	fPartial := logfilter.Parse([]any{map[string]any{"fromBlock": "0x63", "toBlock": "0x65"}})
	_, _, okPartial := tB.HeldLogs(ctx, fPartial, true)
	require.False(t, okPartial)

	// 4. Reorg orphan safety: reorg block 100 on Pod A to an alternate canonical branch.
	// Orphaned block 100 receipts remain held for blockHash readers, but HeldTxReceipt MUST fall through!
	txAlt := gethcommon.HexToHash(testHash("33", 2))
	hdr100Alt, h100Alt, _ := buildVerifiedBlockAndReceipts(t, 100, parent99, txAlt, addr1, topic0Hash, []byte{0x99}, true)
	hdr101Alt, h101Alt, _ := buildVerifiedBlockAndReceipts(t, 101, gethcommon.HexToHash(h100Alt), gethcommon.Hash{}, gethcommon.Address{}, gethcommon.Hash{}, nil, false)
	hdr102Alt, _, _ := buildVerifiedBlockAndReceipts(t, 102, gethcommon.HexToHash(h101Alt), gethcommon.Hash{}, gethcommon.Address{}, gethcommon.Hash{}, nil, false)
	tA.Observe("u1", hdr100Alt, true)
	tA.Observe("u1", hdr101Alt, true)
	tA.Observe("u1", hdr102Alt, true)
	tA.Sync(ctx)

	pin100, pinned := tA.View().PinAt(100)
	require.True(t, pinned)
	require.NotEqual(t, b100Hash, pin100.Hash, "block 100 must have reorged to alternate hash")
	_, okOrphanTx := tA.HeldTxReceipt(tx1)
	require.False(t, okOrphanTx, "HeldTxReceipt must not serve a transaction receipt from an orphaned block")

	// Object-form eth_getBlockReceipts with requireCanonical: true MUST miss after reorg,
	// while requireCanonical: false by explicit blockHash still serves retained orphan receipts.
	_, _, okOrphanCanon := tA.HeldBlockReceipts(ctx, h100, true)
	require.False(t, okOrphanCanon, "requireCanonical: true must not serve receipts from an orphaned block")
	_, _, okOrphanHash := tA.HeldBlockReceipts(ctx, h100, false)
	require.True(t, okOrphanHash, "non-canonical blockHash lookup may still serve retained orphan receipts")
}

func TestReceiptMeshHub_RejectsTamperedReceiptsAndUnverifiedHeaders(t *testing.T) {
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

	parent99 := gethcommon.HexToHash(testHash("bb", 99))
	tx1 := gethcommon.HexToHash(testHash("44", 1))
	addr1 := gethcommon.HexToAddress("0x000000000000000000000000000000000000abcd")
	topic0 := gethcommon.HexToHash(testHash("55", 7))

	// Valid block 100 header has log data = 0x01; malicious peer swaps log data to 0x02
	// while keeping blockHash, blockNumber, txHash, txIndex, logIndex, AND logsBloom IDENTICAL!
	hdr100, h100, validReceipts100 := buildVerifiedBlockAndReceipts(t, 100, parent99, tx1, addr1, topic0, []byte{0x01}, true)
	tamperedReceipts100 := json.RawMessage(strings.Replace(string(validReceipts100), `"data":"0x01"`, `"data":"0x02"`, 1))
	require.NotEqual(t, string(validReceipts100), string(tamperedReceipts100))

	trBad.RegisterStore(chainReceiptsNamespace, func(_ context.Context, _ string) ([]byte, bool, error) {
		return tamperedReceipts100, true, nil
	}, nil)

	hubGood := NewReceiptMeshHub(mGood, transport.ScopeRegion, time.Minute)
	netGood := &namedLogOnlyNet{proj: "main", id: "evm:1"}
	tGood := StartChainTrackers(ctx, netGood)
	hubGood.RegisterTracker("main", "evm:1", tGood)

	tGood.Observe("u1", hdr100, true)
	tGood.Sync(ctx)

	// 1. Even with matching blockHash and logsBloom, altered log data breaks receiptsRoot -> REJECTED!
	var b100 [32]byte
	require.True(t, decodeHex32(h100, &b100))
	r, _, hit := hubGood.PullReceipts(ctx, "main", "evm:1", b100, tGood.heldHeader(b100), tGood.fetch.bloom, false)
	require.False(t, hit, "tampered receipt payload with matching blockHash and bloom must be rejected via receiptsRoot")
	require.Nil(t, r)

	// 2. Unverified (synthetic-hash) local header must fail closed and never accept peer receipts.
	hFake := testHash("cc", 200)
	tGood.Observe("u1", testHeaderWithBloom(200, hFake, h100, zeroBloomHex()), true)
	tGood.Sync(ctx)
	var b200 [32]byte
	require.True(t, decodeHex32(hFake, &b200))
	trBad.RegisterStore(chainReceiptsNamespace, func(_ context.Context, _ string) ([]byte, bool, error) {
		return []byte("[]"), true, nil
	}, nil)
	rUnv, _, hitUnv := hubGood.PullReceipts(ctx, "main", "evm:1", b200, tGood.heldHeader(b200), tGood.fetch.bloom, false)
	require.False(t, hitUnv, "unverified header must not accept peer receipts")
	require.Nil(t, rUnv)

	// 3. Wall-clock deadline enforcement: a slow peer stalling past ctx's 10ms deadline must
	// abort cleanly within the wall-clock cap and never return a late hit.
	trBad.RegisterStore(chainReceiptsNamespace, func(sctx context.Context, _ string) ([]byte, bool, error) {
		select {
		case <-time.After(80 * time.Millisecond):
			return validReceipts100, true, nil
		case <-sctx.Done():
			return nil, false, sctx.Err()
		}
	}, nil)
	tightCtx, cancelTight := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancelTight()
	startTight := time.Now()
	rExp, _, hitExp := hubGood.PullReceipts(tightCtx, "main", "evm:1", b100, tGood.heldHeader(b100), tGood.fetch.bloom, false)
	require.False(t, hitExp, "timed-out pull must not return a hit")
	require.Nil(t, rExp)
	require.Less(t, time.Since(startTight), 35*time.Millisecond, "PullReceipts must honor wall-clock deadline")

	// 4. Malformed null log entry (`"logs":[null]`) must fail closed without panicking in CreateBloom.
	nullLogReceipts := json.RawMessage(fmt.Sprintf(`[{
		"type":"0x2","status":"0x1","cumulativeGasUsed":"0x5208","gasUsed":"0x5208",
		"blockHash":"%s","blockNumber":"0x64","transactionHash":"%s","transactionIndex":"0x0",
		"logsBloom":"%s","logs":[null]
	}]`, h100, strings.ToLower(tx1.Hex()), zeroBloomHex()))
	trBad.RegisterStore(chainReceiptsNamespace, func(_ context.Context, _ string) ([]byte, bool, error) {
		return nullLogReceipts, true, nil
	}, nil)
	rNullLog, _, hitNullLog := hubGood.PullReceipts(ctx, "main", "evm:1", b100, tGood.heldHeader(b100), tGood.fetch.bloom, false)
	require.False(t, hitNullLog, "receipt with null log pointer must be rejected without panicking")
	require.Nil(t, rNullLog)
}

type orderedRedisBackend struct {
	mu       sync.Mutex
	setDelay time.Duration
	kv       map[string][]byte
	subs     map[string][]chan []byte
}

func (b *orderedRedisBackend) Get(_ context.Context, _, part, key string, _ interface{}) ([]byte, error) {
	b.mu.Lock()
	v, ok := b.kv[part+":"+key]
	b.mu.Unlock()
	if !ok {
		return nil, common.NewErrRecordNotFound(part, key, "ordered-redis")
	}
	return append([]byte(nil), v...), nil
}
func (b *orderedRedisBackend) Set(_ context.Context, part, key string, val []byte, _ *time.Duration) error {
	if b.setDelay > 0 {
		time.Sleep(b.setDelay)
	}
	b.mu.Lock()
	b.kv[part+":"+key] = append([]byte(nil), val...)
	b.mu.Unlock()
	return nil
}
func (b *orderedRedisBackend) PublishRaw(_ context.Context, ch string, payload []byte) error {
	b.mu.Lock()
	for _, sub := range b.subs[ch] {
		select {
		case sub <- append([]byte(nil), payload...):
		default:
		}
	}
	b.mu.Unlock()
	return nil
}
func (b *orderedRedisBackend) SubscribeRaw(_ context.Context, ch string) (<-chan []byte, func(), error) {
	c := make(chan []byte, 16)
	b.mu.Lock()
	b.subs[ch] = append(b.subs[ch], c)
	b.mu.Unlock()
	var once sync.Once
	return c, func() {
		once.Do(func() {
			b.mu.Lock()
			list := b.subs[ch]
			for i, sub := range list {
				if sub == c {
					b.subs[ch] = append(list[:i], list[i+1:]...)
					break
				}
			}
			close(c)
			b.mu.Unlock()
		})
	}, nil
}
func (b *orderedRedisBackend) TryAcquireHeadLease(_ context.Context, _, _ string, _ time.Duration) (bool, error) {
	return true, nil
}

func TestReceiptMeshHub_RedisNotifyPublishesAvailOnlyAfterStorePut(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lg := zerolog.Nop()

	backend := &orderedRedisBackend{
		setDelay: 30 * time.Millisecond,
		kv:       make(map[string][]byte),
		subs:     make(map[string][]chan []byte),
	}
	trOwner, err := redistransport.New(redistransport.Options{Self: discovery.Peer{ID: "redis-owner", Region: "us-east-1"}, Backend: backend})
	require.NoError(t, err)
	trWaiter, err := redistransport.New(redistransport.Options{Self: discovery.Peer{ID: "redis-waiter", Region: "us-east-1"}, Backend: backend})
	require.NoError(t, err)
	mOwner, err := mesh.New(mesh.Options{Transport: trOwner, Logger: &lg})
	require.NoError(t, err)
	mWaiter, err := mesh.New(mesh.Options{Transport: trWaiter, Logger: &lg})
	require.NoError(t, err)
	require.NoError(t, mOwner.Start(ctx))
	require.NoError(t, mWaiter.Start(ctx))
	defer mOwner.Close()
	defer mWaiter.Close()

	hubOwner := NewReceiptMeshHub(mOwner, transport.ScopeRegion, time.Minute)
	hubWaiter := NewReceiptMeshHub(mWaiter, transport.ScopeRegion, time.Minute)
	time.Sleep(25 * time.Millisecond)

	parent99 := gethcommon.HexToHash(testHash("dd", 99))
	tx1 := gethcommon.HexToHash(testHash("66", 1))
	addr1 := gethcommon.HexToAddress("0x000000000000000000000000000000000000abcd")
	topic0 := gethcommon.HexToHash(testHash("77", 7))
	hdr100, h100, receipts100 := buildVerifiedBlockAndReceipts(t, 100, parent99, tx1, addr1, topic0, []byte{0x05}, true)

	netW := &namedLogOnlyNet{proj: "main", id: "evm:1"}
	tW := StartChainTrackers(ctx, netW)
	tW.Observe("u1", hdr100, true)
	tW.Sync(ctx)
	var b100 [32]byte
	require.True(t, decodeHex32(h100, &b100))

	// Owner calls NotifyHeld asynchronously (30ms delayed Put); waiter wakes on avail and pulls immediately!
	go hubOwner.NotifyHeld(ctx, "main", "evm:1", b100, receipts100)

	wctx, wcancel := context.WithTimeout(ctx, time.Second)
	defer wcancel()
	_, woke := hubWaiter.WaitForAvail(wctx, "main", "evm:1", b100)
	require.True(t, woke)

	r, _, hit := hubWaiter.PullReceipts(ctx, "main", "evm:1", b100, tW.heldHeader(b100), tW.fetch.bloom, true)
	require.True(t, hit, "waiter waking on Redis avail must find receipts already stored by Put")
	require.NotNil(t, r)
}

type meshReceiptTestUpstream struct{ common.Upstream }

func (meshReceiptTestUpstream) Id() string                           { return "vendor-a" }
func (meshReceiptTestUpstream) ShouldHandleMethod(string) (bool, error) { return true, nil }

// meshReceiptSweepNet serves eth_getBlockReceipts for registered block hashes
// via SweepUpstreams so ChainTracker.runJob and checkTrust run end-to-end.
type meshReceiptSweepNet struct {
	logOnlyNetwork
	proj     string
	id       string
	mu       sync.Mutex
	receipts map[string]json.RawMessage // blockHash hex -> receipts JSON
	delay    map[string]time.Duration
	fetches  atomic.Int32
}

func (n *meshReceiptSweepNet) ProjectId() string { return n.proj }
func (n *meshReceiptSweepNet) Id() string        { return n.id }
func (n *meshReceiptSweepNet) Label() string     { return n.id }
func (n *meshReceiptSweepNet) EvmAllUpstreams(context.Context) []common.Upstream {
	return []common.Upstream{meshReceiptTestUpstream{}}
}

func (n *meshReceiptSweepNet) SweepUpstreams(ctx context.Context, req *common.NormalizedRequest, _ string, check func(*common.NormalizedResponse) error) (*common.NormalizedResponse, error) {
	body := string(req.Body())
	n.mu.Lock()
	var matched json.RawMessage
	var d time.Duration
	for bh, raw := range n.receipts {
		if strings.Contains(strings.ToLower(body), strings.ToLower(bh)) {
			matched = raw
			d = n.delay[bh]
			break
		}
	}
	n.mu.Unlock()
	if d > 0 {
		select {
		case <-time.After(d):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	n.fetches.Add(1)
	if len(matched) == 0 {
		return nil, fmt.Errorf("block receipts not registered in test net")
	}
	resp := common.NewNormalizedResponse().
		WithJsonRpcResponse(common.MustNewJsonRpcResponseFromBytes([]byte(`1`), matched, nil)).
		SetUpstream(meshReceiptTestUpstream{})
	return resp, check(resp)
}

func TestChainTracker_HeldLogs_NonZeroBloomTriggersTrustCheck(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	parent99 := gethcommon.HexToHash(testHash("ee", 99))
	tx1 := gethcommon.HexToHash(testHash("81", 1))
	addrInBlock := gethcommon.HexToAddress("0x000000000000000000000000000000000000abcd")
	addrMissing := gethcommon.HexToAddress("0x000000000000000000000000000000000000dead")
	topic0 := gethcommon.HexToHash(testHash("82", 7))

	hdr100, h100, receipts100 := buildVerifiedBlockAndReceipts(t, 100, parent99, tx1, addrInBlock, topic0, []byte{0x01}, true)
	hdr101, h101, receipts101 := buildVerifiedBlockAndReceipts(t, 101, gethcommon.HexToHash(h100), tx1, addrInBlock, topic0, []byte{0x02}, true)
	hdr102, h102, receipts102 := buildVerifiedBlockAndReceipts(t, 102, gethcommon.HexToHash(h101), tx1, addrInBlock, topic0, []byte{0x03}, true)

	net := &meshReceiptSweepNet{
		proj: "main",
		id:   "evm:1",
		receipts: map[string]json.RawMessage{
			h100: receipts100,
			h101: receipts101,
			h102: receipts102,
		},
	}
	trk := StartChainTrackers(ctx, net)
	trk.Observe("u1", hdr100, true)
	trk.Observe("u1", hdr101, true)
	trk.Sync(ctx)

	// Cold tracker (bloom not yet trusted): querying a filter that misses block 100's
	// NONZERO bloom must return miss (safe) AND trigger t.wantTrust() -> checkTrust fetch!
	fMissHash := logfilter.Parse([]any{map[string]any{"blockHash": h100, "address": strings.ToLower(addrMissing.Hex())}})
	_, _, hitCold := trk.HeldLogs(ctx, fMissHash, false)
	require.False(t, hitCold, "cold tracker without learned bloom trust must not skip nonzero bloom")
	require.Eventually(t, func() bool {
		return net.fetches.Load() > 0 && !trk.fetch.bloom.trustBusy.Load()
	}, 2*time.Second, 15*time.Millisecond, "HeldLogs missing a nonzero bloom must schedule bloom trust check via t.provesNoLogs")

	// Once bloom trust is earned, observe a fresh unheld nonzero-bloom block 102 and verify
	// a filter missing its nonzero bloom answers [] ("bloom_empty") via the range path AND
	// schedules a trust refresh when due.
	trk.Observe("u1", hdr102, true)
	trk.Sync(ctx)
	var b102 [32]byte
	require.True(t, decodeHex32(h102, &b102))
	require.Nil(t, trk.heldReceiptsOf(b102))

	trk.fetch.bloom.trusted.Store(true)
	trk.fetch.bloom.trustAt.Store(0)
	beforeFetches := net.fetches.Load()

	fRangeMiss := logfilter.Parse([]any{map[string]any{
		"fromBlock": "0x66",
		"toBlock":   "0x66",
		"address":   strings.ToLower(addrMissing.Hex()),
	}})
	raw, src, hitTrusted := trk.HeldLogs(ctx, fRangeMiss, false)
	require.True(t, hitTrusted, "trusted nonzero bloom miss must answer [] without fetching block 102 receipts")
	require.Equal(t, "bloom_empty", src)
	require.Equal(t, "[]", string(raw))
	require.Eventually(t, func() bool {
		return net.fetches.Load() > beforeFetches
	}, 2*time.Second, 15*time.Millisecond, "trusted nonzero bloom miss must refresh bloom trust when due")
}

func TestChainTracker_BackgroundReceiptOwnerDedupAndWaiterFallback(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lg := zerolog.Nop()

	discA := discovery.NewStaticDiscoverer(nil)
	discB := discovery.NewStaticDiscoverer(nil)
	trA, err := direct.New(direct.Options{Self: discovery.Peer{ID: "pod-a", Region: "us-east-1"}, Listen: "127.0.0.1:0", Discoverer: discA, RequestTimeout: 250 * time.Millisecond})
	require.NoError(t, err)
	trB, err := direct.New(direct.Options{Self: discovery.Peer{ID: "pod-b", Region: "us-east-1"}, Listen: "127.0.0.1:0", Discoverer: discB, RequestTimeout: 250 * time.Millisecond})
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

	parent99 := gethcommon.HexToHash(testHash("f1", 99))
	tx1 := gethcommon.HexToHash(testHash("f2", 1))
	addr1 := gethcommon.HexToAddress("0x000000000000000000000000000000000000abcd")
	topic0 := gethcommon.HexToHash(testHash("f3", 7))

	hdr100, h100, receipts100 := buildVerifiedBlockAndReceipts(t, 100, parent99, tx1, addr1, topic0, []byte{0x11}, true)
	hdr101, h101, receipts101 := buildVerifiedBlockAndReceipts(t, 101, gethcommon.HexToHash(h100), tx1, addr1, topic0, []byte{0x22}, true)

	netA := &meshReceiptSweepNet{
		proj:     "main",
		id:       "evm:1",
		receipts: map[string]json.RawMessage{h100: receipts100, h101: receipts101},
		delay:    map[string]time.Duration{h100: 15 * time.Millisecond},
	}
	netB := &meshReceiptSweepNet{
		proj:     "main",
		id:       "evm:1",
		receipts: map[string]json.RawMessage{h100: receipts100, h101: receipts101},
		delay:    map[string]time.Duration{h100: 15 * time.Millisecond},
	}

	tA := StartChainTrackers(ctx, netA)
	tB := StartChainTrackers(ctx, netB)
	hubA := NewReceiptMeshHub(mA, transport.ScopeRegion, time.Minute)
	hubB := NewReceiptMeshHub(mB, transport.ScopeRegion, time.Minute)
	hubA.SetPullBudget(250 * time.Millisecond)
	hubB.SetPullBudget(250 * time.Millisecond)
	hubA.RegisterTracker("main", "evm:1", tA)
	hubB.RegisterTracker("main", "evm:1", tB)

	for _, trk := range []*ChainTracker{tA, tB} {
		trk.Observe("u1", hdr100, true)
		trk.Observe("u1", hdr101, true)
		trk.Sync(ctx)
	}

	// 1. Deduplication: both trackers start background receipt jobs for the SAME
	// initially unheld block 100. The HRW owner fetches upstream once and notifies avail;
	// the non-owner wakes, pulls verified receipts over HTTP/2, and makes 0 upstream calls.
	var b100, b101 [32]byte
	require.True(t, decodeHex32(h100, &b100))
	require.True(t, decodeHex32(h101, &b101))

	tA.mb.put(trackerMsg{kind: msgCall, fn: func() { tA.startJob(tA.heldHeader(b100), true) }})
	tB.mb.put(trackerMsg{kind: msgCall, fn: func() { tB.startJob(tB.heldHeader(b100), true) }})

	require.Eventually(t, func() bool {
		return tA.heldReceiptsOf(b100) != nil && tB.heldReceiptsOf(b100) != nil
	}, 2*time.Second, 15*time.Millisecond, "both trackers must end up holding block 100 receipts")
	require.Equal(t, int32(1), netA.fetches.Load()+netB.fetches.Load(), "owner/waiter deduplication must issue exactly 1 upstream eth_getBlockReceipts call across both trackers")

	// 2. Fallback when no avail hint arrives: run startJob ONLY on the non-owner for
	// unheld block 101 (so the owner never fetches or sends an avail hint). The waiter
	// must time out its stagger window and fall back to fetching upstream itself.
	nonOwnerTracker := tA
	nonOwnerNet := netA
	if hubA.IsReceiptOwner(ctx, "main", "evm:1", b101) {
		nonOwnerTracker = tB
		nonOwnerNet = netB
	}
	require.False(t, nonOwnerTracker.receiptHub.Load().IsReceiptOwner(ctx, "main", "evm:1", b101))
	beforeFallback := nonOwnerNet.fetches.Load()
	nonOwnerTracker.mb.put(trackerMsg{kind: msgCall, fn: func() {
		nonOwnerTracker.startJob(nonOwnerTracker.heldHeader(b101), true)
	}})
	require.Eventually(t, func() bool {
		return nonOwnerTracker.heldReceiptsOf(b101) != nil
	}, 2*time.Second, 15*time.Millisecond, "waiter must fall back to upstream fetch when no owner avail hint arrives")
	require.Equal(t, beforeFallback+1, nonOwnerNet.fetches.Load(), "waiter fallback must fetch upstream once")

	// 3. Canonical-receipt integrity resolver boundary: on the non-owner tracker that
	// completed block 100 via peer logs (fromLogs=true), resolveReceipts via refetchedReceipts
	// MUST return unavailable rather than handing a log-only batch to receiptVsBlock!
	waiterTracker := tB
	waiterNet := netB
	if hubB.IsReceiptOwner(ctx, "main", "evm:1", b100) {
		waiterTracker = tA
		waiterNet = netA
	}
	heldPeer := waiterTracker.heldReceiptsOf(b100)
	require.NotNil(t, heldPeer)
	require.True(t, heldPeer.fromLogs, "waiter must hold log-only peer record for block 100")
	// Force direct canonical sweep on waiterNet to fail (non-exhausted) so resolveReceipts falls
	// through to refetchedReceipts, which sees the log-only job result and must return ok=false.
	waiterNet.mu.Lock()
	delete(waiterNet.receipts, h100)
	waiterNet.mu.Unlock()
	_, okCanon := waiterTracker.resolveReceipts(ctx, h100, 100)
	require.False(t, okCanon, "resolveReceipts must return unavailable for log-only peer records")
}

func TestChainTracker_ReceiptMeshObserveOnlyNeverSuppressesOrMutates(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lg := zerolog.Nop()

	discA := discovery.NewStaticDiscoverer(nil)
	discB := discovery.NewStaticDiscoverer(nil)
	trA, err := direct.New(direct.Options{Self: discovery.Peer{ID: "shadow-pod-a", Region: "us-east-1"}, Listen: "127.0.0.1:0", Discoverer: discA, RequestTimeout: 250 * time.Millisecond})
	require.NoError(t, err)
	trB, err := direct.New(direct.Options{Self: discovery.Peer{ID: "shadow-pod-b", Region: "us-east-1"}, Listen: "127.0.0.1:0", Discoverer: discB, RequestTimeout: 250 * time.Millisecond})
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

	parent99 := gethcommon.HexToHash(testHash("e1", 99))
	tx1 := gethcommon.HexToHash(testHash("e2", 1))
	addr1 := gethcommon.HexToAddress("0x000000000000000000000000000000000000abcd")
	topic0 := gethcommon.HexToHash(testHash("e3", 7))
	hdr100, h100, receipts100 := buildVerifiedBlockAndReceipts(t, 100, parent99, tx1, addr1, topic0, []byte{0x44}, true)

	netA := &meshReceiptSweepNet{
		proj:     "main",
		id:       "evm:1",
		receipts: map[string]json.RawMessage{h100: receipts100},
		delay:    map[string]time.Duration{h100: 10 * time.Millisecond},
	}
	netB := &meshReceiptSweepNet{
		proj:     "main",
		id:       "evm:1",
		receipts: map[string]json.RawMessage{h100: receipts100},
		delay:    map[string]time.Duration{h100: 10 * time.Millisecond},
	}

	tA := StartChainTrackers(ctx, netA)
	tB := StartChainTrackers(ctx, netB)
	hubA := NewReceiptMeshHub(mA, transport.ScopeRegion, time.Minute)
	hubB := NewReceiptMeshHub(mB, transport.ScopeRegion, time.Minute)
	hubA.SetPullBudget(250 * time.Millisecond)
	hubB.SetPullBudget(250 * time.Millisecond)
	hubA.SetObserveOnly(true)
	hubB.SetObserveOnly(true)
	hubA.RegisterTracker("main", "evm:1", tA)
	hubB.RegisterTracker("main", "evm:1", tB)

	tA.Observe("u1", hdr100, true)
	tB.Observe("u1", hdr100, true)
	tA.Sync(ctx)
	tB.Sync(ctx)

	var b100 [32]byte
	require.True(t, decodeHex32(h100, &b100))

	beforeHits := testutil.ToFloat64(telemetry.CounterHandle(
		telemetry.MetricMeshStoreRequestsTotal, chainReceiptsNamespace, "client", "shadow_job_hit",
	))
	tA.mb.put(trackerMsg{kind: msgCall, fn: func() { tA.startJob(tA.heldHeader(b100), true) }})
	tB.mb.put(trackerMsg{kind: msgCall, fn: func() { tB.startJob(tB.heldHeader(b100), true) }})

	require.Eventually(t, func() bool {
		return tA.heldReceiptsOf(b100) != nil && tB.heldReceiptsOf(b100) != nil &&
			netA.fetches.Load() == 1 && netB.fetches.Load() == 1
	}, 2*time.Second, 15*time.Millisecond, "observeOnly must never suppress either pod's upstream receipt fetch")
	require.False(t, tA.heldReceiptsOf(b100).fromLogs, "observeOnly must preserve canonical local receipts on pod A")
	require.False(t, tB.heldReceiptsOf(b100).fromLogs, "observeOnly must preserve canonical local receipts on pod B")

	require.Eventually(t, func() bool {
		return testutil.ToFloat64(telemetry.CounterHandle(
			telemetry.MetricMeshStoreRequestsTotal, chainReceiptsNamespace, "client", "shadow_job_hit",
		)) >= beforeHits+1
	}, 2*time.Second, 15*time.Millisecond, "observeOnly non-owner must still record shadow_job_hit telemetry")
}

type budgetLogOnlyNet struct {
	namedLogOnlyNet
	cfg *common.NetworkConfig
}

func (n *budgetLogOnlyNet) Config() *common.NetworkConfig { return n.cfg }

func TestChainTracker_HeldLogsRespectsMaxResponseBytesAndSkipsTxIndexWhenDisabled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	parent99 := gethcommon.HexToHash(testHash("c1", 99))
	tx1 := gethcommon.HexToHash(testHash("c2", 1))
	tx2 := gethcommon.HexToHash(testHash("c2", 2))
	addr1 := gethcommon.HexToAddress("0x000000000000000000000000000000000000abcd")
	topic0 := gethcommon.HexToHash(testHash("c3", 7))

	hdr100, h100, rcpts100 := buildVerifiedBlockAndReceipts(t, 100, parent99, tx1, addr1, topic0, []byte{0x01, 0x02, 0x03, 0x04}, true)
	hdr101, h101, rcpts101 := buildVerifiedBlockAndReceipts(t, 101, gethcommon.HexToHash(h100), tx2, addr1, topic0, []byte{0x05, 0x06, 0x07, 0x08}, true)

	// Measure one single block's log array size, then set GetLogsMaxResponseBytes so each
	// individual block fits comfortably while the 2-block merged range exceeds the budget!
	var b100, b101 [32]byte
	require.True(t, decodeHex32(h100, &b100))
	require.True(t, decodeHex32(h101, &b101))

	// First verify default tracker (SetServeHeldAnswers not enabled) does NOT populate txIndex.
	netDisabled := &namedLogOnlyNet{proj: "main", id: "evm:1"}
	tDisabled := StartChainTrackers(ctx, netDisabled)
	tDisabled.Observe("u1", hdr100, true)
	tDisabled.Sync(ctx)
	pDisabled, err := parseReceipts(rcpts100, b100, tDisabled.heldHeader(b100), false, true)
	require.NoError(t, err)
	tDisabled.mb.put(trackerMsg{kind: msgCall, fn: func() { tDisabled.holdReceipts(pDisabled, "u1") }})
	tDisabled.Sync(ctx)
	txIdxEntries := 0
	tDisabled.txIndex.Range(func(_, _ any) bool {
		txIdxEntries++
		return true
	})
	require.Equal(t, 0, txIdxEntries, "txIndex must stay empty when held answers are disabled")

	// Measure single-block log response size on tDisabled.
	f100 := logfilter.Parse([]any{map[string]any{"blockHash": h100, "address": strings.ToLower(addr1.Hex())}})
	oneBlockLogs, _, okOne := tDisabled.HeldLogs(ctx, f100, false)
	require.True(t, okOne)
	singleBlockBytes := int64(len(oneBlockLogs))
	require.Greater(t, singleBlockBytes, int64(10))

	// Configure GetLogsMaxResponseBytes = singleBlockBytes + 16:
	// each single block fits, but the 2-block merged array (~2x singleBlockBytes) exceeds the cap!
	netCap := &budgetLogOnlyNet{
		namedLogOnlyNet: namedLogOnlyNet{proj: "main", id: "evm:1"},
		cfg: &common.NetworkConfig{
			Architecture: common.ArchitectureEvm,
			Evm: &common.EvmNetworkConfig{
				ChainId:                 1,
				GetLogsMaxResponseBytes: singleBlockBytes + 16,
			},
		},
	}
	tCap := StartChainTrackers(ctx, netCap)
	tCap.SetServeHeldAnswers(true)
	tCap.Observe("u1", hdr100, true)
	tCap.Observe("u1", hdr101, true)
	tCap.Sync(ctx)

	p100, err := parseReceipts(rcpts100, b100, tCap.heldHeader(b100), false, true)
	require.NoError(t, err)
	p101, err := parseReceipts(rcpts101, b101, tCap.heldHeader(b101), false, true)
	require.NoError(t, err)
	tCap.mb.put(trackerMsg{kind: msgCall, fn: func() {
		tCap.holdReceipts(p100, "u1")
		tCap.holdReceipts(p101, "u1")
	}})
	tCap.Sync(ctx)

	// Single block fits within GetLogsMaxResponseBytes -> serves from tracker.
	_, _, okSingle := tCap.HeldLogs(ctx, f100, false)
	require.True(t, okSingle, "single held block within GetLogsMaxResponseBytes must hit")

	// Merged 2-block range exceeds GetLogsMaxResponseBytes -> must decline so normal path enforces 413!
	fBoth := logfilter.Parse([]any{map[string]any{
		"fromBlock": "0x64",
		"toBlock":   "0x65",
		"address":   strings.ToLower(addr1.Hex()),
	}})
	_, _, okMerged := tCap.HeldLogs(ctx, fBoth, false)
	require.False(t, okMerged, "merged held range exceeding GetLogsMaxResponseBytes must fall through")

	// Shadow check enforces the exact same response-size budget without serializing bytes.
	shadowSingleSrc, okShadowSingle := tCap.CheckHeldLogsShadow(ctx, f100, false)
	require.True(t, okShadowSingle)
	require.Equal(t, "local", shadowSingleSrc)
	_, okShadowMerged := tCap.CheckHeldLogsShadow(ctx, fBoth, false)
	require.False(t, okShadowMerged, "shadow check must also decline merged range exceeding GetLogsMaxResponseBytes")
}

func TestChainTracker_CheckHeldLogsShadowDoesNotScheduleBloomTrustChecks(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	parent99 := gethcommon.HexToHash(testHash("d1", 99))
	tx1 := gethcommon.HexToHash(testHash("d2", 1))
	addr1 := gethcommon.HexToAddress("0x000000000000000000000000000000000000abcd")
	otherAddr := gethcommon.HexToAddress("0x000000000000000000000000000000000000dead")
	topic0 := gethcommon.HexToHash(testHash("d3", 7))

	hdr100, h100, receipts100 := buildVerifiedBlockAndReceipts(t, 100, parent99, tx1, addr1, topic0, []byte{0x55}, true)

	net := &meshReceiptSweepNet{
		proj:     "main",
		id:       "evm:1",
		receipts: map[string]json.RawMessage{h100: receipts100},
	}
	trk := StartChainTrackers(ctx, net)
	trk.Observe("u1", hdr100, true)
	trk.Sync(ctx)

	// Filter for an address absent from block 100's nonzero bloom so bloomGate.provesNoLogs
	// returns byTrust=true on a cold (untrusted) tracker.
	fOtherHash := logfilter.Parse([]any{map[string]any{"blockHash": h100, "address": strings.ToLower(otherAddr.Hex())}})
	fOtherRange := logfilter.Parse([]any{map[string]any{"fromBlock": "0x64", "toBlock": "0x64", "address": strings.ToLower(otherAddr.Hex())}})
	require.NotNil(t, fOtherHash)
	require.NotNil(t, fOtherRange)

	_, okHash := trk.CheckHeldLogsShadow(ctx, fOtherHash, false)
	require.False(t, okHash)
	_, okRange := trk.CheckHeldLogsShadow(ctx, fOtherRange, false)
	require.False(t, okRange)
	trk.Sync(ctx)
	time.Sleep(50 * time.Millisecond)
	trk.Sync(ctx)
	require.Equal(t, int32(0), net.fetches.Load(), "CheckHeldLogsShadow must never schedule bloom trust receipt fetches or warm live tracker state")

	// Contrast with active HeldLogs: on the exact same cold tracker it DOES schedule bloom trust.
	_, _, _ = trk.HeldLogs(ctx, fOtherHash, false)
	require.Eventually(t, func() bool {
		return net.fetches.Load() >= 1
	}, 2*time.Second, 15*time.Millisecond, "active HeldLogs should still schedule bloom trust on a cold tracker")
}

func TestChainTracker_HasHeldTxReceiptIsZeroDecodeAndRejectsOrphan(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	parent99 := gethcommon.HexToHash(testHash("g1", 99))
	tx1 := gethcommon.HexToHash(testHash("g2", 1))
	addr1 := gethcommon.HexToAddress("0x000000000000000000000000000000000000abcd")
	topic0 := gethcommon.HexToHash(testHash("g3", 7))

	hdr100, h100, rcpts100 := buildVerifiedBlockAndReceipts(t, 100, parent99, tx1, addr1, topic0, []byte{0x11}, true)
	hdr100b, _, _ := buildVerifiedBlockAndReceipts(t, 100, parent99, gethcommon.HexToHash(testHash("g2", 2)), addr1, topic0, []byte{0x22}, true)

	net := &namedLogOnlyNet{proj: "main", id: "evm:1"}
	trk := StartChainTrackers(ctx, net)
	trk.SetServeHeldAnswers(true)
	trk.Observe("u1", hdr100, true)
	trk.Sync(ctx)

	var b100 [32]byte
	require.True(t, decodeHex32(h100, &b100))
	p100, err := parseReceipts(rcpts100, b100, trk.heldHeader(b100), false, true)
	require.NoError(t, err)
	trk.mb.put(trackerMsg{kind: msgCall, fn: func() { trk.holdReceipts(p100, "u1") }})
	trk.Sync(ctx)

	require.True(t, trk.HasHeldTxReceipt(tx1.Hex()), "indexed canonical tx must match via HasHeldTxReceipt")
	require.Nil(t, p100.txByHash, "HasHeldTxReceipt must not trigger sync.Once block receipt unmarshaling")

	// Reorg block 100 to an alternate hash: HasHeldTxReceipt must reject the orphaned block.
	trk.Observe("u1", hdr100b, true)
	trk.Observe("u2", hdr100b, true)
	trk.Sync(ctx)
	require.False(t, trk.HasHeldTxReceipt(tx1.Hex()), "orphaned block tx must not count as held")
	require.Nil(t, p100.txByHash)
}

func TestReceiptMeshHub_PullReceiptsSeparatesTimeoutFromVerifyFailed(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lg := zerolog.Nop()

	discA := discovery.NewStaticDiscoverer(nil)
	discB := discovery.NewStaticDiscoverer(nil)
	trA, err := direct.New(direct.Options{Self: discovery.Peer{ID: "to-pod-a", Region: "us-east-1"}, Listen: "127.0.0.1:0", Discoverer: discA, RequestTimeout: 250 * time.Millisecond})
	require.NoError(t, err)
	trB, err := direct.New(direct.Options{Self: discovery.Peer{ID: "to-pod-b", Region: "us-east-1"}, Listen: "127.0.0.1:0", Discoverer: discB, RequestTimeout: 250 * time.Millisecond})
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

	parent99 := gethcommon.HexToHash(testHash("h1", 99))
	tx1 := gethcommon.HexToHash(testHash("h2", 1))
	addr1 := gethcommon.HexToAddress("0x000000000000000000000000000000000000abcd")
	topic0 := gethcommon.HexToHash(testHash("h3", 7))
	hdr100, h100, rcpts100 := buildVerifiedBlockAndReceipts(t, 100, parent99, tx1, addr1, topic0, []byte{0x77}, true)

	net := &namedLogOnlyNet{proj: "main", id: "evm:1"}
	trk := StartChainTrackers(ctx, net)
	trk.Observe("u1", hdr100, true)
	trk.Sync(ctx)
	var b100 [32]byte
	require.True(t, decodeHex32(h100, &b100))
	localHdr := trk.heldHeader(b100)
	require.NotNil(t, localHdr)

	hubB := NewReceiptMeshHub(mB, transport.ScopeRegion, time.Minute)
	// Return a valid payload from Pod A, then cancel ctx right after store.Get returns so
	// verifyAndBuildPeerLogs sees a canceled context instead of a corrupt payload.
	gotStore := make(chan struct{}, 1)
	pctx, pcancel := context.WithCancel(ctx)
	trA.RegisterStore(chainReceiptsNamespace, func(_ context.Context, _ string) ([]byte, bool, error) {
		select {
		case gotStore <- struct{}{}:
		default:
		}
		// Cancel caller context immediately after sending the body so verification observes ctx.Canceled.
		go func() {
			time.Sleep(1 * time.Millisecond)
			pcancel()
		}()
		return rcpts100, true, nil
	}, nil)

	beforeVerifyFailed := testutil.ToFloat64(telemetry.CounterHandle(
		telemetry.MetricMeshStoreRequestsTotal, chainReceiptsNamespace, "client", "verify_failed",
	))
	_, _, _ = hubB.PullReceipts(pctx, "main", "evm:1", b100, localHdr, trk.fetch.bloom, true)
	<-gotStore
	time.Sleep(25 * time.Millisecond)
	afterVerifyFailed := testutil.ToFloat64(telemetry.CounterHandle(
		telemetry.MetricMeshStoreRequestsTotal, chainReceiptsNamespace, "client", "verify_failed",
	))
	require.Equal(t, beforeVerifyFailed, afterVerifyFailed, "context cancellation during PullReceipts must not increment verify_failed")
}

func TestReceiptMeshHub_UnverifiedHeaderPreGateUnsupportedTypeAndBackgroundBudget(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lg := zerolog.Nop()

	discA := discovery.NewStaticDiscoverer(nil)
	discB := discovery.NewStaticDiscoverer(nil)
	trA, err := direct.New(direct.Options{Self: discovery.Peer{ID: "bg-pod-a", Region: "us-east-1"}, Listen: "127.0.0.1:0", Discoverer: discA, RequestTimeout: 250 * time.Millisecond})
	require.NoError(t, err)
	trB, err := direct.New(direct.Options{Self: discovery.Peer{ID: "bg-pod-b", Region: "us-east-1"}, Listen: "127.0.0.1:0", Discoverer: discB, RequestTimeout: 250 * time.Millisecond})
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

	hubB := NewReceiptMeshHub(mB, transport.ScopeRegion, time.Minute)
	require.Equal(t, 5*time.Millisecond, hubB.PullBudget(), "client pull budget must stay at 5ms default")
	require.Equal(t, 100*time.Millisecond, hubB.BackgroundPullBudget(), "background job pull budget must default to 100ms")

	parent99 := gethcommon.HexToHash(testHash("a1", 99))
	tx1 := gethcommon.HexToHash(testHash("a2", 1))
	addr1 := gethcommon.HexToAddress("0x000000000000000000000000000000000000abcd")
	topic0 := gethcommon.HexToHash(testHash("a3", 7))
	hdr100, h100, rcpts100 := buildVerifiedBlockAndReceipts(t, 100, parent99, tx1, addr1, topic0, []byte{0x42}, true)

	net := &namedLogOnlyNet{proj: "main", id: "evm:1"}
	trk := StartChainTrackers(ctx, net)
	trk.Observe("u1", hdr100, true)
	hFake := testHash("a9", 200)
	trk.Observe("u1", testHeaderWithBloom(200, hFake, h100, zeroBloomHex()), true)
	trk.Sync(ctx)

	var b100, b200 [32]byte
	require.True(t, decodeHex32(h100, &b100))
	require.True(t, decodeHex32(hFake, &b200))

	// 1. Unverified local header must return immediately before issuing any peer store_get RPC.
	var storeCalls atomic.Int32
	trA.RegisterStore(chainReceiptsNamespace, func(_ context.Context, _ string) ([]byte, bool, error) {
		storeCalls.Add(1)
		return []byte("[]"), true, nil
	}, nil)
	beforeVF := testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshStoreRequestsTotal, chainReceiptsNamespace, "client", "verify_failed"))
	rUnv, _, hitUnv := hubB.PullReceipts(ctx, "main", "evm:1", b200, trk.heldHeader(b200), trk.fetch.bloom, false)
	require.False(t, hitUnv)
	require.Nil(t, rUnv)
	require.Equal(t, int32(0), storeCalls.Load(), "unverified header must skip peer store RPC entirely")
	require.Equal(t, beforeVF, testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshStoreRequestsTotal, chainReceiptsNamespace, "client", "verify_failed")))

	// 2. Non-standard receipt type (e.g. 0x7e deposit receipt) must fail closed as unsupported, not verify_failed.
	depositReceipt := json.RawMessage(fmt.Sprintf(`[{
		"type":"0x7e","status":"0x1","cumulativeGasUsed":"0x5208","gasUsed":"0x5208",
		"blockHash":"%s","blockNumber":"0x64","transactionHash":"%s","transactionIndex":"0x0",
		"logsBloom":"%s","logs":[]
	}]`, h100, strings.ToLower(tx1.Hex()), zeroBloomHex()))
	trA.RegisterStore(chainReceiptsNamespace, func(_ context.Context, _ string) ([]byte, bool, error) {
		return depositReceipt, true, nil
	}, nil)
	beforeUnsup := testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshStoreRequestsTotal, chainReceiptsNamespace, "client", "unsupported"))
	beforeVF2 := testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshStoreRequestsTotal, chainReceiptsNamespace, "client", "verify_failed"))
	rDep, _, hitDep := hubB.PullReceipts(ctx, "main", "evm:1", b100, trk.heldHeader(b100), trk.fetch.bloom, false)
	require.False(t, hitDep, "unsupported custom receipt type must fail closed")
	require.Nil(t, rDep)
	require.Equal(t, beforeUnsup+1, testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshStoreRequestsTotal, chainReceiptsNamespace, "client", "unsupported")))
	require.Equal(t, beforeVF2, testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshStoreRequestsTotal, chainReceiptsNamespace, "client", "verify_failed")))

	// 3. Background pull budget (100ms) succeeds on a 15ms peer fetch that exceeds the 5ms client budget.
	trA.RegisterStore(chainReceiptsNamespace, func(_ context.Context, _ string) ([]byte, bool, error) {
		time.Sleep(15 * time.Millisecond)
		return rcpts100, true, nil
	}, nil)
	bgCtx, bgCancel := context.WithTimeout(ctx, hubB.BackgroundPullBudget())
	defer bgCancel()
	rBG, _, hitBG := hubB.PullReceipts(bgCtx, "main", "evm:1", b100, trk.heldHeader(b100), trk.fetch.bloom, true)
	require.True(t, hitBG, "background 100ms pull budget must succeed on a 15ms peer fetch")
	require.NotNil(t, rBG)
}

func TestReceiptMeshHub_NewHeadsUpgradeAndUnsupportedBeforeDecode(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lg := zerolog.Nop()

	discA := discovery.NewStaticDiscoverer(nil)
	discB := discovery.NewStaticDiscoverer(nil)
	trA, err := direct.New(direct.Options{Self: discovery.Peer{ID: "nh-pod-a", Region: "us-east-1"}, Listen: "127.0.0.1:0", Discoverer: discA, RequestTimeout: 250 * time.Millisecond})
	require.NoError(t, err)
	trB, err := direct.New(direct.Options{Self: discovery.Peer{ID: "nh-pod-b", Region: "us-east-1"}, Listen: "127.0.0.1:0", Discoverer: discB, RequestTimeout: 250 * time.Millisecond})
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

	parent99 := gethcommon.HexToHash(testHash("n1", 99))
	tx1 := gethcommon.HexToHash(testHash("n2", 1))
	addr1 := gethcommon.HexToAddress("0x000000000000000000000000000000000000abcd")
	topic0 := gethcommon.HexToHash(testHash("n3", 7))
	fullHdr100, h100, rcpts100 := buildVerifiedBlockAndReceipts(t, 100, parent99, tx1, addr1, topic0, []byte{0x42}, true)

	// Strip "transactions" to produce a WebSocket eth_subscribe("newHeads") header that
	// still recomputes the exact same verified block hash but has zero RawTransactions.
	var hdrMap map[string]any
	require.NoError(t, json.Unmarshal(fullHdr100, &hdrMap))
	delete(hdrMap, "transactions")
	newHeadsHdr100, err := json.Marshal(hdrMap)
	require.NoError(t, err)

	// Build a full-tx header variant (eth_getBlockByNumber(..., true)) carrying tx object maps.
	hdrMap["transactions"] = []any{map[string]any{"hash": strings.ToLower(tx1.Hex())}}
	fullTxObjHdr100, err := json.Marshal(hdrMap)
	require.NoError(t, err)

	var b100 [32]byte
	require.True(t, decodeHex32(h100, &b100))

	net := &namedLogOnlyNet{proj: "main", id: "evm:1"}
	trk := StartChainTrackers(ctx, net)
	hubB := NewReceiptMeshHub(mB, transport.ScopeRegion, time.Minute)
	hubB.RegisterTracker("main", "evm:1", trk)

	var storeCalls atomic.Int32
	trA.RegisterStore(chainReceiptsNamespace, func(_ context.Context, _ string) ([]byte, bool, error) {
		storeCalls.Add(1)
		return rcpts100, true, nil
	}, nil)

	// 1. Observe newHeads-only header first: verifies hash, but has no RawTransactions.
	// PullReceipts must pre-gate BEFORE issuing any peer store RPC or incrementing verify_failed.
	trk.Observe("ws-src", newHeadsHdr100, true)
	trk.Sync(ctx)
	held := trk.heldHeader(b100)
	require.NotNil(t, held)
	require.True(t, held.verified.Load(), "newHeads header must still hash-verify")

	beforeVF := testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshStoreRequestsTotal, chainReceiptsNamespace, "client", "verify_failed"))
	rNH, _, hitNH := hubB.PullReceipts(ctx, "main", "evm:1", b100, held, trk.fetch.bloom, true)
	require.False(t, hitNH)
	require.Nil(t, rNH)
	require.Equal(t, int32(0), storeCalls.Load(), "newHeads-only header must skip peer store_get entirely")
	require.Equal(t, beforeVF, testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshStoreRequestsTotal, chainReceiptsNamespace, "client", "verify_failed")))

	// 2. When a verified copy carrying RawTransactions (even as full tx objects) arrives for the
	// same block hash, ChainTracker upgrades verifiedCopy atomically so PullReceipts now succeeds!
	trk.Observe("poll-src", fullTxObjHdr100, true)
	trk.Sync(ctx)
	rUp, _, hitUp := hubB.PullReceipts(ctx, "main", "evm:1", b100, trk.heldHeader(b100), trk.fetch.bloom, true)
	require.True(t, hitUp, "upgraded verifiedCopy with RawTransactions must allow verified peer pull")
	require.NotNil(t, rUp)
	require.Equal(t, int32(1), storeCalls.Load())

	// 3. Non-standard L2 receipt type (> EIP-7702) with custom JSON fields that fail go-ethereum
	// Receipt.UnmarshalJSON must still classify as unsupported (not verify_failed).
	customL2Receipt := json.RawMessage(fmt.Sprintf(`[{
		"type":"0x6a","status":null,"cumulativeGasUsed":"0x5208","gasUsed":"0x5208",
		"blockHash":"%s","blockNumber":"0x64","transactionHash":"%s","transactionIndex":"0x0",
		"logsBloom":"not-a-bloom","logs":[]
	}]`, h100, strings.ToLower(tx1.Hex())))
	trA.RegisterStore(chainReceiptsNamespace, func(_ context.Context, _ string) ([]byte, bool, error) {
		return customL2Receipt, true, nil
	}, nil)
	beforeUnsup := testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshStoreRequestsTotal, chainReceiptsNamespace, "client", "unsupported"))
	beforeVF2 := testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshStoreRequestsTotal, chainReceiptsNamespace, "client", "verify_failed"))
	_, _, hitL2 := hubB.PullReceipts(ctx, "main", "evm:1", b100, trk.heldHeader(b100), trk.fetch.bloom, false)
	require.False(t, hitL2)
	require.Equal(t, beforeUnsup+1, testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshStoreRequestsTotal, chainReceiptsNamespace, "client", "unsupported")))
	require.Equal(t, beforeVF2, testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshStoreRequestsTotal, chainReceiptsNamespace, "client", "verify_failed")))

	// 4. Tampered blockHash claiming type 0x7e must STILL count as verify_failed, not unsupported.
	tamperedType7e := json.RawMessage(fmt.Sprintf(`[{
		"type":"0x7e","status":"0x1","cumulativeGasUsed":"0x5208","gasUsed":"0x5208",
		"blockHash":"%s","blockNumber":"0x64","transactionHash":"%s","transactionIndex":"0x0",
		"logsBloom":"%s","logs":[]
	}]`, testHash("ff", 999), strings.ToLower(tx1.Hex()), zeroBloomHex()))
	trA.RegisterStore(chainReceiptsNamespace, func(_ context.Context, _ string) ([]byte, bool, error) {
		return tamperedType7e, true, nil
	}, nil)
	beforeUnsup2 := testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshStoreRequestsTotal, chainReceiptsNamespace, "client", "unsupported"))
	beforeVF3 := testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshStoreRequestsTotal, chainReceiptsNamespace, "client", "verify_failed"))
	_, _, hitTampered := hubB.PullReceipts(ctx, "main", "evm:1", b100, trk.heldHeader(b100), trk.fetch.bloom, false)
	require.False(t, hitTampered)
	require.Equal(t, beforeUnsup2, testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshStoreRequestsTotal, chainReceiptsNamespace, "client", "unsupported")))
	require.Equal(t, beforeVF3+1, testutil.ToFloat64(telemetry.CounterHandle(telemetry.MetricMeshStoreRequestsTotal, chainReceiptsNamespace, "client", "verify_failed")))
}

func TestReceiptMeshHub_SkipsBlindPeerPullWithoutAvailHint(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lg := zerolog.Nop()

	discA := discovery.NewStaticDiscoverer(nil)
	discB := discovery.NewStaticDiscoverer(nil)
	trA, err := direct.New(direct.Options{Self: discovery.Peer{ID: "av-pod-a", Region: "us-east-1"}, Listen: "127.0.0.1:0", Discoverer: discA, RequestTimeout: 250 * time.Millisecond})
	require.NoError(t, err)
	trB, err := direct.New(direct.Options{Self: discovery.Peer{ID: "av-pod-b", Region: "us-east-1"}, Listen: "127.0.0.1:0", Discoverer: discB, RequestTimeout: 250 * time.Millisecond})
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

	parent99 := gethcommon.HexToHash(testHash("v1", 99))
	tx1 := gethcommon.HexToHash(testHash("v2", 1))
	addr1 := gethcommon.HexToAddress("0x000000000000000000000000000000000000abcd")
	topic0 := gethcommon.HexToHash(testHash("v3", 7))
	hdr100, h100, rcpts100 := buildVerifiedBlockAndReceipts(t, 100, parent99, tx1, addr1, topic0, []byte{0x42}, true)
	var b100 [32]byte
	require.True(t, decodeHex32(h100, &b100))

	hubA := NewReceiptMeshHub(mA, transport.ScopeRegion, time.Minute)
	hubB := NewReceiptMeshHub(mB, transport.ScopeRegion, time.Minute)
	hubB.SetPullBudget(250 * time.Millisecond)

	var storeCalls atomic.Int32
	trA.RegisterStore(chainReceiptsNamespace, func(_ context.Context, _ string) ([]byte, bool, error) {
		storeCalls.Add(1)
		return rcpts100, true, nil
	}, nil)

	netB := &namedLogOnlyNet{proj: "main", id: "evm:1"}
	tB := StartChainTrackers(ctx, netB)
	hubB.RegisterTracker("main", "evm:1", tB)
	tB.Observe("u1", hdr100, true)
	tB.Sync(ctx)

	fHash := logfilter.Parse([]any{map[string]any{"blockHash": h100, "address": strings.ToLower(addr1.Hex()), "topics": []any{strings.ToLower(topic0.Hex())}}})
	fRange := logfilter.Parse([]any{map[string]any{"fromBlock": "0x64", "toBlock": "0x64", "address": strings.ToLower(addr1.Hex()), "topics": []any{strings.ToLower(topic0.Hex())}}})

	// Before any peer advertises block 100 via NotifyHeld, both active HeldLogs and shadow
	// CheckHeldLogsShadow must skip blind peer store_get RPCs completely.
	_, _, hitBefore := tB.HeldLogs(ctx, fHash, true)
	require.False(t, hitBefore)
	_, hitShadowBefore := tB.CheckHeldLogsShadow(ctx, fRange, true)
	require.False(t, hitShadowBefore)
	require.Equal(t, int32(0), storeCalls.Load(), "direct mesh must not issue blind store_get RPCs without an availability hint")

	// Once Pod A advertises holding block 100 via NotifyHeld, Pod B learns HasAvail and pulls in 1 hop.
	hubA.NotifyHeld(ctx, "main", "evm:1", b100, rcpts100)
	require.Eventually(t, func() bool {
		return hubB.HasAvail("main", "evm:1", b100)
	}, time.Second, 5*time.Millisecond)

	srcShadow, hitShadowAfter := tB.CheckHeldLogsShadow(ctx, fRange, true)
	require.True(t, hitShadowAfter)
	require.Equal(t, "peer", srcShadow)
	require.Equal(t, int32(1), storeCalls.Load())

	rawLogs, srcAfter, hitAfter := tB.HeldLogs(ctx, fHash, true)
	require.True(t, hitAfter)
	require.Equal(t, "peer", srcAfter)
	require.Contains(t, string(rawLogs), strings.ToLower(topic0.Hex()))
}
