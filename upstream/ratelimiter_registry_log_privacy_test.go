package upstream

import (
	"bytes"
	"context"
	"net"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/telemetry"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The Redis client library panics when it cannot dial, and its panic text holds
// the URI with the password. The recovery must keep that text out of the log,
// the stack field, the returned error and the panic metric's labels.
func TestConnectRedisTask_PanicDoesNotLeakTheURI(t *testing.T) {
	const marker = "zzredispass-MARK"
	for name, uri := range map[string]func(addr string) string{
		"DialRefused": func(addr string) string { return "redis://user:" + marker + "@" + addr },
		"BadPort":     func(string) string { return "redis://user:" + marker + "@127.0.0.1:zzport" },
		"NoScheme":    func(string) string { return "user:" + marker + "@127.0.0.1:1" },
	} {
		t.Run(name, func(t *testing.T) { checkConnectPanic(t, marker, uri) })
	}
}

func checkConnectPanic(t *testing.T, marker string, uriFor func(addr string) string) {
	require.NoError(t, telemetry.Configure(&telemetry.Options{}))
	prev := zerolog.GlobalLevel()
	zerolog.SetGlobalLevel(zerolog.TraceLevel)
	defer zerolog.SetGlobalLevel(prev)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close()) // nothing listens: the dial is refused

	var buf bytes.Buffer
	lg := zerolog.New(&buf).Level(zerolog.TraceLevel)
	r := &RateLimitersRegistry{appCtx: context.Background(), logger: &lg, cfg: &common.RateLimiterConfig{
		Store: &common.RateLimitStoreConfig{Driver: "redis", Redis: &common.RedisConnectorConfig{
			URI: uriFor(addr), ConnPoolSize: 1, GetTimeout: common.Duration(time.Second)}}}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cerr := r.connectRedisTask(ctx)

	require.Error(t, cerr)
	require.Contains(t, buf.String(), "panic recovered during Redis rate limiter connection", "the dial must panic for this test to mean anything")
	assert.NotContains(t, buf.String(), marker, "log line or stack")
	assert.NotContains(t, cerr.Error(), marker, "returned error")

	mfs, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, mf := range mfs {
		for _, m := range mf.GetMetric() {
			for _, l := range m.GetLabel() {
				assert.NotContains(t, l.GetValue(), marker, "metric %s label %s", mf.GetName(), l.GetName())
			}
		}
	}
}
