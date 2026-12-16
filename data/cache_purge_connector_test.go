package data

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/util"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func init() {
	util.ConfigureTestLogger()
}

func TestRedisConnector_Purge_SuffixIsolation(t *testing.T) {
	mr, err := miniredis.Run()
	require.NoError(t, err)
	defer mr.Close()

	ctx := context.Background()
	logger := zerolog.Nop()
	cfg := &common.RedisConnectorConfig{
		Addr:         mr.Addr(),
		ConnPoolSize: 5,
		InitTimeout:  common.Duration(2 * time.Second),
		GetTimeout:   common.Duration(2 * time.Second),
		SetTimeout:   common.Duration(2 * time.Second),
	}
	require.NoError(t, cfg.SetDefaults())
	conn, err := NewRedisConnector(ctx, &logger, "redis-cache", cfg)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return conn.initializer.State() == util.StateReady
	}, 5*time.Second, 50*time.Millisecond)

	rangeKey := "eth_blockNumber:deadbeef"
	require.NoError(t, conn.Set(WithReverseIndex(ctx, "evm:1", ""), "evm:1:100", rangeKey, []byte("unsuffixed"), nil))
	require.NoError(t, conn.Set(WithReverseIndex(ctx, "evm:1", "systx"), "evm:1:systx:100", rangeKey, []byte("suffixed"), nil))

	t.Run("dryRun counts unsuffixed only", func(t *testing.T) {
		matched, deleted, err := conn.DeleteByPattern(ctx, PatternDeleteOpts{
			MainPatterns:   []string{"evm:1:*"},
			RviPatterns:    []string{"rvi#evm:1:*#*"},
			DryRun:         true,
			UnsuffixedOnly: true,
			NetworkId:      "evm:1",
		})
		require.NoError(t, err)
		require.Equal(t, int64(0), deleted)
		require.GreaterOrEqual(t, matched, int64(2)) // main + rvi
		// Sibling still present
		_, err = conn.Get(ctx, ConnectorMainIndex, "evm:1:systx:100", rangeKey, nil)
		require.NoError(t, err)
		_, err = conn.Get(ctx, ConnectorMainIndex, "evm:1:100", rangeKey, nil)
		require.NoError(t, err)
	})

	t.Run("real unsuffixed purge keeps systx sibling", func(t *testing.T) {
		_, deleted, err := conn.DeleteByPattern(ctx, PatternDeleteOpts{
			MainPatterns:   []string{"evm:1:*"},
			RviPatterns:    []string{"rvi#evm:1:*#*"},
			DryRun:         false,
			UnsuffixedOnly: true,
			NetworkId:      "evm:1",
		})
		require.NoError(t, err)
		require.GreaterOrEqual(t, deleted, int64(2))

		_, err = conn.Get(ctx, ConnectorMainIndex, "evm:1:100", rangeKey, nil)
		require.Error(t, err)
		val, err := conn.Get(ctx, ConnectorMainIndex, "evm:1:systx:100", rangeKey, nil)
		require.NoError(t, err)
		require.Equal(t, []byte("suffixed"), val)
	})

	t.Run("suffixed purge only hits systx", func(t *testing.T) {
		require.NoError(t, conn.Set(WithReverseIndex(ctx, "evm:1", ""), "evm:1:200", rangeKey, []byte("again"), nil))
		matched, deleted, err := conn.DeleteByPattern(ctx, PatternDeleteOpts{
			MainPatterns:   []string{"evm:1:systx:*"},
			RviPatterns:    []string{"rvi#evm:1:systx:*#*"},
			DryRun:         false,
			UnsuffixedOnly: false,
			NetworkId:      "evm:1",
			Suffix:         "systx",
		})
		require.NoError(t, err)
		require.GreaterOrEqual(t, matched, int64(2))
		require.Equal(t, matched, deleted)

		_, err = conn.Get(ctx, ConnectorMainIndex, "evm:1:systx:100", rangeKey, nil)
		require.Error(t, err)
		val, err := conn.Get(ctx, ConnectorMainIndex, "evm:1:200", rangeKey, nil)
		require.NoError(t, err)
		require.Equal(t, []byte("again"), val)
	})
}

func TestMemoryConnector_Purge_SuffixIsolation(t *testing.T) {
	ctx := context.Background()
	logger := zerolog.Nop()
	conn, err := NewMemoryConnector(ctx, &logger, "mem", &common.MemoryConnectorConfig{
		MaxItems:           1000,
		MaxTotalSize:       "10MB",
		RetainKeysForPurge: true,
	})
	require.NoError(t, err)

	rangeKey := "eth_call:abcd"
	require.NoError(t, conn.Set(WithReverseIndex(ctx, "evm:1", ""), "evm:1:50", rangeKey, []byte("a"), nil))
	require.NoError(t, conn.Set(WithReverseIndex(ctx, "evm:1", "systx"), "evm:1:systx:50", rangeKey, []byte("b"), nil))
	conn.cache.Wait()

	matched, deleted, err := conn.DeleteByPattern(ctx, PatternDeleteOpts{
		MainPatterns:   []string{"evm:1:*"},
		RviPatterns:    []string{"rvi#evm:1:*#*"},
		DryRun:         false,
		UnsuffixedOnly: true,
		NetworkId:      "evm:1",
	})
	require.NoError(t, err)
	require.GreaterOrEqual(t, matched, int64(2))
	require.Equal(t, matched, deleted)

	_, err = conn.Get(ctx, ConnectorMainIndex, "evm:1:50", rangeKey, nil)
	require.Error(t, err)
	val, err := conn.Get(ctx, ConnectorMainIndex, "evm:1:systx:50", rangeKey, nil)
	require.NoError(t, err)
	require.Equal(t, []byte("b"), val)

	_, deleted, err = conn.DeleteByPattern(ctx, PatternDeleteOpts{
		MainPatterns: []string{"evm:1:systx:*"},
		RviPatterns:  []string{"rvi#evm:1:systx:*#*"},
		NetworkId:    "evm:1",
		Suffix:       "systx",
	})
	require.NoError(t, err)
	require.GreaterOrEqual(t, deleted, int64(1))
	_, err = conn.Get(ctx, ConnectorMainIndex, "evm:1:systx:50", rangeKey, nil)
	require.Error(t, err)
}

func TestMemoryConnector_Purge_ColonInMethod(t *testing.T) {
	ctx := context.Background()
	logger := zerolog.Nop()
	conn, err := NewMemoryConnector(ctx, &logger, "mem-svm", &common.MemoryConnectorConfig{
		MaxItems: 1000, MaxTotalSize: "10MB", RetainKeysForPurge: true,
	})
	require.NoError(t, err)

	rk := "custom:method:deadbeef"
	rkShort := "custom:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	require.NoError(t, conn.Set(ctx, "svm:mainnet-beta:42", rk, []byte("keep-me-gone"), nil))
	require.NoError(t, conn.Set(ctx, "svm:mainnet-beta:42", rkShort, []byte("short-method"), nil))
	require.NoError(t, conn.Set(ctx, "svm:mainnet-beta:systx:42", rk, []byte("sibling"), nil))
	conn.cache.Wait()

	_, deleted, err := conn.DeleteByPattern(ctx, PatternDeleteOpts{
		MainPatterns:   []string{"svm:mainnet-beta:*:custom:method:*"},
		DryRun:         false,
		UnsuffixedOnly: true,
		NetworkId:      "svm:mainnet-beta",
		Method:         "custom:method",
	})
	require.NoError(t, err)
	require.Equal(t, int64(1), deleted)

	_, err = conn.Get(ctx, ConnectorMainIndex, "svm:mainnet-beta:42", rk, nil)
	require.Error(t, err)
	val, err := conn.Get(ctx, ConnectorMainIndex, "svm:mainnet-beta:42", rkShort, nil)
	require.NoError(t, err, "method=custom:method must not delete method=custom")
	require.Equal(t, []byte("short-method"), val)
	val, err = conn.Get(ctx, ConnectorMainIndex, "svm:mainnet-beta:systx:42", rk, nil)
	require.NoError(t, err)
	require.Equal(t, []byte("sibling"), val)

	// Network-wide unsuffixed purge removes colon-in-method keys but not suffix siblings.
	_, deleted, err = conn.DeleteByPattern(ctx, PatternDeleteOpts{
		MainPatterns:   []string{"svm:mainnet-beta:*"},
		DryRun:         false,
		UnsuffixedOnly: true,
		NetworkId:      "svm:mainnet-beta",
	})
	require.NoError(t, err)
	require.GreaterOrEqual(t, deleted, int64(1))
	_, err = conn.Get(ctx, ConnectorMainIndex, "svm:mainnet-beta:42", rkShort, nil)
	require.Error(t, err)
	val, err = conn.Get(ctx, ConnectorMainIndex, "svm:mainnet-beta:systx:42", rk, nil)
	require.NoError(t, err)
	require.Equal(t, []byte("sibling"), val)
}

func TestMemoryConnector_Purge_NoOrphansUnderEvictionAndRejection(t *testing.T) {
	ctx := context.Background()
	logger := zerolog.Nop()
	// Tiny MaxTotalSize so paced cold writes trigger heavy TinyLFU rejections and evictions.
	conn, err := NewMemoryConnector(ctx, &logger, "mem-evict", &common.MemoryConnectorConfig{
		MaxItems: 1000, MaxTotalSize: "64KB", RetainKeysForPurge: true,
	})
	require.NoError(t, err)
	defer conn.Close()

	val := make([]byte, 200)
	for i := 0; i < 200; i++ {
		require.NoError(t, conn.Set(ctx, fmt.Sprintf("evm:1:%d", i), fmt.Sprintf("eth_call:%064x", i), val, nil))
	}
	conn.cache.Wait()
	for r := 0; r < 10; r++ {
		for i := 0; i < 200; i++ {
			_, _ = conn.Get(ctx, ConnectorMainIndex, fmt.Sprintf("evm:1:%d", i), fmt.Sprintf("eth_call:%064x", i), nil)
		}
	}
	conn.cache.Wait()

	for i := 0; i < 4000; i++ {
		require.NoError(t, conn.Set(ctx, fmt.Sprintf("evm:1:%d", 10000+i), fmt.Sprintf("eth_call:%064x", 10000+i), val, nil))
		if i%8 == 0 {
			time.Sleep(5 * time.Microsecond)
		}
	}
	conn.cache.Wait()

	live := int64(0)
	conn.cache.IterValues(func(_ memoryCacheEntry) bool {
		live++
		return false
	})
	matched, deleted, err := conn.DeleteByPattern(ctx, PatternDeleteOpts{
		MainPatterns:   []string{"evm:1:*"},
		DryRun:         true,
		UnsuffixedOnly: true,
		NetworkId:      "evm:1",
	})
	require.NoError(t, err)
	require.Zero(t, deleted)
	require.Equal(t, live, matched, "purge scan must match exact live Ristretto entries with zero orphans")
}

func TestMemoryConnector_Purge_UnsupportedWithoutKeyRetention(t *testing.T) {
	ctx := context.Background()
	logger := zerolog.Nop()
	conn, err := NewMemoryConnector(ctx, &logger, "mem-lean", &common.MemoryConnectorConfig{
		MaxItems: 100, MaxTotalSize: "1MB",
	})
	require.NoError(t, err)
	defer conn.Close()

	require.NoError(t, conn.Set(ctx, "evm:1:10", "eth_call:aa", []byte("payload"), nil))
	conn.cache.Wait()

	// Stored entry retains zero key bytes when RetainKeysForPurge is false.
	conn.cache.IterValues(func(e memoryCacheEntry) bool {
		require.Zero(t, e.keyLen)
		require.Equal(t, []byte("payload"), e.valueBytes())
		return false
	})

	_, _, err = conn.DeleteByPattern(ctx, PatternDeleteOpts{
		MainPatterns: []string{"evm:1:*"},
		NetworkId:    "evm:1",
	})
	require.ErrorIs(t, err, ErrPatternDeleteUnsupported)
}

func TestPurgeConnectors_UnsupportedReported(t *testing.T) {
	ctx := context.Background()
	logger := zerolog.Nop()
	mem, err := NewMemoryConnector(ctx, &logger, "mem", &common.MemoryConnectorConfig{
		MaxItems: 100, MaxTotalSize: "1MB", RetainKeysForPurge: true,
	})
	require.NoError(t, err)

	polMem, err := NewCachePolicy(&common.CachePolicyConfig{Connector: "mem", Network: "*", Method: "*"}, mem)
	require.NoError(t, err)
	stub := NewMockConnector("no-purge")
	// The best-effort lock gets its own deadline, not the whole request's.
	lockCtx := mock.MatchedBy(func(c context.Context) bool {
		d, ok := c.Deadline()
		return ok && time.Until(d) <= cachePurgeLockTTL
	})
	stub.On("Lock", lockCtx, "cache-purge/evm:1", cachePurgeLockTTL, cachePurgeLockTTL).Return(nil, fmt.Errorf("no lock"))
	polStub, err := NewCachePolicy(&common.CachePolicyConfig{Connector: "no-purge", Network: "*", Method: "*"}, stub)
	require.NoError(t, err)

	results := PurgeConnectors(ctx, []*CachePolicy{polMem, polStub}, common.CachePurgeScope{
		NetworkId: "evm:1",
		DryRun:    true,
	})
	require.Len(t, results, 2)
	var sawOK, sawUnsupported bool
	for _, r := range results {
		if r.ConnectorId == "mem" {
			sawOK = true
			require.NoError(t, r.Err)
		}
		if r.ConnectorId == "no-purge" {
			sawUnsupported = true
			require.Error(t, r.Err)
		}
	}
	require.True(t, sawOK)
	require.True(t, sawUnsupported)
}

func TestPurgeConnectors_GrpcReadOnlyReportsUnsupported(t *testing.T) {
	ctx := context.Background()
	logger := zerolog.Nop()
	grpc := &GrpcConnector{id: "grpc-cache", logger: &logger}
	require.True(t, grpc.ReadOnly())

	pol, err := NewCachePolicy(&common.CachePolicyConfig{Connector: "grpc-cache", Network: "*", Method: "*"}, grpc)
	require.NoError(t, err)

	results := PurgeConnectors(ctx, []*CachePolicy{pol}, common.CachePurgeScope{
		NetworkId: "evm:1",
		DryRun:    true,
	})
	require.Len(t, results, 1, "read-only gRPC must appear in results, not be skipped")
	require.Equal(t, "grpc-cache", results[0].ConnectorId)
	require.ErrorIs(t, results[0].Err, ErrPatternDeleteUnsupported)
}

func TestHoldPurgeDistributedLock_SkipsPostgres(t *testing.T) {
	require.False(t, holdPurgeDistributedLock(&PostgreSQLConnector{}))
	require.True(t, holdPurgeDistributedLock(&RedisConnector{}))
	require.True(t, holdPurgeDistributedLock(&MemoryConnector{}))
}
