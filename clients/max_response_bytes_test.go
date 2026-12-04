package clients

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/gorilla/websocket"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubCapNetwork struct {
	common.Network
	cfg *common.NetworkConfig
}

func (s *stubCapNetwork) Id() string                   { return "evm:137" }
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
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":"%s"}`, strings.Repeat("a", 4096))
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}))
		defer srv.Close()

		c := newHttpTestClient(t, srv.URL, nil, nil, nil)
		resp, err := c.SendRequest(context.Background(), newCappedRequest(t, 1, 1024))
		require.Error(t, err)
		assert.Nil(t, resp)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeEndpointResponseTooLarge))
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

	t.Run("batch response enforces cap", func(t *testing.T) {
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
}

func TestWsJsonRpcClient_MaxResponseBytes(t *testing.T) {
	upgrader := websocket.Upgrader{}
	bigResult := strings.Repeat("z", 8192)
	var reqCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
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
			var reply string
			if n == 1 {
				// Small reply first so readLoop loops around and arms conn.SetReadLimit.
				reply = fmt.Sprintf(`{"jsonrpc":"2.0","id":%v,"result":"0x1"}`, req.ID)
			} else {
				reply = fmt.Sprintf(`{"jsonrpc":"2.0","id":%v,"result":"%s"}`, req.ID, bigResult)
			}
			if err := conn.WriteMessage(websocket.TextMessage, []byte(reply)); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	wsURL, err := url.Parse("ws" + strings.TrimPrefix(srv.URL, "http"))
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ups := common.NewFakeUpstream("ws-cap-ups")
	lg := log.Logger
	client, err := NewWsJsonRpcClient(ctx, &lg, "test-proj", ups, wsURL, nil, nil)
	require.NoError(t, err)

	// 1. Small reply succeeds and arms conn.SetReadLimit(1024) on readLoop.
	okResp, err := client.SendRequest(ctx, newCappedRequest(t, 1, 1024))
	require.NoError(t, err)
	okResp.Release()

	// 2. Oversized reply hits gorilla's SetReadLimit before buffering full frame.
	resp, err := client.SendRequest(ctx, newCappedRequest(t, 2, 1024))
	require.Error(t, err)
	assert.Nil(t, resp)
	assert.True(t, common.HasErrorCode(err, common.ErrCodeEndpointResponseTooLarge))
}
