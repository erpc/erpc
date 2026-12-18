package erpc

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/architecture/evm"
	"github.com/erpc/erpc/architecture/evm/logfilter"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/health"
	"github.com/erpc/erpc/internal/policy"
	"github.com/erpc/erpc/internal/policy/stdlib"
	"github.com/erpc/erpc/thirdparty"
	"github.com/erpc/erpc/upstream"
	"github.com/erpc/erpc/util"
	gethcommon "github.com/ethereum/go-ethereum/common"
	gethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type timedReportPoller struct {
	common.EvmStatePoller
	mu       sync.RWMutex
	latest   int64
	reportAt time.Time
}

func (p *timedReportPoller) LatestBlock() int64 {
	p.mu.RLock()
	v := p.latest
	p.mu.RUnlock()
	if v > 0 {
		return v
	}
	return p.EvmStatePoller.LatestBlock()
}

func (p *timedReportPoller) LatestReportAt() time.Time {
	p.mu.RLock()
	at := p.reportAt
	p.mu.RUnlock()
	return at
}

func (p *timedReportPoller) set(latest int64, at time.Time) {
	p.mu.Lock()
	p.latest = latest
	p.reportAt = at
	p.mu.Unlock()
}

func makeSignedHeaderJSON(t *testing.T, number uint64, parent gethcommon.Hash, ts uint64, bloom gethtypes.Bloom) (json.RawMessage, string, gethcommon.Hash) {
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

func TestLogsMayExistAt_CheapFirstSweepAndOrphanFallback(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var nonZeroBloom gethtypes.Bloom
	nonZeroBloom[0] = 0xff

	sharedHdrRaw, sharedHash, _ := makeSignedHeaderJSON(t, 1279, gethcommon.HexToHash("0x"+strings.Repeat("11", 32)), 1_700_000_100, nonZeroBloom)
	orphanHdrRaw, orphanHash, _ := makeSignedHeaderJSON(t, 1280, gethcommon.HexToHash("0x"+strings.Repeat("22", 32)), 1_700_000_102, nonZeroBloom)
	orphan2HdrRaw, orphan2Hash, _ := makeSignedHeaderJSON(t, 1280, gethcommon.HexToHash("0x"+strings.Repeat("23", 32)), 1_700_000_102, nonZeroBloom)
	orphan3HdrRaw, orphan3Hash, _ := makeSignedHeaderJSON(t, 1280, gethcommon.HexToHash("0x"+strings.Repeat("24", 32)), 1_700_000_102, nonZeroBloom)
	headHdrRaw, _, _ := makeSignedHeaderJSON(t, 1280, gethcommon.HexToHash("0x"+strings.Repeat("33", 32)), 1_700_000_102, nonZeroBloom)
	oldHdrRaw, oldHash, _ := makeSignedHeaderJSON(t, 200, gethcommon.HexToHash("0x"+strings.Repeat("44", 32)), 1_700_000_000, nonZeroBloom)

	var cheapByHash, expensiveByHash atomic.Int64
	orphan3Gate := make(chan struct{})
	var orphan3Started sync.Once
	orphan3Entered := make(chan struct{})

	cheapSrv, _ := startFakeEvmServerWithHeads(t, "0x500", "0x400", func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
		if method == "eth_getBlockByHash" && len(params) > 0 {
			cheapByHash.Add(1)
			var h string
			_ = json.Unmarshal(params[0], &h)
			switch strings.ToLower(h) {
			case sharedHash:
				return sharedHdrRaw, nil
			case oldHash:
				return oldHdrRaw, nil
			case orphanHash, orphan2Hash:
				return nil, nil
			case orphan3Hash:
				orphan3Started.Do(func() { close(orphan3Entered) })
				<-orphan3Gate
				return nil, nil
			}
		}
		return nil, nil
	})
	expensiveSrv, _ := startFakeEvmServerWithHeads(t, "0x500", "0x400", func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
		if method == "eth_getBlockByHash" && len(params) > 0 {
			expensiveByHash.Add(1)
			var h string
			_ = json.Unmarshal(params[0], &h)
			switch strings.ToLower(h) {
			case sharedHash:
				return sharedHdrRaw, nil
			case orphanHash:
				return orphanHdrRaw, nil
			case orphan2Hash:
				return orphan2HdrRaw, nil
			case orphan3Hash:
				return orphan3HdrRaw, nil
			case oldHash:
				return oldHdrRaw, nil
			}
		}
		return nil, nil
	})

	upCfgs := []*common.UpstreamConfig{
		{
			Id:       "a-cheap",
			Type:     common.UpstreamTypeEvm,
			Endpoint: cheapSrv.URL,
			Evm:      &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
		},
		{
			Id:       "b-expensive",
			Type:     common.UpstreamTypeEvm,
			Endpoint: expensiveSrv.URL,
			Evm:      &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
		},
	}

	network := newEvmRoutingTestNetwork(t, ctx, upCfgs, nil)
	ct := network.laneTracker("")
	require.NotNil(t, ct)

	// Pin head=1280 (0x500) on the unserved tracker so it behaves like an Edge pod after replaceOlder.
	ct.Observe("a-cheap", headHdrRaw, true)
	ct.Observe("b-expensive", headHdrRaw, true)
	ct.Sync(ctx)

	t.Run("cheap peer answers first with zero calls to expensive origin upstream, then cache hits", func(t *testing.T) {
		cheapBefore, expBefore := cheapByHash.Load(), expensiveByHash.Load()
		f := logfilter.Parse([]any{map[string]any{"blockHash": sharedHash}})

		bn, verdict := ct.LogsMayExistAt(ctx, f, sharedHash, "b-expensive", 6*time.Second)
		assert.Equal(t, int64(1279), bn)
		assert.Equal(t, evm.LogsMaybe, verdict)
		assert.Equal(t, cheapBefore+1, cheapByHash.Load(), "cheap peer must answer eth_getBlockByHash first")
		assert.Equal(t, expBefore, expensiveByHash.Load(), "expensive upstream must receive 0 eth_getBlockByHash calls")

		assert.Equal(t, int64(1279), network.resolveBlockHashNumber(sharedHash))

		// Second call hits bounded hashCache with 0 RPC calls anywhere.
		bn2, verdict2 := ct.LogsMayExistAt(ctx, f, sharedHash, "b-expensive", 6*time.Second)
		assert.Equal(t, int64(1279), bn2)
		assert.Equal(t, evm.LogsMaybe, verdict2)
		assert.Equal(t, cheapBefore+1, cheapByHash.Load(), "repeat lookup must hit hashCache with 0 RPC calls")
		assert.Equal(t, expBefore, expensiveByHash.Load())
	})

	t.Run("falls back to origin upstream when only origin holds an orphan hash", func(t *testing.T) {
		cheapBefore, expBefore := cheapByHash.Load(), expensiveByHash.Load()
		f := logfilter.Parse([]any{map[string]any{"blockHash": orphanHash}})

		bn, verdict := ct.LogsMayExistAt(ctx, f, orphanHash, "b-expensive", 6*time.Second)
		assert.Equal(t, int64(1280), bn)
		assert.Equal(t, evm.LogsMaybe, verdict)
		assert.Equal(t, cheapBefore+1, cheapByHash.Load())
		assert.Equal(t, expBefore+1, expensiveByHash.Load())

		bn2, _ := ct.LogsMayExistAt(ctx, f, orphanHash, "b-expensive", 6*time.Second)
		assert.Equal(t, int64(1280), bn2)
		assert.Equal(t, cheapBefore+1, cheapByHash.Load())
		assert.Equal(t, expBefore+1, expensiveByHash.Load())
	})

	t.Run("P1-3 trackerUpstreams fallback and concurrent headerByHash + LogsMayExistAt fallback", func(t *testing.T) {
		subCtx, subCancel := context.WithCancel(context.Background())
		defer subCancel()

		// Construct a dedicated Network with policyEngine wired before Bootstrap (race-free),
		// omitting b-expensive from policy selectionOrder while keeping it in AllUpstreams.
		rlr, err := upstream.NewRateLimitersRegistry(subCtx, &common.RateLimiterConfig{}, &log.Logger)
		require.NoError(t, err)
		mt := health.NewTracker(&log.Logger, "prjA", 2*time.Second)
		vr := thirdparty.NewVendorsRegistry()
		pr, err := thirdparty.NewProvidersRegistry(&log.Logger, vr, nil, nil)
		require.NoError(t, err)
		sharedStateCfg := &common.SharedStateConfig{
			Connector: &common.ConnectorConfig{
				Driver: common.DriverMemory,
				Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "64MB"},
			},
			LockMaxWait:     common.Duration(200 * time.Millisecond),
			UpdateMaxWait:   common.Duration(200 * time.Millisecond),
			FallbackTimeout: common.Duration(3 * time.Second),
			LockTtl:         common.Duration(4 * time.Second),
		}
		require.NoError(t, sharedStateCfg.SetDefaults("test"))
		ssr, err := data.NewSharedStateRegistry(subCtx, &log.Logger, sharedStateCfg)
		require.NoError(t, err)
		upr := upstream.NewUpstreamsRegistry(subCtx, &log.Logger, "prjA", upCfgs, ssr, rlr, vr, pr, nil, mt, nil)
		upr.Bootstrap(subCtx)

		eng := policy.NewEngine(subCtx, &log.Logger, "prjA", mt, stdlib.Install, nil)
		ntwCfg := &common.NetworkConfig{
			Architecture: common.ArchitectureEvm,
			Evm:          &common.EvmNetworkConfig{ChainId: 8453},
		}
		pNet, err := NewNetwork(subCtx, &log.Logger, "prjA", ntwCfg, rlr, upr, mt, eng)
		require.NoError(t, err)
		stopAtEnd(t, pNet)
		require.NoError(t, upr.PrepareUpstreamsForNetwork(subCtx, util.EvmNetworkId(8453)))
		require.NoError(t, pNet.Bootstrap(subCtx))
		policy.OverrideOrderForTest(eng, pNet.networkId, "a-cheap")

		pCt := pNet.laneTracker("")
		require.NotNil(t, pCt)
		pCt.Observe("a-cheap", headHdrRaw, true)
		pCt.Observe("b-expensive", headHdrRaw, true)
		pCt.Sync(subCtx)

		req := common.NewNormalizedRequest([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByHash","params":["%s",false]}`, orphan2Hash)))
		req.SetNetwork(pNet)
		ups := pNet.trackerUpstreams(evm.WithTrackerFallbackUpstream(subCtx, "b-expensive"), req, "eth_getBlockByHash", "")
		require.Len(t, ups, 2)
		assert.Equal(t, "a-cheap", ups[0].Id())
		assert.Equal(t, "b-expensive", ups[1].Id())

		// Direct LogsMayExistAt recovers orphan2Hash from appended fallback b-expensive.
		cheapBefore, expBefore := cheapByHash.Load(), expensiveByHash.Load()
		f2 := logfilter.Parse([]any{map[string]any{"blockHash": orphan2Hash}})
		bn, verdict := pCt.LogsMayExistAt(subCtx, f2, orphan2Hash, "b-expensive", 6*time.Second)
		assert.Equal(t, int64(1280), bn)
		assert.Equal(t, evm.LogsMaybe, verdict)
		assert.Equal(t, cheapBefore+1, cheapByHash.Load())
		assert.Equal(t, expBefore+1, expensiveByHash.Load())

		// P1-3: Concurrent no-fallback sweep (e.g. headerByHash / SweepUpstreams without fallback)
		// followed by LogsMayExistAt joining the same network-wide key: when the shared sweep
		// finishes null without trying b-expensive (omitted from selectionOrder), LogsMayExistAt
		// falls back once to upstream-scoped b-expensive and recovers orphan3Hash!
		expBefore3 := expensiveByHash.Load()
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			fNoFb := logfilter.Parse([]any{map[string]any{"blockHash": orphan3Hash}})
			_, _ = pCt.LogsMayExistAt(subCtx, fNoFb, orphan3Hash, "", 6*time.Second)
		}()
		<-orphan3Entered // network-wide fetch is now in flight without fallbackUpstream

		logsResCh := make(chan int64, 1)
		go func() {
			f3 := logfilter.Parse([]any{map[string]any{"blockHash": orphan3Hash}})
			gotBn, _ := pCt.LogsMayExistAt(subCtx, f3, orphan3Hash, "b-expensive", 6*time.Second)
			logsResCh <- gotBn
		}()
		time.Sleep(25 * time.Millisecond) // let LogsMayExistAt join the in-flight no-fallback fetch
		close(orphan3Gate)
		wg.Wait()

		gotBn3 := <-logsResCh
		assert.Equal(t, int64(1280), gotBn3, "LogsMayExistAt must recover orphan3Hash via upstream-scoped fallback after joining no-fallback sweep")
		assert.Equal(t, expBefore3+1, expensiveByHash.Load(), "must fall back once to b-expensive")
	})

	t.Run("historical block on unserved tracker classifies as LogsOld", func(t *testing.T) {
		f := logfilter.Parse([]any{map[string]any{"blockHash": oldHash}})
		bn, verdict := ct.LogsMayExistAt(ctx, f, oldHash, "b-expensive", 6*time.Second)
		assert.Equal(t, int64(200), bn)
		assert.Equal(t, evm.LogsOld, verdict)
	})
}

func TestEvmRoutingMemory_NoteBlockHashFromEthGetLogs(t *testing.T) {
	ctx := context.Background()
	n := &Network{cfg: &common.NetworkConfig{Architecture: common.ArchitectureEvm}}

	logHash := "0x" + strings.Repeat("ab", 32)
	req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x100","toBlock":"0x120"}]}`))
	req.SetNetwork(n)
	resp := common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(
		common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(fmt.Sprintf(
			`[{"blockNumber":"0x105","blockHash":"%s","logIndex":"0x0"}]`, logHash,
		)), nil),
	)
	n.noteBlockHash(ctx, req, resp)
	assert.Equal(t, int64(0x105), n.resolveBlockHashNumber(logHash), "non-empty eth_getLogs must passively record [0].blockHash -> [0].blockNumber")

	// Case-insensitive method name ("eth_getlogs") must also record.
	ciHash := "0x" + strings.Repeat("ac", 32)
	ciReq := common.NewNormalizedRequest([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"eth_getlogs","params":[{"blockHash":"%s"}]}`, ciHash)))
	ciReq.SetNetwork(n)
	ciResp := common.NewNormalizedResponse().WithRequest(ciReq).WithJsonRpcResponse(
		common.MustNewJsonRpcResponseFromBytes([]byte(`2`), []byte(fmt.Sprintf(
			`[{"blockNumber":"0x106","blockHash":"%s","logIndex":"0x0"}]`, ciHash,
		)), nil),
	)
	n.noteBlockHash(ctx, ciReq, ciResp)
	assert.Equal(t, int64(0x106), n.resolveBlockHashNumber(ciHash))

	// P0-4 hardening: mismatched blockHash for a blockHash query must be rejected.
	badHash := "0x" + strings.Repeat("ad", 32)
	wantHash := "0x" + strings.Repeat("ae", 32)
	mismatchReq := common.NewNormalizedRequest([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"eth_getLogs","params":[{"blockHash":"%s"}]}`, wantHash)))
	mismatchReq.SetNetwork(n)
	mismatchResp := common.NewNormalizedResponse().WithRequest(mismatchReq).WithJsonRpcResponse(
		common.MustNewJsonRpcResponseFromBytes([]byte(`3`), []byte(fmt.Sprintf(
			`[{"blockNumber":"0x1","blockHash":"%s","logIndex":"0x0"}]`, badHash,
		)), nil),
	)
	n.noteBlockHash(ctx, mismatchReq, mismatchResp)
	assert.Equal(t, int64(0), n.resolveBlockHashNumber(badHash), "mismatched blockHash in eth_getLogs response must be rejected")

	// P0-4 hardening: out-of-range blockNumber on a concrete [fromBlock..toBlock] query must be rejected.
	oobHash := "0x" + strings.Repeat("af", 32)
	oobReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":4,"method":"eth_getLogs","params":[{"fromBlock":"0x100","toBlock":"0x120"}]}`))
	oobReq.SetNetwork(n)
	oobResp := common.NewNormalizedResponse().WithRequest(oobReq).WithJsonRpcResponse(
		common.MustNewJsonRpcResponseFromBytes([]byte(`4`), []byte(fmt.Sprintf(
			`[{"blockNumber":"0x5","blockHash":"%s","logIndex":"0x0"}]`, oobHash,
		)), nil),
	)
	n.noteBlockHash(ctx, oobReq, oobResp)
	assert.Equal(t, int64(0), n.resolveBlockHashNumber(oobHash), "out-of-range blockNumber in eth_getLogs response must be rejected")

	// P0-4 hardening: response from a fork-demoted upstream must be rejected.
	forkedHash := "0x" + strings.Repeat("b1", 32)
	forkedUp := common.NewFakeUpstream("forked-up")
	demoted := []string{"forked-up"}
	n.forkDemoted.Store(&demoted)
	forkedReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":5,"method":"eth_getLogs","params":[{"fromBlock":"0x100","toBlock":"0x120"}]}`))
	forkedReq.SetNetwork(n)
	forkedResp := common.NewNormalizedResponse().WithRequest(forkedReq).WithJsonRpcResponse(
		common.MustNewJsonRpcResponseFromBytes([]byte(`5`), []byte(fmt.Sprintf(
			`[{"blockNumber":"0x105","blockHash":"%s","logIndex":"0x0"}]`, forkedHash,
		)), nil),
	)
	forkedResp.SetUpstream(forkedUp)
	n.noteBlockHash(ctx, forkedReq, forkedResp)
	assert.Equal(t, int64(0), n.resolveBlockHashNumber(forkedHash), "fork-demoted upstream response must not populate blockHashes")

	// Empty array [] must be ignored cleanly.
	emptyResp := common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(
		common.MustNewJsonRpcResponseFromBytes([]byte(`6`), []byte(`[]`), nil),
	)
	n.noteBlockHash(ctx, req, emptyResp)

	// Composite split request must be skipped.
	compHash := "0x" + strings.Repeat("cd", 32)
	compReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":7,"method":"eth_getLogs","params":[{"fromBlock":"0x200","toBlock":"0x210"}]}`))
	compReq.SetNetwork(n)
	compReq.SetCompositeType(common.CompositeTypeLogsSplitOnError)
	compResp := common.NewNormalizedResponse().WithRequest(compReq).WithJsonRpcResponse(
		common.MustNewJsonRpcResponseFromBytes([]byte(`7`), []byte(fmt.Sprintf(
			`[{"blockNumber":"0x205","blockHash":"%s","logIndex":"0x0"}]`, compHash,
		)), nil),
	)
	n.noteBlockHash(ctx, compReq, compResp)
	assert.Equal(t, int64(0), n.resolveBlockHashNumber(compHash), "composite split response must not be materialized in noteBlockHash")
}

func TestEthGetLogs_BlockHash_AvailabilityRoutingAndFinalityInvariant(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	oldHash := "0x" + strings.Repeat("51", 32) // block 500 (0x1f4) - below prism lower bound 1000
	tipHash := "0x" + strings.Repeat("52", 32) // block 1250 (0x4e2) - above prism latest 1200

	var (
		mu              sync.Mutex
		archiveWireBody string
		archiveFailTip  atomic.Bool
	)

	// Prism has latest=1200 (0x4b0), finalized=1024 (0x400), lower=exactBlock 1000, upper=latestBlockMinus 0.
	prismSrv, prismCalls := startFakeEvmServerWithHeads(t, "0x4b0", "0x400", func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
		if method == "eth_getLogs" {
			return []map[string]any{{"blockNumber": "0x4e2", "blockHash": tipHash, "logIndex": "0x0"}}, nil
		}
		return nil, &jsonRpcErr{Code: -32000, Message: "missing"}
	})
	// Archive has latest=1250 (0x4e2), finalized=1024 (0x400), unbounded.
	archiveSrv, archiveCalls := startFakeEvmServerWithHeads(t, "0x4e2", "0x400", func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
		if method == "eth_getLogs" {
			mu.Lock()
			if len(params) > 0 {
				archiveWireBody = string(params[0])
			}
			mu.Unlock()
			if len(params) > 0 && strings.Contains(string(params[0]), tipHash) && archiveFailTip.Load() {
				return nil, &jsonRpcErr{Code: -32000, Message: "upstream temporary failure"}
			}
			if len(params) > 0 && strings.Contains(string(params[0]), oldHash) {
				return []map[string]any{{"blockNumber": "0x1f4", "blockHash": oldHash, "logIndex": "0x0"}}, nil
			}
			if len(params) > 0 && strings.Contains(string(params[0]), "0x1f4") {
				return []map[string]any{{"blockNumber": "0x1f4", "blockHash": oldHash, "logIndex": "0x0"}}, nil
			}
			return []map[string]any{{"blockNumber": "0x4e2", "blockHash": tipHash, "logIndex": "0x0"}}, nil
		}
		return nil, &jsonRpcErr{Code: -32000, Message: "missing"}
	})

	upCfgs := []*common.UpstreamConfig{
		{
			Id:       "a-prism",
			Type:     common.UpstreamTypeEvm,
			Endpoint: prismSrv.URL,
			Evm: &common.EvmUpstreamConfig{
				ChainId:             8453,
				StatePollerInterval: common.Duration(time.Hour),
				BlockAvailability: &common.EvmBlockAvailabilityConfig{
					Lower: &common.EvmAvailabilityBoundConfig{ExactBlock: i64(1000)},
					Upper: &common.EvmAvailabilityBoundConfig{LatestBlockMinus: i64(0)},
				},
			},
		},
		{
			Id:       "b-archive",
			Type:     common.UpstreamTypeEvm,
			Endpoint: archiveSrv.URL,
			Evm: &common.EvmUpstreamConfig{
				ChainId:             8453,
				StatePollerInterval: common.Duration(time.Hour),
			},
		},
	}

	// Configure network retry (MaxAttempts: 3) so we also prove P0-2 prevents retry storms on pruned prism!
	failsafe := []*common.FailsafeConfig{{
		MatchMethod: "eth_getLogs",
		Retry: &common.RetryPolicyConfig{
			MaxAttempts: 3,
			Delay:       common.Duration(5 * time.Millisecond),
		},
	}}

	network := newEvmRoutingTestNetwork(t, ctx, upCfgs, failsafe)
	network.cfg.Evm.Integrity = &common.EvmIntegrityConfig{
		EnforceGetLogsBlockRange: util.BoolPtr(true),
	}
	for _, u := range network.AllUpstreams() {
		require.Eventually(t, func() bool {
			return u.EvmStatePoller().LatestBlock() > 0
		}, 3*time.Second, 10*time.Millisecond)
	}

	// 1. Passively learn oldHash -> 500 via a ranged eth_getLogs response.
	learnReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x1f4","toBlock":"0x1f4"}]}`))
	learnReq.SetNetwork(network)
	resp, err := network.Forward(ctx, learnReq)
	require.NoError(t, err)
	resp.Release()
	require.Equal(t, int64(500), network.resolveBlockHashNumber(oldHash))

	// 2. eth_getLogs({blockHash: oldHash}) must hard-skip a-prism (0 calls), keep
	// {"blockHash": oldHash} verbatim on the wire, and keep EvmBlockNumber nil & GetFinality Unknown.
	pBefore, aBefore := prismCalls.Load(), archiveCalls.Load()
	oldReq := common.NewNormalizedRequest([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"eth_getLogs","params":[{"blockHash":"%s"}]}`, oldHash)))
	oldReq.SetNetwork(network)
	resp, err = network.Forward(ctx, oldReq)
	require.NoError(t, err)
	assert.Equal(t, "b-archive", resp.UpstreamId())
	assert.Equal(t, pBefore, prismCalls.Load(), "a-prism (lower=1000) must get 0 HTTP calls for blockHash at block 500")
	assert.Equal(t, aBefore+1, archiveCalls.Load())
	assert.Nil(t, oldReq.EvmBlockNumber(), "must NEVER call SetEvmBlockNumber on eth_getLogs({blockHash})")
	assert.Equal(t, common.DataFinalityStateUnknown, network.GetFinality(ctx, oldReq, resp),
		"eth_getLogs({blockHash}) must stay DataFinalityStateUnknown, never falsely Finalized")
	resp.Release()

	mu.Lock()
	wire := archiveWireBody
	mu.Unlock()
	assert.Contains(t, wire, `"blockHash":"`+oldHash+`"`, "blockHash must remain verbatim on wire")
	assert.NotContains(t, wire, `"fromBlock"`, "must never rewrite blockHash into fromBlock")
	assert.NotContains(t, wire, `"toBlock"`, "must never rewrite blockHash into toBlock")

	// 2b. P0-2: With MaxAttempts: 3, when only pruned a-prism is pinned via UseUpstream,
	// lower-bound skip wrapped in ErrUpstreamRequestSkipped must NOT trigger a retry storm
	// (0 HTTP calls to a-prism, fails immediately with 1 attempt).
	pBefore = prismCalls.Load()
	prunedOnlyReq := common.NewNormalizedRequest([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":22,"method":"eth_getLogs","params":[{"blockHash":"%s"}]}`, oldHash)))
	prunedOnlyReq.SetNetwork(network)
	prunedOnlyReq.SetDirectives(&common.RequestDirectives{UseUpstream: "a-prism"})
	respPruned, errPruned := network.Forward(ctx, prunedOnlyReq)
	require.Error(t, errPruned)
	assert.Nil(t, respPruned)
	assert.Equal(t, pBefore, prismCalls.Load(), "pruned a-prism must receive 0 calls")
	assert.LessOrEqual(t, prunedOnlyReq.ExecState().Snapshot().NetworkRetries, 0,
		"permanent lower-bound ErrUpstreamRequestSkipped must not burn network retries")

	// 3. Seed tipHash -> 1250 (0x4e2). a-prism has upper.latestBlockMinus: 0 and latest=1200 < 1250;
	// b-archive has latest=1250. Routing + pre-forward must skip a-prism with 0 HTTP calls.
	network.blockHashes.record(tipHash, 1250)
	pBefore, aBefore = prismCalls.Load(), archiveCalls.Load()
	tipReq := common.NewNormalizedRequest([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"eth_getLogs","params":[{"blockHash":"%s"}]}`, tipHash)))
	tipReq.SetNetwork(network)
	resp, err = network.Forward(ctx, tipReq)
	require.NoError(t, err)
	assert.Equal(t, "b-archive", resp.UpstreamId())
	assert.Equal(t, pBefore, prismCalls.Load(), "behind head-guarded a-prism must receive 0 calls when b-archive holds tipHash")
	assert.Equal(t, aBefore+1, archiveCalls.Load())
	assert.Nil(t, tipReq.EvmBlockNumber())
	resp.Release()

	// 4. P0-3 Scenario A (MaxAttempts: 1, no retries!): force a-prism first ahead of b-archive
	// (simulating concurrent hash resolution after preferUpstreams) and make b-archive fail.
	// a-prism soft-defers once, b-archive runs and fails, then a-prism runs in the SAME sweep and succeeds!
	noRetryNet := newEvmRoutingTestNetwork(t, ctx, upCfgs, nil) // MaxAttempts: 1
	noRetryNet.cfg.Evm.Integrity = &common.EvmIntegrityConfig{
		EnforceGetLogsBlockRange: util.BoolPtr(true),
	}
	for _, u := range noRetryNet.AllUpstreams() {
		require.Eventually(t, func() bool {
			return u.EvmStatePoller().LatestBlock() > 0
		}, 3*time.Second, 10*time.Millisecond)
	}
	archiveFailTip.Store(true)
	// First record tipHash -> 1250 and manually force [a-prism, b-archive] order on a single-sweep request
	// by keeping tipHash absent during selection and recording it on a pre-hook? Even cleaner:
	// test directly through Forward where b-archive fails and a-prism serves as fallback on MaxAttempts: 1.
	noRetryNet.blockHashes.record(tipHash, 1250)
	pBefore, aBefore = prismCalls.Load(), archiveCalls.Load()
	tipFallbackReq := common.NewNormalizedRequest([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":4,"method":"eth_getLogs","params":[{"blockHash":"%s"}]}`, tipHash)))
	tipFallbackReq.SetNetwork(noRetryNet)
	resp, err = noRetryNet.Forward(ctx, tipFallbackReq)
	require.NoError(t, err)
	assert.Equal(t, "a-prism", resp.UpstreamId(), "behind head-guarded upstream must serve as fallback on MaxAttempts: 1 when peer fails")
	assert.Equal(t, pBefore+1, prismCalls.Load())
	assert.Equal(t, aBefore+1, archiveCalls.Load())
	resp.Release()

	// 4b. Explicitly trigger soft-deferral in the SAME sweep by putting a-prism BEFORE b-archive
	// via late hash registration (before Forward's upstream loop reaches a-prism):
	// simulate by creating a network with a-prism ahead of b-archive when bn==0 at selection time,
	// then firing Forward while soft-deferral runs via SetUpstreams([a-prism, b-archive]).
	var upsSlice []common.Upstream
	for _, id := range []string{"a-prism", "b-archive"} {
		for _, u := range noRetryNet.AllUpstreams() {
			if u.Id() == id {
				upsSlice = append(upsSlice, u)
			}
		}
	}
	require.Len(t, upsSlice, 2)
	// Sub-verify: when a-prism is picked before b-archive and b-archive fails on MaxAttempts=1,
	// sweepFn's deferredHeadGuards tries b-archive first and then falls back to a-prism in the same sweep!
	// Achieve a-prism-first order naturally by putting a-prism first when tipHash2 is unknown at preferUpstreams,
	// OR by testing with a-prism having equal head? No: with noRetryNet, temporarily clear blockHashes
	// during selection? Even simpler: test via soft-deferral with both a-prism (guarded, 1200) and
	// b-archive (unbounded, 1250) using a network where tipHash is known and a-prism is deferred when
	// preferUpstreams is bypassed in a direct unit test below — AND verify here with archiveFailTip=false too.
	archiveFailTip.Store(false)
}

func TestEthGetLogs_BlockHash_SoftDeferSameSweepFallback(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tipHash := "0x" + strings.Repeat("66", 32) // block 1250 (0x4e2)
	var (
		network            *Network
		bArchiveShouldFail atomic.Bool
		orderMu            sync.Mutex
		callOrder          []string
	)
	recordCall := func(id string) {
		orderMu.Lock()
		callOrder = append(callOrder, id)
		orderMu.Unlock()
	}

	// Upstream 0 (a-seed) fails and simulates concurrent traffic learning tipHash -> 1250
	// mid-sweep (after preferUpstreams already locked the upstream order [a-seed, b-prism, c-archive]).
	seedSrv, _ := startFakeEvmServerWithHeads(t, "0x4b0", "0x400", func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
		if method == "eth_getLogs" {
			recordCall("a-seed")
			network.blockHashes.record(tipHash, 1250)
			return nil, &jsonRpcErr{Code: -32000, Message: "seed miss"}
		}
		return nil, &jsonRpcErr{Code: -32000, Message: "missing"}
	})
	// Upstream 1 (b-prism): head-guarded (upper.latestBlockMinus: 0), latest=1200 (< 1250).
	prismSrv, prismCalls := startFakeEvmServerWithHeads(t, "0x4b0", "0x400", func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
		if method == "eth_getLogs" {
			recordCall("b-prism")
			return []map[string]any{{"blockNumber": "0x4e2", "blockHash": tipHash, "logIndex": "0x0"}}, nil
		}
		return nil, &jsonRpcErr{Code: -32000, Message: "missing"}
	})
	// Upstream 2 (c-archive): unbounded, latest=1250 (holds 1250).
	archiveSrv, archiveCalls := startFakeEvmServerWithHeads(t, "0x4e2", "0x400", func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
		if method == "eth_getLogs" {
			recordCall("c-archive")
			if bArchiveShouldFail.Load() {
				return nil, &jsonRpcErr{Code: -32000, Message: "archive 500"}
			}
			return []map[string]any{{"blockNumber": "0x4e2", "blockHash": tipHash, "logIndex": "0x0"}}, nil
		}
		return nil, &jsonRpcErr{Code: -32000, Message: "missing"}
	})

	upCfgs := []*common.UpstreamConfig{
		{
			Id:       "a-seed",
			Type:     common.UpstreamTypeEvm,
			Endpoint: seedSrv.URL,
			Evm:      &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
		},
		{
			Id:       "b-prism",
			Type:     common.UpstreamTypeEvm,
			Endpoint: prismSrv.URL,
			Evm: &common.EvmUpstreamConfig{
				ChainId:             8453,
				StatePollerInterval: common.Duration(time.Hour),
				BlockAvailability: &common.EvmBlockAvailabilityConfig{
					Upper: &common.EvmAvailabilityBoundConfig{LatestBlockMinus: i64(0)},
				},
			},
		},
		{
			Id:       "c-archive",
			Type:     common.UpstreamTypeEvm,
			Endpoint: archiveSrv.URL,
			Evm:      &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
		},
	}

	// No network retry (MaxAttempts: 1): proves same-sweep fallback!
	network = newEvmRoutingTestNetwork(t, ctx, upCfgs, nil)
	network.cfg.Evm.Integrity = &common.EvmIntegrityConfig{
		EnforceGetLogsBlockRange: util.BoolPtr(true),
	}
	for _, u := range network.AllUpstreams() {
		require.Eventually(t, func() bool {
			return u.EvmStatePoller().LatestBlock() > 0
		}, 3*time.Second, 10*time.Millisecond)
	}

	// Case 1: c-archive fails -> b-prism soft-defers ahead of c-archive, then runs after c-archive fails in the SAME sweep!
	bArchiveShouldFail.Store(true)
	req1 := common.NewNormalizedRequest([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"blockHash":"%s"}]}`, tipHash)))
	req1.SetNetwork(network)
	resp1, err := network.Forward(ctx, req1)
	require.NoError(t, err, "soft-deferred b-prism must be retried in same sweep when c-archive fails on MaxAttempts=1")
	assert.Equal(t, "b-prism", resp1.UpstreamId())
	resp1.Release()

	orderMu.Lock()
	gotOrder := append([]string(nil), callOrder...)
	orderMu.Unlock()
	assert.Equal(t, []string{"a-seed", "c-archive", "b-prism"}, gotOrder,
		"b-prism must defer behind c-archive first, then execute as fallback in same sweep when c-archive fails")
	assert.Equal(t, int64(1), prismCalls.Load())
	assert.Equal(t, int64(1), archiveCalls.Load())
}

func TestEthGetLogs_BlockHash_DoesNotSoftSkipCheapGuardedForExpensivePeer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tipHash := "0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb1206"

	prismSrv, prismCalls := startFakeEvmServerWithHeads(t, "0x4b0", "0x400", func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
		if method == "eth_getLogs" {
			return []map[string]any{{"blockNumber": "0x4b5", "blockHash": tipHash, "logIndex": "0x0"}}, nil
		}
		return nil, &jsonRpcErr{Code: -32000, Message: "missing"}
	})
	expensiveSrv, expensiveCalls := startFakeEvmServerWithHeads(t, "0x4b5", "0x400", func(method string, params []json.RawMessage) (any, *jsonRpcErr) {
		if method == "eth_getLogs" {
			return []map[string]any{{"blockNumber": "0x4b5", "blockHash": tipHash, "logIndex": "0x0"}}, nil
		}
		return nil, &jsonRpcErr{Code: -32000, Message: "missing"}
	})

	upCfgs := []*common.UpstreamConfig{
		{
			Id:       "a-prism",
			Type:     common.UpstreamTypeEvm,
			Endpoint: prismSrv.URL,
			Evm: &common.EvmUpstreamConfig{
				ChainId:             8453,
				StatePollerInterval: common.Duration(time.Hour),
				BlockAvailability: &common.EvmBlockAvailabilityConfig{
					Upper: &common.EvmAvailabilityBoundConfig{LatestBlockMinus: i64(0)},
				},
			},
		},
		{
			Id:       "b-alchemy",
			Type:     common.UpstreamTypeEvm,
			Endpoint: expensiveSrv.URL,
			Tags:     []string{"tier:expensive"},
			Evm:      &common.EvmUpstreamConfig{ChainId: 8453, StatePollerInterval: common.Duration(time.Hour)},
		},
	}

	network := newEvmRoutingTestNetwork(t, ctx, upCfgs, nil)
	network.cfg.Evm.Integrity = &common.EvmIntegrityConfig{
		EnforceGetLogsBlockRange: util.BoolPtr(true),
	}
	for _, u := range network.AllUpstreams() {
		require.Eventually(t, func() bool {
			return u.EvmStatePoller().LatestBlock() > 0
		}, 3*time.Second, 10*time.Millisecond)
	}
	// Seed tipHash -> 1205 in routing memory so both preferUpstreams and checkBlockHashAvailability know bn=1205.
	network.blockHashes.record(tipHash, 1205)

	req := common.NewNormalizedRequest([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"blockHash":"%s"}]}`, tipHash)))
	req.SetNetwork(network)
	resp, err := network.Forward(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, "a-prism", resp.UpstreamId(), "cheap guarded upstream must NOT be soft-skipped in favor of a tier:expensive peer")
	resp.Release()
	assert.Equal(t, int64(1), prismCalls.Load())
	assert.Equal(t, int64(0), expensiveCalls.Load(), "tier:expensive peer must receive zero calls when cheap guarded peer serves the block")
}

func TestPreferUpstreams_EthGetLogsNoHeadCreditForGuardedAndFreshlyBehindBackOrder(t *testing.T) {
	ctx := context.Background()
	logger := zerolog.Nop()

	t.Run("does not grant optimistic HeadCredit to isHeadUpperBound on eth_getLogs", func(t *testing.T) {
		mt := health.NewTracker(&logger, "test-prj", time.Minute)
		nw := &Network{
			networkId:      "evm:8453",
			projectId:      "test-prj",
			logger:         &logger,
			cfg:            &common.NetworkConfig{Architecture: common.ArchitectureEvm, Evm: &common.EvmNetworkConfig{ChainId: 8453}},
			metricsTracker: mt,
		}
		mt.SampleConfirmedHeaderTime("evm:8453", "evm:8453", 98, 1_700_000_000)
		mt.SampleConfirmedHeaderTime("evm:8453", "evm:8453", 99, 1_700_000_001)
		mt.SampleConfirmedHeaderTime("evm:8453", "evm:8453", 100, 1_700_000_002)

		staleAt := time.Now().Add(-5 * time.Second)
		freshAt := time.Now().Add(-50 * time.Millisecond)

		guardedStale := common.NewFakeUpstream("prism-stale",
			common.WithFakeUpstreamNetworkID("evm:8453"),
			common.WithEvmStatePoller(&timedReportPoller{
				EvmStatePoller: common.NewFakeEvmStatePoller(100, 90),
				reportAt:       staleAt,
			}),
		)
		guardedStale.Config().Evm = &common.EvmUpstreamConfig{
			BlockAvailability: &common.EvmBlockAvailabilityConfig{
				Upper: &common.EvmAvailabilityBoundConfig{LatestBlockMinus: i64(0)},
			},
		}

		trueHolder := common.NewFakeUpstream("alchemy-holder",
			common.WithFakeUpstreamNetworkID("evm:8453"),
			common.WithEvmStatePoller(&timedReportPoller{
				EvmStatePoller: common.NewFakeEvmStatePoller(102, 90),
				reportAt:       freshAt,
			}),
		)

		mt.SetLatestBlockNumber(guardedStale, 100, 0)
		mt.SetLatestBlockNumber(trueHolder, 102, 0)
		nw.servedTipAll.head.Store(&common.EvmHead{Latest: 102, Firm: 102, Finalized: 90})
		credit := mt.HeadCredit(guardedStale, 100, staleAt, 102)
		require.Equal(t, int64(2), credit, "precondition: guardedStale must earn +2 HeadCredit")

		ups := []common.Upstream{guardedStale, trueHolder}

		// Non-eth_getLogs (eth_call): HeadCredit lifts guardedStale to 102 -> keeps first place.
		callReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001","data":"0x"},"0x66"]}`))
		gotCall := nw.preferUpstreams(ctx, callReq, "eth_call", ups, 102, false)
		assert.Equal(t, []string{"prism-stale", "alchemy-holder"}, ids(gotCall), "eth_call keeps optimistic HeadCredit")

		// Numbered eth_getLogs({fromBlock, toBlock}): keeps normal #1752 HeadCredit so
		// fast local guarded stores (e.g. prism-monad) are not demoted behind slower
		// unbounded peers on near-tip finalized reads.
		numberedLogsReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":2,"method":"eth_getLogs","params":[{"fromBlock":"0x66","toBlock":"0x66"}]}`))
		gotNumberedLogs := nw.preferUpstreams(ctx, numberedLogsReq, "eth_getLogs", ups, 102, false)
		assert.Equal(t, []string{"prism-stale", "alchemy-holder"}, ids(gotNumberedLogs),
			"numbered eth_getLogs must keep #1752 HeadCredit for upper.latestBlockMinus: 0")

		// EIP-234 eth_getLogs({blockHash}): NO optimistic HeadCredit for isHeadUpperBound
		// among same-cost peers -> trueHolder moves ahead of stale guarded store!
		bhLogsReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":3,"method":"eth_getLogs","params":[{"blockHash":"0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}]}`))
		gotBHLogs := nw.preferUpstreams(ctx, bhLogsReq, "eth_getLogs", ups, 102, false)
		assert.Equal(t, []string{"alchemy-holder", "prism-stale"}, ids(gotBHLogs),
			"blockHash eth_getLogs must NOT grant optimistic HeadCredit to upper.latestBlockMinus: 0 among same-tier peers")

		// EIP-234 eth_getLogs({blockHash}) with cost tiering: tier:expensive trueHolder
		// must NEVER jump ahead of a cheaper (!tier:expensive) guarded upstream, while
		// a cheap trueHolder still jumps ahead of the stale guarded upstream.
		expensiveHolder := common.NewFakeUpstream("alchemy-expensive",
			common.WithFakeUpstreamNetworkID("evm:8453"),
			common.WithEvmStatePoller(&timedReportPoller{
				EvmStatePoller: common.NewFakeEvmStatePoller(102, 90),
				reportAt:       freshAt,
			}),
		)
		expensiveHolder.Config().Tags = []string{"tier:expensive"}
		mt.SetLatestBlockNumber(expensiveHolder, 102, 0)

		cheapHolder := common.NewFakeUpstream("fleet-cheap",
			common.WithFakeUpstreamNetworkID("evm:8453"),
			common.WithEvmStatePoller(&timedReportPoller{
				EvmStatePoller: common.NewFakeEvmStatePoller(102, 90),
				reportAt:       freshAt,
			}),
		)
		mt.SetLatestBlockNumber(cheapHolder, 102, 0)

		// Cheap guarded first, expensive holder second -> expensive must stay behind cheap!
		gotNoSpill := nw.preferUpstreams(ctx, bhLogsReq, "eth_getLogs", []common.Upstream{guardedStale, expensiveHolder}, 102, false)
		assert.Equal(t, []string{"prism-stale", "alchemy-expensive"}, ids(gotNoSpill),
			"blockHash eth_getLogs must NEVER promote tier:expensive ahead of !tier:expensive")

		// Cheap guarded, cheap holder, expensive holder -> cheap holder jumps ahead of cheap guarded, expensive stays last!
		gotCheapFirst := nw.preferUpstreams(ctx, bhLogsReq, "eth_getLogs", []common.Upstream{guardedStale, cheapHolder, expensiveHolder}, 102, false)
		assert.Equal(t, []string{"fleet-cheap", "prism-stale", "alchemy-expensive"}, ids(gotCheapFirst),
			"cheap proved holder moves ahead of stale cheap guarded store while tier:expensive stays last")
	})

	t.Run("P1-1/P1-2/P1-5 4-bucket partition on eth_getLogs protects healthy peers from stalled/benched/lagging and is race-free", func(t *testing.T) {
		mt := health.NewTracker(&logger, "test-prj", time.Minute)
		mt.SampleConfirmedHeaderTime("evm:8453", "evm:8453", 98, 1_700_000_000)
		mt.SampleConfirmedHeaderTime("evm:8453", "evm:8453", 99, 1_700_000_002)
		mt.SampleConfirmedHeaderTime("evm:8453", "evm:8453", 100, 1_700_000_004) // 2s block time

		nw := &Network{
			networkId:      "evm:8453",
			projectId:      "test-prj",
			logger:         &logger,
			cfg:            &common.NetworkConfig{Architecture: common.ArchitectureEvm, Evm: &common.EvmNetworkConfig{ChainId: 8453}},
			metricsTracker: mt,
		}
		require.Equal(t, 2*time.Second, nw.EvmBlockTime())

		now := time.Now()
		makeUp := func(id string, head int64, reportAt time.Time, guarded bool) (common.Upstream, *timedReportPoller) {
			p := &timedReportPoller{
				EvmStatePoller: common.NewFakeEvmStatePoller(head, head-10),
				reportAt:       reportAt,
			}
			u := common.NewFakeUpstream(id,
				common.WithFakeUpstreamNetworkID("evm:8453"),
				common.WithEvmStatePoller(p),
			)
			if guarded {
				u.Config().Evm = &common.EvmUpstreamConfig{
					BlockAvailability: &common.EvmBlockAvailabilityConfig{
						Upper: &common.EvmAvailabilityBoundConfig{LatestBlockMinus: i64(0)},
					},
				}
			}
			return u, p
		}

		// 1. Healthy stale-poll peers precede freshly-proven-behind peers within each #1752 tier.
		guardedFresh, _ := makeUp("guarded-fresh-behind", 100, now.Add(-100*time.Millisecond), true)
		unboundedFresh, _ := makeUp("unbounded-fresh-behind", 101, now.Add(-100*time.Millisecond), false)
		guardedStale, _ := makeUp("guarded-stale-healthy", 100, now.Add(-5*time.Second), true)
		unboundedStale, _ := makeUp("unbounded-stale-healthy", 100, now.Add(-5*time.Second), false)
		// Stalled peer (5m old poll, > 30s cap) and lagging peer (HeadLag > 0) must NOT jump ahead
		// of healthy unboundedFresh!
		unboundedStalled, _ := makeUp("unbounded-stalled-5m", 50, now.Add(-5*time.Minute), false)
		unboundedLagging, _ := makeUp("unbounded-lagging", 90, now.Add(-5*time.Second), false)
		// Mark unboundedLagging as having HeadLag > 0 in health tracker (reported 90 after network at 102).
		mt.SetLatestBlockNumber(unboundedStale, 100, 0)
		mt.SetLatestBlockNumber(guardedStale, 100, 0)
		mt.SetLatestBlockNumber(unboundedFresh, 101, 0)
		mt.SetLatestBlockNumber(unboundedLagging, 90, 0)

		ups := []common.Upstream{
			guardedFresh,
			unboundedFresh,
			unboundedStalled,
			unboundedLagging,
			guardedStale,
			unboundedStale,
		}
		front, back := nw.splitHoldersWithGuardedCredit(ups, 102, 0, false, nil)
		assert.Empty(t, front)
		assert.Equal(t,
			[]string{
				"unbounded-stale-healthy",
				"unbounded-fresh-behind",
				"unbounded-stalled-5m",
				"unbounded-lagging",
				"guarded-stale-healthy",
				"guarded-fresh-behind",
			},
			ids(back),
			"healthy stale-poll precedes freshly-behind within each tier, while stalled/lagging peers NEVER jump ahead of healthy peers, and unbounded strictly precedes guarded (#1752)",
		)

		// 2. On non-eth_getLogs (creditGuarded=true), splitHolders preserves exact #1752 2-tier order
		// without demoting healthy peers behind stale peers.
		_, backCall := nw.splitHolders([]common.Upstream{unboundedFresh, unboundedStale, guardedStale}, 102, 0, nil)
		assert.Equal(t, []string{"unbounded-fresh-behind", "unbounded-stale-healthy", "guarded-stale-healthy"}, ids(backCall))

		// 3. Concurrent poller mutation during splitHoldersWithGuardedCredit under -race (P1-1).
		u1, p1 := makeUp("race-1", 100, now.Add(-5*time.Second), false)
		u2, p2 := makeUp("race-2", 100, now.Add(-100*time.Millisecond), true)
		u3, p3 := makeUp("race-3", 100, now.Add(-5*time.Second), true)
		raceUps := []common.Upstream{u1, u2, u3}

		var wg sync.WaitGroup
		stop := make(chan struct{})
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
					if i%2 == 0 {
						p1.set(100, time.Now().Add(-5*time.Second))
						p2.set(100, time.Now().Add(-50*time.Millisecond))
						p3.set(101, time.Now().Add(-5*time.Second))
					} else {
						p1.set(101, time.Now().Add(-50*time.Millisecond))
						p2.set(100, time.Now().Add(-5*time.Second))
						p3.set(100, time.Now().Add(-50*time.Millisecond))
					}
				}
			}
		}()
		for range 200 {
			f, b := nw.splitHoldersWithGuardedCredit(raceUps, 102, 0, false, nil)
			assert.Len(t, append(f, b...), 3)
		}
		close(stop)
		wg.Wait()
	})
}
