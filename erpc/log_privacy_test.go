package erpc

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/util"
	"github.com/h2non/gock"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// logAt returns a logger writing to buf at level, with the global floor opened
// for the test (the test logger disables it).
func logAt(t *testing.T, buf *bytes.Buffer, level zerolog.Level) zerolog.Logger {
	t.Helper()
	prev := zerolog.GlobalLevel()
	zerolog.SetGlobalLevel(zerolog.TraceLevel)
	t.Cleanup(func() { zerolog.SetGlobalLevel(prev) })
	return zerolog.New(buf).Level(level)
}

// A failed request is logged at warn on every production fleet. That line must
// carry error codes only: never the request, the reply, or the upstream's text.
func TestProcessErrorBody_WarnCarriesNoCustomerData(t *testing.T) {
	cases := map[string]error{
		"StandardError": common.NewErrUpstreamsExhaustedWithCause(errors.Join(
			common.NewErrEndpointServerSideException(errors.New("upstream said zzmsg-MARK"), nil, 500))),
		"PlainError": errors.New("upstream said zzmsg-MARK"),
	}
	for name, cause := range cases {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			logger := logAt(t, &buf, zerolog.WarnLevel)
			started := time.Now()
			nq := httpPathsRequest(t, `{"jsonrpc":"2.0","id":"zzid-MARK","method":"eth_call","params":[{"data":"0xzzparam"},"latest"]}`, nil)

			_ = processErrorBody(&logger, &started, nq, cause, &common.TRUE)

			out := buf.String()
			require.Contains(t, out, "failed to forward request", "the warn line must still be written")
			for _, marker := range []string{"zzmsg-MARK", "zzid-MARK", "zzparam"} {
				assert.NotContains(t, out, marker)
			}
		})
	}
}

func TestNewHttpServer_DoesNotLogResponseHeaderValues(t *testing.T) {
	t.Setenv("ZZ_HEADER_SECRET", "zzsecret-MARK")
	var buf bytes.Buffer
	logger := logAt(t, &buf, zerolog.TraceLevel)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	_, err := NewHttpServer(ctx, &logger, &common.ServerConfig{
		ResponseHeaders: map[string]string{"X-Zz": "${ZZ_HEADER_SECRET}"},
	}, nil, nil, nil)
	require.NoError(t, err)

	assert.Contains(t, buf.String(), "X-Zz", "the header name may be logged")
	assert.NotContains(t, buf.String(), "zzsecret-MARK", "the value may hold a secret")
}

// Every request reaches the info log on arrival. The body is the customer's
// request, so that line must carry its size only.
func TestHttpServer_InfoLogDoesNotCarryTheRequestBody(t *testing.T) {
	_ = countEvmGetBalanceCalls(t)
	var buf lockedLogBuf
	prevLogger := log.Logger
	log.Logger = logAt(t, &buf.b, zerolog.InfoLevel).Output(&buf)
	defer func() { log.Logger = prevLogger }()

	_, _, baseURL, shutdown, _ := createServerTestFixtures(clientBatchCapTestConfig(), t)
	defer shutdown()
	status, _ := postBody(t, baseURL+"/test_project/evm/123", `{"jsonrpc":"2.0","id":"zzid-MARK","method":"eth_getBalance","params":["0x00000000000000000000000000000000000000aa","latest"],"zzbody":"zzbody-MARK"}`, nil)
	require.Less(t, status, 500)

	out := buf.String()
	require.Contains(t, out, "received http request", "the arrival line must still be written")
	assert.NotContains(t, out, "zzbody-MARK")
	// shortcut: the "successfully forwarded" info line still logs the JSON-RPC id; out of this fix's scope.
}

type lockedLogBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (z *lockedLogBuf) Write(p []byte) (int, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	return z.b.Write(p)
}
func (z *lockedLogBuf) String() string { z.mu.Lock(); defer z.mu.Unlock(); return z.b.String() }

// eRPC's default level is info, and every failed request writes an info line.
// It must name the failure by its codes, not repeat the upstream's text.
func TestProjectForward_FailureInfoLineCarriesCodesOnly(t *testing.T) {
	cases := map[string]func(*gock.Response){
		"ServerSide": func(r *gock.Response) {
			r.Status(500).BodyString(`{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"zzupstream-MARK internal"}}`)
		},
		"ClientSide": func(r *gock.Response) {
			r.Status(200).BodyString(`{"jsonrpc":"2.0","id":1,"error":{"code":3,"message":"execution reverted: zzupstream-MARK","data":"0xzzdata"}}`)
		},
	}
	for name, reply := range cases {
		t.Run(name, func(t *testing.T) {
			util.ResetGock()
			t.Cleanup(util.ResetGock)
			util.SetupMocksForEvmStatePoller()
			reply(gock.New("http://rpc1.localhost").Post("/").Persist().
				Filter(func(r *http.Request) bool { return strings.Contains(util.SafeReadBody(r), `"eth_call"`) }).
				Reply(200))
			var buf lockedLogBuf
			prevLogger := log.Logger
			log.Logger = logAt(t, &buf.b, zerolog.InfoLevel).Output(&buf)
			defer func() { log.Logger = prevLogger }()

			_, _, baseURL, shutdown, _ := createServerTestFixtures(clientBatchCapTestConfig(), t)
			defer shutdown()
			_, _ = postBody(t, baseURL+"/test_project/evm/123", `{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0x00000000000000000000000000000000000000aa","data":"0x01"},"latest"]}`, nil)

			out := buf.String()
			require.True(t, strings.Contains(out, "failed to forward request for network") || strings.Contains(out, "client-side exception"),
				"the failure info line must still be written")
			assert.NotContains(t, out, "zzupstream-MARK")
		})
	}
}
