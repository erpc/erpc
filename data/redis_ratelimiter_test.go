package data

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"

	"github.com/erpc/erpc/common"
)

func TestBuildRedisRateLimitOptions(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		cfg          *common.RedisConnectorConfig
		wantAddr     string
		wantDB       int
		wantUser     string
		wantPass     string
		wantPoolSize int
		wantTLS      bool
		wantErr      bool
	}{
		{
			name: "rediss URI with DB and pool size",
			cfg: &common.RedisConnectorConfig{
				URI:          "rediss://my-cluster.abc123.cache.amazonaws.com:6379/5",
				ConnPoolSize: 64,
				GetTimeout:   common.Duration(100 * time.Millisecond),
			},
			wantAddr:     "my-cluster.abc123.cache.amazonaws.com:6379",
			wantDB:       5,
			wantPoolSize: 64,
			wantTLS:      true,
		},
		{
			name: "redis URI with credentials and DB",
			cfg: &common.RedisConnectorConfig{
				URI:          "redis://alice:secret@localhost:6379/3",
				ConnPoolSize: 16,
			},
			wantAddr:     "localhost:6379",
			wantDB:       3,
			wantUser:     "alice",
			wantPass:     "secret",
			wantPoolSize: 16,
		},
		{
			name: "bare URI host:port without scheme",
			cfg: &common.RedisConnectorConfig{
				URI:      "127.0.0.1:6379",
				Username: "bob",
				Password: "pw",
				DB:       2,
			},
			wantAddr:     "127.0.0.1:6379",
			wantDB:       2,
			wantUser:     "bob",
			wantPass:     "pw",
			wantPoolSize: defaultRateLimiterPoolSize,
		},
		{
			name: "bare addr with explicit DB",
			cfg: &common.RedisConnectorConfig{
				Addr:         "localhost:6380",
				DB:           4,
				ConnPoolSize: 12,
			},
			wantAddr:     "localhost:6380",
			wantDB:       4,
			wantPoolSize: 12,
		},
		{
			name:    "empty config returns error",
			cfg:     &common.RedisConnectorConfig{},
			wantErr: true,
		},
		{
			name:    "nil config returns error",
			cfg:     nil,
			wantErr: true,
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			opts, _, err := buildRedisRateLimitOptions(tc.cfg)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantAddr, opts.Addr)
			require.Equal(t, tc.wantDB, opts.DB)
			require.Equal(t, tc.wantUser, opts.Username)
			require.Equal(t, tc.wantPass, opts.Password)
			require.Equal(t, tc.wantPoolSize, opts.PoolSize)
			require.Equal(t, tc.wantPoolSize, opts.MaxActiveConns, "MaxActiveConns must strictly equal PoolSize")
			require.Equal(t, -1, opts.MaxRetries, "automatic retries must be disabled for rate limiter")
			require.True(t, opts.ContextTimeoutEnabled)
			if tc.wantTLS {
				require.NotNil(t, opts.TLSConfig)
			}
		})
	}
}

func TestNewRedisRateLimitClient_ConnectAndPing(t *testing.T) {
	t.Parallel()

	m := miniredis.RunT(t)
	cfg := &common.RedisConnectorConfig{
		Addr:         m.Addr(),
		ConnPoolSize: 4,
		InitTimeout:  common.Duration(2 * time.Second),
		GetTimeout:   common.Duration(100 * time.Millisecond),
	}
	require.NoError(t, cfg.SetDefaults())

	client, err := NewRedisRateLimitClient(context.Background(), cfg)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	require.NoError(t, client.Ping(context.Background()).Err())
}
