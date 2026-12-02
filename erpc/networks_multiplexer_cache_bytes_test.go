package erpc

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/architecture/evm"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/util"
	"github.com/h2non/gock"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestNetwork_MultiplexerAndMemoryCache_ByteSafety verifies that ParseFromStream's
// in-place search and >256 KiB zero-copy slice never corrupt or alias pooled
// buffers across Multiplexer fan-out, MemoryConnector (Ristretto) caching (with
// and without zstd compression), Response.Release(), and subsequent buffer pool reuse.
func TestNetwork_MultiplexerAndMemoryCache_ByteSafety(t *testing.T) {
	cases := []struct {
		name        string
		logCount    int // 20 (~8 KiB <= 256 KiB pooled) vs 1000 (~384 KiB > 256 KiB zero-copy)
		compression bool
	}{
		{name: "small_uncompressed", logCount: 20, compression: false},
		{name: "large_uncompressed", logCount: 1000, compression: false},
		{name: "small_compressed", logCount: 20, compression: true},
		{name: "large_compressed", logCount: 1000, compression: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			util.ResetGock()
			t.Cleanup(util.ResetGock)
			util.SetupMocksForEvmStatePoller()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			wantResult := buildTestLogsResult(tc.logCount)
			upstreamBody := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":%s}`, wantResult)

			var upstreamCalls atomic.Int32
			gock.New("http://rpc1.localhost").
				Post("").
				Filter(func(r *http.Request) bool {
					body := util.SafeReadBody(r)
					if strings.Contains(body, "eth_getLogs") {
						upstreamCalls.Add(1)
						return true
					}
					return false
				}).
				Reply(200).
				Delay(60 * time.Millisecond).
				SetHeader("Content-Type", "application/json").
				BodyString(upstreamBody)

			network := setupTestNetworkForMultiplexer(t, ctx)

			memConn, err := data.NewMemoryConnector(ctx, &log.Logger, "mem-byte-safety", &common.MemoryConnectorConfig{
				MaxItems:     10_000,
				MaxTotalSize: "100MB",
			})
			require.NoError(t, err)
			t.Cleanup(func() { memConn.Close() })

			compEnabled := tc.compression
			cacheCfg := &common.CacheConfig{
				Compression: &common.CompressionConfig{
					Enabled:   &compEnabled,
					Algorithm: "zstd",
					ZstdLevel: "fastest",
					Threshold: 1024,
				},
			}
			cacheCfg.SetDefaults()
			cache, err := evm.NewEvmJsonRpcCache(ctx, &log.Logger, cacheCfg)
			require.NoError(t, err)

			maxItemSize := "2MB"
			policy, err := data.NewCachePolicy(&common.CachePolicyConfig{
				Connector:   memConn.Id(),
				Network:     "evm:123",
				Method:      "eth_getLogs",
				Finality:    common.DataFinalityStateFinalized,
				MaxItemSize: &maxItemSize,
			}, memConn)
			require.NoError(t, err)
			cache.SetPolicies([]*data.CachePolicy{policy})
			network.cacheDal = cache.WithProjectId("test")

			// 1. Fire 8 concurrent identical finalized eth_getLogs calls with distinct IDs.
			const callers = 8
			var wg sync.WaitGroup
			wg.Add(callers)
			resps := make([]*common.NormalizedResponse, callers)
			errs := make([]error, callers)

			for i := range callers {
				go func(idx int) {
					defer wg.Done()
					id := 100 + idx
					body := []byte(fmt.Sprintf(
						`{"jsonrpc":"2.0","id":%d,"method":"eth_getLogs","params":[{"fromBlock":"0x64","toBlock":"0x64"}]}`,
						id,
					))
					req := common.NewNormalizedRequest(body)
					resps[idx], errs[idx] = network.Forward(ctx, req)
				}(i)
			}
			wg.Wait()

			require.Equal(t, int32(1), upstreamCalls.Load(), "multiplexer should coalesce all callers into 1 upstream call")

			for i := range callers {
				require.NoError(t, errs[i], "caller %d failed", i)
				require.NotNil(t, resps[i], "caller %d got nil response", i)

				jrr, err := resps[i].JsonRpcResponse(ctx)
				require.NoError(t, err)
				assert.EqualValues(t, 100+i, jrr.ID(), "caller %d id mismatch", i)
				assert.Equal(t, wantResult, jrr.GetResultBytes(), "caller %d result bytes mismatch", i)

				var wire bytes.Buffer
				_, err = resps[i].WriteTo(&wire)
				require.NoError(t, err)
				assert.Equal(t, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":%s}`, 100+i, wantResult), wire.String())
			}

			// Release all responses (waits for async cache writes via pendingOps, then calls jrr.Free()).
			for i := range callers {
				resps[i].Release()
			}

			// Wait for Ristretto's async admission buffer to settle before testing cache reads.
			require.Eventually(t, func() bool {
				probeReq := common.NewNormalizedRequest([]byte(
					`{"jsonrpc":"2.0","id":999,"method":"eth_getLogs","params":[{"fromBlock":"0x64","toBlock":"0x64"}]}`,
				))
				probeReq.SetNetwork(network)
				probeReq.SetCacheDal(network.cacheDal)
				cached, err := network.cacheDal.Get(ctx, probeReq)
				if err != nil || cached == nil {
					return false
				}
				cached.Release()
				return true
			}, 2*time.Second, 10*time.Millisecond, "cached entry should become visible in MemoryConnector")

			// 2. Aggressively churn util.BorrowBuf/ReturnBuf and ParseFromStream with poison bytes + GC.
			churnBufferPoolWithPoisonBytes(t)
			runtime.GC()

			// 3. Read concurrently from cache with no upstream mock remaining; bytes must match verbatim.
			const cacheReaders = 4
			var readWg sync.WaitGroup
			readWg.Add(cacheReaders)
			readErrs := make([]error, cacheReaders)
			readResps := make([]*common.NormalizedResponse, cacheReaders)

			for i := range cacheReaders {
				go func(idx int) {
					defer readWg.Done()
					id := 200 + idx
					req := common.NewNormalizedRequest([]byte(fmt.Sprintf(
						`{"jsonrpc":"2.0","id":%d,"method":"eth_getLogs","params":[{"fromBlock":"0x64","toBlock":"0x64"}]}`,
						id,
					)))
					readResps[idx], readErrs[idx] = network.Forward(ctx, req)
				}(i)
			}
			readWg.Wait()

			assert.Equal(t, int32(1), upstreamCalls.Load(), "cache hits must not call upstream again")
			for i := range cacheReaders {
				require.NoError(t, readErrs[i], "cache reader %d failed", i)
				require.NotNil(t, readResps[i])
				assert.True(t, readResps[i].FromCache(), "reader %d should be served from MemoryConnector", i)

				jrr, err := readResps[i].JsonRpcResponse(ctx)
				require.NoError(t, err)
				assert.EqualValues(t, 200+i, jrr.ID(), "cache reader %d id mismatch", i)
				assert.Equal(t, wantResult, jrr.GetResultBytes(), "cache reader %d bytes corrupted after pool reuse", i)

				var wire bytes.Buffer
				_, err = readResps[i].WriteTo(&wire)
				require.NoError(t, err)
				assert.Equal(t, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":%s}`, 200+i, wantResult), wire.String())
				readResps[i].Release()
			}
		})
	}
}

func buildTestLogsResult(count int) []byte {
	var b bytes.Buffer
	b.WriteByte('[')
	for i := range count {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(
			&b,
			`{"address":"0x%040x","topics":["0x%064x","0x%064x"],"data":"0x%0128x","blockNumber":"0x64","logIndex":"0x%x","removed":false}`,
			i+1, i+1, i+2, i+1, i,
		)
	}
	b.WriteByte(']')
	return b.Bytes()
}

func churnBufferPoolWithPoisonBytes(t *testing.T) {
	t.Helper()
	poisonSmall := bytes.Repeat([]byte("Z"), 16*1024)
	poisonLarge := bytes.Repeat([]byte("Q"), 384*1024)

	for i := range 32 {
		buf := util.BorrowBuf()
		buf.Write(poisonSmall)
		util.ReturnBuf(buf)

		payload := poisonSmall
		if i%4 == 0 {
			payload = poisonLarge
		}
		env := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":"%s"}`, i+1, payload)
		r := &common.JsonRpcResponse{}
		require.NoError(t, r.ParseFromStream(nil, strings.NewReader(env), len(env)))
		r.Free()
	}
}
