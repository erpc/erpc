package data

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/util"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const (
	PostgreSQLDriverName = "postgresql"
)

// ErrConnectorNotReady is returned by every entry point on PostgreSQLConnector
// when no pool is currently available (first connect in flight, or all
// reconnects have failed so far). Callers can use errors.Is to distinguish
// this from real transport-layer failures so they can apply the right
// telemetry label and avoid re-triggering the reconnect cascade.
var ErrConnectorNotReady = errors.New("PostgreSQLConnector not connected yet")

var _ Connector = (*PostgreSQLConnector)(nil)

type PostgreSQLConnector struct {
	id     string
	logger *zerolog.Logger
	// appCtx is the long-lived context passed to NewPostgreSQLConnector. It
	// outlives any single connectTask invocation and is what background
	// goroutines (cleanup ticker, listener pumps) observe for shutdown.
	// Earlier code passed the per-attempt timeout context to startCleanup,
	// which caused the cleanup goroutine to exit microseconds after each
	// successful connect.
	appCtx context.Context
	conn   *pgxpool.Pool
	connMu sync.RWMutex
	// schemaApplied + schemaMu gate one-time schema setup (CREATE TABLE /
	// CREATE INDEX / pg_cron). The DDL is mostly idempotent but
	// (a) re-running on every reconnect adds load to the database and
	// pooler at exactly the moments when both are already strained, and
	// (b) `cron.schedule` is NOT idempotent — every call inserts a new
	// pg_cron job. We serialize the check-and-set under schemaMu so two
	// concurrent connectTask calls cannot both observe schemaApplied==false
	// and run the non-idempotent migration steps in parallel. (A bare
	// atomic.Bool would have a race between Load() and Store() that two
	// concurrent goroutines could pass through, both calling cron.schedule.)
	schemaMu      sync.Mutex
	schemaApplied bool
	// cleanupOnce gates the local expired-items goroutine so repeated
	// reconnects don't accumulate copies of it.
	cleanupOnce sync.Once
	// lastFailureMarkNanos records when the last MarkTaskAsFailed fired,
	// in nanoseconds since Unix epoch. Used by handleConnectionFailure to
	// coalesce concurrent failures so a burst of N failing Get/Set calls
	// triggers ONE reconnect, not N. See the 2026-05-13 incident notes on
	// handleConnectionFailure for why this matters (each MarkTaskAsFailed
	// fires an Error log in the initializer, and during the cascade those
	// logs were the dominant contributor to stdout fd-lock contention).
	lastFailureMarkNanos atomic.Int64
	initializer          *util.Initializer
	minConns             int32
	maxConns             int32
	table                string
	cleanupTicker        *time.Ticker
	initTimeout          time.Duration
	getTimeout           time.Duration
	setTimeout           time.Duration
	listeners            sync.Map      // map[string]*pgxListener
	listenerPool         *pgxpool.Pool // Separate pool for LISTEN connections
	// legacyKeysWarnOnce limits the deprecation warning for pgx v4 URI keys
	// to one log line per connector instead of one per reconnect.
	legacyKeysWarnOnce sync.Once
}

// failureMarkCooldown bounds how often handleConnectionFailure may trigger a
// reconnect via MarkTaskAsFailed. The cooldown only matters during a real
// outage — during steady-state operation the connector is in StateReady and
// the typed predicate filters out the noise that would otherwise feed it.
// Sized to be long enough that thousands of concurrent failures collapse to
// one mark, short enough that an actual transient failure still triggers
// recovery within a request budget.
const failureMarkCooldown = 1 * time.Second

type pgxListener struct {
	mu       sync.Mutex
	conn     *pgx.Conn
	watchers []chan CounterInt64State
}

var _ DistributedLock = &postgresLock{}
var _ lockedStore = &postgresLock{}

// pgQuerier runs a statement on a pool connection or in a lock's transaction.
type pgQuerier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

type postgresLock struct {
	conn      *pgxpool.Pool
	connector *PostgreSQLConnector
	lockID    int64
	logger    *zerolog.Logger
	tx        pgx.Tx
}

func (l *postgresLock) IsNil() bool {
	return l == nil || l.conn == nil
}

func NewPostgreSQLConnector(
	ctx context.Context,
	logger *zerolog.Logger,
	id string,
	cfg *common.PostgreSQLConnectorConfig,
) (*PostgreSQLConnector, error) {
	lg := logger.With().Str("connector", id).Logger()
	lg.Debug().Interface("config", cfg).Msg("creating postgresql connector")

	connector := &PostgreSQLConnector{
		id:          id,
		logger:      &lg,
		appCtx:      ctx,
		table:       cfg.Table,
		minConns:    cfg.MinConns,
		maxConns:    cfg.MaxConns,
		initTimeout: cfg.InitTimeout.Duration(),
		getTimeout:  cfg.GetTimeout.Duration(),
		setTimeout:  cfg.SetTimeout.Duration(),
		connMu:      sync.RWMutex{},
	}

	// Only arm the local expired-row cleanup ticker when this connector owns
	// the schema (writer region). On a read-only replica the periodic DELETE
	// either fails or gets needlessly cross-region write-forwarded, so leave
	// the ticker nil — startCleanup and the cleanupOnce gate both handle it.
	if !cfg.SkipSchemaSetup {
		connector.cleanupTicker = time.NewTicker(5 * time.Minute)
	}

	// create an Initializer to handle (re)connecting
	connector.initializer = util.NewInitializer(ctx, &lg, nil)

	connectTask := util.NewBootstrapTask(connector.taskId(), func(ctx context.Context) error {
		return connector.connectTask(ctx, cfg)
	})

	if err := connector.initializer.ExecuteTasks(ctx, connectTask); err != nil {
		lg.Error().Err(err).Msg("failed to initialize postgres on first attempt (will retry in background)")
		// Return the connector so the app can proceed, but note that it's not ready yet.
		return connector, nil
	}

	return connector, nil
}

// connectTask establishes (or re-establishes) the pgxpool used by this
// connector. It is invoked once by the initial bootstrap call and again by
// the util.Initializer auto-retry loop whenever handleConnectionFailure
// marks the task as failed.
//
// All the slow work below — connectPool (TCP dial, TLS, auth,
// opening MinConns connections) and the one-time schema setup — runs WITHOUT
// the connMu write lock. The previous design held connMu.Lock() for the
// entire ~5s body of this function, which serialized every Get/Set/Lock
// behind each reconnect attempt and was the proximate cause of the
// 2026-05-13 fd-lock cascade: traces surfaced as
// `PostgreSQLConnector not connected yet` with duration ≈ initTimeout
// because the connMu.RLock() inside Get was blocked on the connectTask's
// WRITE lock for ~5s.
//
// The write lock is now scoped down to the brief field-swap at the end
// (nanoseconds). The schema setup is gated by ensureSchema so it runs at
// most once per process lifetime — re-running DDL on every reconnect was
// also part of the cascade (especially the non-idempotent `cron.schedule`
// call). Old pools are closed AFTER releasing the lock so a slow Close
// (drain of in-flight queries) cannot stall the hot read path.
func (p *PostgreSQLConnector) connectTask(ctx context.Context, cfg *common.PostgreSQLConnectorConfig) error {
	config, legacyKeys, err := parsePoolConfig(cfg.ConnectionUri)
	if err != nil {
		return common.NewTaskFatal(fmt.Errorf("failed to parse connection URI: %w", err))
	}
	if len(legacyKeys) > 0 {
		p.legacyKeysWarnOnce.Do(func() {
			p.logger.Warn().
				Strs("keys", legacyKeys).
				Str("queryExecMode", config.ConnConfig.DefaultQueryExecMode.String()).
				Msg("postgresql connectionUri uses pgx v4 keys; they are translated for now, replace them with default_query_exec_mode")
		})
	}
	config.MinConns = p.minConns
	config.MaxConns = p.maxConns
	config.MaxConnLifetime = 5 * time.Hour
	config.MaxConnIdleTime = 30 * time.Minute

	if iam := cfg.IAMAuth; iam != nil && iam.Enabled {
		sess, err := createAWSSession(iam.Auth, iam.Region)
		if err != nil {
			return common.NewTaskFatal(fmt.Errorf("rds iam: failed to create AWS session: %w", err))
		}
		// BeforeConnect is called on every new pgxpool connection, ensuring each
		// connection uses a fresh IAM token (tokens are valid for 15 minutes but
		// only checked at connection establishment time).
		config.BeforeConnect = newRDSBeforeConnect(sess, iam)
		p.logger.Info().
			Str("endpoint", iam.Endpoint).
			Str("region", iam.Region).
			Str("dbUser", iam.DBUser).
			Msg("PostgreSQL IAM auth enabled (RDS)")
	}

	connectCtx, cancel := context.WithTimeout(ctx, p.initTimeout)
	defer cancel()

	newConn, err := connectPool(connectCtx, config)
	if err != nil {
		return err
	}

	// Apply schema at most once successfully per process. ensureSchema
	// serializes the check-and-set under a mutex so two concurrent
	// connectTask calls can't both run the migration in parallel — only
	// the `CREATE TABLE IF NOT EXISTS` / `CREATE INDEX IF NOT EXISTS` parts
	// are safe under that race; the TEXT→BYTEA `DROP COLUMN` and
	// `cron.schedule` steps are not.
	// Schema setup issues DDL (CREATE TABLE/INDEX, ALTER, pg_cron) that a
	// read-only replica cannot execute (SQLSTATE 25006) and that Aurora global
	// write-forwarding does not forward. SkipSchemaSetup lets a reader-region
	// connector come up without it; the writer-region connector owns the
	// schema and it arrives via storage replication.
	if !cfg.SkipSchemaSetup {
		if err := p.ensureSchema(connectCtx, newConn, cfg); err != nil {
			// The pool we just opened is about to be discarded — close it
			// synchronously so its connections are released back to the
			// pooler rather than lingering until GC.
			newConn.Close()
			return err
		}
	}

	// Publish the new pool. This is the only critical section: readers see
	// a consistent snapshot of (conn, listenerPool) and the swap is
	// nanoseconds, not seconds.
	p.connMu.Lock()
	oldConn := p.conn
	oldListenerPool := p.listenerPool
	p.conn = newConn
	// Force lazy re-creation of the listener pool against the fresh main
	// pool on the next WatchCounterInt64 call.
	p.listenerPool = nil
	p.connMu.Unlock()

	// Close the old pools OUTSIDE the lock. pgxpool.Pool.Close blocks until
	// in-flight queries return, which can take seconds; doing it under the
	// lock would defeat the entire purpose of the swap. Doing it
	// synchronously (rather than in `go oldConn.Close()`) is preferred
	// because the lock is already released — readers proceed against the
	// new pool — and the initializer sees connectTask fully complete only
	// after the previous pool has drained, which keeps semantics
	// deterministic.
	if oldConn != nil {
		oldConn.Close()
	}
	if oldListenerPool != nil {
		oldListenerPool.Close()
	}

	p.logger.Info().Str("table", p.table).Msg("successfully connected to postgres")

	// Spawn the local expired-items cleanup goroutine at most once per
	// connector lifetime, regardless of how many times connectTask runs.
	// Use p.appCtx — NOT the per-attempt ctx — so the goroutine survives
	// the `defer cancel()` above and lives for the connector's actual
	// lifetime. The nil check lives inside the Once closure so the gate
	// fires exactly once even on the pg_cron path (where applySchema sets
	// cleanupTicker=nil).
	p.cleanupOnce.Do(func() {
		if p.cleanupTicker != nil {
			go p.startCleanup(p.appCtx)
		}
	})
	return nil
}

// parsePoolConfig parses a connection URI into a pgxpool config and keeps
// URIs written for pgx v4 working. pgx v5 dropped `statement_cache_mode` and
// `prefer_simple_protocol`; left alone they stay in RuntimeParams, are sent
// as startup parameters, and the server refuses the connection with
// "unrecognized configuration parameter". They are removed here and mapped
// to the v5 query exec mode. A `default_query_exec_mode` given in the URI
// wins over them. The returned slice names the legacy keys that were found.
//
// A cache mode whose cache is disabled (`statement_cache_capacity=0`, or
// `description_cache_capacity=0` with cache_describe) fails every query
// with arguments in v5. In v4 a zero capacity meant "no cache": each query
// described an unnamed statement first. That is v5's describe_exec, so the
// mode falls back to it.
func parsePoolConfig(uri string) (*pgxpool.Config, []string, error) {
	config, err := pgxpool.ParseConfig(uri)
	if err != nil {
		return nil, nil, err
	}
	cc := config.ConnConfig
	// pgx.ParseConfig consumes default_query_exec_mode, so an explicit
	// choice is visible only as a non-default mode. An explicit
	// cache_statement next to a legacy key cannot be told apart from the
	// default; the legacy key then decides, as it did on v4.
	explicitMode := cc.DefaultQueryExecMode != pgx.QueryExecModeCacheStatement

	var legacyKeys []string
	if s, ok := cc.RuntimeParams["statement_cache_mode"]; ok {
		delete(cc.RuntimeParams, "statement_cache_mode")
		legacyKeys = append(legacyKeys, "statement_cache_mode")
		var mode pgx.QueryExecMode
		switch s {
		case "prepare":
			mode = pgx.QueryExecModeCacheStatement
		case "describe":
			mode = pgx.QueryExecModeCacheDescribe
		default:
			return nil, nil, fmt.Errorf("invalid statement_cache_mode %q: must be prepare or describe", s)
		}
		if !explicitMode {
			cc.DefaultQueryExecMode = mode
		}
	}
	if s, ok := cc.RuntimeParams["prefer_simple_protocol"]; ok {
		delete(cc.RuntimeParams, "prefer_simple_protocol")
		legacyKeys = append(legacyKeys, "prefer_simple_protocol")
		simple, err := strconv.ParseBool(s)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid prefer_simple_protocol %q: %w", s, err)
		}
		// v4 checked PreferSimpleProtocol before the statement cache, so it
		// overrides statement_cache_mode.
		if simple && !explicitMode {
			cc.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
		}
	}

	switch {
	case cc.DefaultQueryExecMode == pgx.QueryExecModeCacheStatement && cc.StatementCacheCapacity <= 0,
		cc.DefaultQueryExecMode == pgx.QueryExecModeCacheDescribe && cc.DescriptionCacheCapacity <= 0:
		cc.DefaultQueryExecMode = pgx.QueryExecModeDescribeExec
	}
	return config, legacyKeys, nil
}

// connectPool opens a pool and fails fast like pgx v4's ConnectConfig did.
// pgxpool.NewWithConfig in v5 returns at once and dials in the background,
// so an unreachable server, a bad password or a TLS failure would surface
// only on the first query, and the initializer would mark the task ready.
// Here MinConns connections (at least one, at most MaxConns, so the last
// Acquire cannot wait for a slot that never frees) are opened and held at
// the same time before the pool is returned; any failure closes the pool and
// returns the dial error. This is the v4 contract: checkMinConns, then one
// Acquire.
func connectPool(ctx context.Context, config *pgxpool.Config) (*pgxpool.Pool, error) {
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, err
	}
	n := min(max(int(config.MinConns), 1), int(pool.Config().MaxConns))
	var (
		mu   sync.Mutex
		held []*pgxpool.Conn
		errs []error
		wg   sync.WaitGroup
	)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := pool.Acquire(ctx)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err)
				return
			}
			held = append(held, c)
		}()
	}
	wg.Wait()
	for _, c := range held {
		c.Release()
	}
	if err := errors.Join(errs...); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

// ensureSchema runs applySchema at most once successfully per process
// lifetime. The check-and-set is serialized under schemaMu so concurrent
// connectTask callers can't race past the gate and both run the
// (partially non-idempotent) migration in parallel. On failure the bool
// stays false and the next connectTask will retry.
func (p *PostgreSQLConnector) ensureSchema(ctx context.Context, conn *pgxpool.Pool, cfg *common.PostgreSQLConnectorConfig) error {
	p.schemaMu.Lock()
	defer p.schemaMu.Unlock()
	if p.schemaApplied {
		return nil
	}
	if err := p.applySchema(ctx, conn, cfg); err != nil {
		return err
	}
	p.schemaApplied = true
	return nil
}

// applySchema runs the idempotent one-time schema setup against the
// supplied pool. It is intentionally split from connectTask so that
// reconnects can rebuild only the pool without re-issuing DDL — see the
// long comment on connectTask for why this matters in production.
func (p *PostgreSQLConnector) applySchema(ctx context.Context, conn *pgxpool.Pool, cfg *common.PostgreSQLConnectorConfig) error {
	// Create table if not exists with TTL column
	if _, err := conn.Exec(ctx, fmt.Sprintf(`
		CREATE TABLE IF NOT EXISTS %s (
			partition_key TEXT,
			range_key TEXT,
			value BYTEA,
			expires_at TIMESTAMP WITH TIME ZONE,
			PRIMARY KEY (partition_key, range_key)
		)
	`, cfg.Table)); err != nil {
		return err
	}

	// Migrate existing TEXT column to BYTEA if needed
	var dataType string
	err := conn.QueryRow(ctx, `
		SELECT data_type 
		FROM information_schema.columns 
		WHERE table_name = $1 AND column_name = 'value'
	`, cfg.Table).Scan(&dataType)

	if err == nil && dataType == "text" {
		p.logger.Info().Msg("migrating value column from TEXT to BYTEA")

		if _, err := conn.Exec(ctx, fmt.Sprintf(`
			ALTER TABLE %s ADD COLUMN IF NOT EXISTS value_new BYTEA
		`, cfg.Table)); err != nil {
			return fmt.Errorf("failed to add temporary column: %w", err)
		}

		if _, err := conn.Exec(ctx, fmt.Sprintf(`
			UPDATE %s SET value_new = value::bytea WHERE value IS NOT NULL
		`, cfg.Table)); err != nil {
			return fmt.Errorf("failed to migrate data: %w", err)
		}

		if _, err := conn.Exec(ctx, fmt.Sprintf(`
			ALTER TABLE %s DROP COLUMN value;
			ALTER TABLE %s RENAME COLUMN value_new TO value;
		`, cfg.Table, cfg.Table)); err != nil {
			return fmt.Errorf("failed to complete migration: %w", err)
		}

		p.logger.Info().Msg("successfully migrated value column to BYTEA")
	}

	// Add expires_at column if it doesn't exist
	if _, err := conn.Exec(ctx, fmt.Sprintf(`
        ALTER TABLE %s
        ADD COLUMN IF NOT EXISTS expires_at TIMESTAMP WITH TIME ZONE
    `, cfg.Table)); err != nil {
		return fmt.Errorf("failed to add expires_at column: %w", err)
	}

	// Create index for reverse lookups (range_key first to support queries that filter by range_key)
	if _, err := conn.Exec(ctx, fmt.Sprintf(`
		CREATE INDEX IF NOT EXISTS idx_reverse ON %s (range_key, partition_key)
	`, cfg.Table)); err != nil {
		return fmt.Errorf("failed to create reverse index: %w", err)
	}

	// Create index for TTL cleanup
	if _, err := conn.Exec(ctx, fmt.Sprintf(`
		CREATE INDEX IF NOT EXISTS idx_expires_at ON %s (expires_at)
		WHERE expires_at IS NOT NULL
	`, cfg.Table)); err != nil {
		return fmt.Errorf("failed to create TTL index: %w", err)
	}

	// Try to set up pg_cron cleanup job if extension exists
	var hasPgCron bool
	if err := conn.QueryRow(ctx, `
        SELECT EXISTS (
            SELECT 1 FROM pg_extension WHERE extname = 'pg_cron'
        )
    `).Scan(&hasPgCron); err != nil {
		p.logger.Warn().Err(err).Msg("failed to check for pg_cron extension")
	}

	if hasPgCron {
		if _, err := conn.Exec(ctx, fmt.Sprintf(`
            SELECT cron.schedule('*/5 * * * *', $$
                DELETE FROM %s
                WHERE expires_at IS NOT NULL AND expires_at <= NOW()
            $$)
        `, p.table)); err != nil {
			p.logger.Warn().Err(err).Msg("failed to create pg_cron cleanup job, falling back to local cleanup")
		} else {
			p.logger.Info().Msg("successfully configured pg_cron cleanup job")
			// Don't start the local cleanup routine since we're using pg_cron.
			// Safe to mutate here: initSchema is only ever called once
			// (gated on schemaInitialized) and before connectTask spawns
			// the cleanup goroutine.
			p.cleanupTicker = nil
		}
	}

	return nil
}

func (p *PostgreSQLConnector) Id() string {
	return p.id
}

// acquirePool takes the connMu read lock and returns the live pgxpool
// snapshot together with a release function that the caller MUST defer.
// It centralises the not-ready check so every entry point (Get/Set/Lock/
// Delete/List/PublishCounterInt64) emits the same ErrConnectorNotReady
// sentinel and the same span attribution.
//
// If the pool is nil (first init in flight, or reconnect storm has not
// recovered yet), the read lock is released immediately and the span is
// tagged before returning. Callers should treat the returned error
// identically to any other connector error path; the sentinel is
// errors.Is-comparable to ErrConnectorNotReady so the consumer-side auth
// strategy can classify it as `db_not_ready` instead of `db_connection`.
//
// Usage:
//
//	pool, release, err := p.acquirePool(span)
//	if err != nil { return err }
//	defer release()
//	// pool is safe to use until release() is called.
func (p *PostgreSQLConnector) acquirePool(span trace.Span) (*pgxpool.Pool, func(), error) {
	p.connMu.RLock()
	if p.conn == nil {
		p.connMu.RUnlock()
		common.SetTraceSpanError(span, ErrConnectorNotReady)
		return nil, nil, ErrConnectorNotReady
	}
	return p.conn, p.connMu.RUnlock, nil
}

func (p *PostgreSQLConnector) Set(ctx context.Context, partitionKey, rangeKey string, value []byte, ttl *time.Duration) error {
	ctx, span := common.StartSpan(ctx, "PostgreSQLConnector.Set")
	defer span.End()

	if common.IsTracingDetailed() {
		span.SetAttributes(
			attribute.String("partition_key", partitionKey),
			attribute.String("range_key", rangeKey),
			attribute.Int("value_size", len(value)),
		)
	}

	pool, release, err := p.acquirePool(span)
	if err != nil {
		return err
	}
	defer release()

	if len(value) < 1024 {
		p.logger.Debug().Int("length", len(value)).Str("partitionKey", partitionKey).Str("rangeKey", rangeKey).Msg("writing to postgres")
	} else {
		p.logger.Debug().Int("length", len(value)).Str("partitionKey", partitionKey).Str("rangeKey", rangeKey).Msg("writing to postgres")
	}

	return p.set(ctx, pool, span, partitionKey, rangeKey, value, ttl)
}

func (p *PostgreSQLConnector) set(ctx context.Context, q pgQuerier, span trace.Span, partitionKey, rangeKey string, value []byte, ttl *time.Duration) error {
	var expiresAt *time.Time
	if ttl != nil && *ttl > 0 {
		t := time.Now().UTC().Add(*ttl)
		expiresAt = &t
	}

	ctx, cancel := context.WithTimeout(ctx, p.setTimeout)
	defer cancel()

	var err error
	if expiresAt != nil {
		_, err = q.Exec(ctx, fmt.Sprintf(`
			INSERT INTO %s (partition_key, range_key, value, expires_at)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (partition_key, range_key) DO UPDATE
			SET value = $3, expires_at = $4
		`, p.table), partitionKey, rangeKey, value, expiresAt)
	} else {
		_, err = q.Exec(ctx, fmt.Sprintf(`
			INSERT INTO %s (partition_key, range_key, value)
			VALUES ($1, $2, $3)
			ON CONFLICT (partition_key, range_key) DO UPDATE
			SET value = $3
		`, p.table), partitionKey, rangeKey, value)
	}

	if err != nil {
		p.handleConnectionFailure(err)
		common.SetTraceSpanError(span, err)
	}

	return err
}

func (p *PostgreSQLConnector) Get(ctx context.Context, index, partitionKey, rangeKey string, _ interface{}) ([]byte, error) {
	ctx, span := common.StartSpan(ctx, "PostgreSQLConnector.Get")
	defer span.End()

	if common.IsTracingDetailed() {
		span.SetAttributes(
			attribute.String("index", index),
			attribute.String("partition_key", partitionKey),
			attribute.String("range_key", rangeKey),
		)
	}

	pool, release, err := p.acquirePool(span)
	if err != nil {
		return nil, err
	}
	defer release()

	return p.get(ctx, pool, span, index, partitionKey, rangeKey)
}

func (p *PostgreSQLConnector) get(ctx context.Context, q pgQuerier, span trace.Span, index, partitionKey, rangeKey string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, p.getTimeout)
	defer cancel()

	// A trailing '*' in the partition key is a wildcard only on the reverse
	// index. On the main index it is part of the key: SVM writes reads without
	// minContextSlot under "svm:<cluster>:*", and other connectors read it as is.
	if strings.HasSuffix(rangeKey, "*") || (index == ConnectorReverseIndex && strings.HasSuffix(partitionKey, "*")) {
		return p.getWithWildcard(ctx, q, index, partitionKey, rangeKey)
	}

	query := fmt.Sprintf(`
		SELECT value FROM %s
		WHERE partition_key = $1 AND range_key = $2
		AND (expires_at IS NULL OR expires_at > NOW())
	`, p.table)
	args := []interface{}{partitionKey, rangeKey}

	p.logger.Debug().Str("query", query).Interface("args", args).Msg("getting item from postgres")

	var value []byte
	err := q.QueryRow(ctx, query, args...).Scan(&value)

	if err != nil {
		p.handleConnectionFailure(err)
		common.SetTraceSpanError(span, err)
	}

	if errors.Is(err, pgx.ErrNoRows) {
		err := common.NewErrRecordNotFound(partitionKey, rangeKey, PostgreSQLDriverName)
		common.SetTraceSpanError(span, err)
		return nil, err
	}

	if common.IsTracingDetailed() {
		span.SetAttributes(
			attribute.Int("value_size", len(value)),
		)
	}

	return value, err
}

func (p *PostgreSQLConnector) Lock(ctx context.Context, key string, ttl time.Duration) (DistributedLock, error) {
	ctx, span := common.StartSpan(ctx, "PostgreSQLConnector.Lock")
	defer span.End()

	if common.IsTracingDetailed() {
		span.SetAttributes(
			attribute.String("lock_key", key),
			attribute.Int64("ttl_ms", ttl.Milliseconds()),
		)
	}

	pool, release, err := p.acquirePool(span)
	if err != nil {
		return nil, err
	}
	defer release()

	// Generate consistent hash for the key as advisory lock ID
	h := fnv.New64a()
	if _, err := h.Write([]byte(key)); err != nil {
		common.SetTraceSpanError(span, err)
		return nil, fmt.Errorf("failed to generate advisory lock ID: %w", err)
	}
	lockID := int64(h.Sum64()) // #nosec

	// Start a transaction
	tx, err := pool.Begin(ctx)
	if err != nil {
		p.handleConnectionFailure(err)
		common.SetTraceSpanError(span, err)
		return nil, fmt.Errorf("failed to begin transaction: %w", err)
	}

	// Try to acquire transaction-level advisory lock
	var acquired bool
	err = tx.QueryRow(ctx, `
        SELECT pg_try_advisory_xact_lock($1)
    `, lockID).Scan(&acquired)

	if err != nil {
		p.handleConnectionFailure(err)
		go tx.Rollback(context.Background()) // #nosec G118 -- ctx may be cancelled; background is correct for cleanup rollback
		common.SetTraceSpanError(span, err)
		return nil, fmt.Errorf("failed to acquire advisory lock: %w", err)
	}

	if !acquired {
		go tx.Rollback(context.Background()) // #nosec G118 -- ctx may be cancelled; background is correct for cleanup rollback
		err := fmt.Errorf("failed to acquire lock %q: %w", key, ErrLockHeld)
		common.SetTraceSpanError(span, err)
		return nil, err
	}

	p.logger.Trace().Str("key", key).Int64("lockID", lockID).Msg("distributed lock acquired")

	return &postgresLock{
		conn:      pool,
		connector: p,
		lockID:    lockID,
		logger:    p.logger,
		tx:        tx,
	}, nil
}

func (l *postgresLock) Unlock(ctx context.Context) error {
	ctx, span := common.StartSpan(ctx, "PostgreSQLConnector.Unlock",
		trace.WithAttributes(
			attribute.Int64("lockID", l.lockID),
		),
	)
	defer span.End()

	if l.tx == nil {
		err := fmt.Errorf("no active transaction")
		common.SetTraceSpanError(span, err)
		return err
	}

	// Commit or rollback the transaction will automatically release the advisory lock
	err := l.tx.Commit(ctx)
	if err != nil {
		// Try to rollback if commit fails
		rollbackErr := l.tx.Rollback(ctx)
		if rollbackErr != nil {
			l.logger.Error().Err(rollbackErr).Msg("failed to rollback transaction after commit failure")
		}
		common.SetTraceSpanError(span, err)
		return fmt.Errorf("failed to commit transaction: %w", err)
	}

	l.logger.Trace().Int64("lockID", l.lockID).Msg("distributed lock released")

	l.tx = nil
	return nil
}

// Get, Set and PublishCounterInt64 run in the lock's transaction, on the
// connection the lock holds: see storeUnder. A write shows to others, and a
// notify reaches them, when Unlock commits.
func (l *postgresLock) Get(ctx context.Context, index, partitionKey, rangeKey string, _ interface{}) ([]byte, error) {
	ctx, span := common.StartSpan(ctx, "PostgreSQLLock.Get")
	defer span.End()
	return l.connector.get(ctx, l.tx, span, index, partitionKey, rangeKey)
}

func (l *postgresLock) Set(ctx context.Context, partitionKey, rangeKey string, value []byte, ttl *time.Duration) error {
	ctx, span := common.StartSpan(ctx, "PostgreSQLLock.Set")
	defer span.End()
	return l.connector.set(ctx, l.tx, span, partitionKey, rangeKey, value, ttl)
}

func (l *postgresLock) PublishCounterInt64(ctx context.Context, key string, value CounterInt64State) error {
	ctx, span := common.StartSpan(ctx, "PostgreSQLLock.PublishCounterInt64")
	defer span.End()
	return l.connector.publish(ctx, l.tx, span, key, value)
}

func (p *PostgreSQLConnector) WatchCounterInt64(ctx context.Context, key string) (<-chan CounterInt64State, func(), error) {
	updates := make(chan CounterInt64State, 1)

	// Create or get listener for this key
	listener, err := p.getOrCreateListener(ctx, key)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create listener: %w", err)
	}

	// Add watcher to listener
	listener.mu.Lock()
	listener.watchers = append(listener.watchers, updates)
	listener.mu.Unlock()

	p.logger.Debug().Str("key", key).Int("watchers", len(listener.watchers)).Msg("starting watcher for key")

	// Start fallback polling
	ticker := time.NewTicker(30 * time.Second)
	go func() {
		for {
			select {
			case <-ctx.Done():
				p.logger.Debug().Str("key", key).Msg("stopping watcher for key due to context termination")
				return
			case <-ticker.C:
				if st, ok, err := p.getCurrentValue(ctx, key); err == nil && ok {
					select {
					case updates <- st:
					default:
					}
				} else {
					p.logger.Warn().Err(err).Str("key", key).Msg("failed to proactively get current value from postgres")
				}
			}
		}
	}()

	// Send initial value
	if st, ok, err := p.getCurrentValue(ctx, key); err == nil && ok {
		updates <- st
	}

	cleanup := func() {
		ticker.Stop()

		listener.mu.Lock()
		defer listener.mu.Unlock()

		// Remove this watcher
		for i, ch := range listener.watchers {
			if ch == updates {
				listener.watchers = append(listener.watchers[:i], listener.watchers[i+1:]...)
				break
			}
		}

		close(updates)
	}

	return updates, cleanup, nil
}

func (p *PostgreSQLConnector) PublishCounterInt64(ctx context.Context, key string, value CounterInt64State) error {
	ctx, span := common.StartSpan(ctx, "PostgreSQLConnector.PublishCounterInt64",
		trace.WithAttributes(
			attribute.String("key", key),
		),
	)
	defer span.End()

	if common.IsTracingDetailed() {
		span.SetAttributes(
			attribute.Int64("value", value.Value),
			attribute.Int64("updated_at", value.UpdatedAt),
			attribute.String("updated_by", value.UpdatedBy),
		)
	}

	pool, release, err := p.acquirePool(span)
	if err != nil {
		return err
	}
	defer release()

	return p.publish(ctx, pool, span, key, value)
}

func (p *PostgreSQLConnector) publish(ctx context.Context, q pgQuerier, span trace.Span, key string, value CounterInt64State) error {
	p.logger.Debug().Str("key", key).Int64("value", value.Value).Msg("publishing counter update to postgres")

	channel := sanitizeChannelName(fmt.Sprintf("counter_%s", key))
	payload, err := common.SonicCfg.Marshal(value)
	if err != nil {
		common.SetTraceSpanError(span, err)
		return err
	}
	_, err = q.Exec(ctx, "SELECT pg_notify($1, $2)", channel, string(payload))

	if err != nil {
		common.SetTraceSpanError(span, err)
	}

	return err
}

func (p *PostgreSQLConnector) taskId() string {
	return fmt.Sprintf("postgres-connect/%s", p.id)
}

func (p *PostgreSQLConnector) handleConnectionFailure(err error) {
	if !isPostgresConnectionError(err) {
		return
	}
	s := p.initializer.State()
	if s == util.StateInitializing || s == util.StateRetrying {
		// Demoted to Debug: during the 2026-05-13 cascade this branch fired
		// thousands of times per second once the reconnect loop kicked in,
		// and the Warn-level fan-out into stdout was the primary contributor
		// to the fd-lock contention that ultimately leaked goroutines.
		// Once the connector is already initializing/retrying there is no
		// additional action to take here.
		p.logger.Debug().Err(err).Str("state", s.String()).Msg("postgres connection error during reinit; not re-marking")
		return
	}
	// Coalesce concurrent failures: only one goroutine in a cooldown window
	// gets to call MarkTaskAsFailed (which logs at Error and triggers the
	// initializer auto-retry). With a typical edge fleet of 1000+ in-flight
	// auth queries, an unfiltered transition from Ready → Failed otherwise
	// produces 1000+ identical "marking task as failed" Error logs in the
	// same millisecond.
	now := time.Now().UnixNano()
	last := p.lastFailureMarkNanos.Load()
	if now-last < int64(failureMarkCooldown) {
		// Another goroutine already triggered (or is about to) within the
		// cooldown window. Nothing to do — the initializer's auto-retry
		// loop is already in motion.
		return
	}
	if !p.lastFailureMarkNanos.CompareAndSwap(last, now) {
		// Lost the race against another concurrent failure handler.
		return
	}
	p.logger.Warn().Err(err).Str("state", s.String()).Msg("postgres connection lost; marking connector as failed for reinitialization")
	p.initializer.MarkTaskAsFailed(p.taskId(), err)
}

// isPostgresConnectionError reports whether err indicates a real transport-layer
// connection failure that warrants tearing the pool down and reinitializing it.
//
// It is deliberately strict — root cause analysis of the 2026-05-13 edge-prod
// incident traced the cascade to the previous predicate matching the bare
// word "connection" anywhere in the error string. That matched:
//   - "PostgreSQLConnector not connected yet" (our own sentinel during reconnect)
//   - "too many connections for role" (application-level capacity, not a broken
//     transport)
//   - "connection limit exceeded for non-superusers"
//
// All three trigger the reconnect loop, which holds connMu and re-runs schema
// migration, which makes the next batch of queries even more likely to surface
// "not connected yet" — a self-sustaining cascade.
//
// We now opt-in only the error shapes that definitively mean "this socket is
// gone": typed pgconn 08* SQLSTATEs, kernel-level connection errors, and a
// narrow allowlist of substrings for opaque transport faults that don't
// unwrap to a typed error.
func isPostgresConnectionError(err error) bool {
	if err == nil {
		return false
	}
	// Caller-side context errors never indicate a broken transport — they
	// just mean the caller gave up waiting. Reconnecting on these would
	// be a pure footgun.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	// Record-not-found is a business signal, not a transport failure.
	if errors.Is(err, pgx.ErrNoRows) || common.HasErrorCode(err, common.ErrCodeRecordNotFound) {
		return false
	}
	// Our own sentinel: if we surface this it means a reconnect is already
	// in flight, and triggering another MarkTaskAsFailed is exactly the
	// feedback loop the 2026-05-13 incident traced to.
	if errors.Is(err, ErrConnectorNotReady) {
		return false
	}
	// pgconn surfaces server-side errors with five-character SQLSTATEs.
	// The 08xxx class — "Connection Exception" — is the only class that
	// means the underlying connection is broken; every other class
	// (constraint violations, syntax errors, permission errors, capacity
	// errors like "too many connections") is application-level and must
	// NOT trigger pool reinit.
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return strings.HasPrefix(pgErr.Code, "08")
	}
	// Kernel-level transport faults that pgx wraps but doesn't classify.
	if errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ETIMEDOUT) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	// Last-resort substring match for transport faults that don't unwrap to
	// a typed error. The bare word "connection" is deliberately NOT in this
	// list — see the long comment above for why.
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "connection refused"),
		strings.Contains(msg, "connection reset"),
		strings.Contains(msg, "broken pipe"),
		strings.Contains(msg, "no route to host"),
		strings.Contains(msg, "tls handshake"),
		strings.Contains(msg, "i/o timeout"),
		strings.Contains(msg, "use of closed network connection"),
		strings.Contains(msg, "unexpectedly closed"):
		return true
	}
	return false
}

func (p *PostgreSQLConnector) getOrCreateListener(ctx context.Context, key string) (*pgxListener, error) {
	if l, ok := p.listeners.Load(key); ok {
		return l.(*pgxListener), nil
	}

	listener := &pgxListener{}
	channel := sanitizeChannelName(fmt.Sprintf("counter_%s", key))

	conn, err := p.connectListener(ctx, channel)
	if err != nil {
		return nil, err
	}

	go func() {
		for {
			if err := ctx.Err(); err != nil {
				p.logger.Debug().Err(err).Str("key", key).Msg("stopping postgres listener due to context termination")
				return
			}

			notification, err := conn.Conn().WaitForNotification(ctx)
			if err != nil {
				// Try to reconnect. Release the dead conn first: pgxpool
				// destroys a closed conn on Release, and without it every
				// lost backend would hold one listener-pool slot forever.
				p.logger.Warn().Err(err).Str("key", key).Msg("lost postgres connection, attempting reconnect")
				conn.Release()
				if newConn, err := p.connectListener(ctx, channel); err == nil {
					p.logger.Debug().Str("key", key).Msg("successfully reconnected to postgres channel")
					conn = newConn
					continue
				}
				return
			}

			p.logger.Trace().Str("key", key).Interface("payload", notification).Msg("received postgres notification")

			// Parse and broadcast state
			if st, ok := parseCounterState(key, []byte(notification.Payload)); ok {
				listener.mu.Lock()
				for _, ch := range listener.watchers {
					select {
					case ch <- st:
					default:
					}
				}
				listener.mu.Unlock()
			}
		}
	}()

	p.logger.Debug().Str("key", key).Msg("successfully created postgres listener for key")
	listener.conn = conn.Conn()
	p.listeners.Store(key, listener)
	return listener, nil
}

func (p *PostgreSQLConnector) connectListener(ctx context.Context, channel string) (*pgxpool.Conn, error) {
	for {
		if err := ctx.Err(); err != nil {
			p.logger.Debug().Err(err).Str("channel", channel).Msg("stopping postgres listener reconnection due to context termination")
			return nil, err
		}
		p.logger.Trace().Str("channel", channel).Msg("attempting to connect to postgres channel")

		// Snapshot the current pool state under RLock so we don't hold the
		// WRITE lock across the slow connectPool dial below. The
		// previous design held connMu.Lock() for the entire body of this
		// function — including ConnectConfig and Acquire — which
		// serialized every Get/Set/Lock behind any listener that needed to
		// build a new pool. This is the same anti-pattern that connectTask
		// used to have (see the long comment there for incident context).
		p.connMu.RLock()
		listenerPool := p.listenerPool
		mainConn := p.conn
		p.connMu.RUnlock()

		if listenerPool == nil {
			if mainConn == nil {
				time.Sleep(5 * time.Second)
				continue
			}
			// Reparse through parsePoolConfig so pgx v4 URI keys are
			// translated here too; plain ParseConfig would send them to the
			// server as startup parameters.
			lcfg, _, err := parsePoolConfig(mainConn.Config().ConnString())
			if err != nil {
				return nil, err
			}
			lcfg.MaxConns = p.maxConns
			// Build the new listener pool OUTSIDE any lock — this is the
			// slow operation (TCP dial + TLS + auth + MinConns conns).
			newPool, err := connectPool(ctx, lcfg)
			if err != nil {
				time.Sleep(5 * time.Second)
				continue
			}
			// Brief WRITE lock only to install. Handle the race where
			// another goroutine on this connector finished its own build
			// first.
			p.connMu.Lock()
			if p.listenerPool == nil {
				p.listenerPool = newPool
				listenerPool = newPool
			} else {
				listenerPool = p.listenerPool
			}
			p.connMu.Unlock()
			// If we lost the race, close our orphan pool.
			if listenerPool != newPool {
				newPool.Close()
			}
		}

		// listenerPool is non-nil. Acquire is fine outside the lock —
		// pgxpool has its own internal synchronization.
		conn, err := listenerPool.Acquire(ctx)
		if err != nil {
			p.logger.Trace().Err(err).Str("channel", channel).Msg("failed to acquire postgres listener connection, will retry")
			time.Sleep(time.Second * 5)
			continue
		}

		_, err = conn.Exec(ctx, fmt.Sprintf("LISTEN %s", channel))
		if err != nil {
			p.logger.Trace().Err(err).Str("channel", channel).Msg("failed to listen to postgres channel, will retry")
			conn.Release()
			time.Sleep(time.Second * 5)
			continue
		}

		p.logger.Debug().Str("channel", channel).Msg("connected listener to postgres channel")
		return conn, nil
	}
}

func (p *PostgreSQLConnector) getCurrentValue(ctx context.Context, key string) (CounterInt64State, bool, error) {
	ctx, span := common.StartDetailSpan(ctx, "PostgreSQLConnector.getCurrentValue",
		trace.WithAttributes(
			attribute.String("key", key),
		),
	)
	defer span.End()

	p.logger.Trace().Str("key", key).Msg("proactively getting current value from postgres")
	val, err := p.Get(ctx, ConnectorMainIndex, key, "value", nil)
	if err != nil {
		common.SetTraceSpanError(span, err)
		if common.HasErrorCode(err, common.ErrCodeRecordNotFound) {
			return CounterInt64State{}, false, nil
		}
		return CounterInt64State{}, false, err
	}

	st, ok := parseCounterState(key, val)
	if !ok {
		return CounterInt64State{}, false, nil
	}

	span.SetAttributes(attribute.Int64("value", st.Value))
	return st, true, nil
}

// postgresLikePattern escapes LIKE metacharacters, then turns the caller's
// '*' wildcard into '%'. '_' in a cacheKeySuffix (or a method name) must
// stay literal — in LIKE it matches any single character, so suffix "foo_bar"
// would otherwise read suffix "foo-bar".
func postgresLikePattern(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\', '%', '_':
			b.WriteByte('\\')
			b.WriteByte(s[i])
		case '*':
			b.WriteByte('%')
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// postgresPartitionSegmentRegex is common.IsPartitionSegment as a Postgres
// regex. A reverse-index '*' stands for the block ref only: LIKE alone lets
// "evm:1:%" read "evm:1:systx:*", the same chain under cacheKeySuffix systx.
const postgresPartitionSegmentRegex = `^([^:\\]|\\.)*$`

// getWithWildcard runs on q, which the caller holds: an acquired pool under
// the connMu read lock, or a lock's transaction.
func (p *PostgreSQLConnector) getWithWildcard(ctx context.Context, q pgQuerier, index, partitionKey, rangeKey string) ([]byte, error) {
	ctx, span := common.StartDetailSpan(ctx, "PostgreSQLConnector.getWithWildcard",
		trace.WithAttributes(
			attribute.String("index", index),
			attribute.String("partition_key", partitionKey),
			attribute.String("range_key", rangeKey),
		),
	)
	defer span.End()

	var query string
	var args []interface{}

	if index == ConnectorReverseIndex {
		args = []interface{}{rangeKey, postgresLikePattern(partitionKey)}
		segment := ""
		if prefix, ok := strings.CutSuffix(partitionKey, "*"); ok && prefix != "" {
			segment = fmt.Sprintf("AND substr(partition_key, %d) ~ $3", utf8.RuneCountInString(prefix)+1)
			args = append(args, postgresPartitionSegmentRegex)
		}
		query = fmt.Sprintf(`
			SELECT value FROM %s
			WHERE range_key = $1 AND partition_key LIKE $2 ESCAPE E'\\'
			  %s
			  AND (expires_at IS NULL OR expires_at > NOW())
			ORDER BY partition_key DESC
			LIMIT 1
		`, p.table, segment)
	} else {
		query = fmt.Sprintf(`
			SELECT value FROM %s
			WHERE partition_key = $1 AND range_key LIKE $2 ESCAPE E'\\'
			  AND (expires_at IS NULL OR expires_at > NOW())
			ORDER BY partition_key DESC
			LIMIT 1
		`, p.table)
		args = []interface{}{
			partitionKey,
			postgresLikePattern(rangeKey),
		}
	}

	p.logger.Debug().Str("query", query).Interface("args", args).Msg("getting item from postgres with wildcard")

	var value []byte
	err := q.QueryRow(ctx, query, args...).Scan(&value)

	if errors.Is(err, pgx.ErrNoRows) {
		err := common.NewErrRecordNotFound(partitionKey, rangeKey, PostgreSQLDriverName)
		common.SetTraceSpanError(span, err)
		return nil, err
	} else if err != nil {
		common.SetTraceSpanError(span, err)
		return nil, err
	}

	if common.IsTracingDetailed() {
		span.SetAttributes(attribute.Int("value_size", len(value)))
	}
	return value, nil
}

func (p *PostgreSQLConnector) startCleanup(ctx context.Context) {
	// Skip cleanup routine if we're using pg_cron
	if p.cleanupTicker == nil {
		p.logger.Debug().Msg("skipping local cleanup routine (using pg_cron)")
		return
	}

	p.logger.Debug().Msg("starting local expired items cleanup routine")
	for {
		select {
		case <-ctx.Done():
			p.logger.Debug().Msg("stopping cleanup routine due to context cancellation")
			return
		case <-p.cleanupTicker.C:
			if err := p.cleanupExpired(ctx); err != nil {
				p.logger.Error().Err(err).Msg("failed to cleanup expired items")
			}
		}
	}
}

func (p *PostgreSQLConnector) cleanupExpired(ctx context.Context) error {
	p.connMu.RLock()
	defer p.connMu.RUnlock()

	result, err := p.conn.Exec(ctx, fmt.Sprintf(`
		DELETE FROM %s
		WHERE expires_at IS NOT NULL AND expires_at <= NOW()
	`, p.table))
	if err != nil {
		return err
	}

	if rowsAffected := result.RowsAffected(); rowsAffected > 0 {
		p.logger.Debug().Int64("count", rowsAffected).Msg("removed expired items")
	}
	return nil
}

// sanitizeChannelName converts any string into a valid postgres channel name
// postgres identifiers must start with a letter or underscore and can only contain
// letters, digits, and underscores
func sanitizeChannelName(key string) string {
	// Replace any non-alphanumeric character with underscore
	sanitized := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			return r
		}
		return '_'
	}, key)

	// Ensure it starts with a letter or underscore
	if len(sanitized) > 0 && !((sanitized[0] >= 'a' && sanitized[0] <= 'z') ||
		(sanitized[0] >= 'A' && sanitized[0] <= 'Z') || sanitized[0] == '_') {
		sanitized = "_" + sanitized
	}

	// Truncate if too long (postgres has a 63-byte limit for identifiers)
	if len(sanitized) > 63 {
		sanitized = sanitized[:63]
	}

	return sanitized
}

func (p *PostgreSQLConnector) Delete(ctx context.Context, partitionKey, rangeKey string) error {
	ctx, span := common.StartSpan(ctx, "PostgreSQLConnector.Delete")
	defer span.End()

	if common.IsTracingDetailed() {
		span.SetAttributes(
			attribute.String("partition_key", partitionKey),
			attribute.String("range_key", rangeKey),
		)
	}

	pool, release, err := p.acquirePool(span)
	if err != nil {
		return err
	}
	defer release()

	p.logger.Debug().Str("partitionKey", partitionKey).Str("rangeKey", rangeKey).Msg("deleting from postgres")

	ctx, cancel := context.WithTimeout(ctx, p.setTimeout)
	defer cancel()

	_, err = pool.Exec(ctx, fmt.Sprintf(`
		DELETE FROM %s 
		WHERE partition_key = $1 AND range_key = $2
	`, p.table), partitionKey, rangeKey)

	if err != nil {
		p.handleConnectionFailure(err)
		common.SetTraceSpanError(span, err)
	}

	return err
}

func (p *PostgreSQLConnector) List(ctx context.Context, index string, limit int, paginationToken string) ([]KeyValuePair, string, error) {
	ctx, span := common.StartSpan(ctx, "PostgreSQLConnector.List")
	defer span.End()

	if common.IsTracingDetailed() {
		span.SetAttributes(
			attribute.String("index", index),
			attribute.Int("limit", limit),
		)
	}

	pool, release, err := p.acquirePool(span)
	if err != nil {
		return nil, "", err
	}
	defer release()

	ctx, cancel := context.WithTimeout(ctx, p.getTimeout)
	defer cancel()

	// The token names the last row returned and the next page starts after it,
	// so rows added or removed between pages neither repeat nor hide a key.
	var after *postgresListToken
	if paginationToken != "" {
		decoded, err := base64.StdEncoding.DecodeString(paginationToken)
		if err != nil {
			return nil, "", fmt.Errorf("invalid pagination token: %w", err)
		}
		after = &postgresListToken{}
		if err := json.Unmarshal(decoded, after); err != nil {
			return nil, "", fmt.Errorf("invalid pagination token format: %w", err)
		}
		if after.PartitionKey == nil || after.RangeKey == nil {
			return nil, "", fmt.Errorf("invalid pagination token format: no last row in %s", decoded)
		}
	}

	where := "(expires_at IS NULL OR expires_at > NOW())"
	args := []interface{}{limit + 1} // one extra row says another page follows
	if after != nil {
		where += " AND (partition_key, range_key) > ($2, $3)"
		args = append(args, *after.PartitionKey, *after.RangeKey)
	}
	query := fmt.Sprintf(`
		SELECT partition_key, range_key, value
		FROM %s
		WHERE %s
		ORDER BY partition_key, range_key
		LIMIT $1
	`, p.table, where)

	p.logger.Debug().Str("query", query).Int("limit", limit).Msg("listing from postgres")

	rows, err := pool.Query(ctx, query, args...)
	if err != nil {
		p.handleConnectionFailure(err)
		common.SetTraceSpanError(span, err)
		return nil, "", err
	}
	defer rows.Close()

	var results []KeyValuePair // not sized by limit: the caller picks limit, up to 2^53
	hasMore := false
	for rows.Next() {
		if len(results) == limit {
			hasMore = true // the extra row: another page follows
			break
		}

		var partitionKey, rangeKey string
		var value []byte

		err := rows.Scan(&partitionKey, &rangeKey, &value)
		if err != nil {
			return nil, "", fmt.Errorf("failed to scan row: %w", err)
		}

		results = append(results, KeyValuePair{
			PartitionKey: partitionKey,
			RangeKey:     rangeKey,
			Value:        value,
		})
	}

	if err := rows.Err(); err != nil {
		p.handleConnectionFailure(err)
		common.SetTraceSpanError(span, err)
		return nil, "", err
	}

	nextToken := ""
	if hasMore && len(results) > 0 {
		last := results[len(results)-1]
		tokenBytes, err := json.Marshal(postgresListToken{PartitionKey: &last.PartitionKey, RangeKey: &last.RangeKey})
		if err != nil {
			return nil, "", fmt.Errorf("failed to create pagination token: %w", err)
		}
		nextToken = base64.StdEncoding.EncodeToString(tokenBytes)
	}

	return results, nextToken, nil
}

// postgresListToken is the last row of a List page. Pointers tell an absent key from "".
type postgresListToken struct {
	PartitionKey *string `json:"pk"`
	RangeKey     *string `json:"rk"`
}

const postgresPurgeBatchSize = 5000
const postgresPurgeTimeout = 5 * time.Minute

// DeleteByPattern removes rows whose partition_key/range_key match the purge
// scope in bounded SQL batches (avoids per-row round-trips under setTimeout).
// PostgreSQL reverse lookups use an index, not companion rvi# rows.
func (p *PostgreSQLConnector) DeleteByPattern(ctx context.Context, opts PatternDeleteOpts) (int64, int64, error) {
	ctx, span := common.StartSpan(ctx, "PostgreSQLConnector.DeleteByPattern")
	defer span.End()

	pool, release, err := p.acquirePool(span)
	if err != nil {
		return 0, 0, err
	}
	defer release()

	ctx, cancel := context.WithTimeout(ctx, postgresPurgeTimeout)
	defer cancel()

	pkLike, rkLike, exactPK := postgresPurgePredicates(opts)

	if opts.DryRun {
		var matched int64
		var q string
		var args []any
		switch {
		case exactPK != "":
			q = fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE partition_key = $1 AND range_key LIKE $2`, p.table)
			args = []any{exactPK, rkLike}
		default:
			q = fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE partition_key LIKE $1 AND range_key LIKE $2`, p.table)
			args = []any{pkLike, rkLike}
		}
		if err := pool.QueryRow(ctx, q, args...).Scan(&matched); err != nil {
			p.handleConnectionFailure(err)
			common.SetTraceSpanError(span, err)
			return 0, 0, fmt.Errorf("postgres purge count: %w", err)
		}
		// LIKE may over-match suffix siblings and colon-bearing method prefixes
		// (custom vs custom:method). Re-scan and apply exact matchers.
		if needsPostgresRowFilter(opts) {
			matched, err = p.countUnsuffixed(ctx, pool, pkLike, rkLike, opts)
			if err != nil {
				common.SetTraceSpanError(span, err)
				return 0, 0, err
			}
		}
		return matched, 0, nil
	}

	if needsPostgresRowFilter(opts) {
		n, err := p.deleteUnsuffixedBatch(ctx, pool, pkLike, rkLike, opts)
		if err != nil {
			common.SetTraceSpanError(span, err)
			// Preserve partial deletes already committed — same as the
			// batched DELETE path below.
			return n, n, err
		}
		return n, n, nil
	}

	var matched, deleted int64
	for {
		var n int64
		var q string
		var args []any
		if exactPK != "" {
			q = fmt.Sprintf(`
				DELETE FROM %s WHERE ctid IN (
					SELECT ctid FROM %s WHERE partition_key = $1 AND range_key LIKE $2 LIMIT %d
				)`, p.table, p.table, postgresPurgeBatchSize)
			args = []any{exactPK, rkLike}
		} else {
			q = fmt.Sprintf(`
				DELETE FROM %s WHERE ctid IN (
					SELECT ctid FROM %s WHERE partition_key LIKE $1 AND range_key LIKE $2 LIMIT %d
				)`, p.table, p.table, postgresPurgeBatchSize)
			args = []any{pkLike, rkLike}
		}
		tag, err := pool.Exec(ctx, q, args...)
		if err != nil {
			p.handleConnectionFailure(err)
			common.SetTraceSpanError(span, err)
			return matched, deleted, fmt.Errorf("postgres purge delete: %w", err)
		}
		n = tag.RowsAffected()
		matched += n
		deleted += n
		if n == 0 {
			break
		}
	}
	return matched, deleted, nil
}

// needsPostgresRowFilter is true when LIKE alone can over-match (unsuffixed
// sibling isolation or exact method match for colon-bearing SVM names).
func needsPostgresRowFilter(opts PatternDeleteOpts) bool {
	if opts.Method != "" {
		return true
	}
	return opts.UnsuffixedOnly && opts.Suffix == "" && opts.BlockRef == ""
}

func postgresPurgePredicates(opts PatternDeleteOpts) (pkLike, rkLike, exactPK string) {
	rkLike = "%"
	if opts.Method != "" {
		// Broad LIKE; exact method equality is enforced in needsPostgresRowFilter.
		rkLike = escapeLike(opts.Method) + ":%"
	}
	if opts.BlockRef != "" {
		exactPK = common.CachePartitionKey(opts.NetworkId, opts.Suffix, opts.BlockRef)
		return "", rkLike, exactPK
	}
	if opts.Suffix != "" {
		pkLike = escapeLike(common.CachePartitionKey(opts.NetworkId, opts.Suffix, "")) + "%"
	} else {
		pkLike = escapeLike(opts.NetworkId) + ":%"
	}
	return pkLike, rkLike, ""
}

func escapeLike(s string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return replacer.Replace(s)
}

func (p *PostgreSQLConnector) countUnsuffixed(ctx context.Context, pool *pgxpool.Pool, pkLike, rkLike string, opts PatternDeleteOpts) (int64, error) {
	exactPK := ""
	if opts.BlockRef != "" {
		exactPK = common.CachePartitionKey(opts.NetworkId, opts.Suffix, opts.BlockRef)
	}
	var (
		rows pgx.Rows
		err  error
	)
	if exactPK != "" {
		rows, err = pool.Query(ctx, fmt.Sprintf(`
			SELECT partition_key, range_key FROM %s WHERE partition_key = $1 AND range_key LIKE $2
		`, p.table), exactPK, rkLike)
	} else {
		rows, err = pool.Query(ctx, fmt.Sprintf(`
			SELECT partition_key, range_key FROM %s WHERE partition_key LIKE $1 AND range_key LIKE $2
		`, p.table), pkLike, rkLike)
	}
	if err != nil {
		p.handleConnectionFailure(err)
		return 0, fmt.Errorf("postgres purge unsuffixed count: %w", err)
	}
	defer rows.Close()
	var n int64
	for rows.Next() {
		var pk, rk string
		if err := rows.Scan(&pk, &rk); err != nil {
			return 0, err
		}
		if partitionMatchesScope(pk, opts) && rangeMatchesMethod(rk, opts.Method) {
			n++
		}
	}
	return n, rows.Err()
}

type pgPartitionRange struct{ pk, rk string }

func (p *PostgreSQLConnector) deleteUnsuffixedBatch(ctx context.Context, pool *pgxpool.Pool, pkLike, rkLike string, opts PatternDeleteOpts) (int64, error) {
	// Keyset-scan the LIKE window so suffix siblings don't stall progress
	// when a batch filters to zero deletes.
	exactPK := ""
	if opts.BlockRef != "" {
		exactPK = common.CachePartitionKey(opts.NetworkId, opts.Suffix, opts.BlockRef)
	}
	var (
		deleted        int64
		lastPK, lastRK string
		haveCursor     bool
	)
	for {
		var (
			rows pgx.Rows
			err  error
		)
		switch {
		case exactPK != "" && !haveCursor:
			rows, err = pool.Query(ctx, fmt.Sprintf(`
				SELECT partition_key, range_key FROM %s
				WHERE partition_key = $1 AND range_key LIKE $2
				ORDER BY partition_key, range_key
				LIMIT %d
			`, p.table, postgresPurgeBatchSize), exactPK, rkLike)
		case exactPK != "" && haveCursor:
			rows, err = pool.Query(ctx, fmt.Sprintf(`
				SELECT partition_key, range_key FROM %s
				WHERE partition_key = $1 AND range_key LIKE $2
				  AND (partition_key, range_key) > ($3, $4)
				ORDER BY partition_key, range_key
				LIMIT %d
			`, p.table, postgresPurgeBatchSize), exactPK, rkLike, lastPK, lastRK)
		case !haveCursor:
			rows, err = pool.Query(ctx, fmt.Sprintf(`
				SELECT partition_key, range_key FROM %s
				WHERE partition_key LIKE $1 AND range_key LIKE $2
				ORDER BY partition_key, range_key
				LIMIT %d
			`, p.table, postgresPurgeBatchSize), pkLike, rkLike)
		default:
			rows, err = pool.Query(ctx, fmt.Sprintf(`
				SELECT partition_key, range_key FROM %s
				WHERE partition_key LIKE $1 AND range_key LIKE $2
				  AND (partition_key, range_key) > ($3, $4)
				ORDER BY partition_key, range_key
				LIMIT %d
			`, p.table, postgresPurgeBatchSize), pkLike, rkLike, lastPK, lastRK)
		}
		if err != nil {
			p.handleConnectionFailure(err)
			return deleted, fmt.Errorf("postgres purge unsuffixed select: %w", err)
		}

		var batch []pgPartitionRange
		for rows.Next() {
			var pk, rk string
			if err := rows.Scan(&pk, &rk); err != nil {
				rows.Close()
				return deleted, err
			}
			batch = append(batch, pgPartitionRange{pk, rk})
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return deleted, err
		}
		rows.Close()
		if len(batch) == 0 {
			return deleted, nil
		}
		last := batch[len(batch)-1]
		lastPK, lastRK = last.pk, last.rk
		haveCursor = true

		var targets []pgPartitionRange
		for _, t := range batch {
			if partitionMatchesScope(t.pk, opts) && rangeMatchesMethod(t.rk, opts.Method) {
				targets = append(targets, t)
			}
		}
		if len(targets) > 0 {
			n, err := p.deletePartitionRangePairs(ctx, pool, targets)
			if err != nil {
				return deleted, err
			}
			deleted += n
		}
		if len(batch) < postgresPurgeBatchSize {
			return deleted, nil
		}
	}
}

// deletePartitionRangePairs removes a filtered batch in one statement so a
// large unsuffixed purge does not issue one DELETE round-trip per row.
func (p *PostgreSQLConnector) deletePartitionRangePairs(ctx context.Context, pool *pgxpool.Pool, targets []pgPartitionRange) (int64, error) {
	if len(targets) == 0 {
		return 0, nil
	}
	args := make([]any, 0, len(targets)*2)
	var b strings.Builder
	b.WriteString(fmt.Sprintf(`DELETE FROM %s WHERE (partition_key, range_key) IN (`, p.table))
	for i, t := range targets {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "($%d,$%d)", i*2+1, i*2+2)
		args = append(args, t.pk, t.rk)
	}
	b.WriteByte(')')
	tag, err := pool.Exec(ctx, b.String(), args...)
	if err != nil {
		p.handleConnectionFailure(err)
		return 0, fmt.Errorf("postgres purge unsuffixed batch delete: %w", err)
	}
	return tag.RowsAffected(), nil
}
