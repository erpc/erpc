package data

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"time"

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

type SharedStateRegistry interface {
	GetCounterInt64(key string, ignoreRollbackOf int64) CounterInt64SharedVariable
	GetLockTtl() time.Duration
	GetFallbackTimeout() time.Duration
	GetUpdateMaxWait() time.Duration
	// TakeTurn reports whether this instance takes the turn at key: not
	// when an instance took it within every, by the taker's clock, or holds
	// the turn's lock now. The check and the claim run under the
	// connector's lock, so two instances never both take one turn. Any
	// other shared-state failure takes the turn: a call too many beats a
	// missed one.
	TakeTurn(ctx context.Context, key string, every time.Duration) Turn
	// EndTurn records whether the turn claimed as claim (Turn.Claim) failed,
	// and returns how many turns in a row failed, as the record now holds
	// it: one count for every instance. Outcomes land in claim order: one
	// older than an outcome the record holds is dropped, so a slow failed
	// turn never lands after a newer turn's success. ok is false when claim
	// is 0 or the record was not read or not stored.
	EndTurn(ctx context.Context, key string, claim int64, failed bool) (failedInARow int, ok bool)
	// Wait waits, once appCtx ended, until no background work runs: a
	// counter refresh (its caller's fetch, at most its fallback timeout) or
	// a turn's unlock (one store call); none starts after.
	Wait()
}

type sharedStateRegistry struct {
	appCtx          context.Context
	logger          *zerolog.Logger
	clusterKey      string
	instanceId      string
	connector       Connector
	variables       sync.Map // map[string]*counterInt64
	headVariables   sync.Map // map[string]*sharedHeadVariable
	headMesh        *common.HeadMeshConfig
	fallbackTimeout time.Duration
	lockTtl         time.Duration
	lockMaxWait     time.Duration
	updateMaxWait   time.Duration
	initializer     *util.Initializer
	// background runs the store calls no caller waits for.
	background util.Goroutines
	// unlocking holds, per turn key, a channel that closes once this
	// instance's background unlock of the key ends: its next lock of the
	// key waits for it, so its own release never holds that lock off.
	unlocking sync.Map // map[string]chan struct{}
}

func (r *sharedStateRegistry) Wait() {
	r.background.Wait()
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

	return &sharedStateRegistry{
		appCtx:          appCtx,
		logger:          lg,
		clusterKey:      cfg.ClusterKey,
		instanceId:      instanceId,
		connector:       connector,
		headMesh:        headMesh,
		fallbackTimeout: fallbackTimeout,
		lockTtl:         lockTtl,
		lockMaxWait:     lockMaxWait,
		updateMaxWait:   updateMaxWait,
		initializer:     util.NewInitializer(appCtx, lg, nil),
	}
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

// Turn is TakeTurn's answer.
type Turn struct {
	// Taken: this instance takes the turn.
	Taken bool
	// Claim fences the turn's outcome (EndTurn): 0 when no claim was
	// stored, and the outcome stays this instance's own.
	Claim int64
	// FailedInARow counts the turns in a row that failed (EndTurn); Known
	// tells whether the turn's record was read for it.
	FailedInARow int
	Known        bool
}

// turnRecord is the record of the turns at a key: when the last turn was
// taken, by the taker's clock (unix ms), by which instance, the last claim
// taken, the claim whose outcome the record holds, and how many turns in a
// row failed.
type turnRecord struct {
	At           int64  `json:"t"`
	By           string `json:"b,omitempty"`
	Claim        int64  `json:"c,omitempty"`
	Ended        int64  `json:"e,omitempty"`
	FailedInARow int    `json:"f,omitempty"`
}

func (r *sharedStateRegistry) TakeTurn(ctx context.Context, key string, every time.Duration) Turn {
	if every <= 0 {
		return Turn{Taken: true}
	}
	fkey := fmt.Sprintf("%s/%s", r.clusterKey, key)
	store, unlock, err := r.lockTurn(ctx, fkey)
	if err != nil {
		if errors.Is(err, ErrLockHeld) {
			return Turn{}
		}
		r.logger.Debug().Err(err).Str("key", fkey).Msg("turn lock failed; taking the turn")
		return Turn{Taken: true}
	}
	defer unlock()

	opCtx, opCancel := context.WithTimeout(ctx, r.fallbackTimeout)
	defer opCancel()
	rec, err := readTurn(opCtx, store, fkey)
	if err != nil {
		// A claim stored now would erase the record's failed turns.
		r.logger.Debug().Err(err).Str("key", fkey).Msg("failed to read turn; taking the turn")
		return Turn{Taken: true}
	}
	now := time.Now()
	if now.Sub(time.UnixMilli(rec.At)) < every {
		return Turn{FailedInARow: rec.FailedInARow, Known: true}
	}
	rec.At, rec.By, rec.Claim = now.UnixMilli(), r.instanceId, rec.Claim+1
	if err := writeTurn(opCtx, store, fkey, rec); err != nil {
		r.logger.Debug().Err(err).Str("key", fkey).Msg("failed to store turn claim; taking the turn")
		return Turn{Taken: true, FailedInARow: rec.FailedInARow, Known: true}
	}
	return Turn{Taken: true, Claim: rec.Claim, FailedInARow: rec.FailedInARow, Known: true}
}

func (r *sharedStateRegistry) EndTurn(ctx context.Context, key string, claim int64, failed bool) (int, bool) {
	if claim <= 0 {
		return 0, false
	}
	fkey := fmt.Sprintf("%s/%s", r.clusterKey, key)
	store, unlock, err := r.lockTurn(ctx, fkey)
	if err != nil {
		r.logger.Debug().Err(err).Str("key", fkey).Msg("turn lock failed; turn outcome not recorded")
		return 0, false
	}
	defer unlock()

	opCtx, opCancel := context.WithTimeout(ctx, r.fallbackTimeout)
	defer opCancel()
	rec, err := readTurn(opCtx, store, fkey)
	if err != nil {
		r.logger.Debug().Err(err).Str("key", fkey).Msg("failed to read turn; turn outcome not recorded")
		return 0, false
	}
	if claim <= rec.Ended {
		// A newer turn's outcome stands.
		return rec.FailedInARow, true
	}
	if failed {
		rec.FailedInARow++
	} else {
		rec.FailedInARow = 0
	}
	// A record replaced since the claim (unparsable, deleted) restarts
	// below it: the next claim must still be newer.
	rec.Ended, rec.Claim = claim, max(rec.Claim, claim)
	if err := writeTurn(opCtx, store, fkey, rec); err != nil {
		r.logger.Debug().Err(err).Str("key", fkey).Msg("failed to store turn outcome")
		return 0, false
	}
	return rec.FailedInARow, true
}

// lockTurn takes the lock of the turns at fkey, waiting at most lockMaxWait
// for another holder, and returns where its holder reads and writes the turn
// record. Each try is a round trip of up to fallbackTimeout, as for a counter.
// unlock releases the lock in the background, also a round trip of up to
// fallbackTimeout: the turn's caller never waits for it, and a lock whose
// release fails expires after its ttl.
func (r *sharedStateRegistry) lockTurn(ctx context.Context, fkey string) (store lockedStore, unlock func(), err error) {
	if prev, ok := r.unlocking.Load(fkey); ok {
		select {
		case <-prev.(chan struct{}):
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
	lockCtx, cancel := context.WithTimeout(ctx, r.lockMaxWait+r.fallbackTimeout)
	lock, err := r.connector.Lock(lockCtx, fkey, r.lockTtl, r.lockMaxWait)
	cancel()
	if err != nil {
		return nil, nil, err
	}
	return storeUnder(lock, r.connector), func() {
		done := make(chan struct{})
		r.unlocking.Store(fkey, done)
		if !r.background.Go(func() {
			defer close(done)
			unlockCtx, cancel := context.WithTimeout(r.appCtx, r.fallbackTimeout)
			defer cancel()
			if err := lock.Unlock(unlockCtx); err != nil {
				r.logger.Debug().Err(err).Str("key", fkey).Msg("failed to unlock turn; it expires after its ttl")
			}
			r.unlocking.CompareAndDelete(fkey, done)
		}) {
			r.unlocking.CompareAndDelete(fkey, done)
			close(done)
		}
	}, nil
}

// readTurn reads the record of the turns at fkey: the zero record when none
// is stored, or when this build cannot parse it, so the next write replaces it.
func readTurn(ctx context.Context, store lockedStore, fkey string) (turnRecord, error) {
	var rec turnRecord
	raw, err := store.Get(ctx, ConnectorMainIndex, fkey, "turn", nil)
	if err != nil {
		if common.HasErrorCode(err, common.ErrCodeRecordNotFound) {
			return rec, nil
		}
		return rec, err
	}
	if common.SonicCfg.Unmarshal(raw, &rec) != nil {
		return turnRecord{}, nil
	}
	return rec, nil
}

// writeTurn stores rec with no ttl: the failed turns stand across a quiet
// spell, as a counter's value does.
func writeTurn(ctx context.Context, store lockedStore, fkey string, rec turnRecord) error {
	payload, err := common.SonicCfg.Marshal(rec)
	if err != nil {
		return err
	}
	return store.Set(ctx, fkey, "turn", payload, nil)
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
		},
	)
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
				counter.processNewState(UpdateSourceRemoteSync, newValue)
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
