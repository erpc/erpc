package data

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/dgraph-io/ristretto/v2"
	"github.com/dustin/go-humanize"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/telemetry"
	"github.com/rs/zerolog"
)

const (
	MemoryDriverName         = "memory"
	memoryReverseIndexPrefix = "rvi"
	// memoryEntryOverhead accounts for Ristretto's per-entry map, policy, and
	// expiration bookkeeping beyond the stored buffer. Ristretto adds its own
	// internal itemSize (56 bytes) on top when IgnoreInternalCost is false.
	memoryEntryOverhead = 256
	// ristrettoInternalItemSize mirrors ristretto's internal itemSize constant.
	ristrettoInternalItemSize = 56
	// ristrettoBloomBitsPerCounter is -ln(0.01)/(ln(2)^2), matching ristretto's
	// 1% false-positive doorkeeper bloom filter sizing.
	ristrettoBloomBitsPerCounter = 9.585058377
)

type memoryCacheEntry struct {
	// buf holds value bytes alone when purge key retention is off (keyLen == 0),
	// or key bytes followed by value bytes when purge key retention is on.
	buf    []byte
	keyLen int
}

func (e memoryCacheEntry) valueBytes() []byte {
	if e.keyLen == 0 {
		return e.buf
	}
	// Full slice expression prevents callers from observing key bytes or
	// appending into the shared buffer.
	return e.buf[e.keyLen:len(e.buf):len(e.buf)]
}

var _ Connector = (*MemoryConnector)(nil)

type MemoryConnector struct {
	id                 string
	logger             *zerolog.Logger
	cache              *ristretto.Cache[string, memoryCacheEntry]
	locks              sync.Map // map[string]*sync.Mutex
	emitMetrics        bool
	retainKeysForPurge bool

	// Previous metric values for calculating deltas
	prevMetrics struct {
		setsDropped  uint64
		setsRejected uint64
	}
	metricsMutex sync.RWMutex
	stopMetrics  context.CancelFunc
}

func NewMemoryConnector(
	ctx context.Context,
	logger *zerolog.Logger,
	id string,
	cfg *common.MemoryConnectorConfig,
) (*MemoryConnector, error) {
	lg := logger.With().Str("connector", id).Logger()
	lg.Debug().Interface("config", cfg).Msg("creating memory connector with ristretto")

	if cfg.MaxItems <= 0 {
		return nil, fmt.Errorf("maxItems must be greater than 0")
	}

	maxTotalSizeBytes, err := humanize.ParseBytes(cfg.MaxTotalSize)
	if err != nil {
		return nil, fmt.Errorf("failed to parse maxTotalSize '%s': %w", cfg.MaxTotalSize, err)
	}
	if maxTotalSizeBytes <= 0 {
		return nil, fmt.Errorf("maxTotalSize must be greater than 0 bytes")
	}

	var maxCost int64
	if maxTotalSizeBytes > uint64(math.MaxInt64) {
		maxCost = math.MaxInt64
		lg.Warn().Uint64("configuredMaxTotalSize", maxTotalSizeBytes).Int64("cappedMaxCost", maxCost).Msg("MaxTotalSize exceeds int64 capacity, capping to math.MaxInt64")
	} else {
		maxCost = int64(maxTotalSizeBytes)
	}

	// Determine if metrics should be enabled
	enableMetrics := cfg.EmitMetrics != nil && *cfg.EmitMetrics

	numCounters := 3 * int64(cfg.MaxItems)
	if estimatedFixed := estimateRistrettoFixedBytes(numCounters); estimatedFixed > uint64(maxCost)/4 {
		maxPossibleItems := maxCost / (memoryEntryOverhead + ristrettoInternalItemSize)
		if maxPossibleItems < 1 {
			maxPossibleItems = 1
		}
		lg.Warn().
			Int("maxItems", cfg.MaxItems).
			Int64("numCounters", numCounters).
			Str("estimatedFixedOverhead", humanize.Bytes(estimatedFixed)).
			Str("maxTotalSize", cfg.MaxTotalSize).
			Int64("maxPossibleItems", maxPossibleItems).
			Msg("memory connector maxItems allocates large fixed Ristretto counter tables relative to maxTotalSize; lower maxItems or raise maxTotalSize to avoid unexpected RAM overhead")
	}

	c := &MemoryConnector{
		id:                 id,
		logger:             &lg,
		emitMetrics:        enableMetrics,
		retainKeysForPurge: cfg.RetainKeysForPurge,
	}

	ristrettoCfg := &ristretto.Config[string, memoryCacheEntry]{
		NumCounters: numCounters, // number of keys to track frequency of.
		MaxCost:     maxCost,     // maximum cost of cache.
		BufferItems: 64,          // number of keys per Get buffer.
		Metrics:     enableMetrics,
		Cost: func(e memoryCacheEntry) int64 {
			return int64(len(e.buf) + memoryEntryOverhead)
		},
	}

	cache, err := ristretto.NewCache(ristrettoCfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create ristretto cache: %w", err)
	}
	c.cache = cache

	// Start metrics collection goroutine if enabled
	if enableMetrics {
		metricsCtx, cancel := context.WithCancel(ctx)
		c.stopMetrics = cancel
		go c.metricsCollectionLoop(metricsCtx)
		lg.Info().Msg("Ristretto metrics collection enabled")
	}

	return c, nil
}

func (m *MemoryConnector) Id() string {
	return m.id
}

func (m *MemoryConnector) Set(ctx context.Context, partitionKey, rangeKey string, value []byte, ttl *time.Duration) error {
	m.logger.Debug().Str("partitionKey", partitionKey).Str("rangeKey", rangeKey).Int("len", len(value)).Msg("writing to memory (ristretto)")

	key := fmt.Sprintf("%s:%s", partitionKey, rangeKey)

	// Copy value out of the caller's slice so cached entries neither retain
	// oversized upstream read buffers (cap > len on chunked >256 KiB responses)
	// nor alias memory the caller may later mutate (see Connector.Set contract).
	entry := m.makeEntry(key, value)
	hasTTL := ttl != nil && *ttl > 0
	if hasTTL {
		m.cache.SetWithTTL(key, entry, 0, *ttl)
	} else {
		m.cache.Set(key, entry, 0)
	}

	// Reverse index: let wildcard Gets ("evm:1:*" / "svm:mainnet-beta:*" /
	// "evm:998:systx:*") resolve to the concrete partition key that was most
	// recently written, so callers can look up cached entries without knowing
	// the block/slot ref up front. The wildcard partition comes from
	// WithReverseIndex / WithReverseIndexWildcard
	// (CachePartitionKey(networkId, suffix, "*")), not from splitting the
	// opaque concrete key.
	if isReverseIndexable(partitionKey) {
		if wildcardPartitionKey, ok := reverseIndexWildcardKey(ctx, partitionKey); ok {
			rviKey := memoryReverseIndexPrefix + "#" + wildcardPartitionKey + "#" + rangeKey
			rviEntry := m.makeStringEntry(rviKey, partitionKey)
			if hasTTL {
				m.cache.SetWithTTL(rviKey, rviEntry, 0, *ttl)
			} else {
				m.cache.Set(rviKey, rviEntry, 0)
			}
		}
	}

	return nil
}

func (m *MemoryConnector) makeEntry(key string, value []byte) memoryCacheEntry {
	if !m.retainKeysForPurge {
		return memoryCacheEntry{buf: bytes.Clone(value)}
	}
	buf := make([]byte, len(key)+len(value))
	copy(buf, key)
	copy(buf[len(key):], value)
	return memoryCacheEntry{buf: buf, keyLen: len(key)}
}

func (m *MemoryConnector) makeStringEntry(key, value string) memoryCacheEntry {
	if !m.retainKeysForPurge {
		return memoryCacheEntry{buf: []byte(value)}
	}
	buf := make([]byte, len(key)+len(value))
	copy(buf, key)
	copy(buf[len(key):], value)
	return memoryCacheEntry{buf: buf, keyLen: len(key)}
}

func nextPowerOfTwo(x int64) int64 {
	if x <= 1 {
		return 1
	}
	if x > (1 << 62) {
		return 1 << 62
	}
	x--
	x |= x >> 1
	x |= x >> 2
	x |= x >> 4
	x |= x >> 8
	x |= x >> 16
	x |= x >> 32
	return x + 1
}

// estimateRistrettoFixedBytes approximates the fixed heap allocated by
// Ristretto's TinyLFU count-min sketch (4 rows of 4-bit counters) and
// doorkeeper bloom filter for a given NumCounters.
func estimateRistrettoFixedBytes(numCounters int64) uint64 {
	if numCounters <= 0 {
		return 0
	}
	cmBytes := 2 * uint64(nextPowerOfTwo(numCounters))
	bloomBitsRaw := math.Ceil(float64(numCounters) * ristrettoBloomBitsPerCounter)
	var bloomBits uint64
	if bloomBitsRaw >= float64(int64(1)<<62) {
		bloomBits = 1 << 62
	} else {
		bloomBits = uint64(nextPowerOfTwo(int64(bloomBitsRaw)))
	}
	bloomBytes := bloomBits / 8
	return cmBytes + bloomBytes
}

// isReverseIndexable reports whether the given partition key should have a
// reverse-index companion entry written. It filters out:
//   - already-wildcard keys (they're the lookup target, not a concrete value)
//   - keys without at least two colons (not <arch>:<id>:<ref> shape)
//
// Any three-segment arch-prefixed key is accepted — adding a new architecture
// no longer requires touching this connector.
func isReverseIndexable(partitionKey string) bool {
	if strings.HasSuffix(partitionKey, "*") {
		return false
	}
	// Need at least two ':' separators → three segments.
	first := strings.Index(partitionKey, ":")
	if first < 0 {
		return false
	}
	second := strings.Index(partitionKey[first+1:], ":")
	return second >= 0
}

func (m *MemoryConnector) Get(ctx context.Context, index, partitionKey, rangeKey string, _ interface{}) ([]byte, error) {
	if index == ConnectorReverseIndex && strings.HasSuffix(partitionKey, "*") {
		rviEntry, found := m.cache.Get(memoryReverseIndexPrefix + "#" + partitionKey + "#" + rangeKey)
		// Replace wildcard partitionKey with the resolved concrete value if found
		// otherwise we will continue with the original partitionKey for lookup.
		if found {
			if fullKey := rviEntry.valueBytes(); len(fullKey) > 0 {
				partitionKey = string(fullKey)
			}
		}
	}

	key := fmt.Sprintf("%s:%s", partitionKey, rangeKey)
	m.logger.Debug().Str("key", key).Msg("getting item from memory (ristretto)")

	entry, found := m.cache.Get(key)
	if !found {
		return nil, common.NewErrRecordNotFound(partitionKey, rangeKey, MemoryDriverName)
	}

	return entry.valueBytes(), nil
}

func (m *MemoryConnector) Lock(ctx context.Context, key string, ttl, wait time.Duration) (DistributedLock, error) {
	value, _ := m.locks.LoadOrStore(key, &sync.Mutex{})
	mutex := value.(*sync.Mutex)

	giveUp := time.Now().Add(wait)
	tryInterval := 2 * time.Millisecond
	for {
		if mutex.TryLock() {
			return &memoryLock{mutex: mutex}, nil
		}
		if time.Now().Add(tryInterval).After(giveUp) {
			return nil, fmt.Errorf("lock for key '%s' still held after %v", key, wait)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(tryInterval):
			if tryInterval < 20*time.Millisecond {
				tryInterval += 1 * time.Millisecond
			}
		}
	}
}

var _ DistributedLock = &memoryLock{}

type memoryLock struct {
	mutex *sync.Mutex
}

func (l *memoryLock) IsNil() bool {
	return l == nil || l.mutex == nil
}

func (l *memoryLock) Unlock(ctx context.Context) error {
	l.mutex.Unlock()
	return nil
}

// WatchCounterInt64 is a no-op for memory connector since distributed pub/sub
// is unnecessary when all operations are in-memory within the same process.
// Any updates to counters are immediately visible to all code accessing the
// memory connector instance.
func (m *MemoryConnector) WatchCounterInt64(ctx context.Context, key string) (<-chan CounterInt64State, func(), error) {
	ch := make(chan CounterInt64State)
	return ch, func() {}, nil
}

// PublishCounterInt64 is a no-op for memory connector since distributed pub/sub
// is unnecessary when all operations are in-memory within the same process.
func (m *MemoryConnector) PublishCounterInt64(ctx context.Context, key string, value CounterInt64State) error {
	return nil
}

// metricsCollectionLoop runs in a background goroutine to periodically collect
// and emit Ristretto cache metrics to Prometheus.
func (m *MemoryConnector) metricsCollectionLoop(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second) // Collect metrics every 30 seconds
	defer ticker.Stop()

	m.logger.Debug().Msg("Starting Ristretto metrics collection loop")

	for {
		select {
		case <-ctx.Done():
			m.logger.Debug().Msg("Stopping Ristretto metrics collection loop")
			return
		case <-ticker.C:
			m.collectAndEmitMetrics()
		}
	}
}

// collectAndEmitMetrics reads the current Ristretto metrics, calculates deltas
// from previous values, and emits them to Prometheus.
func (m *MemoryConnector) collectAndEmitMetrics() {
	if !m.emitMetrics || m.cache == nil || m.cache.Metrics == nil {
		return
	}

	m.metricsMutex.Lock()
	defer m.metricsMutex.Unlock()

	metrics := m.cache.Metrics

	// Get current metric values
	currentSetsDropped := metrics.SetsDropped()
	currentSetsRejected := metrics.SetsRejected()

	// Calculate current cost (memory usage) and emit as gauge
	costAdded := metrics.CostAdded()
	costEvicted := metrics.CostEvicted()

	// Safe conversion to avoid integer overflow
	var currentCost int64
	if costAdded >= costEvicted {
		diff := costAdded - costEvicted
		if diff > uint64(math.MaxInt64) {
			// Cap at MaxInt64 to prevent overflow
			currentCost = math.MaxInt64
			m.logger.Warn().
				Uint64("costAdded", costAdded).
				Uint64("costEvicted", costEvicted).
				Uint64("diff", diff).
				Msg("Current cost exceeds int64 capacity, capping to MaxInt64")
		} else {
			currentCost = int64(diff)
		}
	} else {
		// This shouldn't happen in normal operation, but handle gracefully
		m.logger.Warn().
			Uint64("costAdded", costAdded).
			Uint64("costEvicted", costEvicted).
			Msg("Cost evicted exceeds cost added, setting current cost to 0")
		currentCost = 0
	}

	telemetry.MetricRistrettoCacheCurrentCost.WithLabelValues(m.id).Set(float64(currentCost))

	// Calculate deltas for sets failed and emit as counter
	setsDroppedDelta := currentSetsDropped - m.prevMetrics.setsDropped
	setsRejectedDelta := currentSetsRejected - m.prevMetrics.setsRejected
	totalSetsFailedDelta := setsDroppedDelta + setsRejectedDelta

	if totalSetsFailedDelta > 0 {
		telemetry.MetricRistrettoCacheSetsFailedTotal.WithLabelValues(m.id).Add(float64(totalSetsFailedDelta))
	}

	// Store current values for next iteration
	m.prevMetrics.setsDropped = currentSetsDropped
	m.prevMetrics.setsRejected = currentSetsRejected

	m.logger.Debug().
		Int64("currentCost", currentCost).
		Uint64("setsDropped", currentSetsDropped).
		Uint64("setsRejected", currentSetsRejected).
		Uint64("setsFailedDelta", totalSetsFailedDelta).
		Msg("Emitted Ristretto cache metrics")
}

func (m *MemoryConnector) Delete(ctx context.Context, partitionKey, rangeKey string) error {
	key := fmt.Sprintf("%s:%s", partitionKey, rangeKey)
	m.logger.Debug().Str("partitionKey", partitionKey).Str("rangeKey", rangeKey).Msg("deleting from memory (ristretto)")

	// Delete main entry
	m.cache.Del(key)

	// Clean up reverse index if Set would have written one. Must mirror Set
	// exactly (same WithReverseIndex ctx) — anything Set writes, Delete must
	// clear, or wildcard lookups will return stale pointers to evicted
	// partition keys.
	if isReverseIndexable(partitionKey) {
		if wildcardPartitionKey, ok := reverseIndexWildcardKey(ctx, partitionKey); ok {
			reverseKey := memoryReverseIndexPrefix + "#" + wildcardPartitionKey + "#" + rangeKey
			m.cache.Del(reverseKey)
		}
	}

	return nil
}

// DeleteByPattern scans live Ristretto entries via IterValues and deletes (or
// counts) keys matching the purge patterns. Memory purge is per-replica only —
// Ristretto has no shared backend. Keys are retained inside entries only when
// admin erpc_purgeCache is enabled; otherwise this returns
// ErrPatternDeleteUnsupported.
func (m *MemoryConnector) DeleteByPattern(ctx context.Context, opts PatternDeleteOpts) (int64, int64, error) {
	_ = ctx
	if !m.retainKeysForPurge {
		return 0, 0, fmt.Errorf("connector %q (%s): %w", m.id, MemoryDriverName, ErrPatternDeleteUnsupported)
	}

	patterns := append([]string{}, opts.MainPatterns...)
	patterns = append(patterns, opts.RviPatterns...)

	// Collect keys inside IterValues and delete afterwards: IterValues holds each
	// shard's RLock while invoking the callback, so calling cache.Del inside the
	// callback would deadlock against the same shard's Lock.
	var matched int64
	var toDelete []string
	m.cache.IterValues(func(e memoryCacheEntry) bool {
		if e.keyLen <= 0 || e.keyLen > len(e.buf) {
			return false
		}
		keyView := unsafe.String(unsafe.SliceData(e.buf), e.keyLen)
		if !globMatchAny(keyView, patterns) {
			return false
		}
		if opts.UnsuffixedOnly {
			if !matchUnsuffixedMainKey(opts.NetworkId, keyView, opts.Method) {
				return false
			}
		} else if opts.Method != "" && !physicalKeyMatchesMethod(keyView, opts.Method) {
			return false
		}
		matched++
		if !opts.DryRun {
			toDelete = append(toDelete, string(e.buf[:e.keyLen]))
		}
		return false
	})

	for _, key := range toDelete {
		m.cache.Del(key)
	}
	return matched, int64(len(toDelete)), nil
}

// globMatchAny is a minimal '*' glob matcher for memory purge patterns.
func globMatchAny(s string, patterns []string) bool {
	for _, p := range patterns {
		if globMatch(p, s) {
			return true
		}
	}
	return false
}

func globMatch(pattern, s string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == s
	}
	if parts[0] != "" {
		if !strings.HasPrefix(s, parts[0]) {
			return false
		}
		s = s[len(parts[0]):]
	}
	for i := 1; i < len(parts)-1; i++ {
		if parts[i] == "" {
			continue
		}
		idx := strings.Index(s, parts[i])
		if idx < 0 {
			return false
		}
		s = s[idx+len(parts[i]):]
	}
	last := parts[len(parts)-1]
	if last == "" {
		return true
	}
	return strings.HasSuffix(s, last)
}

func (m *MemoryConnector) List(ctx context.Context, index string, limit int, paginationToken string) ([]KeyValuePair, string, error) {
	m.logger.Warn().Msg("List operation on MemoryConnector is not efficiently supported by underlying Ristretto cache")
	// TODO: Ristretto doesn't provide efficient iteration capabilities
	// This is a limitation of the memory connector for admin operations
	// For production use, consider using Redis, PostgreSQL, or DynamoDB connectors for admin operations
	return nil, "", fmt.Errorf("List operation not supported by MemoryConnector - Ristretto cache doesn't provide efficient iteration")
}

// Close cleans up resources including stopping the metrics collection goroutine
func (m *MemoryConnector) Close() error {
	if m.stopMetrics != nil {
		m.stopMetrics()
	}
	if m.cache != nil {
		m.cache.Close()
	}
	return nil
}
