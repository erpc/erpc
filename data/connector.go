package data

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/telemetry"
	"github.com/erpc/erpc/util"
	"github.com/rs/zerolog"
)

const (
	ConnectorMainIndex    = "idx_main"
	ConnectorReverseIndex = "idx_reverse"
)

type reverseIndexWildcardCtxKey struct{}

// WithReverseIndexWildcard attaches the reverse-index lookup partition for a
// cache Set/Delete. Callers that know networkId and cacheKeySuffix must pass
// CachePartitionKey(networkId, suffix, "*") rather than inferring the
// wildcard from the opaque concrete key (refs may themselves contain ':').
func WithReverseIndexWildcard(ctx context.Context, wildcard string) context.Context {
	if ctx == nil || wildcard == "" {
		return ctx
	}
	return context.WithValue(ctx, reverseIndexWildcardCtxKey{}, wildcard)
}

// WithReverseIndex is the Set/Delete helper: same wildcard as
// CachePartitionKey(networkId, suffix, "*"). Delete without this ctx leaves
// the reverse-index companion in place on Memory/Redis.
func WithReverseIndex(ctx context.Context, networkId, suffix string) context.Context {
	return WithReverseIndexWildcard(ctx, common.CachePartitionKey(networkId, suffix, "*"))
}

// reverseIndexWildcardKey returns the reverse-index wildcard partition.
// It only uses an explicit value from WithReverseIndexWildcard — never the
// last colon of partitionKey, which would split colon-containing block tags.
func reverseIndexWildcardKey(ctx context.Context, _ string) (string, bool) {
	if ctx == nil {
		return "", false
	}
	w, ok := ctx.Value(reverseIndexWildcardCtxKey{}).(string)
	if !ok || w == "" {
		return "", false
	}
	return w, true
}

// ErrLockHeld is wrapped by a Lock error when another holder kept the lock
// until the caller gave up (its wait or its context): contention, not a store
// failure.
var ErrLockHeld = errors.New("lock held by another holder")

type DistributedLock interface {
	Unlock(ctx context.Context) error
	IsNil() bool
}

// lockedStore is where the holder of a lock reads and writes the records
// the lock guards (storeUnder).
type lockedStore interface {
	Get(ctx context.Context, index, partitionKey, rangeKey string, metadata interface{}) ([]byte, error)
	Set(ctx context.Context, partitionKey, rangeKey string, value []byte, ttl *time.Duration) error
}

// storeUnder returns where the holder of lock reads and writes: the lock
// itself when it is a lockedStore, else c. A PostgreSQL lock keeps a pool
// connection in its transaction: c's own calls would wait for a second
// connection, and none comes while locks hold every one.
func storeUnder(lock DistributedLock, c Connector) lockedStore {
	if s, ok := lock.(lockedStore); ok {
		return s
	}
	return c
}

type KeyValuePair struct {
	PartitionKey string
	RangeKey     string
	Value        []byte
}

// CounterInt64State is the canonical JSON payload stored for shared int64 counters.
//
// NOTE:
// - UpdatedAt is unix milliseconds; UpdatedAt <= 0 indicates uninitialized state.
// - UpdatedBy is best-effort (e.g., hostname/pod name) and is used for diagnostics only.
// - Value can be 0 for valid cases like earliest block = genesis; use UpdatedAt to check initialization.
type CounterInt64State struct {
	Value     int64  `json:"v"`
	UpdatedAt int64  `json:"t"`
	UpdatedBy string `json:"b,omitempty"`
	// Rewind marks a head counter's hash-proven rollback write (spec §14):
	// a lower value newer than the receiver's is taken whatever the drop,
	// and counted against no upstream. Older readers ignore it.
	Rewind bool `json:"r,omitempty"`
	// ReportAt is the writer's ReportAt in unix ms, by its clock. A reader
	// dates the value by it or by its own receive time, whichever is older
	// (spec §14), so a stored record read at boot keeps its age; 0 (an
	// older writer's record) dates nothing.
	ReportAt int64 `json:"a,omitempty"`
}

// Reasons of erpc_shared_counter_remote_rejected_total.
const (
	rejectNonPositive    = "non_positive"
	rejectSmallRollback  = "small_rollback"
	rejectHeldRollback   = "held_rollback"
	rejectStaleTimestamp = "stale_timestamp"
	rejectMalformed      = "malformed"
)

func countRejected(reason string) {
	telemetry.CounterHandle(telemetry.MetricSharedCounterRemoteRejectedTotal, reason).Inc()
}

// malformedPayloads holds, per counter key, the malformed payload last
// counted for it: polls and resubscribes read one stored record again and
// again, and it is one rejected state.
var malformedPayloads sync.Map

// parseCounterState parses key's stored or published counter state. A
// parse error or t<=0 is malformed: counted once per distinct payload in a
// row, and read as missing (no v1 fallback, #956).
func parseCounterState(key string, raw []byte) (CounterInt64State, bool) {
	var st CounterInt64State
	if err := common.SonicCfg.Unmarshal(raw, &st); err != nil || st.UpdatedAt <= 0 {
		if prev, seen := malformedPayloads.Swap(key, string(raw)); !seen || prev.(string) != string(raw) {
			countRejected(rejectMalformed)
		}
		return CounterInt64State{}, false
	}
	if _, seen := malformedPayloads.Load(key); seen {
		malformedPayloads.Delete(key)
	}
	return st, true
}

type Connector interface {
	Id() string
	Get(ctx context.Context, index, partitionKey, rangeKey string, metadata interface{}) ([]byte, error)
	// Note if "value" is going to be stored/kept in memory for longer than response lifecycle it must be
	// copied to a new memory location because B2Str is used to provide "value" as a string reference.
	Set(ctx context.Context, partitionKey, rangeKey string, value []byte, ttl *time.Duration) error
	Delete(ctx context.Context, partitionKey, rangeKey string) error
	List(ctx context.Context, index string, limit int, paginationToken string) ([]KeyValuePair, string, error)
	// Lock takes key for ttl. While another holder has it, or the store asks
	// to slow down (throttling, a transient server error), Lock tries again for
	// up to wait (0: one try); any other error ends it at once. ctx bounds each
	// try's round trip and the call.
	Lock(ctx context.Context, key string, ttl, wait time.Duration) (DistributedLock, error)
	WatchCounterInt64(ctx context.Context, key string) (<-chan CounterInt64State, func(), error)
	PublishCounterInt64(ctx context.Context, key string, value CounterInt64State) error
}

// CacheHeadReporter is an optional capability implemented by read-through connectors that know the
// newest block they serve per network. The realtime cache age guard reads it for responses that
// carry no block timestamp of their own (eth_blockNumber, eth_gasPrice, eth_getLogs); a network
// takes each new head as the poll of the upstream at the same server when it is a voter, else as a
// sighting of its block for the block clock; and a network with evm.servedTip.followCacheHead
// serves its tags at it while that guard would admit it. Connectors that serve locally-written data
// do not implement it.
type CacheHeadReporter interface {
	// CacheLatestBlock returns the number and unix timestamp (seconds) of the newest block this
	// connector last observed for networkId, and whether it is known.
	CacheLatestBlock(networkId string) (number, unixSeconds int64, ok bool)
	// RefreshLatestBlock fetches networkId's newest block now, records it, and returns the
	// eth_getBlockByNumber("latest", false) result it fetched and when that request was sent. A
	// failed fetch keeps the last observation and returns nil.
	RefreshLatestBlock(ctx context.Context, networkId string) (block []byte, sent time.Time)
	// CacheServer is the host:port this connector reads networkId from, "" while unknown.
	CacheServer(networkId string) string
}

// ReadOnlyConnector is an optional capability implemented by connectors that only serve reads
// (e.g. the gRPC connector in front of an external indexed-data service). Cache policies on such a
// connector never match for set, so a policy left at the default appliesTo (both) does not turn
// every cacheable response into a failed write, an error metric and a warning.
type ReadOnlyConnector interface {
	ReadOnly() bool
}

func NewConnector(
	ctx context.Context,
	logger *zerolog.Logger,
	cfg *common.ConnectorConfig,
) (Connector, error) {
	var connector Connector
	var err error

	switch cfg.Driver {
	case common.DriverMemory:
		connector, err = NewMemoryConnector(ctx, logger, cfg.Id, cfg.Memory)
	case common.DriverRedis:
		connector, err = NewRedisConnector(ctx, logger, cfg.Id, cfg.Redis)
	case common.DriverDynamoDB:
		connector, err = NewDynamoDBConnector(ctx, logger, cfg.Id, cfg.DynamoDB)
	case common.DriverPostgreSQL:
		connector, err = NewPostgreSQLConnector(ctx, logger, cfg.Id, cfg.PostgreSQL)
	case common.DriverGrpc:
		connector, err = NewGrpcConnector(ctx, logger, cfg.Id, cfg.Grpc)
	default:
		if util.IsTest() && cfg.Driver == "mock" {
			connector, err = NewMockMemoryConnector(ctx, logger, "mock", cfg.Mock)
		} else {
			return nil, common.NewErrInvalidConnectorDriver(cfg.Driver)
		}
	}

	if err != nil {
		return nil, err
	}

	// Wrap with failsafe if configured
	if len(cfg.FailsafeForGets) > 0 || len(cfg.FailsafeForSets) > 0 {
		connector, err = NewFailsafeConnector(ctx, logger, connector, cfg.FailsafeForGets, cfg.FailsafeForSets)
		if err != nil {
			return nil, err
		}
	}

	return connector, nil
}
