package erpc

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestArm64LargeDecodeChaos exercises the full eRPC HTTP pipeline (real TCP
// HTTP upstreams with gzip, 4-upstream hedging, authoritative EVM integrity,
// multiplexing, and zstd memory cache) under a seeded concurrent burst of
// multi-megabyte traces, logs, receipts, small calls, and injected faults.
func TestArm64LargeDecodeChaos(t *testing.T) {
	// Pre-build deterministic multi-megabyte payloads and their SHA-256 digests.
	structLogsResult := buildChaosStructLogs(6 * 1024 * 1024) // 6 MiB non-callTracer trace
	structLogsSum := sha256.Sum256(structLogsResult)

	callTracerResult := []byte(`[{"txHash":"0x1111111111111111111111111111111111111111111111111111111111111111","result":{"type":"CALL","from":"0x1111111111111111111111111111111111111111","to":"0x2222222222222222222222222222222222222222","gas":"0x5208","gasUsed":"0x5208"}}]`)
	callTracerSum := sha256.Sum256(callTracerResult)

	logsResult := buildTestLogsResult(10_000) // ~4 MiB eth_getLogs
	logsSum := sha256.Sum256(logsResult)

	receiptsResult := buildChaosReceipts(2 * 1024 * 1024) // ~2 MiB eth_getBlockReceipts
	receiptsSum := sha256.Sum256(receiptsResult)

	rawCtrlErrData := "0x" + strings.Repeat("ab", 160*1024) // >256 KiB revert payload with raw \t in message

	// Pre-compress large trace payload so upstreams exercise real gzip decompression too.
	gzipBytes := func(raw []byte) []byte {
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		_, _ = zw.Write(raw)
		_ = zw.Close()
		return buf.Bytes()
	}

	var totalUpstreamReqs atomic.Int64
	var injected500s atomic.Int64
	var injectedTruncated atomic.Int64

	// Start 4 real HTTP upstream servers with distinct latency/fault profiles:
	// - up0: slow on traces (forces hedging to up1..up3) + occasional HTTP 500
	// - up1: fast + gzip-encoded responses
	// - up2: medium latency + occasional truncated JSON body
	// - up3: fast clean backup
	upstreams := make([]*httptest.Server, 4)
	for idx := range 4 {
		uIdx := idx
		var reqSeq atomic.Int64
		upstreams[uIdx] = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			totalUpstreamReqs.Add(1)
			n := reqSeq.Add(1)
			bodyBytes, _ := io.ReadAll(r.Body)
			var req struct {
				ID     json.RawMessage   `json:"id"`
				Method string            `json:"method"`
				Params []json.RawMessage `json:"params"`
			}
			_ = json.Unmarshal(bodyBytes, &req)
			idStr := "1"
			if len(req.ID) > 0 {
				idStr = string(req.ID)
			}

			// State poller & chain-id probes always succeed fast.
			switch req.Method {
			case "eth_chainId":
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":"0x7b"}`, idStr)
				return
			case "eth_syncing":
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":false}`, idStr)
				return
			case "eth_blockNumber":
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":"0x1000"}`, idStr)
				return
			case "eth_getBlockByNumber":
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"number":"0x1000","hash":"0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","parentHash":"0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","timestamp":"0x67000000","gasUsed":"0x5208","transactions":["0x1111111111111111111111111111111111111111111111111111111111111111"]}}`, idStr)
				return
			}

			// Fault injection on up0 (slow + 500s) and up2 (truncated JSON) to force
			// real hedge/retry fanout across all 4 upstreams.
			if uIdx == 0 {
				if n%4 == 0 {
					injected500s.Add(1)
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = w.Write([]byte(`internal upstream error`))
					return
				}
				time.Sleep(35 * time.Millisecond)
			}
			if uIdx == 2 && n%5 == 0 {
				injectedTruncated.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":[truncated`))
				return
			}

			var full []byte
			switch req.Method {
			case "debug_traceBlockByNumber":
				if len(req.Params) > 1 && strings.Contains(string(req.Params[1]), "callTracer") {
					full = []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":%s}`, idStr, callTracerResult))
				} else {
					full = []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":%s}`, idStr, structLogsResult))
				}
			case "eth_getLogs":
				full = []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":%s}`, idStr, logsResult))
			case "eth_getBlockReceipts":
				full = []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":%s}`, idStr, receiptsResult))
			case "eth_call":
				if len(req.Params) > 0 && strings.Contains(string(req.Params[0]), "dead") {
					full = []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"error":{"code":3,"message":"execution reverted:`+"\t"+`chaos","data":%q}}`, idStr, rawCtrlErrData))
				} else {
					full = []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":"0x000000000000000000000000000000000000000000000000000000000000002a"}`, idStr))
				}
			default:
				full = []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":"0x1"}`, idStr))
			}

			w.Header().Set("Content-Type", "application/json")
			if uIdx == 1 && strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
				w.Header().Set("Content-Encoding", "gzip")
				_, _ = w.Write(gzipBytes(full))
				return
			}
			_, _ = w.Write(full)
		}))
		defer upstreams[uIdx].Close()
	}

	compEnabled := true
	maxItemSize := "8MB"
	upstreamCfgs := make([]*common.UpstreamConfig, 4)
	for i := range 4 {
		upstreamCfgs[i] = &common.UpstreamConfig{
			Id:       fmt.Sprintf("chaos-up-%d", i),
			Endpoint: upstreams[i].URL,
			Type:     common.UpstreamTypeEvm,
			Evm: &common.EvmUpstreamConfig{
				ChainId:             123,
				StatePollerInterval: common.Duration(30 * time.Second),
			},
		}
	}

	cfg := &common.Config{
		Server: &common.ServerConfig{
			MaxTimeout: common.Duration(15 * time.Second).Ptr(),
		},
		Database: &common.DatabaseConfig{
			EvmJsonRpcCache: &common.CacheConfig{
				Compression: &common.CompressionConfig{
					Enabled:   &compEnabled,
					Algorithm: "zstd",
					ZstdLevel: "fastest",
					Threshold: 1024,
				},
				Connectors: []*common.ConnectorConfig{
					{
						Id:     "chaos-mem",
						Driver: common.DriverMemory,
						Memory: &common.MemoryConnectorConfig{
							MaxItems:     1000,
							MaxTotalSize: "128MB",
						},
					},
				},
				Policies: []*common.CachePolicyConfig{
					{
						Network:     "*",
						Method:      "eth_getLogs|eth_getBlockReceipts",
						Finality:    common.DataFinalityStateFinalized,
						Connector:   "chaos-mem",
						MaxItemSize: &maxItemSize,
					},
				},
			},
		},
		Projects: []*common.ProjectConfig{
			{
				Id: "test_project",
				Networks: []*common.NetworkConfig{
					{
						Architecture: "evm",
						Evm: &common.EvmNetworkConfig{
							ChainId: 123,
						},
						Integrity: &common.IntegrityConfig{
							IntegritySettings: common.IntegritySettings{
								Level: "authoritative",
							},
						},
						Failsafe: []*common.FailsafeConfig{
							{
								MatchMethod: "*",
								Hedge: &common.HedgePolicyConfig{
									Delay:    common.NewStaticDuration(15 * time.Millisecond),
									MaxCount: 3,
								},
								Retry: &common.RetryPolicyConfig{
									MaxAttempts: 3,
								},
								Timeout: &common.TimeoutPolicyConfig{
									Duration: common.NewStaticDuration(10 * time.Second),
								},
							},
						},
					},
				},
				Upstreams: upstreamCfgs,
			},
		},
	}

	sendRequest, _, _, shutdown, _ := createServerTestFixtures(cfg, t)
	defer shutdown()

	// Sample peak HeapAlloc concurrently while the chaos storm runs.
	var peakHeap atomic.Uint64
	stopSampler := make(chan struct{})
	var samplerWg sync.WaitGroup
	samplerWg.Add(1)
	go func() {
		defer samplerWg.Done()
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		var ms runtime.MemStats
		for {
			select {
			case <-stopSampler:
				return
			case <-ticker.C:
				runtime.ReadMemStats(&ms)
				for {
					cur := peakHeap.Load()
					if ms.HeapAlloc <= cur || peakHeap.CompareAndSwap(cur, ms.HeapAlloc) {
						break
					}
				}
			}
		}
	}()

	runtime.GC()
	var beforeMS runtime.MemStats
	runtime.ReadMemStats(&beforeMS)

	const workers = 6
	const reqsPerWorker = 10
	var okCount atomic.Int64
	var revertCount atomic.Int64

	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(uint64(20261215+workerID), uint64(workerID*31+7)))
			for i := range reqsPerWorker {
				reqID := workerID*1000 + i + 1
				choice := rng.IntN(6)
				switch choice {
				case 0, 1:
					// Heavy 6 MiB structLogs debug_traceBlockByNumber (hedged across upstreams + authoritative integrity!)
					blockHex := fmt.Sprintf("0x%x", 0x100+rng.IntN(4))
					body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"debug_traceBlockByNumber","params":[%q]}`, reqID, blockHex)
					status, _, respStr := sendRequest(body, nil, nil)
					require.Equal(t, http.StatusOK, status, "structLogs status")
					var env struct {
						ID     int             `json:"id"`
						Result json.RawMessage `json:"result"`
						Error  any             `json:"error"`
					}
					require.NoError(t, json.Unmarshal([]byte(respStr), &env))
					require.Nil(t, env.Error, "structLogs unexpected error: %v", env.Error)
					assert.Equal(t, reqID, env.ID)
					assert.Equal(t, structLogsSum, sha256.Sum256(env.Result), "structLogs payload SHA-256 mismatch")
					okCount.Add(1)

				case 2:
					// Valid callTracer debug_traceBlockByNumber
					body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"debug_traceBlockByNumber","params":["0x100",{"tracer":"callTracer"}]}`, reqID)
					status, _, respStr := sendRequest(body, nil, nil)
					require.Equal(t, http.StatusOK, status)
					var env struct {
						ID     int             `json:"id"`
						Result json.RawMessage `json:"result"`
						Error  any             `json:"error"`
					}
					require.NoError(t, json.Unmarshal([]byte(respStr), &env))
					require.Nil(t, env.Error)
					assert.Equal(t, reqID, env.ID)
					assert.Equal(t, callTracerSum, sha256.Sum256(env.Result))
					okCount.Add(1)

				case 3:
					// 4 MiB eth_getLogs (multiplexed + cached + integrity checked)
					body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"eth_getLogs","params":[{"fromBlock":"0x64","toBlock":"0x64"}]}`, reqID)
					status, _, respStr := sendRequest(body, nil, nil)
					require.Equal(t, http.StatusOK, status)
					var env struct {
						ID     int             `json:"id"`
						Result json.RawMessage `json:"result"`
						Error  any             `json:"error"`
					}
					require.NoError(t, json.Unmarshal([]byte(respStr), &env))
					require.Nil(t, env.Error)
					assert.Equal(t, reqID, env.ID)
					assert.Equal(t, logsSum, sha256.Sum256(env.Result), "eth_getLogs payload SHA-256 mismatch")
					okCount.Add(1)

				case 4:
					// 2 MiB eth_getBlockReceipts (integrity schemaConformance + Receipts())
					body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"eth_getBlockReceipts","params":["0x64"]}`, reqID)
					status, _, respStr := sendRequest(body, nil, nil)
					require.Equal(t, http.StatusOK, status)
					var env struct {
						ID     int             `json:"id"`
						Result json.RawMessage `json:"result"`
						Error  any             `json:"error"`
					}
					require.NoError(t, json.Unmarshal([]byte(respStr), &env))
					require.Nil(t, env.Error)
					assert.Equal(t, reqID, env.ID)
					assert.Equal(t, receiptsSum, sha256.Sum256(env.Result), "eth_getBlockReceipts SHA-256 mismatch")
					okCount.Add(1)

				case 5:
					// Large >256 KiB revert error containing raw \t control byte (tests <=2 MiB parity fallback)
					body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"eth_call","params":[{"to":"0x000000000000000000000000000000000000dead"},"latest"]}`, reqID)
					status, _, respStr := sendRequest(body, nil, nil)
					require.Equal(t, http.StatusOK, status)
					assert.Contains(t, respStr, `"error"`)
					assert.Contains(t, respStr, `execution reverted`)
					revertCount.Add(1)
				}
			}
		}(w)
	}
	wg.Wait()
	close(stopSampler)
	samplerWg.Wait()

	var afterMS runtime.MemStats
	runtime.ReadMemStats(&afterMS)

	peakMiB := float64(peakHeap.Load()) / (1024 * 1024)
	totalAllocMiB := float64(afterMS.TotalAlloc-beforeMS.TotalAlloc) / (1024 * 1024)
	t.Logf("chaos storm complete: ok=%d reverts=%d upstreamReqs=%d injected500s=%d injectedTrunc=%d peakHeap=%.1f MiB totalAlloc=%.1f MiB",
		okCount.Load(), revertCount.Load(), totalUpstreamReqs.Load(),
		injected500s.Load(), injectedTruncated.Load(), peakMiB, totalAllocMiB)

	assert.Equal(t, int64(workers*reqsPerWorker), okCount.Load()+revertCount.Load())
	// With raw Sonic optdec on arm64, 6 workers x 6 MiB hedged traces + 4 MiB logs
	// blows past >1.5-2.5 GiB peak heap. With the central gate, peak heap stays well
	// bounded even under -race.
	maxPeakMiB := 768.0
	if runtime.GOARCH == "arm64" {
		assert.Less(t, peakMiB, maxPeakMiB, "peak heap during chaos burst exceeded budget")
	}
}

func buildChaosStructLogs(targetBytes int) []byte {
	var buf bytes.Buffer
	buf.WriteString(`[{"txHash":"0x1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef","result":{"gas":500000,"failed":false,"returnValue":"","structLogs":[`)
	const entry = `{"pc":123,"op":"PUSH1","gas":499997,"gasCost":3,"depth":1,"stack":["0x60","0x40","0x80","0x00"]}`
	for first := true; buf.Len() < targetBytes; first = false {
		if !first {
			buf.WriteByte(',')
		}
		buf.WriteString(entry)
	}
	buf.WriteString(`]}}]`)
	return buf.Bytes()
}

func buildChaosReceipts(targetBytes int) []byte {
	var buf bytes.Buffer
	buf.WriteByte('[')
	const bloom = "0x" + "0000000000000000000000000000000000000000000000000000000000000000"
	for i := 0; buf.Len() < targetBytes; i++ {
		if i > 0 {
			buf.WriteByte(',')
		}
		fmt.Fprintf(&buf,
			`{"blockHash":"0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","blockNumber":"0x64","transactionHash":"0x%064x","transactionIndex":"0x%x","logsBloom":%q,"status":"0x1","cumulativeGasUsed":"0x5208","gasUsed":"0x5208","type":"0x2","logs":[]}`,
			i+1, i, bloom,
		)
	}
	buf.WriteByte(']')
	return buf.Bytes()
}
