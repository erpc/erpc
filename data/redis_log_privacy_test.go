package data

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/erpc/erpc/common"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Database auth looks the raw API key up as the partition key, and cache keys
// come from request contents. A failed Redis call must not log the key.
func TestRedisConnector_WarnLogsDoNotCarryTheKey(t *testing.T) {
	prev := zerolog.GlobalLevel()
	zerolog.SetGlobalLevel(zerolog.TraceLevel)
	defer zerolog.SetGlobalLevel(prev)

	const key = "zzrawapikey-MARK"
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	m := miniredis.RunT(t)
	var buf bytes.Buffer
	lg := zerolog.New(&buf).Level(zerolog.WarnLevel)
	cfg := &common.RedisConnectorConfig{Addr: m.Addr(), InitTimeout: common.Duration(2 * time.Second), GetTimeout: common.Duration(time.Second), SetTimeout: common.Duration(time.Second)}
	require.NoError(t, cfg.SetDefaults())
	rc, err := NewRedisConnector(ctx, &lg, "r", cfg)
	require.NoError(t, err)
	require.Eventually(t, func() bool { _, gerr := rc.Get(ctx, ConnectorMainIndex, "warmup", "x", nil); return gerr != nil }, 5*time.Second, 50*time.Millisecond)

	m.SetError("ERR zz forced failure")
	_, err = rc.Get(ctx, ConnectorMainIndex, key, "zz-range", nil)
	require.Error(t, err)
	require.Error(t, rc.Set(ctx, key, "rk", []byte("v"), nil))
	require.Error(t, rc.Delete(ctx, key, "rk"))

	out := buf.String()
	for _, line := range []string{"failed to GET in Redis", "failed to SET in Redis", "failed to DELETE in Redis"} {
		require.Contains(t, out, line, "the warn line must still be written")
	}
	assert.NotContains(t, out, key)
}
