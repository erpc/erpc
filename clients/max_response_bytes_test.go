package clients

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/util"
	"github.com/gorilla/websocket"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubCapNetwork struct {
	common.Network
	cfg *common.NetworkConfig
}

func (s *stubCapNetwork) Id() string                    { return "evm:137" }
func (s *stubCapNetwork) Config() *common.NetworkConfig { return s.cfg }

func newCappedRequest(t *testing.T, id int, maxBytes int64) *common.NormalizedRequest {
	t.Helper()
	req := common.NewNormalizedRequest([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"eth_getLogs","params":[{}]}`, id)))
	capVal := maxBytes
	req.SetNetwork(&stubCapNetwork{
		cfg: &common.NetworkConfig{
			Architecture:     common.ArchitectureEvm,
			MaxResponseBytes: &capVal,
		},
	})
	return req
}

func TestHttpJsonRpcClient_MaxResponseBytes(t *testing.T) {
	t.Run("exact limit succeeds", func(t *testing.T) {
		body := `{"jsonrpc":"2.0","id":1,"result":"0x1234"}`
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}))
		defer srv.Close()

		c := newHttpTestClient(t, srv.URL, nil, nil, nil)
		resp, err := c.SendRequest(context.Background(), newCappedRequest(t, 1, int64(len(body))))
		require.NoError(t, err)
		defer resp.Release()
		jrr, err := resp.JsonRpcResponse()
		require.NoError(t, err)
		assert.Equal(t, `"0x1234"`, jrr.GetResultString())
	})

	t.Run("plain body over limit fast-rejects via Content-Length", func(t *testing.T) {
		var bodyServed atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", strconv.Itoa(4096))
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			// Withhold the body until the client cancels after seeing Content-Length.
			<-r.Context().Done()
			bodyServed.Store(true)
		}))
		defer srv.Close()

		c := newHttpTestClient(t, srv.URL, nil, nil, nil)
		resp, err := c.SendRequest(context.Background(), newCappedRequest(t, 1, 1024))
		require.Error(t, err)
		assert.Nil(t, resp)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeEndpointResponseTooLarge))
		assert.Eventually(t, bodyServed.Load, 2*time.Second, 10*time.Millisecond, "client must cancel/close request immediately on Content-Length fast-reject")
	})

	t.Run("chunked body stops reading once limit is crossed", func(t *testing.T) {
		var written atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			flusher, _ := w.(http.Flusher)
			chunk := []byte(strings.Repeat("x", 32*1024))
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"`))
			// Stream up to 8 MiB; the client should abort long before that.
			for range 256 {
				n, err := w.Write(chunk)
				written.Add(int64(n))
				if flusher != nil {
					flusher.Flush()
				}
				if err != nil {
					return
				}
			}
		}))
		defer srv.Close()

		c := newHttpTestClient(t, srv.URL, nil, nil, nil)
		resp, err := c.SendRequest(context.Background(), newCappedRequest(t, 1, 64*1024))
		require.Error(t, err)
		assert.Nil(t, resp)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeEndpointResponseTooLarge))
		assert.Less(t, written.Load(), int64(4*1024*1024), "client should abort stream instead of draining full body")
	})

	t.Run("gzipped body enforces cap on decompressed bytes", func(t *testing.T) {
		// 256 KiB of zeros compresses to <1 KiB on the wire, but must be rejected
		// under a 16 KiB decompressed cap.
		uncompressed := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":"%s"}`, strings.Repeat("0", 256*1024))
		var gzBuf bytes.Buffer
		gw := gzip.NewWriter(&gzBuf)
		_, err := gw.Write([]byte(uncompressed))
		require.NoError(t, err)
		require.NoError(t, gw.Close())
		require.Less(t, gzBuf.Len(), 4096, "compressed payload should be tiny on wire")

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(gzBuf.Bytes())
		}))
		defer srv.Close()

		c := newHttpTestClient(t, srv.URL, nil, nil, nil)
		resp, err := c.SendRequest(context.Background(), newCappedRequest(t, 1, 16*1024))
		require.Error(t, err)
		assert.Nil(t, resp)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeEndpointResponseTooLarge))
	})

	t.Run("batch response enforces cap and reports exact configured limit on 1-item batch", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `[{"jsonrpc":"2.0","id":1,"result":"%s"}]`, strings.Repeat("b", 4096))
		}))
		defer srv.Close()

		c := newHttpTestClient(t, srv.URL, batchCfg(1, 5*time.Millisecond), nil, nil)
		resp, err := c.SendRequest(context.Background(), newCappedRequest(t, 1, 512))
		require.Error(t, err)
		assert.Nil(t, resp)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeEndpointResponseTooLarge))
		assert.Contains(t, err.Error(), "512 bytes", "1-item batch must report the configured cap, not framing-padded cap")
	})

	t.Run("batch exact-cap multi-item allows JSON array framing whitespace and trailing newline", func(t *testing.T) {
		elem1 := `{"jsonrpc":"2.0","id":1,"result":"0x1234"}`
		elem2 := `{"jsonrpc":"2.0","id":2,"result":"0x5678"}`
		require.Equal(t, len(elem1), len(elem2))
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			// Include spaced delimiter and trailing newline (e.g. json.NewEncoder.Encode).
			_, _ = fmt.Fprintf(w, "[%s, %s]\n", elem1, elem2)
		}))
		defer srv.Close()

		c := newHttpTestClient(t, srv.URL, batchCfg(2, 50*time.Millisecond), nil, nil)
		var wg sync.WaitGroup
		errs := make([]error, 2)
		resps := make([]*common.NormalizedResponse, 2)
		for i := range 2 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				resps[idx], errs[idx] = c.SendRequest(context.Background(), newCappedRequest(t, idx+1, int64(len(elem1))))
			}(i)
		}
		wg.Wait()
		expected := []string{`"0x1234"`, `"0x5678"`}
		for i := range 2 {
			require.NoError(t, errs[i])
			require.NotNil(t, resps[i])
			jrr, jerr := resps[i].JsonRpcResponse()
			require.NoError(t, jerr)
			assert.Equal(t, int64(i+1), jrr.ID())
			assert.Equal(t, expected[i], jrr.GetResultString())
			resps[i].Release()
		}
	})

	t.Run("batch oversized multi-item keeps bystanders retryable with shared sentinel", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `[{"jsonrpc":"2.0","id":1,"result":"0x1"},{"jsonrpc":"2.0","id":2,"result":"%s"}]`, strings.Repeat("b", 4096))
		}))
		defer srv.Close()

		c := newHttpTestClient(t, srv.URL, batchCfg(2, 50*time.Millisecond), nil, nil)
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i := range 2 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				resp, err := c.SendRequest(context.Background(), newCappedRequest(t, idx+1, 512))
				assert.Nil(t, resp)
				errs[idx] = err
			}(i)
		}
		wg.Wait()
		for i := range 2 {
			require.Error(t, errs[i])
			assert.True(t, common.HasErrorCode(errs[i], common.ErrCodeEndpointTransportFailure), "bystander in oversized multi-request batch must receive transport failure, got: %v", errs[i])
			assert.True(t, errors.Is(errs[i], common.ErrSharedResponseLimitExceeded), "bystander error must carry ErrSharedResponseLimitExceeded sentinel")
			assert.False(t, common.HasErrorCode(errs[i], common.ErrCodeEndpointResponseTooLarge), "bystander error must not leak terminal ErrEndpointResponseTooLarge")
			assert.False(t, common.IsClientError(errs[i]), "bystander error must not be classified as client error")
			assert.True(t, common.IsRetryableTowardNetwork(errs[i]), "bystander error must remain retryable toward network")
		}
	})

	t.Run("batch with nil-network internal poller still enforces client-seeded cap", func(t *testing.T) {
		var written atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			flusher, _ := w.(http.Flusher)
			_, _ = w.Write([]byte(`[{"jsonrpc":"2.0","id":1,"result":"0x1"},{"jsonrpc":"2.0","id":2,"result":"`))
			chunk := []byte(strings.Repeat("x", 32*1024))
			for range 256 {
				n, err := w.Write(chunk)
				written.Add(int64(n))
				if flusher != nil {
					flusher.Flush()
				}
				if err != nil {
					return
				}
			}
		}))
		defer srv.Close()

		c := newHttpTestClient(t, srv.URL, batchCfg(2, 50*time.Millisecond), nil, nil)
		c.SetMaxResponseBytes(16 * 1024)

		pollerReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber","params":[]}`))
		clientReq := newCappedRequest(t, 2, 16*1024)

		var wg sync.WaitGroup
		errs := make([]error, 2)
		reqs := []*common.NormalizedRequest{pollerReq, clientReq}
		for i, req := range reqs {
			wg.Add(1)
			go func(idx int, r *common.NormalizedRequest) {
				defer wg.Done()
				_, errs[idx] = c.SendRequest(context.Background(), r)
			}(i, req)
		}
		wg.Wait()
		for i := range 2 {
			require.Error(t, errs[i])
			assert.True(t, errors.Is(errs[i], common.ErrSharedResponseLimitExceeded))
		}
		assert.Less(t, written.Load(), int64(4*1024*1024), "poller sharing a batch must not disable the combined batch read cap")
	})

	t.Run("batch preserves 64-bit integer IDs above 2^53 in both response orders", func(t *testing.T) {
		const idA int64 = 9007199254740992
		const idB int64 = 9007199254740993
		for _, reverse := range []bool{false, true} {
			name := "forward"
			if reverse {
				name = "reverse"
			}
			t.Run(name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					elemA := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":"0xaaaa"}`, idA)
					// elemB exceeds its 128-byte cap while staying under the 256+framing aggregate cap.
					elemB := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":"%s"}`, idB, strings.Repeat("b", 120))
					if reverse {
						_, _ = fmt.Fprintf(w, `[%s,%s]`, elemB, elemA)
					} else {
						_, _ = fmt.Fprintf(w, `[%s,%s]`, elemA, elemB)
					}
				}))
				defer srv.Close()

				c := newHttpTestClient(t, srv.URL, batchCfg(2, 50*time.Millisecond), nil, nil)
				capVal := int64(128)
				mkReq := func(id int64) *common.NormalizedRequest {
					req := common.NewNormalizedRequest([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"eth_call","params":[]}`, id)))
					req.SetNetwork(&stubCapNetwork{cfg: &common.NetworkConfig{Architecture: common.ArchitectureEvm, MaxResponseBytes: &capVal}})
					return req
				}

				var wg sync.WaitGroup
				var respA, respB *common.NormalizedResponse
				var errA, errB error
				wg.Add(2)
				go func() {
					defer wg.Done()
					respA, errA = c.SendRequest(context.Background(), mkReq(idA))
				}()
				go func() {
					defer wg.Done()
					respB, errB = c.SendRequest(context.Background(), mkReq(idB))
				}()
				wg.Wait()

				require.NoError(t, errA, "innocent idA must succeed")
				require.NotNil(t, respA)
				jrrA, err := respA.JsonRpcResponse()
				require.NoError(t, err)
				assert.Equal(t, idA, jrrA.ID())
				assert.Equal(t, `"0xaaaa"`, jrrA.GetResultString())
				respA.Release()

				require.Error(t, errB, "oversized idB must fail with ErrEndpointResponseTooLarge")
				assert.Nil(t, respB)
				assert.True(t, common.HasErrorCode(errB, common.ErrCodeEndpointResponseTooLarge))
			})
		}
	})

	t.Run("batch single-object fallback enforces item cap and isolates callers", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			// Single object for id 1 that exceeds id 1's 128-byte cap (but fits 256+framing aggregate).
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":"%s"}`, strings.Repeat("x", 120))
		}))
		defer srv.Close()

		c := newHttpTestClient(t, srv.URL, batchCfg(2, 50*time.Millisecond), nil, nil)
		var wg sync.WaitGroup
		errs := make([]error, 2)
		resps := make([]*common.NormalizedResponse, 2)
		for i := range 2 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				resps[idx], errs[idx] = c.SendRequest(context.Background(), newCappedRequest(t, idx+1, 128))
			}(i)
		}
		wg.Wait()

		assert.Nil(t, resps[0])
		require.Error(t, errs[0])
		assert.True(t, common.HasErrorCode(errs[0], common.ErrCodeEndpointResponseTooLarge))
		assert.Nil(t, resps[1])
		require.Error(t, errs[1])
		assert.False(t, common.HasErrorCode(errs[1], common.ErrCodeEndpointResponseTooLarge), "id 2 must receive missing-ID error, not id 1's cap error")
	})

	t.Run("batch oversized unaddressed 429 error keeps bystanders retryable", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			// 200-byte error object with id:null exceeds each 128-byte item cap
			// while fitting inside the 280-byte combined batch cap.
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":null,"error":{"code":-32005,"message":"%s"}}`, strings.Repeat("r", 140))
		}))
		defer srv.Close()

		c := newHttpTestClient(t, srv.URL, batchCfg(2, 50*time.Millisecond), nil, nil)
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i := range 2 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				_, errs[idx] = c.SendRequest(context.Background(), newCappedRequest(t, idx+1, 128))
			}(i)
		}
		wg.Wait()
		for i := range 2 {
			require.Error(t, errs[i])
			assert.True(t, errors.Is(errs[i], common.ErrSharedResponseLimitExceeded), "oversized batch-wide error must stay retryable via ErrSharedResponseLimitExceeded, got: %v", errs[i])
			assert.False(t, common.HasErrorCode(errs[i], common.ErrCodeEndpointResponseTooLarge))
			assert.True(t, common.IsRetryableTowardNetwork(errs[i]))
		}
	})

	t.Run("batch rejects duplicate id keys on array element", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"jsonrpc":"2.0","id":1,"id":2,"result":"0xbad"}]`))
		}))
		defer srv.Close()

		c := newHttpTestClient(t, srv.URL, batchCfg(1, 5*time.Millisecond), nil, nil)
		resp, err := c.SendRequest(context.Background(), newCappedRequest(t, 1, 512))
		require.Error(t, err)
		assert.Nil(t, resp)
	})

	t.Run("batch rejects trailing junk after JSON array", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"jsonrpc":"2.0","id":1,"result":"0x1"}] trailing junk`))
		}))
		defer srv.Close()

		c := newHttpTestClient(t, srv.URL, batchCfg(1, 5*time.Millisecond), nil, nil)
		resp, err := c.SendRequest(context.Background(), newCappedRequest(t, 1, 512))
		require.Error(t, err)
		assert.Nil(t, resp)
	})

	t.Run("batch error response does not alias pooled buffer after return", func(t *testing.T) {
		const originalBody = "502 Bad Gateway: ORIGINAL-ERROR-BODY"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(originalBody))
		}))
		defer srv.Close()

		c := newHttpTestClient(t, srv.URL, batchCfg(1, 5*time.Millisecond), nil, nil)
		resp, err := c.SendRequest(context.Background(), newCappedRequest(t, 1, 1024))
		require.Error(t, err)
		assert.Nil(t, resp)

		// Overwrite pooled buffers aggressively; the returned error must stay immutable.
		for range 16 {
			b := util.BorrowBuf()
			b.WriteString(strings.Repeat("X", 128))
			util.ReturnBuf(b)
		}
		assert.Contains(t, err.Error(), "ORIGINAL-ERROR-BODY", "error returned from batch ParseError must not alias a returned pooled buffer")
	})

	t.Run("limitedResponseReadCloser does not panic at MaxInt64", func(t *testing.T) {
		payload := []byte(`{"jsonrpc":"2.0","id":1,"result":"0x1"}`)
		l := &limitedResponseReadCloser{
			rc:       http.NoBody,
			maxBytes: math.MaxInt64,
		}
		buf := make([]byte, 64)
		_, _ = l.Read(buf)

		l2 := &limitedResponseReadCloser{
			rc:       &bytesReadCloser{Reader: bytes.NewReader(payload)},
			maxBytes: math.MaxInt64,
		}
		n, err := l2.Read(buf)
		require.NoError(t, err)
		assert.Equal(t, len(payload), n)
	})
}

func TestWsJsonRpcClient_LargeResponseHandleMessageMemory(t *testing.T) {
	// Build an ~8 MiB eth_getLogs WebSocket response frame. Decoding it into a
	// struct with sonic on arm64 (optdec) used to allocate 9-13x the frame size
	// (~75+ MB) inside handleMessage before even delivering the bytes.
	const logs = 20_000
	var b bytes.Buffer
	b.WriteString(`{"jsonrpc":"2.0","id":1,"result":[`)
	for i := range logs {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"address":"0x%040x","topics":["0x%064x","0x%064x"],"data":"0x%0128x","blockNumber":"0x%x","logIndex":"0x%x","removed":false}`, i, i, i+1, i, 1000+i, i)
	}
	b.WriteString(`]}`)
	frame := b.Bytes()

	lg := log.Logger
	c := &WsJsonRpcClient{
		logger:      &lg,
		pending:     make(map[string]*wsPending),
		subHandlers: make(map[string]func(params []byte)),
	}

	runOnce := func() *wsPendingResult {
		ch := make(chan *wsPendingResult, 1)
		c.pending["1"] = &wsPending{ch: ch}
		c.handleMessage(frame, 1)
		return <-ch
	}

	// Warm up sonic/runtime init paths.
	got := runOnce()
	require.Equal(t, len(frame), len(got.message))

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	got = runOnce()
	runtime.ReadMemStats(&after)

	require.Equal(t, len(frame), len(got.message))
	ratio := float64(after.TotalAlloc-before.TotalAlloc) / float64(len(frame))
	t.Logf("ws handleMessage of %d-byte frame allocated %.4fx the frame (%d B)", len(frame), ratio, after.TotalAlloc-before.TotalAlloc)
	// Normal builds allocate <0.001x (~512 B); -race adds ~0.26x detector overhead.
	// Either way, a regression to copying (1x+) or arm64 optdec DOM decode (9x+) fails.
	assert.Less(t, ratio, 0.5, "handleMessage must not decode or copy the large result payload")

	// Also verify key ordering where "result" precedes "id" in the JSON object.
	var bAfter bytes.Buffer
	bAfter.WriteString(`{"jsonrpc":"2.0","result":[`)
	for i := range logs {
		if i > 0 {
			bAfter.WriteByte(',')
		}
		fmt.Fprintf(&bAfter, `{"address":"0x%040x","topics":["0x%064x","0x%064x"],"data":"0x%0128x","blockNumber":"0x%x","logIndex":"0x%x","removed":false}`, i, i, i+1, i, 1000+i, i)
	}
	bAfter.WriteString(`],"id":1}`)
	frameAfter := bAfter.Bytes()

	runAfter := func() *wsPendingResult {
		ch := make(chan *wsPendingResult, 1)
		c.pending["1"] = &wsPending{ch: ch}
		c.handleMessage(frameAfter, 1)
		return <-ch
	}
	got = runAfter()
	require.Equal(t, len(frameAfter), len(got.message))
	runtime.ReadMemStats(&before)
	got = runAfter()
	runtime.ReadMemStats(&after)
	require.Equal(t, len(frameAfter), len(got.message))
	ratioAfter := float64(after.TotalAlloc-before.TotalAlloc) / float64(len(frameAfter))
	t.Logf("ws handleMessage (id after result) of %d-byte frame allocated %.4fx (%d B)", len(frameAfter), ratioAfter, after.TotalAlloc-before.TotalAlloc)
	assert.Less(t, ratioAfter, 0.5, "handleMessage must not decode or copy large result when id trails result")
}

func TestWsJsonRpcClient_MaxResponseBytes(t *testing.T) {
	t.Run("first frame is bounded without any warmup request", func(t *testing.T) {
		upgrader := websocket.Upgrader{}
		bigResult := strings.Repeat("z", 8192)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			_, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var req struct {
				ID interface{} `json:"id"`
			}
			_ = common.SonicCfg.Unmarshal(msg, &req)
			reply := fmt.Sprintf(`{"jsonrpc":"2.0","id":%v,"result":"%s"}`, req.ID, bigResult)
			_ = conn.WriteMessage(websocket.TextMessage, []byte(reply))
		}))
		defer srv.Close()

		wsURL, err := url.Parse("ws" + strings.TrimPrefix(srv.URL, "http"))
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		ups := common.NewFakeUpstream("ws-first-frame-cap")
		lg := log.Logger
		client, err := NewWsJsonRpcClient(ctx, &lg, "test-proj", ups, wsURL, nil, nil)
		require.NoError(t, err)

		// Frame #1 directly exceeds cap with zero warmup.
		resp, err := client.SendRequest(ctx, newCappedRequest(t, 1, 1024))
		require.Error(t, err)
		assert.Nil(t, resp)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeEndpointResponseTooLarge))
	})

	t.Run("subscription-only connection is bounded via SetMaxResponseBytes", func(t *testing.T) {
		upgrader := websocket.Upgrader{}
		disconnected := make(chan struct{}, 1)
		var clientFrames atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			// Push an oversized notification without waiting for any RPC request.
			notif := fmt.Sprintf(`{"jsonrpc":"2.0","method":"eth_subscription","params":{"subscription":"0x1","result":"%s"}}`, strings.Repeat("n", 8192))
			_ = conn.WriteMessage(websocket.TextMessage, []byte(notif))
			// Verify the client closes the socket immediately due to the local cap
			// rather than processing the notification and sending an orphan unsubscribe.
			if _, _, err := conn.ReadMessage(); err == nil {
				clientFrames.Add(1)
			}
		}))
		defer srv.Close()

		wsURL, err := url.Parse("ws" + strings.TrimPrefix(srv.URL, "http"))
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		ups := common.NewFakeUpstream("ws-sub-only-cap")
		lg := log.Logger
		client, err := NewWsJsonRpcClient(ctx, &lg, "test-proj", ups, wsURL, nil, nil)
		require.NoError(t, err)
		wsClient := client.(*WsJsonRpcClient)
		wsClient.SetMaxResponseBytes(512)
		wsClient.SetOnDisconnect("test", func() {
			select {
			case disconnected <- struct{}{}:
			default:
			}
		})

		select {
		case <-disconnected:
		case <-time.After(2 * time.Second):
			t.Fatal("expected subscription-only connection to tear down on oversized notification")
		}
		assert.Equal(t, int32(0), clientFrames.Load(), "oversized notification must tear down before handleNotification / orphan unsubscribe")
	})
}

func TestWsJsonRpcClient_MaxResponseBytes_SharedConnectionBystanders(t *testing.T) {
	t.Run("concurrent callers attribute leading id to offender and keep bystander retryable", func(t *testing.T) {
		upgrader := websocket.Upgrader{}
		bigResult := strings.Repeat("z", 8192)
		var reqCount atomic.Int32
		bothArrived := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			var firstID interface{}
			for {
				_, msg, err := conn.ReadMessage()
				if err != nil {
					return
				}
				var req struct {
					ID interface{} `json:"id"`
				}
				_ = common.SonicCfg.Unmarshal(msg, &req)
				n := reqCount.Add(1)
				if n == 1 {
					firstID = req.ID
					continue
				}
				if n == 2 {
					close(bothArrived)
					// Leading "id" lets readMessageBounded attribute the oversized frame to firstID only.
					reply := fmt.Sprintf(`{"jsonrpc":"2.0","id":%v,"result":"%s"}`, firstID, bigResult)
					_ = conn.WriteMessage(websocket.TextMessage, []byte(reply))
					return
				}
			}
		}))
		defer srv.Close()

		wsURL, err := url.Parse("ws" + strings.TrimPrefix(srv.URL, "http"))
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		ups := common.NewFakeUpstream("ws-bystander-ups")
		lg := log.Logger
		client, err := NewWsJsonRpcClient(ctx, &lg, "test-proj", ups, wsURL, nil, nil)
		require.NoError(t, err)

		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i := range 2 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				resp, err := client.SendRequest(ctx, newCappedRequest(t, idx+1, 1024))
				assert.Nil(t, resp)
				errs[idx] = err
			}(i)
		}
		<-bothArrived
		wg.Wait()

		var tooLargeCount, sharedRetryableCount int
		for _, err := range errs {
			require.Error(t, err)
			if common.HasErrorCode(err, common.ErrCodeEndpointResponseTooLarge) {
				tooLargeCount++
			} else {
				sharedRetryableCount++
				assert.True(t, common.HasErrorCode(err, common.ErrCodeEndpointTransportFailure))
				assert.True(t, errors.Is(err, common.ErrSharedResponseLimitExceeded))
				assert.False(t, common.IsClientError(err))
				assert.True(t, common.IsRetryableTowardNetwork(err))
			}
		}
		assert.Equal(t, 1, tooLargeCount, "offending caller must get terminal ErrEndpointResponseTooLarge")
		assert.Equal(t, 1, sharedRetryableCount, "innocent bystander must get retryable ErrSharedResponseLimitExceeded")
	})

	t.Run("unattributed trailing-id oversized frame keeps all concurrent callers retryable", func(t *testing.T) {
		upgrader := websocket.Upgrader{}
		bigResult := strings.Repeat("z", 8192)
		var reqCount atomic.Int32
		bothArrived := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			var firstID interface{}
			for {
				_, msg, err := conn.ReadMessage()
				if err != nil {
					return
				}
				var req struct {
					ID interface{} `json:"id"`
				}
				_ = common.SonicCfg.Unmarshal(msg, &req)
				n := reqCount.Add(1)
				if n == 1 {
					firstID = req.ID
					continue
				}
				if n == 2 {
					close(bothArrived)
					// "result" precedes "id", so the truncated prefix has no "id".
					reply := fmt.Sprintf(`{"jsonrpc":"2.0","result":"%s","id":%v}`, bigResult, firstID)
					_ = conn.WriteMessage(websocket.TextMessage, []byte(reply))
					return
				}
			}
		}))
		defer srv.Close()

		wsURL, err := url.Parse("ws" + strings.TrimPrefix(srv.URL, "http"))
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		ups := common.NewFakeUpstream("ws-bystander-trailing-id")
		lg := log.Logger
		client, err := NewWsJsonRpcClient(ctx, &lg, "test-proj", ups, wsURL, nil, nil)
		require.NoError(t, err)

		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i := range 2 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				resp, err := client.SendRequest(ctx, newCappedRequest(t, idx+1, 1024))
				assert.Nil(t, resp)
				errs[idx] = err
			}(i)
		}
		<-bothArrived
		wg.Wait()

		for i := range 2 {
			require.Error(t, errs[i])
			assert.True(t, common.HasErrorCode(errs[i], common.ErrCodeEndpointTransportFailure))
			assert.True(t, errors.Is(errs[i], common.ErrSharedResponseLimitExceeded))
			assert.False(t, common.HasErrorCode(errs[i], common.ErrCodeEndpointResponseTooLarge))
			assert.False(t, common.IsClientError(errs[i]))
			assert.True(t, common.IsRetryableTowardNetwork(errs[i]))
		}
	})

	t.Run("canceled request A late oversized frame does not blame pending request B", func(t *testing.T) {
		upgrader := websocket.Upgrader{}
		bigResult := strings.Repeat("z", 8192)
		for _, leadingID := range []bool{true, false} {
			name := "trailing-id"
			if leadingID {
				name = "leading-id"
			}
			t.Run(name, func(t *testing.T) {
				gotA := make(chan interface{}, 1)
				gotB := make(chan struct{})
				sendLateA := make(chan struct{})
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					conn, err := upgrader.Upgrade(w, r, nil)
					if err != nil {
						return
					}
					defer conn.Close()
					var idA interface{}
					for i := range 2 {
						_, msg, err := conn.ReadMessage()
						if err != nil {
							return
						}
						var req struct {
							ID interface{} `json:"id"`
						}
						_ = common.SonicCfg.Unmarshal(msg, &req)
						if i == 0 {
							idA = req.ID
							gotA <- idA
						} else {
							close(gotB)
						}
					}
					<-sendLateA
					var reply string
					if leadingID {
						reply = fmt.Sprintf(`{"jsonrpc":"2.0","id":%v,"result":"%s"}`, idA, bigResult)
					} else {
						reply = fmt.Sprintf(`{"jsonrpc":"2.0","result":"%s","id":%v}`, bigResult, idA)
					}
					_ = conn.WriteMessage(websocket.TextMessage, []byte(reply))
				}))
				defer srv.Close()

				wsURL, err := url.Parse("ws" + strings.TrimPrefix(srv.URL, "http"))
				require.NoError(t, err)

				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()

				ups := common.NewFakeUpstream("ws-abandoned-late-frame")
				lg := log.Logger
				client, err := NewWsJsonRpcClient(ctx, &lg, "test-proj", ups, wsURL, nil, nil)
				require.NoError(t, err)

				// Send A, wait until server received it, then cancel A.
				ctxA, cancelA := context.WithCancel(ctx)
				doneA := make(chan error, 1)
				go func() {
					_, err := client.SendRequest(ctxA, newCappedRequest(t, 1, 1024))
					doneA <- err
				}()
				<-gotA
				cancelA()
				require.Error(t, <-doneA)

				// Now B is the sole pending request.
				doneB := make(chan error, 1)
				go func() {
					_, err := client.SendRequest(ctx, newCappedRequest(t, 2, 1024))
					doneB <- err
				}()
				<-gotB
				close(sendLateA)

				errB := <-doneB
				require.Error(t, errB)
				assert.True(t, common.HasErrorCode(errB, common.ErrCodeEndpointTransportFailure), "B must get retryable transport failure, got: %v", errB)
				assert.True(t, errors.Is(errB, common.ErrSharedResponseLimitExceeded))
				assert.False(t, common.HasErrorCode(errB, common.ErrCodeEndpointResponseTooLarge), "B must never be blamed for A's late oversized frame")
				assert.True(t, common.IsRetryableTowardNetwork(errB))
			})
		}
	})

	t.Run("active subscription with leading-id RPC overflow attributes terminal error to RPC caller", func(t *testing.T) {
		wsURL, err := url.Parse("ws://127.0.0.1:8546")
		require.NoError(t, err)
		lg := log.Logger
		c := &WsJsonRpcClient{
			Url:         wsURL,
			logger:      &lg,
			upstream:    common.NewFakeUpstream("ws-sub-attributed"),
			projectId:   "test-proj",
			pending:     make(map[string]*wsPending),
			subHandlers: map[string]func(params []byte){"0xsub1": func([]byte) {}},
		}
		ch := make(chan *wsPendingResult, 1)
		c.pending["1"] = &wsPending{ch: ch}

		prefix := []byte(`{"jsonrpc":"2.0","id":1,"result":"` + strings.Repeat("a", 200))
		c.teardownConn(nil, common.NewErrEndpointResponseTooLarge(1024), prefix)
		res := <-ch
		require.Error(t, res.err)
		assert.True(t, common.HasErrorCode(res.err, common.ErrCodeEndpointResponseTooLarge))
	})

	t.Run("active subscription with oversized notification keeps pending caller retryable", func(t *testing.T) {
		wsURL, err := url.Parse("ws://127.0.0.1:8546")
		require.NoError(t, err)
		lg := log.Logger
		c := &WsJsonRpcClient{
			Url:         wsURL,
			logger:      &lg,
			upstream:    common.NewFakeUpstream("ws-sub-bystander"),
			projectId:   "test-proj",
			pending:     make(map[string]*wsPending),
			subHandlers: map[string]func(params []byte){"0xsub1": func([]byte) {}},
		}
		ch := make(chan *wsPendingResult, 1)
		c.pending["1"] = &wsPending{ch: ch}

		notifPrefix := []byte(`{"jsonrpc":"2.0","method":"eth_subscription","params":{"subscription":"0xsub1","result":"` + strings.Repeat("n", 200))
		c.teardownConn(nil, common.NewErrEndpointResponseTooLarge(1024), notifPrefix)
		res := <-ch
		require.Error(t, res.err)
		assert.True(t, common.HasErrorCode(res.err, common.ErrCodeEndpointTransportFailure))
		assert.True(t, errors.Is(res.err, common.ErrSharedResponseLimitExceeded))
		assert.False(t, common.HasErrorCode(res.err, common.ErrCodeEndpointResponseTooLarge))
		assert.False(t, common.IsClientError(res.err))
		assert.True(t, common.IsRetryableTowardNetwork(res.err))
	})

	t.Run("ambiguous duplicate or fractional WS IDs do not claim pending and oversized subscribe does not register handler", func(t *testing.T) {
		lg := log.Logger
		c := &WsJsonRpcClient{
			logger:      &lg,
			upstream:    common.NewFakeUpstream("ws-id-strict"),
			pending:     make(map[string]*wsPending),
			subHandlers: make(map[string]func(params []byte)),
		}
		ch1 := make(chan *wsPendingResult, 1)
		c.pending["1"] = &wsPending{ch: ch1}

		// Duplicate "id" key must be rejected without claiming pending["1"].
		c.handleMessage([]byte(`{"jsonrpc":"2.0","id":1,"id":2,"result":"0xbad"}`), 1)
		assert.Contains(t, c.pending, "1", "duplicate id must not claim pending entry")

		// Fractional numeric id (1.2) must be rejected without rounding to "1".
		c.handleMessage([]byte(`{"jsonrpc":"2.0","id":1.2,"result":"0xbad"}`), 1)
		assert.Contains(t, c.pending, "1", "fractional id must not claim pending entry")

		// Oversized eth_subscribe reply must not leave handler registered in subHandlers.
		chSub := make(chan *wsPendingResult, 1)
		sub := &WsSubscription{Handler: func([]byte) {}}
		c.pending["2"] = &wsPending{ch: chSub, sub: sub, maxBytes: 32}
		c.handleMessage([]byte(`{"jsonrpc":"2.0","id":2,"result":"0xsub_too_large_for_32_bytes"}`), 1)
		res := <-chSub
		require.Error(t, res.err)
		assert.True(t, common.HasErrorCode(res.err, common.ErrCodeEndpointResponseTooLarge))
		assert.Empty(t, c.subHandlers, "oversized subscribe reply must not register subscription handler")
	})
}

type bytesReadCloser struct {
	*bytes.Reader
}

func (b *bytesReadCloser) Close() error { return nil }
