package evm

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/architecture/evm/logfilter"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/util"
	gethcommon "github.com/ethereum/go-ethereum/common"
	gethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func makeVerifiedHeader(t *testing.T, number uint64, parent gethcommon.Hash, ts uint64, bloom gethtypes.Bloom) (json.RawMessage, string, gethcommon.Hash) {
	t.Helper()
	h := &gethtypes.Header{
		Number:     new(big.Int).SetUint64(number),
		ParentHash: parent,
		Time:       ts,
		Difficulty: big.NewInt(0),
		Bloom:      bloom,
	}
	raw, err := h.MarshalJSON()
	require.NoError(t, err)
	hash := h.Hash()
	return raw, strings.ToLower(hash.Hex()), hash
}

func TestHeaderHashCache_ConcurrentAndRotation(t *testing.T) {
	cache := headerHashCache{genCap: 4}
	parent := gethcommon.HexToHash(testHash("aa", 0))
	hashes := make([]string, 0, 12)
	for i := uint64(1); i <= 12; i++ {
		raw, hHex, hBytes := makeVerifiedHeader(t, i, parent, 1_700_000_000+i, gethtypes.Bloom{})
		parent = hBytes
		ch, err := parseChainHeader(raw)
		require.NoError(t, err)
		ch.verify(1)
		require.True(t, ch.verified.Load())
		// Attach a body slice and confirmedAt to ensure cacheSummary strips both.
		ch.parsed.RawTransactions = []any{"0xdeadbeef"}
		ch.confirmedAt.Store(time.Now().UnixNano())

		sum := ch.cacheSummary()
		assert.Nil(t, sum.raw, "cached summary must drop full raw JSON")
		assert.Nil(t, sum.parsed.RawTransactions, "cached summary must drop RawTransactions")
		assert.Zero(t, sum.confirmedAt.Load(), "cached summary must never stamp confirmedAt")
		assert.True(t, sum.hashRecomputes(), "cached summary must preserve verified status")
		assert.Equal(t, i, sum.number)

		cache.store(sum)
		hashes = append(hashes, hHex)
	}

	// With genCap=4 and 12 stores:
	// 1..4 -> gen1 (evicted on store 9)
	// 5..8 -> prev
	// 9..12 -> cur
	for i := 0; i < 4; i++ {
		assert.Nil(t, cache.lookup(hashes[i]), "oldest rotated generation entry %d must be evicted", i+1)
	}
	for i := 4; i < 12; i++ {
		got := cache.lookup(hashes[i])
		require.NotNil(t, got, "entry %d in prev/cur must remain cached", i+1)
		assert.Equal(t, uint64(i+1), got.number)
	}

	// P1-4: touchVerified promotes a prev-generation verified entry into cur
	// without re-allocating a new summary.
	prevEntry := cache.lookup(hashes[4])
	require.NotNil(t, prevEntry)
	require.True(t, cache.touchVerified(hashes[4]))
	assert.Same(t, prevEntry, cache.cur[hashes[4]], "touchVerified must promote existing prev pointer into cur")

	// Concurrent reads and writes under -race.
	concCache := headerHashCache{genCap: 32}
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for j := range 100 {
				num := uint64(worker*100 + j + 1)
				hHex := testHash(fmt.Sprintf("%x", worker+1), num)
				ch, err := parseChainHeader(testHeader(num, hHex, testHash("a", num-1)))
				if err != nil {
					continue
				}
				concCache.store(ch.cacheSummary())
				_ = concCache.touchVerified(hHex)
				if got := concCache.lookup(hHex); got != nil {
					_ = got.number
					_ = got.hashRecomputes()
				}
			}
		}(g)
	}
	wg.Wait()
}

type blockHashTestNet struct {
	*servedChain
	blockTime   time.Duration
	resolvedNum map[string]int64
}

func (n *blockHashTestNet) EvmBlockTime() time.Duration { return n.blockTime }

func (n *blockHashTestNet) ResolveBlockHashNumber(hash string) int64 {
	if n.resolvedNum == nil {
		return 0
	}
	key, ok := hashKey(hash)
	if !ok {
		return 0
	}
	return n.resolvedNum[key]
}

func TestChainTracker_HashCache_LogsMayExistAt_KnownNumber_HeldLogs(t *testing.T) {
	ctx := t.Context()

	t.Run("caches fetched out-of-window header synchronously, populates KnownNumber, and hardens HeldLogs", func(t *testing.T) {
		net := &blockHashTestNet{
			servedChain: newServedChain(t, "evm:hash-cache"),
			blockTime:   2 * time.Second,
		}
		var fin atomic.Int64
		fin.Store(900)
		headFn := func() common.EvmHead { return common.EvmHead{Finalized: fin.Load()} }

		c := newChainTracker(ctx, net, 32, 0, "", "", "", headFn, newFetchScheduler(ctx, net))

		var zeroBloom gethtypes.Bloom
		var nonZeroBloom gethtypes.Bloom
		nonZeroBloom[0] = 0xff

		raw500, hash500, _ := makeVerifiedHeader(t, 500, gethcommon.HexToHash(testHash("a", 499)), 1_700_000_000, zeroBloom)
		net.serve(500, hash500, raw500)

		raw1000, _, h1000 := makeVerifiedHeader(t, 1000, gethcommon.HexToHash(testHash("a", 999)), 1_700_001_000, nonZeroBloom)
		raw1001, hash1001, _ := makeVerifiedHeader(t, 1001, h1000, 1_700_001_002, zeroBloom)
		net.serve(1000, strings.ToLower(h1000.Hex()), raw1000)
		net.serve(1001, hash1001, raw1001)

		// Pin 1000 then 1001: while 1001 is canonical & verified in t.held, HeldLogs answers bloom_empty.
		c.Observe("a", raw1000, true)
		c.Observe("b", raw1000, true)
		c.Observe("a", raw1001, true)
		c.Observe("b", raw1001, true)
		c.Sync(ctx)

		f1001 := logfilter.Parse([]any{map[string]any{"blockHash": hash1001}})
		rawLogs, src, hit := c.HeldLogs(ctx, f1001, false)
		require.True(t, hit, "HeldLogs must answer bloom_empty for canonical verified empty block in t.held")
		assert.Equal(t, "bloom_empty", src)
		assert.Equal(t, json.RawMessage("[]"), rawLogs)

		// Evict 1000 and 1001 via replaceOlder on an unserved tracker.
		raw1005, _, _ := makeVerifiedHeader(t, 1005, gethcommon.HexToHash(testHash("a", 1004)), 1_700_001_010, nonZeroBloom)
		c.Observe("a", raw1005, true)
		c.Observe("b", raw1005, true)
		c.Sync(ctx)

		// 1001 was evicted from t.held (HeldNumber == false), yet KnownNumber resolves from hashCache.
		_, held1001 := c.HeldNumber(hash1001)
		assert.False(t, held1001, "replaceOlder evicted 1001 from active t.held")
		known1001, ok := c.KnownNumber(hash1001)
		require.True(t, ok, "KnownNumber must resolve evicted header from hashCache")
		assert.Equal(t, int64(1001), known1001)

		// P0-1: HeldLogs MUST NOT serve bloom_empty from hashCache after eviction (prevents masking
		// evicted/reorged orphan blockHash as [] instead of EIP-234 unknown block).
		_, _, hitEvicted := c.HeldLogs(ctx, f1001, false)
		assert.False(t, hitEvicted, "HeldLogs must stay scoped to active t.held and not serve from hashCache")

		// LogsMayExistAt on out-of-window block 500: fetches once, caches synchronously,
		// returns LogsOld (500 <= finalizedHead 900 AND 1005 - 500 > window 32).
		f500 := logfilter.Parse([]any{map[string]any{"blockHash": hash500}})
		before := net.byHash.Load()
		bn, verdict := c.LogsMayExistAt(ctx, f500, hash500, "u1", 6*time.Second)
		assert.Equal(t, int64(500), bn)
		assert.Equal(t, LogsOld, verdict)
		assert.Equal(t, before+1, net.byHash.Load(), "first call fetches eth_getBlockByHash once")

		// Immediately (without even calling Sync!) repeat LogsMayExistAt: hits hashCache with 0 RPC calls.
		bn2, verdict2 := c.LogsMayExistAt(ctx, f500, hash500, "u1", 6*time.Second)
		assert.Equal(t, int64(500), bn2)
		assert.Equal(t, LogsOld, verdict2)
		assert.Equal(t, before+1, net.byHash.Load(), "second call must hit hashCache with 0 RPC calls")

		// KnownNumber also knows 500 immediately (even after mailbox drops !inWindow).
		c.Sync(ctx)
		_, held500 := c.HeldNumber(hash500)
		assert.False(t, held500, "out-of-window block 500 is not in active t.held")
		known500, ok := c.KnownNumber(hash500)
		require.True(t, ok, "KnownNumber must resolve out-of-window cached block 500")
		assert.Equal(t, int64(500), known500)

		// P0-4: Poisoned passive ResolveBlockHashNumber mapping tipHash -> 1 (<= finalized)
		// MUST be ignored by LogsMayExistAt; it must fetch the real header and return LogsMaybe!
		rawTip, hashTip, _ := makeVerifiedHeader(t, 1006, gethcommon.HexToHash(testHash("a", 1005)), 1_700_001_012, nonZeroBloom)
		net.serve(1006, hashTip, rawTip)
		net.resolvedNum = map[string]int64{hashTip: 1}
		fTip := logfilter.Parse([]any{map[string]any{"blockHash": hashTip}})
		beforeTip := net.byHash.Load()
		bnTip, verdictTip := c.LogsMayExistAt(ctx, fTip, hashTip, "u1", 6*time.Second)
		assert.Equal(t, int64(1006), bnTip, "LogsMayExistAt must ignore poisoned passive blockHashes")
		assert.Equal(t, LogsMaybe, verdictTip, "LogsMayExistAt must never bypass logsProbe via unverified passive blockHashes")
		assert.Equal(t, beforeTip+1, net.byHash.Load(), "must fetch real header instead of trusting passive map")

		// Timestamp settledness on unserved tracker after replaceOlder (even with finalizedHead == 0):
		// head is 1005 at ts=1_700_001_010, blockTime=2s, w=6s => w+blockTime=8s.
		// Block 1000 at ts=1_700_001_000 (10s older, within window 32) -> LogsOld!
		// Block 1004 at ts=1_700_001_008 (2s older, non-zero bloom) -> LogsMaybe!
		fin.Store(0)
		raw1004, hash1004, _ := makeVerifiedHeader(t, 1004, gethcommon.HexToHash(testHash("a", 1003)), 1_700_001_008, nonZeroBloom)
		net.serve(1004, hash1004, raw1004)

		f1000 := logfilter.Parse([]any{map[string]any{"blockHash": strings.ToLower(h1000.Hex())}})
		bn1000, v1000 := c.LogsMayExistAt(ctx, f1000, strings.ToLower(h1000.Hex()), "u1", 6*time.Second)
		assert.Equal(t, int64(1000), bn1000)
		assert.Equal(t, LogsOld, v1000, "header timestamp >= w + BlockTime below head must be LogsOld after replaceOlder")

		f1004 := logfilter.Parse([]any{map[string]any{"blockHash": hash1004}})
		bn1004, v1004 := c.LogsMayExistAt(ctx, f1004, hash1004, "u1", 6*time.Second)
		assert.Equal(t, int64(1004), bn1004)
		assert.Equal(t, LogsMaybe, v1004, "recent block < w + BlockTime below head with non-zero bloom must stay LogsMaybe")

		// Distance settledness (head - ch.number > window) even when timestamp is 0 and fin is 0.
		hash950 := testHash("cc", 950)
		raw950 := json.RawMessage(fmt.Sprintf(`{"number":"0x%x","hash":"%s","parentHash":"%s","logsBloom":"0x%s"}`,
			950, hash950, testHash("cc", 949), strings.Repeat("ff", 256)))
		net.serve(950, hash950, raw950)
		f950 := logfilter.Parse([]any{map[string]any{"blockHash": hash950}})
		bn950, v950 := c.LogsMayExistAt(ctx, f950, hash950, "u1", 6*time.Second)
		assert.Equal(t, int64(950), bn950)
		assert.Equal(t, LogsOld, v950, "header older than window below head must be LogsOld")
	})

	t.Run("P0-1 HeldLogs rejects reorged orphan blockHash and unverified zero-bloom headers", func(t *testing.T) {
		net := newServedChain(t, "evm:heldlogs-harden")
		c := newChainTracker(ctx, net, 32, 0, "", "", "", nil, newFetchScheduler(ctx, net))

		var zeroBloom gethtypes.Bloom
		parent99 := gethcommon.HexToHash(testHash("aa", 99))
		raw100Orphan, hash100Orphan, _ := makeVerifiedHeader(t, 100, parent99, 1_700_000_100, zeroBloom)
		raw100Canon, hash100Canon, h100Canon := makeVerifiedHeader(t, 100, parent99, 1_700_000_101, zeroBloom)
		raw101Canon, _, _ := makeVerifiedHeader(t, 101, h100Canon, 1_700_000_103, zeroBloom)

		// Pin 100Orphan first, then reorg to 100Canon -> 101Canon so 100Orphan remains in t.held
		// as a known non-canonical orphan at height 100.
		c.Observe("a", raw100Orphan, true)
		c.Observe("b", raw100Orphan, true)
		c.Sync(ctx)
		c.Observe("a", raw100Canon, true)
		c.Observe("b", raw100Canon, true)
		c.Observe("a", raw101Canon, true)
		c.Observe("b", raw101Canon, true)
		c.Sync(ctx)

		fOrphan := logfilter.Parse([]any{map[string]any{"blockHash": hash100Orphan}})
		_, _, hitOrphan := c.HeldLogs(ctx, fOrphan, false)
		assert.False(t, hitOrphan, "HeldLogs must NEVER mask a known-reorged orphan blockHash as []")

		fCanon := logfilter.Parse([]any{map[string]any{"blockHash": hash100Canon}})
		logsCanon, srcCanon, hitCanon := c.HeldLogs(ctx, fCanon, false)
		require.True(t, hitCanon, "HeldLogs still answers bloom_empty for canonical verified empty block")
		assert.Equal(t, "bloom_empty", srcCanon)
		assert.Equal(t, json.RawMessage("[]"), logsCanon)

		// Canonical unencodable chain (e.g. Kaia 8217, where headers are unencodable
		// under Ethereum RLP) still serves bloom_empty from t.held per bloomGate.provesNoLogs.
		kaiaNet := newServedChain(t, "evm:8217")
		kaiaTracker := newChainTracker(ctx, kaiaNet, 32, 0, "", "", "", nil, newFetchScheduler(ctx, kaiaNet))
		unencHash := testHash("ee", 102)
		unencRaw := json.RawMessage(fmt.Sprintf(
			`{"number":"0x66","hash":"%s","parentHash":"%s","timestamp":"0x%x","logsBloom":"0x%s"}`,
			unencHash, testHash("ee", 101), 1_700_000_105, strings.Repeat("00", 256),
		))
		kaiaTracker.Observe("a", unencRaw, true)
		kaiaTracker.Observe("b", unencRaw, true)
		kaiaTracker.Sync(ctx)
		fUnenc := logfilter.Parse([]any{map[string]any{"blockHash": unencHash}})
		logsUnenc, srcUnenc, hitUnenc := kaiaTracker.HeldLogs(ctx, fUnenc, false)
		require.True(t, hitUnenc, "HeldLogs must preserve bloom_empty on unencodable chains (e.g. Kaia) for canonical held headers")
		assert.Equal(t, "bloom_empty", srcUnenc)
		assert.Equal(t, json.RawMessage("[]"), logsUnenc)
	})

	t.Run("P1-6 numberLogsOld handles uint64 timestamp overflow safely and sub-60ms blockTime window", func(t *testing.T) {
		net := &blockHashTestNet{
			servedChain: newServedChain(t, "evm:sub60ms"),
			blockTime:   20 * time.Millisecond, // 50 blocks/sec
		}
		c := newChainTracker(ctx, net, 32, 0, "", "", "", nil, newFetchScheduler(ctx, net))

		// Pin head at 200 with a valid int64 timestamp (~300 years in seconds) whose
		// delta * time.Second would overflow int64 nanoseconds (max ~292 years).
		hugeTs := uint64(math.MaxInt64/int64(time.Second)) + 1000
		headHdr, err := parseChainHeader(json.RawMessage(fmt.Sprintf(
			`{"number":"0xc8","hash":"%s","parentHash":"%s","timestamp":"0x%x"}`,
			testHash("f1", 200), testHash("f1", 199), hugeTs,
		)))
		require.NoError(t, err)
		require.Equal(t, hugeTs, headHdr.timestamp)
		s := &feedState{base: 200, pins: []*chainHeader{headHdr}}

		// Block 160 is 40 blocks behind (> window=32), but at 20ms/block it is only 800ms old (< w=2s -> wBlocks=101)!
		// With timestamp only 1s older (< w+bt=3s), it must NOT be marked LogsOld prematurely!
		assert.False(t, c.numberLogsOld(160, headHdr.timestamp-1, s, 2*time.Second),
			"40 blocks at 20ms/block (800ms) must NOT be marked LogsOld when w=2s")

		// Block 90 is 110 blocks behind (> max(window=32, wBlocks=101)) -> LogsOld!
		assert.True(t, c.numberLogsOld(90, headHdr.timestamp-1, s, 2*time.Second),
			"110 blocks behind at 20ms/block (> wBlocks=101) must be LogsOld")

		// Huge timestamp delta (> 292 years in seconds) must NOT overflow negative
		// int64 time.Duration and must cleanly return true (LogsOld).
		assert.True(t, c.numberLogsOld(199, 1, s, 2*time.Second),
			"large uint64 timestamp delta must not overflow int64 time.Duration")
	})

	t.Run("mismatch header on verified chain is never cached", func(t *testing.T) {
		net := newServedChain(t, "evm:mismatch-cache")
		c := newChainTracker(ctx, net, 32, 0, "", "", "", nil, newFetchScheduler(ctx, net))

		raw10, _, _ := makeVerifiedHeader(t, 10, gethcommon.HexToHash(testHash("dd", 9)), 1_700_000_010, gethtypes.Bloom{})
		ch10, err := parseChainHeader(raw10)
		require.NoError(t, err)
		c.cacheHeader(ch10)
		require.True(t, c.headersVerified().Load())

		// Tamper with a verifiable header (wrong baseFeePerGas -> hash mismatch).
		raw11, hash11, _ := makeVerifiedHeader(t, 11, ch10.hash, 1_700_000_012, gethtypes.Bloom{})
		var fields map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(raw11, &fields))
		fields["baseFeePerGas"] = json.RawMessage(`"0x7"`)
		badRaw, err := json.Marshal(fields)
		require.NoError(t, err)
		badCh, err := parseChainHeader(badRaw)
		require.NoError(t, err)

		c.cacheHeader(badCh)
		assert.Nil(t, c.lookupHashCache(hash11), "forged/mismatched header must never be stored in hashCache")
	})
}

type blockHashAvailMockNetwork struct {
	*mockNetwork
	resolved  map[string]int64
	reached   map[string]int64
	consensus bool
}

func (m *blockHashAvailMockNetwork) RunsConsensus(context.Context, *common.NormalizedRequest) bool {
	return m.consensus
}

func (m *blockHashAvailMockNetwork) ResolveBlockHashNumber(hash string) int64 {
	key, ok := hashKey(hash)
	if !ok {
		return 0
	}
	return m.resolved[key]
}

func (m *blockHashAvailMockNetwork) EvmReachedHead(u common.Upstream) int64 {
	if h, ok := m.reached[u.Id()]; ok {
		return h
	}
	if eu, ok := u.(common.EvmUpstream); ok {
		if sp := eu.EvmStatePoller(); sp != nil && !sp.IsObjectNull() {
			return sp.LatestBlock()
		}
	}
	return 0
}

type downMockUpstream struct {
	common.EvmUpstream
	down bool
}

func (d *downMockUpstream) IsDown(string, common.DataFinalityState) bool { return d.down }

func TestUpstreamPreForward_eth_getLogs_BlockHashAvailability(t *testing.T) {
	ctx := context.Background()
	i64 := func(v int64) *int64 { return &v }

	newNet := func(resolved, reached map[string]int64, failsafe ...*common.FailsafeConfig) *blockHashAvailMockNetwork {
		base := new(mockNetwork)
		base.On("Id").Return("evm:8453").Maybe()
		base.On("ProjectId").Return("test").Maybe()
		base.On("Config").Return(&common.NetworkConfig{
			Evm: &common.EvmNetworkConfig{
				Integrity: &common.EvmIntegrityConfig{
					EnforceGetLogsBlockRange: util.BoolPtr(true),
				},
			},
			Failsafe: failsafe,
		}).Maybe()
		return &blockHashAvailMockNetwork{mockNetwork: base, resolved: resolved, reached: reached}
	}

	makeUp := func(id string, latest int64, ba *common.EvmBlockAvailabilityConfig, tags ...string) common.EvmUpstream {
		opts := []func(*common.FakeUpstream){
			common.WithEvmStatePoller(&fixedPoller{latest: latest, finalized: latest - 10}),
		}
		if ba != nil {
			opts = append(opts, common.WithEvmBlockAvailability(ba))
		}
		if len(tags) > 0 {
			opts = append(opts, common.WithTags(tags...))
		}
		return common.NewFakeUpstream(id, opts...).(common.EvmUpstream)
	}

	hashOld := testHash("11", 500)
	hashMid := testHash("22", 1050)
	hashStaticOver := testHash("23", 2000)
	hashTip := testHash("33", 1205)
	hashUnknown := testHash("44", 9999)

	t.Run("P0-2 hard-skips below lower bound wrapped in ErrUpstreamRequestSkipped without mutating req", func(t *testing.T) {
		n := newNet(map[string]int64{hashOld: 500}, nil)
		prism := makeUp("prism", 1200, &common.EvmBlockAvailabilityConfig{
			Lower: &common.EvmAvailabilityBoundConfig{ExactBlock: i64(1000)},
		})
		req := createTestRequest(map[string]interface{}{"blockHash": hashOld})
		req.SetUpstreams([]common.Upstream{prism})

		handled, resp, err := upstreamPreForward_eth_getLogs(ctx, n, prism, req)
		assert.True(t, handled)
		assert.Nil(t, resp)
		require.Error(t, err)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeUpstreamRequestSkipped), "lower-bound skip must be wrapped in ErrUpstreamRequestSkipped")
		assert.True(t, common.HasErrorCode(err, common.ErrCodeUpstreamBlockUnavailable))
		assert.Nil(t, req.EvmBlockNumber(), "must NEVER call SetEvmBlockNumber on eth_getLogs({blockHash})")
		jrq, _ := req.JsonRpcRequest()
		assert.Equal(t, hashOld, jrq.Params[0].(map[string]interface{})["blockHash"])
	})

	t.Run("P0-2 hard-skips static exact upper bound wrapped in ErrUpstreamRequestSkipped and margin bound", func(t *testing.T) {
		n := newNet(map[string]int64{hashMid: 1050, hashStaticOver: 2000}, nil)

		// Static exact upper bound does not move -> permanent ErrUpstreamRequestSkipped.
		staticUp := makeUp("static", 2500, &common.EvmBlockAvailabilityConfig{
			Upper: &common.EvmAvailabilityBoundConfig{ExactBlock: i64(1500)},
		})
		reqStatic := createTestRequest(map[string]interface{}{"blockHash": hashStaticOver})
		reqStatic.SetUpstreams([]common.Upstream{staticUp})
		handled, resp, err := upstreamPreForward_eth_getLogs(ctx, n, staticUp, reqStatic)
		assert.True(t, handled)
		assert.Nil(t, resp)
		require.Error(t, err)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeUpstreamRequestSkipped), "non-moving upper bound must wrap in ErrUpstreamRequestSkipped")
		assert.True(t, common.HasErrorCode(err, common.ErrCodeUpstreamBlockUnavailable))

		// Moving margin upper bound within retryable horizon -> bare retryable ErrUpstreamBlockUnavailable.
		marginUp := makeUp("margin", 1055, &common.EvmBlockAvailabilityConfig{
			Upper: &common.EvmAvailabilityBoundConfig{LatestBlockMinus: i64(10)},
		})
		reqMargin := createTestRequest(map[string]interface{}{"blockHash": hashMid})
		reqMargin.SetUpstreams([]common.Upstream{marginUp})
		handled, resp, err = upstreamPreForward_eth_getLogs(ctx, n, marginUp, reqMargin)
		assert.True(t, handled)
		assert.Nil(t, resp)
		require.Error(t, err)
		assert.False(t, common.HasErrorCode(err, common.ErrCodeUpstreamRequestSkipped))
		assert.True(t, common.HasErrorCode(err, common.ErrCodeUpstreamBlockUnavailable))
		assert.Nil(t, reqMargin.EvmBlockNumber())
	})

	t.Run("P0-3 isHeadUpperBound skips immediately as softHeadGuardSkip when same-tier healthy peer holds N", func(t *testing.T) {
		n := newNet(map[string]int64{hashTip: 1205}, map[string]int64{"prism": 1200, "alchemy": 1205})
		prism := makeUp("prism", 1200, &common.EvmBlockAvailabilityConfig{
			Upper: &common.EvmAvailabilityBoundConfig{LatestBlockMinus: i64(0)},
		})
		alchemy := makeUp("alchemy", 1205, nil)
		req := createTestRequest(map[string]interface{}{"blockHash": hashTip})
		req.SetUpstreams([]common.Upstream{prism, alchemy})

		start := time.Now()
		handled, resp, err := upstreamPreForward_eth_getLogs(ctx, n, prism, req)
		assert.Less(t, time.Since(start), 50*time.Millisecond, "must skip immediately with 0ms wait")
		assert.True(t, handled)
		assert.Nil(t, resp)
		require.Error(t, err)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeUpstreamBlockUnavailable))
		assert.True(t, IsSoftHeadGuardSkip(err), "must be marked softHeadGuardSkip for same-sweep deferral")
		assert.Nil(t, req.EvmBlockNumber())
	})

	t.Run("P0-3 isHeadUpperBound does NOT skip for fallback-tier, hedge-skipped, down, unknown-head, logsProbe re-ask, or consensus", func(t *testing.T) {
		n := newNet(map[string]int64{hashTip: 1205}, map[string]int64{
			"prism":           1200,
			"fallback-holder": 1205,
			"tagged-holder":   1205,
			"down-holder":     1205,
			"unknown-head":    0,
			"alchemy":         1205,
		})
		prism := makeUp("prism", 1200, &common.EvmBlockAvailabilityConfig{
			Upper: &common.EvmAvailabilityBoundConfig{LatestBlockMinus: i64(0)},
		})

		// 1. Default-tier prism must NOT skip in favor of tier:fallback peer.
		fallbackHolder := makeUp("fallback-holder", 1205, nil, common.TagTierFallback)
		reqFb := createTestRequest(map[string]interface{}{"blockHash": hashTip})
		reqFb.SetUpstreams([]common.Upstream{prism, fallbackHolder})
		handled, _, err := upstreamPreForward_eth_getLogs(ctx, n, prism, reqFb)
		assert.False(t, handled, "default-tier prism must not skip ahead of tier:fallback peer")
		assert.NoError(t, err)

		// 2. Filtered hedge leg (HedgeSkipTagsOf): peer matching skipTags must be ignored.
		taggedHolder := makeUp("tagged-holder", 1205, nil, "tier:expensive")
		reqHedge := createTestRequest(map[string]interface{}{"blockHash": hashTip})
		reqHedge.SetUpstreams([]common.Upstream{prism, taggedHolder})
		hedgeCtx := common.WithHedgeSkipTags(ctx, []string{"tier:expensive"})
		handled, _, err = upstreamPreForward_eth_getLogs(hedgeCtx, n, prism, reqHedge)
		assert.False(t, handled, "filtered hedge leg must not skip prism for a skipTags-excluded peer")
		assert.NoError(t, err)

		// 3. Down peer (IsDown == true) must be ignored.
		downHolder := &downMockUpstream{EvmUpstream: makeUp("down-holder", 1205, nil), down: true}
		reqDown := createTestRequest(map[string]interface{}{"blockHash": hashTip})
		reqDown.SetUpstreams([]common.Upstream{prism, downHolder})
		handled, _, err = upstreamPreForward_eth_getLogs(ctx, n, prism, reqDown)
		assert.False(t, handled, "down peer must not qualify to skip prism")
		assert.NoError(t, err)

		// 4. Unknown-head peer (reached == 0) must NOT qualify to skip prism.
		unknownHead := makeUp("unknown-head", 0, nil)
		reqUnk := createTestRequest(map[string]interface{}{"blockHash": hashTip})
		reqUnk.SetUpstreams([]common.Upstream{prism, unknownHead})
		handled, _, err = upstreamPreForward_eth_getLogs(ctx, n, prism, reqUnk)
		assert.False(t, handled, "unknown-head peer (reached==0) must not qualify to skip prism")
		assert.NoError(t, err)

		// 5. logsProbe same-upstream re-ask must NOT skip prism even when a healthy holder exists.
		alchemy := makeUp("alchemy", 1205, nil)
		reqReask := createTestRequest(map[string]interface{}{"blockHash": hashTip})
		reqReask.SetUpstreams([]common.Upstream{prism, alchemy})
		handled, _, err = upstreamPreForward_eth_getLogs(WithLogsProbeReask(ctx), n, prism, reqReask)
		assert.False(t, handled, "logsProbe re-ask must never soft-skip the upstream being re-asked")
		assert.NoError(t, err)

		// 6. Consensus execution must NOT soft-skip a participant slot.
		nCons := newNet(map[string]int64{hashTip: 1205}, map[string]int64{"prism": 1200, "alchemy": 1205})
		nCons.consensus = true
		reqCons := createTestRequest(map[string]interface{}{"blockHash": hashTip})
		reqCons.SetUpstreams([]common.Upstream{prism, alchemy})
		handled, _, err = upstreamPreForward_eth_getLogs(ctx, nCons, prism, reqCons)
		assert.False(t, handled, "consensus slot must never soft-skip prism")
		assert.NoError(t, err)
	})

	t.Run("isHeadUpperBound lets upstream try when no untried peer can serve N", func(t *testing.T) {
		n := newNet(map[string]int64{hashTip: 1205}, map[string]int64{"prism": 1200, "alchemy": 1205})
		prism := makeUp("prism", 1200, &common.EvmBlockAvailabilityConfig{
			Upper: &common.EvmAvailabilityBoundConfig{LatestBlockMinus: i64(0)},
		})
		alchemy := makeUp("alchemy", 1205, nil)

		// Case 1: sole upstream.
		req1 := createTestRequest(map[string]interface{}{"blockHash": hashTip})
		req1.SetUpstreams([]common.Upstream{prism})
		handled, resp, err := upstreamPreForward_eth_getLogs(ctx, n, prism, req1)
		assert.False(t, handled, "sole remaining head-guarded upstream must be allowed to try")
		assert.Nil(t, resp)
		assert.NoError(t, err)

		// Case 2: alchemy already failed (no longer Untried).
		req2 := createTestRequest(map[string]interface{}{"blockHash": hashTip})
		req2.SetUpstreams([]common.Upstream{prism, alchemy})
		req2.ErrorsByUpstream.Store(alchemy, common.NewErrEndpointMissingData(fmt.Errorf("miss"), alchemy))
		handled, resp, err = upstreamPreForward_eth_getLogs(ctx, n, prism, req2)
		assert.False(t, handled, "when peer already failed, behind head-guarded upstream must still try")
		assert.Nil(t, resp)
		assert.NoError(t, err)
	})

	t.Run("unknown blockHash fails open", func(t *testing.T) {
		n := newNet(map[string]int64{}, nil)
		prism := makeUp("prism", 1200, &common.EvmBlockAvailabilityConfig{
			Lower: &common.EvmAvailabilityBoundConfig{ExactBlock: i64(1000)},
			Upper: &common.EvmAvailabilityBoundConfig{LatestBlockMinus: i64(0)},
		})
		req := createTestRequest(map[string]interface{}{"blockHash": hashUnknown})
		req.SetUpstreams([]common.Upstream{prism})

		handled, resp, err := upstreamPreForward_eth_getLogs(ctx, n, prism, req)
		assert.False(t, handled)
		assert.Nil(t, resp)
		assert.NoError(t, err)
	})
}
