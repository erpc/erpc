package clients

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (z *lockedBuf) Write(p []byte) (int, error) { z.mu.Lock(); defer z.mu.Unlock(); return z.b.Write(p) }
func (z *lockedBuf) String() string              { z.mu.Lock(); defer z.mu.Unlock(); return z.b.String() }

// A batch reply can carry other callers' answers. When items lack or mismatch
// an id, the warn and error lines must report the event, not the body or ids.
func TestBatchReply_UnmatchedItemsAreLoggedWithoutContent(t *testing.T) {
	prev := zerolog.GlobalLevel()
	zerolog.SetGlobalLevel(zerolog.TraceLevel)
	defer zerolog.SetGlobalLevel(prev)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, `[{"jsonrpc":"2.0","id":1,"result":"zzothercaller-MARK"},{"jsonrpc":"2.0","result":"zznoid-MARK"},{"jsonrpc":"2.0","id":"zzunknownid-MARK","result":"0x1"}]`)
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	buf := &lockedBuf{}
	lg := zerolog.New(buf).Level(zerolog.WarnLevel)
	yes := true
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := NewGenericHttpJsonRpcClient(ctx, &lg, "p", common.NewFakeUpstream("u"), u, &common.JsonRpcUpstreamConfig{
		SupportsBatch: &yes, BatchMaxSize: 2, BatchMaxWait: common.Duration(500 * time.Millisecond)}, nil, nil)
	require.NoError(t, err)

	var wg sync.WaitGroup
	for i := 1; i <= 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _ = c.SendRequest(ctx, common.NewNormalizedRequest([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"eth_getBalance","params":["0x1","0x1"]}`, i))))
		}(i)
	}
	wg.Wait()
	require.Eventually(t, func() bool { return bytes.Contains([]byte(buf.String()), []byte("some requests did not receive a response")) }, 3*time.Second, 50*time.Millisecond)

	out := buf.String()
	assert.Contains(t, out, "without ID")
	assert.Contains(t, out, "unknown ID")
	for _, marker := range []string{"zzothercaller-MARK", "zznoid-MARK", "zzunknownid-MARK"} {
		assert.NotContains(t, out, marker)
	}
}
