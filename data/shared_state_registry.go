package data

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/telemetry"
	"github.com/erpc/erpc/util"
	"github.com/rs/zerolog"
)

// CounterValueSchemaVersion identifies the on-the-wire format this registry uses
// to persist (Set) and publish (PublishCounterInt64) counter values. Callers
// embed it in the counter key namespace (see the evm state poller) so that erpc
// instances running incompatible counter formats never read or write the same
// key.
//
// History:
//   - v1 (erpc <= 0.0.62): bare integer string, e.g. "12345", parsed via Sscanf/ParseInt.
//   - v2 (erpc >= 0.0.63): JSON CounterInt64State {value, updatedAt, updatedBy}.
//
// The two formats collide on a shared key: a v1 reader hitting a v2 JSON value
// fails with "expected integer" and never seeds the counter, breaking
// cross-instance block-tip coordination (and a v1 pub/sub subscriber silently
// drops v2 messages). Bump this whenever the persisted value or the pub/sub
// payload changes incompatibly. Crossing a version boundary cold-starts each
// counter once; it re-seeds within a poll interval and the foreground request
// path is local-only (see CounterInt64.TryUpdateIfStale), so requests are
// unaffected.
const CounterValueSchemaVersion = "v2"

// ErrLockFenceLost is returned by CompareAndSetValue when the caller's
// distributed lock lease expired or was acquired by another holder before commit.
var ErrLockFenceLost = errors.New("distributed lock lease lost before commit")

// ErrUnsupportedAtomicKV is returned when TouchValue or CompareAndSetValue is
// invoked against a shared-state connector that does not implement atomic
// expiry renewal or lock-fenced compare-and-set.
var ErrUnsupportedAtomicKV = errors.New("shared state backend does not support atomic expiry renewal or lock-fenced compare-and-set")

// ErrSharedStateCapacityExceeded is returned by the in-memory shared-state KV
// store when inserting or growing a record would exceed configured MaxItems or
// MaxTotalSize bounds.
var ErrSharedStateCapacityExceeded = errors.New("shared state memory capacity exceeded")

// CounterOwnerPersister is optionally implemented by connectors with a single
// elected KV owner per counter key (e.g. direct P2P mesh). When a remote
// broadcast is accepted by counter.processNewState on that owner, the owner
// persists the accepted state into KV so late-joining replicas bootstrap the
// exact counter state without extra broadcasts or bypassing rollback guards.
type CounterOwnerPersister interface {
	IsCounterOwner(key string) bool
}

// PeerAdmissionNotifier is optionally implemented by peer-mesh connectors so
// SharedStateRegistry can re-fetch initial counter values once peers complete
// their identity handshake after startup.
type PeerAdmissionNotifier interface {
	OnPeerAdmitted(fn func())
}

type SharedStateRegistry interface {
	GetCounterInt64(key string, ignoreRollbackOf int64) CounterInt64SharedVariable
	// GetValue reads a shared record stored under key (scoped to clusterKey).
	// Returns common.ErrCodeRecordNotFound when missing or expired.
	GetValue(ctx context.Context, key string) ([]byte, error)
	// SetValue stores value under key (scoped to clusterKey) with an optional TTL.
	SetValue(ctx context.Context, key string, value []byte, ttl time.Duration) error
	// TouchValue atomically renews key's TTL if and only if key currently exists.
	// It never modifies the stored value and never recreates a deleted key.
	TouchValue(ctx context.Context, key string, ttl time.Duration) (bool, error)
	// CompareAndSetValue atomically replaces key's value with newValue (and ttl)
	// only when the current stored bytes equal expectedOld and, if lock is non-nil,
	// lock is still held by this caller. Returns (false, ErrLockFenceLost) when the
	// lock lease was lost, or (false, nil) when the record was deleted or modified.
	CompareAndSetValue(ctx context.Context, key string, expectedOld, newValue []byte, ttl time.Duration, lock DistributedLock) (bool, error)
	// CompareAndDeleteValue atomically deletes key only when the current stored
	// bytes equal expectedOld and, if lock is non-nil, lock is still held by this
	// caller. Returns (false, ErrLockFenceLost) when the lock lease was lost, or
	// (false, nil) when the record was already deleted or modified.
	CompareAndDeleteValue(ctx context.Context, key string, expectedOld []byte, lock DistributedLock) (bool, error)
	// DeleteValue removes key (scoped to clusterKey). Deleting an absent key returns nil.
	DeleteValue(ctx context.Context, key string) error
	// LockKey acquires a distributed lock for key (scoped to clusterKey).
	LockKey(ctx context.Context, key string, ttl, wait time.Duration) (DistributedLock, error)
	GetLockTtl() time.Duration
	GetFallbackTimeout() time.Duration
	GetUpdateMaxWait() time.Duration
	// Wait waits, once appCtx ended, until no counter refresh runs (each
	// runs its caller's fetch, at most its fallback timeout); none starts
	// after.
	Wait()
}

type sharedStateRegistry struct {
	appCtx          context.Context
	logger          *zerolog.Logger
	clusterKey      string
	instanceId      string
	connector       Connector
	localKV         *localEphemeralStore
	variables       sync.Map // map[string]*counterInt64
	headVariables   sync.Map // map[string]*sharedHeadVariable
	headMesh        *common.HeadMeshConfig
	fallbackTimeout time.Duration
	lockTtl         time.Duration
	lockMaxWait     time.Duration
	updateMaxWait   time.Duration
	initializer     *util.Initializer
	refreshes       util.Goroutines
}

func (r *sharedStateRegistry) Wait() {
	r.refreshes.Wait()
}

func NewSharedStateRegistry(
	appCtx context.Context,
	logger *zerolog.Logger,
	cfg *common.SharedStateConfig,
) (SharedStateRegistry, error) {
	lg := logger.With().Str("component", "sharedState").Logger()
	connector, err := NewConnector(appCtx, &lg, cfg.Connector)
	if err != nil {
		return nil, fmt.Errorf("failed to create connector: %w", err)
	}

	instanceId := resolveSharedStateInstanceID()
	return newSharedStateRegistryWithConnector(appCtx, &lg, cfg, instanceId, connector), nil
}

// NewSharedStateRegistryWithConnector constructs a SharedStateRegistry using a
// caller-supplied Connector and instanceId (used by multi-pod tests).
func NewSharedStateRegistryWithConnector(
	appCtx context.Context,
	logger *zerolog.Logger,
	cfg *common.SharedStateConfig,
	instanceId string,
	connector Connector,
) SharedStateRegistry {
	lg := logger.With().Str("component", "sharedState").Logger()
	if instanceId == "" {
		instanceId = resolveSharedStateInstanceID()
	}
	return newSharedStateRegistryWithConnector(appCtx, &lg, cfg, instanceId, connector)
}

func newSharedStateRegistryWithConnector(
	appCtx context.Context,
	lg *zerolog.Logger,
	cfg *common.SharedStateConfig,
	instanceId string,
	connector Connector,
) *sharedStateRegistry {
	fallbackTimeout := cfg.FallbackTimeout.Duration()
	if fallbackTimeout <= 0 {
		fallbackTimeout = 3 * time.Second
	}
	lockTtl := cfg.LockTtl.Duration()
	if lockTtl <= 0 {
		lockTtl = 2*fallbackTimeout + time.Second
	}
	lockMaxWait := cfg.LockMaxWait.Duration()
	if lockMaxWait <= 0 {
		lockMaxWait = 100 * time.Millisecond
	}
	updateMaxWait := cfg.UpdateMaxWait.Duration()
	if updateMaxWait <= 0 {
		updateMaxWait = 50 * time.Millisecond
	}

	var headMesh *common.HeadMeshConfig
	if cfg.HeadMesh != nil {
		cp := *cfg.HeadMesh
		cp.SetDefaults(cfg.ClusterKey)
		headMesh = &cp
	}

	var localKV *localEphemeralStore
	if cfg != nil && cfg.Connector != nil && cfg.Connector.Driver == common.DriverMemory {
		maxItems := defaultLocalKVMaxItems
		maxBytes := defaultLocalKVMaxBytes
		if cfg.Connector.Memory != nil {
			if cfg.Connector.Memory.MaxItems > 0 {
				maxItems = cfg.Connector.Memory.MaxItems
			}
			if cfg.Connector.Memory.MaxTotalSize != "" {
				if parsed, perr := humanize.ParseBytes(cfg.Connector.Memory.MaxTotalSize); perr == nil && parsed > 0 {
					if parsed > uint64(math.MaxInt64) {
						maxBytes = math.MaxInt64
					} else {
						maxBytes = int64(parsed)
					}
				}
			}
		}
		localKV = newLocalEphemeralStoreWithLimits(maxItems, maxBytes)
	}

	r := &sharedStateRegistry{
		appCtx:          appCtx,
		logger:          lg,
		clusterKey:      cfg.ClusterKey,
		instanceId:      instanceId,
		connector:       connector,
		localKV:         localKV,
		headMesh:        headMesh,
		fallbackTimeout: fallbackTimeout,
		lockTtl:         lockTtl,
		lockMaxWait:     lockMaxWait,
		updateMaxWait:   updateMaxWait,
		initializer:     util.NewInitializer(appCtx, lg, nil),
	}
	if notifier, ok := connector.(PeerAdmissionNotifier); ok {
		notifier.OnPeerAdmitted(r.refreshAllInitialValues)
	}
	return r
}

func (r *sharedStateRegistry) refreshAllInitialValues() {
	r.variables.Range(func(_, v any) bool {
		counter, ok := v.(*counterInt64)
		if !ok || counter == nil {
			return true
		}
		r.refreshes.Go(func() {
			ctx, cancel := context.WithTimeout(r.appCtx, r.fallbackTimeout)
			defer cancel()
			_ = r.fetchInitialValue(ctx, counter)
		})
		return true
	})
}

func resolveSharedStateInstanceID() string {
	if id := strings.TrimSpace(os.Getenv("INSTANCE_ID")); id != "" {
		return id
	}
	if id := strings.TrimSpace(os.Getenv("POD_NAME")); id != "" {
		return id
	}
	if id := strings.TrimSpace(os.Getenv("HOSTNAME")); id != "" {
		return id
	}
	if hn, err := os.Hostname(); err == nil {
		if hn = strings.TrimSpace(hn); hn != "" {
			return hn
		}
	}
	return "unknown"
}

func (r *sharedStateRegistry) GetCounterInt64(key string, ignoreRollbackOf int64) CounterInt64SharedVariable {
	fkey := fmt.Sprintf("%s/%s", r.clusterKey, key)
	value, alreadySetup := r.variables.LoadOrStore(fkey, &counterInt64{
		registry:         r,
		key:              fkey,
		ignoreRollbackOf: ignoreRollbackOf,
	})
	counter := value.(*counterInt64)

	// Setup sync only once per counter
	if !alreadySetup {
		go func() {
			err := r.initializer.ExecuteTasks(
				r.appCtx,
				r.buildCounterSyncTask(counter),
				r.buildInitialValueTask(counter),
			)
			if err != nil {
				r.logger.Error().Err(err).Str("key", fkey).Msg("failed to setup shared counter on initial attempt (will retry in background)")
			}
		}()
	}

	return counter
}

func (r *sharedStateRegistry) buildCounterSyncTask(counter *counterInt64) *util.BootstrapTask {
	return util.NewBootstrapTask(
		r.getCounterSyncTaskName(counter),
		func(ctx context.Context) error {
			return r.initCounterSync(counter)
		},
	)
}

func (r *sharedStateRegistry) buildInitialValueTask(counter *counterInt64) *util.BootstrapTask {
	return util.NewBootstrapTask(
		r.getInitialValueTaskName(counter),
		func(ctx context.Context) error {
			return r.fetchInitialValue(ctx, counter)
		},
	)
}

func (r *sharedStateRegistry) fetchInitialValue(ctx context.Context, counter *counterInt64) error {
	raw, err := r.connector.Get(ctx, ConnectorMainIndex, counter.key, "value", nil)
	if err != nil {
		if common.HasErrorCode(err, common.ErrCodeRecordNotFound) {
			r.logger.Debug().Str("key", counter.key).Msg("no remote initial value found for counter")
			return nil
		}
		r.logger.Error().Err(err).Str("key", counter.key).Msg("failed to fetch initial value for counter")
		return err
	}

	st, ok := parseCounterState(counter.key, raw)
	if !ok {
		r.logger.Debug().Str("key", counter.key).Msg("initial counter value is not a valid JSON state; treating as missing")
		return nil
	}

	r.logger.Debug().
		Str("key", counter.key).
		Int64("value", st.Value).
		Int64("updatedAt", st.UpdatedAt).
		Str("updatedBy", st.UpdatedBy).
		Msg("fetched initial value for counter")
	counter.processNewState(UpdateSourceInitialFetch, st)
	return nil
}

func (r *sharedStateRegistry) initCounterSync(counter *counterInt64) error {
	defer func() {
		if rc := recover(); rc != nil {
			telemetry.MetricUnexpectedPanicTotal.WithLabelValues(
				"shared-state-counter-sync",
				fmt.Sprintf("connector:%s cluster:%s", r.connector.Id(), r.clusterKey),
				common.ErrorFingerprint(rc),
			).Inc()
			r.logger.Error().
				Interface("panic", rc).
				Str("stack", string(debug.Stack())).
				Str("key", counter.key).
				Msg("unexpected panic in shared state counter sync")
			err := fmt.Errorf("unexpected panic in shared state counter sync: %v stack: %s", rc, string(debug.Stack()))
			r.initializer.MarkTaskAsFailed(r.getCounterSyncTaskName(counter), err)
		}
	}()

	// Initial setup using the provided context
	updates, cleanup, err := r.connector.WatchCounterInt64(r.appCtx, counter.key)
	if err != nil {
		r.logger.Error().Err(err).Str("key", counter.key).Msg("failed to setup counter sync")
		return err
	}

	go func() {
		if cleanup != nil {
			defer cleanup()
		}

		for {
			select {
			case <-r.appCtx.Done():
				return

			case newValue, ok := <-updates:
				if !ok {
					err := fmt.Errorf("shared int64 counter sync channel closed unexpectedly")
					r.initializer.MarkTaskAsFailed(r.getCounterSyncTaskName(counter), err)
					return
				}

				r.logger.Debug().
					Str("key", counter.key).
					Int64("value", newValue.Value).
					Int64("updatedAt", newValue.UpdatedAt).
					Str("updatedBy", newValue.UpdatedBy).
					Msg("received new value from shared state sync")
				if counter.processNewState(UpdateSourceRemoteSync, newValue) {
					if owner, ok := r.connector.(CounterOwnerPersister); ok && owner.IsCounterOwner(counter.key) {
						_, _ = counter.storeRemoteState(counter.localState())
					}
				}
			}
		}
	}()

	return nil
}

func (r *sharedStateRegistry) getCounterSyncTaskName(counter *counterInt64) string {
	return fmt.Sprintf("counterSync/%s", counter.key)
}

func (r *sharedStateRegistry) getInitialValueTaskName(counter *counterInt64) string {
	return fmt.Sprintf("initialValue/%s", counter.key)
}

func (r *sharedStateRegistry) fetchValue(ctx context.Context, key string) (int64, error) {
	remoteVal, err := r.connector.Get(ctx, ConnectorMainIndex, key, "value", nil)
	if err != nil {
		return 0, err
	}

	var remoteValue int64
	if len(remoteVal) > 0 {
		if _, err := fmt.Sscanf(string(remoteVal), "%d", &remoteValue); err != nil {
			return 0, err
		}
	}

	return remoteValue, nil
}

func (r *sharedStateRegistry) GetLockTtl() time.Duration {
	return r.lockTtl
}

func (r *sharedStateRegistry) GetFallbackTimeout() time.Duration {
	return r.fallbackTimeout
}

// GetUpdateMaxWait is how long a foreground caller waits for a refresh
// before it goes on with the value it has.
func (r *sharedStateRegistry) GetUpdateMaxWait() time.Duration {
	return r.updateMaxWait
}

var _ HeadMeshRegistry = (*sharedStateRegistry)(nil)

func (r *sharedStateRegistry) HeadMeshConfig() *common.HeadMeshConfig {
	return r.headMesh
}

func (r *sharedStateRegistry) HeadMeshInstanceID() string {
	return r.instanceId
}

func (r *sharedStateRegistry) GetSharedHead(key string) SharedHeadVariable {
	if r.headMesh == nil || !r.headMesh.IsEnabled() {
		return nil
	}
	hmc, ok := r.connector.(HeadMeshConnector)
	if !ok {
		return nil
	}
	prefix := r.headMesh.KeyPrefix
	if prefix == "" {
		prefix = r.clusterKey
	}
	fkey := fmt.Sprintf("%s/%s/%s", HeadMeshSchemaVersion, prefix, key)
	val, loaded := r.headVariables.LoadOrStore(fkey, newSharedHeadVariable(r, hmc, fkey))
	v := val.(*sharedHeadVariable)
	if !loaded {
		v.startWatch()
	}
	return v
}
